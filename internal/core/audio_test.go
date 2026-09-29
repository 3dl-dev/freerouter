package core_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/internal/adapter/deepinfra"
	"github.com/3dl-dev/freerouter/internal/catalog"
	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/metertest"
)

// audio_test.go proves POST /v1/audio/speech (streamed, billed per CHARACTER) and
// POST /v1/audio/transcriptions (multipart, billed per SECOND) end to end: the REAL deepinfra
// adapter, catalog, price bridge, router and in-repo meter — only the vendor is a loopback HTTP
// server speaking DeepInfra's wire. The vendor's /models/list rows carry DeepInfra's real
// published unit rates (hexgrad/Kokoro-82M 6.2e-05 cents/char, openai/whisper-large-v3
// 0.00075 cents/sec, captured 2026-09-29 from api.deepinfra.com/models/list), so the expected
// costs below are hand-computed constants, not read back from the code under test.

const (
	ttsModel = "hexgrad/Kokoro-82M"
	asrModel = "openai/whisper-large-v3"
	// 13 runes, 16 bytes: proves characters (not bytes) are the billed unit.
	ttsInput = "héllo wörld ✓"
	// hand-computed: 13 chars * 6.2e-05 cents/char / 100 = 8.06e-06 USD
	ttsWantUSD = 8.06e-06
	// hand-computed: 3 s * 0.00075 cents/s / 100 = 2.25e-05 USD
	asrWantUSD = 2.25e-05
)

type audioVendor struct {
	mu          sync.Mutex
	srv         *httptest.Server
	gotAuth     string
	gotModel    string
	gotFile     []byte
	speechFail  bool
	firstChunk  chan struct{} // closed by the test once the client saw chunk 1
	asrResponse string
}

