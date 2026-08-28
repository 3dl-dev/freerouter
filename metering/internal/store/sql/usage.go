package sql

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/3dl-dev/freerouter/metering/internal/usage"
)

// UsageMeter is the durable usage recorder: every settled completion's UsageEvent is
// written as a row (full event as JSON, plus indexed generation_id/account_id). It
// satisfies both usage.Meter (RecordUsage) and the RecordingMeter's Events(), so the
// seam's Generation read-back returns events recorded by a previous process.
type UsageMeter struct {
	db *sql.DB
	d  Dialect
}

var (
	_ usage.Meter = (*UsageMeter)(nil)
)

func (m *UsageMeter) rebind(q string) string { return rebind(m.d, q) }

// RecordUsage implements usage.Meter. Rejects negative token counts; stamps Timestamp
// when zero (matching MemoryMeter) so recorded events always carry a time.
func (m *UsageMeter) RecordUsage(ctx context.Context, event usage.UsageEvent) error {
	if event.InputTokens < 0 || event.OutputTokens < 0 || event.CacheReadTokens < 0 || event.CacheWriteTokens < 0 {
		return fmt.Errorf("usage: negative token count in event")
	}
	if event.Timestamp.IsZero() {
		event.Timestamp = time.Now()
	}
	blob, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("sqlstore: encode usage event: %w", err)
	}
	_, err = m.db.ExecContext(ctx,
		m.rebind(`INSERT INTO usage_events (generation_id, account_id, timestamp, event_json) VALUES (?, ?, ?, ?)`),
		event.GenerationID, event.AccountID, event.Timestamp.UTC().Format(rfc3339Nano), string(blob))
	if err != nil {
		return fmt.Errorf("sqlstore: record usage: %w", err)
	}
	return nil
}

// Events returns a snapshot of all recorded events in insertion order (the seam's
// Generation/Usage reads filter it), matching MemoryMeter.
func (m *UsageMeter) Events() []usage.UsageEvent {
	rows, err := m.db.QueryContext(context.Background(), `SELECT event_json FROM usage_events ORDER BY seq`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []usage.UsageEvent
	for rows.Next() {
		var blob string
		if err := rows.Scan(&blob); err != nil {
			return out
		}
		var e usage.UsageEvent
		if err := json.Unmarshal([]byte(blob), &e); err != nil {
			continue
		}
		out = append(out, e)
	}
	return out
}
