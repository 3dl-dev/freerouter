#!/usr/bin/env python3
"""Assert forge's /v1/usage ledger recorded the metered call with matching values.

Usage: assert_usage.py <usage.json> <tenant_id> <model> <expect_input> <expect_output>

Ground-source contract: the token counts forge metered into the tenant's ledger
must EXACTLY equal what the upstream reported for the one metered call. Exits 0
on match, non-zero (with a diagnostic) otherwise.
"""
import sys
import json


def main():
    path, tenant, model = sys.argv[1], sys.argv[2], sys.argv[3]
    want_in, want_out = int(sys.argv[4]), int(sys.argv[5])

    with open(path) as f:
        doc = json.load(f)

    events = doc.get("data", [])
    mine = [e for e in events if e.get("account_id") == tenant]
    if not mine:
        print("[smoke] FAIL: no usage events for tenant %s; got: %s"
              % (tenant, json.dumps(doc)), file=sys.stderr)
        sys.exit(1)

    # The metered inference event is the one attributed to the routed model.
    # (Account creation records a separate zero-token audit event; ignore it.)
    tot_in = sum(e.get("input_tokens", 0) for e in mine)
    tot_out = sum(e.get("output_tokens", 0) for e in mine)
    models = sorted({e.get("model_id") for e in mine})
    print("[smoke] ledger: events=%d model(s)=%s input_tokens=%d output_tokens=%d"
          % (len(mine), models, tot_in, tot_out))

    ok = True
    if tot_in != want_in:
        print("[smoke] FAIL: input_tokens %d != expected %d" % (tot_in, want_in), file=sys.stderr)
        ok = False
    if tot_out != want_out:
        print("[smoke] FAIL: output_tokens %d != expected %d" % (tot_out, want_out), file=sys.stderr)
        ok = False
    if model not in models:
        print("[smoke] FAIL: model %s not attributed in ledger (%s)" % (model, models), file=sys.stderr)
        ok = False

    sys.exit(0 if ok else 1)


if __name__ == "__main__":
    main()
