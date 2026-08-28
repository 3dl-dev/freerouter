// Command freerouter is the gateway binary. It is intentionally tiny: it loads a Config
// (durable backend + DSN, listen address, catalog source), builds the REAL metered gateway
// via package gateway, and hands the handler to a host adapter (package host). All product
// behavior lives in core; all boot wiring lives in gateway; all host binding lives in host.
// main() itself knows nothing host-specific beyond an optional --version and the config.
//
// The gateway it serves is REAL, not the wire-shape stub: package gateway opens the in-repo
// metering seam over a DURABLE, config-selected backend (SQLite by default — the
// in-memory backend is a test fixture, never shipped), assembles the provider catalog, and
// serves the metered handler + signup + usage routes. Product code reimplements no metering.
package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/3dl-dev/freerouter/internal/gateway"
	"github.com/3dl-dev/freerouter/internal/host"
	"github.com/3dl-dev/freerouter/internal/version"
	"github.com/3dl-dev/freerouter/internal/webui"
)

// defaultDistDir is where the Dockerfile's node build stage stages the built SPA
// (web/dist, copied to /web in the runtime image) — see Dockerfile and
// FREEROUTER_DIST_DIR below.
const defaultDistDir = "/web"

func main() {
	var (
		addr        = flag.String("addr", "", "TCP listen address override (else FREEROUTER_LISTEN_ADDR / PORT_ADDR / :8080)")
		showVersion = flag.Bool("version", false, "print version and exit")
	)
	flag.Parse()

	if *showVersion {
		fmt.Printf("%s %s\n", version.Name, version.Version())
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	cfg, err := gateway.LoadConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "freerouter: config: %v\n", err)
		os.Exit(1)
	}
	if *addr != "" {
		cfg.ListenAddr = *addr
	}

	// Build the REAL metered gateway over the durable backend. This is the same
	// construction path the integration test drives, so a real boot is a real gateway.
	gw, err := gateway.Build(ctx, cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "freerouter: build: %v\n", err)
		os.Exit(1)
	}
	defer gw.Close()

	// Serve the built SPA single-origin alongside the API, exactly as cmd/e2egateway does
	// for the browser e2e harness (freerouter-04a) — the prod binary otherwise has no
	// marketplace UI. FREEROUTER_DIST_DIR points at the SPA's vite build output; the
	// Dockerfile's node build stage stages it at the default, /web. An absent/empty dist
	// dir is not an error: the binary degrades clean to API-only, which is what every
	// non-Docker `go run`/binary invocation gets today.
	handler := resolveHandler(gw.Handler, distDir())

	// The adapter is chosen from the environment: Azure Functions FC1 when the custom-handler
	// port is injected, otherwise the local/container server. The core handler is identical
	// either way — boot stays host-agnostic.
	adapter := host.Select(gw.Addr)
	if err := adapter.Serve(ctx, handler); err != nil {
		fmt.Fprintf(os.Stderr, "freerouter: %v\n", err)
		os.Exit(1)
	}
}

// distDir resolves the SPA bundle directory host-agnostically. FREEROUTER_DIST_DIR wins;
// a RELATIVE override resolves against the executable's own directory, so a bundle packaged
// next to the binary — the Azure Functions FC1 zip layout (freerouter + dist/) — is found no
// matter the process CWD. With no override it prefers the container stage path (/web, where
// the Dockerfile copies web/dist) and falls back to `<executable-dir>/dist` (the Functions
// package layout). Returns the first candidate that actually holds a bundle, else the primary
// (so resolveHandler logs a truthful API-only line).
func distDir() string {
	exeDir := ""
	if exe, err := os.Executable(); err == nil {
		exeDir = filepath.Dir(exe)
	}
	if v := os.Getenv("FREEROUTER_DIST_DIR"); v != "" {
		if !filepath.IsAbs(v) && exeDir != "" {
			v = filepath.Join(exeDir, v)
		}
		return v
	}
	candidates := []string{defaultDistDir}
	if exeDir != "" {
		candidates = append(candidates, filepath.Join(exeDir, "dist"))
	}
	for _, c := range candidates {
		if webui.HasDist(c) {
			return c
		}
	}
	return defaultDistDir
}

// resolveHandler wraps api with webui.Composite when distDir looks like a built SPA
// bundle (distDir/index.html exists); otherwise it serves api unwrapped and logs one line
// so the API-only degrade is visible, not silent.
func resolveHandler(api http.Handler, dir string) http.Handler {
	if webui.HasDist(dir) {
		fmt.Printf("freerouter: serving SPA from %s\n", dir)
		return webui.Composite(api, dir)
	}
	fmt.Printf("freerouter: no SPA bundle at %s (FREEROUTER_DIST_DIR) — serving API only\n", dir)
	return api
}
