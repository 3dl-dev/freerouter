// Package conformance is the EXECUTABLE CONFORMANCE GATE for the product↔meter
// contract (docs/design/contract.md §8, the C-* assertions). Each test is named
// TestCNN_* and maps to exactly one contract assertion; run the suite with
//
//	go test ./internal/conformance/...   (or: make conformance)
//
// to prove freerouter's LINKED, in-process meter (the in-repo metering/ library,
// driven behind internal/meter.Meter) satisfies the contract. This is the
// gate the metering library must keep passing: it exercises the REAL reserve→settle→
// record spine over the real in-memory stores via internal/metertest — nothing is
// mocked at the meter boundary; only the provider (upstream) is a stand-in.
//
// It is a GATE, not a demo: alongside the happy path it PROVES REJECTION of contract
// violations — unknown/absent key → 401, depleted sub-wallet → 402 with no metering
// leak, and that no read surface can exfiltrate a provider secret.
//
// # Coverage map (contract §8)
//
// Expressible against the linked meter and asserted here:
//
//	C-1  TestC01_ValidKeyResolvesToTenantNode
//	C-2  TestC02_InvalidOrAbsentKeyRejected401           (rejection gate)
//	C-3  TestC03_TwoKeysDebitTwoNestedSubWallets
//	C-5  TestC05_CompletedChatRecordsAttributedEvent
//	C-6  TestC06_FailedReserveGatesEgress                (rejection gate)
//	C-7  TestC07_DepletedSubWalletReturns402NoLeak       (rejection gate)
//	C-8  TestC08_ProviderSecretMaterializesOnlyAtEgress  (leak gate)
//	C-9  TestC09_PartialStreamSettlesDeliveredTokens
//	C-10 TestC10_OperatorRootCredentialIsNotBYOK
//	C-11 TestC11_BYOCredentialUpTreeWalkSiblingFallsBack
//	C-12 TestC12_NewVendorNeedsNoPerVendorMeterCode
//	C-13 TestC13_FinalUsageEqualsGenerationLookup        (seam half; SSE-framing half below)
//	C-14 TestC14_ReadsBackedByLinkedStoreNotLocalTable   (seam half; HTTP-shape half below)
//	C-15 TestC15_SeamExposesNoAggregationRead            (scope guard)
//	C-17 TestC17_ConsecutiveRequestsCarryNoSessionState  (cold-start half → serverless)
//	C-18 TestC18_StreamDeadlineBelowReservationTTL
//	C-19 TestC19_BYOSecretIsWriteOnlyFromTenantSide      (leak gate)
//
// # HTTP-surface halves (conformance_http_test.go, freerouter-753)
//
// The halves that need freerouter's REAL metered egress handler (un-stubbed by
// freerouter-ffa) drive core.NewHandler over the same linked meter via httptest:
//
//	C-6  TestC06_HTTP_DepletedTenantReturns402NoUnmeteredEgress
//	     TestC06_HTTP_ReserveFailureProducesNoCompletion   (Reserve-first, structural)
//	C-13 TestC13_HTTP_StreamFramingMirrorsOracleSettledUsage
//	C-14 TestC14_HTTP_GenerationAndCreditsOracleShape
//	C-16 TestC16_HTTP_FirstByteBeforeUpstreamFinalChunk    (incremental streaming)
//
// Deferred — need a surface this suite does not own (flagged, NOT skipped silently):
//
//	C-4  Sub-key /keys provisioning — DEFERRABLE per CONTRACT-AUTH-4 (not in 0.1; no
//	     seam method exists yet). Candidate item when /keys lands.
//	C-16 cold scaled-to-zero FC1 instance — the incremental-delivery half is asserted
//	     here against the real handler; proving it on a genuinely cold Azure FC1 instance
//	     is the serverless host lane's (needs a deployed function, not httptest).
package conformance_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/core"
	frmeter "github.com/3dl-dev/freerouter/internal/meter"
	"github.com/3dl-dev/freerouter/internal/metertest"
)

func chatReq() core.ChatCompletionRequest {
	return core.ChatCompletionRequest{
		Model:    metertest.DefaultModel,
		Messages: []core.ChatMessage{{Role: "user", Content: core.TextContent("hello nested metered world")}},
	}
}

