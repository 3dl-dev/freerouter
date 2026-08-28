package gateway_test

// CAPSTONE (freerouter-49d): the end-to-end federated-inference proof that composes every
// piece B1-B3 already built into ONE two-instance flow, exactly as a real self-hoster's
// buyer instance and a real self-hoster's seller instance would run it:
//
//   SELLER = a REAL gateway.Build (PeerServe enabled — peer_serve.go, the exact mount
//   cmd/freerouter runs) with its own catalog + upstream vendor and the buyer's ad pubkey in
//   its testnet self-ownership allowlist (guard.go's guard-4).
//
//   BUYER  = a real peer identity (ed25519 ad key + secp256k1 settlement wallet) that signs
//   the request envelope (serve/auth.go) and a REAL escalating cumulative EIP-3009 voucher
//   series via the UNCHANGED buyer-side settlement primitives (settlement.go's StreamSettler
//   wrapping voucher.go's Signer — the SAME code TestLive_CumulativeVoucherStreamRedeem
//   exercises against the real chain).
//
// The seller's inverted withhold-gate (serve.go) paces delivery against the incoming
// vouchers, and at stream close redeems the final voucher and credits its OWN earning
// balance through the REAL peer.CreditSellerPeerEarning -> Meter.Balance seam (the identical
// primitive credit_test.go proves in isolation) — read back here through Meter.Balance, not
// an internal counter this file set.
//
// ── Why the buyer pre-signs instead of streaming vouchers live ─────────────────────────
// The mounted wire protocol (peer_serve.go's peerChatRequest) carries vouchers ONLY in the
// initial POST body — there is no mid-stream voucher channel back to the seller in this base
// (a bidirectional peer transport, if ever needed, is a separate, larger item — out of this
// capstone's scope). So the buyer drives StreamSettler.Gate over a SYNTHETIC
// token-by-token replay of the EXACT reply its seller's stub upstream will produce (known
// upfront, since this is a controlled test), minting the SAME escalating voucher series it
// would mint watching a live stream, then hands the whole series to the seller upfront. Every
// voucher is genuinely signed EIP-712 and independently re-verified end-to-end by the
// seller's OWN VoucherValidator (validate.go) exactly as a live delivery would be — nothing
// about signing or verification is faked, only the transport's timing.
//
// ── What's real vs. stubbed here ────────────────────────────────────────────────────────
// REAL: gateway.Build, the mounted HTTP route, envelope signing/verification, wallet
// binding, guard-4 admission, the seller's reservation-gated egress to its own upstream, the
// buyer's StreamSettler/Signer/Allocator, the seller's VoucherValidator + withhold-gate, and
// peer.CreditSellerPeerEarning's REAL credit into a REAL metering.Runtime read back via
// Meter.Balance.
// STUBBED: ONLY the on-chain submit — recordingRedeemer below records the voucher and
// returns success without touching any chain. That is the ONE thing the funded livepeer
// variant (peer_serve_e2e_livepeer_test.go, `-tags livepeer`) swaps for a REAL Base Sepolia
// transferWithAuthorization against the SAME wiring proven here.

import (
	"context"
	"crypto/ecdsa"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"math/big"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/gateway"
	"github.com/3dl-dev/freerouter/internal/metertest"
	"github.com/3dl-dev/freerouter/internal/peer"
)

// recordingRedeemer is THE stand-in in this file: an on-chain submit stub that records every
// voucher it is asked to redeem and always succeeds, with zero chain interaction. It exists so
// the wiring around a real Redeemer (gate -> redeem -> credit) is proven reachable and correct
// in the default `go test ./...` gate; peer_serve_e2e_livepeer_test.go swaps it for the real
// Base-Sepolia fixture behind the `livepeer` build tag.
type recordingRedeemer struct {
	mu    sync.Mutex
	calls []peer.Voucher
}

func (r *recordingRedeemer) Redeem(_ context.Context, v peer.Voucher) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, v)
	return nil
}

func (r *recordingRedeemer) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

// newPeerIdentityWithWallet builds a peer identity like newPeerIdentity, but binds a
// CALLER-SUPPLIED settlement wallet key instead of generating one — so the livepeer variant
// can make the buyer's settlement wallet the operator's real funded Base-Sepolia dev key
// while the ad/discovery identity is still a fresh, test-local ed25519 key.
func newPeerIdentityWithWallet(t *testing.T, wallet *ecdsa.PrivateKey) peerIdentity {
	t.Helper()
	base := newPeerIdentity(t)
	base.wallet = wallet
	return base
}

