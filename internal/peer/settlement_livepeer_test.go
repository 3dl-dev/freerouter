//go:build livepeer

// This is the REAL Base-Sepolia round-trip for freerouter-971's buyer-side per-chunk
// cumulative-voucher settlement. Nothing about the chain, the signature, or the redeem is
// mocked: the buyer's voucher Signer (voucher.go) signs REAL EIP-712 cumulative
// authorizations over Circle's LIVE FiatTokenV2 domain; the StreamSettler (settlement.go)
// gates a REAL streamed sequence; and the FINAL voucher is submitted as a genuine
// transferWithAuthorization against Circle's REAL Base Sepolia USDC contract
// (settlementtest.USDC), read back as a REAL mined receipt.
//
// GATED behind the `livepeer` build tag exactly like internal/settlementtest/live_test.go
// (and the repo-wide `livevendor` pattern): it is NOT part of the default `go test ./...`
// gate, and it SKIPS cleanly when BASE_SEPOLIA_TEST_PRIVATE_KEY is unset (settlementtest.New
// does the skip) so CI stays green. Even WITH a key, if the wallet is unfunded it runs the
// whole protocol REAL up to the funding boundary — signing and cryptographically verifying
// real vouchers against the live domain — and SKIPS only the funded on-chain redeem with a
// clear message (mirroring how freerouter-576's live probe guards on balance), never faking
// the chain.
//
// Run it against an operator-funded Base Sepolia dev wallet (Base Sepolia ETH for gas +
// Circle testnet USDC):
//
//	BASE_SEPOLIA_TEST_PRIVATE_KEY=... go test -tags livepeer -run Live ./internal/peer/...

package peer

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/internal/settlementtest"
)

// liveDomain is Circle's FiatTokenV2 EIP-712 domain for its Base Sepolia testnet USDC —
// the domain a signed voucher MUST bind to for the live contract to accept it.
func liveDomain() EIP3009Domain {
	return EIP3009Domain{
		Name:              "USDC",
		Version:           "2",
		ChainID:           big.NewInt(settlementtest.ChainID),
		VerifyingContract: settlementtest.USDC,
	}
}

