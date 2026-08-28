package gateway_test

// GROUND SOURCE (real boot, real HTTP, real seam): drives a signed peer request at the
// mounted POST /v1/peer/chat/completions route on a REAL gateway.Build (the exact
// construction path cmd/freerouter runs), over a REAL SQLite-backed metering runtime. The
// ONLY stand-in is the seller's own upstream vendor (metertest.Upstream, an httptest.Server
// speaking the real OpenAI wire shape) — envelope verification, wallet binding, guard-4
// admission, and the Reserve/Settle egress all run for real, exactly as
// internal/peer/serve/*_test.go already proves the serve package's own logic does.
//
// Expected outcomes are hand-specified (veracity Q1): Reply is 4 words, Window=2, Price=1
// µUSD/token — token 3 (the first token past window 1) requires a voucher covering EXACTLY
// window 1 (2 tokens × 1 µUSD = 2 µUSD), computed here by hand, not by driving the server
// and reading back whatever it produced.

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/3dl-dev/freerouter/internal/gateway"
	"github.com/3dl-dev/freerouter/internal/metertest"
	"github.com/3dl-dev/freerouter/internal/peer"
	"github.com/3dl-dev/freerouter/internal/peer/serve"
)

const peerServeRoute = "/v1/peer/chat/completions"

func testEIP3009Domain() peer.EIP3009Domain {
	return peer.EIP3009Domain{
		Name:              "USDC",
		Version:           "2",
		ChainID:           big.NewInt(84532), // Base Sepolia
		VerifyingContract: common.HexToAddress("0x036CbD53842c5426634e7929541eC2318f3dCF7e"),
	}
}

// peerIdentity is one federated peer's two independent keys: the ed25519 ad/discovery
// pubkey (request-envelope identity) and the secp256k1 settlement wallet (voucher signer),
// cross-signed via a bound peer.Ad exactly as federation-seller-serve §1b requires.
type peerIdentity struct {
	edPub  ed25519.PublicKey
	edPriv ed25519.PrivateKey
	wallet *ecdsa.PrivateKey
}

func newPeerIdentity(t *testing.T) peerIdentity {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	wk, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return peerIdentity{edPub: pub, edPriv: priv, wallet: wk}
}

func (id peerIdentity) pubkeyHex() string { return hex.EncodeToString(id.edPub) }
func (id peerIdentity) walletAddr() common.Address {
	return crypto.PubkeyToAddress(id.wallet.PublicKey)
}

// signedAd builds the cross-signed peer.Event a WalletBook.Bind call needs: the wallet signs
// the pubkey<->wallet binding statement, then the ad pubkey signs the whole Event over the
// Content carrying it (both halves federation-seller-serve §1b requires).
func signedAd(t *testing.T, id peerIdentity) peer.Event {
	t.Helper()
	wallet, sig, err := peer.SignWalletBinding(id.wallet, id.pubkeyHex())
	if err != nil {
		t.Fatalf("sign wallet binding: %v", err)
	}
	ad := peer.Ad{
		ModelSlug:        "echo-1",
		SettlementWallet: wallet.Hex(),
		WalletBindingSig: sig,
	}
	content, err := json.Marshal(ad)
	if err != nil {
		t.Fatalf("marshal ad: %v", err)
	}
	ev := peer.Event{CreatedAt: time.Now().Unix(), Kind: peer.KindPeerAd, Content: string(content)}
	ev, err = peer.Sign(id.edPriv, ev)
	if err != nil {
		t.Fatalf("sign ad event: %v", err)
	}
	if err := ev.Verify(); err != nil {
		t.Fatalf("self-check signed ad event: %v", err)
	}
	return ev
}

// peerServeWireRequest mirrors gateway's unexported peerChatRequest shape on the wire (the
// mount's JSON contract) — declared independently here (this is an external black-box test)
// so a shape drift between the two would fail this test, not hide behind a shared type.
type peerServeWireRequest struct {
	Model    string             `json:"model"`
	Messages []peerServeWireMsg `json:"messages"`
	Vouchers []peer.Voucher     `json:"vouchers,omitempty"`
}

type peerServeWireMsg struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// signedPeerRequest builds the exact request bytes, signs the envelope OVER those exact
// bytes (the envelope binds body-hash — a captured envelope cannot be replayed over a
// different body), and returns the ready-to-send *http.Request.
func signedPeerRequest(t *testing.T, srvURL string, id peerIdentity, wire peerServeWireRequest) *http.Request {
	t.Helper()
	body, err := json.Marshal(wire)
	if err != nil {
		t.Fatalf("marshal wire request: %v", err)
	}
	env, err := serve.SignEnvelope(id.edPriv, http.MethodPost, peerServeRoute, body, "nonce-1", time.Now().Unix())
	if err != nil {
		t.Fatalf("sign envelope: %v", err)
	}
	encoded, err := env.Encode()
	if err != nil {
		t.Fatalf("encode envelope: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, srvURL+peerServeRoute, strings.NewReader(string(body)))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(serve.HeaderPeerAuth, encoded)
	return req
}

// buildPeerServeGateway boots a real gateway with the mounted peer-serve route enabled over
// upstreamURL as the seller's own vendor, with the given ads bound into the wallet book and
// allowlist gating guard-4.
func buildPeerServeGateway(t *testing.T, upstreamURL string, ads []peer.Event, allowlist map[string]bool) *gateway.Gateway {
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
			Payout:               common.HexToAddress("0x00000000000000000000000000000000000BEE"),
			Domain:               testEIP3009Domain(),
			PriceMicro:           1,
			Window:               2,
			Timeout:              2 * time.Second,
			Testnet:              true,
			Allowlist:            allowlist,
			MaxConcurrentPerPeer: 1,
			CeilingMicroPerPeer:  1_000_000,
			Ads:                  ads,
		},
	})
	if err != nil {
		t.Fatalf("gateway.Build: %v", err)
	}
	return gw
}

