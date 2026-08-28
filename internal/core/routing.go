package core

// routing.go is freerouter's REAL metered egress path (freerouter-ffa), now with TRANSPARENT
// FALLBACK across a resolved CANDIDATE LIST (routing-engine outcome D). It drives the full
// in-process lifecycle the contract mandates for every routed token:
//
//	Resolve(bearer) → cat.Resolve(RouteSpec) → EstimateMicro(worst-case candidate)
//	→ Reserve(estimate) ──┐  (ONE reservation, sized to the most expensive candidate)
//	                      │  for each candidate, on the SAME reservation:
//	                      ├─ Credential(tenant, ep.Vendor)   (per-endpoint, at egress)
//	                      ├─ provider egress via meteredEgress (egress.go, the only door)
//	                      ├─ success → Settle(served vendor|modelID) + record; RETURN
//	                      └─ fallbackable error + next candidate → CONTINUE (same reservation)
//	  exhausted / terminal → Release(reservation) exactly once → error
//
// Reserve runs BEFORE any provider is touched, and a provider is reachable ONLY through a
// meteredEgress (egress.go) that requires the reservation handle — so no token leaves without
// being metered (CONTRACT-SEAM-2, C-6/C-7), and fallback merely re-constructs meteredEgress
// against the SAME opaque reservation: the type-system un-bypassability is untouched. Metering
// correctness across fallback is exact: exactly ONE Settle (against the endpoint that actually
// served) OR exactly ONE Release (on exhaustion) per request — never both, never neither, never
// twice. freerouter computes no cost and stores no usage: cost/is_byok come from the seam's
// settled result. The wire shapes mirror the OpenRouter oracle (§1.2).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/catalog"
	"github.com/3dl-dev/freerouter/internal/catalog/health"
	frmeter "github.com/3dl-dev/freerouter/internal/meter"
)

// errStreamNotStarted is the sentinel for a streaming attempt that failed (or ended empty)
// BEFORE the first CONTENT chunk was flushed to the client (routing-engine design §3.3). Only
// such an attempt may fall back to the next candidate — once a content byte reaches the client
// the stream is committed to that provider and can no longer be re-routed. It classifies as
// fallbackable in shouldFallback (a not-yet-started stream is inherently retryable).
var errStreamNotStarted = errors.New("core: stream produced no content before failing")

// meteredChatResponse is the non-streaming response with the seam-settled usage envelope
// (oracle §1.2 + MOAT-DIVERGE cost/is_byok). Distinct from the stub's ChatCompletionResponse
// so cost/is_byok appear ONLY when they are the meter's authoritative settled numbers.
type meteredChatResponse struct {
	ID                 string                 `json:"id"`
	Object             string                 `json:"object"`
	Created            int64                  `json:"created"`
	Model              string                 `json:"model"`
	Choices            []ChatCompletionChoice `json:"choices"`
	Usage              MeteredUsage           `json:"usage"`
	FreeRouterMetadata *FreeRouterMetadata    `json:"freerouter_metadata,omitempty"`
	// SystemFingerprint is the OpenAI-standard nullable backend fingerprint (oracle
	// ChatResult.system_fingerprint, an oracle-REQUIRED field, parity epic #5). freerouter
	// is a router, not a single backend, so it has no stable fingerprint to report — the
	// field is present (nil → JSON null), which the oracle allows (type [string,null]).
	// No omitempty: the oracle requires the key to be present even when null.
	SystemFingerprint *string `json:"system_fingerprint"`
}

// responseEncoder is the ENCODER SEAM: the one shape-specific step of the metered path. The
// reserve → credential → egress → settle → fallback control flow in nonStreamMetered/streamMetered
// is byte-identical across every OpenAI-compatible surface freerouter exposes; only the FINAL
// marshalling of the served result differs. Generalizing the former `legacy bool` into this
// interface lets a new surface (Responses) ride the SAME metered path — so the six metering-
// correctness invariants (fallback_test.go) cover it by construction, with no forked egress.
//
//   - encodeNonStream renders the buffered result (one JSON body).
//   - encodeStreamChunk renders the SSE event(s) for one streamed content chunk.
//   - encodeStreamTerminal renders the SSE event(s) for the terminal settled-usage chunk.
//   - encodeStreamError renders the SSE event(s) for a routing failure conveyed over an
//     already-committed stream (exhaustion, or a post-commit anomaly).
//
// The stream methods return an ORDERED SLICE of events: chat/legacy always emit exactly one
// (a single chat.completion.chunk), but the Responses surface's `response.*` event protocol
// emits SEVERAL discrete SSE frames per upstream chunk (e.g. output_item.added +
// content_part.added + output_text.delta on the first content chunk) — streamMetered writes
// each returned event as its own `data:` frame, in order, so no encoder is forced to fork the
// one-event-per-chunk shape of the loop.
//
// Impls: chatEncoder (chat.completion), legacyEncoder (text_completion), responsesEncoder
// (response — responses.go). cost/is_byok in `usage` are the meter's settled numbers, relayed by
// the encoder verbatim; an encoder computes no price.
type responseEncoder interface {
	encodeNonStream(cfg *Config, egress meteredEgress, model string, choices []adapter.Choice, usage MeteredUsage, meta *FreeRouterMetadata) any
	encodeStreamChunk(id string, created int64, model string, choices []adapter.ChunkChoice) []any
	encodeStreamTerminal(id string, created int64, model string, usage *MeteredUsage, meta *FreeRouterMetadata) []any
	encodeStreamError(id string, created int64, model string, msg string) []any
}

// streamErrorFrame is the shared OpenRouter-style error frame (chat.completion.chunk carrying an
// `error` body) chat/legacy both emit for a routing failure conveyed over an already-committed
// SSE stream. It is unchanged from the pre-encoder-seam inline shape (a pure extraction).
type streamErrorFrame struct {
	ID      string       `json:"id"`
	Object  string       `json:"object"`
	Created int64        `json:"created"`
	Error   APIErrorBody `json:"error"`
}

func newStreamErrorFrame(id string, created int64, msg string) streamErrorFrame {
	return streamErrorFrame{
		ID:      id,
		Object:  "chat.completion.chunk",
		Created: created,
		Error:   APIErrorBody{Code: http.StatusBadGateway, Message: msg},
	}
}

// chatEncoder renders the OpenAI/OpenRouter chat.completion envelope — the default surface. Its
// output is byte-identical to the pre-seam inline marshalling (the encoder is a pure extraction).
type chatEncoder struct{}

