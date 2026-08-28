package onboardsvc

// DESCRIPTOR-ACCEPT onboarding (freerouter-2d6): the out-of-product, agent-driven
// catalog-expansion path. An EXTERNAL agent (the operator's off-platform Claude) generates a
// COMPLETE adapter.Onboarding bundle — the vendor's OpenAI-compatible surface as DATA, with
// REAL pricing — and submits it DIRECTLY to the running API. freerouter does NOT generate the
// descriptor server-side (no server-side Claude spend, the runtime-Claude path stays severed);
// it ACCEPTS the submitted descriptor and runs it through the SAME go-live machinery the
// generator path fed: onboarding.ValidateRaw -> onboarding.Gate (structural Validate + live
// Probe + a REAL seam-metering proof) -> descstore.Put (durable, owner-attributed) ->
// catalog.Register (hot, no restart).
//
// This is the faithful realization of the operator's original vision (design 0.3, the
// "Claude-driven-externally" onboarding): the agent IS the generator, externally — the running
// instance only validates, live-probes, proves un-bypassable metering, and hot-registers.
//
// The un-bypassable-metering invariant is NON-NEGOTIABLE and unchanged: a descriptor only goes
// live AFTER SeamProof shows a real metered round-trip debited the ledger (onboarding.Gate does
// this). A vendor that cannot be metered is rejected, nothing persisted. On top of the shared
// gate this path additionally enforces the NEVER-BILL-0 rule: the submitted model pricing must
// be present and non-zero, so an accepted descriptor can never route a silently-free model.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/onboarding"
	"github.com/3dl-dev/freerouter/internal/peer/contract"
)

// DescriptorSubmission is the body of the descriptor-accept endpoint. Descriptor is the
// COMPLETE adapter.Onboarding bundle the external agent generated off-platform (or, for a
// federated peer, internal/peer/ad.go's adaptation of a signed nostr ad), carried as raw JSON
// so onboarding.ValidateRaw can scan the exact bytes for an injected metering/tenant key
// (which unmarshalling into the typed struct would silently drop). Secret is the
// provider-submitted vendor credential — used ONLY for the live probe + the seam credential
// registration, NEVER persisted (only Auth.KeyEnv, a reference, is) and NEVER echoed back.
// Alias of internal/peer/contract.DescriptorSubmission — see service.go's Stage alias comment
// (freerouter-reg import-cycle break) for why.
type DescriptorSubmission = contract.DescriptorSubmission

// AcceptDescriptor runs the descriptor-accept go-live flow: validate the SUBMITTED descriptor
// (structural + raw metering-leak scan + never-bill-0 pricing) -> gate it against the vendor's
// real endpoint AND the production meter (live probe + un-bypassable seam-metering proof) ->
// persist it durably, attributed to the submitting provider tenant -> hot-register it into the
// live catalog so the vendor routes in THIS process with no restart. Nothing is persisted or
// registered unless the gate passed. A non-nil error names the stage and the specific reason.
//
// ownerTenant is the submitting provider tenant's metering-library account id (the RequireProvider
// gate resolved it); it is recorded as the descriptor's owner for the two-sided-supply accrual.
func (s *Service) AcceptDescriptor(ctx context.Context, ownerTenant string, sub DescriptorSubmission) (Result, error) {
	// (1) Validate the SUBMITTED bytes: ValidateRaw scans the raw JSON for an injected
	// metering/tenant key, then unmarshals and runs the full structural validation. This is the
	// same gate the generator path's descriptor is held to — applied directly to what the agent
	// submitted, with no server-side generation in between.
	onb, err := onboarding.ValidateRaw(sub.Descriptor)
	if err != nil {
		return Result{Stage: StageGate}, fmt.Errorf("onboardsvc: submitted descriptor rejected: %w", err)
	}
	if len(onb.Models) == 0 {
		return Result{Stage: StageGate, Onboarding: onb}, errors.New("onboardsvc: submitted descriptor lists no models — nothing to route")
	}
	// (2) NEVER-BILL-0: the submitter supplies REAL pricing; a model priced 0/absent would route
	// a silently-free model. Reject it here (Validate enforces shape, this enforces non-zero).
	if err := requireRealPricing(onb.Models); err != nil {
		return Result{Stage: StageGate, Onboarding: onb}, err
	}
	vendor := onb.Provider.Slug
	modelID := onb.Models[0].ID

	// (3) Stage the meter for the seam proof: register the provider-submitted credential under the
	// vendor slug (so the seam's Credential(vendor) resolves at egress) and price the probe model
	// (so EstimateMicro/Settle have a rate). The secret enters the seam's custody here, out of
	// band — it is never sent to any generator (there is none on this path).
	if s.Stager != nil {
		s.Stager.StageProbe(vendor, sub.Secret, modelID, onb.Models[0].Pricing)
	}

	// (4) Gate: structural Validate (again, defense in depth) -> live Probe against the vendor's
	// REAL base_url -> a REAL seam-metering proof that one metered round-trip debits the ledger
	// un-bypassably. Nothing goes live on failure; the specific reason is returned to fix + retry.
	prep, srep, err := onboarding.Gate(ctx, s.Meter, onb, sub.Secret, s.ProbeBearer, vendor, modelID, s.HTTP)
	if err != nil {
		return Result{Stage: StageGate, Onboarding: onb, Probe: prep, Seam: srep}, fmt.Errorf("onboardsvc: go-live gate rejected submitted descriptor: %w", err)
	}

	// (5) Persist live — durable, so the vendor survives to the next cold start (zero compile).
	if err := s.Store.Put(ctx, onb); err != nil {
		return Result{Stage: StagePersist, Onboarding: onb, Probe: prep, Seam: srep}, fmt.Errorf("onboardsvc: persist gated descriptor: %w", err)
	}
	// (5b) Owner-attribute the persisted descriptor to the submitting provider tenant — the
	// product-catalog link the supply-side earning accrual reads (two-sided-supply §3.1). Recorded
	// AFTER the durable Put (SetOwner requires the row to exist). A blank ownerTenant leaves the
	// descriptor unowned (no attribution requested); a non-blank one that fails is surfaced.
	if ownerTenant != "" {
		if err := s.Store.SetOwner(ctx, vendor, ownerTenant); err != nil {
			return Result{Stage: StagePersist, Onboarding: onb, Probe: prep, Seam: srep}, fmt.Errorf("onboardsvc: attribute descriptor owner: %w", err)
		}
	}

	// (6) Hot-register into the LIVE catalog so the vendor is Route()-able in THIS process with no
	// restart. Same "descriptor becomes a Provider" step the cold-start durable load performs,
	// run live — buildProvider (service.go) picks internal/adapter/peer.Adapter for a federated
	// peer's descriptor (vendor slug "peer:<pubkey>") and generic.FromOnboarding for every other
	// vendor. It runs AFTER the durable Put: even if this live register fails the vendor is not
	// lost — it becomes routable at the next cold start. We surface the failure but the persisted
	// state stands.
	if s.Live != nil {
		if err := s.Live.Register(ctx, s.buildProvider(onb)); err != nil {
			return Result{Stage: StageLive, Onboarding: onb, Probe: prep, Seam: srep},
				fmt.Errorf("onboardsvc: hot-register gated descriptor (persisted, routable next cold start): %w", err)
		}
	}

	return Result{Stage: StageLive, Onboarding: onb, Probe: prep, Seam: srep}, nil
}

