// Command oraclecapture captures OpenRouter's PUBLIC surface as versioned golden
// fixtures for the parity-verification harness (internal/parity). OpenRouter is the
// ORACLE: freerouter proves parity by comparing against the oracle's own CAPTURED
// behavior, never against hand-written expected values. This tool is how that captured
// truth is (re-)obtained.
//
// It fetches, verifies as JSON, and writes under test/oracle/openrouter/:
//
//	models.json   GET https://openrouter.ai/api/v1/models   — the full public model
//	              list (hundreds of models, each the rich oracle model object: id,
//	              name, created, description, context_length, architecture, pricing,
//	              top_provider, per_request_limits, supported_parameters, …).
//	openapi.json  GET https://openrouter.ai/openapi.json     — the documented request/
//	              response SCHEMAS (ChatRequest, ChatResult, ChatStreamChunk,
//	              ModelsListResponse, …). This is the capturable oracle for the chat/
//	              completions wire shape, which cannot be live-captured without a key.
//	manifest.json a per-fixture record: source URL, captured-at, sha256, byte size,
//	              and a `status` of "verified" (fetched) or "unverified" (could not be
//	              sourced this run — never fabricated).
//
// DEEP capture — real chat/completions RESPONSE bodies (actual routing behavior) —
// needs a real OpenRouter key (spend) and is a LATER increment; it is recorded here as
// an `unverified` manifest entry pointing at openapi.json for the documented schema.
//
// Re-run on demand:  make oracle-capture   (or: go run ./cmd/oraclecapture).
// The committed fixtures are the fallback snapshot when the sandbox blocks outbound
// HTTPS (a clear message is printed and the exit code is non-zero, but existing
// fixtures are left intact).
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// fixtureSpec is one oracle surface to capture.
type fixtureSpec struct {
	File        string
	URL         string
	Description string
}

// specs is the set of PUBLIC (keyless) oracle surfaces captured in Wave 0.
var specs = []fixtureSpec{
	{
		File:        "models.json",
		URL:         "https://openrouter.ai/api/v1/models",
		Description: "OpenRouter public model catalog — the full model list with each rich oracle model object (architecture/pricing/top_provider/...). Primary golden fixture for /models object-shape parity.",
	},
	{
		File:        "openapi.json",
		URL:         "https://openrouter.ai/openapi.json",
		Description: "OpenRouter documented OpenAPI 3.1 spec — the request/response SCHEMAS (ChatRequest, ChatResult, ChatStreamChunk, ModelsListResponse, ...). Oracle for chat/completions wire-shape parity (live chat capture needs a key; see the unverified entry).",
	},
	{
		File: "providers.json",
		URL:  "https://openrouter.ai/api/v1/providers",
		Description: "OpenRouter public provider directory — one object per provider with name, slug, " +
			"privacy_policy_url, terms_of_service_url, status_page_url, headquarters (country code) and " +
			"datacenters (country codes). The oracle for the DATA-POLICY dimensions OpenRouter publishes " +
			"per provider: data-REGION (headquarters/datacenters) and the policy-doc URLs (feed " +
			"DataPolicy.Regions / DataPolicy.TosURL). NOTE — this public surface does NOT carry structured " +
			"retention / trains-on-prompts / ZDR flags; those live only in the linked policy documents and " +
			"OpenRouter's internal curated dataset (see the unverified entry). data_collection:deny / zdr " +
			"routing conformance is proven in internal/parity/providers_policy_parity_test.go.",
	},
}

// endpointModels is the set of representative MULTI-PROVIDER models whose per-endpoint oracle
// data is captured for the routing-engine parity harness (openrouter-parity epic #1 outcome G,
// internal/parity routing conformance). Each is fetched from
//
//	GET https://openrouter.ai/api/v1/models/:author/:slug/endpoints
//
// which returns, per provider endpoint serving the model: provider name + tag, pricing,
// context_length, quantization, supported_parameters, and (where present) uptime/throughput/
// latency. Chosen across model families (llama/deepseek/qwen/mistral), each served by SEVERAL
// providers so the resolver's ordering/filtering can be proven against real, varied provider
// facets — the captured fixture IS the truth (no hand-written expected orderings). Written under
// endpoints/<author>__<slug>.json. Add a model here + re-run to widen coverage.
var endpointModels = []string{
	"meta-llama/llama-3.3-70b-instruct",
	"deepseek/deepseek-chat-v3-0324",
	"qwen/qwen-2.5-72b-instruct",
	"mistralai/mistral-nemo",
}