func (chatEncoder) encodeNonStream(cfg *Config, egress meteredEgress, model string, choices []adapter.Choice, usage MeteredUsage, meta *FreeRouterMetadata) any {
	return meteredChatResponse{
		ID:                 completionID(cfg, egress),
		Object:             "chat.completion",
		Created:            cfg.now().Unix(),
		Model:              model,
		Choices:            toCoreChoices(choices),
		Usage:              usage,
		FreeRouterMetadata: meta,
	}
}

func (chatEncoder) encodeStreamChunk(id string, created int64, model string, choices []adapter.ChunkChoice) []any {
	return []any{ChatCompletionChunk{
		ID:      id,
		Object:  "chat.completion.chunk",
		Created: created,
		Model:   model,
		Choices: toCoreChunkChoices(choices),
	}}
}

func (chatEncoder) encodeStreamTerminal(id string, created int64, model string, usage *MeteredUsage, meta *FreeRouterMetadata) []any {
	return []any{ChatCompletionChunk{
		ID:                 id,
		Object:             "chat.completion.chunk",
		Created:            created,
		Model:              model,
		Choices:            []ChatCompletionChunkChoice{},
		Usage:              usage,
		FreeRouterMetadata: meta,
	}}
}

func (chatEncoder) encodeStreamError(id string, created int64, model string, msg string) []any {
	return []any{newStreamErrorFrame(id, created, msg)}
}

// legacyEncoder renders the legacy text_completion envelope (choices[].text) for /completions.
// Its output is byte-identical to the pre-seam inline `legacy` branch (a pure extraction).
type legacyEncoder struct{}

func (legacyEncoder) encodeNonStream(cfg *Config, egress meteredEgress, model string, choices []adapter.Choice, usage MeteredUsage, meta *FreeRouterMetadata) any {
	return toTextCompletionResponse(completionID(cfg, egress), cfg.now().Unix(), model, choices, usage, meta)
}

func (legacyEncoder) encodeStreamChunk(id string, created int64, model string, choices []adapter.ChunkChoice) []any {
	return []any{toTextCompletionChunk(id, created, model, choices, nil, nil)}
}

func (legacyEncoder) encodeStreamTerminal(id string, created int64, model string, usage *MeteredUsage, meta *FreeRouterMetadata) []any {
	return []any{toTextCompletionChunk(id, created, model, nil, usage, meta)}
}

func (legacyEncoder) encodeStreamError(id string, created int64, model string, msg string) []any {
	return []any{newStreamErrorFrame(id, created, msg)}
}

