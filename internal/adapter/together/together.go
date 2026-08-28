// Package together is an adapter.Provider for Together AI (https://together.ai),
// EMITTED by the onboard-vendor skill (.claude/skills/onboard-vendor) from Together's
// published OpenAI-compatible API surface (https://api.together.ai/v1). It is onboarded
// as part of the model/provider-breadth epic (OpenRouter-parity #2): breadth comes from
// onboarding being fast and mechanical — a vendor is DATA plus a thin translator.
//
// Together is a BEARER-keyed OpenAI-compatible vendor: the standard /chat/completions +
// /models paths, SSE streaming, an identity field-map (it is already OpenAI-shaped). The
// operator's key is referenced by KeyEnv (never the secret) and injected at egress through
// the seam credential, exactly like Groq.
//
// CATALOG IDS ARE CANONICAL (author-namespaced), not vendor-prefixed. OpenRouter's model
// ids are model-author-namespaced (e.g. "meta-llama/llama-3.3-70b-instruct") and the SERVING
// PROVIDER is a separate endpoint axis (catalog.Endpoint.Vendor). Emitting the canonical id
// is what lets two vendors that serve the SAME model coexist as two routable endpoints (the
// routing engine selects among them) — the breadth × routing payoff of epic #2. Each curated
// entry also carries the vendor's OWN egress model id (what the router POSTs as "model"); the
// live probe exercises that against the real API.
//
// BOUNDARY (identical to every adapter): this package NEVER meters. It computes no cost,
// stores no usage, models no tenant. Token counts in the vendor response are relayed, not
// priced. Pricing it stamps is the operator's LIST PRICE display metadata; the in-repo meter
// enforces the billed unit at egress as a separate seam (docs/design/contract.md). The bearer
// secret is never a field of this package — it is resolved by the meter and injected per-call
// via adapter.ProviderCredential, applied on the wire only through adapter.ApplyAuth.
package together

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

// Slug is this vendor's routing id (oracle §1.4 provider slug; the credential vendor at egress).
const Slug = "together"

// DefaultBaseURL is Together's OpenAI-compatible root: /chat/completions and /models beneath it.
const DefaultBaseURL = "https://api.together.ai/v1"

// KeyEnv is the REFERENCE to where the operator's Together key is read from — never the key.
// The descriptor carries only this reference; the secret is resolved by the in-repo meter at
// egress and injected via the request context.
const KeyEnv = "TOGETHER_API_KEY"

// Adapter implements adapter.Provider against the Together AI API.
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
// paths, SSE streaming, and an identity field-map (Together is already OpenAI-shaped).
// credential_source is "operator": the operator holds the root key and takes the spread; BYO-
// per-tenant is the meter's opt-in override, resolved at the seam, not encoded here.
func (a *Adapter) Descriptor() adapter.ProviderDescriptor {
	return adapter.ProviderDescriptor{
		Slug:        Slug,
		DisplayName: "Together AI",
		BaseURL:     a.baseURL(),
		Auth: adapter.Auth{
			Scheme:           "bearer",
			CredentialSource: "operator",
			KeyEnv:           KeyEnv, // reference only — the secret rides in via the seam
		},
		OpenAICompat: adapter.OpenAICompat{
			ChatCompletionsPath: "/chat/completions",
			ModelsPath:          "/models",
			Discovery:           "static", // curated canonical catalog (see curatedModels)
			Streaming:           "sse",
			Supports:            []string{"tools", "tool_choice", "response_format", "stream"},
			// Together is already OpenAI-compatible: no renames/drops/finish-reason remaps.
			// The maps are present-but-empty to show the mechanic is wired (fieldmap.go).
			FieldMap:          map[string]string{},
			UnsupportedParams: []string{},
			FinishReasonMap:   map[string]string{},
		},
		DataPolicy: adapter.DataPolicy{
			Retention:       "unknown",
			TrainsOnPrompts: false,
			TosURL:          "https://www.together.ai/terms-of-service",
			Regions:         []string{"us"},
		},
	}
}

// curatedModel is one operator-curated catalog entry for this vendor: the canonical author-
// namespaced id shown in the catalog (and the endpoint-coexistence key), the vendor's own
// egress model id, the context window, and the vendor's REAL published list price as USD-per-
// token decimal strings. Curated because Together's /models discovery reports no prices, and
// "0" while billable is the divergence the LIST PRICE stamp closes (never bill 0).
type curatedModel struct {
	canonicalID  string // catalog id (OpenRouter-style author/model); coexistence key
	vendorID     string // egress model id — what the router POSTs as "model"
	name         string
	contextLen   int
	inputPerTok  string // USD per prompt token (operator list price)
	outputPerTok string // USD per completion token (operator list price)
	quant        string // weight quantization Together serves this endpoint at (oracle PublicEndpoint.quantization); "" if unknown
}

