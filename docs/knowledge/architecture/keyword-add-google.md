---
type: "Architecture Doc"
title: "Google Ads Positive Keyword Add"
description: "The default-off positive keyword add for a live Google Ads Search campaign (G28): keyword_entries with match type and optional Manual CPC bid on add-keyword-targeting, added to an ad group the campaign row records, validated by the create path's rules plus the negative add's characters, already-present keywords read first and never resent, and one adGroupCriteria:mutate per keyword so each keyword has its own outcome."
resource: "internal/dispatch/googleads_keyword_add.go"
---

# Google Ads Positive Keyword Add

Google brief row G28 (#926). Before it, a live Google campaign's keywords could only be paused or
removed (`apply-keyword-actions`) and negatives added (`add-negative-keywords`); adding a keyword
meant the Google Ads UI. Reddit (#891) and X (#564) already had `add-keyword-targeting`; this
extends the same endpoint and response to Google Ads.

## Request and response

`POST …/campaigns/{campaign_id}/keyword-targeting/additions`, `campaign_manager` (the `/briefs/**`
rule). A Google campaign sends `keyword_entries` — `{text, match_type, cpc_bid?}` — instead of the
X/Reddit `keywords` strings (which a Google campaign refuses, and the reverse), and optionally
`ad_group_id`. The response is X's and Reddit's `{campaign_id, results, applied_count}`, plus
`ad_group_id` (the ad group written to) and a `match_type` on each result, because the same text
may be added under two match types.

## Rules

- **Gate.** `GOOGLE_ADS_KEYWORD_ADD_ENABLED`, exact `"true"`, off by default (chart `"false"`):
  an add widens delivery and none has run against a live account. Off is 400 before Google is
  contacted.
- **Text, match type and bid** are the create path's (`validateKeywordList`: 1–80 characters,
  EXACT/PHRASE/BROAD, a CPC bid in `validateCPCBid`'s 0.01–100,000 range, a case-insensitive
  duplicate dropped and one naming a different bid refused), plus the add-negative-keywords
  character rule (letters, marks, digits, spaces and `& ' . -`), internal whitespace collapsed,
  and 1–20 distinct keywords (`googleads.ValidateKeywordAdditions`). The service applies them for
  its 400 and sizes its answer from the same list; the dispatcher and the client apply them again.
- **Which ad group.** `ad_group_id` must be one the campaign row records creating
  (`googleAdsCampaignAdGroupIDs`, the bound `apply-keyword-actions` uses); omitted, the campaign's
  only recorded ad group. Several without a name is 409; an unrecorded one 400.
- **Provenance FAILS CLOSED**, then the connection's stored customer id must be digits only (a
  connection defect otherwise, as `UpstreamGone` classifies it), then it must match the account
  the campaign was created under.
- **The campaign is read** (`GetCampaignSettings`): gone or `REMOVED` is 404; anything but `SEARCH` is 409; a
  `cpc_bid` under any bidding strategy but `MANUAL_CPC` is 409, because Google would store the
  bid and never use it (the create path's #869 rule).
- **Already present.** The ad group's live positive keywords are read (`ListAdGroupKeywords`,
  every WHERE filter re-checked per row). A keyword with the same match type and text, compared
  with `googleAdsNegativeKey` (case-folded, whitespace collapsed), is `ALREADY_PRESENT` with its
  criterion id and not sent: Google refuses a duplicate criterion. A `cpc_bid` sent with it is not
  applied. One there but PAUSED is `FAILED` `PAUSED`: not sent, and not counted as targeted,
  because it does not serve. A row whose status is neither `ENABLED` nor `PAUSED` fails the read,
  so an unknown status is never reported as paused.
- **The acknowledgement** must name this ad group, and a body that repeats a key
  (`hasDuplicateKeys`, case-folded as the decoder folds) is `UNCONFIRMED`, never `APPLIED`.
- **Activation reads live keywords (#930).** The added criterion ids are not written to the
  campaign row. Instead, with this flag on, activating a Search campaign whose row records no
  keyword reads its recorded ad groups' live keywords and passes on an ENABLED one; a failed read
  refuses the activation (`googleAdsLiveKeywordsGate`, see the dispatch code concept).

## One mutate per keyword

Each new keyword is its own `adGroupCriteria:mutate` with one ENABLED keyword criterion
(`AddAdGroupKeyword`) — the create path's keyword operation on its own. Not one batch with
`partialFailure`: this client never sets it, and its response shape has not been exercised here.
Not one atomic batch either: one refused keyword would take every acceptable one with it.

- `APPLIED` with the new criterion id once the acknowledgement names this ad group.
- `FAILED` `REJECTED` when Google refused it; the next keyword is still sent.
- `FAILED` `NOT_SENT` when it never left the service (`NotAttempted`).
- `UNCONFIRMED` when the answer is ambiguous (timeout, 5xx, throttle, an unusable
  acknowledgement). Nothing more is sent; the rest are `FAILED` `NOT_SENT`.

The call errors (503, "read the campaign's keywords again") only when no keyword got a definite
outcome. There is no lock: two concurrent adds of one keyword end with one `APPLIED` and the other
`REJECTED` by Google's duplicate rule.

## Code

- `internal/platform/googleads/keyword_add.go` — `ValidateKeywordAdditions`,
  `ListAdGroupKeywords`, `AddAdGroupKeyword`, `MaxKeywordAdditions`.
- `internal/dispatch/googleads_keyword_add.go` — `GoogleAdsDispatcher.AddGoogleKeywords`
  (`service.GoogleKeywordAdder`).
- `internal/service/brief_keyword_targeting.go` — `addGoogleKeywords`; orchestrator
  `AddGoogleKeywords` (`opAddKeywordTargeting`).

Tests: `internal/platform/googleads/keyword_add_test.go`,
`internal/dispatch/googleads_keyword_add_test.go` and the Google rows in
`internal/service/keyword_targeting_add_test.go`. **Unverified live.**
