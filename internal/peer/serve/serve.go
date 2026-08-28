package serve

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/peer"
)

// errVoucherTimeout is the seller's halt when the buyer's voucher covering the just-delivered
// window does not arrive within the timeout. The stream halts and upstream generation is
// cancelled IMMEDIATELY — the seller does not wait for the buyer's EOF (federation
// seller-serve §1c). Residual exposure is one window's vendor cost.
var errVoucherTimeout = errors.New("serve: voucher for the delivered window did not arrive before timeout")

// UpstreamFn is the seller's OWN metered egress to its upstream vendor — core/egress.go's
// reservation-gated meteredEgress.stream, supplied by the gateway (B2) already wrapped around a
// live frmeter.Reservation. ServeStream drives it and is the ONLY thing that invokes it, so the
// seller's own upstream cost stays entirely on the unchanged Reserve/Settle seam; this package
// adds only delivery PACING on top, never a second metering path. It streams chunks into sink
// until the vendor stream ends or sink returns an error (cancelling ctx also stops it).
type UpstreamFn func(ctx context.Context, sink func(adapter.ChatChunk) error) error

// CreditFn credits the seller operator's own accrued-earning sub-wallet for a redeemed voucher
// — the gateway wires it to peer.CreditSellerPeerEarning (the existing
// Provisioner.AccrueProviderEarning primitive). It fires ONLY at a real redemption event
// (a nonce roll's finalized voucher, or the final tail at close), never on a merely-signed
// voucher — value must have cleared. buyerPubkeyHex names the counterparty; amountMicro is the
// exact cleared µUSD.
type CreditFn func(ctx context.Context, buyerPubkeyHex string, amountMicro int64) error

// Server is one seller instance's federated-serve surface. It holds the instance-wide payout
// identity and settlement mode plus the pacing policy; per-request identity (the verified
// pubkey), the bound wallet, and the voucher side-channel are passed to ServeStream. It NEVER
// touches metering/ and NEVER uses core.requireTenant.
type Server struct {
	Payout  common.Address     // this seller's on-chain payout address (voucher `to`)
	Domain  peer.EIP3009Domain // this instance's settlement mode (EIP-712 domain / chain)
	Price   *big.Int           // µUSD owed per completion token (the agreed price)
	Window  int                // K: require a covering voucher every K tokens (>=1)
	Timeout time.Duration      // T: max wait for a window's voucher before halting upstream
	// Redeemer submits a verified voucher on-chain PROMPTLY (valid-signature != money — EIP-3009
	// checks balance only at redeem). nil in unit tests exercises the gate/credit logic without
	// a chain; the livepeer e2e (B3) swaps in the real Base-Sepolia contract.
	Redeemer peer.Redeemer
	Credit   CreditFn
	Now      func() time.Time

	// replay is the seller's PER-BUYER redeemed-nonce store, persisting across this instance's
	// ServeStream calls (lazily created, shared like guard.go's per-peer state). It lives on the
	// Server — NOT the per-ServeStream VoucherValidator — so a nonce redeemed on one stream is
	// rejected in-memory when replayed on a LATER stream of the same buyer, not only caught by
	// on-chain single-use at close. Keyed per buyer `from` wallet inside the store, so distinct
	// buyers never collide.
	replayOnce sync.Once
	replay     *redeemStore
}

// redeemStoreFor lazily creates and returns this Server's per-buyer redeemed-nonce store. One
// store per Server, shared by every ServeStream it drives.
func (s *Server) redeemStoreFor() *redeemStore {
	s.replayOnce.Do(func() { s.replay = newRedeemStore() })
	return s.replay
}

func (s *Server) window() int {
	if s.Window > 0 {
		return s.Window
	}
	return 1
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Server) timeout() time.Duration {
	if s.Timeout > 0 {
		return s.Timeout
	}
	return 5 * time.Second
}

