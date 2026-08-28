package serve

// GROUND-SOURCE POSTURE (money-logic re-audit): these regressions pin the fix for
// deferred-redeem-single-nonce-unbounds-within-stream-exposure. The fault is injected through the
// REAL path — a genuine single-nonce voucher stream whose signed value escalates 2->4->6 (the
// SAME peer.Signer.Sign the buyer uses) with a redeemer set to BOUNCE — never by editing the
// gate/guard body. The load-bearing control runs the identical scenario with the within-stream
// ceiling bound OFF (ceiling disabled) and proves the seller then streams the FULL completion and
// discovers the bounce only at close. Emitted vendor-cost is proven by counting REAL emitted
// tokens (up.emitted / rec.count), never an internal flag.

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/internal/peer"
)

// errBounce stands in for an EIP-3009 redeem that fails because the voucher — though validly
// signed — is not funded (balance is checked only at redeem, never at signing).
var errBounce = errors.New("redeem bounced: insufficient funds")

// ── (a) THE AUDITOR'S ADVERSARIAL TEST — single-nonce escalation, bouncing redeemer ─────────
//
// K=2, 6 tokens, price 1 => window vendor-cost 2. The buyer keeps ONE nonce and escalates its
// signed (authorized) value 2->4->6, so authorized coverage is satisfied at every window while
// NOTHING is redeemed until close. The redeemer BOUNCES.
//
// Run BOTH ways, changing only the per-peer ceiling (the real config knob, not the gate body):
//
//   - bound ENFORCED (ceiling 4): the seller HALTS the instant fronting the next window on
//     authorized-but-unredeemed value would cross the ceiling. It delivers window0 (Admit-reserved)
//     plus window1 = 4 tokens and no more. Emitted vendor-cost (4) <= ceiling (4). ZERO mid-stream
//     redemptions; the bounce is realized as consumed ceiling room, not a full-completion loss.
//
//   - bound SHORT-CIRCUITED (ceiling disabled): within-stream fronting is unbounded, so the seller
//     streams the ENTIRE completion (6 tokens) and only discovers the unfunded bounce at close.
//     This is the pre-fix exposure; it proves the ceiling bound is load-bearing.
func TestServe_SingleNonceEscalation_BoundedByCeiling(t *testing.T) {
	const pub = "buyerpubEscalate"
	const price, k = 1, 2
	const windowCost = price * k // 2 µUSD of vendor cost per window

	cases := []struct {
		name        string
		ceiling     int64 // 0 => disabled (bound short-circuited)
		wantEmitted int
		wantHalt    bool // true => halts with ErrCeilingExceeded; false => streams to EOF, bounce at close
	}{
		// Hand-derived from the fixed scenario (NOT read back from the gate): Admit reserves
		// window0 (at-risk 2). Fronting window1 -> 4 (==ceiling, ok). Fronting window2 -> 6 (>4) =>
		// halt. So 2 windows = 4 tokens are emitted.
		{name: "bound-enforced-halts", ceiling: 4, wantEmitted: 4, wantHalt: true},
		// Bound off: unbounded fronting streams all 6 tokens; the bounce surfaces only at close.
		{name: "bound-off-full-completion", ceiling: 0, wantEmitted: 6, wantHalt: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bk := newKey(t)
			payout := addrOf(newKey(t))
			redeemer := &recRedeemer{err: errBounce} // every redeem BOUNCES
			srv := &Server{
				Payout: payout, Domain: testDomain(), Price: big.NewInt(price), Window: k,
				Timeout: time.Second, Redeemer: redeemer,
			}

			g := &Guard{Testnet: true, Allowlist: map[string]bool{pub: true}, CeilingMicroPerPeer: tc.ceiling}
			adm := mustAdmit(t, g, pub, windowCost) // reserve window0

			up := &fakeUpstream{total: 6}
			rec := &sinkRec{}

			// ONE nonce, escalating signed value 2 -> 4 -> 6 (real signatures). Pre-queued: the
			// gate drains each in order; every value strictly increases under the same nonce, so
			// no nonce roll fires => no mid-stream finalize/redeem. Coverage is satisfied the whole
			// way; only the ceiling bounds delivery.
			nonce := fixedNonce(7)
			vouchers := make(chan peer.Voucher, 3)
			vb := freshBefore()
			vouchers <- mkVoucher(t, bk, testDomain(), payout, 2, vb, nonce)
			vouchers <- mkVoucher(t, bk, testDomain(), payout, 4, vb, nonce)
			vouchers <- mkVoucher(t, bk, testDomain(), payout, 6, vb, nonce)

			err := srv.ServeStream(context.Background(), adm, addrOf(bk), vouchers, up.fn, rec.sink)
			adm.Close()

			// Emitted vendor-cost is counted from REAL emitted tokens, not an internal counter.
			if up.emitted() != tc.wantEmitted {
				t.Fatalf("upstream emitted %d tokens, want %d", up.emitted(), tc.wantEmitted)
			}
			if rec.count() != tc.wantEmitted {
				t.Fatalf("buyer received %d tokens, want %d", rec.count(), tc.wantEmitted)
			}
			// ZERO mid-stream (successful) redemptions in either arm: a single escalating nonce
			// never rolls, and the only redeem attempt (the final tail) bounces.
			if redeemer.count() != 0 {
				t.Fatalf("successful redemptions = %d, want 0 (single nonce never rolls; tail bounces)", redeemer.count())
			}

			if tc.wantHalt {
				if !errors.Is(err, ErrCeilingExceeded) {
					t.Fatalf("bound enforced: want ErrCeilingExceeded halt, got %v", err)
				}
				// The whole point: emitted vendor-cost is bounded by the ceiling (+ at most one
				// window slack), NOT by the completion length.
				emittedCost := int64(up.emitted() * price)
				if emittedCost > tc.ceiling+windowCost {
					t.Fatalf("emitted vendor-cost %d exceeds ceiling %d (+1 window %d)", emittedCost, tc.ceiling, windowCost)
				}
				if emittedCost > tc.ceiling {
					t.Fatalf("emitted vendor-cost %d exceeds the ceiling %d outright", emittedCost, tc.ceiling)
				}
			} else {
				// Bound off: the full completion streamed and the bounce is discovered at close.
				if !errors.Is(err, errBounce) {
					t.Fatalf("bound off: want the bounce surfaced at close, got %v", err)
				}
				if up.emitted() != up.total {
					t.Fatalf("bound off: seller must stream the FULL completion, emitted %d of %d", up.emitted(), up.total)
				}
			}
		})
	}
}

