package metering

import (
	"context"
	"errors"
	"testing"
)

// TestDebitOverBalanceClassifiesAs402 locks the fix for freerouter-7a4: an over-balance
// Debit must classify through HTTPStatus the same as Reserve's insufficiency (402), not
// fall through to 500 as a bare wrapped sentinel would. errors.Is(…, ErrInsufficient) must
// still hold so callers (the payout orchestrator) keep detecting insufficiency.
func TestDebitOverBalanceClassifiesAs402(t *testing.T) {
	dev := NewInMemoryDev()
	ctx := context.Background()
	// A non-"none" billing provider keeps balance enforcement ON (a "none" terminus
	// bypasses it). Seed $0.001 (1000 µUSD) with a zero floor.
	if err := dev.SeedBillingRoot(ctx, "prov", "polar", 0, 1000); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// Debit more than the balance → over-balance, floored at zero.
	err := dev.Debit(ctx, "prov", 2000, "ref-over")
	if err == nil {
		t.Fatal("over-balance debit succeeded, want ErrInsufficient")
	}
	if !errors.Is(err, ErrInsufficient) {
		t.Fatalf("over-balance debit err = %v, want errors.Is ErrInsufficient", err)
	}
	if got := HTTPStatus(err); got != 402 {
		t.Fatalf("HTTPStatus(over-balance debit) = %d, want 402 (classified like Reserve, not 500)", got)
	}

	// The balance is untouched by the refused debit.
	bal, err := dev.BalanceOf(ctx, "prov")
	if err != nil {
		t.Fatalf("balance: %v", err)
	}
	if bal.BalanceMicro != 1000 {
		t.Fatalf("balance after refused debit = %d, want unchanged 1000", bal.BalanceMicro)
	}
}
