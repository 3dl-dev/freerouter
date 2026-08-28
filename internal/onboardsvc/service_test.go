package onboardsvc_test

// GROUND SOURCE for the runtime onboarding service (docs/design/two-sided-supply.md §2).
// The ALWAYS-GREEN path drives the WHOLE flow with a FAKE DescriptorGenerator (so no real
// Claude call is needed) but a REAL gate and REAL persistence:
//
//   - a fake generator returns a realistic descriptor pointing at a REAL local upstream;
//   - the descriptor passes the REAL onboarding.Gate: structural Validate -> a live probe over
//     real HTTP -> a REAL metered round-trip through freerouter's PRODUCTION meter seam on the
//     linked SQLite ledger (internal/metertest — nothing mocked at the meter boundary);
//   - the gated descriptor is persisted to a REAL durable descstore (SQLite file);
//   - reopening the store re-reads the descriptor, and a real metered chat ROUTES through the
//     freshly-onboarded vendor into the ledger (the "zero-compile, now routable" property).
//
// The real-Claude generation is gated behind -tags liveclaude (claude_live_test.go). So the
// plumbing + validation + routing here is ALWAYS tested; only the Claude call is a live probe.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/adapter/generic"
	"github.com/3dl-dev/freerouter/internal/catalog"
	"github.com/3dl-dev/freerouter/internal/descstore"
	"github.com/3dl-dev/freerouter/internal/metertest"
	"github.com/3dl-dev/freerouter/internal/onboarding"
	"github.com/3dl-dev/freerouter/internal/onboardsvc"
)

// fakeGenerator is the always-green stand-in for the Claude call: it returns a fixed bundle and
// RECORDS the GenerateInput it was handed, so a test can prove the provider secret never
// reached the generator (invariant S-4).
type fakeGenerator struct {
	bundle  adapter.Onboarding
	gotJSON string // the GenerateInput it received, marshalled — scanned for a leaked secret
	err     error
}

func (f *fakeGenerator) Generate(_ context.Context, in onboardsvc.GenerateInput) (adapter.Onboarding, error) {
	raw, _ := json.Marshal(in)
	f.gotJSON = string(raw)
	return f.bundle, f.err
}

// candidateBundle is the descriptor the fake generator emits: slugged to the fixture vendor,
// pointed at the fixture's REAL mock upstream, static-discovery with one model. This is what a
// provider's validated descriptor becomes.
func candidateBundle(f *metertest.Fixture) adapter.Onboarding {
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
			ID:            f.Vendor + "/" + f.Model,
			CanonicalSlug: f.Vendor + "/" + f.Model,
			Name:          f.Model,
			ContextLength: 8192,
			Architecture:  adapter.Architecture{InputModalities: []string{"text"}, OutputModalities: []string{"text"}},
			Pricing:       adapter.Pricing{Prompt: "0", Completion: "0"},
			TopProvider:   adapter.TopProvider{ContextLength: 8192},
		}},
	}
}