// requireRealPricing enforces the NEVER-BILL-0 rule on a submitted model list: every model's
// prompt AND completion price must be present and strictly positive. A "0", "", or unparseable
// price would meter to a zero rate (catalog.perTokenToPerMTok), silently billing nothing — which
// this path forbids for a runtime-accepted vendor. freerouter computes no price; it only asserts
// the submitter DECLARED a real one before the vendor can route.
func requireRealPricing(models []adapter.Model) error {
	for i, m := range models {
		if err := requirePositivePrice(i, "prompt", m.Pricing.Prompt); err != nil {
			return err
		}
		if err := requirePositivePrice(i, "completion", m.Pricing.Completion); err != nil {
			return err
		}
	}
	return nil
}

// requirePositivePrice rejects a per-token price that is missing, unparseable, or <= 0.
func requirePositivePrice(idx int, dim, raw string) error {
	if raw == "" {
		return fmt.Errorf("onboardsvc: models[%d].pricing.%s is required and must be non-zero (never-bill-0)", idx, dim)
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return fmt.Errorf("onboardsvc: models[%d].pricing.%s %q is not a numeric price", idx, dim, raw)
	}
	if v <= 0 {
		return fmt.Errorf("onboardsvc: models[%d].pricing.%s is %q — must be non-zero (never-bill-0)", idx, dim, raw)
	}
	return nil
}

// DescriptorHandler is the stateless HTTP endpoint for the descriptor-accept path (mount at
// POST /api/v1/providers/onboard/descriptor, behind RequireProvider). It decodes a
// DescriptorSubmission, resolves the submitting provider tenant via owner (the gateway supplies a
// closure reading the RequireProvider-set tenant off the request context), runs AcceptDescriptor,
// and maps the outcome to the same oracle-shaped JSON envelope Onboard uses: 201 live, 422 gate
// rejection (fix + retry), 500 persist failure, 400 malformed body. There is NO 502 path here —
// no upstream generator is ever called (the agent IS the generator, externally).
func (s *Service) DescriptorHandler(owner func(*http.Request) (string, bool)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var sub DescriptorSubmission
		if err := json.NewDecoder(r.Body).Decode(&sub); err != nil {
			writeJSON(w, http.StatusBadRequest, OnboardResponse{OK: false, Stage: "request", Reason: "invalid descriptor onboard body"})
			return
		}
		if len(sub.Descriptor) == 0 {
			writeJSON(w, http.StatusBadRequest, OnboardResponse{OK: false, Stage: "request", Reason: "descriptor is required (a complete adapter.Onboarding bundle)"})
			return
		}
		ownerTenant := ""
		if owner != nil {
			ownerTenant, _ = owner(r)
		}
		res, err := s.AcceptDescriptor(r.Context(), ownerTenant, sub)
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
