package peer

import (
	"crypto/ecdsa"
	crand "crypto/rand"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/crypto"
)

// This file is the BUYER-SIDE settlement instrument for federated peer inference
// (docs/design/federation-settlement.md, revision R1): a USDC EIP-3009
// `transferWithAuthorization` CUMULATIVE-AMOUNT voucher. It lives in internal/peer,
// never in the adapter and never in metering/ — settlement is a peer-wire concern.
//
// ── The cumulative / superseding scheme (R1) ────────────────────────────────────────
// The buyer signs one voucher PER SETTLEMENT WINDOW as a stream is served. Every voucher
// in a window carries the SAME (from, to, validAfter, validBefore, nonce) and an
// INCREASING `value` — the running total owed to that seller for the window. The seller
// holds each as an independently redeemable instrument and redeems only the FINAL
// (highest-value) one.
//
// Why the same nonce supplies "replace-with-higher-total" for free in v1: vanilla
// EIP-3009 authorization nonces are SINGLE-USE on-chain (the token records used nonces),
// so at most ONE voucher per window is ever redeemable. Sharing the nonce across a
// window's escalating vouchers therefore makes them mutually exclusive — the seller
// picks exactly one, and picking the final (highest) one is the rational choice. This is
// the "superseding cumulative" semantic without any custom claims-registry contract. The
// thin per-payer claims-registry the design mentions is only needed to redeem
// INTERMEDIATE vouchers and still supersede them later (multi-redemption within one
// nonce); that is deferred with the escrow-contract tier and NOT built here (R1 scopes
// v1 to redeem-only-final).

// EIP-3009 / EIP-712 type hashes. These are PUBLISHED constants of the standards, pinned
// here as independent anchors (voucher_test.go asserts the code recomputes them):
//
//   - TransferWithAuthorizationTypehash is EIP-3009's canonical
//     keccak256("TransferWithAuthorization(address from,address to,uint256 value,uint256
//     validAfter,uint256 validBefore,bytes32 nonce)") — the value the EIP-3009 spec and
//     Circle's FiatTokenV2 both publish.
//   - EIP712DomainTypehash is the ubiquitous
//     keccak256("EIP712Domain(string name,string version,uint256 chainId,address
//     verifyingContract)").
var (
	transferWithAuthorizationTypeString = "TransferWithAuthorization(address from,address to,uint256 value,uint256 validAfter,uint256 validBefore,bytes32 nonce)"
	eip712DomainTypeString              = "EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)"
)

// EIP3009Domain is the EIP-712 domain a voucher is bound to — Circle's FiatTokenV2
// values for a given USDC deployment. For Circle's Base Sepolia testnet USDC this is
// {Name:"USDC", Version:"2", ChainID:84532, VerifyingContract:0x036C…}.
type EIP3009Domain struct {
	Name              string
	Version           string
	ChainID           *big.Int
	VerifyingContract common.Address
}

// Separator computes the EIP-712 domainSeparator for this domain, hand-rolled from the
// encoding rules (keccak of the dynamic string members, uint256 chainId, left-padded
// address) — deliberately INDEPENDENT of go-ethereum's apitypes encoder, which the tests
// use as an oracle to cross-check.
func (d EIP3009Domain) Separator() common.Hash {
	var buf []byte
	buf = append(buf, crypto.Keccak256([]byte(eip712DomainTypeString))...)
	buf = append(buf, crypto.Keccak256([]byte(d.Name))...)
	buf = append(buf, crypto.Keccak256([]byte(d.Version))...)
	buf = append(buf, u256(d.ChainID)...)
	buf = append(buf, common.LeftPadBytes(d.VerifyingContract.Bytes(), 32)...)
	return common.BytesToHash(crypto.Keccak256(buf))
}

// Authorization is the tuple an EIP-3009 transferWithAuthorization signs over. `Value` is
// the CUMULATIVE amount (base units, 6 decimals for USDC) owed to `To` for the current
// settlement window.
type Authorization struct {
	From        common.Address
	To          common.Address
	Value       *big.Int
	ValidAfter  *big.Int
	ValidBefore *big.Int
	Nonce       [32]byte
}

// StructHash is keccak256(TWA_TYPEHASH ++ abi.encode(from,to,value,validAfter,
// validBefore,nonce)) — hand-rolled, independent of apitypes.
func (a Authorization) StructHash() common.Hash {
	var buf []byte
	buf = append(buf, crypto.Keccak256([]byte(transferWithAuthorizationTypeString))...)
	buf = append(buf, common.LeftPadBytes(a.From.Bytes(), 32)...)
	buf = append(buf, common.LeftPadBytes(a.To.Bytes(), 32)...)
	buf = append(buf, u256(a.Value)...)
	buf = append(buf, u256(a.ValidAfter)...)
	buf = append(buf, u256(a.ValidBefore)...)
	buf = append(buf, a.Nonce[:]...)
	return common.BytesToHash(crypto.Keccak256(buf))
}

