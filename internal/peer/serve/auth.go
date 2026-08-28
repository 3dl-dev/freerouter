// Package serve is freerouter's SELLER-SIDE federated-inference surface: the inbound half
// of peer inference (docs/design/federation-seller-serve.md). This instance acts as the
// SELLER — it accepts a federated inference request from a stranger peer buyer, serves the
// completion from its OWN upstream vendor (on the unchanged internal/core Reserve/Settle
// seam), and gets paid per-chunk in incoming EIP-3009 vouchers it withholds delivery
// against. It is NOT a mirror of the buyer side: a seller receiving a stranger's traffic and
// vouchers has none of the buyer's shared-memory shortcuts, so it needs four primitives the
// buyer never required — request-level identity (this file), the pubkey<->wallet binding
// (internal/peer/ad.go), the inverted withhold-gate (serve.go), and structural admission
// with a cross-stream exposure ceiling (guard.go).
//
// This package NEVER touches metering/: the seller's own upstream cost rides the existing
// core Reserve/Settle seam, and the peer credit rides the existing
// peer.CreditSellerPeerEarning primitive. It also NEVER uses core.requireTenant — a nostr
// peer carries no tenant Bearer; its identity is the signed request envelope below.
package serve

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/3dl-dev/freerouter/internal/peer"
)

// HeaderPeerAuth carries the base64(JSON) request envelope. A federated buyer sets it on the
// inbound POST; serve verifies it BEFORE token 1 is generated. It replaces the tenant Bearer
// that the ordinary gateway path (core.requireTenant) uses — a peer has no Bearer.
const HeaderPeerAuth = "X-Freerouter-Peer-Auth"

// Envelope is the signed request-level identity (federation seller-serve §1a). The buyer
// signs method + path + body-hash + nonce + timestamp with its ed25519 ad key (the SAME key
// and SAME primitive as peer.Event's Sign/Verify, here over HTTP request bytes instead of a
// nostr event). It is the admission point: window 1 is otherwise unauthenticated by
// construction (the buyer signs its first VOUCHER only after K tokens), so without this the
// seller would serve — and pay its vendor for — the first window before any proof of who is
// calling. The body hash BINDS the envelope to this exact request body, so a captured
// envelope cannot be replayed over a different (e.g. larger, costlier) prompt.
type Envelope struct {
	PubKey    string `json:"pubkey"` // hex ed25519 — the peer's persistent identity (ad pubkey)
	Nonce     string `json:"nonce"`  // per-request unique; replayed nonces are rejected
	Timestamp int64  `json:"ts"`     // unix seconds; stale timestamps are rejected
	Sig       string `json:"sig"`    // hex ed25519 signature over the canonical fields
}

// envelopeSigningBytes is the canonical serialization the buyer signs and the seller
// re-derives — deliberately the SAME json-array shape peer.Event.signingBytes uses, so the
// verification primitive is identical (ed25519 over a canonical JSON array), only the members
// differ. bodyHashHex is computed by the seller from the ACTUAL request body, never trusted
// from the wire, so the signature commits the caller to the exact bytes served.
func envelopeSigningBytes(method, path, bodyHashHex, nonce string, ts int64) ([]byte, error) {
	return json.Marshal([]any{method, path, bodyHashHex, nonce, ts})
}

// SignEnvelope builds a signed envelope for an outbound request — the buyer half, kept here so
// tests (and, later, the buyer-side federated client) drive the EXACT bytes the seller
// verifies. bodyHash is sha256 of the request body.
func SignEnvelope(priv ed25519.PrivateKey, method, path string, body []byte, nonce string, ts int64) (Envelope, error) {
	pub, ok := priv.Public().(ed25519.PublicKey)
	if !ok || len(pub) != ed25519.PublicKeySize {
		return Envelope{}, errors.New("serve: invalid ed25519 private key")
	}
	bodyHashHex := bodyHashHex(body)
	msg, err := envelopeSigningBytes(method, path, bodyHashHex, nonce, ts)
	if err != nil {
		return Envelope{}, err
	}
	return Envelope{
		PubKey:    hex.EncodeToString(pub),
		Nonce:     nonce,
		Timestamp: ts,
		Sig:       hex.EncodeToString(ed25519.Sign(priv, msg)),
	}, nil
}