// routeMetered handles POST /chat/completions on the metered path. It resolves the candidate
// list, sizes and takes ONE reservation, then dispatches to the streaming or buffered fallback
// executor — both of which own the settle/release lifecycle over that single reservation.
//
// enc selects the RESPONSE SHAPE only (the encoder seam): chatEncoder emits the chat.completion
// envelope; legacyEncoder emits the legacy text_completion envelope (choices[].text) for the
// /completions surface; responsesEncoder emits the Responses `response` envelope for the
// /responses surface. Each non-chat surface translates its request into a chat request and reuses
// this exact metered/routing/fallback/settle machinery, so ALL surfaces are un-bypassably metered
// identically to chat (the six invariants hold by construction; nothing forks here — only the FINAL
// marshalling routes through enc). The reserve/settle/release/fallback control flow is shape-agnostic.
func routeMetered(w http.ResponseWriter, r *http.Request, cfg *Config, req ChatCompletionRequest, enc responseEncoder) {
	ctx := r.Context()

	// (2) Resolve the opaque Bearer to a nested tenant node via the linked resolver.
	tok, _ := bearerToken(r)
	tenant, err := cfg.Meter.Resolve(ctx, tok)
	if err != nil {
		writeMeterError(w, err)
		return
	}

	// --- PRESETS (#298) request-prep: resolve a referenced preset and merge it as the BASE ---
	// When the request references a saved preset (model "@preset/<slug>", combined
	// "vendor/model@preset/<slug>", or a top-level "preset" field), fold the preset's
	// model/params/system/provider in with the request's own explicit fields overriding
	// (request wins). This runs BEFORE any provider-pref parse / model partition / reservation,
	// so the rest of routeMetered sees the fully-resolved request. It rewrites only req fields —
	// no reserve/settle/release/fallback touch — so the six metering invariants are untouched. A
	// referenced-but-missing preset is a clean client error here (no reservation involved).
	if status, msg := applyPreset(ctx, cfg.Products, tenant.AccountID(), &req); status != 0 {
		writeAPIError(w, status, msg)
		return
	}
	// --- end presets ---

	// Build the RouteSpec: primary model ++ req.Models, the parsed provider prefs, and which
	// parameters the request actually uses (for require_parameters). Malformed prefs → 400.
	prefs, err := catalog.ParseProviderPrefs(req.Provider)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "malformed provider preferences")
		return
	}

	// STRUCTURED OUTPUTS (epic #4): validate the response_format REQUEST shape against the
	// oracle before any reservation — a malformed json_schema config is a client 400, caught
	// here (pre-metering, so no reserve/release is involved). A well-formed config is forwarded
	// verbatim to the upstream (toAdapterRequest threads ResponseFormat unchanged); strict
	// conformance of the RESPONSE is checked post-settle on the non-streaming path.
	if _, err := parseResponseFormat(req.ResponseFormat); err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}

	// MULTIMODAL (epic #4): validate the request's image content-part shape against the oracle
	// invariant (an image_url part requires a non-empty url) BEFORE any reservation — a
	// structurally-malformed vision request is a client 400 here (pre-metering, no reserve/
	// release involved). Well-formed image/file/text parts are forwarded verbatim (content is
	// raw JSON, threaded unchanged to egress); freerouter drops no content part.
	if err := validateMultimodal(req.Messages); err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	// --- epic #8 account-default provider prefs (MINIMAL, localized; do not fold into egress) ---
	// When the request carries NO `provider` object of its own, apply the account's SAVED default
	// provider prefs (settings.go / GET-PUT /api/v1/settings). A request's own prefs always win
	// (this branch is skipped when req.Provider is present); a nil product store or no saved
	// default leaves prefs at the parsed request value, so routing is unchanged. This is the ONLY
	// settings→routing touch and it does not alter the reservation/fallback/metering invariants.
	if len(req.Provider) == 0 {
		if def, ok := accountDefaultPrefs(r, cfg.Products, tenant); ok {
			prefs = def
		}
	}
	// --- end epic #8 ---
	// route:"fallback" (legacy OpenRouter alias, design §4.2): no separate mechanism — it just
	// ensures allow_fallbacks is on so the models[] fallback chain is honored.
	if requestsFallbackRoute(req) {
		on := true
		prefs.AllowFallbacks = &on
	}

	params := catalog.RequestedParams{Names: requestedParamNames(req)}

	// Model partition. Normally: primary model ++ req.Models. For "openrouter/auto" (design §4.3)
	// the router — not the caller — picks the candidate models: a minimal cheapest-that-works
	// heuristic over the catalog, degrading to a hardcoded default set if the catalog yields none,
	// so a request never fails because routing infra hiccuped. The resolver + fallback then apply
	// unchanged, and the response echoes the REAL served model (ep.Model.ID), never "openrouter/auto".
	var models []string
	if catalog.IsAutoModel(req.Model) {
		// USAGE-INFORMED auto (freerouter-87a): rank candidates by the tenant's recent recorded
		// usage (read-only, behind the Meter.Usage seam — see auto_signal.go), tie-broken by price.
		// A nil signal (no usage / read error) makes AutoCandidates fall back to the price heuristic.
		signal := autoUsageSignal(ctx, cfg.Meter, tenant)
		models = cfg.Catalog.AutoCandidates(params, 0, signal)
		if len(models) == 0 {
			models = autoDefaultModels
		}
	} else {
		models = append([]string{req.Model}, req.Models...)
	}

	spec := catalog.RouteSpec{
		Models: models,
		Prefs:  prefs,
		Params: params,
		Now:    cfg.now(),
		Seed:   nil,
	}
	result, err := cfg.Catalog.Resolve(spec)
	if err != nil {
		if errors.Is(err, catalog.ErrNoEndpoints) {
			writeAPIError(w, http.StatusNotFound, "no endpoints found for model "+req.Model)
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "routing error")
		return
	}
	candidates := result.Candidates

	// A DIRECT request for a NON-chat model (embedding/image/speech/video) resolves to real
	// endpoints — the vendor DOES serve it — but every one would reject a /chat/completions POST,
	// producing an opaque 502 "all providers failed" AFTER a wasted reservation. Reject it cleanly
	// here, BEFORE reserving, naming the model's actual output modality so the caller knows to use
	// the right surface. (Auto requests are already filtered to chat-capable candidates upstream in
	// AutoCandidates, so this only ever fires for an explicit non-chat model id — freerouter-45f.)
	if !anyChatCapable(candidates) {
		writeAPIError(w, http.StatusBadRequest, nonChatModelMessage(req.Model, candidates))
		return
	}

	// --- epic #4 REQUEST PREP: message transforms + web-search grounding (localized; pre-reserve)
	// These run AFTER Resolve (the candidates' context windows / served vendors are now known) and
	// BEFORE the reservation is sized/taken, so the reservation reflects the FINAL request. They
	// rewrite ONLY req.Messages; they touch no reservation/settle/release/fallback control flow, so
	// the six metering-correctness invariants (fallback_test.go) are untouched. A sibling lane
	// (#10 rate-limits) owns 429/metering in this file — this block deliberately avoids that seam.
	//   - applyTransforms: middle-out compression when the prompt overflows the resolved context.
	//   - applyWebSearch:  `:online`/web-plugin grounding via the pluggable seam (degrade-clean stub).
	req = applyTransforms(req, candidates)
	req = applyWebSearch(ctx, cfg, req)
	// --- end epic #4 request prep ---

	// allow_fallbacks:false stops after the FIRST endpoint (its error is surfaced verbatim).
	// The resolver already truncates OTHER models; here we also cap to a single endpoint.
	allowFallbacks := prefs.AllowFallbacks == nil || *prefs.AllowFallbacks

	// (3) Size the reservation to the WORST-CASE candidate so whichever endpoint wins settles
	// within the hold (the meter delta-settles down to the actual served cost). Estimate per
	// candidate by its composite price key (vendor|modelID); take the max.
	est, err := worstCaseEstimate(ctx, cfg.Meter, tenant, candidates, req)
	if err != nil {
		writeMeterError(w, err)
		return
	}
	// Reserve ONCE against the nested sub-wallet BEFORE any egress. A depleted wallet /
	// exceeded budget returns 402 HERE — never masked by fallback (CONTRACT-EGRESS-2, C-7).
	res, err := cfg.Meter.Reserve(ctx, tenant, est)
	if err != nil {
		writeMeterError(w, err)
		return
	}

	if req.Stream {
		streamMetered(ctx, w, cfg, tenant, res, candidates, req, allowFallbacks, enc)
		return
	}
	nonStreamMetered(ctx, w, cfg, tenant, res, candidates, req, allowFallbacks, enc)
}

// anyChatCapable reports whether ANY resolved candidate can serve a chat completion (text output).
// Coalescing groups endpoints by canonical model identity, so a model's candidates share a
// modality in practice; a false result cleanly means "this model is not a chat model."
func anyChatCapable(candidates []catalog.Endpoint) bool {
	for _, e := range candidates {
		if e.ChatCapable() {
			return true
		}
	}
	return false
}

// nonChatModelMessage builds the 400 body for a non-chat model POSTed to /chat/completions,
// naming the model's declared output modality (image/embedding/audio/video) so the caller knows
// why. Falls back to a generic phrasing when the modality is undeclared (which never reaches here,
// since undeclared endpoints are treated as chat-capable).
func nonChatModelMessage(model string, candidates []catalog.Endpoint) string {
	kind := ""
	for _, e := range candidates {
		for _, m := range e.Model.Architecture.OutputModalities {
			if m != "text" && m != "" {
				kind = m
				break
			}
		}
		if kind != "" {
			break
		}
	}
	if kind == "" {
		return "model " + model + " is not a chat model; /chat/completions serves text-output models"
	}
	return "model " + model + " is a " + kind + " model, not a chat model; /chat/completions serves text-output models"
}

// worstCaseEstimate returns the largest per-candidate reservation estimate, so the single hold
// covers whichever endpoint the fallback loop ends up serving. It prices each candidate by its
// composite key (vendor|modelID); if no candidate's composite key is priced it falls back to
// the bare requested model id (a back-compat / single-endpoint source). A free (zero-price)
// model legitimately estimates 0 — that is not an error.
func worstCaseEstimate(ctx context.Context, m frmeter.Meter, tenant frmeter.TenantRef, candidates []catalog.Endpoint, req ChatCompletionRequest) (int64, error) {
	inputEst := estimateInputTokens(req)
	var maxEst int64
	priced := false
	for _, ep := range candidates {
		e, err := m.EstimateMicro(ctx, tenant, ep.Key, inputEst)
		if err != nil {
			continue // this endpoint's composite key is not priced; try the others
		}
		priced = true
		if e > maxEst {
			maxEst = e
		}
	}
	if priced {
		return maxEst, nil
	}
	// No candidate resolved a composite-key price; size off the bare model id (the meter's
	// composite-key fallback). If that is unpriceable too, surface the meter's error (404).
	return m.EstimateMicro(ctx, tenant, req.Model, inputEst)
}

