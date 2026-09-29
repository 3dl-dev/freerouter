package core

// audio.go is freerouter's METERED audio egress path: POST /audio/speech (text-to-speech,
// audio bytes STREAMED back) and POST /audio/transcriptions (speech-to-text, multipart in).
// Same un-bypassable machinery as chat/embeddings — Resolve tenant → EstimateMicro → Reserve
// (one hold) → Credential → reservation-gated egress → Settle | Release — but the billed unit
// is CHARACTERS (speech) or SECONDS of audio (transcription), not tokens.
//
// Unit mapping: the meter has a single input-unit dimension, so an audio model is priced with
// its per-unit USD rate riding the Prompt/InputPerMTok slot (per-million characters or per-
// million seconds; catalog list price stays "USD per unit"), Completion "0". Settle records
// Usage.InputTokens = characters | seconds, so the ledger row for the key carries the unit
// count and the cost. The model's modality (text→audio vs audio→text) names the unit.

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"unicode/utf8"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/catalog"
	frmeter "github.com/3dl-dev/freerouter/internal/meter"
)

const (
	maxSpeechBody      = 1 << 20  // 1 MiB of JSON input text
	maxTranscribeBytes = 26 << 20 // OpenAI's 25 MB audio cap plus multipart framing
	// fallbackAudioBytesPerSec sizes a transcription when neither the vendor nor the container
	// header says how long the audio is: 128 kbit/s. Only used to size the reservation and as
	// a last-resort settle figure.
	fallbackAudioBytesPerSec = 16000
)

var errAudioUnsupported = errors.New("core: provider does not support audio")

func (e meteredEgress) speech(req adapter.SpeechRequest) (*adapter.AudioResponse, error) {
	ap, ok := e.prov.(adapter.AudioProvider)
	if !ok {
		return nil, errAudioUnsupported
	}
	return ap.Speech(e.ctx, req)
}

func (e meteredEgress) transcribe(req adapter.TranscribeRequest) (*adapter.AudioResponse, error) {
	ap, ok := e.prov.(adapter.AudioProvider)
	if !ok {
		return nil, errAudioUnsupported
	}
	return ap.Transcribe(e.ctx, req)
}

func hasModality(list []string, m string) bool {
	for _, x := range list {
		if x == m {
			return true
		}
	}
	return false
}

// audioEndpoints keeps endpoints whose adapter implements AudioProvider AND whose model has the
// requested direction (speech: text→audio; transcription: audio→text).
func audioEndpoints(eps []catalog.Endpoint, speech bool) []catalog.Endpoint {
	out := make([]catalog.Endpoint, 0, len(eps))
	for _, ep := range eps {
		if _, ok := ep.Provider.(adapter.AudioProvider); !ok {
			continue
		}
		a := ep.Model.Architecture
		if speech && hasModality(a.OutputModalities, "audio") || !speech && hasModality(a.InputModalities, "audio") && hasModality(a.OutputModalities, "text") {
			out = append(out, ep)
		}
	}
	return out
}

// audioPrelude does the shared front matter: gateway check, tenant, capable endpoints, and the
// single reservation sized to the worst-case candidate for `units`.
func audioPrelude(w http.ResponseWriter, r *http.Request, cfg *Config, model string, speech bool, units int) (frmeter.TenantRef, []catalog.Endpoint, frmeter.Reservation, bool) {
	var zeroT frmeter.TenantRef
	var zeroR frmeter.Reservation
	ctx := r.Context()
	tok, _ := bearerToken(r)
	tenant, err := cfg.Meter.Resolve(ctx, tok)
	if err != nil {
		writeMeterError(w, err)
		return zeroT, nil, zeroR, false
	}
	eps, ok := cfg.Catalog.Endpoints(model)
	if !ok {
		writeAPIError(w, http.StatusNotFound, "no endpoints found for model "+model)
		return zeroT, nil, zeroR, false
	}
	capable := audioEndpoints(eps, speech)
	if len(capable) == 0 {
		what := "transcription"
		if speech {
			what = "speech"
		}
		writeAPIError(w, http.StatusNotFound, "model "+model+" does not support "+what)
		return zeroT, nil, zeroR, false
	}
	est, err := worstCaseEmbedEstimate(ctx, cfg.Meter, tenant, capable, model, units)
	if err != nil {
		writeMeterError(w, err)
		return zeroT, nil, zeroR, false
	}
	res, err := cfg.Meter.Reserve(ctx, tenant, est)
	if err != nil {
		writeMeterError(w, err)
		return zeroT, nil, zeroR, false
	}
	return tenant, capable, res, true
}

