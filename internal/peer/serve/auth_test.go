package serve

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/3dl-dev/freerouter/internal/peer"
)

func edKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func newVerifier(now time.Time) Verifier {
	return Verifier{
		Skew:   30 * time.Second,
		Replay: NewMemReplayGuard(time.Minute),
		Now:    func() time.Time { return now },
	}
}

// ── request envelope: allow + every reject ──────────────────────────────────────────────

func TestEnvelope_VerifiesGenuineRequest(t *testing.T) {
	pub, priv := edKey(t)
	now := time.Unix(1_700_000_000, 0)
	body := []byte(`{"model":"m","messages":[]}`)
	env, err := SignEnvelope(priv, http.MethodPost, "/peer/v1/chat/completions", body, "nonce-1", now.Unix())
	if err != nil {
		t.Fatal(err)
	}
	v := newVerifier(now)
	gotPub, err := v.Verify(http.MethodPost, "/peer/v1/chat/completions", body, env)
	if err != nil {
		t.Fatalf("genuine envelope rejected: %v", err)
	}
	if gotPub != hex.EncodeToString(pub) {
		t.Fatalf("verified pubkey mismatch")
	}
}

func TestEnvelope_RejectsTamperedBody(t *testing.T) {
	_, priv := edKey(t)
	now := time.Unix(1_700_000_000, 0)
	body := []byte(`{"model":"m","tokens":10}`)
	env, _ := SignEnvelope(priv, http.MethodPost, "/p", body, "n", now.Unix())
	// Attacker swaps the body (e.g. to a larger, costlier prompt) but reuses the envelope.
	tampered := []byte(`{"model":"m","tokens":100000}`)
	v := newVerifier(now)
	if _, err := v.Verify(http.MethodPost, "/p", tampered, env); !errors.Is(err, ErrEnvelopeSig) {
		t.Fatalf("tampered body: want ErrEnvelopeSig, got %v", err)
	}
}

func TestEnvelope_RejectsForgedSig(t *testing.T) {
	pub, _ := edKey(t)
	_, priv2 := edKey(t)
	now := time.Unix(1_700_000_000, 0)
	body := []byte(`{}`)
	// Sign with priv2 but CLAIM pub — the classic identity forge.
	env, _ := SignEnvelope(priv2, http.MethodPost, "/p", body, "n", now.Unix())
	env.PubKey = hex.EncodeToString(pub)
	v := newVerifier(now)
	if _, err := v.Verify(http.MethodPost, "/p", body, env); !errors.Is(err, ErrEnvelopeSig) {
		t.Fatalf("forged sig: want ErrEnvelopeSig, got %v", err)
	}
}

func TestEnvelope_RejectsStaleTimestamp(t *testing.T) {
	_, priv := edKey(t)
	signed := time.Unix(1_700_000_000, 0)
	body := []byte(`{}`)
	env, _ := SignEnvelope(priv, http.MethodPost, "/p", body, "n", signed.Unix())
	// Verify a full minute later, beyond the 30s skew.
	v := newVerifier(signed.Add(time.Minute))
	if _, err := v.Verify(http.MethodPost, "/p", body, env); !errors.Is(err, ErrEnvelopeStale) {
		t.Fatalf("stale ts: want ErrEnvelopeStale, got %v", err)
	}
}

func TestEnvelope_RejectsReplayedNonce(t *testing.T) {
	_, priv := edKey(t)
	now := time.Unix(1_700_000_000, 0)
	body := []byte(`{}`)
	env, _ := SignEnvelope(priv, http.MethodPost, "/p", body, "nonce-once", now.Unix())
	v := newVerifier(now)
	if _, err := v.Verify(http.MethodPost, "/p", body, env); err != nil {
		t.Fatalf("first use should pass: %v", err)
	}
	// Exact same (valid, fresh, well-signed) envelope replayed → rejected on the nonce.
	if _, err := v.Verify(http.MethodPost, "/p", body, env); !errors.Is(err, ErrEnvelopeReplay) {
		t.Fatalf("replay: want ErrEnvelopeReplay, got %v", err)
	}
}

func TestEnvelope_ForgedSigDoesNotBurnVictimNonce(t *testing.T) {
	// A forged envelope must be rejected on the signature BEFORE the nonce is recorded, so an
	// attacker cannot pre-burn a victim's future nonce.
	pubVictim, privVictim := edKey(t)
	_, privAttacker := edKey(t)
	now := time.Unix(1_700_000_000, 0)
	body := []byte(`{}`)
	v := newVerifier(now)

	forged, _ := SignEnvelope(privAttacker, http.MethodPost, "/p", body, "shared-nonce", now.Unix())
	forged.PubKey = hex.EncodeToString(pubVictim) // claim the victim
	if _, err := v.Verify(http.MethodPost, "/p", body, forged); !errors.Is(err, ErrEnvelopeSig) {
		t.Fatalf("forged: want ErrEnvelopeSig, got %v", err)
	}
	// The victim can still legitimately use that nonce — it was never recorded.
	genuine, _ := SignEnvelope(privVictim, http.MethodPost, "/p", body, "shared-nonce", now.Unix())
	if _, err := v.Verify(http.MethodPost, "/p", body, genuine); err != nil {
		t.Fatalf("victim's genuine use should pass (nonce not burned by the forge): %v", err)
	}
}

