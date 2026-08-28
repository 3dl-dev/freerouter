package provision_test

// GROUND SOURCE (real SQLite, restart-proven, nothing mocked at the store/seam boundary):
// a supply-side PROVIDER is a metering-library tenant node (two-sided-supply §3.1). This proves:
//   1. SignupProvider provisions a nested metering-library tenant, flagged as a provider, that resolves
//      through the linked meter seam — freerouter stands up no provider table.
//   2. IsProvider distinguishes a provider tenant from an ordinary consumer signup.
//   3. The provider identity + its descriptor OWNERSHIP survive a real restart: reopening the
//      meter runtime over the same SQLite file re-resolves the provider (still flagged), and the
//      descriptor store re-reads the provider's owned descriptor over the same file.

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/descstore"
	"github.com/3dl-dev/freerouter/internal/provision"
)

// openRuntime opens a REAL SQLite meter runtime over dsn (durable metering-library account/key/ledger
// stores) and registers the model price + operator credential a metered chat would need.
func openRuntime(t *testing.T, dsn string) *metering.Runtime {
	t.Helper()
	d, err := metering.Open(metering.RuntimeConfig{Backend: metering.BackendSQLite, DSN: dsn})
	if err != nil {
		t.Fatalf("open sqlite runtime: %v", err)
	}
	d.SetPrice(model, metering.Price{InputPerMTok: 3.0, OutputPerMTok: 15.0})
	d.SetOperatorCredential(vendor, "sk-operator-secret")
	return d
}

// TestSignupProviderIsAFlaggedForgeTenant — a provider self-registers as a nested
// metering-library tenant, resolves through the seam to its own account, and is distinguishable from an
// ordinary consumer signup. No freerouter provider table is involved.
func TestSignupProviderIsAFlaggedForgeTenant(t *testing.T) {
	ctx := context.Background()
	dsn := filepath.Join(t.TempDir(), "meter.db")
	d := openRuntime(t, dsn)
	defer d.Close()
	p := provision.NewDev(d, d.Meter, provision.WithParentAccountID("op-root"))

	// A provider registers via the SAME provisioning seam as a consumer (§4.2 step 1).
	prov, err := p.SignupProvider(ctx, "Acme Inference")
	if err != nil {
		t.Fatalf("signup provider: %v", err)
	}
	if !strings.HasPrefix(prov.AccountID, provision.ProviderAccountPrefix+"-") {
		t.Fatalf("provider account id %q does not carry the provider marker namespace", prov.AccountID)
	}
	if prov.ParentAccountID != "op-root" {
		t.Fatalf("provider parent = %q, want op-root (nested in the operator tree)", prov.ParentAccountID)
	}

	// The provider's key resolves through the LINKED meter to its own node — freerouter stored
	// no key to do it — and the tenant is its own billing terminus (a wallet that can accrue).
	provTenant, err := d.Meter.Resolve(ctx, prov.Bearer)
	if err != nil {
		t.Fatalf("resolve provider key: %v", err)
	}
	if provTenant.AccountID() != prov.AccountID {
		t.Fatalf("resolved provider account = %q, want %q", provTenant.AccountID(), prov.AccountID)
	}
	if isProv, err := p.IsProvider(ctx, provTenant); err != nil || !isProv {
		t.Fatalf("resolved provider tenant should be flagged: isProvider=%v err=%v", isProv, err)
	}

	// An ordinary consumer signup through the same seam is NOT a provider.
	cons, err := p.Signup(ctx, "Beta Buyer")
	if err != nil {
		t.Fatalf("consumer signup: %v", err)
	}
	consTenant, err := d.Meter.Resolve(ctx, cons.Bearer)
	if err != nil {
		t.Fatalf("resolve consumer key: %v", err)
	}
	if isProv, err := p.IsProvider(ctx, consTenant); err != nil || isProv {
		t.Fatalf("consumer tenant must not be flagged as provider: isProvider=%v err=%v", isProv, err)
	}

	// IsProvider on an unresolved (zero) tenant is a loud error, not a false negative.
	if _, err := p.IsProvider(ctx, metering.TenantRef{}); err == nil {
		t.Fatal("IsProvider on an unresolved tenant must error")
	}
}

// TestAccrueProviderEarningCreditsLinkedLedger — the supply-side earning primitive
// (freerouter-656): AccrueProviderEarning credits a provider tenant's balance through the
// metering library's EXISTING deposit (Runtime.Credit), the same ledger the meter debits. Proves the credit lands
// and is additive, and that a non-positive amount or empty account id is a loud error (no
// phantom / mis-directed credit). Nothing mocked at the meter boundary.
func TestAccrueProviderEarningCreditsLinkedLedger(t *testing.T) {
	ctx := context.Background()
	d := openRuntime(t, filepath.Join(t.TempDir(), "meter.db"))
	defer d.Close()
	p := provision.NewDev(d, d.Meter, provision.WithParentAccountID("op-root"))

	prov, err := p.SignupProvider(ctx, "Acme Inference")
	if err != nil {
		t.Fatalf("signup provider: %v", err)
	}
	if bal, err := d.Balances.GetBalance(ctx, prov.AccountID); err != nil || bal.BalanceMicro != 0 {
		t.Fatalf("provider starts at %d (err=%v), want 0", bal.BalanceMicro, err)
	}

	// Two accruals accumulate in the provider's own metering-library sub-wallet.
	if err := p.AccrueProviderEarning(ctx, prov.AccountID, 750_000); err != nil {
		t.Fatalf("accrue 1: %v", err)
	}
	if err := p.AccrueProviderEarning(ctx, prov.AccountID, 250_000); err != nil {
		t.Fatalf("accrue 2: %v", err)
	}
	bal, err := d.Balances.GetBalance(ctx, prov.AccountID)
	if err != nil {
		t.Fatalf("read balance: %v", err)
	}
	if bal.BalanceMicro != 1_000_000 {
		t.Fatalf("provider balance = %d, want 1_000_000 (accruals accumulate)", bal.BalanceMicro)
	}

	// Guard rails: a non-positive share or an empty account id is refused, not silently applied.
	if err := p.AccrueProviderEarning(ctx, prov.AccountID, 0); err == nil {
		t.Fatal("accrue of 0 must error")
	}
	if err := p.AccrueProviderEarning(ctx, prov.AccountID, -5); err == nil {
		t.Fatal("accrue of a negative amount must error")
	}
	if err := p.AccrueProviderEarning(ctx, "", 100); err == nil {
		t.Fatal("accrue with no account id must error")
	}
}

