# 2026-12-15 — reddit: name every untargetable subreddit in one refusal (#792)

**Fix** — `ResolveCommunities` returned on the first community Reddit does not list. A prod create
on 15 Dec was refused for `r/cncf`, then, once that was removed, for `r/containerization`: one
resubmit per bad entry, and each refusal blocked the job's other platforms too. Every unlisted
community is now named in one refusal (`entry 9 ("cncf") and entry 10 ("containerization") are not
targetable Reddit communities`). A single entry keeps the earlier wording, and every entry keeps
the `entry N (value)` form that self-serve's `CAMPAIGN_SERVICE_REDDIT_TARGETING_REFUSAL_PATTERN`
matches, so the message still reaches the operator.
