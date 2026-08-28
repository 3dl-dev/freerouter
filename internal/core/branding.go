package core

// branding.go serves freerouter's CONFIG-DRIVEN BRANDING surface: the small bundle of
// optional DISPLAY metadata (product name, logo, accent color, support/docs links) an
// operator sets to skin the product WITHOUT touching code or forking. It is the overlay
// MECHANISM (docs/design/hoistable-and-operated.md): the OSS core ships a GENERIC default
// (name "freerouter", no logo, neutral theme); an operator supplies real brand values as
// PRIVATE overlay config at deploy (FREEROUTER_BRAND_* env, wired in internal/gateway/
// config.go), never committed to the core.
//
// BOUNDARY: branding is pure product/UX DISPLAY metadata. It touches NO metering, ledger,
// or tenant model — it is served read-only and unauthenticated (it is public display data,
// like the model catalog), and it stores nothing.

import (
	"net/http"

	"github.com/3dl-dev/freerouter/internal/version"
)

// Branding is the operator-skinnable display surface, served at GET /api/v1/branding. Every
// field is OPTIONAL: a zero-value Branding renders as the generic default (name == the OSS
// product name, no logo, neutral theme), so the shipped UI is unchanged when nothing is set.
// An operator overrides any subset via the private config overlay (FREEROUTER_BRAND_*); the
// core bakes no operator brand.
type Branding struct {
	// Name is the product display name (document title + header). Empty → DefaultBrandName.
	Name string `json:"name"`
	// LogoURL is an optional logo image URL or data-URI shown in the header. Empty → no logo
	// (the name text stands alone, exactly as today).
	LogoURL string `json:"logo_url,omitempty"`
	// Accent is an optional CSS color the SPA applies as its accent (the --fr-accent variable).
	// Empty → the stylesheet's built-in neutral accent (unchanged).
	Accent string `json:"accent,omitempty"`
	// SupportURL is an optional support/contact link surfaced in the header. Empty → absent.
	SupportURL string `json:"support_url,omitempty"`
	// DocsURL is an optional documentation link surfaced in the header. Empty → absent.
	DocsURL string `json:"docs_url,omitempty"`
}

// DefaultBrandName is the GENERIC default product name — the OSS product name, never an
// operator brand. It keeps the core OSS-clean: an unconfigured gateway self-describes as
// "freerouter", and only a private overlay changes it.
const DefaultBrandName = version.Name

// withDefaults returns a copy with the generic default filled in for any unset field. Only
// Name has a non-empty default; the rest are legitimately absent when unset.
func (b Branding) withDefaults() Branding {
	if b.Name == "" {
		b.Name = DefaultBrandName
	}
	return b
}

// handleBranding serves the (defaulted) branding metadata as a public, unauthenticated JSON
// GET. Absent operator config it returns the generic default — never an operator brand baked
// into the core. It is stateless and reads nothing.
func handleBranding(cfg *Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, cfg.Branding.withDefaults())
	}
}
