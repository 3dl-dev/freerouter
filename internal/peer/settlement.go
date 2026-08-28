package peer

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/3dl-dev/freerouter/internal/adapter"
)

// This file is the BUYER-SIDE per-chunk settlement gate for a streamed peer inference
// (docs/design/federation-settlement.md §3 + revision R2). It wraps internal/peer
// Transport's stream sink so that, as chunks arrive, the buyer signs escalating
// cumulative EIP-3009 vouchers (voucher.go) and hands them to the seller — the seller
// withholds the next chunk until the voucher covering the prior one lands, so max seller
// loss is ONE in-flight settlement window. It touches metering/ NOT AT ALL: peer
// settlement is a wire concern, kept entirely here per R2.
//
// ── Overcommitment bound (resolves RS2 / the b7a gap) ───────────────────────────────
// EIP-3009 checks balance only at REDEMPTION; nothing escrows at signing time, so a busy
// buyer signing cumulative vouchers to sellers A and B in parallel can jointly exceed its
// wallet balance — first-to-redeem wins, the other's valid voucher bounces (RS2).
//
// CHOSEN STRATEGY (one of the three RS2 offers): a PER-SELLER EXPOSURE CEILING that FORCES
// REDEMPTION, backed by a SHARED wallet-balance Allocator. Two independent guarantees:
//
//  1. Allocator (shared across all concurrent streams from one buyer wallet): before any
//     voucher is signed, the incremental amount is Reserve()d against the wallet balance.
//     The Allocator refuses (ErrExposureExceeded) any signature that would push the SUM of
//     all sellers' unredeemed vouchers past the wallet balance. => joint unredeemed
//     exposure is INVARIANT-BOUNDED at the wallet balance; no seller's valid voucher can
//     ever bounce for lack of funds. This is the hard resolution of RS2.
//  2. Ceiling (per stream): when a single seller's unredeemed window would exceed the
//     ceiling C, the buyer FORCE-REDEEMS the current voucher on-chain before signing
//     further — capping any one seller's at-risk window at C and freeing Allocator room.
//     Operators size C <= balance / expected-concurrent-sellers so (1) rarely trips.
//
// Together: each seller's at-risk window <= C, and the joint unredeemed sum <= balance at
// all times. Two concurrent sellers can never be left jointly over-committed beyond the
// wallet's real balance (settlement_test.go proves both the ALLOW and REJECT sides against
// the real Allocator + real signing, faults injected through the live path).

// ErrExposureExceeded is returned when signing the next cumulative voucher would push the
// buyer's total unredeemed exposure (across ALL concurrent sellers) past its wallet
// balance. The stream that hits it halts rather than emit a voucher that could bounce a
// concurrent seller's — the buyer-side enforcement of the RS2 bound.
var ErrExposureExceeded = errors.New("peer: settlement exposure would exceed wallet balance")

// Allocator bounds a buyer wallet's concurrent unredeemed-voucher exposure. ONE Allocator
// is shared by every StreamSettler drawing on the same wallet, so the bound spans all
// concurrent seller streams. It holds no key and touches no chain — pure accounting of
// what has been signed-but-not-yet-redeemed against the known spendable balance.
type Allocator struct {
	mu         sync.Mutex
	balance    *big.Int            // current on-chain spendable (decreases as vouchers redeem)
	unredeemed map[string]*big.Int // seller id -> signed-but-unredeemed cumulative
}

// NewAllocator builds an Allocator over a known spendable wallet balance (base units).
func NewAllocator(balance *big.Int) *Allocator {
	return &Allocator{
		balance:    new(big.Int).Set(balance),
		unredeemed: make(map[string]*big.Int),
	}
}

