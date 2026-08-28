// Command e2egateway is the BROWSER-E2E test harness server (freerouter-830). It is
// NOT a product binary: it boots the freerouter gateway core with a SEEDED in-memory
// in-repo metering meter (github.com/3dl-dev/freerouter/metering — the real reserve→settle→
// record spine, nothing mocked at the auth boundary) AND serves the built static SPA
// from one origin, so a real headless browser can drive Bearer sign-in → tenant
// context → the authenticated tenant-context SSE stream against a genuine gateway.
//
// It reuses the exact seeded tenant tree the Go integration test wires
// (internal/core/auth_test.go bootMeter): op-root (prepaid billing terminus) → team-a
// → dev-1, with a single well-formed freerouter key minted onto the dev-1 leaf. The
// browser signs in with that key and asserts it resolves — through the linked meter —
// to dev-1 / team-a.
//
// Single-origin is deliberate: the SPA fetches relative paths (/health,
// /api/v1/session, /api/v1/session/stream), so serving the API and the static bundle
// from the same listener removes any CORS / dev-proxy variable from the browser test.
//
// This binary is only ever built by the e2e harness (web/playwright.config.ts). It is
// not wired into cmd/freerouter and never ships in a product build.
package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/adapter/generic"
	"github.com/3dl-dev/freerouter/internal/adapter/groq"
	"github.com/3dl-dev/freerouter/internal/catalog"
	"github.com/3dl-dev/freerouter/internal/catalog/health"
	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/pay/polar"
	"github.com/3dl-dev/freerouter/internal/prefstore"
	"github.com/3dl-dev/freerouter/internal/provision"
	"github.com/3dl-dev/freerouter/internal/webui"
)

// devKey is the well-formed freerouter API key (fr-sk- + 32 hex) minted onto the dev-1
// leaf — identical to internal/core/auth_test.go and internal/metertest so the browser
// harness signs in with the same seeded credential the Go tests assert against.
const devKey = "fr-sk-0123456789abcdef0123456789abcdef"

// activityKey is a well-formed freerouter key on a dedicated prepaid leaf (activity-e2e), its
// OWN billing terminus. The activity-dashboard spec (freerouter-20b) signs in with it and
// runs several metered chats; keeping it off the op-root wallet means the dogfood-chat
// spec's exact-balance assertion is order-independent.
const activityKey = "fr-sk-22222222222222222222222222222222"

// activityAccountID is that leaf's metering-library account. It is its own billing terminus (prepaid),
// nested under op-root only for display.
const activityAccountID = "activity-e2e"

// activityStartMicro is the activity tenant's prepaid sub-wallet balance ($5.00) — generous
// headroom for the handful of sub-cent chats the spec runs.
const activityStartMicro = 5_000_000

// playgroundKey / playgroundAccountID / playgroundStartMicro seed a dedicated prepaid leaf on
// its OWN billing terminus for the multi-turn playground spec (epic #7). It runs several
// metered chats to exercise a real conversation, so — like the activity leaf — it must not
// perturb the op-root wallet the dogfood-chat spec asserts an exact balance against.
const playgroundKey = "fr-sk-55555555555555555555555555555555"
const playgroundAccountID = "playground-e2e"
const playgroundStartMicro = 5_000_000

// operatorSecret is the operator-root Groq credential (custody at the root). It rides out
// to the mock vendor ONLY at egress, resolved by the meter's Credential call — never held by
// freerouter, never surfaced to the tenant. Matches internal/metertest.OperatorSecret.
const operatorSecret = "sk-operator-secret"