func TestEnvelope_HeaderRoundTrip(t *testing.T) {
	_, priv := edKey(t)
	now := time.Unix(1_700_000_000, 0)
	body := []byte(`{"x":1}`)
	env, _ := SignEnvelope(priv, http.MethodPost, "/peer/chat", body, "n", now.Unix())
	hdr, err := env.Encode()
	if err != nil {
		t.Fatal(err)
	}
	r, _ := http.NewRequest(http.MethodPost, "http://seller/peer/chat", nil)
	r.Header.Set(HeaderPeerAuth, hdr)
	v := newVerifier(now)
	if _, err := v.VerifyRequest(r, body); err != nil {
		t.Fatalf("header round-trip verify failed: %v", err)
	}
	// Missing header → ErrEnvelopeMissing.
	r2, _ := http.NewRequest(http.MethodPost, "http://seller/peer/chat", nil)
	if _, err := v.VerifyRequest(r2, body); !errors.Is(err, ErrEnvelopeMissing) {
		t.Fatalf("missing header: want ErrEnvelopeMissing, got %v", err)
	}
}

// ── pubkey <-> wallet binding + WalletBook ──────────────────────────────────────────────

// buildBoundAd builds a peer ad whose ed25519 pubkey and secp256k1 settlement wallet are
// cross-signed, then wraps it in a signed Event — the exact shape a real peer publishes.
func buildBoundAd(t *testing.T) (ed25519.PublicKey, peer.Event, common.Address) {
	t.Helper()
	adPub, adPriv := edKey(t)
	wallet := newKey(t)
	pubHex := hex.EncodeToString(adPub)
	walletAddr, sigHex, err := peer.SignWalletBinding(wallet, pubHex)
	if err != nil {
		t.Fatal(err)
	}
	ad := peer.Ad{
		ModelSlug:        "m",
		BaseURL:          "https://peer.example",
		SettlementMode:   "usdc-eip3009",
		ChainID:          "base-sepolia:84532",
		SettlementWallet: walletAddr.Hex(),
		WalletBindingSig: sigHex,
	}
	content, err := json.Marshal(ad)
	if err != nil {
		t.Fatal(err)
	}
	ev, err := peer.Sign(adPriv, peer.Event{Kind: peer.KindPeerAd, CreatedAt: 1, Content: string(content)})
	if err != nil {
		t.Fatal(err)
	}
	return adPub, ev, walletAddr
}

func TestWalletBook_BindsVerifiedAd(t *testing.T) {
	adPub, ev, want := buildBoundAd(t)
	book := NewMemWalletBook()
	if err := book.Bind(ev); err != nil {
		t.Fatalf("bind genuine ad: %v", err)
	}
	got, ok := book.WalletFor(hex.EncodeToString(adPub))
	if !ok {
		t.Fatalf("verified pubkey not in wallet book")
	}
	if got != want {
		t.Fatalf("bound wallet %s != %s", got.Hex(), want.Hex())
	}
}

func TestWalletBook_RejectsTamperedWalletBinding(t *testing.T) {
	_, ev, _ := buildBoundAd(t)
	// Swap the declared wallet for a stranger's address — the binding sig no longer recovers to
	// it, so the cross-sign fails and nothing lands in the book.
	ad, _ := peer.ParseAd(ev.Content)
	ad.SettlementWallet = addrOf(newKey(t)).Hex()
	raw, _ := json.Marshal(ad)
	ev.Content = string(raw) // this also invalidates the ed25519 Event sig — bind must reject
	book := NewMemWalletBook()
	if err := book.Bind(ev); err == nil {
		t.Fatalf("a tampered wallet binding must be rejected")
	}
}

func TestBoundWallet_RejectsWrongPubkey(t *testing.T) {
	// A binding cross-signed for pubkey A must not validate under pubkey B.
	_, ev, _ := buildBoundAd(t)
	ad, _ := peer.ParseAd(ev.Content)
	otherPub, _ := edKey(t)
	if _, err := ad.BoundWallet(hex.EncodeToString(otherPub)); err == nil {
		t.Fatalf("binding must not validate under a different pubkey")
	}
}
