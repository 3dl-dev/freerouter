package provision_test

// Ground-source test for the self-serve provisioner (freerouter-ecb): a new tenant is
// minted through the in-repo metering harness over a REAL SQLite backend (freerouter-80f
// — real durable account/key/ledger stores, nothing mocked at the meter boundary), tops up
// TEST funds, and then a metered chat driven THROUGH the seam draws down THAT tenant's own
// sub-wallet. Proves: signup provisions a real, resolvable tenant with its own wallet;
// top-up credits the linked ledger incrementally; and the provisioned wallet is the one
// metering debits.

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/3dl-dev/freerouter/metering"

	frmeter "github.com/3dl-dev/freerouter/internal/meter"
	"github.com/3dl-dev/freerouter/internal/provision"
)

const (
	model  = "gpt-x"
	vendor = "openai"
)

func newDev(t *testing.T) *metering.Runtime {
	t.Helper()
	d, err := metering.Open(metering.RuntimeConfig{Backend: metering.BackendSQLite, DSN: filepath.Join(t.TempDir(), "meter.db")})
	if err != nil {
		t.Fatalf("open sqlite runtime: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	// Price the model + register the operator credential so a provisioned tenant can run
	// a metered completion through the seam (global, not per-tenant).
	d.SetPrice(model, metering.Price{InputPerMTok: 3.0, OutputPerMTok: 15.0})
	d.SetOperatorCredential(vendor, "sk-operator-secret")
	return d
}

// TestSignupProvisionsResolvableTenantWithOwnWallet — a fresh signup mints a tenant that
// resolves through the linked meter to its own account, with an empty sub-wallet.
func TestSignupProvisionsResolvableTenantWithOwnWallet(t *testing.T) {
	ctx := context.Background()
	d := newDev(t)
	p := provision.NewDev(d, d.Meter, provision.WithParentAccountID("op-root"))

	res, err := p.Signup(ctx, "Acme Corp")
	if err != nil {
		t.Fatalf("signup: %v", err)
	}
	if !strings.HasPrefix(res.Bearer, "fr-sk-") || len(res.Bearer) != len("fr-sk-")+32 {
		t.Fatalf("minted key %q is not a well-formed freerouter key", res.Bearer)
	}
	if !strings.HasPrefix(res.AccountID, "tenant-acme-corp-") {
		t.Fatalf("account id %q does not carry the slug prefix", res.AccountID)
	}
	if res.ParentAccountID != "op-root" {
		t.Fatalf("parent = %q, want op-root", res.ParentAccountID)
	}

	// The minted key resolves through the LINKED meter to the provisioned node — freerouter
	// stored no key to do it.
	tenant, err := d.Meter.Resolve(ctx, res.Bearer)
	if err != nil {
		t.Fatalf("resolve minted key: %v", err)
	}
	if tenant.AccountID() != res.AccountID {
		t.Fatalf("resolved account = %q, want %q", tenant.AccountID(), res.AccountID)
	}

	// The new wallet is its own billing terminus, starting empty.
	bal, err := d.Meter.Balance(ctx, tenant)
	if err != nil {
		t.Fatalf("balance: %v", err)
	}
	if bal.BillingAccountID != res.AccountID {
		t.Fatalf("terminus = %q, want the tenant's own account %q", bal.BillingAccountID, res.AccountID)
	}
	if bal.BalanceMicro != 0 {
		t.Fatalf("initial balance = %d, want 0", bal.BalanceMicro)
	}
}

// TestTopUpCreditsLedgerIncrementally — top-up credits the linked ledger and is additive
// across calls (proving the ETag-threaded read-modify-write against the metering library's store).
func TestTopUpCreditsLedgerIncrementally(t *testing.T) {
	ctx := context.Background()
	d := newDev(t)
	p := provision.NewDev(d, d.Meter, provision.WithParentAccountID("op-root"))

	res, err := p.Signup(ctx, "")
	if err != nil {
		t.Fatalf("signup: %v", err)
	}
	tenant, err := d.Meter.Resolve(ctx, res.Bearer)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}

	bal, err := p.TopUp(ctx, tenant, 5_000_000)
	if err != nil {
		t.Fatalf("top-up #1: %v", err)
	}
	if bal.BalanceMicro != 5_000_000 {
		t.Fatalf("balance after first top-up = %d, want 5_000_000", bal.BalanceMicro)
	}

	bal, err = p.TopUp(ctx, tenant, 2_000_000)
	if err != nil {
		t.Fatalf("top-up #2: %v", err)
	}
	if bal.BalanceMicro != 7_000_000 {
		t.Fatalf("balance after second top-up = %d, want 7_000_000 (additive)", bal.BalanceMicro)
	}

	// A non-positive amount is rejected without touching the ledger.
	if _, err := p.TopUp(ctx, tenant, 0); err == nil {
		t.Fatalf("top-up of 0 should error")
	}
	after, _ := d.Meter.Balance(ctx, tenant)
	if after.BalanceMicro != 7_000_000 {
		t.Fatalf("balance changed after a rejected top-up: %d", after.BalanceMicro)
	}
}

// TestMeteredChatDrawsDownProvisionedWallet — the whole point: a completion metered
// through the seam debits the SIGNED-UP tenant's own sub-wallet, not some root wallet.
func TestMeteredChatDrawsDownProvisionedWallet(t *testing.T) {
	ctx := context.Background()
	d := newDev(t)
	p := provision.NewDev(d, d.Meter, provision.WithParentAccountID("op-root"))

	res, err := p.Signup(ctx, "Draws Down")
	if err != nil {
		t.Fatalf("signup: %v", err)
	}
	tenant, err := d.Meter.Resolve(ctx, res.Bearer)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if _, err := p.TopUp(ctx, tenant, 5_000_000); err != nil {
		t.Fatalf("top-up: %v", err)
	}

	// Drive the un-bypassable reserve→settle lifecycle THROUGH the seam.
	est, err := d.Meter.EstimateMicro(ctx, tenant, model, 100)
	if err != nil {
		t.Fatalf("estimate: %v", err)
	}
	r, err := d.Meter.Reserve(ctx, tenant, est)
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	settled, err := d.Meter.Settle(ctx, r, frmeter.Usage{
		InputTokens:  100,
		OutputTokens: 50,
		ModelID:      model,
		Vendor:       vendor,
	})
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	if settled.CostMicro <= 0 {
		t.Fatalf("settled cost = %d, want > 0", settled.CostMicro)
	}

	bal, err := d.Meter.Balance(ctx, tenant)
	if err != nil {
		t.Fatalf("balance: %v", err)
	}
	want := int64(5_000_000) - settled.CostMicro
	if bal.BalanceMicro != want {
		t.Fatalf("balance after chat = %d, want %d (5_000_000 - settled %d)", bal.BalanceMicro, want, settled.CostMicro)
	}
}

// TestRegisterBYOKeyAndListVendors — the BYOK write/list seam (epic #9): registering a
// tenant's own provider secret makes ListBYOVendors report that vendor NAME (never the
// secret, C-19), and the registered secret is what the credential resolver returns at
// egress (is_byok=true). Empty inputs are rejected.
func TestRegisterBYOKeyAndListVendors(t *testing.T) {
	ctx := context.Background()
	d := newDev(t)
	p := provision.NewDev(d, d.Meter)

	// Provision a real tenant to register against.
	res, err := p.Signup(ctx, "Byok Co")
	if err != nil {
		t.Fatalf("signup: %v", err)
	}
	acct := res.AccountID

	// Validation: empty account / vendor / key are refused.
	if err := p.RegisterBYOKey(ctx, "", vendor, "sk-x"); err == nil {
		t.Fatal("RegisterBYOKey empty account: want error")
	}
	if err := p.RegisterBYOKey(ctx, acct, "", "sk-x"); err == nil {
		t.Fatal("RegisterBYOKey empty vendor: want error")
	}
	if err := p.RegisterBYOKey(ctx, acct, vendor, ""); err == nil {
		t.Fatal("RegisterBYOKey empty key: want error")
	}

	// Before registration the tenant has no BYO vendors.
	if v, err := p.ListBYOVendors(ctx, acct); err != nil || len(v) != 0 {
		t.Fatalf("ListBYOVendors pre = %v, err=%v; want empty", v, err)
	}

	const byo = "sk-my-own-openai-key"
	if err := p.RegisterBYOKey(ctx, acct, vendor, byo); err != nil {
		t.Fatalf("RegisterBYOKey: %v", err)
	}

	// The vendor NAME is listed; the secret is never returned (C-19).
	got, err := p.ListBYOVendors(ctx, acct)
	if err != nil {
		t.Fatalf("ListBYOVendors: %v", err)
	}
	if len(got) != 1 || got[0] != vendor {
		t.Fatalf("ListBYOVendors = %v, want [%q]", got, vendor)
	}
	for _, v := range got {
		if v == byo {
			t.Fatalf("C-19 VIOLATION: ListBYOVendors returned the secret: %v", got)
		}
	}

	// At egress the resolver returns the BYO secret with is_byok=true.
	tenant, err := d.Meter.Resolve(ctx, res.Bearer)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	cred, err := d.Meter.Credential(ctx, tenant, vendor)
	if err != nil {
		t.Fatalf("Credential: %v", err)
	}
	if !cred.IsBYOK || cred.Secret != byo {
		t.Fatalf("Credential = %+v, want the BYO secret with is_byok=true", cred)
	}
}
