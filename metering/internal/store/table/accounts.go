package table

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/data/aztables"

	"github.com/3dl-dev/freerouter/metering/internal/tenant"
)

// AccountStore is the durable tenant.AccountStore over Table Storage: the
// infinitely-nested tenant tree, one entity per account under a single partition so a
// point lookup by account id is a direct GetEntity and the tree walks are cheap reads.
// The billing-terminus resolution and cycle/orphan validation are ported verbatim from
// MemoryAccountStore (and match the sql backend) — only the backing read/write is Table
// Storage — so a leaf still resolves up to its billing terminus after a cold start.
type AccountStore struct {
	client *aztables.Client
}

var _ tenant.AccountStore = (*AccountStore)(nil)

// accountEntity is the wire shape of one account. BillingProvider (*string, nil =
// inherit up) and SpendingFloor (*int64, nil = inherit) are each carried as a value
// property plus a Has* presence flag, so the nil-vs-set distinction the terminus logic
// depends on survives the round-trip exactly as SQL NULL does.
type accountEntity struct {
	PartitionKey string `json:"PartitionKey"`
	RowKey       string `json:"RowKey"` // account id

	ParentAccountID    string `json:"ParentAccountID"`
	BillingProvider    string `json:"BillingProvider"`
	HasBillingProvider bool   `json:"HasBillingProvider"`
	SpendingFloor      string `json:"SpendingFloor"` // decimal int64 µUSD
	HasSpendingFloor   bool   `json:"HasSpendingFloor"`
	CreditLimitMicro   string `json:"CreditLimitMicro"` // decimal int64
	Disabled           bool   `json:"Disabled"`
	CreatedAt          string `json:"CreatedAt"`
	UpdatedAt          string `json:"UpdatedAt"`
}

func accountToRecord(e accountEntity) (tenant.AccountRecord, error) {
	r := tenant.AccountRecord{
		AccountID:       e.RowKey,
		ParentAccountID: e.ParentAccountID,
		Disabled:        e.Disabled,
	}
	if e.HasBillingProvider {
		v := e.BillingProvider
		r.BillingProvider = &v
	}
	if e.HasSpendingFloor {
		v, err := atoi(e.SpendingFloor)
		if err != nil {
			return tenant.AccountRecord{}, fmt.Errorf("tablestore: parse spending_floor: %w", err)
		}
		r.SpendingFloor = &v
	}
	cl, err := atoi(e.CreditLimitMicro)
	if err != nil {
		return tenant.AccountRecord{}, fmt.Errorf("tablestore: parse credit_limit_micro: %w", err)
	}
	r.CreditLimitMicro = cl
	if t, err := time.Parse(time.RFC3339Nano, e.CreatedAt); err == nil {
		r.CreatedAt = t
	}
	if t, err := time.Parse(time.RFC3339Nano, e.UpdatedAt); err == nil {
		r.UpdatedAt = t
	}
	return r, nil
}

func (s *AccountStore) get(ctx context.Context, id string) (tenant.AccountRecord, error) {
	resp, err := s.client.GetEntity(ctx, partAccount, id, nil)
	if err != nil {
		if isNotFound(err) {
			return tenant.AccountRecord{}, tenant.ErrAccountNotFound
		}
		return tenant.AccountRecord{}, fmt.Errorf("tablestore: get account %q: %w", id, err)
	}
	var e accountEntity
	if err := unmarshalEntity(resp.Value, &e); err != nil {
		return tenant.AccountRecord{}, err
	}
	return accountToRecord(e)
}

// Get implements tenant.AccountStore.
func (s *AccountStore) Get(ctx context.Context, accountID string) (tenant.AccountRecord, error) {
	return s.get(ctx, accountID)
}

// Create implements tenant.AccountStore. Ports MemoryAccountStore.Create validation: a
// terminus needs a floor; a non-terminus account needs a terminus ancestor; cycle
// safety on the depth walk. The insert is an AddEntity, whose 409 maps to
// ErrAccountExists (the race-safe analogue of the SQL unique-violation).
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
	e := accountEntity{
		PartitionKey:     partAccount,
		RowKey:           record.AccountID,
		ParentAccountID:  record.ParentAccountID,
		CreditLimitMicro: itoa(record.CreditLimitMicro),
		Disabled:         record.Disabled,
		CreatedAt:        record.CreatedAt.Format(time.RFC3339Nano),
		UpdatedAt:        record.UpdatedAt.Format(time.RFC3339Nano),
	}
	if record.BillingProvider != nil {
		e.HasBillingProvider = true
		e.BillingProvider = *record.BillingProvider
	}
	if record.SpendingFloor != nil {
		e.HasSpendingFloor = true
		e.SpendingFloor = itoa(*record.SpendingFloor)
	}
	data, err := marshalEntity(e)
	if err != nil {
		return err
	}
	if _, err := s.client.AddEntity(ctx, data, nil); err != nil {
		if isConflict(err) {
			return tenant.ErrAccountExists
		}
		return fmt.Errorf("tablestore: create account: %w", err)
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
