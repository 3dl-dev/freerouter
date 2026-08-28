package serve

// GROUND-SOURCE POSTURE (security-surface): the SIGNATURES, the VOUCHER validation, the
// withhold-gate, and the structural admission are the REAL code under test. Only the two
// genuinely-external effects are faked — the seller's own upstream vendor (fakeUpstream, which
// stands in for core/egress.go's reservation-gated stream) and on-chain redemption
// (recRedeemer, which the B3 livepeer e2e swaps for Circle's real Base-Sepolia USDC). Faults
// are injected through the REAL path: a tampered voucher's bytes, a forged signer, a
// non-allowlisted pubkey, a second concurrent stream — never by editing a guard body. The
// credit leg is proven against a REAL metering.Runtime in credit_test.go.

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/peer"
)

// ── shared fixtures ───────────────────────────────────────────────────────────────────

func testDomain() peer.EIP3009Domain {
	return peer.EIP3009Domain{
		Name:              "USDC",
		Version:           "2",
		ChainID:           big.NewInt(84532), // Base Sepolia
		VerifyingContract: common.HexToAddress("0x036CbD53842c5426634e7929541eC2318f3dCF7e"),
	}
}

// altDomain differs only in ChainID — a voucher minted for a DIFFERENT chain must not match
// this instance's settlement mode (cross-mode isolation).
func altDomain() peer.EIP3009Domain {
	d := testDomain()
	d.ChainID = big.NewInt(11155111) // Ethereum Sepolia
	return d
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func addrOf(k *ecdsa.PrivateKey) common.Address { return crypto.PubkeyToAddress(k.PublicKey) }

func fixedNonce(b byte) [32]byte {
	var n [32]byte
	for i := range n {
		n[i] = b
	}
	return n
}

// mkVoucher signs a cumulative voucher with the given key over the given domain — the SAME
// buyer-side primitive (peer.Signer.Sign) the real buyer uses, so the bytes the seller
// validates are genuine, never a hand-forged struct.
func mkVoucher(t *testing.T, key *ecdsa.PrivateKey, domain peer.EIP3009Domain, to common.Address, valueMicro int64, validBefore int64, nonce [32]byte) peer.Voucher {
	t.Helper()
	v, err := peer.NewSigner(key, domain).Sign(to, big.NewInt(valueMicro), validBefore, nonce)
	if err != nil {
		t.Fatalf("sign voucher: %v", err)
	}
	return v
}

func freshBefore() int64 { return time.Now().Add(time.Hour).Unix() }

func contentChunk(s string) adapter.ChatChunk {
	return adapter.ChatChunk{Choices: []adapter.ChunkChoice{{Delta: adapter.Delta{Content: s}}}}
}

// fakeUpstream stands in for the seller's own reservation-gated egress stream. It emits `total`
// single-token chunks, STOPPING the instant the gate (sink) returns an error or ctx is
// cancelled — exactly as Transport/core egress do. `emitted` < `total` after a run proves the
// stream was HALTED mid-generation (not run to EOF); `calls` proves whether upstream was
// reached at all.
type fakeUpstream struct {
	total int
	mu    sync.Mutex
	calls int
	emit  int
}

func (u *fakeUpstream) fn(ctx context.Context, sink func(adapter.ChatChunk) error) error {
	u.mu.Lock()
	u.calls++
	u.mu.Unlock()
	for i := 0; i < u.total; i++ {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if err := sink(contentChunk("x")); err != nil {
			return err
		}
		u.mu.Lock()
		u.emit++
		u.mu.Unlock()
	}
	return nil
}

func (u *fakeUpstream) emitted() int   { u.mu.Lock(); defer u.mu.Unlock(); return u.emit }
func (u *fakeUpstream) callCount() int { u.mu.Lock(); defer u.mu.Unlock(); return u.calls }

type sinkRec struct {
	mu sync.Mutex
	n  int
}

func (r *sinkRec) sink(adapter.ChatChunk) error { r.mu.Lock(); r.n++; r.mu.Unlock(); return nil }
func (r *sinkRec) count() int                   { r.mu.Lock(); defer r.mu.Unlock(); return r.n }

type recRedeemer struct {
	mu       sync.Mutex
	redeemed []peer.Voucher
	err      error
}

func (r *recRedeemer) Redeem(_ context.Context, v peer.Voucher) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return r.err
	}
	r.redeemed = append(r.redeemed, v)
	return nil
}
func (r *recRedeemer) count() int { r.mu.Lock(); defer r.mu.Unlock(); return len(r.redeemed) }

