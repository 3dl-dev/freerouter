// Package onboarding is the GO-LIVE GATE for runtime provider onboarding
// (docs/design/two-sided-supply.md §2.3–§2.4): before a generated ProviderDescriptor is
// marked live in the catalog store, it must pass a STRUCTURAL validator (this file) and a
// LIVE PROBE + seam-metering proof (probe.go). It is the gate that the runtime Claude
// descriptor service (D) and the in-app onboarding flow (G) invoke; it does NOT generate
// the descriptor (D) or persist it (the catalog store, 901).
//
// THE ONE BOUNDARY, enforced at runtime: a descriptor that reaches the live catalog is a
// PURE TRANSLATOR — it carries no cost/is_byok/balance/tenant/ledger field and routes
// egress THROUGH the seam (the secret materializes only in Meter.Credential, applied via
// adapter.ApplyAuth). This package NEVER meters; the metering proof (probe.go) drives
// the in-repo metering library's reserve→settle spine through freerouter's meter seam
// (internal/meter.Meter), reusing it, reimplementing nothing.
//
// The metering-leak check reuses the boundary_test.go approach (adapter/boundary_test.go)
// as a RUNTIME check: boundary_test guards the compiled schema TYPES; here we guard the
// runtime DATA — the raw JSON a descriptor arrives as — because json.Unmarshal into the
// typed struct would silently DROP an injected `cost`/`tenant` key, hiding the leak. The
// gate must reject it, so we scan the raw bytes before trusting the typed value.
package onboarding

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/adapter/generic"
)

// forbiddenTokens mark the meter's domain (metering/ledger/tenancy/wallet). A descriptor JSON
// key that tokenizes to any of these crosses the meter boundary and is rejected. This is
// the same forbidden set boundary_test.go asserts on the schema types, applied to runtime
// JSON keys. Matched per-TOKEN (not substring) so legitimate keys like credential_source
// (token "credential" is NOT in this set) / supported_parameters are not false-positives.
var forbiddenTokens = map[string]struct{}{
	"cost": {}, "byok": {}, "balance": {}, "wallet": {}, "ledger": {},
	"tenant": {}, "account": {}, "credit": {}, "billed": {}, "billing": {},
	"spend": {}, "reserve": {}, "settle": {}, "meter": {}, "metered": {},
	"metering": {}, "debit": {},
}

// allowedKeys are the OpenAI usage ENVELOPE keys (relayed token counts, never priced) that
// are legitimate even though a naive scan might flag them.
var allowedKeys = map[string]struct{}{
	"prompt_tokens": {}, "completion_tokens": {}, "total_tokens": {},
}