// handleSpeech serves POST /audio/speech. Billed by input CHARACTERS (runes of `input`), known
// before egress. The vendor's audio is streamed to the client as it arrives; the reservation is
// settled once bytes have flowed, or released if the vendor fails before the first byte.
func handleSpeech(w http.ResponseWriter, r *http.Request, cfg *Config) {
	var fields map[string]any
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSpeechBody)).Decode(&fields); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid JSON request body")
		return
	}
	model, _ := fields["model"].(string)
	input, _ := fields["input"].(string)
	if model == "" {
		writeAPIError(w, http.StatusBadRequest, "model is required")
		return
	}
	if input == "" {
		writeAPIError(w, http.StatusBadRequest, "input is required")
		return
	}
	if !cfg.metered() {
		writeAPIError(w, http.StatusServiceUnavailable, "audio is not available on this gateway")
		return
	}
	chars := utf8.RuneCountInString(input)
	ctx := r.Context()
	tenant, capable, res, ok := audioPrelude(w, r, cfg, model, true, chars)
	if !ok {
		return
	}

	var termErr error
	exhausted := false
	for i, ep := range capable {
		hasNext := i < len(capable)-1
		cred, err := cfg.Meter.Credential(ctx, tenant, ep.Vendor)
		if err != nil {
			termErr = err
			if hasNext {
				continue
			}
			exhausted = true
			break
		}
		f := make(map[string]any, len(fields))
		for k, v := range fields {
			f[k] = v
		}
		f["model"] = ep.EgressModelID
		egress := openEgress(ctx, cfg.Meter, res, cred, ep.Provider)
		resp, err := egress.speech(adapter.SpeechRequest{Fields: f})
		var first []byte
		if err == nil {
			// Commit to this vendor only once its first audio bytes are in hand, so a vendor
			// that 200s and then dies empty can still fall back with nothing sent to the client.
			buf := make([]byte, 32<<10)
			n, rerr := io.ReadAtLeast(resp.Body, buf, 1)
			first = buf[:n]
			if n == 0 {
				resp.Body.Close()
				err = rerr
				if err == nil || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
					err = errors.New("core: empty audio from provider")
				}
			}
		}
		if err != nil {
			termErr = err
			if hasNext && shouldFallback(err) {
				continue
			}
			exhausted = shouldFallback(err)
			break
		}
		defer resp.Body.Close()

		ct := resp.ContentType
		if ct == "" {
			ct = "audio/mpeg"
		}
		h := w.Header()
		h.Set("Content-Type", ct)
		h.Set("X-Generation-Id", completionID(cfg, egress))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(first)
		fl, _ := w.(http.Flusher)
		if fl != nil {
			fl.Flush()
		}
		buf := make([]byte, 32<<10)
		for {
			n, rerr := resp.Body.Read(buf)
			if n > 0 {
				if _, werr := w.Write(buf[:n]); werr != nil {
					break
				}
				if fl != nil {
					fl.Flush()
				}
			}
			if rerr != nil {
				break
			}
		}
		// Bytes flowed: the vendor billed the input characters. Settle on the base ctx so it
		// still lands after a client abort. The 200 is already committed, so a settle error
		// can no longer change the response.
		settled, serr := egress.settle(frmeter.Usage{InputTokens: chars, ModelID: ep.Model.ID, Vendor: ep.Vendor})
		if serr == nil {
			cfg.accrueProviderEarning(ep.Vendor, settled)
		}
		return
	}
	cfg.Meter.Release(ctx, res) //nolint:errcheck // best-effort full refund; nothing was billed
	if exhausted {
		writeAPIError(w, http.StatusBadGateway, "all providers failed")
		return
	}
	writeAttemptError(w, termErr)
}

type formPart struct {
	name, filename string
	header         textproto.MIMEHeader
	data           []byte
}

