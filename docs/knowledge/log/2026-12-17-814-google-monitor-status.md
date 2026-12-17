# 2026-12-17 — googleads: monitor reads primary status, impression share and conversion value (#814–#818)

**Update** — The Google Ads account monitor now reads `campaign.primary_status` and its reasons (own
fail-soft attribute-only query),
Search impression share (its own Search-only query, best effort) and `metrics.conversions_value`
(rows and account totals), and returns them as Optional fields; the Ad Strength read returns each
ad's policy approval and review status. The "limited by Google" rule reads `primary_status`
instead of `campaign.status`, which never holds LIMITED, and keyword advice is given to Search
campaigns only. See `architecture/account-monitor-endpoints.md` and
`architecture/ad-strength-google.md`.
