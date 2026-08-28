package deepinfra

import (
	"strconv"
	"strings"

	"github.com/3dl-dev/freerouter/internal/adapter"
)

// This file is the operator's curated LIST PRICE table for DeepInfra. DeepInfra's
// /v1/openai/models discovery returns NO prices (unlike Groq, whose rate the adapter stamps
// uniformly), so the operator declares the display rate here, per model. It is DISPLAY
// metadata only — USD-PER-TOKEN decimal strings (oracle §1.3) that the catalog shows at GET
// /models and the linked meter settles against via catalog.ListPriceToMeterPrice
// (freerouter-045, the single source of price). This file computes, debits, and stores NO
// cost; it is a static data table the boundary_test.go structural check permits.
//
// The rates approximate DeepInfra's published per-model list prices at onboarding time. A
// real deployment refines them here (data, not code). The ONE invariant: never leave "0"
// while the model is billable — that is the "Free"-but-charged divergence the boundary
// closes — so every unknown model falls through to a CONSERVATIVE non-zero default, and the
// operator is never silently under-billed for a model the table missed.

// rate is a per-model list price expressed as USD PER MILLION TOKENS (the human-readable
// form DeepInfra publishes). priceFor scales it to the oracle's USD-per-token strings.
type rate struct {
	inputPerMTok  float64
	outputPerMTok float64
}

// curatedPrices maps a DeepInfra upstream model id (the id BEFORE the "deepinfra/" author
// prefix, exactly as discovery returns it) to the operator's declared list price. Covers
// the popular families DeepInfra hosts: llama-3.x, qwen, deepseek, mixtral. Keys are matched
// case-insensitively (see priceFor).
var curatedPrices = map[string]rate{
	// ── Meta Llama 3.x ──
	"meta-llama/meta-llama-3.1-8b-instruct":   {0.03, 0.05},
	"meta-llama/meta-llama-3.1-70b-instruct":  {0.23, 0.40},
	"meta-llama/meta-llama-3.1-405b-instruct": {0.90, 0.90},
	"meta-llama/llama-3.3-70b-instruct":       {0.23, 0.40},
	"meta-llama/llama-3.3-70b-instruct-turbo": {0.12, 0.30},
	"meta-llama/meta-llama-3-8b-instruct":     {0.03, 0.06},
	"meta-llama/meta-llama-3-70b-instruct":    {0.23, 0.40},

	// ── Qwen ──
	"qwen/qwen2.5-72b-instruct":       {0.23, 0.40},
	"qwen/qwen2.5-7b-instruct":        {0.05, 0.10},
	"qwen/qwen2.5-coder-32b-instruct": {0.07, 0.16},
	"qwen/qwq-32b":                    {0.15, 0.20},

	// ── DeepSeek ──
	"deepseek-ai/deepseek-v3":                   {0.49, 0.89},
	"deepseek-ai/deepseek-r1":                   {0.55, 2.19},
	"deepseek-ai/deepseek-r1-distill-llama-70b": {0.23, 0.69},

	// ── Mistral / Mixtral ──
	"mistralai/mixtral-8x7b-instruct-v0.1":  {0.24, 0.24},
	"mistralai/mixtral-8x22b-instruct-v0.1": {0.65, 0.65},
	"mistralai/mistral-7b-instruct-v0.3":    {0.03, 0.05},
	"mistralai/mistral-nemo-instruct-2407":  {0.04, 0.10},
}

// familyRates is a fallback for models whose exact id is not in curatedPrices but whose
// FAMILY is recognizable from a substring of the (lowercased) id. Checked in order after the
// exact map misses, before the conservative default. Keeps a newly-released point-version of
// a known family priced sensibly instead of dropping to the default.
var familyRates = []struct {
	match string
	rate  rate
}{
	{"deepseek-r1", rate{0.55, 2.19}},
	{"deepseek", rate{0.49, 0.89}},
	{"mixtral-8x22b", rate{0.65, 0.65}},
	{"mixtral", rate{0.24, 0.24}},
	{"405b", rate{0.90, 0.90}},
	{"qwen", rate{0.23, 0.40}},
	{"70b", rate{0.23, 0.40}},
	{"llama-3", rate{0.10, 0.20}},
	{"mistral", rate{0.04, 0.10}},
}

// defaultRate is the CONSERVATIVE non-zero fallback for any model the table does not
// recognize: never "0" while billable. It is deliberately not the cheapest tier — an
// unknown model bills at a safe operator rate rather than under-charging.
var defaultRate = rate{0.50, 0.50}

// priceFor resolves an upstream DeepInfra model id to the operator's declared LIST PRICE,
// as oracle §1.3 USD-per-token decimal strings. Exact curated match wins; else a family
// substring match; else the conservative non-zero default. It never returns "0" for the
// prompt/completion dimensions — the boundary's "never Free-but-charged" invariant.
// priceForLive resolves the list price PREFERRING the vendor's live per-model rate (from
// /models/list, fetched at discovery) and otherwise falling back to priceFor (curated table →
// family → conservative default). A live rate is used only when BOTH billable dimensions are
// positive — a chat model's prompt AND completion are billable, so a live row missing either is
// treated as unusable and the curated/default takes over, preserving the "never 0 while
// billable" invariant. This is what makes the displayed + metered price equal DeepInfra's
// ACTUAL published rate for every served model, not a hand-maintained guess.
func priceForLive(live map[string]liveInfo, upstreamID string) adapter.Pricing {
	if live != nil {
		if info, ok := live[strings.ToLower(strings.TrimSpace(upstreamID))]; ok {
			p := info.price
			switch {
			// Chat/token models: BOTH dimensions are billable, so require both positive — a
			// live row missing either is unusable and the curated/default takes over.
			case p.inputPerMTok > 0 && p.outputPerMTok > 0:
				return adapter.Pricing{
					Prompt:     perMTokToPerTokenString(p.inputPerMTok),
					Completion: perMTokToPerTokenString(p.outputPerMTok),
					Request:    "0",
				}
			// Input-only models (embeddings): completion is genuinely non-billable, so "0" for it
			// is correct, not the Free-but-charged divergence. Only the input rate must be real.
			case info.inputOnly && p.inputPerMTok > 0:
				return adapter.Pricing{
					Prompt:     perMTokToPerTokenString(p.inputPerMTok),
					Completion: "0",
					Request:    "0",
				}
			}
		}
	}
	return priceFor(upstreamID)
}

func priceFor(upstreamID string) adapter.Pricing {
	id := strings.ToLower(strings.TrimSpace(upstreamID))
	r, ok := curatedPrices[id]
	if !ok {
		r = defaultRate
		for _, f := range familyRates {
			if strings.Contains(id, f.match) {
				r = f.rate
				break
			}
		}
	}
	return adapter.Pricing{
		Prompt:     perMTokToPerTokenString(r.inputPerMTok),
		Completion: perMTokToPerTokenString(r.outputPerMTok),
		Request:    "0",
	}
}

// perMTokToPerTokenString converts a USD-per-million-tokens rate to the oracle's
// USD-per-token decimal string. Rendered fixed-point (never scientific) with 12 fractional
// digits — ample for sub-nano per-token rates (e.g. 0.23/MTok -> 0.00000023) — then trimmed
// of trailing-zero noise so it round-trips cleanly through strconv.ParseFloat in the catalog
// bridge (catalog.ListPriceToMeterPrice).
func perMTokToPerTokenString(perMTok float64) string {
	perToken := perMTok / 1_000_000.0
	s := strconv.FormatFloat(perToken, 'f', 12, 64)
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	if s == "" || s == "-" || s == "-0" {
		return "0"
	}
	return s
}