// TestProviderIdentityAndOwnershipSurviveRestart — the DoD end-to-end: a provider registers,
// resolves as a provider-flagged tenant, and OWNS a descriptor; after a real restart (reopen
// both the meter runtime and the descriptor store over the same SQLite files) the provider
// still resolves and is still flagged, and its owned descriptor reads back. Nothing mocked.
func TestProviderIdentityAndOwnershipSurviveRestart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	meterDSN := filepath.Join(dir, "meter.db")
	descDSN := filepath.Join(dir, "descriptors.db")

	// ---- process 1: register a provider (metering-library tenant) and record its ownership of a descriptor ----
	d1 := openRuntime(t, meterDSN)
	p1 := provision.NewDev(d1, d1.Meter, provision.WithParentAccountID("op-root"))
	prov, err := p1.SignupProvider(ctx, "Acme Inference")
	if err != nil {
		t.Fatalf("signup provider: %v", err)
	}

	ds1, err := descstore.Open(metering.BackendSQLite, descDSN)
	if err != nil {
		t.Fatalf("open descstore: %v", err)
	}
	// The provider onboards a vendor descriptor (the writer's Put path) and claims ownership.
	if err := ds1.Put(ctx, sampleOnboarding("acme")); err != nil {
		t.Fatalf("put descriptor: %v", err)
	}
	if err := ds1.SetOwner(ctx, "acme", prov.AccountID); err != nil {
		t.Fatalf("set descriptor owner: %v", err)
	}
	if err := ds1.Close(); err != nil {
		t.Fatalf("close descstore: %v", err)
	}
	if err := d1.Close(); err != nil {
		t.Fatalf("close runtime: %v", err)
	}

	// ---- process 2: RESTART — fresh runtime + descriptor store over the SAME files ----
	d2 := openRuntime(t, meterDSN)
	defer d2.Close()
	p2 := provision.NewDev(d2, d2.Meter, provision.WithParentAccountID("op-root"))

	// The provider tenant re-resolves from the metering library's durable store and is STILL flagged.
	tenant, err := d2.Meter.Resolve(ctx, prov.Bearer)
	if err != nil {
		t.Fatalf("resolve provider after restart: %v", err)
	}
	if tenant.AccountID() != prov.AccountID {
		t.Fatalf("provider account after restart = %q, want %q", tenant.AccountID(), prov.AccountID)
	}
	if isProv, err := p2.IsProvider(ctx, tenant); err != nil || !isProv {
		t.Fatalf("provider flag did not survive restart: isProvider=%v err=%v", isProv, err)
	}

	// The provider's owned descriptor re-reads over the same descriptor file.
	ds2, err := descstore.Open(metering.BackendSQLite, descDSN)
	if err != nil {
		t.Fatalf("reopen descstore: %v", err)
	}
	defer ds2.Close()

	owner, ok, err := ds2.OwnerOf(ctx, "acme")
	if err != nil || !ok || owner != prov.AccountID {
		t.Fatalf("descriptor ownership after restart: owner=%q ok=%v err=%v; want %q", owner, ok, err, prov.AccountID)
	}
	mine, err := ds2.ListByOwner(ctx, prov.AccountID)
	if err != nil {
		t.Fatalf("list provider descriptors after restart: %v", err)
	}
	if len(mine) != 1 || mine[0].Provider.Slug != "acme" {
		t.Fatalf("provider owns %d descriptors after restart; want [acme]", len(mine))
	}
}

// sampleOnboarding mirrors the descstore fixture: a static-discovery vendor expressed as data.
func sampleOnboarding(slug string) adapter.Onboarding {
	return adapter.Onboarding{
		Provider: adapter.ProviderDescriptor{
			Slug:        slug,
			DisplayName: "Vendor " + slug,
			BaseURL:     "https://" + slug + ".example.com/v1",
			Auth:        adapter.Auth{Scheme: "bearer", CredentialSource: "operator", KeyEnv: "X_" + slug + "_KEY"},
			OpenAICompat: adapter.OpenAICompat{
				ChatCompletionsPath: "/chat/completions",
				Discovery:           "static",
				Streaming:           "sse",
			},
			DataPolicy: adapter.DataPolicy{Retention: "unknown"},
		},
		Models: []adapter.Model{{
			ID:            slug + "/model-1",
			CanonicalSlug: slug + "/model-1",
			Name:          "Model One",
			ContextLength: 8192,
			Architecture:  adapter.Architecture{InputModalities: []string{"text"}, OutputModalities: []string{"text"}},
			Pricing:       adapter.Pricing{Prompt: "0.000001", Completion: "0.000002"},
		}},
	}
}