// unverified records a surface that is NOT publicly capturable this increment, so the
// manifest is honest about what is (and is not) oracle-sourced. Nothing is fabricated.
var unverified = []manifestEntry{
	{
		File:      "(chat/completions live responses)",
		SourceURL: "POST https://openrouter.ai/api/v1/chat/completions",
		Status:    "unverified",
		Reason:    "Deep capture of real chat/completions RESPONSE bodies (actual routing/streaming behavior) requires a real OpenRouter API key (spend). Deferred to a later increment. The DOCUMENTED request/response schema for this surface is captured in openapi.json (ChatRequest/ChatResult/ChatStreamChunk).",
	},
	{
		File:      "(per-provider retention / trains-on-prompts / ZDR flags)",
		SourceURL: "https://openrouter.ai/api/v1/providers",
		Status:    "unverified",
		Reason:    "OpenRouter's public /providers surface (captured verified as providers.json) carries only the data-REGION (headquarters/datacenters) and policy-doc URLs (privacy_policy_url/terms_of_service_url) per provider — it does NOT expose structured per-provider retention, trains-on-prompts, or ZDR flags. Those values live only inside the linked policy/ToS documents and OpenRouter's internal curated data-policy dataset, neither of which is a public JSON API. So the deny/zdr filter's per-endpoint retention/training VALUES cannot be oracle-DERIVED from public capture without fabrication (forbidden). freerouter's data_collection:deny / zdr filter is instead proven against (a) the oracle-documented request-side ProviderPreferences semantics (openapi.json) and (b) the real onboarded vendors' declared DataPolicy, both in internal/parity/providers_policy_parity_test.go; retention/training stay vendor-declared (conservative: unknown retention is excluded by zdr, non-training is kept by deny) until a real source is captured.",
	},
}

// manifestEntry is one line of the capture manifest.
type manifestEntry struct {
	File        string `json:"file"`
	SourceURL   string `json:"source_url"`
	Description string `json:"description,omitempty"`
	CapturedAt  string `json:"captured_at,omitempty"`
	SHA256      string `json:"sha256,omitempty"`
	Bytes       int    `json:"bytes,omitempty"`
	Status      string `json:"status"` // "verified" | "unverified"
	Reason      string `json:"reason,omitempty"`
}

// manifest is the top-level manifest.json shape.
type manifest struct {
	CapturedAt string          `json:"captured_at"`
	Source     string          `json:"source"`
	Note       string          `json:"note"`
	Fixtures   []manifestEntry `json:"fixtures"`
}

