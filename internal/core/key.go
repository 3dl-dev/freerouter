package core

// key.go serves GET /key — the calling key's limit/usage/rate-limit info (OpenRouter-parity
// epic #5, oracle GET /key). freerouter's key IS the tenant key: the surface reports the
// resolved tenant's spendable balance (as limit_remaining) READ through the meter seam, plus
// the key posture fields. It stands up NO usage store and computes no figure — balance is the
// linked meter's number (CONTRACT-USAGE-1/2), relayed and unit-translated only.
//
// SHAPED-NULLABLE / DEFERRED (documented, never fabricated): the lifetime + period usage
// aggregates (usage[_daily|_weekly|_monthly], byok_usage[_…]) are the activity dashboard's
// job and are explicitly NOT summed here (CONTRACT-USAGE-3); they are OMITTED from this
// surface and tracked as the accepted-missing baseline in the parity ratchet, pending
// endpoint/usage telemetry (epic #3). The per-key spend cap (limit) and its reset window
// (limit_reset) are not surfaced by the seam either → emitted null. rate_limit is the
// oracle's (deprecated) legacy object; rate limiting IS enforced now (epic #10), so it
// reports the key's REAL configured per-key request cap (requests/interval) read through
// the seam, or an unlimited stub when the key carries no rate cap.

import (
	"net/http"

	frmeter "github.com/3dl-dev/freerouter/internal/meter"
)

// keyResponse mirrors the oracle GET /key envelope {"data": <key info>}.
type keyResponse struct {
	Data keyData `json:"data"`
}

// keyData mirrors the oracle /key `data` object. Emitted fields are truthful reads; the
// deferred usage aggregates are omitted (baseline-tracked) rather than fabricated.
type keyData struct {
	Label              string       `json:"label"`
	Limit              *float64     `json:"limit"`
	LimitRemaining     *float64     `json:"limit_remaining"`
	LimitReset         *string      `json:"limit_reset"`
	IsFreeTier         bool         `json:"is_free_tier"`
	IsManagementKey    bool         `json:"is_management_key"`
	IsProvisioningKey  bool         `json:"is_provisioning_key"`
	IncludeBYOKInLimit bool         `json:"include_byok_in_limit"`
	CreatorUserID      *string      `json:"creator_user_id"`
	RateLimit          keyRateLimit `json:"rate_limit"`
}

// keyRateLimit mirrors the oracle deprecated `rate_limit` object {requests, interval, note}.
// freerouter enforces per-key rate limits (epic #10): requests is the key's configured RPM,
// interval the window ("1m"); an unconfigured (unlimited) key reports requests: 0.
type keyRateLimit struct {
	Requests int    `json:"requests"`
	Interval string `json:"interval"`
	Note     string `json:"note"`
}

// keyRateLimitFor shapes the oracle rate_limit object from the key's configured RPM (0 =
// unlimited). The window is always one minute (RPM), so interval is "1m".
func keyRateLimitFor(rpm int) keyRateLimit {
	if rpm <= 0 {
		return keyRateLimit{
			Requests: 0,
			Interval: "1m",
			Note:     "No per-key rate limit is configured for this key (unlimited).",
		}
	}
	return keyRateLimit{
		Requests: rpm,
		Interval: "1m",
		Note:     "Per-key rate limit enforced by this gateway (parity epic #10).",
	}
}

// handleKey serves GET /key — the resolved tenant key's info. limit_remaining is the tenant's
// nested sub-wallet balance (USD) read through the seam; the rest is key posture. Stateless:
// requireTenant re-resolved the Bearer key on this request.
func handleKey(m frmeter.Meter) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t, ok := TenantFromContext(r.Context())
		if !ok {
			writeAPIError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		bal, err := m.Balance(r.Context(), t)
		if err != nil {
			writeMeterError(w, err)
			return
		}
		remaining := microToUSD(bal.BalanceMicro)
		rpm, _ := t.RateLimit()
		tok, _ := bearerToken(r)
		writeJSON(w, http.StatusOK, keyResponse{Data: keyData{
			Label:          maskKey(tok),
			LimitRemaining: &remaining,
			RateLimit:      keyRateLimitFor(rpm),
			// Limit / LimitReset / CreatorUserID: not surfaced by the meter seam → JSON null.
			// IsFreeTier/IsManagementKey/IsProvisioningKey/IncludeBYOKInLimit default false.
		}})
	}
}

// maskKey renders a human-readable, non-secret label for a Bearer key: a prefix + suffix with
// the middle elided, so the surface never echoes the full secret. An empty/short token yields
// a fixed placeholder.
func maskKey(tok string) string {
	if len(tok) <= 11 {
		return "sk-***"
	}
	return tok[:8] + "..." + tok[len(tok)-3:]
}
