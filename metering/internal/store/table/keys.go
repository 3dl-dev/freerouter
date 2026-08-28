package table

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/data/aztables"

	"github.com/3dl-dev/freerouter/metering/internal/identity"
)

// KeyStore is the durable identity.KeyStore over Table Storage: API keys stored as
// SHA-256 hashes, one entity per key (RowKey = token hash) under a single partition.
// Auth is stateless per request — every Lookup is a direct GetEntity — so a restarted,
// scaled-from-zero process authenticates exactly the keys a previous process minted.
type KeyStore struct {
	client *aztables.Client
}

var _ identity.KeyStore = (*KeyStore)(nil)

type keyEntity struct {
	PartitionKey string `json:"PartitionKey"`
	RowKey       string `json:"RowKey"` // token hash

	AccountID       string `json:"AccountID"`
	ParentAccountID string `json:"ParentAccountID"`
	Role            string `json:"Role"`
	DailyBudget     string `json:"DailyBudget"`   // decimal int (whole USD)
	MonthlyBudget   string `json:"MonthlyBudget"` // decimal int (whole USD)
	RPM             string `json:"RPM"`           // decimal int (requests/min; 0 = unlimited)
	TPM             string `json:"TPM"`           // decimal int (tokens/min; 0 = unlimited)
	CreatedAt       string `json:"CreatedAt"`
	Revoked         bool   `json:"Revoked"`
	RevokedAt       string `json:"RevokedAt"`
}

func keyToRecord(e keyEntity) (identity.KeyRecord, error) {
	r := identity.KeyRecord{
		TokenHash:       e.RowKey,
		AccountID:       e.AccountID,
		ParentAccountID: e.ParentAccountID,
		Role:            identity.Role(e.Role),
		Revoked:         e.Revoked,
	}
	db, err := atoi(e.DailyBudget)
	if err != nil {
		return identity.KeyRecord{}, fmt.Errorf("tablestore: parse daily_budget: %w", err)
	}
	mb, err := atoi(e.MonthlyBudget)
	if err != nil {
		return identity.KeyRecord{}, fmt.Errorf("tablestore: parse monthly_budget: %w", err)
	}
	r.DailyBudget = int(db)
	r.MonthlyBudget = int(mb)
	// RPM/TPM tolerate an empty string (an entity written before rate limiting existed) as 0.
	if e.RPM != "" {
		rpm, err := atoi(e.RPM)
		if err != nil {
			return identity.KeyRecord{}, fmt.Errorf("tablestore: parse rpm: %w", err)
		}
		r.RPM = int(rpm)
	}
	if e.TPM != "" {
		tpm, err := atoi(e.TPM)
		if err != nil {
			return identity.KeyRecord{}, fmt.Errorf("tablestore: parse tpm: %w", err)
		}
		r.TPM = int(tpm)
	}
	if e.CreatedAt != "" {
		if t, err := time.Parse(time.RFC3339Nano, e.CreatedAt); err == nil {
			r.CreatedAt = t
		}
	}
	if e.RevokedAt != "" {
		if t, err := time.Parse(time.RFC3339Nano, e.RevokedAt); err == nil {
			r.RevokedAt = &t
		}
	}
	return r, nil
}

// Lookup implements identity.KeyStore. ErrKeyNotFound if absent; ErrKeyRevoked if revoked.
func (s *KeyStore) Lookup(ctx context.Context, tokenHash string) (identity.KeyRecord, error) {
	resp, err := s.client.GetEntity(ctx, partKey, tokenHash, nil)
	if err != nil {
		if isNotFound(err) {
			return identity.KeyRecord{}, identity.ErrKeyNotFound
		}
		return identity.KeyRecord{}, fmt.Errorf("tablestore: lookup key: %w", err)
	}
	var e keyEntity
	if err := unmarshalEntity(resp.Value, &e); err != nil {
		return identity.KeyRecord{}, err
	}
	r, err := keyToRecord(e)
	if err != nil {
		return identity.KeyRecord{}, err
	}
	if r.Revoked {
		return identity.KeyRecord{}, identity.ErrKeyRevoked
	}
	return r, nil
}

