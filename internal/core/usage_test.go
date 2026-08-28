package core_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/metertest"
)

// TestLiveUsageFeedReflectsLinkedLedger is the ground-source DoD for freerouter-1e4: a real
// streamed chat as the NESTED leaf tenant (dev-1) runs through the metered HTTP handler,
// then the tenant reads its just-run request back via GET /api/v1/generation?id= and its
// remaining balance via GET /api/v1/credits — and BOTH numbers come from the in-repo
// metering ledger (nothing is mocked at the meter boundary; only the provider is the mock upstream).
//
// It proves the usage view is a pure READ of the linked store: the generation's cost/tokens
// equal what the stream settled, and the credits balance equals the seeded root balance
// minus exactly that settled cost. freerouter stores neither number.
func TestLiveUsageFeedReflectsLinkedLedger(t *testing.T) {
	f := metertest.New(t)
	h, price := meteredHandler(t, f)
	srv := httptest.NewServer(h)
	defer srv.Close()

	const start = metertest.DefaultRootBalanceMicro
	pt, ct := f.Upstream.PromptTokens, f.Upstream.CompletionTokens
	wantCostUSD := price.CostUSD(pt, ct, 0, 0)
	wantCostMicro := int64(wantCostUSD * 1_000_000)

	// (1) A real streamed chat as the nested tenant. The completion id the client sees IS
	// the seam-minted generation id — the key it reads usage back with (oracle §1.6).
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(streamBody(f.Model)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+metertest.DevKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST chat: %v", err)
	}
	chunks := readSSEChunks(t, resp.Body)
	resp.Body.Close()
	if len(chunks) == 0 {
		t.Fatal("no SSE chunks received")
	}

	var genID string
	var streamedCost float64
	var sawContent bool
	for i := range chunks {
		if chunks[i].ID != "" {
			genID = chunks[i].ID
		}
		if chunks[i].Usage != nil {
			streamedCost = chunks[i].Usage.Cost
		}
		for _, ch := range chunks[i].Choices {
			if ch.Delta.Content != "" {
				sawContent = true
			}
		}
	}
	if !sawContent {
		t.Fatal("stream carried no content deltas")
	}
	if genID == "" {
		t.Fatal("stream chunks carried no completion/generation id to read usage back with")
	}
	if !strings.HasPrefix(genID, "gen-") {
		t.Fatalf("completion id = %q, want the seam-minted generation id (gen-…)", genID)
	}
	if streamedCost != wantCostUSD {
		t.Fatalf("streamed usage cost = %v, want %v (linked settle)", streamedCost, wantCostUSD)
	}

	// (2) GET /api/v1/generation?id= as the same tenant returns the metered cost of THAT
	// request, read from the linked ledger — matching the tokens the provider reported and
	// the cost the seam settled. Nothing freerouter stored.
	gen := getJSON[core.GenerationResponse](t, srv.URL+"/api/v1/generation?id="+genID, metertest.DevKey)
	if gen.Data.ID != genID {
		t.Fatalf("generation id = %q, want %q", gen.Data.ID, genID)
	}
	if gen.Data.TokensPrompt != pt || gen.Data.TokensCompletion != ct {
		t.Fatalf("generation tokens = %d/%d, want %d/%d (ledger)", gen.Data.TokensPrompt, gen.Data.TokensCompletion, pt, ct)
	}
	if gen.Data.TotalCost != wantCostUSD {
		t.Fatalf("generation total_cost = %v, want %v (ledger settle)", gen.Data.TotalCost, wantCostUSD)
	}
	if gen.Data.Model != f.Model {
		t.Fatalf("generation model = %q, want %q", gen.Data.Model, f.Model)
	}

	// (3) GET /api/v1/credits as the same tenant returns the nested sub-wallet's remaining
	// balance — the seeded root balance debited by EXACTLY the settled cost of the one chat.
	credits := getJSON[core.CreditsResponse](t, srv.URL+"/api/v1/credits", metertest.DevKey)
	if credits.Data.BillingAccountID != "op-root" {
		t.Fatalf("credits billing account = %q, want op-root (nested terminus)", credits.Data.BillingAccountID)
	}
	if credits.Data.BalanceMicro != start-wantCostMicro {
		t.Fatalf("credits balance = %d µUSD, want %d (start %d − settled %d)", credits.Data.BalanceMicro, start-wantCostMicro, start, wantCostMicro)
	}
	if want := float64(start-wantCostMicro) / 1_000_000; credits.Data.TotalCredits != want {
		t.Fatalf("credits total_credits = %v USD, want %v", credits.Data.TotalCredits, want)
	}

	// The balance the read surfaces is the SAME as the linked terminus store — the read is
	// not a freerouter-local counter but the ledger itself.
	if got := f.TerminusBalanceMicro(t); got != credits.Data.BalanceMicro {
		t.Fatalf("credits balance %d != linked terminus store %d — read is not backed by the ledger", credits.Data.BalanceMicro, got)
	}
}

