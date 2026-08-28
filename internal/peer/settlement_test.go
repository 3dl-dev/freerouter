package peer

import (
	"context"
	"errors"
	"math/big"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/3dl-dev/freerouter/internal/adapter"
)

// ── Test doubles ────────────────────────────────────────────────────────────────────
// Note the veracity posture: the SIGNING, the VOUCHERS, and the EXPOSURE ALLOCATOR are the
// REAL code under test. Only the two *external* effects are faked — delivering a voucher to
// a remote seller (paymentLog) and submitting it to a chain (fakeRedeemer). The livepeer
// test (settlement_livepeer_test.go) swaps the redeemer for Circle's REAL Base-Sepolia
// USDC contract, so the chain path is genuinely exercised, not permanently mocked.

type paymentLog struct {
	mu       sync.Mutex
	vouchers []Voucher
	failAt   int // 1-based index of a delivery to fail at; 0 = never
}

func (p *paymentLog) sink(_ context.Context, v Voucher) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.vouchers = append(p.vouchers, v)
	if p.failAt != 0 && len(p.vouchers) == p.failAt {
		return errors.New("payment channel broke")
	}
	return nil
}

func (p *paymentLog) count() int { p.mu.Lock(); defer p.mu.Unlock(); return len(p.vouchers) }
func (p *paymentLog) last() Voucher {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.vouchers[len(p.vouchers)-1]
}

type fakeRedeemer struct {
	mu       sync.Mutex
	redeemed []Voucher
	err      error
}

func (f *fakeRedeemer) Redeem(_ context.Context, v Voucher) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.redeemed = append(f.redeemed, v)
	return nil
}
func (f *fakeRedeemer) count() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.redeemed) }

func devSigner(t *testing.T) *Signer {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return NewSigner(key, testDomain())
}

func contentChunk(s string) adapter.ChatChunk {
	return adapter.ChatChunk{Choices: []adapter.ChunkChoice{{Delta: adapter.Delta{Content: s}}}}
}

// drive feeds chunks through a gate, STOPPING at the first error exactly as
// Transport.ChatStream does (it returns on the first sink error). Returns how many chunks
// were forwarded before a halt and the halting error (if any).
func drive(gate func(adapter.ChatChunk) error, n int) (int, error) {
	for i := 0; i < n; i++ {
		if err := gate(contentChunk("x")); err != nil {
			return i, err
		}
	}
	return n, nil
}

// ── Allocator unit invariants ───────────────────────────────────────────────────────

func TestAllocator_BoundsJointExposure(t *testing.T) {
	a := NewAllocator(big.NewInt(5))
	if err := a.Reserve("A", big.NewInt(3)); err != nil {
		t.Fatalf("reserve A 3: %v", err)
	}
	if err := a.Reserve("B", big.NewInt(2)); err != nil {
		t.Fatalf("reserve B 2 (total 5, == balance): %v", err)
	}
	if err := a.Reserve("B", big.NewInt(1)); !errors.Is(err, ErrExposureExceeded) {
		t.Fatalf("reserve past balance: got %v, want ErrExposureExceeded", err)
	}
	if got := a.TotalUnredeemed(); got.Cmp(big.NewInt(5)) != 0 {
		t.Fatalf("joint unredeemed = %s, want 5 (bound held)", got)
	}
	// Redeeming A frees real balance and shrinks A's at-risk window.
	a.Redeem("A", big.NewInt(3))
	if got := a.Balance(); got.Cmp(big.NewInt(2)) != 0 {
		t.Fatalf("balance after redeem = %s, want 2", got)
	}
	if got := a.Unredeemed("A"); got.Sign() != 0 {
		t.Fatalf("A unredeemed after redeem = %s, want 0", got)
	}
}

