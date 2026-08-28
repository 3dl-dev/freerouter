package serve

// GROUND SOURCE for the credit leg (no mock at the meter boundary): a verified + redeemed
// voucher must credit the seller operator's own earning sub-wallet through the REAL
// peer.CreditSellerPeerEarning primitive (the same Provisioner.AccrueProviderEarning a local
// provider's settled share uses), landing in a REAL in-memory metering.Runtime. The balance is
// read back through the meter's OWN read path (Meter.Balance), not an internal counter this
// test set.

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/peer"
	"github.com/3dl-dev/freerouter/internal/provision"
)

func TestServe_CreditsSellerOnRedeem_RealLedger(t *testing.T) {
	ctx := context.Background()
	rt, err := metering.Open(metering.RuntimeConfig{}) // BackendMemory default
	if err != nil {
		t.Fatalf("open metering runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	prov := provision.NewDev(rt, rt.Meter)

	sellerSignup, err := prov.SignupProvider(ctx, "seller-earnings")
	if err != nil {
		t.Fatalf("signup provider: %v", err)
	}
	sellerTenant, err := rt.Meter.Resolve(ctx, sellerSignup.Bearer)
	if err != nil {
		t.Fatalf("resolve seller: %v", err)
	}

	const pub = "buyerpubLedger"
	bk := newKey(t)
	payout := addrOf(newKey(t))
	redeemer := &recRedeemer{}
	srv := &Server{
		Payout: payout, Domain: testDomain(), Price: big.NewInt(1), Window: 2, Timeout: time.Second,
		Redeemer: redeemer,
		// The REAL credit primitive — not a recording fake.
		Credit: func(ctx context.Context, buyerPubkeyHex string, amountMicro int64) error {
			return peer.CreditSellerPeerEarning(ctx, prov, sellerSignup.AccountID, buyerPubkeyHex, amountMicro)
		},
	}

	g := allowGuard(pub)
	adm := mustAdmit(t, g, pub, 2)
	up := &fakeUpstream{total: 2} // one window; the final voucher settles it at close
	rec := &sinkRec{}
	vouchers := make(chan peer.Voucher, 2)
	vouchers <- mkVoucher(t, bk, testDomain(), payout, 2, freshBefore(), fixedNonce(1)) // covers 2 tokens

	if err := srv.ServeStream(ctx, adm, addrOf(bk), vouchers, up.fn, rec.sink); err != nil {
		t.Fatalf("stream: %v", err)
	}
	adm.Close()

	if redeemer.count() != 1 {
		t.Fatalf("redeemer submitted %d vouchers, want 1 (the final tail redeemed promptly)", redeemer.count())
	}
	bal, err := rt.Meter.Balance(ctx, sellerTenant)
	if err != nil {
		t.Fatalf("read seller balance: %v", err)
	}
	if bal.BalanceMicro != 2 {
		t.Fatalf("seller earning balance = %d µUSD, want 2 (the redeemed voucher value)", bal.BalanceMicro)
	}
}
