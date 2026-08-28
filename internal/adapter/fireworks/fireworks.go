// Package fireworks is an adapter.Provider for Fireworks AI (https://fireworks.ai),
// EMITTED by the onboard-vendor skill (.claude/skills/onboard-vendor) from Fireworks'
// published OpenAI-compatible API surface (https://api.fireworks.ai/inference/v1), as part
// of the model/provider-breadth epic (OpenRouter-parity #2).
//
// Fireworks is a BEARER-keyed OpenAI-compatible vendor: the standard /chat/completions +
// /models paths, SSE streaming, an identity field-map. Its egress model ids are namespaced
// as "accounts/fireworks/models/NAME"; the curated catalog carries that egress id alongside
// the canonical author-namespaced catalog id, so a model Fireworks shares with another vendor
// coexists as two routable endpoints (the breadth × routing payoff of epic #2).
//
// BOUNDARY (identical to every adapter): this package NEVER meters. It computes no cost,
// stores no usage, models no tenant. Token counts are relayed, not priced. Pricing it stamps
// is the operator's LIST PRICE display metadata; the in-repo meter enforces the billed unit at
// egress as a separate seam (docs/design/contract.md). The bearer secret is never a field of
// this package — it is resolved by the meter and injected per-call via
// adapter.ProviderCredential, applied on the wire only through adapter.ApplyAuth.
package fireworks

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/3dl-dev/freerouter/internal/adapter"
)

// Slug is this vendor's routing id (the credential vendor at egress).
const Slug = "fireworks"

// DefaultBaseURL is Fireworks' OpenAI-compatible root: /chat/completions and /models beneath it.
const DefaultBaseURL = "https://api.fireworks.ai/inference/v1"

// KeyEnv is the REFERENCE to where the operator's Fireworks key is read from — never the key.
const KeyEnv = "FIREWORKS_API_KEY"

// Adapter implements adapter.Provider against the Fireworks AI API.
type Adapter struct {
	BaseURL string
	HTTP    *http.Client
}

// New builds the adapter with sane defaults.
func New() *Adapter {
	return &Adapter{BaseURL: DefaultBaseURL, HTTP: http.DefaultClient}
}

func (a *Adapter) baseURL() string {
	if a.BaseURL != "" {
		return a.BaseURL
	}
	return DefaultBaseURL
}

func (a *Adapter) httpClient() *http.Client {
	if a.HTTP != nil {
		return a.HTTP
	}
	return http.DefaultClient
}

// Descriptor returns the normalized provider descriptor (oracle §4): BEARER auth against the
// operator-held key (referenced by KeyEnv, never the secret), the standard OpenAI chat/models
// paths, SSE streaming, and an identity field-map.
func (a *Adapter) Descriptor() adapter.ProviderDescriptor {
	return adapter.ProviderDescriptor{
		Slug:        Slug,
		DisplayName: "Fireworks AI",
		BaseURL:     a.baseURL(),
		Auth: adapter.Auth{
			Scheme:           "bearer",
			CredentialSource: "operator",
			KeyEnv:           KeyEnv,
		},
		OpenAICompat: adapter.OpenAICompat{
			ChatCompletionsPath: "/chat/completions",
			ModelsPath:          "/models",
			Discovery:           "static",
			Streaming:           "sse",
			Supports:            []string{"tools", "tool_choice", "response_format", "stream"},
			FieldMap:            map[string]string{},
			UnsupportedParams:   []string{},
			FinishReasonMap:     map[string]string{},
		},
		DataPolicy: adapter.DataPolicy{
			Retention:       "unknown",
			TrainsOnPrompts: false,
			TosURL:          "https://fireworks.ai/terms-of-service",
			Regions:         []string{"us"},
		},
	}
}

// curatedModel is one operator-curated catalog entry: the canonical author-namespaced catalog
// id (coexistence key), the vendor's own egress model id, context window, and the vendor's REAL
// published list price as USD-per-token decimal strings.
type curatedModel struct {
	canonicalID  string
	vendorID     string
	name         string
	contextLen   int
	inputPerTok  string
	outputPerTok string
}

// curatedModels is Fireworks' curated catalog. Prices are Fireworks' published serverless
// PER-SIZE tiers (https://docs.fireworks.ai/serverless/pricing): >16B dense (Llama 70B) at
// $0.90/1M and 4B–16B (Llama 8B) at $0.20/1M, unified across input/output, expressed here
// per-token. DeepSeek V3 is deliberately OMITTED: Fireworks does not publish an explicit
// per-token rate for it (the size tiers don't cleanly bracket a 671B MoE), and stamping a
// guessed price would violate never-bill-0's sibling rule (never bill a FABRICATED rate).
// Fireworks' discovery omits pricing, so the catalog is curated.
var curatedModels = []curatedModel{
	{
		canonicalID:  "meta-llama/llama-3.3-70b-instruct",
		vendorID:     "accounts/fireworks/models/llama-v3p3-70b-instruct",
		name:         "Meta Llama 3.3 70B Instruct",
		contextLen:   131072,
		inputPerTok:  "0.0000009",
		outputPerTok: "0.0000009",
	},
	{
		canonicalID:  "meta-llama/llama-3.1-8b-instruct",
		vendorID:     "accounts/fireworks/models/llama-v3p1-8b-instruct",
		name:         "Meta Llama 3.1 8B Instruct",
		contextLen:   131072,
		inputPerTok:  "0.0000002",
		outputPerTok: "0.0000002",
	},
}