// ── (c) REJECTION: two concurrent sellers cannot be left jointly over-committed ──────
//
// Fault injected through the REAL path: real signer, real vouchers, one shared real
// Allocator over a balance of 5. Two sellers stream concurrently; when the joint signed
// exposure would exceed the wallet balance, the offending voucher is REJECTED and NEVER
// emitted to that seller — so no seller can hold a voucher the buyer cannot honor.
func TestSettlement_OvercommitRejected(t *testing.T) {
	signer := devSigner(t)
	alloc := NewAllocator(big.NewInt(5)) // shared wallet balance
	sellerA := common.HexToAddress("0x00000000000000000000000000000000000000AA")
	sellerB := common.HexToAddress("0x00000000000000000000000000000000000000BB")
	payA, payB := &paymentLog{}, &paymentLog{}
	redeem := &fakeRedeemer{}

	mk := func(id string, to common.Address, pay *paymentLog) *StreamSettler {
		return &StreamSettler{
			Signer: signer, Seller: to, SellerID: id,
			Price: big.NewInt(1), Window: 1, // 1 base unit/token, settle every token
			Alloc: alloc, Pay: pay.sink, Redeemer: redeem,
		}
	}
	ctx := context.Background()
	sA := mk("A", sellerA, payA)
	sB := mk("B", sellerB, payB)
	gA := sA.Gate(ctx, nil)
	gB := sB.Gate(ctx, nil)

	// Seller A streams 3 tokens: reserves 1,1,1 -> A unredeemed = 3 (<=5 fine).
	if n, err := drive(gA, 3); err != nil || n != 3 {
		t.Fatalf("A stream: forwarded=%d err=%v, want 3 chunks clean", n, err)
	}
	// Seller B streams 3 tokens: 1 (total 4), 1 (total 5 == balance), then the 3rd would
	// push joint exposure to 6 > 5 -> REJECTED, stream halts.
	n, err := drive(gB, 3)
	if !errors.Is(err, ErrExposureExceeded) {
		t.Fatalf("B stream: err=%v, want ErrExposureExceeded", err)
	}
	if n != 2 {
		t.Fatalf("B stream forwarded %d chunks before halt, want 2", n)
	}
	// The unbacked 3rd voucher was NEVER signed or delivered to seller B.
	if payB.count() != 2 {
		t.Fatalf("seller B received %d vouchers, want 2 (no unbacked voucher emitted)", payB.count())
	}
	// Joint exposure never exceeded the wallet balance.
	if got := alloc.TotalUnredeemed(); got.Cmp(big.NewInt(5)) > 0 {
		t.Fatalf("joint unredeemed exposure = %s, EXCEEDED balance 5", got)
	}
}