// buildPeerServeGatewayFor is buildPeerServeGateway (peer_serve_test.go) generalized with the
// settlement knobs this capstone needs to vary across its always-green and livepeer variants:
// the payout address, the agreed price/window/timeout, and — the whole point — an injectable
// Redeemer, so the SAME construction path serves both the stubbed and the real-chain test.
func buildPeerServeGatewayFor(t *testing.T, upstreamURL string, ads []peer.Event, allowlist map[string]bool, payout common.Address, priceMicro int64, window int, timeout time.Duration, redeemer peer.Redeemer) *gateway.Gateway {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "meter.db")
	gw, err := gateway.Build(t.Context(), gateway.Config{
		Backend:    "sqlite",
		DSN:        dsn,
		ListenAddr: ":0",
		Providers: []gateway.ProviderConfig{{
			Onboarding:     mockOnboarding(upstreamURL),
			OperatorSecret: operatorSecret,
		}},
		PeerServe: gateway.PeerServeConfig{
			Enabled:              true,
			Payout:               payout,
			Domain:               testEIP3009Domain(),
			PriceMicro:           priceMicro,
			Window:               window,
			Timeout:              timeout,
			Testnet:              true,
			Allowlist:            allowlist,
			MaxConcurrentPerPeer: 1,
			CeilingMicroPerPeer:  1_000_000,
			Ads:                  ads,
			Redeemer:             redeemer,
		},
	})
	if err != nil {
		t.Fatalf("gateway.Build: %v", err)
	}
	return gw
}

// buyerSignVouchers drives the REAL buyer-side settlement gate (settlement.go's
// StreamSettler, wrapping voucher.go's Signer) over a synthetic replay of `words` — one
// content chunk per word, matching serve.go/settlement.go's shared tokensOf convention (one
// token per chunk carrying non-empty delta content) and metertest.Upstream's own
// whitespace-per-word streaming shape, so the vouchers minted here line up EXACTLY with the
// windows the seller's real stub upstream will actually stream. Window=1 (K=1) and Price=
// priceMicro means the buyer mints one escalating voucher per token, same nonce throughout
// (Ceiling=nil, so no mid-series forced redemption) — the highest voucher returned covers the
// FULL cumulative value of every word passed in. Redeemer is intentionally nil: in this
// design the SELLER submits the final redeem (its own payout is on the line), not the buyer;
// see settlement.go's StreamSettler.Redeemer doc ("forced/final redemption") — the buyer only
// force-redeems mid-stream at ITS OWN exposure ceiling, which this scenario never reaches.
func buyerSignVouchers(t *testing.T, buyer peerIdentity, sellerPayout common.Address, priceMicro int64, words []string) []peer.Voucher {
	t.Helper()
	signer := peer.NewSigner(buyer.wallet, testEIP3009Domain())
	alloc := peer.NewAllocator(big.NewInt(1_000_000))
	var vouchers []peer.Voucher
	settler := &peer.StreamSettler{
		Signer:   signer,
		Seller:   sellerPayout,
		SellerID: "capstone-seller",
		Price:    big.NewInt(priceMicro),
		Window:   1,
		Alloc:    alloc,
		Pay: func(_ context.Context, v peer.Voucher) error {
			vouchers = append(vouchers, v)
			return nil
		},
	}
	gate := settler.Gate(context.Background(), nil)
	for _, w := range words {
		chunk := adapter.ChatChunk{Choices: []adapter.ChunkChoice{{Delta: adapter.Delta{Content: w}}}}
		if err := gate(chunk); err != nil {
			t.Fatalf("buyer settle gate token %q: %v", w, err)
		}
	}
	if err := settler.Close(context.Background()); err != nil {
		t.Fatalf("buyer settle close: %v", err)
	}
	return vouchers
}

