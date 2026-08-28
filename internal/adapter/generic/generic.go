// Package generic is the ONE descriptor-driven adapter.Provider — the 0.3 keystone
// (freerouter-961, docs/design/two-sided-supply.md §1). It implements the full
// adapter.Provider contract by INTERPRETING a stored adapter.ProviderDescriptor plus a
// model list, using the adapter package's EXISTING data-driven helpers (MapRequest,
// ApplyFinishReason, ApplyAuth, ProviderCredential) with ZERO per-vendor Go.
//
// It is literally the body of pollinations.go / groq.go's Chat/ChatStream/Models with the
// bespoke vendor-specific discovery decode removed and replaced by the descriptor's
// Discovery mode (OpenAICompat.Discovery). Because a vendor is now a DATA record rather
// than a compiled package, onboarding one becomes "write a validated descriptor to the
// catalog store" — no binary rebuild, no deploy (contract C-12, runtime). Groq (an
// openai_list vendor) and Pollinations (a static-catalog vendor) are both re-expressed as
// pure descriptors served by THIS adapter — see generic_test.go.
//
// BOUNDARY (identical to every adapter): this package NEVER meters. It computes no cost,
// stores no usage, models no tenant. Token counts in the vendor response are relayed, not
// priced. Pricing carried on the inline/normalized models is the operator's LIST PRICE
// display metadata; the in-repo meter enforces the billed unit at egress as a
// separate seam (docs/design/contract.md). The upstream secret is never a field of this
// type — it rides in via the request context (adapter.WithProviderCredential) and onto the
// wire only through adapter.ApplyAuth, exactly as the router injects it.
package generic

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

// Discovery modes (OpenAICompat.Discovery). A vendor with a bespoke discovery BODY that is
// neither the OpenAI list shape nor enumerable inline is out of scope (the parked d36 shim).
const (
	DiscoveryOpenAIList = "openai_list" // decode the standard OpenAI {"object":"list","data":[…]}
	DiscoveryStatic     = "static"      // model list carried inline on the descriptor bundle
	DiscoveryNone       = "none"        // single-model / no discovery; inline list of one
)

// Adapter is the descriptor-driven adapter.Provider. Desc and ModelList are the two data
// inputs (the field names differ from the Descriptor()/Models() methods only because Go
// forbids a field and method sharing a name); HTTP is an optional client. It holds no
// vendor-specific code and no metering/tenant/balance state.
type Adapter struct {
	Desc      adapter.ProviderDescriptor // the stored descriptor, returned verbatim by Descriptor()
	ModelList []adapter.Model            // inline catalog for static/none discovery (Onboarding.Models)
	HTTP      *http.Client               // optional; defaults to http.DefaultClient
}

// New builds a descriptor-driven adapter from a descriptor and an (optional) inline model
// list. For openai_list discovery the model list may be nil — it is discovered live.
func New(desc adapter.ProviderDescriptor, models []adapter.Model, httpClient *http.Client) *Adapter {
	return &Adapter{Desc: desc, ModelList: models, HTTP: httpClient}
}

// FromOnboarding wraps the full normalized bundle the onboarding flow emits (oracle §4,
// adapter.Onboarding) into a routable adapter — the exact "descriptor becomes a Provider"
// step the runtime catalog-store load performs before calling catalog.Register.
func FromOnboarding(o adapter.Onboarding, httpClient *http.Client) *Adapter {
	return &Adapter{Desc: o.Provider, ModelList: o.Models, HTTP: httpClient}
}

func (a *Adapter) httpClient() *http.Client {
	if a.HTTP != nil {
		return a.HTTP
	}
	return http.DefaultClient
}

// Descriptor returns the stored descriptor verbatim (oracle §4). No secret — only a
// key_env reference.
func (a *Adapter) Descriptor() adapter.ProviderDescriptor { return a.Desc }

// Models returns the vendor catalog normalized to the oracle GET /models model shape
// (§1.3), per the descriptor's Discovery mode:
//   - openai_list: GET ModelsPath, decode the OpenAI list envelope, normalize each entry;
//   - static / none / "" : return the inline ModelList (already oracle-shaped).
//
// The pricing carried on each model is the operator's declared LIST PRICE (display
// metadata); no charge is computed here.
func (a *Adapter) Models(ctx context.Context) ([]adapter.Model, error) {
	switch a.Desc.OpenAICompat.Discovery {
	case DiscoveryOpenAIList:
		return a.discoverOpenAIList(ctx)
	case DiscoveryStatic, DiscoveryNone, "":
		return append([]adapter.Model(nil), a.ModelList...), nil
	default:
		return nil, fmt.Errorf("generic: %q: unknown discovery mode %q", a.Desc.Slug, a.Desc.OpenAICompat.Discovery)
	}
}

// openaiListModel is the standard OpenAI GET /models "list" entry, plus the common vendor
// extensions (active, context_window, max_completion_tokens) that map straight into the
// oracle model/top_provider fields. These are OpenAI-list conventions, not vendor code.
type openaiListModel struct {
	ID                  string `json:"id"`
	Object              string `json:"object"`
	Created             int64  `json:"created"`
	OwnedBy             string `json:"owned_by"`
	Active              *bool  `json:"active"` // nil (absent) => kept; explicit false => dropped
	ContextWindow       int    `json:"context_window"`
	MaxCompletionTokens int    `json:"max_completion_tokens"`
}

