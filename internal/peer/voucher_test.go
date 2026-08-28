package peer

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	ethmath "github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/signer/core/apitypes"
)

// ── Golden EIP-712 voucher vectors ──────────────────────────────────────────────────
//
// INDEPENDENCE OF EXPECTED VALUES (done-condition (a)): none of the expected values below
// is produced by the voucher signing/encoding code under test. Their provenance:
//
//   - wantTWATypehash / wantDomainTypehash: PUBLISHED constants of EIP-3009 and EIP-712.
//     The EIP-3009 spec and Circle's FiatTokenV2 both publish
//     0x7c7c6cdb…1a2267 as TRANSFER_WITH_AUTHORIZATION_TYPEHASH; 0x8b73c3c6…400f is the
//     ubiquitous EIP712Domain typehash. External authority, not our code.
//   - wantFrom: 0x7E5F…95Bdf is the well-known address of secp256k1 private key 0x01
//     (any Ethereum tool derives it). External authority.
//   - wantDomainSep / wantStructHash / wantDigest / wantSig{R,S,V}: generated ONCE by an
//     INDEPENDENT encoder — go-ethereum's high-level apitypes.TypedData typed-data hasher
//     plus crypto.Sign over the fixed key — a DIFFERENT code path than voucher.go's
//     hand-rolled encodeData. The test additionally re-derives them live via apitypes as a
//     second oracle, and recovers the signer address, so a regression in the code under
//     test cannot silently match a value it itself produced.
const (
	wantTWATypehash    = "0x7c7c6cdb67a18743f49ec6fa9b35f50d52ed05cbed4cc592e13b44501c1a2267"
	wantDomainTypehash = "0x8b73c3c69bb8fe3d512ecc4cf759cc79239f7b179b0ffacaa9a75d522b39400f"
	wantFrom           = "0x7E5F4552091A69125d5DfCb7b8C2659029395Bdf"
	wantDomainSep      = "0x71f17a3b2ff373b803d70a5a07c046c1a2bc8e89c09ef722fcb047abe94c9818"
	wantStructHash     = "0xa055a2024795c07f8287895910ae84d90141e613d7c7a07f0b392458cc423bda"
	wantDigest         = "0xfa1c6e6324a01d2f670ff2860ffd3b94827fc7627d2b93cc4f3c030fd54d9431"
	wantSigR           = "0xaa916b01fc72a461a66f432c6df401101e9419e8e74d8acf81ee8ea4c286b4ce"
	wantSigS           = "0x4ecc499adb7f9d1db67106fdf08c103b42affdcfdbb7f2299be3365f09efa1cf"
	wantSigV           = 27
)

func fixedKey(t *testing.T) (from common.Address) {
	t.Helper()
	kb := make([]byte, 32)
	kb[31] = 1
	key, err := crypto.ToECDSA(kb)
	if err != nil {
		t.Fatalf("fixed key: %v", err)
	}
	return crypto.PubkeyToAddress(key.PublicKey)
}

func testDomain() EIP3009Domain {
	return EIP3009Domain{
		Name:              "USDC",
		Version:           "2",
		ChainID:           big.NewInt(84532),
		VerifyingContract: common.HexToAddress("0x036CbD53842c5426634e7929541eC2318f3dCF7e"),
	}
}

func testAuth(from common.Address) Authorization {
	var nonce [32]byte
	for i := range nonce {
		nonce[i] = byte(i + 1)
	}
	return Authorization{
		From:        from,
		To:          common.HexToAddress("0x000000000000000000000000000000000000dEaD"),
		Value:       big.NewInt(123456),
		ValidAfter:  big.NewInt(0),
		ValidBefore: big.NewInt(1893456000),
		Nonce:       nonce,
	}
}

// TestVoucher_PublishedTypehashes pins the hand-rolled type strings to the PUBLISHED
// standard constants — the external authority anchor.
func TestVoucher_PublishedTypehashes(t *testing.T) {
	gotTWA := "0x" + common.Bytes2Hex(crypto.Keccak256([]byte(transferWithAuthorizationTypeString)))
	if gotTWA != wantTWATypehash {
		t.Fatalf("TransferWithAuthorization typehash = %s, want published %s", gotTWA, wantTWATypehash)
	}
	gotDom := "0x" + common.Bytes2Hex(crypto.Keccak256([]byte(eip712DomainTypeString)))
	if gotDom != wantDomainTypehash {
		t.Fatalf("EIP712Domain typehash = %s, want published %s", gotDom, wantDomainTypehash)
	}
}

// TestVoucher_GoldenHashes pins the hand-rolled domain separator, struct hash, and final
// digest to independent expected values, AND cross-checks them against apitypes (a second,
// independent typed-data encoder) computed live in-test.
func TestVoucher_GoldenHashes(t *testing.T) {
	from := fixedKey(t)
	if from.Hex() != wantFrom {
		t.Fatalf("fixed key address = %s, want %s", from.Hex(), wantFrom)
	}
	domain := testDomain()
	auth := testAuth(from)

	if got := domain.Separator().Hex(); got != wantDomainSep {
		t.Errorf("domain separator = %s, want %s", got, wantDomainSep)
	}
	if got := auth.StructHash().Hex(); got != wantStructHash {
		t.Errorf("struct hash = %s, want %s", got, wantStructHash)
	}
	if got := auth.Digest(domain).Hex(); got != wantDigest {
		t.Errorf("digest = %s, want %s", got, wantDigest)
	}

	// Second independent oracle: go-ethereum apitypes typed-data hasher (a DIFFERENT
	// encoder than voucher.go's hand-rolled encodeData).
	oSep, oStruct, oDigest := apitypesReference(t, domain, auth)
	if domain.Separator() != oSep {
		t.Errorf("domain separator disagrees with apitypes oracle: hand=%s apitypes=%s", domain.Separator().Hex(), oSep.Hex())
	}
	if auth.StructHash() != oStruct {
		t.Errorf("struct hash disagrees with apitypes oracle: hand=%s apitypes=%s", auth.StructHash().Hex(), oStruct.Hex())
	}
	if auth.Digest(domain) != oDigest {
		t.Errorf("digest disagrees with apitypes oracle: hand=%s apitypes=%s", auth.Digest(domain).Hex(), oDigest.Hex())
	}
}

