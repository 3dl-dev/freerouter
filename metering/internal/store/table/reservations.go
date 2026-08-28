package table

import (
	"context"
	"fmt"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/data/aztables"

	"github.com/3dl-dev/freerouter/metering/internal/ledger"
)

// ReservationStore is the durable ledger.ReservationStore over Table Storage. Balance
// reservations survive a process restart (BalanceLimiter.LoadReservations recovers
// holds a crashed pre-decrement left open). Every reservation lives under one partition
// with RowKey = reservation id, so a claim by id alone — the only handle Adjust/Refund
// hold — is a direct GetEntity + conditional DeleteEntity, no scan.
//
// LoadAndDelete is the ATOMIC CLAIM that guards against a double-settle: GetEntity
// captures the reservation AND its server ETag, then DeleteEntity{IfMatch:etag} removes
// it only if nobody has touched it since. Two concurrent claimers both read the same
// ETag but only one conditional delete succeeds; the loser gets a 412 (or a 404 if the
// winner already deleted) → ErrReservationNotFound. This reproduces the TOCTOU guarantee
// the sql backend gets from read-delete-in-tx / DELETE ... RETURNING, over server ETags.
type ReservationStore struct {
	client *aztables.Client
}

var _ ledger.ReservationStore = (*ReservationStore)(nil)

type reservationEntity struct {
	PartitionKey string `json:"PartitionKey"` // partReservation
	RowKey       string `json:"RowKey"`       // reservation id

	BillingAccountID   string `json:"BillingAccountID"`
	EstimatedCostMicro string `json:"EstimatedCostMicro"` // decimal int64 µUSD
	CreatedAt          string `json:"CreatedAt"`
	TTLNanos           string `json:"TTLNanos"` // decimal int64 (time.Duration)
}

func reservationToRecord(e reservationEntity) (ledger.BalanceReservation, error) {
	r := ledger.BalanceReservation{
		ID:               e.RowKey,
		BillingAccountID: e.BillingAccountID,
	}
	cost, err := atoi(e.EstimatedCostMicro)
	if err != nil {
		return ledger.BalanceReservation{}, fmt.Errorf("tablestore: parse estimated_cost_micro: %w", err)
	}
	r.EstimatedCostMicro = cost
	ttl, err := atoi(e.TTLNanos)
	if err != nil {
		return ledger.BalanceReservation{}, fmt.Errorf("tablestore: parse ttl_nanos: %w", err)
	}
	r.TTL = time.Duration(ttl)
	t, err := time.Parse(time.RFC3339Nano, e.CreatedAt)
	if err != nil {
		return ledger.BalanceReservation{}, fmt.Errorf("tablestore: parse created_at: %w", err)
	}
	r.CreatedAt = t
	return r, nil
}

// Save implements ledger.ReservationStore (upsert by id).
func (s *ReservationStore) Save(ctx context.Context, r ledger.BalanceReservation) error {
	e := reservationEntity{
		PartitionKey:       partReservation,
		RowKey:             r.ID,
		BillingAccountID:   r.BillingAccountID,
		EstimatedCostMicro: itoa(r.EstimatedCostMicro),
		CreatedAt:          r.CreatedAt.UTC().Format(time.RFC3339Nano),
		TTLNanos:           itoa(int64(r.TTL)),
	}
	data, err := marshalEntity(e)
	if err != nil {
		return err
	}
	if _, err := s.client.UpsertEntity(ctx, data, &aztables.UpsertEntityOptions{
		UpdateMode: aztables.UpdateModeReplace,
	}); err != nil {
		return fmt.Errorf("tablestore: save reservation: %w", err)
	}
	return nil
}

func (s *ReservationStore) load(ctx context.Context, id string) (ledger.BalanceReservation, string, error) {
	resp, err := s.client.GetEntity(ctx, partReservation, id, nil)
	if err != nil {
		if isNotFound(err) {
			return ledger.BalanceReservation{}, "", ledger.ErrReservationNotFound
		}
		return ledger.BalanceReservation{}, "", fmt.Errorf("tablestore: load reservation: %w", err)
	}
	var e reservationEntity
	if err := unmarshalEntity(resp.Value, &e); err != nil {
		return ledger.BalanceReservation{}, "", err
	}
	r, err := reservationToRecord(e)
	if err != nil {
		return ledger.BalanceReservation{}, "", err
	}
	return r, string(resp.ETag), nil
}

// Load implements ledger.ReservationStore.
func (s *ReservationStore) Load(ctx context.Context, id string) (ledger.BalanceReservation, error) {
	r, _, err := s.load(ctx, id)
	return r, err
}

// Delete implements ledger.ReservationStore (idempotent — a 404 is not an error).
func (s *ReservationStore) Delete(ctx context.Context, id string) error {
	if _, err := s.client.DeleteEntity(ctx, partReservation, id, nil); err != nil {
		if isNotFound(err) {
			return nil
		}
		return fmt.Errorf("tablestore: delete reservation: %w", err)
	}
	return nil
}

// LoadAndDelete implements ledger.ReservationStore — the atomic claim. Read the entity
// (with its ETag), then conditionally delete it under IfMatch:etag. A concurrent claimer
// that lost the race gets a 412 (or 404) → ErrReservationNotFound, so only one
// settle/refund wins. This is the double-settle guard.
func (s *ReservationStore) LoadAndDelete(ctx context.Context, id string) (ledger.BalanceReservation, error) {
	r, etag, err := s.load(ctx, id)
	if err != nil {
		return ledger.BalanceReservation{}, err
	}
	if _, err := s.client.DeleteEntity(ctx, partReservation, id, &aztables.DeleteEntityOptions{
		IfMatch: etagPtr(etag),
	}); err != nil {
		if isPreconditionFailed(err) || isNotFound(err) {
			return ledger.BalanceReservation{}, ledger.ErrReservationNotFound
		}
		return ledger.BalanceReservation{}, fmt.Errorf("tablestore: claim reservation: %w", err)
	}
	return r, nil
}

// ListExpired implements ledger.ReservationStore. Reservations with TTL == 0 never
// expire (matching the Memory/SQL backends); the filter runs in Go over the scan.
func (s *ReservationStore) ListExpired(ctx context.Context, cutoff time.Time) ([]ledger.BalanceReservation, error) {
	all, err := s.List(ctx)
	if err != nil {
		return nil, err
	}
	var expired []ledger.BalanceReservation
	for _, r := range all {
		if r.TTL > 0 && r.CreatedAt.Add(r.TTL).Before(cutoff) {
			expired = append(expired, r)
		}
	}
	return expired, nil
}

// List implements ledger.ReservationStore (one-partition scan).
func (s *ReservationStore) List(ctx context.Context) ([]ledger.BalanceReservation, error) {
	pager := s.client.NewListEntitiesPager(nil)
	var out []ledger.BalanceReservation
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("tablestore: list reservations: %w", err)
		}
		for _, raw := range page.Entities {
			var e reservationEntity
			if err := unmarshalEntity(raw, &e); err != nil {
				return nil, err
			}
			r, err := reservationToRecord(e)
			if err != nil {
				return nil, err
			}
			out = append(out, r)
		}
	}
	return out, nil
}
