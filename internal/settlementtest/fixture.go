// Package settlementtest is freerouter's reusable TEST FIXTURE for on-chain
// settlement work (federation-settlement.md; underpins the per-chunk EIP-3009
// cumulative-voucher item, freerouter-971). It gives the suite:
//
//   - an RPC endpoint onto Base Sepolia (testnet) — configurable via RPCEnv,
//     defaulting to a public Base Sepolia RPC so no operator secret is needed
//     to exercise the wiring;
//   - a generated dev keypair (GenerateDevKey — pure, no network, always
//     testable); and
//   - a real on-chain round trip against Circle's ACTUAL Base Sepolia USDC
//     contract (USDC below), which implements EIP-3009 transferWithAuthorization
//     — NOT a hand-rolled mock, so downstream voucher tests exercise the
//     genuine primitive.
//
// The on-chain round trip additionally needs a wallet already holding testnet
// ETH (gas) and testnet USDC. Faucet-dripping is not something a test can do
// unattended (rate-limited / CAPTCHA'd), so — exactly like every other live
// probe in this repo (KeyEnv-style: grep 'livevendor') — the funded wallet is
// supplied by the operator via PrivateKeyEnv and the fixture SKIPS cleanly
// when it is unset. New never fails CI: it only skips.
//
// This is test-only infrastructure. It imports "testing" and is meant to be
// IMPORTED by _test.go files; it is never linked into a production binary.
package settlementtest

import (
	"context"
	"crypto/ecdsa"
	crand "crypto/rand"
	"encoding/hex"
	"fmt"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/signer/core/apitypes"
)

const (
	// RPCEnv, when set, overrides DefaultPublicRPC as the Base Sepolia JSON-RPC
	// endpoint. It is NOT a skip gate by itself — the fixture always has an RPC
	// URL (the public default) — it only changes which endpoint is used.
	RPCEnv = "BASE_SEPOLIA_RPC_URL"

	// DefaultPublicRPC is the public Base Sepolia RPC used when RPCEnv is unset.
	DefaultPublicRPC = "https://sepolia.base.org"

	// PrivateKeyEnv is the REFERENCE to the operator-funded Base Sepolia dev
	// wallet (never the secret checked in) — mirrors the KeyEnv idiom used by
	// every live-vendor probe in this repo (grep 'livevendor'). New() SKIPS the
	// calling test when this is unset; that skip is what keeps the default
	// `go test ./...` run always green.
	PrivateKeyEnv = "BASE_SEPOLIA_TEST_PRIVATE_KEY"

	// ChainID is Base Sepolia's chain id.
	ChainID = 84532

	// usdcName / usdcVersion are Circle's FiatTokenV2 EIP-712 domain values for
	// its Base Sepolia USDC deployment — required to build a signature the
	// contract's transferWithAuthorization will accept.
	usdcName    = "USDC"
	usdcVersion = "2"
)

// USDC is Circle's REAL Base Sepolia testnet USDC contract — a genuine
// EIP-3009 (transferWithAuthorization) token, not a mock. Source: Circle's
// published testnet contract addresses for Base Sepolia.
var USDC = common.HexToAddress("0x036CbD53842c5426634e7929541eC2318f3dCF7e")

// usdcABIJSON is the minimal ERC-20 + EIP-3009 subset the fixture drives.
const usdcABIJSON = `[
  {"type":"function","name":"balanceOf","stateMutability":"view",
   "inputs":[{"name":"account","type":"address"}],
   "outputs":[{"name":"","type":"uint256"}]},
  {"type":"function","name":"transferWithAuthorization","stateMutability":"nonpayable",
   "inputs":[
     {"name":"from","type":"address"},
     {"name":"to","type":"address"},
     {"name":"value","type":"uint256"},
     {"name":"validAfter","type":"uint256"},
     {"name":"validBefore","type":"uint256"},
     {"name":"nonce","type":"bytes32"},
     {"name":"v","type":"uint8"},
     {"name":"r","type":"bytes32"},
     {"name":"s","type":"bytes32"}
   ],
   "outputs":[]}
]`

