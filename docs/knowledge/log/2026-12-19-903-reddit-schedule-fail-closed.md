# 2026-12-19 — Reddit end-date update fails closed on budgets and echoes (#903)

**Fix** — PR review of the Reddit arm of `update-campaign-schedule`. A LONGER flight is now refused
with a 409 before any write when Reddit reports no `goal_type` or one other than `LIFETIME_SPEND` or
`DAILY_SPEND`, or a lifetime `goal_value` that is missing or not positive: the $5-a-day floor could not
be checked, and `ValidateBudgetFloor` passes a non-positive amount. A shorter flight is still never
held to the floor. The `end_time` PATCH response is checked with `identityjson.Check` before the
empty-data shortcut, so a duplicated `data`, `id` or `end_time` key is unconfirmed, and an echo with
an explicit `null` (or non-string) `end_time` is unconfirmed; an omitted one is still accepted. See
[internal/platform/reddit](../code/internal-platform-reddit.md).
