package host

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/internal/core"
)

// freePort grabs an unused TCP port and returns it, closing the listener so the
// adapter under test can bind it.
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return port
}

// serveAndGetHealth runs the adapter in the background against the REAL core
// handler (nothing mocked at the seam under test) and probes /health.
func serveAndGetHealth(t *testing.T, a Adapter, addr string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- a.Serve(ctx, core.NewHandler(core.Config{})) }()

	url := "http://" + addr + "/health"
	var resp *http.Response
	var err error
	// Poll until the server is up (bounded).
	for i := 0; i < 50; i++ {
		resp, err = http.Get(url)
		if err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("server never came up on %s: %v", addr, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("health status = %d, want 200", resp.StatusCode)
	}

	// Graceful shutdown on ctx cancel.
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve returned error on shutdown: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not return after ctx cancel (graceful shutdown failed)")
	}
}

func TestLocalAdapterServesCore(t *testing.T) {
	port := freePort(t)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	serveAndGetHealth(t, LocalAdapter{Addr: addr}, addr)
}

func TestAzureAdapterServesCoreOnInjectedPort(t *testing.T) {
	port := freePort(t)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	// The Azure host injects the port via this env var; simulate that.
	t.Setenv(AzureFuncPortEnv, fmt.Sprintf("%d", port))
	// Bind explicitly to loopback for the test by relying on serveHTTP(":port")?
	// AzureFuncAdapter binds ":"+port (all interfaces); probe via loopback.
	_ = addr
	serveAndGetHealth(t, AzureFuncAdapter{}, fmt.Sprintf("127.0.0.1:%d", port))
}

func TestAzureAdapterErrorsWithoutPort(t *testing.T) {
	// Ensure the env var is unset for this test.
	t.Setenv(AzureFuncPortEnv, "")
	err := AzureFuncAdapter{}.Serve(context.Background(), core.NewHandler(core.Config{}))
	if err == nil {
		t.Fatal("expected error when FUNCTIONS_CUSTOMHANDLER_PORT is unset")
	}
}

func TestSelect(t *testing.T) {
	t.Run("local when no azure env", func(t *testing.T) {
		t.Setenv(AzureFuncPortEnv, "")
		if got := Select(":9999"); got.Name() != "local" {
			t.Fatalf("Select = %q, want local", got.Name())
		}
	})
	t.Run("azure when env present", func(t *testing.T) {
		t.Setenv(AzureFuncPortEnv, "12345")
		if got := Select(":9999"); got.Name() != "azure-functions-fc1" {
			t.Fatalf("Select = %q, want azure-functions-fc1", got.Name())
		}
	})
}
