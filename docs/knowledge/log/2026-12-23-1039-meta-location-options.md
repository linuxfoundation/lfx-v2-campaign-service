# 2026-12-23 — Meta postal codes and excluded places (#1039)

**Update** — `metaConfig.targeting.zips`, `excludedRegions` and `excludedCities` target postal codes
and leave places out of a Meta ad set, behind `META_LOCATION_OPTIONS_ENABLED` (off by default). The
targeting search serves postal codes as their own type, `postal_code`, so a `location` answer is
unchanged. See [internal/platform/meta](../code/internal-platform-meta.md).
