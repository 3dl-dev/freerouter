package prefstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/data/aztables"

	"github.com/3dl-dev/freerouter/internal/core"
)

// tableStore is the durable product-preference store over Azure Table Storage — the
// SCALE-TO-ZERO sibling of the SQLite/Postgres backends. It opens its own aztables.Clients
// against the SAME Table Storage service the meter's Table Storage backend uses (one physical
// store per deployment: the metering library's tables, descstore's ProviderDescriptors, and
// freerouter's product-preference tables all sit in the one storage account) and owns exactly TWO
// tables — AccountSettings and KeyMeta.
//
// Nothing here holds a connection: Table Storage is a stateless HTTP service, so a serverless
// host keeps NO always-on socket — each call is an independent HTTPS request, and state survives a
// process restart because it lives in Table Storage, not a memory map (mirrors descstore's
// scale-to-zero posture). Records carry no metering field — freerouter PRODUCT data, never
// metering-library state.
type tableStore struct {
	settings *aztables.Client
	keyMeta  *aztables.Client
	presets  *aztables.Client
}

// Azure table names are alphanumeric and must start with a letter (no underscores), so they
// cannot literally be "account_settings"/"key_meta" like the SQL tables — same tables, names
// spelled for Table Storage.
const (
	tableAccountSettings = "AccountSettings"
	tableKeyMeta         = "KeyMeta"
	tablePresets         = "Presets"
)

// A single fixed partition keeps each table a one-partition scan and lets a record be addressed
// by (partition, id) — the account id / token hash is the RowKey.
const (
	settingsPartition = "settings"
	keyMetaPartition  = "keymeta"
)

// settingsEntity / keyMetaEntity are the Table Storage wire shapes. The product record is stored
// as a JSON string property (SettingsJSON / MetaJSON), mirroring the SQL backends' JSON blob.
type settingsEntity struct {
	PartitionKey string `json:"PartitionKey"`
	RowKey       string `json:"RowKey"` // account id
	SettingsJSON string `json:"SettingsJSON"`
}

type keyMetaEntity struct {
	PartitionKey string `json:"PartitionKey"`
	RowKey       string `json:"RowKey"` // token hash
	MetaJSON     string `json:"MetaJSON"`
}

// presetEntity partitions by the ACCOUNT id (RowKey = slug), so listing an account's presets is
// a single-partition query and a preset is addressed by (accountID, slug).
type presetEntity struct {
	PartitionKey string `json:"PartitionKey"` // account id
	RowKey       string `json:"RowKey"`       // preset slug
	PresetJSON   string `json:"PresetJSON"`
}

// openTableStorage provisions both tables (idempotently, ignoring TableAlreadyExists) from an
// Azure Storage connection string — the standard format covering BOTH real Azure and the Azurite
// emulator (same string the meter's Table Storage backend takes). No connection is held
// afterward; the returned store issues stateless HTTPS requests.
func openTableStorage(dsn string) (*tableStore, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, fmt.Errorf("prefstore: table storage backend requires a DSN (Azure Storage connection string)")
	}
	svc, err := aztables.NewServiceClientFromConnectionString(dsn, nil)
	if err != nil {
		return nil, fmt.Errorf("prefstore: table storage parse connection string: %w", err)
	}
	for _, name := range []string{tableAccountSettings, tableKeyMeta, tablePresets} {
		if _, err := svc.CreateTable(context.Background(), name, nil); err != nil {
			if !isTableAlreadyExists(err) {
				return nil, fmt.Errorf("prefstore: table storage create table %q: %w", name, err)
			}
		}
	}
	return &tableStore{
		settings: svc.NewClient(tableAccountSettings),
		keyMeta:  svc.NewClient(tableKeyMeta),
		presets:  svc.NewClient(tablePresets),
	}, nil
}

func (s *tableStore) GetSettings(ctx context.Context, accountID string) (core.AccountSettings, error) {
	resp, err := s.settings.GetEntity(ctx, settingsPartition, accountID, nil)
	if err != nil {
		if isNotFound(err) {
			return core.AccountSettings{}, nil // a missing record is the zero value, not an error
		}
		return core.AccountSettings{}, fmt.Errorf("prefstore: table storage get settings %q: %w", accountID, err)
	}
	var ent settingsEntity
	if err := json.Unmarshal(resp.Value, &ent); err != nil {
		return core.AccountSettings{}, fmt.Errorf("prefstore: table storage unmarshal settings entity %q: %w", accountID, err)
	}
	return unmarshalSettings(ent.SettingsJSON)
}

func (s *tableStore) PutSettings(ctx context.Context, accountID string, st core.AccountSettings) error {
	blob, err := json.Marshal(st)
	if err != nil {
		return fmt.Errorf("prefstore: marshal settings %q: %w", accountID, err)
	}
	ent := settingsEntity{PartitionKey: settingsPartition, RowKey: accountID, SettingsJSON: string(blob)}
	data, err := json.Marshal(ent)
	if err != nil {
		return fmt.Errorf("prefstore: table storage marshal settings entity %q: %w", accountID, err)
	}
	if _, err := s.settings.UpsertEntity(ctx, data, &aztables.UpsertEntityOptions{
		UpdateMode: aztables.UpdateModeReplace,
	}); err != nil {
		return fmt.Errorf("prefstore: table storage put settings %q: %w", accountID, err)
	}
	return nil
}