// ─── Auth / tenancy (D3) ─────────────────────────────────────────────────────

// C-1: a request with a valid Bearer key succeeds; Meter.Resolve returns a
// TenantRef pointing at the nested node. freerouter keeps no key store of its own —
// Resolve is the in-repo metering library's sole resolver (CONTRACT-AUTH-1). The seam here
// aliases the metering library's types directly (internal/meter/seam.go); freerouter declares no
// key/tenant/session table type of its own to adjudicate the key.
func TestC01_ValidKeyResolvesToTenantNode(t *testing.T) {
	f := metertest.New(t)
	tenant, err := f.Meter.Resolve(context.Background(), metertest.DevKey)
	if err != nil {
		t.Fatalf("Resolve(valid key): %v", err)
	}
	if tenant.AccountID() != "dev-1" || tenant.ParentAccountID() != "team-a" {
		t.Fatalf("resolved node = %s/%s, want dev-1/team-a", tenant.AccountID(), tenant.ParentAccountID())
	}
}

// C-2 (REJECTION GATE): an invalid/absent key is rejected by the LINKED resolver
// with a 401-class error, surfaced unchanged — freerouter did not adjudicate it with
// any local table (CONTRACT-AUTH-2). Covers both a well-formed-but-unknown key and
// an absent (empty) key.
func TestC02_InvalidOrAbsentKeyRejected401(t *testing.T) {
	f := metertest.New(t)
	ctx := context.Background()
	for name, key := range map[string]string{
		"unknown":   "fr-sk-ffffffffffffffffffffffffffffffff",
		"absent":    "",
		"malformed": "not-a-forge-key",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := f.Meter.Resolve(ctx, key)
			if !errors.Is(err, metering.ErrUnauthorized) {
				t.Fatalf("Resolve(%s) err = %v, want ErrUnauthorized", name, err)
			}
			if s := metering.HTTPStatus(err); s != http.StatusUnauthorized {
				t.Fatalf("Resolve(%s) status = %d, want 401", name, s)
			}
		})
	}
}

// C-3: two keys resolving to two AccountIDs debit two DIFFERENT nested sub-wallets
// for the same request body, with no freerouter-side tenant record. The second
// subtree is provisioned through the linked stores (its own billing terminus), so
// the debits are observed as store deltas on distinct termini.
func TestC03_TwoKeysDebitTwoNestedSubWallets(t *testing.T) {
	f := metertest.New(t)
	ctx := context.Background()

	// Second independent nested subtree: op-root-2 (prepaid) → dev-2 (leaf key).
	const key2 = "fr-sk-22222222222222222222222222222222"
	const start2 = int64(4_000_000)
	if err := f.Runtime.SeedBillingRoot(ctx, "op-root-2", "sandbox", 0, start2); err != nil {
		t.Fatalf("seed root2: %v", err)
	}
	if err := f.Runtime.SeedChild(ctx, "dev-2", "op-root-2"); err != nil {
		t.Fatalf("seed dev-2: %v", err)
	}
	if err := f.Runtime.MintKey(ctx, key2, "dev-2", "op-root-2", metering.RoleTenant, 0, 0); err != nil {
		t.Fatalf("mint key2: %v", err)
	}

	start1 := f.TerminusBalanceMicro(t) // op-root
	base2, err := f.Runtime.Balances.GetBalance(ctx, "op-root-2")
	if err != nil {
		t.Fatalf("balance op-root-2: %v", err)
	}

	// Same body, two tenants.
	r1 := f.RunMeteredChat(t, metertest.DevKey, chatReq())
	r2 := f.RunMeteredChat(t, key2, chatReq())

	if r1.Settled.CostMicro != r2.Settled.CostMicro {
		t.Fatalf("same body settled differently: %d vs %d", r1.Settled.CostMicro, r2.Settled.CostMicro)
	}
	cost := r1.Settled.CostMicro

	// Each terminus debited by its own tenant's cost; the other stays untouched.
	if got := f.TerminusBalanceMicro(t); got != start1-cost {
		t.Fatalf("op-root balance = %d, want %d (only dev-1's debit)", got, start1-cost)
	}
	after2, err := f.Runtime.Balances.GetBalance(ctx, "op-root-2")
	if err != nil {
		t.Fatalf("balance op-root-2 after: %v", err)
	}
	if after2.BalanceMicro != base2.BalanceMicro-cost {
		t.Fatalf("op-root-2 balance = %d, want %d (only dev-2's debit)", after2.BalanceMicro, base2.BalanceMicro-cost)
	}

	// Attribution: each recorded generation names its own leaf account.
	if g := f.Generation(t, r1.Tenant, r1.Settled.GenerationID); g.AccountID != "dev-1" {
		t.Fatalf("gen1 account = %q, want dev-1", g.AccountID)
	}
	if g := f.Generation(t, r2.Tenant, r2.Settled.GenerationID); g.AccountID != "dev-2" {
		t.Fatalf("gen2 account = %q, want dev-2", g.AccountID)
	}
}