// TestVoucher_GoldenSignature pins the exact (v, r, s) the Signer produces for the fixed
// key + fixed authorization, and independently confirms it recovers to the signer.
func TestVoucher_GoldenSignature(t *testing.T) {
	kb := make([]byte, 32)
	kb[31] = 1
	key, err := crypto.ToECDSA(kb)
	if err != nil {
		t.Fatalf("fixed key: %v", err)
	}
	signer := NewSigner(key, testDomain())

	var nonce [32]byte
	for i := range nonce {
		nonce[i] = byte(i + 1)
	}
	v, err := signer.Sign(common.HexToAddress("0x000000000000000000000000000000000000dEaD"),
		big.NewInt(123456), 1893456000, nonce)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}

	if got := "0x" + common.Bytes2Hex(v.R[:]); got != wantSigR {
		t.Errorf("sig R = %s, want %s", got, wantSigR)
	}
	if got := "0x" + common.Bytes2Hex(v.S[:]); got != wantSigS {
		t.Errorf("sig S = %s, want %s", got, wantSigS)
	}
	if int(v.V) != wantSigV {
		t.Errorf("sig V = %d, want %d", v.V, wantSigV)
	}

	// Independent cryptographic check: the signature must recover to the buyer wallet.
	rec, err := v.Recover()
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if rec.Hex() != wantFrom {
		t.Errorf("recovered signer = %s, want %s", rec.Hex(), wantFrom)
	}
}

// TestVoucher_CumulativeSupersede confirms the superseding-cumulative property the scheme
// relies on: reusing one nonce with a climbing value yields distinct signatures, each
// recovering to the same buyer — the seller can pick the highest.
func TestVoucher_CumulativeSupersede(t *testing.T) {
	kb := make([]byte, 32)
	kb[31] = 7
	key, _ := crypto.ToECDSA(kb)
	signer := NewSigner(key, testDomain())
	nonce, _ := NewNonce()
	to := common.HexToAddress("0x000000000000000000000000000000000000bEEF")

	v1, err := signer.Sign(to, big.NewInt(100), 1893456000, nonce)
	if err != nil {
		t.Fatal(err)
	}
	v2, err := signer.Sign(to, big.NewInt(250), 1893456000, nonce)
	if err != nil {
		t.Fatal(err)
	}
	if v1.R == v2.R && v1.S == v2.S {
		t.Fatalf("escalating cumulative vouchers produced identical signatures")
	}
	if v1.Nonce != v2.Nonce {
		t.Fatalf("superseding vouchers must share one nonce (single-use on-chain => mutually exclusive)")
	}
	for _, v := range []Voucher{v1, v2} {
		rec, err := v.Recover()
		if err != nil {
			t.Fatal(err)
		}
		if rec != signer.From() {
			t.Fatalf("voucher recovered %s, want signer %s", rec.Hex(), signer.From().Hex())
		}
	}
}

// apitypesReference computes the domain separator, struct hash, and digest via
// go-ethereum's apitypes typed-data encoder — the independent oracle.
func apitypesReference(t *testing.T, d EIP3009Domain, a Authorization) (sep, structHash, digest common.Hash) {
	t.Helper()
	td := apitypes.TypedData{
		Types: apitypes.Types{
			"EIP712Domain": {
				{Name: "name", Type: "string"},
				{Name: "version", Type: "string"},
				{Name: "chainId", Type: "uint256"},
				{Name: "verifyingContract", Type: "address"},
			},
			"TransferWithAuthorization": {
				{Name: "from", Type: "address"},
				{Name: "to", Type: "address"},
				{Name: "value", Type: "uint256"},
				{Name: "validAfter", Type: "uint256"},
				{Name: "validBefore", Type: "uint256"},
				{Name: "nonce", Type: "bytes32"},
			},
		},
		PrimaryType: "TransferWithAuthorization",
		Domain: apitypes.TypedDataDomain{
			Name:              d.Name,
			Version:           d.Version,
			ChainId:           (*ethmath.HexOrDecimal256)(d.ChainID),
			VerifyingContract: d.VerifyingContract.Hex(),
		},
		Message: apitypes.TypedDataMessage{
			"from":        a.From.Hex(),
			"to":          a.To.Hex(),
			"value":       a.Value.String(),
			"validAfter":  a.ValidAfter.String(),
			"validBefore": a.ValidBefore.String(),
			"nonce":       a.Nonce[:],
		},
	}
	ds, err := td.HashStruct("EIP712Domain", td.Domain.Map())
	if err != nil {
		t.Fatalf("apitypes domain: %v", err)
	}
	sh, err := td.HashStruct(td.PrimaryType, td.Message)
	if err != nil {
		t.Fatalf("apitypes struct: %v", err)
	}
	dg := crypto.Keccak256(append([]byte{0x19, 0x01}, append(ds, sh...)...))
	return common.BytesToHash(ds), common.BytesToHash(sh), common.BytesToHash(dg)
}
