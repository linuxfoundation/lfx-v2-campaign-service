# 2026-12-18 — #858 Reddit ad review status on the account monitor

**Update** — the Reddit account monitor can read which ads Reddit's review rejected or still holds.
Behind `REDDIT_MONITOR_AD_REVIEW_ENABLED` (chart default `"false"`), one `GET
/ad_accounts/{id}/ads?effective_status=REJECTED,PENDING_APPROVAL` per monitor read sets
`ads_rejected`, `ads_pending_review` and `ad_rejection_reasons` on each campaign row, and an ACTIVE
campaign with rejected ads gets a HIGH action item naming Reddit's reasons, beside the zero-delivery
item when that fires too. A failed read leaves the fields absent; the monitor never fails on it.

**Why** — the monitor read only `configured_status`, so a campaign whose ads were rejected showed as
ACTIVE with no delivery and no reason (Reddit queue D17).
