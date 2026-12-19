---
type: "Architecture Doc"
title: "Reddit Audience Insights"
description: "The Reddit sibling of the Meta, X and Microsoft audience reads: gender, country and community buckets by default, or 1 to 3 requested dimensions (placement, region, DMA and interest behind REDDIT_AUDIENCE_EXTRA_DIMENSIONS_ENABLED, a daily date trend behind REDDIT_AUDIENCE_DATE_DIMENSION_ENABLED, per-ad-group and per-ad buckets behind REDDIT_AUDIENCE_AD_DIMENSIONS_ENABLED), from Reddit Ads API v3 report breakdowns (no age, no OS type), scoped to the project's own campaigns on the connection configured for the account they record (its own, else the LF system row) and that bound account, one filtered report per campaign per breakdown, gated by REDDIT_METRICS_ENABLED and failing closed."
resource: "internal/platform/reddit/audience.go"
---

# Reddit Audience Insights

`GET /projects/{project_id}/reddit-ads/audience?window=&dimensions=` (`get-reddit-ads-audience`,
LFXV2-2665; `dimensions` #863, `date` #878), a `campaign_manager` read. The full contract (statuses, bounds, field meanings) is
the `/reddit-ads/audience` row of [the API catalog](../../api-catalog.md); this concept records
what the read is built on and why it is shaped the way it is.

## What Reddit offers

Source: Reddit's published Ads API v3 OpenAPI document (`https://ads-api.reddit.com/api/v3/openapi.json`,
the "Download Specs" link of `https://ads-api.reddit.com/docs/v3/`), operation
`POST /ad_accounts/{ad_account_id}/reports`. `ads-api.reddit.com` refuses automated fetches from
the authoring tooling (the LFXV2-3282 log entry records the same), so the document was read from a
byte-for-byte copy pinned with a SHA-256 checksum in a public repository
(`goncaloaguer/unofficial-reddit-ads-mcp`, `openapi/reddit-ads-v3.json`); its `info` and `servers`
blocks are Reddit's own.

