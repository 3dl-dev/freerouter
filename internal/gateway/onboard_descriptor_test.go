package gateway_test

// GROUND SOURCE (real DB, real HTTP, real meter) for the DESCRIPTOR-ACCEPT onboarding endpoint
// MOUNTED in the real gateway boot (freerouter-2d6): POST /api/v1/providers/onboard/descriptor.
// Unlike the generator mount, this path needs NO server-side Claude generator — an EXTERNAL agent
// submits a COMPLETE adapter.Onboarding bundle DIRECTLY and the running instance validates +
// live-probes + proves un-bypassable metering + hot-registers it, WITHOUT a restart and WITHOUT a
// generator. Every test drives gateway.Build (the exact wiring cmd/freerouter runs) over a REAL,
// DURABLE SQLite file, with NO OnboardGenerator injected — i.e. PRODUCTION wiring.
//
// Covered:
//   - HAPPY: a valid descriptor (fake vendor via httptest OpenAI-compat upstream) submitted by a
//     provider Bearer → Gate passes (live probe + a REAL seam-metering proof that debits the
//     ledger) → descstore has it, owner-attributed to the submitter → the catalog routes it HOT
//     (same process) → a metered chat through the new vendor debits the declared price correctly.
//   - NEVER-BILL-0: a descriptor with 0 (and separately, missing) pricing → 422, nothing persisted.
//   - PROBE FAILS: a descriptor whose live probe cannot reach the vendor → 422, nothing persisted.
//   - GATE (auth): a non-provider Bearer → 403; no Bearer → 401 — both before anything is stored.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/descstore"
	"github.com/3dl-dev/freerouter/internal/gateway"
	"github.com/3dl-dev/freerouter/internal/metertest"
	"github.com/3dl-dev/freerouter/internal/onboardsvc"
)

// buildDescriptorGateway boots a REAL gateway over a durable SQLite file with NO generator (the
// production wiring for the descriptor-accept path) and a Getenv that resolves the onboarded
// vendor's operator secret for a cold-start restart. Returns the gateway.
func buildDescriptorGateway(t *testing.T, dsn string) *gateway.Gateway {
	t.Helper()
	getenv := func(k string) string {
		if k == onbKeyEnv {
			return operatorSecret
		}
		return ""
	}
	gw, err := gateway.Build(context.Background(), gateway.Config{
		Backend:    "sqlite",
		DSN:        dsn,
		ListenAddr: ":0",
		Getenv:     getenv,
		// NO OnboardGenerator: descriptor-accept needs no server-side generation.
	})
	if err != nil {
		t.Fatalf("gateway.Build (descriptor-accept): %v", err)
	}
	return gw
}

// descriptorBody marshals a full onboarding bundle into the endpoint's submission envelope.
func descriptorBody(onb adapter.Onboarding, secret string) onboardsvc.DescriptorSubmission {
	raw, _ := json.Marshal(onb)
	return onboardsvc.DescriptorSubmission{Descriptor: raw, Secret: secret}
}

