#!/usr/bin/env python3
"""Roadmap reconcile — rd (source of truth) -> the GENERATED block in the
release roadmap (freerouter-84d, lane-machinery). Mirrors projects/vms.

WHAT THIS IS
    A REPEATABLE, IDEMPOTENT checkpoint tool. rd is the single source of truth
    for release status: milestones are the `rel-0.x` labels; the seed-lane gate
    epics are named below. This script snapshots rd ONCE, computes per-milestone
    and per-gate-epic status DETERMINISTICALLY, and regenerates the GENERATED
    block inside docs/release-roadmap.md (between the existing markers).

IDEMPOTENCY / DRIFT GATE
    - Every collection is sorted by a stable key, so identical rd input yields
      byte-identical output. There is NO wall-clock content in the block, so the
      only thing that can change the output is a change in rd itself — which is
      exactly what the drift gate should detect.
    - `--check` exits non-zero if regenerating WOULD change the doc (drift), and
      zero when the doc already matches rd. Run it in CI to catch a roadmap that
      has drifted from the board.

CONTINUATION-IDENTITY NOTE (see ~/.claude/CLAUDE.md)
    Milestone THEMES and gate-epic names below are EDITORIAL curation, not
    derived status — they are stable. Everything with the word "status", "done",
    "open", "blocked" is RE-DERIVED from the live rd snapshot on every run and is
    never frozen here.

USAGE
    scripts/release/reconcile.py                       # regenerate (calls `rd list --all --json`)
    scripts/release/reconcile.py --rd-json snap.json   # use a fixture snapshot
    scripts/release/reconcile.py --check               # drift gate (exit 1 on drift)
    scripts/release/reconcile.py --print-gaps          # just the rd-labeling gaps
"""
from __future__ import annotations

import argparse
import json
import os
import subprocess
import sys
from collections import Counter

# --------------------------------------------------------------------------- #
#  EDITORIAL CONFIG (stable curation — NOT derived status)                     #
# --------------------------------------------------------------------------- #

# Ordered milestone ladder: version -> one-line theme. The label is `rel-<ver>`.
MILESTONES = [
    ("0.1", "onboarding dogfood — a vendor is onboarded via the skill, a real chat routes "
            "through it, tokens land in forge attributed to a tenant."),
    ("0.2", "marketplace self-serve — signup, wallet top-up, browse catalog, run a chat, "
            "watch usage draw the wallet down."),
    ("0.3", "billing live — real payment -> wallet credit -> metered spend, reconciled in forge."),
    ("0.4", "hoistable self-host GA — a third party stands up their own root marketplace; "
            "the self-grade suite passes."),
    ("0.5", "cutover — EAF and mallcop-pro run against freerouter+forge with their own paths removed."),
    ("1.0", "forge minimized — inference/routing/UX lives in freerouter; forge is "
            "tenancy+metering+the OpenAI meter sheath."),
]

# Seed-lane gate epics (docs/lane-ownership.md). id, public name, milestone band.
GATE_EPICS = [
    ("freerouter-831", "Contract (serial spine)", "0.1"),
    ("freerouter-ffa", "Core / routing", "0.1"),
    ("freerouter-4bf", "Web foundation", "0.1"),
    ("freerouter-52c", "Marketplace-UX", "0.2"),
    ("freerouter-4af", "Billing", "0.3"),
    ("freerouter-c2f", "Distribution (hoistable)", "0.4"),
    ("freerouter-dcc", "Cutover: EAF consume", "0.5"),
    ("freerouter-19b", "Cutover: mallcop skin", "0.5"),
    ("freerouter-004", "Minimize forge", "1.0"),
]
GATE_IDS = [g[0] for g in GATE_EPICS]

GEN_BEGIN_PREFIX = "<!-- GENERATED:reconcile"
GEN_END = "<!-- /GENERATED -->"

REPO_ROOT = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
ROADMAP_DOC = os.path.join(REPO_ROOT, "docs", "release-roadmap.md")

TERMINAL_CANCELLED = {"cancelled", "failed"}


# --------------------------------------------------------------------------- #
#  rd snapshot + rollups                                                        #
# --------------------------------------------------------------------------- #

def load_snapshot(rd_json_path: str | None) -> list[dict]:
    if rd_json_path:
        with open(rd_json_path) as fh:
            return json.load(fh)
    out = subprocess.run(
        ["rd", "list", "--all", "--json"],
        capture_output=True, text=True, check=True,
    ).stdout
    return json.loads(out)


def index(items: list[dict]) -> dict[str, dict]:
    return {x["id"]: x for x in items}


def child_map(items: list[dict]) -> dict[str, list[str]]:
    kids: dict[str, list[str]] = {}
    for x in items:
        p = x.get("parent_id")
        if p:
            kids.setdefault(p, []).append(x["id"])
    return kids


