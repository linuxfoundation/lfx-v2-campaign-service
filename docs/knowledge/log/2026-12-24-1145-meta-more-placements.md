# 2026-12-24 — #1145 The remaining Meta manual placements

**Creation** — `metaConfig.placements` takes 14 more placements: the other Facebook and Instagram positions,
and Threads. Behind `META_MORE_PLACEMENTS_ENABLED` (default off). What Meta's page calls invalid is a 400
before a job exists. Audience Network as the only placement is now refused with the flag on or off, and so
is a placement value that is not a boolean; both failed later before. Other requests are unchanged.

Source: Meta's Placement Targeting reference, read 2026-12-24. Not verified against a live ad account.
See [internal/platform/meta](../code/internal-platform-meta.md).
