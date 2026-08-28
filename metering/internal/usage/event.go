// Package usage records a UsageEvent for every settled completion (factored from
// forge's meter package, slimmed per the metering-library design §2 — campfire/
// snapshot/headers/RPT dropped). SafeMeter guarantees a record error never fails the request.
//
// Extraction invariant: this package imports only the standard library.
package usage

import "time"

// TokenCountMethod describes how the token counts were obtained.
type TokenCountMethod string

const (
	// TokenCountActual means the provider returned authoritative token counts.
	TokenCountActual TokenCountMethod = "actual"
	// TokenCountEstimated means token counts were estimated.
	TokenCountEstimated TokenCountMethod = "estimated"
)

// RequestStatus describes the outcome of a request.
type RequestStatus string

const (
	// StatusOK means the request completed successfully.
	StatusOK RequestStatus = "ok"
	// StatusError means the request failed.
	StatusError RequestStatus = "error"
)

// UsageEvent holds the metering data for a single settled completion. Slimmed to
// the fields the metering seam records and reads back.
type UsageEvent struct {
	// Identity
	AccountID        string `json:"account_id"`                   // account owning the API key
	KeyHashPrefix    string `json:"key_hash_prefix"`              // first 8 chars of the token hash (never the raw key)
	BillingAccountID string `json:"billing_account_id,omitempty"` // account whose balance was debited

	// Model / routing
	ModelID  string `json:"model_id"`
	Provider string `json:"provider"`

	// Outcome
	Status RequestStatus `json:"status"`

	// Token counts (from the provider response)
	InputTokens      int `json:"input_tokens"`
	OutputTokens     int `json:"output_tokens"`
	CacheReadTokens  int `json:"cache_read_tokens"`
	CacheWriteTokens int `json:"cache_write_tokens"`

	// CostUSD is the computed cost in USD for this request.
	CostUSD float64 `json:"cost_usd"`

	// TokenCountMethod records how the counts were obtained.
	TokenCountMethod TokenCountMethod `json:"token_count_method"`

	// ServiceID identifies the service that produced this event.
	ServiceID string `json:"service_id,omitempty"`

	// AdjustStatus / AdjustError record the outcome of the post-request balance
	// Adjust: "ok" on success, "failed" when the store rejected the adjustment
	// (needs reconciliation), empty when no adjustment was attempted.
	AdjustStatus string `json:"adjust_status,omitempty"`
	AdjustError  string `json:"adjust_error,omitempty"`

	// GenerationID uniquely identifies a single completion for the per-request
	// usage read. Empty for non-metered events.
	GenerationID string `json:"generation_id,omitempty"`

	// Timestamp is when the meter recorded the completion.
	Timestamp time.Time `json:"timestamp"`
}