// GenerateDevKey mints a fresh secp256k1 keypair — the "generated dev
// keypair" half of this fixture. It touches no network and is always
// testable, gate or no gate.
func GenerateDevKey() (*ecdsa.PrivateKey, common.Address, error) {
	key, err := crypto.GenerateKey()
	if err != nil {
		return nil, common.Address{}, fmt.Errorf("settlementtest: generate dev key: %w", err)
	}
	return key, crypto.PubkeyToAddress(key.PublicKey), nil
}

// RPCURL returns the configured Base Sepolia RPC endpoint: RPCEnv if set,
// else DefaultPublicRPC.
func RPCURL() string {
	if v := strings.TrimSpace(os.Getenv(RPCEnv)); v != "" {
		return v
	}
	return DefaultPublicRPC
}

// Fixture is the on-chain settlement test harness: a dialed Base Sepolia RPC
// client, the parsed USDC ABI, and the operator-funded dev wallet the
// round-trip test spends from.
type Fixture struct {
	Client     *ethclient.Client
	ChainID    *big.Int
	USDC       common.Address
	ABI        abi.ABI
	PrivateKey *ecdsa.PrivateKey
	Address    common.Address
}

// New dials RPCURL and loads the operator-funded dev wallet from
// PrivateKeyEnv. It SKIPS t (not fails) when PrivateKeyEnv is unset — this is
// the livepeer gate's skip-when-unset half, mirroring KeyEnv-gated live
// vendor probes (grep 'livevendor'). Callers only ever reach this from a file
// built behind the `livepeer` build tag, so under the default `go test ./...`
// (no tags) this code does not even compile in — doubly ensuring CI stays
// green by default.
func New(t testing.TB) *Fixture {
	t.Helper()
	hexKey := strings.TrimSpace(os.Getenv(PrivateKeyEnv))
	if hexKey == "" {
		t.Skipf("%s unset — livepeer Base Sepolia probe skipped (not a CI gate)", PrivateKeyEnv)
	}
	hexKey = strings.TrimPrefix(hexKey, "0x")
	keyBytes, err := hex.DecodeString(hexKey)
	if err != nil {
		t.Fatalf("settlementtest: %s is not valid hex: %v", PrivateKeyEnv, err)
	}
	priv, err := crypto.ToECDSA(keyBytes)
	if err != nil {
		t.Fatalf("settlementtest: %s is not a valid secp256k1 key: %v", PrivateKeyEnv, err)
	}

	rpcURL := RPCURL()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	client, err := ethclient.DialContext(ctx, rpcURL)
	if err != nil {
		t.Fatalf("settlementtest: dial %s: %v", rpcURL, err)
	}

	parsedABI, err := abi.JSON(strings.NewReader(usdcABIJSON))
	if err != nil {
		t.Fatalf("settlementtest: parse USDC ABI: %v", err)
	}

	return &Fixture{
		Client:     client,
		ChainID:    big.NewInt(ChainID),
		USDC:       USDC,
		ABI:        parsedABI,
		PrivateKey: priv,
		Address:    crypto.PubkeyToAddress(priv.PublicKey),
	}
}

// BalanceOfUSDC reads the real on-chain USDC balance (base units, 6
// decimals) of addr via eth_call — no local bookkeeping, ground-source.
func (f *Fixture) BalanceOfUSDC(ctx context.Context, addr common.Address) (*big.Int, error) {
	out := new(big.Int)
	callData, err := f.ABI.Pack("balanceOf", addr)
	if err != nil {
		return nil, fmt.Errorf("settlementtest: pack balanceOf: %w", err)
	}
	res, err := f.Client.CallContract(ctx, ethereum.CallMsg{To: &f.USDC, Data: callData}, nil)
	if err != nil {
		return nil, fmt.Errorf("settlementtest: call balanceOf: %w", err)
	}
	if err := f.ABI.UnpackIntoInterface(&out, "balanceOf", res); err != nil {
		return nil, fmt.Errorf("settlementtest: unpack balanceOf: %w", err)
	}
	return out, nil
}

