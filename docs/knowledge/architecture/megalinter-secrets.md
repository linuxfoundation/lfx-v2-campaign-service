---
type: "Architecture Doc"
title: "MegaLinter and secret scanning"
description: "How MegaLinter, betterleaks (with the gitleaks config), secretlint, and grype are configured for this repo, including local Docker runs."
resource: ".mega-linter.yml"
---

# MegaLinter and secret scanning

CI runs MegaLinter on pull requests and merge-queue entries via
[`.github/workflows/mega-linter.yaml`](../../../.github/workflows/mega-linter.yaml)
(Go flavor `v10.2.0`). Repo config is
[`.mega-linter.yml`](../../../.mega-linter.yml).

## Local run

See the **MegaLinter (local)** section in [`README.md`](../../../README.md).
Reports land under `megalinter-reports/` (gitignored).

## Gitleaks

MegaLinter v10 replaced gitleaks with betterleaks, which reads the repo's
gitleaks-format `.gitleaks.toml` and `.gitleaksignore` unchanged.

[`.gitleaks.toml`](../../../.gitleaks.toml) extends the default ruleset with
scoped allowlists:

- Test fixtures (`*_test.go`), `go.mod`/`go.sum`, and `CLAUDE.md`
- Documented local/dev AES sample key only in README, the db-conn-check
  quickstart, and `values.local.example.yaml` (path **and** value)
- The `linkedInConfig` campaign config key in `internal/dispatch/bidding.go`, which the
  default `linkedin-client-id` rule reads as a client id (path **and** value)

Goa CLI `twitter-api-secret` false positive in
`gen/http/cli/lfx_v2_campaign_service/cli.go` is suppressed via fingerprint
in [`.gitleaksignore`](../../../.gitleaksignore) (not a path allowlist).

Faster secrets-only check, as CI's betterleaks step runs it:

```sh
betterleaks dir -c .gitleaks.toml --redact \
  --report-format=template --report-template=.betterleaks-report.tmpl --report-path=- .
```

## What the CI log shows

The CI log is public, so these scanners report where a match is without printing it:

- TruffleHog runs with `--github-actions`, which reports the detector, file and line.
- betterleaks runs without `--verbose`, which prints the source line of each match, where
  `--redact` misses encoded or repeated secrets.
  [`.betterleaks-report.tmpl`](../../../.betterleaks-report.tmpl) prints the rule, file and line
  instead. Never add a field that carries matched text, such as `.Secret`, `.Match` or `.Line`.

## Secretlint

Secretlint runs with MegaLinter's bundled
`/action/lib/.automation/.secretlintrc.json` (preset-recommend). The repo does
not ship a `.secretlintrc.json` or `.secretlintignore`, so MegaLinter falls back
to passing `--secretlintignore .gitignore`.

False positives are suppressed **per line**, with a
`// secretlint-disable-line -- <reason>` trailing comment:

- `internal/dispatch/creds_test.go` — URL with embedded userinfo, asserting the
  snapshot sanitizer fails closed
- `internal/platform/snowflake/client_test.go` (x2) — PEM blocks asserting a
  garbage body and a malformed PKCS8 body error out. Real EC keys in these tests
  are generated at runtime via `ecdsa.GenerateKey`, so nothing is committed.
- `internal/platform/twitter/client_test.go` (x2) — URLs with embedded userinfo,
  asserting they are stripped from UTM output and rejected by validation
- `internal/infrastructure/config/config_test.go` — intentional fake DSN
- `internal/infrastructure/postgres/required_index_probe_redaction_test.go` — intentional
  fake DSN carrying a user, password, host and database, asserting the deparse probe's WARN
  withholds all four
- `internal/infrastructure/postgres/reddit_report_ledger_test.go` — intentional fake DSN
  carrying a user, password and database, asserting the Reddit report ledger's errors withhold
  all three
- `internal/dispatch/preflight_refusal_test.go` and `internal/service/dispatch_failure_test.go` —
  an intentional fake `ghp_` token, asserting `domain.CallerValue` withholds it from a
  dispatch failure message

Prefer line directives over path exclusions here. Unlike the `*_test.go`
allowlist in `.gitleaks.toml`, a secretlint path exclusion would silence
**every** rule for **all current and future** test files — so a real credential
committed to a new test would bypass both scanners. Line-scoped directives keep
new test files fully scanned.

Note that `REPOSITORY_SECRETLINT_FILTER_REGEX_EXCLUDE` has no effect: secretlint
runs in MegaLinter's `project` CLI lint mode, where the filter-regex variables
do not apply.

## Grype

[`.grype.yaml`](../../../.grype.yaml) ignores five known CVEs in
`github.com/docker/docker`, a transitive **test-only** dependency (via
golang-migrate / `dktest`). MegaLinter is pointed at that config with
`REPOSITORY_GRYPE_ARGUMENTS: "--config .grype.yaml"`. Ignores are
package-scoped so new findings in runtime dependencies still fail CI.
Engine patches exist, but a remediated Go module is not yet resolvable on
the path migrate pulls; track a migrate/dktest upgrade separately.

That ignore list is for **test-only** transitives. A **runtime-scope** CVE is
PATCHED instead, even when the module is indirect — the ignore list must not
grow to cover code that ships. Four such advisories were remediated by version
bump on 2026-07-30 (LFXV2-2811): `google.golang.org/grpc` → 1.82.1 (xDS RBAC /
HTTP2, via `goa.design/clue/debug`), `github.com/apache/thrift` → 0.23.0
(`TFramedTransport` integer overflow, via `gosnowflake` → `arrow-go`), and
`aws-sdk-go-v2/service/s3` → 1.97.3 plus
`aws-sdk-go-v2/aws/protocol/eventstream` → 1.7.8 (EventStream decoder panic /
DoS, via `gosnowflake`). None was added to `.grype.yaml`.

Those four versions are the FLOOR each advisory required on that date, not a pin —
all four are plain indirect requires, and later work raises them. The
`gosnowflake` v1 → `/v2` move (GHSA-qqj6-54q6-cxv6) carried the two AWS modules to
`service/s3` 1.106.0 and `eventstream` 1.7.14; `thrift` and `grpc` did not move.
Check a version against the floor above, not for equality with it.

osv-scanner fails on the same runtime-scope rule. `github.com/gorilla/websocket` (indirect, via
`goa.design/goa/v3/http`) was moved from v1.5.3 to the pseudo-version
`v1.5.4-0.20240701034025-d67f41855da4` on 2026-12-03 for GO-2026-6278: no tagged release carries
the fix, and that commit is the advisory's fixed version. Replace it with the first tagged release
that includes it.

`osv-scanner.toml` ignores one advisory, GHSA-fjhj-hvgg-j937, until 2027-01-31. It wrongly matches
`go.opentelemetry.io/otel/exporters/otlp/otlptrace` v1.48.0: the advisory text limits that module to
v1.2.0 and earlier, but its range has no end version. The ignore applies to every package, since the
scanner cannot limit an ID to one, so do not move the other OpenTelemetry exporters below v1.48.0
(v0.24.0 for logs) while it is in place. Remove it once the range is corrected. The expiry key is
`ignoreUntil`: osv-scanner 2.3.8 does not read `effectiveUntil` on an `IgnoredVulns` entry.

An ignore only works because `.mega-linter.yml` passes `--no-call-analysis=go`. osv-scanner starts its
Go call analysis when any advisory matches, ignored or not. That analysis is built with Go 1.26, cannot
load this Go 1.27 module, and its logged error makes the scanner exit 127 with no vulnerabilities left.
Call analysis can only hide findings, so without it every match by version still fails the check.
