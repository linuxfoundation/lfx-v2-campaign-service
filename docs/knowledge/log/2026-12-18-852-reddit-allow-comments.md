# 2026-12-18 — #852 Reddit comments on the authored post

**Update** — `redditConfig.allowComments` (boolean, optional) sets the `allow_comments` of the post
the service authors for a Reddit ad (image, video or carousel, per-variant posts included), which
`createPromotedPost` used to fix at `false`. Omitted keeps `false`. Behind
`REDDIT_ALLOW_COMMENTS_ENABLED` (chart default `"false"`): set while the flag is off (`false`
included), set beside `postUrl` (the existing post is not changed), or not a boolean, it is the
synchronous 400 from `PreflightCreate`, re-checked at dispatch before any Reddit call. Not
role-gated: it names no resource of the shared ad account. Comments on a sponsored post are public,
so the flag belongs on only where someone moderates them.
