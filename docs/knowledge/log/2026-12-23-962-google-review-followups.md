# 2026-12-23 — Follow-ups from the G27, G16 and G34 reviews (#962)

**Fix** — Three deferred review items, cs half:

- `ReadBidStrategy` (G27): a read test now pins that an adopted, an unmarked adopt-campaign and an
  unmarked dispatch-time adoption row read with an empty `AllowedStrategies`, as the write path
  already refuses them. No code change.
- `googleLimitedAdvice` (G16): a `LIMITED`/`BUDGET_CONSTRAINED` campaign on a total budget is told
  to raise the total or shorten the flight, not to raise a daily budget it does not have.
- `validateURLTracking` (G34): a custom parameter value whose `{_key}` tag is in an https://
  template's authority is refused when it holds `@`, `/`, `\` or a `{tag}` (which would expand at click time). Before this, `https://{_host}/…`
  with a `host` value carrying userinfo passed the unexpanded-template check.
