package parity

import (
	"fmt"
	"sort"
	"strings"
)

// Mismatch is one field whose emitted JSON type is not among the oracle's allowed types —
// a divergent-type finding (the parser of a drop-in OpenRouter client would misread it).
type Mismatch struct {
	Field string
	Got   string
	Want  []string
}

// Report is the field-by-field result of comparing a freerouter-emitted object against an
// oracle schema. It is the artifact the mandate asks for: "Report each field as
// match/missing/divergent."
type Report struct {
	// Subject names what was compared (e.g. "GET /models model object vs OpenAPI Model").
	Subject string
	// Matched: emitted fields that are oracle fields with an oracle-allowed type.
	Matched []string
	// Missing: oracle REQUIRED fields the emitted object omitted (parity gaps).
	Missing []string
	// Extra: emitted fields with NO oracle counterpart (divergent field NAMES — a drop-in
	// client would not expect these; freerouter must have none).
	Extra []string
	// TypeMismatch: emitted fields whose JSON type is not oracle-allowed (divergent types).
	TypeMismatch []Mismatch
}

// Compare classifies every emitted field against the oracle schema and every oracle
// required field against the emitted object. The oracle schema is the derived truth; this
// does no hand-written expectation.
func Compare(subject string, emitted map[string]any, s Schema) Report {
	r := Report{Subject: subject}
	for k, v := range emitted {
		fs, ok := s[k]
		if !ok {
			r.Extra = append(r.Extra, k)
			continue
		}
		if len(fs.AllowedTypes) == 0 { // underivable oracle type → accept any
			r.Matched = append(r.Matched, k)
			continue
		}
		jt := jsonType(v)
		if fs.AllowedTypes[jt] {
			r.Matched = append(r.Matched, k)
		} else {
			r.TypeMismatch = append(r.TypeMismatch, Mismatch{Field: k, Got: jt, Want: fs.allowed()})
		}
	}
	for name, fs := range s {
		if !fs.Required {
			continue
		}
		if _, ok := emitted[name]; !ok {
			r.Missing = append(r.Missing, name)
		}
	}
	sort.Strings(r.Matched)
	sort.Strings(r.Missing)
	sort.Strings(r.Extra)
	sort.Slice(r.TypeMismatch, func(i, j int) bool { return r.TypeMismatch[i].Field < r.TypeMismatch[j].Field })
	return r
}

// DropInParseable reports whether a drop-in OpenRouter CLIENT could parse this object
// without hitting a divergent field name or a divergent type. Missing OPTIONAL fields are
// fine; missing REQUIRED fields are tracked separately (MissingRequired) because whether
// they are an accepted gap vs a regression is the caller's ratchet to decide.
func (r Report) DropInParseable() bool {
	return len(r.Extra) == 0 && len(r.TypeMismatch) == 0
}

// MissingRequired is the sorted set of oracle-required fields the object omitted.
func (r Report) MissingRequired() []string { return r.Missing }

// String renders the full field-by-field report (logged every run so a human sees the
// exact parity picture, pass or fail).
func (r Report) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "parity report: %s\n", r.Subject)
	fmt.Fprintf(&b, "  matched (%d): %s\n", len(r.Matched), strings.Join(r.Matched, ", "))
	if len(r.Missing) > 0 {
		fmt.Fprintf(&b, "  MISSING oracle-required (%d): %s\n", len(r.Missing), strings.Join(r.Missing, ", "))
	} else {
		fmt.Fprintf(&b, "  MISSING oracle-required (0): none\n")
	}
	if len(r.Extra) > 0 {
		fmt.Fprintf(&b, "  EXTRA / divergent field names (%d): %s\n", len(r.Extra), strings.Join(r.Extra, ", "))
	} else {
		fmt.Fprintf(&b, "  EXTRA / divergent field names (0): none\n")
	}
	if len(r.TypeMismatch) > 0 {
		fmt.Fprintf(&b, "  DIVERGENT types (%d):\n", len(r.TypeMismatch))
		for _, m := range r.TypeMismatch {
			fmt.Fprintf(&b, "    %s: got %s, oracle allows %s\n", m.Field, m.Got, strings.Join(m.Want, "|"))
		}
	} else {
		fmt.Fprintf(&b, "  DIVERGENT types (0): none\n")
	}
	return b.String()
}

// DiffMissing compares an actual missing-required set against the accepted baseline and
// returns (regressions, fixed): regressions are fields missing but NOT accepted (a new
// divergence); fixed are baseline fields no longer missing (parity progress to lock in).
func DiffMissing(got, accepted []string) (regressions, fixed []string) {
	return diffStrings(got, accepted)
}

// diffStrings returns want\got and got\want (sorted) — used to phrase a ratchet failure:
// which accepted gaps are stale (newly fixed) vs which are new/unexpected.
func diffStrings(got, want []string) (onlyGot, onlyWant []string) {
	gs := map[string]bool{}
	for _, g := range got {
		gs[g] = true
	}
	ws := map[string]bool{}
	for _, w := range want {
		ws[w] = true
	}
	for _, g := range got {
		if !ws[g] {
			onlyGot = append(onlyGot, g)
		}
	}
	for _, w := range want {
		if !gs[w] {
			onlyWant = append(onlyWant, w)
		}
	}
	sort.Strings(onlyGot)
	sort.Strings(onlyWant)
	return
}