// TestUsageEndpointsGuardRails covers the read surface's error contract: an unknown
// generation id is a linked-meter 404, a missing id is a 400, and both reads require a
// resolvable tenant (401 without a Bearer). No freerouter-local table adjudicates any of it.
func TestUsageEndpointsGuardRails(t *testing.T) {
	f := metertest.New(t)
	h, _ := meteredHandler(t, f)
	srv := httptest.NewServer(h)
	defer srv.Close()

	cases := []struct {
		name, url, bearer string
		want              int
	}{
		{"unknown generation id → 404", srv.URL + "/api/v1/generation?id=gen-doesnotexist", metertest.DevKey, http.StatusNotFound},
		{"missing id → 400", srv.URL + "/api/v1/generation", metertest.DevKey, http.StatusBadRequest},
		{"generation without bearer → 401", srv.URL + "/api/v1/generation?id=gen-x", "", http.StatusUnauthorized},
		{"credits without bearer → 401", srv.URL + "/api/v1/credits", "", http.StatusUnauthorized},
		{"credits with unknown key → 401", srv.URL + "/api/v1/credits", "fr-sk-ffffffffffffffffffffffffffffffff", http.StatusUnauthorized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodGet, tc.url, nil)
			if tc.bearer != "" {
				req.Header.Set("Authorization", "Bearer "+tc.bearer)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("GET: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.want)
			}
		})
	}
}