// nonStreamMetered runs the buffered fallback loop over one reservation: for each candidate,
// resolve its credential, egress, and on success Settle against the SERVED endpoint and relay.
// A fallbackable failure with a next candidate continues on the SAME reservation; exhaustion or
// a terminal (non-fallbackable) error releases the reservation exactly once and surfaces.
func nonStreamMetered(ctx context.Context, w http.ResponseWriter, cfg *Config, tenant frmeter.TenantRef, res frmeter.Reservation, candidates []catalog.Endpoint, req ChatCompletionRequest, allowFallbacks bool, enc responseEncoder) {
	areq := toAdapterRequest(req)

	n := len(candidates)
	if !allowFallbacks {
		n = 1 // only the primary endpoint may be tried; its error surfaces verbatim
	}

	var termErr error
	exhausted := false
	for i := 0; i < n; i++ {
		ep := candidates[i]
		hasNext := allowFallbacks && i < n-1

		// Send THIS candidate its own wire id: the meter prices/settles on the catalog id
		// (ep.Model.ID / ep.Key), but the vendor must receive its vendor-native id. Set per
		// candidate — different vendors serve the same logical model under different ids, and
		// auto/fallback picks candidates whose ids differ from the requested one (freerouter-45f).
		areq.Model = ep.EgressModelID

		cred, err := cfg.Meter.Credential(ctx, tenant, ep.Vendor)
		if err != nil {
			// A missing/unconfigured provider credential is fallbackable (try the next vendor).
			termErr = err
			if hasNext {
				continue
			}
			exhausted = allowFallbacks
			break
		}

		// The reservation-gated egress: the provider is unreachable without `res`, and every
		// attempt re-uses the SAME `res` — no new egress door, opacity intact.
		egress := openEgress(ctx, cfg.Meter, res, cred, ep.Provider)
		t0 := time.Now()
		resp, err := egress.chat(areq)
		lat := time.Since(t0)
		if err != nil {
			// TELEMETRY (epic #3): a failed attempt is recorded as a NON-BILLING side-effect
			// BEFORE the fallback branch — it never alters the decision below (which is the
			// unchanged shouldFallback classification) and a store fault is swallowed.
			cfg.recordAttempt(ep.Key, health.Outcome{Success: false})
			termErr = err
			if hasNext && shouldFallback(err) {
				continue
			}
			exhausted = allowFallbacks && shouldFallback(err)
			break
		}

		// SUCCESS: Settle against the endpoint that ACTUALLY served, so composite pricing
		// charges its real price (invariant #1 + #3). Exactly one Settle; NO Release.
		pt, ct := providerTokens(resp.Usage)
		cr, cw := providerCacheTokens(resp.Usage)
		// TELEMETRY: record the successful round-trip's measured latency + throughput. This is
		// pure observability recorded from the provider-reported tokens; it happens BEFORE
		// Settle and never touches the money path (a settle fault below is unaffected).
		cfg.recordAttempt(ep.Key, health.Outcome{Success: true, Latency: lat, Duration: lat, OutputTokens: ct})
		settled, serr := egress.settle(cacheSplitUsage(pt, ct, cr, cw, ep.Model.ID, ep.Vendor))
		if serr != nil {
			// Settle failed after a served round-trip. The meter's Settle already refunds both
			// holds on an unpriceable model, so do NOT Release again; surface the meter error.
			writeMeterError(w, serr)
			return
		}
		cfg.accrueProviderEarning(ep.Vendor, settled)

		// STRUCTURED OUTPUTS (epic #4): when the request demanded STRICT json_schema, validate
		// the served content conforms (valid JSON + top-level required keys). Settle has already
		// run — the provider consumed tokens, so exactly one Settle stands regardless (invariants
		// intact); a strict violation is surfaced as a 502 upstream fault (the provider failed the
		// contract the client opted into). Non-strict json_schema stays pure passthrough.
		if verr := validateStrictResponse(req.ResponseFormat, resp.Choices); verr != nil {
			writeAPIError(w, http.StatusBadGateway, "upstream violated strict response_format: "+verr.Error())
			return
		}

		usage := meteredUsage(pt, ct, cr, cw, settled)
		meta := servedMetadata(req.Model, candidates, i, settled.IsBYOK)
		// The ONLY shape-specific step: route the served result through the surface's encoder
		// (chat / legacy text_completion / responses). Everything above — reserve, credential,
		// egress, settle, fallback — is byte-identical across surfaces, so the six metering
		// invariants cover every encoder by construction.
		writeJSON(w, http.StatusOK, enc.encodeNonStream(cfg, egress, ep.Model.ID, resp.Choices, usage, meta))
		return
	}

	// Exhausted every candidate (or hit a terminal error). Release the reservation EXACTLY
	// once — no attempt settled, so the wallet returns to its exact pre-request balance.
	cfg.Meter.Release(ctx, res) //nolint:errcheck // best-effort full refund; nothing was billed
	if exhausted {
		writeAPIError(w, http.StatusBadGateway, "all providers failed")
		return
	}
	writeAttemptError(w, termErr)
}

