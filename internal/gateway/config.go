package gateway

// config.go loads a gateway.Config from the environment + a read-only catalog directory —
// the whole self-hoster surface. The defaults pick a DURABLE local backend (SQLite) with
// no external service, so `freerouter` with no configuration comes up as a real, durable
// gateway; the SAME binary takes Postgres / Table Storage by setting the backend + DSN.
//
// The catalog is loaded read-only at cold start (serverless-hosting.md §4): a directory of
// onboarding bundles (exactly what the onboard-vendor skill emits), each vendor's operator
// key read from the env var its descriptor references (Auth.KeyEnv) — the secret lives in
// the environment, never in a committed file and never in the metering-library store.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/core"
)

// Environment variables the loader reads. All have durable, service-free defaults.
const (
	// EnvBackend selects the durable metering-library backend: "sqlite" (default, local file),
	// "postgres" (networked), or "tablestorage" (Azure Table Storage / Azurite — the
	// scale-to-zero backend). Choosing among them is a config change only; the gateway
	// names the backend and the in-repo metering/ library owns every store. "memory" is a fixture.
	EnvBackend = "FREEROUTER_METER_BACKEND"
	// EnvDSN is the backend connection string (SQLite file path by default).
	EnvDSN = "FREEROUTER_METER_DSN"
	// EnvListenAddr is the TCP listen address; falls back to PORT_ADDR (the existing
	// convention) then ":8080".
	EnvListenAddr = "FREEROUTER_LISTEN_ADDR"
	// EnvCatalogDir is a directory of *.json onboarding bundles loaded read-only at cold
	// start. Unset → an empty catalog (health + signup + usage still serve).
	EnvCatalogDir = "FREEROUTER_CATALOG_DIR"
	// EnvOperatorRoot overrides the operator root account id (default DefaultOperatorRootID).
	EnvOperatorRoot = "FREEROUTER_OPERATOR_ROOT"
	// EnvProviderAccrual gates the SUPPLY-SIDE earning leg (two-sided-supply §3.2): on each
	// settled consumer chat through a PROVIDER-OWNED vendor, the owning provider tenant is
	// credited its share of the settled cost. DEFAULT ON. Set to "off"/"false"/"0"/"no" to
	// disable (no provider is credited; the operator keeps the full cost). Inert on a backend
	// without a durable descriptor store (no vendor→owner lookup) regardless of this flag.
	EnvProviderAccrual = "FREEROUTER_PROVIDER_ACCRUAL"
	// EnvOperatorSpread is the operator's cut of a settled chat, a fraction in (0,1): the
	// provider earns settled_cost × (1 − spread). Unset / zero / out-of-range → the core
	// default (0.20). freerouter computes no price; this only splits the meter's settled cost.
	EnvOperatorSpread = "FREEROUTER_OPERATOR_SPREAD"

	// EnvPaymentProcessor selects the payment processor (the seam factory maps the name to an
	// impl). Unset defaults to "polar" — the single shipped processor. A self-hoster who adds a
	// processor selects it here; an unknown name is a clean boot error.
	EnvPaymentProcessor = "PAYMENT_PROCESSOR"
	// EnvPaymentWebhookSecret is the PROCESSOR-NEUTRAL webhook signing secret (for Polar, the
	// base64 secret). Set → the UNAUTHENTICATED webhook receiver is mounted; unset → the route is
	// absent (logged at boot). EnvPolarWebhookSecret is accepted as a back-compat alias.
	EnvPaymentWebhookSecret = "PAYMENT_WEBHOOK_SECRET"
	// EnvPaymentAccessToken is the PROCESSOR-NEUTRAL API token for opening hosted checkouts AND
	// for REAL provider payouts (shared). Set → the checkout + payout clients are live; unset →
	// both POST /api/v1/credits/checkout and POST /api/v1/payouts return a clean 503.
	// EnvPolarAccessToken is accepted as a back-compat alias.
	EnvPaymentAccessToken = "PAYMENT_ACCESS_TOKEN"
	// EnvPaymentAPIBase overrides the processor's API base (a proxy, the sandbox host, or a mock
	// in tests). Unset → the impl's default host. EnvPolarAPIBase is accepted as a back-compat alias.
	EnvPaymentAPIBase = "PAYMENT_API_BASE"

	// EnvPolarWebhookSecret is the back-compat alias for EnvPaymentWebhookSecret.
	EnvPolarWebhookSecret = "POLAR_WEBHOOK_SECRET"
	// EnvPolarAccessToken is the back-compat alias for EnvPaymentAccessToken.
	EnvPolarAccessToken = "POLAR_ACCESS_TOKEN"
	// EnvPolarAPIBase is the back-compat alias for EnvPaymentAPIBase.
	EnvPolarAPIBase = "POLAR_API_BASE"
	// EnvCheckoutSuccessURL is the post-payment redirect URL passed onto the checkout.
	EnvCheckoutSuccessURL = "CHECKOUT_SUCCESS_URL"

	// DefaultDSN is the local durable SQLite file used when EnvDSN is unset.
	DefaultDSN = "freerouter-meter.db"
	// DefaultListenAddr is the fallback bind address.
	DefaultListenAddr = ":8080"
)