// sellerEarningBalanceMicro reads the seller instance's own accrued federation-earning
// balance back through the UNCHANGED meter seam (Meter.Balance) — not an internal counter
// this test set. It mints a fresh read-only key directly onto the operator root account (the
// SAME account peer_serve.go's buildPeerServeMount credits via peer.CreditSellerPeerEarning),
// resolves it, and reads the balance — the identical two-call pattern credit_test.go uses.
func sellerEarningBalanceMicro(t *testing.T, gw *gateway.Gateway) int64 {
	t.Helper()
	ctx := t.Context()
	// Must satisfy metering's key-format validator: "<prefix>-sk-" + exactly 32 hex chars
	// (metering/internal/identity.ValidateKeyFormat). This key is a pure test read handle —
	// it mints no tenant, it just resolves the ALREADY-CREDITED operator root account.
	const rawToken = "e2e49d-sk-11112222333344445555666677778888"
	if err := gw.Runtime.MintKey(ctx, rawToken, gateway.DefaultOperatorRootID, "", metering.RoleTenant, 0, 0); err != nil {
		t.Fatalf("mint seller balance-read key: %v", err)
	}
	tenant, err := gw.Runtime.Meter.Resolve(ctx, rawToken)
	if err != nil {
		t.Fatalf("resolve seller balance-read key: %v", err)
	}
	bal, err := gw.Runtime.Meter.Balance(ctx, tenant)
	if err != nil {
		t.Fatalf("read seller earning balance: %v", err)
	}
	return bal.BalanceMicro
}

// sellerPayoutAddr mints a fresh throwaway payout address for the always-green variant (no
// real funds ever move here, so any address works); the livepeer variant instead uses the
// operator's own funded wallet address as a deliberate self-transfer (matching
// settlement_livepeer_test.go's precedent, so only ONE funded wallet is required).
func sellerPayoutAddr(t *testing.T) common.Address {
	t.Helper()
	k, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("generate payout key: %v", err)
	}
	return crypto.PubkeyToAddress(k.PublicKey)
}

// TestGateway_PeerServe_FederatedRoundTrip_RealSettlement_StubRedeemer is freerouter-49d's
// capstone happy path, done-conditions (a), (d)-wiring, and (e): a real signed peer request,
// a real escalating voucher series, real gated delivery, a (stubbed-chain) redeem, and a real
// credited balance read back through Meter.Balance.
//
// Hand-specified expectation (veracity Q1): Reply = "alpha bravo charlie delta" (4
// content-carrying chunks), Window=1, Price=1 µUSD/token. With K=1 the buyer mints ONE
// escalating voucher per token (values 1,2,3,4, same nonce — see buyerSignVouchers), so by
// the time the stream closes the seller's VoucherValidator has ingested a covering voucher
// for every token including the last, and finalTail() redeems the FULL value: 4 tokens x 1
// µUSD = 4 µUSD. That is the exact seller earning balance asserted below.
func TestGateway_PeerServe_FederatedRoundTrip_RealSettlement_StubRedeemer(t *testing.T) {
	up := metertest.NewUpstream()
	defer up.Close()
	up.Reply = "alpha bravo charlie delta"

	buyer := newPeerIdentity(t)
	payout := sellerPayoutAddr(t)
	redeemer := &recordingRedeemer{}
	seller := buildPeerServeGatewayFor(t, up.URL(),
		[]peer.Event{signedAd(t, buyer)},
		map[string]bool{buyer.pubkeyHex(): true},
		payout, 1, 1, 2*time.Second, redeemer)
	defer seller.Close()

	srv := httptest.NewServer(seller.Handler)
	defer srv.Close()

	words := []string{"alpha", "bravo", "charlie", "delta"}
	vouchers := buyerSignVouchers(t, buyer, payout, 1, words)
	if len(vouchers) != len(words) {
		t.Fatalf("buyer minted %d vouchers, want %d (one per token, K=1)", len(vouchers), len(words))
	}

	wire := peerServeWireRequest{
		Model:    modelID,
		Messages: []peerServeWireMsg{{Role: "user", Content: "say hi"}},
		Vouchers: vouchers,
	}
	req := signedPeerRequest(t, srv.URL, buyer, wire)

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

	// (a) the completion content streamed to the buyer, cleanly, with no error event.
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
		t.Errorf("response carries an error event — the withhold-gate should have been fully covered; body: %s", body)
	}
	if got := up.Calls(); got != 1 {
		t.Fatalf("upstream calls = %d, want exactly 1 (a real, single egress round trip)", got)
	}

	// (d)-wiring: the seller's Redeemer was actually invoked with the FINAL (highest-value)
	// voucher — proving the withhold-gate's redeem-on-close path really ran, not merely the
	// happy-path delivery.
	if got := redeemer.count(); got != 1 {
		t.Fatalf("redeemer invoked %d times, want exactly 1 (the finalized tail voucher at close)", got)
	}
	redeemer.mu.Lock()
	finalVoucher := redeemer.calls[0]
	redeemer.mu.Unlock()
	wantValue := big.NewInt(int64(len(words))) // 1 µUSD/token x 4 tokens
	if finalVoucher.Value.Cmp(wantValue) != 0 {
		t.Fatalf("redeemed voucher value = %s, want %s (full 4-token value — K=1 leaves no free residual)", finalVoucher.Value, wantValue)
	}
	if rec, err := finalVoucher.Recover(); err != nil || rec != buyer.walletAddr() {
		t.Fatalf("redeemed voucher does not recover to the buyer's wallet: recovered=%s err=%v want=%s", rec, err, buyer.walletAddr())
	}

	// (e) the seller was CREDITED the redeemed amount, read back through the REAL meter seam.
	balMicro := sellerEarningBalanceMicro(t, seller)
	if balMicro != int64(len(words)) {
		t.Fatalf("seller earning balance = %d µUSD, want %d (the redeemed voucher's exact value)", balMicro, len(words))
	}
}

