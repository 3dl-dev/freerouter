package gateway_test

// GROUND SOURCE (real DB, real HTTP): this test boots freerouter's REAL construction path
// (gateway.Build — the exact wiring cmd/freerouter runs) over a REAL, DURABLE SQLite file
// and drives the marketplace end-to-end over real HTTP against the built handler:
//
//	POST /api/v1/signup  → mint a nested tenant + key   (self-serve onboarding)
//	POST /api/v1/credits/topup → credit the sub-wallet  (test funds through the metering library's ledger)
//	GET  /api/v1/credits → wallet reads back the funds  (seam read of the durable store)
//	POST /chat/completions → a REAL metered completion  (Reserve→Credential→egress→Settle)
//	GET  /api/v1/credits → wallet is debited the settled cost
//	GET  /api/v1/generation?id= → the recorded usage event reads back
//
// Nothing is mocked at the meter boundary — the only stand-in is the provider upstream
// (metertest.Upstream), so no external secret/network is needed. The final section REOPENS
// a second gateway over the SAME SQLite file and reads the wallet back through it, proving
// the boot is STATELESS and the state lives in the durable backend — a restarted process is
// a real gateway over the same ledger, not a fresh in-memory fixture.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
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
)

const (
	modelID        = "mock/echo-1"
	vendorSlug     = "mock"
	operatorSecret = "sk-test-operator"
	// Declared list price: $1.00 / MTok input, $2.00 / MTok output. As USD-per-token
	// strings (oracle §1.3), that is 1e-6 and 2e-6.
	promptPerToken     = "0.000001"
	completionPerToken = "0.000002"
)

// mockOnboarding is a vendor expressed purely as CONFIG DATA (the generic descriptor-driven
// keystone): a static-discovery descriptor pointing at the mock upstream, with one inline
// model carrying a real declared list price.
func mockOnboarding(baseURL string) adapter.Onboarding {
	return adapter.Onboarding{
		Provider: adapter.ProviderDescriptor{
			Slug:        vendorSlug,
			DisplayName: "Mock Vendor",
			BaseURL:     baseURL,
			Auth: adapter.Auth{
				Scheme:           "bearer",
				CredentialSource: "operator",
				KeyEnv:           "MOCK_API_KEY",
			},
			OpenAICompat: adapter.OpenAICompat{
				ChatCompletionsPath: "/chat/completions",
				ModelsPath:          "/models",
				Discovery:           "static",
				Streaming:           "sse",
			},
			DataPolicy: adapter.DataPolicy{Retention: "unknown"},
		},
		Models: []adapter.Model{{
			ID:            modelID,
			CanonicalSlug: modelID,
			Name:          "Echo 1",
			ContextLength: 8192,
			Architecture: adapter.Architecture{
				InputModalities:  []string{"text"},
				OutputModalities: []string{"text"},
			},
			Pricing: adapter.Pricing{Prompt: promptPerToken, Completion: completionPerToken},
		}},
	}
}

// buildGateway boots a real gateway over a SQLite file at dsn, routing to the given upstream.
func buildGateway(t *testing.T, dsn, upstreamURL string) *gateway.Gateway {
	t.Helper()
	gw, err := gateway.Build(context.Background(), gateway.Config{
		Backend:    "sqlite",
		DSN:        dsn,
		ListenAddr: ":0",
		Providers: []gateway.ProviderConfig{{
			Onboarding:     mockOnboarding(upstreamURL),
			OperatorSecret: operatorSecret,
		}},
	})
	if err != nil {
		t.Fatalf("gateway.Build: %v", err)
	}
	return gw
}

