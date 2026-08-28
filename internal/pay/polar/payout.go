// Package polar holds freerouter's PAYMENT-PROCESSOR seam: the thin, freerouter-owned
// boundary over Polar for moving real money. It lives OUTSIDE the metering library and
// OFF the frmeter.Provisioner seam by design — conformance S-5 structurally forbids a
// payment-processor method on the Provisioner (the ledger seam), so the capability to
// move external money is isolated here. freerouter ORCHESTRATES this seam and CALLS the
// meter's Disburse/CreditWallet (the ledger legs); it builds no balance or ledger table.
//
// This file is the payout (money-OUT) half: a provider withdraws their accrued earnings
// to an external Polar connected account. The webhook/checkout (money-IN) half is a
// sibling concern (lane 357) and is NOT built here.
package polar

import (
	"context"
	"errors"
	"sync"

	"github.com/3dl-dev/freerouter/internal/pay"
)

// This file is Polar's implementation of the PROCESSOR-NEUTRAL pay.Payout seam (money-OUT):
// transfer amountMicro µUSD to an external Polar connected-account, idempotent on idempotencyKey
// (the payout record id — Polar's own idempotency guarantee, so a retried transfer of the same
// payout can never double-send even if freerouter re-drives the orchestration after a crash). The
// external-transfer capability lives ONLY on pay.Payout; it is NEVER added to frmeter.Provisioner
// (S-5): the ledger seam decrements the provider's accrued balance; THIS seam moves the real money.

// ErrPayoutReserved is returned by the REAL (unimplemented) Polar payout client. Moving
// real money to a provider's connected account is the operator-reserved go-live tail — the
// live Polar transfer/connected-account call is deliberately NOT wired. The seam, the
// orchestration, and the crash-safe ordering are all proven now against the fake; only the
// final external call is reserved. When it lands, replace realClient.Transfer's body.
var ErrPayoutReserved = errors.New("polar: real payout transfer is reserved to operator go-live (not yet implemented)")

// realClient is the production PayoutClient stub. It holds the operator's Polar access
// token (shared with checkout) and, when the go-live tail is built, will POST a transfer to
// a Polar connected account under idempotencyKey. TODAY every Transfer returns
// ErrPayoutReserved: the orchestrator then refunds the provider's ledger balance and marks
// the payout failed, so no money moves and no accrued balance is lost. This is the reserved
// tail made SAFE — the ledger discipline holds even before the external call exists.
type realClient struct {
	accessToken string
	apiBase     string
}

// NewPolarPayoutClient builds the production payout client from the operator's Polar access
// token. It is wired only when the token is configured; absent it, the payouts route
// degrades to a clean 503 (real payout is operator-reserved). apiBase defaults to Polar's
// production base when empty.
func NewPolarPayoutClient(accessToken, apiBase string) pay.Payout {
	if apiBase == "" {
		apiBase = "https://api.polar.sh"
	}
	return &realClient{accessToken: accessToken, apiBase: apiBase}
}

// Transfer is the RESERVED go-live tail. The real Polar connected-account transfer POST
// belongs here (Bearer accessToken, idempotency-key header = idempotencyKey). Until the
// operator authorizes go-live it returns ErrPayoutReserved — the orchestrator handles this
// exactly like any transfer failure (refund + mark failed), so wiring the token is safe.
func (c *realClient) Transfer(_ context.Context, _ string, _ int64, _ string) (string, error) {
	return "", ErrPayoutReserved
}

// FakePayoutClient is an in-memory PayoutClient for tests: it RECORDS every transfer keyed
// by idempotencyKey and NEVER double-sends for a repeated key (Polar's own idempotency
// contract, modeled). A configurable failNext makes the next transfer fail, to exercise the
// orchestrator's refund-on-failure path.
type FakePayoutClient struct {
	mu sync.Mutex
	// transfers maps idempotencyKey → the recorded transfer. A repeated key returns the
	// SAME transfer id without recording a second one — the no-double-send guarantee.
	transfers map[string]FakeTransfer
	// fail, when true, makes the NEXT Transfer return an error (and record nothing), so a
	// test can drive the refund path. It is one-shot: it resets after firing.
	fail    bool
	failErr error
}

// FakeTransfer is one recorded transfer.
type FakeTransfer struct {
	TransferID  string
	Destination string
	AmountMicro int64
}

// NewFakePayoutClient builds an empty fake.
func NewFakePayoutClient() *FakePayoutClient {
	return &FakePayoutClient{transfers: map[string]FakeTransfer{}}
}

// FailNext arms the fake to fail its next Transfer with err (or a default error when nil),
// then reset. Used to exercise the orchestrator's refund-on-failure discipline.
func (f *FakePayoutClient) FailNext(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = true
	if err == nil {
		err = errors.New("polar: fake transfer failure")
	}
	f.failErr = err
}

// Transfer records the transfer under idempotencyKey. A repeated key is a no-op that
// returns the already-recorded transfer id (no second send). An armed failure fires once,
// records nothing, and returns the error — mirroring a real processor rejecting the send.
func (f *FakePayoutClient) Transfer(_ context.Context, destinationAccount string, amountMicro int64, idempotencyKey string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		f.fail = false
		err := f.failErr
		f.failErr = nil
		return "", err
	}
	if existing, ok := f.transfers[idempotencyKey]; ok {
		// Idempotent replay: the same key never sends twice.
		return existing.TransferID, nil
	}
	tr := FakeTransfer{
		TransferID:  "tr-" + idempotencyKey,
		Destination: destinationAccount,
		AmountMicro: amountMicro,
	}
	f.transfers[idempotencyKey] = tr
	return tr.TransferID, nil
}

// Count returns how many DISTINCT transfers were recorded (a repeated key adds none).
func (f *FakePayoutClient) Count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.transfers)
}

// TransferFor returns the recorded transfer for an idempotency key.
func (f *FakePayoutClient) TransferFor(idempotencyKey string) (FakeTransfer, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	tr, ok := f.transfers[idempotencyKey]
	return tr, ok
}

// Compile-time proofs that both clients satisfy the neutral seam.
var (
	_ pay.Payout = (*realClient)(nil)
	_ pay.Payout = (*FakePayoutClient)(nil)
)
