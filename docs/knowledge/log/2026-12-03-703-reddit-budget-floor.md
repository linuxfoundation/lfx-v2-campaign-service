# 2026-12-03 — Reddit budget under the $5 daily minimum refused before the campaign POST (#703)

**Fix** — a Reddit create whose budget worked out below Reddit's $5 daily minimum reached the
campaign POST and came back as a bare 400, after the promoted post was already authored. Prod,
1 Dec 2026: $100 lifetime over a 283-day flight (about $0.35 a day, the brief's end date being
the event's first day) was refused; the same create with $150 over 30 days was accepted.

`reddit.ValidateBudgetFloor` now refuses, before any request, a lifetime budget below $5 × the
flight's length (measured exactly as the campaign carries it: the effective start_time to
end_time, in fractional days) and a daily budget below $5. `CreateCampaign` applies it to the
nudged flight, and `RedditDispatcher.PreflightCreate` applies it through
`ValidateBudgetFloorDates` as a synchronous 400 naming `redditConfig.budgetUsd`. The sentence
names the smallest budget that passes, or says to shorten the flight. Test fixtures that used
$50 over a 30-day flight now use $150.

`docs/api-catalog.md` states the rule on `redditConfig.budgetUsd`.

Still open on #703: holding budget edits (`WriteBudget`, `BudgetMicros`) to the same floor, and
logging Reddit's structured 4xx reason (code, field, message) without the raw body.
