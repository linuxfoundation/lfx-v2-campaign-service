# 2026-12-19 — Reddit negative keywords at create (#901)

**Update** — `redditConfig.negativeKeywords` (1 to 60 `{text, matchType}`, `matchType` `Broad`
only) is sent at create time as the `targeting.excluded_keywords` of the create's one ad group and its
retry. The batch rules are the add-negative-keywords endpoint's (`checkNegativeKeywordBatch`); a
create with negatives and no keywords, with subreddits (a split create, #804, would leave the
subreddit ad group serving on the excluded terms), or with a negative also in `keywords`, is
refused. Behind the new
`REDDIT_NEGATIVE_KEYWORDS_AT_CREATE_ENABLED` (chart default `"false"`): set while the flag is off,
null, empty, mistyped or a case variant of the key, it is the synchronous 400 from
`PreflightCreate`, re-checked at dispatch.

**Why** — Reddit negatives could only be added after create (Optimize), and not at all on a split
campaign (still refused at create). See [Keyword Targeting on Reddit and X](../architecture/keyword-targeting-reddit-x.md).