// streamMetered relays the chosen provider's SSE to the client unbuffered (flush-per-event),
// with fallback ONLY while no content has reached the client (design §3.3). Once the first
// content chunk is flushed the stream is committed to that provider: it Settles on the
// provider's reported tokens (or Releases if none) and closes [DONE] — never falling back.
// A pre-content failure re-tries the next candidate on the SAME reservation. The stream runs
// under a deadline strictly below the linked ReservationTTL (CONTRACT-EGRESS-4).
func streamMetered(ctx context.Context, w http.ResponseWriter, cfg *Config, tenant frmeter.TenantRef, res frmeter.Reservation, candidates []catalog.Endpoint, req ChatCompletionRequest, allowFallbacks bool, enc responseEncoder) {
	sse, err := newSSEWriter(w)
	if err != nil {
		cfg.Meter.Release(ctx, res) //nolint:errcheck // best-effort refund; egress never opened
		writeAPIError(w, http.StatusInternalServerError, "streaming unsupported by this host")
		return
	}

	areq := toAdapterRequest(req)
	created := cfg.now().Unix()

	// STRUCTURED OUTPUTS (epic #4, streaming — freerouter-e42). When the request demanded STRICT
	// json_schema, we accumulate the streamed assistant content and validate the assembled JSON at
	// stream end (best-effort DETECT: flushed bytes can't be recalled, so a violation is reported
	// as a trailing SSE error event rather than a 502 — see structured.go). strictOn is false for
	// non-strict / non-json_schema requests, leaving the streaming path byte-identical to before.
	strictSpec, strictOn := strictJSONSchemaSpec(req.ResponseFormat)

	n := len(candidates)
	if !allowFallbacks {
		n = 1
	}

	var id string
	var termErr error
	exhausted := false
	for i := 0; i < n; i++ {
		ep := candidates[i]
		hasNext := allowFallbacks && i < n-1

		// Per-candidate vendor-native wire id (see nonStreamMetered; freerouter-45f).
		areq.Model = ep.EgressModelID

		cred, err := cfg.Meter.Credential(ctx, tenant, ep.Vendor)
		if err != nil {
			termErr = err
			if hasNext {
				continue
			}
			exhausted = allowFallbacks
			break
		}

		egress := openEgress(ctx, cfg.Meter, res, cred, ep.Provider)
		if id == "" {
			id = completionID(cfg, egress) // stable across attempts (shared reservation)
		}

		streamCtx, cancel := context.WithTimeout(egress.ctx, cfg.streamMaxDuration())

		var provUsage *adapter.Usage
		wroteContent := false
		// STRICT streaming accumulator (freerouter-e42): per-choice assembled content, built AS
		// deltas flush (the client still sees the live stream). Reset per attempt — fallback only
		// happens before any content commits, so a re-routed attempt starts with a clean buffer.
		// Left nil/unused entirely when strictOn is false.
		var assembled map[int]*strings.Builder
		if strictOn {
			assembled = map[int]*strings.Builder{}
		}
		// TELEMETRY (epic #3): wall-clock timing for this attempt. t0 anchors the attempt;
		// firstContentAt is stamped when the first CONTENT chunk flushes (time-to-first-token
		// latency). Both are pure observability — they never gate a chunk relay or fallback.
		t0 := time.Now()
		var firstContentAt time.Time
		relayErr := egress.stream(streamCtx, areq, func(chunk adapter.ChatChunk) error {
			// The provider's terminal usage chunk feeds Settle; it is not relayed verbatim —
			// freerouter emits its own final chunk carrying the SETTLED usage instead.
			if chunk.Usage != nil {
				provUsage = chunk.Usage
				return nil
			}
			// Shape-specific step only: the surface's encoder renders this content chunk as an
			// ORDERED slice of SSE events (one for chat/legacy; possibly several for Responses'
			// response.* protocol) — each is its own `data:` frame, written in order.
			for _, ev := range enc.encodeStreamChunk(id, created, ep.Model.ID, chunk.Choices) {
				b, _ := json.Marshal(ev)
				if werr := sse.writeData(string(b)); werr != nil {
					return werr
				}
			}
			// STRICT streaming (freerouter-e42): accumulate the text deltas AFTER they flush, so
			// the assembled JSON can be validated at stream end without ever delaying a byte.
			if strictOn {
				for _, c := range chunk.Choices {
					if c.Delta.Content == "" {
						continue
					}
					sb := assembled[c.Index]
					if sb == nil {
						sb = &strings.Builder{}
						assembled[c.Index] = sb
					}
					sb.WriteString(c.Delta.Content)
				}
			}
			// A CONTENT (or tool-call) delta reaching the client commits the stream to this
			// provider — a role-only / empty delta does not (we can still re-route).
			if chunkHasContent(chunk) {
				if firstContentAt.IsZero() {
					firstContentAt = time.Now()
				}
				wroteContent = true
			}
			return nil
		})
		cancel()

		if !wroteContent && provUsage == nil {
			// Nothing reached the client yet → this attempt may still fall back. Classify the
			// failure: a clean-but-empty stream (relayErr == nil) is retryable via the sentinel.
			// TELEMETRY: a stream that produced no content is a failed attempt (non-billing).
			cfg.recordAttempt(ep.Key, health.Outcome{Success: false})
			attemptErr := relayErr
			if attemptErr == nil {
				attemptErr = errStreamNotStarted
			}
			termErr = attemptErr
			if hasNext && shouldFallback(attemptErr) {
				continue // re-route on the SAME reservation; no bytes were committed
			}
			exhausted = allowFallbacks && shouldFallback(attemptErr)
			break
		}

		// COMMITTED: content was flushed (or the provider reported usage). No fallback past
		// here. Settle on the reported tokens, or Release if the stream aborted with none.
		pt, ct := providerTokens(provUsage)
		if relayErr != nil && provUsage == nil {
			// Mid-stream failure AFTER the first flush, no usage reported → nothing to bill.
			// TELEMETRY: the provider delivered then died — a failed attempt (non-billing).
			cfg.recordAttempt(ep.Key, health.Outcome{Success: false})
			cfg.Meter.Release(ctx, res) //nolint:errcheck // full refund; partial delivery, no usage
			_ = sse.writeDone()
			return
		}
		// TELEMETRY: a committed, usage-bearing stream is a success. Latency is time-to-first-
		// token (fallback to total span if usage arrived with no content flush); throughput is
		// the provider's completion tokens over the full generation span. Non-billing side-effect.
		cr, cw := providerCacheTokens(provUsage)
		streamLatency := time.Since(t0)
		if !firstContentAt.IsZero() {
			streamLatency = firstContentAt.Sub(t0)
		}
		cfg.recordAttempt(ep.Key, health.Outcome{Success: true, Latency: streamLatency, Duration: time.Since(t0), OutputTokens: ct})
		settled, serr := egress.settle(cacheSplitUsage(pt, ct, cr, cw, ep.Model.ID, ep.Vendor))
		if serr != nil {
			_ = sse.writeDone()
			return
		}
		cfg.accrueProviderEarning(ep.Vendor, settled)

		mu := meteredUsage(pt, ct, cr, cw, settled)
		meta := servedMetadata(req.Model, candidates, i, settled.IsBYOK)
		// Shape-specific step only: the surface's encoder renders the terminal settled-usage
		// event(s) (a single chunk for chat/legacy; the closing response.* events + response.completed
		// for Responses).
		for _, ev := range enc.encodeStreamTerminal(id, created, ep.Model.ID, &mu, meta) {
			b, _ := json.Marshal(ev)
			_ = sse.writeData(string(b))
		}
		// STRICT streaming validation (freerouter-e42), AT STREAM END, on the committed+settled
		// path. The settle above already stands (exactly one billing event); this is an
		// observe-and-report side effect only. The content bytes have flushed, so a violation is
		// surfaced as a TRAILING error event (best-effort DETECT) + logged, then [DONE] — never a
		// 502, which is impossible once bytes are on the wire.
		if strictOn {
			if verr := validateStreamedStrictChoices(strictSpec, assembled); verr != nil {
				log.Printf("core: strict response_format violation on streamed completion %s: %v", id, verr)
				writeStreamErrorFrame(sse, enc, id, created, ep.Model.ID, "upstream violated strict response_format: "+verr.Error())
			}
		}
		_ = sse.writeDone()
		return
	}

	// Exhausted / terminal before any content committed. Release the reservation exactly once
	// (wallet returns to its exact pre-request balance) and convey the error over the SSE
	// channel (headers are already a 200, so the failure rides as an error frame + [DONE]).
	cfg.Meter.Release(ctx, res) //nolint:errcheck // best-effort full refund; nothing billed
	if id == "" {
		id = cfg.newID()
	}
	if exhausted {
		writeStreamError(sse, enc, id, created, req.Model, "all providers failed")
		return
	}
	writeStreamError(sse, enc, id, created, req.Model, attemptErrorMessage(termErr))
}

