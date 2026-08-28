package descstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/data/aztables"

	"github.com/3dl-dev/freerouter/internal/adapter"
)

// tableStore is the durable descriptor catalog over Azure Table Storage — the SCALE-TO-ZERO
// sibling of the SQLite/Postgres backends. It opens its own aztables.Client against the SAME
// Table Storage service the meter's Table Storage backend uses (one physical store per
// deployment: the metering library's tables and freerouter's own ProviderDescriptors table sit in the
// one storage account) and owns exactly ONE table — ProviderDescriptors.
//
// Nothing here holds a connection: Table Storage is a stateless HTTP service, so a serverless
// host (Azure Functions, a container that idles to zero replicas) keeps NO always-on socket —
// each call is an independent HTTPS request. State survives a process restart because it lives
// in Table Storage, not a memory map. This is the whole point of the scale-to-zero posture
// (mirrors forge's internal/tablestore). Onboarding bundles are stored as a JSON string
// property; the descriptor schema (schema.go) carries no metering field, so a stored entity is
// a pure translator by construction — freerouter's PRODUCT CATALOG, never metering-library state.
type tableStore struct {
	client *aztables.Client
}

// tableDescriptors is the single Table Storage table this backend owns. Azure table names are
// alphanumeric and must start with a letter (no underscores), so it cannot literally be
// "provider_descriptors" like the SQL tables — same table, name spelled for Table Storage.
const tableDescriptors = "ProviderDescriptors"

// descriptorPartition is the fixed partition every descriptor entity lives under. A single
// partition keeps List a one-partition scan and lets the whole catalog be enumerated cheaply;
// the vendor slug is the RowKey, so a descriptor is addressed by (descriptorPartition, slug).
const descriptorPartition = "descriptor"

// descriptorEntity is the Table Storage wire shape of one stored descriptor. OwnerTenant is the
// additive owner column (item 231) as an entity property; an entity written before ownership
// existed simply has no OwnerTenant property, which reads back as unowned — the same
// backward-compatible NULL semantics the SQL backends give.
type descriptorEntity struct {
	PartitionKey   string `json:"PartitionKey"`
	RowKey         string `json:"RowKey"` // vendor slug (ProviderDescriptor.Slug)
	OnboardingJSON string `json:"OnboardingJSON"`
	OwnerTenant    string `json:"OwnerTenant,omitempty"` // "" / absent = unowned
}

// openTableStorage provisions the ProviderDescriptors table (idempotently, ignoring
// TableAlreadyExists) from an Azure Storage connection string — the standard format that covers
// BOTH real Azure and the Azurite emulator (same string the meter's Table Storage backend
// takes). No connection is held afterward; the returned store issues stateless HTTPS requests.
func openTableStorage(dsn string) (*tableStore, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, fmt.Errorf("descstore: table storage backend requires a DSN (Azure Storage connection string)")
	}
	svc, err := aztables.NewServiceClientFromConnectionString(dsn, nil)
	if err != nil {
		return nil, fmt.Errorf("descstore: table storage parse connection string: %w", err)
	}
	if _, err := svc.CreateTable(context.Background(), tableDescriptors, nil); err != nil {
		if !isTableAlreadyExists(err) {
			return nil, fmt.Errorf("descstore: table storage create table %q: %w", tableDescriptors, err)
		}
	}
	return &tableStore{client: svc.NewClient(tableDescriptors)}, nil
}

func (s *tableStore) Put(ctx context.Context, onb adapter.Onboarding) error {
	vendor, blob, err := marshalOnboarding(onb)
	if err != nil {
		return err
	}
	// MERGE upsert, NOT replace: the entity written here carries only the bundle blob, so an
	// existing OwnerTenant property is preserved across a re-onboard — exactly the SQL backends'
	// ON CONFLICT DO UPDATE onboarding_json (owner_tenant untouched). A brand-new descriptor is
	// created with no OwnerTenant property (unowned), because omitempty drops the empty string.
	entity := descriptorEntity{PartitionKey: descriptorPartition, RowKey: vendor, OnboardingJSON: string(blob)}
	data, err := json.Marshal(entity)
	if err != nil {
		return fmt.Errorf("descstore: table storage marshal entity %q: %w", vendor, err)
	}
	if _, err := s.client.UpsertEntity(ctx, data, &aztables.UpsertEntityOptions{
		UpdateMode: aztables.UpdateModeMerge,
	}); err != nil {
		return fmt.Errorf("descstore: table storage put %q: %w", vendor, err)
	}
	return nil
}

func (s *tableStore) List(ctx context.Context) ([]adapter.Onboarding, error) {
	return s.listWhere(ctx, nil)
}

