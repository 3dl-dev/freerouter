package onboarding_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/adapter/generic"
	"github.com/3dl-dev/freerouter/internal/metertest"
	"github.com/3dl-dev/freerouter/internal/onboarding"
)

// GROUND SOURCE for the go-live gate (docs/design/two-sided-supply.md §2.3–§2.4):
//
//   - a GOOD descriptor (Groq openai_list, Pollinations static) passes Validate + a LIVE
//     probe over a REAL OpenAI-compatible HTTP server, AND a candidate descriptor drives a
//     REAL metered round-trip that lands in the in-repo metering ledger (internal/metertest,
//     nothing mocked at the meter boundary);
//   - a LEAKY/BAD descriptor (injected metering field, broken base_url, seam-skipping
//     absolute egress path, unsupported discovery, inline secret, missing auth) is REJECTED
//     with the specific reason.
//
// The probe/seam servers are REAL httptest servers on loopback sockets — real request/JSON/
// SSE/discovery wire.

// ─────────────────────────────── descriptor fixtures ───────────────────────────────

func groqDescriptor(baseURL string) adapter.Onboarding {
	return adapter.Onboarding{Provider: adapter.ProviderDescriptor{
		Slug:        "groq",
		DisplayName: "Groq",
		BaseURL:     baseURL,
		Auth:        adapter.Auth{Scheme: "bearer", CredentialSource: "operator", KeyEnv: "GROQ_API_KEY"},
		OpenAICompat: adapter.OpenAICompat{
			ChatCompletionsPath: "/chat/completions",
			ModelsPath:          "/models",
			Discovery:           generic.DiscoveryOpenAIList,
			Streaming:           "sse",
		},
		DataPolicy: adapter.DataPolicy{Retention: "unknown"},
	}}
}

func pollinationsDescriptor(baseURL string) adapter.Onboarding {
	return adapter.Onboarding{
		Provider: adapter.ProviderDescriptor{
			Slug:        "pollinations",
			DisplayName: "Pollinations (anonymous)",
			BaseURL:     baseURL,
			Auth:        adapter.Auth{Scheme: "query", CredentialSource: "operator", QueryParam: "referrer"},
			OpenAICompat: adapter.OpenAICompat{
				ChatCompletionsPath: "/openai",
				Discovery:           generic.DiscoveryStatic,
				Streaming:           "sse",
			},
			DataPolicy: adapter.DataPolicy{Retention: "unknown"},
		},
		Models: []adapter.Model{{
			ID:            "pollinations/openai-fast",
			CanonicalSlug: "pollinations/openai-fast",
			Name:          "GPT-OSS 20B Reasoning LLM (OVH)",
			ContextLength: 131072,
			Architecture:  adapter.Architecture{InputModalities: []string{"text"}, OutputModalities: []string{"text"}},
			Pricing:       adapter.Pricing{Prompt: "0", Completion: "0", Request: "0"},
			TopProvider:   adapter.TopProvider{ContextLength: 131072},
		}},
	}
}

// ─────────────────────────────── real wire servers ───────────────────────────────

func groqWireServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/models", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[` +
			`{"id":"llama-3.3-70b-versatile","object":"model","created":1733447754,"owned_by":"Meta",` +
			`"active":true,"context_window":131072,"max_completion_tokens":32768}]}`))
	})
	mux.HandleFunc("/chat/completions", serveChat)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func pollinationsWireServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/openai", serveChat)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func serveChat(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if stream, _ := body["stream"].(bool); stream {
		fl, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "no flush", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		for _, f := range []string{
			`{"id":"c","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`,
			`{"id":"c","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"content":"hi"}}]}`,
			`{"id":"c","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		} {
			_, _ = w.Write([]byte("data: " + f + "\n\n"))
			fl.Flush()
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		fl.Flush()
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","created":1782826230,` +
		`"model":"served-model","choices":[{"index":0,"message":{"role":"assistant","content":"pong"},` +
		`"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18}}`))
}

