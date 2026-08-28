package metertest

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/data/aztables"
)

// AzuriteImage is the container image the auto-provisioner runs when no external Table Storage
// DSN is supplied. It is the same emulator the meter's Table Storage lane uses.
const AzuriteImage = "mcr.microsoft.com/azure-storage/azurite:latest"

// azuriteWellKnownKey is Azurite's fixed devstoreaccount1 account key (published, non-secret —
// it is the emulator's documented default, identical on every Azurite instance).
const azuriteWellKnownKey = "Eby8vdM02xNOcqFlqUwJPLlmEtlCDXJ1OUzFT50uSRZ6IFsuFq2UVErCz4I6tq/K1SZFPTOtr/KBHBeksoGMGw=="

// RequireTableStorage returns an Azure Storage connection string to a REAL, reachable Table
// Storage service (Azurite or real Azure) for durability testing, and registers its teardown on
// t.Cleanup. It is the Table Storage sibling of RequirePostgres. Resolution order:
//
//  1. METERLIB_TEST_TABLESTORAGE_DSN — an operator-supplied endpoint (a CI Azurite service, a
//     real Azure Storage account). Used verbatim; nothing is torn down.
//  2. Otherwise, if `docker` is on PATH, it starts a throwaway AzuriteImage container on a random
//     host port (Table service only, bound to 0.0.0.0 inside the container), waits until an
//     aztables client can reach it, returns its connection string, and force-removes the
//     container on cleanup.
//
// If neither is available the test is skipped with an explicit message naming exactly what is
// needed — the one allowed skip (the backend genuinely requires an external service that cannot
// be conjured), loud, not silent. The returned service is EMPTY (fresh account); the descstore
// backend provisions its ProviderDescriptors table on Open. Nothing is mocked at the store
// boundary — every call is a real HTTPS round-trip to Azurite's Table service.
func RequireTableStorage(t testing.TB) string {
	t.Helper()

	if dsn := strings.TrimSpace(os.Getenv("METERLIB_TEST_TABLESTORAGE_DSN")); dsn != "" {
		waitForTableStorage(t, dsn, 30*time.Second)
		return dsn
	}

	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("metertest: no Table Storage available — set METERLIB_TEST_TABLESTORAGE_DSN to a " +
			"reachable Azure Table Storage / Azurite endpoint, or install docker so a throwaway " +
			AzuriteImage + " container can be started")
	}

	name := "freerouter-azuritetest-" + randToken()
	// Table service only, bound to 0.0.0.0 inside the container so the mapped host port is
	// reachable; --skipApiVersionCheck avoids SDK/emulator version-skew rejections. The container
	// port 10002 is pinned and docker assigns a host port we read back with `docker port`.
	runCmd := exec.Command("docker", "run", "-d", "--rm",
		"--name", name,
		"-p", "127.0.0.1::10002",
		AzuriteImage,
		"azurite-table", "--tableHost", "0.0.0.0", "--tablePort", "10002", "--skipApiVersionCheck",
	)
	out, err := runCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("metertest: docker run azurite: %v\n%s", err, out)
	}
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", name).Run()
	})

	hostPort := dockerHostPortFor(t, name, "10002/tcp")
	dsn := fmt.Sprintf(
		"DefaultEndpointsProtocol=http;AccountName=devstoreaccount1;AccountKey=%s;"+
			"TableEndpoint=http://127.0.0.1:%s/devstoreaccount1;",
		azuriteWellKnownKey, hostPort)
	waitForTableStorage(t, dsn, 60*time.Second)
	return dsn
}

// dockerHostPortFor reads the host port docker mapped to the container's containerPort (e.g.
// "10002/tcp"). Shared with the Postgres provisioner's pattern; kept here to avoid coupling.
func dockerHostPortFor(t testing.TB, name, containerPort string) string {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		out, err := exec.Command("docker", "port", name, containerPort).CombinedOutput()
		if err == nil {
			line := strings.TrimSpace(strings.SplitN(strings.TrimSpace(string(out)), "\n", 2)[0])
			if i := strings.LastIndex(line, ":"); i >= 0 && i+1 < len(line) {
				return line[i+1:]
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("metertest: could not read docker host port for %s %s: %v\n%s", name, containerPort, err, out)
		}
		time.Sleep(300 * time.Millisecond)
	}
}

// waitForTableStorage blocks until an aztables service client can reach dsn (proven by a
// CreateTable of a throwaway probe table, which exercises exactly the auth + HTTP path the store
// uses), or the deadline passes.
func waitForTableStorage(t testing.TB, dsn string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	probe := "MetertestProbe" + randToken() // table names must be alnum, letter-first; "M…" + hex satisfies both
	for time.Now().Before(deadline) {
		svc, err := aztables.NewServiceClientFromConnectionString(dsn, nil)
		if err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_, cerr := svc.CreateTable(ctx, probe, nil)
			cancel()
			if cerr == nil || strings.Contains(cerr.Error(), "TableAlreadyExists") {
				return
			}
			lastErr = cerr
		} else {
			lastErr = err
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("metertest: Table Storage at %s not ready within %s: %v", dsn, timeout, lastErr)
}