// shouldFallback classifies whether an egress error warrants trying the next candidate
// endpoint (routing-engine design §3.2). It falls back on: a not-yet-started stream, any
// missing/misconfigured credential or other non-402 seam error, a provider HTTP 429 / 5xx /
// 401 / 403 / 408 / 413, and any un-typed transport/connection error. It does NOT fall back
// on our-meter 402 (depleted — surfaced immediately, never masked) or a provider client-class
// 400 (retrying another provider will not fix a malformed request).
func shouldFallback(err error) bool {
	if err == nil {
		return false
	}
	// A stream that produced no content is inherently retryable.
	if errors.Is(err, errStreamNotStarted) {
		return true
	}
	// Our OWN meter 402 (depleted sub-wallet / budget) must NEVER be masked by fallback.
	if metering.HTTPStatus(err) == http.StatusPaymentRequired {
		return false
	}
	// A seam error surfacing INSIDE an attempt is a credential/config fault (the 402 case is
	// already excluded above) — fallbackable: the next vendor may be reachable.
	var me *metering.MeterError
	if errors.As(err, &me) {
		return true
	}
	// A provider egress error carrying an upstream HTTP status classifies by that status.
	var pe *adapter.ProviderError
	if errors.As(err, &pe) {
		return adapter.IsFallbackableStatus(pe.StatusCode)
	}
	// Un-typed provider/transport error (dial failure, timeout, decode error): connection-class
	// → fallbackable.
	return true
}

// autoDefaultModels is the graceful-degrade candidate set for an "openrouter/auto" request when
// the catalog yields no candidate (empty catalog / nothing chat-capable). It lets auto still
// produce a RouteSpec rather than fail on routing infra; if none of these are registered either,
// the resolver cleanly returns 404 (a request must not 500 because auto found nothing). These are
// common OpenRouter chat ids, ordered cheapest-ish first — a safety net, not a curated ranking.
var autoDefaultModels = []string{
	"openai/gpt-4o-mini",
	"anthropic/claude-3.5-haiku",
	"openai/gpt-4o",
}

// requestsFallbackRoute reports whether the request carries the legacy OpenRouter `route:"fallback"`
// directive (a top-level string field, captured in Extra since it is not a typed request field).
// It is an alias for allow_fallbacks:true — no separate routing mechanism (design §4.2).
func requestsFallbackRoute(req ChatCompletionRequest) bool {
	v, ok := req.Extra["route"]
	if !ok {
		return false
	}
	s, ok := v.(string)
	return ok && s == "fallback"
}

// requestedParamNames is the set of OpenAI/OpenRouter parameter names the request actually
// uses — the input to the resolver's require_parameters filter. It names a typed field only
// when it is set, plus every long-tail Extra key the client sent.
func requestedParamNames(req ChatCompletionRequest) map[string]struct{} {
	names := make(map[string]struct{})
	if req.Temperature != nil {
		names["temperature"] = struct{}{}
	}
	if req.TopP != nil {
		names["top_p"] = struct{}{}
	}
	if req.MaxTokens != nil {
		names["max_tokens"] = struct{}{}
	}
	if len(req.Stop) > 0 {
		names["stop"] = struct{}{}
	}
	if req.FrequencyPenalty != nil {
		names["frequency_penalty"] = struct{}{}
	}
	if req.PresencePenalty != nil {
		names["presence_penalty"] = struct{}{}
	}
	if req.Seed != nil {
		names["seed"] = struct{}{}
	}
	if len(req.Tools) > 0 {
		names["tools"] = struct{}{}
	}
	if len(req.ToolChoice) > 0 {
		names["tool_choice"] = struct{}{}
	}
	if len(req.ResponseFormat) > 0 {
		names["response_format"] = struct{}{}
	}
	if len(req.Reasoning) > 0 {
		names["reasoning"] = struct{}{}
	}
	for k := range req.Extra {
		names[k] = struct{}{}
	}
	return names
}

// chunkHasContent reports whether a streamed chunk carries actual assistant OUTPUT — a
// non-empty content fragment or a tool-call delta — as opposed to a role-only/empty delta.
// Only real output flushing to the client commits the stream (blocks fallback, §3.3).
func chunkHasContent(chunk adapter.ChatChunk) bool {
	for _, c := range chunk.Choices {
		if c.Delta.Content != "" || len(c.Delta.ToolCalls) > 0 {
			return true
		}
	}
	return false
}

// --- helpers -------------------------------------------------------------------------

// completionID is the metered completion's `id`. It is the seam-minted generation id for
// this request, so the client's usage view can read the request back via GET
// /generation?id=<id> (oracle §1.6: the completion id IS the generation-lookup key). It
// falls back to the injectable newID only if the reservation carried no id (never on the
// linked meter, which mints one at Reserve). freerouter does not mint the billing id.
func completionID(cfg *Config, egress meteredEgress) string {
	if gid := egress.generationID(); gid != "" {
		return gid
	}
	return cfg.newID()
}

// estimateInputTokens is a trivial pre-call token estimate (word count across the messages)
// used only to size the reservation; Settle refunds it down to the actual metered cost, so
// approximation is fine. freerouter computes no billed price here.
func estimateInputTokens(req ChatCompletionRequest) int {
	n := 0
	for _, m := range req.Messages {
		n += len(strings.Fields(string(m.Content)))
	}
	if n == 0 {
		n = 1
	}
	return n
}