func main() {
	addr := flag.String("addr", "127.0.0.1:0", "TCP listen address (\":0\" picks a free port; the chosen URL is printed)")
	dist := flag.String("dist", "dist", "path to the built SPA (vite build output) to serve as static files")
	flag.Parse()

	ctx := context.Background()

	// One temp dir holds both the linked meter's SQLite file and the durable descriptor store,
	// for the harness's lifetime (the SAME hoister-selected backend the real gateway uses).
	dir, err := os.MkdirTemp("", "freerouter-e2egateway-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "e2egateway: temp dir: %v\n", err)
		os.Exit(1)
	}

	dev, err := seedMeter(dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "e2egateway: seed meter: %v\n", err)
		os.Exit(1)
	}
	defer dev.Close()

	// Stand up the LOCAL MOCK of the skill-onboarded Groq vendor and register it into a real
	// catalog, so the browser can stream a metered completion through the onboarded adapter
	// with no external provider/secret. The mock lives for the process lifetime.
	vendor := newMockVendor()
	defer vendor.Close()
	cat, healthStore, modelID, err := seedCatalog(dev, vendor)
	if err != nil {
		fmt.Fprintf(os.Stderr, "e2egateway: seed catalog: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("e2egateway onboarded vendor=%s model=%s (mock upstream %s)\n", groq.Slug, modelID, vendor.URL())

	// Seed the PROVIDER-flagged tenant the browser signs in as to reach the in-app onboarding
	// form (freerouter-df8, the 0.3 GATE). It is its own billing terminus, so it does not
	// perturb the pre-seeded op-root wallet the other e2e specs assert.
	if err := seedProviderTenant(ctx, dev); err != nil {
		fmt.Fprintf(os.Stderr, "e2egateway: %v\n", err)
		os.Exit(1)
	}

	// Seed the ACTIVITY-dashboard tenant (freerouter-20b): a prepaid leaf on its OWN billing
	// terminus so the several metered chats its spec runs debit only its wallet — never the
	// op-root wallet the dogfood-chat spec asserts an exact balance against. It chats through
	// the SAME pre-seeded groq mock vendor, so each completion is priced/settled by the linked
	// meter and lands in this tenant's ledger for the activity feed to list.
	if err := seedActivityTenant(ctx, dev); err != nil {
		fmt.Fprintf(os.Stderr, "e2egateway: %v\n", err)
		os.Exit(1)
	}

	// Seed the PLAYGROUND tenant (epic #7): a prepaid leaf on its OWN billing terminus, so the
	// multi-turn conversation the playground spec drives debits only its wallet and stays
	// order-independent from the op-root balance the dogfood-chat spec asserts.
	if err := seedPlaygroundTenant(ctx, dev); err != nil {
		fmt.Fprintf(os.Stderr, "e2egateway: %v\n", err)
		os.Exit(1)
	}

	// Seed the PROVIDER-flagged tenant the withdraw-earnings spec (freerouter-f0e) signs in as:
	// its OWN billing terminus pre-credited with accrued earnings, so a payout debits only its
	// wallet and never perturbs the op-root balance the dogfood spec asserts.
	if err := seedPayoutProvider(ctx, dev); err != nil {
		fmt.Fprintf(os.Stderr, "e2egateway: %v\n", err)
		os.Exit(1)
	}

	// Stand up the SECOND mock upstream — the vendor a provider self-onboards at runtime. It
	// (plus the deterministic descriptor generator) is the ONLY stand-in in the self-onboard
	// flow; the gate, seam-metering proof, and durable persistence are all real.
	selfOnboardVendor := newMockVendorWith(selfOnboardModelBare, selfOnboardReply, 10, 5)
	defer selfOnboardVendor.Close()

	// Self-serve provisioner (freerouter-ecb): mints TEST tenants nested (for display)
	// under the operator root and credits TEST funds — all through the in-repo metering dev
	// stores, nothing mocked at the meter boundary and no payment processor. This lights
	// up POST /api/v1/signup + POST /api/v1/credits/topup on the same real gateway, and
	// backs the onboarding probe tenant.
	prov := provision.NewDev(dev, dev.Meter, provision.WithParentAccountID("op-root"))

	// Build the REAL runtime provider-onboarding endpoint (fake generator + second mock
	// upstream are the only stand-ins). On a successful onboard it loads the gated descriptor
	// into the live catalog so the consumer chat that follows routes through it in-process.
	onboardHandler, onboardStore, err := buildOnboardHandler(ctx, dev, prov, cat, selfOnboardVendor.URL(), dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "e2egateway: build onboard endpoint: %v\n", err)
		os.Exit(1)
	}
	defer onboardStore.Close()
	fmt.Printf("e2egateway onboarding endpoint live (fake generator → self-onboard mock %s)\n", selfOnboardVendor.URL())

	distDir, err := filepath.Abs(*dist)
	if err != nil {
		fmt.Fprintf(os.Stderr, "e2egateway: resolve dist: %v\n", err)
		os.Exit(1)
	}
	if _, err := os.Stat(filepath.Join(distDir, "index.html")); err != nil {
		fmt.Fprintf(os.Stderr, "e2egateway: no SPA bundle at %s (run `vite build` first): %v\n", distDir, err)
		os.Exit(1)
	}

	// Mount the runtime onboarding endpoint IN FRONT of the core+SPA composite (out of the
	// metered request path), exactly as gateway.go composes it. The method+path pattern is more
	// specific than the composite's "/" catch-all, so it wins for that one route.
	// Real PAYMENT front doors (payment-payout, freerouter-f0e), wired additively behind the
	// SAME injection seams gateway.go's Build uses: a real Polar webhook Verifier + a fake
	// hosted-checkout client for money-IN, and the real payout orchestrator over a fake
	// transfer client for money-OUT. The existing specs are unaffected — these light NEW routes
	// (checkout / webhook / payout) and leave every prior route untouched.
	verifier, err := polar.NewVerifier(e2ePolarSecretB64())
	if err != nil {
		fmt.Fprintf(os.Stderr, "e2egateway: build polar verifier: %v\n", err)
		os.Exit(1)
	}
	payouts := newPayoutOrchestrator(dev, prov)

	// rootHandler is assigned below; the mock "pay" endpoint credits the wallet by posting a
	// real signed webhook in-process THROUGH it (to the real receiver on the core handler).
	var rootHandler http.Handler

	// Product store (epic #8): per-account settings (default provider prefs + privacy) and
	// per-key display names. In-memory for the harness's lifetime — PRODUCT data, not metering.
	products := prefstore.NewMemory()

	composite := webui.Composite(core.NewHandler(core.Config{
		Meter:              dev.Meter,
		Catalog:            cat,
		Health:             healthStore,
		Provisioner:        prov,
		Products:           products,
		Verifier:           verifier,
		Checkout:           &e2eCheckoutClient{},
		CheckoutSuccessURL: checkoutSuccessURL,
		Payouts:            payouts,
	}), distDir)
	mux := http.NewServeMux()
	mux.Handle("/", composite)
	// GATE the onboard surface to PROVIDER-flagged tenants (freerouter-b71), exactly as
	// gateway.go composes it: only a Bearer resolving to a provider tenant may onboard; a
	// non-provider/unauthenticated request is refused (403/401) before the onboarding service
	// runs. The browser signs in with the provider-flagged seed key to reach it.
	mux.HandleFunc("POST /api/v1/providers/onboard", core.RequireProvider(dev.Meter, prov, onboardHandler))

	// MOCK Polar hosted-checkout page + pay endpoint (harness-only stand-ins for the external
	// Polar client, off the metered path). The checkout client redirects the browser here; the
	// pay endpoint credits the wallet via a REAL signed webhook posted in-process to the root
	// handler, then returns to the app — so the browser drives checkout → pay → credit → poll.
	mux.HandleFunc("GET /e2e/polar/checkout", e2eCheckoutPage)
	mux.HandleFunc("GET /e2e/polar/pay", e2ePayHandler(&rootHandler))

	// HARNESS-ONLY inspection route (epic #7 playground): returns the raw JSON of the last
	// /chat/completions request the pre-seeded groq mock upstream received, so the playground
	// spec can PROVE the browser sent the full conversation history (system + prior turns + new
	// user turn) and the sampling params — i.e. the gateway forwarded verbatim what the UI
	// assembled. Off the metered path; never part of a product build.
	mux.HandleFunc("GET /e2e/vendor/last-chat", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body := vendor.LastChat()
		if len(body) == 0 {
			body = []byte("{}")
		}
		_, _ = w.Write(body)
	})

	handler := http.Handler(mux)
	rootHandler = handler

	// Bind explicitly so ":0" resolves to a concrete port we can print for the harness
	// to wait on (Playwright's webServer waits on the printed URL).
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", *addr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "e2egateway: listen: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("e2egateway listening on http://%s\n", ln.Addr().String())

	srv := &http.Server{Handler: handler}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		fmt.Fprintf(os.Stderr, "e2egateway: serve: %v\n", err)
		os.Exit(1)
	}
}