// TestGateway_DescriptorOnboard_AcceptsGatesPersistsAndRoutes is the descriptor-accept MOUNT
// proof: a provider submits a complete descriptor directly; it passes the gate (live probe + seam
// proof debiting the ledger), is persisted + owner-attributed, and the vendor routes a metered
// chat in the SAME process with NO restart and NO server-side generator.
func TestGateway_DescriptorOnboard_AcceptsGatesPersistsAndRoutes(t *testing.T) {
	ctx := context.Background()
	up := metertest.NewUpstream()
	defer up.Close()

	dsn := filepath.Join(t.TempDir(), "meter.db")
	gw := buildDescriptorGateway(t, dsn)
	defer gw.Close()

	srv := httptest.NewServer(gw.Handler)
	defer srv.Close()
	client := srv.Client()

	providerBearer := mintProviderTenant(t, ctx, gw.Runtime)

	// Submit a COMPLETE descriptor directly (no generator) with the provider's vendor secret.
	sub := descriptorBody(onboardedBundle(up.URL()), operatorSecret)
	var onb onboardsvc.OnboardResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/providers/onboard/descriptor", providerBearer,
		sub, http.StatusCreated, &onb)
	if !onb.OK || onb.Slug != onbSlug || len(onb.Models) != 1 || onb.Models[0] != onbModel {
		t.Fatalf("descriptor onboard response = %+v, want ok=true slug=%q model=%q", onb, onbSlug, onbModel)
	}
	if !onb.ChatOK || !onb.StreamOK || !onb.RelayedUsage {
		t.Errorf("descriptor onboard probe findings incomplete: %+v", onb)
	}

	// Persisted durably AND owner-attributed to the submitting provider tenant.
	if got := countStoredDescriptors(t, ctx, dsn); got != 1 {
		t.Fatalf("stored descriptors after descriptor onboard = %d, want 1", got)
	}
	provRef, err := gw.Runtime.Meter.Resolve(ctx, providerBearer)
	if err != nil {
		t.Fatalf("resolve provider tenant: %v", err)
	}
	assertOwner(t, ctx, dsn, onbSlug, provRef.AccountID())

	// HOT-registered: the catalog routes the vendor in THIS process — no restart.
	if _, vendor, _, ok := gw.Catalog.Route(onbModel); !ok || vendor != onbSlug {
		t.Fatalf("onboarded model not hot-routable (same process): ok=%v vendor=%q", ok, vendor)
	}

	// A real metered chat through the freshly-onboarded vendor debits its DECLARED price.
	var signup core.SignupResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/signup", "",
		core.SignupRequest{DisplayName: "Buyer Co"}, http.StatusCreated, &signup)
	bearer := signup.Data.APIKey
	var afterTopUp core.CreditsResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/credits/topup", bearer,
		core.TopUpRequest{AmountUSD: 1.00}, http.StatusOK, &afterTopUp)

	var chat meteredResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/chat/completions", bearer,
		core.ChatCompletionRequest{
			Model:    onbModel,
			Messages: []core.ChatMessage{{Role: "user", Content: core.TextContent("route through the accepted vendor")}},
		}, http.StatusOK, &chat)
	const wantCost = 0.002 // 1000×$1/MTok + 500×$2/MTok — the submitted descriptor's declared price
	if chat.Usage.PromptTokens != 1000 || chat.Usage.CompletionTokens != 500 {
		t.Fatalf("routed chat tokens = %d/%d, want 1000/500 — accepted vendor did not route", chat.Usage.PromptTokens, chat.Usage.CompletionTokens)
	}
	if diff := chat.Usage.Cost - wantCost; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("routed chat settled cost = %v, want %v (submitted descriptor's declared price)", chat.Usage.Cost, wantCost)
	}
	if got := up.LastAuthorization(); got != "Bearer "+operatorSecret {
		t.Errorf("accepted vendor egress Authorization = %q, want the submitted secret", got)
	}
}

// TestGateway_DescriptorOnboard_RejectsZeroAndMissingPricing proves the NEVER-BILL-0 rule: a
// submitted model priced 0 (or with a missing price) is refused 422 and NOTHING is persisted.
func TestGateway_DescriptorOnboard_RejectsZeroAndMissingPricing(t *testing.T) {
	ctx := context.Background()
	up := metertest.NewUpstream()
	defer up.Close()

	dsn := filepath.Join(t.TempDir(), "meter.db")
	gw := buildDescriptorGateway(t, dsn)
	defer gw.Close()

	srv := httptest.NewServer(gw.Handler)
	defer srv.Close()
	client := srv.Client()
	providerBearer := mintProviderTenant(t, ctx, gw.Runtime)

	// (a) explicit "0" pricing.
	zero := onboardedBundle(up.URL())
	zero.Models[0].Pricing = adapter.Pricing{Prompt: "0", Completion: "0"}
	var zres onboardsvc.OnboardResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/providers/onboard/descriptor", providerBearer,
		descriptorBody(zero, operatorSecret), http.StatusUnprocessableEntity, &zres)
	if zres.OK || zres.Reason == "" {
		t.Fatalf("zero-price onboard = %+v, want ok=false with a reason", zres)
	}

	// (b) missing pricing (empty strings).
	missing := onboardedBundle(up.URL())
	missing.Models[0].Pricing = adapter.Pricing{}
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/providers/onboard/descriptor", providerBearer,
		descriptorBody(missing, operatorSecret), http.StatusUnprocessableEntity, nil)

	// Nothing was persisted by either rejection.
	if got := countStoredDescriptors(t, ctx, dsn); got != 0 {
		t.Fatalf("stored descriptors after never-bill-0 rejections = %d, want 0", got)
	}
}

