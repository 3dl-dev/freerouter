#!/usr/bin/env bash
#
# oss-clean.sh — the OSS-CLEAN merge gate.
#
# freerouter ships as an open-source CORE. Our operated specifics (real provider
# credentials, branding, provider deals, infra hostnames, payment product ids)
# live in a PRIVATE overlay — NEVER in the core. A one-time audit found the core
# clean; this gate makes that permanent. It scans the tracked source and FAILS
# (non-zero, naming file:line) when a commit would leak:
#
#   1. a committed secret  (API key / token / PEM private key / cloud conn string
#      with an embedded credential / AWS ARN with a real account id), or
#   2. operator-specific identity baked into code/config (a concrete deployment
#      hostname, an operator email, a real payment-processor product id).
#
# It is deliberately dependency-light: bash + git + grep only. No python/node.
#
# The gate is GENERIC — it flags operator identity by SHAPE (unknown hostname,
# unknown email domain, processor product-id), so it protects any hoister of
# freerouter, not just us. It does NOT hardcode "we are the operator".
#
# Maintenance: when a NEW legitimate match appears (a new provider's public API
# host, a new npm-ecosystem domain, a new documented test fixture), add it to the
# relevant allowlist below with a one-line rationale. That is the whole workflow.
# See docs/dev/oss-clean.md.

set -uo pipefail

cd "$(git rev-parse --show-toplevel)" || exit 2

# ---------------------------------------------------------------------------
# Path scoping
# ---------------------------------------------------------------------------
# SECRET scan excludes test-only trees (they legitimately carry FAKE, documented
# fixture keys and are never shipped in the operated path) plus generated files
# and this gate itself (it contains the very patterns it hunts for):
#
#   *_test.go            — Go table/unit tests (fake fr-sk-… bearer fixtures)
#   **/e2e/**            — Playwright e2e specs (same fake fixtures)
#   internal/metertest/  — shared test fixtures (DevKey, OperatorSecret, …)
#   cmd/e2egateway/      — the e2e harness binary (fake operator/provider keys)
#   test/oracle/         — captured PUBLIC OpenRouter oracle fixtures (parity harness):
#                          third-party public JSON, no secrets, never shipped operated path
#   web/package-lock.json— generated npm lockfile
#   scripts/oss-clean.sh, docs/dev/oss-clean.md — the gate + its doc
#
SECRET_EXCLUDES=(
  '.'                    # positive pathspec (a git-grep list of ONLY excludes matches nothing)
  ':(exclude)*_test.go'
  ':(exclude)**/e2e/**'
  ':(exclude)internal/metertest/**'
  ':(exclude)cmd/e2egateway/**'
  ':(exclude)test/oracle/**'
  ':(exclude)web/package-lock.json'
  ':(exclude)scripts/oss-clean.sh'
  ':(exclude)docs/dev/oss-clean.md'
)

# IDENTITY scan excludes DOCS (prose legitimately discusses operators, hostnames,
# our org, sibling repos — see the allowlist rationale) and the gate itself, but
# it DOES scan test files: a real hostname/email in a test is still worth flagging.
IDENTITY_EXCLUDES=(
  '.'                    # positive pathspec (see note above)
  ':(exclude)docs/**'
  ':(exclude)*.md'
  ':(exclude)test/oracle/**'   # captured PUBLIC OpenRouter oracle fixtures (parity harness):
                               # third-party public data (many vendor/doc hostnames + example
                               # emails), never operator identity, never shipped in the operated
                               # path — see docs/dev/parity-harness.md
  ':(exclude)scripts/oss-clean.sh'
)

