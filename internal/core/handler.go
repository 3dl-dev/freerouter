// Package core is freerouter's PORTABLE, HOST-AGNOSTIC gateway. It is a plain
// net/http handler and nothing more: it imports no Azure/Lambda/host SDK and holds
// NO in-process state (no sessions, no caches that outlive a request). Every host
// — local, container, k8s, VM, Azure Functions FC1, future AWS Lambda — attaches
// to this same handler through the thin seam in package host. Keeping this package
// host-agnostic is an invariant: if a host detail ever needs to leak in here, it
// belongs in an adapter instead (see docs/dev/layout.md).
//
// BOUNDARY (product code never reimplements the meter): this package contains NO
// metering, NO ledger, NO tenant model, NO usage/balance tables. It is the
// inference/UX surface; tenancy + metering live in the in-repo metering/ library,
// reached only through the internal frmeter seam. The boundary is now INTERNAL —
// between product code and the isolated metering library — not a network call to an
// external forge. The skeleton here is wire-shape only.
package core

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/3dl-dev/freerouter/internal/authcode"
	"github.com/3dl-dev/freerouter/internal/catalog"
	"github.com/3dl-dev/freerouter/internal/catalog/health"
	frmeter "github.com/3dl-dev/freerouter/internal/meter"
	"github.com/3dl-dev/freerouter/internal/pay"
	"github.com/3dl-dev/freerouter/internal/version"
)

