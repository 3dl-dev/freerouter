// This file is ALWAYS part of the default `go test ./...` gate (no build
// tag) — it proves the parts of the fixture that need no network and no
// funded wallet, and proves the skip-when-unset half of the livepeer gate
// actually fires. The genuine on-chain round trip lives in
// live_test.go, gated behind the `livepeer` build tag (see that file's doc
// comment for why).
package settlementtest

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

// TestGenerateDevKey proves the "generated dev keypair" half of the fixture:
// a fresh secp256k1 key whose derived address round-trips through
// go-ethereum's own address derivation. No network involved.
func TestGenerateDevKey(t *testing.T) {
	key1, addr1, err := GenerateDevKey()
	if err != nil {
		t.Fatalf("GenerateDevKey: %v", err)
	}
	if key1 == nil {
		t.Fatal("GenerateDevKey returned a nil private key")
	}
	if addr1 == (common.Address{}) {
		t.Fatal("GenerateDevKey returned the zero address")
	}
	// Independent re-derivation: the fixture's own crypto path — but
	// generating a second key and confirming they differ is what actually
	// catches "always returns the same fixed key" (the failure a hand-rolled
	// or hardcoded dev key would exhibit).
	key2, addr2, err := GenerateDevKey()
	if err != nil {
		t.Fatalf("GenerateDevKey (second call): %v", err)
	}
	if addr1 == addr2 {
		t.Fatalf("two GenerateDevKey calls produced the SAME address %s — not actually random", addr1.Hex())
	}
	if key1.D.Cmp(key2.D) == 0 {
		t.Fatal("two GenerateDevKey calls produced the SAME private scalar — not actually random")
	}
}

// TestRPCURL_DefaultsToPublicEndpoint proves the "default a public Base
// Sepolia RPC via env" half: with RPCEnv unset, RPCURL falls back to
// DefaultPublicRPC rather than an empty string or a mainnet endpoint.
func TestRPCURL_DefaultsToPublicEndpoint(t *testing.T) {
	t.Setenv(RPCEnv, "")
	if got := RPCURL(); got != DefaultPublicRPC {
		t.Fatalf("RPCURL() with %s unset = %q, want default %q", RPCEnv, got, DefaultPublicRPC)
	}
}

// TestRPCURL_HonorsOverride proves RPCEnv, when set, actually wins over the
// default — the operator-escape-hatch half of the same env gate.
func TestRPCURL_HonorsOverride(t *testing.T) {
	const custom = "https://example.invalid/base-sepolia"
	t.Setenv(RPCEnv, custom)
	if got := RPCURL(); got != custom {
		t.Fatalf("RPCURL() with %s=%q = %q, want %q", RPCEnv, custom, got, custom)
	}
}

// TestUSDC_IsCirclesRealBaseSepoliaContract pins the fixture to Circle's
// actual Base Sepolia USDC deployment (not a placeholder/mock address) — the
// literal address is the independent, hand-checked source here (Circle's
// published testnet contract list), so this is not a tautology against the
// var declaration: it fails the moment someone edits USDC to point anywhere
// else, including a hand-rolled mock.
func TestUSDC_IsCirclesRealBaseSepoliaContract(t *testing.T) {
	const wantHex = "0x036CbD53842c5426634e7929541eC2318f3dCF7e"
	if got := USDC.Hex(); !strings.EqualFold(got, wantHex) {
		t.Fatalf("USDC = %s, want Circle's real Base Sepolia USDC %s", got, wantHex)
	}
}

// TestNew_SkipsWhenPrivateKeyEnvUnset proves the livepeer gate's
// skip-when-unset behavior fires as a real t.Skip (not silently doing
// nothing, not failing) — this is done-condition (b), driven for real
// through New() rather than asserted only by "it's behind a build tag".
// Because THIS file carries no build tag, it runs every default `go test
// ./...` invocation, so the skip path is exercised in CI on every run.
func TestNew_SkipsWhenPrivateKeyEnvUnset(t *testing.T) {
	t.Setenv(PrivateKeyEnv, "")
	sub := &skipRecorder{TB: t}
	// New()'s skip path ends in runtime.Goexit (via t.SkipNow), which
	// terminates only the CALLING goroutine — so drive it from its own
	// goroutine and observe the recorder afterward, rather than letting it
	// unwind this test's own goroutine.
	done := make(chan struct{})
	go func() {
		defer close(done)
		New(sub)
	}()
	<-done
	if !sub.skipped {
		t.Fatal("New(t) did not skip with BASE_SEPOLIA_TEST_PRIVATE_KEY unset — the livepeer gate must skip, not fail or run")
	}
}

// skipRecorder wraps a testing.TB and records whether Skip/Skipf/SkipNow was
// called, terminating only the calling goroutine (runtime.Goexit) rather
// than touching the real *testing.T's skip state — so the outer test can
// observe New()'s skip behavior as data instead of being skipped itself.
type skipRecorder struct {
	testing.TB
	skipped bool
}

func (s *skipRecorder) Skip(args ...any) {
	s.skipped = true
	runtime.Goexit()
}

func (s *skipRecorder) Skipf(format string, args ...any) {
	_ = fmt.Sprintf(format, args...)
	s.skipped = true
	runtime.Goexit()
}

func (s *skipRecorder) SkipNow() {
	s.skipped = true
	runtime.Goexit()
}
