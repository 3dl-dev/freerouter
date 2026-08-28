package peer

// GROUND SOURCE (real linked in-memory metering.Runtime on BOTH sides, nothing mocked
// at the meter boundary): freerouter-c40's ledger integration for federated peer
// settlement. Two INDEPENDENT metering.Runtime instances stand in for the buyer's own
// instance and the seller's own instance — exactly as two real freerouter deployments
// would each run their own metering — wired to a REAL StreamSettler driving REAL
// EIP-712 voucher signing (voucher.go) over a REAL shared Allocator (settlement.go).
// Only the two effects that are genuinely EXTERNAL to this process are faked: handing
// a voucher to the seller over the wire (paymentLog, reused from settlement_test.go)
// and submitting a voucher on-chain (fakeRedeemer, reused from settlement_test.go).
// Everything else — the signature, the cumulative/nonce bookkeeping, the exposure
// bound, and BOTH ledger legs (Reserve/Settle on the buyer's tenant,
// AccrueProviderEarning on the seller's earning account) — runs the real code.

import (
	"context"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/provision"
)

// ledgerSide bundles one instance's real metering.Runtime + Provisioner — reused for
// both the buyer and the seller side of the round trip, exactly as two independent
// freerouter deployments each stand up their own.
type ledgerSide struct {
	rt   *metering.Runtime
	prov *provision.DevProvisioner
}

