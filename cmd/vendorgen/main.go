package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/onboardsvc"
)

// bundle pairs one provider's assembly outcome with the registry entry that produced
// it (needed by -post mode to know which key_env to read the vendor's secret from).
type bundle struct {
	slug  string
	entry RegistryEntry
	onb   adapter.Onboarding
	err   error
}

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	fs := flag.NewFlagSet("vendorgen", flag.ContinueOnError)
	providersPath := fs.String("providers", "test/oracle/openrouter/providers.json", "path to the OpenRouter providers.json fixture")
	modelsPath := fs.String("models", "test/oracle/openrouter/models.json", "path to the OpenRouter models.json fixture")
	registryPath := fs.String("registry", "test/oracle/openrouter/vendors.registry.json", "path to the curated vendors.registry.json")
	outDir := fs.String("out", "vendorgen-out", "directory to write assembled descriptor bundles as <dir>/<slug>.json (default mode)")
	postBase := fs.String("post", "", "base URL of a running freerouter instance; POST each bundle to its descriptor-accept endpoint instead of writing files")
	secretFlag := fs.String("secret", "", "fallback secret for -post mode, used only when a vendor's own key_env is unset in the environment")
	only := fs.String("only", "", "comma-separated vendor slugs to restrict assembly to (default: every curated registry vendor)")
	timeout := fs.Duration("timeout", 30*time.Second, "HTTP timeout for -post mode requests")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	providers, err := loadProviders(*providersPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	models, err := loadModels(*modelsPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	registry, err := loadRegistry(*registryPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	modelsByAuthor := indexByAuthor(models)

	onlySet := parseOnly(*only)

	bundles := assembleAll(providers, registry, modelsByAuthor, onlySet)
	if len(bundles) == 0 {
		fmt.Fprintf(os.Stderr, "vendorgen: nothing to assemble — registry has %d curated vendor(s), providers.json has %d record(s), -only=%q matched none\n",
			len(registry.Vendors), len(providers), *only)
		return 1
	}

	if *postBase != "" {
		return runPost(context.Background(), strings.TrimRight(*postBase, "/"), *secretFlag, *timeout, bundles)
	}
	return runWrite(*outDir, bundles)
}

func parseOnly(s string) map[string]bool {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	out := map[string]bool{}
	for _, slug := range strings.Split(s, ",") {
		slug = strings.TrimSpace(slug)
		if slug != "" {
			out[slug] = true
		}
	}
	return out
}

// assembleAll assembles one bundle per provider record that BOTH has a providers.json
// record AND a curated vendors.registry.json entry — a provider absent from the
// registry is the deliberate "residue" left for a later curation PR or the Claude
// generator fallback (docs/design/vendor-onboarding-automation.md §Pipeline), not an
// error here.
func assembleAll(providers []ProviderRecord, registry Registry, modelsByAuthor map[string][]adapter.Model, only map[string]bool) []bundle {
	var out []bundle
	for _, p := range providers {
		if only != nil && !only[p.Slug] {
			continue
		}
		entry, ok := registry.Vendors[p.Slug]
		if !ok {
			continue
		}
		merged := mergeEntry(entry, registry.Default)
		onb, err := assemble(p, merged, modelsByAuthor)
		out = append(out, bundle{slug: p.Slug, entry: merged, onb: onb, err: err})
	}
	return out
}

// runWrite is the default emit mode: one reviewable <outDir>/<slug>.json per
// successfully assembled bundle. A per-vendor assembly error is reported to stderr and
// counted, but does not stop the run — every other vendor still gets written.
func runWrite(outDir string, bundles []bundle) int {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "vendorgen: create output dir %s: %v\n", outDir, err)
		return 1
	}
	failures := 0
	for _, b := range bundles {
		if b.err != nil {
			fmt.Fprintf(os.Stderr, "vendorgen: %s: SKIPPED — %v\n", b.slug, b.err)
			failures++
			continue
		}
		raw, err := json.MarshalIndent(b.onb, "", "  ")
		if err != nil {
			fmt.Fprintf(os.Stderr, "vendorgen: %s: marshal: %v\n", b.slug, err)
			failures++
			continue
		}
		path := filepath.Join(outDir, b.slug+".json")
		if err := os.WriteFile(path, raw, 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "vendorgen: %s: write %s: %v\n", b.slug, path, err)
			failures++
			continue
		}
		fmt.Printf("vendorgen: %s: wrote %s (%d models)\n", b.slug, path, len(b.onb.Models))
	}
	fmt.Printf("vendorgen: %d assembled, %d failed, out=%s\n", len(bundles)-failures, failures, outDir)
	if failures > 0 {
		return 1
	}
	return 0
}

// runPost POSTs each successfully assembled bundle to a running instance's
// descriptor-accept endpoint (freerouter-2d6, internal/onboardsvc/descriptor.go). The
// vendor's operator key is read from its own key_env in the CURRENT environment — never
// invented, never shared across vendors — so the server-side live Probe + seam-metering
// proof can run; a vendor whose key_env is unset (and no -secret fallback given) is
// skipped and logged rather than sent with an empty/fake secret.
func runPost(ctx context.Context, baseURL, secretFallback string, timeout time.Duration, bundles []bundle) int {
	client := &http.Client{Timeout: timeout}
	endpoint := baseURL + "/api/v1/providers/onboard/descriptor"
	failures := 0
	for _, b := range bundles {
		if b.err != nil {
			fmt.Printf("vendorgen: %-24s SKIPPED  assemble: %v\n", b.slug, b.err)
			failures++
			continue
		}
		secret := os.Getenv(b.onb.Provider.Auth.KeyEnv)
		if secret == "" {
			secret = secretFallback
		}
		if secret == "" {
			fmt.Printf("vendorgen: %-24s SKIPPED  no secret — set %s (or pass -secret)\n", b.slug, b.onb.Provider.Auth.KeyEnv)
			failures++
			continue
		}
		raw, err := json.Marshal(b.onb)
		if err != nil {
			fmt.Printf("vendorgen: %-24s SKIPPED  marshal: %v\n", b.slug, err)
			failures++
			continue
		}
		sub := onboardsvc.DescriptorSubmission{Descriptor: json.RawMessage(raw), Secret: secret}
		body, err := json.Marshal(sub)
		if err != nil {
			fmt.Printf("vendorgen: %-24s SKIPPED  marshal submission: %v\n", b.slug, err)
			failures++
			continue
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			fmt.Printf("vendorgen: %-24s FAILED   build request: %v\n", b.slug, err)
			failures++
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			fmt.Printf("vendorgen: %-24s FAILED   %v\n", b.slug, err)
			failures++
			continue
		}
		var out onboardsvc.OnboardResponse
		respBody, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err := json.Unmarshal(respBody, &out); err != nil {
			fmt.Printf("vendorgen: %-24s FAILED   status=%d unparseable response: %s\n", b.slug, resp.StatusCode, string(respBody))
			failures++
			continue
		}
		if out.OK {
			fmt.Printf("vendorgen: %-24s OK       stage=%s models=%d chat_ok=%v stream_ok=%v relayed_usage=%v\n",
				b.slug, out.Stage, len(out.Models), out.ChatOK, out.StreamOK, out.RelayedUsage)
		} else {
			fmt.Printf("vendorgen: %-24s REJECTED stage=%s reason=%s\n", b.slug, out.Stage, out.Reason)
			failures++
		}
	}
	fmt.Printf("vendorgen: post to %s: %d ok, %d failed/skipped\n", endpoint, len(bundles)-failures, failures)
	if failures > 0 {
		return 1
	}
	return 0
}
