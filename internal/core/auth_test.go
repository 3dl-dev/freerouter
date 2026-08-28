package core_test

// Ground-source integration test for the web-app foundation (freerouter-4bf):
// real sign-in with a seeded tenant key -> the gateway resolves it through the
// in-repo meter (metering.NewInMemoryDev — a real in-process meter, NOTHING
// mocked at the auth boundary) -> an authenticated route -> an open SSE stream that
// carries the tenant context end-to-end. Asserts C-1 (valid key resolves to a
// tenant, no freerouter key store) and C-2 (invalid/missing key rejected by the
// linked resolver, not a local table).

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/core"
)

// validKey is a well-formed freerouter API key (fr-sk- + 32 hex chars) minted onto a
// real nested tenant below.
const validKey = "fr-sk-0123456789abcdef0123456789abcdef"

// bootMeter boots the in-repo metering core IN-PROCESS over a REAL, DURABLE SQLite backend
// (freerouter-80f) and seeds a 2-deep tenant tree (op-root billing terminus -> team-a ->
// dev-1); dev-1 holds validKey. Returned as the concrete linked runtime so the gateway
// resolves real tenants — no external service, nothing mocked at the auth boundary.
func bootMeter(t *testing.T) *metering.Runtime {
	t.Helper()
	ctx := context.Background()
	d, err := metering.Open(metering.RuntimeConfig{Backend: metering.BackendSQLite, DSN: filepath.Join(t.TempDir(), "meter.db")})
	if err != nil {
		t.Fatalf("open sqlite runtime: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if err := d.SeedBillingRoot(ctx, "op-root", "sandbox", 0, 5_000_000); err != nil {
		t.Fatalf("seed root: %v", err)
	}
	if err := d.SeedChild(ctx, "team-a", "op-root"); err != nil {
		t.Fatalf("seed team-a: %v", err)
	}
	if err := d.SeedChild(ctx, "dev-1", "team-a"); err != nil {
		t.Fatalf("seed dev-1: %v", err)
	}
	if err := d.MintKey(ctx, validKey, "dev-1", "team-a", metering.RoleTenant, 0, 0); err != nil {
		t.Fatalf("mint key: %v", err)
	}
	return d
}

// newServer builds the gateway with the linked meter wired and serves it over a real
// HTTP listener, so tests exercise a genuine request/response (and streaming) path.
func newServer(t *testing.T) *httptest.Server {
	t.Helper()
	d := bootMeter(t)
	srv := httptest.NewServer(core.NewHandler(core.Config{Meter: d.Meter}))
	t.Cleanup(srv.Close)
	return srv
}

func get(t *testing.T, srv *httptest.Server, path, bearer string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, srv.URL+path, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	return resp
}

// TestSessionRouteResolvesTenantViaLinkedMeter — a real login: a valid Bearer key on
// the authenticated identity route resolves, through the linked meter, to the exact
// nested tenant node. freerouter stored no key to do it (C-1).
func TestSessionRouteResolvesTenantViaLinkedMeter(t *testing.T) {
	srv := newServer(t)
	resp := get(t, srv, "/api/v1/session", validKey)
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var id core.SessionIdentity
	if err := json.NewDecoder(resp.Body).Decode(&id); err != nil {
		t.Fatalf("decode identity: %v", err)
	}
	if !id.Authenticated || id.AccountID != "dev-1" || id.ParentAccountID != "team-a" {
		t.Fatalf("identity = %+v, want authenticated dev-1/team-a", id)
	}
}

// TestSessionRouteRejectsMissingAndInvalidKey — the linked resolver adjudicates auth;
// a missing header is a local 401 (no key to resolve) and an unknown key is a
// 401 from the linked resolver, not a freerouter-local table (C-2).
func TestSessionRouteRejectsMissingAndInvalidKey(t *testing.T) {
	srv := newServer(t)

	t.Run("missing", func(t *testing.T) {
		resp := get(t, srv, "/api/v1/session", "")
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", resp.StatusCode)
		}
	})

	t.Run("unknown key", func(t *testing.T) {
		resp := get(t, srv, "/api/v1/session", "fr-sk-ffffffffffffffffffffffffffffffff")
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401 (linked resolver rejection)", resp.StatusCode)
		}
	})
}

// TestTenantStreamCarriesTenantContext is the DoD end-to-end: real key -> gateway
// resolves it via the linked meter -> authenticated route -> open SSE stream whose
// frames carry the resolved tenant context, terminated by [DONE].
func TestTenantStreamCarriesTenantContext(t *testing.T) {
	srv := newServer(t)
	resp := get(t, srv, "/api/v1/session/stream", validKey)
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type = %q, want text/event-stream", ct)
	}
	if ab := resp.Header.Get("X-Accel-Buffering"); ab != "no" {
		t.Fatalf("X-Accel-Buffering = %q, want no (proxy buffering defeated)", ab)
	}

	frames, sawDone := readSSE(t, resp.Body)
	if !sawDone {
		t.Fatalf("stream did not terminate with [DONE]")
	}
	if len(frames) == 0 {
		t.Fatalf("no data frames received")
	}
	// Every tenant-context frame carries the resolved tenant identity end-to-end.
	for i, raw := range frames {
		var ev struct {
			Object          string `json:"object"`
			AccountID       string `json:"account_id"`
			ParentAccountID string `json:"parent_account_id"`
		}
		if err := json.Unmarshal([]byte(raw), &ev); err != nil {
			t.Fatalf("frame %d not JSON: %v (%q)", i, err, raw)
		}
		if ev.Object != "freerouter.session" || ev.AccountID != "dev-1" || ev.ParentAccountID != "team-a" {
			t.Fatalf("frame %d = %+v, want freerouter.session for dev-1/team-a", i, ev)
		}
	}
}

// TestTenantStreamRequiresAuth — the streaming route is gated by the same stateless
// middleware: an unauthenticated request is rejected 401 and no stream is opened.
func TestTenantStreamRequiresAuth(t *testing.T) {
	srv := newServer(t)
	resp := get(t, srv, "/api/v1/session/stream", "")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content-type = %q, want NOT a stream (no stream opened for unauthed request)", ct)
	}
}

// TestFoundationRoutesAbsentWithoutMeter — the portable skeleton is unchanged when no
// meter is wired: the authenticated routes simply are not registered, so existing
// host/core handlers stay meter-free.
func TestFoundationRoutesAbsentWithoutMeter(t *testing.T) {
	srv := httptest.NewServer(core.NewHandler(core.Config{}))
	t.Cleanup(srv.Close)
	resp := get(t, srv, "/api/v1/session", validKey)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (route absent without a wired meter)", resp.StatusCode)
	}
}

// readSSE reads `data:` payloads until [DONE] or EOF.
func readSSE(t *testing.T, r io.Reader) (frames []string, sawDone bool) {
	t.Helper()
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		if payload == "[DONE]" {
			sawDone = true
			break
		}
		frames = append(frames, payload)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("read SSE: %v", err)
	}
	return frames, sawDone
}