// TransferWithAuthorization signs a REAL EIP-3009 transferWithAuthorization
// (EIP-712, over Circle's live FiatTokenV2 domain) from f's wallet to `to`
// for `value` base units, submits it as an ordinary transaction against the
// genuine Base Sepolia USDC contract, and waits for the mined receipt. This
// is the trivial round trip the livepeer probe asserts: real signature, real
// broadcast, real on-chain confirmation — nothing mocked.
func (f *Fixture) TransferWithAuthorization(ctx context.Context, to common.Address, value *big.Int) (*types.Receipt, error) {
	var nonce [32]byte
	if _, err := crand.Read(nonce[:]); err != nil {
		return nil, fmt.Errorf("settlementtest: nonce: %w", err)
	}
	validAfter := big.NewInt(0)
	validBefore := big.NewInt(time.Now().Add(1 * time.Hour).Unix())

	v, r, s, err := f.signTransferAuthorization(f.Address, to, value, validAfter, validBefore, nonce)
	if err != nil {
		return nil, fmt.Errorf("settlementtest: sign EIP-3009 authorization: %w", err)
	}

	callData, err := f.ABI.Pack("transferWithAuthorization",
		f.Address, to, value, validAfter, validBefore, nonce, v, r, s)
	if err != nil {
		return nil, fmt.Errorf("settlementtest: pack transferWithAuthorization: %w", err)
	}

	nonceU64, err := f.Client.PendingNonceAt(ctx, f.Address)
	if err != nil {
		return nil, fmt.Errorf("settlementtest: PendingNonceAt: %w", err)
	}
	gasTip, err := f.Client.SuggestGasTipCap(ctx)
	if err != nil {
		return nil, fmt.Errorf("settlementtest: SuggestGasTipCap: %w", err)
	}
	head, err := f.Client.HeaderByNumber(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("settlementtest: HeaderByNumber: %w", err)
	}
	gasFeeCap := new(big.Int).Add(gasTip, new(big.Int).Mul(head.BaseFee, big.NewInt(2)))

	gasLimit, err := f.Client.EstimateGas(ctx, ethereum.CallMsg{From: f.Address, To: &f.USDC, Data: callData})
	if err != nil {
		return nil, fmt.Errorf("settlementtest: EstimateGas: %w", err)
	}

	tx := types.NewTx(&types.DynamicFeeTx{
		ChainID:   f.ChainID,
		Nonce:     nonceU64,
		GasTipCap: gasTip,
		GasFeeCap: gasFeeCap,
		Gas:       gasLimit + gasLimit/5, // headroom
		To:        &f.USDC,
		Data:      callData,
	})
	signer := types.NewLondonSigner(f.ChainID)
	signedTx, err := types.SignTx(tx, signer, f.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("settlementtest: sign tx: %w", err)
	}
	if err := f.Client.SendTransaction(ctx, signedTx); err != nil {
		return nil, fmt.Errorf("settlementtest: send tx: %w", err)
	}

	receipt, err := bind.WaitMined(ctx, f.Client, signedTx)
	if err != nil {
		return nil, fmt.Errorf("settlementtest: wait mined: %w", err)
	}
	if receipt.Status != types.ReceiptStatusSuccessful {
		// A reverted tx (e.g. re-using a spent EIP-3009 nonce) is a real failure
		// the caller MUST see — bind.WaitMined does not error on revert.
		return receipt, fmt.Errorf("settlementtest: transferWithAuthorization reverted (status=%d) tx=%s", receipt.Status, receipt.TxHash.Hex())
	}
	return receipt, nil
}

