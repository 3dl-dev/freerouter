package core

// auto_signal.go derives the USAGE-INFORMED popularity signal that ranks "openrouter/auto"
// candidates (freerouter-87a). It is the ONLY usage input to auto selection, and it is strictly
// READ-ONLY: it reads the meter's recorded generations through the existing Meter.Usage read seam
// (the same seam GET /usage + GET /activity use) and folds them into a per-model recent request
// count. It never reserves, settles, releases, or writes anything — auto expansion runs in
// request-prep BEFORE the reservation, so the six metering-correctness invariants (fallback_test.go)
// are untouched. It reaches no metering/ internals (extraction-clean): the seam returns library
// value types, and this only counts them.
//
// SIGNAL + WINDOW: model id → number of the REQUESTING TENANT's most recent recorded completions
// (up to autoUsageWindow, newest-first) served by that model. This is an honest, cheap popularity
// proxy — "which models has this tenant actually been using lately" — NOT OpenRouter's global
// trailing-7-day spend. The window is a recent-COUNT window (the seam is count-limited, not
// date-bounded); a later telemetry lane could swap in a date-bounded or cross-tenant query behind
// the same seam without touching the ranker. A read error or empty history yields a nil map, which
// the catalog ranker treats as cold start (falls back to the price heuristic).

import (
	"context"

	"github.com/3dl-dev/freerouter/internal/catalog"
	frmeter "github.com/3dl-dev/freerouter/internal/meter"
)

// autoUsageWindow bounds how many of the tenant's most-recent recorded generations the popularity
// signal folds. It matches the meter's Usage list max (metering.UsageListMaxLimit) so the signal
// spans as wide a recent window as the read seam exposes in one call.
const autoUsageWindow = 200

// autoUsageSignal reads the requesting tenant's recent recorded usage through the meter seam and
// returns a per-model recent-request-count popularity signal for AutoCandidates. It is read-only
// and best-effort: any seam error (or no recorded usage) returns nil, so auto cleanly degrades to
// the cold-start price heuristic rather than failing the request. Nothing here perturbs metering.
func autoUsageSignal(ctx context.Context, m frmeter.Meter, tenant frmeter.TenantRef) catalog.UsageSignal {
	gens, err := m.Usage(ctx, tenant, autoUsageWindow)
	if err != nil || len(gens) == 0 {
		return nil
	}
	sig := make(catalog.UsageSignal, len(gens))
	for _, g := range gens {
		if g.ModelID == "" {
			continue
		}
		sig[g.ModelID]++
	}
	return sig
}
