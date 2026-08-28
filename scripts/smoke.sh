#!/usr/bin/env bash
# freerouter foundation smoke test (freerouter-ebc).
#
# Proves, in a local CI-style run, that the two halves of the skeleton boot and
# talk over their real interfaces (nothing mocked):
#   1. the portable Go gateway (local adapter) serves GET /health -> 200 {status:ok}
#   2. the gateway serves POST /chat/completions -> an OpenAI-wire chat.completion
#   3. the gateway streams POST /chat/completions {stream:true} -> SSE ending in [DONE]
#   4. the static web SPA builds and its preview server serves GET / -> 200
#
# Exit 0 = GREEN. Any failed probe = RED (non-zero exit, reason printed).
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

BIN="$(mktemp -d)/freerouter"
GW_PID=""
WEB_PID=""

cleanup() {
  [[ -n "$GW_PID" ]] && kill "$GW_PID" 2>/dev/null || true
  [[ -n "$WEB_PID" ]] && kill "$WEB_PID" 2>/dev/null || true
}
trap cleanup EXIT

fail() { echo "RED: $*" >&2; exit 1; }

free_port() {
  python3 -c 'import socket;s=socket.socket();s.bind(("127.0.0.1",0));print(s.getsockname()[1]);s.close()'
}

wait_for() { # url attempts
  local url="$1" tries="${2:-50}"
  for _ in $(seq 1 "$tries"); do
    if curl -fsS "$url" >/dev/null 2>&1; then return 0; fi
    sleep 0.2
  done
  return 1
}

echo "==> Building gateway"
go build -o "$BIN" ./cmd/freerouter

GW_PORT="$(free_port)"
echo "==> Starting gateway on :${GW_PORT}"
"$BIN" -addr "127.0.0.1:${GW_PORT}" &
GW_PID=$!

GW="http://127.0.0.1:${GW_PORT}"
wait_for "${GW}/health" || fail "gateway /health never came up"

echo "==> Probe 1: GET /health"
HEALTH="$(curl -fsS "${GW}/health")"
echo "$HEALTH" | grep -q '"status":"ok"' || fail "health not ok: ${HEALTH}"
echo "$HEALTH" | grep -q '"service":"freerouter"' || fail "health missing service identity: ${HEALTH}"

echo "==> Probe 2: POST /chat/completions (non-streaming)"
CC="$(curl -fsS -X POST "${GW}/api/v1/chat/completions" \
  -H 'content-type: application/json' \
  -d '{"model":"acme/large","messages":[{"role":"user","content":"hi"}]}')"
echo "$CC" | grep -q '"object":"chat.completion"' || fail "not a chat.completion: ${CC}"
echo "$CC" | grep -q '"role":"assistant"' || fail "no assistant message: ${CC}"
# Boundary guard: freerouter must not emit forge-owned metering fields.
echo "$CC" | grep -q '"cost"' && fail "usage.cost leaked (forge owns metering): ${CC}"
echo "$CC" | grep -q '"is_byok"' && fail "usage.is_byok leaked (forge owns metering): ${CC}"

echo "==> Probe 3: POST /chat/completions (streaming SSE)"
STREAM="$(curl -fsS -N -X POST "${GW}/v1/chat/completions" \
  -H 'content-type: application/json' \
  -d '{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":true}')"
echo "$STREAM" | grep -q 'chat.completion.chunk' || fail "no stream chunks: ${STREAM}"
echo "$STREAM" | grep -q 'data: \[DONE\]' || fail "stream missing [DONE]: ${STREAM}"

echo "==> Building web shell"
if [[ ! -d web/node_modules ]]; then
  npm ci --prefix web >/dev/null 2>&1 || npm install --prefix web >/dev/null 2>&1
fi
npm run build --prefix web >/dev/null 2>&1 || fail "web build failed"
[[ -f web/dist/index.html ]] || fail "web build produced no dist/index.html"

WEB_PORT="$(free_port)"
echo "==> Starting web shell (vite preview) on :${WEB_PORT}"
npm run preview --prefix web -- --port "${WEB_PORT}" --host 127.0.0.1 >/dev/null 2>&1 &
WEB_PID=$!

WEB="http://127.0.0.1:${WEB_PORT}"
wait_for "${WEB}/" || fail "web preview never came up"

echo "==> Probe 4: GET / (web shell)"
INDEX="$(curl -fsS "${WEB}/")"
echo "$INDEX" | grep -qi '<div id="root">' || fail "web shell did not serve the SPA root: ${INDEX}"
echo "$INDEX" | grep -qi '<title>freerouter</title>' || fail "web shell missing title: ${INDEX}"

echo ""
echo "GREEN: gateway (health + chat.completion + SSE) and web shell both booted and responded."