func (s *tableStore) SetOwner(ctx context.Context, vendor, ownerTenant string) error {
	// SetOwner must fail loudly when no descriptor is stored under vendor (never a silent no-op),
	// mirroring the SQL "rows affected == 0 → error". Fetch first to detect absence.
	if _, err := s.getEntity(ctx, vendor); err != nil {
		if errors.Is(err, errDescriptorNotFound) {
			return fmt.Errorf("descstore: set owner: no descriptor stored under vendor %q", vendor)
		}
		return fmt.Errorf("descstore: table storage set owner %q: %w", vendor, err)
	}
	// MERGE upsert of just the OwnerTenant property, leaving OnboardingJSON intact. ownerTenant
	// "" clears ownership: an explicit empty string overwrites the merged property, and OwnerOf
	// reads "" back as unowned — the same NULL-clear the SQL backends give.
	entity := map[string]any{
		"PartitionKey": descriptorPartition,
		"RowKey":       vendor,
		"OwnerTenant":  ownerTenant,
	}
	data, err := json.Marshal(entity)
	if err != nil {
		return fmt.Errorf("descstore: table storage marshal owner %q: %w", vendor, err)
	}
	if _, err := s.client.UpsertEntity(ctx, data, &aztables.UpsertEntityOptions{
		UpdateMode: aztables.UpdateModeMerge,
	}); err != nil {
		return fmt.Errorf("descstore: table storage set owner %q: %w", vendor, err)
	}
	return nil
}

func (s *tableStore) OwnerOf(ctx context.Context, vendor string) (string, bool, error) {
	ent, err := s.getEntity(ctx, vendor)
	if err != nil {
		if errors.Is(err, errDescriptorNotFound) {
			return "", false, fmt.Errorf("descstore: owner-of: no descriptor stored under vendor %q", vendor)
		}
		return "", false, fmt.Errorf("descstore: table storage owner-of %q: %w", vendor, err)
	}
	if ent.OwnerTenant == "" {
		return "", false, nil
	}
	return ent.OwnerTenant, true, nil
}

func (s *tableStore) ListByOwner(ctx context.Context, ownerTenant string) ([]adapter.Onboarding, error) {
	// Filter server-side to the owner. An entity with no OwnerTenant property (unowned) never
	// matches `OwnerTenant eq '<id>'`, so a NULL-owner descriptor is never returned — the SQL
	// `WHERE owner_tenant = $1` semantics.
	filter := fmt.Sprintf("OwnerTenant eq '%s'", odataEscape(ownerTenant))
	return s.listWhere(ctx, &filter)
}

func (s *tableStore) Close() error { return nil } // Table Storage holds no connection (scale-to-zero).

// listWhere scans the ProviderDescriptors table (optionally filtered) and decodes each entity's
// OnboardingJSON, returning the bundles in stable slug order. Sorting is done in Go rather than
// relying on storage key order so the ordering contract matches the SQL backends' ORDER BY exactly.
func (s *tableStore) listWhere(ctx context.Context, filter *string) ([]adapter.Onboarding, error) {
	var opts *aztables.ListEntitiesOptions
	if filter != nil {
		opts = &aztables.ListEntitiesOptions{Filter: filter}
	}
	pager := s.client.NewListEntitiesPager(opts)
	var out []adapter.Onboarding
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("descstore: table storage list: %w", err)
		}
		for _, raw := range page.Entities {
			var ent descriptorEntity
			if err := json.Unmarshal(raw, &ent); err != nil {
				return nil, fmt.Errorf("descstore: table storage unmarshal entity: %w", err)
			}
			var onb adapter.Onboarding
			if err := json.Unmarshal([]byte(ent.OnboardingJSON), &onb); err != nil {
				return nil, fmt.Errorf("descstore: table storage unmarshal stored onboarding: %w", err)
			}
			out = append(out, onb)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Provider.Slug < out[j].Provider.Slug })
	return out, nil
}

// errDescriptorNotFound is the sentinel getEntity returns for a 404 (no descriptor under vendor),
// letting the callers phrase the store's "no descriptor stored under vendor" errors.
var errDescriptorNotFound = errors.New("descstore: descriptor not found")

// getEntity fetches one descriptor entity by vendor slug, mapping a 404 to errDescriptorNotFound.
func (s *tableStore) getEntity(ctx context.Context, vendor string) (descriptorEntity, error) {
	resp, err := s.client.GetEntity(ctx, descriptorPartition, vendor, nil)
	if err != nil {
		if isNotFound(err) {
			return descriptorEntity{}, errDescriptorNotFound
		}
		return descriptorEntity{}, err
	}
	var ent descriptorEntity
	if err := json.Unmarshal(resp.Value, &ent); err != nil {
		return descriptorEntity{}, fmt.Errorf("descstore: table storage unmarshal entity %q: %w", vendor, err)
	}
	return ent, nil
}

// odataEscape escapes a string value for safe interpolation into an OData filter expression:
// a single quote inside a string literal is doubled (OData §5.1.1.6.1), preventing filter
// injection through a crafted owner id.
func odataEscape(s string) string { return strings.ReplaceAll(s, "'", "''") }

func isNotFound(err error) bool {
	var re *azcore.ResponseError
	return errors.As(err, &re) && re.StatusCode == 404
}

func isTableAlreadyExists(err error) bool {
	return err != nil && strings.Contains(err.Error(), "TableAlreadyExists")
}
