package peer

// ledger.go wires internal/peer's ALREADY-BUILT voucher settlement mechanics
// (freerouter-971, settlement.go/voucher.go) to freerouter's EXISTING metering seam
// (internal/meter) — freerouter-c40. Per docs/design/federation-settlement.md R2 +
// §9: "Model the peer-buyer as a normal pre-funded tenant... the internal ledger
// keeps its unchanged one-Reserve/one-Settle cadence" and "Metering ledger = local
// settlement record — extended with a 'peer' counterparty... opaque and
// domain-neutral (billingAccountID, amountMicro, reference)". ZERO lines are added to
// metering/: every call below is a plain Reserve/Settle/AccrueProviderEarning through
// the seam, exactly as internal/core/routing.go and accrual.go already call them —
// this file only supplies the PEER-SPECIFIC values (the vendor tag, the settlement
// price) that make those unchanged primitives applicable to a voucher redemption.
//
// Two ledger legs, both driven at REAL on-chain redemption events (StreamSettler's
// forceRedeemLocked + the final redeem in Close, via the BuyerLedger/SellerLedger
// hooks) — the moment value ACTUALLY clears, not when a voucher is merely signed:
//
//   - Buyer leg (DebitBuyerPeerSpend): the redeemed amount is a spend against the
//     buyer's own pre-funded metering tenant — ONE Reserve immediately followed by
//     ONE Settle, the SAME cadence internal/core/routing.go uses per HTTP request,
//     applied here once per redemption event instead of once per request.
//   - Seller leg (CreditSellerPeerEarning): the SAME amount credits the seller
//     operator's own accrued-earning sub-wallet via Provisioner.AccrueProviderEarning
//     — the identical primitive internal/core/accrual.go uses for a local provider's
//     settled share.
//
// The vendor tag is VendorSlug(sellerPubkey) — the SAME "peer:<pubkey>" convention
// ad.go and internal/catalog already use (internal/catalog/resolve.go's
// peerVendorPrefix) — kept entirely product-side; metering/ only ever sees it as an
// opaque pricing-key string, never a type.

import (
	"context"
	"fmt"

	"github.com/3dl-dev/freerouter/metering"

	frmeter "github.com/3dl-dev/freerouter/internal/meter"
)

// PeerSettlementModelID is the synthetic catalog-model id the buyer-leg debit settles
// against, paired with vendor=peer:<pubkey> as the composite pricing key
// (SettlementPriceKey). It never serves a real completion — it exists only so
// DebitBuyerPeerSpend can drive the UNCHANGED Reserve/Settle seam with a registered
// price.
const PeerSettlementModelID = "voucher-settlement"

// settlementPriceKeySep matches metering's own composite pricing-key separator
// (metering/meter.go's unexported priceKeySep, documented there as "Usage.Vendor + a
// separator + Usage.ModelID"). Duplicated here as a plain string rather than
// imported: it is unexported, and correctly so — the separator is metering's own
// opaque-key convention, not a type product code should depend on.
const settlementPriceKeySep = "|"

// SettlementPriceKey is the composite pricing key DebitBuyerPeerSpend settles against
// for a given seller peer. A caller registers PriceForSettlement under this key
// (Runtime.SetPrice / Dev.SetPrice / any PriceSource.Set) exactly once, the same way
// any catalog vendor's price is registered — there is no new metering primitive.
func SettlementPriceKey(sellerPubkeyHex string) string {
	return VendorSlug(sellerPubkeyHex) + settlementPriceKeySep + PeerSettlementModelID
}

// PriceForSettlement is the Price a caller registers for SettlementPriceKey so
// DebitBuyerPeerSpend can settle an EXACT µUSD amount through the seam's
// token-priced Settle: OutputPerMTok = 1.0 ($1 per MILLION tokens = $0.000001/token =
// 1 µUSD/token), so passing OutputTokens = amountMicro settles to amountMicro
// exactly. This is the existing Price shape (metering.Price / frmeter.Price alias)
// used the way any vendor price already is — no new metering primitive.
var PriceForSettlement = metering.Price{OutputPerMTok: 1.0}

// DebitBuyerPeerSpend models ONE real on-chain voucher redemption as a debit against
// the buyer's own pre-funded metering tenant, through the seam's UNCHANGED
// one-Reserve/one-Settle cadence (docs/design/federation-settlement.md R2).
// sellerPubkeyHex names the opaque peer counterparty (vendor=peer:<pubkey>); metering/
// never sees it as anything but a pricing-key string. amountMicro is the exact
// base-unit value the just-redeemed voucher cleared (USDC's 6 decimals are already
// µUSD-equivalent 1:1 for a dollar-pegged stablecoin) and must be positive. The
// caller must have already registered PriceForSettlement under
// SettlementPriceKey(sellerPubkeyHex) — exactly once, like any vendor price — or
// Settle fails with ErrNotFound (mapped 404), refunding both holds untouched.
func DebitBuyerPeerSpend(ctx context.Context, meter frmeter.Meter, buyer frmeter.TenantRef, sellerPubkeyHex string, amountMicro int64) (frmeter.SettledUsage, error) {
	if amountMicro <= 0 {
		return frmeter.SettledUsage{}, fmt.Errorf("peer: buyer peer-spend debit amount must be positive, got %d", amountMicro)
	}
	res, err := meter.Reserve(ctx, buyer, amountMicro)
	if err != nil {
		return frmeter.SettledUsage{}, fmt.Errorf("peer: reserve buyer peer-spend: %w", err)
	}
	settled, err := meter.Settle(ctx, res, frmeter.Usage{
		OutputTokens: int(amountMicro),
		ModelID:      PeerSettlementModelID,
		Vendor:       VendorSlug(sellerPubkeyHex),
	})
	if err != nil {
		return frmeter.SettledUsage{}, fmt.Errorf("peer: settle buyer peer-spend: %w", err)
	}
	return settled, nil
}

// CreditSellerPeerEarning models the SAME redemption event as a credit into the
// seller INSTANCE's own accrued-earning sub-wallet, via the EXISTING
// Provisioner.AccrueProviderEarning primitive — internal/core/accrual.go uses the
// identical call for a local provider's settled share; here the "provider" is the
// seller operator's own federation-earnings account. buyerPubkeyHex is carried only
// for a caller's own log/reference — AccrueProviderEarning itself takes no reference
// (accrual is non-idempotent by design: each redemption accrues its own share, the
// same posture accrual.go documents for a local provider's per-request share).
func CreditSellerPeerEarning(ctx context.Context, provisioner frmeter.Provisioner, sellerEarningAccountID, buyerPubkeyHex string, amountMicro int64) error {
	if amountMicro <= 0 {
		return fmt.Errorf("peer: seller peer-earning credit amount must be positive, got %d", amountMicro)
	}
	if sellerEarningAccountID == "" {
		return fmt.Errorf("peer: seller peer-earning credit needs a seller account id")
	}
	if err := provisioner.AccrueProviderEarning(ctx, sellerEarningAccountID, amountMicro); err != nil {
		return fmt.Errorf("peer: accrue seller peer-earning from %s: %w", VendorSlug(buyerPubkeyHex), err)
	}
	return nil
}
