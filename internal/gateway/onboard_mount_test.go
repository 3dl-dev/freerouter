package gateway_test

// GROUND SOURCE (real DB, real HTTP) for the RUNTIME provider-onboarding endpoint MOUNTED in the
// real gateway boot (freerouter-5df). Both tests drive gateway.Build — the exact wiring
// cmd/freerouter runs — over a REAL, DURABLE SQLite file:
//
//   - NO KEY: with no Claude generator available the POST /api/v1/providers/onboard endpoint
//     degrades to a clean 503 ("onboarding unavailable"), and the REST of the gateway still
//     serves signup + a real metered chat. The onboarding surface is optional, never a boot dep.
//
//   - FAKE GENERATOR: with a fake DescriptorGenerator injected (the always-green pattern — no
//     live Claude call), a real POST /providers/onboard generates → gates (structural Validate →
//     live probe over real HTTP → a REAL seam-metering proof through the production meter against
//     a FUNDED probe tenant) → persists the descriptor to the durable descriptor store, and the
//     newly-onboarded vendor is ROUTABLE at the next cold start over the same SQLite file. This
//     proves the MOUNT wiring (generator + probe tenant + stager + descriptor store, composed in
//     front of the core handler) end-to-end. No real Claude key is needed.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/descstore"
	"github.com/3dl-dev/freerouter/internal/gateway"
	"github.com/3dl-dev/freerouter/internal/metertest"
	"github.com/3dl-dev/freerouter/internal/onboardsvc"
	"github.com/3dl-dev/freerouter/internal/provision"
)

const (
	onbSlug   = "onboarded"
	onbModel  = "onboarded/echo-1"
	onbKeyEnv = "ONBOARDED_VENDOR_KEY"
)

// fakeGenerator is the always-green stand-in for the Claude call: it returns a fixed descriptor
// bundle pointing at the test's real mock upstream, so the mount's generate→gate→persist flow is
// exercised without a live Claude API call.
type fakeGenerator struct{ bundle adapter.Onboarding }

func (f fakeGenerator) Generate(_ context.Context, _ onboardsvc.GenerateInput) (adapter.Onboarding, error) {
	return f.bundle, nil
}

// onboardedBundle is the descriptor the fake generator emits: slug "onboarded", pointed at the
// mock upstream, static discovery, one model carrying a real declared list price (so the runtime
// stager prices it on the live meter for the seam proof).
func onboardedBundle(baseURL string) adapter.Onboarding {
	return adapter.Onboarding{
		Provider: adapter.ProviderDescriptor{
			Slug:        onbSlug,
			DisplayName: "Onboarded Vendor",
			BaseURL:     baseURL,
			Auth:        adapter.Auth{Scheme: "bearer", CredentialSource: "operator", KeyEnv: onbKeyEnv},
			OpenAICompat: adapter.OpenAICompat{
				ChatCompletionsPath: "/chat/completions",
				ModelsPath:          "/models",
				Discovery:           "static",
				Streaming:           "sse",
			},
			DataPolicy: adapter.DataPolicy{Retention: "unknown"},
		},
		Models: []adapter.Model{{
			ID:            onbModel,
			CanonicalSlug: onbModel,
			Name:          "Echo 1",
			ContextLength: 8192,
			Architecture:  adapter.Architecture{InputModalities: []string{"text"}, OutputModalities: []string{"text"}},
			Pricing:       adapter.Pricing{Prompt: promptPerToken, Completion: completionPerToken},
			TopProvider:   adapter.TopProvider{ContextLength: 8192},
		}},
	}
}

