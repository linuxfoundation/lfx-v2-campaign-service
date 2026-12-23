# 2026-12-23 — LinkedIn campaign archive: record before the write (#1040)

**Fix** — PR review of `archive-linkedin-campaign`. `linkedInArchivedAt` is now written on the row
before LinkedIn is, kept when the outcome is unknown and withdrawn on a definite failure, so an
unconfirmed archive still guards the next resume. While it stands, the LinkedIn campaign toggle reads
LinkedIn first for both directions: ACTIVATE is refused unless the campaign reports a status other
than ARCHIVED (no status is refused too), and PAUSE on an ARCHIVED campaign sends nothing, since any
status write un-archives it. The archive's classifier logs carry its own `op`.

**Update** — The record is written in a `beforeWrite` callback the dispatcher calls once its read has
decided to send, so a refusal (ACTIVE, terminal, adopted, another account) no longer saves the row
twice and leaves the caller's ETag valid for the documented pause-then-archive flow. A fresh archive
now re-checks the row at its version after LinkedIn answers, like every other success. A resume of a
campaign archived directly in Campaign Manager (no record) is tracked in #1056.
