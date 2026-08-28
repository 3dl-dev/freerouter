// Package onboardsvc is freerouter's RUNTIME PROVIDER-ONBOARDING SERVICE — the
// differentiated supply-side feature (docs/design/two-sided-supply.md §2): a provider
// self-serves onto the marketplace by submitting its OpenAI-compatible API surface, and
// freerouter drives Claude EXTERNALLY to write a descriptor for it. The provider deploys
// nothing and freerouter compiles nothing — a validated descriptor is stored live and is
// routable at the next cold start (contract C-12, runtime).
//
// THE FLOW (stateless, serverless-friendly, OUT of the metered request path):
//
//  1. GENERATE — a DescriptorGenerator (the Claude API in production: structured output =
//     the adapter.ProviderDescriptor schema, web_fetch on the submitted docs URL) turns the
//     provider's surface into an adapter.Onboarding bundle. Claude NEVER receives the
//     provider secret — GenerateInput carries only the key_env REFERENCE and the auth scheme
//     (invariant S-4); the secret is held here, for the live gate only.
//  2. GATE — the generated descriptor is NOT trusted until it passes onboarding.Gate:
//     structural Validate -> live Probe against the provider's real base_url -> a REAL
//     seam-metering proof driving one metered round-trip through freerouter's production
//     meter seam. Nothing goes live on failure; the specific reason is returned to the
//     provider to fix and retry (the automated analogue of the human skill's `go test`).
//  3. PERSIST — only a gated descriptor is written to the durable descstore, making the
//     vendor routable with ZERO compilation.
//
// BOUNDARY (product code is not the meter): this service stands up no metering, ledger, or
// tenant model. The gate's metering proof drives the in-repo metering library's reserve->settle->record
// spine through the meter seam (internal/meter), reusing it, reimplementing nothing. The
// generated descriptor is structurally a PURE TRANSLATOR — the schema has no cost/tenant/
// balance/byok field to emit (schema.go; onboarding.Validate re-asserts at the gate).
package onboardsvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/adapter/generic"
	peeradapter "github.com/3dl-dev/freerouter/internal/adapter/peer"
	"github.com/3dl-dev/freerouter/internal/descstore"
	frmeter "github.com/3dl-dev/freerouter/internal/meter"
	"github.com/3dl-dev/freerouter/internal/onboarding"
	"github.com/3dl-dev/freerouter/internal/peer/contract"
)

// LiveCatalog is the LIVE, in-process routing catalog a gated descriptor is hot-registered
// into on onboard success, so a runtime-onboarded vendor is Route()-able in the SAME process
// with NO restart (freerouter-9b6, the "self-serve" claim). It is exactly *catalog.Catalog's
// Register method; the interface keeps this package free of the catalog import and mirrors the
// cold-start register step (gateway.loadDurableDescriptors) as a live product path. The
// implementation must be safe for post-boot registration (catalog.Catalog is).
type LiveCatalog interface {
	Register(ctx context.Context, p adapter.Provider) error
}

// GenerateInput is the untrusted provider surface handed to a DescriptorGenerator. It
// deliberately carries NO secret field — only the env-var REFERENCE (KeyEnv) and the auth
// scheme — so a generator (Claude) STRUCTURALLY cannot receive the provider's key
// (invariant S-4). The DocsURL is placed in the generation prompt so the web-fetch server
// tool can read the provider's published API docs.
type GenerateInput struct {
	DocsURL    string          // link to the provider's published API docs (fetched by the generator)
	BaseURL    string          // the OpenAI-compatible root the descriptor will target
	Scheme     string          // bearer | header | query | none
	HeaderName string          // when Scheme == "header"
	QueryParam string          // when Scheme == "query"
	KeyEnv     string          // env-var NAME the operator key is read from — never the key itself
	Streaming  string          // sse | none, if the provider stated it
	Sample     string          // an optional pasted sample request/response
	Models     []adapter.Model // optional inline models for static discovery (provider-entered)
}

