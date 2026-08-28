package gateway_test

// GROUND SOURCE (real DB, real catalog, real HTTP for the live-slurp vendor): this test boots
// freerouter's REAL construction path (gateway.Build) over a durable SQLite file and proves the
// config-driven wiring of the six additional COMPILED first-class vendors — together, fireworks,
// mistral, hyperbolic, novita (static curated catalogs) and groq (live /models slurp). It asserts:
//
//   - with each vendor's KeyEnv set, the vendor registers and its models appear in the catalog;
//   - with the keys ABSENT, none of the six is registered AND the boot still succeeds (degrade-clean,
//     the same discipline as DeepInfra/Bedrock — an unconfigured vendor's models simply 404);
//   - the MULTI-ENDPOINT payoff: a model id served by several of the wired vendors
//     (meta-llama/llama-3.3-70b-instruct via together+fireworks+hyperbolic+novita) coexists as
//     multiple real endpoints from the prod gateway's catalog — breadth × routing.
//
// Only groq needs a base-URL override (its Models() is a keyed GET); the five static vendors
// discover offline, so setting their key is enough to register them. No external secret/network.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/3dl-dev/freerouter/internal/adapter/fireworks"
	"github.com/3dl-dev/freerouter/internal/adapter/groq"
	"github.com/3dl-dev/freerouter/internal/adapter/hyperbolic"
	"github.com/3dl-dev/freerouter/internal/adapter/mistral"
	"github.com/3dl-dev/freerouter/internal/adapter/novita"
	"github.com/3dl-dev/freerouter/internal/adapter/together"
	"github.com/3dl-dev/freerouter/internal/catalog"
	"github.com/3dl-dev/freerouter/internal/gateway"
)

// sharedLlama33 is the canonical, author-namespaced model id that together, fireworks, hyperbolic,
// and novita all serve — the coexistence key that makes the multi-endpoint payoff observable.
const sharedLlama33 = "meta-llama/llama-3.3-70b-instruct"

