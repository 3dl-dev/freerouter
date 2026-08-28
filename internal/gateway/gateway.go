// Package gateway is freerouter's REAL boot wiring: the single, testable construction
// path that turns a Config into a live metered gateway handler. It is what cmd/freerouter
// runs — main() only loads a Config, calls Build, and hands the handler to a host adapter.
//
// Build constructs the durable metering seam (github.com/3dl-dev/freerouter/metering, linked
// in-process — NOT a service freerouter calls), assembles the read-only provider catalog
// from config, wires the self-serve provisioner, and returns core.NewHandler(Config{Meter,
// Catalog, Provisioner}) — the REAL metered gateway (routing.go), not the wire-shape stub.
//
// BOUNDARY (product code never reimplements the meter): this package stands up NO metering,
// ledger, tenant, or usage store of its own. Every billing decision is a call on the in-repo
// metering seam. The backend is DURABLE and config-selected — SQLite by default for a
// self-hoster; the in-memory backend is a TEST FIXTURE only, never the shipped default (the
// durable-storage invariant, docs/orchestration-conductor.md). The catalog is loaded read-only
// at cold start (serverless-hosting.md §4) so boot stays stateless and scale-to-zero friendly —
// all durable state lives in the metering library's backend, none in this process.
package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/adapter/bedrock"
	"github.com/3dl-dev/freerouter/internal/adapter/deepinfra"
	"github.com/3dl-dev/freerouter/internal/adapter/fireworks"
	"github.com/3dl-dev/freerouter/internal/adapter/generic"
	"github.com/3dl-dev/freerouter/internal/adapter/groq"
	"github.com/3dl-dev/freerouter/internal/adapter/hyperbolic"
	"github.com/3dl-dev/freerouter/internal/adapter/mistral"
	"github.com/3dl-dev/freerouter/internal/adapter/novita"
	"github.com/3dl-dev/freerouter/internal/adapter/together"
	"github.com/3dl-dev/freerouter/internal/authcode"
	"github.com/3dl-dev/freerouter/internal/catalog"
	"github.com/3dl-dev/freerouter/internal/catalog/health"
	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/descstore"
	"github.com/3dl-dev/freerouter/internal/onboardsvc"
	"github.com/3dl-dev/freerouter/internal/pay"
	"github.com/3dl-dev/freerouter/internal/pay/polar"
	"github.com/3dl-dev/freerouter/internal/prefstore"
	"github.com/3dl-dev/freerouter/internal/provision"
)

// DefaultOperatorRootID is the operator's root account id (the marketplace's billing
// terminus and the display parent every self-serve tenant nests under, per the moat's
// nesting story). It is get-or-created at boot so the id is a real account, not a dangle.
const DefaultOperatorRootID = "op-root"

