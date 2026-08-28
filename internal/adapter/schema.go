package adapter

import "encoding/json"

// This file is the NORMALIZED ONBOARDING SCHEMA — a Go mirror of the OpenRouter oracle's
// target schema (docs/design/openrouter-oracle.md §4), assembled from the /models model
// object (§1.3) and the provider/data-policy knobs (§1.4). Field names and JSON shapes
// are copied from the oracle so the catalog surface is OpenRouter-parity.
//
// BOUNDARY: nothing here describes who is billed, how much remains, or what was charged.
// Pricing is the operator's LIST PRICE (display), not a meter. boundary_test.go asserts
// no metering/tenancy field ever creeps in.

// ProviderDescriptor is oracle §4's "provider" object: the routable identity of a vendor
// plus how to speak OpenAI to it. It carries no secret — only a reference (Auth.KeyEnv).
type ProviderDescriptor struct {
	Slug         string       `json:"slug"`               // routing id; matches provider.order/only/ignore (§1.4)
	DisplayName  string       `json:"display_name"`       // catalog label
	IconURL      string       `json:"icon_url,omitempty"` // catalog icon
	BaseURL      string       `json:"base_url"`           // OpenAI-compatible root
	Auth         Auth         `json:"auth"`               // credential SCHEME + reference, never the secret
	OpenAICompat OpenAICompat `json:"openai_compat"`      // wire paths + field-map + capability set
	DataPolicy   DataPolicy   `json:"data_policy"`        // feeds provider.data_collection / :zdr filtering (§1.4)

	// SettlementMode + SettlementChainID declare the settlement rail this provider serves
	// under (freerouter-d9d routing safety, CROSS-MODE REFUSAL; docs/design/
	// federation-settlement.md invariant (5)). Only a federated PEER vendor sets these
	// (internal/peer/ad.go, mirroring the peer ad's own settlement_mode/chain_id); an
	// ordinary local vendor leaves both "" — no settlement mode declared, because serving a
	// model directly needs no cross-instance settlement rail at all. Pure routing-eligibility
	// metadata, never a metering/billing value (see the package boundary note above) — the
	// catalog lifts it onto Endpoint verbatim and the resolver (internal/catalog/resolve.go)
	// is the only reader.
	SettlementMode    string `json:"settlement_mode,omitempty"`
	SettlementChainID string `json:"settlement_chain_id,omitempty"`
}

// Auth describes the credential SCHEME for a vendor — never the secret itself. The secret
// is resolved elsewhere (operator env or, later, the in-repo BYO store) at egress.
type Auth struct {
	// Scheme is how the credential is presented. Oracle §4 enumerates bearer|header|query;
	// "none" is added for genuinely keyless free/self-host tiers (a real, grounded case —
	// e.g. an anonymous free vendor tier). Flagged as a deliberate schema extension.
	Scheme string `json:"scheme"` // bearer | header | query | none
	// CredentialSource selects operator-held-root vs BYO-per-tenant custody (oracle §4).
	// The adapter only DECLARES this; custody/resolution is the in-repo seam's job.
	CredentialSource string `json:"credential_source,omitempty"` // operator | byok
	HeaderName       string `json:"header_name,omitempty"`       // when Scheme == "header"
	QueryParam       string `json:"query_param,omitempty"`       // when Scheme == "query"
	// KeyEnv is a REFERENCE to where the operator's key is read from — never the key.
	KeyEnv string `json:"key_env,omitempty"`
}

// OpenAICompat captures where the vendor deviates from the OpenAI/OpenRouter wire shape
// (oracle §4 "openai_compat"). The maps here drive the data-driven request/response
// translation in fieldmap.go, so a new vendor is onboarded as DATA, not code.
type OpenAICompat struct {
	ChatCompletionsPath string `json:"chat_completions_path"` // e.g. /chat/completions
	ModelsPath          string `json:"models_path,omitempty"` // vendor discovery, if any
	// Discovery selects how the generic descriptor-driven adapter (internal/adapter/generic)
	// obtains the model list — the one delta that lets a vendor be onboarded as DATA
	// (docs/design/two-sided-supply.md §1.3). "openai_list": decode the standard OpenAI
	// {"object":"list","data":[…]} body at ModelsPath. "static": the model list is carried
	// inline (Onboarding.Models) — the home for a vendor whose discovery body is bespoke
	// (Pollinations) or absent. "none": single-model / no discovery (inline list of one).
	// Empty is treated as "static". A bespoke discovery BODY is the only thing that still
	// needs compiled Go (the parked d36 shim); everything else is a descriptor field.
	Discovery         string            `json:"discovery,omitempty"`          // openai_list | static | none
	Streaming         string            `json:"streaming"`                    // sse | none
	Supports          []string          `json:"supports,omitempty"`           // tools, response_format, reasoning, ...
	FieldMap          map[string]string `json:"field_map,omitempty"`          // rename outbound request keys (e.g. max_tokens->max_output_tokens)
	UnsupportedParams []string          `json:"unsupported_params,omitempty"` // drop these outbound keys
	FinishReasonMap   map[string]string `json:"finish_reason_map,omitempty"`  // normalize vendor finish_reason -> OpenAI (e.g. end_turn->stop)
}

