// Package pollinations is the hand-built REFERENCE implementation of
// adapter.Provider (freerouter-4c2). It targets a REAL inference vendor — Pollinations'
// text API (https://text.pollinations.ai), whose anonymous tier serves GPT-OSS-20B over
// an OpenAI-compatible surface with NO API key required — so the ground-source test can
// perform a genuine live chat round-trip with nothing mocked at the provider boundary.
//
// It is the concrete example the agent-driven onboarding skill mimics and the routing
// lane (freerouter-ffa) consumes. It demonstrates the adapter's job end to end:
//   - declare a normalized ProviderDescriptor (oracle §4);
//   - live-discover the vendor catalog and NORMALIZE it to the oracle Model shape (§1.3),
//     stamping the operator's LIST PRICE;
//   - translate freerouter's OpenAI request via the descriptor field-map, call the vendor,
//     and return an OpenAI-shaped response / stream.
//
// BOUNDARY: this adapter NEVER meters. It computes no cost, stores no usage, models no
// tenant. Token counts in the vendor response are relayed, not priced. Pricing it stamps
// is operator display metadata; the in-repo meter enforces the billed unit at egress
// as a separate seam (docs/design/contract.md).
package pollinations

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
const Slug = "pollinations"

// DefaultBaseURL is the vendor's OpenAI-compatible root. Note the chat path (/openai) and
// the discovery path (/models) differ — a real vendor quirk the descriptor captures.
const DefaultBaseURL = "https://text.pollinations.ai"

// Adapter implements adapter.Provider against the Pollinations text API.
type Adapter struct {
	BaseURL string
	// Referrer is the anonymous-tier attribution the vendor uses (the real-world analogue
	// of the oracle's HTTP-Referer attribution header, §1.1). Sent as a query param.
	Referrer string
	// ContextLength is operator-declared catalog metadata: the vendor's discovery endpoint
	// does not report a context window, so the operator declares it for the catalog. Free
	// tier serves GPT-OSS-20B (131072-token context).
	ContextLength int
	HTTP          *http.Client
}