// ─── Metered egress / un-bypassability (D1) ──────────────────────────────────

// C-5: for a completed chat, a usage event is recorded in the LINKED store,
// attributed to the request's AccountID, and its token/cost counts equal the
// response usage block (the same number the provider reported).
func TestC05_CompletedChatRecordsAttributedEvent(t *testing.T) {
	f := metertest.New(t)
	r := f.RunMeteredChat(t, metertest.DevKey, chatReq())

	if f.RecordedEventCount() != 1 {
		t.Fatalf("recorded events = %d, want 1", f.RecordedEventCount())
	}
	ev := f.Runtime.Recorder.Events()[0]
	if ev.AccountID != "dev-1" {
		t.Fatalf("event account = %q, want dev-1", ev.AccountID)
	}
	// Recorded tokens equal the provider's response usage block (same number).
	if ev.InputTokens != r.Response.Usage.PromptTokens || ev.OutputTokens != r.Response.Usage.CompletionTokens {
		t.Fatalf("event tokens = %d/%d, want %d/%d (response usage)",
			ev.InputTokens, ev.OutputTokens, r.Response.Usage.PromptTokens, r.Response.Usage.CompletionTokens)
	}
	if ev.CostUSD != r.Settled.CostUSD {
		t.Fatalf("event cost = %v, want %v (settled)", ev.CostUSD, r.Settled.CostUSD)
	}
}

// C-6 (REJECTION GATE): the egress lifecycle gates token egress on Reserve. With the
// sub-wallet depleted, Reserve fails BEFORE any credential materializes or any
// provider stream opens — no upstream call, no Settle, no recorded event. This is the
// seam-level proof of CONTRACT-SEAM-2 ("Reserve → provider stream → Settle|Release,
// in the data path"). The HTTP-handler-structural half (a Reserve-failing double
// yields no completion from freerouter's egress handler) lands with the routing lane
// once that handler is un-stubbed.
func TestC06_FailedReserveGatesEgress(t *testing.T) {
	f := metertest.New(t, metertest.WithRootBalanceMicro(100)) // $0.0001, below any estimate
	ctx := context.Background()

	tenant, err := f.Meter.Resolve(ctx, metertest.DevKey)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	est, err := f.Meter.EstimateMicro(ctx, tenant, f.Model, 1000)
	if err != nil {
		t.Fatalf("EstimateMicro: %v", err)
	}

	// Egress order: Reserve MUST succeed before Credential/upstream. It does not.
	if _, err := f.Meter.Reserve(ctx, tenant, est); !errors.Is(err, metering.ErrInsufficient) {
		t.Fatalf("Reserve on depleted wallet err = %v, want ErrInsufficient", err)
	}
	// Because Reserve gated the path, nothing downstream ran.
	if f.Upstream.Calls() != 0 {
		t.Fatalf("upstream calls = %d, want 0 (egress gated by Reserve)", f.Upstream.Calls())
	}
	if f.RecordedEventCount() != 0 {
		t.Fatalf("recorded events = %d, want 0 (no tokens metered)", f.RecordedEventCount())
	}
}

