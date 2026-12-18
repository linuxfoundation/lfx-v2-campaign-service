# 2026-12-17 — #834 Meta pixel picker read (E6)

**Creation** — `metaConfig.pixelId` (the conversions objective's promoted pixel) was typed by hand,
so a typo surfaced only at dispatch. `GET /projects/{p}/meta-ads/pixels` (`list-meta-pixels`) reads
the ad account's `adspixels` edge (`fields=id,name,last_fired_time`, the opaque cursor followed for
at most five pages of 100) and returns `{account_id, pixels: [{id, name, last_fired_time}],
pixel_count}`, sorted by name then id. `last_fired_time` is RFC 3339 UTC and absent for a pixel that
never fired. All or nothing: an unbelievable row or page fails the read, and more than 500 pixels is
a 503.

The LF Meta ad account is shared by every foundation, so the read is gated on
`global_marketing_ops` (the gateway's `marketing-ops-api` rule, `TestMetaPixelsIsAMarketingOpsRead`,
parity rows), like `list-meta-custom-audiences`. Credentials resolve as for a create. No flag.

Docs: Ad Account `adspixels` edge and the AdsPixel reference (`id`, `name`, `last_fired_time`
datetime). Not live-verified: whether the edge lists pixels a business shares to the account as
well as owned ones.

Tests: `pixels_test.go` (the walk, both datetime forms, malformed answers, the page bound, a bad
account id with no request), `meta_pixels_test.go` in dispatch (the connection's account, the
system fallback, local refusals) and in service (mapping and sort, empty list, scope refusal, error
classes, timeout), the instrumentation row and the chart parity rows.
