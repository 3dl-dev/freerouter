//go:build livepeer

// This is freerouter-49d's CAPSTONE real-chain variant: the identical two-instance federated
// flow proven always-green in peer_serve_e2e_test.go, with the ONE stubbed piece there
// (recordingRedeemer) swapped for a REAL Base-Sepolia settlementtest.Fixture — a genuine
// transferWithAuthorization against Circle's live testnet USDC contract, submitted by the
// seller's own withhold-gate at stream close (serve.go's redeemAndCredit), then read back as
// a REAL mined receipt and a REAL credited balance via Meter.Balance.
//
// GATED behind the `livepeer` build tag exactly like internal/settlementtest/live_test.go and
// internal/peer/settlement_livepeer_test.go: NOT part of the default `go test ./...` gate, and
// it SKIPS cleanly (settlementtest.New does the skip) when BASE_SEPOLIA_TEST_PRIVATE_KEY is
// unset, so CI stays green with or without funds.
//
// Only ONE funded wallet is required: the buyer's settlement wallet AND the seller's payout
// address are BOTH the operator's funded dev wallet (a deliberate self-transfer), mirroring
// settlement_livepeer_test.go's own precedent. The seller's real Redeemer pays its OWN gas
// from that same wallet (SubmitPreSignedAuthorization's submitter role) to settle a voucher
// signed by that same wallet as buyer — round-tripping actual value through the actual
// contract without needing a second funded key.
//
// Run against an operator-funded Base Sepolia dev wallet (Base Sepolia ETH for gas + Circle
// testnet USDC):
//
//	BASE_SEPOLIA_TEST_PRIVATE_KEY=... go test -tags livepeer -run TestLive_Gateway_PeerServe ./internal/gateway/...
package gateway_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/core/types"

	"github.com/3dl-dev/freerouter/internal/metertest"
	"github.com/3dl-dev/freerouter/internal/peer"
	"github.com/3dl-dev/freerouter/internal/settlementtest"
)

// liveRedeemer adapts settlementtest.Fixture's ALREADY-SIGNED submit into a peer.Redeemer —
// the seller's real on-chain redeem half of this capstone. f's wallet pays gas (the
// submitter/relayer role, settlementtest.SubmitPreSignedAuthorization's documented posture);
// the voucher's own (from,to,v,r,s) is whatever the buyer signed, which here is the SAME
// funded wallet (self-transfer), so no second funded key is required.
type liveRedeemer struct {
	f *settlementtest.Fixture
	t *testing.T

	receipt *types.Receipt
}

func (r *liveRedeemer) Redeem(ctx context.Context, v peer.Voucher) error {
	receipt, err := r.f.SubmitPreSignedAuthorization(ctx,
		v.From, v.To, v.Value, v.ValidAfter, v.ValidBefore, v.Nonce, v.V, v.R, v.S)
	if err != nil {
		return err
	}
	if receipt.Status != 1 {
		r.t.Fatalf("live redeem reverted (status=%d) tx=%s", receipt.Status, receipt.TxHash.Hex())
	}
	r.receipt = receipt
	r.t.Logf("LIVE: seller redeemed the final voucher on-chain, block=%d tx=%s gasUsed=%d value=%s base units",
		receipt.BlockNumber.Uint64(), receipt.TxHash.Hex(), receipt.GasUsed, v.Value)
	return nil
}