// DescriptorGenerator turns a provider's submitted API surface into a normalized
// adapter.Onboarding bundle. In production this is the Claude API (structured output over the
// ProviderDescriptor schema + web_fetch on the docs URL); in tests it is a fake returning a
// realistic descriptor so the plumbing + gate + routing are always exercised. It NEVER
// receives the provider secret (GenerateInput has no secret field). A generator that produces
// raw model JSON (Claude) MUST scan+parse it through onboarding.ValidateRaw before returning,
// so an injected metering/tenant key that json.Unmarshal would silently drop is still caught.
type DescriptorGenerator interface {
	Generate(ctx context.Context, in GenerateInput) (adapter.Onboarding, error)
}

// GateStager stages the linked meter so a candidate descriptor's seam-metering proof can run:
// it registers the provider-submitted credential under the candidate's vendor slug (so the
// seam's Credential(vendor) resolves at egress) and prices the probe model against the meter
// (so EstimateMicro/Settle have a rate). In production it is backed by *metering.Runtime
// (SetOperatorCredential + SetPrice); in the always-green test the metertest fixture already
// pre-stages both, so a nil Stager means "the meter is already staged for this vendor/model".
type GateStager interface {
	StageProbe(vendor, secret, modelID string, listPrice adapter.Pricing)
}

// Submission is the provider's onboarding request body. Secret is the provider-submitted
// credential used ONLY for the live probe + the seam credential registration; it is never
// sent to the generator (Claude) and never echoed back. Everything else describes the
// OpenAI-compatible surface the generator turns into a descriptor.
type Submission struct {
	DocsURL    string          `json:"docs_url"`
	BaseURL    string          `json:"base_url"`
	Scheme     string          `json:"scheme"`
	HeaderName string          `json:"header_name,omitempty"`
	QueryParam string          `json:"query_param,omitempty"`
	KeyEnv     string          `json:"key_env,omitempty"`
	Streaming  string          `json:"streaming,omitempty"`
	Sample     string          `json:"sample,omitempty"`
	Models     []adapter.Model `json:"models,omitempty"`
	// Secret is the provider's credential for the LIVE probe + seam registration. NEVER sent
	// to the generator, NEVER persisted (only Auth.KeyEnv, a reference, is), NEVER echoed.
	Secret string `json:"secret,omitempty"`
}

// generateInput projects a Submission to the secret-free view the generator sees.
func (s Submission) generateInput() GenerateInput {
	return GenerateInput{
		DocsURL:    s.DocsURL,
		BaseURL:    s.BaseURL,
		Scheme:     s.Scheme,
		HeaderName: s.HeaderName,
		QueryParam: s.QueryParam,
		KeyEnv:     s.KeyEnv,
		Streaming:  s.Streaming,
		Sample:     s.Sample,
		Models:     s.Models,
	}
}

// Stage marks how far an onboarding attempt got — for a precise pass/fail to the provider and
// for mapping to an HTTP status. Alias of internal/peer/contract.Stage (freerouter-reg): the
// descriptor-accept SIGNATURE types moved to a neutral package so internal/peer can depend on
// them without importing onboardsvc (see contract.go's doc comment for the full cycle story).
// This alias keeps onboardsvc.Stage/onboardsvc.StageGate etc. valid for every existing caller
// (cmd/vendorgen, internal/gateway, internal/conformance) — onboardsvc.Stage IS contract.Stage,
// not a converted copy.
type Stage = contract.Stage

const (
	StageGenerate = contract.StageGenerate // the generator (Claude) failed to produce a descriptor
	StageGate     = contract.StageGate     // Validate / live probe / seam-metering proof rejected it
	StagePersist  = contract.StagePersist  // gated OK but the durable write failed
	StageLive     = contract.StageLive     // passed the gate and is now stored routable
)

// Result is the outcome of one onboarding attempt. Alias of internal/peer/contract.Result —
// see the Stage alias comment above for why.
type Result = contract.Result