// DataPolicy feeds the oracle's provider.data_collection / zdr filtering (§1.4). It is
// vendor-declared policy metadata for the catalog, not enforcement.
type DataPolicy struct {
	Retention       string   `json:"retention"` // "zero" | "N-days"
	TrainsOnPrompts bool     `json:"trains_on_prompts"`
	TosURL          string   `json:"tos_url,omitempty"`
	Regions         []string `json:"regions,omitempty"` // e.g. ["us","eu"]
}

// Model mirrors the oracle GET /models model object verbatim (§1.3) so the catalog UX is
// drop-in. author/slug ids, the pricing object (USD strings), architecture, top_provider.
type Model struct {
	ID                  string           `json:"id"`                       // author/slug — becomes the catalog id
	CanonicalSlug       string           `json:"canonical_slug,omitempty"` // permanent dated slug (§1.3)
	HuggingFaceID       *string          `json:"hugging_face_id"`          // nullable, per oracle
	Name                string           `json:"name"`
	Created             int64            `json:"created,omitempty"` // unix
	Description         string           `json:"description,omitempty"`
	ContextLength       int              `json:"context_length"`
	Architecture        Architecture     `json:"architecture"`
	Pricing             Pricing          `json:"pricing"` // LIST PRICE ONLY (see Pricing doc)
	TopProvider         TopProvider      `json:"top_provider"`
	PerRequestLimits    *json.RawMessage `json:"per_request_limits"` // null in oracle
	SupportedParameters []string         `json:"supported_parameters,omitempty"`

	// Quantization is the weight quantization this vendor serves the model AT (oracle
	// PublicEndpoint.quantization: "fp8" | "int4" | "bf16" | … | "" unknown). It is an
	// ENDPOINT-LEVEL facet, NOT a /models model-object field — the oracle Model schema has no
	// quantization, and two vendors can serve one model id at different quants. So it is
	// `json:"-"`: it NEVER serializes onto GET /models (that would be an Extra field the model
	// parity ratchet rejects); it is carried here only so catalog.buildEndpoint can lift it onto
	// Endpoint.Quantization, which the resolver's provider.quantizations filter reads and the
	// GET /models/:a/:s/endpoints surface emits. An adapter DECLARES it where the vendor
	// documents a real value; genuinely-unknown stays "" (the resolver treats "" as unknown).
	// It is a routing facet, not a meter — no charge is ever derived from it.
	Quantization string `json:"-"`

	// Egress is the VENDOR-NATIVE model id this endpoint expects on the wire — what the
	// adapter must POST as "model" — as distinct from ID, the oracle `author/slug` CATALOG id
	// the client requests and the meter prices/settles against. The two differ whenever the
	// catalog id is normalized away from the vendor's own id: Together serves
	// `meta-llama/llama-3.3-70b-instruct` (catalog) as `meta-llama/Llama-3.3-70B-Instruct-Turbo`
	// (wire); Groq's catalog id `groq/llama-3.3-70b-versatile` egresses as bare
	// `llama-3.3-70b-versatile`. Like Quantization it is `json:"-"` (never on GET /models) and
	// ENDPOINT-LEVEL: catalog.buildEndpoint lifts it onto Endpoint.EgressModelID, and the router
	// substitutes it into the outbound request per selected candidate (routing.go/embeddings.go)
	// so the vendor receives its own id, not the catalog id. EMPTY means "catalog id IS the wire
	// id" — buildEndpoint defaults EgressModelID to ID, preserving adapters whose ids coincide.
	Egress string `json:"-"`

	// EgressWire is Egress's JSON-SERIALIZABLE counterpart, for a model that arrives through
	// the descriptor-SUBMISSION pipeline (contract.DescriptorSubmission's raw JSON body:
	// operator HTTP submission, or a federated peer ad — internal/peer/ad.go) rather than as
	// a directly-constructed Go value. Egress itself is `json:"-"` (by design: it must NEVER
	// reach GET /models), so it does not survive onboarding.ValidateRaw's json.Unmarshal — a
	// submission that needs a wire id distinct from its catalog id sets THIS field instead;
	// ValidateRaw copies it onto Egress right after unmarshalling (Egress wins if already
	// set — a directly-constructed value never sets EgressWire). It is EQUALLY excluded from
	// the public surface, but PROCEDURALLY rather than structurally: core/models.go's
	// handleModels unconditionally blanks it before responding (mirroring how it POPULATES
	// Links there) — so it is enforced by the same GET /models parity ratchet
	// (internal/parity/models_parity_test.go) Egress/Quantization already answer to, not a
	// weaker guarantee. freerouter-canonical-wire: this is what lets a peer's advertised
	// native model id survive to Endpoint.EgressModelID once its ad is admitted.
	EgressWire string `json:"egress_model_id,omitempty"`

	// The three oracle-REQUIRED model-object fields freerouter closed in parity epic #5.
	// All mirror the oracle §1.3 model object; none carries a metering/tenancy concept.
	//
	//   - Links: related API endpoints for this model (oracle `ModelLinks`). It is a
	//     freerouter-ROUTING datum (the URL of THIS gateway's per-model endpoints surface),
	//     so the /models handler derives it from the id once that read route exists; an
	//     adapter leaves it nil. Emitted non-null by the gateway.
	//   - DefaultParameters: per-model default sampling params (oracle `DefaultParameters`).
	//     Null until a source declares real per-model defaults (breadth lane); nil → JSON
	//     null, which the oracle allows (type [object,null]).
	//   - SupportedVoices: TTS voice list (oracle `supported_voices`); null for non-TTS
	//     models. Null until audio-model metadata is sourced; nil → JSON null (oracle-legal).
	//
	// No omitempty: the oracle REQUIRES all three, so they must appear even when null.
	Links             *ModelLinks        `json:"links"`
	DefaultParameters *DefaultParameters `json:"default_parameters"`
	SupportedVoices   *[]string          `json:"supported_voices"`
}

