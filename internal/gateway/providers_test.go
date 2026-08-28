package gateway_test

// GROUND SOURCE (real DB, real HTTP + a fake Converse client) for freerouter-fd1: BOTH
// directly-onboarded providers wired into the REAL gateway boot (gateway.Build — the exact path
// cmd/freerouter runs) over a REAL, DURABLE SQLite file, reachable through the un-bypassable
// metered path from boot:
//
//   - DeepInfra (OpenAI-compatible, operator bearer) is constructed from DEEPINFRA_API_KEY and
//     its catalog is LIVE-SLURPED at boot from a local httptest OpenAI server (DeepInfraBaseURL
//     points the adapter at it — no external network or real key).
//   - Bedrock (bespoke Converse, keyless-on-the-wire) is injected as a pre-built adapter over a
//     FAKE Converse client (no AWS network); the gateway registers it with a NON-EMPTY SENTINEL
//     operator credential so the router's Credential(ctx,tenant,"bedrock") resolves, while
//     Auth.Scheme "none" makes that sentinel a no-op at egress.
//
// The DoD proven here: GET /api/v1/models lists models from BOTH catalogs, and a metered chat to
// one DeepInfra model AND one Bedrock model each debits the tenant's in-repo metering ledger (Resolve→Settle,
// one usage event each). Nothing is mocked at the meter boundary — only the two vendors are local.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"

	"github.com/3dl-dev/freerouter/internal/adapter/bedrock"
	"github.com/3dl-dev/freerouter/internal/adapter/deepinfra"
	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/gateway"
	"github.com/3dl-dev/freerouter/internal/onboardsvc"
)

const (
	deepinfraKey     = "di-sk-test-operator"
	deepInfraModelID = "deepinfra/meta-llama/Meta-Llama-3.1-8B-Instruct"
	bedrockModelID   = "bedrock/claude-opus-4-8"
)