func newAudioVendor(t *testing.T) *audioVendor {
	v := &audioVendor{firstChunk: make(chan struct{})}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/openai/models", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"` + ttsModel + `","object":"model","created":1},{"id":"` + asrModel + `","object":"model","created":1}]}`))
	})
	mux.HandleFunc("/models/list", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[
		 {"model_name":"` + ttsModel + `","max_tokens":0,"pricing":{"type":"input_character_length","cents_per_input_chars":6.2e-05}},
		 {"model_name":"` + asrModel + `","max_tokens":0,"pricing":{"type":"input_length","cents_per_input_sec":0.00075}}]`))
	})
	mux.HandleFunc("/v1/openai/audio/speech", func(w http.ResponseWriter, r *http.Request) {
		v.mu.Lock()
		v.gotAuth = r.Header.Get("Authorization")
		fail := v.speechFail
		v.mu.Unlock()
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		v.mu.Lock()
		v.gotModel, _ = body["model"].(string)
		v.mu.Unlock()
		if fail {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("AUDIO-CHUNK-1"))
		w.(http.Flusher).Flush()
		select { // the second chunk is withheld until the client has read the first: proves streaming
		case <-v.firstChunk:
		case <-time.After(5 * time.Second):
		}
		_, _ = w.Write([]byte("AUDIO-CHUNK-2"))
	})
	mux.HandleFunc("/v1/openai/audio/transcriptions", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		f, _, _ := r.FormFile("file")
		b, _ := io.ReadAll(f)
		v.mu.Lock()
		v.gotAuth = r.Header.Get("Authorization")
		v.gotModel = r.FormValue("model")
		v.gotFile = b
		resp := v.asrResponse
		v.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(resp))
	})
	v.srv = httptest.NewServer(mux)
	t.Cleanup(v.srv.Close)
	return v
}

func audioGateway(t *testing.T, v *audioVendor, opts ...metertest.Option) (*metertest.Fixture, *httptest.Server) {
	t.Helper()
	f := metertest.New(t, opts...)
	a := deepinfra.New()
	a.BaseURL = v.srv.URL + "/v1/openai"
	cat := catalog.New()
	if err := cat.Register(context.Background(), a); err != nil {
		t.Fatalf("register: %v", err)
	}
	// the gateway's price bridge (gateway.go): catalog list price -> meter price
	for _, m := range cat.Models() {
		f.Runtime.SetPrice(m.ID, catalog.ListPriceToMeterPrice(m.Pricing))
	}
	f.Runtime.SetOperatorCredential(deepinfra.Slug, "sk-di-operator")
	srv := httptest.NewServer(core.NewHandler(core.Config{Meter: f.Meter, Catalog: cat, NewID: func() string { return "aud-test" }}))
	t.Cleanup(srv.Close)
	return f, srv
}

func wavBytes(seconds float64) []byte { // 8 kHz mono 16-bit PCM: byte rate 16000
	n := int(seconds * 16000)
	var b bytes.Buffer
	b.WriteString("RIFF")
	_ = binary.Write(&b, binary.LittleEndian, uint32(36+n))
	b.WriteString("WAVEfmt ")
	_ = binary.Write(&b, binary.LittleEndian, uint32(16))
	_ = binary.Write(&b, binary.LittleEndian, uint16(1))
	_ = binary.Write(&b, binary.LittleEndian, uint16(1))
	_ = binary.Write(&b, binary.LittleEndian, uint32(8000))
	_ = binary.Write(&b, binary.LittleEndian, uint32(16000))
	_ = binary.Write(&b, binary.LittleEndian, uint16(2))
	_ = binary.Write(&b, binary.LittleEndian, uint16(16))
	b.WriteString("data")
	_ = binary.Write(&b, binary.LittleEndian, uint32(n))
	b.Write(make([]byte, n))
	return b.Bytes()
}

func speechPost(t *testing.T, srv *httptest.Server, model, input string) *http.Response {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"model": model, "input": input, "voice": "af_bella"})
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/audio/speech", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+metertest.DevKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST speech: %v", err)
	}
	return resp
}

func transcribePost(t *testing.T, srv *httptest.Server, model string, file []byte) *http.Response {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("model", model)
	_ = mw.WriteField("response_format", "json")
	fw, _ := mw.CreateFormFile("file", "clip.wav")
	_, _ = fw.Write(file)
	_ = mw.Close()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/audio/transcriptions", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+metertest.DevKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST transcriptions: %v", err)
	}
	return resp
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestSpeech_StreamedAndBilledPerCharacter(t *testing.T) {
	v := newAudioVendor(t)
	f, srv := audioGateway(t, v)
	start := f.TerminusBalanceMicro(t)

	resp := speechPost(t, srv, ttsModel, ttsInput)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "audio/mpeg" {
		t.Fatalf("content-type %q", ct)
	}
	// Chunk 1 must reach the client while the vendor is still holding chunk 2 back.
	first := make([]byte, len("AUDIO-CHUNK-1"))
	if _, err := io.ReadFull(resp.Body, first); err != nil || string(first) != "AUDIO-CHUNK-1" {
		t.Fatalf("first chunk = %q err=%v (not streamed)", first, err)
	}
	close(v.firstChunk)
	rest, _ := io.ReadAll(resp.Body)
	if string(rest) != "AUDIO-CHUNK-2" {
		t.Fatalf("rest = %q", rest)
	}

	if v.gotAuth != "Bearer sk-di-operator" || v.gotModel != ttsModel {
		t.Fatalf("vendor saw auth=%q model=%q", v.gotAuth, v.gotModel)
	}
	ev := f.Runtime.RecordedEvents()
	if len(ev) != 1 || ev[0].InputTokens != 13 || ev[0].OutputTokens != 0 || ev[0].Provider != deepinfra.Slug {
		t.Fatalf("events = %+v, want exactly one row with 13 chars", ev)
	}
	if !near(ev[0].CostUSD, ttsWantUSD) {
		t.Fatalf("cost = %v, want %v", ev[0].CostUSD, ttsWantUSD)
	}
	if got := start - f.TerminusBalanceMicro(t); got != 8 {
		t.Fatalf("wallet delta = %d micro, want 8 (13 chars, settled once)", got)
	}
}

func TestSpeech_VendorFailureBeforeBytes_ReleasesAndNoBill(t *testing.T) {
	v := newAudioVendor(t)
	v.speechFail = true
	f, srv := audioGateway(t, v)
	start := f.TerminusBalanceMicro(t)
	resp := speechPost(t, srv, ttsModel, ttsInput)
	defer resp.Body.Close()
	if resp.StatusCode < 500 {
		t.Fatalf("status %d, want 5xx", resp.StatusCode)
	}
	if n := len(f.Runtime.RecordedEvents()); n != 0 {
		t.Fatalf("events = %d, want 0", n)
	}
	if end := f.TerminusBalanceMicro(t); end != start {
		t.Fatalf("wallet %d -> %d, want unchanged after release", start, end)
	}
}

func TestSpeech_ChatOnlyModel_404_NothingMetered(t *testing.T) {
	v := newAudioVendor(t)
	f, srv := audioGateway(t, v)
	start := f.TerminusBalanceMicro(t)
	resp := speechPost(t, srv, asrModel, "hi") // a speech-to-text model is not a speech model
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("status %d, want 404", resp.StatusCode)
	}
	if f.TerminusBalanceMicro(t) != start || len(f.Runtime.RecordedEvents()) != 0 {
		t.Fatal("something was metered on a 404")
	}
}

func TestSpeech_BadKey_401(t *testing.T) {
	v := newAudioVendor(t)
	_, srv := audioGateway(t, v)
	body := strings.NewReader(`{"model":"` + ttsModel + `","input":"hi"}`)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/audio/speech", body)
	req.Header.Set("Authorization", "Bearer fr-sk-not-a-real-key")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("status %d, want 401", resp.StatusCode)
	}
}

func TestTranscriptions_BilledPerVendorReportedSecond(t *testing.T) {
	v := newAudioVendor(t)
	v.asrResponse = `{"text":"hello there","duration":2.4,"language":"en"}` // 2.4 s -> 3 s billed
	f, srv := audioGateway(t, v)
	audio := wavBytes(1) // header says 1 s; the vendor's report must win
	start := f.TerminusBalanceMicro(t)

	resp := transcribePost(t, srv, asrModel, audio)
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || !strings.Contains(string(body), "hello there") {
		t.Fatalf("status %d body %s", resp.StatusCode, body)
	}
	if v.gotModel != asrModel || !bytes.Equal(v.gotFile, audio) || v.gotAuth != "Bearer sk-di-operator" {
		t.Fatalf("vendor saw model=%q file-intact=%v auth=%q", v.gotModel, bytes.Equal(v.gotFile, audio), v.gotAuth)
	}
	ev := f.Runtime.RecordedEvents()
	if len(ev) != 1 || ev[0].InputTokens != 3 || ev[0].OutputTokens != 0 {
		t.Fatalf("events = %+v, want one row with 3 seconds", ev)
	}
	if !near(ev[0].CostUSD, asrWantUSD) {
		t.Fatalf("cost = %v, want %v", ev[0].CostUSD, asrWantUSD)
	}
	if got := start - f.TerminusBalanceMicro(t); got != 22 { // 22.5 µUSD, truncated by the ledger
		t.Fatalf("wallet delta = %d micro, want 22", got)
	}
}

func TestTranscriptions_NoVendorDuration_FallsBackToWavHeader(t *testing.T) {
	v := newAudioVendor(t)
	v.asrResponse = `{"text":"hello there"}`
	f, srv := audioGateway(t, v)
	resp := transcribePost(t, srv, asrModel, wavBytes(2.5)) // 2.5 s of PCM -> 3 s billed
	defer resp.Body.Close()
	_, _ = io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	ev := f.Runtime.RecordedEvents()
	if len(ev) != 1 || ev[0].InputTokens != 3 || !near(ev[0].CostUSD, asrWantUSD) {
		t.Fatalf("events = %+v, want 3 s at %v USD", ev, asrWantUSD)
	}
}

func TestTranscriptions_TTSModel_404(t *testing.T) {
	v := newAudioVendor(t)
	f, srv := audioGateway(t, v)
	resp := transcribePost(t, srv, ttsModel, wavBytes(1))
	defer resp.Body.Close()
	if resp.StatusCode != 404 || len(f.Runtime.RecordedEvents()) != 0 {
		t.Fatalf("status %d events %d, want 404 / 0", resp.StatusCode, len(f.Runtime.RecordedEvents()))
	}
}