// TestGateway_OnboardEndpoint_DisabledWithoutKey proves that with NO Claude generator the mounted
// onboarding endpoint returns a clean 503 while the rest of the gateway serves normally.
func TestGateway_OnboardEndpoint_DisabledWithoutKey(t *testing.T) {
	up := metertest.NewUpstream()
	defer up.Close()

	dsn := filepath.Join(t.TempDir(), "meter.db")
	gw := buildGateway(t, dsn, up.URL()) // no OnboardGenerator injected → prod wiring, no generator
	defer gw.Close()

	srv := httptest.NewServer(gw.Handler)
	defer srv.Close()
	client := srv.Client()

	// (a) The onboarding endpoint is GATED to providers (freerouter-b71) BEFORE its
	// disabled-state is observable: an unauthenticated request is refused 401, and only a
	// provider Bearer reaches the clean, degraded 503 (no Claude key) — not a crash or a 404.
	// This proves the gate wraps even the disabled 503.
	providerBearer := mintProviderTenant(t, context.Background(), gw.Runtime)
	disabledSub := onboardsvc.Submission{DocsURL: "https://vendor.example/docs", BaseURL: up.URL()}
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/providers/onboard", "",
		disabledSub, http.StatusUnauthorized, nil)
	var out onboardsvc.OnboardResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/providers/onboard", providerBearer,
		disabledSub, http.StatusServiceUnavailable, &out)
	if out.OK || out.Stage != "disabled" || out.Reason == "" {
		t.Fatalf("onboard 503 body = %+v, want ok=false stage=disabled with a reason", out)
	}

	// (b) The rest of the gateway serves: signup + top-up + a real metered chat still work.
	var signup core.SignupResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/signup", "",
		core.SignupRequest{DisplayName: "Acme Dev"}, http.StatusCreated, &signup)
	bearer := signup.Data.APIKey
	if bearer == "" {
		t.Fatal("signup returned no api_key with onboarding disabled")
	}
	var afterTopUp core.CreditsResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/credits/topup", bearer,
		core.TopUpRequest{AmountUSD: 1.00}, http.StatusOK, &afterTopUp)

	var chat meteredResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/chat/completions", bearer,
		core.ChatCompletionRequest{
			Model:    modelID,
			Messages: []core.ChatMessage{{Role: "user", Content: core.TextContent("hello there friend")}},
		}, http.StatusOK, &chat)
	if chat.Usage.PromptTokens != 1000 || chat.Usage.CompletionTokens != 500 {
		t.Fatalf("chat with onboarding disabled: tokens = %d/%d, want 1000/500", chat.Usage.PromptTokens, chat.Usage.CompletionTokens)
	}
}

