# 2026-12-18 — #868 Reddit reach, frequency, engaged clicks and video counters on the metrics read

**Update** — behind `REDDIT_EXTENDED_METRICS_ENABLED` (exact `"true"`, chart default `"false"`,
needs `REDDIT_METRICS_ENABLED`), the Reddit metrics read also requests `REACH`, `FREQUENCY`,
`ENGAGED_CLICK`, `VIDEO_STARTED`, `VIDEO_WATCHED_3_SECONDS` and `VIDEO_WATCHED_25/50/75/100_PERCENT`,
and the campaign metrics response gains the optional, Reddit-only `reach`, `frequency`,
`engaged_clicks`, `video_started`, `video_watched_3_seconds` and `video_watched_25/50/75/100_percent`
(no existing attribute matched, so all are new). Counters are summed over the report rows with the
conversions guards (null or missing on any row: absent; negative, non-integer or overflow: the read
fails; empty report: zero). Reach and frequency are reported only from a single-row report;
a frequency that is not a non-negative number is absent. A repeated key fails the read. Off, the
request and response are unchanged. See
[internal/platform/reddit](../code/internal-platform-reddit.md).

**Fix** — a report Reddit says continues (a `next_url` on the one page read) no longer publishes
conversions, reach, frequency or the extended counters as window totals: they stay absent.
