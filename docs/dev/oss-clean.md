# OSS-CLEAN — the open-source-hygiene merge gate

freerouter ships as an **open-source core**. Our operated specifics — real provider
credentials, branding, provider deals, infra hostnames, payment-processor ids — live in a
**private overlay**, never in the core. `scripts/oss-clean.sh` makes that permanent: it scans
the tracked source and **fails** (non-zero, naming `file:line`) when a commit would leak one.

The gate is **generic**. It flags operator identity by *shape* (an unknown hostname, an unknown
email domain, a processor product-id), so it protects any hoister of freerouter — not just us.
It never hardcodes "we are the operator."

## Run it

```sh
make oss-clean        # just the gate
make check            # oss-clean, then the full test suite + conformance gate
bash scripts/oss-clean.sh
```

Exit 0 = clean. Exit 1 = a violation was printed (with `file:line`). There is no CI in this
repo yet; run `make check` (or at least `make oss-clean`) locally before opening a merge.
Dependency-light by design: bash + git + grep only — no python/node.

## What it enforces

**1. Committed secrets** (scanned over the source, *excluding* test-only trees — see below):

- PEM private-key blocks (`-----BEGIN … PRIVATE KEY-----`)
- AWS access key ids (`AKIA…`) and ARNs carrying a real 12-digit account id
- OpenAI-style `sk-…` (20+ chars), Stripe `sk_live_…`, Groq/Google `gsk_live_…`, Slack `xox…`,
  Google `AIza…` keys
- Azure Storage connection strings with a **real** `AccountKey=`/`SharedAccessKey=` (templated
  `${…}`, literal `k`, and printf `%s` forms are ignored — they carry no real key)
- database DSNs (`postgres://`, `mysql://`, `redis://`, …) embedding a real 16+ char credential
  (short dev/CI placeholder passwords like `postgres`/`freerouter` do not trip it)

**2. Operator-specific identity** (scanned over code/config; docs and `*.md` are exempt):

- a hostname in an `http(s)://` URL whose registrable domain is **not** in the allowlist
- an email whose domain is not in the allowlist
- a payment-processor product/price id (`prod_…`, `price_…`, `sub_…`, `cus_…` + a long token)

## Scope decisions (why the two scans differ)

- **Secret scan skips test trees.** `*_test.go`, `**/e2e/**`, `internal/metertest/**`, and
  `cmd/e2egateway/**` legitimately carry **fake, documented** fixture keys (`fr-sk-1111…`,
  `sk-operator-secret`, `gsk-test-…`). They are never shipped in the operated path, so scanning
  them for secrets is pure false-positive noise.
- **Identity scan includes test trees** (but not docs). A real hostname or email in a test is
  still worth flagging — a test is a fine place to accidentally paste a live endpoint.
- The gate script and this doc are excluded from both scans (the script contains the very
  patterns it hunts for).

## The allowlist — and how to add to it

The allowlist is an **explicit, commented list** near the top of `scripts/oss-clean.sh`. A
reviewer can see exactly what is exempted and why. It holds:

- **the repo's own namespace / attribution** — `github.com` (module path
  `github.com/3dl-dev/freerouter`, README links to sibling OSS repos, funding), and the npm
  ecosystem hosts `npmjs.org` / `opencollective.com` / `tidelift.com` from the lockfile
- **public vendor/provider API surfaces** legitimately called — `anthropic.com`, `groq.com`,
  `deepinfra.com`, `pollinations.ai`, `openrouter.ai`, `polar.sh`, `amazon.com` (Bedrock ToS)
- **RFC-2606 / generic placeholders** — the reserved `.example` TLD (wholesale), `example.com`,
  the UI placeholder `vendor.com`, plus loopback (`localhost`, `127.0.0.1`)

When a **legitimate new match** appears, that is the whole maintenance workflow:

1. Confirm it is genuinely namespace / a public vendor API / a placeholder — **not** runtime
   operator config. (If it *is* operator config, it belongs in the private overlay, not the fix.)
2. Add its registrable domain to `ALLOWED_DOMAINS` in `scripts/oss-clean.sh` with a one-line
   `# rationale` comment, or — for a new fake secret fixture — put it under one of the already
   test-scoped paths above.
3. Re-run `make oss-clean` to confirm green.

Never widen a pattern or allowlist an operator's real host/email/key to make the gate pass —
that defeats it. Move the secret to the private overlay instead.