// TestLive_Gateway_PeerServe_FederatedRoundTrip_RealBaseSepoliaRedeem is freerouter-49d's
// fully-real capstone: it drives the EXACT SAME two-instance flow as
// TestGateway_PeerServe_FederatedRoundTrip_RealSettlement_StubRedeemer (peer_serve_e2e_test.go)
// — same seller construction, same buyer settlement path, same withhold-gate — but the
// seller's Redeemer is the REAL Base-Sepolia fixture, so the final voucher is genuinely
// broadcast and mined, and the credited balance this test reads back reflects a REAL
// transferWithAuthorization, not a recorded stub call.
//
// Hand-specified expectation (veracity Q1, unchanged from the stub variant): Reply = "alpha
// bravo charlie delta", Window=1, Price=1 (USDC base unit)/token → the seller redeems a
// voucher of value 4 and its earning balance reads back exactly 4.
func TestLive_Gateway_PeerServe_FederatedRoundTrip_RealBaseSepoliaRedeem(t *testing.T) {
	f := settlementtest.New(t) // skips cleanly if BASE_SEPOLIA_TEST_PRIVATE_KEY is unset

	up := metertest.NewUpstream()
	defer up.Close()
	up.Reply = "alpha bravo charlie delta"

	buyer := newPeerIdentityWithWallet(t, f.PrivateKey) // buyer IS the funded dev wallet
	redeemer := &liveRedeemer{f: f, t: t}
	seller := buildPeerServeGatewayFor(t, up.URL(),
		[]peer.Event{signedAd(t, buyer)},
		map[string]bool{buyer.pubkeyHex(): true},
		f.Address, // seller payout == buyer wallet: a deliberate self-transfer
		1, 1, 30*time.Second, redeemer)
	defer seller.Close()

	srv := httptest.NewServer(seller.Handler)
	defer srv.Close()

	words := []string{"alpha", "bravo", "charlie", "delta"}
	vouchers := buyerSignVouchers(t, buyer, f.Address, 1, words)
	if len(vouchers) != len(words) {
		t.Fatalf("buyer minted %d vouchers, want %d (one per token, K=1)", len(vouchers), len(words))
	}
	final := vouchers[len(vouchers)-1]
	if rec, err := final.Recover(); err != nil || rec != f.Address {
		t.Fatalf("final voucher does not recover to the funded buyer wallet: recovered=%s err=%v want=%s", rec, err, f.Address.Hex())
	}
	t.Logf("LIVE: buyer signed %d real EIP-3009 vouchers over Circle's live Base Sepolia domain, final value=%s",
		len(vouchers), final.Value)

	wire := peerServeWireRequest{
		Model:    modelID,
		Messages: []peerServeWireMsg{{Role: "user", Content: "say hi"}},
		Vouchers: vouchers,
	}
	req := signedPeerRequest(t, srv.URL, buyer, wire)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	req = req.WithContext(ctx)

	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", peerServeRoute, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", resp.StatusCode, raw)
	}

	body := string(raw)
	for _, w := range words {
		if !strings.Contains(body, w) {
			t.Errorf("response missing streamed word %q; body: %s", w, body)
		}
	}
	if !strings.Contains(body, "data: [DONE]") {
		t.Errorf("response missing terminal [DONE] sentinel; body: %s", body)
	}
	if strings.Contains(body, `"error"`) {
		t.Errorf("response carries an error event; body: %s", body)
	}

	if redeemer.receipt == nil {
		t.Fatalf("the seller never submitted a real on-chain redeem — Redeemer.Redeem was not reached")
	}
	if redeemer.receipt.Status != 1 {
		t.Fatalf("on-chain redeem reverted: status=%d tx=%s", redeemer.receipt.Status, redeemer.receipt.TxHash.Hex())
	}
	t.Logf("LIVE: confirmed on-chain receipt tx=%s block=%d", redeemer.receipt.TxHash.Hex(), redeemer.receipt.BlockNumber.Uint64())

	// (e) the seller was CREDITED the redeemed amount, read back through the REAL meter seam
	// (Meter.Balance) — the exact primitive credit_test.go proves in isolation, now proven
	// end-to-end against a REAL mined redemption.
	balMicro := sellerEarningBalanceMicro(t, seller)
	if balMicro != int64(len(words)) {
		t.Fatalf("seller earning balance = %d, want %d (price=1 base-unit x %d tokens, the redeemed voucher's exact value)",
			balMicro, len(words), len(words))
	}
	t.Logf("LIVE: seller earning balance credited to %d (µUSD-equivalent USDC base units) via Meter.Balance", balMicro)
}