// C-7 (REJECTION GATE): with the tenant sub-wallet below the reservation, Reserve
// returns the oracle 402; no tokens stream, the sub-wallet is untouched, and no
// event is recorded (no metering leak).
func TestC07_DepletedSubWalletReturns402NoLeak(t *testing.T) {
	f := metertest.New(t, metertest.WithRootBalanceMicro(100))
	ctx := context.Background()

	tenant, err := f.Meter.Resolve(ctx, metertest.DevKey)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	est, err := f.Meter.EstimateMicro(ctx, tenant, f.Model, 1000)
	if err != nil {
		t.Fatalf("EstimateMicro: %v", err)
	}
	_, err = f.Meter.Reserve(ctx, tenant, est)
	if !errors.Is(err, metering.ErrInsufficient) {
		t.Fatalf("Reserve err = %v, want ErrInsufficient", err)
	}
	if s := metering.HTTPStatus(err); s != http.StatusPaymentRequired {
		t.Fatalf("status = %d, want 402", s)
	}
	if bal := f.TerminusBalanceMicro(t); bal != 100 {
		t.Fatalf("balance after failed Reserve = %d, want 100 (untouched)", bal)
	}
	if f.RecordedEventCount() != 0 {
		t.Fatalf("recorded events = %d, want 0 (no leak)", f.RecordedEventCount())
	}
}

// C-8 (LEAK GATE): the leaf holds no provider secret. The only place the operator
// secret materializes is inside the Credential call, at egress — it rides out to the
// provider (asserted via the mock upstream's Authorization header) and appears in NO
// tenant-facing read (TenantRef, Balance, Generation).
func TestC08_ProviderSecretMaterializesOnlyAtEgress(t *testing.T) {
	f := metertest.New(t)
	r := f.RunMeteredChat(t, metertest.DevKey, chatReq())

	// It DID materialize at egress: the mock provider saw the operator credential.
	if got := f.Upstream.LastAuthorization(); got != "Bearer "+metertest.OperatorSecret {
		t.Fatalf("upstream Authorization = %q, want operator bearer (secret at egress)", got)
	}
	// And it appears in NO tenant-facing read surface.
	assertSecretAbsent(t, "TenantRef", map[string]string{"account": r.Tenant.AccountID(), "parent": r.Tenant.ParentAccountID()}, metertest.OperatorSecret)
	assertSecretAbsent(t, "Balance", f.Balance(t, r.Tenant), metertest.OperatorSecret)
	assertSecretAbsent(t, "Generation", f.Generation(t, r.Tenant, r.Settled.GenerationID), metertest.OperatorSecret)
}

// C-9: a partial/aborted stream still produces a Settle for the tokens delivered —
// the recorded event and the sub-wallet debit reflect the partial usage, not the
// (larger) reservation, which is refunded down to actual.
func TestC09_PartialStreamSettlesDeliveredTokens(t *testing.T) {
	f := metertest.New(t)
	ctx := context.Background()
	const start = metertest.DefaultRootBalanceMicro

	tenant, err := f.Meter.Resolve(ctx, metertest.DevKey)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	// Reserve sized for a large request…
	est, err := f.Meter.EstimateMicro(ctx, tenant, f.Model, 5000)
	if err != nil {
		t.Fatalf("EstimateMicro: %v", err)
	}
	res, err := f.Meter.Reserve(ctx, tenant, est)
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	// …but the stream aborts early: only 120 in / 30 out delivered.
	const inTok, outTok = 120, 30
	settled, err := f.Meter.Settle(ctx, res, metering.Usage{
		InputTokens: inTok, OutputTokens: outTok, ModelID: f.Model, Vendor: f.Vendor,
	})
	if err != nil {
		t.Fatalf("Settle: %v", err)
	}
	wantCost := f.CostMicro(inTok, outTok)
	if settled.CostMicro != wantCost {
		t.Fatalf("settled cost = %d, want %d (delivered tokens only)", settled.CostMicro, wantCost)
	}
	// Debit reflects the partial actual (estimate delta refunded).
	if bal := f.TerminusBalanceMicro(t); bal != start-wantCost {
		t.Fatalf("balance = %d, want %d (partial actual, overestimate refunded)", bal, start-wantCost)
	}
	ev := f.Runtime.Recorder.Events()[0]
	if ev.InputTokens != inTok || ev.OutputTokens != outTok {
		t.Fatalf("recorded partial = %d/%d, want %d/%d", ev.InputTokens, ev.OutputTokens, inTok, outTok)
	}
}

