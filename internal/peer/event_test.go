package peer_test

// GROUND SOURCE for Event.Sign/Verify: proves the signature is over the event's actual content,
// not a no-op — a tampered event (content changed after signing) fails verification, and an
// honestly-signed one passes. This is what lets the discovery Worker trust ev.PubKey as the
// signer's real identity before ever deriving a vendor slug from it.

import (
	"crypto/ed25519"
	"crypto/rand"
	"testing"

	"github.com/3dl-dev/freerouter/internal/peer"
)

func TestEventSignThenVerify(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	ev, err := peer.Sign(priv, peer.Event{Kind: peer.KindPeerAd, CreatedAt: 1700000000, Content: `{"model_slug":"x"}`})
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	if err := ev.Verify(); err != nil {
		t.Fatalf("honestly-signed event failed to verify: %v", err)
	}
}

func TestEventVerifyRejectsTamperedContent(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	ev, err := peer.Sign(priv, peer.Event{Kind: peer.KindPeerAd, Content: `{"model_slug":"x"}`})
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	ev.Content = `{"model_slug":"x","base_url":"http://attacker.example"}`
	if err := ev.Verify(); err == nil {
		t.Fatal("tampered event content still verified — signature does not commit the content")
	}
}

func TestEventVerifyRejectsWrongSigner(t *testing.T) {
	_, priv1, _ := ed25519.GenerateKey(rand.Reader)
	pub2, _, _ := ed25519.GenerateKey(rand.Reader)
	ev, err := peer.Sign(priv1, peer.Event{Kind: peer.KindPeerAd, Content: `{}`})
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	// Swap in a different identity's pubkey — a forged claim of who signed it.
	ev.PubKey = hexEncode(pub2)
	if err := ev.Verify(); err == nil {
		t.Fatal("event verified under a pubkey that did not sign it")
	}
}

func hexEncode(pub ed25519.PublicKey) string {
	const hexdigits = "0123456789abcdef"
	out := make([]byte, len(pub)*2)
	for i, b := range pub {
		out[i*2] = hexdigits[b>>4]
		out[i*2+1] = hexdigits[b&0x0f]
	}
	return string(out)
}