// --- DEPLOYMENT PROFILE (freerouter-a28) — SEPARABLE BLOCK ------------------------------
// This block is self-contained on purpose (a sibling lane owns the payment env above); it
// touches NO payment code. A single FREEROUTER_PROFILE names the intended deployment and
// SEEDS defaults for the bundle of coherence knobs (today: signup open/closed). Precedence
// is strict: an explicit individual env var (FREEROUTER_SIGNUP, FREEROUTER_METER_BACKEND, …)
// ALWAYS overrides the profile default, which in turn overrides the hardcoded default. The
// profile is a small preset, never a new config path.
const (
	// EnvProfile names the deployment profile. Unset → DefaultProfile (personal-gateway),
	// which reproduces the pre-profile defaults exactly except that it documents signup as
	// closed. An unknown value is a clean boot error (never silently ignored).
	EnvProfile = "FREEROUTER_PROFILE"
	// EnvSignup is the self-serve signup knob: "open" (self-serve signup routes mounted) or
	// "closed" (absent). Unset → the profile default. It OVERRIDES the profile when set.
	EnvSignup = "FREEROUTER_SIGNUP"

	// ProfilePersonalGateway is the DEFAULT: a private metered gateway for one operator's own
	// use — SQLite, signup CLOSED, payment off (degrade-clean), BYO/operator keys.
	ProfilePersonalGateway = "personal-gateway"
	// ProfileOperatedMarketplace is a public marketplace — durable backend expected, signup
	// OPEN, payment expected (degrades to 503 until creds set), operator spread on.
	ProfileOperatedMarketplace = "operated-marketplace"
	// ProfileResellerRoot is a third party standing up their OWN operated root. It is a
	// SYNONYM of operated-marketplace: the config surface is identical (same signup/backend
	// defaults); only the operator's own creds/branding differ, which are already separate
	// env. Kept as a named profile so the intent is selectable and documented.
	ProfileResellerRoot = "reseller-root"
	// DefaultProfile is used when FREEROUTER_PROFILE is unset.
	DefaultProfile = ProfilePersonalGateway
)

// profileDefaults are the seeded defaults a profile contributes. Today the only coherence
// knob a profile actually moves is signup (backend defaults to SQLite for every profile;
// operated deployments are DOCUMENTED to select a durable networked backend explicitly, which
// is a plain FREEROUTER_METER_BACKEND override, not a profile-specific default). The struct is
// the seam to add more seeded defaults later without touching the precedence wiring.
type profileDefaults struct {
	// signupClosed is the default for FREEROUTER_SIGNUP when it is unset.
	signupClosed bool
}

// profileDefaultsFor returns the seeded defaults for a named profile, or a clean boot error
// for an unknown name (so a typo fails loudly at start-up rather than silently degrading).
func profileDefaultsFor(name string) (profileDefaults, error) {
	switch name {
	case ProfilePersonalGateway:
		return profileDefaults{signupClosed: true}, nil
	case ProfileOperatedMarketplace, ProfileResellerRoot:
		return profileDefaults{signupClosed: false}, nil
	default:
		return profileDefaults{}, fmt.Errorf(
			"gateway: unknown %s %q (want one of %q, %q, %q)",
			EnvProfile, name, ProfilePersonalGateway, ProfileOperatedMarketplace, ProfileResellerRoot)
	}
}

