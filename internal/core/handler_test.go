package core

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// newTestHandler builds the real handler with deterministic id/clock. Nothing at
// the boundary under test is mocked — requests go through the actual ServeMux and
// the actual handlers.
func newTestHandler() http.Handler {
	return NewHandler(Config{
		Now:   func() time.Time { return time.Unix(1700000000, 0) },
		NewID: func() string { return "chatcmpl-test" },
	})
}

func TestHealth(t *testing.T) {
	srv := httptest.NewServer(newTestHandler())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/health")
	if err != nil {
		t.Fatalf("GET /health: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var body map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body["status"] != "ok" || body["service"] != "freerouter" {
		t.Fatalf("unexpected health body: %v", body)
	}
	if body["version"] == "" {
		t.Fatal("health did not report a version")
	}
}

func TestChatCompletionsNonStreaming(t *testing.T) {
	srv := httptest.NewServer(newTestHandler())
	defer srv.Close()

	reqBody := `{"model":"acme/large","messages":[{"role":"user","content":"hi"}]}`
	resp, err := http.Post(srv.URL+"/api/v1/chat/completions", "application/json", strings.NewReader(reqBody))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	var out ChatCompletionResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Object != "chat.completion" {
		t.Fatalf("object = %q, want chat.completion", out.Object)
	}
	if out.Model != "acme/large" {
		t.Fatalf("model = %q, want echo of request model", out.Model)
	}
	if len(out.Choices) != 1 || out.Choices[0].Message.Role != "assistant" {
		t.Fatalf("unexpected choices: %+v", out.Choices)
	}
	if out.Choices[0].FinishReason != "stop" {
		t.Fatalf("finish_reason = %q, want stop", out.Choices[0].FinishReason)
	}
	if out.ID != "chatcmpl-test" || out.Created != 1700000000 {
		t.Fatalf("id/created not injected: id=%q created=%d", out.ID, out.Created)
	}
}

// TestNoMeteringLeak is a BOUNDARY guard: the response envelope must not carry
// meter-owned metering fields. cost / is_byok are the meter's, attached at egress —
// freerouter never computes or emits them. If a future edit adds them here, this
// fails and flags a boundary violation.
func TestNoMeteringLeak(t *testing.T) {
	srv := httptest.NewServer(newTestHandler())
	defer srv.Close()

	reqBody := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`
	resp, err := http.Post(srv.URL+"/chat/completions", "application/json", strings.NewReader(reqBody))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()

	var raw map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		t.Fatalf("decode: %v", err)
	}
	usage, _ := raw["usage"].(map[string]any)
	for _, forbidden := range []string{"cost", "is_byok"} {
		if _, present := usage[forbidden]; present {
			t.Fatalf("usage.%s present — metering is forge-owned and must not appear in freerouter", forbidden)
		}
	}
}

func TestChatCompletionsStreaming(t *testing.T) {
	srv := httptest.NewServer(newTestHandler())
	defer srv.Close()

	reqBody := `{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":true}`
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(reqBody))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}
	if resp.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatal("missing X-Accel-Buffering: no — proxy buffering would break streaming")
	}

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read stream: %v", err)
	}
	full := string(raw)
	if !strings.Contains(full, "chat.completion.chunk") {
		t.Fatalf("stream did not carry chat.completion.chunk objects: %q", full)
	}
	// The [DONE] sentinel must terminate the stream (oracle.md §1.2).
	if !strings.Contains(full, "data: [DONE]") {
		t.Fatalf("stream missing [DONE] sentinel: %q", full)
	}
	// Confirm the assistant role opens the stream (first delta).
	if !strings.Contains(full, `"role":"assistant"`) {
		t.Fatalf("stream missing opening assistant role delta: %q", full)
	}
}

func TestChatCompletionsRejectsBadRequests(t *testing.T) {
	srv := httptest.NewServer(newTestHandler())
	defer srv.Close()

	cases := map[string]string{
		"invalid json": `{not json`,
		"no messages":  `{"model":"m"}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			resp, err := http.Post(srv.URL+"/chat/completions", "application/json", strings.NewReader(body))
			if err != nil {
				t.Fatalf("POST: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", resp.StatusCode)
			}
			var e APIError
			if err := json.NewDecoder(resp.Body).Decode(&e); err != nil {
				t.Fatalf("decode error body: %v", err)
			}
			if e.Error.Message == "" {
				t.Fatal("error envelope missing message")
			}
		})
	}
}

// TestGetOnCompletionsIsRejected confirms method routing: the completions path is
// POST-only, so a GET must not match it (405 from the mux).
func TestMethodRouting(t *testing.T) {
	srv := httptest.NewServer(newTestHandler())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/chat/completions")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405 for GET on a POST-only route", resp.StatusCode)
	}
}
