package gateway_test

// GROUND SOURCE for freerouter-9b6: a runtime-onboarded vendor goes live WITHOUT a restart.
// Unlike onboard_mount_test.go (which proves the persisted descriptor is routable at the NEXT
// cold start), this drives ONE gateway process end-to-end:
//
//   - real gateway.Build (the exact wiring cmd/freerouter runs) over a REAL, DURABLE SQLite file
//   - a provider onboards a NEW vendor via the REAL POST /api/v1/providers/onboard endpoint
//     (generate → gate: Validate + live probe + a REAL seam-metering proof → persist → hot-register)
//   - IN THE SAME PROCESS, no reopen, a consumer signs up, tops up, and a metered chat ROUTES
//     through the just-onboarded vendor and settles into the linked ledger at its declared price
//   - THEN a second gateway reopened over the same file also routes it (durability unbroken)
//
// This is the "self-serve" claim: onboarding makes a vendor live now, not at the next restart.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/gateway"
	"github.com/3dl-dev/freerouter/internal/metertest"
	"github.com/3dl-dev/freerouter/internal/onboardsvc"
)

// TestGateway_OnboardEndpoint_LiveRoutableSameProcess proves a runtime-onboarded vendor is
// Route()-able in the SAME gateway process — no restart — and is also durable.
func TestGateway_OnboardEndpoint_LiveRoutableSameProcess(t *testing.T) {
	ctx := context.Background()
	up := metertest.NewUpstream() // 1000 prompt / 500 completion tokens, deterministic
	defer up.Close()

	dsn := filepath.Join(t.TempDir(), "meter.db")
	getenv := func(k string) string {
		if k == onbKeyEnv {
			return operatorSecret
		}
		return ""
	}

	// ---- ONE process: boot with a fake generator, onboard a NEW vendor at runtime ----
	gw, err := gateway.Build(ctx, gateway.Config{
		Backend:          "sqlite",
		DSN:              dsn,
		ListenAddr:       ":0",
		Getenv:           getenv,
		OnboardGenerator: fakeGenerator{bundle: onboardedBundle(up.URL())},
		// NO Providers: the onboarded model is routable ONLY via the runtime onboard hot-register.
	})
	if err != nil {
		t.Fatalf("gateway.Build: %v", err)
	}
	defer gw.Close()

	srv := httptest.NewServer(gw.Handler)
	defer srv.Close()
	client := srv.Client()

	// Before onboarding, the model is unknown to the live catalog — nothing routes it yet.
	if _, _, _, ok := gw.Catalog.Route(onbModel); ok {
		t.Fatalf("model %q routable before onboarding — the catalog started non-empty", onbModel)
	}

	// A provider onboards the vendor via the REAL endpoint (gated to providers, freerouter-b71).
	providerBearer := mintProviderTenant(t, ctx, gw.Runtime)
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

	// IMMEDIATELY (same process, no reopen) the live catalog now routes the onboarded model.
	if _, vendor, _, ok := gw.Catalog.Route(onbModel); !ok || vendor != onbSlug {
		t.Fatalf("onboarded model not routable in-process: ok=%v vendor=%q — hot-register did not land", ok, vendor)
	}

	// A consumer signs up, funds a sub-wallet, and routes a REAL metered chat through the vendor
	// that did not exist when this process booted — the self-serve proof.
	var signup core.SignupResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/signup", "",
		core.SignupRequest{DisplayName: "Buyer Co"}, http.StatusCreated, &signup)
	bearer := signup.Data.APIKey
	if bearer == "" {
		t.Fatal("signup returned no api_key")
	}
	var afterTopUp core.CreditsResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/credits/topup", bearer,
		core.TopUpRequest{AmountUSD: 1.00}, http.StatusOK, &afterTopUp)

	var chat meteredResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/chat/completions", bearer,
		core.ChatCompletionRequest{
			Model:    onbModel,
			Messages: []core.ChatMessage{{Role: "user", Content: core.TextContent("route through the just-onboarded vendor, no restart")}},
		}, http.StatusOK, &chat)

	const wantCost = 0.002 // 1000×$1/MTok + 500×$2/MTok, the onboarded descriptor's declared price
	if chat.Usage.PromptTokens != 1000 || chat.Usage.CompletionTokens != 500 {
		t.Fatalf("routed chat tokens = %d/%d, want 1000/500 — live-onboarded vendor did not route", chat.Usage.PromptTokens, chat.Usage.CompletionTokens)
	}
	if diff := chat.Usage.Cost - wantCost; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("routed chat settled cost = %v, want %v (declared price, metered into the ledger)", chat.Usage.Cost, wantCost)
	}
	if got := up.LastAuthorization(); got != "Bearer "+operatorSecret {
		t.Errorf("onboarded vendor egress Authorization = %q, want the operator secret staged at onboard", got)
	}

	// The settled cost debited the consumer's sub-wallet through the linked ledger (no freerouter
	// bookkeeping): $1.00 funded (1_000_000 µUSD) − $0.002 settled (2_000 µUSD).
	var credits core.CreditsResponse
	doJSON(t, client, http.MethodGet, srv.URL+"/api/v1/credits", bearer, nil, http.StatusOK, &credits)
	if credits.Data.BalanceMicro != 1_000_000-2_000 {
		t.Fatalf("consumer balance after routed chat = %d µUSD, want %d", credits.Data.BalanceMicro, 1_000_000-2_000)
	}

	// ---- durability unbroken: a SECOND gateway reopened over the SAME file also routes it ----
	gw2, err := gateway.Build(ctx, gateway.Config{
		Backend:    "sqlite",
		DSN:        dsn,
		ListenAddr: ":0",
		Getenv:     getenv,
	})
	if err != nil {
		t.Fatalf("gateway.Build (reopen): %v", err)
	}
	defer gw2.Close()
	if _, vendor, _, ok := gw2.Catalog.Route(onbModel); !ok || vendor != onbSlug {
		t.Fatalf("onboarded model not routable after reopen: ok=%v vendor=%q — persistence broke", ok, vendor)
	}
}
