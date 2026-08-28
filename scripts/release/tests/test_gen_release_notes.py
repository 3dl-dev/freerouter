#!/usr/bin/env python3
"""Tests for gen_release_notes.py.

Central proof: a `-N` point-release's notes exclude commits already shipped in
the base release. This depends on previous_release_tag() recognising the `-N`
suffix as a release tag — without it the next release would skip back to the
un-suffixed base tag and re-list the point release's commits.
"""
import os
import subprocess
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
SCRIPT = os.path.join(HERE, "..", "gen_release_notes.py")
sys.path.insert(0, os.path.join(HERE, ".."))
import gen_release_notes as grn  # noqa: E402


def git(repo, *args):
    env = dict(os.environ)
    env.update(
        GIT_AUTHOR_NAME="t", GIT_AUTHOR_EMAIL="t@t",
        GIT_COMMITTER_NAME="t", GIT_COMMITTER_EMAIL="t@t",
        GIT_AUTHOR_DATE="2026-01-01T00:00:00", GIT_COMMITTER_DATE="2026-01-01T00:00:00",
    )
    return subprocess.run(["git", "-C", repo, *args], capture_output=True, text=True,
                          check=True, env=env).stdout.strip()


_seq = [0]


def commit(repo, subject, version="0.1.0"):
    vdir = os.path.join(repo, "internal", "version")
    os.makedirs(vdir, exist_ok=True)
    with open(os.path.join(vdir, "VERSION"), "w") as f:
        f.write(version + "\n")
    # A unique payload file per commit so every commit is a real change
    # (identical VERSION content across commits would leave nothing to commit).
    _seq[0] += 1
    with open(os.path.join(repo, f"change-{_seq[0]}.txt"), "w") as f:
        f.write(subject + "\n")
    git(repo, "add", "-A")
    git(repo, "commit", "-q", "-m", subject)
    return git(repo, "rev-parse", "HEAD")


class PointReleaseNotes(unittest.TestCase):
    def setUp(self):
        self.repo = tempfile.mkdtemp(prefix="grn-test-")
        git(self.repo, "init", "-q")
        # Base release 0.1 at C1.
        self.c1 = commit(self.repo, "core: first landing (freerouter-aaa)")
        git(self.repo, "tag", "0.1")
        # Two more commits, then point release 0.1-1 at C3.
        self.c2 = commit(self.repo, "core: second feature (freerouter-bbb)")
        self.c3 = commit(self.repo, "fix: a regression (freerouter-ccc)")
        git(self.repo, "tag", "0.1-1")
        # One more commit after the point release.
        self.c4 = commit(self.repo, "web: fourth feature (freerouter-ddd)")

    def notes(self, ref):
        return subprocess.run(
            [sys.executable, SCRIPT, "--repo-root", self.repo, "--ref", ref],
            capture_output=True, text=True, check=True).stdout

    def test_prev_tag_of_point_release_is_base(self):
        self.assertEqual(grn.previous_release_tag(self.repo, self.c3), "0.1")

    def test_prev_tag_after_point_release_is_the_point_tag(self):
        # THE load-bearing suffix check: the highest strict-ancestor release
        # tag of C4 is the point release 0.1-1, not the base 0.1.
        self.assertEqual(grn.previous_release_tag(self.repo, self.c4), "0.1-1")

    def test_point_release_notes_exclude_base_commits(self):
        # Notes for the point release (ref=C3, prev=0.1) list B and C but NOT A.
        n = self.notes(self.c3)
        self.assertIn("second feature (freerouter-bbb)", n)
        self.assertIn("a regression (freerouter-ccc)", n)
        self.assertNotIn("first landing (freerouter-aaa)", n)

    def test_next_release_does_not_relist_shipped_point_commits(self):
        # Notes for C4 (prev=0.1-1) list only D — B and C already shipped in
        # 0.1-1, A shipped in 0.1; none may reappear.
        n = self.notes(self.c4)
        self.assertIn("fourth feature (freerouter-ddd)", n)
        self.assertNotIn("second feature (freerouter-bbb)", n)
        self.assertNotIn("a regression (freerouter-ccc)", n)
        self.assertNotIn("first landing (freerouter-aaa)", n)

    def test_fix_is_bucketed_as_fix(self):
        n = self.notes(self.c3)
        # The fix commit lands under a Fixes heading.
        fixes_idx = n.find("## Fixes")
        self.assertNotEqual(fixes_idx, -1, "no Fixes section")
        self.assertGreater(n.find("a regression", fixes_idx), fixes_idx)

    def test_version_read_from_version_file_at_ref(self):
        # Version in the header comes from internal/version/VERSION at the ref.
        self.assertEqual(grn.product_version(self.repo, self.c4), "0.1.0")
        self.assertIn("# freerouter 0.1.0 Release Notes", self.notes(self.c4))

    def test_no_wall_clock_in_notes(self):
        n = self.notes(self.c4)
        for bad in ("generated at", "202", "UTC", "GMT"):
            # "202" would catch a 2026 date stamp; the version 0.1.0 has no such digits.
            if bad == "202":
                self.assertNotIn("2026", n)
            else:
                self.assertNotIn(bad, n.lower() if bad.islower() else n)


if __name__ == "__main__":
    unittest.main(verbosity=2)
