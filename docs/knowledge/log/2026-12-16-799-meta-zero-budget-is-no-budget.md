# 2026-12-16 — meta: a "0" budget field is no budget (#799)

**Fix** — Graph reports the budget field an ad set or campaign does not use as `"0"`, for example
`"daily_budget":"2500","lifetime_budget":"0"`. `parseMinorUnits` read that as a budget, so:

- the settings read for LFX-created campaign `120251576484480006` was refused on 15 Dec as an ad set
  holding both a daily and a lifetime budget, and the settings screen answered 503;
- the ad-set list rejected such rows;
- the budget edit refused every Meta campaign, either as holding both budgets or as using Campaign
  Budget Optimization.

`parseMinorUnits` now reads `"0"` as not reported (`nil`), the same as an absent or empty field.
Meta's floor is one minor unit, so zero is never a budget. The Monitor already read it this way, and
its output does not change. See [internal/platform/meta](../code/internal-platform-meta.md).