// SubmitPreSignedAuthorization submits an ALREADY-SIGNED EIP-3009
// transferWithAuthorization (the (v,r,s) minted elsewhere — e.g. internal/peer's
// buyer-side voucher Signer) as an ordinary transaction against the genuine Base Sepolia
// USDC contract, and waits for the mined receipt. Unlike TransferWithAuthorization it
// signs NOTHING itself: it is the on-chain REDEEM half a seller performs against a
// buyer-signed cumulative voucher, so freerouter-971's real round-trip can prove its own
// signatures are contract-valid (not the fixture's). f's wallet pays the gas (the
// submitter/relayer role); `from` is the voucher's signer, which need not equal f.Address.
func (f *Fixture) SubmitPreSignedAuthorization(ctx context.Context, from, to common.Address, value, validAfter, validBefore *big.Int, nonce [32]byte, v uint8, r, s [32]byte) (*types.Receipt, error) {
	callData, err := f.ABI.Pack("transferWithAuthorization",
		from, to, value, validAfter, validBefore, nonce, v, r, s)
	if err != nil {
		return nil, fmt.Errorf("settlementtest: pack transferWithAuthorization: %w", err)
	}

	nonceU64, err := f.Client.PendingNonceAt(ctx, f.Address)
	if err != nil {
		return nil, fmt.Errorf("settlementtest: PendingNonceAt: %w", err)
	}
	gasTip, err := f.Client.SuggestGasTipCap(ctx)
	if err != nil {
		return nil, fmt.Errorf("settlementtest: SuggestGasTipCap: %w", err)
	}
	head, err := f.Client.HeaderByNumber(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("settlementtest: HeaderByNumber: %w", err)
	}
	gasFeeCap := new(big.Int).Add(gasTip, new(big.Int).Mul(head.BaseFee, big.NewInt(2)))

	gasLimit, err := f.Client.EstimateGas(ctx, ethereum.CallMsg{From: f.Address, To: &f.USDC, Data: callData})
	if err != nil {
		return nil, fmt.Errorf("settlementtest: EstimateGas: %w", err)
	}

	tx := types.NewTx(&types.DynamicFeeTx{
		ChainID:   f.ChainID,
		Nonce:     nonceU64,
		GasTipCap: gasTip,
		GasFeeCap: gasFeeCap,
		Gas:       gasLimit + gasLimit/5,
		To:        &f.USDC,
		Data:      callData,
	})
	signedTx, err := types.SignTx(tx, types.NewLondonSigner(f.ChainID), f.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("settlementtest: sign tx: %w", err)
	}
	if err := f.Client.SendTransaction(ctx, signedTx); err != nil {
		return nil, fmt.Errorf("settlementtest: send tx: %w", err)
	}
	receipt, err := bind.WaitMined(ctx, f.Client, signedTx)
	if err != nil {
		return nil, fmt.Errorf("settlementtest: wait mined: %w", err)
	}
	if receipt.Status != types.ReceiptStatusSuccessful {
		// A reverted tx (e.g. re-using a spent EIP-3009 nonce) is a real failure
		// the caller MUST see — bind.WaitMined does not error on revert.
		return receipt, fmt.Errorf("settlementtest: transferWithAuthorization reverted (status=%d) tx=%s", receipt.Status, receipt.TxHash.Hex())
	}
	return receipt, nil
}

// signTransferAuthorization builds Circle FiatTokenV2's EIP-712 typed data
// for TransferWithAuthorization and signs it with f's private key, returning
// the (v, r, s) triple the contract's transferWithAuthorization expects.
func (f *Fixture) signTransferAuthorization(from, to common.Address, value, validAfter, validBefore *big.Int, nonce [32]byte) (uint8, [32]byte, [32]byte, error) {
	typedData := apitypes.TypedData{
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
			Name:              usdcName,
			Version:           usdcVersion,
			ChainId:           (*math.HexOrDecimal256)(f.ChainID),
			VerifyingContract: f.USDC.Hex(),
		},
		Message: apitypes.TypedDataMessage{
			"from":        from.Hex(),
			"to":          to.Hex(),
			"value":       value.String(),
			"validAfter":  validAfter.String(),
			"validBefore": validBefore.String(),
			"nonce":       nonce[:],
		},
	}

	domainSep, err := typedData.HashStruct("EIP712Domain", typedData.Domain.Map())
	if err != nil {
		return 0, [32]byte{}, [32]byte{}, fmt.Errorf("hash domain: %w", err)
	}
	msgHash, err := typedData.HashStruct(typedData.PrimaryType, typedData.Message)
	if err != nil {
		return 0, [32]byte{}, [32]byte{}, fmt.Errorf("hash message: %w", err)
	}
	digest := crypto.Keccak256(append([]byte("\x19\x01"), append(domainSep, msgHash...)...))

	sig, err := crypto.Sign(digest, f.PrivateKey)
	if err != nil {
		return 0, [32]byte{}, [32]byte{}, fmt.Errorf("sign digest: %w", err)
	}
	var r, s [32]byte
	copy(r[:], sig[0:32])
	copy(s[:], sig[32:64])
	v := sig[64] + 27
	return v, r, s, nil
}
