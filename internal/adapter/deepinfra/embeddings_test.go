package deepinfra

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/3dl-dev/freerouter/internal/adapter"
)

// embeddings_test.go exercises DeepInfra's OPTIONAL embeddings capability over a REAL loopback
// HTTP server speaking DeepInfra's /v1/openai/embeddings wire — nothing stubbed in-process. It
// proves the adapter injects the seam bearer at egress, relays the OpenAI-shaped embeddings
// response verbatim, and leaks no metering field (the adapter boundary holds for embeddings too).

func newEmbeddingsServer(t *testing.T, gotAuth *string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/openai/embeddings", func(w http.ResponseWriter, r *http.Request) {
		if gotAuth != nil {
			*gotAuth = r.Header.Get("Authorization")
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","model":"BAAI/bge-base-en-v1.5",` +
			`"data":[{"object":"embedding","index":0,"embedding":[0.0023064255,-0.009327292,0.015797347]}],` +
			`"usage":{"prompt_tokens":8,"total_tokens":8}}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// TestGroundSource_EmbeddingsRoundTrip: a real embeddings round-trip over a real socket,
// injecting the seam bearer, returning the OpenAI list/embedding shape with relayed token counts.
func TestGroundSource_EmbeddingsRoundTrip(t *testing.T) {
	var gotAuth string
	a := newAdapterFor(newEmbeddingsServer(t, &gotAuth))
	ctx, cancel := credCtx(t)
	defer cancel()

	resp, err := a.Embeddings(ctx, adapter.EmbeddingsRequest{
		Model: "BAAI/bge-base-en-v1.5",
		Input: json.RawMessage(`"the quick brown fox"`),
	})
	if err != nil {
		t.Fatalf("embeddings round-trip failed: %v", err)
	}
	if gotAuth != "Bearer "+testBearer {
		t.Errorf("vendor Authorization = %q, want seam bearer", gotAuth)
	}
	if resp.Object != "list" {
		t.Errorf("object = %q, want list", resp.Object)
	}
	if len(resp.Data) != 1 || resp.Data[0].Object != "embedding" || len(resp.Data[0].Embedding) == 0 {
		t.Fatalf("embedding data wrong: %+v", resp.Data)
	}
	if resp.Usage == nil || resp.Usage.PromptTokens != 8 {
		t.Errorf("relayed usage wrong: %+v", resp.Usage)
	}
	raw, _ := json.Marshal(resp)
	for _, forbidden := range []string{`"cost"`, `"is_byok"`} {
		if strings.Contains(string(raw), forbidden) {
			t.Errorf("embeddings response contains %s — metering leaked into the adapter", forbidden)
		}
	}
}

// TestEmbeddingsModels_CuratedNonZero: the curated embedding catalog stamps a non-zero input
// list price (never "0" while billable) and marks the embedding output modality.
func TestEmbeddingsModels_CuratedNonZero(t *testing.T) {
	models := embeddingModels()
	if len(models) == 0 {
		t.Fatal("no curated embedding models")
	}
	for _, m := range models {
		if mustFloat(t, m.Pricing.Prompt) <= 0 {
			t.Errorf("embedding model %q input price = %q, want > 0", m.ID, m.Pricing.Prompt)
		}
		if len(m.Architecture.OutputModalities) == 0 || m.Architecture.OutputModalities[0] != "embedding" {
			t.Errorf("embedding model %q output modality = %v, want [embedding]", m.ID, m.Architecture.OutputModalities)
		}
	}
}
