# 2026-12-21 — Google Ads negative keyword edits: review fixes (#955)

**Fix** — `change-google-shared-negative-lists` now declares its `Forbidden` error and 403
response, so a caller without global_marketing_ops gets the documented 403 instead of a 500.
Both negative keyword writes now treat a 2xx acknowledgement with invalid UTF-8, an unpaired
surrogate escape or a repeated (or case-folded) key as UNCONFIRMED rather than APPLIED. The
shared-list size refusal's log text now states the real rule. See
[Google Ads Negative Keyword Edits](../architecture/negative-edits-google.md).