// Reserve raises seller's unredeemed exposure by delta, iff the resulting SUM of all
// sellers' unredeemed exposure still fits within the wallet balance. Otherwise it changes
// nothing and returns ErrExposureExceeded. delta must be non-negative.
func (a *Allocator) Reserve(seller string, delta *big.Int) error {
	if delta.Sign() < 0 {
		return fmt.Errorf("peer: negative reserve delta")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	total := a.totalLocked()
	total.Add(total, delta)
	if total.Cmp(a.balance) > 0 {
		return fmt.Errorf("%w: want %s unredeemed, balance %s", ErrExposureExceeded, total, a.balance)
	}
	cur := a.unredeemed[seller]
	if cur == nil {
		cur = new(big.Int)
	}
	a.unredeemed[seller] = new(big.Int).Add(cur, delta)
	return nil
}

// Redeem records that `amount` of seller's unredeemed exposure was settled on-chain: the
// wallet balance really drops by that amount and the seller's at-risk window shrinks by
// it. Called when a voucher is submitted (forced-redeem at the ceiling, or the final
// redeem at stream end).
func (a *Allocator) Redeem(seller string, amount *big.Int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.balance.Sub(a.balance, amount)
	cur := a.unredeemed[seller]
	if cur == nil {
		cur = new(big.Int)
	}
	nu := new(big.Int).Sub(cur, amount)
	if nu.Sign() < 0 {
		nu.SetInt64(0)
	}
	a.unredeemed[seller] = nu
}

// Balance returns the current spendable wallet balance (base units).
func (a *Allocator) Balance() *big.Int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return new(big.Int).Set(a.balance)
}

// TotalUnredeemed returns the sum of all sellers' signed-but-unredeemed exposure.
func (a *Allocator) TotalUnredeemed() *big.Int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.totalLocked()
}

// Unredeemed returns one seller's current at-risk (signed, not-yet-redeemed) exposure.
func (a *Allocator) Unredeemed(seller string) *big.Int {
	a.mu.Lock()
	defer a.mu.Unlock()
	if v := a.unredeemed[seller]; v != nil {
		return new(big.Int).Set(v)
	}
	return new(big.Int)
}

func (a *Allocator) totalLocked() *big.Int {
	sum := new(big.Int)
	for _, v := range a.unredeemed {
		sum.Add(sum, v)
	}
	return sum
}

// Redeemer submits a signed voucher on-chain (transferWithAuthorization) and returns once
// it is mined. The buyer-side gate calls it to force-redeem at the ceiling and to redeem
// the final voucher at stream end. In production this is an RPC client; in tests it is the
// settlementtest Base-Sepolia fixture (real chain) or a recording fake.
type Redeemer interface {
	Redeem(ctx context.Context, v Voucher) error
}

// PaymentSink delivers a freshly signed voucher to the seller (over the peer wire). The
// seller releases the next chunk once the voucher covering the prior window lands. A
// non-nil error halts the stream (payment channel broke) — no further chunks are consumed.
type PaymentSink func(ctx context.Context, v Voucher) error

// StreamSettler gates ONE streamed peer inference. It is created per stream, wraps the
// downstream chunk sink via Gate, and MUST be finalized with Close to settle the trailing
// window and redeem the final voucher. All monetary quantities are USDC base units
// (6 decimals).
type StreamSettler struct {
	Signer   *Signer        // buyer's voucher signer
	Seller   common.Address // seller payout address (voucher `to`)
	SellerID string         // allocator/exposure key (peer pubkey)
	Price    *big.Int       // base units owed per completion token
	Window   int            // K: sign a cumulative voucher every K tokens (>=1)
	Ceiling  *big.Int       // per-seller at-risk ceiling; nil disables forced-redeem
	Validity time.Duration  // voucher validBefore = now + Validity (default 1h)
	Alloc    *Allocator     // SHARED across concurrent streams from this wallet
	Pay      PaymentSink    // deliver a signed voucher to the seller
	Redeemer Redeemer       // on-chain submit for forced/final redemption
	Now      func() time.Time

	// BuyerLedger, when non-nil, is called once per REAL on-chain redemption event
	// (forced mid-stream at the ceiling, or the final redeem in Close) with the exact
	// base-unit amount that just cleared, to mirror it as a spend against the buyer's
	// own pre-funded metering tenant — ledger.go's DebitBuyerPeerSpend, through the
	// UNCHANGED Reserve/Settle seam (docs/design/federation-settlement.md R2: "Model
	// the peer-buyer as a normal pre-funded tenant... the internal ledger keeps its
	// unchanged one-Reserve/one-Settle cadence"). nil disables ledger integration
	// (e.g. this file's own settlement_test.go fixtures, which predate
	// freerouter-c40 and exercise the voucher mechanics in isolation).
	BuyerLedger func(ctx context.Context, amountMicro int64) error

	// SellerLedger, when non-nil, is called at the SAME redemption events to credit
	// the seller operator's own accrued-earning sub-wallet — ledger.go's
	// CreditSellerPeerEarning, through the UNCHANGED Provisioner.AccrueProviderEarning
	// seam (the same primitive internal/core/accrual.go uses for a local provider's
	// settled share). nil disables ledger integration.
	SellerLedger func(ctx context.Context, amountMicro int64) error
	// TokensOf counts the completion tokens a chunk carries. Default: 1 per choice
	// carrying non-empty delta content (a serviceable proxy; exact tokenization is the
	// meter's job, out of scope for settlement).
	TokensOf func(adapter.ChatChunk) int

	mu          sync.Mutex
	tokens      int      // total completion tokens observed
	windowsDone int      // count of K-token windows already signed for
	reserved    *big.Int // cumulative amount already Reserve()d/signed (base units)
	windowBase  *big.Int // cumulative baseline of the current nonce window (redeemed floor)
	nonce       [32]byte
	haveNonce   bool
	last        *Voucher // highest voucher of the current window (nil after redeem)
	finalized   bool
}

