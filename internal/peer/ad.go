package peer

import (
	"crypto/ecdsa"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/adapter/generic"
	"github.com/3dl-dev/freerouter/internal/canonical"
	"github.com/3dl-dev/freerouter/internal/peer/contract"
)

// Ad is the peer advertisement payload carried in an Event's Content — "I serve model X at
// endpoint E, priced P, on settlement mode+chain C" (design federation-settlement.md §1: nostr
// discovery). It is PEER-SIDE DATA the discovery worker adapts into the shipped descriptor
// pipeline's shape; it is never itself a descriptor and carries no metering/tenant concept — it
// mirrors exactly what an operator would otherwise type into the descriptor-accept HTTP endpoint.
type Ad struct {
	ModelSlug     string          `json:"model_slug"` // canonical.Resolve(ModelSlug) becomes the catalog Model.ID (coalesces with local vendors serving the same canonical model); the peer's own wire id stays ModelSlug verbatim on Endpoint.EgressModelID
	DisplayName   string          `json:"display_name"`
	BaseURL       string          `json:"base_url"` // the peer's OpenAI-compatible root (endpoint E)
	ChatPath      string          `json:"chat_path,omitempty"`
	Streaming     string          `json:"streaming,omitempty"` // sse | none
	ContextLength int             `json:"context_length,omitempty"`
	Pricing       adapter.Pricing `json:"pricing"`

	// SettlementMode + ChainID are the MODE ISOLATION fields (design invariant (5)): the peer's
	// settlement rail + chain, e.g. mode="usdc-eip3009" chain_id="base-sepolia:84532". They
	// travel in the ad, NOT in the descriptor pipeline's schema — the discovery worker checks
	// them BEFORE a cross-mode ad ever reaches onboardsvc, so the shipped pipeline stays
	// unchanged and un-aware of settlement modes entirely.
	SettlementMode string `json:"settlement_mode"`
	ChainID        string `json:"chain_id"`

	// SettlementWallet + WalletBindingSig are the IDENTITY-BINDING fields (federation
	// seller-serve §1b). The ad's nostr pubkey (the ed25519 key the Event is signed with,
	// discovery identity) and the secp256k1 SETTLEMENT WALLET (payment identity) are
	// cryptographically INDEPENDENT — nothing in the buyer side ties them. A seller that
	// verifies "request came from pubkey X" still cannot know "which wallet pays" without a
	// link. These fields carry that link, CROSS-SIGNED in both directions:
	//
	//   - The WALLET (secp256k1) signs WalletBindingMessage(pubkeyHex, wallet) — proving
	//     "wallet Y asserts it is bound to nostr pubkey X". WalletBindingSig is that sig.
	//   - The PUBKEY (ed25519) signs the whole Event over this Content (event.go Sign) —
	//     proving "pubkey X endorses wallet Y" (the wallet field is inside the signed body).
	//
	// So a peer proves BOTH halves: it holds the ad key AND controls the wallet. A verified
	// request envelope (serve/auth.go) then resolves pubkey X to the known wallet Y, and the
	// seller's voucher validation requires vouchers whose signer recovers to exactly Y.
	// Empty on a discovery-only (buyer-never-sells) ad — the seller path simply has no wallet
	// to bind and refuses to serve such a peer (there is nobody to be paid).
	SettlementWallet string `json:"settlement_wallet,omitempty"`
	WalletBindingSig string `json:"wallet_binding_sig,omitempty"`
}

// walletBindingPrefix domain-separates the wallet<->pubkey binding statement from any other
// message the settlement wallet's key might ever sign (an EIP-3009 voucher digest, a personal
// message). It is NOT an EIP-712 digest — it is a plain, human-legible statement hashed with
// keccak256 and signed with the same secp256k1 primitive voucher signing uses.
const walletBindingPrefix = "freerouter:peer-wallet-binding:v1"

// WalletBindingMessage is the canonical statement the settlement wallet cross-signs to prove
// it belongs to the ad's nostr pubkey. Both sides recompute it identically; the wallet address
// is lower-cased hex so the string is canonical regardless of checksum casing on the wire.
func WalletBindingMessage(pubkeyHex string, wallet common.Address) []byte {
	return []byte(walletBindingPrefix + "\n" + strings.ToLower(pubkeyHex) + "\n" + strings.ToLower(wallet.Hex()))
}

