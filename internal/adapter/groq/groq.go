// Package groq is an adapter.Provider for Groq (https://groq.com), EMITTED by the
// onboard-vendor skill (.claude/skills/onboard-vendor) from Groq's published
// OpenAI-compatible API surface (https://api.groq.com/openai/v1). It is the second
// vendor onboarded through the skill (freerouter-a7e), proving the mechanic repeats:
// where Pollinations is keyless with an array /models shape and a split /openai chat
// path, Groq is a BEARER-keyed vendor with the OpenAI list /models shape and the
// standard /chat/completions path — all captured as descriptor DATA, not new code.
//
// BOUNDARY (identical to every adapter): this package NEVER meters. It computes no
// cost, stores no usage, models no tenant. Token counts in the vendor response are
// relayed, not priced. Pricing it stamps is the operator's LIST PRICE display
// metadata; the in-repo meter enforces the billed unit at egress as a separate
// seam (docs/design/contract.md). The bearer secret is never a field of this package —
// it is resolved by the meter and injected per-call via adapter.ProviderCredential,
// applied on the wire only through adapter.ApplyAuth.
package groq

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

// Slug is this vendor's routing id (oracle §1.4 provider slug; author prefix in model ids).
const Slug = "groq"

// DefaultBaseURL is Groq's OpenAI-compatible root. Chat is at /chat/completions and
// discovery at /models beneath it — the standard OpenAI layout.
const DefaultBaseURL = "https://api.groq.com/openai/v1"

// KeyEnv is the REFERENCE to where the operator's Groq key is read from — never the key.
// The adapter carries only this reference in its descriptor; the secret is resolved by the
// in-repo meter at egress and injected via the request context.
const KeyEnv = "GROQ_API_KEY"

// Adapter implements adapter.Provider against the Groq API.
type Adapter struct {
	BaseURL string
	HTTP    *http.Client
}