// ServeStream is the seller's INVERTED withhold-gate (federation seller-serve §1c). It drives
// the seller's own upstream egress, forwards chunks to the buyer, and WITHHOLDS the tokens of
// window K+1 until the buyer's voucher covering window K verifies — the mirror of the buyer's
// StreamSettler.Gate, inverted (withhold, don't sign). The residual exposure is exactly one
// window: the seller fronts at most one window of vendor cost beyond what incoming vouchers
// have authorized. If a covering voucher does not arrive within the timeout, or an incoming
// voucher fails validation, upstream generation is cancelled IMMEDIATELY (not at buyer EOF) and
// the stream halts.
//
// It REQUIRES an *Admission — the opaque capability only Guard.Admit mints after the
// self-ownership + blast-radius checks pass. No code outside this package can fabricate one, so
// the upstream call inside ServeStream is UNREACHABLE without a passing admission run first
// (the frmeter.Reservation un-bypassability pattern). buyerWallet is the settlement wallet the
// caller resolved from the verified request pubkey via the cross-signed ad binding
// (WalletBook); every incoming voucher's signer must recover to exactly it.
func (s *Server) ServeStream(
	ctx context.Context,
	adm *Admission,
	buyerWallet common.Address,
	vouchers <-chan peer.Voucher,
	upstream UpstreamFn,
	buyerSink func(adapter.ChatChunk) error,
) error {
	if adm == nil || adm.guard == nil {
		return errors.New("serve: ServeStream requires an Admission minted by Guard.Admit")
	}
	buyerPubkey := adm.PubKey()
	k := s.window()
	price := s.Price
	windowMicro := new(big.Int).Mul(price, big.NewInt(int64(k))) // one window of buyer-facing value
	validator := newVoucherValidator(buyerWallet, s.Payout, s.Domain, price, s.now, s.redeemStoreFor())

	gctx, cancel := context.WithCancel(ctx)
	defer cancel()

	authorized := new(big.Int) // µUSD authorized by verified vouchers so far
	forwarded := 0             // tokens forwarded to the buyer
	frontedWindows := 0        // windows Fronted beyond the first (Admit reserved window 0)

	// redeemAndCredit submits a finalized voucher on-chain and credits the seller. It runs ONLY
	// after value is about to clear (nonce roll or close), never for a merely-signed voucher.
	redeemAndCredit := func(v *peer.Voucher) error {
		if v == nil {
			return nil
		}
		if s.Redeemer != nil {
			if err := s.Redeemer.Redeem(gctx, *v); err != nil {
				return fmt.Errorf("serve: redeem voucher: %w", err)
			}
		}
		if v.Value == nil || !v.Value.IsInt64() {
			return fmt.Errorf("serve: redeemed value %v overflows int64 µUSD", v.Value)
		}
		amt := v.Value.Int64()
		adm.Settled(amt) // fronted exposure for this value is now cleared → frees ceiling room
		if s.Credit != nil && amt > 0 {
			if err := s.Credit(gctx, buyerPubkey, amt); err != nil {
				return fmt.Errorf("serve: credit seller earning: %w", err)
			}
		}
		return nil
	}

	// ingestOne validates one incoming voucher, folds it into the authorized total, and redeems
	// + credits any nonce it finalizes. A validation failure returns a typed error (halt).
	ingestOne := func(v peer.Voucher) error {
		auth, finalized, err := validator.ingest(v)
		if err != nil {
			return err
		}
		if err := redeemAndCredit(finalized); err != nil {
			return err
		}
		authorized = auth
		return nil
	}

	// covered reports whether every window COMPLETED before nextToken is already authorized by
	// verified vouchers. The seller fronts exactly the current (uncommitted) window: before
	// forwarding token nextToken, all floor((nextToken-1)/K) fully-delivered windows must be
	// paid — so chunk K+1 is withheld until the voucher covering window K verifies, and the
	// residual exposure is one window. There is NO slack beyond that one window, so a voucher
	// arriving at a boundary that does not lift authorized to the required floor is genuinely
	// under-paying.
	requiredMicro := func(nextToken int) *big.Int {
		if nextToken <= 1 {
			return new(big.Int)
		}
		completedWindows := (nextToken - 1) / k
		return new(big.Int).Mul(price, big.NewInt(int64(completedWindows*k)))
	}
	covered := func(nextToken int) bool {
		return authorized.Cmp(requiredMicro(nextToken)) >= 0
	}

	// awaitCoverage blocks until incoming vouchers authorize every window completed before
	// nextToken, or halts. Any already-queued voucher is drained first (each supersedes); if a
	// voucher was present at the boundary yet coverage is STILL short, the buyer under-paid and
	// the stream halts immediately (ErrVoucherUndercover). If NO voucher is queued, it blocks
	// for one until the timeout — and a missing voucher past the timeout halts upstream
	// immediately (errVoucherTimeout), without waiting for the buyer's EOF.
	awaitCoverage := func(nextToken int) error {
		if covered(nextToken) {
			return nil
		}
		ingestedAny := false
		for {
			select {
			case v := <-vouchers:
				if err := ingestOne(v); err != nil {
					cancel()
					return err
				}
				ingestedAny = true
				if covered(nextToken) {
					return nil
				}
				continue
			default:
			}
			break
		}
		if ingestedAny {
			cancel()
			return ErrVoucherUndercover
		}
		timer := time.NewTimer(s.timeout())
		defer timer.Stop()
		select {
		case v := <-vouchers:
			if err := ingestOne(v); err != nil {
				cancel()
				return err
			}
			if covered(nextToken) {
				return nil
			}
			cancel()
			return ErrVoucherUndercover
		case <-timer.C:
			cancel()
			return errVoucherTimeout
		case <-gctx.Done():
			return gctx.Err()
		}
	}

	// gate is the wrapped sink: it withholds each chunk until the prior window's voucher covers
	// (AUTHORIZED value), then — BEFORE delivering — books the fronted (UNREDEEMED) vendor
	// exposure of any window this chunk opens beyond the first through the per-peer at-risk
	// ceiling. Coverage proves a valid signature; it is NOT money (EIP-3009 checks balance only at
	// redeem). A buyer keeping ONE nonce and escalating its signed value satisfies coverage every
	// window while NOTHING redeems until close, so authorized-value coverage alone would let it be
	// fronted the entire completion's vendor cost. Gating each window-open through the ceiling
	// bounds that: if fronting the next window on authorized-but-unredeemed value would cross the
	// per-peer ceiling, HALT — cancel upstream immediately and deliver no further window. The
	// ceiling is booked BEFORE buyerSink so a halt withholds the window's tokens rather than
	// emitting them and discovering the overrun after the fact.
	gate := func(chunk adapter.ChatChunk) error {
		n := tokensOf(chunk)
		if n <= 0 {
			// A no-token chunk (role opener, keep-alive) carries no exposure — forward as-is.
			return buyerSink(chunk)
		}
		if err := awaitCoverage(forwarded + n); err != nil {
			return err
		}
		// Book the fronted vendor exposure of any window this chunk opens beyond the first,
		// bounded by the per-peer at-risk ceiling. A refusal means fronting another window would
		// cross the ceiling on unredeemed value — halt without delivering it.
		target := windowsTouched(forwarded+n, k) - 1
		for frontedWindows < target {
			if !adm.TryFront(windowMicro.Int64()) {
				cancel()
				return ErrCeilingExceeded
			}
			frontedWindows++
		}
		if err := buyerSink(chunk); err != nil {
			return err
		}
		forwarded += n
		return nil
	}

	upErr := upstream(gctx, gate)

	// After upstream completes (or halted), fold any trailing vouchers and redeem the final
	// tail. On a clean EOF the trailing (partial) window is the accepted one-window residual —
	// the buyer's final voucher settles it here.
	for draining := true; draining; {
		select {
		case v := <-vouchers:
			if err := ingestOne(v); err != nil {
				// A bad trailing voucher does not un-serve delivered tokens; surface upErr if any.
				if upErr != nil {
					return upErr
				}
				return err
			}
		default:
			draining = false
		}
	}
	if tail := validator.finalTail(); tail != nil {
		if err := redeemAndCredit(tail); err != nil && upErr == nil {
			return err
		}
	}
	return upErr
}

// windowsTouched is the number of K-token windows that have at least one token delivered by
// token count t (ceil(t/k)); 0 at t=0.
func windowsTouched(t, k int) int {
	if t <= 0 {
		return 0
	}
	return (t + k - 1) / k
}

// tokensOf counts the completion tokens a chunk carries — the SAME default the buyer-side
// StreamSettler uses (1 per choice carrying non-empty delta content); exact tokenization is the
// meter's job, out of scope for delivery pacing.
func tokensOf(chunk adapter.ChatChunk) int {
	n := 0
	for _, c := range chunk.Choices {
		if c.Delta.Content != "" {
			n++
		}
	}
	return n
}