// Encode renders an envelope for the HeaderPeerAuth header (base64 of its JSON).
func (e Envelope) Encode() (string, error) {
	raw, err := json.Marshal(e)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(raw), nil
}

// DecodeEnvelope parses a HeaderPeerAuth header value.
func DecodeEnvelope(header string) (Envelope, error) {
	raw, err := base64.StdEncoding.DecodeString(header)
	if err != nil {
		return Envelope{}, fmt.Errorf("serve: envelope header is not base64: %w", err)
	}
	var e Envelope
	if err := json.Unmarshal(raw, &e); err != nil {
		return Envelope{}, fmt.Errorf("serve: malformed envelope: %w", err)
	}
	return e, nil
}

func bodyHashHex(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// ReplayGuard remembers (pubkey, nonce) pairs so a captured envelope cannot be replayed.
// CheckAndRecord is atomic: it returns false (and records) for a first-seen pair, true for a
// replay. Entries older than the freshness window are pruned — a nonce can never be reused
// while its timestamp is still fresh, and once the timestamp is stale the envelope is rejected
// on the timestamp check anyway, so pruning loses no protection.
type ReplayGuard interface {
	CheckAndRecord(pubkeyHex, nonce string, ts time.Time) (replayed bool)
}

// MemReplayGuard is an in-memory ReplayGuard (a single seller instance). ttl should be >= the
// envelope freshness window Verifier uses.
type MemReplayGuard struct {
	ttl  time.Duration
	mu   sync.Mutex
	seen map[string]time.Time // pubkey|nonce -> first-seen wall time
}

// NewMemReplayGuard builds an in-memory replay guard retaining nonces for ttl.
func NewMemReplayGuard(ttl time.Duration) *MemReplayGuard {
	return &MemReplayGuard{ttl: ttl, seen: make(map[string]time.Time)}
}

// CheckAndRecord records (pubkey,nonce) and reports whether it was already present.
func (g *MemReplayGuard) CheckAndRecord(pubkeyHex, nonce string, ts time.Time) bool {
	key := pubkeyHex + "|" + nonce
	g.mu.Lock()
	defer g.mu.Unlock()
	// Opportunistic prune of stale entries.
	for k, t := range g.seen {
		if ts.Sub(t) > g.ttl {
			delete(g.seen, k)
		}
	}
	if _, ok := g.seen[key]; ok {
		return true
	}
	g.seen[key] = ts
	return false
}

// WalletBook resolves a verified request pubkey to the settlement wallet bound to it via a
// cross-signed peer ad (ad.go BoundWallet). The seller's voucher validation requires every
// voucher's signer to recover to exactly this wallet, so a verified request IDENTITY is linked
// to a known PAYING wallet. It is populated by admitting verified ads (Bind); a pubkey with no
// bound wallet cannot be served (there is nobody to be paid).
type WalletBook interface {
	WalletFor(pubkeyHex string) (common.Address, bool)
}

// MemWalletBook is an in-memory WalletBook built by binding verified peer ads.
type MemWalletBook struct {
	mu      sync.RWMutex
	wallets map[string]common.Address
}

// NewMemWalletBook builds an empty wallet book.
func NewMemWalletBook() *MemWalletBook {
	return &MemWalletBook{wallets: make(map[string]common.Address)}
}

// Bind verifies a peer ad event end-to-end and records its pubkey->wallet binding: the
// ed25519 Event signature (pubkey endorses the whole ad, wallet field included) AND the
// secp256k1 wallet-binding signature (wallet asserts it is bound to the pubkey). Only a peer
// that proves BOTH halves lands in the book.
func (b *MemWalletBook) Bind(ev peer.Event) error {
	if err := ev.Verify(); err != nil {
		return fmt.Errorf("serve: bind ad: %w", err)
	}
	ad, err := peer.ParseAd(ev.Content)
	if err != nil {
		return fmt.Errorf("serve: bind ad: %w", err)
	}
	wallet, err := ad.BoundWallet(ev.PubKey)
	if err != nil {
		return fmt.Errorf("serve: bind ad: %w", err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.wallets[ev.PubKey] = wallet
	return nil
}

// WalletFor returns the wallet bound to a pubkey, if any.
func (b *MemWalletBook) WalletFor(pubkeyHex string) (common.Address, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	w, ok := b.wallets[pubkeyHex]
	return w, ok
}

// Common envelope-verification failures. They are distinct so the gateway (B2) can map each to
// the right HTTP status and so tests assert on the specific reason a request was refused.
var (
	ErrEnvelopeMissing = errors.New("serve: request carries no peer auth envelope")
	ErrEnvelopeStale   = errors.New("serve: request envelope timestamp is stale or from the future")
	ErrEnvelopeReplay  = errors.New("serve: request envelope nonce was already used (replay)")
	ErrEnvelopeSig     = errors.New("serve: request envelope signature does not verify")
	ErrEnvelopePubKey  = errors.New("serve: request envelope pubkey is not a valid ed25519 key")
)

// Verifier checks inbound request envelopes. Skew is the maximum absolute clock difference
// tolerated between the envelope timestamp and now; Replay records nonces; Now defaults to
// time.Now.
type Verifier struct {
	Skew   time.Duration
	Replay ReplayGuard
	Now    func() time.Time
}

func (v Verifier) now() time.Time {
	if v.Now != nil {
		return v.Now()
	}
	return time.Now()
}

// Verify authenticates a request envelope over the given method, path, and EXACT body bytes,
// returning the verified peer pubkey (hex). Order is deliberate: cheap structural checks, then
// the timestamp freshness gate, then the ed25519 signature (proving the claimed pubkey holder
// authored these exact bytes), and ONLY THEN the nonce replay record — so a forged envelope
// can never burn a victim's nonce, and a replay of a genuine envelope is caught after its
// signature re-verifies. The body hash is recomputed here from body, never taken from the
// envelope, so the signature is bound to the request actually served.
func (v Verifier) Verify(method, path string, body []byte, e Envelope) (string, error) {
	if e.PubKey == "" || e.Sig == "" || e.Nonce == "" {
		return "", ErrEnvelopeMissing
	}
	pubBytes, err := hex.DecodeString(e.PubKey)
	if err != nil || len(pubBytes) != ed25519.PublicKeySize {
		return "", ErrEnvelopePubKey
	}
	sigBytes, err := hex.DecodeString(e.Sig)
	if err != nil || len(sigBytes) != ed25519.SignatureSize {
		return "", ErrEnvelopeSig
	}
	now := v.now()
	skew := v.Skew
	if skew <= 0 {
		skew = 30 * time.Second
	}
	ts := time.Unix(e.Timestamp, 0)
	if diff := now.Sub(ts); diff > skew || diff < -skew {
		return "", ErrEnvelopeStale
	}
	msg, err := envelopeSigningBytes(method, path, bodyHashHex(body), e.Nonce, e.Timestamp)
	if err != nil {
		return "", err
	}
	if !ed25519.Verify(ed25519.PublicKey(pubBytes), msg, sigBytes) {
		return "", ErrEnvelopeSig
	}
	if v.Replay != nil && v.Replay.CheckAndRecord(e.PubKey, e.Nonce, ts) {
		return "", ErrEnvelopeReplay
	}
	return e.PubKey, nil
}

// VerifyRequest is the HTTP convenience wrapper: it pulls the envelope from HeaderPeerAuth and
// verifies it over r.Method, r.URL.Path, and the already-read body bytes. The caller must read
// (and retain, for forwarding) the body before calling — the envelope binds the body hash, so
// the verified bytes are exactly the bytes served.
func (v Verifier) VerifyRequest(r *http.Request, body []byte) (string, error) {
	h := r.Header.Get(HeaderPeerAuth)
	if h == "" {
		return "", ErrEnvelopeMissing
	}
	e, err := DecodeEnvelope(h)
	if err != nil {
		return "", err
	}
	return v.Verify(r.Method, r.URL.Path, body, e)
}
