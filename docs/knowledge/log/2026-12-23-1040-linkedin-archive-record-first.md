# 2026-12-23 — LinkedIn campaign archive: record before the write (#1040)

**Fix** — PR review of `archive-linkedin-campaign`. `linkedInArchivedAt` is now written on the row
before LinkedIn is, kept when the outcome is unknown and withdrawn on a definite failure, so an
unconfirmed archive still guards the next resume. While it stands, the LinkedIn campaign toggle reads
LinkedIn first for both directions: ACTIVATE is refused unless the campaign reports a status other
than ARCHIVED (no status is refused too), and PAUSE on an ARCHIVED campaign sends nothing, since any
status write un-archives it. The archive's classifier logs carry its own `op`.
