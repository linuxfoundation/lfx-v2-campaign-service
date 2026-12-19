# 2026-12-19 — LinkedIn engagement metrics on the monitor reads (#931)

**Update** — The LinkedIn account monitor read and the per-creative read (#917) now project
`videoViews`, `videoCompletions`, `landingPageClicks`, `totalEngagements`,
`documentFirstQuartileCompletions` and `documentCompletions` and publish them as an `engagement`
object, each count absent when not measured. Reach (`approximateMemberReach`) and frequency
(impressions / reach) come from one more best-effort Ad Analytics call per read
(`FillAccountReach`, `FillCreativeReach`), made only where `LINKEDIN_ADS_REACH_ENABLED` is
`"true"` (chart default `"false"`) and never for a window over LinkedIn's 92-day reach limit; a
failed or untrusted answer leaves them absent. LinkedIn row L15. See
[Account Monitor Endpoints](../architecture/account-monitor-endpoints.md) and
[LinkedIn Creative Performance](../architecture/linkedin-creative-performance.md).