func TestGateway_RealBoot_MeteredMarketplaceEndToEnd(t *testing.T) {
	up := metertest.NewUpstream() // 1000 prompt / 500 completion tokens, deterministic
	defer up.Close()

	dsn := filepath.Join(t.TempDir(), "meter.db")
	gw := buildGateway(t, dsn, up.URL())
	defer gw.Close()

	srv := httptest.NewServer(gw.Handler)
	defer srv.Close()
	client := srv.Client()

	// This is the REAL gateway, not the stub: a durable SQLite runtime is behind it.
	if got := gw.Runtime.Backend(); string(got) != "sqlite" {
		t.Fatalf("expected sqlite backend, got %q", got)
	}

	// (1) Signup — self-serve onboarding mints a nested tenant + one-time key.
	var signup core.SignupResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/signup", "",
		core.SignupRequest{DisplayName: "Acme Dev"}, http.StatusCreated, &signup)
	bearer := signup.Data.APIKey
	if bearer == "" {
		t.Fatal("signup returned no api_key")
	}
	if signup.Data.ParentAccountID != gateway.DefaultOperatorRootID {
		t.Errorf("expected tenant nested under %q, got %q", gateway.DefaultOperatorRootID, signup.Data.ParentAccountID)
	}

	// (2) Top-up $1.00 of test funds into the new tenant's sub-wallet.
	var afterTopUp core.CreditsResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/credits/topup", bearer,
		core.TopUpRequest{AmountUSD: 1.00}, http.StatusOK, &afterTopUp)
	if afterTopUp.Data.BalanceMicro != 1_000_000 {
		t.Fatalf("after top-up: expected 1_000_000 µUSD, got %d", afterTopUp.Data.BalanceMicro)
	}

	// (3) Wallet reads the funds back through the seam (GET /credits over the durable store).
	var credits core.CreditsResponse
	doJSON(t, client, http.MethodGet, srv.URL+"/api/v1/credits", bearer, nil, http.StatusOK, &credits)
	if credits.Data.BalanceMicro != 1_000_000 {
		t.Fatalf("GET /credits before chat: expected 1_000_000 µUSD, got %d", credits.Data.BalanceMicro)
	}

	// (4) A REAL metered completion: routed to the mock vendor, priced + settled by the meter.
	var chat meteredResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/chat/completions", bearer,
		core.ChatCompletionRequest{
			Model:    modelID,
			Messages: []core.ChatMessage{{Role: "user", Content: core.TextContent("hello there friend")}},
		}, http.StatusOK, &chat)

	// The provider-reported token counts are relayed; cost/is_byok are the meter's settled
	// numbers (the stub carries no such envelope — this proves the metered path ran).
	if chat.Usage.PromptTokens != 1000 || chat.Usage.CompletionTokens != 500 {
		t.Fatalf("relayed tokens = %d/%d, want 1000/500", chat.Usage.PromptTokens, chat.Usage.CompletionTokens)
	}
	// cost = 1000×$1/MTok + 500×$2/MTok = $0.002.
	const wantCost = 0.002
	if diff := chat.Usage.Cost - wantCost; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("settled cost = %v, want %v", chat.Usage.Cost, wantCost)
	}
	if chat.Usage.IsBYOK {
		t.Error("expected is_byok=false (operator custody)")
	}
	if chat.ID == "" {
		t.Fatal("metered completion returned no id (generation id)")
	}

	// The operator credential materialized at egress and rode out to the provider — never to
	// a tenant-facing surface.
	if got := up.LastAuthorization(); got != "Bearer "+operatorSecret {
		t.Errorf("upstream Authorization = %q, want %q", got, "Bearer "+operatorSecret)
	}

	// (5) Wallet is debited exactly the settled cost (2000 µUSD).
	var afterChat core.CreditsResponse
	doJSON(t, client, http.MethodGet, srv.URL+"/api/v1/credits", bearer, nil, http.StatusOK, &afterChat)
	if afterChat.Data.BalanceMicro != 1_000_000-2_000 {
		t.Fatalf("after chat: expected %d µUSD, got %d", 1_000_000-2_000, afterChat.Data.BalanceMicro)
	}

	// (6) The recorded usage event reads back per-request (GET /generation?id=).
	var gen core.GenerationResponse
	doJSON(t, client, http.MethodGet, srv.URL+"/api/v1/generation?id="+chat.ID, bearer, nil, http.StatusOK, &gen)
	if gen.Data.ID != chat.ID || gen.Data.TotalCost != wantCost {
		t.Fatalf("generation read = %+v, want id=%s cost=%v", gen.Data, chat.ID, wantCost)
	}

	// (7) DURABLE + STATELESS: reopen a SECOND gateway over the SAME SQLite file and read the
	// wallet back through it. A restarted process holding no in-memory state still resolves
	// the tenant and sees the debited balance — the ledger is the backend, not this process.
	if err := gw.Close(); err != nil {
		t.Fatalf("close first gateway: %v", err)
	}
	gw2 := buildGateway(t, dsn, up.URL())
	defer gw2.Close()
	srv2 := httptest.NewServer(gw2.Handler)
	defer srv2.Close()

	var reopened core.CreditsResponse
	doJSON(t, srv2.Client(), http.MethodGet, srv2.URL+"/api/v1/credits", bearer, nil, http.StatusOK, &reopened)
	if reopened.Data.BalanceMicro != 1_000_000-2_000 {
		t.Fatalf("after reopen: expected %d µUSD persisted, got %d", 1_000_000-2_000, reopened.Data.BalanceMicro)
	}
}

