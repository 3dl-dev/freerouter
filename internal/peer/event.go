// Package peer is freerouter's NOSTR PEER-DISCOVERY package (docs/design/federation-settlement.md
// §1/§2, freerouter-dd9): a signed nostr event advertising "I serve model X at endpoint E, on
// settlement mode+chain C" is adapted into the SAME adapter.Onboarding descriptor shape the
// shipped descriptor-accept pipeline already accepts (internal/onboardsvc: ValidateRaw ->
// onboarding.Gate -> descstore.Put -> catalog.Register), and run through it UNCHANGED. A peer is
// not a parallel onboarding path — it is a descriptor whose TRANSPORT is nostr instead of an HTTP
// POST.
//
// V1 SCOPE (design invariant (2)): this package is discovery-only. It never routes inference
// traffic and never moves settlement value — it only decides whether a peer's ad is ADMITTED as a
// routable catalog entry, reusing the existing onboarding gate (which itself live-probes the
// peer's HTTP endpoint and drives one real metered round-trip — that is the shipped go-live proof,
// not new peer egress/payment code).
package peer

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
)

// KindPeerAd is the nostr event kind freerouter uses for a peer advertisement. It sits in the
// "parameterized replaceable" range by nostr convention (NIP-01); freerouter treats it only as an
// opaque integer tag distinguishing peer ads from any other event a shared relay might carry.
const KindPeerAd = 38500

// Event is freerouter's peer-ad wire event: a minimal, NIP-01-shaped nostr event (pubkey,
// created_at, kind, tags, content, sig).
//
// DELIBERATE SIMPLIFICATION: real nostr signs with secp256k1 Schnorr (BIP-340), which has no
// stdlib or already-vendored implementation in this module (go.mod carries no secp256k1/nostr
// library). This event uses stdlib crypto/ed25519 instead — same event SHAPE, a different
// signature scheme. Swapping to BIP-340 later touches only Sign/Verify below, never the
// discovery-worker or descriptor-pipeline code that consumes a *verified* Event. This is a
// within-authority implementation choice for a discovery-only v1, not a protocol commitment.
type Event struct {
	PubKey    string     `json:"pubkey"`     // hex-encoded ed25519 public key — the peer's persistent identity
	CreatedAt int64      `json:"created_at"` // unix seconds
	Kind      int        `json:"kind"`       // KindPeerAd for a peer advertisement
	Tags      [][]string `json:"tags,omitempty"`
	Content   string     `json:"content"` // JSON-encoded Ad (see ad.go)
	Sig       string     `json:"sig"`     // hex-encoded ed25519 signature over the canonical fields
}

// signingBytes is the canonical byte serialization Sign/Verify operate over — the fields that
// commit the peer to this ad (everything except Sig itself).
func (e Event) signingBytes() ([]byte, error) {
	return json.Marshal([]any{e.PubKey, e.CreatedAt, e.Kind, e.Tags, e.Content})
}

// Sign fills PubKey from priv and sets Sig over the canonical fields. CreatedAt must already be
// set by the caller (a discovery worker never invents a peer's claimed publish time).
func Sign(priv ed25519.PrivateKey, e Event) (Event, error) {
	pub, ok := priv.Public().(ed25519.PublicKey)
	if !ok || len(pub) != ed25519.PublicKeySize {
		return Event{}, errors.New("peer: invalid ed25519 private key")
	}
	e.PubKey = hex.EncodeToString(pub)
	msg, err := e.signingBytes()
	if err != nil {
		return Event{}, fmt.Errorf("peer: sign: %w", err)
	}
	e.Sig = hex.EncodeToString(ed25519.Sign(priv, msg))
	return e, nil
}

// Verify checks the event's signature against its own claimed PubKey — proving the ad was
// actually signed by the holder of that peer identity's private key, not forged or tampered with
// in transit over the relay.
func (e Event) Verify() error {
	pubBytes, err := hex.DecodeString(e.PubKey)
	if err != nil || len(pubBytes) != ed25519.PublicKeySize {
		return fmt.Errorf("peer: pubkey %q is not a valid ed25519 hex key", e.PubKey)
	}
	sigBytes, err := hex.DecodeString(e.Sig)
	if err != nil || len(sigBytes) != ed25519.SignatureSize {
		return fmt.Errorf("peer: sig is not a valid ed25519 hex signature")
	}
	msg, err := e.signingBytes()
	if err != nil {
		return fmt.Errorf("peer: verify: %w", err)
	}
	if !ed25519.Verify(ed25519.PublicKey(pubBytes), msg, sigBytes) {
		return errors.New("peer: signature verification failed")
	}
	return nil
}

// Tag returns the first tag value for the given key ("chain_id", "d", ...), NIP-01 style
// ["key", "value", ...].
func (e Event) Tag(key string) (string, bool) {
	for _, t := range e.Tags {
		if len(t) >= 2 && t[0] == key {
			return t[1], true
		}
	}
	return "", false
}