// SignWalletBinding produces the WalletBindingSig a peer puts in its ad: the settlement
// wallet's secp256k1 key signs keccak256(WalletBindingMessage(pubkeyHex, walletAddr)). It
// returns the derived wallet address (the ad's SettlementWallet) and the 65-byte sig as hex.
// This is the WALLET's half of the cross-sign; the ad's Event.Sign (ed25519) supplies the
// pubkey's half over the whole Content.
func SignWalletBinding(walletKey *ecdsa.PrivateKey, pubkeyHex string) (common.Address, string, error) {
	wallet := crypto.PubkeyToAddress(walletKey.PublicKey)
	digest := crypto.Keccak256(WalletBindingMessage(pubkeyHex, wallet))
	sig, err := crypto.Sign(digest, walletKey)
	if err != nil {
		return common.Address{}, "", fmt.Errorf("peer: sign wallet binding: %w", err)
	}
	return wallet, hex.EncodeToString(sig), nil
}

// BoundWallet verifies the ad's WalletBindingSig against pubkeyHex and returns the bound
// settlement wallet — the ONLY wallet whose vouchers the seller will honor for this peer. It
// checks the wallet's own signature recovers to Ad.SettlementWallet over the canonical binding
// statement, closing the wallet->pubkey half of the cross-sign. The pubkey->wallet half is the
// caller's responsibility: BoundWallet must be reached only for an Event that already passed
// Event.Verify (the ed25519 signature over this Content, wallet field included). With both
// halves checked, request pubkey X is linked to exactly wallet Y.
func (ad Ad) BoundWallet(pubkeyHex string) (common.Address, error) {
	if strings.TrimSpace(ad.SettlementWallet) == "" || strings.TrimSpace(ad.WalletBindingSig) == "" {
		return common.Address{}, fmt.Errorf("peer: ad carries no settlement wallet binding")
	}
	if !common.IsHexAddress(ad.SettlementWallet) {
		return common.Address{}, fmt.Errorf("peer: ad settlement_wallet %q is not an address", ad.SettlementWallet)
	}
	wallet := common.HexToAddress(ad.SettlementWallet)
	sig, err := hex.DecodeString(strings.TrimPrefix(ad.WalletBindingSig, "0x"))
	if err != nil || len(sig) != 65 {
		return common.Address{}, fmt.Errorf("peer: ad wallet_binding_sig is not a 65-byte hex signature")
	}
	digest := crypto.Keccak256(WalletBindingMessage(pubkeyHex, wallet))
	pub, err := crypto.SigToPub(digest, sig)
	if err != nil {
		return common.Address{}, fmt.Errorf("peer: recover wallet binding: %w", err)
	}
	if got := crypto.PubkeyToAddress(*pub); got != wallet {
		return common.Address{}, fmt.Errorf("peer: wallet binding signer %s != declared wallet %s", got, wallet)
	}
	return wallet, nil
}

// ParseAd decodes an Event's Content into an Ad.
func ParseAd(content string) (Ad, error) {
	var ad Ad
	if err := json.Unmarshal([]byte(content), &ad); err != nil {
		return Ad{}, fmt.Errorf("peer: malformed ad content: %w", err)
	}
	return ad, nil
}

// VendorSlug is the catalog vendor id a peer's pubkey resolves to. This is what appears as
// Endpoint.Vendor (internal/catalog) once the ad is admitted — the "vendor=peer:<pubkey>" tag
// the outcome requires.
func VendorSlug(pubkeyHex string) string {
	return "peer:" + pubkeyHex
}

