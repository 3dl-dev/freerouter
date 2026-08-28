// Package parity is freerouter's ORACLE-DERIVED parity-verification harness. OpenRouter
// is the oracle: freerouter's done-bar is 100% OpenRouter parity, proven by comparing
// freerouter's real behavior against OpenRouter's own CAPTURED behavior — never against
// hand-written expected values (docs/design/openrouter-parity.md "Verification
// methodology").
//
// This package LOADS the captured golden fixtures under test/oracle/openrouter/ (produced
// by cmd/oraclecapture) and DERIVES the oracle schema from them at test time, then the
// _test.go files drive a real freerouter gateway and assert its emitted shapes conform.
// The fixture IS the truth: the derivation reads the captured JSON, so a re-capture (an
// oracle change) flows straight into the comparison with no code edit.
//
// Two oracle sources, both PUBLIC (keyless):
//   - models.json  — the live /models catalog (hundreds of real model objects). The
//     ground-truth for object-shape parity + a corpus to prove freerouter can PARSE.
//   - openapi.json — OpenRouter's documented OpenAPI 3.1 spec. The authoritative
//     DECLARED contract (component schemas + required[]) for the model object and the
//     chat/completions request/response/stream envelopes. This is the capturable oracle
//     for the chat wire shape, whose live capture needs a key (a later increment).
//
// BOUNDARY: this is a pure comparison/inspection harness. It stands up no metering and
// asserts no tenancy — it reuses the product's own gateway + the shared test fixtures.
package parity

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// FixtureDir returns the absolute path to the committed oracle fixtures, resolved
// relative to this source file so it works from any test's working directory.
func FixtureDir() string {
	_, self, _, _ := runtime.Caller(0)
	// self == <root>/internal/parity/oracle.go
	root := filepath.Join(filepath.Dir(self), "..", "..")
	return filepath.Join(root, "test", "oracle", "openrouter")
}

// ModelsFixture is the parsed live /models capture (oracle envelope {"data":[…]}).
type ModelsFixture struct {
	// Data is each model object as a generic map, so the harness compares the RAW captured
	// shape rather than a Go type that could silently normalize it away.
	Data []map[string]any `json:"data"`
	// Raw is the undecoded body, for callers that want to parse it into their own type
	// (e.g. proving freerouter's adapter.Model can consume every oracle model).
	Raw json.RawMessage `json:"-"`
}

// LoadModels reads and parses test/oracle/openrouter/models.json.
func LoadModels() (*ModelsFixture, error) {
	raw, err := os.ReadFile(filepath.Join(FixtureDir(), "models.json"))
	if err != nil {
		return nil, fmt.Errorf("parity: load models fixture (run `make oracle-capture`): %w", err)
	}
	var f ModelsFixture
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("parity: parse models fixture: %w", err)
	}
	f.Raw = raw
	if len(f.Data) == 0 {
		return nil, fmt.Errorf("parity: models fixture has no models — capture may have failed")
	}
	return &f, nil
}

// ── Per-model endpoints oracle (routing-engine parity, epic #1 outcome G) ────────────────
//
// The GET /models/:author/:slug/endpoints surface captured under endpoints/ is the ground
// truth for the ROUTER: which providers serve a model, at what price / context / quantization
// / supported-parameters, and (where present) uptime/throughput. The routing-conformance
// tests build a freerouter Catalog whose endpoints carry these SAME facets and assert Resolve
// produces the ordering the oracle's documented rules imply — the expected orderings are
// DERIVED from this captured data programmatically, never hand-written.

// OraclePricing mirrors an oracle endpoint's pricing object (USD-per-unit decimal strings,
// exactly like freerouter's adapter.Pricing). Only the dimensions the resolver filters/sorts
// on are surfaced; others (image/request/etc.) are carried opaquely where present.
type OraclePricing struct {
	Prompt     string `json:"prompt"`
	Completion string `json:"completion"`
	Request    string `json:"request"`
	Image      string `json:"image"`
}

