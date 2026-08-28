// Package adapter defines freerouter's NORMALIZED PROVIDER-ADAPTER CONTRACT: the
// single shape every inference vendor is described in, and the Go interface a vendor
// adapter implements so the catalog can list it and the router (freerouter-ffa) can
// call it.
//
// This is the shape the agent-driven onboarding skill EMITS (see Onboarding) and the
// shape routing CONSUMES. It is derived verbatim from the OpenRouter oracle's target
// schema — docs/design/openrouter-oracle.md §4 (the normalized provider-adapter
// schema), §1.3 (the GET /models model object), §1.2 (the chat wire shape) and §1.4
// (the provider/data-policy knobs). The oracle is authoritative; where a field appears
// here it mirrors the oracle name and JSON shape so drop-in OpenRouter/OpenAI clients
// and the OpenRouter-parity catalog UX work unchanged.
//
// ── THE ONE BOUNDARY (do not cross) ────────────────────────────────────────────────
// An adapter TALKS TO A PROVIDER. It NEVER METERS. Concretely:
//
//   - Pricing here is the operator's LIST PRICE only (USD strings, oracle §1.3
//     semantics). It is catalog/display metadata. The BILLED unit cost is computed and
//     recorded by the in-repo meter at egress — a SEPARATE seam (docs/design/
//     contract.md §2). No adapter type carries cost, is_byok, balance, wallet, ledger,
//     tenant, or account fields; the boundary_test asserts this structurally.
//   - The adapter returns the vendor's OpenAI-shaped response verbatim (token counts in
//     the usage envelope are relayed, never persisted, never priced). usage.cost /
//     usage.is_byok are deliberately ABSENT from the wire types — they are the meter's
//     to attach, per oracle §3 (MOAT-DIVERGE).
//   - An adapter stands up NO storage of any kind. It is a stateless translator between
//     freerouter's OpenAI surface and one vendor's OpenAI-compatible endpoint.
//
// The metering seam (Reserve→Settle→Record against the in-repo meter) wraps this egress separately;
// it is NOT this package's concern and is NOT imported here.
package adapter

import "context"

// Provider is the normalized adapter every inference vendor is reached through. One
// hand-built or onboarding-skill-emitted implementation exists per vendor; the router
// holds a set of these and never speaks a vendor's private dialect directly.
//
// Every method is a pure translation between freerouter's OpenAI-compatible surface and
// the vendor. No method meters, prices, stores, or resolves a tenant.
type Provider interface {
	// Descriptor returns the static normalized description of this vendor: identity,
	// base_url, auth scheme, the OpenAI-compat field-map, and data policy (oracle §4
	// "provider" object). It contains no secret — only a key_env reference.
	Descriptor() ProviderDescriptor

	// Models returns the vendor's catalog entries normalized to the oracle GET /models
	// model shape (§1.3), each stamped with the operator's declared LIST PRICE. It may
	// perform live discovery against the vendor and normalize the result; the pricing
	// it stamps is operator-declared display metadata, never a metered charge.
	Models(ctx context.Context) ([]Model, error)

	// Chat performs one non-streaming OpenAI-compatible chat round-trip against the
	// vendor, applying the descriptor's request field-map and finish_reason_map, and
	// returns an OpenAI-shaped response. It never computes cost.
	Chat(ctx context.Context, req ChatRequest) (ChatResponse, error)

	// ChatStream performs a streaming round-trip, invoking sink for each normalized
	// OpenAI chat.completion.chunk as it arrives (flush-per-event; no accumulation).
	// It returns when the vendor stream ends or sink returns an error.
	ChatStream(ctx context.Context, req ChatRequest, sink func(ChatChunk) error) error
}

// Onboarding is the full normalized bundle the agent-driven onboarding skill emits for
// one vendor — the top-level object of oracle §4. Registering it makes the vendor appear
// in the catalog and become routable. It holds NO metering/tenant/ledger fields.
type Onboarding struct {
	Provider       ProviderDescriptor `json:"provider"`
	Models         []Model            `json:"models"`
	EndpointHealth EndpointHealth     `json:"endpoint_health"`
}
