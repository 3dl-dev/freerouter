// Package deepinfra is an adapter.Provider for DeepInfra (https://deepinfra.com),
// EMITTED by the onboard-vendor skill (.claude/skills/onboard-vendor) from DeepInfra's
// published OpenAI-compatible API surface (https://api.deepinfra.com/v1/openai). It is
// the third vendor onboarded through the skill (freerouter-aa1), proving the mechanic
// repeats: like Groq, DeepInfra is a BEARER-keyed vendor with the OpenAI list /models
// shape and the standard /chat/completions path — all captured as descriptor DATA, not
// new code. Where DeepInfra differs is only its base_url (the /v1/openai prefix) and that
// its /models discovery returns NO prices, so the operator's LIST PRICE is stamped from a
// curated per-model table (prices.go).
//
// BOUNDARY (identical to every adapter): this package NEVER meters. It computes no cost,
// stores no usage, models no tenant. Token counts in the vendor response are relayed, not
// priced. Pricing it stamps is the operator's LIST PRICE display metadata; the
// in-repo meter enforces the billed unit at egress as a separate seam
// (docs/design/contract.md). The bearer secret is never a field of this package — it is
// resolved by the meter and injected per-call via adapter.ProviderCredential, applied on
// the wire only through adapter.ApplyAuth.
package deepinfra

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
	"github.com/3dl-dev/freerouter/internal/canonical"
)

// Slug is this vendor's routing id (oracle §1.4 provider slug) and the vendor a credential is
// resolved under at egress. It is NOT the author prefix of a model id: model ids are namespaced by
// AUTHOR (meta-llama, qwen, …), never by the serving vendor, so never join the two (freerouter-e36).
const Slug = "deepinfra"

// DefaultBaseURL is DeepInfra's OpenAI-compatible root. Note the /v1/openai prefix: chat
// is at /chat/completions and discovery at /models BENEATH this root — the standard OpenAI
// layout, only shifted under /v1/openai.
const DefaultBaseURL = "https://api.deepinfra.com/v1/openai"

// KeyEnv is the REFERENCE to where the operator's DeepInfra key is read from — never the
// key. The adapter carries only this reference in its descriptor; the secret is resolved
// by the in-repo meter at egress and injected via the request context.
const KeyEnv = "DEEPINFRA_API_KEY"

// FallbackKeyEnv is the forge-native env consulted during cutover when the freerouter-native
// KeyEnv is unset — so a deployment already carrying a forge DeepInfra key does not have to
// re-provision it under a second name. This is only a lookup fallback for tooling/tests that
// read the operator key from the environment (e.g. the livevendor probe); the descriptor
// still advertises the freerouter-native KeyEnv, and the secret always rides in via the seam.
const FallbackKeyEnv = "FORGE_DEEPINFRA_API_KEY"

// Adapter implements adapter.Provider against the DeepInfra API.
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

// Descriptor returns the normalized provider descriptor (oracle §4). It declares
// DeepInfra's real shape: BEARER auth against the operator-held key (referenced by KeyEnv,
// never the secret), the standard OpenAI chat/models paths beneath /v1/openai, SSE
// streaming, and an OpenAI-compatible field-map (identity — DeepInfra is already
// OpenAI-shaped, no field renames). credential_source is "operator": the operator holds
// the root key and takes the spread; BYO-per-tenant is the meter's opt-in override,
// resolved at the seam, not encoded here.
func (a *Adapter) Descriptor() adapter.ProviderDescriptor {
	return adapter.ProviderDescriptor{
		Slug:        Slug,
		DisplayName: "DeepInfra",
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
			// DeepInfra is already OpenAI-compatible: no renames/drops/finish-reason
			// remaps needed. The maps are present-but-empty to show the mechanic is wired
			// (fieldmap.go) and to give a future DeepInfra quirk a data-only home.
			FieldMap:          map[string]string{},
			UnsupportedParams: []string{},
			FinishReasonMap:   map[string]string{},
		},
		DataPolicy: adapter.DataPolicy{
			Retention:       "unknown",
			TrainsOnPrompts: false,
			TosURL:          "https://deepinfra.com/terms",
			Regions:         []string{"us"},
		},
	}
}

