# 2026-12-18 — #851 LinkedIn campaign targeting readback

**Update** — `GET /projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/targeting`
(`get-campaign-targeting`) reads a LinkedIn campaign's current `targetingCriteria` in
`update-campaign-targeting`'s request shape, so the Optimize editor (self-serve #7415) opens on what
LinkedIn serves and edits from it with the returned version as If-Match.

- Reuses the campaign GET (`GetCampaignSettings`), which now keeps the raw `targetingCriteria` and the
  campaign `locale`. `linkedin.ParseTargetingCriteria` is the inverse of the update's builder.
- Returns `geo_targets`, `location_facet`, `targeting` (include clauses and exclude, without the row's
  recorded staff exclusions, reported as `employer_exclusions`), `interface_locales`,
  `campaign_locale`, `editable` and `not_editable_reason`.
- `global_marketing_ops` on every call (403/503). A read only, so no deployment flag.
