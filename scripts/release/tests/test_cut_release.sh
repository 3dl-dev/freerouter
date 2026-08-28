#!/usr/bin/env bash
# test_cut_release.sh — proves cut-release.sh builds a byte-REPRODUCIBLE bundle:
# two independent cuts of the SAME commit produce byte-identical artifacts.
# Also proves it works out of a /tmp scratch tree and that SHA256SUMS verifies.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CUT="$SCRIPT_DIR/../cut-release.sh"
REPO_ROOT="$(git -C "$SCRIPT_DIR" rev-parse --show-toplevel)"

pass() { echo "PASS: $*"; }
fail() { echo "FAIL: $*" >&2; exit 1; }

TMP="$(mktemp -d /tmp/test-cut-release.XXXXXX)"
trap 'rm -rf "$TMP"' EXIT

COMMIT="$(git -C "$REPO_ROOT" rev-parse HEAD)"

echo "== cut #1 =="
"$CUT" --ref "$COMMIT" --out-dir "$TMP/out1" >/dev/null
echo "== cut #2 =="
"$CUT" --ref "$COMMIT" --out-dir "$TMP/out2" >/dev/null

# 1. Byte-identical: every file present in both, same bytes.
if ! diff -r "$TMP/out1" "$TMP/out2" >/dev/null; then
    diff -r "$TMP/out1" "$TMP/out2" || true
    fail "two cuts of $COMMIT differ — NOT reproducible"
fi
pass "two cuts of $COMMIT are byte-identical (diff -r clean)"

# 2. SHA256SUMS is itself identical and actually verifies against the files.
[ -f "$TMP/out1/SHA256SUMS" ] || fail "SHA256SUMS missing"
( cd "$TMP/out1" && sha256sum -c SHA256SUMS >/dev/null ) || fail "SHA256SUMS does not verify"
pass "SHA256SUMS verifies against the shipped artifacts"

# 3. Manifest is machine-readable and single-sources the version from the file.
EXPECT_VER="$(tr -d '[:space:]' < "$REPO_ROOT/internal/version/VERSION")"
MAN_VER="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["product_version"])' "$TMP/out1/release-manifest.json")"
[ "$MAN_VER" = "$EXPECT_VER" ] || fail "manifest version '$MAN_VER' != VERSION file '$EXPECT_VER'"
pass "manifest version single-sourced from internal/version/VERSION ($MAN_VER)"

# 4. No wall-clock leakage: manifest must carry no 'cut_at'/timestamp field, and
#    the two manifests must be byte-identical (already covered by diff, asserted
#    explicitly here as the reproducibility contract).
if grep -qiE '"(cut_at|generated_at|timestamp|date)"' "$TMP/out1/release-manifest.json"; then
    fail "manifest contains a wall-clock field — breaks reproducibility"
fi
cmp -s "$TMP/out1/release-manifest.json" "$TMP/out2/release-manifest.json" \
    || fail "manifests differ between cuts"
pass "manifest carries no wall-clock field and is identical across cuts"

# 5. Source tarball present and is a valid gzip.
TARBALL="$(cd "$TMP/out1" && ls -- *-src.tar.gz 2>/dev/null | head -1 || true)"
[ -n "$TARBALL" ] || fail "source tarball missing"
gzip -t "$TMP/out1/$TARBALL" || fail "source tarball is not valid gzip"
pass "source tarball present and valid ($TARBALL)"

echo "ALL cut-release tests passed"