// Config is freerouter's boot configuration — small and documented on purpose: a
// self-hoster picks a durable backend + DSN, a listen address, and a catalog source, and
// the SAME binary takes Postgres / Table Storage (DS-2/DS-3) by changing Backend + DSN only.
// Nothing here is a metering knob; those belong to the metering/ library behind the seam.
type Config struct {
	// Backend selects the DURABLE metering-library store. Empty defaults to SQLite — the shipped
	// default is always durable. BackendMemory is honored only when set explicitly (a test
	// fixture), never inferred.
	Backend metering.Backend
	// DSN is the backend connection string. For SQLite it is the file path (created if
	// absent); a restarted process over the same path reads all tenants, keys, balances,
	// reservations, and usage events back. Required for a file-backed backend.
	DSN string
	// ListenAddr is the TCP address the host adapter binds (e.g. ":8080"). Carried here so
	// one Config describes the whole boot; the host adapter owns the actual bind.
	ListenAddr string
	// Providers is the catalog source: the set of onboarded vendors (each a descriptor +
	// inline model list + the operator's credential/list-price for it) the metered router
	// routes against. Loaded read-only at cold start. Empty is legal — the gateway still
	// boots and serves health + signup + usage; it simply routes no models yet.
	Providers []ProviderConfig
	// OperatorRootID is the operator's root account (billing terminus + display parent for
	// self-serve tenants). Empty defaults to DefaultOperatorRootID; get-or-created at boot,
	// so a restart over a durable backend does not duplicate it.
	OperatorRootID string
	// Getenv resolves an environment variable, used to read the operator credential for a
	// vendor loaded from the DURABLE descriptor store (via its descriptor's Auth.KeyEnv — the
	// secret lives in the environment, never in the store). Nil defaults to os.Getenv;
	// injected only so tests resolve secrets deterministically without mutating the process
	// environment. Not a self-hoster knob (json:"-").
	Getenv func(string) string `json:"-"`
	// OnboardGenerator is the descriptor generator the runtime provider-onboarding endpoint
	// (POST /api/v1/providers/onboard) uses. In PRODUCTION it is nil and the endpoint degrades to
	// a clean 503: the runtime-Claude onboarding path is SEVERED (docs/design/
	// bedrock-deepinfra-onboarding.md §"Sever the runtime-Claude path") so no live Claude spend
	// can ever occur. It is populated ONLY by tests (the always-green fake generator) to prove the
	// MOUNT wiring end-to-end without a live Claude call. The DescriptorGenerator seam and
	// onboardsvc.ClaudeGenerator remain intact but dormant/injectable. Not a self-hoster knob.
	OnboardGenerator onboardsvc.DescriptorGenerator `json:"-"`
	// DeepInfraBaseURL overrides the DeepInfra adapter's base URL. Empty (production) uses the
	// real DeepInfra default; set ONLY by tests to point the live catalog slurp + egress at a
	// local httptest OpenAI server. Not a self-hoster knob (json:"-").
	DeepInfraBaseURL string `json:"-"`
	// VendorBaseURLs overrides the base URL of a COMPILED first-class vendor (keyed by the
	// vendor slug — e.g. "groq", "together") wired in registerCompiledVendors. It is set ONLY by
	// tests to point a LIVE-SLURP vendor (groq) at a local httptest OpenAI server; the
	// static-catalog vendors (together/fireworks/mistral/hyperbolic/novita) discover offline and
	// need no override. Nil in production, where every vendor uses its real default. Not a
	// self-hoster knob (json:"-").
	VendorBaseURLs map[string]string `json:"-"`
	// BedrockProvider injects a pre-constructed Bedrock provider (a fake Converse client) in place
	// of the SDK-backed adapter bedrock.New builds from AWS_REGION. Set ONLY by tests so the
	// Converse egress needs no AWS network; nil in production, where the adapter is built from env
	// when AWS creds are configured. Not a self-hoster knob (json:"-").
	BedrockProvider adapter.Provider `json:"-"`
	// ProviderAccrual gates the SUPPLY-SIDE earning leg (two-sided-supply §3.2): on each
	// settled consumer chat through a PROVIDER-OWNED vendor, the owning provider tenant is
	// credited its share of the settled cost. Default ON (set by LoadConfigFrom unless
	// FREEROUTER_PROVIDER_ACCRUAL=off). Accrual needs a durable descriptor store for the
	// vendor→owner lookup; on a backend without one it is inert regardless of this flag.
	ProviderAccrual bool
	// OperatorSpread is the operator's cut of a settled chat, a fraction in (0,1): the
	// provider earns settled_cost × (1 − OperatorSpread). Zero/out-of-range → the core's
	// DefaultOperatorSpread (0.20). freerouter computes no price; this only splits the
	// meter's settled cost between operator and provider.
	OperatorSpread float64

	// --- DEPLOYMENT PROFILE (freerouter-a28) — SEPARABLE BLOCK, no payment fields here ---
	// Profile is the selected deployment profile name (personal-gateway | operated-marketplace
	// | reseller-root), resolved by LoadConfigFrom. Informational: the profile's effect is
	// already baked into the seeded defaults below by the time Build runs.
	Profile string
	// SignupClosed gates the UNAUTHENTICATED self-serve signup routes (POST /api/v1/signup and
	// POST /api/v1/providers/signup). Expressed as "closed" so the ZERO VALUE means OPEN — the
	// pre-profile behavior — which is why a struct-literal Config{} keeps signup mounted. The
	// profile seeds it (personal→closed, operated/reseller→open) and FREEROUTER_SIGNUP overrides.
	SignupClosed bool
	// --- end DEPLOYMENT PROFILE block ---

	// --- BRANDING (freerouter-ad9) — SEPARABLE BLOCK, no payment/metering fields here ---
	// Branding is the optional, config-driven DISPLAY metadata (product name, logo, accent,
	// support/docs links) served read-only at GET /api/v1/branding for the SPA to skin the
	// product. Populated from FREEROUTER_BRAND_* by LoadConfigFrom; the zero value renders as
	// the generic default (name "freerouter", neutral theme). The core bakes no operator brand
	// — real values are a private overlay supplied at deploy. Passed straight to core.Config.
	Branding core.Branding
	// --- end BRANDING block ---

	// PaymentProcessor selects which payment processor implementation the seam factory wires.
	// Empty defaults to "polar" — the single shipped processor. An unknown name is a clean boot
	// error (a self-hoster adding another processor registers it in the factory). It also drives
	// the neutral webhook route segment (POST /api/v1/credits/webhook/<processor>).
	PaymentProcessor string
	// PaymentWebhookSecret is the processor's webhook signing secret (for Polar, the base64
	// secret). Non-empty → Build wires the UNAUTHENTICATED webhook receiver (a crediting event →
	// CreditWallet, once-only via the seam's reference idempotency); empty → the route is absent
	// (logged at boot), the rest of the gateway unaffected. Real payment-IN go-live is
	// operator-reserved. Populated from PAYMENT_WEBHOOK_SECRET, or the POLAR_WEBHOOK_SECRET alias.
	PaymentWebhookSecret string
	// PaymentAccessToken is the processor's API token for opening hosted checkouts AND for real
	// provider payouts (shared). Non-empty → Build wires a live checkout + payout client; empty →
	// POST /api/v1/credits/checkout and POST /api/v1/payouts return a clean 503. Populated from
	// PAYMENT_ACCESS_TOKEN, or the POLAR_ACCESS_TOKEN alias.
	PaymentAccessToken string
	// PaymentAPIBase overrides the processor's API base (a proxy, or a mock in tests). Empty uses
	// the impl's default host. Populated from PAYMENT_API_BASE, or the POLAR_API_BASE alias.
	PaymentAPIBase string
	// CheckoutSuccessURL is the post-payment redirect URL passed onto the hosted checkout.
	CheckoutSuccessURL string
	// Checkout injects a pre-built pay.Checkout (a fake) in place of the client Build constructs
	// from PaymentAccessToken. Set ONLY by tests so the checkout endpoint is live-testable without
	// a real processor call; nil in production. Not a self-hoster knob.
	Checkout pay.Checkout `json:"-"`
	// PayoutClient injects a pre-built pay.Payout (the test fake), bypassing the real
	// token-derived client built from PaymentAccessToken. Set ONLY by tests so the payout
	// orchestration is proven end-to-end without moving real money. Not a self-hoster knob.
	// When neither this nor PaymentAccessToken is set, POST /api/v1/payouts serves a clean 503.
	PayoutClient pay.Payout `json:"-"`

	// --- FEDERATED PEER-SERVE (federation-seller-serve §3/S5, freerouter-mount) ---
	// PeerServe configures the SELLER-side federated-inference mount (POST
	// /v1/peer/chat/completions, peer_serve.go): this instance accepts inference from a
	// federated peer buyer, served from ITS OWN catalog + metered egress (the unchanged
	// Reserve/Settle seam), gated on internal/peer/serve's structural admission (guard-4 +
	// ceiling) and paid in incoming EIP-3009 vouchers. Zero value (Enabled=false, the
	// default) leaves the route mounted but degraded to a clean 503 — see disabledOnboardHandler
	// for the identical degrade-clean convention. Not yet env-wired (a self-hoster knob is a
	// follow-on item); set by the boot wiring or directly by a test.
	PeerServe PeerServeConfig `json:"-"`
	// --- end FEDERATED PEER-SERVE block ---
}

// ProviderConfig is one onboarded vendor as CONFIG DATA (the generic descriptor-driven
// keystone: a vendor is a data record, not compiled Go). Its Onboarding bundle is exactly
// what the onboard-vendor skill emits; OperatorSecret is the operator's provider key,
// resolved from the environment at load time — never persisted in the metering-library store, only
// re-seeded onto the credential resolver at boot.
type ProviderConfig struct {
	// Onboarding is the vendor descriptor + normalized model list (adapter.Onboarding).
	Onboarding adapter.Onboarding
	// OperatorSecret is the operator-root provider credential for this vendor's slug. When
	// empty the vendor is registered for catalog display, but egress to it fails at the
	// seam's Credential call (no credential configured) — surfaced as an oracle-mirrored 502.
	OperatorSecret string
}

