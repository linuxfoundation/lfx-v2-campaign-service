# 2026-12-19 — Reddit positive keyword add (#891)

**Update** — `add-keyword-targeting` (`POST …/keyword-targeting/additions`) now serves Reddit as well
as X. The keywords are appended to the `keywords` of the campaign's keyword ad group (the keyword ad
group of a split create, #804, or its one ad group when that one targets keywords) by the removal's
whole-targeting write: the ad group's lock, an owned read, one PATCH sent once and a confirming
re-read. Already-targeted keywords are `ALREADY_PRESENT` and not sent; the ad group is capped at
Reddit's 1000 keywords; a campaign with no keyword ad group is refused with a 409 and none is created.
Gated by the new `REDDIT_KEYWORD_ADD_ENABLED` (default `"false"`) together with
`REDDIT_KEYWORD_TARGETING_WRITES_ENABLED`. For an "Add keywords" control on Reddit Optimize in
lfx-self-serve. See [Keyword Targeting on Reddit and X](../architecture/keyword-targeting-reddit-x.md).