// ── (b) a well-funded per-window-covering buyer under the ceiling completes cleanly ─────────
//
// Same K=2, 6 tokens, ceiling 4 as the halting arm above — but the buyer ROLLS a fresh nonce per
// window and the redeemer is FUNDED. Each roll finalizes+redeems the prior nonce, and the redeemed
// value frees ceiling room (Settled) exactly in time to front the next window, so the peer never
// crosses the ceiling and the full completion is delivered with NO false halt.
func TestServe_FundedWindowCoveringBuyer_NoFalseHalt(t *testing.T) {
	const pub = "buyerpubFunded"
	const price, k = 1, 2

	bk := newKey(t)
	payout := addrOf(newKey(t))
	redeemer := &recRedeemer{} // funded: every redeem succeeds
	credit := &creditRec{}
	srv := &Server{
		Payout: payout, Domain: testDomain(), Price: big.NewInt(price), Window: k,
		Timeout: time.Second, Redeemer: redeemer, Credit: credit.fn,
	}

	g := &Guard{Testnet: true, Allowlist: map[string]bool{pub: true}, CeilingMicroPerPeer: 4}
	adm := mustAdmit(t, g, pub, price*k)

	up := &fakeUpstream{total: 6}
	rec := &sinkRec{}

	// Window-relative cadence: a fresh nonce per window, each worth one window (2). The validator
	// carries prior nonces into paidFloor, so cumulative authorized = 2, 4, 6 across the rolls.
	vb := freshBefore()
	vouchers := make(chan peer.Voucher, 3)
	vouchers <- mkVoucher(t, bk, testDomain(), payout, 2, vb, fixedNonce(1)) // covers window0
	vouchers <- mkVoucher(t, bk, testDomain(), payout, 2, vb, fixedNonce(2)) // rolls -> finalizes nonce1
	vouchers <- mkVoucher(t, bk, testDomain(), payout, 2, vb, fixedNonce(3)) // rolls -> finalizes nonce2

	err := srv.ServeStream(context.Background(), adm, addrOf(bk), vouchers, up.fn, rec.sink)
	adm.Close()

	if err != nil {
		t.Fatalf("funded per-window buyer under the ceiling must complete cleanly, got %v", err)
	}
	if rec.count() != 6 || up.emitted() != 6 {
		t.Fatalf("full completion expected: received %d, emitted %d, want 6/6", rec.count(), up.emitted())
	}
	// Redemptions cleared and freed room: nonce1 (roll), nonce2 (roll), nonce3 (tail) => 3.
	if redeemer.count() != 3 {
		t.Fatalf("redemptions = %d, want 3 (two rolls + final tail, all funded)", redeemer.count())
	}
	if credit.sum() != 6 {
		t.Fatalf("credited %d µUSD, want 6 (the full redeemed value)", credit.sum())
	}
}

