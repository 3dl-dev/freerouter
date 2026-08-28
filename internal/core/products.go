package core

// products.go defines freerouter's PRODUCT store seam: per-account settings (default provider
// routing prefs + privacy/data-policy) and per-key display metadata (the human name of a minted
// key). This is PRODUCT data — routing preferences and UX labels — NOT metering or tenancy.
//
// BOUNDARY: the metering library owns the KEY ITSELF (token hash → account, auth, per-key budget,
// revocation) and every balance/usage/tenant record; it stays extraction-clean and free of
// product vocabulary. freerouter must NOT reimplement any of that. But a key's human NAME and an
// account's default routing prefs are product concepts (routing/UX vocabulary), so they live here,
// behind an INJECTED seam — the host-agnostic core holds no state of its own; a ProductStore is a
// dependency wired at boot exactly like the meter seam (handler.go BOUNDARY note). The metering
// library never learns these fields, which is what keeps it forge-2.0-extractable.
//
// The shipped impl (internal/prefstore.Memory) is process-local; durable persistence across a
// restart is a follow-up (flagged in the epic-#8 report), not a change to this seam.

import (
	"context"
	"encoding/json"
	"time"
)

// AccountSettings is a tenant's account-level product preferences (OpenRouter-parity epic #8):
// the default provider routing prefs applied when a chat omits its own, plus the privacy /
// data-policy default. Stored and served verbatim; freerouter interprets Provider only by
// handing it to the SAME parser a request's own `provider` object uses (no divergent shape).
type AccountSettings struct {
	// Provider is the account-default `provider` routing-prefs object — the exact oracle
	// request `provider` shape (order/only/ignore/sort/data_collection/…). Applied as defaults
	// when a chat carries no provider prefs of its own. Empty (nil) = no account default.
	Provider json.RawMessage `json:"provider,omitempty"`
	// DataCollection is the privacy / data-policy default ("allow" | "deny"). "deny" keeps only
	// endpoints that do NOT train on prompts. It is a convenience mirror of the provider prefs'
	// data_collection dimension, folded into the effective prefs at routing time when the
	// request (and the Provider default above) do not already set it. Empty = unset (allow).
	DataCollection string `json:"data_collection,omitempty"`
}

// KeyMeta is freerouter's PRODUCT display metadata for one minted key, addressed by the key's
// NON-SECRET token hash: the human name and when it was created. The key itself (hash→account,
// auth, budget, revocation) is the metering library's; this is only the display annotation, so
// key naming stays out of the extraction-clean metering library.
type KeyMeta struct {
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
}

// Preset is a saved, named bundle of inference config for one account (OpenRouter-parity
// #298): a model (and optional fallback models), sampling params, a system prompt, and
// provider routing prefs. A caller applies it in a request by reference (model
// "@preset/<slug>", a combined "vendor/model@preset/<slug>", or a top-level "preset" field);
// the request's own explicit fields override the preset's (routing.go / applyPreset). It is
// PRODUCT config — routing preferences + a saved prompt — NOT metering: it holds no balance,
// usage, tenant, or credential, so it stays out of the extraction-clean metering library.
//
// The sampling params mirror the typed ChatCompletionRequest fields (pointers so "unset" is
// distinct from a zero value), and Provider is the exact oracle `provider` routing object
// (json.RawMessage, handed verbatim to the SAME parser a request's own `provider` uses).
type Preset struct {
	// Slug is the account-unique, URL-safe id a request references (@preset/<slug>). Name is
	// the human label shown in the UI; it defaults to the slug when omitted.
	Slug string `json:"slug"`
	Name string `json:"name"`

	// Model / Models are the preset's primary model and optional fallback list (applied as the
	// request's model + `models` when the request does not name its own).
	Model  string   `json:"model,omitempty"`
	Models []string `json:"models,omitempty"`

	// Sampling params — pointers so an unset param is distinct from an explicit zero (mirrors
	// ChatCompletionRequest). Applied as the base; a request's own explicit value overrides.
	Temperature      *float64 `json:"temperature,omitempty"`
	MaxTokens        *int     `json:"max_tokens,omitempty"`
	TopP             *float64 `json:"top_p,omitempty"`
	FrequencyPenalty *float64 `json:"frequency_penalty,omitempty"`
	PresencePenalty  *float64 `json:"presence_penalty,omitempty"`
	Seed             *int     `json:"seed,omitempty"`

	// SystemPrompt is prepended as a system message when the request carries no system message
	// of its own. Provider is the account-default `provider` routing object (opaque here).
	SystemPrompt string          `json:"system_prompt,omitempty"`
	Provider     json.RawMessage `json:"provider,omitempty"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// ProductStore persists freerouter's per-account settings and per-key display metadata. It is a
// PRODUCT store (preferences + names) and holds NO balance, usage, tenant, or credential — those
// are the metering library's. A missing record is NOT an error: GetSettings returns the zero
// value, KeyMeta returns ok=false.
type ProductStore interface {
	// GetSettings returns the account's saved settings, or the zero value when none are saved.
	GetSettings(ctx context.Context, accountID string) (AccountSettings, error)
	// PutSettings replaces the account's saved settings.
	PutSettings(ctx context.Context, accountID string, s AccountSettings) error
	// SetKeyMeta stores (or replaces) the display metadata for a key, keyed by its token hash.
	SetKeyMeta(ctx context.Context, tokenHash string, m KeyMeta) error
	// KeyMeta returns the display metadata for a key's token hash; ok=false when none is stored.
	KeyMeta(ctx context.Context, tokenHash string) (KeyMeta, bool, error)
	// DeleteKeyMeta removes a key's display metadata (on key delete). Absent is not an error.
	DeleteKeyMeta(ctx context.Context, tokenHash string) error

	// ListPresets returns every saved preset for an account (empty slice when none). Order is
	// not guaranteed; the handler sorts for a stable UI listing.
	ListPresets(ctx context.Context, accountID string) ([]Preset, error)
	// GetPreset returns one account preset by slug; ok=false when none is stored under that slug.
	GetPreset(ctx context.Context, accountID, slug string) (Preset, bool, error)
	// PutPreset stores (or replaces) a preset under (accountID, slug).
	PutPreset(ctx context.Context, accountID string, p Preset) error
	// DeletePreset removes an account preset by slug. Absent is not an error.
	DeletePreset(ctx context.Context, accountID, slug string) error
}