// Gate wraps a downstream chunk sink with per-chunk settlement, producing the plain
// `func(adapter.ChatChunk) error` sink that Transport.ChatStream drives. `ctx` is the
// settlement side-channel (used to sign, deliver, and redeem vouchers). For each chunk it
// forwards it downstream, tallies tokens, and — each time a full K-token window closes —
// signs and delivers a cumulative voucher (force-redeeming first if the seller's at-risk
// window crossed the ceiling). If settlement cannot proceed (exposure bound hit, sign
// error, or the payment sink fails) it returns the error WITHOUT forwarding further
// chunks: the stream halts, capping seller loss at the one in-flight settlement window.
func (s *StreamSettler) Gate(ctx context.Context, down func(adapter.ChatChunk) error) func(adapter.ChatChunk) error {
	return func(chunk adapter.ChatChunk) error {
		if down != nil {
			if err := down(chunk); err != nil {
				return err
			}
		}
		s.mu.Lock()
		s.tokens += s.tokensOf(chunk)
		due := (s.tokens / s.window()) * s.window()
		s.mu.Unlock()
		if due <= 0 {
			return nil
		}
		return s.settleTo(ctx, due)
	}
}

// settleTo brings the signed cumulative up to `dueTokens` worth of value, minting exactly
// one voucher for the newly-owed amount (or none if nothing new is due). Force-redeems
// first if the seller's at-risk window would cross the ceiling.
func (s *StreamSettler) settleTo(ctx context.Context, dueTokens int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cumulative := new(big.Int).Mul(s.Price, big.NewInt(int64(dueTokens)))
	if cumulative.Cmp(s.reservedOrZero()) <= 0 {
		return nil // nothing new to settle
	}

	// Ceiling: force-redeem the current voucher before the at-risk window exceeds C.
	if s.Ceiling != nil && s.last != nil {
		atRisk := new(big.Int).Sub(cumulative, s.baseOrZero())
		if atRisk.Cmp(s.Ceiling) > 0 {
			if err := s.forceRedeemLocked(ctx); err != nil {
				return err
			}
		}
	}

	delta := new(big.Int).Sub(cumulative, s.reservedOrZero())
	if err := s.Alloc.Reserve(s.SellerID, delta); err != nil {
		return err // ErrExposureExceeded — halt rather than emit an unbacked voucher
	}
	s.reserved = cumulative

	if !s.haveNonce {
		n, err := NewNonce()
		if err != nil {
			return err
		}
		s.nonce = n
		s.haveNonce = true
	}
	windowValue := new(big.Int).Sub(cumulative, s.baseOrZero())
	v, err := s.Signer.Sign(s.Seller, windowValue, s.validBefore(), s.nonce)
	if err != nil {
		return err
	}
	s.last = &v
	if s.Pay != nil {
		if err := s.Pay(ctx, v); err != nil {
			return err
		}
	}
	return nil
}

// forceRedeemLocked submits the current window's highest voucher on-chain, advances the
// window baseline, and rolls a fresh nonce. Caller holds s.mu.
func (s *StreamSettler) forceRedeemLocked(ctx context.Context) error {
	if s.last == nil {
		return nil
	}
	if s.Redeemer != nil {
		if err := s.Redeemer.Redeem(ctx, *s.last); err != nil {
			return fmt.Errorf("peer: force-redeem at ceiling: %w", err)
		}
	}
	amount := s.last.Value
	s.Alloc.Redeem(s.SellerID, amount)
	s.windowBase = new(big.Int).Set(s.reservedOrZero())
	s.last = nil
	s.haveNonce = false // next voucher opens a fresh nonce window
	return s.postLedger(ctx, amount)
}

