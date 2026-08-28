package sql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/3dl-dev/freerouter/metering/internal/tenant"
)

// AccountStore is the durable tenant.AccountStore: the infinitely-nested tenant tree
// in a SQL table. The billing-terminus resolution and cycle/orphan validation are
// ported verbatim from MemoryAccountStore — only the backing read/write is SQL — so a
// leaf still resolves up to its billing terminus after a cold start.
type AccountStore struct {
	db *sql.DB
	d  Dialect
}

var _ tenant.AccountStore = (*AccountStore)(nil)

const accountCols = `account_id, parent_account_id, billing_provider, spending_floor, credit_limit_micro, disabled, created_at, updated_at`

func scanAccount(sc scanner) (tenant.AccountRecord, error) {
	var (
		r               tenant.AccountRecord
		billingProvider sql.NullString
		spendingFloor   sql.NullInt64
		disabled        int64
		createdAt       string
		updatedAt       string
	)
	if err := sc.Scan(&r.AccountID, &r.ParentAccountID, &billingProvider, &spendingFloor,
		&r.CreditLimitMicro, &disabled, &createdAt, &updatedAt); err != nil {
		return tenant.AccountRecord{}, err
	}
	if billingProvider.Valid {
		v := billingProvider.String
		r.BillingProvider = &v
	}
	if spendingFloor.Valid {
		v := spendingFloor.Int64
		r.SpendingFloor = &v
	}
	r.Disabled = disabled != 0
	if t, err := time.Parse(rfc3339Nano, createdAt); err == nil {
		r.CreatedAt = t
	}
	if t, err := time.Parse(rfc3339Nano, updatedAt); err == nil {
		r.UpdatedAt = t
	}
	return r, nil
}

func (s *AccountStore) get(ctx context.Context, id string) (tenant.AccountRecord, error) {
	row := s.db.QueryRowContext(ctx, s.rebind(`SELECT `+accountCols+` FROM accounts WHERE account_id = ?`), id)
	r, err := scanAccount(row)
	if errors.Is(err, sql.ErrNoRows) {
		return tenant.AccountRecord{}, tenant.ErrAccountNotFound
	}
	return r, err
}

func (s *AccountStore) rebind(q string) string { return rebind(s.d, q) }

// Get implements tenant.AccountStore.
func (s *AccountStore) Get(ctx context.Context, accountID string) (tenant.AccountRecord, error) {
	return s.get(ctx, accountID)
}

// Create implements tenant.AccountStore. Ports MemoryAccountStore.Create validation:
// a terminus needs a floor; a non-terminus account needs a terminus ancestor; cycle
// safety on the depth walk.
func (s *AccountStore) Create(ctx context.Context, record tenant.AccountRecord) error {
	if record.IsBillingTerminus() && record.SpendingFloor == nil {
		return tenant.ErrMissingFloor
	}
	if _, err := s.get(ctx, record.AccountID); err == nil {
		return tenant.ErrAccountExists
	} else if !errors.Is(err, tenant.ErrAccountNotFound) {
		return err
	}

	if record.ParentAccountID != "" {
		if _, err := s.countDepth(ctx, record.ParentAccountID); err != nil {
			return fmt.Errorf("tenant: depth validation: %w", err)
		}
		if !record.IsBillingTerminus() {
			has, err := s.hasTerminusAncestor(ctx, record.ParentAccountID)
			if err != nil {
				return err
			}
			if !has {
				return tenant.ErrNoBillingTerminus
			}
		}
	} else if !record.IsBillingTerminus() {
		return tenant.ErrNoBillingTerminus
	}

	now := time.Now().UTC()
	record.CreatedAt = now
	record.UpdatedAt = now
	_, err := s.db.ExecContext(ctx, s.rebind(`INSERT INTO accounts (`+accountCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`),
		record.AccountID, record.ParentAccountID, nullStringPtr(record.BillingProvider), nullInt64Ptr(record.SpendingFloor),
		record.CreditLimitMicro, boolToInt(record.Disabled),
		record.CreatedAt.Format(rfc3339Nano), record.UpdatedAt.Format(rfc3339Nano))
	if err != nil {
		if s.d.IsUniqueViolation(err) {
			return tenant.ErrAccountExists
		}
		return fmt.Errorf("sqlstore: create account: %w", err)
	}
	return nil
}

// IsDisabled implements tenant.AccountStore (and satisfies identity.AccountChecker).
func (s *AccountStore) IsDisabled(ctx context.Context, accountID string) (bool, error) {
	r, err := s.get(ctx, accountID)
	if err != nil {
		return false, err
	}
	return r.Disabled, nil
}

// ResolveBillingAccount implements tenant.AccountStore (walk up to the terminus).
func (s *AccountStore) ResolveBillingAccount(ctx context.Context, accountID string) (tenant.AccountRecord, error) {
	visited := map[string]struct{}{}
	current := accountID
	for {
		if _, seen := visited[current]; seen {
			return tenant.AccountRecord{}, tenant.ErrCyclicAccountTree
		}
		visited[current] = struct{}{}
		r, err := s.get(ctx, current)
		if err != nil {
			return tenant.AccountRecord{}, err
		}
		if r.IsBillingTerminus() {
			return r, nil
		}
		if r.ParentAccountID == "" {
			return tenant.AccountRecord{}, tenant.ErrNoBillingTerminus
		}
		current = r.ParentAccountID
	}
}

// --- ported walk helpers (read via get) ---

func (s *AccountStore) countDepth(ctx context.Context, accountID string) (int, error) {
	visited := map[string]struct{}{}
	current := accountID
	depth := 0
	for {
		if _, seen := visited[current]; seen {
			return 0, tenant.ErrCyclicAccountTree
		}
		visited[current] = struct{}{}
		r, err := s.get(ctx, current)
		if err != nil {
			return 0, err
		}
		if r.ParentAccountID == "" {
			return depth, nil
		}
		current = r.ParentAccountID
		depth++
	}
}

func (s *AccountStore) hasTerminusAncestor(ctx context.Context, startID string) (bool, error) {
	visited := map[string]struct{}{}
	current := startID
	for {
		if _, seen := visited[current]; seen {
			return false, nil
		}
		visited[current] = struct{}{}
		r, err := s.get(ctx, current)
		if err != nil {
			if errors.Is(err, tenant.ErrAccountNotFound) {
				return false, nil
			}
			return false, err
		}
		if r.IsBillingTerminus() {
			return true, nil
		}
		if r.ParentAccountID == "" {
			return false, nil
		}
		current = r.ParentAccountID
	}
}
