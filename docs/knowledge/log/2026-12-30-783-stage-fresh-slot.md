# 2026-12-30 — #783 Staging an email never hands back another request's draft

**Fix** — an ordinary `create-campaigns` landing between stage's existing-draft
check and its job's slot claim had its draft returned as the stage's result, or
the job skipped, and either way it succeeded with none of the approved
configuration applied.

- `StartOptions.RequireFresh` makes a reuse or a skip a failed job, on every path,
  and does not resume a retained partial. Stage sets it.
- A failed job still carries `reused` and the existing draft's URL when there is
  one. Ordinary creates are unchanged.