// Gateway is a built, live gateway: the portable core handler plus the durable metering-library
// runtime behind it and the catalog it routes against. Close releases the durable backend.
type Gateway struct {
	// Handler is the REAL metered gateway (health + metered /chat/completions + signup +
	// usage), ready to hand to a host adapter.
	Handler http.Handler
	// Runtime is the in-repo metering-library meter over the durable backend. Exposed for
	// durability inspection in tests; the product path touches it only through the seam.
	Runtime *metering.Runtime
	// Catalog is the read-only provider routing + list-price index built at cold start.
	Catalog *catalog.Catalog
	// Addr echoes Config.ListenAddr for the host adapter.
	Addr string

	// descStore is the LIVE durable descriptor store held open for the gateway's lifetime (unlike
	// the cold-start read handle which is opened and closed inside Build). It backs both the
	// runtime onboarding writer and the supply-side accrual owner lookup. Nil when the backend
	// has no durable descriptor store. Closed by Close alongside the meter runtime.
	descStore descstore.Store

	// prefStore is the LIVE product-preference store held open for the gateway's lifetime (the
	// core.ProductStore wired into core.Config). When the backend is durable it is the
	// prefstore.Open store over the meter's backend + DSN (per-account settings + key names
	// SURVIVE a restart); on the memory fixture it is prefstore.NewMemory. Closed by Close.
	prefStore prefstore.Store

	// healthRefreshStop stops the background telemetry-refresh loop (epic #3), which periodically
	// folds the health store's measured metrics into the catalog's resolver-sort inputs. Closed
	// by Close so the goroutine exits with the gateway.
	healthRefreshStop chan struct{}
}

// Close releases the durable backend (closes the SQLite file) and the live descriptor-store
// handle the onboarding endpoint held open. After Close the Gateway must not be used; reopening
// the same DSN reads committed state back.
func (g *Gateway) Close() error {
	if g.healthRefreshStop != nil {
		close(g.healthRefreshStop)
		g.healthRefreshStop = nil
	}
	if g.descStore != nil {
		_ = g.descStore.Close()
	}
	if g.prefStore != nil {
		_ = g.prefStore.Close()
	}
	if g.Runtime != nil {
		return g.Runtime.Close()
	}
	return nil
}

