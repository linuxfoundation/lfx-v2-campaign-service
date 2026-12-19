# 2026-12-19 — Meta ad review status, delivery issues and rankings (Meta brief E4, E5)

**Update** — Meta reads now say why an ad or campaign is not delivering, and how Meta ranks each ad.
The ads read under one ad set (`list-meta-ads`) returns each ad's `review_reasons`
(`ad_review_feedback`), `issues` (`issues_info`) and its `quality_ranking`,
`engagement_rate_ranking` and `conversion_rate_ranking` from the level=ad Insights read it already
makes; the ad-set read returns each ad set's `issues`. Every Meta account monitor row carries the
campaign's `effective_status`. Behind `META_MONITOR_AD_REVIEW_ENABLED` (chart default `"false"`), the
monitor also lists the account's DISAPPROVED, PENDING_REVIEW and WITH_ISSUES ads and sets
`ads_rejected`, `ads_pending_review`, `ad_rejection_reasons` (shared with Reddit #858),
`ads_with_issues` and `ad_issue_summaries`, with a HIGH action item for disapproved ads and MED ones
for ads in review or with issues on an ACTIVE campaign.

**Why** — the monitor read the configured `status`, so a campaign whose ads Meta disapproved showed
as Active, and the Optimize ads list gave no reason and no ranking. The shapes follow LinkedIn L5
(#874) and Reddit (#858) so the platforms read alike.
