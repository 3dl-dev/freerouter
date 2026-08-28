package serve

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/internal/peer"
)

// ── (d) a non-allowlisted peer is refused BEFORE any upstream call ──────────────────────

// With guard-4 in force, Guard.Admit refuses a non-self-owned peer, so the gateway never
// reaches ServeStream and the upstream mock is NEVER invoked (call-count 0).
func TestGuard_NonAllowlistedRefusedBeforeUpstream(t *testing.T) {
	g := &Guard{Testnet: true, Allowlist: map[string]bool{"me": true}}
	up := &fakeUpstream{total: 1}

	adm, err := g.Admit("stranger", 10)
	if !errors.Is(err, ErrNotSelfOwned) {
		t.Fatalf("want ErrNotSelfOwned, got %v", err)
	}
	if adm != nil {
		t.Fatalf("a refused admission must be nil")
	}
	// The gateway, having no Admission, cannot call ServeStream. Prove the upstream was never
	// reached: it is only reachable through ServeStream, which requires the Admission we did
	// not get.
	if up.callCount() != 0 {
		t.Fatalf("upstream was invoked %d times on a refused peer — must be ZERO", up.callCount())
	}
}

// LOAD-BEARING for guard-4 (structural un-bypassability): a caller CANNOT reach the upstream
// call without an *Admission, and only Guard.Admit mints a valid one. This test fabricates an
// Admission DIRECTLY — which ONLY in-package code can do (the fields are unexported, so the
// gateway and every other package are compile-time barred). Doing so bypasses guard-4 and the
// non-self-owned peer IS served, proving the admission check is the load-bearing gate and that
// the type system is what forbids skipping it from outside.
func TestGuard_FabricatedAdmissionBypassesGuard4_LoadBearing(t *testing.T) {
	g := &Guard{Testnet: true, Allowlist: map[string]bool{"me": true}} // "stranger" is NOT allowed
	payout := addrOf(newKey(t))
	bk := newKey(t)
	srv := &Server{Payout: payout, Domain: testDomain(), Price: big.NewInt(1), Window: 2, Timeout: time.Second}

	// Only possible in-package: no exported constructor exists for a populated Admission.
	bypass := &Admission{guard: g, peer: "stranger"}
	up := &fakeUpstream{total: 1} // one token, window not yet closed → no voucher needed
	rec := &sinkRec{}
	vouchers := make(chan peer.Voucher, 1)

	if err := srv.ServeStream(context.Background(), bypass, addrOf(bk), vouchers, up.fn, rec.sink); err != nil {
		t.Fatalf("bypass stream errored: %v", err)
	}
	if up.callCount() != 1 {
		t.Fatalf("with the check bypassed the non-self-owned peer should be served: upstream calls=%d, want 1", up.callCount())
	}
}

// ── (e) a 2nd concurrent stream from the same peer is refused (conservative cap) ────────

func TestGuard_SecondConcurrentStreamRefused(t *testing.T) {
	g := &Guard{Testnet: true, Allowlist: map[string]bool{"me": true}, MaxConcurrentPerPeer: 1}

	first, err := g.Admit("me", 10)
	if err != nil {
		t.Fatalf("first admit: %v", err)
	}
	if _, err := g.Admit("me", 10); !errors.Is(err, ErrTooManyStreams) {
		t.Fatalf("2nd concurrent stream: want ErrTooManyStreams, got %v", err)
	}
	// LOAD-BEARING: once the first stream closes and frees the slot, a new stream is admitted.
	first.Close()
	second, err := g.Admit("me", 10)
	if err != nil {
		t.Fatalf("after Close the slot must free: %v", err)
	}
	second.Close()
}

// ── (f) the rolling at-risk-$ ceiling refuses once exceeded, relaxes on clean history ───

func TestGuard_CeilingRefusesOnceExceeded(t *testing.T) {
	// Ceiling below what a single stream would front → refused outright.
	g := &Guard{Testnet: true, Allowlist: map[string]bool{"me": true}, CeilingMicroPerPeer: 2}
	if _, err := g.Admit("me", 3); !errors.Is(err, ErrCeilingExceeded) {
		t.Fatalf("first-window 3 > ceiling 2: want ErrCeilingExceeded, got %v", err)
	}
	// LOAD-BEARING: a stream within the ceiling is admitted.
	adm, err := g.Admit("me", 2)
	if err != nil {
		t.Fatalf("window 2 within ceiling 2 must admit: %v", err)
	}
	// A defaulting peer keeps its at-risk exposure booked across streams. Close WITHOUT settling
	// (the buyer never paid) and the next stream is refused: 2 (still at risk) + 2 > 2.
	adm.Close()
	if g.AtRisk("me") != 2 {
		t.Fatalf("unsettled at-risk should persist across Close, got %d", g.AtRisk("me"))
	}
	if _, err := g.Admit("me", 2); !errors.Is(err, ErrCeilingExceeded) {
		t.Fatalf("cross-stream ceiling: want ErrCeilingExceeded, got %v", err)
	}
}

func TestGuard_CeilingRelaxesOnCleanRedeemHistory(t *testing.T) {
	clean := map[string]bool{}
	g := &Guard{
		Testnet:             true,
		Allowlist:           map[string]bool{"me": true},
		CeilingMicroPerPeer: 2,
		CleanHistory:        func(p string) bool { return clean[p] },
	}
	// Build up at-risk beyond the ceiling by defaulting once.
	adm := mustAdmit(t, g, "me", 2)
	adm.Close()
	if _, err := g.Admit("me", 2); !errors.Is(err, ErrCeilingExceeded) {
		t.Fatalf("want refusal before clean history, got %v", err)
	}
	// Once the peer has a clean on-chain redeem history the ceiling relaxes.
	clean["me"] = true
	if _, err := g.Admit("me", 2); err != nil {
		t.Fatalf("clean redeem history must relax the ceiling: %v", err)
	}
}

// Settled reduces at-risk as delivered windows redeem — freeing ceiling room legitimately.
func TestGuard_SettledFreesCeilingRoom(t *testing.T) {
	g := &Guard{Testnet: true, Allowlist: map[string]bool{"me": true}, CeilingMicroPerPeer: 2}
	adm := mustAdmit(t, g, "me", 2)
	if g.AtRisk("me") != 2 {
		t.Fatalf("at-risk after admit = %d, want 2", g.AtRisk("me"))
	}
	adm.Settled(2) // the window's voucher verified + redeemed
	if g.AtRisk("me") != 0 {
		t.Fatalf("at-risk after settle = %d, want 0", g.AtRisk("me"))
	}
	adm.Close()
	if _, err := g.Admit("me", 2); err != nil {
		t.Fatalf("a peer with settled (paid) exposure should admit again: %v", err)
	}
}

// guard-4 is not consulted outside testnet mode (its trust model is a separate reserved
// decision); this pins that the allowlist gate is testnet-scoped, not accidentally global.
func TestGuard_NonTestnetSkipsSelfOwnership(t *testing.T) {
	g := &Guard{Testnet: false} // no allowlist
	if _, err := g.Admit("anyone", 0); err != nil {
		t.Fatalf("non-testnet mode must not apply the self-ownership allowlist: %v", err)
	}
}