# ---------------------------------------------------------------------------
# Identity allowlist — registrable domains (last two dot-labels) that MAY appear
# in code/config. Each entry is namespace, a public vendor/provider API, an
# npm-ecosystem funding host, or an RFC-2606 placeholder — none is runtime
# operator config. Anything NOT here that appears in an http(s) URL or an email
# trips the gate.
# ---------------------------------------------------------------------------
ALLOWED_DOMAINS=(
  # --- the repo's own OSS namespace / attribution (not operator config) ---
  github.com          # module path github.com/3dl-dev/freerouter, README links, funding
  npmjs.org           # npm registry (web/package-lock.json resolved URLs)
  opencollective.com  # npm funding metadata
  tidelift.com        # npm funding metadata

  # --- public vendor / provider API surfaces (legitimately called) ---
  anthropic.com       # api.anthropic.com  — Anthropic provider
  groq.com            # api.groq.com / console.groq.com — Groq provider
  deepinfra.com       # api.deepinfra.com  — DeepInfra provider
  pollinations.ai     # text.pollinations.ai — Pollinations provider
  openrouter.ai       # openrouter.ai/api — OpenRouter oracle reference
  polar.sh            # api./checkout./sandbox.polar.sh — Polar payment processor
  amazon.com          # aws.amazon.com/service-terms — Bedrock ToS URL
  amazonaws.com       # signin.amazonaws.com — AWS STS web-identity audience (Bedrock OIDC capability)
  microsoftonline.com # login.microsoftonline.com/<tenant>/v2.0 — Azure AD OIDC issuer (Bedrock capability)
  googleapis.com      # fonts.googleapis.com — Google Fonts stylesheet (web UI)
  gstatic.com         # fonts.gstatic.com — Google Fonts files (web UI)
  together.ai         # api.together.ai — Together AI provider (breadth #2)
  fireworks.ai        # api./docs.fireworks.ai — Fireworks AI provider (breadth #2)
  mistral.ai          # api.mistral.ai — Mistral La Plateforme provider (breadth #2)
  hyperbolic.xyz      # api.hyperbolic.xyz — Hyperbolic provider (breadth #2)
  hyperbolic.ai       # www.hyperbolic.ai — Hyperbolic website/pricing (breadth #2)
  novita.ai           # api.novita.ai — Novita provider (breadth #2)

  # --- public blockchain infrastructure (federation settlement, not operator config) ---
  base.org            # sepolia.base.org — public Base-Sepolia testnet RPC (federation settlement tests)

  # --- RFC-2606 / generic placeholders (never real infra) ---
  example.com         # covers example.com, groq.example.com, groq-v2.example.com
  vendor.com          # api.vendor.com — generic UI placeholder in web/src/App.tsx
)
# Note: the reserved TLD ".example" (exfil.example, acme.example, vendor.example,
# unused.example, pay.example) is allowed wholesale below, as is localhost/loopback.

# The scrub placeholder for the (now removed) forge endpoint. Any other host under
# an unknown domain is a finding.
FORGE_PLACEHOLDER='<your-forge-host>'

# ---------------------------------------------------------------------------
FOUND=0
report() {
  # report <file:line> <message>
  printf 'OSS-CLEAN VIOLATION  %s\n                     %s\n' "$1" "$2" >&2
  FOUND=1
}

# is_allowed_host <host> -> 0 if the host is allowlisted, 1 if it should be flagged
is_allowed_host() {
  local host="${1,,}"
  host="${host%.}"                       # strip trailing dot
  [ -z "$host" ] && return 0
  case "$host" in
    localhost|127.0.0.1|*.localhost) return 0 ;;   # loopback / local dev
    169.254.169.254) return 0 ;;                    # RFC-3927 link-local cloud instance-metadata endpoint (Azure/EC2 IMDS) — never operator-specific
    *.example) return 0 ;;                          # RFC-2606 reserved TLD
    *.test|*.invalid) return 0 ;;                   # RFC-6761 reserved-for-testing TLDs (test fixtures, never real infra)
    "$FORGE_PLACEHOLDER") return 0 ;;
  esac
  # Bare IPv4 literals carry no registrable-domain identity — the shape this IDENTITY gate
  # targets is an operator HOSTNAME / email / product-id, and freerouter's own infra is
  # addressed by hostname (e.g. router.3dl.one), never a hardcoded IP. In practice every bare
  # IPv4 in the tree is an SSRF-guard test vector (RFC1918 private / 169.254 link-local / 127.x
  # loopback / 0.0.0.0 / TEST-NET, plus the "just outside the reserved block" cases like
  # 172.32.0.1, 169.253.x) or a well-known public resolver used as an allowed-case (8.8.8.8,
  # 1.1.1.1) — the internal/peer/netguard + onboarding SSRF tests. None is operator identity.
  if [[ "$host" =~ ^[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}$ ]]; then
    return 0
  fi
  # Single-label hosts (no dot) cannot be a public operator domain — skip
  # (e.g. "app", "user", docker-compose service names, "postgres").
  case "$host" in *.*) : ;; *) return 0 ;; esac

  # registrable domain = last two dot-labels
  local reg="${host##*.}"                # tld
  local rest="${host%.*}"
  reg="${rest##*.}.$reg"
  local d
  for d in "${ALLOWED_DOMAINS[@]}"; do
    [ "$reg" = "$d" ] && return 0
  done
  return 1
}

# ===========================================================================
# 1. SECRET SCAN
# ===========================================================================

# Each entry: "regex<TAB>human message". ERE. Applied line-by-line via git grep.
secret_scan() {
  local desc="$1" re="$2"
  # -I skip binary, -n line numbers, -E ERE, -h? we need file:line so no -h.
  while IFS= read -r hit; do
    [ -z "$hit" ] && continue
    local loc="${hit%%:*}"; local rest="${hit#*:}"; local ln="${rest%%:*}"
    report "${loc}:${ln}" "committed secret — $desc"
  done < <(git grep -nIE -- "$re" "${SECRET_EXCLUDES[@]}" 2>/dev/null)
}

# PEM private-key blocks (RSA/EC/OPENSSH/PGP/… — any "BEGIN … PRIVATE KEY").
secret_scan "PEM private-key block" '-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----'