// Build is the whole boot: open the durable meter, assemble the catalog, wire the
// provisioner, and return the real metered handler. It is the single construction path
// cmd/freerouter runs and the one the integration test drives — so "a real boot is a real
// gateway" is proven on the exact code main() executes.
func Build(ctx context.Context, cfg Config) (*Gateway, error) {
	backend := cfg.Backend
	if backend == "" {
		// Shipped default is DURABLE. In-memory is a fixture and must be opted into, never
		// inferred (the durable-storage invariant).
		backend = metering.BackendSQLite
	}
	if backend == metering.BackendSQLite && cfg.DSN == "" {
		return nil, fmt.Errorf("gateway: SQLite backend requires a DSN (meter file path)")
	}
	if backend == metering.BackendTableStorage && cfg.DSN == "" {
		return nil, fmt.Errorf("gateway: Table Storage backend requires a DSN (Azure Storage connection string)")
	}

	// (1) Open the durable metering seam. freerouter reimplements none of this — it links
	// the metering library's reserve→settle→record spine and drives it through the seam.
	rt, err := metering.Open(metering.RuntimeConfig{Backend: backend, DSN: cfg.DSN})
	if err != nil {
		return nil, fmt.Errorf("gateway: open meter (%s): %w", backend, err)
	}

	operatorRoot := cfg.OperatorRootID
	if operatorRoot == "" {
		operatorRoot = DefaultOperatorRootID
	}
	// (2) Get-or-create the operator root as a real billing terminus. Idempotent across a
	// durable restart: if the account already exists (Get succeeds) we leave it untouched.
	if err := ensureOperatorRoot(ctx, rt, operatorRoot); err != nil {
		_ = rt.Close()
		return nil, err
	}

	// (3) Assemble the catalog from config — a vendor is a DATA record served by the one
	// descriptor-driven adapter. Registering it makes the vendor routable; its declared
	// list price is bridged onto the meter's price source and its operator credential onto
	// the credential resolver (operator config re-seeded at boot, per metering.Runtime).
	cat := catalog.New()
	// Per-endpoint telemetry store (epic #3): the in-memory, restart-resetting metrics store the
	// metered path records into and the endpoints read surface + resolver-refresh loop read from.
	// It holds no money or tenancy (pure observability), so it lives in freerouter's product tree.
	healthStore := health.NewStore()
	// PKCE pending-code store (freerouter-fe1): the in-memory, restart-resetting, single-use
	// authorization-code store backing the OAuth key-authorization flow (POST /auth/keys{,/code}).
	// It holds a TRANSIENT {code → challenge, account} binding only — no key, money, or tenancy —
	// so it lives in freerouter's product tree, never in metering/.
	authCodeStore := authcode.NewStore()
	register := func(onb adapter.Onboarding, secret string) error {
		if err := cat.Register(ctx, generic.FromOnboarding(onb, nil)); err != nil {
			return fmt.Errorf("gateway: register provider %q: %w", onb.Provider.Slug, err)
		}
		if secret != "" {
			rt.SetOperatorCredential(onb.Provider.Slug, secret)
		}
		return nil
	}
	for _, pc := range cfg.Providers {
		if err := register(pc.Onboarding, pc.OperatorSecret); err != nil {
			_ = rt.Close()
			return nil, err
		}
	}
	// (3b) Cold-load the DURABLE descriptor store — freerouter's product catalog, on the SAME
	// hoister-selected backend + DSN the meter uses (one physical store, not two). Every stored
	// descriptor is wrapped in the ONE generic adapter and catalog.Registered with NO
	// compilation (docs/design/two-sided-supply.md §1.4): a vendor onboarded at runtime becomes
	// routable on the next cold start. The store holds no secret — the operator credential is
	// resolved here from the environment via the descriptor's Auth.KeyEnv (the same env-only
	// custody the config-directory path uses). A backend without a durable descriptor store yet
	// (e.g. table storage) simply contributes no stored descriptors; the boot is unaffected.
	if descstore.Supported(backend) {
		if err := loadDurableDescriptors(ctx, rt, register, backend, cfg.DSN, getenv(cfg)); err != nil {
			_ = rt.Close()
			return nil, err
		}
	}
	// (3c) Register the two DIRECTLY-onboarded first-class providers from env: DeepInfra
	// (OpenAI-compatible, operator bearer) and Bedrock (bespoke Converse, SDK credential +
	// sentinel). Unlike a config-data vendor these are COMPILED adapters, so they are constructed
	// and cat.Registered directly (not via generic.FromOnboarding). Their declared list prices are
	// bridged onto the meter by the price loop below, exactly like every other catalog model. The
	// gateway only WIRES them — it meters nothing; the un-bypassable seam (routing.go) does.
	if err := registerDeepInfra(ctx, cfg, rt, cat); err != nil {
		_ = rt.Close()
		return nil, err
	}
	if err := registerBedrock(ctx, cfg, rt, cat); err != nil {
		_ = rt.Close()
		return nil, err
	}
	// (3d) Register the additional COMPILED first-class vendors from env, config-driven and
	// degrade-clean exactly like DeepInfra: each vendor whose KeyEnv is set is constructed,
	// cat.Registered, and its operator credential re-seeded; a vendor with no key is simply not
	// registered (its models 404). Table-driven so all six read uniformly. Their declared list
	// prices are bridged onto the meter by the price loop below, like every other catalog model.
	registerCompiledVendors(ctx, cfg, rt, cat)

	// Bridge the catalog's declared LIST PRICES onto the meter's price source, so the linked
	// meter settles every completion against the adapter's own published rate (the ffa "real
	// pricing" wiring) — freerouter computes no price, it only shape-translates the adapter's
	// declared display price and hands it to the meter. This is a cold-start copy; the catalog is
	// read-only after, and metering.Runtime re-seeds operator price config at boot by design.
	for _, m := range cat.Models() {
		rt.SetPrice(m.ID, catalog.ListPriceToMeterPrice(m.Pricing))
	}

	// (4) Self-serve provisioner over the linked stores: signup mints a nested tenant + key,
	// top-up credits its sub-wallet — all through the metering library's account + ledger. freerouter stands
	// up no tenant table. Nested (for display) under the operator root.
	prov := provision.NewDev(rt, rt.Meter, provision.WithParentAccountID(operatorRoot))

	// (4b) Open the ONE live descriptor store, held for the gateway's lifetime, when the backend
	// supports it. It serves two lifetime consumers: the runtime onboarding writer (below) AND
	// the supply-side earning accrual's vendor→owner lookup (core.Config.Owners). One physical
	// store, one handle — not two (the descstore boundary invariant). A backend without a
	// durable descriptor store contributes neither; both features degrade cleanly.
	var descStore descstore.Store
	if descstore.Supported(backend) {
		s, err := descstore.Open(backend, cfg.DSN)
		if err != nil {
			_ = rt.Close()
			return nil, fmt.Errorf("gateway: open live descriptor store: %w", err)
		}
		descStore = s
	}

	// (4c) Open the ONE live product-preference store, held for the gateway's lifetime. When the
	// backend is DURABLE (sqlite/postgres/tablestorage) the prefstore is opened over the SAME
	// backend + DSN the meter uses — freerouter's product tables (account_settings, key_meta) sit
	// beside the metering library's tables in the one physical store (the descstore precedent), so
	// per-account settings + per-key display names SURVIVE a restart exactly as keys/balances do.
	// On the memory fixture (memory / absent backend) it is the process-local NewMemory — unchanged
	// behavior. Degrade-clean: a durable backend never silently falls back to non-durable.
	var prefStore prefstore.Store
	if prefstore.Supported(backend) {
		s, err := prefstore.Open(backend, cfg.DSN)
		if err != nil {
			if descStore != nil {
				_ = descStore.Close()
			}
			_ = rt.Close()
			return nil, fmt.Errorf("gateway: open live product-preference store: %w", err)
		}
		prefStore = s
	} else {
		prefStore = prefstore.NewMemory()
	}

	// (5) Serve the REAL metered handler: Meter + Catalog light the un-bypassable metered
	// egress; Provisioner lights signup + top-up. When accrual is enabled and a durable
	// descriptor store exists, Owners lights the supply-side earning leg: each settled chat
	// through a provider-owned vendor credits that provider its share. Not the wire-shape stub.
	coreCfg := core.Config{
		Meter:       rt.Meter,
		Catalog:     cat,
		Provisioner: prov,
		// Product store (epic #8, made DURABLE freerouter-cec): per-account settings (default
		// provider prefs + privacy) and per-key display names. PRODUCT preference data, NOT
		// metering — it lights the key-management + settings surfaces and threads account-default
		// prefs into routing. On a durable backend this is the prefstore over the meter's own
		// backend + DSN, so settings + key names survive a restart; on the memory fixture it is
		// process-local. The metering library owns every key/balance/tenant record, unchanged.
		Products:        prefStore,
		ProviderAccrual: cfg.ProviderAccrual,
		OperatorSpread:  cfg.OperatorSpread,
		// Deployment-profile: closed signup drops the self-serve signup routes (freerouter-a28).
		SignupClosed: cfg.SignupClosed,
		// Config-driven branding (freerouter-ad9): optional display metadata served at
		// GET /api/v1/branding. Zero value → the generic default; no operator brand in core.
		Branding: cfg.Branding,
		// Per-endpoint telemetry store (epic #3): the metered path records each attempt's
		// latency/throughput/success into it, and the endpoints read surface emits real
		// telemetry from it. In-memory + restart-resetting; a periodic RefreshHealth (below)
		// folds it into the resolver's sort inputs. Non-billing observability — a store fault
		// never touches the money path.
		Health: healthStore,
		// OAuth PKCE key-authorization flow (freerouter-fe1): lights POST /auth/keys{,/code} so a
		// third-party app obtains a user-scoped key via the PKCE exchange. In-memory pending-code
		// store; the minted key is a metering-library key like any other (returned once, C-19).
		AuthCodes: authCodeStore,
	}
	if cfg.ProviderAccrual && descStore != nil {
		coreCfg.Owners = descStore
	}
	// (5b) Real payment IN + OUT, degrade-clean when unset. The processor-selection factory
	// (buildPaymentSeam) is keyed off PaymentProcessor (only "polar" is registered; an unknown
	// name is a clean boot error) and returns the PROCESSOR-NEUTRAL seams (pay.WebhookVerifier /
	// pay.Checkout / pay.Payout). A malformed webhook secret is a hard boot error (fail at wiring,
	// not at first webhook). Each seam is independently degrade-clean: no secret → webhook route
	// absent; no token → checkout/payout return a clean 503. The webhook route segment is the
	// configured processor name, so nothing hardcodes "polar" as the only literal. A test may
	// inject a fake checkout/payout client, bypassing the token-derived construction.
	seam, err := buildPaymentSeam(cfg)
	if err != nil {
		if descStore != nil {
			_ = descStore.Close()
		}
		if prefStore != nil {
			_ = prefStore.Close()
		}
		_ = rt.Close()
		return nil, err
	}
	coreCfg.ProcessorName = cfg.paymentProcessor()
	coreCfg.Verifier = seam.verifier
	coreCfg.Checkout = seam.checkout
	coreCfg.CheckoutSuccessURL = cfg.CheckoutSuccessURL
	// The payout orchestrator calls the meter seam's ledger legs via the SAME provisioner
	// (Disburse/CreditWallet) — freerouter stands up no ledger. The destination store is the
	// in-memory stub (real connect flow reserved). Nil payout client → POST /api/v1/payouts
	// serves a clean 503 (real payout is operator-reserved go-live).
	if seam.payout != nil {
		coreCfg.Payouts = pay.NewOrchestrator(prov, rt.Meter, seam.payout, pay.NewMemoryDestinationStore())
	}
	coreHandler := core.NewHandler(coreCfg)

	// (6) Mount the RUNTIME provider-onboarding endpoint (POST /api/v1/providers/onboard) IN
	// FRONT of the core handler, out of the metered request path (two-sided-supply §2). It is
	// composed, never folded into core: onboarding is a supply-side write with its own
	// dependencies (a Claude generator, a funded probe tenant, the durable descriptor store),
	// none of which belong in the host-agnostic core. When no Claude generator is available (no
	// key, or a backend with no durable descriptor store) the endpoint degrades to a clean 503
	// and the whole rest of the gateway is unaffected — the onboarding surface is optional.
	onboardHandler := buildOnboardMount(ctx, cfg, rt, prov, cat, backend, descStore)

	// (6b) Mount the DESCRIPTOR-ACCEPT onboarding endpoint (POST /api/v1/providers/onboard/descriptor,
	// freerouter-2d6) — the out-of-product, agent-driven catalog-expansion path. An EXTERNAL agent
	// generates a COMPLETE adapter.Onboarding bundle off-platform (the vendor's OpenAI-compatible
	// surface as DATA, with REAL pricing) and submits it DIRECTLY; freerouter runs the SAME go-live
	// machinery (ValidateRaw -> Gate -> descstore.Put -> hot-register) with NO server-side
	// generation, so it is available in PRODUCTION (unlike the severed runtime-Claude generator
	// path). Enabled whenever the backend has a durable descriptor store; otherwise a clean 503.
	descriptorHandler := buildDescriptorOnboardMount(ctx, rt, prov, cat, backend, descStore)

	// (6c) Mount the FEDERATED PEER-SERVE endpoint (POST /v1/peer/chat/completions,
	// freerouter-mount / federation-seller-serve S5): this instance's inbound half of peer
	// federation. It is composed exactly like the onboarding mounts above — out of the
	// tenant-Bearer metered path, degrade-clean to a 503 when not configured (cfg.PeerServe.
	// Enabled false, the default) — never bending routeMetered/requireTenant for a peer, which
	// carries no tenant Bearer.
	peerServeHandler, err := buildPeerServeMount(ctx, cfg, rt, prov, cat, operatorRoot)
	if err != nil {
		if descStore != nil {
			_ = descStore.Close()
		}
		if prefStore != nil {
			_ = prefStore.Close()
		}
		_ = rt.Close()
		return nil, err
	}

	mux := http.NewServeMux()
	mux.Handle("/", coreHandler)
	// GATE the supply-side onboard surface (freerouter-b71): only a Bearer that resolves (via
	// the linked meter) to a PROVIDER-flagged tenant may mutate the shared catalog. A
	// non-provider or unauthenticated request is refused (403/401) by RequireProvider BEFORE
	// the onboarding service runs — so the descriptor store is never touched. The gate wraps
	// whatever the mount returned (the live service OR the degraded 503), so provider-ness is
	// checked first regardless of whether onboarding is enabled.
	mux.HandleFunc("POST /api/v1/providers/onboard", core.RequireProvider(rt.Meter, prov, onboardHandler))
	// GATE the descriptor-accept surface identically (freerouter-2d6): only a provider-flagged
	// tenant may submit a descriptor that mutates the shared catalog, and its account id is the
	// owner attribution recorded in the descriptor store. Same RequireProvider gate — the
	// descriptor path re-uses the exact security surface, never a weaker one.
	mux.HandleFunc("POST /api/v1/providers/onboard/descriptor", core.RequireProvider(rt.Meter, prov, descriptorHandler))
	// The peer-serve route needs NO RequireProvider/Bearer gate — a federated peer buyer
	// carries no tenant Bearer at all (that is exactly why routeMetered/requireTenant is not
	// reused, per the design). Its own admission (signed request envelope + guard-4 +
	// exposure ceiling) is the gate, enforced inside the handler before any upstream call.
	mux.HandleFunc("POST /v1/peer/chat/completions", peerServeHandler)

	// (7) Start the telemetry-refresh loop (epic #3): periodically fold the health store's
	// measured metrics into the catalog's endpoints so the pure resolver's throughput/latency
	// sort and its <30s-outage load-balance avoidance see REAL data (the resolver itself never
	// reads a live store — RefreshHealth writes the snapshot it reads). Best-effort, non-billing;
	// bounded staleness between ticks is fine for observability. Stopped by Close.
	healthRefreshStop := make(chan struct{})
	go runHealthRefresh(cat, healthStore, healthRefreshStop)

	return &Gateway{
		Handler:           mux,
		Runtime:           rt,
		Catalog:           cat,
		Addr:              cfg.ListenAddr,
		descStore:         descStore,
		prefStore:         prefStore,
		healthRefreshStop: healthRefreshStop,
	}, nil
}

