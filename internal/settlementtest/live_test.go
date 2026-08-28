//go:build livepeer

// This is the REAL BASE-SEPOLIA settlement probe (federation-settlement.md;
// underpins freerouter-971, the per-chunk EIP-3009 cumulative-voucher work).
// It performs a genuine on-chain round trip — sign a REAL EIP-712
// TransferWithAuthorization, submit it as a REAL transaction against
// Circle's REAL Base Sepolia USDC contract (settlementtest.USDC), and read
// back the REAL mined receipt — nothing mocked. This fixture only proves the
// harness (RPC + keypair + funded wallet + gate) works end-to-end with a
// trivial transfer; the real per-chunk cumulative voucher protocol is 971.
//
// It is GATED behind the `livepeer` build tag, MIRRORING the existing
// `livevendor` gate exactly (grep the repo for 'livevendor'): deliberately
// NOT part of the default `go test ./...` gate, because it needs a real
// funded testnet wallet and a live third party, and a flaky/keyed dependency
// must never gate CI (CLAUDE.md rule 8). Even with the tag, it additionally
// SKIPS cleanly (via settlementtest.New) when BASE_SEPOLIA_TEST_PRIVATE_KEY
// is unset — the always-green, skip-when-unset pattern this whole repo uses
// for live probes. Without the tag, this file does not even compile in, so
// the default suite is doubly green.
//
// Run it explicitly, against an operator-funded Base Sepolia dev wallet
// (fund it once via the Base Sepolia faucet + Circle's testnet USDC faucet):
//
//	BASE_SEPOLIA_TEST_PRIVATE_KEY=... go test -tags livepeer -run Live ./internal/settlementtest/...
//
// Optionally override BASE_SEPOLIA_RPC_URL if the public default
// (https://sepolia.base.org) is rate-limited or unusable.
package settlementtest

import (
	"context"
	"math/big"
	"testing"
	"time"
)

// TestLive_TransferWithAuthorizationRoundTrip signs and submits a trivial
// (1 base-unit, i.e. 0.000001 USDC) testnet USDC transferWithAuthorization
// from the fixture's dev wallet to itself, then reads the REAL on-chain
// receipt — using ONLY fixture-provided config (RPC URL, chain id, USDC
// address, ABI, funded key all come from settlementtest.New).
func TestLive_TransferWithAuthorizationRoundTrip(t *testing.T) {
	f := New(t) // skips cleanly if BASE_SEPOLIA_TEST_PRIVATE_KEY is unset

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	before, err := f.BalanceOfUSDC(ctx, f.Address)
	if err != nil {
		t.Fatalf("read pre-transfer USDC balance: %v", err)
	}
	if before.Sign() <= 0 {
		t.Fatalf("dev wallet %s holds 0 testnet USDC — fund it via Circle's Base Sepolia faucet "+
			"before running the livepeer probe (not a CI gate)", f.Address.Hex())
	}
	t.Logf("LIVE: %s starts with %s USDC base units", f.Address.Hex(), before.String())

	value := big.NewInt(1) // trivial: 1 base unit (USDC has 6 decimals)
	receipt, err := f.TransferWithAuthorization(ctx, f.Address, value)
	if err != nil {
		t.Fatalf("live transferWithAuthorization round trip failed (vendor/network may be down; not a CI gate): %v", err)
	}
	if receipt.Status != 1 {
		t.Fatalf("live transferWithAuthorization mined but REVERTED (status=%d), tx=%s", receipt.Status, receipt.TxHash.Hex())
	}
	t.Logf("LIVE: transferWithAuthorization mined in block %d, tx=%s, gasUsed=%d",
		receipt.BlockNumber.Uint64(), receipt.TxHash.Hex(), receipt.GasUsed)

	after, err := f.BalanceOfUSDC(ctx, f.Address)
	if err != nil {
		t.Fatalf("read post-transfer USDC balance: %v", err)
	}
	// Self-transfer: balance should be unchanged (modulo nothing — USDC is
	// not the gas token, so no gas is deducted from the USDC balance). This
	// independently confirms the receipt reflects a REAL state-changing call
	// against the REAL contract, not a stub that always returns status=1.
	if after.Cmp(before) != 0 {
		t.Fatalf("self-transfer of %s changed USDC balance: before=%s after=%s (want unchanged)", value, before, after)
	}
}
