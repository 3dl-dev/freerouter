package polar_test

// Test bar #1: the FakePayoutClient records transfers by idempotency key, and a repeated key
// NEVER double-sends (Polar's own idempotency contract, modeled). Also proves the real client
// is the reserved go-live tail (Transfer returns ErrPayoutReserved) and the fake's armed
// failure path.

import (
	"context"
	"errors"
	"testing"

	"github.com/3dl-dev/freerouter/internal/pay/polar"
)

func TestFakePayoutClient_RecordsByKey_NoDoubleSend(t *testing.T) {
	ctx := context.Background()
	f := polar.NewFakePayoutClient()

	id1, err := f.Transfer(ctx, "acct_ext_1", 500_000, "payout-abc")
	if err != nil {
		t.Fatalf("first transfer: %v", err)
	}
	if id1 == "" {
		t.Fatal("first transfer returned empty transfer id")
	}
	if got := f.Count(); got != 1 {
		t.Fatalf("after one transfer Count = %d, want 1", got)
	}

	// A repeated idempotency key must NOT send again — same transfer id, still one record.
	id2, err := f.Transfer(ctx, "acct_ext_1", 500_000, "payout-abc")
	if err != nil {
		t.Fatalf("repeated transfer: %v", err)
	}
	if id2 != id1 {
		t.Fatalf("repeated key returned a DIFFERENT transfer id (%q vs %q) — double-send", id2, id1)
	}
	if got := f.Count(); got != 1 {
		t.Fatalf("after a repeated key Count = %d, want 1 (no double-send)", got)
	}

	// A distinct key is a distinct transfer.
	if _, err := f.Transfer(ctx, "acct_ext_2", 100_000, "payout-xyz"); err != nil {
		t.Fatalf("second distinct transfer: %v", err)
	}
	if got := f.Count(); got != 2 {
		t.Fatalf("after a distinct key Count = %d, want 2", got)
	}

	tr, ok := f.TransferFor("payout-abc")
	if !ok || tr.Destination != "acct_ext_1" || tr.AmountMicro != 500_000 {
		t.Fatalf("recorded transfer for payout-abc = %+v, ok=%v, want dest acct_ext_1 amount 500000", tr, ok)
	}
}

func TestFakePayoutClient_FailNext(t *testing.T) {
	ctx := context.Background()
	f := polar.NewFakePayoutClient()
	sentinel := errors.New("boom")
	f.FailNext(sentinel)

	if _, err := f.Transfer(ctx, "acct", 1, "payout-1"); !errors.Is(err, sentinel) {
		t.Fatalf("armed failure err = %v, want sentinel", err)
	}
	if got := f.Count(); got != 0 {
		t.Fatalf("a failed transfer recorded %d, want 0", got)
	}
	// One-shot: the next transfer succeeds.
	if _, err := f.Transfer(ctx, "acct", 1, "payout-1"); err != nil {
		t.Fatalf("transfer after one-shot failure: %v", err)
	}
	if got := f.Count(); got != 1 {
		t.Fatalf("Count after recovery = %d, want 1", got)
	}
}

func TestRealPayoutClient_Reserved(t *testing.T) {
	c := polar.NewPolarPayoutClient("polar_tok_test", "")
	if _, err := c.Transfer(context.Background(), "acct", 1, "payout-1"); !errors.Is(err, polar.ErrPayoutReserved) {
		t.Fatalf("real client Transfer = %v, want ErrPayoutReserved (reserved go-live tail)", err)
	}
}