// vendorModelList is DeepInfra's discovery shape at GET /models — the standard OpenAI
// "list" envelope. DeepInfra reports the OpenAI base fields only (id/object/created/
// owned_by); it carries NO context window and NO prices, so the adapter supplies a context
// fallback and stamps the operator LIST PRICE from the curated table (prices.go).
type vendorModelList struct {
	Object string        `json:"object"`
	Data   []vendorModel `json:"data"`
}

type vendorModel struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
}

// defaultContextLength is the operator fallback context window applied to every discovered
// DeepInfra model, since /v1/openai/models omits a window. A real deployment can refine
// per-model; this keeps every model routable (a non-zero context is oracle-required).
const defaultContextLength = 8192

// livePriceListPath is DeepInfra's public per-model pricing catalog. It hangs off the HOST
// root (…deepinfra.com/models/list), NOT the /v1/openai base, and — unlike /v1/openai/models —
// carries real per-model rates. Sourcing prices from it makes every served model show
// DeepInfra's ACTUAL published rate instead of a hand-curated guess or a flat default (the
// "$0.50/MTok for everything" gap). The curated table stays only as an offline fallback.
const livePriceListPath = "/models/list"

// livePriceModel is one row of GET /models/list — the fields discovery sources. DeepInfra
// quotes CENTS PER TOKEN (cents/token × 1e4 = USD per MILLION tokens), and max_tokens is the
// model's real CONTEXT WINDOW (verified: 131072 for Llama-3.1-8B-Turbo, 163840 for DeepSeek-V3),
// not an output cap — so it replaces the flat 8192 default.
type livePriceModel struct {
	ModelName string `json:"model_name"`
	MaxTokens int    `json:"max_tokens"`
	Pricing   struct {
		Type                string  `json:"type"` // "tokens" (chat: in+out) | "input_tokens" (embeddings: in only)
		CentsPerInputToken  float64 `json:"cents_per_input_token"`
		CentsPerOutputToken float64 `json:"cents_per_output_token"`
		// Audio models bill per unit, not per token: text-to-speech per input CHARACTER
		// (type input_character_length), speech-to-text per second of audio (input_length /
		// time). The meter has one input-unit dimension, so these ride it as "units".
		CentsPerInputChars float64 `json:"cents_per_input_chars"`
		CentsPerInputSec   float64 `json:"cents_per_input_sec"`
		CentsPerSec        float64 `json:"cents_per_sec"`
	} `json:"pricing"`
}

// liveInfo is the per-model facts discovery lifts from /models/list: the real list price and
// context window. Either may be zero-valued (unknown), in which case the caller falls back.
type liveInfo struct {
	price      rate // USD per million tokens
	contextLen int  // real context window (max_tokens); 0 ⇒ unknown → default
	// inputOnly marks an input-billed-only model (embeddings, DeepInfra pricing.type
	// "input_tokens"): its completion dimension is genuinely non-billable, so pricing it "0" is
	// correct (NOT the Free-but-charged divergence), unlike a chat model where both are billable.
	inputOnly bool
	// priceType is DeepInfra's /models/list pricing.type — the ONLY signal for what a model
	// actually does. DeepInfra's OpenAI-compat /v1/openai/models lists EVERY hosted model (chat,
	// embeddings, image, video, speech) with no type marker, so this drives the real modalities.
	priceType string
}

// audioPriceType reports whether a pricing.type bills per audio unit (character / second).
func audioPriceType(t string) bool {
	return t == "input_character_length" || t == "input_length" || t == "time"
}