// signupClosedEnv resolves FREEROUTER_SIGNUP (open|closed) to whether self-serve signup is
// CLOSED, falling back to the profile default when unset or unrecognized. It is expressed as
// "closed" (not "open") so the zero value of the Config field means OPEN — the pre-profile
// behavior — and a struct-literal Config{} (used throughout the tests) keeps signup mounted.
func signupClosedEnv(v string, defClosed bool) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "open":
		return false
	case "closed":
		return true
	default:
		return defClosed
	}
}

// --- end DEPLOYMENT PROFILE block -------------------------------------------------------

// --- BRANDING (freerouter-ad9) — SEPARABLE BLOCK ----------------------------------------
// This block is self-contained on purpose (no payment code, no metering). It reads the
// OPTIONAL, config-driven branding surface from FREEROUTER_BRAND_* env into a core.Branding.
// Everything degrades clean: unset → the zero-value Branding, which the core serves as the
// GENERIC default (name "freerouter", no logo, neutral theme). NOTHING here bakes an operator
// brand — real brand values are a PRIVATE overlay supplied at deploy, never committed to the
// core (docs/design/hoistable-and-operated.md).
const (
	// EnvBrandName overrides the product display name (document title + header). Unset → the
	// generic default ("freerouter").
	EnvBrandName = "FREEROUTER_BRAND_NAME"
	// EnvBrandLogoURL is an optional header logo (an image URL or a data: URI). Unset → no logo.
	EnvBrandLogoURL = "FREEROUTER_BRAND_LOGO_URL"
	// EnvBrandAccent is an optional CSS accent color the SPA applies (the --fr-accent variable).
	// Unset → the stylesheet's built-in neutral accent.
	EnvBrandAccent = "FREEROUTER_BRAND_ACCENT"
	// EnvBrandSupportURL is an optional support/contact link surfaced in the header.
	EnvBrandSupportURL = "FREEROUTER_BRAND_SUPPORT_URL"
	// EnvBrandDocsURL is an optional documentation link surfaced in the header.
	EnvBrandDocsURL = "FREEROUTER_BRAND_DOCS_URL"
)

// brandingFrom reads the FREEROUTER_BRAND_* env into a core.Branding. All fields are optional;
// an all-unset environment yields the zero value, which the core serves as the generic default.
func brandingFrom(getenv func(string) string) core.Branding {
	return core.Branding{
		Name:       strings.TrimSpace(getenv(EnvBrandName)),
		LogoURL:    strings.TrimSpace(getenv(EnvBrandLogoURL)),
		Accent:     strings.TrimSpace(getenv(EnvBrandAccent)),
		SupportURL: strings.TrimSpace(getenv(EnvBrandSupportURL)),
		DocsURL:    strings.TrimSpace(getenv(EnvBrandDocsURL)),
	}
}

// --- end BRANDING block -----------------------------------------------------------------

// LoadConfig builds a Config from the process environment and the (optional) catalog
// directory. It is a thin wrapper over LoadConfigFrom(os.Getenv).
func LoadConfig() (Config, error) { return LoadConfigFrom(os.Getenv) }

