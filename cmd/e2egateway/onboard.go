package main

// onboard.go extends the browser-e2e harness with the RUNTIME provider-self-onboarding
// endpoint (POST /api/v1/providers/onboard) for the 0.3 GATE demo (freerouter-df8). It
// drives the REAL onboarding service, gate, and durable descriptor store — nothing here
// reimplements them. Only two things are stand-ins, exactly as the always-green
// onboardsvc test (internal/onboardsvc/service_test.go) establishes:
//
//   1. the descriptor GENERATOR — a deterministic fakeGenerator that returns a valid
//      ProviderDescriptor for the submitted vendor (so the browser flow needs NO Claude
//      key; the real-Claude generator is the operator-gated item freerouter-f28), and
//   2. the vendor UPSTREAM — a second local mockVendor (newMockVendorWith) the generated
//      descriptor points at, standing in for the vendor a real provider would run.
//
// Everything between is real: the provider-submitted secret is registered to the seam's
// custody by the gate's stager, the descriptor passes the REAL onboarding.Gate (structural
// Validate → live probe over real HTTP → a REAL seam-metering proof debiting a funded probe
// tenant on the linked SQLite ledger), and only a gated descriptor is PERSISTED to the real
// durable descstore. A descriptor goes live ONLY after passing the gate.
//
// One harness-only affordance makes the demo a single browser session: in production a
// runtime-onboarded vendor becomes routable at the NEXT cold start (the catalog is read-only
// after boot, gateway.go loadDurableDescriptors). Here, on a successful onboard, the harness
// re-reads the descriptor store and registers the new descriptor into the SAME live
// *catalog.Catalog the gateway routes against, so the consumer chat that immediately follows
// routes through the freshly self-listed vendor in-process. This mirrors exactly what a cold
// restart would load; it is not a second code path for onboarding.

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/adapter/generic"
	"github.com/3dl-dev/freerouter/internal/catalog"
	"github.com/3dl-dev/freerouter/internal/descstore"
	"github.com/3dl-dev/freerouter/internal/onboardsvc"
	"github.com/3dl-dev/freerouter/internal/provision"
)

// providerKey is the well-formed freerouter Bearer key (fr-sk- + 32 hex) minted onto the
// PROVIDER-flagged tenant (provider-acme-e2e). The browser signs in with it to reach the
// in-app onboarding form as a provider (two-sided-supply §4.2 step 1).
const providerKey = "fr-sk-11111111111111111111111111111111"

// providerAccountID is the provider-flagged metering-library account (namespace-marked per
// provision.ProviderAccountPrefix) the browser onboards from. It is its OWN billing
// terminus so its presence never perturbs the pre-seeded op-root wallet the other e2e
// specs assert against.
const providerAccountID = provision.ProviderAccountPrefix + "-acme-e2e"

// The freshly self-onboarded vendor's identity (the SECOND mock upstream): a distinct slug
// from the pre-seeded groq vendor, so a chat routing through it proves the runtime onboard,
// not the boot-time catalog.
const (
	selfOnboardSlug      = "acme"
	selfOnboardModelBare = "acme-fast-1"
	selfOnboardModelID   = selfOnboardSlug + "/" + selfOnboardModelBare
	selfOnboardReply     = "pong from the self-onboarded acme vendor"
	// selfOnboardKeyEnv is the env-var REFERENCE the descriptor stores for the operator
	// credential (never the secret itself — that rides the seam).
	selfOnboardKeyEnv = "ACME_KEY"
)

// selfOnboardPricing is the operator's LIST PRICE for the self-onboarded model, expressed as
// oracle §1.3 per-token decimal strings: $1/MTok prompt, $2/MTok completion. The gate's
// stager converts it to the linked meter's per-MTok rate (catalog.ListPriceToMeterPrice), so
// the seam settles every completion against it — freerouter computes no price. With the mock's
// 10 prompt + 5 completion tokens the settled cost is a clean $0.000020.
var selfOnboardPricing = adapter.Pricing{Prompt: "0.000001", Completion: "0.000002"}

