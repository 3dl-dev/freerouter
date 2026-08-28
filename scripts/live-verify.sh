#!/usr/bin/env bash
# live-verify.sh — prove REAL third-party provider connectivity, not mock upstreams.
#
# Everything in CI runs against mock upstreams / captured schemas. This script exercises
# the REAL vendor wires using whatever provider keys are present in the environment. Each
# per-adapter live test (//go:build livevendor) self-SKIPS when its key env is unset, so
# this is safe to run with any subset of keys — you get PASS for what's wired, SKIP for the
# rest, and a non-zero exit only on a real FAIL.
#
# Set any of the keys listed in docs/dev/live-verification.md, then:  make live-verify
set -uo pipefail
cd "$(dirname "$0")/.."

echo "== freerouter live-provider verification =="
echo "Keys present:"
for v in AWS_ACCESS_KEY_ID AWS_REGION BEDROCK_ROLE_ARN DEEPINFRA_API_KEY GROQ_API_KEY \
         TOGETHER_API_KEY FIREWORKS_API_KEY MISTRAL_API_KEY HYPERBOLIC_API_KEY NOVITA_API_KEY; do
  if [ -n "${!v:-}" ]; then echo "  ✓ $v"; else echo "  · $v (unset → will SKIP)"; fi
done
echo

out="$(mktemp)"
# -count=1 defeats the test cache so a live probe always actually dials the vendor.
go test -tags livevendor -count=1 -v \
   ./internal/adapter/... ./internal/parity/... 2>&1 | tee "$out"
rc=${PIPESTATUS[0]}

echo
echo "== per-provider result =="
# Summarize the live tests only (name convention: *Live* / livevendor package tests).
awk '
  /^=== RUN/   { name=$3 }
  /--- PASS/   && /Live/ { sub(/.*--- PASS: /,""); print "  PASS  " $0 }
  /--- SKIP/   && /Live/ { sub(/.*--- SKIP: /,""); print "  SKIP  " $0 }
  /--- FAIL/   && /Live/ { sub(/.*--- FAIL: /,""); print "  FAIL  " $0 }
' "$out" | sort -u
echo
if [ "$rc" -eq 0 ]; then
  echo "RESULT: no live FAIL (passed + skipped only). rc=0"
else
  echo "RESULT: at least one live provider FAILED — see the log above. rc=$rc"
fi
rm -f "$out"

echo
echo "== registry probe (42 doc-grounded vendors) =="
echo "The registry base_urls are doc-grounded, NOT yet live-probed. To probe the ones you"
echo "hold keys for, boot a local instance and POST assembled descriptors:"
echo "  1) go run ./cmd/freerouter -addr 127.0.0.1:8080 &   # a real instance"
echo "  2) export <SLUG>_API_KEY=... for each vendor to probe"
echo "  3) go run ./cmd/vendorgen -post http://127.0.0.1:8080 -secret \$ONBOARD_SECRET"
echo "     → each vendor reports OK / stage / reason; a wrong base_url fails the live Probe here."
echo "See docs/dev/live-verification.md for the full runbook + the per-slug key names."
exit "$rc"
