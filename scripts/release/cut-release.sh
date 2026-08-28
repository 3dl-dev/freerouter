#!/usr/bin/env bash
# cut-release.sh — build a clean, checksummed, REPRODUCIBLE freerouter release
# bundle from a git-archive of a committed ref, in a /tmp scratch tree
# (freerouter-84d, lane-machinery). Mirrors projects/vms' release train.
#
# WHY THIS EXISTS: a release must be a repeatable command, not a hand-rolled
# tarball + hand-typed checksums. And it must be REPRODUCIBLE — two cuts of the
# same commit must be byte-identical — so a downstream consumer can verify the
# artifact was built from exactly the source it claims.
#
# WHAT IT DOES:
#   1. git-archives the requested ref into a CLEAN scratch tree UNDER /tmp and
#      works THERE — never the working repo (freerouter invariant: never build
#      in the working tree).
#   2. Reads the version from the ARCHIVED copy of internal/version/VERSION —
#      the single source of truth (internal/version/version.go embeds the same
#      file) — so the version is single-sourced from the exact commit being
#      cut, never a literal in this script. The product name is read the same
#      way from internal/version/version.go's `const Name`.
#   3. Emits a reproducible source tarball (freerouter-<version>-src.tar.gz)
#      from `git archive` piped through `gzip -n` (no name/mtime header). Git's
#      archive of a fixed commit is deterministic; `gzip -n` strips the one
#      nondeterministic field. If a Go toolchain is present it ALSO builds a
#      reproducible binary (-trimpath, CGO off, stripped build-id) from the
#      archived tree; absent, that step is skipped LOUDLY and recorded in the
#      manifest — never silently.
#   4. Generates RELEASE-NOTES-<version>.md via gen_release_notes.py, run
#      against the ORIGINAL repo's git history (the scratch tree has no .git),
#      scoped to exactly the commit being cut.
#   5. Emits SHA256SUMS + a machine-readable release-manifest.json (a
#      freerouter-defined format) mapping component -> version -> sha256 ->
#      bytes.
#
# REPRODUCIBILITY: there is NO wall-clock content anywhere in the bundle — no
# "cut at <time>" stamp — because that would break byte-identity between two
# cuts of the same commit. SOURCE_DATE_EPOCH defaults to the cut commit's own
# timestamp and is the single clock any build step may stamp.
#
# Usage: scripts/release/cut-release.sh [options]
#   --ref REF                 Git ref/commit to cut (default: HEAD)
#   --out-dir DIR             Bundle output dir (default: <repo>/dist/release-<version>)
#   --work-dir DIR            Scratch dir for the archive tree (default: mktemp under /tmp)
#   --keep-work               Do not delete the scratch dir on exit
#   --source-date-epoch N     Override the reproducible-build clock (default: commit time)
#   --no-binary               Skip the Go binary build even if a toolchain is present
#   -h, --help                Show this help and exit
#
# Exit 0 on a complete bundle; nonzero + a diagnostic on any failure.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(git -C "$SCRIPT_DIR" rev-parse --show-toplevel)"

GIT_REF="HEAD"
OUT_DIR=""
WORK_DIR=""
KEEP_WORK=0
SOURCE_DATE_EPOCH_OVERRIDE=""
BUILD_BINARY=1

usage() { sed -n '2,50p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; }

while [ $# -gt 0 ]; do
    case "$1" in
        --ref) GIT_REF="$2"; shift 2 ;;
        --ref=*) GIT_REF="${1#--ref=}"; shift ;;
        --out-dir) OUT_DIR="$2"; shift 2 ;;
        --out-dir=*) OUT_DIR="${1#--out-dir=}"; shift ;;
        --work-dir) WORK_DIR="$2"; shift 2 ;;
        --work-dir=*) WORK_DIR="${1#--work-dir=}"; shift ;;
        --keep-work) KEEP_WORK=1; shift ;;
        --source-date-epoch) SOURCE_DATE_EPOCH_OVERRIDE="$2"; shift 2 ;;
        --source-date-epoch=*) SOURCE_DATE_EPOCH_OVERRIDE="${1#--source-date-epoch=}"; shift ;;
        --no-binary) BUILD_BINARY=0; shift ;;
        -h|--help) usage; exit 0 ;;
        *) echo "cut-release.sh: unknown option: $1" >&2; usage >&2; exit 1 ;;
    esac
done

log()  { echo "cut-release: $*"; }
fail() { echo "cut-release: FATAL: $*" >&2; exit 1; }