// ── (c) per-buyer persistent replay: a nonce redeemed on stream 1 is rejected on stream 2 ────
//
// The redeemed-nonce store now lives on the Server (per-buyer), not the per-ServeStream
// VoucherValidator. So a nonce finalized/redeemed on the buyer's FIRST stream is rejected
// in-memory when the buyer replays it on a SECOND stream — not merely caught by on-chain
// single-use at close.
func TestServe_PerBuyerReplayAcrossStreams(t *testing.T) {
	const pub = "buyerpubReplay"
	const price, k = 1, 2

	bk := newKey(t)
	payout := addrOf(newKey(t))
	redeemer := &recRedeemer{}
	// One Server reused across both streams — this is what makes the store per-buyer, not
	// per-stream.
	srv := &Server{
		Payout: payout, Domain: testDomain(), Price: big.NewInt(price), Window: k,
		Timeout: time.Second, Redeemer: redeemer,
	}
	buyerWallet := addrOf(bk)
	nonce := fixedNonce(5)
	vb := freshBefore()

	// Stream 1: a clean single-window stream. The final tail redeems nonce 5 at close and records
	// it in the Server's per-buyer store.
	g1 := &Guard{Testnet: true, Allowlist: map[string]bool{pub: true}}
	adm1 := mustAdmit(t, g1, pub, price*k)
	up1 := &fakeUpstream{total: 2}
	rec1 := &sinkRec{}
	v1 := make(chan peer.Voucher, 1)
	v1 <- mkVoucher(t, bk, testDomain(), payout, 2, vb, nonce)
	if err := srv.ServeStream(context.Background(), adm1, buyerWallet, v1, up1.fn, rec1.sink); err != nil {
		t.Fatalf("stream 1 must complete cleanly: %v", err)
	}
	adm1.Close()
	if redeemer.count() != 1 {
		t.Fatalf("stream 1 should have redeemed the tail once, got %d", redeemer.count())
	}

	// Stream 2 (same buyer, same Server): replay the SAME nonce. It must be rejected by the
	// persistent per-buyer store — via ErrVoucherReplay — not served.
	g2 := &Guard{Testnet: true, Allowlist: map[string]bool{pub: true}}
	adm2 := mustAdmit(t, g2, pub, price*k)
	up2 := &fakeUpstream{total: 5}
	rec2 := &sinkRec{}
	v2 := make(chan peer.Voucher, 1)
	v2 <- mkVoucher(t, bk, testDomain(), payout, 4, vb, nonce) // same nonce, higher value: a replay
	err := srv.ServeStream(context.Background(), adm2, buyerWallet, v2, up2.fn, rec2.sink)
	adm2.Close()

	if !errors.Is(err, ErrVoucherReplay) {
		t.Fatalf("replayed nonce on a new stream must be rejected by the persistent store, got %v", err)
	}
	// The replay is caught at the window-1 boundary (token 3), so only window0 (2 tokens) is
	// served before the halt.
	if up2.emitted() != 2 {
		t.Fatalf("stream 2 emitted %d, want 2 (halt at the boundary on the replayed nonce)", up2.emitted())
	}

	// LOAD-BEARING: a DIFFERENT, never-redeemed nonce on stream 2 would NOT be rejected — proving
	// the reject above is the persistent redeemed-store firing, not a blanket second-stream refusal.
	g3 := &Guard{Testnet: true, Allowlist: map[string]bool{pub: true}}
	adm3 := mustAdmit(t, g3, pub, price*k)
	up3 := &fakeUpstream{total: 2}
	rec3 := &sinkRec{}
	v3 := make(chan peer.Voucher, 1)
	v3 <- mkVoucher(t, bk, testDomain(), payout, 2, vb, fixedNonce(9)) // fresh nonce
	if err := srv.ServeStream(context.Background(), adm3, buyerWallet, v3, up3.fn, rec3.sink); err != nil {
		t.Fatalf("a fresh nonce on a later stream must serve cleanly: %v", err)
	}
	adm3.Close()
}

// ── TryFront unit bound: the within-stream ceiling gate books until the ceiling, then refuses ──
//
// Exercises the guard primitive the withhold-gate uses to bound within-stream fronting, including
// the clean-history relaxation and the disabled-ceiling passthrough.
func TestGuard_TryFront_BoundsWithinStream(t *testing.T) {
	clean := map[string]bool{}
	g := &Guard{
		Testnet:             true,
		Allowlist:           map[string]bool{"me": true},
		CeilingMicroPerPeer: 4,
		CleanHistory:        func(p string) bool { return clean[p] },
	}
	adm := mustAdmit(t, g, "me", 2) // window0 reserved: at-risk 2
	if !adm.TryFront(2) {           // -> 4 (== ceiling): booked
		t.Fatalf("fronting to the ceiling must succeed")
	}
	if g.AtRisk("me") != 4 {
		t.Fatalf("at-risk = %d, want 4", g.AtRisk("me"))
	}
	if adm.TryFront(2) { // -> 6 (> ceiling): refused, NOT booked
		t.Fatalf("fronting past the ceiling must be refused")
	}
	if g.AtRisk("me") != 4 {
		t.Fatalf("a refused TryFront must not book: at-risk = %d, want 4", g.AtRisk("me"))
	}
	// A clean redeem history relaxes the bound.
	clean["me"] = true
	if !adm.TryFront(2) {
		t.Fatalf("clean history must relax the within-stream bound")
	}

	// Disabled ceiling => unbounded passthrough (the load-bearing control's mechanism).
	gd := &Guard{Testnet: true, Allowlist: map[string]bool{"me": true}, CeilingMicroPerPeer: 0}
	admd := mustAdmit(t, gd, "me", 0)
	for i := 0; i < 100; i++ {
		if !admd.TryFront(1000) {
			t.Fatalf("disabled ceiling must never refuse a front")
		}
	}
}
