package pay

// payout.go is freerouter's PAYOUT ORCHESTRATOR (freerouter-4ba, outcome 10): the
// crash-safe, never-double-pay sequencing that turns a provider's accrued sub-wallet
// balance into a real external transfer. freerouter ORCHESTRATES; it calls the meter's
// ledger legs (Provisioner.Disburse / CreditWallet) and the payment-processor seam
// (pay.Payout, satisfied by the polar impl). It builds NO balance or ledger table — the
// metering-library sub-wallet balance is the single source of truth; the payout Record here tracks only
// EXTERNAL-transfer status (which Polar owns), a payment-orchestration artifact.
//
// Ordering (mirrors the meter's reserve→settle→refund discipline):
//  1. Create a payout Record `payout-<rand>` status=pending {providerAccountID, amount, dest}.
//  2. Disburse(reference=payout-id) — DECREMENT FIRST. Authoritative + reference-idempotent,
//     so a retry can't double-decrement. Over accrued balance → ErrInsufficient (402),
//     record=rejected, NO transfer. Else record=debited.
//  3. Transfer(idempotencyKey=payout-id) — Polar's own idempotency key prevents a double
//     send. Success → record=paid + transferID.
//  4. Transfer FAILURE → CreditWallet(reference=payout-id:refund) restores the balance,
//     record=failed. The provider's accrued balance is made whole; no money left the ledger.
//
// A crash between any two steps is recovered by Resume(payout-id): Disburse and Transfer are
// both reference/key idempotent, so re-driving a pending/debited record advances it exactly
// once. Terminal records (paid/rejected/failed) are no-ops on resume — re-driving them is
// forbidden because a refunded (failed) record has a spent Disburse reference, so a second
// drive could pay without decrementing.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"

	frmeter "github.com/3dl-dev/freerouter/internal/meter"
)

// Status is a payout record's external-transfer lifecycle state.
type Status string

const (
	// StatusPending — record created, ledger not yet decremented.
	StatusPending Status = "pending"
	// StatusRejected — Disburse refused (payout exceeded accrued balance); no transfer.
	StatusRejected Status = "rejected"
	// StatusDebited — ledger decremented; external transfer not yet confirmed.
	StatusDebited Status = "debited"
	// StatusPaid — external transfer succeeded; transferID recorded.
	StatusPaid Status = "paid"
	// StatusFailed — external transfer failed; ledger refunded, provider made whole.
	StatusFailed Status = "failed"
)

// Record is a payout-orchestration artifact tracking one payout's external-transfer status.
// It is NOT a ledger row: the money lives in the provider's metering-library sub-wallet; this only
// records where a single disbursement is in the Disburse→Transfer→(paid|refund) sequence.
type Record struct {
	ID                string `json:"id"`
	ProviderAccountID string `json:"provider_account_id"`
	AmountMicro       int64  `json:"amount_micro"`
	Destination       string `json:"destination"`
	Status            Status `json:"status"`
	TransferID        string `json:"transfer_id,omitempty"`
}

// Errors surfaced by the orchestrator, mapped to HTTP by the core handler.
var (
	// ErrInsufficient — the requested payout exceeded the provider's accrued balance
	// (Disburse refused). Maps to 402.
	ErrInsufficient = errors.New("pay: payout exceeds accrued balance")
	// ErrNoDestination — the provider has set no payout destination. Maps to 400.
	ErrNoDestination = errors.New("pay: no payout destination configured for provider")
	// ErrNothingToPay — the provider's accrued balance is zero (nothing to withdraw). 400.
	ErrNothingToPay = errors.New("pay: no accrued balance to pay out")
	// ErrTransferFailed — the external transfer failed; the ledger was refunded and the
	// record marked failed. Maps to 502.
	ErrTransferFailed = errors.New("pay: external payout transfer failed")
	// ErrNotFound — Resume was asked for an unknown payout id. Maps to 404.
	ErrNotFound = errors.New("pay: payout record not found")
)

