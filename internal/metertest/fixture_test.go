package metertest_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/metertest"
)

func chatReq() core.ChatCompletionRequest {
	return core.ChatCompletionRequest{
		Model:    metertest.DefaultModel,
		Messages: []core.ChatMessage{{Role: "user", Content: core.TextContent("hello nested metered world")}},
	}
}

// TestFixtureProvisionsNestedTenant proves boot + provisioning: the fixture boots
// the in-memory LINKED meter and provisions op-root→team-a→dev-1, and the leaf key
// resolves through the seam to the nested node (no freerouter-side key store).
func TestFixtureProvisionsNestedTenant(t *testing.T) {
	f := metertest.New(t)

	if got := f.TerminusBalanceMicro(t); got != metertest.DefaultRootBalanceMicro {
		t.Fatalf("terminus balance = %d, want %d", got, metertest.DefaultRootBalanceMicro)
	}

	tenant, err := f.Meter.Resolve(context.Background(), metertest.DevKey)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if tenant.AccountID() != "dev-1" || tenant.ParentAccountID() != "team-a" {
		t.Fatalf("resolved node = %s/%s, want dev-1/team-a", tenant.AccountID(), tenant.ParentAccountID())
	}
	if f.RecordedEventCount() != 0 {
		t.Fatalf("recorded events before any chat = %d, want 0", f.RecordedEventCount())
	}
}

// TestReservePreDecrementsThenSettleDebits drives the seam manually through the
// fixture handles to observe the intermediate state the DoD names: Reserve
// pre-decrements the nested sub-wallet by the estimate, and Settle debits down to
// the actual metered cost. Nothing is mocked at the meter boundary.
func TestReservePreDecrementsThenSettleDebits(t *testing.T) {
	f := metertest.New(t)
	ctx := context.Background()
	const start = metertest.DefaultRootBalanceMicro

	tenant, err := f.Meter.Resolve(ctx, metertest.DevKey)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	est, err := f.Meter.EstimateMicro(ctx, tenant, f.Model, 1000)
	if err != nil {
		t.Fatalf("EstimateMicro: %v", err)
	}
	if est <= 0 {
		t.Fatalf("estimate = %d, want > 0", est)
	}

	res, err := f.Meter.Reserve(ctx, tenant, est)
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	// Pre-decrement: the nested sub-wallet is drained by the estimate before egress.
	if bal := f.TerminusBalanceMicro(t); bal != start-est {
		t.Fatalf("balance after Reserve = %d, want %d (pre-decrement of estimate)", bal, start-est)
	}

	// Credential materializes only at egress (operator-root, not BYO for 0.1).
	cred, err := f.Meter.Credential(ctx, tenant, f.Vendor)
	if err != nil {
		t.Fatalf("Credential: %v", err)
	}
	if cred.Secret != metertest.OperatorSecret || cred.IsBYOK {
		t.Fatalf("Credential = %+v, want operator secret, is_byok=false", cred)
	}

	// Settle against the mock upstream's reported usage (1000 in / 500 out).
	u := metering.Usage{
		InputTokens:  f.Upstream.PromptTokens,
		OutputTokens: f.Upstream.CompletionTokens,
		ModelID:      f.Model,
		Vendor:       f.Vendor,
	}
	settled, err := f.Meter.Settle(ctx, res, u)
	if err != nil {
		t.Fatalf("Settle: %v", err)
	}
	wantCost := f.CostMicro(f.Upstream.PromptTokens, f.Upstream.CompletionTokens)
	if settled.CostMicro != wantCost {
		t.Fatalf("settled cost = %d, want %d", settled.CostMicro, wantCost)
	}
	// Settle debits to exactly the actual cost (estimate delta refunded).
	if bal := f.TerminusBalanceMicro(t); bal != start-wantCost {
		t.Fatalf("balance after Settle = %d, want %d (actual cost debited)", bal, start-wantCost)
	}
	if f.RecordedEventCount() != 1 {
		t.Fatalf("recorded events = %d, want 1", f.RecordedEventCount())
	}
}

