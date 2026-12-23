# 2026-12-21 — #964 Meta attribution setting on conversions ad sets

**Creation** — A conversions-objective Meta ad set always used Meta's default attribution window.
`metaConfig.attributionSetting` (`clickThroughDays` 1 or 7, `viewThroughDays` 0 or 1,
`engagedViewDays` 0 or 1, engaged-view only with view-through) is sent as the ad set's
`attribution_spec`. Only the conversions objective optimizes for a pixel event, so the field is
refused on every other objective, leads included, rather than ignored or refused by Meta after the
campaign exists. Omitted, the payload is unchanged.

Behind `META_ATTRIBUTION_SETTING_ENABLED` (default off) until a live probe. Every refusal is a
synchronous 400 and is re-checked in the job before any request. A reused ad set keeps its own
window, and a warning step says so.