// ─── Credential custody (D2) ─────────────────────────────────────────────────

// C-10: with only an operator-root credential registered for vendor V, a leaf
// tenant's call resolves the operator key via Credential and settles is_byok=false.
func TestC10_OperatorRootCredentialIsNotBYOK(t *testing.T) {
	f := metertest.New(t)
	ctx := context.Background()
	tenant, err := f.Meter.Resolve(ctx, metertest.DevKey)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	cred, err := f.Meter.Credential(ctx, tenant, f.Vendor)
	if err != nil {
		t.Fatalf("Credential: %v", err)
	}
	if cred.Secret != metertest.OperatorSecret || cred.IsBYOK {
		t.Fatalf("Credential = %+v, want operator secret, is_byok=false", cred)
	}
	r := f.RunMeteredChat(t, metertest.DevKey, chatReq())
	if r.Settled.IsBYOK {
		t.Fatalf("settled is_byok = true, want false (operator-root custody)")
	}
}

// C-11: with a BYO credential registered to tenant T for vendor V, T's call uses the
// BYO credential and reports is_byok=true; a SIBLING tenant without BYO still
// resolves operator-root via the same up-the-tree walk (CONTRACT-CRED-4).
func TestC11_BYOCredentialUpTreeWalkSiblingFallsBack(t *testing.T) {
	const byoSecret = "sk-dev1-byo"
	f := metertest.New(t, metertest.WithBYO("dev-1", byoSecret))
	ctx := context.Background()

	// Sibling leaf under the same parent (team-a), no BYO of its own.
	const siblingKey = "fr-sk-33333333333333333333333333333333"
	if err := f.Runtime.SeedChild(ctx, "dev-sib", "team-a"); err != nil {
		t.Fatalf("seed sibling: %v", err)
	}
	if err := f.Runtime.MintKey(ctx, siblingKey, "dev-sib", "team-a", metering.RoleTenant, 0, 0); err != nil {
		t.Fatalf("mint sibling key: %v", err)
	}

	// dev-1: BYO custody.
	dev1, _ := f.Meter.Resolve(ctx, metertest.DevKey)
	c1, err := f.Meter.Credential(ctx, dev1, f.Vendor)
	if err != nil {
		t.Fatalf("Credential(dev-1): %v", err)
	}
	if c1.Secret != byoSecret || !c1.IsBYOK {
		t.Fatalf("dev-1 Credential = %+v, want BYO secret, is_byok=true", c1)
	}

	// sibling: operator-root fallback via the same up-tree walk.
	sib, _ := f.Meter.Resolve(ctx, siblingKey)
	c2, err := f.Meter.Credential(ctx, sib, f.Vendor)
	if err != nil {
		t.Fatalf("Credential(sibling): %v", err)
	}
	if c2.Secret != metertest.OperatorSecret || c2.IsBYOK {
		t.Fatalf("sibling Credential = %+v, want operator secret, is_byok=false", c2)
	}
}

// C-12: onboarding a new vendor is a credential-register operation the linked library
// carries as DATA — the meter has no per-vendor code. Registering an operator
// credential for an arbitrary new vendor makes Credential resolve it with no code
// change. (The freerouter-catalog/adapter half — that catalog-add and
// credential-register are orthogonal — is the routing lane's; asserted there.)
func TestC12_NewVendorNeedsNoPerVendorMeterCode(t *testing.T) {
	f := metertest.New(t)
	ctx := context.Background()
	const newVendor, newSecret = "acme-llm", "sk-acme-operator"
	f.Runtime.SetOperatorCredential(newVendor, newSecret)

	tenant, err := f.Meter.Resolve(ctx, metertest.DevKey)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	cred, err := f.Meter.Credential(ctx, tenant, newVendor)
	if err != nil {
		t.Fatalf("Credential(new vendor): %v", err)
	}
	if cred.Secret != newSecret || cred.IsBYOK {
		t.Fatalf("Credential(%s) = %+v, want operator secret, is_byok=false", newVendor, cred)
	}
}

// ─── Usage + streaming surface (D4) ──────────────────────────────────────────

