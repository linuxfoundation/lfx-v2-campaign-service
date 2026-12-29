# 2026-12-29 — #1181 Meta US metro areas at create

**Update** — `metaConfig.targeting.geoMarkets` targets US metro areas (Comscore Markets) through Meta's
`geo_locations.geo_markets`, and `search-meta-targeting-options` finds them with type `geo_market`.

Meta's location lookup documents no geo market parameter, so the keys are confirmed with one read-only
delivery estimate before anything is created. They are refused beside the US as a country or a US
region, city or postal code, and in a special ad category. Behind
`META_GEO_MARKET_TARGETING_ENABLED`, off by default. Needs one paused live create before the flag goes on.