// ── (c) the bound FORCES REDEMPTION, which un-blocks a concurrent seller ─────────────
//
// Same shared wallet. Seller A's per-seller ceiling forces an on-chain redemption when its
// at-risk window crosses C; that redemption frees joint headroom so seller B — which would
// otherwise be rejected — settles. This is the "forces redemption so two concurrent
// sellers are not left jointly over-committed" leg, exercised through the real path.
func TestSettlement_CeilingForcesRedemptionAndUnblocks(t *testing.T) {
	signer := devSigner(t)
	alloc := NewAllocator(big.NewInt(5))
	redeem := &fakeRedeemer{}
	payA, payB := &paymentLog{}, &paymentLog{}
	ctx := context.Background()

	sA := &StreamSettler{
		Signer: signer, Seller: common.HexToAddress("0x00000000000000000000000000000000000000AA"),
		SellerID: "A", Price: big.NewInt(1), Window: 1,
		Ceiling: big.NewInt(2), // force redeem once A's at-risk window exceeds 2
		Alloc:   alloc, Pay: payA.sink, Redeemer: redeem,
	}
	sB := &StreamSettler{
		Signer: signer, Seller: common.HexToAddress("0x00000000000000000000000000000000000000BB"),
		SellerID: "B", Price: big.NewInt(1), Window: 1,
		Alloc: alloc, Pay: payB.sink, Redeemer: redeem,
	}
	gA, gB := sA.Gate(ctx, nil), sB.Gate(ctx, nil)

	// A streams 3 tokens. At token 3, at-risk would be 3 > ceiling 2, so A force-redeems
	// its 2-unit voucher (balance 5->3, A at-risk 2->0) then signs the 3rd. A at-risk = 1.
	if n, err := drive(gA, 3); err != nil || n != 3 {
		t.Fatalf("A stream: forwarded=%d err=%v", n, err)
	}
	if redeem.count() != 1 {
		t.Fatalf("ceiling did not force a redemption: redeemed=%d, want 1", redeem.count())
	}
	if got := alloc.Unredeemed("A"); got.Cmp(big.NewInt(2)) > 0 {
		t.Fatalf("A at-risk window = %s, exceeds ceiling 2", got)
	}
	if got := alloc.Balance(); got.Cmp(big.NewInt(3)) != 0 {
		t.Fatalf("balance after forced redeem = %s, want 3", got)
	}
	// Without the forced redemption, joint exposure (A=3) + B's stream would blow the
	// balance. Because redemption freed room, B now settles 2 tokens cleanly.
	if n, err := drive(gB, 2); err != nil || n != 2 {
		t.Fatalf("B stream after A redeemed: forwarded=%d err=%v, want 2 clean", n, err)
	}
	if payB.count() != 2 {
		t.Fatalf("seller B received %d vouchers, want 2", payB.count())
	}
	if got := alloc.TotalUnredeemed(); got.Cmp(alloc.Balance()) > 0 {
		t.Fatalf("joint unredeemed %s > balance %s", got, alloc.Balance())
	}
}