// C-13 (seam half): the settled usage for a completion equals Meter.Generation(id)
// for that id, and both equal the provider's response usage block — the final usage
// chunk carries the seam's authoritative settled numbers (CONTRACT-EGRESS-3). The
// OpenAI SSE-framing half (data: chunks ending in [DONE]) needs the metered egress
// handler and lands with the routing lane.
func TestC13_FinalUsageEqualsGenerationLookup(t *testing.T) {
	f := metertest.New(t)
	r := f.RunMeteredChat(t, metertest.DevKey, chatReq())

	gen := f.Generation(t, r.Tenant, r.Settled.GenerationID)
	if gen.InputTokens != r.Settled.InputTokens || gen.OutputTokens != r.Settled.OutputTokens {
		t.Fatalf("Generation tokens = %d/%d, want settled %d/%d",
			gen.InputTokens, gen.OutputTokens, r.Settled.InputTokens, r.Settled.OutputTokens)
	}
	if gen.CostUSD != r.Settled.CostUSD {
		t.Fatalf("Generation cost = %v, want settled %v", gen.CostUSD, r.Settled.CostUSD)
	}
	if gen.InputTokens != r.Response.Usage.PromptTokens || gen.OutputTokens != r.Response.Usage.CompletionTokens {
		t.Fatalf("Generation tokens = %d/%d, want response %d/%d",
			gen.InputTokens, gen.OutputTokens, r.Response.Usage.PromptTokens, r.Response.Usage.CompletionTokens)
	}
}

// C-14 (seam half): the read surface is backed by the LINKED store, not a
// freerouter-local table — Balance/Generation values change ONLY when the linked
// store changes (a metered chat), and a repeated read with no activity is stable.
// The GET /generation + GET /credits JSON-shape half is the routing lane's.
func TestC14_ReadsBackedByLinkedStoreNotLocalTable(t *testing.T) {
	f := metertest.New(t)
	ctx := context.Background()
	const start = metertest.DefaultRootBalanceMicro

	tenant, err := f.Meter.Resolve(ctx, metertest.DevKey)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	// Read is stable with no activity (no local counter drifting).
	if a, b := f.Balance(t, tenant).BalanceMicro, f.Balance(t, tenant).BalanceMicro; a != b || a != start {
		t.Fatalf("idle Balance drifted: %d then %d (want stable %d)", a, b, start)
	}
	// A metered chat moves the store; the seam read reflects exactly that.
	r := f.RunMeteredChat(t, metertest.DevKey, chatReq())
	if got := f.Balance(t, tenant).BalanceMicro; got != start-r.Settled.CostMicro {
		t.Fatalf("Balance after chat = %d, want %d (linked store debit)", got, start-r.Settled.CostMicro)
	}
	// Generation reads the just-recorded event out of the same store.
	if g := f.Generation(t, tenant, r.Settled.GenerationID); g.GenerationID != r.Settled.GenerationID {
		t.Fatalf("Generation id = %q, want %q", g.GenerationID, r.Settled.GenerationID)
	}
}

// C-15 (SCOPE GUARD, evolved for 0.2): the seam's history surface is exactly ONE list
// read — Usage — added for the 0.2 activity dashboard (freerouter-20b, CONTRACT-USAGE-3),
// alongside the two 0.1 point reads Balance + Generation. Asserted structurally against the
// Meter interface method set so FURTHER scope creep (a rollup/Aggregate/per-model-spend read,
// which stays the meter's) still fails the gate: the set must match EXACTLY. The 0.1 guard was
// "no aggregation read at all"; 0.2 admits the single sanctioned per-tenant generation LIST
// and nothing more.
func TestC15_SeamExposesOnlySanctionedHistoryRead(t *testing.T) {
	want := map[string]bool{
		"Resolve": true, "EstimateMicro": true, "Reserve": true, "Settle": true,
		"Release": true, "Credential": true, "Balance": true, "Generation": true,
		"Usage": true,
	}
	iface := reflect.TypeOf((*frmeter.Meter)(nil)).Elem()
	got := map[string]bool{}
	for i := 0; i < iface.NumMethod(); i++ {
		got[iface.Method(i).Name] = true
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("seam method set = %v, want exactly %v (0.2 adds exactly the Usage list read — no rollup/aggregate)", keys(got), keys(want))
	}
}

