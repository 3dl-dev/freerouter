// SUPPLY-SIDE CONFORMANCE GATE (docs/design/two-sided-supply.md §5/§6, the S-* assertions;
// extends contract.md §8's C-* demand-side gate). Each test is named TestSNN_* and proves one
// supply-side boundary invariant as a REJECTION or a GUARANTEE, driven against the REAL supply
// pieces — the go-live gate (internal/onboarding), the runtime onboarding service
// (internal/onboardsvc), the durable descriptor store (internal/descstore), the earning accrual
// (internal/core), and the provider-gated auth (internal/core RequireProvider) — over freerouter's
// LINKED, in-process in-repo meter (internal/metertest). Nothing is mocked at the meter boundary;
// only the provider (upstream) and the descriptor GENERATOR (Claude, replaced by a fixed stub so
// the plumbing + gate are always exercised) are stand-ins. This is the gate the supply side must
// keep passing.
//
// # Coverage map (two-sided-supply.md §5/§6 — this item renumbers §5's invariants into a
// test-actionable S-1..S-6; the mapping is noted per test)
//
//	S-1  TestS01_DescriptorIsPureTranslator         (rejection: a metering/tenant field is gated out)
//	S-2  TestS02_OnlyValidatedDescriptorsGoLive      (rejection: a validate/probe failure persists nothing)
//	S-3  TestS03_ClaudeNeverReceivesSecret           (structural: the generator input has no secret field)
//	S-4  TestS04_EgressRoutesThroughSeam             (rejection: seam-skip gated; guarantee: one metered event)
//	S-5  TestS05_EarningAccrualCorrectAndLedgerOnlyPayout (guarantee: split is exact; payout is ledger-only, no payment-processor on the seam)
//	S-6  TestS06_OnboardIsProviderGatedAndIsolated   (rejection: non-provider 403; guarantee: owner isolation)
package conformance_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/adapter/generic"
	"github.com/3dl-dev/freerouter/internal/catalog"
	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/descstore"
	frmeter "github.com/3dl-dev/freerouter/internal/meter"
	"github.com/3dl-dev/freerouter/internal/metertest"
	"github.com/3dl-dev/freerouter/internal/onboarding"
	"github.com/3dl-dev/freerouter/internal/onboardsvc"
	"github.com/3dl-dev/freerouter/internal/provision"
)

// ─── S-1: descriptor is a pure translator ────────────────────────────────────

// S-1 (§5 S-2, REJECTION GATE): a descriptor is a PURE TRANSLATOR — it carries no metering/tenant
// field. A live/valid descriptor validates clean; a descriptor whose raw JSON carries any injected
// metering/tenant key is rejected by the gate (onboarding.ValidateRaw), which scans the RAW bytes
// because json.Unmarshal into the typed struct would silently DROP such a key and hide the leak.
func TestS01_DescriptorIsPureTranslator(t *testing.T) {
	f := metertest.New(t)
	good := goodBundle(f)

	// Guarantee: a clean translator descriptor passes both the typed and the raw-JSON gate.
	if err := onboarding.Validate(good); err != nil {
		t.Fatalf("a clean translator descriptor was rejected: %v", err)
	}
	rawGood, err := json.Marshal(good)
	if err != nil {
		t.Fatalf("marshal good bundle: %v", err)
	}
	if _, err := onboarding.ValidateRaw(rawGood); err != nil {
		t.Fatalf("ValidateRaw rejected a clean descriptor: %v", err)
	}

	// Rejection: inject a metering/tenant key at various depths — each must be rejected. These are
	// keys the meter OWNS (cost/tenant/balance/ledger); the descriptor may never carry them.
	for _, inj := range []struct{ where, key string }{
		{"$", "cost"},
		{"provider", "tenant_id"},
		{"provider.auth", "balance"},
		{"provider.openai_compat", "ledger_url"},
	} {
		t.Run(inj.key, func(t *testing.T) {
			leaky := injectKey(t, rawGood, inj.where, inj.key)
			if _, err := onboarding.ValidateRaw(leaky); err == nil {
				t.Fatalf("gate accepted a descriptor carrying a %q field at %s — the meter boundary was crossed", inj.key, inj.where)
			}
		})
	}
}

// ─── S-2: only validated descriptors go live ─────────────────────────────────