type creditRec struct {
	mu    sync.Mutex
	total int64
	calls int
}

func (c *creditRec) fn(_ context.Context, _ string, amt int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	c.total += amt
	return nil
}
func (c *creditRec) sum() int64 { c.mu.Lock(); defer c.mu.Unlock(); return c.total }

// allowGuard builds a Guard with `peer` self-owned and a generous ceiling, so admission
// succeeds and the gate/voucher logic is what the test exercises.
func allowGuard(peerPub string) *Guard {
	return &Guard{Testnet: true, Allowlist: map[string]bool{peerPub: true}}
}

func mustAdmit(t *testing.T, g *Guard, peerPub string, firstWindow int64) *Admission {
	t.Helper()
	adm, err := g.Admit(peerPub, firstWindow)
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
	return adm
}

// ── (a) chunk K+1 is withheld until voucher(K) verifies — load-bearing BOTH ways ──────

func TestServe_WithholdsChunkKPlus1_NoVoucher(t *testing.T) {
	const pub = "buyerpubA"
	bk := newKey(t)
	payout := addrOf(newKey(t))
	srv := &Server{Payout: payout, Domain: testDomain(), Price: big.NewInt(1), Window: 2, Timeout: 40 * time.Millisecond}

	g := allowGuard(pub)
	adm := mustAdmit(t, g, pub, 2)
	up := &fakeUpstream{total: 5}
	rec := &sinkRec{}
	vouchers := make(chan peer.Voucher, 4) // empty: window 1's voucher never arrives

	err := srv.ServeStream(context.Background(), adm, addrOf(bk), vouchers, up.fn, rec.sink)
	adm.Close()

	if !errors.Is(err, errVoucherTimeout) {
		t.Fatalf("want timeout halt, got %v", err)
	}
	if rec.count() != 2 {
		t.Fatalf("forwarded %d chunks, want exactly the first window (2) — chunk K+1 must be withheld", rec.count())
	}
	if up.emitted() != 2 {
		t.Fatalf("upstream emitted %d, want 2 — generation must HALT at the boundary, not run to EOF", up.emitted())
	}
}

func TestServe_ForwardsChunkKPlus1_AfterVoucherVerifies(t *testing.T) {
	const pub = "buyerpubA"
	bk := newKey(t)
	payout := addrOf(newKey(t))
	srv := &Server{Payout: payout, Domain: testDomain(), Price: big.NewInt(1), Window: 2, Timeout: time.Second,
		Redeemer: &recRedeemer{}, Credit: (&creditRec{}).fn}

	g := allowGuard(pub)
	adm := mustAdmit(t, g, pub, 2)
	up := &fakeUpstream{total: 4}
	rec := &sinkRec{}
	vouchers := make(chan peer.Voucher, 4)
	// The buyer's voucher covering window 1 (2 tokens at price 1) IS present.
	vouchers <- mkVoucher(t, bk, testDomain(), payout, 2, freshBefore(), fixedNonce(1))

	err := srv.ServeStream(context.Background(), adm, addrOf(bk), vouchers, up.fn, rec.sink)
	adm.Close()

	if err != nil {
		t.Fatalf("clean stream errored: %v", err)
	}
	if rec.count() != 4 {
		t.Fatalf("forwarded %d chunks, want all 4 — once voucher(K) verifies, chunk K+1 must flow", rec.count())
	}
}

// ── (b) a bad voucher halts the stream — one reject test per validation failure ─────────