// seedMeter boots the in-repo metering core in-process over a REAL, DURABLE SQLite backend
// (freerouter-80f — the default durable path is SQLite, not an in-memory map) and seeds
// the same 2-deep tenant tree the Go auth test wires (op-root → team-a → dev-1; dev-1
// holds devKey). Returned as the *Runtime so the caller can register the onboarded
// vendor's list price and operator credential on the linked meter before serving. The
// SQLite file lives in a per-process temp dir for the harness's lifetime.
func seedMeter(dir string) (*metering.Runtime, error) {
	ctx := context.Background()
	d, err := metering.Open(metering.RuntimeConfig{Backend: metering.BackendSQLite, DSN: filepath.Join(dir, "meter.db")})
	if err != nil {
		return nil, fmt.Errorf("open sqlite meter: %w", err)
	}
	if err := d.SeedBillingRoot(ctx, "op-root", "sandbox", 0, 5_000_000); err != nil {
		return nil, fmt.Errorf("seed root: %w", err)
	}
	if err := d.SeedChild(ctx, "team-a", "op-root"); err != nil {
		return nil, fmt.Errorf("seed team-a: %w", err)
	}
	if err := d.SeedChild(ctx, "dev-1", "team-a"); err != nil {
		return nil, fmt.Errorf("seed dev-1: %w", err)
	}
	if err := d.MintKey(ctx, devKey, "dev-1", "team-a", metering.RoleTenant, 0, 0); err != nil {
		return nil, fmt.Errorf("mint key: %w", err)
	}
	return d, nil
}

