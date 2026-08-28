#!/usr/bin/env bash
# run.sh — run the whole release-machinery test suite (freerouter-84d).
set -uo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
rc=0

echo "### test_gen_release_notes.py"
python3 "$SCRIPT_DIR/test_gen_release_notes.py" || rc=1
echo
echo "### test_reconcile.py"
python3 "$SCRIPT_DIR/test_reconcile.py" || rc=1
echo
echo "### test_cut_release.sh"
bash "$SCRIPT_DIR/test_cut_release.sh" || rc=1

echo
if [ "$rc" -eq 0 ]; then echo "ALL RELEASE-MACHINERY TESTS PASSED"; else echo "SOME TESTS FAILED"; fi
exit "$rc"
