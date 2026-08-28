package core

// payout.go serves freerouter's PROVIDER PAYOUT surface (freerouter-4ba, outcome 10):
// POST /api/v1/payouts, gated by RequireProvider. A provider withdraws their accrued
// sub-wallet earnings to an external Polar connected account. This handler is a THIN relay:
// it resolves the provider tenant (RequireProvider → context), reads an optional amount, and
// hands off to the payout Orchestrator, which owns the crash-safe Disburse→Transfer→(paid|
// refund) sequencing. freerouter stands up NO ledger here — the orchestrator calls the meter
// seam's ledger legs; the payout Record it returns is external-transfer status only.
//
// Config wiring: the route is registered (under RequireProvider) whenever a Provisioner is
// wired, but the handler serves a clean 503 when no Payouts orchestrator is configured — the
// real Polar payout credential (POLAR_ACCESS_TOKEN) is operator-reserved go-live. So a
// provider on an unconfigured gateway gets 503; a non-provider always gets 403 (the gate runs
// first); the rest of the gateway is unaffected.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	frmeter "github.com/3dl-dev/freerouter/internal/meter"
	"github.com/3dl-dev/freerouter/internal/pay"
)

// PayoutRunner is the payout orchestration seam the core handler depends on. It is satisfied
// by *pay.Orchestrator. Declared in core so the shared handler.go names only a core-local
// type (Config.Payouts) — the concrete orchestrator + its wiring live outside core.
type PayoutRunner interface {
	// Payout runs a fresh payout for the provider resolved into t; requestedMicro <= 0
	// defaults to the provider's full accrued balance.
	Payout(ctx context.Context, t frmeter.TenantRef, requestedMicro int64) (pay.Record, error)
	// Resume re-drives an existing payout by id (crash recovery; idempotent).
	Resume(ctx context.Context, payoutID string) (pay.Record, error)
}

// PayoutRequest is the body for POST /api/v1/payouts. amount_usd is the amount to withdraw;
// a non-positive/absent value withdraws the provider's FULL current accrued balance.
type PayoutRequest struct {
	AmountUSD float64 `json:"amount_usd"`
}

// PayoutResponse returns the payout record inside a `data` envelope (parity with the other
// marketplace surfaces). It carries external-transfer status only — never a ledger figure
// beyond the amount this payout moved.
type PayoutResponse struct {
	Data pay.Record `json:"data"`
}

// handlePayout is the RequireProvider-gated payout initiator. cfg.Payouts nil → 503 (real
// payout reserved to operator go-live). The provider tenant is already resolved into the
// request context by RequireProvider.
func handlePayout(cfg *Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if cfg.Payouts == nil {
			writeAPIError(w, http.StatusServiceUnavailable, "payouts are not configured (operator-reserved go-live)")
			return
		}
		t, ok := TenantFromContext(r.Context())
		if !ok {
			writeAPIError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		var req PayoutRequest
		if r.Body != nil {
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil && err.Error() != "EOF" {
				writeAPIError(w, http.StatusBadRequest, "invalid payout body")
				return
			}
		}
		// A non-positive amount is legal: it means "pay out my full accrued balance".
		var amountMicro int64
		if req.AmountUSD > 0 {
			amountMicro = int64(req.AmountUSD * 1_000_000)
			if amountMicro <= 0 {
				writeAPIError(w, http.StatusBadRequest, "amount_usd too small to pay out")
				return
			}
		}
		rec, err := cfg.Payouts.Payout(r.Context(), t, amountMicro)
		if err != nil {
			writePayoutError(w, rec, err)
			return
		}
		writeJSON(w, http.StatusOK, PayoutResponse{Data: rec})
	}
}

// writePayoutError maps orchestrator errors to oracle-shaped HTTP statuses. The two
// money-path outcomes carry the payout RECORD in the body so the provider sees its terminal
// status: an over-balance rejection is 402 (record status=rejected), and a failed external
// transfer is 502 (record status=failed, balance already refunded). A missing destination or
// empty balance is a plain 400 error envelope; anything else is a 500.
func writePayoutError(w http.ResponseWriter, rec pay.Record, err error) {
	switch {
	case errors.Is(err, pay.ErrInsufficient):
		writeJSON(w, http.StatusPaymentRequired, PayoutResponse{Data: rec})
	case errors.Is(err, pay.ErrTransferFailed):
		writeJSON(w, http.StatusBadGateway, PayoutResponse{Data: rec})
	case errors.Is(err, pay.ErrNoDestination):
		writeAPIError(w, http.StatusBadRequest, "no payout destination configured")
	case errors.Is(err, pay.ErrNothingToPay):
		writeAPIError(w, http.StatusBadRequest, "no accrued balance to pay out")
	default:
		writeAPIError(w, http.StatusInternalServerError, "could not process payout")
	}
}
