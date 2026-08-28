package serve

import (
	"errors"
	"testing"
	"time"
)

func fixedTime() func() time.Time {
	now := time.Unix(1_700_000_000, 0)
	return func() time.Time { return now }
}

// ── (g) a replayed nonce is rejected ────────────────────────────────────────────────────

func TestValidate_ReplayedNonceRejected(t *testing.T) {
	bk := newKey(t)
	payout := addrOf(newKey(t))
	dom := testDomain()
	v := newVoucherValidator(addrOf(bk), payout, dom, nil, fixedTime(), nil)
	vb := time.Unix(1_700_000_000, 0).Add(time.Hour).Unix()

	// Window 1 under nonce #1.
	if _, fin, err := v.ingest(mkVoucher(t, bk, dom, payout, 2, vb, fixedNonce(1))); err != nil || fin != nil {
		t.Fatalf("nonce1 ingest: err=%v fin=%v", err, fin)
	}
	// Rolling to nonce #2 FINALIZES (redeems) nonce #1.
	_, fin, err := v.ingest(mkVoucher(t, bk, dom, payout, 2, vb, fixedNonce(2)))
	if err != nil {
		t.Fatalf("nonce2 ingest: %v", err)
	}
	if fin == nil {
		t.Fatalf("rolling to a new nonce must finalize the prior one for prompt redeem")
	}
	// Replaying the already-redeemed nonce #1 is refused.
	if _, _, err := v.ingest(mkVoucher(t, bk, dom, payout, 3, vb, fixedNonce(1))); !errors.Is(err, ErrVoucherReplay) {
		t.Fatalf("replayed redeemed nonce: want ErrVoucherReplay, got %v", err)
	}
}

// LOAD-BEARING: a DIFFERENT, unused nonce with a higher value is accepted — so the replay
// reject above is the redeemed-nonce store firing, not a blanket refusal.
func TestValidate_FreshNonceAccepted(t *testing.T) {
	bk := newKey(t)
	payout := addrOf(newKey(t))
	dom := testDomain()
	v := newVoucherValidator(addrOf(bk), payout, dom, nil, fixedTime(), nil)
	vb := time.Unix(1_700_000_000, 0).Add(time.Hour).Unix()

	if _, _, err := v.ingest(mkVoucher(t, bk, dom, payout, 2, vb, fixedNonce(1))); err != nil {
		t.Fatalf("nonce1: %v", err)
	}
	if _, _, err := v.ingest(mkVoucher(t, bk, dom, payout, 2, vb, fixedNonce(9))); err != nil {
		t.Fatalf("a fresh, never-redeemed nonce must be accepted: %v", err)
	}
}

// Cumulative value must STRICTLY increase within one (from,nonce) — a lower/equal re-send is a
// rollback and is refused.
func TestValidate_RollbackWithinNonceRejected(t *testing.T) {
	bk := newKey(t)
	payout := addrOf(newKey(t))
	dom := testDomain()
	v := newVoucherValidator(addrOf(bk), payout, dom, nil, fixedTime(), nil)
	vb := time.Unix(1_700_000_000, 0).Add(time.Hour).Unix()

	if _, _, err := v.ingest(mkVoucher(t, bk, dom, payout, 5, vb, fixedNonce(1))); err != nil {
		t.Fatalf("first: %v", err)
	}
	// Same nonce, NOT strictly greater → rollback.
	if _, _, err := v.ingest(mkVoucher(t, bk, dom, payout, 5, vb, fixedNonce(1))); !errors.Is(err, ErrVoucherRollback) {
		t.Fatalf("equal value re-send: want ErrVoucherRollback, got %v", err)
	}
	if _, _, err := v.ingest(mkVoucher(t, bk, dom, payout, 3, vb, fixedNonce(1))); !errors.Is(err, ErrVoucherRollback) {
		t.Fatalf("lower value re-send: want ErrVoucherRollback, got %v", err)
	}
	// LOAD-BEARING: a strictly-higher cumulative under the same nonce IS accepted (escalation).
	if a, _, err := v.ingest(mkVoucher(t, bk, dom, payout, 6, vb, fixedNonce(1))); err != nil || a.Int64() != 6 {
		t.Fatalf("escalation to 6: authorized=%v err=%v", a, err)
	}
}

// The cumulative authorized total is cadence-invariant: rolling the nonce carries the prior
// era's value into paidFloor, so total = paidFloor + current-nonce-highest either way.
func TestValidate_AuthorizedIsCadenceInvariant(t *testing.T) {
	bk := newKey(t)
	payout := addrOf(newKey(t))
	dom := testDomain()
	v := newVoucherValidator(addrOf(bk), payout, dom, nil, fixedTime(), nil)
	vb := time.Unix(1_700_000_000, 0).Add(time.Hour).Unix()

	// nonce1 → value 4 (redeemed on roll), nonce2 → value 3. Total authorized = 7.
	if _, _, err := v.ingest(mkVoucher(t, bk, dom, payout, 4, vb, fixedNonce(1))); err != nil {
		t.Fatal(err)
	}
	a, fin, err := v.ingest(mkVoucher(t, bk, dom, payout, 3, vb, fixedNonce(2)))
	if err != nil {
		t.Fatal(err)
	}
	if fin == nil || fin.Value.Int64() != 4 {
		t.Fatalf("nonce roll should finalize the value-4 voucher, got %v", fin)
	}
	if a.Int64() != 7 {
		t.Fatalf("cumulative authorized = %d, want 7 (paidFloor 4 + current 3)", a.Int64())
	}
}