// TestActivityListReflectsLinkedLedger is the ground-source DoD for freerouter-20b: the
// nested leaf tenant runs SEVERAL real streamed chats through the metered handler, then reads
// its activity history back via GET /api/v1/usage — and every row (id, model, tokens, cost)
// plus the summed total come from the in-repo metering ledger, matching what the streams settled
// and the wallet was debited. freerouter stores no activity table; the endpoint is a pure
// seam LIST read (Meter.Usage → UsageQuery.ByAccount over the real SQLite store).
func TestActivityListReflectsLinkedLedger(t *testing.T) {
	f := metertest.New(t)
	h, price := meteredHandler(t, f)
	srv := httptest.NewServer(h)
	defer srv.Close()

	const start = metertest.DefaultRootBalanceMicro
	pt, ct := f.Upstream.PromptTokens, f.Upstream.CompletionTokens
	wantCostUSD := price.CostUSD(pt, ct, 0, 0)
	wantCostMicro := int64(wantCostUSD * 1_000_000)

	const chats = 3
	seen := map[string]bool{}
	for i := 0; i < chats; i++ {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(streamBody(f.Model)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+metertest.DevKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST chat %d: %v", i, err)
		}
		chunks := readSSEChunks(t, resp.Body)
		resp.Body.Close()
		var genID string
		for j := range chunks {
			if chunks[j].ID != "" {
				genID = chunks[j].ID
			}
		}
		if genID == "" {
			t.Fatalf("chat %d: no generation id in stream", i)
		}
		seen[genID] = true
	}
	if len(seen) != chats {
		t.Fatalf("got %d distinct generation ids, want %d", len(seen), chats)
	}

	// GET /api/v1/usage lists every generation this tenant ran, from the linked ledger.
	list := getJSON[core.UsageListResponse](t, srv.URL+"/api/v1/usage", metertest.DevKey)
	if len(list.Data) != chats {
		t.Fatalf("activity list length = %d, want %d", len(list.Data), chats)
	}

	var sumMicro int64
	for _, it := range list.Data {
		if !seen[it.ID] {
			t.Fatalf("activity row id %q was not one of the chats run", it.ID)
		}
		if it.Model != f.Model {
			t.Fatalf("activity row model = %q, want %q", it.Model, f.Model)
		}
		if it.TokensPrompt != pt || it.TokensCompletion != ct {
			t.Fatalf("activity row tokens = %d/%d, want %d/%d (ledger)", it.TokensPrompt, it.TokensCompletion, pt, ct)
		}
		if it.TotalCost != wantCostUSD {
			t.Fatalf("activity row total_cost = %v, want %v (ledger settle)", it.TotalCost, wantCostUSD)
		}
		if it.CreatedAt == "" {
			t.Fatalf("activity row %q has no created_at timestamp", it.ID)
		}
		// The ledger debits in µUSD (ratelimit.USDToMicro truncates), so the meaningful
		// running total is the sum of each row's settled cost in µUSD — matched against the
		// wallet debit below in the same integer units the ledger uses.
		sumMicro += int64(it.TotalCost * 1_000_000)
	}

	// The SUM of the listed settled costs equals the wallet debit: the credits balance is the
	// seeded start minus exactly that sum — the dashboard's running total is the ledger's.
	credits := getJSON[core.CreditsResponse](t, srv.URL+"/api/v1/credits", metertest.DevKey)
	wantBalance := start - int64(chats)*wantCostMicro
	if credits.Data.BalanceMicro != wantBalance {
		t.Fatalf("credits balance = %d µUSD, want %d (start %d − %d chats × %d)", credits.Data.BalanceMicro, wantBalance, start, chats, wantCostMicro)
	}
	if want := int64(chats) * wantCostMicro; sumMicro != want {
		t.Fatalf("summed activity cost = %d µUSD, want %d (%d × settled)", sumMicro, want, chats)
	}
	// sum(settled) == wallet debit — both sourced from the same linked ledger, in µUSD.
	if debitMicro := start - credits.Data.BalanceMicro; debitMicro != sumMicro {
		t.Fatalf("wallet debit %d µUSD != summed activity cost %d µUSD — dashboard total is not the ledger's", debitMicro, sumMicro)
	}
}

// TestActivityListGuardRails covers the list read's error contract: a bad limit is a 400,
// and the read requires a resolvable tenant (401 without a Bearer). No freerouter-local
// table adjudicates any of it.
func TestActivityListGuardRails(t *testing.T) {
	f := metertest.New(t)
	h, _ := meteredHandler(t, f)
	srv := httptest.NewServer(h)
	defer srv.Close()

	cases := []struct {
		name, url, bearer string
		want              int
	}{
		{"usage without bearer → 401", srv.URL + "/api/v1/usage", "", http.StatusUnauthorized},
		{"usage with unknown key → 401", srv.URL + "/api/v1/usage", "fr-sk-ffffffffffffffffffffffffffffffff", http.StatusUnauthorized},
		{"non-numeric limit → 400", srv.URL + "/api/v1/usage?limit=abc", metertest.DevKey, http.StatusBadRequest},
		{"non-positive limit → 400", srv.URL + "/api/v1/usage?limit=0", metertest.DevKey, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodGet, tc.url, nil)
			if tc.bearer != "" {
				req.Header.Set("Authorization", "Bearer "+tc.bearer)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("GET: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.want)
			}
		})
	}
}

// getJSON GETs an authenticated usage endpoint and decodes it, failing on any non-200.
func getJSON[T any](t *testing.T, url, bearer string) T {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: status = %d, want 200", url, resp.StatusCode)
	}
	var out T
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode %s: %v", url, err)
	}
	return out
}
