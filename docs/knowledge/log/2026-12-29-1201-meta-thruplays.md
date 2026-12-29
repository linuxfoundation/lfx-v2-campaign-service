# 2026-12-29 — Meta ThruPlays (#1201)

**Update** — with `META_EXTENDED_METRICS_ENABLED` on, `get-campaign-metrics` and the brief-wide metrics read report
`thruplays` (new attribute) for Meta, from `video_thruplay_watched_actions` in the Insights request already made. Meta's
reference types the field as `list<AdsActionStats>` but names no action type for it, so only a list of exactly one
readable entry is reported; anything else leaves the count out and keeps the rest of the read. A repeated key in the
response still fails the read. Not verified live. See
[internal/platform/meta](../code/internal-platform-meta.md).