func TestLive_CumulativeVoucherStreamRedeem(t *testing.T) {
	f := settlementtest.New(t) // skips cleanly if BASE_SEPOLIA_TEST_PRIVATE_KEY is unset

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	// The buyer is the funded fixture wallet; it signs vouchers over the LIVE Circle domain.
	signer := NewSigner(f.PrivateKey, liveDomain())
	if signer.From() != f.Address {
		t.Fatalf("signer wallet %s != fixture wallet %s", signer.From().Hex(), f.Address.Hex())
	}

	// The allocator balance here is a nominal ceiling that lets the protocol RUN and SIGN
	// regardless of funding — the real wallet-balance bound is proven exhaustively offline
	// in settlement_test.go. The funding boundary that actually gates the on-chain redeem is
	// checked directly against the chain below.
	alloc := NewAllocator(big.NewInt(1_000_000))
	pay := &paymentLog{}
	capture := &fakeRedeemer{} // no auto chain tx; we drive the real redeem manually below

	settler := &StreamSettler{
		Signer:   signer,
		Seller:   f.Address, // self-transfer: proves redemption without moving funds out
		SellerID: "live-seller",
		Price:    big.NewInt(1), // 1 USDC base unit (1e-6 USDC) per token — trivial
		Window:   2,
		Alloc:    alloc,
		Pay:      pay.sink,
		Redeemer: capture,
	}
	gate := settler.Gate(ctx, nil)

	// Drive a REAL 5-token stream: cumulative vouchers at value 2, 4, then a trailing 5.
	for i := 0; i < 5; i++ {
		if err := gate(contentChunk("tok")); err != nil {
			t.Fatalf("gate token %d: %v", i, err)
		}
	}
	if err := settler.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
	if pay.count() < 2 {
		t.Fatalf("expected >=2 cumulative vouchers, got %d", pay.count())
	}

	final := pay.last()
	// The final voucher is the highest cumulative and MUST cryptographically recover to the
	// buyer over the real Circle domain (independent of the signing path — a live check the
	// contract itself will also perform).
	rec, err := final.Recover()
	if err != nil {
		t.Fatalf("recover final voucher: %v", err)
	}
	if rec != f.Address {
		t.Fatalf("final voucher recovered %s, want buyer %s", rec.Hex(), f.Address.Hex())
	}
	if final.Value.Cmp(big.NewInt(5)) != 0 {
		t.Fatalf("final cumulative voucher value = %s, want 5", final.Value)
	}
	t.Logf("LIVE: signed cumulative voucher stream, final value=%s base units, nonce=%x, recovers to buyer %s",
		final.Value, final.Nonce, rec.Hex())

	// ── Funding boundary ────────────────────────────────────────────────────────────
	usdc, err := f.BalanceOfUSDC(ctx, f.Address)
	if err != nil {
		t.Fatalf("read USDC balance: %v", err)
	}
	eth, err := f.Client.BalanceAt(ctx, f.Address, nil)
	if err != nil {
		t.Fatalf("read ETH balance: %v", err)
	}
	if usdc.Cmp(final.Value) < 0 || eth.Sign() == 0 {
		t.Skipf("wallet %s holds %s USDC base units / %s wei ETH — ran the FULL cumulative-voucher "+
			"protocol REAL against Circle's live contract up to the funding boundary (signed + "+
			"cryptographically verified real vouchers); skipping the funded on-chain redeem. Fund via "+
			"the Base Sepolia ETH faucet + Circle's Base Sepolia USDC faucet to exercise the redeem.",
			f.Address.Hex(), usdc.String(), eth.String())
	}

	// ── Funded: redeem the FINAL voucher on the REAL contract ───────────────────────
	before, err := f.BalanceOfUSDC(ctx, f.Address)
	if err != nil {
		t.Fatalf("read pre-redeem balance: %v", err)
	}
	receipt, err := f.SubmitPreSignedAuthorization(ctx,
		final.From, final.To, final.Value, final.ValidAfter, final.ValidBefore,
		final.Nonce, final.V, final.R, final.S)
	if err != nil {
		t.Fatalf("live redeem of final cumulative voucher failed (network/faucet; not a CI gate): %v", err)
	}
	if receipt.Status != 1 {
		t.Fatalf("final voucher redeemed but REVERTED (status=%d) tx=%s", receipt.Status, receipt.TxHash.Hex())
	}
	t.Logf("LIVE: final voucher redeemed on-chain, block=%d tx=%s gasUsed=%d",
		receipt.BlockNumber.Uint64(), receipt.TxHash.Hex(), receipt.GasUsed)

	// Self-transfer: USDC balance is net unchanged, independently confirming the receipt
	// reflects a REAL state-changing call against the REAL contract (not a stub).
	after, err := f.BalanceOfUSDC(ctx, f.Address)
	if err != nil {
		t.Fatalf("read post-redeem balance: %v", err)
	}
	if after.Cmp(before) != 0 {
		t.Fatalf("self-redeem changed USDC balance: before=%s after=%s", before, after)
	}

	// The now-used nonce must be single-use: re-submitting the SAME voucher must fail
	// (EIP-3009 authorization-already-used), which is exactly what makes superseding
	// cumulative vouchers mutually exclusive on-chain.
	_, err = f.SubmitPreSignedAuthorization(ctx,
		final.From, final.To, final.Value, final.ValidAfter, final.ValidBefore,
		final.Nonce, final.V, final.R, final.S)
	if err == nil {
		t.Fatalf("re-redeeming a used nonce succeeded — superseding-voucher exclusivity broken")
	}
	t.Logf("LIVE: re-redeem of used nonce correctly rejected: %v", err)
}