// healthRefreshInterval is how often the resolver's health inputs are refreshed from the
// metrics store. Frequent enough to keep sort/outage decisions responsive, infrequent enough
// that the periodic write-lock is negligible against the routing read path.
const healthRefreshInterval = 5 * time.Second

// runHealthRefresh periodically syncs measured endpoint health into the catalog until stopped.
func runHealthRefresh(cat *catalog.Catalog, store *health.Store, stop <-chan struct{}) {
	ticker := time.NewTicker(healthRefreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			cat.RefreshHealth(store)
		}
	}
}

// ProbeFundingMicro is the TEST-funds credit the onboarding probe tenant is seeded with so the
// go-live gate's seam-metering proof (one metered round-trip per onboard) can Reserve→Settle. It
// is generously sized to cover many onboarding attempts within one process lifetime; the funds
// are in-repo metering-ledger TEST credits (the dev provisioner touches no payment processor), spent on
// freerouter's own onboarding cost of doing business, never a consumer sub-wallet.
const ProbeFundingMicro = 1_000_000_000 // $1,000 of test funds

// runtimeStager is the production onboardsvc.GateStager: it stages the LIVE meter for a
// candidate descriptor's seam-metering proof by registering the provider-submitted credential
// under the vendor slug (so the seam's Credential(vendor) resolves at egress) and pricing the
// probe model on the meter (so EstimateMicro/Settle have a rate). Both are calls on the
// in-repo *metering.Runtime — freerouter stages no metering of its own; it re-seeds operator
// config the same way cold-start catalog registration does.
type runtimeStager struct{ rt *metering.Runtime }

// StageProbe registers the probe credential and prices the probe model on the live meter.
func (s runtimeStager) StageProbe(vendor, secret, modelID string, listPrice adapter.Pricing) {
	s.rt.SetOperatorCredential(vendor, secret)
	s.rt.SetPrice(modelID, catalog.ListPriceToMeterPrice(listPrice))
}