// envVarName is the shape KeyEnv (a REFERENCE to where the operator key is read) must take.
// A real secret ("sk-abc-123", "gsk_…") contains characters this rejects, so an inline
// secret masquerading as a key_env reference is caught — the secret must never be in the
// descriptor; it rides the seam (credential.go).
var envVarName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ValidateRaw is the runtime entry point for a descriptor that arrives as JSON (the Claude
// service D emits structured-output JSON). It FIRST scans the raw bytes for any injected
// metering/tenant key — because unmarshalling into the typed struct would silently drop it —
// then unmarshals and runs the full structural validation. Returns the parsed bundle only
// when it is safe to go live.
func ValidateRaw(raw []byte) (adapter.Onboarding, error) {
	if err := scanNoMeteringKeys(json.RawMessage(raw), "$"); err != nil {
		return adapter.Onboarding{}, err
	}
	var o adapter.Onboarding
	if err := json.Unmarshal(raw, &o); err != nil {
		return adapter.Onboarding{}, fmt.Errorf("onboarding: descriptor is not valid JSON: %w", err)
	}
	// adapter.Model.Egress is `json:"-"` (it must never reach GET /models) so it never
	// survived the unmarshal above — a submission that needs a wire id distinct from its
	// catalog id (a federated peer, internal/peer/ad.go) carries it on the JSON-visible
	// EgressWire field instead. Lift it onto Egress now, the one choke point every
	// descriptor submission passes through, so every downstream consumer (the gate, the
	// live catalog register) sees it exactly as a directly-constructed adapter.Model would.
	for i := range o.Models {
		if o.Models[i].Egress == "" && o.Models[i].EgressWire != "" {
			o.Models[i].Egress = o.Models[i].EgressWire
		}
	}
	if err := Validate(o); err != nil {
		return adapter.Onboarding{}, err
	}
	return o, nil
}

// Validate structurally rejects a bad/leaky descriptor bundle. It returns a non-nil error
// naming the FIRST violation (a clear reason the onboarding service relays to the provider):
//
//   - a metering/tenant field present (re-marshalled key scan + typed guard);
//   - a missing/invalid auth scheme, or a missing header/query param, or a KeyEnv that looks
//     like an embedded secret rather than an env-var reference;
//   - a missing/invalid base_url (must be an absolute http(s) URL with a host and no inline
//     userinfo credential);
//   - an egress path that would SKIP THE SEAM: a chat/models path that is an absolute URL
//     (egress to an arbitrary host the seam credential was not scoped for) rather than a
//     rooted path on base_url;
//   - an unsupported discovery mode (the parked non-OpenAI shim is out of scope), or a
//     discovery mode whose required inputs (models_path / an inline model list) are absent.
func Validate(o adapter.Onboarding) error {
	d := o.Provider

	// Defense-in-depth: re-marshal the TYPED bundle and scan its keys too. (The typed struct
	// cannot carry a metering field, so this always passes for a well-formed value — it exists
	// so a future struct edit that added one is caught at the gate, mirroring boundary_test.)
	if raw, err := json.Marshal(o); err == nil {
		if err := scanNoMeteringKeys(raw, "$"); err != nil {
			return err
		}
	}

	if strings.TrimSpace(d.Slug) == "" {
		return fmt.Errorf("onboarding: descriptor.slug is required (routing id)")
	}
	if strings.TrimSpace(d.DisplayName) == "" {
		return fmt.Errorf("onboarding: descriptor.display_name is required (catalog label)")
	}

	if err := validateBaseURL(d.BaseURL); err != nil {
		return err
	}
	if err := validateAuth(d.Auth); err != nil {
		return err
	}
	if err := validateEgressPaths(d.OpenAICompat); err != nil {
		return err
	}
	if err := validateDiscovery(d, o.Models); err != nil {
		return err
	}
	if err := validateStreaming(d.OpenAICompat.Streaming); err != nil {
		return err
	}
	return nil
}

func validateBaseURL(base string) error {
	if strings.TrimSpace(base) == "" {
		return fmt.Errorf("onboarding: descriptor.base_url is required")
	}
	u, err := url.Parse(base)
	if err != nil {
		return fmt.Errorf("onboarding: descriptor.base_url %q is not a valid URL: %w", base, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("onboarding: descriptor.base_url %q must be http(s), got scheme %q", base, u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("onboarding: descriptor.base_url %q has no host", base)
	}
	// An inline userinfo credential (user:pass@host) would carry a secret OUTSIDE the seam.
	if u.User != nil {
		return fmt.Errorf("onboarding: descriptor.base_url embeds an inline credential — the secret must ride the seam, not the URL")
	}
	return nil
}

func validateAuth(a adapter.Auth) error {
	switch a.Scheme {
	case "bearer", "none":
	case "header":
		if strings.TrimSpace(a.HeaderName) == "" {
			return fmt.Errorf("onboarding: auth.scheme=header requires auth.header_name")
		}
	case "query":
		if strings.TrimSpace(a.QueryParam) == "" {
			return fmt.Errorf("onboarding: auth.scheme=query requires auth.query_param")
		}
	case "":
		return fmt.Errorf("onboarding: auth.scheme is required (bearer|header|query|none)")
	default:
		return fmt.Errorf("onboarding: auth.scheme %q is unsupported (want bearer|header|query|none)", a.Scheme)
	}
	switch a.CredentialSource {
	case "", "operator", "byok":
	default:
		return fmt.Errorf("onboarding: auth.credential_source %q is unsupported (want operator|byok)", a.CredentialSource)
	}
	// KeyEnv must be a REFERENCE (env-var name), never an embedded secret.
	if a.KeyEnv != "" && !envVarName.MatchString(a.KeyEnv) {
		return fmt.Errorf("onboarding: auth.key_env %q is not an env-var reference — the secret must not be embedded in the descriptor", a.KeyEnv)
	}
	return nil
}

// validateEgressPaths enforces that egress stays ON base_url and rides the seam: the chat
// (and models, if used) path must be a ROOTED relative path, never an absolute URL that
// would send tokens — and the seam-injected credential — to a host the gate never probed.
func validateEgressPaths(oc adapter.OpenAICompat) error {
	if err := validateRootedPath("openai_compat.chat_completions_path", oc.ChatCompletionsPath, true); err != nil {
		return err
	}
	// models_path is only an egress path when discovery actually GETs it.
	if oc.Discovery == generic.DiscoveryOpenAIList {
		if err := validateRootedPath("openai_compat.models_path", oc.ModelsPath, true); err != nil {
			return err
		}
	} else if oc.ModelsPath != "" {
		if err := validateRootedPath("openai_compat.models_path", oc.ModelsPath, false); err != nil {
			return err
		}
	}
	return nil
}

func validateRootedPath(field, p string, required bool) error {
	if p == "" {
		if required {
			return fmt.Errorf("onboarding: %s is required", field)
		}
		return nil
	}
	// An absolute URL (or scheme-relative //host) escapes base_url — egress could skip the
	// seam-scoped host entirely.
	if strings.Contains(p, "://") || strings.HasPrefix(p, "//") {
		return fmt.Errorf("onboarding: %s %q must be a rooted path on base_url, not an absolute URL (egress would skip the seam-scoped host)", field, p)
	}
	if !strings.HasPrefix(p, "/") {
		return fmt.Errorf("onboarding: %s %q must start with '/'", field, p)
	}
	return nil
}

// peerVendorPrefix is the federated-peer catalog-entry vendor convention (internal/peer.
// VendorSlug: "peer:<pubkey>"). onboarding cannot import internal/peer (internal/peer's
// worker.go already imports onboardsvc, which imports this package — the reverse would
// cycle), so the prefix is duplicated here as a literal, mirroring the same deliberate
// duplication in internal/catalog/resolve.go and internal/onboardsvc/service.go. Keep in
// lockstep with internal/peer.VendorSlug if that convention changes.
const peerVendorPrefix = "peer:"

func validateDiscovery(d adapter.ProviderDescriptor, models []adapter.Model) error {
	switch d.OpenAICompat.Discovery {
	case generic.DiscoveryOpenAIList:
		// models_path is validated as an egress path above; live discovery fills the list.
		return nil
	case generic.DiscoveryStatic, generic.DiscoveryNone, "":
		if len(models) == 0 {
			return fmt.Errorf("onboarding: discovery=%q requires a non-empty inline model list (else the catalog is empty)", d.OpenAICompat.Discovery)
		}
		// A federated peer's inline model id is the SHARED CANONICAL author/slug
		// (internal/canonical.Resolve, internal/peer/ad.go), deliberately NOT prefixed with
		// the peer's own vendor slug — that is what lets a peer's model coalesce into the
		// same catalog record as a local vendor serving the same canonical model
		// (freerouter-canonical-wire). The author/slug-prefix requirement below exists to
		// stop an ordinary operator-submitted static vendor from claiming an id under a
		// namespace it does not own; it does not apply to the peer-discovery vendor
		// convention, which is a distinct, already-carved-out onboarding path (see
		// onboardsvc.Service.buildProvider's identical peerVendorPrefix special-case).
		isPeer := strings.HasPrefix(d.Slug, peerVendorPrefix)
		for i, m := range models {
			if strings.TrimSpace(m.ID) == "" {
				return fmt.Errorf("onboarding: models[%d].id is required", i)
			}
			if !isPeer && !strings.HasPrefix(m.ID, d.Slug+"/") {
				return fmt.Errorf("onboarding: models[%d].id %q must be author/slug-prefixed %q/… (oracle §1.3)", i, m.ID, d.Slug)
			}
		}
		return nil
	default:
		return fmt.Errorf("onboarding: unsupported discovery mode %q (want openai_list|static|none) — a bespoke discovery body is out of scope", d.OpenAICompat.Discovery)
	}
}

func validateStreaming(s string) error {
	switch s {
	case "sse", "none":
		return nil
	case "":
		return fmt.Errorf("onboarding: openai_compat.streaming is required (sse|none)")
	default:
		return fmt.Errorf("onboarding: openai_compat.streaming %q is unsupported (want sse|none)", s)
	}
}

// scanNoMeteringKeys recursively walks a JSON value and rejects the FIRST object key whose
// tokens intersect the forbidden metering/tenant set — the runtime analogue of
// boundary_test's struct-field walk, catching a metering field injected into the raw
// descriptor JSON (which unmarshalling would otherwise silently drop).
func scanNoMeteringKeys(raw json.RawMessage, path string) error {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	switch trimmed[0] {
	case '{':
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err != nil {
			return nil // not an object after all; nothing to scan
		}
		for k, v := range obj {
			if _, ok := allowedKeys[k]; !ok {
				for _, tok := range tokenize(k) {
					if _, bad := forbiddenTokens[tok]; bad {
						return fmt.Errorf("onboarding: descriptor field %s.%s crosses the meter boundary (token %q) — metering/tenancy is forge's, never the descriptor's", path, k, tok)
					}
				}
			}
			if err := scanNoMeteringKeys(v, path+"."+k); err != nil {
				return err
			}
		}
	case '[':
		var arr []json.RawMessage
		if err := json.Unmarshal(raw, &arr); err != nil {
			return nil
		}
		for i, v := range arr {
			if err := scanNoMeteringKeys(v, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	}
	return nil
}

// tokenize splits a JSON key into lowercase word tokens on snake_case and camelCase
// boundaries — identical semantics to boundary_test.go's tokenizer so the runtime check
// matches the compile-time one.
func tokenize(s string) []string {
	var tokens []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, strings.ToLower(cur.String()))
			cur.Reset()
		}
	}
	runes := []rune(s)
	for i, r := range runes {
		switch {
		case !unicode.IsLetter(r) && !unicode.IsDigit(r):
			flush()
		case unicode.IsUpper(r) && i > 0 && (unicode.IsLower(runes[i-1]) || unicode.IsDigit(runes[i-1])):
			flush()
			cur.WriteRune(r)
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return tokens
}
