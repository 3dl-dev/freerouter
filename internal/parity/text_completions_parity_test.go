package parity_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/metertest"
	"github.com/3dl-dev/freerouter/internal/parity"
)

// text_completions_parity_test.go covers the legacy /completions surface.
//
// UNVERIFIED-VS-ORACLE (documented): the captured OpenRouter OpenAPI fixture does NOT declare a
// legacy POST /completions path (it has /chat/completions + /embeddings only), so there is no
// oracle schema to derive from. Per the mandate, this endpoint is conformed to the
// OpenAI-compatible text_completion contract instead, and asserted structurally here. This test
// FIRST proves the oracle really lacks /completions (so the OpenAI-shape fallback is justified,
// not a silent gap), then asserts the emitted envelope against the OpenAI text_completion shape.

// TestTextCompletions_OracleLacksCompletionsPath documents WHY /completions is OpenAI-shape:
// the oracle openapi declares no legacy /completions path. If a future re-capture adds one, this
// fails — a signal to upgrade the assertions below from OpenAI-shape to oracle-derived.
func TestTextCompletions_OracleLacksCompletionsPath(t *testing.T) {
	openapi, err := parity.LoadOpenAPI()
	if err != nil {
		t.Fatalf("load oracle openapi: %v", err)
	}
	// ResponseSchemaNode returns nil when the path/method is absent from the spec.
	if node := openapi.ResponseSchemaNode("/completions", "post"); node != nil {
		t.Fatal("oracle openapi NOW declares POST /completions — upgrade this test to oracle-derived assertions (it was OpenAI-shape because the oracle lacked it)")
	}
	// Sanity: the paths the oracle DOES declare are still present, so this is a real absence.
	if node := openapi.ResponseSchemaNode("/chat/completions", "post"); node == nil {
		t.Fatal("oracle openapi unexpectedly lacks /chat/completions — fixture may be broken")
	}
}

// TestTextCompletions_OpenAIShape asserts a real metered legacy completion conforms to the
// OpenAI text_completion contract: object "text_completion", choices[].text (a string, no chat
// `message`), and a usage envelope carrying the standard token counts plus the moat cost/is_byok.
func TestTextCompletions_OpenAIShape(t *testing.T) {
	f := metertest.New(t)
	h := core.NewHandler(core.Config{
		Meter:   f.Meter,
		Catalog: f.Catalog(t),
		Now:     func() time.Time { return time.Unix(1700000000, 0) },
		NewID:   func() string { return "cmpl-parity" },
	})
	srv := httptest.NewServer(h)
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/completions",
		strings.NewReader(`{"model":"`+metertest.DefaultModel+`","prompt":"hello legacy world","max_tokens":16}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+metertest.DevKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /completions: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var obj map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&obj); err != nil {
		t.Fatalf("decode: %v", err)
	}

	if obj["object"] != "text_completion" {
		t.Errorf("object = %v, want text_completion (OpenAI legacy shape)", obj["object"])
	}
	choices, ok := obj["choices"].([]any)
	if !ok || len(choices) == 0 {
		t.Fatalf("no choices[]: %v", obj["choices"])
	}
	c0, _ := choices[0].(map[string]any)
	if _, isString := c0["text"].(string); !isString {
		t.Errorf("choices[0].text is not a string: %T (OpenAI text_completion requires `text`)", c0["text"])
	}
	if _, hasMessage := c0["message"]; hasMessage {
		t.Error("choices[0] carries a chat `message` field — legacy completions must use `text`")
	}
	if _, hasFinish := c0["finish_reason"]; !hasFinish {
		t.Error("choices[0] missing finish_reason")
	}
	usage, ok := obj["usage"].(map[string]any)
	if !ok {
		t.Fatalf("usage is not an object: %T", obj["usage"])
	}
	for _, k := range []string{"prompt_tokens", "completion_tokens", "total_tokens", "cost", "is_byok"} {
		if _, ok := usage[k]; !ok {
			t.Errorf("usage missing %q (OpenAI token envelope + moat cost/is_byok)", k)
		}
	}
}