// modalitiesForType maps a DeepInfra /models/list pricing.type to a model's real input/output
// modalities. Only "tokens" (text → text) is chat-completable; every other type 502s on
// /chat/completions, so the catalog must label it honestly (and the product must not offer it as
// a chat model). An unknown/absent type defaults to chat (best-effort — never hide a model just
// because the price list lacked its row). Types observed on DeepInfra's live catalog (2026-08):
// tokens=chat, input_tokens=embeddings, image_units=image/video gen, output_length & frame_units=
// video, input_character_length=text-to-speech, time & input_length=speech-to-text.
func modalitiesForType(priceType string) (in, out []string) {
	switch priceType {
	case "input_tokens": // embeddings: text → vector
		return []string{"text"}, []string{"embedding"}
	case "image_units": // image (and some video) generation
		return []string{"text"}, []string{"image"}
	case "output_length", "frame_units": // video generation
		return []string{"text"}, []string{"video"}
	case "input_character_length": // text-to-speech
		return []string{"text"}, []string{"audio"}
	case "time", "input_length": // speech-to-text (ASR / transcription)
		return []string{"audio"}, []string{"text"}
	default: // "tokens" (chat) and any unknown/absent type: text → text
		return []string{"text"}, []string{"text"}
	}
}

// priceListURL derives the pricing catalog URL from the OpenAI-compat base by trimming the
// /v1/openai suffix, so it resolves whether the base is the default or an override (tests).
func (a *Adapter) priceListURL() string {
	return strings.TrimSuffix(a.baseURL(), "/v1/openai") + livePriceListPath
}