// deepInfraServer stands up a local server speaking DeepInfra's OpenAI-compatible wire: the
// list-envelope /models discovery (prices absent, as DeepInfra returns them) and a
// /chat/completions returning a deterministic usage envelope the seam settles against.
func deepInfraServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/models", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[` +
			`{"id":"meta-llama/Meta-Llama-3.1-8B-Instruct","object":"model","created":1733447754,"owned_by":"meta-llama"}]}`))
	})
	mux.HandleFunc("/chat/completions", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-di","object":"chat.completion","created":1782826230,` +
			`"model":"meta-llama/Meta-Llama-3.1-8B-Instruct","choices":[{"index":0,` +
			`"message":{"role":"assistant","content":"deepinfra pong"},"finish_reason":"stop"}],` +
			`"usage":{"prompt_tokens":1000,"completion_tokens":500,"total_tokens":1500}}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// fakeConverseClient is a minimal bedrock.ConverseAPI returning a scripted completion with real
// token usage — no AWS network. It lets the Bedrock adapter meter through the gateway's egress.
type fakeConverseClient struct{}

func (fakeConverseClient) Converse(_ context.Context, _ *bedrockruntime.ConverseInput, _ ...func(*bedrockruntime.Options)) (*bedrockruntime.ConverseOutput, error) {
	return &bedrockruntime.ConverseOutput{
		StopReason: brtypes.StopReasonEndTurn,
		Usage:      &brtypes.TokenUsage{InputTokens: aws.Int32(1000), OutputTokens: aws.Int32(500), TotalTokens: aws.Int32(1500)},
		Metrics:    &brtypes.ConverseMetrics{},
		Output: &brtypes.ConverseOutputMemberMessage{Value: brtypes.Message{
			Role:    brtypes.ConversationRoleAssistant,
			Content: []brtypes.ContentBlock{&brtypes.ContentBlockMemberText{Value: "bedrock pong"}},
		}},
	}, nil
}

// modelsList is the GET /api/v1/models envelope (oracle §1.3 {"data":[...]}), decoded just for
// the ids so the test can prove both catalogs are present.
type modelsList struct {
	Data []struct {
		ID string `json:"id"`
	} `json:"data"`
}

// TestGateway_BothProviders_WiredAndMetered is the freerouter-fd1 DoD proof.
func TestGateway_BothProviders_WiredAndMetered(t *testing.T) {
	di := deepInfraServer(t)

	dsn := filepath.Join(t.TempDir(), "meter.db")
	gw, err := gateway.Build(context.Background(), gateway.Config{
		Backend:    "sqlite",
		DSN:        dsn,
		ListenAddr: ":0",
		// DeepInfra key resolved from env (freerouter-native name); Bedrock injected as a fake.
		Getenv:           func(k string) string { return map[string]string{deepinfra.KeyEnv: deepinfraKey}[k] },
		DeepInfraBaseURL: di.URL,
		BedrockProvider:  bedrock.NewWithClients(fakeConverseClient{}, nil),
	})
	if err != nil {
		t.Fatalf("gateway.Build: %v", err)
	}
	defer gw.Close()

	srv := httptest.NewServer(gw.Handler)
	defer srv.Close()
	client := srv.Client()

	// (1) GET /models lists models from BOTH catalogs.
	var list modelsList
	doJSON(t, client, http.MethodGet, srv.URL+"/api/v1/models", "", nil, http.StatusOK, &list)
	present := map[string]bool{}
	for _, m := range list.Data {
		present[m.ID] = true
	}
	if !present[deepInfraModelID] {
		t.Errorf("GET /models missing DeepInfra model %q; got %+v", deepInfraModelID, list.Data)
	}
	if !present[bedrockModelID] {
		t.Errorf("GET /models missing Bedrock model %q; got %+v", bedrockModelID, list.Data)
	}

	// (2) Self-serve tenant + $10 of test funds (Bedrock claude-opus-4-8 lists at $5/$25 per MTok).
	var signup core.SignupResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/signup", "",
		core.SignupRequest{DisplayName: "Both Co"}, http.StatusCreated, &signup)
	bearer := signup.Data.APIKey
	if bearer == "" {
		t.Fatal("signup returned no api_key")
	}
	var topped core.CreditsResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/credits/topup", bearer,
		core.TopUpRequest{AmountUSD: 10.00}, http.StatusOK, &topped)
	startBal := topped.Data.BalanceMicro

	// (3) A metered chat to the DeepInfra model debits the ledger (Resolve→Settle).
	var diChat meteredResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/chat/completions", bearer,
		core.ChatCompletionRequest{
			Model:    deepInfraModelID,
			Messages: []core.ChatMessage{{Role: "user", Content: core.TextContent("hello deepinfra")}},
		}, http.StatusOK, &diChat)
	if diChat.Usage.PromptTokens != 1000 || diChat.Usage.CompletionTokens != 500 {
		t.Fatalf("deepinfra relayed tokens = %d/%d, want 1000/500", diChat.Usage.PromptTokens, diChat.Usage.CompletionTokens)
	}
	if diChat.Usage.Cost <= 0 {
		t.Errorf("deepinfra settled cost = %v, want > 0 (curated list price)", diChat.Usage.Cost)
	}
	if diChat.Usage.IsBYOK {
		t.Error("deepinfra is_byok = true, want false (operator custody)")
	}

	var afterDI core.CreditsResponse
	doJSON(t, client, http.MethodGet, srv.URL+"/api/v1/credits", bearer, nil, http.StatusOK, &afterDI)
	if afterDI.Data.BalanceMicro >= startBal {
		t.Fatalf("deepinfra chat did not debit ledger: before=%d after=%d", startBal, afterDI.Data.BalanceMicro)
	}
	diGen := diChat.ID
	if diGen == "" {
		t.Fatal("deepinfra metered chat returned no generation id")
	}

	// (4) A metered chat to the Bedrock model debits the ledger — proving the sentinel credential
	// satisfies the router's Credential gate while Auth.Scheme "none" keeps it a no-op at egress.
	var brChat meteredResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/chat/completions", bearer,
		core.ChatCompletionRequest{
			Model:    bedrockModelID,
			Messages: []core.ChatMessage{{Role: "user", Content: core.TextContent("hello bedrock")}},
		}, http.StatusOK, &brChat)
	if brChat.Usage.PromptTokens != 1000 || brChat.Usage.CompletionTokens != 500 {
		t.Fatalf("bedrock relayed tokens = %d/%d, want 1000/500", brChat.Usage.PromptTokens, brChat.Usage.CompletionTokens)
	}
	// cost = 1000×$5/MTok + 500×$25/MTok = $0.0175 (the curated Bedrock list price).
	const wantBedrockCost = 0.0175
	if diff := brChat.Usage.Cost - wantBedrockCost; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("bedrock settled cost = %v, want %v (curated list price over relayed tokens)", brChat.Usage.Cost, wantBedrockCost)
	}
	if brChat.Usage.IsBYOK {
		t.Error("bedrock is_byok = true, want false (operator custody)")
	}
	if brChat.ID == "" || brChat.ID == diGen {
		t.Fatalf("bedrock chat generation id = %q, want a fresh non-empty id (got deepinfra's %q)", brChat.ID, diGen)
	}

	var afterBR core.CreditsResponse
	doJSON(t, client, http.MethodGet, srv.URL+"/api/v1/credits", bearer, nil, http.StatusOK, &afterBR)
	if afterBR.Data.BalanceMicro >= afterDI.Data.BalanceMicro {
		t.Fatalf("bedrock chat did not debit ledger: before=%d after=%d", afterDI.Data.BalanceMicro, afterBR.Data.BalanceMicro)
	}

	// Each chat recorded its own usage event, readable back through the seam.
	var gen core.GenerationResponse
	doJSON(t, client, http.MethodGet, srv.URL+"/api/v1/generation?id="+brChat.ID, bearer, nil, http.StatusOK, &gen)
	if gen.Data.ID != brChat.ID {
		t.Errorf("bedrock generation read = %q, want %q", gen.Data.ID, brChat.ID)
	}
}

// TestGateway_ClaudePathSevered proves the runtime-Claude onboarding path is SEVERED in prod: even
// with ANTHROPIC_API_KEY present in the environment, gateway.Build constructs NO Claude generator,
// so the onboard endpoint degrades to its clean 503 — no live Claude spend can occur. (The config
// field is gone entirely; this asserts the boot no longer reads the env key either.) A provider
// Bearer is used so the request passes the provider gate and reaches the disabled 503 (not a 401).
func TestGateway_ClaudePathSevered(t *testing.T) {
	ctx := context.Background()
	dsn := filepath.Join(t.TempDir(), "meter.db")
	gw, err := gateway.Build(ctx, gateway.Config{
		Backend:    "sqlite",
		DSN:        dsn,
		ListenAddr: ":0",
		// ANTHROPIC_API_KEY is set in the environment but MUST be ignored (path severed).
		Getenv: func(k string) string {
			if k == "ANTHROPIC_API_KEY" {
				return "sk-ant-should-be-ignored"
			}
			return ""
		},
		// No OnboardGenerator injected → production wiring.
	})
	if err != nil {
		t.Fatalf("gateway.Build: %v", err)
	}
	defer gw.Close()

	srv := httptest.NewServer(gw.Handler)
	defer srv.Close()

	providerBearer := mintProviderTenant(t, ctx, gw.Runtime)
	var out onboardsvc.OnboardResponse
	doJSON(t, srv.Client(), http.MethodPost, srv.URL+"/api/v1/providers/onboard", providerBearer,
		onboardsvc.Submission{DocsURL: "https://vendor.example/docs", BaseURL: "https://vendor.example"},
		http.StatusServiceUnavailable, &out)
	if out.OK || out.Stage != "disabled" {
		t.Fatalf("onboard with ANTHROPIC_API_KEY set = %+v, want ok=false stage=disabled (Claude path severed)", out)
	}
}

// TestGateway_UnconfiguredProviders_NotRegistered proves the absent-creds contract: with neither
// DEEPINFRA_API_KEY nor AWS_REGION set, neither provider is registered and its models 404 (absent
// from GET /models), while the rest of the gateway still boots and serves.
func TestGateway_UnconfiguredProviders_NotRegistered(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "meter.db")
	gw, err := gateway.Build(context.Background(), gateway.Config{
		Backend:    "sqlite",
		DSN:        dsn,
		ListenAddr: ":0",
		Getenv:     func(string) string { return "" }, // no DeepInfra key, no AWS_REGION
	})
	if err != nil {
		t.Fatalf("gateway.Build: %v", err)
	}
	defer gw.Close()

	srv := httptest.NewServer(gw.Handler)
	defer srv.Close()

	var list modelsList
	doJSON(t, srv.Client(), http.MethodGet, srv.URL+"/api/v1/models", "", nil, http.StatusOK, &list)
	for _, m := range list.Data {
		if m.ID == deepInfraModelID || m.ID == bedrockModelID {
			t.Errorf("unconfigured provider model %q was registered; want absent", m.ID)
		}
	}
}

// TestGateway_DeepInfraSlurpFailure_BootSurvives proves §C's graceful degradation: when the
// DeepInfra catalog slurp fails at boot (here: the base URL points at a closed server), the boot
// does NOT crash — DeepInfra is simply skipped (its models 404) and the gateway serves normally.
func TestGateway_DeepInfraSlurpFailure_BootSurvives(t *testing.T) {
	// A server that is started then immediately closed → its URL refuses connections.
	dead := httptest.NewServer(http.NewServeMux())
	deadURL := dead.URL
	dead.Close()

	dsn := filepath.Join(t.TempDir(), "meter.db")
	gw, err := gateway.Build(context.Background(), gateway.Config{
		Backend:          "sqlite",
		DSN:              dsn,
		ListenAddr:       ":0",
		Getenv:           func(k string) string { return map[string]string{deepinfra.KeyEnv: deepinfraKey}[k] },
		DeepInfraBaseURL: deadURL,
	})
	if err != nil {
		t.Fatalf("gateway.Build must survive a DeepInfra slurp failure, got: %v", err)
	}
	defer gw.Close()

	// DeepInfra was skipped: its model is absent, but the gateway is otherwise live.
	if _, _, _, ok := gw.Catalog.Route(deepInfraModelID); ok {
		t.Error("DeepInfra model routable despite a failed slurp; want skipped")
	}
	srv := httptest.NewServer(gw.Handler)
	defer srv.Close()
	var signup core.SignupResponse
	doJSON(t, srv.Client(), http.MethodPost, srv.URL+"/api/v1/signup", "",
		core.SignupRequest{DisplayName: "Still Up"}, http.StatusCreated, &signup)
	if signup.Data.APIKey == "" {
		t.Fatal("gateway did not serve signup after a DeepInfra slurp failure")
	}
}