// ledgerSeam is the subset of the provisioner the orchestrator needs: the two ledger legs
// of a payout. It is satisfied by frmeter.Provisioner (Disburse + CreditWallet) — the
// orchestrator never touches the ledger directly, only these seam calls.
type ledgerSeam interface {
	Disburse(ctx context.Context, providerAccountID string, amountMicro int64, reference string) error
	CreditWallet(ctx context.Context, billingAccountID string, amountMicro int64, reference string) (frmeter.Balance, error)
}

// Orchestrator sequences a provider payout crash-safely. It holds only seam references + an
// in-memory record/destination store; no ledger or balance of its own.
type Orchestrator struct {
	ledger  ledgerSeam
	meter   frmeter.Meter
	client  Payout
	dests   DestinationStore
	newID   func() string
	mu      sync.Mutex
	records map[string]*Record
}

// NewOrchestrator builds a payout orchestrator over the ledger seam (a frmeter.Provisioner),
// the meter seam (for the accrued-balance read), the payment-processor client, and the
// destination store. The payout-record store is in-memory (external-transfer status is
// orchestration state, not durable ledger — a durable backing is future work).
func NewOrchestrator(ledger ledgerSeam, meter frmeter.Meter, client Payout, dests DestinationStore) *Orchestrator {
	return &Orchestrator{
		ledger:  ledger,
		meter:   meter,
		client:  client,
		dests:   dests,
		newID:   newPayoutID,
		records: map[string]*Record{},
	}
}

// Payout runs a fresh payout for the provider resolved into t. requestedMicro is the amount
// to withdraw; a non-positive value defaults to the provider's FULL current accrued balance.
// The provider account is t.AccountID() (a provider account is its own billing terminus).
// Returns the final Record, or an error (ErrNoDestination/ErrNothingToPay/ErrInsufficient/
// ErrTransferFailed) the caller maps to an HTTP status. The returned Record is a copy.
func (o *Orchestrator) Payout(ctx context.Context, t frmeter.TenantRef, requestedMicro int64) (Record, error) {
	providerAccountID := t.AccountID()
	if providerAccountID == "" {
		return Record{}, fmt.Errorf("pay: cannot pay out an unresolved provider")
	}

	// Destination first: no point decrementing the ledger if there is nowhere to send.
	dest, ok, err := o.dests.GetDestination(ctx, providerAccountID)
	if err != nil {
		return Record{}, fmt.Errorf("pay: read destination: %w", err)
	}
	if !ok || dest == "" {
		return Record{}, ErrNoDestination
	}

	// Resolve the payable amount: default to / cap at the provider's current accrued
	// balance, read through the meter seam (freerouter computes no balance).
	bal, err := o.meter.Balance(ctx, t)
	if err != nil {
		return Record{}, fmt.Errorf("pay: read accrued balance: %w", err)
	}
	amount := requestedMicro
	if amount <= 0 {
		amount = bal.BalanceMicro
	}
	if amount <= 0 {
		return Record{}, ErrNothingToPay
	}

	rec := &Record{
		ID:                o.newID(),
		ProviderAccountID: providerAccountID,
		AmountMicro:       amount,
		Destination:       dest,
		Status:            StatusPending,
	}
	o.put(rec)

	return o.resume(ctx, rec)
}

// Resume re-drives a payout by id after a crash. It is idempotent: pending advances through
// Disburse→Transfer, debited advances through Transfer, and terminal records
// (paid/rejected/failed) are returned unchanged. Unknown id → ErrNotFound.
func (o *Orchestrator) Resume(ctx context.Context, payoutID string) (Record, error) {
	o.mu.Lock()
	rec, ok := o.records[payoutID]
	o.mu.Unlock()
	if !ok {
		return Record{}, ErrNotFound
	}
	return o.resume(ctx, rec)
}