// TestGateway_DurableDescriptor_RoutableAcrossRestart is the freerouter-901 keystone proof:
// a vendor onboarded AT RUNTIME (its descriptor written to the durable store — no config file,
// NO compilation) becomes routable at the next cold start, and STAYS routable across a real
// process restart over the same durable backend. No config Providers are passed — the model is
// routable ONLY because gateway.Build cold-loads the stored descriptor, wraps it in the one
// generic adapter, and catalog.Registers it. The descriptor lives in the SAME SQLite file the
// meter uses (one physical store), so a single reopen proves BOTH the descriptor catalog and
// the ledger survive the restart. Nothing is mocked at the store boundary or the meter boundary.
func TestGateway_DurableDescriptor_RoutableAcrossRestart(t *testing.T) {
	ctx := context.Background()
	up := metertest.NewUpstream() // 1000 prompt / 500 completion tokens, deterministic
	defer up.Close()

	dsn := filepath.Join(t.TempDir(), "meter.db")
	const (
		durSlug   = "durable-mock"
		durModel  = "durable-mock/echo-1"
		durKeyEnv = "DURABLE_MOCK_KEY"
		durSecret = "sk-durable-operator"
	)

	// (0) ONBOARD A VENDOR AT RUNTIME: write its descriptor to the durable store. This is the
	// store the onboarding service (item D) writes; here the test stands in for that writer.
	onb := adapter.Onboarding{
		Provider: adapter.ProviderDescriptor{
			Slug:        durSlug,
			DisplayName: "Durable Mock",
			BaseURL:     up.URL(),
			Auth:        adapter.Auth{Scheme: "bearer", CredentialSource: "operator", KeyEnv: durKeyEnv},
			OpenAICompat: adapter.OpenAICompat{
				ChatCompletionsPath: "/chat/completions",
				Discovery:           "static",
				Streaming:           "sse",
			},
			DataPolicy: adapter.DataPolicy{Retention: "unknown"},
		},
		Models: []adapter.Model{{
			ID:            durModel,
			CanonicalSlug: durModel,
			Name:          "Echo 1",
			ContextLength: 8192,
			Architecture:  adapter.Architecture{InputModalities: []string{"text"}, OutputModalities: []string{"text"}},
			Pricing:       adapter.Pricing{Prompt: promptPerToken, Completion: completionPerToken},
		}},
	}
	store, err := descstore.Open(metering.BackendSQLite, dsn)
	if err != nil {
		t.Fatalf("open descriptor store: %v", err)
	}
	if err := store.Put(ctx, onb); err != nil {
		t.Fatalf("put descriptor: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close descriptor store: %v", err)
	}

	// The operator secret for the durable vendor is resolved from the environment via the
	// descriptor's Auth.KeyEnv — never from the store. Inject it deterministically.
	getenv := func(k string) string {
		if k == durKeyEnv {
			return durSecret
		}
		return ""
	}
	build := func() *gateway.Gateway {
		gw, err := gateway.Build(ctx, gateway.Config{
			Backend:    "sqlite",
			DSN:        dsn,
			ListenAddr: ":0",
			Getenv:     getenv,
			// NO Providers: the durable-mock model is routable ONLY via the durable store load.
		})
		if err != nil {
			t.Fatalf("gateway.Build: %v", err)
		}
		return gw
	}

	// ---- process 1: cold start loads the stored descriptor; a chat routes through it ----
	gw := build()
	srv := httptest.NewServer(gw.Handler)
	client := srv.Client()

	var signup core.SignupResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/signup", "",
		core.SignupRequest{DisplayName: "Durable Co"}, http.StatusCreated, &signup)
	bearer := signup.Data.APIKey
	var afterTopUp core.CreditsResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/credits/topup", bearer,
		core.TopUpRequest{AmountUSD: 1.00}, http.StatusOK, &afterTopUp)

	var chat meteredResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/chat/completions", bearer,
		core.ChatCompletionRequest{
			Model:    durModel,
			Messages: []core.ChatMessage{{Role: "user", Content: core.TextContent("hello there friend")}},
		}, http.StatusOK, &chat)
	const wantCost = 0.002 // 1000×$1/MTok + 500×$2/MTok
	if chat.Usage.PromptTokens != 1000 || chat.Usage.CompletionTokens != 500 {
		t.Fatalf("relayed tokens = %d/%d, want 1000/500 — durable descriptor not routed", chat.Usage.PromptTokens, chat.Usage.CompletionTokens)
	}
	if diff := chat.Usage.Cost - wantCost; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("settled cost = %v, want %v (durable descriptor's declared list price)", chat.Usage.Cost, wantCost)
	}
	if got := up.LastAuthorization(); got != "Bearer "+durSecret {
		t.Errorf("upstream Authorization = %q, want %q (operator secret resolved via KeyEnv)", got, "Bearer "+durSecret)
	}
	srv.Close()
	if err := gw.Close(); err != nil {
		t.Fatalf("close gw1: %v", err)
	}

	// ---- process 2: RESTART — a fresh gateway over the SAME file reloads the stored
	// descriptor from disk (a memory map could not survive this) and routes another chat. The
	// tenant + balance also persisted, so the same bearer keeps working. ----
	gw2 := build()
	defer gw2.Close()
	srv2 := httptest.NewServer(gw2.Handler)
	defer srv2.Close()

	var chat2 meteredResponse
	doJSON(t, srv2.Client(), http.MethodPost, srv2.URL+"/chat/completions", bearer,
		core.ChatCompletionRequest{
			Model:    durModel,
			Messages: []core.ChatMessage{{Role: "user", Content: core.TextContent("again after restart")}},
		}, http.StatusOK, &chat2)
	if chat2.Usage.PromptTokens != 1000 || chat2.Usage.CompletionTokens != 500 {
		t.Fatalf("after restart relayed tokens = %d/%d, want 1000/500 — durable descriptor did NOT survive the restart", chat2.Usage.PromptTokens, chat2.Usage.CompletionTokens)
	}
	if diff := chat2.Usage.Cost - wantCost; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("after restart settled cost = %v, want %v", chat2.Usage.Cost, wantCost)
	}
	if chat2.ID == "" {
		t.Fatal("after restart: metered completion returned no id")
	}
}

