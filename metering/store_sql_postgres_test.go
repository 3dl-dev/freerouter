package metering_test

// Durability + concurrency proof for the unified database/sql backend over Postgres.
// It drives metering.Open(BackendPostgres) against a REAL Postgres (a throwaway
// dockerized instance, or FREEROUTER_TEST_POSTGRES_DSN if supplied): the same restart
// durability contract as the SQLite test, plus a concurrency test — N goroutines
// reserving against ONE terminus balance — that asserts no oversell, ETag losers
// retry, and exactly-once settle. It skips with a clear message ONLY when no Postgres
// is reachable and docker is unavailable; where docker exists (CI) it RUNS.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/metering"
)

const pgImage = "postgres:16-alpine"

// requirePostgres returns a DSN to a REAL, reachable Postgres and registers teardown.
// Resolution: FREEROUTER_TEST_POSTGRES_DSN verbatim, else a throwaway docker container,
// else t.Skip with an explicit message (the one allowed skip — a real external service
// that cannot be conjured — and it is loud, not silent).
func requirePostgres(t *testing.T) string {
	t.Helper()
	if dsn := strings.TrimSpace(os.Getenv("FREEROUTER_TEST_POSTGRES_DSN")); dsn != "" {
		waitForPostgres(t, dsn, 30*time.Second)
		return dsn
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("metering: no Postgres available — set FREEROUTER_TEST_POSTGRES_DSN to a reachable " +
			"Postgres, or install docker so a throwaway " + pgImage + " container can be started")
	}
	name := "freerouter-metering-pgtest-" + randToken()
	run := exec.Command("docker", "run", "-d", "--rm",
		"--name", name,
		"-e", "POSTGRES_PASSWORD=postgres",
		"-e", "POSTGRES_USER=postgres",
		"-e", "POSTGRES_DB=postgres",
		"-p", "127.0.0.1::5432",
		pgImage,
	)
	if out, err := run.CombinedOutput(); err != nil {
		t.Fatalf("metering: docker run postgres: %v\n%s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() })

	hostPort := dockerHostPort(t, name)
	dsn := fmt.Sprintf("postgres://postgres:postgres@127.0.0.1:%s/postgres?sslmode=disable", hostPort)
	waitForPostgres(t, dsn, 60*time.Second)
	return dsn
}

func dockerHostPort(t *testing.T, name string) string {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		out, err := exec.Command("docker", "port", name, "5432/tcp").CombinedOutput()
		if err == nil {
			line := strings.TrimSpace(strings.SplitN(strings.TrimSpace(string(out)), "\n", 2)[0])
			if i := strings.LastIndex(line, ":"); i >= 0 && i+1 < len(line) {
				return line[i+1:]
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("metering: could not read docker host port for %s: %v\n%s", name, err, out)
		}
		time.Sleep(300 * time.Millisecond)
	}
}

// waitForPostgres blocks until metering.Open (the REAL pg backend) can connect and
// apply its schema — readiness proven through exactly the code path under test.
func waitForPostgres(t *testing.T, dsn string, timeout time.Duration) {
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
	t.Fatalf("metering: Postgres at %s not ready within %s: %v", dsn, timeout, lastErr)
}

func randToken() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// TestPostgresDurableAcrossRestart is the keystone durability proof against Postgres:
// state written by one runtime is read back by a fresh runtime over the same DSN.
func TestPostgresDurableAcrossRestart(t *testing.T) {
	ctx := context.Background()
	dsn := requirePostgres(t)

	rt1, err := metering.Open(metering.RuntimeConfig{Backend: metering.BackendPostgres, DSN: dsn})
	if err != nil {
		t.Fatalf("open rt1: %v", err)
	}
	seedRuntime(t, rt1, true)

	tenant1, err := rt1.Meter.Resolve(ctx, validKey)
	if err != nil {
		t.Fatalf("resolve rt1: %v", err)
	}
	settled := meteredChat(t, rt1.Meter, validKey, 1000, 500)
	genID := settled.GenerationID
	wantBalance := sqlStartBalance - settled.CostMicro

	bal1, err := rt1.Meter.Balance(ctx, tenant1)
	if err != nil {
		t.Fatalf("pre-restart balance: %v", err)
	}
	if bal1.BalanceMicro != wantBalance {
		t.Fatalf("pre-restart balance = %d, want %d", bal1.BalanceMicro, wantBalance)
	}
	if err := rt1.Close(); err != nil {
		t.Fatalf("close rt1: %v", err)
	}

	rt2, err := metering.Open(metering.RuntimeConfig{Backend: metering.BackendPostgres, DSN: dsn})
	if err != nil {
		t.Fatalf("open rt2: %v", err)
	}
	defer rt2.Close()
	seedRuntime(t, rt2, false)

	tenant2, err := rt2.Meter.Resolve(ctx, validKey)
	if err != nil {
		t.Fatalf("resolve after restart: %v", err)
	}
	if tenant2.AccountID() != sqlTeamAccount || tenant2.ParentAccountID() != sqlRootAccount {
		t.Fatalf("resolved tenant after restart = %+v, want account %q parent %q", tenant2, sqlTeamAccount, sqlRootAccount)
	}
	bal2, err := rt2.Meter.Balance(ctx, tenant2)
	if err != nil {
		t.Fatalf("balance after restart: %v", err)
	}
	if bal2.BillingAccountID != sqlRootAccount || bal2.BalanceMicro != wantBalance {
		t.Fatalf("balance after restart = %+v, want account %q at %d", bal2, sqlRootAccount, wantBalance)
	}
	gen, err := rt2.Meter.Generation(ctx, tenant2, genID)
	if err != nil {
		t.Fatalf("generation after restart: %v", err)
	}
	if gen.AccountID != sqlTeamAccount || gen.InputTokens != 1000 || gen.OutputTokens != 500 {
		t.Fatalf("generation after restart = %+v, want account %q tokens 1000/500", gen, sqlTeamAccount)
	}
	if gen.CostUSD != settled.CostUSD {
		t.Fatalf("generation cost after restart = %v, want %v", gen.CostUSD, settled.CostUSD)
	}

	settled2 := meteredChat(t, rt2.Meter, validKey, 1000, 500)
	bal3, err := rt2.Meter.Balance(ctx, tenant2)
	if err != nil {
		t.Fatalf("post-restart chat balance: %v", err)
	}
	if bal3.BalanceMicro != wantBalance-settled2.CostMicro {
		t.Fatalf("balance after post-restart chat = %d, want %d", bal3.BalanceMicro, wantBalance-settled2.CostMicro)
	}
}

// TestPostgresExpiredHoldRefundedOnOpen proves crash-leak recovery on Postgres: a hold
// left open past its TTL is refunded by LoadReservations when a fresh runtime opens.
func TestPostgresExpiredHoldRefundedOnOpen(t *testing.T) {
	ctx := context.Background()
	dsn := requirePostgres(t)

	rt1, err := metering.Open(metering.RuntimeConfig{Backend: metering.BackendPostgres, DSN: dsn})
	if err != nil {
		t.Fatalf("open rt1: %v", err)
	}
	seedRuntime(t, rt1, true)
	tenant1, _ := rt1.Meter.Resolve(ctx, validKey)

	est, err := rt1.Meter.EstimateMicro(ctx, tenant1, sqlModel, 1000)
	if err != nil {
		t.Fatalf("estimate: %v", err)
	}
	if _, err := rt1.Meter.Reserve(ctx, tenant1, est); err != nil {
		t.Fatalf("reserve: %v", err)
	}
	res, err := rt1.Reservations.List(ctx)
	if err != nil {
		t.Fatalf("list reservations: %v", err)
	}
	if len(res) != 1 {
		t.Fatalf("open reservations = %d, want 1", len(res))
	}
	stale := res[0]
	stale.CreatedAt = time.Now().UTC().Add(-2 * metering.ReservationTTL())
	if err := rt1.Reservations.Save(ctx, stale); err != nil {
		t.Fatalf("backdate reservation: %v", err)
	}
	if err := rt1.Close(); err != nil {
		t.Fatalf("close rt1: %v", err)
	}

	rt2, err := metering.Open(metering.RuntimeConfig{Backend: metering.BackendPostgres, DSN: dsn})
	if err != nil {
		t.Fatalf("open rt2: %v", err)
	}
	defer rt2.Close()
	seedRuntime(t, rt2, false)

	bal, err := rt2.Balances.GetBalance(ctx, sqlRootAccount)
	if err != nil {
		t.Fatalf("balance after reopen: %v", err)
	}
	if bal.BalanceMicro != sqlStartBalance {
		t.Fatalf("balance after reopen = %d, want %d (expired hold refunded on Open)", bal.BalanceMicro, sqlStartBalance)
	}
}

// TestPostgresConcurrentReserveNoOversell hammers ONE terminus balance with N
// concurrent reserves. The row-locked ETag CAS must admit exactly floor(balance/est)
// winners and no more (no oversell); losers retry the CAS race and terminate with
// ErrInsufficient once the balance is depleted; settling every winner charges each
// exactly once (exactly-once settle), leaving the balance at the precise expected value.
func TestPostgresConcurrentReserveNoOversell(t *testing.T) {
	ctx := context.Background()
	dsn := requirePostgres(t)

	rt, err := metering.Open(metering.RuntimeConfig{Backend: metering.BackendPostgres, DSN: dsn})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer rt.Close()

	// A dedicated, freshly-funded terminus so this test's arithmetic is independent of
	// any other test that shared the database. estMicro is the fixed per-reserve hold.
	const (
		concRoot = "conc-root"
		concTeam = "conc-team"
		winners  = 20
		routines = 60
	)
	tenantEst := int64(0)
	{
		// Seed prices/creds and a probe key to compute the per-reserve estimate.
		rt.SetPrice(sqlModel, sqlPrice)
		rt.SetOperatorCredential(sqlVendor, sqlOperatorKey)
		if err := rt.SeedBillingRoot(ctx, concRoot, "sandbox", 0, 0); err != nil {
			t.Fatalf("seed conc root: %v", err)
		}
		if err := rt.SeedChild(ctx, concTeam, concRoot); err != nil {
			t.Fatalf("seed conc child: %v", err)
		}
		if err := rt.MintKey(ctx, concKey, concTeam, concRoot, metering.RoleTenant, 0, 0); err != nil {
			t.Fatalf("mint conc key: %v", err)
		}
		tRef, err := rt.Meter.Resolve(ctx, concKey)
		if err != nil {
			t.Fatalf("resolve conc key: %v", err)
		}
		tenantEst, err = rt.Meter.EstimateMicro(ctx, tRef, sqlModel, 1000)
		if err != nil {
			t.Fatalf("estimate: %v", err)
		}
	}
	startBalance := int64(winners) * tenantEst
	if err := rt.Credit(ctx, concRoot, startBalance, ""); err != nil {
		t.Fatalf("credit conc root: %v", err)
	}

	tRef, _ := rt.Meter.Resolve(ctx, concKey)

	var (
		mu           sync.Mutex
		reservations []metering.Reservation
		insufficient int
	)
	var wg sync.WaitGroup
	wg.Add(routines)
	for i := 0; i < routines; i++ {
		go func() {
			defer wg.Done()
			for {
				res, err := rt.Meter.Reserve(ctx, tRef, tenantEst)
				if err == nil {
					mu.Lock()
					reservations = append(reservations, res)
					mu.Unlock()
					return
				}
				if errors.Is(err, metering.ErrInsufficient) {
					mu.Lock()
					insufficient++
					mu.Unlock()
					return
				}
				// Transient CAS-race exhaustion under contention — retry (the store's
				// atomic floor check guarantees this can never oversell regardless).
			}
		}()
	}
	wg.Wait()

	if len(reservations) != winners {
		t.Fatalf("winning reserves = %d, want %d (no oversell / no under-grant)", len(reservations), winners)
	}
	if insufficient != routines-winners {
		t.Fatalf("insufficient = %d, want %d", insufficient, routines-winners)
	}
	// Balance is exactly exhausted to the floor — never negative (no oversell).
	held, err := rt.Balances.GetBalance(ctx, concRoot)
	if err != nil {
		t.Fatalf("get balance: %v", err)
	}
	if held.BalanceMicro != 0 {
		t.Fatalf("balance after all reserves = %d, want 0 (exactly exhausted)", held.BalanceMicro)
	}

	// Settle every winner exactly once; each refunds its overestimate. The final
	// balance must be precise — proof no reservation double-settled or leaked.
	var actualMicro int64
	for _, res := range reservations {
		settled, err := rt.Meter.Settle(ctx, res, metering.Usage{InputTokens: 1000, OutputTokens: 500, ModelID: sqlModel, Vendor: sqlVendor})
		if err != nil {
			t.Fatalf("settle: %v", err)
		}
		actualMicro = settled.CostMicro
	}
	final, err := rt.Balances.GetBalance(ctx, concRoot)
	if err != nil {
		t.Fatalf("final balance: %v", err)
	}
	wantFinal := startBalance - int64(winners)*actualMicro
	if final.BalanceMicro != wantFinal {
		t.Fatalf("final balance = %d, want %d (exactly-once settle of %d winners)", final.BalanceMicro, wantFinal, winners)
	}
}

const concKey = "acme-sk-abcdef0123456789abcdef0123456789"