def descendants(root: str, kids: dict[str, list[str]]) -> list[str]:
    """Transitive children of root (excludes root), deduped + sorted."""
    seen: set[str] = set()
    stack = list(kids.get(root, []))
    while stack:
        i = stack.pop()
        if i in seen:
            continue
        seen.add(i)
        stack += kids.get(i, [])
    return sorted(seen)


def rollup(ids: list[str], by: dict[str, dict]) -> dict:
    """Deterministic status rollup for a set of item ids."""
    sc = Counter(by[i]["status"] for i in ids if i in by)
    total = sum(sc.values())
    cancelled = sum(sc.get(s, 0) for s in TERMINAL_CANCELLED)
    done = sc.get("done", 0)
    blocked = sc.get("blocked", 0) + sc.get("waiting", 0)
    denom = total - cancelled
    open_ = denom - done
    pct = round(100 * done / denom) if denom else 0
    return {
        "total": total, "done": done, "open": open_,
        "blocked": blocked, "cancelled": cancelled, "pct": pct,
        "denom": denom, "by_status": dict(sorted(sc.items())),
    }


def milestone_items(label: str, items: list[dict]) -> list[str]:
    return sorted(x["id"] for x in items if label in (x.get("labels") or []))


def compute(items: list[dict]) -> dict:
    by = index(items)
    kids = child_map(items)

    milestones = []
    for ver, theme in MILESTONES:
        label = f"rel-{ver}"
        ids = milestone_items(label, items)
        r = rollup(ids, by)
        if not ids:
            status = "planned"
        elif r["done"] == 0:
            status = "planned"
        elif r["done"] == r["denom"]:
            status = "complete"
        else:
            status = "in_progress"
        milestones.append({
            "version": ver, "theme": theme, "status": status, "label": label,
            "rollup": r,
            "items": [{"id": i, "status": by[i]["status"], "title": by[i]["title"]} for i in ids],
        })

    workstreams = []
    for gid, name, band in GATE_EPICS:
        node = by.get(gid, {})
        desc = descendants(gid, kids)
        r = rollup(desc, by)
        self_status = node.get("status", "missing")
        if not node:
            wstatus = "missing"
        elif not desc:
            wstatus = self_status
        elif r["done"] == 0:
            wstatus = "planned"
        elif r["done"] == r["denom"]:
            wstatus = "complete"
        else:
            wstatus = "in_progress"
        workstreams.append({
            "id": gid, "name": name, "band": band,
            "self_status": self_status, "status": wstatus,
            "rollup": r, "descendant_count": len(desc),
        })

    gaps = labeling_gaps(items, by)
    return {"milestones": milestones, "workstreams": workstreams, "gaps": gaps}


def labeling_gaps(items: list[dict], by: dict[str, dict]) -> dict:
    """Where rd labeling/existence is incomplete, so the view can't lie silently."""
    gate_missing = []
    for gid, name, band in GATE_EPICS:
        node = by.get(gid)
        if node is None:
            gate_missing.append({"id": gid, "name": name, "band": band, "reason": "not in rd"})
            continue
        rels = [l for l in (node.get("labels") or []) if l.startswith("rel-")]
        if not rels:
            gate_missing.append({"id": gid, "name": name, "band": band, "reason": "no rel-* label"})
    unlabeled = sorted(
        x["id"] for x in items
        if not any(l.startswith("rel-") for l in (x.get("labels") or []))
        and x.get("level") != "epic"
    )
    return {"gate_epics_flagged": gate_missing, "items_without_rel_label": unlabeled}


# --------------------------------------------------------------------------- #
#  render the GENERATED block                                                   #
# --------------------------------------------------------------------------- #

BADGE = {
    "shipped": "SHIPPED", "complete": "COMPLETE", "in_progress": "in progress",
    "planned": "planned", "blocked": "blocked", "waiting": "waiting",
    "active": "in progress", "inbox": "planned", "missing": "MISSING",
    "done": "done",
}