// TestGateway_PeerServe_FederatedRoundTrip_UnderVouchered_WithholdGateHalts is done-condition
// (b): proof the withhold-gate actually WITHHOLDS, not merely that a fully-paid stream
// happens to complete. serve.go's coverage rule only requires payment for windows FULLY
// COMPLETED before the next token (the accepted one-window residual), so withholding just the
// LAST voucher still lets the final word through free. The buyer here withholds the LAST TWO
// (keeping only values 1,2, covering tokens 1-3), which crosses a REQUIRED floor before token
// 4 that the remaining vouchers cannot reach: the seller must deliver "alpha bravo charlie"
// and then HALT (a timeout, since no further voucher ever arrives), never emitting "delta". A
// short Timeout keeps the halt fast without weakening the assertion: the seller still waited a
// real window for a real covering voucher before giving up.
func TestGateway_PeerServe_FederatedRoundTrip_UnderVouchered_WithholdGateHalts(t *testing.T) {
	up := metertest.NewUpstream()
	defer up.Close()
	up.Reply = "alpha bravo charlie delta"

	buyer := newPeerIdentity(t)
	payout := sellerPayoutAddr(t)
	redeemer := &recordingRedeemer{}
	seller := buildPeerServeGatewayFor(t, up.URL(),
		[]peer.Event{signedAd(t, buyer)},
		map[string]bool{buyer.pubkeyHex(): true},
		payout, 1, 1, 250*time.Millisecond, redeemer)
	defer seller.Close()

	srv := httptest.NewServer(seller.Handler)
	defer srv.Close()

	words := []string{"alpha", "bravo", "charlie", "delta"}
	all := buyerSignVouchers(t, buyer, payout, 1, words)
	// Withhold the LAST TWO vouchers. serve.go's coverage check only requires payment for
	// windows FULLY COMPLETED before the next token (federation seller-serve's accepted
	// one-window residual) — so withholding only the very last voucher still lets the final
	// word through free (the residual). Withholding the last two crosses a REQUIRED floor
	// (token 4 needs >= value 3 authorized) that the remaining two vouchers (values 1,2)
	// cannot reach, so the gate must halt before "delta".
	underpaid := all[:len(all)-2]

	wire := peerServeWireRequest{
		Model:    modelID,
		Messages: []peerServeWireMsg{{Role: "user", Content: "say hi"}},
		Vouchers: underpaid,
	}
	req := signedPeerRequest(t, srv.URL, buyer, wire)

	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", peerServeRoute, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	// Headers were already flushed (SSE started) before the halt, so status stays 200; the
	// halt reason rides the trailing SSE error event instead — exactly like the seller's
	// documented "streaming already committed" posture (peer_serve.go's handle doc).
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (halt surfaces via trailing SSE error): %s", resp.StatusCode, raw)
	}

	body := string(raw)
	for _, w := range []string{"alpha", "bravo", "charlie"} {
		if !strings.Contains(body, w) {
			t.Errorf("response missing streamed word %q (should have been delivered before the halt); body: %s", w, body)
		}
	}
	// NOTE: every chunk's JSON carries a field literally named "delta" (adapter.ChunkChoice's
	// Delta field) — checking for the bare word "delta" would trivially match that field name
	// on EVERY chunk. Check for the actual streamed CONTENT instead: metertest.Upstream emits
	// a leading space on every word after the first, so the unpaid word's content chunk is
	// `"content":" delta"`.
	if strings.Contains(body, `"content":" delta"`) {
		t.Fatalf("response streamed the UNPAID final word %q — the withhold-gate did not hold; body: %s", "delta", body)
	}
	if !strings.Contains(body, `"error"`) {
		t.Errorf("response missing the trailing halt error event; body: %s", body)
	}
	if !strings.Contains(body, "timeout") {
		t.Errorf("halt error does not name the voucher timeout; body: %s", body)
	}
}