// curatedModels is Together's curated catalog. Prices are Together's published serverless
// inference rates (https://www.together.ai/pricing): Llama 3.3 70B at $1.04/$1.04 per 1M
// tokens and Llama 3 8B (Lite) at $0.14/$0.14 per 1M tokens, expressed here per-token. A real
// deployment extends this list / overrides per model; what it must NOT do is leave "0" while
// billing a real rate.
var curatedModels = []curatedModel{
	{
		canonicalID:  "meta-llama/llama-3.3-70b-instruct",
		vendorID:     "meta-llama/Llama-3.3-70B-Instruct-Turbo",
		name:         "Meta Llama 3.3 70B Instruct",
		contextLen:   131072,
		inputPerTok:  "0.00000104",
		outputPerTok: "0.00000104",
		quant:        "fp8", // Together "-Turbo" endpoints are FP8-quantized (docs.together.ai)
	},
	{
		canonicalID:  "meta-llama/llama-3-8b-instruct",
		vendorID:     "meta-llama/Meta-Llama-3-8B-Instruct-Lite",
		name:         "Meta Llama 3 8B Instruct",
		contextLen:   8192,
		inputPerTok:  "0.00000014",
		outputPerTok: "0.00000014",
		quant:        "int4", // Together "-Lite" endpoints are INT4-quantized (docs.together.ai)
	},
}

// Models returns the curated catalog NORMALIZED to the oracle Model shape (§1.3), each stamped
// with the operator's declared LIST PRICE. Together's /models discovery omits pricing, so the
// catalog is curated (canonical ids + real published prices). Pricing here is DISPLAY metadata;
// no charge is computed. It performs no I/O and never fails — a deterministic offline catalog.
func (a *Adapter) Models(_ context.Context) ([]adapter.Model, error) {
	out := make([]adapter.Model, 0, len(curatedModels))
	for _, cm := range curatedModels {
		out = append(out, adapter.Model{
			ID:            cm.canonicalID, // canonical author/model (coexistence key)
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
			// LIST PRICE ONLY — operator display metadata (oracle §1.3: USD PER TOKEN as decimal
			// strings). This is the SINGLE source of price: the catalog displays it at GET /models
			// AND the linked meter settles against it via catalog.ListPriceToMeterPrice. No charge
			// is derived here; the adapter never meters.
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
			// Vendor-declared weight quantization (oracle PublicEndpoint.quantization). ENDPOINT-
			// level routing facet (json:"-" — never on /models); catalog.buildEndpoint lifts it to
			// Endpoint.Quantization so provider.quantizations can filter this endpoint end-to-end.
			Quantization: cm.quant,
		})
	}
	// Append the curated embedding models (embeddings.go) so the model→endpoint index routes +
	// prices them for the optional embeddings capability. Pure display metadata; no charge.
	out = append(out, embeddingModels()...)
	return out, nil
}

// Chat performs one non-streaming OpenAI-compatible round-trip against Together. It applies the
// descriptor's request field-map (data-driven), injects the seam-resolved bearer credential at
// egress, and normalizes each choice's finish_reason. It computes NO cost — the returned usage
// holds relayed token counts only.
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
		return adapter.ChatResponse{}, fmt.Errorf("together: chat -> %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out adapter.ChatResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return adapter.ChatResponse{}, fmt.Errorf("together: decode chat: %w", err)
	}
	frm := a.Descriptor().OpenAICompat.FinishReasonMap
	for i := range out.Choices {
		out.Choices[i].FinishReason = adapter.ApplyFinishReason(out.Choices[i].FinishReason, frm)
	}
	return out, nil
}

// ChatStream performs a streaming round-trip, invoking sink per normalized SSE chunk as it
// arrives (flush-per-event; no accumulation). It stops at the vendor stream end or a "[DONE]"
// sentinel, and stops early if sink returns an error.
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
		return fmt.Errorf("together: stream -> %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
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
			continue // tolerate keep-alives / non-JSON comments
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

// buildBody renders the request to its wire JSON, applying the descriptor's field-map via the
// adapter package's data-driven translator (unsupported-drop + rename).
func (a *Adapter) buildBody(in adapter.ChatRequest) ([]byte, error) {
	m, err := in.ToMap()
	if err != nil {
		return nil, err
	}
	oc := a.Descriptor().OpenAICompat
	m = adapter.MapRequest(m, oc.FieldMap, oc.UnsupportedParams)
	return json.Marshal(m)
}

// post builds and sends the chat request, injecting the seam-resolved bearer credential at
// egress per the descriptor's Auth scheme. The secret materializes only here, for the duration
// of the outbound call, and rides out via adapter.ApplyAuth — never stored.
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
		return nil, fmt.Errorf("together: post chat: %w", err)
	}
	return resp, nil
}

// Compile-time assertion that the emitted adapter satisfies the contract.
var _ adapter.Provider = (*Adapter)(nil)
