package core_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/metertest"
)

// caching_test.go proves parity epic #4 prompt-caching ACCOUNTING end-to-end over the real
// core handler + linked meter (nothing mocked at the meter boundary): a provider that reports
// cached prompt tokens is billed the cache DISCOUNT (cached prefix priced at the cache-read
// rate, not full input), the response usage surfaces the cache split shaped to the oracle, and
// the six metering-correctness invariants are untouched (exactly one settle at the discounted
// cost, wallet moves by exactly that).

// cachePrice makes the cache discount observable: a cached input token costs 10× less than a
// full input token, so a mostly-cached prompt is dramatically cheaper than the same tokens at
// full price. Output has no cache dimension.
var cachePrice = metering.Price{
	InputPerMTok:      10.0,
	OutputPerMTok:     20.0,
	CacheReadPerMTok:  1.0,  // 10× cheaper than full input — the discount
	CacheWritePerMTok: 12.5, // cache-write premium
}

// cachedResp is a non-streaming completion whose usage reports a cached prefix. promptTokens is
// the OpenAI-INCLUSIVE prompt count (it counts the cached prefix), matching a real upstream.
func cachedResp(promptTokens, completionTokens, cacheRead, cacheWrite int) *adapter.ChatResponse {
	return &adapter.ChatResponse{
		ID:     "fake-cmpl-cache",
		Object: "chat.completion",
		Model:  fbModel,
		Choices: []adapter.Choice{{
			Index:        0,
			Message:      adapter.Message{Role: "assistant", Content: adapter.TextContent("cached hello")},
			FinishReason: "stop",
		}},
		Usage: &adapter.Usage{
			PromptTokens:     promptTokens,
			CompletionTokens: completionTokens,
			TotalTokens:      promptTokens + completionTokens,
			CacheReadTokens:  cacheRead,
			CacheWriteTokens: cacheWrite,
		},
	}
}

// TestCaching_DiscountPricedAndSurfaced: a provider returns prompt=1000 with 800 cached. The
// meter must price the 800 cached tokens at the cache-read rate (not full input) — a strictly
// cheaper settle than all-full-price — and the response usage must surface the cache split
// (prompt_tokens_details.cached_tokens) with the discounted cost. Exactly one settle; the
// wallet moves by exactly the discounted amount.
func TestCaching_DiscountPricedAndSurfaced(t *testing.T) {
	f := metertest.New(t)
	f.Runtime.SetPrice(fbModel, cachePrice)
	f.Runtime.SetPrice(primaryVendor+"|"+fbModel, cachePrice)
	f.Runtime.SetOperatorCredential(primaryVendor, "sk-primary")

	const promptTok, complTok, cacheRead = 1000, 500, 800
	primary := &fakeProvider{vendor: primaryVendor, chatResp: cachedResp(promptTok, complTok, cacheRead, 0)}
	cat := fbCatalog(t, primary)

	start := f.TerminusBalanceMicro(t)
	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()

	resp := fbPost(t, srv, fbBody([]string{primaryVendor}, nil, false, nil))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	usage, _ := out["usage"].(map[string]any)
	if usage == nil {
		t.Fatal("no usage envelope")
	}

	// The DISCOUNT: cached prefix (800) priced at cache-read rate, only 200 at full input.
	wantDiscounted := cachePrice.CostUSD(promptTok-cacheRead, complTok, cacheRead, 0)
	fullPrice := cachePrice.CostUSD(promptTok, complTok, 0, 0)
	if !(wantDiscounted < fullPrice) {
		t.Fatalf("test misconfigured: discounted %v not < full %v", wantDiscounted, fullPrice)
	}
	if got := usage["cost"].(float64); got != wantDiscounted {
		t.Fatalf("usage.cost = %v, want %v (cache-read discount, NOT full price %v)", got, wantDiscounted, fullPrice)
	}

	// Response usage surfaces the cache split shaped to the oracle ChatUsage.prompt_tokens_details.
	if pt := usage["prompt_tokens"].(float64); pt != promptTok {
		t.Fatalf("usage.prompt_tokens = %v, want %d (oracle-inclusive of the cached prefix)", pt, promptTok)
	}
	details, ok := usage["prompt_tokens_details"].(map[string]any)
	if !ok {
		t.Fatalf("usage.prompt_tokens_details absent/not an object: %T", usage["prompt_tokens_details"])
	}
	if cached := details["cached_tokens"].(float64); cached != cacheRead {
		t.Fatalf("prompt_tokens_details.cached_tokens = %v, want %d", cached, cacheRead)
	}

	// Exactly ONE settle, at the discounted cost, carrying the cache token counts.
	events := f.Runtime.RecordedEvents()
	if len(events) != 1 {
		t.Fatalf("recorded events = %d, want exactly 1", len(events))
	}
	if events[0].CostUSD != wantDiscounted {
		t.Fatalf("settled cost = %v, want %v (discounted)", events[0].CostUSD, wantDiscounted)
	}
	if events[0].CacheReadTokens != cacheRead {
		t.Fatalf("settled CacheReadTokens = %d, want %d", events[0].CacheReadTokens, cacheRead)
	}
	if events[0].InputTokens != promptTok-cacheRead {
		t.Fatalf("settled InputTokens = %d, want %d (billed input = prompt − cached)", events[0].InputTokens, promptTok-cacheRead)
	}
	// Wallet moved by EXACTLY the discounted cost — the discount is real money, once.
	wantMicro := int64(wantDiscounted * 1_000_000)
	if got := start - f.TerminusBalanceMicro(t); got != wantMicro {
		t.Fatalf("wallet delta = %d micro, want %d (one settle at the discounted price)", got, wantMicro)
	}
}

