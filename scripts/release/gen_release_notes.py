#!/usr/bin/env python3
"""
gen_release_notes.py — generate freerouter release notes from the merged git
history since the previous release tag (freerouter-84d, lane-machinery).
Mirrors projects/vms' release train.

WHAT IT DOES, ground-sourced against git itself (no hand-fed data):

  1. Reads the version from internal/version/VERSION at the requested --ref via
     `git show <ref>:internal/version/VERSION` — the single source of truth
     (internal/version/version.go embeds the same file). The version in the
     notes is whatever the CUT commit actually says, never a literal here.
  2. Finds the previous release: the highest-version tag matching
     ^v?[0-9]+(\\.[0-9]+)+(-[0-9]+)?$ that is a STRICT ancestor of --ref. The
     optional `-N` suffix is a point/maintenance release off an existing tag
     (e.g. 0.1-1 off 0.1). Recognising the suffix is load-bearing: without it a
     point-release tag would never be picked as the "previous" release, so the
     NEXT release's notes would skip back to the last un-suffixed tag and
     RE-LIST commits the point release already shipped.
  3. Walks `git log <prev-tag>..<ref> --no-merges` and buckets each commit
     subject into Features / Fixes by keyword rules on the subject line.
  4. Renders one bullet per commit subject, VERBATIM — freerouter's commit
     convention already carries the rd item id in the subject (e.g.
     "... (freerouter-831)"), so the subject line is its own citation.

Produces NO wall-clock content (no "generated at ..." stamp): cut-release.sh's
byte-reproducibility proof diffs two independent cuts of the SAME commit and
expects identical bytes — a timestamp here would break that for no benefit, as
the git history a fixed --ref sees does not change between runs.

Never hand-edit the output; re-run this tool against the same --ref instead.

Usage:
    scripts/release/gen_release_notes.py [--ref REF] [--since TAG] [--out FILE]
                                          [--repo-root DIR]
"""
import argparse
import re
import subprocess
import sys

# Release tags are dotted-numeric (0.1, v1.0) with an OPTIONAL point/maintenance
# suffix (-N, e.g. 0.1-1). Without the optional group, previous_release_tag()
# would never recognise a point-release tag as a candidate previous release.
RELEASE_TAG_RE = re.compile(r'^v?[0-9]+(\.[0-9]+)+(-[0-9]+)?$')

# Subject-line classification. freerouter uses a loose "scope: subject" style;
# a leading fix/hotfix stem or a fix keyword routes a commit to Fixes.
PREFIX_RE = re.compile(r'^([a-zA-Z][a-zA-Z0-9_.-]*)(?:\(([a-zA-Z0-9_.-]+)\))?:')
FIX_STEMS = {'fix', 'hotfix', 'bugfix'}
FIX_KEYWORDS = ('regression', 'bugfix', ' fixes ', ' fixed ', ' fix ')

VERSION_PATH = 'internal/version/VERSION'


def run(repo_root, *args, check=True):
    return subprocess.run(
        ['git', '-C', repo_root, *args],
        capture_output=True, text=True, check=check,
    )


def subject_prefix(subject):
    m = PREFIX_RE.match(subject)
    if not m:
        return '', ''
    return m.group(1).lower(), (m.group(2) or '').lower()


def product_version(repo_root, ref):
    proc = run(repo_root, 'show', f'{ref}:{VERSION_PATH}', check=False)
    if proc.returncode != 0:
        sys.exit(f"FATAL: could not read {VERSION_PATH} at {ref}: {proc.stderr.strip()}")
    v = proc.stdout.strip()
    if not v:
        sys.exit(f"FATAL: {VERSION_PATH} is empty at {ref}")
    return v


def previous_release_tag(repo_root, ref):
    tags = run(repo_root, 'tag', '-l').stdout.splitlines()
    candidates = [t for t in tags if RELEASE_TAG_RE.match(t)]
    if not candidates:
        return None

    ref_sha = run(repo_root, 'rev-parse', f'{ref}^{{commit}}').stdout.strip()

    def same_commit(tag):
        # A commit is its own ancestor; a tag pointing at --ref's own commit
        # would yield an empty range. The previous release is the highest
        # STRICT ancestor, so exclude tags resolving to --ref's commit.
        return run(repo_root, 'rev-parse', f'{tag}^{{commit}}').stdout.strip() == ref_sha

    def is_ancestor(tag):
        return run(repo_root, 'merge-base', '--is-ancestor', tag, ref, check=False).returncode == 0

    ancestors = [t for t in candidates if not same_commit(t) and is_ancestor(t)]
    if not ancestors:
        return None

    def sort_key(tag):
        # Split off the optional -N suffix BEFORE splitting on '.': a naive
        # "0.1-1".split('.') -> ['0', '1-1'] and int('1-1') raises. No suffix
        # sorts as 0, so "0.1" < "0.1-1" < "0.2".
        main, _, suffix = tag.partition('-')
        key = [int(p) for p in re.sub(r'^v', '', main).split('.')]
        key.append(int(suffix) if suffix else 0)
        return key

    return sorted(ancestors, key=sort_key)[-1]


def classify(subject):
    low = subject.lower()
    ptype, _ = subject_prefix(subject)
    if ptype in FIX_STEMS or re.match(r'^fix\b', low) or any(k in low for k in FIX_KEYWORDS):
        return 'Fixes'
    return 'Features'


def collect_commits(repo_root, since, ref):
    range_spec = f'{since}..{ref}' if since else ref
    log = run(repo_root, 'log', range_spec, '--no-merges', '--format=%s').stdout
    return [s for s in log.splitlines() if s.strip()]


def render(version, since, subjects):
    buckets = {'Features': [], 'Fixes': []}
    for s in subjects:
        buckets[classify(s)].append(s)

    lines = [f'# freerouter {version} Release Notes', '']
    lines.append(
        f'Generated by `scripts/release/gen_release_notes.py` from the merged history since '
        f'`{since or "the beginning of history"}` ({len(subjects)} commits). '
        f'Do not hand-edit — re-run the tool against the cut commit instead.'
    )
    lines.append('')
    for name in ('Features', 'Fixes'):
        items = buckets[name]
        if not items:
            continue
        lines.append(f'## {name}')
        lines.append('')
        for s in items:
            lines.append(f'- {s}')
        lines.append('')
    if not subjects:
        lines.append('_No commits since the previous release tag._')
        lines.append('')
    return '\n'.join(lines).rstrip('\n') + '\n'


def main():
    ap = argparse.ArgumentParser(
        description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument('--ref', default='HEAD', help='git ref/commit being cut (default: HEAD)')
    ap.add_argument('--since', default=None,
                    help='override the previous-release tag (default: auto-detect the highest '
                         'release-shaped tag that is a strict ancestor of --ref)')
    ap.add_argument('--out', default=None, help='write notes here (default: stdout)')
    ap.add_argument('--repo-root', default='.', help='repo root to read git history from')
    args = ap.parse_args()

    version = product_version(args.repo_root, args.ref)
    since = args.since or previous_release_tag(args.repo_root, args.ref)
    subjects = collect_commits(args.repo_root, since, args.ref)
    notes = render(version, since, subjects)

    if args.out:
        with open(args.out, 'w', encoding='utf-8') as f:
            f.write(notes)
        print(f'gen_release_notes: wrote {args.out} ({len(subjects)} commits since '
              f'{since or "the beginning of history"})', file=sys.stderr)
    else:
        sys.stdout.write(notes)
    return 0


if __name__ == '__main__':
    sys.exit(main())