// buildOnboardMount constructs the runtime onboarding endpoint handler and, when enabled, the
// LIVE durable descriptor store it writes to (returned so the gateway closes it). The endpoint is
// ENABLED only when a descriptor generator is available AND the backend has a durable descriptor
// store — a runtime-onboarded vendor MUST survive to the next cold start, so an ephemeral store is
// refused. In PRODUCTION no generator is available: the runtime-Claude path is severed (see
// onboardGenerator), so the endpoint always degrades to its clean 503 unless a test generator is
// injected. Otherwise it returns a clean 503 handler naming why, and a nil store; the gateway boots
// unaffected (the onboarding surface is optional, never a boot dependency).
func buildOnboardMount(ctx context.Context, cfg Config, rt *metering.Runtime, prov *provision.DevProvisioner, cat *catalog.Catalog, backend metering.Backend, store descstore.Store) http.HandlerFunc {
	gen := onboardGenerator(cfg)
	if gen == nil {
		return disabledOnboardHandler("onboarding unavailable: runtime provider onboarding is disabled in production (breadth comes from directly-onboarded providers: Bedrock + DeepInfra)")
	}
	// store is the gateway-lifetime descriptor store opened in Build (nil when the backend has
	// no durable descriptor store). A gated descriptor is persisted to it, becoming routable at
	// the next cold start (zero compile). freerouter never onboards to an ephemeral store.
	if store == nil {
		return disabledOnboardHandler(fmt.Sprintf("onboarding unavailable: backend %q has no durable descriptor store", backend))
	}

	// Mint + fund a dedicated PROBE tenant: the gate's seam-metering proof settles its one
	// metered round-trip against this tenant's sub-wallet, so the proof exercises the REAL
	// reserve→settle→record spine without charging any consumer. Provisioned through the linked
	// the metering library's stores like any tenant; funded with TEST credits only.
	probeBearer, err := newProbeTenant(ctx, rt, prov)
	if err != nil {
		return disabledOnboardHandler(fmt.Sprintf("onboarding unavailable: provision probe tenant: %v", err))
	}

	svc := &onboardsvc.Service{
		Generator:   gen,
		Meter:       rt.Meter,
		Store:       store,
		Stager:      runtimeStager{rt: rt},
		ProbeBearer: probeBearer,
		// Live is the SAME catalog the core handler routes against: a gated descriptor is
		// hot-registered here on success, so the vendor is Route()-able in THIS process with no
		// restart (freerouter-9b6). The runtimeStager already priced the model + registered the
		// credential on the live meter during the gate, so the settle path is ready too.
		Live: cat,
	}
	return svc.Handler()
}

// buildDescriptorOnboardMount constructs the DESCRIPTOR-ACCEPT onboarding endpoint handler
// (freerouter-2d6). Unlike buildOnboardMount it needs NO descriptor generator — the external agent
// supplies the descriptor, so this path is wired in PRODUCTION whenever the backend has a durable
// descriptor store (the runtime-Claude generator path stays severed; no server-side spend). It
// reuses the SAME live pieces the gateway already stood up: the linked meter (seam proof), the
// runtimeStager (stage credential + price for the proof), the LIVE catalog (hot-register on pass),
// and the durable descriptor store (persist + owner attribution). A dedicated funded probe tenant
// backs the gate's seam-metering proof. When no durable descriptor store exists the endpoint
// degrades to a clean 503, exactly like the generator mount, and the rest of the gateway is
// unaffected — the onboarding surface is optional, never a boot dependency.
func buildDescriptorOnboardMount(ctx context.Context, rt *metering.Runtime, prov *provision.DevProvisioner, cat *catalog.Catalog, backend metering.Backend, store descstore.Store) http.HandlerFunc {
	if store == nil {
		return disabledOnboardHandler(fmt.Sprintf("descriptor onboarding unavailable: backend %q has no durable descriptor store", backend))
	}
	probeBearer, err := newProbeTenant(ctx, rt, prov)
	if err != nil {
		return disabledOnboardHandler(fmt.Sprintf("descriptor onboarding unavailable: provision probe tenant: %v", err))
	}
	svc := &onboardsvc.Service{
		// Generator intentionally nil: the agent IS the generator, externally — the descriptor is
		// submitted directly, so no server-side Claude call is ever made on this path.
		Meter:       rt.Meter,
		Store:       store,
		Stager:      runtimeStager{rt: rt},
		ProbeBearer: probeBearer,
		Live:        cat,
	}
	return svc.DescriptorHandler(ownerFromContext)
}

// ownerFromContext reads the submitting provider tenant's account id off the request context —
// the tenant RequireProvider resolved before the descriptor handler runs. It is the owner
// attribution recorded in the descriptor store for the two-sided-supply accrual.
func ownerFromContext(r *http.Request) (string, bool) {
	t, ok := core.TenantFromContext(r.Context())
	if !ok {
		return "", false
	}
	return t.AccountID(), true
}

// onboardGenerator returns the descriptor generator for the runtime onboarding endpoint. The
// production ClaudeGenerator branch is SEVERED (docs/design/bedrock-deepinfra-onboarding.md
// §"Sever the runtime-Claude path"): the gateway NEVER constructs a live Claude generator, so no
// live Claude spend can occur in prod. Only an explicitly injected test generator is returned;
// in production this is nil and the endpoint degrades to its existing clean 503. The
// DescriptorGenerator seam and onboardsvc.ClaudeGenerator stay intact (dormant, reversible) for
// the two-sided-supply design and its tests — they are simply no longer wired at boot.
func onboardGenerator(cfg Config) onboardsvc.DescriptorGenerator {
	return cfg.OnboardGenerator
}

// newProbeTenant provisions and funds the onboarding probe tenant through the metering
// library's stores, returning its Bearer key. freerouter mints no tenant of its own — Signup
// is a call into the library's account+key create, TopUp a credit into its ledger (TEST funds).
func newProbeTenant(ctx context.Context, rt *metering.Runtime, prov *provision.DevProvisioner) (string, error) {
	sr, err := prov.Signup(ctx, "onboarding-probe")
	if err != nil {
		return "", fmt.Errorf("signup probe tenant: %w", err)
	}
	tref, err := rt.Meter.Resolve(ctx, sr.Bearer)
	if err != nil {
		return "", fmt.Errorf("resolve probe tenant: %w", err)
	}
	if _, err := prov.TopUp(ctx, tref, ProbeFundingMicro); err != nil {
		return "", fmt.Errorf("fund probe tenant: %w", err)
	}
	return sr.Bearer, nil
}

// disabledOnboardHandler returns the clean 503 the onboarding endpoint serves when it is not
// wired (no Claude key / no durable descriptor store). It mirrors onboardsvc's response shape so
// a client sees the same JSON envelope, with a stage of "disabled" and the specific reason. The
// gateway is otherwise fully operational — this is a degraded feature, not a boot failure.
func disabledOnboardHandler(reason string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(onboardsvc.OnboardResponse{
			OK:     false,
			Stage:  "disabled",
			Reason: reason,
		})
	}
}

// paymentSeam bundles the three PROCESSOR-NEUTRAL payment seams a built gateway wires. Any of the
// three may be nil when its prerequisite (secret / token) is unset — the corresponding route then
// degrades clean (webhook absent, checkout/payout 503).
type paymentSeam struct {
	verifier pay.WebhookVerifier
	checkout pay.Checkout
	payout   pay.Payout
}