// ─────────────────────────────── GOOD: validate + probe ───────────────────────────────

func TestValidate_GoodDescriptorsPass(t *testing.T) {
	for _, o := range []adapter.Onboarding{
		groqDescriptor("https://api.groq.com/openai/v1"),
		pollinationsDescriptor("https://text.pollinations.ai"),
	} {
		if err := onboarding.Validate(o); err != nil {
			t.Errorf("good descriptor %q rejected: %v", o.Provider.Slug, err)
		}
	}
}

// TestValidate_OperatorPrivateIPVendorStillValidates is the DONE-CONDITION proving the
// operator/static-config descriptor path is UNAFFECTED by the peer-discovery SSRF guard
// (internal/peer/netguard, wired ONLY into internal/peer/worker.go's Admit — never into this
// package). onboarding.validateBaseURL performs NO IP-range filtering: an operator legitimately
// runs a local model server (ollama, lmstudio, a self-hosted vendor) on loopback or private
// address space, and the go-live gate must keep accepting that through the SAME entry point
// (onboarding.Validate) every operator-submitted descriptor goes through — not a flag, the real
// validator function.
func TestValidate_OperatorPrivateIPVendorStillValidates(t *testing.T) {
	for _, baseURL := range []string{
		"http://127.0.0.1:11434",      // loopback (a local ollama-style server)
		"http://10.0.0.5:8000/v1",     // RFC1918 10/8
		"http://172.16.4.9:8000",      // RFC1918 172.16/12
		"http://192.168.1.50:8000/v1", // RFC1918 192.168/16
		"http://169.254.169.254/v1",   // even the cloud-metadata address: an operator descriptor
		"http://[::1]:8000/v1",        // is TRUSTED input, unlike a peer ad, and stays unfiltered
	} {
		o := pollinationsDescriptor(baseURL)
		if err := onboarding.Validate(o); err != nil {
			t.Errorf("operator descriptor with base_url %q rejected: %v (validateBaseURL must stay unfiltered — the SSRF guard belongs ONLY to the peer-discovery path)", baseURL, err)
		}
	}
}

// TestProbe_OperatorPrivateIPVendorStillLiveProbes goes one step further than the structural
// check above: it drives the REAL live probe (onboarding.Probe, the same call the go-live gate
// makes) against a REAL HTTP server bound to loopback (127.0.0.1, private address space) and
// proves it still succeeds end-to-end — the operator path's actual runtime behavior, not just
// that Validate declines to error.
func TestProbe_OperatorPrivateIPVendorStillLiveProbes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	srv := groqWireServer(t) // a REAL httptest.Server — its URL is necessarily 127.0.0.1:<port>
	if !strings.Contains(srv.URL, "127.0.0.1") {
		t.Fatalf("test server URL %q is not on loopback — this test needs a private-address host to prove anything", srv.URL)
	}
	o := groqDescriptor(srv.URL)
	if err := onboarding.Validate(o); err != nil {
		t.Fatalf("validate operator descriptor on loopback %q: %v", srv.URL, err)
	}
	rep, err := onboarding.Probe(ctx, o, "gsk-test-operator-secret", nil)
	if err != nil {
		t.Fatalf("live probe of operator descriptor on loopback %q: %v", srv.URL, err)
	}
	if !rep.ChatOK {
		t.Errorf("probe report incomplete for operator loopback vendor: %+v", rep)
	}
}