// LoadConfigFrom builds a Config using getenv as the environment source (injected so tests
// need not mutate the process environment). It fails only on a malformed catalog directory
// or bundle — a bad vendor descriptor is a hard boot error, not a silently-dropped model,
// so a self-hoster learns at start-up.
func LoadConfigFrom(getenv func(string) string) (Config, error) {
	cfg := Config{
		Backend:         metering.Backend(strings.TrimSpace(getenv(EnvBackend))),
		DSN:             strings.TrimSpace(getenv(EnvDSN)),
		ListenAddr:      listenAddr(getenv),
		OperatorRootID:  strings.TrimSpace(getenv(EnvOperatorRoot)),
		ProviderAccrual: boolEnvDefault(getenv(EnvProviderAccrual), true),
		OperatorSpread:  floatEnv(getenv(EnvOperatorSpread)),

		PaymentProcessor:     strings.TrimSpace(getenv(EnvPaymentProcessor)),
		PaymentWebhookSecret: firstNonEmpty(getenv(EnvPaymentWebhookSecret), getenv(EnvPolarWebhookSecret)),
		PaymentAccessToken:   firstNonEmpty(getenv(EnvPaymentAccessToken), getenv(EnvPolarAccessToken)),
		PaymentAPIBase:       firstNonEmpty(getenv(EnvPaymentAPIBase), getenv(EnvPolarAPIBase)),
		CheckoutSuccessURL:   strings.TrimSpace(getenv(EnvCheckoutSuccessURL)),
	}
	if cfg.Backend == "" {
		cfg.Backend = metering.BackendSQLite
	}
	if cfg.Backend == metering.BackendSQLite && cfg.DSN == "" {
		cfg.DSN = DefaultDSN
	}

	// --- DEPLOYMENT PROFILE (freerouter-a28) — SEPARABLE BLOCK: read the profile, seed its
	// defaults, then let explicit individual envs override. NO payment code here. ------------
	profile := strings.TrimSpace(getenv(EnvProfile))
	if profile == "" {
		profile = DefaultProfile
	}
	pd, err := profileDefaultsFor(profile)
	if err != nil {
		return Config{}, err
	}
	cfg.Profile = profile
	// Precedence: explicit FREEROUTER_SIGNUP > profile default > (zero value = open).
	cfg.SignupClosed = signupClosedEnv(getenv(EnvSignup), pd.signupClosed)
	// --- end DEPLOYMENT PROFILE block -------------------------------------------------------

	// --- BRANDING (freerouter-ad9) — SEPARABLE BLOCK: read optional display metadata from the
	// FREEROUTER_BRAND_* env. Unset → zero value → the core serves the generic default. --------
	cfg.Branding = brandingFrom(getenv)
	// --- end BRANDING block -----------------------------------------------------------------

	if dir := strings.TrimSpace(getenv(EnvCatalogDir)); dir != "" {
		providers, err := LoadCatalogDir(dir, getenv)
		if err != nil {
			return Config{}, err
		}
		cfg.Providers = providers
	}
	return cfg, nil
}

// firstNonEmpty returns the first trimmed non-empty value, used to read a neutral PAYMENT_* env
// var and fall back to its POLAR_* back-compat alias.
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

// boolEnvDefault parses a boolean-ish env value, returning def when unset. It accepts the
// common on/off spellings so an operator can disable accrual with any of off/false/0/no.
func boolEnvDefault(v string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "":
		return def
	case "1", "true", "on", "yes", "y":
		return true
	case "0", "false", "off", "no", "n":
		return false
	default:
		return def
	}
}

// floatEnv parses a float env value, returning 0 when unset or malformed (the core then
// applies its DefaultOperatorSpread) — a bad value never silently becomes a real spread.
func floatEnv(v string) float64 {
	s := strings.TrimSpace(v)
	if s == "" {
		return 0
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return f
}

// listenAddr resolves the bind address: FREEROUTER_LISTEN_ADDR, then PORT_ADDR (the
// convention cmd/freerouter already used), then the default.
func listenAddr(getenv func(string) string) string {
	if v := strings.TrimSpace(getenv(EnvListenAddr)); v != "" {
		return v
	}
	if v := strings.TrimSpace(getenv("PORT_ADDR")); v != "" {
		return v
	}
	return DefaultListenAddr
}

// LoadCatalogDir reads every *.json onboarding bundle in dir (sorted for a deterministic
// registration order) and resolves each vendor's operator credential from the env var its
// descriptor references (Auth.KeyEnv), via getenv. getenv is injected so tests need not
// mutate the process environment.
func LoadCatalogDir(dir string, getenv func(string) string) ([]ProviderConfig, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("gateway: read catalog dir %q: %w", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".json") {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)

	providers := make([]ProviderConfig, 0, len(names))
	for _, name := range names {
		path := filepath.Join(dir, name)
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("gateway: read bundle %q: %w", path, err)
		}
		var onb adapter.Onboarding
		if err := json.Unmarshal(raw, &onb); err != nil {
			return nil, fmt.Errorf("gateway: parse bundle %q: %w", path, err)
		}
		if onb.Provider.Slug == "" {
			return nil, fmt.Errorf("gateway: bundle %q has no provider slug", path)
		}
		secret := ""
		if keyEnv := onb.Provider.Auth.KeyEnv; keyEnv != "" {
			secret = strings.TrimSpace(getenv(keyEnv))
		}
		providers = append(providers, ProviderConfig{Onboarding: onb, OperatorSecret: secret})
	}
	return providers, nil
}
