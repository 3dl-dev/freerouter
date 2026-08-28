// Package meter is freerouter's in-process METER SEAM: the single interface its
// egress path holds to gate + record every token (contract.md §2.1, CONTRACT-SEAM-1).
//
// freerouter's product code owns UX + routing + provider egress; tenancy + metering +
// ledger live in the in-repo metering/ library (github.com/3dl-dev/freerouter/metering),
// in-process — NOT an external service and NOT an external forge module (the forge
// dependency is severed; design.md §4). This package defines the seam interface and binds
// the in-repo meter behind it. Product code models NO tenant table, NO balance column, NO
// usage store — every billing decision is a call on this seam, whose implementation is the
// metering library's real reserve→settle→record spine, running in-process.
package meter

import (
	"context"
	"time"

	"github.com/3dl-dev/freerouter/metering"
)

// Opaque handles + value types cross the seam by alias to the in-repo metering library's
// types. freerouter never inspects the interiors of TenantRef/Reservation (they
// are opaque — no AccountID arithmetic, no parent walking); it only passes them
// back to the seam (CONTRACT-AUTH-1). The result structs carry the settled numbers
// freerouter relays but never computes.
type (
	TenantRef        = metering.TenantRef
	Reservation      = metering.Reservation
	Usage            = metering.Usage
	SettledUsage     = metering.SettledUsage
	Balance          = metering.Balance
	Credential       = metering.Credential
	GenerationRecord = metering.GenerationRecord
)

// Meter is the in-process seam. Every method is a function call into the in-repo
// metering library; none is an HTTP request. The lifecycle is Reserve → (provider stream) →
// Settle | Release, in the data path — not reported after (CONTRACT-SEAM-2).
// Errors carry an oracle-mirrored HTTP status via metering.HTTPStatus for the relay.
type Meter interface {
	// Resolve maps an opaque Bearer token to a tenant node, or a 401-class error.
	// freerouter keeps no key store of its own (CONTRACT-AUTH-1).
	Resolve(ctx context.Context, bearer string) (TenantRef, error)

	// EstimateMicro converts a pre-call token estimate to a reservation amount
	// using the linked pricing (freerouter computes no prices itself).
	EstimateMicro(ctx context.Context, t TenantRef, modelID string, inputTokenEstimate int) (int64, error)

	// Reserve gates the request: budget cap + nested sub-wallet balance, pre-
	// decrementing an estimate. 402-class error when depleted (CONTRACT-EGRESS-2).
	Reserve(ctx context.Context, t TenantRef, estCostMicro int64) (Reservation, error)

	// Settle finalizes with the actual metered cost: debits the delta and records
	// a usage event into the in-repo meter's store. Returns settled cost + is_byok.
	Settle(ctx context.Context, r Reservation, u Usage) (SettledUsage, error)

	// Release fully refunds an open reservation (provider error, zero tokens).
	Release(ctx context.Context, r Reservation) error

	// Credential resolves the provider secret for this tenant+vendor at egress,
	// walking the tenant tree (operator-root default, BYO override — §4). The
	// secret materializes only here and is never returned to a tenant-facing surface.
	Credential(ctx context.Context, t TenantRef, vendor string) (Credential, error)

	// Balance returns the tenant's nested sub-wallet balance (oracle GET /credits).
	Balance(ctx context.Context, t TenantRef) (Balance, error)

	// Generation returns per-request cost/tokens for one completion
	// (oracle GET /generation?id=), read from the in-repo meter's store.
	Generation(ctx context.Context, t TenantRef, generationID string) (GenerationRecord, error)

	// Usage lists the tenant's recent generations for the activity/history dashboard
	// (oracle §2.4 GET /usage), newest first and capped at limit — the LIST counterpart
	// to Generation, read from the in-repo meter's store. freerouter stands up no usage
	// listing of its own; this relays the ledger's events (CONTRACT-USAGE-1/2).
	Usage(ctx context.Context, t TenantRef, limit int) ([]GenerationRecord, error)
}

// Compile-time proof that the in-repo metering-library meter satisfies freerouter's seam
// with no adapter shim. If the contract's method set and the metering library's surface
// drift apart, this fails to build — the seam is the fixed integration target (CONTRACT-SEAM-3).
var _ Meter = (*metering.Meter)(nil)

// StreamMaxDuration is freerouter's hard ceiling on a single streaming completion.
// CONTRACT-EGRESS-4 / C-18: because the in-repo metering library's reservation reconciler
// runs IN freerouter's process, this deadline MUST stay strictly below the library's
// billing.DefaultReservationTTL — otherwise the reconciler refunds an in-flight
// stream's reservation and the request bills $0. freerouter honors the invariant;
// it does not own the reconciler. Asserted numerically in seam_test.go.
const StreamMaxDuration = 20 * time.Minute

// ReservationTTL exposes the metering library's reservation TTL so callers (and the
// C-18 assertion) read the real library value rather than a copied constant.
func ReservationTTL() time.Duration { return metering.ReservationTTL() }

// HTTPStatus returns the oracle-mirrored HTTP status a seam error carries (401 for
// an unresolvable/revoked key, 402 for a depleted sub-wallet, …), or 500 when the
// error is not a metering-library error. It is a thin passthrough to the metering
// library so the gateway maps seam errors to the wire WITHOUT importing the metering
// package directly — the seam package stays product code's single point of contact
// with the metering library.
func HTTPStatus(err error) int { return metering.HTTPStatus(err) }

// ErrInsufficient is the seam's sentinel for a depleted balance / over-withdrawal: the
// Provisioner's Disburse returns it (wrapped) when a payout exceeds the provider's accrued
// balance, and Reserve returns it for a depleted sub-wallet. Callers detect it with
// errors.Is(err, ErrInsufficient). Aliased from the linked library so the seam stays
// freerouter's single dependency on the metering package — a caller never imports metering
// to classify an over-withdrawal.
var ErrInsufficient = metering.ErrInsufficient

// ErrRateLimited is the seam's sentinel for a key that exceeded its per-key RPM/TPM window
// (parity epic #10). Reserve returns it (as a 429-class metering error) BEFORE any budget/
// balance pre-decrement, so a rate-limited request neither reserves nor egresses. Aliased
// from the linked library so product code classifies a 429 without importing metering.
var ErrRateLimited = metering.ErrRateLimited

// RateLimitSnapshot is the seam's re-export of the metering library's rate-limit header
// state (X-RateLimit-* + Retry-After) carried by a 429 error. The gateway reads it via
// RateLimitInfo to set response headers without importing the metering package directly.
type RateLimitSnapshot = metering.RateLimitSnapshot

// RateLimitInfo extracts the rate-limit header snapshot a 429 seam error carries, ok=false
// when the error is not a rate-limit error. A thin passthrough to the metering library so
// the gateway shapes rate-limit headers through the seam, its single point of contact.
func RateLimitInfo(err error) (RateLimitSnapshot, bool) { return metering.RateLimitInfo(err) }