// TestCaching_NoCacheUnchanged: a provider that reports NO cache activity settles at full price
// and emits NO prompt_tokens_details — the envelope is byte-identical to the pre-epic-#4 shape,
// so caching accounting is strictly additive.
func TestCaching_NoCacheUnchanged(t *testing.T) {
	f := metertest.New(t)
	f.Runtime.SetPrice(fbModel, cachePrice)
	f.Runtime.SetPrice(primaryVendor+"|"+fbModel, cachePrice)
	f.Runtime.SetOperatorCredential(primaryVendor, "sk-primary")

	primary := &fakeProvider{vendor: primaryVendor, chatResp: cachedResp(1000, 500, 0, 0)}
	cat := fbCatalog(t, primary)

	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()
	resp := fbPost(t, srv, fbBody([]string{primaryVendor}, nil, false, nil))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	usage, _ := out["usage"].(map[string]any)
	if _, present := usage["prompt_tokens_details"]; present {
		t.Fatalf("prompt_tokens_details present on a non-caching response: %v", usage["prompt_tokens_details"])
	}
	if got := usage["cost"].(float64); got != cachePrice.CostUSD(1000, 500, 0, 0) {
		t.Fatalf("usage.cost = %v, want full price %v", got, cachePrice.CostUSD(1000, 500, 0, 0))
	}
}

// TestCaching_StreamSurfacesDiscount: the same discount + cache-split surface on the STREAMING
// terminal usage chunk (the fake's default stream emits role+content then the usage chunk).
func TestCaching_StreamSurfacesDiscount(t *testing.T) {
	f := metertest.New(t)
	f.Runtime.SetPrice(fbModel, cachePrice)
	f.Runtime.SetPrice(primaryVendor+"|"+fbModel, cachePrice)
	f.Runtime.SetOperatorCredential(primaryVendor, "sk-primary")

	const promptTok, complTok, cacheRead = 1000, 500, 800
	primary := &fakeProvider{vendor: primaryVendor, chatResp: cachedResp(promptTok, complTok, cacheRead, 0)}
	cat := fbCatalog(t, primary)

	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()
	resp := fbPost(t, srv, fbBody([]string{primaryVendor}, nil, true, nil))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	chunks := readSSEChunks(t, resp.Body)
	var final *core.ChatCompletionChunk
	for i := range chunks {
		if chunks[i].Usage != nil {
			final = &chunks[i]
		}
	}
	if final == nil {
		t.Fatal("no terminal usage chunk")
	}
	wantDiscounted := cachePrice.CostUSD(promptTok-cacheRead, complTok, cacheRead, 0)
	if final.Usage.Cost != wantDiscounted {
		t.Fatalf("stream settled cost = %v, want %v (discount)", final.Usage.Cost, wantDiscounted)
	}
	if final.Usage.PromptTokensDetails == nil || final.Usage.PromptTokensDetails.CachedTokens != cacheRead {
		t.Fatalf("stream usage prompt_tokens_details = %+v, want cached_tokens=%d", final.Usage.PromptTokensDetails, cacheRead)
	}
}