type openaiModelList struct {
	Object string            `json:"object"`
	Data   []openaiListModel `json:"data"`
}

// discoverOpenAIList decodes the standard OpenAI list body at ModelsPath and normalizes
// each entry to the oracle Model shape, stamping the operator's list price ("0" — the
// operator's real published rate is stamped via the catalog price table, not here). The
// seam credential is applied if present (keyed discovery, e.g. Groq).
func (a *Adapter) discoverOpenAIList(ctx context.Context) ([]adapter.Model, error) {
	oc := a.Desc.OpenAICompat
	u := a.Desc.BaseURL + oc.ModelsPath
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	if secret, ok := adapter.ProviderCredential(ctx); ok {
		adapter.ApplyAuth(req, a.Desc.Auth, secret)
	}
	resp, err := a.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("generic: %q discover models: %w", a.Desc.Slug, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("generic: %q GET %s -> %d: %s", a.Desc.Slug, oc.ModelsPath, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var list openaiModelList
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("generic: %q decode models: %w", a.Desc.Slug, err)
	}

	out := make([]adapter.Model, 0, len(list.Data))
	for _, vm := range list.Data {
		if vm.Active != nil && !*vm.Active {
			continue // vendor-marked inactive
		}
		id := a.Desc.Slug + "/" + vm.ID // author/slug (oracle §1.3)
		out = append(out, adapter.Model{
			ID:            id,
			CanonicalSlug: id,
			Egress:        vm.ID, // vendor-native wire id (the vendor's own /models id); POSTed instead of the slug-prefixed catalog id (freerouter-45f)
			HuggingFaceID: nil,
			Name:          vm.ID,
			Created:       vm.Created,
			ContextLength: vm.ContextWindow,
			Architecture: adapter.Architecture{
				InputModalities:  []string{"text"},
				OutputModalities: []string{"text"},
				InstructType:     nil,
			},
			// LIST PRICE ONLY — operator display metadata; "0" until the operator stamps the
			// published rate via the catalog price table. No charge is derived here.
			Pricing: adapter.Pricing{Prompt: "0", Completion: "0", Request: "0"},
			TopProvider: adapter.TopProvider{
				ContextLength:       vm.ContextWindow,
				MaxCompletionTokens: vm.MaxCompletionTokens,
				IsModerated:         false,
			},
			PerRequestLimits:    nil,
			SupportedParameters: []string{"max_tokens", "temperature", "top_p", "stop", "stream"},
		})
	}
	return out, nil
}

// Chat performs one non-streaming OpenAI-compatible round-trip against the vendor, applying
// the descriptor's request field-map (data-driven), injecting the seam-resolved credential
// at egress, and normalizing each choice's finish_reason. It computes NO cost — the returned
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
		// Carry the upstream status so the router's fallback classifier can decide whether
		// to try the next candidate endpoint (429/5xx/401/403 → yes, 400 → no).
		return adapter.ChatResponse{}, adapter.NewProviderError(a.Desc.Slug, resp.StatusCode,
			fmt.Errorf("generic: %q chat -> %d: %s", a.Desc.Slug, resp.StatusCode, strings.TrimSpace(string(raw))))
	}
	var out adapter.ChatResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return adapter.ChatResponse{}, fmt.Errorf("generic: %q decode chat: %w", a.Desc.Slug, err)
	}
	frm := a.Desc.OpenAICompat.FinishReasonMap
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
		// Carry the upstream status so the router's fallback classifier can decide whether to
		// try the next candidate; a stream that never started can still fall back (§3.3).
		return adapter.NewProviderError(a.Desc.Slug, resp.StatusCode,
			fmt.Errorf("generic: %q stream -> %d: %s", a.Desc.Slug, resp.StatusCode, strings.TrimSpace(string(raw))))
	}
	frm := a.Desc.OpenAICompat.FinishReasonMap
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
	oc := a.Desc.OpenAICompat
	m = adapter.MapRequest(m, oc.FieldMap, oc.UnsupportedParams)
	return json.Marshal(m)
}

// post builds and sends the chat request, injecting the seam-resolved credential at egress
// per the descriptor's Auth scheme. The secret materializes only here, for the duration of
// the outbound call, and rides out via adapter.ApplyAuth — never stored. A query-scheme
// "credential" (e.g. an anonymous-tier attribution referrer) rides the same path.
func (a *Adapter) post(ctx context.Context, body []byte) (*http.Response, error) {
	oc := a.Desc.OpenAICompat
	u := a.Desc.BaseURL + oc.ChatCompletionsPath
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream, application/json")
	if secret, ok := adapter.ProviderCredential(ctx); ok {
		adapter.ApplyAuth(req, a.Desc.Auth, secret)
	}
	resp, err := a.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("generic: %q post chat: %w", a.Desc.Slug, err)
	}
	return resp, nil
}

// Compile-time proof the descriptor-driven adapter satisfies the contract — the same
// assertion the hand-built reference adapters carry.
var _ adapter.Provider = (*Adapter)(nil)
