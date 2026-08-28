package onboardsvc

// claude.go is the PRODUCTION DescriptorGenerator: a single stateless Claude API call that
// reads a provider's published API docs and emits an adapter.Onboarding bundle as STRUCTURED
// OUTPUT (docs/design/two-sided-supply.md §2.1-§2.2). Grounded in the claude-api skill:
//
//   - Model claude-opus-5 (the skill's non-negotiable default; $5/$25 per MTok). Descriptor
//     generation is a bounded, schema-constrained emission — one POST /v1/messages, no agent
//     loop, no Tool Runner (§2.2).
//   - output_config.format = a JSON schema derived from schema.go's ProviderDescriptor, so
//     Claude cannot emit a field the schema lacks — and there IS no metering/tenant field to
//     emit (the primary guardrail, §2.4).
//   - the web_fetch_20260209 server tool (dynamic-filtering variant for Opus-class models) so
//     Claude reads the provider's docs URL. web_fetch only fetches URLs already present in the
//     conversation, so the submitted docs URL is placed in the prompt (skill: Server Tools QR).
//
// It is deliberately implemented over net/http (no new module dependency in this
// metering-sensitive gateway; freerouter is already an HTTP service). The call is freerouter's
// OWN inference spend (onboarding cost of doing business) — entirely separate from the metered
// consumer path, touching no tenant sub-wallet (§2.2). Claude NEVER receives the provider
// secret: GenerateInput carries only key_env/scheme (S-4). The untrusted structured output is
// scanned+parsed through onboarding.ValidateRaw before it is returned, so an injected
// metering/tenant key that json.Unmarshal would silently drop is caught here (§2.4).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/onboarding"
)

const (
	// DefaultAnthropicBaseURL is the first-party Claude API root.
	DefaultAnthropicBaseURL = "https://api.anthropic.com"
	// DefaultModel is the skill's non-negotiable default for descriptor generation.
	DefaultModel     = "claude-opus-5"
	anthropicVersion = "2023-06-01"
)

// ClaudeGenerator is the production DescriptorGenerator backed by the Claude API. APIKey is
// required (never persisted; read from ANTHROPIC_API_KEY at boot). BaseURL/Model/HTTP default
// to the first-party API, claude-opus-5, and a 120s client.
type ClaudeGenerator struct {
	APIKey  string
	BaseURL string
	Model   string
	HTTP    *http.Client
}

// NewClaudeGenerator builds a generator with production defaults. apiKey must be non-empty.
func NewClaudeGenerator(apiKey string) *ClaudeGenerator {
	return &ClaudeGenerator{
		APIKey:  apiKey,
		BaseURL: DefaultAnthropicBaseURL,
		Model:   DefaultModel,
		HTTP:    &http.Client{Timeout: 120 * time.Second},
	}
}

func (g *ClaudeGenerator) baseURL() string {
	if g.BaseURL != "" {
		return g.BaseURL
	}
	return DefaultAnthropicBaseURL
}

func (g *ClaudeGenerator) model() string {
	if g.Model != "" {
		return g.Model
	}
	return DefaultModel
}

func (g *ClaudeGenerator) httpClient() *http.Client {
	if g.HTTP != nil {
		return g.HTTP
	}
	return &http.Client{Timeout: 120 * time.Second}
}

