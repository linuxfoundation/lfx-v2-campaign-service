# 2026-12-23 — IP and app category exclusions (#1100)

**Update** — A create now takes `googleAdsConfig.excludedIpAddresses` (Search, Display and
Performance Max) and `googleAdsConfig.excludedMobileAppCategories` (Display), sent as negative
`IP_BLOCK` and `MOBILE_APP_CATEGORY` campaign criteria in the Step 4 batch
(`ip_app_exclusions.go`, `campaign_criteria.go`). Other channels are refused by name, and the
Display resume matches both types. Each sits behind its own flag,
`GOOGLE_ADS_IP_EXCLUSIONS_ENABLED` and `GOOGLE_ADS_APP_CATEGORY_EXCLUSIONS_ENABLED`, both off by
default. The `validateOnly` probes listed on #1100 are still needed before either flag goes on.

**Update** — A `/0` IP range is refused, because it would exclude every address. A mobile app category id must be the canonical spelling of a positive int64 (`canonicalCampaignID`), so `0`, leading zeros and overflow are refused before the budget.
