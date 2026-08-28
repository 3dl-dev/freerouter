package adapter

import (
	"fmt"
	"net/http"
)

// ProviderError is a provider egress failure that carries the upstream HTTP status, so the
// router's fallback classifier (internal/core.shouldFallback, routing-engine outcome D) can
// decide whether to try the next candidate endpoint (429 / 5xx / 401 / 403 → yes) or surface
// immediately (a client-class 400 → no). An adapter returns it from Chat/ChatStream on a
// non-2xx upstream response.
//
// A pure transport/connection error (dial failure, timeout, a decode failure after a 200)
// stays an ORDINARY error — those are fallbackable too, and the router treats any un-typed
// egress error as a connection-class failure. StatusCode == 0 means "no HTTP status" (e.g. a
// body-decode failure), which callers treat as a connection-class (fallbackable) failure.
//
// BOUNDARY: like every adapter type this carries no cost/metering — only the vendor identity
// and the upstream status needed to route fallback. It never crosses into the metering seam.
type ProviderError struct {
	StatusCode int    // upstream HTTP status (0 == none / transport-level)
	Vendor     string // descriptor slug of the vendor that failed (for logs)
	Err        error  // wrapped cause (may be nil)
}

// Error renders the vendor + status + cause for logs/relay.
func (e *ProviderError) Error() string {
	msg := fmt.Sprintf("provider %q egress failed", e.Vendor)
	if e.StatusCode != 0 {
		msg += fmt.Sprintf(" (HTTP %d)", e.StatusCode)
	}
	if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	return msg
}

// Unwrap exposes the wrapped cause to errors.Is / errors.As.
func (e *ProviderError) Unwrap() error { return e.Err }

// NewProviderError builds a ProviderError for a non-2xx upstream response. body is included
// (trimmed by the caller) as the wrapped cause so a diagnostic keeps the vendor's message.
func NewProviderError(vendor string, statusCode int, cause error) *ProviderError {
	return &ProviderError{StatusCode: statusCode, Vendor: vendor, Err: cause}
}

// IsFallbackableStatus reports whether an upstream HTTP status is one the router should fall
// back on per routing-engine design §3.2: 429 (rate limit), any 5xx (provider fault), 401/403
// (operator credential misconfig — try the next vendor), 408 (timeout), and 413 (context /
// payload too large, a proxy for context-length-exceeded). A 400 (and any other 4xx) is a
// client-class rejection retrying another provider will not fix → NOT fallbackable. A zero
// status (transport-level) is fallbackable (connection-class).
func IsFallbackableStatus(status int) bool {
	switch {
	case status == 0:
		return true
	case status == http.StatusTooManyRequests: // 429
		return true
	case status >= 500: // 5xx provider fault
		return true
	case status == http.StatusUnauthorized, status == http.StatusForbidden: // 401 / 403 misconfig
		return true
	case status == http.StatusRequestTimeout: // 408
		return true
	case status == http.StatusRequestEntityTooLarge: // 413 ~ context exceeded
		return true
	default:
		return false
	}
}
