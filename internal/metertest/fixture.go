// Package metertest is freerouter's reusable TEST FIXTURE over the in-repo metering
// meter (github.com/3dl-dev/freerouter/metering, in-process — not a service). It
// wraps metering.Open over a REAL, DURABLE SQLite file (freerouter-80f: the default
// durable path is SQLite, not an in-memory map — every lane's metering now settles
// against real storage) with freerouter-level provisioning (a nested tenant tree
// op-root→team→dev), a mock OpenAI-compatible upstream, and a "drive a metered chat
// through the seam" helper, exposing the handles the routing (freerouter-ffa),
// conformance (freerouter-2a5), and e2e (freerouter-569) lanes reuse so setup is
// built once. The SQLite file lives under t.TempDir and is closed on t.Cleanup.
//
// It reimplements NO metering: every billing decision is a call on freerouter's
// seam (internal/meter.Meter), whose implementation is the in-repo metering library's
// reserve→settle→record spine. Nothing is mocked at the meter boundary; only the
// provider (upstream) is a stand-in, so no external secret is needed.
//
// This is test-only infrastructure. It imports "testing" and is meant to be
// IMPORTED by _test.go files in the routing / conformance / e2e packages; it is
// never linked into a production binary.
package metertest

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/core"
	frmeter "github.com/3dl-dev/freerouter/internal/meter"
)

// Default provisioning values. Callers override via Options.
const (
	// DevKey is the well-formed freerouter Bearer key minted to the leaf tenant (dev-1).
	DevKey = "fr-sk-0123456789abcdef0123456789abcdef"
	// DefaultModel is the catalog model priced in the fixture.
	DefaultModel = "gpt-x"
	// DefaultVendor is the provider the mock upstream stands in for.
	DefaultVendor = "openai"
	// DefaultRootBalanceMicro is the op-root prepaid sub-wallet balance ($5.00).
	DefaultRootBalanceMicro = 5_000_000
	// OperatorSecret is the operator-root provider credential (custody at the root).
	OperatorSecret = "sk-operator-secret"

	rootAccountID = "op-root"
	teamAccountID = "team-a"
	devAccountID  = "dev-1"
)

// Tenant is a provisioned node handle the lanes assert against. Bearer is empty
// for interior nodes that hold no minted key.
type Tenant struct {
	AccountID string
	Parent    string
	Bearer    string
}

// Fixture is the shared test harness: the linked in-memory meter behind
// freerouter's seam, a provisioned nested tenant tree, a mock provider, and the
// pricing the seam computes cost against.
type Fixture struct {
	// Meter is freerouter's seam, backed by the linked *metering.Meter. Drive the
	// egress lifecycle (Resolve→Reserve→Credential→Settle/Release) and read surface
	// (Balance/Generation) through this — never around it.
	Meter frmeter.Meter
	// Runtime is the in-repo metering-library meter harness over a REAL SQLite backend, exposed
	// for store inspection in asserts (balances, recorded events). It is the metering library's
	// real durable stores, not a mock — reads hit the same SQLite file the seam wrote.
	Runtime *metering.Runtime
	// Upstream is the mock OpenAI-compatible provider egress targets.
	Upstream *Upstream

	// Provisioned tenant tree: Root (billing terminus, prepaid) → Team → Dev1 (leaf,
	// holds DevKey; its spend debits Root's nested sub-wallet).
	Root Tenant
	Team Tenant
	Dev1 Tenant

	// Model / Vendor the fixture priced and credentialed.
	Model  string
	Vendor string

	price metering.Price
}

type config struct {
	rootBalanceMicro int64
	model            string
	vendor           string
	price            metering.Price
	dailyBudgetUSD   int
	monthlyBudgetUSD int
	keyRPM           int               // per-key requests/min cap (0 = unlimited)
	keyTPM           int               // per-key tokens/min cap (0 = unlimited)
	byo              map[string]string // accountID -> secret (per-tenant BYO for the vendor)
}

// Option customizes a Fixture at construction.
type Option func(*config)

// WithRootBalanceMicro sets the op-root prepaid sub-wallet balance (µUSD). Use a
// tiny value to exercise the depleted-wallet (402) path.
func WithRootBalanceMicro(micro int64) Option {
	return func(c *config) { c.rootBalanceMicro = micro }
}

// WithModel sets the catalog model id the fixture prices and credentials.
func WithModel(model string) Option { return func(c *config) { c.model = model } }

// WithPrice sets the per-MTok rates for the fixture's model.
func WithPrice(p metering.Price) Option { return func(c *config) { c.price = p } }

// WithDailyBudgetUSD caps the leaf key's daily spend (whole USD; 0 = unlimited) to
// exercise the budget-cap (402) path.
func WithDailyBudgetUSD(usd int) Option { return func(c *config) { c.dailyBudgetUSD = usd } }

// WithMonthlyBudgetUSD caps the leaf key's monthly spend (whole USD; 0 = unlimited).
func WithMonthlyBudgetUSD(usd int) Option { return func(c *config) { c.monthlyBudgetUSD = usd } }

