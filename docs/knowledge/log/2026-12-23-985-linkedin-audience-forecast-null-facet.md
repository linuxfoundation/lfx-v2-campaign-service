# 2026-12-23 — LinkedIn audience forecast: null location facet and repeated keys (#985)

**Fix** — PR review of cs#992 (Copilot). A forecast body with `"location_facet": null` decoded as
an omitted facet and counted the default `locations` audience, though the create refuses a null
`locationFacet` (`checkLocationFacetShape`). The strict decoder now takes per-route `nonNullKeys`
and refuses an explicit null for them (the forecast's `location_facet`, matched case-insensitively
as `encoding/json` matches fields), and refuses a repeated key, which could otherwise hide a null
behind a valid value. An omitted facet is still the default. See
[internal/middleware](../code/internal-middleware.md).
