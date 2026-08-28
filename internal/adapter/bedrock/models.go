package bedrock

import (
	"strconv"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/canonical"
)

// This file is freerouter's CURATED Bedrock catalog. Unlike an OpenAI-list vendor, Bedrock
// is not live-discovered: ListFoundationModels returns hundreds of entries — many not served
// through Converse, none carrying pricing — so it is the wrong seed for a marketplace catalog.
// Instead the catalog is a hand-curated set of the Converse-served models we actually route to,
// each stamped with the operator's declared LIST PRICE.
//
// ── PRICE SOURCE (CLAUDE.md rule 10 — drift tracking) ────────────────────────────────────
// The per-MTok rates and upstream bedrock ids below are seeded from forge's model catalog,
// forge internal/catalog/models.yaml, the `path: converse` entries (the authoritative
// upstream Bedrock on-demand rates the portfolio already meters against). If forge's YAML
// rates change, THESE numbers must be re-synced — they are a COPY, and a copy drifts. The
// values are USD-per-MTok (input/output) exactly as models.yaml records them; Models() below
// converts them to the oracle's USD-per-TOKEN display strings.
//
// BOUNDARY: this is LIST PRICE (display metadata) only. The in-repo meter enforces the
// billed unit at egress; nothing here is ever debited, summed, or stored (boundary_test.go).

// modelSeed is one curated catalog entry: the freerouter model slug, the upstream Bedrock
// modelId (a cross-region inference-profile id for the us.* families), context window, the
// per-MTok list rates, and capability flags used to shape the oracle Model.
type modelSeed struct {
	slug              string   // legacy bedrock-facing slug (kept for bedrockIDFor back-compat)
	canonical         string   // SHARED canonical author/slug — the catalog id, coalesces with other vendors/peers serving the same model
	bedrockID         string   // upstream Converse modelId (the id sent to AWS) — the Egress wire id
	name              string   // catalog display name
	contextWindow     int      // max context window (tokens)
	inputPerMTok      float64  // USD per million input tokens (list price)
	outputPerMTok     float64  // USD per million output tokens (list price)
	cacheReadPerMTok  float64  // USD per million cache-read tokens (0 = no cache SKU)
	cacheWritePerMTok float64  // USD per million cache-write tokens (0 = no cache SKU)
	inputModalities   []string // "text" or "text","image"
	tools             bool     // vendor supports tool use for this model
}

// seeds is the curated Converse catalog, seeded from forge models.yaml `path: converse`
// entries (see the PRICE SOURCE note above). Slugs are freerouter-facing; bedrockID is the
// upstream id used in the Converse call.
var seeds = []modelSeed{
	// Anthropic Claude family — served on Bedrock only via us.* cross-region inference
	// profiles (the us. prefix is mandatory; there is no in-region on-demand endpoint).
	{slug: "claude-opus-4-8", canonical: "anthropic/claude-opus-4-8", bedrockID: "us.anthropic.claude-opus-4-8", name: "Claude Opus 4.8", contextWindow: 200000, inputPerMTok: 5.00, outputPerMTok: 25.00, cacheReadPerMTok: 0.50, cacheWritePerMTok: 6.25, inputModalities: []string{"text", "image"}, tools: true},
	{slug: "claude-opus-4-7", canonical: "anthropic/claude-opus-4-7", bedrockID: "us.anthropic.claude-opus-4-7", name: "Claude Opus 4.7", contextWindow: 200000, inputPerMTok: 5.00, outputPerMTok: 25.00, cacheReadPerMTok: 0.50, cacheWritePerMTok: 6.25, inputModalities: []string{"text", "image"}, tools: true},
	{slug: "claude-opus-4-6", canonical: "anthropic/claude-opus-4-6", bedrockID: "us.anthropic.claude-opus-4-6-v1", name: "Claude Opus 4.6", contextWindow: 200000, inputPerMTok: 5.00, outputPerMTok: 25.00, cacheReadPerMTok: 0.50, cacheWritePerMTok: 6.25, inputModalities: []string{"text", "image"}, tools: true},
	{slug: "claude-sonnet-5", canonical: "anthropic/claude-sonnet-5", bedrockID: "us.anthropic.claude-sonnet-5", name: "Claude Sonnet 5", contextWindow: 200000, inputPerMTok: 2.00, outputPerMTok: 10.00, cacheReadPerMTok: 0.20, cacheWritePerMTok: 2.50, inputModalities: []string{"text", "image"}, tools: true},
	{slug: "claude-sonnet-4-6", canonical: "anthropic/claude-sonnet-4-6", bedrockID: "us.anthropic.claude-sonnet-4-6", name: "Claude Sonnet 4.6", contextWindow: 200000, inputPerMTok: 3.00, outputPerMTok: 15.00, cacheReadPerMTok: 0.30, cacheWritePerMTok: 3.75, inputModalities: []string{"text", "image"}, tools: true},
	{slug: "claude-haiku-4-5", canonical: "anthropic/claude-haiku-4-5", bedrockID: "us.anthropic.claude-haiku-4-5-20251001-v1:0", name: "Claude Haiku 4.5", contextWindow: 200000, inputPerMTok: 1.00, outputPerMTok: 5.00, cacheReadPerMTok: 0.10, cacheWritePerMTok: 1.25, inputModalities: []string{"text", "image"}, tools: true},

	// Amazon Nova family.
	{slug: "nova-pro", canonical: "amazon/nova-pro", bedrockID: "amazon.nova-pro-v1:0", name: "Amazon Nova Pro", contextWindow: 300000, inputPerMTok: 0.80, outputPerMTok: 3.20, cacheReadPerMTok: 0.20, cacheWritePerMTok: 1.00, inputModalities: []string{"text", "image"}, tools: true},
	{slug: "nova-lite", canonical: "amazon/nova-lite", bedrockID: "amazon.nova-lite-v1:0", name: "Amazon Nova Lite", contextWindow: 300000, inputPerMTok: 0.06, outputPerMTok: 0.24, inputModalities: []string{"text", "image"}, tools: true},
	{slug: "nova-micro", canonical: "amazon/nova-micro", bedrockID: "amazon.nova-micro-v1:0", name: "Amazon Nova Micro", contextWindow: 128000, inputPerMTok: 0.035, outputPerMTok: 0.14, inputModalities: []string{"text"}, tools: true},

	// Open-weight models served through Bedrock Converse (canonical ids coalesce with DeepInfra & peers).
	{slug: "llama-3.3-70b", canonical: "meta-llama/llama-3.3-70b-instruct", bedrockID: "us.meta.llama3-3-70b-instruct-v1:0", name: "Llama 3.3 70B Instruct", contextWindow: 128000, inputPerMTok: 0.72, outputPerMTok: 0.72, inputModalities: []string{"text"}, tools: true},
	{slug: "deepseek-r1", canonical: "deepseek-ai/deepseek-r1", bedrockID: "us.deepseek.r1-v1:0", name: "DeepSeek-R1", contextWindow: 128000, inputPerMTok: 1.35, outputPerMTok: 5.40, inputModalities: []string{"text"}, tools: false},
	{slug: "qwen3-32b", canonical: "qwen/qwen3-32b", bedrockID: "qwen.qwen3-32b-v1:0", name: "Qwen3 32B", contextWindow: 131072, inputPerMTok: 0.20, outputPerMTok: 0.60, inputModalities: []string{"text"}, tools: true},
}

