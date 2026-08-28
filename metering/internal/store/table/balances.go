package table

import (
	"context"
	"encoding/hex"
	"fmt"

	"github.com/Azure/azure-sdk-for-go/sdk/data/aztables"

	"github.com/3dl-dev/freerouter/metering/internal/ledger"
)

// BalanceStore is the durable ledger.BalanceStore over Table Storage: one balance
// entity per account, partitioned by account id (RowKey fixed "balance"). The ETag is
// the SERVER-NATIVE ETag Table Storage returns — no version column. Every mutation is a
// read-then-conditional-write: GetEntity yields (balance, currentETag); the caller's
// expected etag is checked against currentETag (ErrETagMismatch on drift, exactly as
// the sql backend checks the version it re-reads under lock), the new balance is
// computed, and UpdateEntity{IfMatch:currentETag} commits it. A 412 from the server
// (someone wrote between our read and write) also maps to ErrETagMismatch, so the
// BalanceLimiter's bounded retry converges with no lost update — the same optimistic
// concurrency the Memory/SQL backends prove, over server ETags instead of a version.
type BalanceStore struct {
	client *aztables.Client
}

var _ ledger.BalanceStore = (*BalanceStore)(nil)

type balanceEntity struct {
	PartitionKey string `json:"PartitionKey"` // account id
	RowKey       string `json:"RowKey"`       // rowBalance
	BalanceMicro string `json:"BalanceMicro"` // decimal int64 µUSD
}

// appliedRefEntity marks an idempotency reference as applied for an account. It lives
// in the SAME partition as the account's balance (PartitionKey = accountID) so the
// balance update and the reference insert commit as ONE Entity Group Transaction — the
// atomicity that makes a reference-keyed Credit/Debit exactly-once. RowKey encodes the
// opaque reference (hex, so any reference string is a legal RowKey).
type appliedRefEntity struct {
	PartitionKey string `json:"PartitionKey"` // account id
	RowKey       string `json:"RowKey"`       // rowRefPrefix + hex(reference)
}

// rowRefPrefix namespaces applied-reference RowKeys away from the fixed rowBalance in
// the account's partition.
const rowRefPrefix = "ref-"

// refRowKey encodes an opaque reference into a Table-Storage-safe RowKey. Hex keeps the
// RowKey free of the characters Table Storage forbids (/ \ # ? and control chars).
func refRowKey(reference string) string {
	return rowRefPrefix + hex.EncodeToString([]byte(reference))
}

// read fetches the current balance and its server ETag, mapping 404 to ErrBalanceNotFound.
func (s *BalanceStore) read(ctx context.Context, accountID string) (int64, string, error) {
	resp, err := s.client.GetEntity(ctx, accountID, rowBalance, nil)
	if err != nil {
		if isNotFound(err) {
			return 0, "", ledger.ErrBalanceNotFound
		}
		return 0, "", fmt.Errorf("tablestore: get balance: %w", err)
	}
	var e balanceEntity
	if err := unmarshalEntity(resp.Value, &e); err != nil {
		return 0, "", err
	}
	v, err := atoi(e.BalanceMicro)
	if err != nil {
		return 0, "", fmt.Errorf("tablestore: parse balance_micro: %w", err)
	}
	return v, string(resp.ETag), nil
}

// GetBalance implements ledger.BalanceStore (plain read; ETag is the server ETag).
func (s *BalanceStore) GetBalance(ctx context.Context, accountID string) (ledger.BalanceRecord, error) {
	v, etag, err := s.read(ctx, accountID)
	if err != nil {
		return ledger.BalanceRecord{}, err
	}
	return ledger.BalanceRecord{AccountID: accountID, BalanceMicro: v, ETag: etag}, nil
}

// InitBalance implements ledger.BalanceStore. AddEntity errors (409) if a record already
// exists — the same "already exists" the Memory/SQL backends give.
func (s *BalanceStore) InitBalance(ctx context.Context, accountID string, initialMicro int64) error {
	e := balanceEntity{PartitionKey: accountID, RowKey: rowBalance, BalanceMicro: itoa(initialMicro)}
	data, err := marshalEntity(e)
	if err != nil {
		return err
	}
	if _, err := s.client.AddEntity(ctx, data, nil); err != nil {
		if isConflict(err) {
			return fmt.Errorf("ledger: balance already exists for account %q", accountID)
		}
		return fmt.Errorf("tablestore: init balance: %w", err)
	}
	return nil
}