// Get returns a copy of a payout record by id.
func (o *Orchestrator) Get(payoutID string) (Record, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	rec, ok := o.records[payoutID]
	if !ok {
		return Record{}, false
	}
	return *rec, true
}

// resume advances a record from its current status to a terminal state, safely re-runnable.
func (o *Orchestrator) resume(ctx context.Context, rec *Record) (Record, error) {
	switch rec.Status {
	case StatusPaid, StatusRejected, StatusFailed:
		// Terminal: re-driving is forbidden (a refunded record has a spent Disburse
		// reference; a second drive could pay without decrementing). No-op.
		return o.snapshot(rec.ID), nil
	case StatusPending:
		if err := o.disburse(ctx, rec); err != nil {
			return o.snapshot(rec.ID), err
		}
		fallthrough
	case StatusDebited:
		return o.transfer(ctx, rec)
	default:
		return o.snapshot(rec.ID), fmt.Errorf("pay: unknown payout status %q", rec.Status)
	}
}

// disburse runs step 2: DECREMENT FIRST, reference-idempotent on the payout id. On an
// over-balance refusal (metering.ErrInsufficient, surfaced as 402 through the seam) the
// record is marked rejected and ErrInsufficient returned — no transfer happens.
func (o *Orchestrator) disburse(ctx context.Context, rec *Record) error {
	err := o.ledger.Disburse(ctx, rec.ProviderAccountID, rec.AmountMicro, rec.ID)
	if err == nil {
		o.setStatus(rec.ID, StatusDebited)
		return nil
	}
	if errors.Is(err, frmeter.ErrInsufficient) {
		o.setStatus(rec.ID, StatusRejected)
		return ErrInsufficient
	}
	// A non-insufficient ledger error leaves the record pending (safe to Resume later).
	return fmt.Errorf("pay: disburse: %w", err)
}

// transfer runs step 3/4: send via the processor under idempotencyKey=payout-id; on success
// mark paid + record transferID. On FAILURE refund the ledger (reference=payout-id:refund)
// and mark failed — the provider's accrued balance is restored.
func (o *Orchestrator) transfer(ctx context.Context, rec *Record) (Record, error) {
	transferID, err := o.client.Transfer(ctx, rec.Destination, rec.AmountMicro, rec.ID)
	if err != nil {
		// Refund the ledger leg — reference-idempotent, so a retried refund credits once.
		if _, rerr := o.ledger.CreditWallet(ctx, rec.ProviderAccountID, rec.AmountMicro, rec.ID+":refund"); rerr != nil {
			// The refund itself failed: leave the record debited so Resume retries it
			// rather than losing the provider's money. Surface the refund error.
			return o.snapshot(rec.ID), fmt.Errorf("pay: transfer failed AND refund failed: transfer=%v refund=%w", err, rerr)
		}
		o.setStatus(rec.ID, StatusFailed)
		return o.snapshot(rec.ID), ErrTransferFailed
	}
	o.mu.Lock()
	rec.Status = StatusPaid
	rec.TransferID = transferID
	o.mu.Unlock()
	return o.snapshot(rec.ID), nil
}

func (o *Orchestrator) put(rec *Record) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.records[rec.ID] = rec
}

func (o *Orchestrator) setStatus(id string, s Status) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if rec, ok := o.records[id]; ok {
		rec.Status = s
	}
}

func (o *Orchestrator) snapshot(id string) Record {
	o.mu.Lock()
	defer o.mu.Unlock()
	if rec, ok := o.records[id]; ok {
		return *rec
	}
	return Record{}
}

// newPayoutID mints an unguessable payout id "payout-<rand>".
func newPayoutID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand failure is catastrophic and vanishingly rare; a panic here is safer
		// than a predictable id on a money path.
		panic(fmt.Sprintf("pay: payout id entropy: %v", err))
	}
	return "payout-" + hex.EncodeToString(b)
}