def render_block(data: dict) -> str:
    L = []
    L.append("## Live status — generated from rd")
    L.append("")
    L.append("> Reconciled from rd (source of truth) by `scripts/release/reconcile.py`. "
             "Milestones are the `rel-0.x` labels; workstreams are the seed-lane gate epics "
             "rolled up over their descendants. No wall-clock content here — the only thing "
             "that changes this block is a change in rd. Re-derive any line from `rd show <id>` "
             "before acting on it.")
    L.append("")

    L.append("### Milestone ladder")
    L.append("")
    L.append("| Milestone | Theme | Status | Done | Open | Blocked | Signal |")
    L.append("|---|---|---|---:|---:|---:|---:|")
    for m in data["milestones"]:
        r = m["rollup"]
        sig = f"{r['pct']}%" if r["denom"] else "—"
        L.append(f"| **{m['version']}** | {m['theme']} | {BADGE.get(m['status'], m['status'])} "
                 f"| {r['done']} | {r['open']} | {r['blocked']} | {sig} |")
    L.append("")

    L.append("### Seed-lane gate epics (rollups)")
    L.append("")
    L.append("| Workstream | Epic | Lands by | Status | Done/Total | Blocked |")
    L.append("|---|---|---|---|---:|---:|")
    for w in data["workstreams"]:
        r = w["rollup"]
        L.append(f"| {w['name']} | `{w['id']}` | {w['band']} | {BADGE.get(w['status'], w['status'])} "
                 f"| {r['done']}/{r['denom']} | {r['blocked']} |")
    L.append("")

    L.append("### Per-milestone items (rd)")
    L.append("")
    any_items = False
    for m in data["milestones"]:
        if not m["items"]:
            continue
        any_items = True
        L.append(f"**{m['version']}** — {m['label']} "
                 f"({m['rollup']['done']}/{m['rollup']['denom']} done)")
        L.append("")
        for it in m["items"]:
            L.append(f"- `{it['id']}` [{it['status']}] {it['title']}")
        L.append("")
    if not any_items:
        L.append("_No `rel-*`-labelled items in rd yet._")
        L.append("")

    L.append("### rd-labeling gaps (fix these to keep the source accurate)")
    L.append("")
    gm = data["gaps"]["gate_epics_flagged"]
    if gm:
        L.append("Gate epics the generated view could not place from rd alone (band below is "
                 "editorial, from `GATE_EPICS` in the script):")
        L.append("")
        for g in gm:
            L.append(f"- `{g['id']}` — {g['name']} (editorial band {g['band']}): {g['reason']}")
        L.append("")
    else:
        L.append("- All gate epics exist in rd and carry a `rel-*` label.")
        L.append("")
    n = len(data["gaps"]["items_without_rel_label"])
    L.append(f"- Non-epic items with no `rel-*` label: **{n}** "
             "(label them to make rd authoritative for their milestone).")
    return "\n".join(L)


def splice_doc(doc_text: str, block: str) -> str:
    lines = doc_text.splitlines(keepends=True)
    begin_idx = end_idx = None
    for i, ln in enumerate(lines):
        if ln.lstrip().startswith(GEN_BEGIN_PREFIX):
            begin_idx = i
        elif ln.strip() == GEN_END and begin_idx is not None:
            end_idx = i
            break
    if begin_idx is None or end_idx is None:
        sys.exit(f"FATAL: GENERATED markers not found in {ROADMAP_DOC} "
                 f"(need a line starting '{GEN_BEGIN_PREFIX}' and a later '{GEN_END}')")
    pre = "".join(lines[:begin_idx + 1])
    post = "".join(lines[end_idx:])
    return f"{pre}\n{block}\n\n{post}"


def print_gaps(data: dict) -> None:
    print("rd-labeling gaps:")
    gm = data["gaps"]["gate_epics_flagged"]
    if not gm:
        print("  - all gate epics exist and carry a rel-* label")
    for g in gm:
        print(f"  - {g['id']} {g['name']}: {g['reason']} (editorial band {g['band']})")
    print(f"  - non-epic items with no rel-* label: {len(data['gaps']['items_without_rel_label'])}")


def main() -> int:
    ap = argparse.ArgumentParser(
        description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--rd-json", help="read snapshot from file instead of `rd list --all --json`")
    ap.add_argument("--doc", default=ROADMAP_DOC, help="roadmap doc to write (default: %(default)s)")
    ap.add_argument("--check", action="store_true",
                    help="exit 1 if regeneration would change the doc (drift gate)")
    ap.add_argument("--print-gaps", action="store_true",
                    help="print the rd-labeling gap report and exit")
    args = ap.parse_args()

    items = load_snapshot(args.rd_json)
    data = compute(items)

    if args.print_gaps:
        print_gaps(data)
        return 0

    with open(args.doc) as fh:
        doc = fh.read()
    new_doc = splice_doc(doc, render_block(data))

    if args.check:
        if new_doc != doc:
            print(f"DRIFT — {args.doc} is out of date with rd; re-run reconcile.py to regenerate.")
            return 1
        print(f"clean — {args.doc} matches rd")
        return 0

    if new_doc == doc:
        print(f"no changes — {args.doc} already matches rd")
    else:
        with open(args.doc, "w") as fh:
            fh.write(new_doc)
        print(f"wrote {args.doc}")
    print_gaps(data)
    return 0


if __name__ == "__main__":
    sys.exit(main())