// mutate reads the current row + server ETag, verifies the caller's etag matches it
// (ErrETagMismatch otherwise), applies fn, and conditionally writes back under
// IfMatch:currentETag. A 412 maps to ErrETagMismatch. This is the ETag CAS the balance
// interface promises, over Table Storage's server ETag.
func (s *BalanceStore) mutate(ctx context.Context, accountID, etag string,
	fn func(bal int64) (newBal int64, err error),
) (ledger.BalanceRecord, error) {
	bal, curETag, err := s.read(ctx, accountID)
	if err != nil {
		return ledger.BalanceRecord{}, err
	}
	if curETag != etag {
		return ledger.BalanceRecord{}, ledger.ErrETagMismatch
	}
	newBal, err := fn(bal)
	if err != nil {
		return ledger.BalanceRecord{}, err
	}
	e := balanceEntity{PartitionKey: accountID, RowKey: rowBalance, BalanceMicro: itoa(newBal)}
	data, err := marshalEntity(e)
	if err != nil {
		return ledger.BalanceRecord{}, err
	}
	resp, err := s.client.UpdateEntity(ctx, data, &aztables.UpdateEntityOptions{
		IfMatch:    etagPtr(curETag),
		UpdateMode: aztables.UpdateModeReplace,
	})
	if err != nil {
		if isPreconditionFailed(err) || isNotFound(err) {
			return ledger.BalanceRecord{}, ledger.ErrETagMismatch
		}
		return ledger.BalanceRecord{}, fmt.Errorf("tablestore: update balance: %w", err)
	}
	return ledger.BalanceRecord{AccountID: accountID, BalanceMicro: newBal, ETag: string(resp.ETag)}, nil
}

// DecrementBalance implements ledger.BalanceStore (single-pool decrement with floor).
func (s *BalanceStore) DecrementBalance(ctx context.Context, accountID string, amountMicro, floor int64, etag string) (ledger.BalanceRecord, error) {
	if amountMicro < 0 {
		return ledger.BalanceRecord{}, fmt.Errorf("ledger: amountMicro must be >= 0, got %d", amountMicro)
	}
	return s.mutate(ctx, accountID, etag, func(bal int64) (int64, error) {
		newValue := bal - amountMicro
		if newValue < floor {
			return 0, ledger.ErrBalanceDepleted
		}
		return newValue, nil
	})
}

// AddBalance implements ledger.BalanceStore.
func (s *BalanceStore) AddBalance(ctx context.Context, accountID string, amountMicro int64, etag string) (ledger.BalanceRecord, error) {
	if amountMicro < 0 {
		return ledger.BalanceRecord{}, fmt.Errorf("ledger: amountMicro must be >= 0, got %d", amountMicro)
	}
	return s.mutate(ctx, accountID, etag, func(bal int64) (int64, error) {
		return bal + amountMicro, nil
	})
}

// AddBalanceRef implements ledger.BalanceStore (reference-idempotent credit).
func (s *BalanceStore) AddBalanceRef(ctx context.Context, accountID string, amountMicro int64, reference, etag string) (ledger.BalanceRecord, bool, error) {
	if amountMicro < 0 {
		return ledger.BalanceRecord{}, false, fmt.Errorf("ledger: amountMicro must be >= 0, got %d", amountMicro)
	}
	return s.mutateRef(ctx, accountID, reference, etag, func(bal int64) (int64, error) {
		return bal + amountMicro, nil
	})
}

// SubtractBalanceRef implements ledger.BalanceStore (reference-idempotent floored-at-zero debit).
func (s *BalanceStore) SubtractBalanceRef(ctx context.Context, accountID string, amountMicro int64, reference, etag string) (ledger.BalanceRecord, bool, error) {
	if amountMicro < 0 {
		return ledger.BalanceRecord{}, false, fmt.Errorf("ledger: amountMicro must be >= 0, got %d", amountMicro)
	}
	return s.mutateRef(ctx, accountID, reference, etag, func(bal int64) (int64, error) {
		newValue := bal - amountMicro
		if newValue < 0 {
			return 0, ledger.ErrBalanceDepleted
		}
		return newValue, nil
	})
}

// refApplied reports whether reference is recorded for accountID (a point GetEntity in
// the account's partition), mapping 404 to "not applied".
func (s *BalanceStore) refApplied(ctx context.Context, accountID, reference string) (bool, error) {
	_, err := s.client.GetEntity(ctx, accountID, refRowKey(reference), nil)
	if err != nil {
		if isNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("tablestore: get applied reference: %w", err)
	}
	return true, nil
}