// TestGateway_RejectsInMemoryAsDefault guards the durable-storage invariant at the wiring
// layer: the shipped default backend is SQLite (durable), never in-memory.
func TestGateway_DefaultBackendIsDurable(t *testing.T) {
	cfg, err := gateway.LoadConfigFrom(func(string) string { return "" })
	if err != nil {
		t.Fatalf("LoadConfigFrom: %v", err)
	}
	if cfg.Backend != "sqlite" {
		t.Fatalf("default backend = %q, want sqlite (durable) — in-memory must never be the shipped default", cfg.Backend)
	}
	if cfg.DSN == "" {
		t.Fatal("default SQLite backend must carry a DSN")
	}
}

// TestConfig_NamesTableStorageBackend proves freerouter NAMES the Azure Table Storage
// backend and passes it (plus the connection string) straight through to the in-repo
// metering library — freerouter selects a backend by config, it never stands up storage. Choosing Table
// Storage is a pure config change: FREEROUTER_METER_BACKEND=tablestorage + a DSN.
func TestConfig_NamesTableStorageBackend(t *testing.T) {
	const connStr = "DefaultEndpointsProtocol=http;AccountName=devstoreaccount1;AccountKey=k;TableEndpoint=http://127.0.0.1:10002/devstoreaccount1;"
	env := map[string]string{
		gateway.EnvBackend: "tablestorage",
		gateway.EnvDSN:     connStr,
	}
	cfg, err := gateway.LoadConfigFrom(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("LoadConfigFrom: %v", err)
	}
	if string(cfg.Backend) != "tablestorage" {
		t.Fatalf("backend = %q, want tablestorage (freerouter names the meterlib backend)", cfg.Backend)
	}
	if cfg.DSN != connStr {
		t.Fatalf("DSN = %q, want the Azure connection string passed through unchanged", cfg.DSN)
	}
}