// toAdapterRequest maps the core request onto the adapter wire request, threading the full
// oracle §1.2 long tail (freerouter-daf) so a drop-in client's fields reach the upstream:
// the typed OpenAI/OpenRouter fields plus Extra (the verbatim remainder). The adapter's
// descriptor field-map then drops any parameter the vendor does not support — freerouter
// reshapes nothing here.
func toAdapterRequest(req ChatCompletionRequest) adapter.ChatRequest {
	msgs := make([]adapter.Message, len(req.Messages))
	for i, m := range req.Messages {
		// Thread the full oracle §1.2 message long tail (freerouter-be7): string-or-array
		// content, an assistant tool_calls turn, a tool result's name/tool_call_id, plus any
		// unknown message field (Extra) — all reach the upstream unchanged.
		msgs[i] = adapter.Message{
			Role:       m.Role,
			Content:    m.Content,
			Name:       m.Name,
			ToolCalls:  m.ToolCalls,
			ToolCallID: m.ToolCallID,
			Extra:      m.Extra,
		}
	}
	return adapter.ChatRequest{
		Model:            req.Model,
		Messages:         msgs,
		Stream:           req.Stream,
		Temperature:      req.Temperature,
		TopP:             req.TopP,
		MaxTokens:        req.MaxTokens,
		Stop:             req.Stop,
		FrequencyPenalty: req.FrequencyPenalty,
		PresencePenalty:  req.PresencePenalty,
		Seed:             req.Seed,
		Tools:            req.Tools,
		ToolChoice:       req.ToolChoice,
		ResponseFormat:   req.ResponseFormat,
		Reasoning:        req.Reasoning,
		Provider:         req.Provider,
		Models:           req.Models,
		Extra:            req.Extra,
	}
}

func toCoreChoices(in []adapter.Choice) []ChatCompletionChoice {
	out := make([]ChatCompletionChoice, len(in))
	for i, c := range in {
		out[i] = ChatCompletionChoice{
			Index: c.Index,
			Message: ChatMessage{
				Role:       c.Message.Role,
				Content:    c.Message.Content,
				Name:       c.Message.Name,
				ToolCalls:  c.Message.ToolCalls,
				ToolCallID: c.Message.ToolCallID,
				Extra:      c.Message.Extra,
			},
			FinishReason: c.FinishReason,
		}
	}
	return out
}

func toCoreChunkChoices(in []adapter.ChunkChoice) []ChatCompletionChunkChoice {
	out := make([]ChatCompletionChunkChoice, len(in))
	for i, c := range in {
		out[i] = ChatCompletionChunkChoice{
			Index: c.Index,
			// Thread the full oracle §1.2 streaming delta (freerouter-832): role, incremental
			// content, a STREAMED assistant tool-call turn's raw tool_calls array-of-partials,
			// plus any unknown delta field (Extra) — all reach the client unchanged so an
			// agentic streaming client re-assembles tool calls exactly as from OpenRouter.
			Delta: ChatDelta{
				Role:      c.Delta.Role,
				Content:   c.Delta.Content,
				ToolCalls: c.Delta.ToolCalls,
				Extra:     c.Delta.Extra,
			},
			FinishReason: c.FinishReason,
		}
	}
	return out
}

// recordAttempt records one metered attempt's outcome into the OPTIONAL health store (epic
// #3). It is the single choke point for telemetry on the metered path: a nil store (the common
// case for a gateway with telemetry unwired, and every existing metering test) is a no-op, and
// health.Store.Record itself is nil-safe and never returns an error or panics — so recording is
// a pure, swallow-everything side-effect that can never fail a request or perturb a
// settle/release/fallback decision (the metering-correctness invariants are untouched).
func (cfg *Config) recordAttempt(endpointKey string, o health.Outcome) {
	cfg.Health.Record(endpointKey, o)
}

// providerTokens reads the relayed provider token counts (nil-safe). prompt is INCLUSIVE
// of any cached prefix (the OpenAI convention the adapter normalizes to), matching the
// oracle usage.prompt_tokens; the cache split for billing is done in cacheSplitUsage.
func providerTokens(u *adapter.Usage) (prompt, completion int) {
	if u == nil {
		return 0, 0
	}
	return u.PromptTokens, u.CompletionTokens
}

// providerCacheTokens reads the relayed, normalized cache token buckets (nil-safe).
func providerCacheTokens(u *adapter.Usage) (cacheRead, cacheWrite int) {
	if u == nil {
		return 0, 0
	}
	return u.CacheReadTokens, u.CacheWriteTokens
}

// cacheSplitUsage builds the frmeter.Usage the meter settles against, applying the cache
// DISCOUNT: the cached prefix (cacheRead) is carved OUT of the full-rate input and priced
// at the meter's cache-read rate instead. Because prompt (usage.prompt_tokens) is inclusive
// of the cached prefix, billed full-rate input = prompt − cacheRead (floored at 0). Cache
// write is billed at the cache-write rate. This changes only WHICH bucket each token lands
// in — the reserve/settle/release control flow is untouched (the 6 invariants hold).
func cacheSplitUsage(prompt, completion, cacheRead, cacheWrite int, modelID, vendor string) frmeter.Usage {
	billedInput := prompt - cacheRead
	if billedInput < 0 {
		billedInput = 0
	}
	return frmeter.Usage{
		InputTokens:      billedInput,
		OutputTokens:     completion,
		CacheReadTokens:  cacheRead,
		CacheWriteTokens: cacheWrite,
		ModelID:          modelID,
		Vendor:           vendor,
	}
}

// servedMetadata builds the `freerouter_metadata` served-provider indicator for a
// completion served by candidates[servedIndex] (routing-engine §5). It lists the resolved
// candidate endpoints (endpoints.available), marks the one that actually served (selected),
// and reports whether the request was served over a BYO key. The served endpoint's vendor is
// endpoints.available[selected].provider — how a streaming or non-streaming client learns the
// actually-served endpoint. Strategy is "fallback" when a non-primary endpoint served (the
// primary was skipped/failed), else "direct".
func servedMetadata(requested string, candidates []catalog.Endpoint, servedIndex int, isBYOK bool) *FreeRouterMetadata {
	if servedIndex < 0 || servedIndex >= len(candidates) {
		return nil
	}
	served := candidates[servedIndex]
	available := make([]EndpointInfo, len(candidates))
	for j, ep := range candidates {
		available[j] = EndpointInfo{
			Provider: ep.Vendor,
			Model:    ep.Model.ID,
			Selected: j == servedIndex,
		}
	}
	strategy := "direct"
	if servedIndex > 0 {
		strategy = "fallback"
	}
	return &FreeRouterMetadata{
		Requested: requested,
		Strategy:  strategy,
		Region:    nil,
		Summary:   fmt.Sprintf("available=%d, selected=%s", len(candidates), served.Vendor),
		Attempt:   servedIndex + 1,
		IsBYOK:    isBYOK,
		Endpoints: EndpointsMetadata{
			Total:     len(candidates),
			Available: available,
		},
	}
}