// fetchLiveInfo pulls DeepInfra's model catalog (prices + context windows) into a map keyed by
// the lowercased upstream model id. BEST-EFFORT: any failure (network, non-200, decode) returns
// nil and the caller falls back to the curated table + conservative default + the 8192 window —
// discovery never fails for a metadata hiccup. Price cents/token × 1e4 = USD/MTok; a row with no
// positive rate is skipped so the fallback (not a zero) prices it, but its context still lands.
func (a *Adapter) fetchLiveInfo(ctx context.Context) map[string]liveInfo {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.priceListURL(), nil)
	if err != nil {
		return nil
	}
	if secret, ok := adapter.ProviderCredential(ctx); ok {
		adapter.ApplyAuth(req, a.Descriptor().Auth, secret)
	}
	resp, err := a.httpClient().Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	body, _ := io.ReadAll(resp.Body)
	var list []livePriceModel
	if err := json.Unmarshal(body, &list); err != nil {
		return nil
	}
	out := make(map[string]liveInfo, len(list))
	for _, m := range list {
		if m.ModelName == "" {
			continue
		}
		in := m.Pricing.CentsPerInputToken * 1e4 // cents/token → USD/MTok
		outp := m.Pricing.CentsPerOutputToken * 1e4
		switch m.Pricing.Type {
		case "input_character_length": // TTS: cents/char × 1e4 = USD per million chars
			in = m.Pricing.CentsPerInputChars * 1e4
		case "input_length", "time": // ASR: cents/sec × 1e4 = USD per million seconds
			in = (m.Pricing.CentsPerInputSec + m.Pricing.CentsPerSec) * 1e4
		}
		info := liveInfo{contextLen: m.MaxTokens, inputOnly: audioPriceType(m.Pricing.Type) || m.Pricing.Type == "input_tokens", priceType: m.Pricing.Type}
		if in > 0 || outp > 0 {
			info.price = rate{inputPerMTok: in, outputPerMTok: outp}
		}
		out[strings.ToLower(m.ModelName)] = info
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// Models live-discovers the FULL DeepInfra catalog and NORMALIZES each entry to the oracle
// Model shape (§1.3), stamping the operator's declared LIST PRICE from the curated table.
// This is the CATALOG SLURP: one GET pulls DeepInfra's entire hosted catalog, decoded from
// the OpenAI list envelope, each id prefixed to author/slug form. DeepInfra's discovery
// reports neither a context window nor prices, so the adapter fills the window with a
// conservative fallback and the price from prices.go. Pricing here is DISPLAY metadata
// (operator list price); no charge is computed.
func (a *Adapter) Models(ctx context.Context) ([]adapter.Model, error) {
	desc := a.Descriptor()
	u := a.baseURL() + desc.OpenAICompat.ModelsPath
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	// Discovery is a keyed GET on DeepInfra — apply the seam credential if present.
	if secret, ok := adapter.ProviderCredential(ctx); ok {
		adapter.ApplyAuth(req, desc.Auth, secret)
	}
	resp, err := a.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("deepinfra: discover models: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("deepinfra: GET %s -> %d: %s", desc.OpenAICompat.ModelsPath, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var list vendorModelList
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("deepinfra: decode models: %w", err)
	}

	// Live per-model prices + context windows from DeepInfra's /models/list (best-effort; nil
	// on any failure → the curated table + 8192 default still apply). This is what makes every
	// served model show DeepInfra's ACTUAL rate and real window instead of a flat guess.
	live := a.fetchLiveInfo(ctx)

	out := make([]adapter.Model, 0, len(list.Data))
	for _, vm := range list.Data {
		if vm.ID == "" {
			continue
		}
		ctxLen := defaultContextLength
		// Modalities default to chat (text→text) but are corrected from DeepInfra's pricing.type
		// when the live catalog carries this model — so embeddings/image/video/speech models are
		// labeled honestly instead of masquerading as chat (which 502s on /chat/completions).
		inMod, outMod := []string{"text"}, []string{"text"}
		if info, ok := live[strings.ToLower(vm.ID)]; ok {
			if info.contextLen > 0 {
				ctxLen = info.contextLen
			}
			inMod, outMod = modalitiesForType(info.priceType)
		}
		catalogID := canonical.Resolve(vm.ID) // shared canonical author/slug — coalesces with other vendors/peers serving the same model
		out = append(out, adapter.Model{
			ID:            catalogID,
			CanonicalSlug: catalogID,
			Egress:        vm.ID, // vendor-native WIRE id (what DeepInfra expects); the router POSTs this, not the catalog id (freerouter-45f)
			HuggingFaceID: nil,
			Name:          vm.ID,
			Created:       vm.Created,
			ContextLength: ctxLen,
			Architecture: adapter.Architecture{
				InputModalities:  inMod,
				OutputModalities: outMod,
				Tokenizer:        "Other",
				InstructType:     nil,
			},
			// LIST PRICE ONLY — operator display metadata (oracle §1.3: USD PER TOKEN as
			// decimal strings). DeepInfra's /v1/openai/models omits prices, so the rate is
			// sourced LIVE from /models/list (priceForLive) — DeepInfra's real published
			// per-model rate — falling back to the curated table + conservative default only
			// when the live catalog lacks a usable rate. NEVER "0" while billable — the
			// "Free"-but-charged divergence the boundary closes. Single source of price: the
			// catalog displays it at GET /models AND the linked meter settles against it via
			// catalog.ListPriceToMeterPrice (freerouter-045). The adapter never meters.
			Pricing: priceForLive(live, vm.ID),
			TopProvider: adapter.TopProvider{
				ContextLength:       ctxLen,
				MaxCompletionTokens: 0,
				IsModerated:         false,
			},
			PerRequestLimits:    nil,
			SupportedParameters: []string{"max_tokens", "temperature", "top_p", "stop", "stream", "tools", "tool_choice", "response_format"},
		})
	}
	// Append the curated embedding models (embeddings.go): these are the operator-declared
	// BAAI/bge embedding catalog + list price for the optional embeddings capability. (DeepInfra's
	// /v1/openai/models slurp above ALSO surfaces its own non-chat models — embeddings, image,
	// video, speech — now labeled by real modality via modalitiesForType; these curated rows are a
	// separate, explicitly-priced set.) Pure display metadata; no charge is computed.
	out = append(out, embeddingModels()...)
	return out, nil
}

// Chat performs one non-streaming OpenAI-compatible round-trip against DeepInfra. It
// applies the descriptor's request field-map (data-driven), injects the seam-resolved
// bearer credential at egress, and normalizes each choice's finish_reason. It computes NO
// cost — the returned usage holds relayed token counts only.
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
		return adapter.ChatResponse{}, fmt.Errorf("deepinfra: chat -> %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out adapter.ChatResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return adapter.ChatResponse{}, fmt.Errorf("deepinfra: decode chat: %w", err)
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
		return fmt.Errorf("deepinfra: stream -> %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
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
		return nil, fmt.Errorf("deepinfra: post chat: %w", err)
	}
	return resp, nil
}

// Compile-time assertion that the emitted adapter satisfies the contract.
var _ adapter.Provider = (*Adapter)(nil)
