// Package canonical resolves a vendor-native or peer-advertised model id to the SHARED CANONICAL
// author/slug used as the catalog id. It is the single source of truth that makes the same model —
// served by multiple LOCAL vendors (deepinfra, bedrock, …) AND by federated PEERS — coalesce into
// ONE catalog record with N priced endpoints: the marketplace comparison surface (each source's
// cost / performance / availability for one model).
//
// The SOURCE stays a separate facet (catalog Endpoint.Vendor = "deepinfra" | "bedrock" |
// "peer:<pubkey>", with the hoster's markup already in that endpoint's price) and the vendor-native
// WIRE id stays Endpoint.EgressModelID (freerouter-45f). Only the catalog id is canonicalized here.
//
// It is a LEAF package (stdlib only, no freerouter imports) so adapters, the catalog, and the peer
// discovery path (internal/peer/ad.go) can all call Resolve without an import cycle.
package canonical

import "strings"

// aliases maps a KNOWN native/variant model id (lowercased) to its canonical author/slug. Only ids
// whose native form differs from the canonical need an entry — an id already in canonical form
// resolves to itself. This is the curated cross-vendor equivalence table (the same job OpenRouter
// does mapping each provider's model to one canonical id). Extend it as vendors/peers are added.
//
// Keys are lowercased; values are the canonical id EXACTLY as it should appear in the catalog
// (lowercase author/slug). Two sources coalesce iff Resolve() returns the identical string for
// both, so every entry that should compare against another must map to the byte-identical value.
var aliases = map[string]string{
	// Meta Llama 3.3 70B — DeepInfra ships the "-Turbo" serving variant; Bedrock the base slug.
	"meta-llama/llama-3.3-70b-instruct-turbo": "meta-llama/llama-3.3-70b-instruct",
	"meta-llama/llama-3.3-70b":                "meta-llama/llama-3.3-70b-instruct",
	// Qwen3 32B — DeepInfra id is mixed-case "Qwen/Qwen3-32B"; normalize to lowercase canonical.
	"qwen/qwen3-32b": "qwen/qwen3-32b",
	// DeepSeek R1 — DeepInfra exposes the dated R1-0528 point release; Bedrock the base R1. Treat
	// them as the same canonical R1 endpoint for comparison (both are "DeepSeek R1").
	"deepseek-ai/deepseek-r1-0528": "deepseek-ai/deepseek-r1",
	"deepseek-ai/deepseek-r1":      "deepseek-ai/deepseek-r1",
}

// Resolve returns the canonical author/slug catalog id for a vendor-native or peer-advertised model
// id. A known variant maps through the alias table; anything else (already canonical author/slug,
// or a single-source model that needs no coalescing) is returned trimmed and unchanged. Case is
// preserved for non-aliased ids — sources coalesce only when they Resolve to the identical string,
// so add an alias entry for any model whose two sources spell it differently.
func Resolve(id string) string {
	id = strings.TrimSpace(id)
	if c, ok := aliases[strings.ToLower(id)]; ok {
		return c
	}
	return id
}
