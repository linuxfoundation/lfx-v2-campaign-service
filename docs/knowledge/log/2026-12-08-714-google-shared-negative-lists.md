# 2026-12-08 — Google shared negative keyword list picker read

**Update** — `googleAdsConfig.sharedNegativeKeywordLists` (#477, #548) took
`customers/<cid>/sharedSets/<id>` resource names that an operator had to copy out of the Google
Ads UI. #714 adds the read a picker needs:
`GET /projects/{project_id}/google-ads/shared-negative-keyword-lists`
(`list-google-ads-shared-negative-keyword-lists`, connections service, declared in
`design/google_ads_lookups.go`).

- One read-only GAQL search on the account a Google create for the project uses:
  `SELECT shared_set.id, shared_set.resource_name, shared_set.name, shared_set.member_count,
  shared_set.type, shared_set.status FROM shared_set WHERE shared_set.type = 'NEGATIVE_KEYWORDS'
  AND shared_set.status = 'ENABLED' ORDER BY shared_set.name LIMIT 501`
  (`googleads.ListSharedNegativeKeywordLists`, `shared_negative_lists_read.go`).
- The response is `account_id`, `lists` (`resource_name`, `id`, `name`, optional `member_count`,
  `status`), `list_count` and `truncated`. It is capped at 500 with `truncated`, as the user-list
  read is, rather than failing with 503 as the conversion-action read does.
- A row with no id or resource name, a resource name on another customer or not matching its id,
  a non-canonical id, or a type or status the WHERE clause excluded fails the read (503), so every
  offered name passes `validateSharedNegativeKeywordLists` and the create's type check as of the
  read.
- Credentials resolve as a create resolves (`createAccountClient`). The shared customer holds every
  foundation's lists, so the path is in the `marketing-ops-api` Heimdall rule
  (`global_marketing_ops`), not `project-api`, and the HTTPRoute regex forwards it.
  `TestSharedNegativeKeywordListsIsAMarketingOpsRead` and `marketingOpsPaths` pin that.
- The upstream call is recorded as `list_shared_negative_keyword_lists`, only when Google was
  contacted.
- The read is not behind `GOOGLE_ADS_SHARED_NEGATIVE_LISTS_ENABLED`, which still gates only the
  create field.

Concepts updated: Google Ads Targeting Lookups (description and index bullet), RuleSet,
HTTPRoute, `internal/platform/googleads`, `design/`. Also `docs/api-catalog.md`,
`docs/architecture.md` and the connections contract README.