# AWS access key id.
secret_scan "AWS access key id (AKIA…)" 'AKIA[0-9A-Z]{16}'

# AWS ARN carrying a real 12-digit account id (templated \${…} ARNs have no digits).
secret_scan "AWS ARN with a real 12-digit account id" 'arn:aws:[a-z0-9-]*:[a-z0-9-]*:[0-9]{12}:'

# Slack tokens.
secret_scan "Slack token (xox…)" 'xox[baprs]-[A-Za-z0-9-]{10,}'

# OpenAI-style secret keys and Stripe live keys. fr-sk-… fixtures live only in
# the excluded test trees; a real sk-… of 20+ chars in shipped code is a leak.
secret_scan "OpenAI-style secret key (sk-…)" '(^|[^A-Za-z0-9._-])sk-[A-Za-z0-9]{20,}'
secret_scan "Stripe live secret key (sk_live_…)" 'sk_live_[A-Za-z0-9]{10,}'

# Google/Groq-style gsk live secret (fixtures use gsk-test-…, only in test trees).
secret_scan "Groq/Google live secret (gsk_live…)" 'gsk_live_[A-Za-z0-9]{10,}'

# Azure Storage connection string carrying a REAL key. Templated (\${…}), literal
# 'k', and printf '%s' forms have no 40+ base64 run, so they do not match.
secret_scan "Azure Storage connection string with a real AccountKey" 'AccountKey=[A-Za-z0-9+/]{40,}={0,2}'
secret_scan "Azure SAS token with a real SharedAccessKey" 'SharedAccessKey=[A-Za-z0-9+/%]{40,}'

# Database DSN embedding a real (16+ char) credential. Dev/CI DSNs use short
# placeholder passwords (postgres, freerouter, pass) and do not match.
secret_scan "database DSN with an embedded credential" '(postgres|postgresql|mysql|mongodb|redis|amqps?)://[^:@/[:space:]]+:[A-Za-z0-9]{16,}@'

# Generic high-entropy Google API key.
secret_scan "Google API key (AIza…)" 'AIza[0-9A-Za-z_-]{35}'

# ===========================================================================
# 2. IDENTITY SCAN  (hostnames + emails + payment product ids)
# ===========================================================================

# ---- 2a. hostnames in http(s) URLs -----------------------------------------
while IFS= read -r hit; do
  [ -z "$hit" ] && continue
  loc="${hit%%:*}"; rest="${hit#*:}"; ln="${rest%%:*}"; content="${rest#*:}"
  # extract every http(s) host on the line
  for url in $(printf '%s\n' "$content" | grep -oE 'https?://[A-Za-z0-9._~-]+'); do
    host="${url#*://}"
    if ! is_allowed_host "$host"; then
      report "${loc}:${ln}" "operator-specific hostname '${host}' (not in the domain allowlist — see scripts/oss-clean.sh)"
    fi
  done
done < <(git grep -nIE -- 'https?://[A-Za-z0-9._~-]+' "${IDENTITY_EXCLUDES[@]}" 2>/dev/null)

# ---- 2b. email addresses ----------------------------------------------------
while IFS= read -r hit; do
  [ -z "$hit" ] && continue
  loc="${hit%%:*}"; rest="${hit#*:}"; ln="${rest%%:*}"; content="${rest#*:}"
  for email in $(printf '%s\n' "$content" | grep -oE '[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}'); do
    host="${email#*@}"
    if ! is_allowed_host "$host"; then
      report "${loc}:${ln}" "operator email '${email}' (domain not in the allowlist — see scripts/oss-clean.sh)"
    fi
  done
done < <(git grep -nIE -- '[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}' "${IDENTITY_EXCLUDES[@]}" 2>/dev/null)

# ---- 2c. payment-processor product / price ids ------------------------------
# Neutral selectors in the core are word-shaped (credits_5, prod_credits). Real
# Stripe/Polar ids are prefix + a long opaque token — those are operator config.
while IFS= read -r hit; do
  [ -z "$hit" ] && continue
  loc="${hit%%:*}"; rest="${hit#*:}"; ln="${rest%%:*}"
  report "${loc}:${ln}" "payment-processor product/price id — belongs in the private overlay, not the core"
done < <(git grep -nIE -- '\b(prod|price|sub|cus)_[A-Za-z0-9]{12,}\b' "${IDENTITY_EXCLUDES[@]}" 2>/dev/null)

# ===========================================================================
if [ "$FOUND" -ne 0 ]; then
  echo "" >&2
  echo "OSS-CLEAN: FAILED — the open-source core must not contain the above." >&2
  echo "If a match is legitimate, add an allowlist entry (with rationale) in" >&2
  echo "scripts/oss-clean.sh and re-run. See docs/dev/oss-clean.md." >&2
  exit 1
fi
echo "OSS-CLEAN: PASS — no committed secrets or operator identity in the core."
