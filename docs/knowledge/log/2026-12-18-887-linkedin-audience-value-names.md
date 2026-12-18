# 2026-12-18 — LinkedIn audience read: industry and country names (#887)

**Update** — `get-linkedin-ads-audience` buckets gain an optional `value_name`: LinkedIn's display
name for an industry or country value, looked up after the read has succeeded through
`GET /rest/adTargetingEntities?q=urns` (50 URNs per request, sent once, 3 s cap) and cached per URN
for 6 hours. It is gated by `LINKEDIN_ADS_AUDIENCE_VALUE_NAMES_ENABLED`, default `"false"`, because
it adds a LinkedIn call to a prod read path; off, the read is unchanged. A failed lookup leaves
`value_name` absent and never fails the read. `value` stays LinkedIn's URN. For the Monitor
audience panel, which shows `Industry #4` and `Location #<id>` today (lfx-self-serve#7386); see
[LinkedIn Audience Insights](../architecture/linkedin-audience-insights.md).