// meteredUsage builds the response usage envelope from relayed token counts + the seam's
// settled cost/is_byok. The cost/is_byok are NEVER computed here — they are the meter's.
// pt is the oracle-inclusive prompt_tokens; cr/cw surface the cache split under
// prompt_tokens_details ONLY when the endpoint reported cache activity (else omitted, so a
// non-caching response is byte-identical to before epic #4). cost already reflects the
// cache discount (the meter priced cr at the cache-read rate).
func meteredUsage(pt, ct, cr, cw int, settled frmeter.SettledUsage) MeteredUsage {
	mu := MeteredUsage{
		PromptTokens:     pt,
		CompletionTokens: ct,
		TotalTokens:      pt + ct,
		Cost:             settled.CostUSD,
		IsBYOK:           settled.IsBYOK,
	}
	if cr > 0 || cw > 0 {
		mu.PromptTokensDetails = &PromptTokensDetails{CachedTokens: cr, CacheWriteTokens: cw}
	}
	return mu
}

// writeAttemptError surfaces a terminal (non-exhaustion) attempt error at its natural status:
// a seam/meter error relays at its oracle-mirrored HTTP status; any provider egress error is a
// 502 (bad gateway) — the upstream failed us.
func writeAttemptError(w http.ResponseWriter, err error) {
	var me *metering.MeterError
	if errors.As(err, &me) {
		writeMeterError(w, err)
		return
	}
	writeAPIError(w, http.StatusBadGateway, "provider error")
}

// attemptErrorMessage is the human-facing message for a terminal error conveyed over an
// already-committed SSE stream (where an HTTP status can no longer be set).
func attemptErrorMessage(err error) string {
	var me *metering.MeterError
	if errors.As(err, &me) {
		return meterErrorMessage(metering.HTTPStatus(err))
	}
	return "provider error"
}

// writeStreamError conveys a routing failure over an already-committed SSE stream: since the
// 200 header is flushed, the error rides as the surface's error event(s) followed by [DONE].
func writeStreamError(sse *sseWriter, enc responseEncoder, id string, created int64, model string, msg string) {
	writeStreamErrorFrame(sse, enc, id, created, model, msg)
	_ = sse.writeDone()
}

// writeStreamErrorFrame writes the surface's error event(s) (encodeStreamError) over a committed
// SSE stream, WITHOUT the terminal [DONE] — the caller sends [DONE] itself. It is the shared path
// used both for a routing failure (writeStreamError) and for a best-effort strict-validation
// violation reported AFTER content has flushed (streamMetered, freerouter-e42): in the latter case
// a settled-usage/terminal event and this error event both precede the single [DONE], telling the
// client the upstream broke the strict contract it opted into. chat/legacy emit ONE
// chat.completion.chunk carrying an `error` body (unchanged shape); Responses emits its
// response.failed event.
func writeStreamErrorFrame(sse *sseWriter, enc responseEncoder, id string, created int64, model string, msg string) {
	for _, ev := range enc.encodeStreamError(id, created, model, msg) {
		b, _ := json.Marshal(ev)
		_ = sse.writeData(string(b))
	}
}

// validateStreamedStrictChoices validates every choice's ASSEMBLED streamed content against the
// strict spec, in deterministic choice-index order (stable error messages), returning the first
// violation or nil. An empty accumulator (no content deltas ever flushed under strict mode) is
// itself a violation — a strict structured response must carry a JSON document. Best-effort
// DETECT only: this runs after the bytes have flushed (see structured.go / streamMetered).
func validateStreamedStrictChoices(spec *responseFormatSpec, assembled map[int]*strings.Builder) error {
	if spec == nil {
		return nil
	}
	if len(assembled) == 0 {
		return validateStrictStreamedContent(spec, "") // uniform "empty streamed content" violation
	}
	idxs := make([]int, 0, len(assembled))
	for i := range assembled {
		idxs = append(idxs, i)
	}
	sort.Ints(idxs)
	for _, i := range idxs {
		if err := validateStrictStreamedContent(spec, assembled[i].String()); err != nil {
			return err
		}
	}
	return nil
}

// writeMeterError relays a seam error at its oracle-mirrored HTTP status with a
// non-leaking, oracle-shaped message.
//
// RATE LIMIT (parity epic #10): a 429 from the pre-flight rate gate carries a header
// snapshot — X-RateLimit-* + Retry-After are set BEFORE the body. This mirrors the 402
// discipline exactly: the rate-limit 429 is raised inside Reserve (routeMetered, BEFORE
// the fallback loop), so like a depleted-wallet 402 it can NEVER be masked by provider
// fallback — it surfaces here, immediately. Localized to this seam-error relay.
func writeMeterError(w http.ResponseWriter, err error) {
	status := metering.HTTPStatus(err)
	if status == http.StatusTooManyRequests {
		if snap, ok := metering.RateLimitInfo(err); ok {
			setRateLimitHeaders(w, snap)
		}
	}
	writeAPIError(w, status, meterErrorMessage(status))
}

// setRateLimitHeaders shapes the metering library's rate-limit snapshot onto the oracle
// rate-limit response headers. X-RateLimit-Reset is Unix epoch MILLISECONDS (the
// OpenRouter convention); Retry-After is integer seconds (RFC 7231), rounded up so a
// sub-second hint is never emitted as 0.
func setRateLimitHeaders(w http.ResponseWriter, snap metering.RateLimitSnapshot) {
	h := w.Header()
	h.Set("X-RateLimit-Limit", strconv.Itoa(snap.Limit))
	h.Set("X-RateLimit-Remaining", strconv.Itoa(snap.Remaining))
	if !snap.Reset.IsZero() {
		h.Set("X-RateLimit-Reset", strconv.FormatInt(snap.Reset.UnixMilli(), 10))
	}
	if snap.RetryAfter > 0 {
		secs := int(math.Ceil(snap.RetryAfter.Seconds()))
		if secs < 1 {
			secs = 1
		}
		h.Set("Retry-After", strconv.Itoa(secs))
	}
}

func meterErrorMessage(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return "invalid or missing credentials"
	case http.StatusPaymentRequired:
		return "insufficient credits"
	case http.StatusNotFound:
		return "not found"
	case http.StatusTooManyRequests:
		return "rate limit exceeded"
	case http.StatusBadGateway:
		return "no provider credential configured for this vendor"
	default:
		return "internal error"
	}
}
