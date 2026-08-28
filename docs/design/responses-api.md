# Responses API — design (freerouter-518)

> OpenAI's stateful `/v1/responses` surface, as OpenRouter PROXIES it. Grounded design vs the captured
> oracle (`test/oracle/openrouter/openapi.json`).

## THE finding that reshapes the build: OpenRouter's Responses API is STATELESS
The oracle is unambiguous: `ResponsesRequest.store` = `{const:false, default:false}`; `previous_response_id`
= "Not supported. The Responses API is stateless… rejected with a 400… Send the full conversation history in
`input`." The oracle declares EXACTLY ONE Responses path: `POST /responses` (+ `POST /presets/{slug}/responses`).
NO `GET /responses/{id}`, no `/cancel`, `/delete`, `/input_items`.
**Consequences (parity-correct, not a shortcut):** no durable store, no conversation chaining, no background jobs.
`store!=false` / non-null `previous_response_id` / `background=true` → **400 pre-reservation** (matching OpenRouter).
The whole surface collapses to a **stateless translation layer + a Responses-shaped encoder** — the exact
`internal/core/text_completions.go` template (non-chat surface → routeMetered → reshape). `internal/prefstore/`
NOT needed. Full OpenAI-style statefulness (store/retrieve/chaining) would be a freerouter SUPERSET of OpenRouter
— explicitly OUT of scope, reserved to the operator (building it now would DIVERGE from the oracle we measure against).

## Surface
`POST /responses` (+ `/v1/`, `/api/v1/` mounts, like completions/embeddings). Optional `X-OpenRouter-Metadata:
enabled` → `openrouter_metadata` (reuse `servedMetadata`). Request = `ResponsesRequest`; response =
`OpenResponsesResult` (= `BaseResponsesResult` + output/usage/text/openrouter_metadata), `object:"response"`,
`id:"resp_…"`, `status: completed|incomplete|failed|in_progress`. Output items (core set from a chat round-trip):
`OutputMessage{content:[ResponseOutputText{type:output_text,text,annotations:[]}]}`, `OutputItemFunctionCall`
(from tool_calls), `OutputItemReasoning` (from reasoning_details). Usage = `OpenAIResponsesUsage` (input_tokens/
output_tokens/…details) + `cost`/`is_byok` — the meter's SETTLED numbers relayed verbatim (never computed here).

## Translation (Responses ⇄ chat) — do it in internal/core, reuse routeMetered; do NOT add a Provider method
Every vendor speaks /chat/completions; the Provider interface stays Chat/ChatStream. Translate:
- `input` (string|items[]) → `Messages` (message items→chat messages incl. multimodal parts via existing
  multimodal validation; function_call/function_call_output→assistant tool_calls / tool message).
- `instructions`→system; `tools` flat→nested chat `function:{}`; `tool_choice` reshape; `text.format` json_schema→
  `response_format` (so existing structured.go strict validation applies unchanged); sampling/max_output_tokens/
  reasoning/provider/models 1:1; rest→Extra.
- Reject store!=false / previous_response_id / background → 400 BEFORE Reserve.
- Egress: served chat result → OpenResponsesResult (assistant→OutputMessage, tool_calls→function_call items,
  reasoning→reasoning item, usage→Responses-shaped Usage from settled numbers, id=resp_+generationID, status completed).

## Metering: reuse routeMetered verbatim — 6 invariants preserved by construction
No reserve/settle/release/fallback change; only request translation (before routeMetered) + response/event ENCODING.
**Recommended refactor:** replace the `legacy bool` in non/streamMetered with a `responseEncoder` seam
(chat / legacy / responses impls) so all 3 surfaces share ONE metered loop and the fallback_test invariants cover
Responses by construction.

## Streaming — event model over the existing SSE path
Reuse newSSEWriter/[DONE]. Text sequence: response.created→in_progress→output_item.added→content_part.added→
output_text.delta(per chunk)→output_text.done→content_part.done→output_item.done→response.completed(full result+
settled usage). Monotonic `sequence_number`. Function-call: output_item.added(function_call)→function_call_arguments
.delta/.done. Reasoning: reasoning_text.delta/.done. Wrap the SAME streamMetered loop — translate each ChatChunk
into Responses event(s); first output_text.delta = the commit point (stream-cutoff/fallback rule unchanged).
Pre-content failure/exhaustion → response.failed / error event.

## Oracle verification (internal/parity, ratcheted, oracle-derived)
Request-shape guard (ResponsesRequest, store/previous_response_id rejection matches oracle); response-shape asserted
vs ObjectSchema(OpenResponsesResult)⊕BaseResponsesResult (output union + Usage); streaming events' type∈StreamEvents
discriminator + payload conforms; a guard test asserting the oracle declares NO stateful paths (fails→signals a
future scope upgrade), like TestTextCompletions_OracleLacksCompletionsPath. Extend fallback_test to run one case
through the Responses encoder (invariants #1-6 on the new surface).

## Ordered build outcomes
- **O1** — types + non-stream create + translation + encoder-seam refactor (legacy bool→responseEncoder). Mount routes.
  Test: metered POST /responses → object:response + text OutputMessage + settled cost/is_byok usage; store/previous→400.
- **O2** — streaming events over streamMetered; sequence_number; response.completed w/ settled usage; failure events.
- **O3** — tools (flat↔nested) + tool_choice + function_call items/stream events + text.format→response_format
  (existing strict validation) + multimodal input + reasoning→reasoning item.
- **O4** — oracle parity tests (request/response/streaming shapes ratcheted; oracle-lacks-stateful-paths guard;
  fallback invariants through the Responses encoder).
- **Deferred (flag, don't build):** server-side tool output items (web_search/file_search/code_interpreter/image_gen/
  apply_patch/custom_tool — gated on those seams) · background mode (400) · full OpenAI conversation-state (superset,
  operator-reserved). O1-O4 = the full stateless OpenRouter-parity Responses surface, oracle-verified.