// Generate performs the single structured-output Claude call and returns the gated-ready
// descriptor bundle. The returned bundle has already passed the runtime metering-leak scan
// (onboarding.ValidateRaw); the caller still runs the full onboarding.Gate (live probe + seam
// proof) before anything goes live.
func (g *ClaudeGenerator) Generate(ctx context.Context, in GenerateInput) (adapter.Onboarding, error) {
	if strings.TrimSpace(g.APIKey) == "" {
		return adapter.Onboarding{}, fmt.Errorf("onboardsvc: Claude generator requires an API key (set ANTHROPIC_API_KEY)")
	}
	reqBody := g.buildRequest(in)
	raw, err := json.Marshal(reqBody)
	if err != nil {
		return adapter.Onboarding{}, fmt.Errorf("onboardsvc: marshal claude request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, g.baseURL()+"/v1/messages", bytes.NewReader(raw))
	if err != nil {
		return adapter.Onboarding{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-api-key", g.APIKey)
	httpReq.Header.Set("anthropic-version", anthropicVersion)

	resp, err := g.httpClient().Do(httpReq)
	if err != nil {
		return adapter.Onboarding{}, fmt.Errorf("onboardsvc: claude call: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return adapter.Onboarding{}, fmt.Errorf("onboardsvc: claude call -> %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var mr messagesResponse
	if err := json.Unmarshal(body, &mr); err != nil {
		return adapter.Onboarding{}, fmt.Errorf("onboardsvc: decode claude response: %w", err)
	}
	descJSON := mr.structuredJSON()
	if strings.TrimSpace(descJSON) == "" {
		return adapter.Onboarding{}, fmt.Errorf("onboardsvc: claude returned no structured descriptor (stop_reason=%q)", mr.StopReason)
	}

	// Scan the UNTRUSTED structured output for an injected metering/tenant key AND parse it —
	// unmarshalling into the typed struct alone would silently drop such a key (§2.4).
	onb, err := onboarding.ValidateRaw([]byte(descJSON))
	if err != nil {
		return adapter.Onboarding{}, fmt.Errorf("onboardsvc: generated descriptor failed validation: %w", err)
	}
	return onb, nil
}

// buildRequest assembles the /v1/messages body: the structured-output descriptor schema, the
// web_fetch server tool, and a prompt carrying the provider's surface + docs URL. The secret
// is never included — only key_env/scheme (S-4).
func (g *ClaudeGenerator) buildRequest(in GenerateInput) map[string]any {
	return map[string]any{
		"model":      g.model(),
		"max_tokens": 8192,
		"thinking":   map[string]any{"type": "adaptive"},
		"system":     systemPrompt,
		"tools": []map[string]any{
			{"type": "web_fetch_20260209", "name": "web_fetch", "max_uses": 5},
		},
		"output_config": map[string]any{
			"effort": "high",
			"format": map[string]any{
				"type":   "json_schema",
				"name":   "provider_onboarding",
				"schema": onboardingJSONSchema,
			},
		},
		"messages": []map[string]any{
			{"role": "user", "content": userPrompt(in)},
		},
	}
}

// messagesResponse is the minimal shape of a /v1/messages response this generator reads.
type messagesResponse struct {
	StopReason string `json:"stop_reason"`
	Content    []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
}

// structuredJSON concatenates the text blocks of the final message — where a structured-output
// response places the emitted JSON.
func (m messagesResponse) structuredJSON() string {
	var b strings.Builder
	for _, c := range m.Content {
		if c.Type == "text" {
			b.WriteString(c.Text)
		}
	}
	return strings.TrimSpace(b.String())
}

const systemPrompt = `You are a provider-onboarding assistant for an OpenAI-compatible inference marketplace. ` +
	`Read the provider's published API documentation (use the web_fetch tool on the docs URL you are given) and ` +
	`emit a single provider descriptor as structured output that conforms exactly to the given JSON schema. ` +
	`The descriptor is a PURE TRANSLATOR: it describes only how to speak OpenAI-compatible chat to this vendor ` +
	`(base_url, auth scheme, wire paths, field renames, discovery mode, model list). ` +
	`You are NEVER given, and must NEVER invent, any secret, API key, price a customer is charged, balance, wallet, ` +
	`tenant, or billing field — those belong to the metering system, not the descriptor. ` +
	`auth.key_env is only the NAME of an environment variable, never a key value. ` +
	`Prefer discovery "openai_list" when the vendor exposes a standard OpenAI /models list; otherwise "static" with ` +
	`the model list provided inline. Model ids must be prefixed with the provider slug (e.g. "acme/model-name").`

// userPrompt places the provider's submitted surface + docs URL in the conversation so
// web_fetch can read it (web_fetch only fetches URLs already present in the conversation).
func userPrompt(in GenerateInput) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Onboard this OpenAI-compatible inference provider.\n\n")
	fmt.Fprintf(&b, "Published API docs URL (fetch this): %s\n", in.DocsURL)
	fmt.Fprintf(&b, "base_url: %s\n", in.BaseURL)
	if in.Scheme != "" {
		fmt.Fprintf(&b, "auth scheme: %s\n", in.Scheme)
	}
	if in.HeaderName != "" {
		fmt.Fprintf(&b, "auth header name: %s\n", in.HeaderName)
	}
	if in.QueryParam != "" {
		fmt.Fprintf(&b, "auth query param: %s\n", in.QueryParam)
	}
	if in.KeyEnv != "" {
		fmt.Fprintf(&b, "auth key_env (env-var reference only, NOT the key): %s\n", in.KeyEnv)
	}
	if in.Streaming != "" {
		fmt.Fprintf(&b, "streaming: %s\n", in.Streaming)
	}
	if in.Sample != "" {
		fmt.Fprintf(&b, "\nSample request/response the provider pasted:\n%s\n", in.Sample)
	}
	if len(in.Models) > 0 {
		fmt.Fprintf(&b, "\nThe provider entered %d model(s) in-app for static discovery; include them.\n", len(in.Models))
	}
	return b.String()
}

// onboardingJSONSchema is the structured-output schema, derived from schema.go's
// ProviderDescriptor/OpenAICompat/DataPolicy/Model. It has no cost/tenant/balance/byok field —
// so Claude structurally cannot emit one (§2.4). additionalProperties:false everywhere keeps
// the output a pure translator.
var onboardingJSONSchema = map[string]any{
	"type":                 "object",
	"additionalProperties": false,
	"required":             []string{"provider", "models"},
	"properties": map[string]any{
		"provider": map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"slug", "display_name", "base_url", "auth", "openai_compat", "data_policy"},
			"properties": map[string]any{
				"slug":         map[string]any{"type": "string"},
				"display_name": map[string]any{"type": "string"},
				"icon_url":     map[string]any{"type": "string"},
				"base_url":     map[string]any{"type": "string"},
				"auth": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"scheme"},
					"properties": map[string]any{
						"scheme":            map[string]any{"type": "string", "enum": []string{"bearer", "header", "query", "none"}},
						"credential_source": map[string]any{"type": "string", "enum": []string{"operator", "byok"}},
						"header_name":       map[string]any{"type": "string"},
						"query_param":       map[string]any{"type": "string"},
						"key_env":           map[string]any{"type": "string"},
					},
				},
				"openai_compat": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"chat_completions_path", "discovery", "streaming"},
					"properties": map[string]any{
						"chat_completions_path": map[string]any{"type": "string"},
						"models_path":           map[string]any{"type": "string"},
						"discovery":             map[string]any{"type": "string", "enum": []string{"openai_list", "static", "none"}},
						"streaming":             map[string]any{"type": "string", "enum": []string{"sse", "none"}},
						"supports":              map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						"field_map":             map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}},
						"unsupported_params":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						"finish_reason_map":     map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}},
					},
				},
				"data_policy": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"retention", "trains_on_prompts"},
					"properties": map[string]any{
						"retention":         map[string]any{"type": "string"},
						"trains_on_prompts": map[string]any{"type": "boolean"},
						"tos_url":           map[string]any{"type": "string"},
						"regions":           map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					},
				},
			},
		},
		"models": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"id", "name", "context_length"},
				"properties": map[string]any{
					"id":             map[string]any{"type": "string"},
					"canonical_slug": map[string]any{"type": "string"},
					"name":           map[string]any{"type": "string"},
					"description":    map[string]any{"type": "string"},
					"context_length": map[string]any{"type": "integer"},
					"pricing": map[string]any{
						"type":                 "object",
						"additionalProperties": false,
						"properties": map[string]any{
							"prompt":     map[string]any{"type": "string"},
							"completion": map[string]any{"type": "string"},
							"request":    map[string]any{"type": "string"},
						},
					},
				},
			},
		},
	},
}

// Compile-time proof the Claude generator satisfies the DescriptorGenerator seam.
var _ DescriptorGenerator = (*ClaudeGenerator)(nil)
