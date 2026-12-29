# 2026-12-29 — Reddit conversion events (#1213)

**Creation** — `POST /projects/{project_id}/reddit-ads/conversion-events` (`send-reddit-ads-conversion-events`) sends
website conversions to a pixel with Reddit's Conversions API, behind `REDDIT_CONVERSION_EVENTS_ENABLED` (off by default)
and for `global_marketing_ops` only. Contact details are taken as SHA-256 hashes, and nothing from an event is stored or
logged. Who sent them, and to which pixel, is recorded in `platform_action_log` before Reddit is called. App, store and offline events and product lists are not part of it. The checks it shares with the Meta send
(#1211) moved to [internal/platform/conversiondata](../code/internal-platform-conversiondata.md). Built from Reddit's API
description, not verified live. See [internal/platform/reddit](../code/internal-platform-reddit.md).
