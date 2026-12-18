# 2026-12-18 — linkedin: ad review and serving status on the account monitor (#874)

**Update** — LinkedIn brief row L5, cs half. The account monitor's creatives finder read, which
only counted creatives (#819), now also reads each creative's `review` (status, rejection reasons),
`isServing`, `servingHoldReasons` and `intendedStatus` from the same response (Creatives API,
li-lms-2026-11), at no extra call. Each LinkedIn row with a non-zero `creative_count` carries
`creative_review`: a stable `serving_state` (serving, all_rejected, ads_held, ads_paused,
campaign_hold, unknown), counts per creative state, and up to 20 not-serving creatives with stable
fields beside LinkedIn's raw values. A campaign whose ads LinkedIn rejected or holds reads apart
from one whose ads are merely paused. New action items on ACTIVE campaigns: HIGH when every ad is
rejected or held (MED when every ad is only in review), MED when every ad is paused, MED when some
ads are rejected while others serve; the not-serving ones replace Underspending. Read-only, behind
the existing `LINKEDIN_ADS_MONITOR_CREATIVES_ENABLED`.
