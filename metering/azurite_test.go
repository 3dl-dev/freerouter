package metering_test

// Self-contained Azurite bring-up for the metering library's Table Storage backend
// proofs. It mirrors the pattern the repo already uses in internal/metertest
// (RequireTableStorage) but depends ONLY on the standard library and aztables, so the
// metering library's own tests stay independent of the freerouter tree — the same
// extraction hygiene the library itself observes. Nothing is mocked at the store
// boundary: every call is a real HTTPS round-trip to a real Table service.
//
// Resolution order, identical to metertest:
//  1. METERLIB_TEST_TABLESTORAGE_DSN — an operator-supplied Azurite / real Azure endpoint.
//  2. Otherwise, if docker is on PATH, a throwaway Azurite container on a random host port.
// If neither is available the test is SKIPPED with an explicit message (the one allowed
// skip — a backend that genuinely needs an external service that cannot be conjured).

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/data/aztables"
)

const azuriteImage = "mcr.microsoft.com/azure-storage/azurite:latest"

// azuriteWellKnownKey is Azurite's published devstoreaccount1 key (non-secret — the
// emulator's documented default, identical on every instance).
const azuriteWellKnownKey = "Eby8vdM02xNOcqFlqUwJPLlmEtlCDXJ1OUzFT50uSRZ6IFsuFq2UVErCz4I6tq/K1SZFPTOtr/KBHBeksoGMGw=="

// requireAzurite returns a connection string to a reachable Table service and registers
// its teardown, or skips the test if none is available.
func requireAzurite(t *testing.T) string {
	t.Helper()

	if dsn := strings.TrimSpace(os.Getenv("METERLIB_TEST_TABLESTORAGE_DSN")); dsn != "" {
		waitForTableStorage(t, dsn, 30*time.Second)
		return dsn
	}

	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("metering: no Table Storage available — set METERLIB_TEST_TABLESTORAGE_DSN to a " +
			"reachable Azure Table Storage / Azurite endpoint, or install docker so a throwaway " +
			azuriteImage + " container can be started")
	}

	name := "freerouter-meter-azurite-" + randToken()
	runCmd := exec.Command("docker", "run", "-d", "--rm",
		"--name", name,
		"-p", "127.0.0.1::10002",
		azuriteImage,
		"azurite-table", "--tableHost", "0.0.0.0", "--tablePort", "10002", "--skipApiVersionCheck",
	)
	out, err := runCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("metering: docker run azurite: %v\n%s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() })

	hostPort := dockerHostPortFor(t, name, "10002/tcp")
	dsn := fmt.Sprintf(
		"DefaultEndpointsProtocol=http;AccountName=devstoreaccount1;AccountKey=%s;"+
			"TableEndpoint=http://127.0.0.1:%s/devstoreaccount1;",
		azuriteWellKnownKey, hostPort)
	waitForTableStorage(t, dsn, 60*time.Second)
	return dsn
}

func dockerHostPortFor(t *testing.T, name, containerPort string) string {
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
			t.Fatalf("metering: could not read docker host port for %s %s: %v\n%s", name, containerPort, err, out)
		}
		time.Sleep(300 * time.Millisecond)
	}
}

func waitForTableStorage(t *testing.T, dsn string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	probe := "MeteringProbe" + randToken()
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
	t.Fatalf("metering: Table Storage at %s not ready within %s: %v", dsn, timeout, lastErr)
}

// randToken is provided by the shared test helpers in this package (see
// store_sql_postgres_test.go): 12 hex chars, table-name-safe when prefixed with a letter.

// randBearer builds a format-valid bearer token: a recognised "<name>-sk-" prefix plus
// exactly 32 hex chars (what identity.ValidateKeyFormat requires).
func randBearer() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return "freerouter-sk-" + hex.EncodeToString(b)
}
