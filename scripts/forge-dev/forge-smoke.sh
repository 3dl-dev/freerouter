#!/usr/bin/env bash
# forge-smoke.sh — Ground-source metering smoke check against a fully-local forge.
#
# Stands up forge with ZERO cloud dependencies (in-memory stores, no Azure), a
# mock OpenAI-compatible upstream as forge's `local` provider, provisions a
# tenant, makes one metered chat call, then reads the tenant's usage back from
# forge's /v1/usage ledger API and asserts the token counts MATCH what the
# upstream reported. This is the ground-source infra freerouter's metering tests
# point at: nothing is mocked at the forge boundary — a real forge process meters
# a real request into a real (in-memory) ledger and we read it back.
#
# Exit 0 = GREEN (metered call recorded, values match). Non-zero = FAIL.
#
# Everything is torn down on exit. No repo is modified. Safe to run repeatedly.
set -euo pipefail

# ---- config ----------------------------------------------------------------
FORGE_REPO="${FORGE_REPO:-/home/baron/projects/forge}"
FORGE_BIN="${FORGE_BIN:-}"                       # optional prebuilt binary
FORGE_PORT="${FORGE_PORT:-8477}"
MOCK_PORT="${MOCK_PORT:-8577}"
HARD_TIMEOUT="${HARD_TIMEOUT:-90}"               # whole-script wall clock cap
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
WORK="$(mktemp -d /tmp/forge-smoke.XXXXXX)"
FORGE_BASE="http://127.0.0.1:${FORGE_PORT}"

# Expected usage from mock-openai-provider.py (must stay in sync).
EXPECT_MODEL="mock-echo-1"
EXPECT_IN=11
EXPECT_OUT=7

log()  { echo "[smoke] $*"; }
fail() { echo "[smoke] FAIL: $*" >&2; exit 1; }

PIDS=()
cleanup() {
  set +e
  for p in "${PIDS[@]:-}"; do [ -n "$p" ] && kill "$p" 2>/dev/null; done
  rm -rf "$WORK"
}
trap cleanup EXIT

# Enforce a hard wall-clock cap on the whole run (no monitor-waiting).
( sleep "$HARD_TIMEOUT" && echo "[smoke] hard timeout ${HARD_TIMEOUT}s hit" >&2 && kill -TERM $$ ) &
WATCHDOG=$!
PIDS+=("$WATCHDOG")

need() { command -v "$1" >/dev/null 2>&1 || fail "missing dependency: $1"; }
need curl; need python3

# ---- 1. locate / build forge ----------------------------------------------
if [ -z "$FORGE_BIN" ]; then
  FORGE_BIN="$WORK/forge"
  [ -d "$FORGE_REPO" ] || fail "forge repo not found at $FORGE_REPO (set FORGE_REPO)"
  log "building forge from $FORGE_REPO ..."
  ( cd "$FORGE_REPO" && go build -o "$FORGE_BIN" ./cmd/forge ) || fail "forge build failed"
fi
[ -x "$FORGE_BIN" ] || fail "forge binary not executable: $FORGE_BIN"
log "forge binary: $FORGE_BIN"

# ---- 2. start mock OpenAI upstream (no-cloud provider) ---------------------
log "starting mock OpenAI upstream on :$MOCK_PORT"
python3 "$SCRIPT_DIR/mock-openai-provider.py" "$MOCK_PORT" >"$WORK/mock.log" 2>&1 &
PIDS+=("$!")
for i in $(seq 1 20); do
  curl -fsS "http://127.0.0.1:${MOCK_PORT}/v1/models" >/dev/null 2>&1 && break
  sleep 0.25
  [ "$i" = 20 ] && fail "mock upstream did not come up (see $WORK/mock.log)"
done
log "mock upstream healthy"

# ---- 3. start forge: in-memory, no Azure, local provider = mock ------------
# No AZURE_STORAGE_ACCOUNT -> all in-memory stores. FORGE_LOCAL_BASE_URL wires
# the mock as forge's `local` provider; forge auto-discovers its models as
# zero-cost path:local catalog entries. --bootstrap-key mints a root key.
log "starting forge serve on :$FORGE_PORT (in-memory, local provider = mock)"
env -u AZURE_STORAGE_ACCOUNT \
    FORGE_LOCAL_BASE_URL="http://127.0.0.1:${MOCK_PORT}" \
    "$FORGE_BIN" serve --port "$FORGE_PORT" --bootstrap-key >"$WORK/forge.log" 2>&1 &
PIDS+=("$!")