// Digest is the final EIP-712 signing digest: keccak256(0x1901 ++ domainSeparator ++
// structHash).
func (a Authorization) Digest(domain EIP3009Domain) common.Hash {
	sep := domain.Separator()
	sh := a.StructHash()
	pre := append([]byte{0x19, 0x01}, sep.Bytes()...)
	pre = append(pre, sh.Bytes()...)
	return common.BytesToHash(crypto.Keccak256(pre))
}

// Voucher is a signed cumulative EIP-3009 authorization ready to hand to a seller (who
// submits it as transferWithAuthorization to redeem). It is the Authorization plus its
// (v, r, s) and the domain it was bound to.
type Voucher struct {
	Authorization
	Domain EIP3009Domain
	V      uint8
	R      [32]byte
	S      [32]byte
}

// Signer holds the BUYER's secp256k1 key and the USDC EIP-712 domain, and mints
// cumulative vouchers. The key never leaves the process; only signatures cross the wire.
type Signer struct {
	key    *ecdsa.PrivateKey
	from   common.Address
	domain EIP3009Domain
}

// NewSigner binds a private key to a USDC domain. The signer's From address is derived
// from the key.
func NewSigner(key *ecdsa.PrivateKey, domain EIP3009Domain) *Signer {
	return &Signer{key: key, from: crypto.PubkeyToAddress(key.PublicKey), domain: domain}
}

// From is the buyer address vouchers are drawn from.
func (s *Signer) From() common.Address { return s.from }

// Sign produces a cumulative voucher: `value` base units authorized to `to`, valid until
// `validBefore` (unix seconds), under `nonce`. Callers keep `nonce` constant and raise
// `value` across a settlement window to get superseding cumulative semantics.
func (s *Signer) Sign(to common.Address, value *big.Int, validBefore int64, nonce [32]byte) (Voucher, error) {
	if value == nil || value.Sign() < 0 {
		return Voucher{}, fmt.Errorf("peer: voucher value must be non-negative")
	}
	auth := Authorization{
		From:        s.from,
		To:          to,
		Value:       new(big.Int).Set(value),
		ValidAfter:  big.NewInt(0),
		ValidBefore: big.NewInt(validBefore),
		Nonce:       nonce,
	}
	digest := auth.Digest(s.domain)
	sig, err := crypto.Sign(digest.Bytes(), s.key)
	if err != nil {
		return Voucher{}, fmt.Errorf("peer: sign voucher: %w", err)
	}
	var r, ss [32]byte
	copy(r[:], sig[0:32])
	copy(ss[:], sig[32:64])
	return Voucher{
		Authorization: auth,
		Domain:        s.domain,
		V:             sig[64] + 27,
		R:             r,
		S:             ss,
	}, nil
}

// Recover returns the address that signed v, recomputing the digest from the voucher's
// own fields. A seller uses this to confirm a voucher was drawn from the expected buyer
// wallet before honoring it; the tests use it as an independent signature check.
func (v Voucher) Recover() (common.Address, error) {
	digest := v.Authorization.Digest(v.Domain)
	sig := make([]byte, 65)
	copy(sig[0:32], v.R[:])
	copy(sig[32:64], v.S[:])
	if v.V < 27 {
		return common.Address{}, fmt.Errorf("peer: voucher v=%d out of range", v.V)
	}
	sig[64] = v.V - 27
	pub, err := crypto.SigToPub(digest.Bytes(), sig)
	if err != nil {
		return common.Address{}, fmt.Errorf("peer: recover voucher signer: %w", err)
	}
	return crypto.PubkeyToAddress(*pub), nil
}

// NewNonce mints a random 32-byte EIP-3009 authorization nonce — one per settlement
// window (kept constant while the window's cumulative value climbs).
func NewNonce() ([32]byte, error) {
	var n [32]byte
	if _, err := crand.Read(n[:]); err != nil {
		return n, fmt.Errorf("peer: nonce: %w", err)
	}
	return n, nil
}

// u256 renders a non-negative big.Int as a 32-byte big-endian word (EIP-712 uint256).
func u256(v *big.Int) []byte {
	return math.U256Bytes(new(big.Int).Set(v))
}
