package adapter

import (
	"encoding/json"
	"testing"
)

// usage_cache_test.go proves Usage.UnmarshalJSON normalizes both upstream cache-token dialects
// (parity epic #4) onto one invariant: PromptTokens is INCLUSIVE of CacheReadTokens, so the
// router can split billed-input = PromptTokens − CacheReadTokens uniformly.

func TestUsageUnmarshal_OpenAICacheDetails(t *testing.T) {
	// OpenAI / DeepInfra / OpenRouter: prompt_tokens already includes the cached prefix.
	raw := `{"prompt_tokens":1000,"completion_tokens":500,"total_tokens":1500,
		"prompt_tokens_details":{"cached_tokens":800,"cache_write_tokens":40}}`
	var u Usage
	if err := json.Unmarshal([]byte(raw), &u); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if u.PromptTokens != 1000 { // left inclusive, unchanged
		t.Fatalf("PromptTokens = %d, want 1000 (inclusive, unchanged)", u.PromptTokens)
	}
	if u.CacheReadTokens != 800 {
		t.Fatalf("CacheReadTokens = %d, want 800", u.CacheReadTokens)
	}
	if u.CacheWriteTokens != 40 {
		t.Fatalf("CacheWriteTokens = %d, want 40", u.CacheWriteTokens)
	}
	if u.CompletionTokens != 500 || u.TotalTokens != 1500 {
		t.Fatalf("completion/total = %d/%d, want 500/1500", u.CompletionTokens, u.TotalTokens)
	}
}

func TestUsageUnmarshal_AnthropicNative(t *testing.T) {
	// Anthropic-native: input_tokens EXCLUDES the cache; normalize to inclusive PromptTokens.
	raw := `{"input_tokens":200,"output_tokens":500,
		"cache_read_input_tokens":800,"cache_creation_input_tokens":40}`
	var u Usage
	if err := json.Unmarshal([]byte(raw), &u); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if u.PromptTokens != 1000 { // 200 non-cached input + 800 cache read = inclusive 1000
		t.Fatalf("PromptTokens = %d, want 1000 (input 200 + cache-read 800, normalized inclusive)", u.PromptTokens)
	}
	if u.CacheReadTokens != 800 {
		t.Fatalf("CacheReadTokens = %d, want 800", u.CacheReadTokens)
	}
	if u.CacheWriteTokens != 40 {
		t.Fatalf("CacheWriteTokens = %d, want 40 (cache_creation)", u.CacheWriteTokens)
	}
	if u.CompletionTokens != 500 {
		t.Fatalf("CompletionTokens = %d, want 500", u.CompletionTokens)
	}
	// billed-input the router will compute = PromptTokens − CacheReadTokens = 200 (the full-rate part).
	if u.PromptTokens-u.CacheReadTokens != 200 {
		t.Fatalf("billed-input split = %d, want 200", u.PromptTokens-u.CacheReadTokens)
	}
}

func TestUsageUnmarshal_NoCacheUnchanged(t *testing.T) {
	// A plain usage envelope decodes exactly as before — zero cache buckets.
	raw := `{"prompt_tokens":10,"completion_tokens":15,"total_tokens":25}`
	var u Usage
	if err := json.Unmarshal([]byte(raw), &u); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if u.CacheReadTokens != 0 || u.CacheWriteTokens != 0 {
		t.Fatalf("cache buckets = %d/%d, want 0/0", u.CacheReadTokens, u.CacheWriteTokens)
	}
	if u.PromptTokens != 10 || u.CompletionTokens != 15 || u.TotalTokens != 25 {
		t.Fatalf("envelope = %d/%d/%d, want 10/15/25", u.PromptTokens, u.CompletionTokens, u.TotalTokens)
	}
}
