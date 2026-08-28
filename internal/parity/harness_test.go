package parity_test

import (
	"sort"
	"testing"

	"github.com/3dl-dev/freerouter/internal/parity"
)

// acceptedDivergentFieldNames is the operator-approved, EXACTLY-ONE-ENTRY exception to the
// "no divergent field names" hard invariant below: `freerouter_metadata` is a deliberate
// brand-carveout rename of the oracle's `openrouter_metadata` (freerouter-183 — freerouter's
// wire responses must not carry a competitor's brand). Only the NAME diverges; the metadata's
// SHAPE is still asserted oracle-conformant field-by-field (see
// assertServedProviderMetadata in chat_parity_test.go and the equivalent Responses-API check).
// This is a fixed, closed allowlist, not a growable baseline — do not add to it without a
// fresh operator ruling.
var acceptedDivergentFieldNames = map[string]bool{"freerouter_metadata": true}

// assertRatchet compares the oracle-required fields freerouter actually OMITS against a
// documented, code-visible baseline of ACCEPTED gaps (each a tracked parity-lane TODO).
// It is a RATCHET, not a weakening: the test passes only when the omitted set EXACTLY
// equals the baseline, so
//   - a NEW omission (freerouter dropped a required oracle field) → FAIL (regression), and
//   - a baseline field freerouter now EMITS (parity progress) → FAIL, telling the dev to
//     tighten the baseline so the gain can never silently regress.
//
// The comparison truth is always the captured fixture (parity.Compare against the oracle
// schema). The baseline only records which of the fixture-derived gaps are known/tracked.
func assertRatchet(t *testing.T, r parity.Report, acceptedMissing []string) {
	t.Helper()
	t.Log("\n" + r.String())

	// Hard invariants — these must ALWAYS hold, with exactly ONE fixed, documented exception
	// (acceptedDivergentFieldNames, above): freerouter must use no divergent field names and
	// no divergent types, so a drop-in OpenRouter client parses its response. A failure here
	// is never "accepted" beyond that one operator-approved carveout.
	var extra []string
	for _, f := range r.Extra {
		if !acceptedDivergentFieldNames[f] {
			extra = append(extra, f)
		}
	}
	if len(extra) > 0 {
		t.Errorf("%s: freerouter emits %d field(s) with NO oracle counterpart (divergent names): %v",
			r.Subject, len(extra), extra)
	}
	if len(r.TypeMismatch) > 0 {
		for _, m := range r.TypeMismatch {
			t.Errorf("%s: field %q has divergent type: freerouter emits %s, oracle allows %v",
				r.Subject, m.Field, m.Got, m.Want)
		}
	}

	// Ratchet on the missing-required set.
	got := append([]string(nil), r.MissingRequired()...)
	want := append([]string(nil), acceptedMissing...)
	sort.Strings(got)
	sort.Strings(want)
	if !equalStrings(got, want) {
		regressions, fixed := parity.DiffMissing(got, want)
		if len(regressions) > 0 {
			t.Errorf("%s: NEW parity regression — freerouter now OMITS oracle-required field(s) not in the accepted baseline: %v\n"+
				"  This is a real divergence. Either fix freerouter's emitted shape, or (if intentionally deferred) add these to the baseline WITH an rd item.",
				r.Subject, regressions)
		}
		if len(fixed) > 0 {
			t.Errorf("%s: parity PROGRESS — freerouter now emits previously-missing field(s): %v\n"+
				"  Tighten the accepted-missing baseline in this test so the gain is locked in and cannot regress.",
				r.Subject, fixed)
		}
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
