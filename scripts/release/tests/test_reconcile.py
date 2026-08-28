#!/usr/bin/env python3
"""Tests for reconcile.py.

Proves: (1) writing the GENERATED block is idempotent — a second regenerate
against the same rd snapshot changes nothing; (2) `--check` passes on a
freshly-written doc and FAILS (exit 1) when the rd snapshot drifts from the doc;
(3) content outside the GENERATED markers is preserved.
"""
import json
import os
import subprocess
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
SCRIPT = os.path.join(HERE, "..", "reconcile.py")

MARKER_BEGIN = ("<!-- GENERATED:reconcile — reconcile.py owns everything below this line; "
                "do not hand-edit -->")
MARKER_END = "<!-- /GENERATED -->"

DOC_TEMPLATE = f"""# freerouter — release roadmap

Some hand-written preamble that MUST be preserved verbatim.

{MARKER_BEGIN}
<!-- (empty until the release machinery outcome lands) -->
{MARKER_END}
"""

# Minimal rd snapshot: a rel-0.1 epic with a few labelled children + gate epics.
BASE_SNAPSHOT = [
    {"id": "freerouter-4cd", "parent_id": None, "level": "epic", "status": "active",
     "labels": [], "title": "freerouter top epic"},
    {"id": "freerouter-bb6", "parent_id": "freerouter-4cd", "level": "epic", "status": "inbox",
     "labels": ["rel-0.1"], "title": "rel-0.1: onboarding dogfood"},
    {"id": "freerouter-ebc", "parent_id": "freerouter-bb6", "level": None, "status": "done",
     "labels": ["lane-core", "rel-0.1"], "title": "booting skeleton"},
    {"id": "freerouter-831", "parent_id": "freerouter-bb6", "level": "task", "status": "waiting",
     "labels": ["lane-contract", "rel-0.1"], "title": "contract defined"},
    {"id": "freerouter-ffa", "parent_id": "freerouter-bb6", "level": "task", "status": "blocked",
     "labels": ["lane-core", "rel-0.1"], "title": "routes chat completions"},
    {"id": "freerouter-4bf", "parent_id": "freerouter-bb6", "level": None, "status": "blocked",
     "labels": ["lane-web", "rel-0.1"], "title": "web foundation"},
    # gate epics with no rel-* label (should surface in the gap report)
    {"id": "freerouter-52c", "parent_id": "freerouter-4cd", "level": "task", "status": "blocked",
     "labels": [], "title": "marketplace ux"},
    {"id": "freerouter-4af", "parent_id": "freerouter-4cd", "level": "task", "status": "blocked",
     "labels": [], "title": "billing"},
    {"id": "freerouter-c2f", "parent_id": "freerouter-4cd", "level": "task", "status": "blocked",
     "labels": [], "title": "distribution"},
    {"id": "freerouter-dcc", "parent_id": "freerouter-4cd", "level": "task", "status": "blocked",
     "labels": [], "title": "cutover eaf"},
    {"id": "freerouter-19b", "parent_id": "freerouter-4cd", "level": "task", "status": "blocked",
     "labels": [], "title": "mallcop skin"},
    {"id": "freerouter-004", "parent_id": "freerouter-4cd", "level": "task", "status": "blocked",
     "labels": [], "title": "minimize forge"},
]


def run(doc, snap, *args):
    return subprocess.run(
        [sys.executable, SCRIPT, "--doc", doc, "--rd-json", snap, *args],
        capture_output=True, text=True)


class Reconcile(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp(prefix="reconcile-test-")
        self.doc = os.path.join(self.dir, "release-roadmap.md")
        with open(self.doc, "w") as f:
            f.write(DOC_TEMPLATE)
        self.snap = os.path.join(self.dir, "snap.json")
        with open(self.snap, "w") as f:
            json.dump(BASE_SNAPSHOT, f)

    def read(self):
        with open(self.doc) as f:
            return f.read()

    def test_write_then_idempotent(self):
        r1 = run(self.doc, self.snap)
        self.assertEqual(r1.returncode, 0, r1.stderr)
        first = self.read()
        self.assertIn("Milestone ladder", first)
        # markers preserved, preamble preserved
        self.assertIn(MARKER_BEGIN, first)
        self.assertIn(MARKER_END, first)
        self.assertIn("MUST be preserved verbatim", first)
        # rd-derived content present
        self.assertIn("freerouter-831", first)
        self.assertIn("rel-0.1", first)
        # second regenerate changes nothing
        r2 = run(self.doc, self.snap)
        self.assertEqual(r2.returncode, 0, r2.stderr)
        self.assertEqual(first, self.read(), "reconcile is not idempotent")
        self.assertIn("no changes", r2.stdout)

    def test_check_passes_when_clean(self):
        run(self.doc, self.snap)  # write
        r = run(self.doc, self.snap, "--check")
        self.assertEqual(r.returncode, 0, f"--check should pass on a clean doc: {r.stdout}{r.stderr}")
        self.assertIn("clean", r.stdout)

    def test_check_fails_on_injected_drift(self):
        run(self.doc, self.snap)  # write clean
        # Inject drift: flip an item's status in the snapshot.
        drifted = json.loads(json.dumps(BASE_SNAPSHOT))
        for it in drifted:
            if it["id"] == "freerouter-ffa":
                it["status"] = "done"
        drift_snap = os.path.join(self.dir, "drift.json")
        with open(drift_snap, "w") as f:
            json.dump(drifted, f)
        r = run(self.doc, drift_snap, "--check")
        self.assertEqual(r.returncode, 1, "--check must exit 1 on drift")
        self.assertIn("DRIFT", r.stdout)

    def test_check_does_not_write(self):
        run(self.doc, self.snap)
        before = self.read()
        drifted = json.loads(json.dumps(BASE_SNAPSHOT))
        drifted[2]["status"] = "blocked"  # ebc done -> blocked
        drift_snap = os.path.join(self.dir, "drift2.json")
        with open(drift_snap, "w") as f:
            json.dump(drifted, f)
        run(self.doc, drift_snap, "--check")
        self.assertEqual(before, self.read(), "--check must not modify the doc")

    def test_gap_report_flags_unlabeled_gate_epics(self):
        run(self.doc, self.snap)
        doc = self.read()
        # 52c/4af/etc. carry no rel-* label -> flagged in the gap section.
        self.assertIn("freerouter-52c", doc)
        self.assertIn("no rel-* label", doc)

    def test_no_wall_clock_in_block(self):
        run(self.doc, self.snap)
        doc = self.read()
        self.assertNotIn("2026", doc)
        self.assertNotIn("as of", doc.lower())


if __name__ == "__main__":
    unittest.main(verbosity=2)