// postLedger runs the BuyerLedger/SellerLedger hooks (if set) for one real redemption
// of `amount` base units. Caller holds s.mu and has ALREADY confirmed the redemption
// cleared (Redeemer.Redeem succeeded, or no Redeemer configured in a test) and
// updated the Allocator. A hook error propagates to the caller (forceRedeemLocked /
// Close) — the on-chain value already moved, but the internal ledger mirror falling
// behind must not be silently swallowed (the operator's own balance/usage dashboard
// would then under/over-report).
func (s *StreamSettler) postLedger(ctx context.Context, amount *big.Int) error {
	if amount == nil || amount.Sign() <= 0 {
		return nil
	}
	if !amount.IsInt64() {
		return fmt.Errorf("peer: redeemed amount %s overflows int64 micro-USD", amount)
	}
	micro := amount.Int64()
	if s.BuyerLedger != nil {
		if err := s.BuyerLedger(ctx, micro); err != nil {
			return fmt.Errorf("peer: buyer ledger debit: %w", err)
		}
	}
	if s.SellerLedger != nil {
		if err := s.SellerLedger(ctx, micro); err != nil {
			return fmt.Errorf("peer: seller ledger credit: %w", err)
		}
	}
	return nil
}

// Close settles the trailing partial window and redeems the FINAL voucher on-chain. It
// must be called exactly once when the stream ends (success or clean EOF). Safe to call
// after a halted stream — it redeems whatever value was validly delivered.
func (s *StreamSettler) Close(ctx context.Context) error {
	// Settle the trailing (<K) window at the exact token count delivered.
	s.mu.Lock()
	total := s.tokens
	s.mu.Unlock()
	fullValue := new(big.Int).Mul(s.Price, big.NewInt(int64(total)))

	s.mu.Lock()
	needTail := fullValue.Cmp(s.reservedOrZero()) > 0
	s.mu.Unlock()
	if needTail {
		if err := s.settleFinal(ctx, fullValue); err != nil {
			return err
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.finalized || s.last == nil {
		s.finalized = true
		return nil
	}
	if s.Redeemer != nil {
		if err := s.Redeemer.Redeem(ctx, *s.last); err != nil {
			return fmt.Errorf("peer: final redeem: %w", err)
		}
	}
	amount := s.last.Value
	s.Alloc.Redeem(s.SellerID, amount)
	s.finalized = true
	return s.postLedger(ctx, amount)
}

// settleFinal mints the trailing-window voucher for the exact delivered value (not rounded
// to K), so partial completion is paid proportionally (design §3 "no dispute resolution").
func (s *StreamSettler) settleFinal(ctx context.Context, cumulative *big.Int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cumulative.Cmp(s.reservedOrZero()) <= 0 {
		return nil
	}
	delta := new(big.Int).Sub(cumulative, s.reservedOrZero())
	if err := s.Alloc.Reserve(s.SellerID, delta); err != nil {
		return err
	}
	s.reserved = cumulative
	if !s.haveNonce {
		n, err := NewNonce()
		if err != nil {
			return err
		}
		s.nonce = n
		s.haveNonce = true
	}
	windowValue := new(big.Int).Sub(cumulative, s.baseOrZero())
	v, err := s.Signer.Sign(s.Seller, windowValue, s.validBefore(), s.nonce)
	if err != nil {
		return err
	}
	s.last = &v
	if s.Pay != nil {
		if err := s.Pay(ctx, v); err != nil {
			return err
		}
	}
	return nil
}

// LastVoucher returns the highest voucher currently held for the open window (nil after a
// redeem or before the first). Test/observability accessor.
func (s *StreamSettler) LastVoucher() *Voucher {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

func (s *StreamSettler) window() int {
	if s.Window > 0 {
		return s.Window
	}
	return 1
}

func (s *StreamSettler) tokensOf(chunk adapter.ChatChunk) int {
	if s.TokensOf != nil {
		return s.TokensOf(chunk)
	}
	n := 0
	for _, c := range chunk.Choices {
		if c.Delta.Content != "" {
			n++
		}
	}
	return n
}

func (s *StreamSettler) validBefore() int64 {
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	d := s.Validity
	if d <= 0 {
		d = time.Hour
	}
	return now().Add(d).Unix()
}

func (s *StreamSettler) reservedOrZero() *big.Int {
	if s.reserved == nil {
		return new(big.Int)
	}
	return s.reserved
}

func (s *StreamSettler) baseOrZero() *big.Int {
	if s.windowBase == nil {
		return new(big.Int)
	}
	return s.windowBase
}
