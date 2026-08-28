package together

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/3dl-dev/freerouter/internal/adapter"
)

// embeddings_test.go exercises Together's OPTIONAL embeddings capability over a REAL loopback
// HTTP server speaking Together's /embeddings wire. It proves the adapter injects the seam
// bearer at egress, relays the OpenAI-shaped embeddings response verbatim, and leaks no metering
// field.

func newEmbeddingsServer(t *testing.T, gotAuth *string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/embeddings", func(w http.ResponseWriter, r *http.Request) {
		if gotAuth != nil {
			*gotAuth = r.Header.Get("Authorization")
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","model":"togethercomputer/m2-bert-80M-8k-retrieval",` +
			`"data":[{"object":"embedding","index":0,"embedding":[0.01,0.02,0.03]}],` +
			`"usage":{"prompt_tokens":5,"total_tokens":5}}`))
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
		Model: "togethercomputer/m2-bert-80M-8k-retrieval",
		Input: json.RawMessage(`"hello world"`),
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
	if resp.Usage == nil || resp.Usage.PromptTokens != 5 {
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
		v, err := strconv.ParseFloat(m.Pricing.Prompt, 64)
		if err != nil || v <= 0 {
			t.Errorf("embedding model %q input price = %q, want a positive USD string", m.ID, m.Pricing.Prompt)
		}
		if len(m.Architecture.OutputModalities) == 0 || m.Architecture.OutputModalities[0] != "embedding" {
			t.Errorf("embedding model %q output modality = %v, want [embedding]", m.ID, m.Architecture.OutputModalities)
		}
	}
}
