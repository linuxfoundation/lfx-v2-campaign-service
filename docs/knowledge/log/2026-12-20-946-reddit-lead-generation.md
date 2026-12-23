# 2026-12-20 — #946 Reddit lead generation objective

**Update** — `redditConfig.objective` takes `"lead_generation"`: Reddit's `LEAD_GENERATION`
objective as an offsite lead campaign (Reddit retired lead-form create), with `optimization_goal`
`LEAD` on the account pixel and a CPM bid; the metrics read counts `LEAD` conversions for it.
Behind `REDDIT_LEAD_GENERATION_ENABLED` (chart default `"false"`): while off the objective is the
synchronous 400, re-checked at dispatch (also when the config fails to decode on another field).
The gate reads the raw key and the decoded objective, so a duplicated `objective` key ending in
`null` is refused too. The goal and bid type are not documented for this
objective: probe with a paused create before the flag goes on.