// ── (c) ALLOW: a within-bound stream settles cleanly, redeeming ONLY the final voucher ─
func TestSettlement_WithinBoundSettlesClean(t *testing.T) {
	signer := devSigner(t)
	alloc := NewAllocator(big.NewInt(100))
	redeem := &fakeRedeemer{}
	pay := &paymentLog{}
	ctx := context.Background()

	var forwarded int
	down := func(adapter.ChatChunk) error { forwarded++; return nil }
	s := &StreamSettler{
		Signer: signer, Seller: common.HexToAddress("0x00000000000000000000000000000000000000AA"),
		SellerID: "A", Price: big.NewInt(1), Window: 2,
		Alloc: alloc, Pay: pay.sink, Redeemer: redeem,
	}
	gate := s.Gate(ctx, down)

	if n, err := drive(gate, 4); err != nil || n != 4 {
		t.Fatalf("stream: forwarded=%d err=%v", n, err)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
	if forwarded != 4 {
		t.Fatalf("downstream got %d chunks, want 4", forwarded)
	}
	// Two windows -> two escalating cumulative vouchers (value 2 then 4).
	if pay.count() != 2 {
		t.Fatalf("emitted %d vouchers, want 2", pay.count())
	}
	if got := pay.last().Value; got.Cmp(big.NewInt(4)) != 0 {
		t.Fatalf("final voucher value = %s, want 4 (cumulative)", got)
	}
	// Seller redeems ONLY the final voucher.
	if redeem.count() != 1 {
		t.Fatalf("redeemed %d vouchers, want 1 (final only)", redeem.count())
	}
	// Fully settled: A's at-risk window back to 0, balance reduced by the 4 delivered.
	if got := alloc.Unredeemed("A"); got.Sign() != 0 {
		t.Fatalf("A unredeemed after close = %s, want 0", got)
	}
	if got := alloc.Balance(); got.Cmp(big.NewInt(96)) != 0 {
		t.Fatalf("balance after clean settle = %s, want 96", got)
	}
}

// ── Halt bounds seller loss to one in-flight window ─────────────────────────────────
//
// A dropped/failed payment (fault injected through the real Pay sink) halts the stream:
// downstream stops receiving chunks, so the seller never delivers beyond the one window it
// was not paid for.
func TestSettlement_HaltOnPaymentFailureBoundsLoss(t *testing.T) {
	signer := devSigner(t)
	alloc := NewAllocator(big.NewInt(100))
	pay := &paymentLog{failAt: 2} // second voucher delivery fails
	ctx := context.Background()

	var forwarded int
	down := func(adapter.ChatChunk) error { forwarded++; return nil }
	s := &StreamSettler{
		Signer: signer, Seller: common.HexToAddress("0x00000000000000000000000000000000000000AA"),
		SellerID: "A", Price: big.NewInt(1), Window: 1,
		Alloc: alloc, Pay: pay.sink, Redeemer: &fakeRedeemer{},
	}
	gate := s.Gate(ctx, down)

	n, err := drive(gate, 10)
	if err == nil {
		t.Fatalf("expected halt on payment failure, got nil")
	}
	// Stream halted at the 2nd token's settlement; downstream saw at most 2 chunks, not 10.
	if forwarded > 2 {
		t.Fatalf("downstream got %d chunks after payment halt, want <=2 (loss bounded)", forwarded)
	}
	if n > 2 {
		t.Fatalf("drove %d chunks past halt, want <=2", n)
	}
}

// ── A tampered voucher is detectable by the seller (real recover path) ──────────────
func TestSettlement_TamperedVoucherDetected(t *testing.T) {
	signer := devSigner(t)
	v, err := signer.Sign(common.HexToAddress("0x00000000000000000000000000000000000000AA"),
		big.NewInt(100), 1893456000, mustNonce(t))
	if err != nil {
		t.Fatal(err)
	}
	// Honest voucher recovers to the buyer.
	if rec, _ := v.Recover(); rec != signer.From() {
		t.Fatalf("honest voucher recovered %s, want buyer %s", rec.Hex(), signer.From().Hex())
	}
	// Tamper with the amount (a seller trying to redeem more than signed). The recovered
	// signer no longer matches the buyer -> the contract/seller rejects it.
	tampered := v
	tampered.Value = big.NewInt(1_000_000)
	rec, err := tampered.Recover()
	if err != nil {
		t.Fatalf("recover tampered: %v", err)
	}
	if rec == signer.From() {
		t.Fatalf("tampered voucher still recovered to buyer %s — tamper undetectable", rec.Hex())
	}
}

// ── Concurrency: the shared bound holds under real goroutine races ──────────────────
func TestSettlement_ConcurrentSellersRespectBound(t *testing.T) {
	signer := devSigner(t)
	balance := int64(50)
	alloc := NewAllocator(big.NewInt(balance))
	redeem := &fakeRedeemer{}
	ctx := context.Background()

	const sellers = 8
	var wg sync.WaitGroup
	for i := 0; i < sellers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			s := &StreamSettler{
				Signer:   signer,
				Seller:   common.BigToAddress(big.NewInt(int64(1000 + id))),
				SellerID: string(rune('A' + id)),
				Price:    big.NewInt(1), Window: 1,
				Alloc: alloc, Pay: (&paymentLog{}).sink, Redeemer: redeem,
			}
			gate := s.Gate(ctx, nil)
			// Each tries to stream 20 tokens; the shared bound must reject the excess.
			for j := 0; j < 20; j++ {
				if err := gate(contentChunk("x")); err != nil {
					return // halted by the bound — expected for the losers of the race
				}
			}
		}(i)
	}
	wg.Wait()
	// INVARIANT: at no time could joint unredeemed exceed the wallet balance; the final
	// reading must therefore be within balance.
	if got := alloc.TotalUnredeemed(); got.Cmp(big.NewInt(balance)) > 0 {
		t.Fatalf("joint unredeemed exposure %s exceeded balance %d under concurrency", got, balance)
	}
}

func mustNonce(t *testing.T) [32]byte {
	t.Helper()
	n, err := NewNonce()
	if err != nil {
		t.Fatal(err)
	}
	return n
}
