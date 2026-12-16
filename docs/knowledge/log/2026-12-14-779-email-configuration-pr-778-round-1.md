# 2026-12-14 — Email configuration: PR #778 first review round (#779)

**Fix** — The configuration records the HubSpot portal it was resolved in, and validate and stage
refuse a different one. Stage re-checks the portal and today's standard suppression lists before
any write, requires the approval to be of the version just before the current one, and a failed
stage returns the row to validated with its approval cleared. Resolve refuses to overwrite a stage
in progress (a claim younger than ten minutes). `Update` locks the parent brief and refuses an
archived one, so a resolve racing a brief deletion cannot write personal data back. List reads are
batched to `DescribeMaxLists` and a `not_found` / `unreadable` placeholder is not a list. A single
newsletter-list search hit is used only when it is exactly `<brand> Newsletter`; the brand is passed
to the suppression lookup so its opt-out list is offered. Every email needs its body. The MCP
validate result keeps the count's estimate and reason.
