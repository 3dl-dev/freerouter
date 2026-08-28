// Package prefstore supplies the process-local core.ProductStore: freerouter's per-account
// settings (default provider prefs + privacy) and per-key display metadata (key names). It is
// PRODUCT data — routing preferences and UX labels — NOT metering: it stands up no balance,
// usage, tenant, or credential state (that is the in-repo metering library's, behind the seam).
//
// This backing is in-memory (process-local): it satisfies the seam for the dev/e2e gateway and
// the ground-source tests, where a single process serves the whole flow. Durable persistence
// across a restart is a follow-up (a SQLite/Postgres impl of the SAME core.ProductStore seam),
// flagged in the epic-#8 report — not a change to product code, which only holds the seam.
package prefstore

import (
	"context"
	"sync"

	"github.com/3dl-dev/freerouter/internal/core"
)

// Memory is a thread-safe, process-local core.ProductStore. Safe for concurrent requests.
type Memory struct {
	mu       sync.RWMutex
	settings map[string]core.AccountSettings   // accountID -> settings
	keyMeta  map[string]core.KeyMeta           // token hash -> display metadata
	presets  map[string]map[string]core.Preset // accountID -> slug -> preset
}

// NewMemory returns an empty in-memory product store.
func NewMemory() *Memory {
	return &Memory{
		settings: map[string]core.AccountSettings{},
		keyMeta:  map[string]core.KeyMeta{},
		presets:  map[string]map[string]core.Preset{},
	}
}

var _ core.ProductStore = (*Memory)(nil)

// GetSettings returns the account's settings, or the zero value when none are saved.
func (m *Memory) GetSettings(_ context.Context, accountID string) (core.AccountSettings, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.settings[accountID], nil
}

// PutSettings replaces the account's saved settings.
func (m *Memory) PutSettings(_ context.Context, accountID string, s core.AccountSettings) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.settings[accountID] = s
	return nil
}

// SetKeyMeta stores (or replaces) a key's display metadata, keyed by its token hash.
func (m *Memory) SetKeyMeta(_ context.Context, tokenHash string, meta core.KeyMeta) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.keyMeta[tokenHash] = meta
	return nil
}

// KeyMeta returns a key's display metadata; ok=false when none is stored.
func (m *Memory) KeyMeta(_ context.Context, tokenHash string) (core.KeyMeta, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	meta, ok := m.keyMeta[tokenHash]
	return meta, ok, nil
}

// DeleteKeyMeta removes a key's display metadata. Absent is not an error.
func (m *Memory) DeleteKeyMeta(_ context.Context, tokenHash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.keyMeta, tokenHash)
	return nil
}

// ListPresets returns every saved preset for an account (empty slice when none).
func (m *Memory) ListPresets(_ context.Context, accountID string) ([]core.Preset, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	byslug := m.presets[accountID]
	out := make([]core.Preset, 0, len(byslug))
	for _, p := range byslug {
		out = append(out, p)
	}
	return out, nil
}

// GetPreset returns one account preset by slug; ok=false when none is stored.
func (m *Memory) GetPreset(_ context.Context, accountID, slug string) (core.Preset, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	p, ok := m.presets[accountID][slug]
	return p, ok, nil
}

// PutPreset stores (or replaces) a preset under (accountID, slug).
func (m *Memory) PutPreset(_ context.Context, accountID string, p core.Preset) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.presets[accountID] == nil {
		m.presets[accountID] = map[string]core.Preset{}
	}
	m.presets[accountID][p.Slug] = p
	return nil
}

// DeletePreset removes an account preset by slug. Absent is not an error.
func (m *Memory) DeletePreset(_ context.Context, accountID, slug string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.presets[accountID], slug)
	return nil
}

// Close satisfies the Store interface (a durable backend releases its handle here). The
// in-memory fixture holds no backend, so this is a no-op — it lets the gateway hold the
// selected product store uniformly and Close it, durable or fixture.
func (m *Memory) Close() error { return nil }