// seedActivityTenant provisions the prepaid leaf the activity-dashboard spec drives. It is
// its OWN billing terminus (SeedBillingRoot) with a prepaid balance, nested under op-root for
// display, holding activityKey — so its metered chats debit only its wallet, isolated from the
// op-root balance the dogfood-chat spec asserts. freerouter stands up no tenant of its own.
func seedActivityTenant(ctx context.Context, d *metering.Runtime) error {
	if err := d.SeedBillingRoot(ctx, activityAccountID, "sandbox", 0, activityStartMicro); err != nil {
		return fmt.Errorf("seed activity tenant: %w", err)
	}
	if err := d.MintKey(ctx, activityKey, activityAccountID, "op-root", metering.RoleTenant, 0, 0); err != nil {
		return fmt.Errorf("mint activity key: %w", err)
	}
	return nil
}

// seedPlaygroundTenant provisions the prepaid leaf the multi-turn playground spec drives (epic
// #7). It is its OWN billing terminus (SeedBillingRoot) with a prepaid balance, nested under
// op-root for display, holding playgroundKey — so its metered conversation debits only its
// wallet, isolated from the op-root balance the dogfood-chat spec asserts. freerouter stands up
// no tenant of its own.
func seedPlaygroundTenant(ctx context.Context, d *metering.Runtime) error {
	if err := d.SeedBillingRoot(ctx, playgroundAccountID, "sandbox", 0, playgroundStartMicro); err != nil {
		return fmt.Errorf("seed playground tenant: %w", err)
	}
	if err := d.MintKey(ctx, playgroundKey, playgroundAccountID, "op-root", metering.RoleTenant, 0, 0); err != nil {
		return fmt.Errorf("mint playground key: %w", err)
	}
	return nil
}