// OracleEndpoint is one provider endpoint's captured facets — the real (provider, price,
// context, quant, params) tuple the resolver is proven against. Tag is the UNIQUE per-endpoint
// routing key: ProviderName is NOT unique (one vendor may serve a model through several
// endpoints/regions, e.g. two "Google" vertex endpoints), so the harness keys freerouter
// vendors on Tag.
type OracleEndpoint struct {
	ProviderName        string        `json:"provider_name"`
	Tag                 string        `json:"tag"`
	ModelID             string        `json:"model_id"`
	ContextLength       int           `json:"context_length"`
	Quantization        string        `json:"quantization"`
	SupportedParameters []string      `json:"supported_parameters"`
	Pricing             OraclePricing `json:"pricing"`
	ThroughputLast30m   *float64      `json:"throughput_last_30m"`
	LatencyLast30m      *float64      `json:"latency_last_30m"`
	UptimeLast30m       *float64      `json:"uptime_last_30m"`
}

// EndpointsFixture is a parsed per-model endpoints capture. Envelope:
// {"data":{"id":"author/slug","endpoints":[…]}}.
type EndpointsFixture struct {
	ModelID   string
	Endpoints []OracleEndpoint
	Raw       json.RawMessage
}

// EndpointsDir returns the absolute path to the committed per-model endpoints fixtures.
func EndpointsDir() string { return filepath.Join(FixtureDir(), "endpoints") }

// endpointsFileFor maps a model id ("author/slug") to its captured fixture filename.
func endpointsFileFor(modelID string) string {
	return strings.ReplaceAll(modelID, "/", "__") + ".json"
}

// LoadEndpoints reads and parses one captured endpoints fixture by model id ("author/slug").
func LoadEndpoints(modelID string) (*EndpointsFixture, error) {
	raw, err := os.ReadFile(filepath.Join(EndpointsDir(), endpointsFileFor(modelID)))
	if err != nil {
		return nil, fmt.Errorf("parity: load endpoints fixture for %q (run `make oracle-capture`): %w", modelID, err)
	}
	var env struct {
		Data struct {
			ID        string           `json:"id"`
			Endpoints []OracleEndpoint `json:"endpoints"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("parity: parse endpoints fixture for %q: %w", modelID, err)
	}
	if len(env.Data.Endpoints) == 0 {
		return nil, fmt.Errorf("parity: endpoints fixture for %q has no endpoints — capture may have failed", modelID)
	}
	return &EndpointsFixture{ModelID: env.Data.ID, Endpoints: env.Data.Endpoints, Raw: raw}, nil
}

// LoadEndpointObjects loads one captured endpoints fixture's per-endpoint objects as RAW
// maps (the live-observed corpus for EnrichTypes). The public (unauthenticated) capture
// returns null for the authenticated-only telemetry facets (latency/throughput percentiles),
// so enriching the oracle PublicEndpoint schema with this corpus teaches it the real nullable
// variance — exactly the discipline the models comparison uses with models.json.
func LoadEndpointObjects(modelID string) ([]map[string]any, error) {
	raw, err := os.ReadFile(filepath.Join(EndpointsDir(), endpointsFileFor(modelID)))
	if err != nil {
		return nil, fmt.Errorf("parity: load endpoints fixture for %q (run `make oracle-capture`): %w", modelID, err)
	}
	var env struct {
		Data struct {
			Endpoints []map[string]any `json:"endpoints"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("parity: parse endpoints fixture for %q: %w", modelID, err)
	}
	return env.Data.Endpoints, nil
}

// ListEndpointFixtures returns the model id of every committed endpoints fixture (read from
// each file's `data.id`, so a re-capture that adds a model flows into the table-driven
// conformance tests with no code edit). Returns an empty slice if the directory is absent.
func ListEndpointFixtures() ([]string, error) {
	entries, err := os.ReadDir(EndpointsDir())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("parity: read endpoints dir: %w", err)
	}
	var ids []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(EndpointsDir(), e.Name()))
		if err != nil {
			return nil, fmt.Errorf("parity: read endpoints fixture %q: %w", e.Name(), err)
		}
		var env struct {
			Data struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			return nil, fmt.Errorf("parity: parse endpoints fixture %q: %w", e.Name(), err)
		}
		if env.Data.ID != "" {
			ids = append(ids, env.Data.ID)
		}
	}
	return ids, nil
}