// ToDescriptorSubmission adapts a verified peer ad into the SAME onboardsvc.DescriptorSubmission
// shape the HTTP descriptor-accept endpoint already takes (internal/onboardsvc/descriptor.go) —
// the whole point of "a peer is just a descriptor whose transport is nostr." Nothing downstream of
// this call is peer-specific: ValidateRaw, onboarding.Gate (live probe + seam-metering proof),
// descstore.Put, and catalog.Register all run exactly as they do for an HTTP-submitted descriptor.
//
// secret is the credential the discovery worker stages for the gate's seam-metering proof
// (onboardsvc.Service.Onboard/AcceptDescriptor registers it as the vendor's operator credential
// via GateStager.StageProbe). Auth.Scheme is always "none" here: a nostr peer ad is a discovery
// feed, not a credentialed vendor relationship — the live probe reaches the peer's endpoint with
// no per-request secret, matching a keyless self-host tier the schema already supports.
func (ad Ad) ToDescriptorSubmission(pubkeyHex, secret string) (contract.DescriptorSubmission, error) {
	if strings.TrimSpace(ad.ModelSlug) == "" {
		return contract.DescriptorSubmission{}, fmt.Errorf("peer: ad.model_slug is required")
	}
	if strings.TrimSpace(ad.BaseURL) == "" {
		return contract.DescriptorSubmission{}, fmt.Errorf("peer: ad.base_url is required")
	}
	vendor := VendorSlug(pubkeyHex)
	chatPath := ad.ChatPath
	if chatPath == "" {
		chatPath = "/v1/chat/completions"
	}
	streaming := ad.Streaming
	if streaming == "" {
		streaming = "none"
	}
	// Catalog id: the SHARED CANONICAL author/slug (internal/canonical), NOT a peer-prefixed
	// id — this is what makes a peer's model COALESCE into the same catalog record as any
	// local vendor serving the same canonical model (freerouter-canonical-wire). The peer
	// stays identified as the SOURCE via Endpoint.Vendor (vendor, set below), never via the
	// catalog id. Federation convention: peers advertise canonical author/slug already, so
	// Resolve is normally a pass-through; a peer that still advertises a native/variant slug
	// resolves through the same curated alias table every local adapter uses — no per-peer
	// alias table here.
	catalogID := canonical.Resolve(ad.ModelSlug)

	onb := adapter.Onboarding{
		Provider: adapter.ProviderDescriptor{
			Slug:        vendor,
			DisplayName: ad.DisplayName,
			BaseURL:     ad.BaseURL,
			Auth:        adapter.Auth{Scheme: "none"},
			OpenAICompat: adapter.OpenAICompat{
				ChatCompletionsPath: chatPath,
				Discovery:           generic.DiscoveryStatic,
				Streaming:           streaming,
			},
			DataPolicy: adapter.DataPolicy{Retention: "unknown"},
			// Carried through so the catalog entry a passing ad becomes (freerouter-d9d
			// CROSS-MODE REFUSAL) can be independently re-checked at ROUTING time, in
			// addition to the discovery-time check the Worker already performs (Admit,
			// worker.go) — defense in depth, not a replacement for it.
			SettlementMode:    ad.SettlementMode,
			SettlementChainID: ad.ChainID,
		},
		Models: []adapter.Model{{
			ID:            catalogID,
			CanonicalSlug: catalogID,
			// EgressWire, not Egress: this Onboarding bundle is about to be json.Marshal'd
			// into the DescriptorSubmission's raw body (below) and re-parsed on the other
			// side of onboarding.ValidateRaw — Egress is `json:"-"` and would not survive
			// that round trip. EgressWire is its JSON-serializable carrier; ValidateRaw
			// lifts it back onto Egress right after unmarshalling.
			EgressWire: ad.ModelSlug, // peer's own wire id — what egress POSTs to this peer (freerouter-45f), decoupled from the catalog id
			Name:       ad.ModelSlug,
			ContextLength: ad.ContextLength,
			Architecture:  adapter.Architecture{InputModalities: []string{"text"}, OutputModalities: []string{"text"}},
			Pricing:       ad.Pricing,
			TopProvider:   adapter.TopProvider{ContextLength: ad.ContextLength},
		}},
	}

	raw, err := json.Marshal(onb)
	if err != nil {
		return contract.DescriptorSubmission{}, fmt.Errorf("peer: marshal adapted descriptor: %w", err)
	}
	return contract.DescriptorSubmission{Descriptor: raw, Secret: secret}, nil
}