func TestServe_BadVoucherHalts(t *testing.T) {
	const pub = "buyerpubB"
	bk := newKey(t)
	payout := addrOf(newKey(t))
	dom := testDomain()

	cases := []struct {
		name    string
		voucher func(t *testing.T) peer.Voucher
		wantErr error
	}{
		{"forged-signer", func(t *testing.T) peer.Voucher { // signed by a stranger key, not the bound wallet
			return mkVoucher(t, newKey(t), dom, payout, 2, freshBefore(), fixedNonce(1))
		}, ErrVoucherSigner},
		{"wrong-payee", func(t *testing.T) peer.Voucher { // pays a different address, not this seller
			return mkVoucher(t, bk, dom, addrOf(newKey(t)), 2, freshBefore(), fixedNonce(1))
		}, ErrVoucherPayee},
		{"stale", func(t *testing.T) peer.Voucher { // validBefore already elapsed
			return mkVoucher(t, bk, dom, payout, 2, time.Now().Add(-time.Minute).Unix(), fixedNonce(1))
		}, ErrVoucherExpired},
		{"cross-mode", func(t *testing.T) peer.Voucher { // minted for a different chain
			return mkVoucher(t, bk, altDomain(), payout, 2, freshBefore(), fixedNonce(1))
		}, ErrVoucherDomain},
		{"under-covering", func(t *testing.T) peer.Voucher { // value below the window it must pay
			return mkVoucher(t, bk, dom, payout, 1, freshBefore(), fixedNonce(1))
		}, ErrVoucherUndercover},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := &Server{Payout: payout, Domain: dom, Price: big.NewInt(1), Window: 2, Timeout: 40 * time.Millisecond}
			g := allowGuard(pub)
			adm := mustAdmit(t, g, pub, 2)
			up := &fakeUpstream{total: 3}
			rec := &sinkRec{}
			vouchers := make(chan peer.Voucher, 2)
			vouchers <- tc.voucher(t)

			err := srv.ServeStream(context.Background(), adm, addrOf(bk), vouchers, up.fn, rec.sink)
			adm.Close()

			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("want halt with %v, got %v", tc.wantErr, err)
			}
			if rec.count() != 2 {
				t.Fatalf("forwarded %d, want 2 (halt at the boundary, chunk K+1 withheld)", rec.count())
			}
			if up.emitted() != 2 {
				t.Fatalf("upstream emitted %d, want 2 — a bad voucher must halt generation immediately", up.emitted())
			}
		})
	}
}

// LOAD-BEARING for (b): the SAME boundary with a GENUINE covering voucher must NOT halt — so
// the reject above is the validation firing, not the gate refusing everything.
func TestServe_GoodVoucherAtBoundaryDoesNotHalt(t *testing.T) {
	const pub = "buyerpubB"
	bk := newKey(t)
	payout := addrOf(newKey(t))
	srv := &Server{Payout: payout, Domain: testDomain(), Price: big.NewInt(1), Window: 2, Timeout: time.Second,
		Redeemer: &recRedeemer{}}
	g := allowGuard(pub)
	adm := mustAdmit(t, g, pub, 2)
	up := &fakeUpstream{total: 3}
	rec := &sinkRec{}
	vouchers := make(chan peer.Voucher, 2)
	vouchers <- mkVoucher(t, bk, testDomain(), payout, 2, freshBefore(), fixedNonce(1))

	if err := srv.ServeStream(context.Background(), adm, addrOf(bk), vouchers, up.fn, rec.sink); err != nil {
		t.Fatalf("genuine covering voucher must not halt: %v", err)
	}
	if rec.count() != 3 {
		t.Fatalf("forwarded %d, want 3", rec.count())
	}
}

// ── (c) missing voucher past timeout halts upstream immediately (not at buyer EOF) ──────
// Covered structurally by TestServe_WithholdsChunkKPlus1_NoVoucher: upstream had 5 chunks to
// emit, halted at 2 with errVoucherTimeout. The explicit assertion below pins the "immediate"
// property: emitted (2) is strictly less than total (5).

func TestServe_TimeoutHaltsUpstreamImmediately(t *testing.T) {
	const pub = "buyerpubC"
	bk := newKey(t)
	payout := addrOf(newKey(t))
	srv := &Server{Payout: payout, Domain: testDomain(), Price: big.NewInt(1), Window: 2, Timeout: 30 * time.Millisecond}
	g := allowGuard(pub)
	adm := mustAdmit(t, g, pub, 2)
	up := &fakeUpstream{total: 100}
	rec := &sinkRec{}
	vouchers := make(chan peer.Voucher) // unbuffered, never fed

	start := time.Now()
	err := srv.ServeStream(context.Background(), adm, addrOf(bk), vouchers, up.fn, rec.sink)
	elapsed := time.Since(start)
	adm.Close()

	if !errors.Is(err, errVoucherTimeout) {
		t.Fatalf("want timeout, got %v", err)
	}
	if up.emitted() >= up.total {
		t.Fatalf("upstream ran to completion (%d) — it must halt at the boundary, not wait for EOF", up.emitted())
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("halt took %v — should fire ~at the timeout, not hang", elapsed)
	}
}
