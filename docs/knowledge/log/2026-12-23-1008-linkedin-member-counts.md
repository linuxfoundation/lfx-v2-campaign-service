# 2026-12-23 — LinkedIn member-profile follows and clicks on the monitor reads (#1008)

**Update** — The LinkedIn account monitor read and the per-creative read can now carry
`member_follows` and `member_profile_clicks` on their `engagement` object: Ad Analytics
`memberFollows` and `memberProfileClicks` (202610): follows of, and clicks on, the profile of the
member whose post the ad sponsors, reported for Sponsored Updates such as Thought Leader Ads only.
They are read in
one more best-effort call per read (`FillAccountMemberCounts`, `FillCreativeMemberCounts`), made only
where `LINKEDIN_ADS_MEMBER_METRICS_ENABLED` is `"true"` (chart default `"false"`), so a field
LinkedIn rejects cannot fail the monitor; a failed or untrusted answer leaves both absent, never 0.
The reach side read (#931) now shares the same call and checks (`readSideCounts`). LC14. See
[Account Monitor Endpoints](../architecture/account-monitor-endpoints.md) and
[LinkedIn Creative Performance](../architecture/linkedin-creative-performance.md).