// mutateRef is the reference-idempotent sibling of mutate. Atomicity over Table Storage
// (which has no SQL transaction) comes from an Entity Group Transaction: the balance
// entity and the applied-reference entity share the account's partition, so a single
// SubmitTransaction commits BOTH or NEITHER — the balance can never move without the
// reference being recorded, and vice versa. Flow: read (balance, server ETag); if the
// non-empty reference is already applied, no-op BEFORE the ETag check; else verify the
// ETag, compute the new balance (fn may floor to ErrBalanceDepleted), and batch
// [UpdateReplace balance IfMatch:etag, Add ref]. A failed batch is disambiguated by
// re-reading the reference: present now means a concurrent same-reference writer won
// (its batch was atomic, so the balance moved exactly once) → no-op; absent means the
// balance ETag was stale → ErrETagMismatch so the caller re-reads and retries. An empty
// reference is non-idempotent: a plain conditional UpdateEntity, recording nothing.
func (s *BalanceStore) mutateRef(ctx context.Context, accountID, reference, etag string,
	fn func(bal int64) (newBal int64, err error),
) (ledger.BalanceRecord, bool, error) {
	bal, curETag, err := s.read(ctx, accountID)
	if err != nil {
		return ledger.BalanceRecord{}, false, err
	}
	if reference != "" {
		applied, err := s.refApplied(ctx, accountID, reference)
		if err != nil {
			return ledger.BalanceRecord{}, false, err
		}
		if applied {
			return ledger.BalanceRecord{AccountID: accountID, BalanceMicro: bal, ETag: curETag}, false, nil
		}
	}
	if curETag != etag {
		return ledger.BalanceRecord{}, false, ledger.ErrETagMismatch
	}
	newBal, err := fn(bal)
	if err != nil {
		return ledger.BalanceRecord{}, false, err
	}

	if reference == "" {
		// Non-idempotent path: a plain conditional replace, no reference entity.
		data, err := marshalEntity(balanceEntity{PartitionKey: accountID, RowKey: rowBalance, BalanceMicro: itoa(newBal)})
		if err != nil {
			return ledger.BalanceRecord{}, false, err
		}
		resp, err := s.client.UpdateEntity(ctx, data, &aztables.UpdateEntityOptions{
			IfMatch:    etagPtr(curETag),
			UpdateMode: aztables.UpdateModeReplace,
		})
		if err != nil {
			if isPreconditionFailed(err) || isNotFound(err) {
				return ledger.BalanceRecord{}, false, ledger.ErrETagMismatch
			}
			return ledger.BalanceRecord{}, false, fmt.Errorf("tablestore: update balance: %w", err)
		}
		return ledger.BalanceRecord{AccountID: accountID, BalanceMicro: newBal, ETag: string(resp.ETag)}, true, nil
	}

	// Atomic path: update balance AND insert the reference in one Entity Group
	// Transaction over the account's partition.
	balData, err := marshalEntity(balanceEntity{PartitionKey: accountID, RowKey: rowBalance, BalanceMicro: itoa(newBal)})
	if err != nil {
		return ledger.BalanceRecord{}, false, err
	}
	refData, err := marshalEntity(appliedRefEntity{PartitionKey: accountID, RowKey: refRowKey(reference)})
	if err != nil {
		return ledger.BalanceRecord{}, false, err
	}
	actions := []aztables.TransactionAction{
		{ActionType: aztables.TransactionTypeUpdateReplace, Entity: balData, IfMatch: etagPtr(curETag)},
		{ActionType: aztables.TransactionTypeAdd, Entity: refData},
	}
	if _, err := s.client.SubmitTransaction(ctx, actions, nil); err != nil {
		// The batch failed atomically. Distinguish a concurrent same-reference winner
		// (reference now present → the balance already moved exactly once → no-op) from
		// a stale balance ETag (reference still absent → retry).
		if applied, rerr := s.refApplied(ctx, accountID, reference); rerr == nil && applied {
			nb, ne, rerr := s.read(ctx, accountID)
			if rerr != nil {
				return ledger.BalanceRecord{}, false, rerr
			}
			return ledger.BalanceRecord{AccountID: accountID, BalanceMicro: nb, ETag: ne}, false, nil
		}
		return ledger.BalanceRecord{}, false, ledger.ErrETagMismatch
	}
	// Committed. Re-read for the fresh server ETag (the batch response does not carry it).
	nb, ne, err := s.read(ctx, accountID)
	if err != nil {
		return ledger.BalanceRecord{}, false, err
	}
	return ledger.BalanceRecord{AccountID: accountID, BalanceMicro: nb, ETag: ne}, true, nil
}