// newGroqModelsServer stands up a local server speaking Groq's OpenAI-list /models discovery, so
// the live-slurp registration path exercises a real socket without an external secret/network.
func newGroqModelsServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/models", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[` +
			`{"id":"llama-3.3-70b-versatile","object":"model","created":1733447754,"owned_by":"Meta",` +
			`"active":true,"context_window":131072,"max_completion_tokens":32768}]}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// registeredVendors collects the set of vendor slugs present across every registered endpoint in
// the catalog — the ground-truth answer to "which vendors did Build actually wire?".
func registeredVendors(cat *catalog.Catalog) map[string]bool {
	got := map[string]bool{}
	for _, m := range cat.Models() {
		eps, _ := cat.Endpoints(m.ID)
		for _, e := range eps {
			got[e.Vendor] = true
		}
	}
	return got
}

// wiredSlugs is the set of the six compiled vendor slugs this lane wires.
var wiredSlugs = []string{together.Slug, fireworks.Slug, mistral.Slug, hyperbolic.Slug, novita.Slug, groq.Slug}

// TestGateway_CompiledVendors_RegisterFromEnv proves the config-driven wiring: with each vendor's
// KeyEnv set, all six register and their models appear in the shipped catalog.
func TestGateway_CompiledVendors_RegisterFromEnv(t *testing.T) {
	groqSrv := newGroqModelsServer(t)

	keys := map[string]string{
		together.KeyEnv:   "sk-together-op",
		fireworks.KeyEnv:  "sk-fireworks-op",
		mistral.KeyEnv:    "sk-mistral-op",
		hyperbolic.KeyEnv: "sk-hyperbolic-op",
		novita.KeyEnv:     "sk-novita-op",
		groq.KeyEnv:       "sk-groq-op",
	}
	dsn := filepath.Join(t.TempDir(), "meter.db")
	gw, err := gateway.Build(context.Background(), gateway.Config{
		Backend:        "sqlite",
		DSN:            dsn,
		ListenAddr:     ":0",
		Getenv:         func(k string) string { return keys[k] },
		VendorBaseURLs: map[string]string{groq.Slug: groqSrv.URL},
	})
	if err != nil {
		t.Fatalf("gateway.Build with all six vendor keys: %v", err)
	}
	defer gw.Close()

	got := registeredVendors(gw.Catalog)
	for _, slug := range wiredSlugs {
		if !got[slug] {
			t.Errorf("vendor %q not registered despite its key being set; registered = %v", slug, got)
		}
	}

	// The live-slurp vendor's model came off the real /models socket, namespaced under its slug.
	if eps, ok := gw.Catalog.Endpoints("groq/llama-3.3-70b-versatile"); !ok || len(eps) == 0 {
		t.Errorf("groq live-slurp model not in catalog (ok=%v eps=%d)", ok, len(eps))
	}
}

// TestGateway_CompiledVendors_MultiEndpointCoexist proves the breadth × routing payoff: several of
// the wired vendors serve the SAME canonical model id, so once registered they COEXIST as multiple
// real endpoints for that id — a /models/:a/:s/endpoints surface now shows real provider choice.
func TestGateway_CompiledVendors_MultiEndpointCoexist(t *testing.T) {
	// together, fireworks, hyperbolic, novita each curate meta-llama/llama-3.3-70b-instruct. Set
	// exactly those four keys (no groq/base-URL needed — all four discover offline).
	keys := map[string]string{
		together.KeyEnv:   "sk-together-op",
		fireworks.KeyEnv:  "sk-fireworks-op",
		hyperbolic.KeyEnv: "sk-hyperbolic-op",
		novita.KeyEnv:     "sk-novita-op",
	}
	dsn := filepath.Join(t.TempDir(), "meter.db")
	gw, err := gateway.Build(context.Background(), gateway.Config{
		Backend:    "sqlite",
		DSN:        dsn,
		ListenAddr: ":0",
		Getenv:     func(k string) string { return keys[k] },
	})
	if err != nil {
		t.Fatalf("gateway.Build: %v", err)
	}
	defer gw.Close()

	eps, ok := gw.Catalog.Endpoints(sharedLlama33)
	if !ok {
		t.Fatalf("model %q not in catalog", sharedLlama33)
	}
	if len(eps) < 2 {
		t.Fatalf("model %q has %d endpoint(s), want >= 2 (multi-vendor coexistence)", sharedLlama33, len(eps))
	}
	// The coexisting endpoints must be DISTINCT vendors (real provider choice), not duplicates.
	vendors := map[string]bool{}
	for _, e := range eps {
		vendors[e.Vendor] = true
		// Each endpoint carries a real, non-zero list price (never "0" while billable).
		if e.Price.Prompt == "" || e.Price.Prompt == "0" {
			t.Errorf("endpoint %s has non-real prompt price %q", e.Key, e.Price.Prompt)
		}
	}
	if len(vendors) < 2 {
		t.Fatalf("model %q served by %d distinct vendor(s) %v, want >= 2", sharedLlama33, len(vendors), vendors)
	}
	for _, want := range []string{together.Slug, fireworks.Slug, hyperbolic.Slug, novita.Slug} {
		if !vendors[want] {
			t.Errorf("expected vendor %q among %q endpoints; got %v", want, sharedLlama33, vendors)
		}
	}
}

// TestGateway_CompiledVendors_AbsentKeysDegradeClean proves the degrade-clean discipline: with NO
// vendor keys set, none of the six is registered AND the gateway still boots (its models 404).
func TestGateway_CompiledVendors_AbsentKeysDegradeClean(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "meter.db")
	gw, err := gateway.Build(context.Background(), gateway.Config{
		Backend:    "sqlite",
		DSN:        dsn,
		ListenAddr: ":0",
		Getenv:     func(string) string { return "" }, // no vendor keys, no AWS, no DeepInfra
	})
	if err != nil {
		t.Fatalf("gateway.Build must succeed with no vendor keys, got: %v", err)
	}
	defer gw.Close()

	got := registeredVendors(gw.Catalog)
	for _, slug := range wiredSlugs {
		if got[slug] {
			t.Errorf("vendor %q registered despite NO key set; must degrade clean (models 404)", slug)
		}
	}
	// The shared model id has no endpoints at all — nothing registered it.
	if eps, ok := gw.Catalog.Endpoints(sharedLlama33); ok && len(eps) > 0 {
		t.Errorf("model %q routable with no keys set (%d eps); want absent", sharedLlama33, len(eps))
	}
}