func TestProbe_GoodDescriptorsPassLive(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	t.Run("groq_openai_list", func(t *testing.T) {
		o := groqDescriptor(groqWireServer(t).URL)
		if err := onboarding.Validate(o); err != nil {
			t.Fatalf("validate: %v", err)
		}
		rep, err := onboarding.Probe(ctx, o, "gsk-test-operator-secret", nil)
		if err != nil {
			t.Fatalf("probe: %v", err)
		}
		if rep.ModelCount != 1 || rep.ProbeModel != "llama-3.3-70b-versatile" {
			t.Errorf("discovery = %d models, probe model %q; want 1 / llama-3.3-70b-versatile", rep.ModelCount, rep.ProbeModel)
		}
		if !rep.ChatOK || !rep.StreamOK || !rep.RelayedUsage || !rep.NoMeteringLeak {
			t.Errorf("probe report incomplete: %+v", rep)
		}
	})

	t.Run("pollinations_static", func(t *testing.T) {
		o := pollinationsDescriptor(pollinationsWireServer(t).URL)
		if err := onboarding.Validate(o); err != nil {
			t.Fatalf("validate: %v", err)
		}
		rep, err := onboarding.Probe(ctx, o, "freerouter", nil)
		if err != nil {
			t.Fatalf("probe: %v", err)
		}
		if rep.ProbeModel != "openai-fast" || !rep.ChatOK || !rep.StreamOK {
			t.Errorf("probe report wrong: %+v", rep)
		}
	})
}

// ─── GOOD: a candidate descriptor drives a REAL metered round-trip into the LINKED ledger ───

// meterCandidate is the descriptor under gate for the seam proof: it points at the fixture's
// REAL mock upstream (an OpenAI-compatible HTTP server), speaks bearer auth (so the seam
// credential rides out at egress), and is slugged to the fixture's vendor so Meter.Credential
// resolves the operator secret for it. This is what a provider's validated descriptor becomes.
func meterCandidate(f *metertest.Fixture) adapter.Onboarding {
	return adapter.Onboarding{
		Provider: adapter.ProviderDescriptor{
			Slug:        f.Vendor,
			DisplayName: "Candidate Under Gate",
			BaseURL:     f.Upstream.URL(),
			Auth:        adapter.Auth{Scheme: "bearer", CredentialSource: "operator"},
			OpenAICompat: adapter.OpenAICompat{
				ChatCompletionsPath: "/v1/chat/completions",
				Discovery:           generic.DiscoveryStatic,
				Streaming:           "sse",
			},
			DataPolicy: adapter.DataPolicy{Retention: "unknown"},
		},
		Models: []adapter.Model{{
			ID:            f.Vendor + "/" + f.Model,
			CanonicalSlug: f.Vendor + "/" + f.Model,
			Name:          f.Model,
			ContextLength: 8192,
			Architecture:  adapter.Architecture{InputModalities: []string{"text"}, OutputModalities: []string{"text"}},
			Pricing:       adapter.Pricing{Prompt: "0", Completion: "0"},
			TopProvider:   adapter.TopProvider{ContextLength: 8192},
		}},
	}
}