// Config configures the core handler. All fields are optional; zero values get
// sane, host-agnostic defaults. Injectable Now/NewID keep the handler
// deterministically testable without reaching for globals.
//
// The handler runs in one of two modes. With Meter AND Catalog set it is the REAL metered
// gateway: it routes to a provider and drives the un-bypassable Reserve→Credential→egress→
// Settle lifecycle through the in-repo metering seam (routing.go). With either unset it is the
// wire-shape STUB (completions.go) used to prove the portable-core/host seam. Product code
// holds only the Meter INTERFACE — it implements no metering, ledger, or tenant model itself.
type Config struct {
	// Now returns the current time; defaults to time.Now. Injected for tests.
	Now func() time.Time
	// NewID returns a unique completion id; defaults to a time-based generator.
	NewID func() string
	// Meter is the in-process metering seam over the in-repo metering/ library.
	//   - With Meter set, the gateway exposes the tenant-authenticated web-app foundation
	//     routes (identity + tenant-context SSE), each STATELESS: every request re-resolves its
	//     Bearer key through the meter — freerouter keeps no server-side session
	//     (CONTRACT-AUTH-3).
	//   - With Meter AND Catalog set, the gateway also routes real, metered egress; every
	//     token passes Reserve→Settle through the seam.
	// When nil, only the public wire-shape skeleton (health + stub completions) is served, so
	// existing host/core tests build a handler without wiring a meter.
	Meter frmeter.Meter
	// Catalog is the read-only provider routing + list-price index. When set (with Meter)
	// it selects the provider for a model id and feeds the model's price to the meter.
	Catalog *catalog.Catalog
	// Provisioner is the self-serve tenancy WRITE seam (signup + TEST-funds top-up). It
	// delegates to the in-repo metering library; freerouter provisions no tenant of its own.
	// When set (with Meter), the gateway exposes POST /api/v1/signup (unauthenticated
	// self-provision) and POST /api/v1/credits/topup (tenant-authenticated test-funds
	// credit) — the marketplace onboarding surface (freerouter-ecb). When nil, those
	// routes are absent (a read-only gateway does not self-serve accounts).
	Provisioner frmeter.Provisioner
	// SignupClosed gates the UNAUTHENTICATED self-serve signup routes (POST /api/v1/signup and
	// POST /api/v1/providers/signup). Expressed as "closed" so the ZERO VALUE means OPEN — the
	// pre-profile default — leaving those routes mounted for every existing caller. When true
	// (a personal-gateway / FREEROUTER_SIGNUP=closed deployment) the two self-serve signup
	// routes are NOT mounted (a request to them 404s); every other route — top-up, checkout,
	// webhook, payout, the metered path — is unaffected. Set by the gateway from the deployment
	// profile (freerouter-a28); a self-hoster never touches this Go field, only FREEROUTER_SIGNUP.
	SignupClosed bool
	// Owners resolves the PROVIDER tenant that owns a routed vendor's descriptor
	// (descstore.OwnerOf), for supply-side earning accrual. When set together with
	// Provisioner and ProviderAccrual, each settled consumer chat through a
	// provider-owned vendor credits that provider its share (routing.go / accrual.go).
	// Nil (or a vendor with no stored owner) → no provider is credited and the operator
	// keeps the full spread. freerouter holds no provider table; this is a read of
	// freerouter's own product-catalog ownership metadata, never a metering-library tenancy write.
	Owners OwnerLookup
	// ProviderAccrual is the FLAG gating supply-side earning accrual. When false, no
	// provider is ever credited on settle (the consumer is still debited the full cost;
	// the operator keeps everything). Default-off at the zero value; the gateway defaults
	// it ON for provider-owned vendors. Accrual also requires Owners and Provisioner set.
	ProviderAccrual bool
	// OperatorSpread is the operator's cut of a settled chat, as a fraction in (0,1): the
	// provider earns settled_cost × (1 − OperatorSpread), the operator keeps the rest. A
	// zero or out-of-range value falls back to DefaultOperatorSpread. freerouter computes
	// no price here — the settled cost is the meter's; this only splits it.
	OperatorSpread float64
	// Verifier verifies + parses an inbound money-in webhook into a NEUTRAL pay.CreditIntent.
	// It is the PROCESSOR-NEUTRAL seam (a Polar verifier is one impl; a self-hoster can supply
	// their own). When set (with Provisioner) the gateway mounts the UNAUTHENTICATED webhook
	// receiver at POST /api/v1/credits/webhook/<ProcessorName>: a crediting event credits the
	// stamped billing account through CreditWallet, once-only via the seam's reference
	// idempotency. Nil (no webhook secret configured) → the webhook route is absent; the rest of
	// the gateway is unaffected.
	Verifier pay.WebhookVerifier
	// ProcessorName is the payment-processor's route segment for the webhook receiver
	// (POST /api/v1/credits/webhook/<ProcessorName>). Empty defaults to "polar" — the single
	// shipped processor. It is a NEUTRAL, config-driven segment, never a hardcoded literal, so a
	// self-hoster's processor mounts at its own path.
	ProcessorName string
	// Checkout opens a hosted checkout for a tenant top-up. It is the PROCESSOR-NEUTRAL
	// pay.Checkout seam (a Polar client is one impl). The tenant-authenticated
	// POST /api/v1/credits/checkout route is mounted alongside top-up (needs Meter +
	// Provisioner); when Checkout is nil (no access token configured) that route returns a
	// clean 503. freerouter stamps metadata.account_id with the caller's billing terminus.
	Checkout pay.Checkout
	// CheckoutSuccessURL is the URL the processor redirects the buyer to after payment. Passed
	// through to the checkout client; empty is legal (the processor shows its default page).
	CheckoutSuccessURL string
	// StreamMaxDuration caps a single streaming completion. It MUST stay strictly below the
	// linked library's ReservationTTL or the in-process reconciler refunds an in-flight
	// stream and it bills $0 (contract CONTRACT-EGRESS-4 / C-18). Zero uses the seam's
	// StreamMaxDuration default, which is validated against the TTL.
	StreamMaxDuration time.Duration

	// --- payout (freerouter-4ba) ---
	// Branding is the optional, config-driven DISPLAY metadata served at GET /api/v1/branding
	// (product name, logo, accent, support/docs links). The ZERO VALUE renders as the generic
	// default (name == the OSS product name, no logo, neutral theme), so the shipped UI is
	// unchanged when unset. An operator supplies real values via the private config overlay
	// (FREEROUTER_BRAND_*, wired in internal/gateway); the core bakes no operator brand. It is
	// pure product/UX display data — it touches no metering, ledger, or tenant model.
	Branding Branding

	// Health is the OPTIONAL per-endpoint metrics store (internal/catalog/health), epic #3
	// telemetry. When set, the metered path records each attempt's latency / throughput /
	// success outcome into it (routing.go), and the endpoints read surface emits real
	// latency/throughput/uptime from it (endpoints.go). It is pure NON-BILLING observability: a
	// nil store (or any store fault) is swallowed and NEVER fails a request or alters a
	// settle/release/fallback decision. In-memory + restart-resetting by design; a periodic
	// Catalog.RefreshHealth (wired by the gateway) folds it into the resolver's sort inputs.
	Health *health.Store
	// Products is freerouter's PRODUCT store seam (products.go): per-account settings (default
	// provider routing prefs + privacy/data-policy) and per-key display metadata (key names).
	// PRODUCT data — routing prefs + UX labels — NOT metering; it holds no balance/usage/tenant.
	// When set (with Meter + Provisioner) the gateway mounts the key-management surface
	// (GET/POST /api/v1/keys, PATCH/DELETE /api/v1/keys/{hash}) and the account settings surface
	// (GET/PUT /api/v1/settings), and threads saved account-default provider prefs into routing
	// when a chat omits its own (routing.go). Nil → those routes are absent and routing is
	// unchanged (no account defaults applied); the rest of the gateway is unaffected.
	Products ProductStore

	// WebSearch is the OPTIONAL pluggable web-search backend (websearch.go, epic #4). When a
	// request enables web search (the `:online` model variant or a plugins:[{id:"web"}] entry),
	// the metered request-prep path runs this seam and prepends its REAL results to the prompt as
	// grounding. Nil → the degrade-clean not-configured stub: an `:online`/web-plugin request does
	// NOT fail and NEVER fabricates results; it proceeds as an ordinary completion. The live
	// backend (Exa / native-provider / operator index) is a later/reserved integration that drops
	// in here without touching the un-bypassable metering lifecycle. Pure request prep — it meters
	// nothing and resolves no tenant.
	WebSearch WebSearchSeam

	// AuthCodes is the OPTIONAL PKCE pending-code store backing the OAuth key-authorization flow
	// (authkeys.go: POST /auth/keys/code + POST /auth/keys). When set (with Meter + Provisioner)
	// the gateway mounts the two-leg "connect app" flow: a tenant-authenticated authorize leg
	// issues a short-lived code bound to a PKCE code_challenge + the caller's account, and an
	// UNAUTHENTICATED exchange leg redeems {code, code_verifier} for a NEW API key minted through
	// the Provisioner (returned ONCE, C-19). In-memory + restart-resetting by design (a transient
	// auth code); nil → those two routes are absent and the rest of the gateway is unaffected.
	AuthCodes *authcode.Store

	// Payouts is the provider payout orchestration seam (POST /api/v1/payouts). When set
	// (with a Provisioner), a provider withdraws accrued earnings to an external Polar
	// connected account via the crash-safe Disburse→Transfer→(paid|refund) sequence. Nil →
	// the payouts route serves a clean 503 (real payout is operator-reserved go-live); the
	// rest of the gateway is unaffected. freerouter stands up no ledger here — the
	// orchestrator calls the meter seam's ledger legs.
	Payouts PayoutRunner
}