// TestGateway_TableStorageRequiresDSN proves the boot fails loudly when the Table Storage
// backend is selected without a connection string — a durable backend must never come up
// pointed at nothing.
func TestGateway_TableStorageRequiresDSN(t *testing.T) {
	env := map[string]string{gateway.EnvBackend: "tablestorage"} // no DSN
	cfg, err := gateway.LoadConfigFrom(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("LoadConfigFrom: %v", err)
	}
	if _, err := gateway.Build(context.Background(), cfg); err == nil {
		t.Fatal("Build with tablestorage backend and no DSN must error, got nil")
	}
}

// TestConfig_ProviderAccrualDefaultsOnWithDefaultSpread — accrual defaults ON with an unset
// spread (the core applies its 0.20 default), and an explicit off/spread override is honored.
func TestConfig_ProviderAccrualFlagAndSpread(t *testing.T) {
	// Defaults: unset env → accrual on, spread 0 (core falls back to DefaultOperatorSpread).
	def, err := gateway.LoadConfigFrom(func(string) string { return "" })
	if err != nil {
		t.Fatalf("LoadConfigFrom: %v", err)
	}
	if !def.ProviderAccrual {
		t.Fatal("provider accrual must default ON")
	}
	if def.OperatorSpread != 0 {
		t.Fatalf("default operator spread = %v, want 0 (core applies its default)", def.OperatorSpread)
	}

	// Explicit override: accrual off, custom spread.
	env := map[string]string{
		gateway.EnvProviderAccrual: "off",
		gateway.EnvOperatorSpread:  "0.30",
	}
	got, err := gateway.LoadConfigFrom(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("LoadConfigFrom: %v", err)
	}
	if got.ProviderAccrual {
		t.Fatal("FREEROUTER_PROVIDER_ACCRUAL=off must disable accrual")
	}
	if got.OperatorSpread != 0.30 {
		t.Fatalf("operator spread = %v, want 0.30", got.OperatorSpread)
	}
}

// meteredResponse is the metered /chat/completions envelope (id + settled usage). Declared
// locally so the test asserts the cost/is_byok fields that only the metered path emits.
type meteredResponse struct {
	ID    string `json:"id"`
	Model string `json:"model"`
	Usage struct {
		PromptTokens     int     `json:"prompt_tokens"`
		CompletionTokens int     `json:"completion_tokens"`
		TotalTokens      int     `json:"total_tokens"`
		Cost             float64 `json:"cost"`
		IsBYOK           bool    `json:"is_byok"`
	} `json:"usage"`
}

// doJSON performs one JSON round-trip against the gateway, asserting the status and decoding
// the response (when out != nil). A nil body sends no request body (GET).
func doJSON(t *testing.T, client *http.Client, method, url, bearer string, body any, wantStatus int, out any) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request: %v", err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != wantStatus {
		t.Fatalf("%s %s -> %d (want %d): %s", method, url, resp.StatusCode, wantStatus, raw)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatalf("decode %s %s response: %v (body: %s)", method, url, err, raw)
		}
	}
}
