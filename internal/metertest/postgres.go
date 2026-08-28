package metertest

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/metering"
)

// PostgresImage is the container image the auto-provisioner runs when no external
// Postgres DSN is supplied. Kept to a small, widely-cached tag.
const PostgresImage = "postgres:16-alpine"

// RequirePostgres returns a DSN to a REAL, reachable Postgres for durability testing,
// and registers its teardown on t.Cleanup. Resolution order:
//
//  1. FREEROUTER_TEST_POSTGRES_DSN — an operator-supplied endpoint (CI service, a
//     local server). Used verbatim; nothing is torn down.
//  2. Otherwise, if `docker` is on PATH, it starts a throwaway PostgresImage container
//     on a random host port, waits until metering.Open can connect, returns its DSN,
//     and force-removes the container on cleanup.
//
// If neither is available the test is skipped with an explicit message naming exactly
// what is needed — this is the one allowed skip (the backend genuinely requires an
// external service that cannot be conjured), and it is loud, not silent.
//
// The returned Postgres is EMPTY (fresh database); metering.Open applies the pgstore
// schema. The store code is the real in-repo metering Postgres backend — nothing is mocked at the
// store boundary.
func RequirePostgres(t testing.TB) string {
	t.Helper()

	if dsn := strings.TrimSpace(os.Getenv("FREEROUTER_TEST_POSTGRES_DSN")); dsn != "" {
		waitForPostgres(t, dsn, 30*time.Second)
		return dsn
	}

	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("metertest: no Postgres available — set FREEROUTER_TEST_POSTGRES_DSN to a reachable " +
			"Postgres, or install docker so a throwaway " + PostgresImage + " container can be started")
	}

	name := "freerouter-pgtest-" + randToken()
	// -P would pick a random port for every exposed port; pin the container port and
	// let docker assign a host port we then read back with `docker port`.
	runCmd := exec.Command("docker", "run", "-d", "--rm",
		"--name", name,
		"-e", "POSTGRES_PASSWORD=postgres",
		"-e", "POSTGRES_USER=postgres",
		"-e", "POSTGRES_DB=postgres",
		"-p", "127.0.0.1::5432",
		PostgresImage,
	)
	out, err := runCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("metertest: docker run postgres: %v\n%s", err, out)
	}
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", name).Run()
	})

	hostPort := dockerHostPort(t, name)
	dsn := fmt.Sprintf("postgres://postgres:postgres@127.0.0.1:%s/postgres?sslmode=disable", hostPort)
	waitForPostgres(t, dsn, 60*time.Second)
	return dsn
}

// dockerHostPort reads the host port docker mapped to the container's 5432.
func dockerHostPort(t testing.TB, name string) string {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		out, err := exec.Command("docker", "port", name, "5432/tcp").CombinedOutput()
		if err == nil {
			// Output like "127.0.0.1:49153" (possibly multiple lines for v4/v6).
			line := strings.TrimSpace(strings.SplitN(strings.TrimSpace(string(out)), "\n", 2)[0])
			if i := strings.LastIndex(line, ":"); i >= 0 && i+1 < len(line) {
				return line[i+1:]
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("metertest: could not read docker host port for %s: %v\n%s", name, err, out)
		}
		time.Sleep(300 * time.Millisecond)
	}
}

// waitForPostgres blocks until metering.Open (the REAL pgstore backend) can connect to
// dsn and apply its schema, or the deadline passes. Using metering.Open as the probe
// means readiness is proven through exactly the code path under test.
func waitForPostgres(t testing.TB, dsn string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		rt, err := metering.Open(metering.RuntimeConfig{Backend: metering.BackendPostgres, DSN: dsn})
		if err == nil {
			_ = rt.Close()
			return
		}
		lastErr = err
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("metertest: Postgres at %s not ready within %s: %v", dsn, timeout, lastErr)
}

func randToken() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