// TestGateway_DescriptorOnboard_RejectsUnmeterableVendor proves a descriptor whose live probe
// cannot complete (unreachable vendor) is refused 422 (gate) and NOTHING is persisted — a vendor
// that cannot be proven metered never goes live.
func TestGateway_DescriptorOnboard_RejectsUnmeterableVendor(t *testing.T) {
	ctx := context.Background()

	// A dead upstream: start a server, capture its URL, then close it so the probe's chat egress
	// fails with a connection error — the live probe cannot prove conformance.
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL
	dead.Close()

	dsn := filepath.Join(t.TempDir(), "meter.db")
	gw := buildDescriptorGateway(t, dsn)
	defer gw.Close()

	srv := httptest.NewServer(gw.Handler)
	defer srv.Close()
	client := srv.Client()
	providerBearer := mintProviderTenant(t, ctx, gw.Runtime)

	var res onboardsvc.OnboardResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/providers/onboard/descriptor", providerBearer,
		descriptorBody(onboardedBundle(deadURL), operatorSecret), http.StatusUnprocessableEntity, &res)
	if res.OK || res.Stage != string(onboardsvc.StageGate) {
		t.Fatalf("unmeterable onboard = %+v, want ok=false stage=gate", res)
	}
	if got := countStoredDescriptors(t, ctx, dsn); got != 0 {
		t.Fatalf("stored descriptors after probe failure = %d, want 0", got)
	}
	// The catalog never registered the vendor.
	if _, _, _, ok := gw.Catalog.Route(onbModel); ok {
		t.Fatalf("a probe-failed vendor became routable — it must not")
	}
}

// TestGateway_DescriptorOnboard_GatedToProviders proves the descriptor surface reuses the SAME
// RequireProvider gate: a non-provider Bearer is 403 and no Bearer is 401, both BEFORE anything is
// stored; only a provider Bearer can submit.
func TestGateway_DescriptorOnboard_GatedToProviders(t *testing.T) {
	ctx := context.Background()
	up := metertest.NewUpstream()
	defer up.Close()

	dsn := filepath.Join(t.TempDir(), "meter.db")
	gw := buildDescriptorGateway(t, dsn)
	defer gw.Close()

	srv := httptest.NewServer(gw.Handler)
	defer srv.Close()
	client := srv.Client()

	sub := descriptorBody(onboardedBundle(up.URL()), operatorSecret)

	// (a) NON-PROVIDER consumer → 403.
	var signup core.SignupResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/signup", "",
		core.SignupRequest{DisplayName: "Consumer Co"}, http.StatusCreated, &signup)
	consumerBearer := signup.Data.APIKey
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/providers/onboard/descriptor", consumerBearer,
		sub, http.StatusForbidden, nil)

	// (b) UNAUTHENTICATED → 401.
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/providers/onboard/descriptor", "",
		sub, http.StatusUnauthorized, nil)

	// The refusals left the descriptor store UNTOUCHED — the gate ran before the service.
	if got := countStoredDescriptors(t, ctx, dsn); got != 0 {
		t.Fatalf("descriptor store not untouched after 403/401: %d present, want 0", got)
	}

	// (c) PROVIDER → 201.
	providerBearer := mintProviderTenant(t, ctx, gw.Runtime)
	var onb onboardsvc.OnboardResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/providers/onboard/descriptor", providerBearer,
		sub, http.StatusCreated, &onb)
	if !onb.OK || onb.Slug != onbSlug {
		t.Fatalf("provider descriptor onboard = %+v, want ok=true slug=%q", onb, onbSlug)
	}
	if got := countStoredDescriptors(t, ctx, dsn); got != 1 {
		t.Fatalf("stored descriptors after provider onboard = %d, want 1", got)
	}
}

// assertOwner opens a read handle over the durable descriptor store and asserts the vendor's
// owner-attribution equals want.
func assertOwner(t *testing.T, ctx context.Context, dsn, vendor, want string) {
	t.Helper()
	store, err := descstore.Open(metering.BackendSQLite, dsn)
	if err != nil {
		t.Fatalf("open descriptor store: %v", err)
	}
	defer store.Close()
	owner, ok, err := store.OwnerOf(ctx, vendor)
	if err != nil {
		t.Fatalf("OwnerOf(%q): %v", vendor, err)
	}
	if !ok || owner != want {
		t.Fatalf("descriptor %q owner = %q (ok=%v), want %q", vendor, owner, ok, want)
	}
}
