package adapter

import (
	"reflect"
	"testing"
)

// Unit tests for the data-driven request/response translation (mock-scope: pure functions,
// no provider boundary). These prove a vendor that renames or drops params is onboarded as
// DATA — a field_map entry — not code.

func TestMapRequest_RenameDropPassthrough(t *testing.T) {
	body := map[string]any{
		"model":       "acme/large",
		"max_tokens":  256,
		"top_k":       40,
		"temperature": 0.7,
	}
	fieldMap := map[string]string{"max_tokens": "max_output_tokens"}
	unsupported := []string{"top_k"}

	got := MapRequest(body, fieldMap, unsupported)
	want := map[string]any{
		"model":             "acme/large",
		"max_output_tokens": 256, // renamed
		"temperature":       0.7, // passthrough
		// top_k dropped
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("MapRequest = %#v, want %#v", got, want)
	}
	// Input must not be mutated.
	if _, ok := body["max_output_tokens"]; ok {
		t.Fatalf("MapRequest mutated its input")
	}
}

func TestMapRequest_DropWinsOverRename(t *testing.T) {
	body := map[string]any{"max_tokens": 10}
	got := MapRequest(body, map[string]string{"max_tokens": "max_output_tokens"}, []string{"max_tokens"})
	if len(got) != 0 {
		t.Fatalf("drop should win over rename, got %#v", got)
	}
}

func TestMapRequest_EmptyMapsAreIdentity(t *testing.T) {
	body := map[string]any{"model": "x", "temperature": 0.1}
	got := MapRequest(body, map[string]string{}, nil)
	if !reflect.DeepEqual(got, body) {
		t.Fatalf("empty maps should be identity: got %#v want %#v", got, body)
	}
}

func TestApplyFinishReason(t *testing.T) {
	frm := map[string]string{"end_turn": "stop", "max_tokens": "length"}
	cases := map[string]string{
		"end_turn":   "stop",   // mapped
		"max_tokens": "length", // mapped
		"stop":       "stop",   // already OpenAI, passthrough
		"":           "",       // empty passthrough
		"weird":      "weird",  // unmapped passthrough
	}
	for in, want := range cases {
		if got := ApplyFinishReason(in, frm); got != want {
			t.Errorf("ApplyFinishReason(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestChatRequest_ToMap_MergesExtraWithoutOverride(t *testing.T) {
	req := ChatRequest{
		Model:    "acme/large",
		Messages: []Message{{Role: "user", Content: TextContent("hi")}},
		Extra: map[string]any{
			"provider": map[string]any{"order": []any{"acme"}}, // long-tail field preserved
			"model":    "SHOULD-NOT-OVERRIDE",                  // typed field wins
		},
	}
	m, err := req.ToMap()
	if err != nil {
		t.Fatal(err)
	}
	if m["model"] != "acme/large" {
		t.Errorf("Extra overrode a typed field: model=%v", m["model"])
	}
	if _, ok := m["provider"]; !ok {
		t.Errorf("Extra passthrough field 'provider' was dropped")
	}
}
