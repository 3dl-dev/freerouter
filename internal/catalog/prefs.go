package catalog

// prefs.go is the small EXPORTED seam the metered router (internal/core, routing-engine
// outcome D) uses to build a RouteSpec from an inbound request's raw `provider` object. The
// decode logic itself lives in resolve.go (outcome B, the pure resolver) and is intentionally
// unexported there so the resolver owns its own parsing; this thin wrapper exposes it to
// product code WITHOUT re-implementing or altering any resolver behavior.

// ParseProviderPrefs decodes the raw request `provider` JSON object into ProviderPrefs. A nil
// or empty body yields zero-value prefs (OpenRouter defaults). Malformed JSON is an error the
// caller maps to a 400 (never a silent drop of the routing directives). It delegates verbatim
// to the resolver's internal parser — the single source of truth for the `provider` wire shape.
func ParseProviderPrefs(raw []byte) (ProviderPrefs, error) {
	return parseProviderPrefs(raw)
}