// fakeGenerator is the deterministic stand-in for the Claude descriptor generator (the same
// role fakeGenerator plays in internal/onboardsvc/service_test.go). It returns a VALID
// ProviderDescriptor for the self-onboarded vendor, pointed at the second mock upstream —
// regardless of the (untrusted) submitted surface, exactly as the test's candidateBundle
// ignores the submission and points at the fixture upstream. It never receives the provider
// secret (GenerateInput carries no secret field, invariant S-4).
type fakeGenerator struct {
	upstreamURL string
}

func (g fakeGenerator) Generate(_ context.Context, _ onboardsvc.GenerateInput) (adapter.Onboarding, error) {
	return adapter.Onboarding{
		Provider: adapter.ProviderDescriptor{
			Slug:        selfOnboardSlug,
			DisplayName: "Acme Inference (self-onboarded)",
			BaseURL:     g.upstreamURL,
			Auth:        adapter.Auth{Scheme: "bearer", CredentialSource: "operator", KeyEnv: selfOnboardKeyEnv},
			OpenAICompat: adapter.OpenAICompat{
				ChatCompletionsPath: "/chat/completions",
				Discovery:           generic.DiscoveryStatic,
				Streaming:           "sse",
			},
			DataPolicy: adapter.DataPolicy{Retention: "unknown"},
		},
		Models: []adapter.Model{{
			ID:            selfOnboardModelID,
			CanonicalSlug: selfOnboardModelID,
			Name:          selfOnboardModelBare,
			ContextLength: 8192,
			Architecture:  adapter.Architecture{InputModalities: []string{"text"}, OutputModalities: []string{"text"}},
			Pricing:       selfOnboardPricing,
			TopProvider:   adapter.TopProvider{ContextLength: 8192},
		}},
	}, nil
}

// harnessStager is the production-shaped GateStager (identical to gateway.go's runtimeStager):
// it stages the LIVE meter for a candidate's seam-metering proof by registering the
// provider-submitted credential under the vendor slug and pricing the probe model — both
// calls on the in-repo *metering.Runtime. freerouter stages no metering of its own.
type harnessStager struct{ rt *metering.Runtime }

func (s harnessStager) StageProbe(vendor, secret, modelID string, listPrice adapter.Pricing) {
	s.rt.SetOperatorCredential(vendor, secret)
	s.rt.SetPrice(modelID, catalog.ListPriceToMeterPrice(listPrice))
}

// seedProviderTenant provisions the PROVIDER-flagged tenant the browser signs in as, with a
// deterministic key. It is its own billing terminus (SeedBillingRoot), nested for display
// under the operator root — the same shape SignupProvider mints, but with a fixed key so the
// e2e can sign in. freerouter stands up no provider table; the marker is the account
// namespace (provision.ProviderAccountPrefix).
func seedProviderTenant(ctx context.Context, d *metering.Runtime) error {
	if err := d.SeedBillingRoot(ctx, providerAccountID, "sandbox", 0, 0); err != nil {
		return fmt.Errorf("seed provider tenant: %w", err)
	}
	if err := d.MintKey(ctx, providerKey, providerAccountID, "op-root", metering.RoleTenant, 0, 0); err != nil {
		return fmt.Errorf("mint provider key: %w", err)
	}
	return nil
}

