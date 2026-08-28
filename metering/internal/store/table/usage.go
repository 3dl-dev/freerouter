package table

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/data/aztables"

	"github.com/3dl-dev/freerouter/metering/internal/usage"
)

// UsageMeter is the durable usage recorder over Table Storage: every settled
// completion's UsageEvent is written as one entity (the full event as a JSON property),
// so the seam's Generation/Usage read-back returns events recorded by a previous
// process. It satisfies both usage.Meter (RecordUsage) and the RecordingMeter's Events().
//
// Table Storage has no auto-increment, and the sql backend's Events() returns rows in
// insertion order (ORDER BY seq). We reproduce oldest-first ordering by making the
// RowKey a zero-padded event timestamp in nanoseconds plus a random suffix: Table
// Storage returns entities in ascending (PartitionKey, RowKey) order, so a scan of the
// single usage partition yields events oldest-first, and the random suffix keeps
// same-nanosecond events distinct. The ledger.UsageQuery filters this snapshot by
// account / generation id in Go, exactly as it does over the Memory/SQL Events().
type UsageMeter struct {
	client *aztables.Client
}

var _ usage.Meter = (*UsageMeter)(nil)

type usageEntity struct {
	PartitionKey string `json:"PartitionKey"` // partUsage
	RowKey       string `json:"RowKey"`       // %019d-<rand> ordering key
	GenerationID string `json:"GenerationID"`
	AccountID    string `json:"AccountID"`
	EventJSON    string `json:"EventJSON"`
}

// RecordUsage implements usage.Meter. Rejects negative token counts; stamps Timestamp
// when zero (matching MemoryMeter) so recorded events always carry a time, and that
// timestamp drives the ordering RowKey.
func (m *UsageMeter) RecordUsage(ctx context.Context, event usage.UsageEvent) error {
	if event.InputTokens < 0 || event.OutputTokens < 0 || event.CacheReadTokens < 0 || event.CacheWriteTokens < 0 {
		return fmt.Errorf("usage: negative token count in event")
	}
	if event.Timestamp.IsZero() {
		event.Timestamp = time.Now()
	}
	blob, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("tablestore: encode usage event: %w", err)
	}
	e := usageEntity{
		PartitionKey: partUsage,
		RowKey:       usageRowKey(event.Timestamp),
		GenerationID: event.GenerationID,
		AccountID:    event.AccountID,
		EventJSON:    string(blob),
	}
	data, err := marshalEntity(e)
	if err != nil {
		return err
	}
	if _, err := m.client.AddEntity(ctx, data, nil); err != nil {
		return fmt.Errorf("tablestore: record usage: %w", err)
	}
	return nil
}

// Events returns a snapshot of all recorded events in insertion (timestamp) order — the
// seam's Generation/Usage reads filter it — matching MemoryMeter/UsageMeter.
func (m *UsageMeter) Events() []usage.UsageEvent {
	pager := m.client.NewListEntitiesPager(nil)
	var out []usage.UsageEvent
	for pager.More() {
		page, err := pager.NextPage(context.Background())
		if err != nil {
			return out
		}
		for _, raw := range page.Entities {
			var e usageEntity
			if err := json.Unmarshal(raw, &e); err != nil {
				continue
			}
			var ev usage.UsageEvent
			if err := json.Unmarshal([]byte(e.EventJSON), &ev); err != nil {
				continue
			}
			out = append(out, ev)
		}
	}
	return out
}

// usageRowKey builds an ascending-sortable RowKey from an event timestamp: 19 digits of
// UnixNano (fits int64's positive range) so lexical order == chronological order, plus a
// short random suffix to break same-nanosecond ties. Table names/keys reject a handful
// of characters; digits and hex are always safe.
func usageRowKey(ts time.Time) string {
	nanos := ts.UTC().UnixNano()
	if nanos < 0 {
		nanos = 0
	}
	b := make([]byte, 6)
	_, _ = cryptorand.Read(b)
	return fmt.Sprintf("%019d-%s", nanos, hex.EncodeToString(b))
}