// TestGateway_OnboardEndpoint_GeneratesGatesPersistsAndRoutes is the MOUNT proof: a fake
// generator is injected, a real onboard request goes live, and the vendor becomes routable across
// a real restart over the same durable SQLite file.
func TestGateway_OnboardEndpoint_GeneratesGatesPersistsAndRoutes(t *testing.T) {
	ctx := context.Background()
	up := metertest.NewUpstream()
	defer up.Close()

	dsn := filepath.Join(t.TempDir(), "meter.db")

	// The onboarded vendor's operator secret is resolved from the environment via the
	// descriptor's Auth.KeyEnv at the next cold start — inject it deterministically for the
	// reopened gateway (matches the config-directory custody: the store holds no secret).
	getenv := func(k string) string {
		if k == onbKeyEnv {
			return operatorSecret
		}
		return ""
	}

	// ---- process 1: boot with a FAKE generator injected; onboard a vendor at runtime ----
	gw, err := gateway.Build(ctx, gateway.Config{
		Backend:          "sqlite",
		DSN:              dsn,
		ListenAddr:       ":0",
		Getenv:           getenv,
		OnboardGenerator: fakeGenerator{bundle: onboardedBundle(up.URL())},
		// NO Providers: the onboarded model is routable ONLY via the runtime onboard + durable store.
	})
	if err != nil {
		t.Fatalf("gateway.Build (onboard-enabled): %v", err)
	}
	srv := httptest.NewServer(gw.Handler)
	client := srv.Client()

	// Onboarding is GATED to providers (freerouter-b71): sign the onboard request with a
	// provider-flagged Bearer, minted straight onto the linked runtime.
	providerBearer := mintProviderTenant(t, ctx, gw.Runtime)

	// A real onboard request: generate (fake) → gate (Validate + live probe + seam proof against
	// the funded probe tenant) → persist. The submitted Secret is the provider's key for the live
	// probe; it is never persisted (only Auth.KeyEnv is).
	var onb onboardsvc.OnboardResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/providers/onboard", providerBearer,
		onboardsvc.Submission{
			DocsURL: "https://vendor.example/docs",
			BaseURL: up.URL(),
			Scheme:  "bearer",
			KeyEnv:  onbKeyEnv,
			Secret:  operatorSecret,
		}, http.StatusCreated, &onb)
	if !onb.OK || onb.Slug != onbSlug || len(onb.Models) != 1 || onb.Models[0] != onbModel {
		t.Fatalf("onboard response = %+v, want ok=true slug=%q model=%q", onb, onbSlug, onbModel)
	}
	if !onb.ChatOK || !onb.StreamOK || !onb.RelayedUsage {
		t.Errorf("onboard probe findings incomplete: %+v", onb)
	}
	srv.Close()
	if err := gw.Close(); err != nil {
		t.Fatalf("close gw1: %v", err)
	}

	// ---- process 2: RESTART — a fresh gateway over the SAME file cold-loads the persisted
	// descriptor and routes a metered chat through the newly-onboarded vendor. This proves the
	// onboard MOUNT actually persisted a routable descriptor (zero compilation). ----
	gw2, err := gateway.Build(ctx, gateway.Config{
		Backend:    "sqlite",
		DSN:        dsn,
		ListenAddr: ":0",
		Getenv:     getenv,
		// NO generator here: routing does not need onboarding; the vendor is already durable.
	})
	if err != nil {
		t.Fatalf("gateway.Build (reopen): %v", err)
	}
	defer gw2.Close()

	// Sanity: the reopened catalog routes the onboarded model (registered from the durable store).
	if _, vendor, _, ok := gw2.Catalog.Route(onbModel); !ok || vendor != onbSlug {
		t.Fatalf("onboarded model not routable after restart: ok=%v vendor=%q", ok, vendor)
	}

	srv2 := httptest.NewServer(gw2.Handler)
	defer srv2.Close()
	client2 := srv2.Client()

	var signup core.SignupResponse
	doJSON(t, client2, http.MethodPost, srv2.URL+"/api/v1/signup", "",
		core.SignupRequest{DisplayName: "Buyer Co"}, http.StatusCreated, &signup)
	bearer := signup.Data.APIKey
	var afterTopUp core.CreditsResponse
	doJSON(t, client2, http.MethodPost, srv2.URL+"/api/v1/credits/topup", bearer,
		core.TopUpRequest{AmountUSD: 1.00}, http.StatusOK, &afterTopUp)

	var chat meteredResponse
	doJSON(t, client2, http.MethodPost, srv2.URL+"/chat/completions", bearer,
		core.ChatCompletionRequest{
			Model:    onbModel,
			Messages: []core.ChatMessage{{Role: "user", Content: core.TextContent("route through the onboarded vendor")}},
		}, http.StatusOK, &chat)
	const wantCost = 0.002 // 1000×$1/MTok + 500×$2/MTok, the onboarded descriptor's declared price
	if chat.Usage.PromptTokens != 1000 || chat.Usage.CompletionTokens != 500 {
		t.Fatalf("routed chat tokens = %d/%d, want 1000/500 — onboarded vendor did not route", chat.Usage.PromptTokens, chat.Usage.CompletionTokens)
	}
	if diff := chat.Usage.Cost - wantCost; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("routed chat settled cost = %v, want %v (onboarded descriptor's declared price)", chat.Usage.Cost, wantCost)
	}
	if got := up.LastAuthorization(); got != "Bearer "+operatorSecret {
		t.Errorf("onboarded vendor egress Authorization = %q, want the operator secret resolved via KeyEnv", got)
	}
}

