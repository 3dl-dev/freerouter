// Package mistral is an adapter.Provider for Mistral AI's La Plateforme
// (https://mistral.ai), EMITTED by the onboard-vendor skill
// (.claude/skills/onboard-vendor) from Mistral's published OpenAI-compatible API surface
// (https://api.mistral.ai/v1). It is onboarded as part of the model/provider-breadth epic
// (OpenRouter-parity #2): breadth comes from onboarding being fast and mechanical — a vendor
// is DATA plus a thin translator.
//
// Mistral is a BEARER-keyed OpenAI-compatible vendor: the standard /chat/completions +
// /models paths, SSE streaming, an identity field-map (it is already OpenAI-shaped). The
// operator's key is referenced by KeyEnv (never the secret) and injected at egress through
// the seam credential, exactly like Together and Fireworks.
//
// CATALOG IDS ARE CANONICAL (author-namespaced), not vendor-prefixed. OpenRouter's model
// ids are model-author-namespaced (e.g. "mistralai/mistral-large") and the SERVING PROVIDER
// is a separate endpoint axis (catalog.Endpoint.Vendor). Emitting the canonical id is what
// lets two vendors that serve the SAME model coexist as two routable endpoints (the breadth
// × routing payoff of epic #2). Each curated entry also carries the vendor's OWN egress model
// id (what the router POSTs as "model"); the live probe exercises that against the real API.
//
// BOUNDARY (identical to every adapter): this package NEVER meters. It computes no cost,
// stores no usage, models no tenant. Token counts in the vendor response are relayed, not
// priced. Pricing it stamps is the operator's LIST PRICE display metadata; the in-repo meter
// enforces the billed unit at egress as a separate seam (docs/design/contract.md). The bearer
// secret is never a field of this package — it is resolved by the meter and injected per-call
// via adapter.ProviderCredential, applied on the wire only through adapter.ApplyAuth.
package mistral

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
const Slug = "mistral"

// DefaultBaseURL is Mistral's OpenAI-compatible root: /chat/completions and /models beneath it.
const DefaultBaseURL = "https://api.mistral.ai/v1"

// KeyEnv is the REFERENCE to where the operator's Mistral key is read from — never the key.
// The descriptor carries only this reference; the secret is resolved by the in-repo meter at
// egress and injected via the request context.
const KeyEnv = "MISTRAL_API_KEY"

// Adapter implements adapter.Provider against the Mistral AI API.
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
// paths, SSE streaming, and an identity field-map (Mistral is already OpenAI-shaped).
// credential_source is "operator": the operator holds the root key and takes the spread; BYO-
// per-tenant is the meter's opt-in override, resolved at the seam, not encoded here.
func (a *Adapter) Descriptor() adapter.ProviderDescriptor {
	return adapter.ProviderDescriptor{
		Slug:        Slug,
		DisplayName: "Mistral",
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
			// Mistral is already OpenAI-compatible: no renames/drops/finish-reason remaps.
			// The maps are present-but-empty to show the mechanic is wired (fieldmap.go).
			FieldMap:          map[string]string{},
			UnsupportedParams: []string{},
			FinishReasonMap:   map[string]string{},
		},
		// TosURL + Regions are ORACLE-SOURCED from OpenRouter's public /providers directory
		// (terms_of_service_url + headquarters=FR), the only data-policy dimensions that surface
		// publishes; asserted in internal/parity/providers_policy_parity_test.go. Retention /
		// TrainsOnPrompts are NOT on any public OpenRouter surface, so they stay conservatively
		// vendor-declared (unknown/no-train) until a real source is captured.
		DataPolicy: adapter.DataPolicy{
			Retention:       "unknown",
			TrainsOnPrompts: false,
			TosURL:          "https://mistral.ai/terms/#terms-of-use",
			Regions:         []string{"fr"},
		},
	}
}

// curatedModel is one operator-curated catalog entry for this vendor: the canonical author-
// namespaced id shown in the catalog (and the endpoint-coexistence key), the vendor's own
// egress model id, the context window, and the vendor's REAL published list price as USD-per-
// token decimal strings. Curated because Mistral's /models discovery reports no prices, and
// "0" while billable is the divergence the LIST PRICE stamp closes (never bill 0).
type curatedModel struct {
	canonicalID  string // catalog id (OpenRouter-style author/model); coexistence key
	vendorID     string // egress model id — what the router POSTs as "model"
	name         string
	contextLen   int
	inputPerTok  string // USD per prompt token (operator list price)
	outputPerTok string // USD per completion token (operator list price)
}

// curatedModels is Mistral's curated catalog. Prices are Mistral's published La Plateforme
// rates (https://mistral.ai/pricing/api): Mistral Large at $0.50/$1.50 per 1M tokens, Mistral
// Small at $0.15/$0.60 per 1M tokens, and Codestral at $0.30/$0.90 per 1M tokens, expressed
// here per-token. A real deployment extends this list / overrides per model; what it must NOT
// do is leave "0" while billing a real rate.
var curatedModels = []curatedModel{
	{
		canonicalID:  "mistralai/mistral-large",
		vendorID:     "mistral-large-latest",
		name:         "Mistral Large",
		contextLen:   128000,
		inputPerTok:  "0.0000005",
		outputPerTok: "0.0000015",
	},
	{
		canonicalID:  "mistralai/mistral-small",
		vendorID:     "mistral-small-latest",
		name:         "Mistral Small",
		contextLen:   128000,
		inputPerTok:  "0.00000015",
		outputPerTok: "0.0000006",
	},
	{
		canonicalID:  "mistralai/codestral",
		vendorID:     "codestral-latest",
		name:         "Codestral",
		contextLen:   128000,
		inputPerTok:  "0.0000003",
		outputPerTok: "0.0000009",
	},
}

// Models returns the curated catalog NORMALIZED to the oracle Model shape (§1.3), each stamped
// with the operator's declared LIST PRICE. Mistral's /models discovery omits pricing, so the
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
		})
	}
	return out, nil
}

// Chat performs one non-streaming OpenAI-compatible round-trip against Mistral. It applies the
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
		return adapter.ChatResponse{}, fmt.Errorf("mistral: chat -> %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out adapter.ChatResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return adapter.ChatResponse{}, fmt.Errorf("mistral: decode chat: %w", err)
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
		return fmt.Errorf("mistral: stream -> %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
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
		return nil, fmt.Errorf("mistral: post chat: %w", err)
	}
	return resp, nil
}

// Compile-time assertion that the emitted adapter satisfies the contract.
var _ adapter.Provider = (*Adapter)(nil)
