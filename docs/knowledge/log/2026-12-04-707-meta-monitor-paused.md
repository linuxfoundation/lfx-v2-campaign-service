# 2026-12-04 — Meta monitor lists the project's paused campaigns that never delivered (#707)

**Fix** — `meta.Client.ListAccountCampaignsWithCurrency` kept a campaign only when it had
impressions in the window, was ACTIVE, or had a failed insights fetch (the filter ported from
the BFF's `getMetaAnalytics` in #215). Every campaign this service creates starts PAUSED at $0,
so the project-scoped Meta monitor showed none of them. Seen in prod on `tlf` on 4 Dec 2026: two
LFX-created campaigns were Off in Ads Manager LF Core, while Reddit listed all 9 of the project's
paused campaigns and LinkedIn its paused one in the same read.

The client now also admits PAUSED campaigns, as the Reddit and LinkedIn monitors do; the
project-scoped read already reduces the rows to the project's own recorded campaigns. The
account-wide read for `global_marketing_ops` (#672) keeps its old view: the orchestrator drops a
PAUSED row with no impressions and no failed fetch there (`dropUndeliveredPausedMetaRows`).

Only an ACTIVE campaign is sent to the ad-set budget fallback: it counts ACTIVE ad sets only, so
a PAUSED campaign (whose ad sets are all `CAMPAIGN_PAUSED`) would cost an ad-set read that could
fail the monitor and never supply a budget.

Tests: `TestListAccountCampaigns_PausedNeverDelivered_IsListed` (a PAUSED zero-delivery campaign is
listed, an ARCHIVED one is not), `TestListAccountCampaigns_PausedWithoutCampaignBudget_SkipsAdSetRead`,
`TestMonitorAccount_AccountWideMetaDropsUndeliveredPaused` and
`TestMonitorAccount_ProjectScopedMetaKeepsUndeliveredPaused`; `TestListAccountCampaigns_PausedCampaignFetchFailed_IsNotDropped`
now uses an ARCHIVED campaign, so only the `FetchFailed` clause can admit it.