// TestGateway_OnboardEndpoint_GatedToProviders proves the onboard surface is a PROVIDER-ONLY
// write (freerouter-b71, security-surface: who can mutate the catalog). Over the same real
// gateway boot / real linked meter / real durable descriptor store as the mount proof:
//
//   - a Bearer resolving to a NON-provider tenant (a self-serve consumer signup) is refused
//     403, and no Bearer at all is refused 401 — both BEFORE the onboarding service runs, so
//     the shared descriptor store is left UNTOUCHED (no vendor added);
//   - a PROVIDER-flagged Bearer onboards the vendor successfully, and only THEN is a
//     descriptor persisted — the gate, not the service, is what the 403 path stopped.
//
// GET /session mirrors the marker (is_provider) the SPA hides the surface on.
func TestGateway_OnboardEndpoint_GatedToProviders(t *testing.T) {
	ctx := context.Background()
	up := metertest.NewUpstream()
	defer up.Close()

	dsn := filepath.Join(t.TempDir(), "meter.db")
	getenv := func(k string) string {
		if k == onbKeyEnv {
			return operatorSecret
		}
		return ""
	}
	gw, err := gateway.Build(ctx, gateway.Config{
		Backend:          "sqlite",
		DSN:              dsn,
		ListenAddr:       ":0",
		Getenv:           getenv,
		OnboardGenerator: fakeGenerator{bundle: onboardedBundle(up.URL())},
	})
	if err != nil {
		t.Fatalf("gateway.Build: %v", err)
	}
	defer gw.Close()

	srv := httptest.NewServer(gw.Handler)
	defer srv.Close()
	client := srv.Client()

	sub := onboardsvc.Submission{
		DocsURL: "https://vendor.example/docs",
		BaseURL: up.URL(),
		Scheme:  "bearer",
		KeyEnv:  onbKeyEnv,
		Secret:  operatorSecret,
	}

	// (a) NON-PROVIDER: a self-serve consumer (tenant- namespace) is refused 403.
	var signup core.SignupResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/signup", "",
		core.SignupRequest{DisplayName: "Consumer Co"}, http.StatusCreated, &signup)
	consumerBearer := signup.Data.APIKey
	if consumerBearer == "" {
		t.Fatal("signup returned no api_key")
	}
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/providers/onboard", consumerBearer,
		sub, http.StatusForbidden, nil)

	// (b) UNAUTHENTICATED: no Bearer is a local 401 (no key to resolve).
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/providers/onboard", "",
		sub, http.StatusUnauthorized, nil)

	// The refusals left the descriptor store UNTOUCHED — the gate ran before the service.
	if got := countStoredDescriptors(t, ctx, dsn); got != 0 {
		t.Fatalf("descriptor store not untouched after 403/401: %d descriptors present, want 0", got)
	}

	// (c) The consumer's session reports is_provider=false, so the SPA hides the surface.
	var consumerID core.SessionIdentity
	doJSON(t, client, http.MethodGet, srv.URL+"/api/v1/session", consumerBearer, nil, http.StatusOK, &consumerID)
	if consumerID.IsProvider {
		t.Fatalf("consumer session is_provider = true, want false")
	}

	// (d) PROVIDER: a provider-flagged tenant onboards the vendor successfully.
	providerBearer := mintProviderTenant(t, ctx, gw.Runtime)
	var provID core.SessionIdentity
	doJSON(t, client, http.MethodGet, srv.URL+"/api/v1/session", providerBearer, nil, http.StatusOK, &provID)
	if !provID.IsProvider {
		t.Fatalf("provider session is_provider = false, want true")
	}
	var onb onboardsvc.OnboardResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/providers/onboard", providerBearer,
		sub, http.StatusCreated, &onb)
	if !onb.OK || onb.Slug != onbSlug {
		t.Fatalf("provider onboard = %+v, want ok=true slug=%q", onb, onbSlug)
	}

	// Only the provider path wrote the store the 403 path could not.
	if got := countStoredDescriptors(t, ctx, dsn); got != 1 {
		t.Fatalf("stored descriptors after provider onboard = %d, want 1", got)
	}
}

// mintProviderTenant mints a PROVIDER-flagged tenant straight onto the linked runtime and
// returns its Bearer — the SAME account namespace SignupProvider marks (provision.
// ProviderAccountPrefix), so Provisioner.IsProvider resolves true off the TenantRef the meter
// produces. The gateway exposes no HTTP provider-signup route, so the test seeds the marker
// directly on the metering library's durable store, exactly as the e2e harness's seedProviderTenant does.
func mintProviderTenant(t *testing.T, ctx context.Context, rt *metering.Runtime) string {
	t.Helper()
	accountID := provision.ProviderAccountPrefix + "-b71-e2e"
	key := "fr-sk-" + strings.Repeat("b", 32)
	if err := rt.SeedBillingRoot(ctx, accountID, "sandbox", 0, 0); err != nil {
		t.Fatalf("seed provider tenant: %v", err)
	}
	if err := rt.MintKey(ctx, key, accountID, gateway.DefaultOperatorRootID, metering.RoleTenant, 0, 0); err != nil {
		t.Fatalf("mint provider key: %v", err)
	}
	return key
}

// countStoredDescriptors opens a READ handle over the durable descriptor store at dsn (a
// concurrent connection alongside the gateway's — SQLite busy_timeout serializes them) and
// returns how many descriptors it holds, so a test can prove the store was or wasn't written.
func countStoredDescriptors(t *testing.T, ctx context.Context, dsn string) int {
	t.Helper()
	store, err := descstore.Open(metering.BackendSQLite, dsn)
	if err != nil {
		t.Fatalf("open descriptor store: %v", err)
	}
	defer store.Close()
	stored, err := store.List(ctx)
	if err != nil {
		t.Fatalf("list stored descriptors: %v", err)
	}
	return len(stored)
}

// Compile-time proof the fake satisfies the seam.
var _ onboardsvc.DescriptorGenerator = fakeGenerator{}