// Create implements identity.KeyStore. ErrKeyExists on a duplicate token hash (the
// AddEntity 409).
func (s *KeyStore) Create(ctx context.Context, record identity.KeyRecord) error {
	e := keyEntity{
		PartitionKey:    partKey,
		RowKey:          record.TokenHash,
		AccountID:       record.AccountID,
		ParentAccountID: record.ParentAccountID,
		Role:            string(record.Role),
		DailyBudget:     itoa(int64(record.DailyBudget)),
		MonthlyBudget:   itoa(int64(record.MonthlyBudget)),
		RPM:             itoa(int64(record.RPM)),
		TPM:             itoa(int64(record.TPM)),
		Revoked:         record.Revoked,
	}
	if !record.CreatedAt.IsZero() {
		e.CreatedAt = record.CreatedAt.UTC().Format(time.RFC3339Nano)
	}
	if record.RevokedAt != nil {
		e.RevokedAt = record.RevokedAt.UTC().Format(time.RFC3339Nano)
	}
	data, err := marshalEntity(e)
	if err != nil {
		return err
	}
	if _, err := s.client.AddEntity(ctx, data, nil); err != nil {
		if isConflict(err) {
			return identity.ErrKeyExists
		}
		return fmt.Errorf("tablestore: create key: %w", err)
	}
	return nil
}

// ListByAccount implements identity.KeyStore: every key (revoked included) for the account.
// Keys live under one partition, so this lists the partition and filters in-process (the same
// full-scan pattern the reservations/usage stores use for their small partitions).
func (s *KeyStore) ListByAccount(ctx context.Context, accountID string) ([]identity.KeyRecord, error) {
	pager := s.client.NewListEntitiesPager(nil)
	var out []identity.KeyRecord
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("tablestore: list keys: %w", err)
		}
		for _, raw := range page.Entities {
			var e keyEntity
			if err := json.Unmarshal(raw, &e); err != nil {
				continue
			}
			if e.AccountID != accountID {
				continue
			}
			r, err := keyToRecord(e)
			if err != nil {
				return nil, err
			}
			out = append(out, r)
		}
	}
	return out, nil
}

// Revoke implements identity.KeyStore: marks the key revoked (one-way). ErrKeyNotFound if absent.
func (s *KeyStore) Revoke(ctx context.Context, tokenHash string) error {
	resp, err := s.client.GetEntity(ctx, partKey, tokenHash, nil)
	if err != nil {
		if isNotFound(err) {
			return identity.ErrKeyNotFound
		}
		return fmt.Errorf("tablestore: revoke: get key: %w", err)
	}
	var e keyEntity
	if err := unmarshalEntity(resp.Value, &e); err != nil {
		return err
	}
	if e.Revoked {
		return nil // idempotent
	}
	e.Revoked = true
	e.RevokedAt = time.Now().UTC().Format(time.RFC3339Nano)
	data, err := marshalEntity(e)
	if err != nil {
		return err
	}
	if _, err := s.client.UpdateEntity(ctx, data, &aztables.UpdateEntityOptions{UpdateMode: aztables.UpdateModeReplace}); err != nil {
		return fmt.Errorf("tablestore: revoke: update key: %w", err)
	}
	return nil
}

// Delete implements identity.KeyStore: hard-removes the key entity. ErrKeyNotFound if absent.
func (s *KeyStore) Delete(ctx context.Context, tokenHash string) error {
	if _, err := s.client.DeleteEntity(ctx, partKey, tokenHash, nil); err != nil {
		if isNotFound(err) {
			return identity.ErrKeyNotFound
		}
		return fmt.Errorf("tablestore: delete key: %w", err)
	}
	return nil
}