// WithKeyRateLimit sets the leaf key's per-key RPM/TPM rate caps (0 = unlimited) to
// exercise the rate-limit (429) path (parity epic #10).
func WithKeyRateLimit(rpm, tpm int) Option {
	return func(c *config) { c.keyRPM, c.keyTPM = rpm, tpm }
}

// WithBYO registers a per-tenant BYO provider secret for the fixture's vendor,
// scoping custody to that node (opt-in self-host, is_byok=true at settle).
func WithBYO(accountID, secret string) Option {
	return func(c *config) {
		if c.byo == nil {
			c.byo = map[string]string{}
		}
		c.byo[accountID] = secret
	}
}

// New boots the linked in-memory meter, provisions the nested tenant tree, prices
// the model, registers the operator credential, and starts the mock upstream. The
// upstream is closed automatically via t.Cleanup.
func New(t testing.TB, opts ...Option) *Fixture {
	t.Helper()
	cfg := config{
		rootBalanceMicro: DefaultRootBalanceMicro,
		model:            DefaultModel,
		vendor:           DefaultVendor,
		price:            metering.Price{InputPerMTok: 3.0, OutputPerMTok: 15.0},
	}
	for _, o := range opts {
		o(&cfg)
	}

	ctx := context.Background()
	// REAL durable backend: a SQLite file under the test's temp dir, closed on cleanup.
	// This is the flip to SQLite as the default durable path — nothing in-memory.
	dbPath := filepath.Join(t.TempDir(), "meter.db")
	d, err := metering.Open(metering.RuntimeConfig{Backend: metering.BackendSQLite, DSN: dbPath})
	if err != nil {
		t.Fatalf("metertest: open sqlite meter: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	// Nested tree: op-root (billing terminus, prepaid) → team-a → dev-1 (leaf key).
	if err := d.SeedBillingRoot(ctx, rootAccountID, "sandbox", 0, cfg.rootBalanceMicro); err != nil {
		t.Fatalf("metertest: seed billing root: %v", err)
	}
	if err := d.SeedChild(ctx, teamAccountID, rootAccountID); err != nil {
		t.Fatalf("metertest: seed team: %v", err)
	}
	if err := d.SeedChild(ctx, devAccountID, teamAccountID); err != nil {
		t.Fatalf("metertest: seed dev: %v", err)
	}
	if err := d.MintKey(ctx, DevKey, devAccountID, teamAccountID, metering.RoleTenant, cfg.dailyBudgetUSD, cfg.monthlyBudgetUSD, metering.WithRateLimit(cfg.keyRPM, cfg.keyTPM)); err != nil {
		t.Fatalf("metertest: mint key: %v", err)
	}
	d.SetPrice(cfg.model, cfg.price)
	d.SetOperatorCredential(cfg.vendor, OperatorSecret)
	for acct, secret := range cfg.byo {
		d.RegisterBYO(acct, cfg.vendor, secret)
	}

	up := NewUpstream()
	t.Cleanup(up.Close)

	return &Fixture{
		Meter:    d.Meter,
		Runtime:  d,
		Upstream: up,
		Root:     Tenant{AccountID: rootAccountID, Parent: "", Bearer: ""},
		Team:     Tenant{AccountID: teamAccountID, Parent: rootAccountID, Bearer: ""},
		Dev1:     Tenant{AccountID: devAccountID, Parent: teamAccountID, Bearer: DevKey},
		Model:    cfg.model,
		Vendor:   cfg.vendor,
		price:    cfg.price,
	}
}

// ChatResult is the outcome of a metered chat driven through the seam.
type ChatResult struct {
	Tenant      frmeter.TenantRef
	Reservation frmeter.Reservation
	Credential  frmeter.Credential
	// Response is the mock provider's OpenAI-compatible completion (the token counts
	// the meter settled against came from here — the provider result, not invented).
	Response core.ChatCompletionResponse
	// Settled is the seam's authoritative settled cost + is_byok.
	Settled frmeter.SettledUsage
	// EstMicro is the amount reserved (pre-decremented) before egress.
	EstMicro int64
}

// RunMeteredChat drives one metered chat completion THROUGH freerouter's seam,
// in-process, exactly as the real egress path will:
//
//	Resolve(bearer) → EstimateMicro → Reserve (pre-decrement the nested sub-wallet)
//	→ Credential (materialize the provider secret at egress) → call the mock
//	upstream with that credential → Settle (debit the actual cost + record the usage
//	event into the linked meter's store).
//
// Nothing is mocked at the meter boundary; only the provider is the mock upstream.
// Any error at the seam or upstream fails the test — this is the happy-path helper
// the routing/e2e lanes reuse. For the 402/401 paths, drive f.Meter directly.
func (f *Fixture) RunMeteredChat(t testing.TB, bearer string, req core.ChatCompletionRequest) ChatResult {
	t.Helper()
	if req.Model == "" {
		req.Model = f.Model
	}
	return DriveChat(t, f.Meter, f.Upstream, f.Vendor, bearer, req)
}

// DriveChat drives one metered chat completion THROUGH the given seam and mock
// upstream, in-process, exactly as RunMeteredChat does but for an arbitrary tenant
// (bearer) and meter — so callers driving a PROVISIONED tenant (signup flow) or a
// reopened durable runtime can reuse the same Resolve→Reserve→Credential→upstream→
// Settle lifecycle. Nothing is mocked at the meter boundary.
func DriveChat(t testing.TB, meter frmeter.Meter, up *Upstream, vendor, bearer string, req core.ChatCompletionRequest) ChatResult {
	t.Helper()
	ctx := context.Background()

	tenant, err := meter.Resolve(ctx, bearer)
	if err != nil {
		t.Fatalf("metertest: Resolve: %v", err)
	}
	est, err := meter.EstimateMicro(ctx, tenant, req.Model, estimateInputTokens(req))
	if err != nil {
		t.Fatalf("metertest: EstimateMicro: %v", err)
	}
	res, err := meter.Reserve(ctx, tenant, est)
	if err != nil {
		t.Fatalf("metertest: Reserve: %v", err)
	}
	cred, err := meter.Credential(ctx, tenant, vendor)
	if err != nil {
		meter.Release(ctx, res) //nolint:errcheck // best-effort refund on egress-setup failure
		t.Fatalf("metertest: Credential: %v", err)
	}

	resp, err := callUpstream(ctx, up, cred, req)
	if err != nil {
		meter.Release(ctx, res) //nolint:errcheck
		t.Fatalf("metertest: upstream call: %v", err)
	}

	u := metering.Usage{
		InputTokens:  resp.Usage.PromptTokens,
		OutputTokens: resp.Usage.CompletionTokens,
		ModelID:      req.Model,
		Vendor:       vendor,
	}
	settled, err := meter.Settle(ctx, res, u)
	if err != nil {
		t.Fatalf("metertest: Settle: %v", err)
	}

	return ChatResult{
		Tenant:      tenant,
		Reservation: res,
		Credential:  cred,
		Response:    resp,
		Settled:     settled,
		EstMicro:    est,
	}
}

// callUpstream POSTs the request to the mock provider, carrying the materialized
// credential as a Bearer — proving custody rides out at egress and only there.
func callUpstream(ctx context.Context, up *Upstream, cred frmeter.Credential, req core.ChatCompletionRequest) (core.ChatCompletionResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return core.ChatCompletionResponse{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, up.URL()+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return core.ChatCompletionResponse{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+cred.Secret)

	httpResp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		return core.ChatCompletionResponse{}, err
	}
	defer httpResp.Body.Close()

	var resp core.ChatCompletionResponse
	if err := json.NewDecoder(httpResp.Body).Decode(&resp); err != nil {
		return core.ChatCompletionResponse{}, err
	}
	return resp, nil
}

// CostMicro is the fixture's authoritative cost for a token count, using the linked
// pricing formula — the same number the seam settles. Callers assert against this
// rather than recomputing a formula.
func (f *Fixture) CostMicro(inputTokens, outputTokens int) int64 {
	return int64(f.price.CostUSD(inputTokens, outputTokens, 0, 0) * 1_000_000)
}

// TerminusBalanceMicro reads the op-root billing-terminus balance straight from the
// linked store — for pre/post-decrement assertions around Reserve/Settle.
func (f *Fixture) TerminusBalanceMicro(t testing.TB) int64 {
	t.Helper()
	rec, err := f.Runtime.Balances.GetBalance(context.Background(), rootAccountID)
	if err != nil {
		t.Fatalf("metertest: terminus balance: %v", err)
	}
	return rec.BalanceMicro
}

// Balance reads a tenant's nested sub-wallet balance through the seam.
func (f *Fixture) Balance(t testing.TB, tenant frmeter.TenantRef) frmeter.Balance {
	t.Helper()
	b, err := f.Meter.Balance(context.Background(), tenant)
	if err != nil {
		t.Fatalf("metertest: Balance: %v", err)
	}
	return b
}

// Generation reads back a recorded usage event through the seam.
func (f *Fixture) Generation(t testing.TB, tenant frmeter.TenantRef, generationID string) frmeter.GenerationRecord {
	t.Helper()
	g, err := f.Meter.Generation(context.Background(), tenant, generationID)
	if err != nil {
		t.Fatalf("metertest: Generation: %v", err)
	}
	return g
}

// RecordedEventCount is the number of usage events in the linked meter's store
// (read back from the real SQLite store).
func (f *Fixture) RecordedEventCount() int {
	return len(f.Runtime.RecordedEvents())
}

// estimateInputTokens is a trivial pre-call token estimate (word count across the
// messages). It only sizes the reservation, which Settle refunds down to actual, so
// approximation is fine — the fixture computes no billed prices.
func estimateInputTokens(req core.ChatCompletionRequest) int {
	n := 0
	for _, m := range req.Messages {
		n += len(strings.Fields(string(m.Content)))
	}
	if n == 0 {
		n = 1
	}
	return n
}
