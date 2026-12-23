---
type: "Architecture Doc"
title: "Google Ads Negative Keyword Edits"
description: "The Google Ads negative keyword edits on a live campaign (G29, #955): a live read of the campaign's negative keyword criteria and attached shared negative keyword lists, a gated removal of negative keyword criteria the campaign holds, and a gated, global_marketing_ops-only attach and detach of shared negative keyword lists, each write one atomic mutate after reads prove every item is the campaign's."
resource: "internal/service/brief_google_negatives.go"
---

# Google Ads Negative Keyword Edits

Google row G29 (#955). Before it, a live Google campaign could only gain negatives
(`add-negative-keywords`), and shared negative keyword lists could be chosen only at create.
Design in `design/google_negatives.go` (declared by `googleNegativesMethods()`, called from
the briefs Service); service in `internal/service/brief_google_negatives.go`; adapter in
`internal/dispatch/googleads_negative_edits.go`; client in
`internal/platform/googleads/negative_edits.go`. All three are `campaign_manager` through the
RuleSet's `briefs/**`; the (project, brief, campaign) triple is the ownership guard, and any
platform but Google Ads is 400 before the dispatcher.

## Endpoints

- `GET .../campaigns/{campaign_id}/google-negatives` (`get-google-campaign-negatives`): the
  campaign-level negative KEYWORD criteria (`ListCampaignNegativeKeywords`, the add's pre-read)
  and the ENABLED `campaign_shared_set` links to NEGATIVE_KEYWORDS sets, every row checked to
  name this campaign and this customer. A pure read, not gated. It does not check that the
  campaign still exists or is not REMOVED in Google Ads: a campaign id Google returns no rows
  for reads as empty lists, not an error.
- `POST .../campaigns/{campaign_id}/negative-keywords/removals` (`remove-google-negative-keywords`):
  body `criterion_ids` (1-60, distinct). Every id must be in the read's set, so a positive
  keyword or another campaign's criterion is never addressed (400). One atomic
  `campaignCriteria:mutate` of REMOVE operations.
- `POST .../campaigns/{campaign_id}/shared-negative-lists` (`change-google-shared-negative-lists`):
  body `attach` and `detach` (shared set resource names, at most 20 each, at least one in all,
  none twice). global_marketing_ops is required (403), as the create path requires for
  `sharedNegativeKeywordLists`, because the lists belong to the customer every foundation
  shares. Attaches take the create path's name rules and its read that each is an ENABLED
  NEGATIVE_KEYWORDS set of the customer; a detach must be attached to the campaign (400); an
  attach already there is ALREADY_PRESENT and not sent; more than 20 lists afterwards is 409.
  One atomic `campaignSharedSets:mutate` carrying every create and remove.

## Shared rules

- Gate: `GOOGLE_ADS_NEGATIVE_KEYWORD_REMOVE_ENABLED`, exact `"true"`, chart `"false"`. Off,
  both writes are 400 before Google is contacted, and the shared-list change is 400 before the
  global_marketing_ops check too. A removal or detach widens delivery.
- Guards before Google: provisioning, provenance (fails closed), the customer against the
  connection (409).
- Each write is sent once, never retried on a 429. Every sent item shares the mutate's outcome:
  APPLIED, FAILED (`NOT_SENT`, `REJECTED`) or UNCONFIRMED; an UNCONFIRMED write with no
  ALREADY_PRESENT item is a 503 telling the caller to read the negatives again.
- A 2xx acknowledgement counts as APPLIED only when it is valid UTF-8 with no unpaired
  surrogate escape and no repeated (or case-folded) key, has one result per operation, and each
  result names what its operation addressed; anything else is UNCONFIRMED.
- Nothing is persisted: no If-Match, ETag or index event.
- Not exercised against a live Google Ads account.