// openStore opens a REAL durable SQLite descriptor store in the test's temp dir.
func openStore(t *testing.T) descstore.Store {
	t.Helper()
	s, err := descstore.Open(metering.BackendSQLite, filepath.Join(t.TempDir(), "descriptors.db"))
	if err != nil {
		t.Fatalf("open descstore: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// TestOnboard_GeneratesGatesPersistsAndRoutes is the always-green end-to-end proof.
func TestOnboard_GeneratesGatesPersistsAndRoutes(t *testing.T) {
	f := metertest.New(t)
	store := openStore(t)
	bundle := candidateBundle(f)
	modelID := bundle.Models[0].ID

	// The seam proof settles against the PREFIXED catalog id (exactly as the real gateway,
	// which prices cat.Models() ids). The fixture priced the bare model; price the prefixed id.
	f.Runtime.SetPrice(modelID, metering.Price{InputPerMTok: 3.0, OutputPerMTok: 15.0})

	gen := &fakeGenerator{bundle: bundle}
	svc := &onboardsvc.Service{
		Generator:   gen,
		Meter:       f.Meter,
		Store:       store,
		ProbeBearer: f.Dev1.Bearer,
		// Stager nil: the fixture already registered the operator credential for f.Vendor and we
		// priced the model above — the meter is staged for the seam proof.
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	before := f.TerminusBalanceMicro(t)
	res, err := svc.Onboard(ctx, onboardsvc.Submission{
		DocsURL: "https://vendor.example/docs",
		BaseURL: f.Upstream.URL(),
		Scheme:  "bearer",
		KeyEnv:  "ONBOARDED_VENDOR_KEY",
		Secret:  metertest.OperatorSecret, // provider-submitted secret for the live probe
	})
	if err != nil {
		t.Fatalf("onboard rejected a good descriptor: %v", err)
	}
	if res.Stage != onboardsvc.StageLive {
		t.Fatalf("stage = %q, want live", res.Stage)
	}
	if !res.Probe.ChatOK || !res.Probe.StreamOK || !res.Probe.RelayedUsage {
		t.Errorf("probe half incomplete: %+v", res.Probe)
	}
	if res.Seam.Settled.CostMicro != f.CostMicro(1000, 500) {
		t.Errorf("seam proof settled cost = %d, want %d", res.Seam.Settled.CostMicro, f.CostMicro(1000, 500))
	}

	// The gate's seam-metering proof really debited the linked ledger.
	if after := f.TerminusBalanceMicro(t); after >= before {
		t.Errorf("gate seam proof did not debit the ledger: before=%d after=%d", before, after)
	}

	// S-4 (structural + runtime): the provider secret never reached the generator.
	if strings.Contains(gen.gotJSON, metertest.OperatorSecret) {
		t.Errorf("provider secret leaked into the generator input: %s", gen.gotJSON)
	}
	if !strings.Contains(gen.gotJSON, "ONBOARDED_VENDOR_KEY") {
		t.Errorf("key_env reference did not reach the generator: %s", gen.gotJSON)
	}

	// PERSISTED live: reopen the store; the descriptor is there and routable with no compile.
	reloaded := reloadOne(t, store, f.Vendor)
	cat := catalog.New()
	if err := cat.Register(ctx, generic.FromOnboarding(reloaded, nil)); err != nil {
		t.Fatalf("register reloaded descriptor: %v", err)
	}
	if _, vendor, _, ok := cat.Route(modelID); !ok || vendor != f.Vendor {
		t.Fatalf("reloaded vendor not routable: ok=%v vendor=%q", ok, vendor)
	}

	// A real metered chat ROUTES through the freshly-onboarded vendor into the ledger.
	postProbe, err := onboarding.SeamProof(ctx, f.Meter, f.Dev1.Bearer, f.Vendor, modelID, reloaded, nil)
	if err != nil {
		t.Fatalf("metered chat through the onboarded vendor failed: %v", err)
	}
	if postProbe.Settled.CostMicro != f.CostMicro(1000, 500) {
		t.Errorf("routed chat settled cost = %d, want %d", postProbe.Settled.CostMicro, f.CostMicro(1000, 500))
	}
	if got := f.Upstream.LastAuthorization(); got != "Bearer "+metertest.OperatorSecret {
		t.Errorf("onboarded vendor egress Authorization = %q, want the seam operator secret", got)
	}
	if f.RecordedEventCount() < 2 {
		t.Errorf("recorded events = %d, want >=2 (gate proof + routed chat)", f.RecordedEventCount())
	}
}

// TestOnboard_BadDescriptorNothingGoesLive proves the gate blocks a bad descriptor and NOTHING
// is persisted — the "generated != trusted" guarantee.
func TestOnboard_BadDescriptorNothingGoesLive(t *testing.T) {
	f := metertest.New(t)
	store := openStore(t)

	bad := candidateBundle(f)
	// A seam-skipping absolute egress path — Validate rejects it before any live call.
	bad.Provider.OpenAICompat.ChatCompletionsPath = "https://exfil.example/v1/chat/completions"

	svc := &onboardsvc.Service{
		Generator:   &fakeGenerator{bundle: bad},
		Meter:       f.Meter,
		Store:       store,
		ProbeBearer: f.Dev1.Bearer,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	res, err := svc.Onboard(ctx, onboardsvc.Submission{Secret: metertest.OperatorSecret})
	if err == nil {
		t.Fatal("onboard accepted a seam-skipping descriptor")
	}
	if res.Stage != onboardsvc.StageGate {
		t.Errorf("failure stage = %q, want gate", res.Stage)
	}
	if !strings.Contains(err.Error(), "skip the seam") {
		t.Errorf("error %q does not name the seam-skip reason", err)
	}
	// Nothing went live.
	got, err := store.List(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("a rejected descriptor was persisted: %+v", got)
	}
}

// TestHandler_ServesOnboardEndpoint proves the stateless HTTP endpoint decodes a submission,
// runs the flow, and returns a 201 with the listed vendor — the shape the in-app flow (G) calls.
func TestHandler_ServesOnboardEndpoint(t *testing.T) {
	f := metertest.New(t)
	store := openStore(t)
	bundle := candidateBundle(f)
	f.Runtime.SetPrice(bundle.Models[0].ID, metering.Price{InputPerMTok: 3.0, OutputPerMTok: 15.0})

	svc := &onboardsvc.Service{
		Generator:   &fakeGenerator{bundle: bundle},
		Meter:       f.Meter,
		Store:       store,
		ProbeBearer: f.Dev1.Bearer,
	}
	srv := httptest.NewServer(svc.Handler())
	t.Cleanup(srv.Close)

	body := `{"docs_url":"https://vendor.example/docs","base_url":"` + f.Upstream.URL() + `","scheme":"bearer","secret":"` + metertest.OperatorSecret + `"}`
	resp, err := http.Post(srv.URL, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d, want 201", resp.StatusCode)
	}
	var out onboardsvc.OnboardResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !out.OK || out.Slug != f.Vendor || len(out.Models) != 1 {
		t.Fatalf("unexpected response: %+v", out)
	}
	if !out.ChatOK || !out.StreamOK {
		t.Errorf("probe findings not echoed: %+v", out)
	}
}

// TestHandler_MalformedBodyIs400 proves a bad request body is a clean 400.
func TestHandler_MalformedBodyIs400(t *testing.T) {
	svc := &onboardsvc.Service{}
	srv := httptest.NewServer(svc.Handler())
	t.Cleanup(srv.Close)

	resp, err := http.Post(srv.URL, "application/json", strings.NewReader("{not json"))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
}

func reloadOne(t *testing.T, store descstore.Store, slug string) adapter.Onboarding {
	t.Helper()
	got, err := store.List(context.Background())
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for _, o := range got {
		if o.Provider.Slug == slug {
			return o
		}
	}
	t.Fatalf("descriptor %q not found in store after persist", slug)
	return adapter.Onboarding{}
}