func newLedgerSide(t *testing.T) ledgerSide {
	t.Helper()
	rt, err := metering.Open(metering.RuntimeConfig{}) // BackendMemory (default)
	if err != nil {
		t.Fatalf("open metering runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	return ledgerSide{rt: rt, prov: provision.NewDev(rt, rt.Meter)}
}

// TestLedger_PeerRoundTrip_DebitsBuyerCreditsSeller drives one real streamed peer
// inference through StreamSettler with a ceiling low enough to force TWO mid-stream
// redemptions plus the final Close redemption — three real redemption events — and
// asserts BOTH ledgers land at their independently HAND-COMPUTED expected balances,
// read back through the real meter seam's OWN read path (Meter.Balance), not an
// internal counter this test set itself.
func TestLedger_PeerRoundTrip_DebitsBuyerCreditsSeller(t *testing.T) {
	ctx := context.Background()

	buyerSide := newLedgerSide(t)
	sellerSide := newLedgerSide(t)

	const sellerPubkey = "aa11bb22cc33dd44ee55ff6600112233445566778899aabbccddeeff001122"
	const buyerPubkey = "99887766554433221100ffeeddccbbaa99887766554433221100ffeeddccbb"

	// Buyer instance: register the peer-settlement price under the composite key this
	// package's own DebitBuyerPeerSpend will settle against — the SAME registration
	// path any catalog vendor price already uses (Runtime.SetPrice).
	buyerSide.rt.SetPrice(SettlementPriceKey(sellerPubkey), PriceForSettlement)

	// Buyer tenant: signed up and PRE-FUNDED through the real Provisioner seam
	// (Signup + TopUp — the SAME primitives payment-payout.md's "pre-funded tenant"
	// pattern already uses), independent of any consumer-facing key.
	const buyerStartMicro = int64(5_000_000) // $5.00
	signup, err := buyerSide.prov.Signup(ctx, "buyer-instance-peer-spend")
	if err != nil {
		t.Fatalf("buyer signup: %v", err)
	}
	buyerTenant, err := buyerSide.rt.Meter.Resolve(ctx, signup.Bearer)
	if err != nil {
		t.Fatalf("resolve buyer tenant: %v", err)
	}
	if _, err := buyerSide.prov.TopUp(ctx, buyerTenant, buyerStartMicro); err != nil {
		t.Fatalf("fund buyer tenant: %v", err)
	}

	// Seller instance: a supply-side account (SignupProvider — the SAME primitive a
	// local vendor-owning provider uses) representing the seller operator's OWN
	// accrued federation-earnings sub-wallet. Starts at 0.
	sellerSignup, err := sellerSide.prov.SignupProvider(ctx, "seller-instance-peer-earnings")
	if err != nil {
		t.Fatalf("seller signup: %v", err)
	}
	sellerTenant, err := sellerSide.rt.Meter.Resolve(ctx, sellerSignup.Bearer)
	if err != nil {
		t.Fatalf("resolve seller tenant: %v", err)
	}
	if bal, err := sellerSide.rt.Meter.Balance(ctx, sellerTenant); err != nil || bal.BalanceMicro != 0 {
		t.Fatalf("seller starting balance = %+v err=%v, want 0", bal, err)
	}

	// Real voucher settlement machinery (971), wired to BOTH ledger legs.
	signer := devSigner(t)
	alloc := NewAllocator(big.NewInt(10_000_000)) // buyer wallet spendable, base units
	redeem := &fakeRedeemer{}
	pay := &paymentLog{}

	// Price 100_000 base units ($0.10) / token, ceiling 250_000 ($0.25) at-risk max,
	// window=1 (settle every token) — drives the SAME ceiling-forced-redemption path
	// settlement_test.go already proves, so this test additionally proves BOTH
	// forceRedeemLocked's mid-stream ledger posting and Close's final one.
	s := &StreamSettler{
		Signer: signer, Seller: common.HexToAddress("0x00000000000000000000000000000000000000AA"),
		SellerID: sellerPubkey,
		Price:    big.NewInt(100_000), Window: 1,
		Ceiling: big.NewInt(250_000),
		Alloc:   alloc, Pay: pay.sink, Redeemer: redeem,
		BuyerLedger: func(ctx context.Context, amountMicro int64) error {
			_, err := DebitBuyerPeerSpend(ctx, buyerSide.rt.Meter, buyerTenant, sellerPubkey, amountMicro)
			return err
		},
		SellerLedger: func(ctx context.Context, amountMicro int64) error {
			return CreditSellerPeerEarning(ctx, sellerSide.prov, sellerSignup.AccountID, buyerPubkey, amountMicro)
		},
	}
	gate := s.Gate(ctx, nil)

	// Drive 6 tokens: hand-worked-out redemption schedule (Price=100_000, Ceiling=250_000)
	// —   token1: cum=100_000, at-risk=100_000<=250_000 -> sign only
	//     token2: cum=200_000, at-risk=200_000<=250_000 -> sign only
	//     token3: cum=300_000, at-risk=300_000>250_000  -> FORCE-REDEEM voucher(200_000), then sign
	//     token4: cum=400_000, at-risk=200_000<=250_000 -> sign only
	//     token5: cum=500_000, at-risk=300_000>250_000  -> FORCE-REDEEM voucher(200_000), then sign
	//     token6: cum=600_000, at-risk=200_000<=250_000 -> sign only
	//     Close(): final redeem of the trailing voucher(200_000)
	// Three redemption events of 200_000 each = 600_000 total ($0.60), independent of
	// (not re-derived from) the settlement code itself.
	const wantTotalMicro = int64(600_000)
	if n, err := drive(gate, 6); err != nil || n != 6 {
		t.Fatalf("drive stream: forwarded=%d err=%v, want 6 clean", n, err)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}

	// The settlement mechanics itself: exactly 3 real redemptions (2 forced + 1 final).
	if got := redeem.count(); got != 3 {
		t.Fatalf("redeemed %d times, want 3 (2 forced + 1 final)", got)
	}

	// ── Buyer leg: hand-computed expectation, independent of the accrual code path ──
	wantBuyerBalance := buyerStartMicro - wantTotalMicro // $5.00 - $0.60 = $4.40
	buyerBal, err := buyerSide.rt.Meter.Balance(ctx, buyerTenant)
	if err != nil {
		t.Fatalf("read buyer balance via seam: %v", err)
	}
	if buyerBal.BalanceMicro != wantBuyerBalance {
		t.Fatalf("buyer balance = %d, want %d (started %d, spent %d across 3 redemptions)",
			buyerBal.BalanceMicro, wantBuyerBalance, buyerStartMicro, wantTotalMicro)
	}

	// ── Seller leg: hand-computed expectation, independent of the accrual code path ──
	wantSellerBalance := wantTotalMicro // started at 0, credited $0.60
	sellerBal, err := sellerSide.rt.Meter.Balance(ctx, sellerTenant)
	if err != nil {
		t.Fatalf("read seller balance via seam: %v", err)
	}
	if sellerBal.BalanceMicro != wantSellerBalance {
		t.Fatalf("seller balance = %d, want %d (started 0, credited across 3 redemptions)",
			sellerBal.BalanceMicro, wantSellerBalance)
	}

	// Conservation: what the buyer's ledger lost is exactly what the seller's ledger
	// gained (mirroring, 1:1, the real USDC that moved on-chain).
	if lost, gained := buyerStartMicro-buyerBal.BalanceMicro, sellerBal.BalanceMicro; lost != gained {
		t.Fatalf("ledger not conserved: buyer lost %d, seller gained %d", lost, gained)
	}
}

// TestLedger_DebitBuyerPeerSpend_InsufficientBalanceHalts proves the buyer-leg debit
// is a REAL Reserve against the seam (not bookkeeping this test controls): a buyer
// tenant funded for less than the redeemed amount is refused by the real balance
// limiter, exactly as an under-funded consumer request is refused elsewhere in the
// product (ErrInsufficient, 402-class).
func TestLedger_DebitBuyerPeerSpend_InsufficientBalanceHalts(t *testing.T) {
	ctx := context.Background()
	buyerSide := newLedgerSide(t)
	const sellerPubkey = "deadbeef00112233445566778899aabbccddeeff00112233445566778899aa"
	buyerSide.rt.SetPrice(SettlementPriceKey(sellerPubkey), PriceForSettlement)

	signup, err := buyerSide.prov.Signup(ctx, "underfunded-buyer")
	if err != nil {
		t.Fatalf("signup: %v", err)
	}
	buyerTenant, err := buyerSide.rt.Meter.Resolve(ctx, signup.Bearer)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if _, err := buyerSide.prov.TopUp(ctx, buyerTenant, 100); err != nil { // only $0.0001
		t.Fatalf("fund: %v", err)
	}

	_, err = DebitBuyerPeerSpend(ctx, buyerSide.rt.Meter, buyerTenant, sellerPubkey, 1_000_000)
	if err == nil {
		t.Fatalf("expected insufficient-balance error debiting past the funded amount, got nil")
	}

	// The balance is untouched — Reserve refuses before any decrement lands.
	bal, err := buyerSide.rt.Meter.Balance(ctx, buyerTenant)
	if err != nil {
		t.Fatalf("read balance: %v", err)
	}
	if bal.BalanceMicro != 100 {
		t.Fatalf("balance after refused debit = %d, want 100 (untouched)", bal.BalanceMicro)
	}
}

// TestLedger_CreditSellerPeerEarning_AccumulatesAcrossRedemptions proves the seller
// leg is the REAL Provisioner.AccrueProviderEarning primitive — the identical one
// internal/core/accrual.go calls for a local provider's settled share — by driving it
// directly (isolated from StreamSettler) across three separate credits and checking
// the running balance through the seam after each one.
func TestLedger_CreditSellerPeerEarning_AccumulatesAcrossRedemptions(t *testing.T) {
	ctx := context.Background()
	sellerSide := newLedgerSide(t)
	const buyerPubkey = "0011223344556677889900112233445566778899001122334455667788990"

	sellerSignup, err := sellerSide.prov.SignupProvider(ctx, "seller-earnings")
	if err != nil {
		t.Fatalf("signup provider: %v", err)
	}
	sellerTenant, err := sellerSide.rt.Meter.Resolve(ctx, sellerSignup.Bearer)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}

	credits := []int64{50_000, 125_000, 25_000}
	var want int64
	for _, c := range credits {
		want += c
		if err := CreditSellerPeerEarning(ctx, sellerSide.prov, sellerSignup.AccountID, buyerPubkey, c); err != nil {
			t.Fatalf("credit %d: %v", c, err)
		}
		bal, err := sellerSide.rt.Meter.Balance(ctx, sellerTenant)
		if err != nil {
			t.Fatalf("read balance: %v", err)
		}
		if bal.BalanceMicro != want {
			t.Fatalf("after credit %d: balance = %d, want %d", c, bal.BalanceMicro, want)
		}
	}

	// Non-positive amounts are rejected outright — no silent zero-credit.
	if err := CreditSellerPeerEarning(ctx, sellerSide.prov, sellerSignup.AccountID, buyerPubkey, 0); err == nil {
		t.Fatalf("expected error crediting 0, got nil")
	}
}
