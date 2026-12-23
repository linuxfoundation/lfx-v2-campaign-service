# 2026-12-23 — Suggested bid refuses a malformed stored account first (#1005)

**Fix** — pre-PR review. The forecast's `bid_pricing` checked only that the create's ad account was
set, so a stored id LinkedIn would refuse (a leading zero, over 64 bits) sent the count first and
came back as a 503. It is now checked with `linkedin.ValidAccountID` before any request and refused
as the connection's defect (`linkedinAccountIDUnusable`), as the picker lookups do. The text
format's manual-only rule now runs after the bidding decision, in the create's order, and the
`daily_budget` description says it is rounded to cents before the $10 minimum. See
[internal/dispatch](../code/internal-dispatch.md).