# --- Resolve the commit being cut ------------------------------------------
COMMIT="$(git -C "$REPO_ROOT" rev-parse "$GIT_REF^{commit}")" \
    || fail "cannot resolve git ref '$GIT_REF' in $REPO_ROOT"

if [ -n "$(git -C "$REPO_ROOT" status --porcelain 2>/dev/null)" ]; then
    log "NOTE: working tree has uncommitted changes — git archive only cuts committed" \
        "content at $COMMIT ($GIT_REF); uncommitted edits are NOT in this bundle."
fi

SOURCE_DATE_EPOCH="${SOURCE_DATE_EPOCH_OVERRIDE:-$(git -C "$REPO_ROOT" log -1 --format=%ct "$COMMIT")}"
case "$SOURCE_DATE_EPOCH" in
    ''|*[!0-9]*) fail "SOURCE_DATE_EPOCH must be a nonnegative integer, got: $SOURCE_DATE_EPOCH" ;;
esac
export SOURCE_DATE_EPOCH

# --- Scratch tree: git archive the commit; NEVER work in the working repo ---
CLEANUP_WORK_DIR=0
if [ -z "$WORK_DIR" ]; then
    WORK_DIR="$(mktemp -d /tmp/freerouter-cut-release.XXXXXX)"
    CLEANUP_WORK_DIR=1
else
    mkdir -p "$WORK_DIR"
fi
SRC_DIR="$WORK_DIR/src"
mkdir -p "$SRC_DIR"

cleanup() {
    if [ "$KEEP_WORK" -eq 0 ] && [ "$CLEANUP_WORK_DIR" -eq 1 ]; then
        rm -rf "$WORK_DIR"
    fi
}
trap cleanup EXIT

log "cutting $GIT_REF ($COMMIT) into clean tree: $SRC_DIR"
git -C "$REPO_ROOT" archive --format=tar "$COMMIT" | tar -x -C "$SRC_DIR"

# --- Version + name: single-sourced from the ARCHIVED tree, not a literal ---
VERSION_FILE="$SRC_DIR/internal/version/VERSION"
[ -f "$VERSION_FILE" ] || fail "version file missing from the cut tree: internal/version/VERSION"
PRODUCT_VERSION="$(tr -d '[:space:]' < "$VERSION_FILE")"
[ -n "$PRODUCT_VERSION" ] || fail "internal/version/VERSION is empty in the cut tree"

VERSION_GO="$SRC_DIR/internal/version/version.go"
PRODUCT_NAME="$(sed -n 's/^const[[:space:]]\+Name[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' "$VERSION_GO" 2>/dev/null | head -1)"
PRODUCT_NAME="${PRODUCT_NAME:-freerouter}"
log "product: $PRODUCT_NAME $PRODUCT_VERSION (single-sourced from internal/version/VERSION)"

OUT_DIR="${OUT_DIR:-$REPO_ROOT/dist/release-$PRODUCT_VERSION}"
rm -rf "$OUT_DIR"
mkdir -p "$OUT_DIR"

# Ordered list of shipped artifact basenames (checksum + manifest order).
ARTIFACT_ORDER=()

# --- 1. Reproducible source tarball ----------------------------------------
# git archive of a fixed commit is deterministic (entry mtimes = commit time);
# `gzip -n` drops the gzip header's own name/mtime, the only nondeterministic
# field. Two cuts of the same commit therefore produce byte-identical bytes.
SRC_TARBALL="$PRODUCT_NAME-$PRODUCT_VERSION-src.tar.gz"
git -C "$REPO_ROOT" archive --format=tar --prefix="$PRODUCT_NAME-$PRODUCT_VERSION/" "$COMMIT" \
    | gzip -n -9 > "$OUT_DIR/$SRC_TARBALL"
ARTIFACT_ORDER+=("$SRC_TARBALL")
log "wrote source tarball: $SRC_TARBALL"

# --- 2. Reproducible binary (optional; only if a Go toolchain is present) ---
BINARY_SKIP_NOTE=""
BINARY_NAME=""
BINARY_GOOS=""
BINARY_GOARCH=""
if [ "$BUILD_BINARY" -eq 0 ]; then
    BINARY_SKIP_NOTE="binary build disabled via --no-binary"
    log "%CUT-I-NOBIN, $BINARY_SKIP_NOTE"
elif ! command -v go >/dev/null 2>&1; then
    BINARY_SKIP_NOTE="no Go toolchain on PATH — source tarball is the only artifact for this cut"
    log "%CUT-I-NOGO, $BINARY_SKIP_NOTE"