// bedrockIDFor resolves a request model id to the upstream Bedrock modelId. It accepts either
// the namespaced catalog id ("bedrock/claude-opus-4-8"), the bare slug ("claude-opus-4-8"),
// or a raw upstream bedrock id (passed through unchanged) — so both routed traffic (which
// carries the namespaced id) and a direct bedrock_id call resolve correctly.
func bedrockIDFor(model string) string {
	slug := model
	if len(model) > len(Slug)+1 && model[:len(Slug)+1] == Slug+"/" {
		slug = model[len(Slug)+1:]
	}
	for _, s := range seeds {
		if s.slug == slug {
			return s.bedrockID
		}
	}
	// Unknown to the curated catalog: pass the id straight through as the bedrock modelId.
	return model
}

// curatedModels renders the curated seeds into oracle §1.3 Model objects, stamping each with
// the operator's declared LIST PRICE (USD-per-token strings) derived from the per-MTok seed
// rates. This is the STATIC catalog Models() returns — no network discovery.
func curatedModels() []adapter.Model {
	out := make([]adapter.Model, 0, len(seeds))
	for _, s := range seeds {
		id := canonical.Resolve(s.canonical) // shared canonical author/slug — coalesces across vendors/peers
		supported := []string{"max_tokens", "temperature", "top_p", "stop", "stream"}
		if s.tools {
			supported = append(supported, "tools", "tool_choice")
		}
		pricing := adapter.Pricing{
			Prompt:     perMTokToPerTokenString(s.inputPerMTok),
			Completion: perMTokToPerTokenString(s.outputPerMTok),
			Request:    "0",
		}
		if s.cacheReadPerMTok > 0 {
			pricing.InputCacheRead = perMTokToPerTokenString(s.cacheReadPerMTok)
		}
		if s.cacheWritePerMTok > 0 {
			pricing.InputCacheWrite = perMTokToPerTokenString(s.cacheWritePerMTok)
		}
		out = append(out, adapter.Model{
			ID:            id,
			CanonicalSlug: id,
			Egress:        s.bedrockID, // vendor-native WIRE id (Converse modelId); routing POSTs this, not the canonical catalog id
			HuggingFaceID: nil,
			Name:          s.name,
			ContextLength: s.contextWindow,
			Architecture: adapter.Architecture{
				Modality:         "text->text",
				InputModalities:  s.inputModalities,
				OutputModalities: []string{"text"},
				Tokenizer:        "Other",
				InstructType:     nil,
			},
			Pricing: pricing,
			TopProvider: adapter.TopProvider{
				ContextLength: s.contextWindow,
				IsModerated:   false,
			},
			PerRequestLimits:    nil,
			SupportedParameters: supported,
		})
	}
	return out
}

// perMTokToPerTokenString converts a USD-per-MILLION-token list rate to the oracle's
// USD-per-TOKEN decimal string. It is the exact inverse of catalog.perTokenToPerMTok, so a
// stamped price round-trips through catalog.ListPriceToMeterPrice back to the seed rate.
func perMTokToPerTokenString(perMTok float64) string {
	return strconv.FormatFloat(perMTok/1_000_000, 'f', -1, 64)
}