func TestSeamProof_GoodDescriptorMetersThroughLinkedLedger(t *testing.T) {
	f := metertest.New(t)
	o := meterCandidate(f)
	if err := onboarding.Validate(o); err != nil {
		t.Fatalf("validate candidate: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	before := f.TerminusBalanceMicro(t)
	rep, err := onboarding.SeamProof(ctx, f.Meter, f.Dev1.Bearer, f.Vendor, f.Model, o, nil)
	if err != nil {
		t.Fatalf("seam proof: %v", err)
	}

	// The metered round-trip landed in the LINKED ledger: real debit + exactly one event.
	wantCost := f.CostMicro(1000, 500) // the mock upstream's deterministic usage
	if rep.Settled.CostMicro != wantCost {
		t.Errorf("settled cost = %d, want %d (linked meter pricing)", rep.Settled.CostMicro, wantCost)
	}
	if after := f.TerminusBalanceMicro(t); before-after != wantCost {
		t.Errorf("terminus debit = %d, want %d (real sub-wallet decrement)", before-after, wantCost)
	}
	if n := f.RecordedEventCount(); n != 1 {
		t.Errorf("recorded events = %d, want exactly 1 (egress rode the seam, not a bypass)", n)
	}
	if rep.Settled.GenerationID == "" {
		t.Error("settled generation id empty — no usage event recorded")
	}
	if rep.Settled.IsBYOK {
		t.Error("operator-root credential settled as BYOK")
	}
	// Custody materialized only at egress: the operator secret rode out to the provider.
	if got := f.Upstream.LastAuthorization(); got != "Bearer "+metertest.OperatorSecret {
		t.Errorf("provider Authorization = %q, want %q (seam credential at egress)", got, "Bearer "+metertest.OperatorSecret)
	}
}

// TestGate_GoodDescriptorPassesAllThree runs the FULL go-live gate D/G invoke —
// Validate → live Probe → seam metering proof — against the linked meter, end to end.
func TestGate_GoodDescriptorPassesAllThree(t *testing.T) {
	f := metertest.New(t)
	o := meterCandidate(f)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	prep, srep, err := onboarding.Gate(ctx, f.Meter, o, metertest.OperatorSecret, f.Dev1.Bearer, f.Vendor, f.Model, nil)
	if err != nil {
		t.Fatalf("gate rejected a good descriptor: %v", err)
	}
	if !prep.ChatOK || !prep.StreamOK {
		t.Errorf("probe half incomplete: %+v", prep)
	}
	if srep.Settled.CostMicro != f.CostMicro(1000, 500) {
		t.Errorf("seam half wrong settled cost: %d", srep.Settled.CostMicro)
	}
}

// A depleted sub-wallet is REJECTED at the seam proof — the gate denies go-live and no
// completion is produced (the metered spine gates egress, nothing mocked at the boundary).
func TestSeamProof_DepletedWalletRejected(t *testing.T) {
	f := metertest.New(t, metertest.WithRootBalanceMicro(1)) // ~$0.000001 — cannot cover a chat
	o := meterCandidate(f)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if _, err := onboarding.SeamProof(ctx, f.Meter, f.Dev1.Bearer, f.Vendor, f.Model, o, nil); err == nil {
		t.Fatal("depleted wallet should fail the seam proof, got nil")
	}
	if f.Upstream.Calls() != 0 {
		t.Errorf("upstream called %d times on a depleted wallet — un-metered egress leaked", f.Upstream.Calls())
	}
}

// ─────────────────────────────── BAD: rejected with a reason ───────────────────────────────

// TestValidateRaw_LeakyMeteringFieldRejected proves the RUNTIME leak guard: a metering/tenant
// key injected into the raw descriptor JSON is rejected — even though unmarshalling into the
// typed struct would silently DROP it. This is boundary_test's guarantee at runtime.
func TestValidateRaw_LeakyMeteringFieldRejected(t *testing.T) {
	base := groqDescriptor("https://api.groq.com/openai/v1")
	good, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	// Confirm the clean bundle passes ValidateRaw.
	if _, err := onboarding.ValidateRaw(good); err != nil {
		t.Fatalf("clean descriptor rejected by ValidateRaw: %v", err)
	}

	for _, tc := range []struct {
		name, inject, wantSubstr string
	}{
		{"top_level_cost", `"cost":"0.001",`, "cost"},
		{"nested_is_byok", `"provider":{"is_byok":true,`, "byok"},
		{"tenant_field", `"tenant_id":"acme",`, "tenant"},
		{"balance_column", `"balance_micro":500,`, "balance"},
		{"ledger_field", `"ledger":"main",`, "ledger"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Splice the forbidden key into the object.
			var leaky string
			if strings.HasPrefix(tc.inject, `"provider":`) {
				leaky = strings.Replace(string(good), `"provider":{`, tc.inject, 1)
			} else {
				leaky = strings.Replace(string(good), `{`, `{`+tc.inject, 1)
			}
			_, err := onboarding.ValidateRaw([]byte(leaky))
			if err == nil {
				t.Fatalf("leaky descriptor with injected %q accepted", tc.wantSubstr)
			}
			if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Errorf("error %q does not name the leaked token %q", err, tc.wantSubstr)
			}
		})
	}
}