// metered reports whether the handler is wired for real metered routing (both the seam and
// the provider catalog are present). Otherwise it serves the wire-shape stub.
func (c *Config) metered() bool { return c.Meter != nil && c.Catalog != nil }

// streamMaxDuration is the effective per-stream deadline, and it ENFORCES C-18: the value
// is always strictly below the linked library's ReservationTTL. An unset OR misconfigured
// (>= TTL) value falls back to the seam's StreamMaxDuration default, which is asserted below
// the TTL — so the in-process reconciler can never refund an in-flight stream and bill $0
// (contract CONTRACT-EGRESS-4). freerouter honors the invariant; it does not own the TTL.
func (c *Config) streamMaxDuration() time.Duration {
	ttl := frmeter.ReservationTTL()
	d := c.StreamMaxDuration
	if d <= 0 || d >= ttl {
		d = frmeter.StreamMaxDuration
	}
	return d
}

// DefaultProcessorName is the webhook route segment used when ProcessorName is unset — the single
// shipped payment processor. Driving the segment from config (never a hardcoded "polar" literal at
// the mount site) is what keeps the webhook path processor-neutral.
const DefaultProcessorName = "polar"

// processorName is the effective webhook route segment, defaulting to DefaultProcessorName.
func (c *Config) processorName() string {
	if c.ProcessorName != "" {
		return c.ProcessorName
	}
	return DefaultProcessorName
}

