package usage

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// MemoryMeter is an in-memory Meter that stores all recorded events in a slice.
// Safe for concurrent use.
type MemoryMeter struct {
	mu     sync.Mutex
	events []UsageEvent
}

// NewMemoryMeter creates an empty MemoryMeter.
func NewMemoryMeter() *MemoryMeter { return &MemoryMeter{} }

// RecordUsage appends the event, stamping Timestamp if unset. Rejects negative counts.
func (m *MemoryMeter) RecordUsage(_ context.Context, event UsageEvent) error {
	if err := validateTokenCounts(event); err != nil {
		return err
	}
	if event.Timestamp.IsZero() {
		event.Timestamp = time.Now()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, event)
	return nil
}

// Events returns a snapshot of all recorded events.
func (m *MemoryMeter) Events() []UsageEvent {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]UsageEvent, len(m.events))
	copy(out, m.events)
	return out
}

// Reset clears all recorded events.
func (m *MemoryMeter) Reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = nil
}

func validateTokenCounts(e UsageEvent) error {
	switch {
	case e.InputTokens < 0:
		return fmt.Errorf("usage: negative InputTokens: %d", e.InputTokens)
	case e.OutputTokens < 0:
		return fmt.Errorf("usage: negative OutputTokens: %d", e.OutputTokens)
	case e.CacheReadTokens < 0:
		return fmt.Errorf("usage: negative CacheReadTokens: %d", e.CacheReadTokens)
	case e.CacheWriteTokens < 0:
		return fmt.Errorf("usage: negative CacheWriteTokens: %d", e.CacheWriteTokens)
	}
	return nil
}
