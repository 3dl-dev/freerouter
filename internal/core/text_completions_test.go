package core_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/3dl-dev/freerouter/internal/metertest"
)

// text_completions_test.go proves the legacy /completions surface: a prompt request is
// translated into the chat metered path, routed + metered (ledger debited once) exactly like a
// chat completion, and reshaped to the legacy text_completion envelope (choices[].text). An
// unknown model is a clean 404.

func textPost(t *testing.T, srv *httptest.Server, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+metertest.DevKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	return resp
}

// TestTextCompletions_MeteredTextShape: a prompt routes through the metered chat path and
// returns object:"text_completion" with choices[].text, metered exactly once at the served
// endpoint's price.
func TestTextCompletions_MeteredTextShape(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary)

	start := f.TerminusBalanceMicro(t)
	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()

	resp := textPost(t, srv, `{"model":"`+fbModel+`","prompt":"hello nested metered world","max_tokens":16}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out["object"] != "text_completion" {
		t.Fatalf("object = %v, want text_completion", out["object"])
	}
	choices, _ := out["choices"].([]any)
	if len(choices) != 1 {
		t.Fatalf("choices len = %d, want 1", len(choices))
	}
	c0, _ := choices[0].(map[string]any)
	if _, isString := c0["text"].(string); !isString {
		t.Fatalf("choices[0].text is not a string: %T", c0["text"])
	}
	if c0["text"] != "hello from fake" {
		t.Fatalf("choices[0].text = %q, want the served content", c0["text"])
	}
	if _, hasMessage := c0["message"]; hasMessage {
		t.Fatal("legacy text completion must NOT carry a chat `message` field")
	}
	usage, _ := out["usage"].(map[string]any)
	if usage == nil || usage["cost"] != costUSD(primaryPrice) {
		t.Fatalf("usage.cost = %v, want %v", usage["cost"], costUSD(primaryPrice))
	}

	if primary.callCount() != 1 {
		t.Fatalf("primary calls = %d, want 1", primary.callCount())
	}
	events := f.Runtime.RecordedEvents()
	if len(events) != 1 || events[0].Provider != primaryVendor {
		t.Fatalf("settled = %+v, want one event vendor=%s", events, primaryVendor)
	}
	wantMicro := int64(costUSD(primaryPrice) * 1_000_000)
	if got := start - f.TerminusBalanceMicro(t); got != wantMicro {
		t.Fatalf("wallet delta = %d micro, want %d (exactly one settle)", got, wantMicro)
	}
}

// TestTextCompletions_UnknownModel_404: a prompt for a model with no endpoint is a clean 404.
func TestTextCompletions_UnknownModel_404(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary)

	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()

	resp := textPost(t, srv, `{"model":"nope/unknown","prompt":"hello"}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (unknown model)", resp.StatusCode)
	}
	if n := len(f.Runtime.RecordedEvents()); n != 0 {
		t.Fatalf("events = %d, want 0", n)
	}
}

// TestTextCompletions_MissingPrompt_400: a request without a prompt is a 400.
func TestTextCompletions_MissingPrompt_400(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	cat := fbCatalog(t, &fakeProvider{vendor: primaryVendor, chatResp: goodResp(1, 1)})
	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()

	resp := textPost(t, srv, `{"model":"`+fbModel+`"}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (prompt required)", resp.StatusCode)
	}
}

// TestTextCompletions_Streaming: a streaming prompt emits legacy text_completion chunks
// (object:"text_completion", choices[].text) and a terminal usage chunk, metered once.
func TestTextCompletions_Streaming(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	primary := &fakeProvider{vendor: primaryVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary)

	srv := httptest.NewServer(fbHandler(f, cat))
	defer srv.Close()

	resp := textPost(t, srv, `{"model":"`+fbModel+`","prompt":"hello world","stream":true}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}
	body, _ := io.ReadAll(resp.Body)
	s := string(body)
	if !strings.Contains(s, `"object":"text_completion"`) {
		t.Fatalf("stream carried no text_completion chunk:\n%s", s)
	}
	if !strings.Contains(s, `"text":"hello"`) {
		t.Fatalf("stream carried no text delta:\n%s", s)
	}
	if !strings.Contains(s, `"usage"`) {
		t.Fatalf("stream carried no terminal usage chunk:\n%s", s)
	}
	if !strings.Contains(s, "[DONE]") {
		t.Fatalf("stream never terminated with [DONE]:\n%s", s)
	}
	events := f.Runtime.RecordedEvents()
	if len(events) != 1 {
		t.Fatalf("events = %d, want 1 (metered once)", len(events))
	}
}
