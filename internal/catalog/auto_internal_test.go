package catalog

// White-box tests for the minimal auto-router candidate selection (outcome E). They build the
// endpoint index directly (the pure ranker needs a populated Catalog) and assert the cheapest-
// first ordering, the small-N cap, the lenient chat/param filters, and the empty-catalog degrade.

import (
	"reflect"
	"testing"

	"github.com/3dl-dev/freerouter/internal/adapter"
)

// catFix builds a Catalog whose index holds the given endpoints, grouped by model id in the
// order first seen — mirroring what Register would produce, without needing a provider.
func catFix(eps ...Endpoint) *Catalog {
	c := New()
	for _, e := range eps {
		grp, ok := c.byModel[e.Model.ID]
		if !ok {
			c.byModel[e.Model.ID] = &endpoints{canonical: e.Model, list: []Endpoint{e}}
			c.order = append(c.order, e.Model.ID)
			continue
		}
		grp.list = append(grp.list, e)
	}
	return c
}

func TestAutoCandidates_CheapestFirst(t *testing.T) {
	// Three models; auto ranks by each model's CHEAPEST endpoint's completion price.
	//   dear/m   : one endpoint @ 20/M
	//   cheap/m  : one endpoint @ 2/M   ← cheapest
	//   mid/m    : two endpoints @ 30/M and 8/M → ranks at 8/M
	c := catFix(
		epFix("v1", "dear/m", 10, 20),
		epFix("v2", "cheap/m", 1, 2),
		epFix("v3", "mid/m", 15, 30),
		epFix("v4", "mid/m", 4, 8),
	)
	got := c.AutoCandidates(RequestedParams{}, 0, nil)
	want := []string{"cheap/m", "mid/m", "dear/m"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("AutoCandidates = %v, want %v (cheapest-first by each model's min endpoint)", got, want)
	}
}

// TestAutoCandidates_UsageInformedRanksPopularFirst: with a recent-usage signal, the MORE-USED
// model ranks first even though it is DEARER — usage-informed, not price-only. dear/m has 5 recent
// requests, cheap/m has 1, so dear/m leads; mid/m has none → tail, and the two unequal-popularity
// models order by count desc. Proves the popularity signal overrides price.
func TestAutoCandidates_UsageInformedRanksPopularFirst(t *testing.T) {
	c := catFix(
		epFix("v1", "dear/m", 10, 20), // dearest, but most used
		epFix("v2", "cheap/m", 1, 2),  // cheapest, lightly used
		epFix("v3", "mid/m", 4, 8),    // no recorded usage → tail
	)
	signal := UsageSignal{"dear/m": 5, "cheap/m": 1}
	got := c.AutoCandidates(RequestedParams{}, 0, signal)
	want := []string{"dear/m", "cheap/m", "mid/m"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("usage-informed AutoCandidates = %v, want %v (popularity desc, then price asc)", got, want)
	}
}

// TestAutoCandidates_ColdStartFallsBackToPrice: an empty/nil signal (fresh deployment, no usage)
// ranks exactly cheapest-first — the price heuristic — so auto still works before any usage
// accumulates. Both nil and an all-zero signal must degenerate identically to the price order.
func TestAutoCandidates_ColdStartFallsBackToPrice(t *testing.T) {
	c := catFix(
		epFix("v1", "dear/m", 10, 20),
		epFix("v2", "cheap/m", 1, 2),
		epFix("v3", "mid/m", 4, 8),
	)
	want := []string{"cheap/m", "mid/m", "dear/m"}
	if got := c.AutoCandidates(RequestedParams{}, 0, nil); !reflect.DeepEqual(got, want) {
		t.Fatalf("cold-start (nil signal) = %v, want price order %v", got, want)
	}
	if got := c.AutoCandidates(RequestedParams{}, 0, UsageSignal{"absent/m": 3}); !reflect.DeepEqual(got, want) {
		t.Fatalf("cold-start (no candidate in signal) = %v, want price order %v", got, want)
	}
}

func TestAutoCandidates_CapsAtN(t *testing.T) {
	c := catFix(
		epFix("v1", "a/m", 1, 1),
		epFix("v2", "b/m", 2, 2),
		epFix("v3", "c/m", 3, 3),
		epFix("v4", "d/m", 4, 4),
	)
	if got := c.AutoCandidates(RequestedParams{}, 2, nil); !reflect.DeepEqual(got, []string{"a/m", "b/m"}) {
		t.Fatalf("cap=2 → %v, want [a/m b/m]", got)
	}
	if got := len(c.AutoCandidates(RequestedParams{}, 0, nil)); got != 3 {
		t.Fatalf("default cap yielded %d candidates, want %d", got, defaultAutoCap)
	}
}

func TestAutoCandidates_EmptyCatalogDegrades(t *testing.T) {
	if got := New().AutoCandidates(RequestedParams{}, 0, nil); len(got) != 0 {
		t.Fatalf("empty catalog → %v, want empty (caller degrades to defaults)", got)
	}
}

func TestAutoCandidates_ParamFilterLenient(t *testing.T) {
	// tools/m declares {temperature} but NOT tools → excluded when tools requested.
	// undeclared/m declares NO params → NOT excluded (unknown is not proof of incompatibility).
	c := catFix(
		withParams(epFix("v1", "tools/m", 1, 1), "temperature"),
		epFix("v2", "undeclared/m", 2, 2),
	)
	params := RequestedParams{Names: map[string]struct{}{"tools": {}}}
	got := c.AutoCandidates(params, 0, nil)
	if !reflect.DeepEqual(got, []string{"undeclared/m"}) {
		t.Fatalf("param-filtered auto = %v, want [undeclared/m] (declared-but-missing excluded, unknown kept)", got)
	}
}

func TestChatCapable_ExcludesNonText(t *testing.T) {
	textOnly := Endpoint{Model: adapter.Model{Architecture: adapter.Architecture{OutputModalities: []string{"text"}}}}
	imageOnly := Endpoint{Model: adapter.Model{Architecture: adapter.Architecture{OutputModalities: []string{"image"}}}}
	undeclared := Endpoint{Model: adapter.Model{}}
	if !textOnly.ChatCapable() || !undeclared.ChatCapable() {
		t.Fatal("text-output and undeclared endpoints must be chat-capable")
	}
	if imageOnly.ChatCapable() {
		t.Fatal("an image-only output endpoint must not be chat-capable")
	}
}

func TestIsAutoModel(t *testing.T) {
	for _, id := range []string{"openrouter/auto", "openrouter/auto-beta"} {
		if !IsAutoModel(id) {
			t.Fatalf("IsAutoModel(%q) = false, want true", id)
		}
	}
	if IsAutoModel("openai/gpt-4o") {
		t.Fatal("a real model id must not be treated as auto")
	}
}
