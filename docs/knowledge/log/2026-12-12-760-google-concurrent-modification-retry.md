# 2026-12-12 — Google Ads: retry a CONCURRENT_MODIFICATION refusal

**Fix** — a prod Demand Gen create on 11 Dec failed at `adGroupAds:mutate` with a 400
`databaseError.CONCURRENT_MODIFICATION` while the brief's Search campaign was being created on the
same account, leaving the campaign, its ad group and four image assets with no ad. The Google Ads
client retried only a 429 on an idempotent call. It now also retries a 400 whose only error code is
`CONCURRENT_MODIFICATION`, on every call, creates included, because Google refused the whole mutate
and applied nothing. The retries use the 429 backoff and `retryMax`, and are not counted as
rate-limited retries, so they never make a later failure unconfirmed (#760).