// handleTranscriptions serves POST /audio/transcriptions (multipart). Billed by SECONDS of
// audio: the vendor's reported duration when present (verbose_json `duration`, DeepInfra
// `input_length_ms`), else the WAV header, else a size-based estimate.
func handleTranscriptions(w http.ResponseWriter, r *http.Request, cfg *Config) {
	mt, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || !strings.HasPrefix(mt, "multipart/") || params["boundary"] == "" {
		writeAPIError(w, http.StatusBadRequest, "multipart/form-data body required")
		return
	}
	mr := multipart.NewReader(http.MaxBytesReader(w, r.Body, maxTranscribeBytes), params["boundary"])
	var parts []formPart
	var model string
	var file []byte
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid multipart body")
			return
		}
		data, err := io.ReadAll(p)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid multipart body")
			return
		}
		switch p.FormName() {
		case "model":
			model = strings.TrimSpace(string(data))
		case "file":
			file = data
		}
		parts = append(parts, formPart{name: p.FormName(), filename: p.FileName(), header: p.Header, data: data})
	}
	if model == "" {
		writeAPIError(w, http.StatusBadRequest, "model is required")
		return
	}
	if len(file) == 0 {
		writeAPIError(w, http.StatusBadRequest, "file is required")
		return
	}
	if !cfg.metered() {
		writeAPIError(w, http.StatusServiceUnavailable, "audio is not available on this gateway")
		return
	}
	estSecs := audioSecondsFromBytes(file)
	ctx := r.Context()
	tenant, capable, res, ok := audioPrelude(w, r, cfg, model, false, estSecs)
	if !ok {
		return
	}

	var termErr error
	exhausted := false
	for i, ep := range capable {
		hasNext := i < len(capable)-1
		cred, err := cfg.Meter.Credential(ctx, tenant, ep.Vendor)
		if err != nil {
			termErr = err
			if hasNext {
				continue
			}
			exhausted = true
			break
		}
		body, ct := buildMultipart(parts, ep.EgressModelID)
		egress := openEgress(ctx, cfg.Meter, res, cred, ep.Provider)
		resp, err := egress.transcribe(adapter.TranscribeRequest{ContentType: ct, Body: body})
		var out []byte
		if err == nil {
			out, err = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
		if err != nil {
			termErr = err
			if hasNext && shouldFallback(err) {
				continue
			}
			exhausted = shouldFallback(err)
			break
		}
		secs := reportedSeconds(out)
		if secs <= 0 {
			secs = estSecs
		}
		settled, serr := egress.settle(frmeter.Usage{InputTokens: secs, ModelID: ep.Model.ID, Vendor: ep.Vendor})
		if serr != nil {
			writeMeterError(w, serr)
			return
		}
		cfg.accrueProviderEarning(ep.Vendor, settled)
		ctype := resp.ContentType
		if ctype == "" {
			ctype = "application/json"
		}
		w.Header().Set("Content-Type", ctype)
		w.Header().Set("X-Generation-Id", completionID(cfg, egress))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(out)
		return
	}
	cfg.Meter.Release(ctx, res) //nolint:errcheck // best-effort full refund; nothing was billed
	if exhausted {
		writeAPIError(w, http.StatusBadGateway, "all providers failed")
		return
	}
	writeAttemptError(w, termErr)
}

// buildMultipart re-encodes the received form with the model part rewritten to the vendor's
// wire id (file and every other part relayed byte-for-byte).
func buildMultipart(parts []formPart, egressModel string) ([]byte, string) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, p := range parts {
		if p.name == "model" {
			_ = mw.WriteField("model", egressModel)
			continue
		}
		pw, err := mw.CreatePart(p.header)
		if err != nil {
			continue
		}
		_, _ = pw.Write(p.data)
	}
	_ = mw.Close()
	return buf.Bytes(), mw.FormDataContentType()
}

// reportedSeconds extracts the vendor-reported audio duration from a JSON transcription reply,
// rounded UP to whole seconds; 0 when absent or the reply is not JSON (text/srt/vtt formats).
func reportedSeconds(body []byte) int {
	var v struct {
		Duration      float64 `json:"duration"`
		InputLengthMs float64 `json:"input_length_ms"`
	}
	if json.Unmarshal(body, &v) != nil {
		return 0
	}
	s := v.Duration
	if s <= 0 {
		s = v.InputLengthMs / 1000
	}
	if s <= 0 {
		return 0
	}
	return int(math.Ceil(s))
}

// audioSecondsFromBytes sizes an upload: exact for a PCM WAV (RIFF header byte rate), else a
// 128 kbit/s estimate. Always at least 1.
func audioSecondsFromBytes(b []byte) int {
	if len(b) >= 44 && string(b[0:4]) == "RIFF" && string(b[8:12]) == "WAVE" {
		// Walk chunks for fmt (byte rate) and data (size).
		var byteRate, dataLen uint32
		for off := 12; off+8 <= len(b); {
			id := string(b[off : off+4])
			sz := binary.LittleEndian.Uint32(b[off+4 : off+8])
			if id == "fmt " && off+8+12 <= len(b) {
				byteRate = binary.LittleEndian.Uint32(b[off+16 : off+20])
			}
			if id == "data" {
				dataLen = sz
				if int(dataLen) > len(b)-off-8 { // streamed WAV with a placeholder size
					dataLen = uint32(len(b) - off - 8)
				}
				break
			}
			off += 8 + int(sz) + int(sz&1)
		}
		if byteRate > 0 && dataLen > 0 {
			return int(math.Ceil(float64(dataLen) / float64(byteRate)))
		}
	}
	n := int(math.Ceil(float64(len(b)) / fallbackAudioBytesPerSec))
	if n < 1 {
		n = 1
	}
	return n
}
