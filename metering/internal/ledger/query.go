package ledger

import (
	"github.com/3dl-dev/freerouter/metering/internal/usage"
)

// UsageEventLister is satisfied by any store that can return a snapshot of recorded
// events (e.g. *usage.MemoryMeter).
type UsageEventLister interface {
	Events() []usage.UsageEvent
}

// UsageQuery wraps a UsageEventLister with chainable, non-mutating filters.
type UsageQuery struct {
	lister UsageEventLister
}

// NewUsageQuery creates a UsageQuery backed by the given lister.
func NewUsageQuery(lister UsageEventLister) *UsageQuery { return &UsageQuery{lister: lister} }

// All returns every recorded event.
func (q *UsageQuery) All() []usage.UsageEvent { return q.lister.Events() }

// ByAccount returns all events for the given account.
func (q *UsageQuery) ByAccount(accountID string) []usage.UsageEvent {
	return filterEvents(q.lister.Events(), func(e usage.UsageEvent) bool {
		return e.AccountID == accountID
	})
}

// ByGenerationID returns all events with the given non-empty GenerationID (normally
// zero or one — a metered completion stamps a unique id). Backs the seam's
// Generation read.
func (q *UsageQuery) ByGenerationID(id string) []usage.UsageEvent {
	return filterEvents(q.lister.Events(), func(e usage.UsageEvent) bool {
		return e.GenerationID != "" && e.GenerationID == id
	})
}

func filterEvents(events []usage.UsageEvent, fn func(usage.UsageEvent) bool) []usage.UsageEvent {
	out := make([]usage.UsageEvent, 0, len(events))
	for _, e := range events {
		if fn(e) {
			out = append(out, e)
		}
	}
	return out
}
