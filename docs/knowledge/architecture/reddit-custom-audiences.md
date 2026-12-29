---
type: "Architecture Doc"
title: "Reddit Custom Audiences"
description: "Reddit retargeting and suppression: redditConfig.customAudienceIds and excludedCustomAudienceIds sent as the ad group's targeting.custom_audience_ids and excluded_custom_audience_ids on every ad-group attempt, and a picker read of the ad account's custom audiences; both built from Reddit's public v3 OpenAPI document, off unless REDDIT_CUSTOM_AUDIENCES_ENABLED, and reserved to global_marketing_ops because the audiences live on the LF ad account every foundation shares."
resource: "internal/dispatch/reddit_custom_audiences.go"
---

# Reddit Custom Audiences

Gap 1 of the Reddit Ads gap review (#549). Before this, a Reddit campaign labelled
`Intent retargeting` (multi-campaign cs-3) carried the label and nothing else: the ad group
never named an audience, so it served to everyone the communities, keywords and geo reached.

## Create inputs

`redditConfig.customAudienceIds` (target) and `excludedCustomAudienceIds` (exclude) are lists
of Reddit custom audience ids. The client (`internal/platform/reddit/client.go`) sends them as
the ad group's `targeting.custom_audience_ids` and `targeting.excluded_custom_audience_ids`,
the members `components_schema_targeting` defines.

- **They are in `baseTargeting`, the retry payload.** When Reddit refuses the communities or
  interests, the single fallback retry drops those two and keeps the audiences. Dropping a
  retargeting audience would widen the campaign to everyone, and dropping a suppression list
  would serve to the people it exists to exclude.
- **Rules, before anything is created** (`reddit.ValidateCustomAudienceIDs`): each id 1-64
  letters, digits or underscores in dot-separated runs, sent exactly as given (not trimmed); at
  most 100 per list; no repeats; no id in both lists. Reddit's schema only says "string", with the
  example `67547345732543`, but live ids are dotted, like `ca.129482487242828`: with dots refused,
  the prod picker read failed for every audience (#802). A dot only sits between two runs, so no
  id is `.` or `..`.
- **Where they are refused.** `RedditDispatcher.PreflightCreate` refuses a wrong JSON type
  (every case variant of the key, as encoding/json reads it), a rule break or the flag off with
  a synchronous 400 `invalid campaign config: redditConfig.<field>: ...`. `Dispatch` repeats
  the same checks before any Reddit call, as a `domain.PreflightRefusal` the job reports
  verbatim, and the client checks the ids once more before its account-verify GET.
- **Role.** The audiences are resources of the LF Reddit ad account, which every foundation
  shares, and `campaign_manager` includes each foundation's executive directors. So a
  reddit-ads create that sets either list needs `global_marketing_ops` on the project
  (`service.RedditMarketingOpsInputs`, checked in the same single check as the Google inputs,
  403 / 503). `TestEveryRedditConfigFieldIsClassifiedForTheMarketingOpsGate` makes every new
  `redditConfig` field choose gated or ungated.
- **Keyword levers keep them.** The keyword removal and negative-keyword add PATCH the whole
  targeting object and send back every member as read, so the audience members survive them.

## Picker read

`GET /projects/{project_id}/reddit-ads/custom-audiences` (`list-reddit-ads-custom-audiences`)
reads Reddit `GET /ad_accounts/{ad_account_id}/custom_audiences` on the account a create for
the project uses. It follows `pagination.next_url` through the client's `nextPagePath`, which
keeps the walk on the same origin and resource, for at most 10 pages, and reports `truncated`
when more remained. Any answer it cannot believe fails the read with 503 and nothing partial.
One audience with an id outside the rule above counts: it fails the whole read.
It lists every status (`VALID`, `PENDING`, `NOT_ENOUGH_MATCHES_ERROR` and so on), so a picker
can show why an audience is not usable yet. The route is in the gateway's `marketing-ops-api`
rule (`global_marketing_ops`); `parity_test.go` pins it there.

## Creating retargeting audiences

`POST /projects/{project_id}/reddit-ads/retargeting-audiences`
(`create-reddit-ads-retargeting-audience`, #947) makes an audience the picker then lists, so an
operator does not have to build it in Reddit Ads Manager. It sends ONE Reddit
`POST /ad_accounts/{ad_account_id}/custom_audiences` (`create_custom_audience`) on the account a
create for the project uses, and answers 201 with the new id, in the form `customAudienceIds`
takes.

- **Two types.** `PIXEL_RETARGETING`: website visitors who fired one of `conversion_events`
  (Reddit's standard conversion events without `CUSTOM`) in the last 1-90 days. The pixel is
  always the connection's `conversion_pixel_id`, never the caller's; a project connection without a
  usable one is a 400 and nothing is sent. When the credential is the LF system row's, a missing
  pixel or an unaddressable account id is that row's defect (`ErrSystemConnectionNotUsable`, a 500
  for an operator), never a 400 telling the caller to fix a project connection it does not use. `ENGAGEMENT_RETARGETING`: people who engaged
  (`tracking_types`) with 1-500 of the account's campaigns (`campaign_ids`, shape-checked like
  every Reddit campaign id; Reddit checks they belong to the account) in the last 1-180 days.
  A `CUSTOMER_LIST` has its own routes, below, since it holds data about people.
- **Rules first** (`reddit.NormalizeRetargetingAudience`, shared by the service, the dispatcher
  and the client): name 1-100 characters after trimming with no control characters, the type,
  each enum value, no repeats, the lookback bounds, fields of the other type refused. A refusal
  names the field, position and rule, never a value, and sends nothing.
- **Never retried.** The POST makes a new audience each time, so a 429 is not retried. A transport
  error, a 5xx, a 429, or a 2xx without a usable id (the answer is read like the list: no
  duplicated key, an object, an id in the rule above) is a 503 saying the audience may exist;
  check the list before trying again. A definite Reddit refusal (another 4xx but 401 and 403) is
  a 400 with only Reddit's status, error code and refused field names (`domain.UpstreamReason`),
  never its body. A 401 or 403 is the credential's or its scope's, so it takes the connection-state
  arms like every other Reddit lookup, not the 400. Only a request that was sent is counted as an
  upstream call: the account id is checked before the client is called.
- **Role.** The audience lands on the shared LF account, so the route is in the gateway's
  `marketing-ops-write-api` rule (`global_marketing_ops`, POST only), kept apart from the GET-only
  `marketing-ops-api`; `parity_test.go` pins it.
- **Gate.** `REDDIT_AUDIENCE_CREATE_ENABLED`, default off: 400 "not supported", nothing sent. Not
  exercised live yet. The HTTP route checks it before the generated handler decodes the body
  (`gateRedditAudienceCreate` in `cmd/campaign-service/server.go`), so an empty or invalid body gets
  the same 400 while it is off; the service keeps its own check for other callers.

## Customer lists

`POST /projects/{project_id}/reddit-ads/customer-lists` (`create-reddit-ads-customer-list`, #1214) makes an empty
`CUSTOMER_LIST` audience, and `POST .../reddit-ads/customer-list-changes` (`change-reddit-ads-customer-list`) adds people
or removes them, named only by the SHA-256 hash of their email. The list's id then goes into `customAudienceIds` or
`excludedCustomAudienceIds`. Reddit needs about 1,000 matched people before it can use a list.

- **People's data.** Up to 2,500 hashes a request. Adding needs `consent_confirmed`; removing does not. No hash is stored,
  logged or repeated in an error, and Reddit does not say how many it matched.
- **Only this account's customer lists.** The audience is read first; another account's, or another type, is a 400.
- **Never retried.** After an unclear create, look in the picker read first. A change can simply be sent again.
- **Role and gate.** The gateway's `marketing-ops-write-api` rule, and `REDDIT_CUSTOMER_LISTS_ENABLED`, default off.
- **Not included:** mobile advertising ids, and filling a list from HubSpot or Snowflake.

## Deployment gate

`REDDIT_CUSTOM_AUDIENCES_ENABLED`, default off. Off, a create naming an audience is refused
with 400 and the read answers 400 "not supported". Nothing here has been exercised against a
live Reddit account. Turn it on in lfx-v2-argocd only after a live PAUSED create confirms
Reddit accepts both targeting members and a read confirms the list envelope.