func (c *Config) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Config) newID() string {
	if c.NewID != nil {
		return c.NewID()
	}
	// Skeleton id generator — mirrors the "chatcmpl-…" shape clients expect.
	return "chatcmpl-" + time.Now().UTC().Format("20060102150405.000000000")
}

// NewHandler builds the portable freerouter gateway handler. It uses the Go 1.22+
// method+pattern ServeMux so routing is explicit and dependency-free.
//
// Routes are registered under the OpenRouter-compatible base paths (oracle base is
// https://openrouter.ai/api/v1/) AND the bare OpenAI path, so an existing OpenAI or
// OpenRouter client points at freerouter unchanged.
func NewHandler(cfg Config) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /health", handleHealth)
	mux.HandleFunc("GET /healthz", handleHealth)

	// Config-driven BRANDING: public, unauthenticated DISPLAY metadata (name/logo/accent/links)
	// the SPA reads on load to skin the product. Always mounted (like /health and /models);
	// absent operator config it serves the generic default (name "freerouter", neutral theme).
	mux.HandleFunc("GET /api/v1/branding", handleBranding(&cfg))

	completions := func(w http.ResponseWriter, r *http.Request) {
		handleChatCompletions(w, r, &cfg)
	}
	mux.HandleFunc("POST /api/v1/chat/completions", completions)
	mux.HandleFunc("POST /v1/chat/completions", completions)
	mux.HandleFunc("POST /chat/completions", completions)

	// Legacy TEXT completions (OpenAI's pre-chat prompt endpoint; OpenRouter mirrors the OpenAI
	// shape). Translated into the chat metered path and reshaped to text_completion
	// (text_completions.go) — un-bypassably metered exactly like chat. Always mounted (like
	// /chat/completions); the unmetered stub serves a canned text_completion.
	textCompletions := func(w http.ResponseWriter, r *http.Request) {
		handleTextCompletions(w, r, &cfg)
	}
	mux.HandleFunc("POST /api/v1/completions", textCompletions)
	mux.HandleFunc("POST /v1/completions", textCompletions)
	mux.HandleFunc("POST /completions", textCompletions)

	// RESPONSES API (oracle POST /responses): OpenRouter's STATELESS Responses surface. Translated
	// into the chat metered path and reshaped to the `response` envelope (responses.go) — un-
	// bypassably metered exactly like chat, on the SAME routeMetered path via the encoder seam.
	// Always mounted (like /chat/completions); the unmetered stub serves a canned `response`.
	responses := func(w http.ResponseWriter, r *http.Request) {
		handleResponses(w, r, &cfg)
	}
	mux.HandleFunc("POST /api/v1/responses", responses)
	mux.HandleFunc("POST /v1/responses", responses)
	mux.HandleFunc("POST /responses", responses)

	// EMBEDDINGS (oracle POST /embeddings): routes to the model's embeddings-capable endpoint,
	// METERED by input tokens through the same reserve→settle seam as chat (embeddings.go). A
	// model whose vendor does not implement the optional embeddings capability is a clean 404;
	// an unmetered/stub gateway serves a 503 (no catalog to route to).
	embeddings := func(w http.ResponseWriter, r *http.Request) {
		handleEmbeddings(w, r, &cfg)
	}
	mux.HandleFunc("POST /api/v1/embeddings", embeddings)
	mux.HandleFunc("POST /v1/embeddings", embeddings)
	mux.HandleFunc("POST /embeddings", embeddings)

	// AUDIO (oracle-adjacent OpenAI surface): POST /audio/speech streams synthesized audio back,
	// billed per input CHARACTER; POST /audio/transcriptions takes multipart audio, billed per
	// SECOND (audio.go). Same reserve→settle seam as chat; a model without the audio capability
	// is a clean 404, an unmetered/stub gateway a 503.
	speech := func(w http.ResponseWriter, r *http.Request) { handleSpeech(w, r, &cfg) }
	transcriptions := func(w http.ResponseWriter, r *http.Request) { handleTranscriptions(w, r, &cfg) }
	for _, pre := range []string{"/api/v1", "/v1", ""} {
		mux.HandleFunc("POST "+pre+"/audio/speech", speech)
		mux.HandleFunc("POST "+pre+"/audio/transcriptions", transcriptions)
	}

	// Web-app foundation: tenant-authenticated routes. Registered only when a meter
	// seam is wired, so the portable skeleton (and its host/core tests) needs none.
	// Both routes are stateless — requireTenant re-resolves the Bearer key through
	// the linked meter on every request; freerouter holds no session (CONTRACT-AUTH-3).
	if cfg.Meter != nil {
		mux.HandleFunc("GET /api/v1/session", requireTenant(cfg.Meter, handleSession(cfg.Provisioner)))
		mux.HandleFunc("GET /api/v1/session/stream", requireTenant(cfg.Meter, handleTenantStream))

		// Live usage feed (freerouter-1e4): two tenant-authenticated SEAM READS mirroring
		// the oracle wallet + per-request usage lookups (§1.6/§1.7). Each reads the LINKED
		// meter's store — freerouter stands up no usage/balance table (CONTRACT-USAGE-1/2).
		credits := requireTenant(cfg.Meter, handleCredits(cfg.Meter))
		mux.HandleFunc("GET /api/v1/credits", credits)
		mux.HandleFunc("GET /credits", credits)
		generation := requireTenant(cfg.Meter, handleGeneration(cfg.Meter))
		mux.HandleFunc("GET /api/v1/generation", generation)
		mux.HandleFunc("GET /generation", generation)

		// Activity/history dashboard (freerouter-20b, oracle §2.4): a tenant-authenticated
		// SEAM LIST read of the linked meter's recent generations for the requesting node —
		// the LIST counterpart to GET /generation. freerouter stands up no activity table
		// (CONTRACT-USAGE-3); the seam relays the linked ledger's events.
		usage := requireTenant(cfg.Meter, handleUsage(cfg.Meter))
		mux.HandleFunc("GET /api/v1/usage", usage)
		mux.HandleFunc("GET /usage", usage)

		// Calling-key info (oracle GET /key, parity epic #5): the resolved tenant key's
		// spendable balance (as limit_remaining) + key posture, a SEAM READ of the linked
		// meter's balance. Tenant-authenticated; freerouter holds no key store of its own.
		key := requireTenant(cfg.Meter, handleKey(cfg.Meter))
		mux.HandleFunc("GET /api/v1/key", key)
		mux.HandleFunc("GET /key", key)

		// Grouped activity analytics (oracle GET /activity, parity epic #5): the tenant's
		// recent generations rolled up by (date, model, provider) — a SEAM LIST read folded
		// into the oracle's grouped shape. Distinct from /usage (the ungrouped per-request
		// list). freerouter stands up no analytics table (CONTRACT-USAGE-3).
		activity := requireTenant(cfg.Meter, handleActivity(cfg.Meter))
		mux.HandleFunc("GET /api/v1/activity", activity)
		mux.HandleFunc("GET /activity", activity)

		// Account SETTINGS surface (OpenRouter-parity epic #8, settings.go): a tenant's default
		// provider routing prefs + privacy/data-policy. Mounted only when a ProductStore is wired
		// (it is PRODUCT preference data, not metering). Tenant-authenticated; the saved default
		// prefs are threaded into routing (routing.go) when a chat omits its own `provider`.
		if cfg.Products != nil {
			getSettings := requireTenant(cfg.Meter, handleGetSettings(cfg.Products))
			mux.HandleFunc("GET /api/v1/settings", getSettings)
			mux.HandleFunc("GET /settings", getSettings)
			putSettings := requireTenant(cfg.Meter, handlePutSettings(cfg.Products))
			mux.HandleFunc("PUT /api/v1/settings", putSettings)
			mux.HandleFunc("PUT /settings", putSettings)

			// PRESETS surface (OpenRouter-parity #298, presets.go): a tenant's saved, named
			// bundles of inference config (model + params + system prompt + provider prefs).
			// Product config, persisted in the SAME durable ProductStore as settings/key-names;
			// referenced in a request via model "@preset/<slug>" or a top-level "preset" field
			// (resolved in routeMetered request-prep — never touching the metered control flow).
			listPresets := requireTenant(cfg.Meter, handleListPresets(cfg.Products))
			mux.HandleFunc("GET /api/v1/presets", listPresets)
			mux.HandleFunc("GET /presets", listPresets)
			createPreset := requireTenant(cfg.Meter, handleCreatePreset(cfg.Products))
			mux.HandleFunc("POST /api/v1/presets", createPreset)
			mux.HandleFunc("POST /presets", createPreset)
			getPreset := requireTenant(cfg.Meter, handleGetPreset(cfg.Products))
			mux.HandleFunc("GET /api/v1/presets/{slug}", getPreset)
			mux.HandleFunc("GET /presets/{slug}", getPreset)
			patchPreset := requireTenant(cfg.Meter, handlePatchPreset(cfg.Products))
			mux.HandleFunc("PATCH /api/v1/presets/{slug}", patchPreset)
			mux.HandleFunc("PATCH /presets/{slug}", patchPreset)
			deletePreset := requireTenant(cfg.Meter, handleDeletePreset(cfg.Products))
			mux.HandleFunc("DELETE /api/v1/presets/{slug}", deletePreset)
			mux.HandleFunc("DELETE /presets/{slug}", deletePreset)
		}

		// Self-serve marketplace onboarding (freerouter-ecb): mounted only when a
		// Provisioner is wired. Signup is UNAUTHENTICATED (a new visitor holds no key);
		// top-up is tenant-authenticated (requireTenant re-resolves the Bearer key and
		// credits the resolved node). Both delegate to the in-repo metering library — no
		// freerouter tenant table, no balance column, no real payment.
		if cfg.Provisioner != nil {
			// Self-serve signup gate (freerouter-a28): the two UNAUTHENTICATED self-provision
			// routes are mounted only when signup is OPEN (the default; personal-gateway /
			// FREEROUTER_SIGNUP=closed leaves them absent → 404). Everything else in this block
			// (top-up, checkout, webhook, payout) is unaffected by the signup posture.
			if !cfg.SignupClosed {
				mux.HandleFunc("POST /api/v1/signup", handleSignup(cfg.Provisioner))
				// Become-a-provider (freerouter-6ff): UNAUTHENTICATED, OPEN self-register. Mints a
				// fresh PROVIDER-flagged tenant so a participant can reach the auth-gated onboarding
				// surface. Admission is the single swappable gate providerSignupAdmission.
				mux.HandleFunc("POST /api/v1/providers/signup", handleProviderSignup(cfg.Provisioner))
			}
			topup := requireTenant(cfg.Meter, handleTopUp(cfg.Provisioner))
			mux.HandleFunc("POST /api/v1/credits/topup", topup)
			mux.HandleFunc("POST /credits/topup", topup)

			// --- BYOK surface (freerouter epic #9, byok.go) ---
			// Tenant-authenticated bring-your-own-key: register the caller's OWN provider
			// secret (POST) so its egress uses that credential (is_byok=true), and list which
			// vendors it has configured (GET, names only — never the secret, C-19). Both
			// delegate to the metering library's credential resolver through the Provisioner
			// seam; product code stands up no credential store. Path mirrors OpenRouter's
			// GET/POST /api/v1/byok. Registered in this additive block near the other
			// credits/tenant routes so it does not touch routeMetered (sibling-lane boundary).
			byokRegister := requireTenant(cfg.Meter, handleRegisterBYOK(cfg.Provisioner))
			mux.HandleFunc("POST /api/v1/byok", byokRegister)
			mux.HandleFunc("POST /byok", byokRegister)
			byokList := requireTenant(cfg.Meter, handleListBYOK(cfg.Provisioner))
			mux.HandleFunc("GET /api/v1/byok", byokList)
			mux.HandleFunc("GET /byok", byokList)

			// --- API-KEY management surface (freerouter epic #8, keys.go) ---
			// Tenant-authenticated CRUD over NAMED sub-keys under the caller's account (create →
			// raw key shown ONCE; list with usage/limit/disabled; rename/disable; delete). Mounted
			// only when BOTH a Provisioner (the metering key mint/list/revoke seam) and a
			// ProductStore (per-key display names) are wired. Keys/tenancy live in the metering
			// library — these handlers ORCHESTRATE via the seam and store no key of their own
			// (C-19: the secret is returned only at creation). Path mirrors OpenRouter's
			// GET/POST /api/v1/keys + GET/PATCH/DELETE /api/v1/keys/{hash}. Registered here, near
			// the other tenant routes, so it never touches routeMetered (sibling-lane boundary).
			if cfg.Products != nil {
				createKey := requireTenant(cfg.Meter, handleCreateKey(cfg.Provisioner, cfg.Products))
				mux.HandleFunc("POST /api/v1/keys", createKey)
				mux.HandleFunc("POST /keys", createKey)
				listKeys := requireTenant(cfg.Meter, handleListKeys(cfg.Provisioner, cfg.Products))
				mux.HandleFunc("GET /api/v1/keys", listKeys)
				mux.HandleFunc("GET /keys", listKeys)
				patchKey := requireTenant(cfg.Meter, handlePatchKey(cfg.Provisioner, cfg.Products))
				mux.HandleFunc("PATCH /api/v1/keys/{hash}", patchKey)
				mux.HandleFunc("PATCH /keys/{hash}", patchKey)
				deleteKey := requireTenant(cfg.Meter, handleDeleteKey(cfg.Provisioner, cfg.Products))
				mux.HandleFunc("DELETE /api/v1/keys/{hash}", deleteKey)
				mux.HandleFunc("DELETE /keys/{hash}", deleteKey)
			}

			// --- OAuth PKCE key-authorization surface (freerouter-fe1, authkeys.go) ---
			// The OpenRouter "connect app" flow lets a THIRD-PARTY app obtain a user-scoped API
			// key without ever seeing the user's credentials. Mounted only when an AuthCodes store
			// is wired (the PKCE pending-code store). Two legs, registered in this clear additive
			// block near the other tenant routes so they never touch routeMetered (sibling-lane
			// boundary):
			//   - POST /auth/keys/code — AUTHORIZE (tenant-authenticated): the signed-in user
			//     approves, issuing a short-lived code bound to a PKCE code_challenge + account.
			//   - POST /auth/keys — EXCHANGE (UNAUTHENTICATED: the app holds the code, not a key):
			//     verify the PKCE challenge, mint a NEW key under the code's account, return it once.
			// Path mirrors OpenRouter's POST /api/v1/auth/keys{,/code}.
			if cfg.AuthCodes != nil {
				createCode := requireTenant(cfg.Meter, handleCreateAuthCode(cfg.AuthCodes))
				mux.HandleFunc("POST /api/v1/auth/keys/code", createCode)
				mux.HandleFunc("POST /auth/keys/code", createCode)
				exchange := handleExchangeAuthCode(cfg.Provisioner, cfg.AuthCodes)
				mux.HandleFunc("POST /api/v1/auth/keys", exchange)
				mux.HandleFunc("POST /auth/keys", exchange)
			}

			// Real payment IN via Polar (payment-payout §1). Checkout is TENANT-AUTHENTICATED
			// (it resolves the caller's billing terminus and stamps it as metadata.account_id);
			// it is always mounted here but returns a clean 503 when no checkout client is
			// configured (POLAR_ACCESS_TOKEN unset).
			checkout := requireTenant(cfg.Meter, handleCheckout(cfg.Meter, cfg.Checkout, cfg.CheckoutSuccessURL))
			mux.HandleFunc("POST /api/v1/credits/checkout", checkout)
			mux.HandleFunc("POST /credits/checkout", checkout)

			// The webhook receiver is UNAUTHENTICATED (a processor authenticates by signature,
			// not Bearer), so it is registered OUTSIDE requireTenant — mounted ONLY when a
			// verifier is configured (a webhook secret is set); absent otherwise. The path
			// segment is the CONFIGURED processor name (default "polar"), never a hardcoded
			// literal, so a substituted processor mounts at its own neutral path.
			if cfg.Verifier != nil {
				webhook := handleWebhook(cfg.Verifier, cfg.Provisioner)
				proc := cfg.processorName()
				mux.HandleFunc("POST /api/v1/credits/webhook/"+proc, webhook)
				mux.HandleFunc("POST /credits/webhook/"+proc, webhook)
			}

			// --- payout (freerouter-4ba) ---
			// Provider payout (money-OUT): RequireProvider-gated so a resolved tenant must
			// carry the provider marker, and the gate runs BEFORE the handler — a non-provider
			// is 403, a provider on an unconfigured gateway is 503 (cfg.Payouts nil). Registered
			// here (needs the Provisioner for the ledger leg) as its own additive block.
			mux.HandleFunc("POST /api/v1/payouts", RequireProvider(cfg.Meter, cfg.Provisioner, handlePayout(&cfg)))
		}
	}

	// GET /models is the OpenRouter-parity catalog surface (oracle §1.3), served from the
	// provider catalog when the gateway is wired for routing. In stub mode it returns an
	// empty catalog rather than 404 so drop-in clients still parse a well-formed envelope.
	models := func(w http.ResponseWriter, r *http.Request) {
		handleModels(w, r, &cfg)
	}
	mux.HandleFunc("GET /api/v1/models", models)
	mux.HandleFunc("GET /v1/models", models)
	mux.HandleFunc("GET /models", models)

	// Per-model endpoints (oracle §1.5, parity epic #5): the provider endpoints serving one
	// model id, sourced from the catalog's multi-endpoint index. A CATALOG surface (no
	// metering), so it is always mounted like /models; a stub gateway (no catalog) 404s.
	modelEndpoints := func(w http.ResponseWriter, r *http.Request) {
		handleModelEndpoints(w, r, &cfg)
	}
	mux.HandleFunc("GET /api/v1/models/{author}/{slug}/endpoints", modelEndpoints)
	mux.HandleFunc("GET /v1/models/{author}/{slug}/endpoints", modelEndpoints)
	mux.HandleFunc("GET /models/{author}/{slug}/endpoints", modelEndpoints)

	// Provider directory (oracle GET /providers, parity epic #5): the distinct vendors across
	// the catalog + their metadata. Also a CATALOG surface — always mounted.
	providers := func(w http.ResponseWriter, r *http.Request) {
		handleProviders(w, r, &cfg)
	}
	mux.HandleFunc("GET /api/v1/providers", providers)
	mux.HandleFunc("GET /providers", providers)

	// Per-vendor model counts (freerouter-NATIVE, non-oracle): keeps the model count OFF the
	// oracle /providers item so that surface stays drop-in-parseable, while the web directory
	// joins these counts by slug. The count can't be derived client-side (freerouter-e36).
	mux.HandleFunc("GET /api/v1/providers/model-counts", func(w http.ResponseWriter, r *http.Request) {
		handleProviderModelCounts(w, r, &cfg)
	})

	return mux
}

// handleHealth is a stateless liveness/identity probe.
func handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{
		"status":  "ok",
		"service": version.Name,
		"version": version.Version(),
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeAPIError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, APIError{Error: APIErrorBody{Code: status, Message: msg}})
}
