# 2026-12-17 — reddit: subreddit and keyword ad groups (#804)

**Update** — a Reddit create with both subreddits and keywords now makes two ad groups under the
campaign, the subreddit one first and the keyword one second, named by targeting type and holding
the same ads, so each targeting type can be measured and optimised on its own. A create with only
one of them is unchanged. Rejected subreddits are not retried without them (that would target by
geography alone): the subreddit ad group is left out and the keyword one serves. Rejected interests alone are
retried without them, keeping the subreddit ad group. The readers of
the list landed first (#806). See
[internal/platform/reddit](../code/internal-platform-reddit.md).