- The request's `breakdowns` enum is `AD_ACCOUNT_ID, AD_GROUP_ID, AD_ID, CAMPAIGN_ID, COUNTRY,
  DATE, HOUR, DMA, METRO, CAROUSEL_CARD, GALLERY_ITEM_ID, GENDER, INTEREST, KEYWORD, PLACEMENT,
  OS_TYPE, ASSET_ID, REGION, COMMUNITY, LANGUAGE` — up to 3 per report (4 with COUNTRY and REGION).
- **There is no AGE breakdown.** `AGE` is in the `fields` enum and `age` is a response property,
  and one of the spec's own examples lists `AGE` among `breakdowns` — but the enum, which is what
  the request schema validates against (`additionalProperties: false`), does not include it. An age
  dimension would rest on the example over the schema, so it is not built.
- The response rows (`Metric`) carry `gender`, `country`, `community`, `placement`, `region`,
  `dma`, `interest` typed `["string","null"]`,
  and `impressions`, `clicks`, `spend` typed `["integer","null"]` (`spend` in microcurrency).
  `date` is typed `["string","null"]` with `format: date` (a full-date, example `2021-01-01`,
  "The date for this metric."); `DATE` is in both the `breakdowns` and `fields` enums.
- The reporting rate-limit policy (`ads-reporting`) is **60 requests per 60 seconds**.

## Choices

- **Dimensions: GENDER, COUNTRY, COMMUNITY.** Each is in both the `breakdowns` and `fields` enums,
  so it is requested as both, grouping by it and echoing it onto the row. `CAMPAIGN_ID` is also
  sent as **both**, `breakdowns: [CAMPAIGN_ID, <DIM>]`. A live read (#167) showed that rows broken
  down by the dimension alone carry no `campaign_id`, so every row failed provenance; with both
  breakdowns each row carries the id, and Reddit accepts the pair for all three dimensions.
  **COMMUNITY buckets overlap:** in the same live read, one campaign's community rows summed to
  775,204 impressions against a campaign total of 505,751, because one impression can count
  toward several communities. Never present community buckets as a share of a total. GENDER
  and COUNTRY rows summed exactly to the campaign total. Community (the subreddit) is Reddit's own audience
  dimension; gender is the one demographic Reddit breaks reports down by. These three are the
  default set, returned in that order when `dimensions` is omitted — the read's original response,
  unchanged.
- **On request: PLACEMENT, REGION, DMA, INTEREST (#863).** `dimensions` (a repeated query
  parameter) names 1 to 3 distinct values from `gender`, `country`, `community`, `placement`,
  `region`, `dma`, `interest`; the buckets come back grouped by dimension in the request's order.
  Each of the four added breakdowns is, like the first three, in both the `breakdowns` and the
  `fields` enums and a `Metric` property (`placement` — the spec's enum `FEED`, `COMMENTS_PAGE`;
  `region` — e.g. `CA`, a US state or UK country; `dma` — e.g. `641`; `interest` — e.g.
  `gaming_v2`), and is requested in the same `[CAMPAIGN_ID, <DIM>]` shape. Their values are held
  to the strict `audienceValueRE`, like country and community: anything outside it fails the read.
  An empty, repeated or unknown value, or more than 3, is a fixed 400 from the service before any
  credential is looked up (the generated decoder already refuses an unknown value or more than 3;
  the client re-checks with `ErrAudienceDimensionsInvalid`). The four are behind their own flag,
  `REDDIT_AUDIENCE_EXTRA_DIMENSIONS_ENABLED` (exact `"true"`, chart default `"false"`), because
  unlike the first three no live read has confirmed Reddit accepts them beside `CAMPAIGN_ID` or
  what values it returns; asked for while it is off, the read is the same 400 "not supported" as
  `REDDIT_METRICS_ENABLED` off, checked with that gate before the scope lookup. The default three
  are not gated by it.
- **No OS_TYPE.** It is in the `breakdowns` enum but NOT in the `fields` enum — AGE's mirror image —
  so a report could be grouped by it but its value would never be echoed onto a row, and the
  read could not say which bucket a row belongs to. It is not offered.
- **On request: DATE, a daily trend (#878).** `dimensions=date` requests `[CAMPAIGN_ID, DATE]`
  with `DATE` in `fields`, and reads each row's day from the `Metric` property `date`. Unlike a
  category, a day is checked as a day: the value must be a real calendar date written exactly
  `YYYY-MM-DD` (`dateValueErr`: `time.Parse` plus a round trip, so `2026-06-31`, `2026-6-2` or a
  timestamp suffix are refused) and must fall inside the window's own UTC days, first and last
  inclusive (`dayInReadWindow`, against the days `starts_at` and `ends_at` fall on). A missing,
  `null`, unreadable or out-of-window day fails the whole read — 503 with fixed text, no upstream
  text — rather than becoming an unattributed bucket: a trend point with no day cannot be placed.
  The report's `time_zone_id` is left at Reddit's default, UTC, so the days are the window's UTC
  days. Each day is summed across campaigns, and the date buckets are ordered by day, oldest
  first, not by impressions: one bucket per UTC day of the window that Reddit reported delivery
  for. Days with no rows are absent, not zero — the read does not zero-fill; a missing day means
  Reddit reported no row for it, and the Self Serve chart fills the window client-side. The bucket carries the day twice: as `value`, like every dimension,
  and as `date` (`format: date`), absent on every other dimension. Behind its own flag,
  `REDDIT_AUDIENCE_DATE_DIMENSION_ENABLED` (exact `"true"`, chart default `"false"`), separate
  from the extra-dimensions flag so either can be turned on without the other; refused, it is the
  same 400 "not supported", before the scope lookup. It counts toward the 3-dimension cap like any
  other, so the report plan below is unchanged.
- **On request: AD_GROUP_ID and AD_ID, results per ad group or ad (#890).** `dimensions=ad_group`
  requests `[CAMPAIGN_ID, AD_GROUP_ID]` and `dimensions=ad` requests `[CAMPAIGN_ID, AD_ID]`, each
  with the breakdown echoed in `fields`; the rows carry the `Metric` properties `ad_group_id`
  (string) and `ad_id` (string, `^[0-9]+$`). This is what lets the separate ad groups a split create
  makes (#807: subreddits, keywords) be measured one by one. The value is an id, held to
  `entityIDValueErr` — letters, digits and underscores, led by a letter or digit, at most 64 bytes, the charset and
  bound `ValidateCampaignID` holds a campaign id to — and returned verbatim as the bucket `value`. The
  spec types both ids as plain strings and every delivered row belongs to some ad group and ad, so
  a missing, `null` or out-of-charset id fails the whole read (503, fixed text) rather than becoming
  an unattributed bucket (`refuseNull`). Buckets are ordered like any category: impressions
  descending, then value. The read returns ids only; naming them (for example from the campaign's
  recorded ad groups) is the caller's job. Behind its own flag, `REDDIT_AUDIENCE_AD_DIMENSIONS_ENABLED`
  (exact `"true"`, chart default `"false"`), independent of the extra and date flags; refused, it is
  the same 400 "not supported", before the scope lookup. Both count toward the 3-dimension cap.
- **Why at most 3 dimensions.** Each dimension costs one report per campaign, so the read plans at
  most `reddit.MaxAudienceDimensions` (3) × `reddit.MaxReportCampaigns` (8) = 24 reports — exactly
  the insight sub-budget below. A fourth dimension at 8 campaigns would plan 32 reports, which the
  24 allowance could never hold in one window, so the read would always wait out its deadline and
  fail. A compile-time check in `audience.go` and `TestAudienceReportPlan_WithinInsightBudget`
  hold the product to the allowance. All requested breakdowns must load, as before, or the read is
  503.
- **One report per campaign per breakdown.** The only `filter` form this repository has verified
  is the single term `campaign:id==<id>` (the campaign metrics read and the account monitor). The
  spec says `filter` is "a comma-separated list" but not whether two terms on the same field are
  OR-ed or AND-ed; an AND would answer an empty report — read as no delivery — for a project that
  had plenty. Per-campaign requests trade request count for a scope this read can prove, and every
  row is still checked against the requested campaign.
- **At most 8 campaigns** (`reddit.MaxReportCampaigns`), so a read is at most 24 reports. More is
  `ErrAudienceScopeTooLarge` (409), refused before any request. At most 3 reports in flight, each
  walking at most 10 pages, inside the orchestrator's 20s `metricsCallTimeout`. The campaign cap
  bounds REPORTS, not requests: a report can span pages and a 429 is retried.
- **A reporting budget shared by every replica bounds the requests** (`internal/platform/reddit/report_budget.go`,
  ledger in Postgres since #380). Per ad account, over a sliding 60 s window, every attempt at the
  reports operation by any client on any replica — this read, the campaign metrics read, the account monitor; every page and every
  429 retry — takes a slot before it is sent: at most 45 in all (of Reddit's 60; the rest is
  headroom for Ads Manager and other tools), and at most 24 for this read (its context is marked
  `withInsightsReports`), so the metrics read and monitor always keep 21. An attempt waits for a slot
  only if one frees before its deadline; otherwise nothing is sent and it fails with
  `ErrReportBudgetExhausted`, which fails the whole read (503, fixed text). Only an attempt that is
  actually sent spends a slot: the client refreshes the token and builds the request FIRST and takes
  the slot immediately before the send, and `acquire` refuses a done context before every take
  (before the first and after each wait), so a failed refresh or a cancelled caller costs nothing.
  A pre-send dial failure (DNS, connection refused, no route — `isPreSendDialError`) is proven
  unsent, so the client hands its slot back (`ReportBudgets.reserve`'s release); any other send
  error may have reached Reddit and keeps its slot. The ledger is SHARED (#380): slots are rows in
  `reddit_report_slots`, counted and inserted under a per-account transaction advisory lock on
  the database's clock (`postgres.RedditReportLedger`), so the 45 and the 24 hold account-wide
  however many replicas run (production runs three). It fails closed: when Postgres cannot be
  asked the attempt is refused (`ErrReportBudgetUnavailable`) and the read fails whole (503), never
  sent unbudgeted. It is a sliding window of slots rather than a refilling token bucket, because a
  bucket of 45 refilled at 45 a minute admits up to 90 inside one 60 s window. See
  [Deployment](../kubernetes/deployment.md) for why the earlier render-time replica guard was
  wrong and must not return.
- **Identical concurrent reads share one upstream read** (`internal/dispatch/reddit_report_guard.go`):
  keyed by account, window, UTC day, the sorted campaign set and a variant — the audience read's
  dimension list in request order, `""` for the keyword read — single-flight with leader-context
  re-lead (as the X audience guard), and a successful result reused for 60 s. The variant keeps a
  placement read from being served a cached gender/country/community result, and one order from
  being served another's. Failures are never
  reused; the UTC day in the key means "today" is never served across midnight.
- **The account monitor's credential rule, bound account only** (#705): `credsSource.monitorResolver`,
  keyed on the one account the scope's campaigns record (`redditScopeRecordedAccounts`) — the
  project's own connection when it is configured for that account, otherwise the LF system row when
  THAT is, so campaigns created on the LF system account are readable by the project that owns them,
  as its Monitor tab already reads them (#615). The system credential reads only its own account;
  any other is `ErrNotFound` (404) before a client is built, unless the system row's stored account
  id fails `reddit.ValidateAccountID`: that is the stored-connection defect (`ErrConnectionNotUsable`
  + `ErrProviderConfigInvalid`, system-scoped), also before a client is built (#709). A scope that records two or more
  accounts gets the 409 below before any credential is looked up, so the answer does not depend on
  the campaigns' order or the connection's state; one that records a single account plus
  unrecorded campaigns resolves by that account and gets the 409 too; one that records no account
  at all resolves the project's own connection only (`resolveOwned`). The
  client reads only the resolved connection's `account_id`. Any campaign in
  scope whose recorded creation account differs is `ErrCampaignAccountMismatch` (409) for the whole
  read. A campaign that records NO creation account is refused too —
  `ErrCampaignProvenanceUnknown` joined with the mismatch (409, re-dispatch remedy); a scope with
  BOTH a foreign and an unrecorded campaign is `ErrCampaignProvenanceMixed` joined with both (409
  naming both remedies), never just the first fault found. Stricter than
  the Meta/X reads: Reddit ids are unique only within an account, so after the connection is
  re-pointed such a row could name another advertiser's campaign. A stored id that is not a valid
  Reddit campaign id is `ErrAudienceScopeInvalid` (409). All before Reddit is contacted.
- **Fail closed.** `identityjson.Check` on each raw response body before decoding (a repeated or
  case-folded key anywhere fails the read); a missing **or explicit `null`** counter is refused,
  never read as 0 (the campaign metrics read's `reportRow.validate`); a missing breakdown key, an
  out-of-charset value, a repeated value, a foreign row, a negative counter, clicks without
  impressions, overflow or an unfinished pagination walk fails the whole read — 503 with fixed
  text, no partial buckets, no upstream text.
- **An explicit `null` breakdown value is a bucket, not an error.** The spec types every breakdown
  value as nullable, so null is a documented answer — traffic Reddit did not attribute. It is
  returned with no `value`, so each dimension still totals its traffic. An ABSENT key is different
  (the report was not grouped by the breakdown) and fails the read.
- **Gated by `REDDIT_METRICS_ENABLED`**, default off, like the metrics read on the same operation:
  matched to the published schema, and its request shape confirmed by one live read (#167, see
  Verified live). Checked before the scope lookup, so a disabled read is 400 even for a project
  with no Reddit campaigns. `AudienceDimensionsEnabled` is the second gate, for the four added
  dimensions and for date (each on its own flag), asked at the same point.

## Layers

| Layer | Piece |
| --- | --- |
| Design | `design/connection.go` `get-reddit-ads-audience`; `design/brief.go` `RedditAdsAudience`, `RedditAdsAudienceBucket`, `redditAudienceWindowEnum` |
| Service | `internal/service/connection_reddit_audience.go` (`GetRedditAdsAudience`, window subset, `resolveRedditAudienceDimensions`, `classifyInsightsErrorFor`); `Orchestrator.ReadRedditAudienceInsights` + `RedditAudienceReader` in `orchestrator.go` |
| Dispatch | `internal/dispatch/reddit_audience.go` (`AudienceEnabled`, `AudienceDimensionsEnabled`, `ReadRedditAudienceInsights`, `redditScopeForAccount`) |
| Platform | `internal/platform/reddit/audience.go` (`GetAudienceInsights`, `audienceBreakdownsFor`, `dateValueErr`) on the shared broken-down reader `report_breakdown.go`, which the [keyword performance read](keyword-performance-reddit.md) also uses |
| Chart | `httproute.yaml` `(linkedin-ads|meta-ads|reddit-ads|twitter-ads)/audience` (the whole routed audience family; this read is the `reddit-ads` member); `ruleset.yaml` entry; `parity_test.go` rows |

## Verified live

One live read (#167, 23 Nov 2026), done in the dev cluster against the LF system account with
`cmd/verify-metrics` on campaign 2577406841688564185 over `last_30_days`, confirmed:

- the `breakdowns: [CAMPAIGN_ID, <DIM>]` request is accepted for GENDER, COUNTRY and COMMUNITY,
  and every row carries `campaign_id` (with the dimension alone, no row does);
- GENDER and COUNTRY rows sum exactly to the campaign total (505,751 impressions, 1,365 clicks);
  COMMUNITY rows sum to 775,204 impressions because the buckets overlap;
- the gender values seen were `Men`, `Women`, `Non-binary & custom` and `UNKNOWN`. Gender
  therefore has its own value check (`genderValueRE`: single inner spaces and `&` allowed, at most
  64 bytes), and the API's `value` pattern matches it. Country and community keep the strict
  `audienceValueRE`, and markup or control bytes still fail the read.

## Not verified

Still unknown: whether Reddit accepts PLACEMENT, REGION, DMA and INTEREST beside `CAMPAIGN_ID`
and which values it returns for them (hence `REDDIT_AUDIENCE_EXTRA_DIMENSIONS_ENABLED`); whether
it accepts DATE beside `CAMPAIGN_ID` and returns `date` exactly as `YYYY-MM-DD` (hence
`REDDIT_AUDIENCE_DATE_DIMENSION_ENABLED`; a timestamp form would fail every date read closed); whether it accepts AD_GROUP_ID and AD_ID beside `CAMPAIGN_ID` and returns the ids as strings (hence `REDDIT_AUDIENCE_AD_DIMENSIONS_ENABLED`); whether a breakdown value is ever actually `null` (none was seen), whether a
campaign with no delivery yields an empty `metrics` array or zero rows per value for a broken-down
report, and whether `ends_at` includes its final hour (the metrics read records the same caveat).
