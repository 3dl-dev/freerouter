package core

// accrual.go is freerouter's SUPPLY-SIDE earning leg (two-sided-supply §3.2 leg 3): on each
// consumer chat SETTLE, the provider that OWNS the routed vendor's descriptor earns a share of
// the settled cost, credited to that provider's metering-library tenant through the meter seam's
// existing balance-add. Product code reimplements NO metering and stands up no earning ledger — the
// provider's growing metering-library sub-wallet balance IS the accrual, and the split is pure
// arithmetic over the meter's OWN settled cost.
//
// MONEY INVARIANT: the consumer is always debited the FULL settled cost (that debit is the
// meter's, at Settle). Accrual runs only AFTER a settle succeeds, so a failed settle can never
// leave a phantom provider credit. The operator keeps the spread; the provider gets the rest;
// operator_cut + provider_share == settled_cost EXACTLY (integer µUSD, no lost micros).
//
// DISBURSEMENT (turning a provider's accrued balance into a real external payout) is a
// separate, operator-reserved rail (0.4) and is NOT built here — this is accrual only.

import (
	"context"
	"math"

	frmeter "github.com/3dl-dev/freerouter/internal/meter"
)

// DefaultOperatorSpread is the operator's cut of a settled chat when Config.OperatorSpread is
// unset or out of range: the operator keeps 20%, the provider earns 80% of the settled cost.
const DefaultOperatorSpread = 0.20

// OwnerLookup resolves the PROVIDER tenant that owns a vendor's descriptor — freerouter's own
// product-catalog ownership metadata (descstore.OwnerOf), NOT metering-library tenancy. ok is false when
// the vendor has no owner set (an operator-seeded vendor); a missing descriptor is an error.
type OwnerLookup interface {
	OwnerOf(ctx context.Context, vendor string) (ownerTenant string, ok bool, err error)
}

// accrueProviderEarning credits the provider that owns the routed vendor a share of the just-
// settled cost, when accrual is enabled. It is BEST-EFFORT and side-effect-only: the consumer
// has already paid (the settle debited the full cost), so a lookup or credit failure here never
// fails the consumer request — it simply leaves the operator holding the share for that chat.
// It is called ONLY after a successful settle, so it can never credit against an unsettled cost.
//
// Behavior by flag/owner:
//   - flag off (or no Owners / no Provisioner) → nothing accrues.
//   - vendor owned by a provider tenant → that tenant is credited settled_cost − operator_cut.
//   - vendor with no owner (operator-seeded), or a lookup miss/error → nothing accrues; the
//     operator keeps the full settled cost (documented: nil/operator-owned accrues nothing).
func (cfg *Config) accrueProviderEarning(vendor string, settled frmeter.SettledUsage) {
	if !cfg.ProviderAccrual || cfg.Owners == nil || cfg.Provisioner == nil {
		return
	}
	if settled.CostMicro <= 0 {
		return // nothing settled (e.g. zero-custody BYOK with no marketplace cost) → nothing to split
	}
	// Use a background context: the credit is an internal ledger write that must land even if
	// the consumer's request context was cancelled after settle (client disconnect).
	ctx := context.Background()
	owner, ok, err := cfg.Owners.OwnerOf(ctx, vendor)
	if err != nil || !ok || owner == "" {
		return // operator-seeded vendor / no owner / lookup miss → operator keeps the full cost
	}
	share := providerShareMicro(settled.CostMicro, cfg.operatorSpread())
	if share <= 0 {
		return
	}
	// Best-effort: on a credit error the operator retains the share; no phantom credit, and the
	// consumer request is unaffected (it already settled). freerouter surfaces no earning ledger.
	_ = cfg.Provisioner.AccrueProviderEarning(ctx, owner, share)
}

// operatorSpread is the effective operator cut, clamped to (0,1) with a default fallback. A
// zero or out-of-range configured value is treated as unset — freerouter never lets a
// misconfigured spread silently zero out the operator or the provider.
func (cfg *Config) operatorSpread() float64 {
	s := cfg.OperatorSpread
	if s <= 0 || s >= 1 {
		return DefaultOperatorSpread
	}
	return s
}

// providerShareMicro splits a settled cost (µUSD) into the provider's share, computing the
// operator cut by rounding and taking the provider's share as the EXACT remainder — so
// operator_cut + provider_share == costMicro with no micro lost to rounding, keeping the
// consumer debit and the two credits consistent to the µUSD.
func providerShareMicro(costMicro int64, spread float64) int64 {
	operatorCut := int64(math.Round(float64(costMicro) * spread))
	if operatorCut < 0 {
		operatorCut = 0
	}
	if operatorCut > costMicro {
		operatorCut = costMicro
	}
	return costMicro - operatorCut
}