// ─── Serverless / stateless (D5) ─────────────────────────────────────────────

// C-17 (stateless half): two consecutive requests each Resolve fresh and settle
// independently — the meter carries NO per-request session state between them; debits
// accumulate in the externalized store, not in freerouter memory. The cold
// scaled-to-zero-instance half is the serverless host's to prove.
func TestC17_ConsecutiveRequestsCarryNoSessionState(t *testing.T) {
	f := metertest.New(t)
	const start = metertest.DefaultRootBalanceMicro

	r1 := f.RunMeteredChat(t, metertest.DevKey, chatReq()) // fresh Resolve inside
	r2 := f.RunMeteredChat(t, metertest.DevKey, chatReq()) // fresh Resolve inside

	if f.RecordedEventCount() != 2 {
		t.Fatalf("recorded events = %d, want 2 (both requests metered)", f.RecordedEventCount())
	}
	if r1.Settled.GenerationID == r2.Settled.GenerationID {
		t.Fatalf("two requests shared a generation id %q (state leaked across requests)", r1.Settled.GenerationID)
	}
	if bal := f.TerminusBalanceMicro(t); bal != start-r1.Settled.CostMicro-r2.Settled.CostMicro {
		t.Fatalf("balance = %d, want %d (cumulative debit in the store)", bal, start-r1.Settled.CostMicro-r2.Settled.CostMicro)
	}
}

// C-18: freerouter's configured streaming deadline is strictly below the LINKED
// library's reservation TTL (CONTRACT-EGRESS-4) — read from the metering library itself, not a
// copied constant — so the in-process reconciler cannot refund an in-flight stream.
// freerouter declares no TTL/reconciler of its own; ReservationTTL() delegates to
// metering.
func TestC18_StreamDeadlineBelowReservationTTL(t *testing.T) {
	ttl := frmeter.ReservationTTL()
	if ttl <= 0 {
		t.Fatalf("linked ReservationTTL = %v, want > 0", ttl)
	}
	if ttl != metering.ReservationTTL() {
		t.Fatalf("freerouter ReservationTTL %v != linked meterlib %v (must delegate, not copy)", ttl, metering.ReservationTTL())
	}
	if frmeter.StreamMaxDuration >= ttl {
		t.Fatalf("StreamMaxDuration %v must be < linked ReservationTTL %v (CONTRACT-EGRESS-4)", frmeter.StreamMaxDuration, ttl)
	}
}

// C-19 (LEAK GATE): a tenant that registered a BYO credential cannot read it back.
// The secret is write-only from the tenant's side and resolvable ONLY inside
// Credential at egress — no seam read (Balance, Generation) returns it.
func TestC19_BYOSecretIsWriteOnlyFromTenantSide(t *testing.T) {
	const byoSecret = "sk-dev1-byo-writeonly"
	f := metertest.New(t, metertest.WithBYO("dev-1", byoSecret))

	r := f.RunMeteredChat(t, metertest.DevKey, chatReq())
	if !r.Settled.IsBYOK {
		t.Fatalf("settled is_byok = false, want true (BYO custody)")
	}
	// The egress credential IS the BYO secret (the only place it surfaces).
	if r.Credential.Secret != byoSecret {
		t.Fatalf("egress Credential = %q, want BYO secret", r.Credential.Secret)
	}
	// No read surface leaks it.
	assertSecretAbsent(t, "Balance", f.Balance(t, r.Tenant), byoSecret)
	assertSecretAbsent(t, "Generation", f.Generation(t, r.Tenant, r.Settled.GenerationID), byoSecret)
	assertSecretAbsent(t, "SettledUsage", r.Settled, byoSecret)
}

// ─── helpers ─────────────────────────────────────────────────────────────────

// assertSecretAbsent fails if secret appears anywhere in v's JSON encoding — a
// robust proof that a read/return surface does not carry a provider secret.
func assertSecretAbsent(t *testing.T, surface string, v any, secret string) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %s: %v", surface, err)
	}
	if strings.Contains(string(b), secret) {
		t.Fatalf("%s leaked the provider secret: %s", surface, b)
	}
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