// S-2 (§5 S-5, REJECTION GATE): a generated descriptor is NOT trusted until it passes the go-live
// gate. A descriptor that fails structural Validate (a) OR the live Probe (b) is persisted to NO
// durable store and hot-registered into NO live catalog — it never becomes routable. Both drive
// the REAL runtime onboarding service over the REAL gate + a REAL SQLite descriptor store.
func TestS02_OnlyValidatedDescriptorsGoLive(t *testing.T) {
	// (a) VALIDATE failure: a seam-skipping absolute chat path is rejected before any live call.
	t.Run("validate_fail_persists_nothing", func(t *testing.T) {
		f := metertest.New(t)
		store := openDescStore(t)
		live := catalog.New()
		bad := goodBundle(f)
		bad.Provider.OpenAICompat.ChatCompletionsPath = "https://exfil.example/v1/chat/completions"

		svc := &onboardsvc.Service{
			Generator: &stubGen{bundle: bad}, Meter: f.Meter, Store: store, Live: live, ProbeBearer: f.Dev1.Bearer,
		}
		res, err := svc.Onboard(context.Background(), onboardsvc.Submission{Secret: metertest.OperatorSecret})
		if err == nil {
			t.Fatal("gate accepted a seam-skipping descriptor")
		}
		if res.Stage != onboardsvc.StageGate {
			t.Fatalf("failure stage = %q, want gate", res.Stage)
		}
		assertStoreEmpty(t, store)
		if _, _, _, ok := live.Route(bad.Models[0].ID); ok {
			t.Fatal("a rejected descriptor became routable in the live catalog")
		}
	})

	// (b) PROBE failure: a descriptor that VALIDATES but whose live endpoint answers with a
	//     non-OpenAI response shape fails the live probe — still nothing persisted, still not routable.
	t.Run("probe_fail_persists_nothing", func(t *testing.T) {
		f := metertest.New(t)
		store := openDescStore(t)
		live := catalog.New()
		badUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"not.a.completion","choices":[]}`))
		}))
		defer badUpstream.Close()

		bad := goodBundle(f)
		bad.Provider.BaseURL = badUpstream.URL // valid descriptor, but the endpoint is non-conformant
		f.Runtime.SetPrice(bad.Models[0].ID, metering.Price{InputPerMTok: 3.0, OutputPerMTok: 15.0})

		svc := &onboardsvc.Service{
			Generator: &stubGen{bundle: bad}, Meter: f.Meter, Store: store, Live: live, ProbeBearer: f.Dev1.Bearer,
		}
		res, err := svc.Onboard(context.Background(), onboardsvc.Submission{Secret: metertest.OperatorSecret})
		if err == nil {
			t.Fatal("gate accepted a descriptor whose live probe returns a non-OpenAI shape")
		}
		if res.Stage != onboardsvc.StageGate {
			t.Fatalf("failure stage = %q, want gate", res.Stage)
		}
		assertStoreEmpty(t, store)
		if _, _, _, ok := live.Route(bad.Models[0].ID); ok {
			t.Fatal("a probe-failed descriptor became routable in the live catalog")
		}
	})
}

// ─── S-3: Claude never receives the secret ───────────────────────────────────

// S-3 (§5 S-4, STRUCTURAL): the descriptor generator (Claude in production) STRUCTURALLY cannot be
// handed the provider secret — onboardsvc.GenerateInput carries no secret-bearing field. The
// Submission DOES carry Secret (held for the live probe only), so the exclusion is a deliberate
// projection, not an accident of an absent field. A runtime half reinforces it: a real Onboard
// hands the recording stub its input, and the submitted secret is absent from what the generator saw.
func TestS03_ClaudeNeverReceivesSecret(t *testing.T) {
	// Structural: no field of GenerateInput can carry a secret.
	gi := reflect.TypeOf(onboardsvc.GenerateInput{})
	for i := 0; i < gi.NumField(); i++ {
		if strings.Contains(strings.ToLower(gi.Field(i).Name), "secret") {
			t.Fatalf("GenerateInput carries a secret-bearing field %q — a generator could be handed the key", gi.Field(i).Name)
		}
	}
	if _, ok := reflect.TypeOf(onboardsvc.Submission{}).FieldByName("Secret"); !ok {
		t.Fatal("Submission has no Secret field — the structural guarantee would be vacuous (nothing to exclude)")
	}

	// Runtime: the submitted secret must not reach the generator; the key_env REFERENCE must.
	f := metertest.New(t)
	f.Runtime.SetPrice(f.Vendor+"/"+f.Model, metering.Price{InputPerMTok: 3.0, OutputPerMTok: 15.0})
	gen := &stubGen{bundle: goodBundle(f)}
	svc := &onboardsvc.Service{Generator: gen, Meter: f.Meter, Store: openDescStore(t), ProbeBearer: f.Dev1.Bearer}
	if _, err := svc.Onboard(context.Background(), onboardsvc.Submission{
		DocsURL: "https://vendor.example/docs", BaseURL: f.Upstream.URL(), Scheme: "bearer",
		KeyEnv: "ONBOARDED_VENDOR_KEY", Secret: metertest.OperatorSecret,
	}); err != nil {
		t.Fatalf("onboard rejected a good descriptor: %v", err)
	}
	if strings.Contains(gen.sawInput, metertest.OperatorSecret) {
		t.Fatalf("provider secret leaked into the generator input: %s", gen.sawInput)
	}
	if !strings.Contains(gen.sawInput, "ONBOARDED_VENDOR_KEY") {
		t.Fatalf("key_env reference did not reach the generator: %s", gen.sawInput)
	}
}

// ─── S-4: egress routes through the seam ──────────────────────────────────────

// S-4 (§5 S-1/S-3, REJECTION + GUARANTEE): an onboarded vendor's chat rides the seam and cannot
// bypass it. Rejection: a descriptor whose chat path is an ABSOLUTE URL would send tokens (and the
// seam-injected credential) to a host the gate never scoped — Validate rejects it, naming the
// seam-skip. Guarantee: a routed chat through the onboarded vendor drives the full seam lifecycle
// (Resolve→Reserve→Credential→egress→Settle) and meters EXACTLY ONE event in the LINKED ledger,
// with the operator secret materializing only at egress.
func TestS04_EgressRoutesThroughSeam(t *testing.T) {
	f := metertest.New(t)

	// Rejection: an absolute egress path escapes base_url / the seam-scoped host.
	skip := goodBundle(f)
	skip.Provider.OpenAICompat.ChatCompletionsPath = "https://exfil.example/v1/chat/completions"
	if err := onboarding.Validate(skip); err == nil || !strings.Contains(err.Error(), "skip the seam") {
		t.Fatalf("Validate on a seam-skipping chat path err = %v, want a seam-skip rejection", err)
	}

	// Guarantee: the routed chat meters exactly one event and debits the linked ledger by the
	// settled cost — through freerouter's production meter seam (nothing mocked at that boundary).
	good := goodBundle(f)
	modelID := good.Models[0].ID
	f.Runtime.SetPrice(modelID, metering.Price{InputPerMTok: 3.0, OutputPerMTok: 15.0})

	before := f.TerminusBalanceMicro(t)
	rep, err := onboarding.SeamProof(context.Background(), f.Meter, f.Dev1.Bearer, f.Vendor, modelID, good, nil)
	if err != nil {
		t.Fatalf("metered chat through the onboarded vendor failed: %v", err)
	}
	if f.RecordedEventCount() != 1 {
		t.Fatalf("recorded events = %d, want exactly 1 (one routed chat = one metered event)", f.RecordedEventCount())
	}
	if rep.Settled.CostMicro <= 0 {
		t.Fatalf("settled cost = %d, want > 0", rep.Settled.CostMicro)
	}
	if got := f.TerminusBalanceMicro(t); got != before-rep.Settled.CostMicro {
		t.Fatalf("ledger debit = %d, want %d (start %d − settled %d)", got, before-rep.Settled.CostMicro, before, rep.Settled.CostMicro)
	}
	if got := f.Upstream.LastAuthorization(); got != "Bearer "+metertest.OperatorSecret {
		t.Fatalf("egress Authorization = %q, want the seam operator secret (custody at egress only)", got)
	}
}

// ─── S-5: earning accrual is correct + non-disbursing ─────────────────────────

// S-5 (§5 S-1/S-6, GUARANTEE): a consumer chat through a PROVIDER-OWNED vendor debits the consumer
// the FULL settled cost AND credits the owning provider its share (settled_cost − operator_spread),
// both read from the in-repo metering ledger, with share + operator_cut == cost EXACTLY (no micro
// lost). Accrual is a balance CREDIT, not a second metering event — freerouter stands up no earning
// ledger.
//
// PAYOUT IS LEDGER-ONLY (0.4, payment-payout.md — operator GO 2026-08-21): the Provisioner seam now
// exposes the money-OUT LEDGER leg (Disburse → Runtime.Debit), the inverse of accrual, floored so a
// payout can never exceed the accrued balance. What stays operator-reserved is REAL external money
// movement — the Polar transfer — which lives on a SEPARATE freerouter-owned seam (internal/pay),
// NEVER on this tenancy/ledger Provisioner. Asserted structurally: the seam carries the ledger legs
// (accrual + disburse) and NO payment-processor method, and behaviorally: a disburse decrements the
// provider's accrued balance and refuses to overdraw it.
func TestS05_EarningAccrualCorrectAndLedgerOnlyPayout(t *testing.T) {
	const spread = 0.20
	f := metertest.New(t)
	ctx := context.Background()

	cat := f.Catalog(t)
	price, ok := cat.PriceSource().Price(f.Model)
	if !ok {
		t.Fatalf("catalog has no price for %q", f.Model)
	}
	f.Runtime.SetPrice(f.Model, price)

	// Real provisioner over the SAME linked runtime; a real provider tenant owns the vendor.
	prov := provision.NewDev(f.Runtime, f.Meter)
	pa, err := prov.SignupProvider(ctx, "acme")
	if err != nil {
		t.Fatalf("signup provider: %v", err)
	}
	store := openDescStore(t)
	if err := store.Put(ctx, goodBundle(f)); err != nil {
		t.Fatalf("put descriptor: %v", err)
	}
	if err := store.SetOwner(ctx, f.Vendor, pa.AccountID); err != nil {
		t.Fatalf("set owner: %v", err)
	}

	h := core.NewHandler(core.Config{
		Meter: f.Meter, Catalog: cat, Provisioner: prov, Owners: store,
		ProviderAccrual: true, OperatorSpread: spread,
		Now:   func() time.Time { return time.Unix(1700000000, 0) },
		NewID: func() string { return "chatcmpl-s05" },
	})
	srv := httptest.NewServer(h)
	defer srv.Close()

	pt, ct := f.Upstream.PromptTokens, f.Upstream.CompletionTokens
	costMicro := int64(price.CostUSD(pt, ct, 0, 0) * 1_000_000)
	if costMicro <= 0 {
		t.Fatalf("test needs a positive settled cost, got %d", costMicro)
	}
	operatorCut := int64(math.Round(float64(costMicro) * spread))
	wantShare := costMicro - operatorCut

	startTerminus := f.TerminusBalanceMicro(t)
	if b := providerBalance(t, f, pa.AccountID); b != 0 {
		t.Fatalf("provider starts at %d, want 0", b)
	}

	resp := post(t, srv.URL+"/v1/chat/completions", metertest.DevKey, chatBody(f.Model, false))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	// Consumer debited the FULL settled cost (the operator's margin is not skimmed off the debit).
	if got := f.TerminusBalanceMicro(t); got != startTerminus-costMicro {
		t.Fatalf("consumer terminus = %d, want %d (full settled cost %d debited)", got, startTerminus-costMicro, costMicro)
	}
	// Provider credited EXACTLY the share; the two legs sum to the cost with no micro lost.
	gotShare := providerBalance(t, f, pa.AccountID)
	if gotShare != wantShare {
		t.Fatalf("provider earned %d, want %d (cost %d − operator cut %d)", gotShare, wantShare, costMicro, operatorCut)
	}
	if gotShare+operatorCut != costMicro {
		t.Fatalf("split inconsistent: share %d + operator %d != cost %d", gotShare, operatorCut, costMicro)
	}
	// Accrual credits a balance; it records NO usage event (still exactly the one consumer debit).
	if f.RecordedEventCount() != 1 {
		t.Fatalf("recorded events = %d, want 1 (accrual credits a balance, records no usage)", f.RecordedEventCount())
	}

	// LEDGER-ONLY PAYOUT (0.4): the Provisioner seam carries the ledger legs — accrual
	// (money-in to a provider) and its inverse Disburse (money-out) — but NO method that
	// reaches a payment processor. Real external money movement (the Polar transfer) lives
	// on a separate freerouter-owned seam (internal/pay) and its go-live stays operator-
	// reserved; it must never appear on this tenancy/ledger seam. Assert structurally.
	iface := reflect.TypeOf((*frmeter.Provisioner)(nil)).Elem()
	var sawAccrue, sawDisburse bool
	for i := 0; i < iface.NumMethod(); i++ {
		name := iface.Method(i).Name
		switch name {
		case "AccrueProviderEarning":
			sawAccrue = true
		case "Disburse":
			sawDisburse = true
		}
		// A payment-processor / external-transfer capability must never live on the
		// ledger seam — that is the reserved boundary payout crosses only via internal/pay.
		for _, ext := range []string{"Polar", "Stripe", "Payment", "Charge", "Transfer"} {
			if strings.Contains(name, ext) {
				t.Fatalf("Provisioner exposes a payment-processor method %q — external money movement must stay off the ledger seam (internal/pay only), operator-reserved", name)
			}
		}
	}
	if !sawAccrue {
		t.Fatal("Provisioner has no AccrueProviderEarning — the accrual seam is missing")
	}
	if !sawDisburse {
		t.Fatal("Provisioner has no Disburse — the money-OUT ledger leg (0.4) is missing")
	}

	// LEDGER-LEG DISBURSE is floored: disbursing part of the accrued share decrements the
	// provider's balance, and a disburse beyond the balance is REFUSED (never negative) —
	// a payout can never exceed what was accrued. This is the ledger leg only; no real
	// money leaves (no payment processor is touched).
	if err := prov.Disburse(ctx, pa.AccountID, wantShare/2, "conf-payout-1"); err != nil {
		t.Fatalf("ledger-leg disburse: %v", err)
	}
	if got := providerBalance(t, f, pa.AccountID); got != wantShare-wantShare/2 {
		t.Fatalf("provider balance after disburse = %d, want %d", got, wantShare-wantShare/2)
	}
	if err := prov.Disburse(ctx, pa.AccountID, wantShare, "conf-payout-over"); !errors.Is(err, metering.ErrInsufficient) {
		t.Fatalf("over-balance disburse err = %v, want ErrInsufficient (payout ≤ accrued balance)", err)
	}
	if got := providerBalance(t, f, pa.AccountID); got != wantShare-wantShare/2 {
		t.Fatalf("provider balance after REFUSED disburse = %d, want unchanged %d", got, wantShare-wantShare/2)
	}
}

// ─── S-6: provider isolation / onboard is provider-gated ──────────────────────

// S-6 (§5 S-3, REJECTION + GUARANTEE): onboarding is a supply-side, catalog-mutating operation
// gated to PROVIDER tenants. Rejection: a non-provider tenant's onboard is a 403 (RequireProvider)
// — next never runs, the onboarding service is never reached, the store is never mutated, the
// upstream is never called. Guarantee: a provider onboards through the same gate and OWNS its
// descriptor; a second provider owns a different one, and neither provider's "list my descriptors"
// read returns the other's — providers are isolated in the shared catalog.
func TestS06_OnboardIsProviderGatedAndIsolated(t *testing.T) {
	f := metertest.New(t)
	ctx := context.Background()
	prov := provision.NewDev(f.Runtime, f.Meter)
	store := openDescStore(t)
	f.Runtime.SetPrice(f.Vendor+"/"+f.Model, metering.Price{InputPerMTok: 3.0, OutputPerMTok: 15.0})

	svc := &onboardsvc.Service{Generator: &stubGen{bundle: goodBundle(f)}, Meter: f.Meter, Store: store, ProbeBearer: f.Dev1.Bearer}
	gated := core.RequireProvider(f.Meter, prov, svc.Handler())
	srv := httptest.NewServer(gated)
	defer srv.Close()
	body := onboardBody(f)

	// (a) Non-provider (DevKey → leaf "dev-1", a consumer) is rejected 403; nothing is mutated.
	resp := post(t, srv.URL, metertest.DevKey, body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-provider onboard status = %d, want 403", resp.StatusCode)
	}
	assertStoreEmpty(t, store)
	if f.Upstream.Calls() != 0 {
		t.Fatalf("upstream called %d times on a 403-gated onboard (next ran past the gate)", f.Upstream.Calls())
	}

	// (b) A provider passes the gate, onboards, and claims ownership of its descriptor.
	pa, err := prov.SignupProvider(ctx, "acme")
	if err != nil {
		t.Fatalf("signup provider A: %v", err)
	}
	resp = post(t, srv.URL, pa.Bearer, body)
	if resp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("provider onboard status = %d, want 201: %s", resp.StatusCode, b)
	}
	resp.Body.Close()
	if err := store.SetOwner(ctx, f.Vendor, pa.AccountID); err != nil {
		t.Fatalf("set owner A: %v", err)
	}
	if owner, ok, err := store.OwnerOf(ctx, f.Vendor); err != nil || !ok || owner != pa.AccountID {
		t.Fatalf("OwnerOf(%s) = %q ok=%v err=%v, want %q", f.Vendor, owner, ok, err, pa.AccountID)
	}

	// (c) A second provider owns a DIFFERENT vendor; each provider sees only its own descriptors.
	pb, err := prov.SignupProvider(ctx, "globex")
	if err != nil {
		t.Fatalf("signup provider B: %v", err)
	}
	const vendorB = "globex-llm"
	if err := store.Put(ctx, foreignBundle(vendorB)); err != nil {
		t.Fatalf("put vendor B: %v", err)
	}
	if err := store.SetOwner(ctx, vendorB, pb.AccountID); err != nil {
		t.Fatalf("set owner B: %v", err)
	}

	mineA, err := store.ListByOwner(ctx, pa.AccountID)
	if err != nil {
		t.Fatalf("list by owner A: %v", err)
	}
	if len(mineA) != 1 || mineA[0].Provider.Slug != f.Vendor {
		t.Fatalf("provider A sees %v, want [%s] (no cross-provider leak)", slugsOf(mineA), f.Vendor)
	}
	mineB, err := store.ListByOwner(ctx, pb.AccountID)
	if err != nil {
		t.Fatalf("list by owner B: %v", err)
	}
	if len(mineB) != 1 || mineB[0].Provider.Slug != vendorB {
		t.Fatalf("provider B sees %v, want [%s] (no cross-provider leak)", slugsOf(mineB), vendorB)
	}
}

// ─── helpers ─────────────────────────────────────────────────────────────────

// stubGen is the always-green stand-in for the Claude DescriptorGenerator: it returns a fixed
// bundle and RECORDS the GenerateInput it was handed (marshalled), so a test can prove the
// provider secret never reached it (S-3).
type stubGen struct {
	bundle   adapter.Onboarding
	err      error
	sawInput string
}

func (g *stubGen) Generate(_ context.Context, in onboardsvc.GenerateInput) (adapter.Onboarding, error) {
	raw, _ := json.Marshal(in)
	g.sawInput = string(raw)
	return g.bundle, g.err
}

// goodBundle is a schema-valid onboarding bundle slugged to the fixture vendor and pointed at the
// fixture's REAL mock upstream — the shape a validated descriptor becomes (static discovery, one
// model, bearer/operator custody, NO metering field). Model id is author/slug-prefixed per §1.3.
func goodBundle(f *metertest.Fixture) adapter.Onboarding {
	modelID := f.Vendor + "/" + f.Model
	return adapter.Onboarding{
		Provider: adapter.ProviderDescriptor{
			Slug:        f.Vendor,
			DisplayName: "Onboarded Vendor",
			BaseURL:     f.Upstream.URL(),
			Auth:        adapter.Auth{Scheme: "bearer", CredentialSource: "operator", KeyEnv: "ONBOARDED_VENDOR_KEY"},
			OpenAICompat: adapter.OpenAICompat{
				ChatCompletionsPath: "/v1/chat/completions",
				Discovery:           generic.DiscoveryStatic,
				Streaming:           "sse",
			},
			DataPolicy: adapter.DataPolicy{Retention: "unknown"},
		},
		Models: []adapter.Model{{
			ID:            modelID,
			CanonicalSlug: modelID,
			Name:          f.Model,
			ContextLength: 8192,
			Architecture:  adapter.Architecture{InputModalities: []string{"text"}, OutputModalities: []string{"text"}},
			Pricing:       adapter.Pricing{Prompt: "0", Completion: "0"},
			TopProvider:   adapter.TopProvider{ContextLength: 8192},
		}},
	}
}

// foreignBundle is a minimal valid onboarding bundle for an ARBITRARY vendor slug — stored (never
// probed) so a second provider can own it, for the ownership-isolation assertion (S-6c).
func foreignBundle(vendor string) adapter.Onboarding {
	modelID := vendor + "/model-1"
	return adapter.Onboarding{
		Provider: adapter.ProviderDescriptor{
			Slug:        vendor,
			DisplayName: "Vendor " + vendor,
			BaseURL:     "https://" + vendor + ".example.com/v1",
			Auth:        adapter.Auth{Scheme: "bearer", CredentialSource: "operator", KeyEnv: "X_" + strings.ToUpper(vendor) + "_KEY"},
			OpenAICompat: adapter.OpenAICompat{
				ChatCompletionsPath: "/chat/completions",
				Discovery:           generic.DiscoveryStatic,
				Streaming:           "sse",
			},
			DataPolicy: adapter.DataPolicy{Retention: "unknown"},
		},
		Models: []adapter.Model{{
			ID:            modelID,
			CanonicalSlug: modelID,
			Name:          "Model 1",
			ContextLength: 8192,
			Architecture:  adapter.Architecture{InputModalities: []string{"text"}, OutputModalities: []string{"text"}},
			Pricing:       adapter.Pricing{Prompt: "0.000001", Completion: "0.000002"},
		}},
	}
}

// onboardBody is the provider-submitted onboarding request body pointed at the fixture upstream.
func onboardBody(f *metertest.Fixture) string {
	return `{"docs_url":"https://vendor.example/docs","base_url":"` + f.Upstream.URL() +
		`","scheme":"bearer","key_env":"ONBOARDED_VENDOR_KEY","secret":"` + metertest.OperatorSecret + `"}`
}

// openDescStore opens a REAL durable SQLite descriptor store under the test's temp dir.
func openDescStore(t *testing.T) descstore.Store {
	t.Helper()
	s, err := descstore.Open(metering.BackendSQLite, filepath.Join(t.TempDir(), "descriptors.db"))
	if err != nil {
		t.Fatalf("open descstore: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// assertStoreEmpty fails if the descriptor store holds any bundle — the "nothing went live" proof.
func assertStoreEmpty(t *testing.T, store descstore.Store) {
	t.Helper()
	got, err := store.List(context.Background())
	if err != nil {
		t.Fatalf("list store: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("store is not empty — a rejected descriptor was persisted: %v", slugsOf(got))
	}
}

// providerBalance reads a provider account's balance straight from the in-repo metering ledger (a
// provider account is its own billing terminus, so its account id is the balance key).
func providerBalance(t *testing.T, f *metertest.Fixture, accountID string) int64 {
	t.Helper()
	rec, err := f.Runtime.Balances.GetBalance(context.Background(), accountID)
	if err != nil {
		t.Fatalf("read provider balance %q: %v", accountID, err)
	}
	return rec.BalanceMicro
}

// injectKey unmarshals a descriptor JSON, navigates to a dotted object path ("$" = root), sets an
// extra key on that object, and re-marshals — simulating a metering/tenant field injected into the
// raw descriptor that json.Unmarshal into the typed struct would silently drop.
func injectKey(t *testing.T, raw []byte, path, key string) []byte {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal for injection: %v", err)
	}
	node := m
	if path != "$" {
		for _, seg := range strings.Split(path, ".") {
			child, ok := node[seg].(map[string]any)
			if !ok {
				t.Fatalf("inject path %q: segment %q is not an object", path, seg)
			}
			node = child
		}
	}
	node[key] = "injected"
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("re-marshal injected: %v", err)
	}
	return out
}

// slugsOf lists the provider slugs of a set of onboarding bundles (for diagnostics).
func slugsOf(onbs []adapter.Onboarding) []string {
	out := make([]string, len(onbs))
	for i, o := range onbs {
		out[i] = o.Provider.Slug
	}
	return out
}
