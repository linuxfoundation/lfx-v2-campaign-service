# 2026-12-20 — Reddit retargeting audience create (#947)

**Update** — `POST /projects/{project_id}/reddit-ads/retargeting-audiences`
(`create-reddit-ads-retargeting-audience`) creates a `PIXEL_RETARGETING` (website visitors on the
connection's conversion pixel, 1-90 days) or `ENGAGEMENT_RETARGETING` (people who engaged with
1-500 of the account's campaigns, 1-180 days) custom audience on the Reddit ad account a create
for the project uses, with Reddit `POST /ad_accounts/{ad_account_id}/custom_audiences`
(`create_custom_audience` in the public v3 OpenAPI document). The new id goes straight into
`redditConfig.customAudienceIds`. `CUSTOMER_LIST` is out of scope.

Every input is checked before Reddit is contacted (`reddit.NormalizeRetargetingAudience`). The
POST is never retried; an unconfirmed outcome, including a 2xx without a usable id, is a 503 saying
the audience may exist, and a definite refusal is a 400 with only Reddit's status, code and field
names. The route sits in a new gateway rule, `marketing-ops-write-api` (`global_marketing_ops`,
POST only), with the HTTPRoute regex and `parity_test.go` updated. Off (400 not supported) until
`REDDIT_AUDIENCE_CREATE_ENABLED` (chart `"false"`) is turned on after a live create confirms the
shape. See [Reddit Custom Audiences](../architecture/reddit-custom-audiences.md).