// Service is the runtime onboarding service. It is stateless: every Onboard call re-runs
// generate -> gate -> persist with no server-side session, so it fits the same scale-to-zero
// host as the gateway (contract CONTRACT-SLESS-2).
type Service struct {
	// Generator turns a submission into a descriptor (Claude in prod; a fake in tests).
	Generator DescriptorGenerator
	// Meter is freerouter's production seam — the gate's metering proof drives the in-repo
	// metering library's reserve->settle->record spine through it. This service reimplements no metering.
	Meter frmeter.Meter
	// Store is the durable descriptor catalog a gated descriptor is written to (routable at the
	// next cold start, zero compile).
	Store descstore.Store
	// Live, when set, is the in-process routing catalog the gateway is serving. On onboard
	// success (gate passed + Store.Put), the gated descriptor is wrapped in the ONE generic
	// adapter and hot-registered here, so the vendor is Route()-able IMMEDIATELY — no restart
	// (freerouter-9b6). Nil in unit tests that only assert persistence; wired to the gateway's
	// live *catalog.Catalog in production (internal/gateway).
	Live LiveCatalog
	// Stager registers the probe credential + prices the model before the seam proof. Optional:
	// nil means the meter is already staged for the candidate vendor/model (the test fixture).
	Stager GateStager
	// ProbeBearer resolves to the funded probe tenant the seam-metering proof settles its one
	// round-trip against. The proof is onboarding cost-of-doing-business, out of the metered
	// consumer path.
	ProbeBearer string
	// HTTP is the client used for the live probe + seam-proof egress to the provider. Nil uses
	// http.DefaultClient.
	HTTP *http.Client
}

// Onboard runs the full runtime flow: generate the descriptor (Claude never sees the secret),
// gate it against the provider's real endpoint + the production meter, and — only on pass —
// persist it live. A non-nil error names the stage and the specific reason; nothing is stored
// unless the gate passed.
func (s *Service) Onboard(ctx context.Context, sub Submission) (Result, error) {
	// (1) Generate — the secret is excluded from what the generator sees (S-4).
	onb, err := s.Generator.Generate(ctx, sub.generateInput())
	if err != nil {
		return Result{Stage: StageGenerate}, fmt.Errorf("onboardsvc: generate descriptor: %w", err)
	}
	if len(onb.Models) == 0 {
		return Result{Stage: StageGenerate}, errors.New("onboardsvc: generated descriptor lists no models — nothing to route")
	}
	vendor := onb.Provider.Slug
	modelID := onb.Models[0].ID

	// (2) Stage the meter for the seam proof: register the provider's credential under the
	// vendor slug and price the probe model. The secret is registered to the seam's custody
	// here, out-of-band — it never rode through the generator.
	if s.Stager != nil {
		s.Stager.StageProbe(vendor, sub.Secret, modelID, onb.Models[0].Pricing)
	}

	// (3) Gate: structural Validate -> live Probe -> seam-metering proof. probeCred is the
	// provider-submitted secret for the live probe; the seam proof resolves its OWN credential
	// through meter.Credential (custody stays the seam's).
	prep, srep, err := onboarding.Gate(ctx, s.Meter, onb, sub.Secret, s.ProbeBearer, vendor, modelID, s.HTTP)
	if err != nil {
		return Result{Stage: StageGate, Onboarding: onb, Probe: prep, Seam: srep}, fmt.Errorf("onboardsvc: go-live gate rejected descriptor: %w", err)
	}

	// (4) Persist live — durable, so the vendor survives to the next cold start (zero compile).
	if err := s.Store.Put(ctx, onb); err != nil {
		return Result{Stage: StagePersist, Onboarding: onb, Probe: prep, Seam: srep}, fmt.Errorf("onboardsvc: persist gated descriptor: %w", err)
	}

	// (5) Hot-register into the LIVE catalog so the vendor is Route()-able in THIS process with
	// no restart (freerouter-9b6). This is the same "descriptor becomes a Provider" step the
	// cold-start durable load performs (generic.FromOnboarding -> catalog.Register), run live.
	// It runs AFTER the durable Put: the descriptor is already persisted, so even if this live
	// register fails the vendor is not lost — it becomes routable at the next cold start. We
	// surface the failure (the self-serve promise was not fully met this process) but the
	// persisted state stands.
	if s.Live != nil {
		if err := s.Live.Register(ctx, s.buildProvider(onb)); err != nil {
			return Result{Stage: StageLive, Onboarding: onb, Probe: prep, Seam: srep},
				fmt.Errorf("onboardsvc: hot-register gated descriptor (persisted, routable next cold start): %w", err)
		}
	}

	return Result{Stage: StageLive, Onboarding: onb, Probe: prep, Seam: srep}, nil
}