// ── Provider directory oracle (data-policy dimensions, epic #5 / data-policy routing) ────
//
// GET /api/v1/providers is the PUBLIC provider directory. It is the oracle for the
// data-policy dimensions OpenRouter actually PUBLISHES per provider: the data-REGION
// (headquarters + datacenters, country codes) and the policy-doc URLs (privacy/ToS). It
// does NOT carry structured retention / trains-on-prompts / ZDR flags — those live only in
// the linked policy documents, so they are NOT oracle-derivable from this surface (see the
// manifest's unverified entry). The providers-policy parity test anchors freerouter's
// DataPolicy.Regions / DataPolicy.TosURL to this captured truth.

// OracleProvider mirrors one object of the captured /providers directory. Only the fields
// the surface actually carries are modeled; a re-capture flows straight in.
type OracleProvider struct {
	Name              string   `json:"name"`
	Slug              string   `json:"slug"`
	PrivacyPolicyURL  string   `json:"privacy_policy_url"`
	TermsOfServiceURL string   `json:"terms_of_service_url"`
	StatusPageURL     string   `json:"status_page_url"`
	Headquarters      string   `json:"headquarters"` // ISO country code, e.g. "US" | "FR"
	Datacenters       []string `json:"datacenters"`  // country codes; often null on the public surface
}

// LoadProviders reads and parses test/oracle/openrouter/providers.json (envelope
// {"data":[…]}), returning every captured provider object keyed for lookup by slug.
func LoadProviders() ([]OracleProvider, error) {
	raw, err := os.ReadFile(filepath.Join(FixtureDir(), "providers.json"))
	if err != nil {
		return nil, fmt.Errorf("parity: load providers fixture (run `make oracle-capture`): %w", err)
	}
	var env struct {
		Data []OracleProvider `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("parity: parse providers fixture: %w", err)
	}
	if len(env.Data) == 0 {
		return nil, fmt.Errorf("parity: providers fixture has no providers — capture may have failed")
	}
	return env.Data, nil
}

// ProvidersBySlug indexes the captured provider directory by slug for O(1) join against a
// freerouter vendor's descriptor.
func ProvidersBySlug(ps []OracleProvider) map[string]OracleProvider {
	m := make(map[string]OracleProvider, len(ps))
	for _, p := range ps {
		m[p.Slug] = p
	}
	return m
}

// OpenAPI is the parsed OpenRouter OpenAPI spec, navigated as generic JSON so the harness
// never bakes in a fixed view of the oracle's structure.
type OpenAPI struct {
	doc     map[string]any
	schemas map[string]any
}

// LoadOpenAPI reads and parses test/oracle/openrouter/openapi.json.
func LoadOpenAPI() (*OpenAPI, error) {
	raw, err := os.ReadFile(filepath.Join(FixtureDir(), "openapi.json"))
	if err != nil {
		return nil, fmt.Errorf("parity: load openapi fixture (run `make oracle-capture`): %w", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parity: parse openapi fixture: %w", err)
	}
	o := &OpenAPI{doc: doc}
	comps, _ := doc["components"].(map[string]any)
	if comps != nil {
		o.schemas, _ = comps["schemas"].(map[string]any)
	}
	if len(o.schemas) == 0 {
		return nil, fmt.Errorf("parity: openapi fixture has no component schemas")
	}
	return o, nil
}

// schema returns the named component schema node, or nil.
func (o *OpenAPI) schema(name string) map[string]any {
	s, _ := o.schemas[name].(map[string]any)
	return s
}

// Manifest is the capture manifest (source URLs, captured-at, sha256, verified status).
type Manifest struct {
	CapturedAt string `json:"captured_at"`
	Source     string `json:"source"`
	Note       string `json:"note"`
	Fixtures   []struct {
		File       string `json:"file"`
		SourceURL  string `json:"source_url"`
		CapturedAt string `json:"captured_at"`
		SHA256     string `json:"sha256"`
		Bytes      int    `json:"bytes"`
		Status     string `json:"status"`
		Reason     string `json:"reason"`
	} `json:"fixtures"`
}

// LoadManifest reads and parses the capture manifest.
func LoadManifest() (*Manifest, error) {
	raw, err := os.ReadFile(filepath.Join(FixtureDir(), "manifest.json"))
	if err != nil {
		return nil, fmt.Errorf("parity: load manifest: %w", err)
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("parity: parse manifest: %w", err)
	}
	return &m, nil
}