// New builds a reference adapter with sane defaults.
func New() *Adapter {
	return &Adapter{
		BaseURL:       DefaultBaseURL,
		Referrer:      "freerouter",
		ContextLength: 131072,
		HTTP:          http.DefaultClient,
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

// Descriptor returns the normalized provider descriptor (oracle §4). It declares the real
// shape of this vendor: keyless anonymous auth, the split chat/models paths, SSE streaming,
// an OpenAI-compatible field-map (identity — the vendor is already OpenAI-shaped), and the
// public data policy. No secret appears; the tier is keyless.
func (a *Adapter) Descriptor() adapter.ProviderDescriptor {
	return adapter.ProviderDescriptor{
		Slug:        Slug,
		DisplayName: "Pollinations (anonymous)",
		IconURL:     "",
		BaseURL:     a.baseURL(),
		Auth: adapter.Auth{
			// Keyless free tier: no credential is presented. "none" is the grounded schema
			// extension for genuinely keyless vendors (see adapter.Auth.Scheme).
			Scheme:           "none",
			CredentialSource: "operator",
			QueryParam:       "referrer", // attribution only, not a secret
		},
		OpenAICompat: adapter.OpenAICompat{
			ChatCompletionsPath: "/openai",
			ModelsPath:          "/models",
			Streaming:           "sse",
			Supports:            []string{"tools", "response_format", "reasoning", "stream"},
			// The vendor is already OpenAI-compatible, so no renames/drops are needed. The
			// maps are present-but-empty to show the mechanic is available (fieldmap.go).
			FieldMap:          map[string]string{},
			UnsupportedParams: []string{},
			FinishReasonMap:   map[string]string{},
		},
		DataPolicy: adapter.DataPolicy{
			Retention:       "unknown",
			TrainsOnPrompts: false,
			TosURL:          "https://pollinations.ai/terms",
			Regions:         []string{},
		},
	}
}

// vendorModel is the vendor's own (non-OpenAI) discovery shape at GET /models.
type vendorModel struct {
	Name             string   `json:"name"`
	Description      string   `json:"description"`
	Reasoning        bool     `json:"reasoning"`
	Tier             string   `json:"tier"`
	InputModalities  []string `json:"input_modalities"`
	OutputModalities []string `json:"output_modalities"`
	Tools            bool     `json:"tools"`
	Vision           bool     `json:"vision"`
	Audio            bool     `json:"audio"`
	Aliases          []string `json:"aliases"`
}

// Models live-discovers the vendor catalog and NORMALIZES each entry to the oracle Model
// shape (§1.3), stamping the operator's declared LIST PRICE. The free anonymous tier is
// zero-cost, so every pricing dimension is "0" (the oracle's free-dimension marker). This
// is the adapter's core value: a vendor's private catalog shape becomes OpenRouter-parity
// catalog data. Pricing here is DISPLAY metadata — no charge is computed.
func (a *Adapter) Models(ctx context.Context) ([]adapter.Model, error) {
	desc := a.Descriptor()
	u := a.baseURL() + desc.OpenAICompat.ModelsPath
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := a.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("pollinations: discover models: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("pollinations: GET %s -> %d: %s", desc.OpenAICompat.ModelsPath, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var vendor []vendorModel
	if err := json.Unmarshal(body, &vendor); err != nil {
		return nil, fmt.Errorf("pollinations: decode models: %w", err)
	}

	out := make([]adapter.Model, 0, len(vendor))
	for _, vm := range vendor {
		in := vm.InputModalities
		if len(in) == 0 {
			in = []string{"text"}
		}
		outMod := vm.OutputModalities
		if len(outMod) == 0 {
			outMod = []string{"text"}
		}
		name := vm.Description
		if name == "" {
			name = vm.Name
		}
		out = append(out, adapter.Model{
			ID:            Slug + "/" + vm.Name, // author/slug (oracle §1.3)
			CanonicalSlug: Slug + "/" + vm.Name,
			Egress:        vm.Name, // vendor-native wire id; POSTed instead of the slug-prefixed catalog id (freerouter-45f)
			HuggingFaceID: nil,
			Name:          name,
			Description:   vm.Description,
			ContextLength: a.ContextLength, // operator-declared; vendor does not report it
			Architecture: adapter.Architecture{
				InputModalities:  in,
				OutputModalities: outMod,
				Tokenizer:        "GPT",
				InstructType:     nil,
			},
			// LIST PRICE ONLY — free anonymous tier => "0" on every dimension (oracle §1.3
			// free-dimension semantics). No charge is derived from these values here.
			Pricing: adapter.Pricing{
				Prompt:     "0",
				Completion: "0",
				Request:    "0",
			},
			TopProvider: adapter.TopProvider{
				ContextLength: a.ContextLength,
				IsModerated:   false,
			},
			PerRequestLimits:    nil,
			SupportedParameters: supportedParams(vm),
		})
	}
	return out, nil
}

func supportedParams(vm vendorModel) []string {
	params := []string{"max_tokens", "temperature", "top_p", "stop", "stream"}
	if vm.Tools {
		params = append(params, "tools", "tool_choice")
	}
	if vm.Reasoning {
		params = append(params, "reasoning")
	}
	return params
}

// Chat performs one non-streaming OpenAI-compatible round-trip against the vendor. It
// applies the descriptor's request field-map (data-driven) and normalizes each choice's
// finish_reason. It computes NO cost — the returned usage holds relayed token counts only.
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
		return adapter.ChatResponse{}, fmt.Errorf("pollinations: chat -> %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out adapter.ChatResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return adapter.ChatResponse{}, fmt.Errorf("pollinations: decode chat: %w", err)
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
		return fmt.Errorf("pollinations: stream -> %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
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

func (a *Adapter) post(ctx context.Context, body []byte) (*http.Response, error) {
	desc := a.Descriptor()
	u := a.baseURL() + desc.OpenAICompat.ChatCompletionsPath
	if a.Referrer != "" && desc.Auth.QueryParam != "" {
		u += "?" + desc.Auth.QueryParam + "=" + a.Referrer
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream, application/json")
	resp, err := a.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("pollinations: post chat: %w", err)
	}
	return resp, nil
}

// Compile-time assertion that the reference adapter satisfies the contract.
var _ adapter.Provider = (*Adapter)(nil)