// peerVendorPrefix is the federated-peer catalog-entry vendor convention
// (internal/peer.VendorSlug: "peer:<pubkey>"). onboardsvc cannot import internal/peer here to
// call VendorSlug/an equivalent check directly without pulling in more than this decision needs
// (internal/adapter/peer, which onboardsvc DOES import for buildProvider below, already reaches
// internal/peer transitively — but keeping this check a local literal, mirroring
// internal/catalog/resolve.go's identical duplication, keeps the two independent and avoids
// coupling this file's vendor-detection to internal/peer's public surface). Keep in lockstep
// with internal/peer.VendorSlug if that convention changes.
const peerVendorPrefix = "peer:"

// buildProvider wraps a gated, persisted descriptor into the adapter.Provider that gets
// hot-registered into the live catalog. A federated peer's descriptor (vendor slug
// "peer:<pubkey>", produced by internal/peer/ad.go's ToDescriptorSubmission) becomes an
// internal/adapter/peer.Adapter — the settlement-carrying peer shim — so a discovered peer
// actually routes through per-chunk settlement (freerouter-reg). Every other descriptor
// (operator-onboarded vendors, both the generator path and the HTTP descriptor-accept path)
// becomes the ONE generic adapter, unchanged.
func (s *Service) buildProvider(onb adapter.Onboarding) adapter.Provider {
	if strings.HasPrefix(onb.Provider.Slug, peerVendorPrefix) {
		return peeradapter.New(onb.Provider, onb.Models, s.HTTP)
	}
	return generic.FromOnboarding(onb, s.HTTP)
}

// OnboardResponse is the JSON body the endpoint returns. It never carries the submitted
// secret. On success it echoes the listed slug + model ids and the probe findings so the
// provider sees exactly how their vendor was proved; on failure it carries the stage + reason.
type OnboardResponse struct {
	OK     bool     `json:"ok"`
	Stage  string   `json:"stage"`
	Slug   string   `json:"slug,omitempty"`
	Models []string `json:"models,omitempty"`
	Reason string   `json:"reason,omitempty"`
	// ChatOK/StreamOK/RelayedUsage echo the live-probe conformance findings.
	ChatOK       bool `json:"chat_ok,omitempty"`
	StreamOK     bool `json:"stream_ok,omitempty"`
	RelayedUsage bool `json:"relayed_usage,omitempty"`
}

// Handler is the stateless HTTP endpoint (mount at POST /api/v1/providers/onboard). It decodes
// a Submission, runs Onboard, and maps the outcome to an oracle-shaped JSON response: 201 when
// the vendor went live, 422 when the gate rejected it (the provider must fix + retry), 502 when
// the generator (Claude) failed, 500 on a persist failure, 400 on a malformed body.
func (s *Service) Handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var sub Submission
		if err := json.NewDecoder(r.Body).Decode(&sub); err != nil {
			writeJSON(w, http.StatusBadRequest, OnboardResponse{OK: false, Stage: "request", Reason: "invalid onboard body"})
			return
		}
		res, err := s.Onboard(r.Context(), sub)
		if err != nil {
			writeJSON(w, statusForStage(res.Stage), OnboardResponse{
				OK: false, Stage: string(res.Stage), Reason: err.Error(),
				Slug: res.Onboarding.Provider.Slug,
			})
			return
		}
		writeJSON(w, http.StatusCreated, OnboardResponse{
			OK: true, Stage: string(res.Stage),
			Slug:         res.Onboarding.Provider.Slug,
			Models:       modelIDs(res.Onboarding.Models),
			ChatOK:       res.Probe.ChatOK,
			StreamOK:     res.Probe.StreamOK,
			RelayedUsage: res.Probe.RelayedUsage,
		})
	}
}

// statusForStage maps a failure stage to its HTTP status.
func statusForStage(st Stage) int {
	switch st {
	case StageGenerate:
		return http.StatusBadGateway // the upstream generator (Claude) could not produce a descriptor
	case StageGate:
		return http.StatusUnprocessableEntity // the descriptor did not pass go-live; fix + retry
	case StagePersist:
		return http.StatusInternalServerError
	default:
		return http.StatusInternalServerError
	}
}

func modelIDs(models []adapter.Model) []string {
	ids := make([]string, 0, len(models))
	for _, m := range models {
		ids = append(ids, m.ID)
	}
	return ids
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