else
    BINARY_GOOS="$(go env GOOS)"
    BINARY_GOARCH="$(go env GOARCH)"
    BINARY_NAME="$PRODUCT_NAME-$PRODUCT_VERSION-$BINARY_GOOS-$BINARY_GOARCH"
    log "building reproducible binary $BINARY_NAME (trimpath, CGO off, stripped build-id)"
    # Reproducible flags: -trimpath removes absolute paths; -buildvcs=false
    # avoids embedding VCS state (the scratch tree has no .git anyway);
    # -ldflags '-buildid=' zeroes the one remaining nondeterministic field.
    # Isolated GOCACHE keeps the build hermetic and cache-independent.
    (
        cd "$SRC_DIR"
        env CGO_ENABLED=0 GOFLAGS=-mod=mod GOCACHE="$WORK_DIR/gocache" \
            go build -trimpath -buildvcs=false -ldflags="-s -w -buildid=" \
            -o "$OUT_DIR/$BINARY_NAME" ./cmd/freerouter
    ) || fail "go build failed"
    ARTIFACT_ORDER+=("$BINARY_NAME")
    log "wrote binary: $BINARY_NAME"
fi

# --- 3. Release notes: GENERATED from git history, never hand-maintained ----
# Run against REPO_ROOT (full history), not the bare scratch tree; scoped to
# exactly $COMMIT so a cut of an older ref never carries later commits' notes.
RELEASE_NOTES_FILE="RELEASE-NOTES-$PRODUCT_VERSION.md"
python3 "$SCRIPT_DIR/gen_release_notes.py" \
    --repo-root "$REPO_ROOT" --ref "$COMMIT" \
    --out "$OUT_DIR/$RELEASE_NOTES_FILE" \
    || fail "gen_release_notes.py failed"
ARTIFACT_ORDER+=("$RELEASE_NOTES_FILE")

# --- 4. Checksums -----------------------------------------------------------
( cd "$OUT_DIR" && sha256sum "${ARTIFACT_ORDER[@]}" > SHA256SUMS )
log "wrote SHA256SUMS (${#ARTIFACT_ORDER[@]} artifacts)"

# --- 5. Machine-readable release manifest -----------------------------------
# freerouter-defined format. NO wall-clock field (would break byte-identity).
MANIFEST="$OUT_DIR/release-manifest.json"
sha256_of() { sha256sum "$OUT_DIR/$1" | awk '{print $1}'; }
bytes_of()  { stat -c%s "$OUT_DIR/$1"; }
jbool() { [ -n "$1" ] && echo true || echo false; }

{
    printf '{\n'
    printf '  "_format": "freerouter-release-manifest",\n'
    printf '  "format_version": 1,\n'
    printf '  "product_name": "%s",\n' "$PRODUCT_NAME"
    printf '  "product_version": "%s",\n' "$PRODUCT_VERSION"
    printf '  "git_ref": "%s",\n' "$GIT_REF"
    printf '  "git_commit": "%s",\n' "$COMMIT"
    printf '  "source_date_epoch": %s,\n' "$SOURCE_DATE_EPOCH"
    printf '  "binary": {\n'
    printf '    "built": %s' "$(jbool "$BINARY_NAME")"
    if [ -n "$BINARY_NAME" ]; then
        printf ',\n'
        printf '    "goos": "%s",\n' "$BINARY_GOOS"
        printf '    "goarch": "%s"\n' "$BINARY_GOARCH"
    elif [ -n "$BINARY_SKIP_NOTE" ]; then
        printf ',\n'
        printf '    "skipped_reason": "%s"\n' "$BINARY_SKIP_NOTE"
    else
        printf '\n'
    fi
    printf '  },\n'
    printf '  "artifacts": [\n'
    first=1
    for name in "${ARTIFACT_ORDER[@]}"; do
        [ "$first" -eq 1 ] && first=0 || printf ',\n'
        printf '    {"component": "%s", "product_version": "%s", "sha256": "%s", "bytes": %s}' \
            "$name" "$PRODUCT_VERSION" "$(sha256_of "$name")" "$(bytes_of "$name")"
    done
    printf '\n  ],\n'
    printf '  "release_notes": {"file": "%s", "sha256": "%s", "generated_by": "scripts/release/gen_release_notes.py"}\n' \
        "$RELEASE_NOTES_FILE" "$(sha256_of "$RELEASE_NOTES_FILE")"
    printf '}\n'
} > "$MANIFEST"
log "wrote $MANIFEST"

log "release bundle complete: $OUT_DIR"
ls -la "$OUT_DIR"