// ModelLinks mirrors the oracle `ModelLinks`: related API endpoints/resources for a model.
// `details` is the per-model endpoints/details URL (GET /models/:author/:slug/endpoints).
type ModelLinks struct {
	Details string `json:"details"`
}

// DefaultParameters mirrors the oracle `DefaultParameters`: a model's default sampling
// parameters. Every field is nullable (a default may be unset). Pure display metadata — no
// value here is ever debited, summed, or stored (it is not a meter).
type DefaultParameters struct {
	Temperature       *float64 `json:"temperature"`
	TopP              *float64 `json:"top_p"`
	TopK              *int     `json:"top_k"`
	FrequencyPenalty  *float64 `json:"frequency_penalty"`
	PresencePenalty   *float64 `json:"presence_penalty"`
	RepetitionPenalty *float64 `json:"repetition_penalty"`
}

// Architecture mirrors oracle §1.3 architecture.
type Architecture struct {
	Modality         string   `json:"modality,omitempty"`
	InputModalities  []string `json:"input_modalities"`
	OutputModalities []string `json:"output_modalities"`
	Tokenizer        string   `json:"tokenizer,omitempty"`
	InstructType     *string  `json:"instruct_type"`
}

// Pricing mirrors the oracle pricing object (§1.3): every value is a STRING expressing
// USD PER UNIT (per-token for prompt/completion/cache; per-request for request; etc.);
// "0" marks a free/zero-cost dimension; a dimension is present only where it applies.
//
// ── LIST PRICE ONLY. This is the operator's DISPLAYED price, not a charge. ──
// The adapter DECLARES it; the in-repo meter ENFORCES the billed unit at egress
// (oracle §3 MOAT-DIVERGE, contract.md CONTRACT-CRED-3). No value here is ever debited,
// summed, or stored by freerouter — that would be metering, which the adapter never does.
type Pricing struct {
	Prompt            string `json:"prompt"`                       // USD/token, input
	Completion        string `json:"completion"`                   // USD/token, output
	Request           string `json:"request,omitempty"`            // USD/request
	Image             string `json:"image,omitempty"`              // USD/image
	WebSearch         string `json:"web_search,omitempty"`         // USD/call
	InputCacheRead    string `json:"input_cache_read,omitempty"`   // USD/token
	InputCacheWrite   string `json:"input_cache_write,omitempty"`  // USD/token
	InternalReasoning string `json:"internal_reasoning,omitempty"` // USD/token
}

// TopProvider mirrors oracle §1.3 top_provider.
type TopProvider struct {
	ContextLength       int  `json:"context_length,omitempty"`
	MaxCompletionTokens int  `json:"max_completion_tokens,omitempty"`
	IsModerated         bool `json:"is_moderated"`
}

// EndpointHealth powers the model-page providers table (oracle §2.2, §4). These are
// MEASURED by freerouter (routing/telemetry), never vendor-declared — an adapter leaves
// them nil. Included in the schema for shape-parity; the adapter never fills them.
type EndpointHealth struct {
	ThroughputTPS *float64 `json:"throughput_tps"`
	LatencyP50MS  *float64 `json:"latency_p50_ms"`
	UptimePct     *float64 `json:"uptime_pct"`
}