// Models returns the curated catalog NORMALIZED to the oracle Model shape (§1.3), each stamped
// with the operator's LIST PRICE (display metadata; no charge computed). Offline + deterministic.
func (a *Adapter) Models(_ context.Context) ([]adapter.Model, error) {
	out := make([]adapter.Model, 0, len(curatedModels))
	for _, cm := range curatedModels {
		out = append(out, adapter.Model{
			ID:            cm.canonicalID,
			CanonicalSlug: cm.canonicalID,
			Egress:        cm.vendorID, // vendor-native wire id the router POSTs (freerouter-45f)
			HuggingFaceID: nil,
			Name:          cm.name,
			ContextLength: cm.contextLen,
			Architecture: adapter.Architecture{
				InputModalities:  []string{"text"},
				OutputModalities: []string{"text"},
				Tokenizer:        "Other",
				InstructType:     nil,
			},
			Pricing: adapter.Pricing{
				Prompt:     cm.inputPerTok,
				Completion: cm.outputPerTok,
				Request:    "0",
			},
			TopProvider: adapter.TopProvider{
				ContextLength: cm.contextLen,
				IsModerated:   false,
			},
			PerRequestLimits:    nil,
			SupportedParameters: []string{"max_tokens", "temperature", "top_p", "stop", "stream", "tools", "tool_choice", "response_format"},
		})
	}
	return out, nil
}

// Chat performs one non-streaming OpenAI-compatible round-trip against Fireworks, injecting the
// seam-resolved bearer at egress and normalizing finish_reason. It computes NO cost.
func (a *Adapter) Chat(ctx context.Context, in adapter.ChatRequest) (adapter.ChatResponse, error) {
	in.Stream = false
	body, err := a.buildBody(in)
	if err != nil {
		return adapter.ChatResponse{}, err
	}
	resp, err := a.post(ctx, body)
	if err != nil {
		return adapter.ChatResponse{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return adapter.ChatResponse{}, fmt.Errorf("fireworks: chat -> %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out adapter.ChatResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return adapter.ChatResponse{}, fmt.Errorf("fireworks: decode chat: %w", err)
	}
	frm := a.Descriptor().OpenAICompat.FinishReasonMap
	for i := range out.Choices {
		out.Choices[i].FinishReason = adapter.ApplyFinishReason(out.Choices[i].FinishReason, frm)
	}
	return out, nil
}

// ChatStream performs a streaming round-trip, invoking sink per normalized SSE chunk (flush-
// per-event), stopping at stream end / [DONE] / a sink error.
func (a *Adapter) ChatStream(ctx context.Context, in adapter.ChatRequest, sink func(adapter.ChatChunk) error) error {
	in.Stream = true
	body, err := a.buildBody(in)
	if err != nil {
		return err
	}
	resp, err := a.post(ctx, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("fireworks: stream -> %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	frm := a.Descriptor().OpenAICompat.FinishReasonMap
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "[DONE]" {
			break
		}
		var chunk adapter.ChatChunk
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			continue
		}
		for i := range chunk.Choices {
			if chunk.Choices[i].FinishReason != nil {
				fr := adapter.ApplyFinishReason(*chunk.Choices[i].FinishReason, frm)
				chunk.Choices[i].FinishReason = &fr
			}
		}
		if err := sink(chunk); err != nil {
			return err
		}
	}
	return sc.Err()
}

func (a *Adapter) buildBody(in adapter.ChatRequest) ([]byte, error) {
	m, err := in.ToMap()
	if err != nil {
		return nil, err
	}
	oc := a.Descriptor().OpenAICompat
	m = adapter.MapRequest(m, oc.FieldMap, oc.UnsupportedParams)
	return json.Marshal(m)
}

func (a *Adapter) post(ctx context.Context, body []byte) (*http.Response, error) {
	desc := a.Descriptor()
	u := a.baseURL() + desc.OpenAICompat.ChatCompletionsPath
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream, application/json")
	if secret, ok := adapter.ProviderCredential(ctx); ok {
		adapter.ApplyAuth(req, desc.Auth, secret)
	}
	resp, err := a.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("fireworks: post chat: %w", err)
	}
	return resp, nil
}

// Compile-time assertion that the emitted adapter satisfies the contract.
var _ adapter.Provider = (*Adapter)(nil)