// seedCatalog builds the real *catalog.Catalog the metered router routes against and
// registers the SKILL-ONBOARDED Groq adapter (internal/adapter/groq) pointed at the local
// mock vendor. Register live-discovers the vendor's normalized catalog over the mock socket
// and indexes each model by its author/slug id (e.g. groq/llama-3.3-70b-versatile) — the id
// the browser chats against. It then registers the operator credential + list price for that
// model on the LINKED meter, so the completion egresses through the onboarded adapter and is
// priced/settled by the meter. Returns the catalog and the routable model id it exposes.
func seedCatalog(d *metering.Runtime, vendor *mockVendor) (*catalog.Catalog, *health.Store, string, error) {
	ctx := context.Background()

	// The onboarded adapter, pointed at the mock vendor instead of api.groq.com — the ONLY
	// difference from production wiring (contract: registering a vendor is one Register line).
	a := groq.New()
	a.BaseURL = vendor.URL()

	cat := catalog.New()
	if err := cat.Register(ctx, a); err != nil {
		return nil, nil, "", fmt.Errorf("register groq adapter: %w", err)
	}
	modelID := groq.Slug + "/" + vendorModelID
	if _, _, _, ok := cat.Route(modelID); !ok {
		return nil, nil, "", fmt.Errorf("model %q not routable after registration", modelID)
	}

	// Register a SECOND provider that also serves the seeded model id, so the per-model
	// provider-comparison table (parity epic #6) has ≥2 rows — the multi-endpoint breadth (#2)
	// the discovery UX surfaces. Groq is registered FIRST, so it stays the canonical display row
	// and Route()'s list[0] (dogfood chat cost is unchanged); this endpoint only ADDS a
	// comparison row. It also serves its OWN distinct model so the provider directory shows a
	// non-empty catalog for it. Static discovery — no upstream needed; it is never routed to.
	if err := cat.Register(ctx, comparisonProvider()); err != nil {
		return nil, nil, "", fmt.Errorf("register comparison provider: %w", err)
	}

	// The operator's credential for the onboarded vendor. The list price is NOT registered
	// separately here — that was the "Free"-but-charged divergence (freerouter-045). Instead the
	// meter is priced FROM the catalog descriptor via the single bridge (catalog.ListPriceToMeterPrice)
	// for every registered model, exactly as gateway.Build does, so what GET /models DISPLAYS is
	// what the meter BILLS. One price flows to both surfaces; freerouter computes none.
	d.SetOperatorCredential(groq.Slug, operatorSecret)
	for _, m := range cat.Models() {
		d.SetPrice(m.ID, catalog.ListPriceToMeterPrice(m.Pricing))
	}

	// Seed the endpoint TELEMETRY store (parity epic #3) so the comparison table shows REAL
	// measured uptime / latency / throughput for both endpoints of the shared model — not
	// fabricated in the UI, but MEASURED samples the endpoints API reads back per endpoint key
	// (Vendor|ModelID). Distinct values per provider make the comparison visibly meaningful.
	hs := health.NewStore()
	for i := 0; i < 24; i++ {
		hs.Record(groq.Slug+"|"+modelID, health.Outcome{
			Success: true, Latency: 320 * time.Millisecond, OutputTokens: 40, Duration: 800 * time.Millisecond,
		})
		hs.Record(comparisonSlug+"|"+modelID, health.Outcome{
			Success: true, Latency: 210 * time.Millisecond, OutputTokens: 45, Duration: 500 * time.Millisecond,
		})
	}

	return cat, hs, modelID, nil
}

// comparisonSlug is the second provider's vendor slug — it co-serves the seeded model id so the
// provider-comparison table has two rows, and serves its own model so the directory lists it. It
// is a NEUTRAL fictitious vendor on the reserved .example TLD (oss-clean: no operator hostnames).
const comparisonSlug = "altvendor"

// comparisonProvider is a static-discovery adapter standing in for a second vendor of the seeded
// model (parity epics #2/#6). It declares DIFFERENT list pricing for the shared model so the
// comparison is meaningful, plus its own distinct model for the provider directory. It has no
// upstream and is never routed to (Route returns the first-registered groq endpoint) — it exists
// purely to give the discovery UX real multi-provider catalog data.
func comparisonProvider() adapter.Provider {
	desc := adapter.ProviderDescriptor{
		Slug:        comparisonSlug,
		DisplayName: "Alt Vendor",
		BaseURL:     "https://altvendor.example/v1",
		Auth:        adapter.Auth{Scheme: "bearer", CredentialSource: "operator", KeyEnv: "ALTVENDOR_API_KEY"},
		OpenAICompat: adapter.OpenAICompat{
			ChatCompletionsPath: "/chat/completions",
			Discovery:           generic.DiscoveryStatic,
			Streaming:           "sse",
		},
		DataPolicy: adapter.DataPolicy{Retention: "unknown", TosURL: "https://altvendor.example/terms"},
	}
	models := []adapter.Model{
		{
			ID:            groq.Slug + "/" + vendorModelID, // co-serve the seeded model id
			CanonicalSlug: groq.Slug + "/" + vendorModelID,
			Name:          vendorModelID,
			ContextLength: 131072,
			Architecture:  adapter.Architecture{InputModalities: []string{"text"}, OutputModalities: []string{"text"}},
			Pricing:       adapter.Pricing{Prompt: "0.00000059", Completion: "0.00000079"},
			TopProvider:   adapter.TopProvider{ContextLength: 131072},
		},
		{
			ID:            comparisonSlug + "/mini-8b",
			CanonicalSlug: comparisonSlug + "/mini-8b",
			Name:          "mini-8b",
			ContextLength: 32768,
			Architecture:  adapter.Architecture{InputModalities: []string{"text"}, OutputModalities: []string{"text"}},
			Pricing:       adapter.Pricing{Prompt: "0.0000001", Completion: "0.0000001"},
			TopProvider:   adapter.TopProvider{ContextLength: 32768},
		},
	}
	return generic.New(desc, models, nil)
}