// buildOnboardHandler stands up the REAL onboarding service over the harness's linked meter
// and a durable SQLite descriptor store, and returns an HTTP handler for
// POST /api/v1/providers/onboard. On a successful onboard it re-registers the newly persisted
// descriptor into the live catalog (the cold-start load, run in-process) so the immediately
// following consumer chat routes through the freshly self-listed vendor.
func buildOnboardHandler(ctx context.Context, d *metering.Runtime, prov *provision.DevProvisioner, cat *catalog.Catalog, upstreamURL, storeDir string) (http.HandlerFunc, descstore.Store, error) {
	// The REAL durable descriptor store — a gated descriptor is persisted here and is what a
	// cold start would load. SQLite in the harness's temp dir, held open for the process.
	store, err := descstore.Open(metering.BackendSQLite, filepath.Join(storeDir, "descriptors.db"))
	if err != nil {
		return nil, nil, fmt.Errorf("open descriptor store: %w", err)
	}

	// Mint + fund a dedicated PROBE tenant: the gate's seam-metering proof settles its one
	// metered round-trip against this tenant's sub-wallet (TEST funds), so the proof exercises
	// the REAL reserve→settle→record spine without charging any consumer or the operator root.
	probeBearer, err := newProbeTenant(ctx, d, prov)
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}

	svc := &onboardsvc.Service{
		Generator:   fakeGenerator{upstreamURL: upstreamURL},
		Meter:       d.Meter,
		Store:       store,
		Stager:      harnessStager{rt: d},
		ProbeBearer: probeBearer,
	}
	real := svc.Handler()

	// Wrap the real handler: capture its status, and on success load the freshly persisted
	// descriptor(s) into the LIVE catalog so the vendor is routable in-process (what a cold
	// restart would do). This is the ONLY harness affordance — onboarding itself is untouched.
	h := func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		real.ServeHTTP(rec, r)
		if rec.status == http.StatusCreated {
			if err := reloadCatalog(r.Context(), store, cat); err != nil {
				fmt.Fprintf(os.Stderr, "e2egateway: reload catalog after onboard: %v\n", err)
			}
		}
	}
	return h, store, nil
}

// reloadCatalog re-reads every persisted descriptor from the durable store and registers it
// into the live catalog — exactly the cold-start load (gateway.go loadDurableDescriptors),
// run in-process so a runtime-onboarded vendor is routable within the same session. The
// operator credential + price were already staged onto the meter by the gate's stager.
func reloadCatalog(ctx context.Context, store descstore.Store, cat *catalog.Catalog) error {
	stored, err := store.List(ctx)
	if err != nil {
		return fmt.Errorf("list stored descriptors: %w", err)
	}
	for _, onb := range stored {
		if err := cat.Register(ctx, generic.FromOnboarding(onb, nil)); err != nil {
			return fmt.Errorf("register %q: %w", onb.Provider.Slug, err)
		}
	}
	return nil
}

// newProbeTenant provisions and funds the onboarding probe tenant through the metering
// library's stores (mirrors gateway.go). freerouter mints no tenant of its own.
func newProbeTenant(ctx context.Context, d *metering.Runtime, prov *provision.DevProvisioner) (string, error) {
	sr, err := prov.Signup(ctx, "onboarding-probe")
	if err != nil {
		return "", fmt.Errorf("signup probe tenant: %w", err)
	}
	tref, err := d.Meter.Resolve(ctx, sr.Bearer)
	if err != nil {
		return "", fmt.Errorf("resolve probe tenant: %w", err)
	}
	// $1,000 of TEST funds — generously covers many onboarding attempts in one process life.
	if _, err := prov.TopUp(ctx, tref, 1_000_000_000); err != nil {
		return "", fmt.Errorf("fund probe tenant: %w", err)
	}
	return sr.Bearer, nil
}

// statusRecorder captures the HTTP status the wrapped onboarding handler wrote, so the
// harness knows whether to load the freshly-gated descriptor into the live catalog. It is a
// pass-through: headers and body are written straight to the underlying ResponseWriter.
type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (r *statusRecorder) WriteHeader(status int) {
	if !r.wroteHeader {
		r.status = status
		r.wroteHeader = true
	}
	r.ResponseWriter.WriteHeader(status)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if !r.wroteHeader {
		r.wroteHeader = true
	}
	return r.ResponseWriter.Write(b)
}
