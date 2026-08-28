package usage

import "context"

// Meter records usage events for completed requests. Implementations must be safe
// for concurrent use. RecordUsage must not fail the calling request — the SafeMeter
// wrapper swallows errors.
type Meter interface {
	RecordUsage(ctx context.Context, event UsageEvent) error
}

// SafeMeter wraps a Meter and swallows errors so a record failure never propagates
// to the caller — metering must never fail the request.
type SafeMeter struct {
	inner Meter
	logFn func(format string, args ...any)
}

// NewSafeMeter wraps inner. logFn is called on record errors; it may be nil.
func NewSafeMeter(inner Meter, logFn func(format string, args ...any)) *SafeMeter {
	return &SafeMeter{inner: inner, logFn: logFn}
}

// RecordUsage calls the inner meter and swallows any error.
func (s *SafeMeter) RecordUsage(ctx context.Context, event UsageEvent) error {
	if err := s.inner.RecordUsage(ctx, event); err != nil {
		if s.logFn != nil {
			s.logFn("usage: RecordUsage failed: %v", err)
		}
	}
	return nil
}