// paymentProcessor is the configured processor name, defaulting to the single shipped processor.
func (c Config) paymentProcessor() string {
	if p := strings.TrimSpace(c.PaymentProcessor); p != "" {
		return p
	}
	return core.DefaultProcessorName
}

// buildPaymentSeam is the PROCESSOR-SELECTION FACTORY: it maps the configured PaymentProcessor
// name to a concrete implementation of the neutral seams. Only "polar" is registered — a
// self-hoster adding a second processor registers it as a new case here; an unknown name is a
// clean boot error (never a silent no-op). Every seam stays independently degrade-clean: a missing
// secret leaves the verifier nil (webhook route absent), a missing token leaves checkout/payout
// nil (clean 503). Injected fakes (tests) win over token-derived construction. SHIP POLAR ONLY:
// no second implementation is provided here — only the neutral seam that would let one be added.
func buildPaymentSeam(cfg Config) (paymentSeam, error) {
	name := cfg.paymentProcessor()
	var seam paymentSeam
	switch name {
	case "polar":
		if secret := strings.TrimSpace(cfg.PaymentWebhookSecret); secret != "" {
			v, err := polar.NewVerifier(secret)
			if err != nil {
				return paymentSeam{}, fmt.Errorf("gateway: %w", err)
			}
			seam.verifier = v
		} else {
			log.Printf("gateway: no payment webhook secret set — %s webhook receiver disabled (payment-IN webhook route absent)", name)
		}

		token := strings.TrimSpace(cfg.PaymentAccessToken)
		switch {
		case cfg.Checkout != nil:
			seam.checkout = cfg.Checkout // test injection (fake, no processor network)
		case token != "":
			seam.checkout = polar.NewHTTPCheckoutClient(cfg.PaymentAPIBase, token)
		default:
			log.Printf("gateway: no payment access token set — %s checkout disabled (POST /api/v1/credits/checkout returns 503)", name)
		}

		switch {
		case cfg.PayoutClient != nil:
			seam.payout = cfg.PayoutClient // test injection (fake, no real transfer)
		case token != "":
			// The real client's Transfer is the reserved go-live tail — wiring the token is SAFE:
			// a reserved transfer fails cleanly and the orchestrator refunds the ledger.
			seam.payout = polar.NewPolarPayoutClient(token, cfg.PaymentAPIBase)
		default:
			log.Printf("gateway: no payment access token set — %s payout disabled (POST /api/v1/payouts returns 503)", name)
		}
	default:
		return paymentSeam{}, fmt.Errorf("gateway: unsupported payment processor %q (only %q is registered)", name, "polar")
	}
	return seam, nil
}

// getenv resolves the config's environment source, defaulting to the process environment.
func getenv(cfg Config) func(string) string {
	if cfg.Getenv != nil {
		return cfg.Getenv
	}
	return os.Getenv
}

// loadDurableDescriptors opens the durable descriptor store over the meter's backend + DSN,
// reads every stored onboarding bundle, and registers each into the catalog (resolving its
// operator credential from the environment via the descriptor's Auth.KeyEnv). The store
// handle is opened for the cold-start read only and closed here — runtime serving touches
// no descriptor-store connection (the catalog is read-only after boot). freerouter reads its
// OWN product-catalog table; it stands up no metering here.
func loadDurableDescriptors(ctx context.Context, rt *metering.Runtime, register func(adapter.Onboarding, string) error, backend metering.Backend, dsn string, env func(string) string) error {
	store, err := descstore.Open(backend, dsn)
	if err != nil {
		return fmt.Errorf("gateway: open descriptor store: %w", err)
	}
	defer store.Close()

	stored, err := store.List(ctx)
	if err != nil {
		return fmt.Errorf("gateway: list stored descriptors: %w", err)
	}
	for _, onb := range stored {
		secret := ""
		if keyEnv := onb.Provider.Auth.KeyEnv; keyEnv != "" {
			secret = env(keyEnv)
		}
		if err := register(onb, secret); err != nil {
			return err
		}
	}
	return nil
}

// registerDeepInfra constructs and registers the DeepInfra adapter when its operator key is
// configured (DEEPINFRA_API_KEY, or the FORGE_DEEPINFRA_API_KEY cutover fallback). Absent the key
// the provider is NOT registered — its models 404. DeepInfra's Models() is a LIVE HTTP slurp of
// the hosted catalog (keyed GET /models), so registration needs network + the key at boot; a
// transient slurp failure is logged and SKIPPED, never fatal — a DeepInfra outage must not break
// freerouter boot. The operator credential is registered under the "deepinfra" slug so it
// materializes at egress via the seam; the declared list prices are bridged by Build's price loop.
func registerDeepInfra(ctx context.Context, cfg Config, rt *metering.Runtime, cat *catalog.Catalog) error {
	env := getenv(cfg)
	key := strings.TrimSpace(env(deepinfra.KeyEnv))
	if key == "" {
		key = strings.TrimSpace(env(deepinfra.FallbackKeyEnv))
	}
	if key == "" {
		return nil // not configured — DeepInfra models 404
	}
	a := deepinfra.New()
	if cfg.DeepInfraBaseURL != "" {
		a.BaseURL = cfg.DeepInfraBaseURL // test hook; production uses the real DeepInfra default
	}
	// The catalog slurp is a keyed GET on DeepInfra — inject the operator key into the discovery
	// ctx exactly as the router injects it at egress (the secret rides the seam, never a field).
	slurpCtx := adapter.WithProviderCredential(ctx, key)
	if err := cat.Register(slurpCtx, a); err != nil {
		// A transient DeepInfra outage must NOT break boot (spec §C): warn + continue. DeepInfra
		// stays unregistered this process (its models 404) and is retried on the next cold start.
		log.Printf("gateway: DeepInfra catalog slurp failed, skipping registration (models 404 until next boot): %v", err)
		return nil
	}
	rt.SetOperatorCredential(deepinfra.Slug, key)
	return nil
}

