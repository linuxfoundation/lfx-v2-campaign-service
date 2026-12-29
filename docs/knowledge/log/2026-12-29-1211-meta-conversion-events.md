# 2026-12-29 — Meta conversion events (#1211)

**Creation** — `POST /projects/{project_id}/meta-ads/conversion-events` (`send-meta-ads-conversion-events`) sends
website conversions to a pixel with Meta's Conversions API, behind `META_CONVERSION_EVENTS_ENABLED` (off by default)
and for `global_marketing_ops` only. Contact details are taken as SHA-256 hashes, and nothing from an event is stored
or logged. Who sent them, and to which pixel, is recorded in `platform_action_log` before Meta is called; the connections
service now writes to that table too. Offline, app and messaging events are not part of it. Built from Meta's docs, not verified live. See
[internal/platform/meta](../code/internal-platform-meta.md).