// TestRunMeteredChatReadBack drives the full metered chat through the seam via the
// reusable helper (Resolve→Reserve→Credential→mock upstream→Settle→record), then
// reads the usage back via Generation and Balance from the SAME linked store —
// tokens and cost match, attributed to the nested leaf. This is the end-to-end
// shape the routing/e2e lanes reuse.
func TestRunMeteredChatReadBack(t *testing.T) {
	f := metertest.New(t)
	const start = metertest.DefaultRootBalanceMicro

	r := f.RunMeteredChat(t, metertest.DevKey, chatReq())

	// The mock provider actually served the call and saw the operator credential —
	// proof custody materialized at egress and only there.
	if f.Upstream.Calls() != 1 {
		t.Fatalf("upstream calls = %d, want 1", f.Upstream.Calls())
	}
	if got := f.Upstream.LastAuthorization(); got != "Bearer "+metertest.OperatorSecret {
		t.Fatalf("upstream Authorization = %q, want operator bearer", got)
	}
	if r.Response.Usage.TotalTokens != f.Upstream.PromptTokens+f.Upstream.CompletionTokens {
		t.Fatalf("response total tokens = %d, want %d", r.Response.Usage.TotalTokens, f.Upstream.PromptTokens+f.Upstream.CompletionTokens)
	}

	wantCost := f.CostMicro(f.Upstream.PromptTokens, f.Upstream.CompletionTokens)
	if r.Settled.CostMicro != wantCost {
		t.Fatalf("settled cost = %d, want %d", r.Settled.CostMicro, wantCost)
	}

	// Generation read-back from the linked store: tokens/cost match, attributed to dev-1.
	gen := f.Generation(t, r.Tenant, r.Settled.GenerationID)
	if gen.InputTokens != f.Upstream.PromptTokens || gen.OutputTokens != f.Upstream.CompletionTokens {
		t.Fatalf("Generation tokens = %d/%d, want %d/%d", gen.InputTokens, gen.OutputTokens, f.Upstream.PromptTokens, f.Upstream.CompletionTokens)
	}
	if gen.CostUSD != r.Settled.CostUSD {
		t.Fatalf("Generation cost = %v, want %v", gen.CostUSD, r.Settled.CostUSD)
	}
	if gen.AccountID != "dev-1" {
		t.Fatalf("Generation account = %q, want dev-1", gen.AccountID)
	}

	// Balance read-back from the same store reflects the debit at the terminus.
	bal := f.Balance(t, r.Tenant)
	if bal.BillingAccountID != "op-root" || bal.BalanceMicro != start-wantCost {
		t.Fatalf("Balance = %+v, want terminus op-root at %d", bal, start-wantCost)
	}
	if f.RecordedEventCount() != 1 {
		t.Fatalf("recorded events = %d, want 1", f.RecordedEventCount())
	}
}

// TestDepletedWalletOptionYields402 proves the fixture serves the conformance
// lane's error setup: a tiny root balance makes Reserve on the nested sub-wallet
// return the oracle 402 with no tokens metered.
func TestDepletedWalletOptionYields402(t *testing.T) {
	f := metertest.New(t, metertest.WithRootBalanceMicro(100)) // $0.0001, below any estimate
	ctx := context.Background()

	tenant, err := f.Meter.Resolve(ctx, metertest.DevKey)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	est, err := f.Meter.EstimateMicro(ctx, tenant, f.Model, 1000)
	if err != nil {
		t.Fatalf("EstimateMicro: %v", err)
	}
	_, err = f.Meter.Reserve(ctx, tenant, est)
	if !errors.Is(err, metering.ErrInsufficient) {
		t.Fatalf("Reserve err = %v, want ErrInsufficient", err)
	}
	if s := metering.HTTPStatus(err); s != http.StatusPaymentRequired {
		t.Fatalf("status = %d, want 402", s)
	}
	if bal := f.TerminusBalanceMicro(t); bal != 100 {
		t.Fatalf("balance after failed Reserve = %d, want 100 (untouched)", bal)
	}
	if f.RecordedEventCount() != 0 {
		t.Fatalf("recorded events = %d, want 0 (no tokens metered)", f.RecordedEventCount())
	}
}

// TestBYOOptionSetsIsBYOK proves the fixture supports per-tenant BYO custody: with
// a BYO secret registered on the leaf, Credential returns it and Settle marks the
// usage is_byok — the opt-in self-host path, still through the linked meter.
func TestBYOOptionSetsIsBYOK(t *testing.T) {
	const byoSecret = "sk-dev1-byo"
	f := metertest.New(t, metertest.WithBYO("dev-1", byoSecret))
	ctx := context.Background()

	tenant, err := f.Meter.Resolve(ctx, metertest.DevKey)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	cred, err := f.Meter.Credential(ctx, tenant, f.Vendor)
	if err != nil {
		t.Fatalf("Credential: %v", err)
	}
	if cred.Secret != byoSecret || !cred.IsBYOK {
		t.Fatalf("Credential = %+v, want BYO secret, is_byok=true", cred)
	}

	r := f.RunMeteredChat(t, metertest.DevKey, chatReq())
	if !r.Settled.IsBYOK {
		t.Fatalf("settled is_byok = false, want true (BYO custody)")
	}
}
