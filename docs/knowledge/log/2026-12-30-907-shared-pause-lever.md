# 2026-12-30 — One body for the per-entity pause levers (#907)

**Update** — the Meta ad set and ad levers and the Reddit ad group and ad lever now share `runPauseLever` instead of
three copies of it. Requests, records and client messages are unchanged; some log lines are worded the same across
platforms now. See [internal/service](../code/internal-service.md).