# Capture the bootstrapped root key from forge stdout.
ROOT_KEY=""
for i in $(seq 1 40); do
  if grep -q '^FORGE_ROOT_KEY=' "$WORK/forge.log" 2>/dev/null; then
    ROOT_KEY="$(grep '^FORGE_ROOT_KEY=' "$WORK/forge.log" | head -1 | cut -d= -f2-)"
  fi
  curl -fsS "${FORGE_BASE}/health" >/dev/null 2>&1 && [ -n "$ROOT_KEY" ] && break
  sleep 0.25
  [ "$i" = 40 ] && { cat "$WORK/forge.log" >&2; fail "forge did not become healthy / no root key"; }
done
[ -n "$ROOT_KEY" ] || fail "did not capture FORGE_ROOT_KEY (see $WORK/forge.log)"
log "forge healthy; root key captured (${ROOT_KEY:0:14}...)"

# ---- 4. wait for local model discovery ------------------------------------
# forge polls the local backend /v1/models and registers discovered models.
log "waiting for forge to discover local model '$EXPECT_MODEL'"
for i in $(seq 1 40); do
  if curl -fsS -H "Authorization: Bearer $ROOT_KEY" "${FORGE_BASE}/v1/models" 2>/dev/null \
       | grep -q "\"$EXPECT_MODEL\""; then
    break
  fi
  sleep 0.5
  [ "$i" = 40 ] && { cat "$WORK/forge.log" >&2; fail "forge never discovered local model $EXPECT_MODEL"; }
done
log "model '$EXPECT_MODEL' present in forge catalog"

# ---- 5. provision a tenant (account + credential) --------------------------
# billing_provider=none => balance checks bypassed, so a metered call is
# authorized without funding. The call is still METERED (usage recorded);
# balance/funding is a separate ledger concern owned by forge.
log "provisioning tenant account"
TENANT_JSON="$(curl -fsS -X POST "${FORGE_BASE}/v1/accounts" \
  -H "Authorization: Bearer $ROOT_KEY" -H "Content-Type: application/json" \
  -d '{"name":"freerouter-smoke-tenant","sovereignty_floor":"open","billing_provider":"none"}')" \
  || fail "account create failed"
TENANT_ID="$(printf '%s' "$TENANT_JSON" | python3 -c 'import sys,json;print(json.load(sys.stdin)["account_id"])')"
TENANT_KEY="$(printf '%s' "$TENANT_JSON" | python3 -c 'import sys,json;print(json.load(sys.stdin)["admin_key"])')"
[ -n "$TENANT_ID" ] && [ -n "$TENANT_KEY" ] || fail "could not parse tenant id/key: $TENANT_JSON"
log "tenant provisioned: $TENANT_ID (key ${TENANT_KEY:0:14}...)"

# ---- 6. make ONE metered chat call as the tenant ---------------------------
log "making metered chat call as tenant -> model $EXPECT_MODEL"
CHAT_JSON="$(curl -fsS -X POST "${FORGE_BASE}/v1/chat/completions" \
  -H "Authorization: Bearer $TENANT_KEY" -H "Content-Type: application/json" \
  -d "{\"model\":\"$EXPECT_MODEL\",\"messages\":[{\"role\":\"user\",\"content\":\"ping\"}]}")" \
  || { cat "$WORK/forge.log" >&2; fail "chat completion failed"; }
log "chat response: $(printf '%s' "$CHAT_JSON" | python3 -c 'import sys,json;d=json.load(sys.stdin);print(d.get("choices",[{}])[0].get("message",{}).get("content","<none>"))' 2>/dev/null || echo '<unparseable>')"

# ---- 7. read the tenant ledger back and ASSERT values match ----------------
# Metering settles just after the response is written, so poll the ledger briefly
# until the tenant's event appears (bounded — no unbounded monitor wait).
log "reading tenant usage from forge /v1/usage ledger"
USAGE_JSON=""
for i in $(seq 1 30); do
  USAGE_JSON="$(curl -fsS -H "Authorization: Bearer $ROOT_KEY" \
    "${FORGE_BASE}/v1/usage?account_id=${TENANT_ID}" 2>/dev/null || true)"
  if printf '%s' "$USAGE_JSON" | grep -q "\"$TENANT_ID\""; then
    break
  fi
  sleep 0.5
  [ "$i" = 30 ] && { echo "[smoke] last usage body: $USAGE_JSON" >&2; cat "$WORK/forge.log" >&2; fail "tenant usage never appeared in ledger"; }
done
log "raw ledger: $USAGE_JSON"
printf '%s' "$USAGE_JSON" > "$WORK/usage.json"

# Assert: exactly the metered call, attributed to the tenant, with matching tokens.
python3 "$SCRIPT_DIR/assert_usage.py" "$WORK/usage.json" "$TENANT_ID" "$EXPECT_MODEL" "$EXPECT_IN" "$EXPECT_OUT"

log "GREEN: metered call recorded and read back from forge ledger; token values match (in=$EXPECT_IN out=$EXPECT_OUT)"