// TestGateway_PeerServe_AdmittedStreamsThroughSellerEgress is DONE-CONDITION (a): a signed
// peer request at the mounted route passes admission and streams a completion through the
// STUB upstream via the seller's own reservation-gated egress path.
//
// Hand-specified expectation: Reply is 4 words ("alpha bravo charlie delta") — 4
// content-carrying chunks, each one completion token under serve.go's tokensOf convention.
// Window=2, Price=1 µUSD/token, so tokens 1-2 (window 1) are fronted free (federation
// seller-serve §1a: window 1 is unauthenticated-exposure by construction, bounded by
// Guard's ceiling) and token 3 requires a voucher covering EXACTLY 2 µUSD (window 1's
// value). One such voucher is supplied up front, so the whole 4-token stream completes
// with err=nil and all 4 words reach the client.
func TestGateway_PeerServe_AdmittedStreamsThroughSellerEgress(t *testing.T) {
	up := metertest.NewUpstream()
	defer up.Close()
	up.Reply = "alpha bravo charlie delta"

	buyer := newPeerIdentity(t)
	seller := buildPeerServeGateway(t, up.URL(), []peer.Event{signedAd(t, buyer)}, map[string]bool{buyer.pubkeyHex(): true})
	defer seller.Close()

	srv := httptest.NewServer(seller.Handler)
	defer srv.Close()

	var nonce [32]byte
	nonce[0] = 1
	voucher, err := peer.NewSigner(buyer.wallet, testEIP3009Domain()).Sign(
		common.HexToAddress("0x00000000000000000000000000000000000BEE"), // seller's Payout
		big.NewInt(2), // window 1: 2 tokens × 1 µUSD
		time.Now().Add(time.Hour).Unix(),
		nonce,
	)
	if err != nil {
		t.Fatalf("sign voucher: %v", err)
	}

	wire := peerServeWireRequest{
		Model:    modelID,
		Messages: []peerServeWireMsg{{Role: "user", Content: "say hi"}},
		Vouchers: []peer.Voucher{voucher},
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

	body := string(raw)
	for _, word := range []string{"alpha", "bravo", "charlie", "delta"} {
		if !strings.Contains(body, word) {
			t.Errorf("response missing streamed word %q; body: %s", word, body)
		}
	}
	if !strings.Contains(body, "data: [DONE]") {
		t.Errorf("response missing terminal [DONE] sentinel; body: %s", body)
	}
	if strings.Contains(body, `"error"`) {
		t.Errorf("response carries an error event, want a clean completion; body: %s", body)
	}

	// The REAL seller egress ran exactly once against the stub upstream (the reservation-
	// gated Reserve→ChatStream→Settle path — proving this is not a canned/short-circuited
	// reply).
	if got := up.Calls(); got != 1 {
		t.Fatalf("upstream calls = %d, want exactly 1", got)
	}
	if got := up.LastAuthorization(); got != "Bearer "+operatorSecret {
		t.Errorf("upstream Authorization = %q, want the seller's OWN operator credential %q", got, "Bearer "+operatorSecret)
	}
}

// TestGateway_PeerServe_NonAllowlistedPeerRejectedNoUpstreamCall is DONE-CONDITION (b): a
// peer whose envelope verifies and whose wallet is bound (so the ONLY thing that can reject
// it is guard-4 self-ownership) but who is NOT on the operator's testnet allowlist is
// refused at the mount, and the upstream stub is never called — asserted directly on its
// call count, not inferred from the HTTP status alone.
func TestGateway_PeerServe_NonAllowlistedPeerRejectedNoUpstreamCall(t *testing.T) {
	up := metertest.NewUpstream()
	defer up.Close()

	stranger := newPeerIdentity(t) // a REAL peer identity: valid envelope, valid wallet binding
	other := newPeerIdentity(t)    // the only pubkey actually on the operator's allowlist
	seller := buildPeerServeGateway(t, up.URL(),
		[]peer.Event{signedAd(t, stranger), signedAd(t, other)},
		map[string]bool{other.pubkeyHex(): true}, // stranger deliberately absent
	)
	defer seller.Close()

	srv := httptest.NewServer(seller.Handler)
	defer srv.Close()

	wire := peerServeWireRequest{
		Model:    modelID,
		Messages: []peerServeWireMsg{{Role: "user", Content: "say hi"}},
	}
	req := signedPeerRequest(t, srv.URL, stranger, wire)

	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", peerServeRoute, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (guard-4 self-ownership refusal): %s", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), "self-ownership") {
		t.Errorf("refusal reason = %s, want it to name the self-ownership allowlist guard", raw)
	}

	// The load-bearing assertion: admission ran BEFORE any upstream capability existed, so
	// the stub was never reached at all.
	if got := up.Calls(); got != 0 {
		t.Fatalf("upstream calls = %d, want exactly 0 — a guard-4 refusal must never reach the vendor", got)
	}
}