func main() {
	out := flag.String("out", filepath.Join("test", "oracle", "openrouter"), "output directory for captured fixtures")
	timeout := flag.Duration("timeout", 60*time.Second, "per-request HTTP timeout")
	flag.Parse()

	if err := os.MkdirAll(*out, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "oraclecapture: mkdir %s: %v\n", *out, err)
		os.Exit(2)
	}

	client := &http.Client{Timeout: *timeout}
	now := time.Now().UTC().Format(time.RFC3339)

	entries := make([]manifestEntry, 0, len(specs)+len(unverified))
	failed := 0
	for _, s := range specs {
		raw, err := fetch(client, s.URL)
		if err != nil {
			fmt.Fprintf(os.Stderr, "oraclecapture: CAPTURE FAILED for %s (%s): %v\n", s.File, s.URL, err)
			fmt.Fprintf(os.Stderr, "               keeping any existing committed fixture as the fallback snapshot.\n")
			failed++
			continue
		}
		dst := filepath.Join(*out, s.File)
		if err := os.WriteFile(dst, raw, 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "oraclecapture: write %s: %v\n", dst, err)
			os.Exit(2)
		}
		sum := sha256.Sum256(raw)
		entries = append(entries, manifestEntry{
			File:        s.File,
			SourceURL:   s.URL,
			Description: s.Description,
			CapturedAt:  now,
			SHA256:      hex.EncodeToString(sum[:]),
			Bytes:       len(raw),
			Status:      "verified",
		})
		fmt.Printf("oraclecapture: captured %-14s %8d bytes  sha256=%s\n", s.File, len(raw), hex.EncodeToString(sum[:])[:16])
	}

	// Per-model endpoints capture (routing-engine parity, outcome G). Each model's
	// /endpoints surface is written under endpoints/<author>__<slug>.json. A fetch that
	// 404s or is network-blocked is recorded as an `unverified` manifest entry (never
	// fabricated); any previously committed fixture is left intact as the fallback snapshot.
	epDir := filepath.Join(*out, "endpoints")
	if err := os.MkdirAll(epDir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "oraclecapture: mkdir %s: %v\n", epDir, err)
		os.Exit(2)
	}
	for _, model := range endpointModels {
		url := "https://openrouter.ai/api/v1/models/" + model + "/endpoints"
		file := filepath.Join("endpoints", strings.ReplaceAll(model, "/", "__")+".json")
		raw, err := fetch(client, url)
		if err != nil {
			fmt.Fprintf(os.Stderr, "oraclecapture: ENDPOINTS CAPTURE FAILED for %s (%s): %v\n", model, url, err)
			fmt.Fprintf(os.Stderr, "               recording it UNVERIFIED; any existing committed fixture is kept as the fallback.\n")
			entries = append(entries, manifestEntry{
				File:        file,
				SourceURL:   url,
				Description: "Per-provider endpoint facets for " + model + " (provider/tag, pricing, context, quantization, supported_parameters, uptime/throughput). Routing-engine parity oracle (epic #1 outcome G).",
				Status:      "unverified",
				Reason:      "Could not source this run (404 or network-blocked): " + err.Error() + ". Not fabricated; re-run `make oracle-capture` with outbound HTTPS to openrouter.ai.",
			})
			failed++
			continue
		}
		dst := filepath.Join(*out, file)
		if err := os.WriteFile(dst, raw, 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "oraclecapture: write %s: %v\n", dst, err)
			os.Exit(2)
		}
		sum := sha256.Sum256(raw)
		entries = append(entries, manifestEntry{
			File:        file,
			SourceURL:   url,
			Description: "Per-provider endpoint facets for " + model + " (provider/tag, pricing, context, quantization, supported_parameters, uptime/throughput). Routing-engine parity oracle (epic #1 outcome G) — the resolver's ordering/filtering is proven against these real endpoints.",
			CapturedAt:  now,
			SHA256:      hex.EncodeToString(sum[:]),
			Bytes:       len(raw),
			Status:      "verified",
		})
		fmt.Printf("oraclecapture: captured %-52s %7d bytes  sha256=%s\n", file, len(raw), hex.EncodeToString(sum[:])[:16])
	}

	entries = append(entries, unverified...)

	m := manifest{
		CapturedAt: now,
		Source:     "OpenRouter public API (openrouter.ai) — the parity oracle",
		Note:       "Captured PUBLIC (keyless) OpenRouter surface for freerouter's oracle-derived parity harness (internal/parity). The comparison loads these fixtures as the source of truth; freerouter's conformance is asserted against them, never against hand-written expected values. Re-capture: make oracle-capture.",
		Fixtures:   entries,
	}
	mb, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		fmt.Fprintf(os.Stderr, "oraclecapture: marshal manifest: %v\n", err)
		os.Exit(2)
	}
	mb = append(mb, '\n')
	if err := os.WriteFile(filepath.Join(*out, "manifest.json"), mb, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "oraclecapture: write manifest: %v\n", err)
		os.Exit(2)
	}

	if failed > 0 {
		fmt.Fprintf(os.Stderr, "\noraclecapture: %d/%d live captures failed (see above). Existing committed fixtures remain the fallback snapshot.\n", failed, len(specs))
		os.Exit(1)
	}
	fmt.Printf("oraclecapture: OK — %d public + %d endpoints fixtures + manifest written to %s\n", len(specs), len(endpointModels), *out)
}

// fetch GETs url and returns the body, verifying it is a 2xx and parses as JSON (so a
// captured fixture is never a truncated / error page masquerading as golden data).
func fetch(client *http.Client, url string) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	// A descriptive UA; some CDNs reject empty/unknown-bot UAs.
	req.Header.Set("User-Agent", "freerouter-oraclecapture/1.0 (+parity-harness)")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d (%d bytes)", resp.StatusCode, len(body))
	}
	if !json.Valid(body) {
		return nil, fmt.Errorf("response is not valid JSON (%d bytes)", len(body))
	}
	return body, nil
}