// New builds the adapter with sane defaults.
func New() *Adapter {
	return &Adapter{
		BaseURL: DefaultBaseURL,
		HTTP:    http.DefaultClient,
	}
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

// Descriptor returns the normalized provider descriptor (oracle §4). It declares Groq's
// real shape: BEARER auth against the operator-held key (referenced by KeyEnv, never the
// secret), the standard OpenAI chat/models paths, SSE streaming, and an OpenAI-compatible
// field-map (identity — Groq is already OpenAI-shaped). credential_source is "operator":
// the operator holds the root key and takes the spread; BYO-per-tenant is the meter's
// opt-in override, resolved at the seam, not encoded here.
func (a *Adapter) Descriptor() adapter.ProviderDescriptor {
	return adapter.ProviderDescriptor{
		Slug:        Slug,
		DisplayName: "Groq",
		IconURL:     "",
		BaseURL:     a.baseURL(),
		Auth: adapter.Auth{
			Scheme:           "bearer",
			CredentialSource: "operator",
			KeyEnv:           KeyEnv, // reference only — the secret rides in via the seam
		},
		OpenAICompat: adapter.OpenAICompat{
			ChatCompletionsPath: "/chat/completions",
			ModelsPath:          "/models",
			Streaming:           "sse",
			Supports:            []string{"tools", "tool_choice", "response_format", "stream"},
			// Groq is already OpenAI-compatible: no renames/drops/finish-reason remaps
			// needed. The maps are present-but-empty to show the mechanic is wired
			// (fieldmap.go) and to give a future Groq quirk a data-only home.
			FieldMap:          map[string]string{},
			UnsupportedParams: []string{},
			FinishReasonMap:   map[string]string{},
		},
		DataPolicy: adapter.DataPolicy{
			Retention:       "unknown",
			TrainsOnPrompts: false,
			TosURL:          "https://groq.com/terms-of-use/",
			Regions:         []string{"us"},
		},
	}
}

// vendorModelList is Groq's discovery shape at GET /models — the standard OpenAI
// "list" envelope. Each entry carries OpenAI's model fields plus Groq extensions
// (context_window, max_completion_tokens) the adapter maps into the oracle shape.
type vendorModelList struct {
	Object string        `json:"object"`
	Data   []vendorModel `json:"data"`
}

type vendorModel struct {
	ID                  string `json:"id"`
	Object              string `json:"object"`
	Created             int64  `json:"created"`
	OwnedBy             string `json:"owned_by"`
	Active              bool   `json:"active"`
	ContextWindow       int    `json:"context_window"`
	MaxCompletionTokens int    `json:"max_completion_tokens"`
}

// Models live-discovers the Groq catalog and NORMALIZES each entry to the oracle Model
// shape (§1.3), stamping the operator's declared LIST PRICE. Groq's discovery reports the
// context window (context_window) and max completion tokens, which map straight into the
// oracle model/top_provider fields — unlike Pollinations, which omitted them. Pricing here
// is DISPLAY metadata (operator list price); no charge is computed.
func (a *Adapter) Models(ctx context.Context) ([]adapter.Model, error) {
	desc := a.Descriptor()
	u := a.baseURL() + desc.OpenAICompat.ModelsPath
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	// Discovery is a keyed GET on Groq — apply the seam credential if present.
	if secret, ok := adapter.ProviderCredential(ctx); ok {
		adapter.ApplyAuth(req, desc.Auth, secret)
	}
	resp, err := a.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("groq: discover models: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("groq: GET %s -> %d: %s", desc.OpenAICompat.ModelsPath, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var list vendorModelList
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("groq: decode models: %w", err)
	}

	out := make([]adapter.Model, 0, len(list.Data))
	for _, vm := range list.Data {
		if !vm.Active {
			continue
		}
		ctxLen := vm.ContextWindow
		if ctxLen <= 0 {
			ctxLen = 8192 // operator fallback when the vendor omits a window
		}
		out = append(out, adapter.Model{
			ID:            Slug + "/" + vm.ID, // author/slug (oracle §1.3)
			CanonicalSlug: Slug + "/" + vm.ID,
			Egress:        vm.ID, // vendor-native wire id (Groq's bare slug, e.g. llama-3.3-70b-versatile); POSTed instead of the catalog id (freerouter-45f)
			HuggingFaceID: nil,
			Name:          vm.ID,
			Created:       vm.Created,
			ContextLength: ctxLen,
			Architecture: adapter.Architecture{
				InputModalities:  []string{"text"},
				OutputModalities: []string{"text"},
				Tokenizer:        "Other",
				InstructType:     nil,
			},
			// LIST PRICE ONLY — operator display metadata (oracle §1.3: USD PER TOKEN as
			// decimal strings). This is the SINGLE source of price: the catalog displays it at
			// GET /models AND the linked meter settles against it via catalog.ListPriceToMeterPrice
			// (freerouter-045 — no separate SetPrice override may diverge from what is shown).
			// The rate is Groq's published llama-3.3-70b-versatile pricing, $0.59/MTok input and
			// $0.79/MTok output (→ 0.00000059 / 0.00000079 per token), stamped uniformly across the
			// discovered catalog as the operator's declared list price. A real deployment overrides
			// per-model here; what it must NOT do is leave "0" while billing a real rate — that is
			// the "Free"-but-charged divergence this stamp closes. No charge is derived here; the
			// adapter never meters.
			Pricing: adapter.Pricing{
				Prompt:     "0.00000059",
				Completion: "0.00000079",
				Request:    "0",
			},
			TopProvider: adapter.TopProvider{
				ContextLength:       ctxLen,
				MaxCompletionTokens: vm.MaxCompletionTokens,
				IsModerated:         false,
			},
			PerRequestLimits:    nil,
			SupportedParameters: []string{"max_tokens", "temperature", "top_p", "stop", "stream", "tools", "tool_choice", "response_format"},
		})
	}
	return out, nil
}

// Chat performs one non-streaming OpenAI-compatible round-trip against Groq. It applies the
// descriptor's request field-map (data-driven), injects the seam-resolved bearer credential
// at egress, and normalizes each choice's finish_reason. It computes NO cost — the returned
// usage holds relayed token counts only.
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
		return adapter.ChatResponse{}, fmt.Errorf("groq: chat -> %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out adapter.ChatResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return adapter.ChatResponse{}, fmt.Errorf("groq: decode chat: %w", err)
	}
	frm := a.Descriptor().OpenAICompat.FinishReasonMap
	for i := range out.Choices {
		out.Choices[i].FinishReason = adapter.ApplyFinishReason(out.Choices[i].FinishReason, frm)
	}
	return out, nil
}

// ChatStream performs a streaming round-trip, invoking sink per normalized SSE chunk as it
// arrives (flush-per-event; no accumulation). It stops at the vendor stream end or a
// "[DONE]" sentinel, and stops early if sink returns an error.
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
		return fmt.Errorf("groq: stream -> %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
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

// buildBody renders the request to its wire JSON, applying the descriptor's field-map via
// the adapter package's data-driven translator (unsupported-drop + rename).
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
// egress per the descriptor's Auth scheme. The secret materializes only here, for the
// duration of the outbound call, and rides out via adapter.ApplyAuth — never stored.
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
		return nil, fmt.Errorf("groq: post chat: %w", err)
	}
	return resp, nil
}

// Compile-time assertion that the emitted adapter satisfies the contract.
var _ adapter.Provider = (*Adapter)(nil)