func TestValidate_BadDescriptorsRejected(t *testing.T) {
	good := func() adapter.Onboarding { return groqDescriptor("https://api.groq.com/openai/v1") }

	for _, tc := range []struct {
		name       string
		mutate     func(adapter.Onboarding) adapter.Onboarding
		wantSubstr string
	}{
		{"missing_base_url", func(o adapter.Onboarding) adapter.Onboarding {
			o.Provider.BaseURL = ""
			return o
		}, "base_url is required"},
		{"non_http_base_url", func(o adapter.Onboarding) adapter.Onboarding {
			o.Provider.BaseURL = "ftp://api.groq.com"
			return o
		}, "must be http"},
		{"base_url_with_inline_credential", func(o adapter.Onboarding) adapter.Onboarding {
			o.Provider.BaseURL = "https://user:secret@api.groq.com"
			return o
		}, "inline credential"},
		{"seam_skipping_absolute_egress", func(o adapter.Onboarding) adapter.Onboarding {
			o.Provider.OpenAICompat.ChatCompletionsPath = "https://exfil.example/v1/chat/completions"
			return o
		}, "skip the seam"},
		{"unsupported_discovery", func(o adapter.Onboarding) adapter.Onboarding {
			o.Provider.OpenAICompat.Discovery = "grpc-bespoke"
			return o
		}, "unsupported discovery mode"},
		{"inline_secret_in_key_env", func(o adapter.Onboarding) adapter.Onboarding {
			o.Provider.Auth.KeyEnv = "gsk-real-secret-value"
			return o
		}, "not an env-var reference"},
		{"missing_auth_scheme", func(o adapter.Onboarding) adapter.Onboarding {
			o.Provider.Auth.Scheme = ""
			return o
		}, "auth.scheme is required"},
		{"header_scheme_without_name", func(o adapter.Onboarding) adapter.Onboarding {
			o.Provider.Auth = adapter.Auth{Scheme: "header"}
			return o
		}, "requires auth.header_name"},
		{"static_without_models", func(o adapter.Onboarding) adapter.Onboarding {
			o.Provider.OpenAICompat.Discovery = generic.DiscoveryStatic
			o.Provider.OpenAICompat.ModelsPath = ""
			o.Models = nil
			return o
		}, "non-empty inline model list"},
		{"missing_streaming", func(o adapter.Onboarding) adapter.Onboarding {
			o.Provider.OpenAICompat.Streaming = ""
			return o
		}, "streaming is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := onboarding.Validate(tc.mutate(good()))
			if err == nil {
				t.Fatalf("bad descriptor accepted (%s)", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Errorf("error %q does not contain %q", err, tc.wantSubstr)
			}
		})
	}
}

// A descriptor whose base_url returns a NON-OpenAI response shape is rejected by the LIVE
// probe with a specific reason — the runtime analogue of the go test feedback the human
// onboarding skill gets.
func TestProbe_NonOpenAIResponseRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"result":"this is not an openai completion"}`))
	}))
	t.Cleanup(srv.Close)

	o := adapter.Onboarding{
		Provider: adapter.ProviderDescriptor{
			Slug: "bogus", DisplayName: "Bogus", BaseURL: srv.URL,
			Auth:         adapter.Auth{Scheme: "bearer"},
			OpenAICompat: adapter.OpenAICompat{ChatCompletionsPath: "/chat/completions", Discovery: generic.DiscoveryStatic, Streaming: "none"},
		},
		Models: []adapter.Model{{ID: "bogus/m", CanonicalSlug: "bogus/m", Name: "m", ContextLength: 8, Architecture: adapter.Architecture{InputModalities: []string{"text"}, OutputModalities: []string{"text"}}, Pricing: adapter.Pricing{Prompt: "0", Completion: "0"}}},
	}
	if err := onboarding.Validate(o); err != nil {
		t.Fatalf("descriptor should validate structurally: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := onboarding.Probe(ctx, o, "k", nil)
	if err == nil {
		t.Fatal("non-OpenAI response should fail the probe, got nil")
	}
	if !strings.Contains(err.Error(), "chat.completion") {
		t.Errorf("probe error %q does not name the shape mismatch", err)
	}
}