func (s *tableStore) SetKeyMeta(ctx context.Context, tokenHash string, m core.KeyMeta) error {
	blob, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("prefstore: marshal key meta: %w", err)
	}
	ent := keyMetaEntity{PartitionKey: keyMetaPartition, RowKey: tokenHash, MetaJSON: string(blob)}
	data, err := json.Marshal(ent)
	if err != nil {
		return fmt.Errorf("prefstore: table storage marshal key-meta entity: %w", err)
	}
	if _, err := s.keyMeta.UpsertEntity(ctx, data, &aztables.UpsertEntityOptions{
		UpdateMode: aztables.UpdateModeReplace,
	}); err != nil {
		return fmt.Errorf("prefstore: table storage set key meta: %w", err)
	}
	return nil
}

func (s *tableStore) KeyMeta(ctx context.Context, tokenHash string) (core.KeyMeta, bool, error) {
	resp, err := s.keyMeta.GetEntity(ctx, keyMetaPartition, tokenHash, nil)
	if err != nil {
		if isNotFound(err) {
			return core.KeyMeta{}, false, nil
		}
		return core.KeyMeta{}, false, fmt.Errorf("prefstore: table storage get key meta: %w", err)
	}
	var ent keyMetaEntity
	if err := json.Unmarshal(resp.Value, &ent); err != nil {
		return core.KeyMeta{}, false, fmt.Errorf("prefstore: table storage unmarshal key-meta entity: %w", err)
	}
	m, err := unmarshalKeyMeta(ent.MetaJSON)
	if err != nil {
		return core.KeyMeta{}, false, err
	}
	return m, true, nil
}

func (s *tableStore) DeleteKeyMeta(ctx context.Context, tokenHash string) error {
	if _, err := s.keyMeta.DeleteEntity(ctx, keyMetaPartition, tokenHash, nil); err != nil {
		if isNotFound(err) {
			return nil // absent is not an error
		}
		return fmt.Errorf("prefstore: table storage delete key meta: %w", err)
	}
	return nil
}

func (s *tableStore) ListPresets(ctx context.Context, accountID string) ([]core.Preset, error) {
	filter := fmt.Sprintf("PartitionKey eq '%s'", strings.ReplaceAll(accountID, "'", "''"))
	pager := s.presets.NewListEntitiesPager(&aztables.ListEntitiesOptions{Filter: &filter})
	var out []core.Preset
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("prefstore: table storage list presets %q: %w", accountID, err)
		}
		for _, raw := range page.Entities {
			var ent presetEntity
			if err := json.Unmarshal(raw, &ent); err != nil {
				return nil, fmt.Errorf("prefstore: table storage unmarshal preset entity %q: %w", accountID, err)
			}
			p, err := unmarshalPreset(ent.PresetJSON)
			if err != nil {
				return nil, err
			}
			out = append(out, p)
		}
	}
	return out, nil
}

func (s *tableStore) GetPreset(ctx context.Context, accountID, slug string) (core.Preset, bool, error) {
	resp, err := s.presets.GetEntity(ctx, accountID, slug, nil)
	if err != nil {
		if isNotFound(err) {
			return core.Preset{}, false, nil
		}
		return core.Preset{}, false, fmt.Errorf("prefstore: table storage get preset %q/%q: %w", accountID, slug, err)
	}
	var ent presetEntity
	if err := json.Unmarshal(resp.Value, &ent); err != nil {
		return core.Preset{}, false, fmt.Errorf("prefstore: table storage unmarshal preset entity %q/%q: %w", accountID, slug, err)
	}
	p, err := unmarshalPreset(ent.PresetJSON)
	if err != nil {
		return core.Preset{}, false, err
	}
	return p, true, nil
}

func (s *tableStore) PutPreset(ctx context.Context, accountID string, p core.Preset) error {
	blob, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("prefstore: marshal preset %q/%q: %w", accountID, p.Slug, err)
	}
	ent := presetEntity{PartitionKey: accountID, RowKey: p.Slug, PresetJSON: string(blob)}
	data, err := json.Marshal(ent)
	if err != nil {
		return fmt.Errorf("prefstore: table storage marshal preset entity %q/%q: %w", accountID, p.Slug, err)
	}
	if _, err := s.presets.UpsertEntity(ctx, data, &aztables.UpsertEntityOptions{
		UpdateMode: aztables.UpdateModeReplace,
	}); err != nil {
		return fmt.Errorf("prefstore: table storage put preset %q/%q: %w", accountID, p.Slug, err)
	}
	return nil
}

func (s *tableStore) DeletePreset(ctx context.Context, accountID, slug string) error {
	if _, err := s.presets.DeleteEntity(ctx, accountID, slug, nil); err != nil {
		if isNotFound(err) {
			return nil // absent is not an error
		}
		return fmt.Errorf("prefstore: table storage delete preset %q/%q: %w", accountID, slug, err)
	}
	return nil
}

func (s *tableStore) Close() error { return nil } // Table Storage holds no connection (scale-to-zero).

func isNotFound(err error) bool {
	var re *azcore.ResponseError
	return errors.As(err, &re) && re.StatusCode == 404
}

func isTableAlreadyExists(err error) bool {
	return err != nil && strings.Contains(err.Error(), "TableAlreadyExists")
}