// registerBedrock constructs and registers the Bedrock adapter when AWS creds are configured
// (AWS_REGION set, optional BEDROCK_ROLE_ARN / BEDROCK_RELAY_ROLE_ARN). Bedrock is keyless on the
// wire (Auth.Scheme "none"): the AWS credential is the SDK client held on the adapter, not a
// bearer. The router still calls Credential(ctx,tenant,"bedrock") before egress and 502s without
// one, so a NON-EMPTY SENTINEL operator credential is registered for "bedrock"; because the scheme
// is "none" the sentinel is never presented upstream — un-bypassability is the reservation handle,
// not the string. Absent AWS creds the provider is NOT registered (its models 404). A test may
// inject a pre-built provider (fake Converse client) via cfg.BedrockProvider, bypassing the SDK.
func registerBedrock(ctx context.Context, cfg Config, rt *metering.Runtime, cat *catalog.Catalog) error {
	sentinel := "aws-sdk-chain" // non-empty; never presented upstream (Auth.Scheme "none")
	var prov adapter.Provider
	if cfg.BedrockProvider != nil {
		prov = cfg.BedrockProvider // test injection (fake Converse client, no AWS network)
	} else {
		env := getenv(cfg)
		region := strings.TrimSpace(env("AWS_REGION"))
		if region == "" {
			return nil // AWS not configured — Bedrock models 404
		}
		roleARN := strings.TrimSpace(env("BEDROCK_ROLE_ARN"))
		relayARN := strings.TrimSpace(env("BEDROCK_RELAY_ROLE_ARN"))
		// On Azure Functions the MI (AZURE_CLIENT_ID) is the only credential source: assume the
		// role via web-identity (oidc.go). Absent it, fall back to the default chain / plain
		// AssumeRole (local dev, static keys).
		oidc := strings.TrimSpace(env("AZURE_CLIENT_ID")) != ""
		a, err := bedrock.New(ctx, bedrock.Config{Region: region, RoleARN: roleARN, RelayRoleARN: relayARN, OIDC: oidc})
		if err != nil {
			return fmt.Errorf("gateway: construct bedrock adapter: %w", err)
		}
		prov = a
		if roleARN != "" {
			sentinel = roleARN // a meaningful non-empty sentinel; still never presented upstream
		}
	}
	if err := cat.Register(ctx, prov); err != nil {
		return fmt.Errorf("gateway: register bedrock: %w", err)
	}
	rt.SetOperatorCredential(bedrock.Slug, sentinel)
	return nil
}

// compiledVendor is one directly-onboarded, COMPILED first-class vendor wired into Build from
// its own KeyEnv — the same discipline as registerDeepInfra, expressed as a table row so the
// six vendors read uniformly instead of six copy-pasted blocks. newAdapter constructs the
// vendor's adapter (honoring a test-only base-URL override via cfg.vendorBaseURL); slug is the
// credential vendor at egress and keyEnv is the operator key's environment reference.
type compiledVendor struct {
	slug       string
	keyEnv     string
	newAdapter func(cfg Config) adapter.Provider
}

// compiledVendors is the table of additional first-class vendors registered from env alongside
// DeepInfra + Bedrock. Five are STATIC-discovery (together/fireworks/mistral/hyperbolic/novita):
// their Models() is an offline curated catalog, so registration does no network and cannot fail
// transiently. One is LIVE-SLURP (groq): its Models() is a keyed GET on the vendor, so its base
// URL is overridable for tests and a transient slurp failure degrades clean (logged + skipped),
// exactly like DeepInfra. A vendor absent its key is simply not in this loop's output — its
// models 404 — so breadth scales with whichever keys a self-hoster (or our instance) configures.
var compiledVendors = []compiledVendor{
	{together.Slug, together.KeyEnv, func(cfg Config) adapter.Provider {
		a := together.New()
		if u := cfg.vendorBaseURL(together.Slug); u != "" {
			a.BaseURL = u
		}
		return a
	}},
	{fireworks.Slug, fireworks.KeyEnv, func(cfg Config) adapter.Provider {
		a := fireworks.New()
		if u := cfg.vendorBaseURL(fireworks.Slug); u != "" {
			a.BaseURL = u
		}
		return a
	}},
	{mistral.Slug, mistral.KeyEnv, func(cfg Config) adapter.Provider {
		a := mistral.New()
		if u := cfg.vendorBaseURL(mistral.Slug); u != "" {
			a.BaseURL = u
		}
		return a
	}},
	{hyperbolic.Slug, hyperbolic.KeyEnv, func(cfg Config) adapter.Provider {
		a := hyperbolic.New()
		if u := cfg.vendorBaseURL(hyperbolic.Slug); u != "" {
			a.BaseURL = u
		}
		return a
	}},
	{novita.Slug, novita.KeyEnv, func(cfg Config) adapter.Provider {
		a := novita.New()
		if u := cfg.vendorBaseURL(novita.Slug); u != "" {
			a.BaseURL = u
		}
		return a
	}},
	{groq.Slug, groq.KeyEnv, func(cfg Config) adapter.Provider {
		a := groq.New()
		if u := cfg.vendorBaseURL(groq.Slug); u != "" {
			a.BaseURL = u
		}
		return a
	}},
}

// registerCompiledVendors registers each table-listed compiled vendor whose operator key is
// configured, mirroring registerDeepInfra: construct the adapter, cat.Register it (injecting the
// operator key into the discovery ctx exactly as the router injects it at egress — needed by the
// live-slurp vendor's keyed GET, harmless to the offline static ones), then re-seed the operator
// credential under the vendor slug so it materializes at egress. A vendor with no key is skipped
// (its models 404). A Register failure is logged + skipped, never fatal — a transient vendor
// outage (the live-slurp path) must not break freerouter boot; the static vendors never fail
// there. It meters nothing — the un-bypassable seam (routing.go) does.
func registerCompiledVendors(ctx context.Context, cfg Config, rt *metering.Runtime, cat *catalog.Catalog) {
	env := getenv(cfg)
	for _, v := range compiledVendors {
		key := strings.TrimSpace(env(v.keyEnv))
		if key == "" {
			continue // not configured — this vendor's models 404
		}
		a := v.newAdapter(cfg)
		// Discovery may be a keyed GET (the live-slurp vendor) — ride the secret in on the ctx,
		// the same seam the router uses at egress; the static-catalog vendors ignore it.
		slurpCtx := adapter.WithProviderCredential(ctx, key)
		if err := cat.Register(slurpCtx, a); err != nil {
			log.Printf("gateway: %s catalog registration failed, skipping (models 404 until next boot): %v", v.slug, err)
			continue
		}
		rt.SetOperatorCredential(v.slug, key)
	}
}

// vendorBaseURL returns the test-only base-URL override for a compiled vendor slug, or "" when
// none is set (production, and every static vendor). Only tests populate VendorBaseURLs.
func (c Config) vendorBaseURL(slug string) string {
	if c.VendorBaseURLs == nil {
		return ""
	}
	return strings.TrimSpace(c.VendorBaseURLs[slug])
}

// ensureOperatorRoot get-or-creates the operator root as a prepaid billing terminus (zero
// floor, zero starting balance). Get-then-create keeps boot idempotent over a durable
// backend without importing the metering library's internal account error type — any Get failure is
// treated as "absent, create it", and a create that races an existing row surfaces its own
// error. freerouter defines no account; this is a linked-store seed of the operator's own node.
func ensureOperatorRoot(ctx context.Context, rt *metering.Runtime, accountID string) error {
	if _, err := rt.Accounts.Get(ctx, accountID); err == nil {
		return nil // already present (durable restart) — leave it untouched
	}
	if err := rt.SeedBillingRoot(ctx, accountID, "sandbox", 0, 0); err != nil {
		return fmt.Errorf("gateway: seed operator root %q: %w", accountID, err)
	}
	return nil
}
