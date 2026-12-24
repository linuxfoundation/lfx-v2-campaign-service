---
type: "Go Package"
title: "internal/platform/microsoft"
description: "Microsoft Advertising (Bing Ads) Campaign Management REST v13 client: OAuth2 refresh-token + developer-token auth, request layer with 429 retry and status-aware error classification incl. BatchErrors (MS-1), and PAUSED find-or-create Campaign->AdGroup->ResponsiveSearchAd creation over the POST /<Entity> + POST /<Entity>/QueryBy… transport, idempotent by case-insensitive-unique NAME for the campaign and ad group but by DESTINATION URL for the ad (ads have no stable name and v13 permits duplicate RSAs) (MS-2/MS-2.5), keyword targeting via the DEDICATED POST /Keywords resource plus an ad-group CpcBid, without which a created Search campaign has nothing to match a query against and can never serve (MS-4/LFXV2-3279), campaign-level GEO targeting that resolves ISO-2 codes to Microsoft LocationIds through the ingested, cached geographical-locations file and fails closed before any mutating call rather than creating an untargeted campaign that spends everywhere (LFXV2-3279), plus ad-account discovery against the SEPARATE Customer Management v13 service on a different host, the one call that is not account-scoped (LFXV2-3064), and campaign metrics through the asynchronous Reporting v13 service — submit/poll/download folded into one bounded call, default-OFF behind MICROSOFT_METRICS_ENABLED while the contract is unverified (LFXV2-3260), and a campaign DAILY-budget read+write (GetCampaignsByIds then UpdateCampaigns) that reports shared, experiment and budget-type facts for the dispatcher to refuse on before the one idempotent PUT (LFXV2-2665), and project-scoped keyword performance as a saved asynchronous KeywordPerformanceReportRequest — submit and single-poll check primitives whose scope is the project's own campaigns only, never AccountIds (LFXV2-2665), and an ad-group CpcBid write (UpdateAdGroups) made only after the same read shows the campaign's own EnhancedCpc or ManualCpc strategy (LFXV2-2665), and keyword levers on a live campaign — pause/remove via UpdateKeywords/DeleteKeywords behind a GetKeywordsByAdGroupId ownership read, and campaign-level negatives via AddNegativeKeywordsToEntities — reported per item, positionally, because neither is atomic (LFXV2-2665), and a campaign-level Image ad extension built from a stored creative asset — image validated against Microsoft's limits (76,800 bytes, 40x20..2592x2048, PNG/JPEG) before any request, an association read that skips the upload when the campaign already has one, then AddMedia, AddAdExtensions and SetAdExtensionsAssociations, each failure classified definite or UNCONFIRMED (LFXV2-2665), and optional ad-group flight dates (AdGroup.StartDate/EndDate as {Month,Day,Year}) validated like Meta's before any request and omitted entirely when not supplied."
resource: "internal/platform/microsoft"
tags:
  - platform-client
  - microsoft-ads
  - bing-ads
  - oauth2
  - go-package
timestamp: "2026-07-22T00:00:00Z"
---

# internal/platform/microsoft

Package microsoft provides a Go client for the Microsoft Advertising (Bing Ads)
Campaign Management API, backing the UI's Microsoft/Bing ad channel. It speaks the
**REST** transport directly (v13) rather than the legacy SOAP Campaign Management
service, so the client matches the meta/reddit/twitter/linkedin/googleads structure
and avoids a SOAP dependency. Credentials and account configuration are injected via
`NewClient`; the client never reads the process environment.

Naming note: the platform key surfaced to callers (`CampaignResult.Platform`, every
error prefix) is `microsoft-ads`, even though the live REST host is the legacy
`campaign.api.bingads.microsoft.com` domain — "Bing Ads" and "Microsoft Advertising"
are the same platform.

## Auth

Like Google Ads, Microsoft auth is richer than a single Bearer token. `Credentials`
carries the OAuth2 `client_id`/`client_secret` + `developer_token` + `refresh_token`;
`AccountConfig` carries the `account_id` (digits only, sent as `CustomerAccountId`)
and an optional `customer_id` (digits only, sent as `CustomerId` when set). Every
call sends the bearer access token and the `DeveloperToken` header, and — when set —
`CustomerId`.

`CustomerAccountId` is **not** universal, and neither is the account id itself.
Campaign Management calls are account-scoped and send it; **Customer Management**
calls (ad-account discovery) do not, and do not validate `account_id` either. An
empty header is a claim about an account, so it is omitted entirely rather than sent
blank. This is what makes discovery reachable from a connection that holds
credentials and no account id at all — the exact state discovery exists to resolve —
and it is why "one client, one ad account" describes the Campaign Management surface
rather than a construction invariant of `Client`. The refresh-token→access-token exchange runs against
the Microsoft identity platform (`login.microsoftonline.com/common/oauth2/v2.0/token`,
scope `https://ads.microsoft.com/msads.manage offline_access`) and is coalesced with a
single-flight leader/follower (the token mutex is never held across the network call,
and the refresh runs on a `WithoutCancel`-detached context so one caller's
cancellation can't tear down a shared refresh). The OAuth response body is never
echoed into errors (it can carry the `client_secret`/`refresh_token` back).

**`WithCallerScopedTokenRefresh()` opts one client out of that detach.** Detaching is right for a
client that OUTLIVES a request and is shared by many: one caller's cancellation must not tear down
a refresh the other waiters are parked on, and the token it produces is reused long after that
caller is gone. Neither reason holds for the client `internal/dispatch` builds for a single
connection probe and drops — nothing else will ever read its cache, so the detached refresh buys
nobody anything while it OUTRUNS its caller, running on `msAdsRequestTimeout`, which is longer than the bound
`ProbeConnection` puts on the whole probe. Cancel the probe and the goroutine, its socket and its
file descriptor stay alive to finish work whose result is already unreachable, per probe, on every
connection. With the option set, the leader's refresh stays derived from the calling context
instead. It is safe ONLY on a client no other caller shares; on a shared one it reintroduces
exactly the tear-down the single-flight exists to prevent. `token_refresh_scope_test.go` asserts
both directions — that the option cancels the in-flight token request and that the default does
not — because flipping the default would be as much a regression as the leak.

A resource-server **401 invalidates the cached access token**, on the STATUS LINE and before
the response body is read. Expiry alone is not enough: a revoked or rotated token keeps its
advertised `expires_in`, so the fast path would go on serving it long after the platform
started rejecting it. That only became reachable once the dispatcher began caching CLIENTS
across operations — a client rebuilt per operation started with an empty cache, so one
rejection cost one failure. Reading the body first would buy no accuracy (a 401 is a 401
whether or not its body arrives) and would hold the rejected token available to every
concurrent caller for the rest of the attempt timeout, so the unreadable and oversized arms
need no guard of their own.

Invalidation is **compare-and-clear**, not an unconditional clear: it takes the token the
rejected request actually presented and drops the cache only if it still holds that token.
With a shared client, request A can leave carrying `tok_1`, request B can refresh and cache
`tok_2`, and A's late 401 then names `tok_1` — clearing blindly would evict a token nothing
rejected and let a burst of late responses drive serial re-exchanges, defeating the
single-flight coalescing above. Matching makes it idempotent: the rejected token is dropped
exactly once, and every later 401 naming it is a no-op.

The cache is not the only place the rejected value lives, so a flight whose token MATCHES
the rejected one is blanked and unpublished as well — as selective as the cache clear, so a
flight carrying any other token still survives. Be precise about what that arm buys today:
on the CURRENT leader path it is NOT reachable. `accessTokenValue` sets `inflight.token`, retracts
`inflight` and closes `done` inside ONE unbroken critical section, so a published flight is
never observable holding a non-empty token — by the time the token is set, the flight is
already unpublished under the same lock hold. It is kept as defence-in-depth against that
critical section being split, not as live coverage.

**A refresh still on the network when the 401 lands (#180, fixed 2026-10-28).** That flight
carries no token yet, so the identity match above has nothing to compare. Instead the
presented token is recorded on the flight (`tokenRefresh.rejected`), and the leader checks it
in the SAME critical section that writes the cache, sets `inflight.token` and tears the
flight down; `fetchToken` returns the token and expiry and no longer writes the cache itself.
If the exchange comes back holding a rejected value (an authorization server may re-issue a
still-unexpired access token), it is neither cached nor handed to waiters: the flight
publishes a blank and every waiter re-leads one fresh exchange. The check is by identity, so a
late 401 naming some other token costs the flight nothing (ABA preserved). Before this, the
rejected value was re-cached with a fresh lifetime and a cached client re-presented it until
it expired. `token_flight_race_test.go` drives the real leader with the 401 rendezvoused
inside the token server's handler. The record is scoped to that one flight: a recovery
exchange that re-issues the same value is served, and the next 401 clears it again
(`TestRefresh_ReissuedRecoveryIsStillClearedByTheNext401`). Remembering rejections across
flights would turn a transient 401 into a refusal of a token the endpoint still issues.

For the poison arm, blanking without
unpublishing would recurse without bound (a waiter re-leads, finds the same poisoned flight,
and reads the blank again), and because invalidation can retract a flight early, the leader's
own teardown compares identity before clearing so a stale leader cannot erase a newer flight.

## Request layer

`doRequest` applies the repo's standard discipline: no-follow redirects (on a shallow
copy so a supplied client isn't mutated), bounded response reads (`maxResponseBytes`),
and the pre-send (`isPreSendDialError`) vs ambiguous (`transportError`) vs definite
(`apiError`, status-only `Error()`) classification. `account_id`/`customer_id` are
validated digits-only at the request choke point (a header-injection guard). The
access token is fetched INSIDE the retry loop so a long 429 backoff can't leave a
resumed retry using an expired token, and each attempt is wrapped in a per-call
`context.WithTimeout(msAdsRequestTimeout)` so a custom `WithHTTPClient` with
`Timeout==0` can't hang indefinitely.

A rate-limited (429) **idempotent** call is retried up to `retryMax` times with a
bounded backoff honoring `Retry-After`; retry eligibility is an explicit parameter
(not the HTTP method) so a mutating create (a POST) is NOT retried on 429 — the
throttled request may already have committed (double-create risk). A server-declared
`Retry-After` that exceeds `maxRetryWait` returns the `overCapRetryAfter` sentinel and
ABORTS rather than clamp-and-retry into a guaranteed second 429; the delta-seconds
form is compared in seconds BEFORE converting to a `time.Duration` (so a huge value
can't overflow the multiply and wrap to a short wait), and `parseNonNegativeInt`
rejects overflow before each multiply-add (a bare `n<0` check misses a wrap past zero).

A read failure or an oversized body is classified STATUS-AWARE (`statusAwareReadError`):
a 2xx (the mutation may have committed but the result is unreadable) is an ambiguous
`transportError`, while a known non-2xx keeps its status as an `apiError` so
definite-4xx and 429-retry classification survive; an oversized 429 still follows the
retry/over-cap path. `transportError` wraps its cause UNEXPORTED and renders it via
`safeCause` (a fixed URL-free vocabulary) so a `*url.Error`'s embedded request URL
can't leak into a persisted campaign step.

## Error-code parsing

Microsoft reports errors two ways: a non-2xx `ApiFaultDetail` body (top-level
`Code`/`ErrorCode` + nested `OperationErrors` for request-level faults and
`BatchErrors` for per-list-item faults), and — on a 200 with per-entity failures — a
`PartialErrors` array (see MS-2). `parseErrorCodes` extracts the machine-readable codes
from ALL of these (`Errors`/`OperationErrors`/`BatchErrors`/`PartialErrors`) into
`apiError.ErrorCodes` (from the FULL body before truncation), tolerating Microsoft's
string-or-number `Code` via `codeString`. Visiting `BatchErrors` matters because a
duplicate/field error on one item of a batch mutate lands there, not in
`OperationErrors`. Codes are length/count bounded; the raw body is never surfaced by
`apiError.Error()`.

## Campaign creation (MS-2)

`CreateCampaign` (in `campaign.go`) find-or-creates a PAUSED Search campaign. Two
Microsoft facts drive a contract that differs from the google-ads `:mutate` model:

**PartialErrors on 200.** `POST CampaignManagement/v13/Campaigns` returns HTTP 200 with
`{"CampaignIds":[<id-or-null>], "PartialErrors":[...]}` — a per-entity failure is a 200
with a null id slot + a PartialError, NOT a non-2xx status. `firstCampaignID` inspects
the body and distinguishes a DEFINITE rejection (null id + PartialError →
`errPartialFailure`, a clean failure, surfacing only the machine-readable codes) from a
MALFORMED 200 (no id, no PartialError → the campaign may exist → UNCONFIRMED).

**Names are case-insensitively UNIQUE.** Microsoft enforces that `Campaign.Name` is
unique among the account's active/paused campaigns, using a case-insensitive comparison
(a duplicate create is rejected with `CampaignServiceCannotCreateDuplicateCampaign`).
That uniqueness IS the idempotency key. `CreateCampaign` FIRST looks the deterministic
name up (`findCampaignByName` — a READ, idempotent, retried on 429) and REUSES the existing
campaign instead of creating a second; a stable `NameSuffix` makes that reliable. Reusing
the campaign does NOT return early — creation continues through the ad group and ad under
it (see MS-2.5 below), so the final `AlreadyExisted` reflects whether the WHOLE tree
(campaign, ad group, AND ad) pre-existed, not just the campaign. The lookup POSTs `Campaigns/QueryByAccountId` with the account id +
campaign type in the body (the v13 `GetCampaignsByAccountId` REST operation is a
POST-with-body, NOT a GET), and matches case-insensitively to mirror the service's own
comparison. If the create still loses a race and returns the duplicate-name PartialError,
`isDuplicateCampaignNameErr` surfaces it as already-exists (reconcile by name), not a
clean failure. `QueryByAccountId` returns the FULL campaign set for the type in one
response (not paged), so the single-shot lookup can't miss a match; the 8 MiB read cap is
the bound.

Ambiguity classification mirrors the sibling clients: an ambiguous transport/5xx/
mutating-429 create is UNCONFIRMED with a name-only partial for reconcile-by-name; a
definite 4xx (or a definite PartialError) is a clean failure. A lookup failure is a clean
`(nil, err)` abort ONLY when the CALLER's context is done — the gate is `ctx.Err() != nil`,
not `errors.Is(err, context.DeadlineExceeded)`. Because the client wraps each attempt in
its own `context.WithTimeout`, a per-attempt `DeadlineExceeded` can surface while the
caller's context is still live; that is a FAILED lookup (we can't confirm the campaign is
absent) and must be UNCONFIRMED with a name-only partial, NOT a clean "nothing created"
abort. An already-done context before any request is a clean abort.

The `AddCampaigns` operation REQUIRES a top-level `AccountId` in the request body (a
sibling to `Campaigns`, not only the `CustomerAccountId` header) — omitting it rejects
every create with `CampaignServiceInvalidAccountId`, so `createCampaignsRequest` carries
it. `Campaign.TimeZone` is SENT (defaulting to `defaultTimeZone` when the caller supplies
none): the v13 Campaign object marks the field deprecated but ALSO "Add: Required", a
genuine contradiction in Microsoft's docs — since a missing required field fails every
create while a redundant deprecated field is harmless, the client sends it.

**Budget** is `DailyBudget` — a plain decimal in the account currency, with NO micros
conversion (Google Ads uses micros; Microsoft does not). Input is validated up front:
budget finite (NaN/Inf rejected) and > 0 and <= `maxBudget`; BOTH Project and EventName
non-empty (on the SANITIZED value); the composed name (`LFX | Search Campaign | Project |
Event [year] | [Stage |] Suffix | Region`, `|`-and-control-char sanitized) is length-capped in
CHARACTERS, stage segment included. Since #731 `composeName` puts `CampaignInput.EditionYear` into
the Event segment when the event name names no year (`nameedition.EventName`) and appends
`nameregion.OfCodes(GeoTargets)` as the LAST segment, so no earlier segment moves; a name only those
two additions push past 128 characters keeps the pre-#731 shape (`preEditionName`). The find-first
checks `campaignLookupNames` in ONE QueryByAccountId read (`findCampaignByNames`, priority order):
the current name, the same name under every other region that fits 128 characters
(`nameregion.All` order; the region comes from the request's `geoTargets`, which a retry may
change; checked even when the current name fell back to the pre-#731 shape for length), then
`preEditionName`. A campaign found
under another name is reused under that name, so neither a create in flight across the deploy nor a
retry whose first country moved region is duplicated; the exact-set geo reconcile then holds a
reused campaign to the requested countries. Pinned by `TestComposeName_EditionAndRegion`,
`TestCampaignLookupNames`,
`TestComposeName_OverTheLimitKeepsTheEarlierShape`, `TestCreateCampaign_EarlierNameReused` and
`TestCreateCampaign_EarlierNameWithNoIDIsUnconfirmed`. `CampaignInput.StageToken` (ToFU / MoFU / BoFU, from the claimed campaign row's
funnel stage via the dispatcher — cs-1, migration `000054`) adds the stage segment only for a
labelled campaign; an unlabelled one composes the exact pre-stage name. The ad-group name never
carries it.
`toMSDate` renders Microsoft's `{Month,Day,Year}` date object, used by the ad-group flight
dates (below) and the report date ranges.

## Flight dates (ad group StartDate / EndDate)

Microsoft schedules delivery on the **ad group**, not the campaign: the v13 `AdGroup` has
optional `StartDate` and `EndDate`, each a Date object (`{Month,Day,Year}`, `msDate` — not an
ISO string); the `Campaign` object has none. `CampaignInput.StartDate`/`EndDate` (YYYY-MM-DD,
each independently optional) are checked in two halves (`flight.go`). `validateFlightDates`
checks the shape and order in the `CreateCampaign` prologue, BEFORE the first request.
`flight.checkNotPast` checks the clock just before a NEW campaign is created, after the
read-only name lookup — NOT when the lookup finds the campaign a previous attempt created: a
refusal there would return "nothing created" and release the claim on a campaign that exists,
so on a reuse the dates go to Microsoft with the ad group and its verdict comes back as an
ad-group rejection carrying the campaign. Either way a date wrong on its face fails with
nothing created. The rules mirror the Meta client's: `^\d{4}-\d{2}-\d{2}$` then a calendar parse (separate refusals for
format and value), start not before "today", end strictly after the start — or after today
when only an end is given, since Microsoft then starts the ad group today. "Today" is the one
departure from Meta: it is the calendar day at UTC-12 (`earliestZone`), with or without
`TimeZone`, so only a date already past in every zone is refused. Every refusal is a `PreflightRefusal` naming the caller value through
`domain.CallerValue`.

`findOrCreateAdGroup` sets the two `msAdGroup` fields (`omitempty` pointers), so a create
with no dates sends exactly the body it sent before: Microsoft then serves from today and
never ends. A REUSED ad group (found by name on a retry) keeps its existing schedule, like its
bid; the step "Warning: flight dates NOT applied to reused ad group …" says so. A created
one gets the step "Ad group flight dates set: start …, end …" and the successful result sets
`FlightApplied`, which is what the dispatcher keys the row's recorded dates on (exactly as
`BidApplied` gates the recorded bid); a partial never sets it. `flight_test.go` pins the
wire shape, the absent-date body, every refusal (with no request sent), the reuse warning, the
UTC-12 day, and that a `TimeZone` does not tighten it.

Why lenient: Microsoft interprets the dates in the campaign's time zone (`defaultTimeZone`,
Pacific, unless `TimeZone` is supplied), and the client does not map Microsoft's zone enum to
an offset. A pre-flight check must never refuse a date Microsoft would accept — an earlier
UTC+14 rule for an explicit zone did, refusing a US operator's own "today" for most of the day —
so the check takes the most lenient day there is and leaves the rest to Microsoft. The trade:
a start already past in the campaign's zone but not yet at UTC-12 (yesterday in Tokyo; for a
few hours each day, yesterday in Pacific) passes here and can be refused at AddAdGroups AFTER
the campaign exists, which surfaces as an ad-group rejection with the campaign in the partial
result. Microsoft's refusal of a past start has not been observed against the live API here.

## Ad group + ad creation (MS-2.5)

`CreateCampaign` completes the full Campaign → AdGroup → Ad hierarchy (`adgroup_ad.go`),
all PAUSED, so the result is a usable paused campaign rather than an empty shell —
mirroring the reddit/meta clients. After the campaign is created (or found), it
find-or-creates a PAUSED ad group then a PAUSED Responsive Search Ad. Every entity's create
and read follows the same v13 REST shape as campaigns: **creates are `POST /<Entity>` with
the PARENT ID in the body** (`POST /AdGroups` with `CampaignId`, `POST /Ads` with
`AdGroupId` — NOT in the URL); **reads are `POST /<Entity>/QueryBy…`**
(`AdGroups/QueryByCampaignId`, `Ads/QueryByAdGroupId`), not GETs. Each level uses the shared
`firstEntityID` classifier (a positive-integer id via `numberID` → success; a null id slot
with an ACTUAL PartialError, gated on `partialErrorsHaveAny` so a null-only placeholder
slice does not count → `errPartialFailure`; else a malformed 200 → the `errNoID` sentinel).
Both `errNoID` and the ambiguous-transport set are treated as UNCONFIRMED at the create call
sites (the entity MAY have been created — the ad-group/ad create has no idempotency key,
so a blind retry could duplicate); only a real PartialError is a clean rejection. Each
step returns a partial carrying the ids known so far (campaign id at the ad-group step;
campaign + ad-group at the ad step) so an ambiguous failure leaves the tree reconcilable.

**Ad type — Responsive Search Ad.** v13 does NOT support adding a `TextAd`/ExpandedTextAd
(every `TextAd` field is "Add: Not supported"; a standard-text-ad add fails with
`CampaignServiceAdTypeInvalid`). The currently-addable Search text ad is the
`ResponsiveSearchAd`: **3–15 unique headline assets** and **2–4 unique description assets**,
each a `TextAsset` wrapped in an `AssetLink`, plus a required `FinalUrls`. Asset length is
WIDTH-AWARE: normal copy allows 30 (headline) / 90 (description) final characters; Microsoft
documents a reduced 15 / 45 cap "for languages with double-width characters"
(CJK/Korean/Japanese/Chinese or emoji). v13 publishes no per-character weighted formula, so
the client conservatively applies the reduced 15 / 45 cap whenever ANY double-width character
is present — never emitting an over-length asset (which would fail the ad after its parents
were created), at the cost of truncating mixed copy slightly short of the theoretical maximum.
Each asset must also contain at least one word and no newline — this word check applies
to BOTH caller-supplied copy (`checkAdCopyList`) and auto-composed assets (`boundedUniqueCopy`
drops any candidate lacking a word, so a punctuation-only `EventName` never reaches AddAds).
The composed `FinalUrls` (registration URL + `utm_*`) is length-checked against Microsoft's
2,048-char limit up front, and its host is checked against the display-domain limit (67
normally; Microsoft reduces it to 33 "for languages with double-width characters", so a host
containing any wide char — e.g. a CJK IDN — is conservatively held to 33, matching the copy
caps). The RSA sets no `Path1`/`Path2`, so the whole display budget is the hostname; an
over-long host passes the 2,048-char check but is rejected only at AddAds. Its ad group is created with `AdGroupType` "SearchStandard" (the
"SearchDynamic" type takes only dynamic search ads) and a `Language` (the MS-2 campaign sets
no campaign-level languages, so the ad group must carry one). The AddAds body is polymorphic
(an array of the base `Ad`), so the responsive search ad DOES send `Type: "ResponsiveSearch"`
as the wire discriminator that selects the derived subtype ("Add: Read-only" on `Ad.Type`
bars CHANGING the type, not omitting the discriminator — without it the create is rejected).
`Ad.Status` defaults to *Active* on Add, so the ad sends `Status: Paused` explicitly
(otherwise it would be eligible to serve once a human enables the campaign).
`composeAdCopy` de-duplicates (case-insensitively), width-aware-truncates, and pads the
caller's `Headlines`/`Descriptions` up to the required minimum with deterministic
placeholders; `validateAdCopy` rejects an over-count, over-long (width-aware), duplicate,
word-less, or newline-containing caller entry up front. The AddAdGroups body also carries the
docs-required `ReturnInheritedBidStrategyTypes` (reserved; sent as `false`).

Ad-group idempotency is the (case-insensitively unique) ad-group name; ads have no stable
name (and v13 ALLOWS duplicate responsive search ads in an ad group), so ad idempotency is
keyed on the destination (`findAdByFinalURL` matches an existing ad whose `FinalUrls`
contains the composed URL). NOTE: `GetAdsByAdGroupId` (`Ads/QueryByAdGroupId`) marks
`AdTypes` REQUIRED (unlike `AdGroups/QueryByCampaignId`, which needs only `CampaignId`), so
the ad lookup sends `AdTypes: ["ResponsiveSearch"]` or the lookup is rejected before the
create is reached. The ad destination and ad copy are validated UP FRONT in
`CreateCampaign`, before the campaign create (`validateAdURL`: https/http, absolute, no
userinfo, well-formed query; `redactAdURL` for errors; `validateAdCopy` for the copy), so a
bad URL/copy fails cleanly `(nil, err)` without orphaning a PAUSED campaign or ad group. The
ad's `FinalUrls` is the registration URL with LFX `utm_*` params SET (`buildAdFinalURL`
preserves every other query param). Since #730 `utm_campaign` is the HubSpot UTM token
(`CampaignInput.HSToken`) when one is set, else the slug: the dispatcher passes the request's
top-level `hsToken`, else the brief's stored one. The token is appended after the encoded query
rather than set through `url.Values`, so an already-encoded token (`KubeCon%20EU%202027`) is
not escaped a second time; only bytes a query value cannot hold are escaped
(`hsTokenQueryValue`, which is `utm.HSTokenQueryValue`, shared with the other platforms since #734). Without a token the URL is byte for byte the one built before. Because
the URL is the ad's idempotency key, a retry whose earlier attempt created the ad under the
slug URL would miss it under the token URL, so `findAdByFinalURL` also checks the slug URL
(`earlierAdFinalURLs`) against the same response when the token URL matches nothing, and
reuses that ad as it is (its URL keeps the slug). `AlreadyExisted` is true only when the campaign, ad
group, AND ad ALL pre-existed (this run created nothing); creating any level makes it false.

## Keyword targeting + ad-group bid (MS-4)

MS-2.5 produced a tree that was structurally complete and **commercially inert**: a Search ad
group with zero keywords has nothing to match a query against, so enabling the campaign in the
Bing UI would spend nothing and serve nothing. `targeting.go` (LFXV2-3279) closes that gap.

**Keywords are their own resource, NOT AdGroupCriterions.** They are created with
`POST CampaignManagement/v13/Keywords` — the historical `AddKeywords` operation, still the v13
path. This is the one place where reasoning by analogy to the google-ads sibling
(`adGroupCriteria:mutate`) produces a create that fails every time: the `AdGroupCriterions`
endpoint does exist and is spelled "Criterions", but its `AdGroupCriterionType` enum has **no
`Keyword` member** (Age, Audience, … Webpage), so keywords cannot be routed through it.
`AdGroupId` is a **sibling** of the `Keywords` array (as `CampaignId` is for AddAdGroups and
`AdGroupId` for AddAds), not a field of the Keyword object, and a Keyword is **flat**
(`{Text, MatchType, Status}`) with no `Type` discriminator and no nested `Criterion` — unlike
the polymorphic Ad body. The response is `KeywordIds` + a **flat** `PartialErrors` array (the
`NestedPartialErrors` shape belongs to the criterion endpoints this client does not use).

**Match types are `Exact`/`Phrase`/`Broad`**, PascalCase — not the google-ads SCREAMING_CASE.
`canonicalMatchType` accepts either casing and emits Microsoft's, so a caller reusing a Google
Ads payload is not refused over spelling, while an UNRECOGNISED value is refused rather than
defaulted: defaulting a typo would silently broaden or narrow what a paid campaign matches.
`validateKeywords` caps text at **100 characters** (Google Ads caps the same field at 80),
rejects control runes and empty text, bounds the list at `maxKeywords` (60, matching the
sibling — a 20-cap was observed refusing the product's own AI brief generator, which emits
~38), and de-duplicates by (matchType, **case-folded** text) while SENDING the caller's
original casing. A bad entry is a HARD error, never a silent drop: unlike ad copy there is no
defensible placeholder for a keyword, since substituting one would put an invented search term
on a paid campaign in the caller's name.

**Keywords are created PAUSED** — a deliberate divergence from googleads/targeting.go, which
creates criteria ENABLED and argues the paused ancestors are gate enough. That argument makes
the keyword list the one part of the tree no human need ever review: it would start spending
the moment the campaign and ad group are enabled, which is the documented next step. The cost
of PAUSED is one bulk-enable on a list the operator should be reading anyway; the cost of
ENABLED is unreviewed spend. The status cascade enables them, so the service-driven path is not
made harder (see Status toggle).

**Bids.** `AdGroup.CpcBid` is a `Bid` object (`{"Amount": N}`) — a plain decimal in the ACCOUNT
currency, no micros. It is a POINTER and is **omitted when unset**, which is the load-bearing
detail: Microsoft documents that an ad group with no bid is "set to the minimum depending on
your account's currency", a documented, serve-capable floor, whereas an explicit `{"Amount":0}`
is a zero bid — a different and worse thing. The client therefore invents no default bid; the
currency-correct minimum beats any constant this client could hardcode across every account
currency. A REUSED ad group keeps its existing bid: silently re-bidding a group a previous run
or a human configured would change what a live campaign pays on an idempotent retry. NOTE for
future work: Microsoft has IGNORED bid strategies on ad groups and keywords since April 2021
("the request will be ignored without error"), so an `AdGroup.BiddingScheme` would be a silent
no-op — the bid strategy is the CAMPAIGN's (v13 defaults Search to `EnhancedCpcBiddingScheme`).

**A REUSED ad group IS re-keyworded**, and the reason is a documented Microsoft behaviour
rather than a preference. `AddKeywords` has **no idempotency key** and v13 exposes **no keyword
READ** (no `GetKeywordsByAdGroupId`, no list), so when the ad group is found by name the client
cannot enumerate what already hangs off it. An earlier revision treated that blindness as a
reason to SKIP the step, believing a re-post would create a SECOND COPY of every keyword and
double the bid on those terms. **That belief is false.** Microsoft rejects a keyword that
already exists on the ad group rather than duplicating it:

* `CampaignServiceDuplicateKeyword` (**1517**) — "An attempt was made to create a duplicate of
  a keyword that already exists."
* `CampaignServiceKeywordAndMatchTypeCombinationAlreadyExists` (**1542**) — "A keyword with the
  specified match type already exists."

Comparison is by **normalized** form, not literal text: case, whitespace, accents, number/date
formatting and punctuation are folded first, so `Car`, `car` and `car.` are one keyword. A
re-post therefore duplicates nothing — each already-present keyword returns a per-entity
`PartialError` on a 200 and each genuinely NEW one is created, which is exactly the reconcile
behaviour the skip approximated, enforced by Microsoft instead of guessed at locally. Both
codes are recognized under **either** spelling (symbolic enum or numeric `Code`) by
`isDuplicateKeywordPartial`, and a batch whose only rejections are duplicates is **not** an
error: it returns the ids of whatever was newly created, with a `steps` line saying the rest
already existed.

`isDuplicateKeywordPartial` requires **every** actual error to be a duplicate, not merely one
of them. A batch can mix a duplicate with a GENUINE rejection (editorial disapproval, bad bid,
over-length term); an ANY test would report that whole batch as success and tell the operator
the editorially-rejected keyword "already existed" — a keyword that does not exist upstream and
never will. A mixed batch therefore stays on the `errPartialFailure` path, where the created
ids are still carried out and the rejection is still surfaced.

The ALL test is only as good as the error set it can see. `boundedErrorItems` retains
`maxDecodedErrorItems` (16) entries per array to bound memory against an 8 MiB fault body,
while `AddKeywords` sends up to `maxKeywords` (60) and a reuse retry re-posts the whole batch —
so a typical brief returns one duplicate per keyword and the array is routinely truncated. A
rejection past the cap is discarded during decode, leaving the retained prefix reading as
wholly-duplicate.

Refusing whenever the array was `Truncated` closed that hole but refused the ordinary
converge-on-reuse case for any brief over 16 keywords, and no count can replace it:
`PartialErrors` is sparse, and a duplicate and a genuine rejection are each exactly one error.
The classification is therefore made **during decode**, where every element is visible before
the ones past the cap are dropped. `NonDuplicateKeywords` tallies the entries carrying an actual
error code that is not an already-exists keyword code, over the whole wire array; the call site
requires it to be zero. Presence is tested on the raw bytes, so an unparseable-but-present code
counts as a rejection rather than collapsing into the null-placeholder answer.

**Why the skip had to go.** "The ad group exists" and "its keywords exist" are DIFFERENT facts,
and they come apart on the FIRST run: if run 1 creates the ad group then fails before the
keywords land (an ad failure, an UNCONFIRMED keyword step, a 429), run 2 finds the group, skips,
and returns success with no keywords. The row persists empty `KeywordIDs` and
`MicrosoftDispatcher.ToggleStatus` then refuses ACTIVATE **forever** with
`ErrCampaignNotProvisioned` — a campaign no automated path can turn on, with no keyword read
available to repair it. Posting is both the safe direction and the terminating one.

**Knock-on:** when EVERY supplied keyword was already attached, `KeywordIDs` is still empty — a
duplicate entry returns a null id slot and v13 has no read to resolve it — so the ACTIVATE guard
refuses a campaign whose keywords do exist upstream. Deliberate: the ids needed to enable those
Paused keywords are precisely what the run could not learn, so activating would claim success
while every keyword stayed Paused. Reconciliation (LFXV2-2665) is what resolves that; the
keyword-less tree, which is the case that mattered, now provisions on its own.

**Ordering and classification.** The keyword step runs LAST, after the ad, because every
earlier step is its prerequisite and keywording an ad group whose ad might still fail would
leave paid criteria on an incomplete tree. Both the keyword list and the bid are validated **up
front in `CreateCampaign`**, before the campaign create, for the same reason the URL and ad copy
are: a bad value discovered at the last step would fail after a PAUSED campaign, ad group and ad
already exist. The create is **not retried on 429** — AddKeywords has no idempotency key, and while
Microsoft refuses an exact (normalized) duplicate, an automatic in-flight retry is still not
the place to rely on that: a 429 leaves the batch's outcome unknown, and the reuse path above
is the deliberate, observable place where a re-post is made. A
definite `PartialError` is a per-entity rejection, but NOT necessarily a total one: `AddKeywords`
is a batch with an index-aligned response, so `[701, null, 703]` with one `PartialError` means two
keywords were created. Those ids travel out WITH the error — they are what the status cascade
enables on ACTIVATE, and what stops a reconciliation double-creating the entries that succeeded —
and the message carries the count (`2 of 3 keywords were created`). Only an all-rejected batch is
a clean failure with nothing to reconcile. A short/null-slot id array with no `PartialError`, or
an unparseable 2xx, is UNCONFIRMED: the keywords may exist and a blind retry would duplicate them.

`CampaignResult.KeywordIDs` carries the ids, and on a successful create the count equals the
count SENT: input is capped at `maxKeywords`, the id array decodes through `boundedKeywordIDs`
(bounded by the same cap rather than by the 16-item error-array bound), and success requires one
usable id per keyword. The step text previously hedged to a "count PARSED" because that decode
bound made a valid response come back short — LFXV2-3279 closed that, so the count is now a
confirmed figure.

## Geo targeting (LFXV2-3279)

`geo.go` attaches CAMPAIGN-level location criteria, so a Bing campaign created by this service
serves where the brief asked rather than everywhere.

**The constraint held; its stated proof did not.** An earlier revision of this section argued
geo was impossible without an invented table, partly on the claim that the ISO country table in
Microsoft's Geographical Location Codes guide is "explicitly scoped to account business
addresses". Checked against the primary sources, that overstated it — the guide says "In some
contexts the API requires a country code string **e.g.**, for the business address of an
`AdvertiserAccount` object", an example rather than a scope limit. The two claims that *do*
hold are the ones that matter: `LocationCriterion.LocationId` is **Add: Required** and the only
Add-writable element (`DisplayName`, `LocationType` and `EnclosedLocationIds` are all
**Add: Read-only**, as is the inherited `Type`), and the locations file has **no ISO column** —
its version 2.0 columns are exactly `Location Id`, `Bing Display Name`, `Location Type`,
`Replaces`, `Status`, `AdWords Location Id`. No documented operation resolves a code or name to
a `LocationId`. So an ISO code is genuinely not a targetable value, and the file is genuinely
the only source of ids.

**Resolution is ISO-2 → country name → Location Id.** `isoCountryNames` (`geo_countries.go`)
transcribes Microsoft's own published Country Codes table, which yields a NAME; the name is
then matched against the `Bing Display Name` of the file's `Country` rows. Both halves come
from Microsoft, so **no `LocationId` is hardcoded in this repo** — the property the original
deferral correctly insisted on. A wrong name here fails CLOSED (it matches no row and
resolution refuses) rather than targeting the wrong country, which is why the fragile half is
the one delegated to the file.

**The file is ingested, cached and refreshable.** `POST /GeoLocationsFileUrl/Query` returns a
`FileUrl` plus `FileUrlExpiryTimeUtc`/`LastModifiedTimeUtc`; the URL is short-lived (Microsoft:
"set to expire 15 minutes… however, you should not depend on a fixed duration"), so it is
re-fetched on every refresh and never cached — only the PARSED map is, under `geoCacheTTL`
(24h) with a leader/follower single-flight that mirrors the token refresh, so concurrent callers
sharing a client trigger ONE multi-MiB download. Note the SCOPE: the cache lives on the Client, so
its reach is the lifetime of the client that owns it. As of LFXV2-3033 `MicrosoftDispatcher`
caches its clients, so one parsed map is reused ACROSS creates for the same connection until the
credential rotates or the entry is evicted — previously the dispatcher built a new client per
`Dispatch` and this coalesced only within a create. It is still not process-wide: separate
connections, and the same connection after a rotation, each re-fetch. The download is a plain GET that deliberately carries
**no** developer token or bearer: the URL is pre-signed storage on another host, and the size
cap is applied to the DECOMPRESSED stream so a compressed file cannot expand without bound.

**Parsing is by column NAME, and `Status` is enforced.** Microsoft warns that "New columns may
be added at any time, so your implementation must ignore unknown columns" and that row order is
not guaranteed, so a positional parser would eventually read the wrong column — the failure
mode that puts a wrong `LocationId` on a paid campaign. Rows whose `Status` is not `Active` are
DROPPED, because a `PendingDeprecation` location "is no longer used for targeting or
exclusions" and deprecated criteria cannot be added at all; admitting one would recreate the
untargeted-campaign harm through the front door.

**The wire contract differs from every other create here in two ways.** `CriterionType` must be
**`Targets`** — Microsoft: "To add, delete, or update target criterions i.e., age, day and
time, device, gender, **location**, location intent, and radius criterions, you must specify
the *CriterionType* value as *Targets*" (`Location` is a READ-path value). And the response
carries **`NestedPartialErrors`** — an array of `BatchErrorCollection`, each with its own
nested `BatchErrors` — **not** the flat `PartialErrors` every other create returns; a flat
decode would see zero errors and report a REJECTED criterion as success, i.e. an untargeted
campaign reported as targeted. Each entry is a `BiddableCampaignCriterion` whose nested
`Criterion` carries only `Type` + `LocationId`; `CriterionBid` is omitted (a bid multiplier is
a separate product decision). Microsoft auto-creates a `LocationIntentCriterion` with the
default `PeopleInOrSearchingForOrViewingPages` on the campaign's first criterion, so this
client sends none — inventing an intent option would silently change who sees the ads.

**FAIL CLOSED, before the first mutating call.** Codes are shape-checked offline in
`CreateCampaign`'s validation prologue, then RESOLVED to numeric ids **before** the campaign
create — not at attach time. That ordering is the whole safety property: criteria can only be
attached after the campaign exists, so resolving there would leave a campaign with NO location
criteria on failure, and Microsoft serves such a campaign EVERYWHERE. It is created PAUSED, but
a paused untargeted campaign is one click from global spend and the operator has no signal its
targeting went missing. Resolution is also all-or-nothing: one unresolvable code fails the
whole set rather than returning the ids that did resolve, since a campaign targeting a subset
of the requested countries still spends money on a shape nobody approved. A rejected attach is
likewise an error carrying the campaign id (for reconciliation), never a warning, and it stops
the ad-group cascade. An empty `GeoTargets` is still legal and still means "serve everywhere" —
that is the pre-existing behaviour, and the decision belongs to the caller.

**A REUSED campaign is RECONCILED, not blindly skipped and not blindly re-posted**, and the
asymmetry with keywords is what forces the read. `AddKeywords` may be re-posted to a reused ad
group because Microsoft actively REFUSES a duplicate keyword (`CampaignServiceDuplicateKeyword`
1517 / `CampaignServiceKeywordAndMatchTypeCombinationAlreadyExists` 1542), which turns a re-post
into a reconcile for free. `AddCampaignCriterions` publishes **no equivalent refusal** for a
location criterion, so a re-post would APPEND a second copy of every location — and the
dispatcher retries by design (`NameSuffix = brief.ID` composes the same name so the lookup
reuses the campaign), meaning every retry would widen the criterion list on a live paid campaign.

Skipping instead would be worse, and that was the earlier defect here. A campaign predating this
feature, or one whose previous attach was REJECTED, carries NO criteria; skipping would finish
the ad-group cascade and report SUCCESS for a campaign that serves everywhere — precisely the
harm the ticket exists to prevent, reintroduced through the reuse door. Neither guess is safe, so
the client READS: `POST /CampaignCriterions/QueryByIds` enumerates the campaign's existing
location criteria and only the genuinely missing ones are attached. A read FAILURE is propagated,
never treated as "no criteria" — "we could not check" must not collapse into the re-attach path.

Two wire details on that read differ from the add path. `CriterionType` is `Location`, not the
add side's `Targets` grouping ("The Targets value is not allowed for this operation"), and
`CampaignCriterionIds` is sent as **null** to mean "all of them" — the only way to enumerate
criteria whose ids this run never learned. The response's **outer** `Type` is decoded as well as
the nested criterion's: a `CampaignCriterion` is polymorphic, and only a
`BiddableCampaignCriterion` is a positive target. A `NegativeCampaignCriterion` carrying the same
`LocationId` is an EXCLUSION, so counting it would skip the attach and leave the campaign
excluding the country it was asked to serve. An absent or unrecognised wrapper type fails the
read closed rather than being guessed either way.

`CampaignResult.GeoCriterionIDs` therefore reports what THIS RUN attached, and an empty value on
a reused campaign means every requested target was ALREADY present — not that the campaign is
untargeted. The steps line distinguishes the two cases explicitly rather than leaving the absence
to be inferred.

**The refresh runs DETACHED.** Its result is shared by every concurrent waiter, so running it on
the leader's own context published one caller's cancellation to all of them — and since a geo
failure aborts the create before any mutating call, one client's timeout made unrelated campaign
creates refuse. The fetch now runs on a `context.WithoutCancel` goroutine under its own
`geoFetchTimeout`, publishing under a `defer` so a panic in the JSON/gzip/CSV path cannot leave
the single-flight slot occupied and wedge every later caller. The download also uses a shallow
COPY of the HTTP client with `Timeout: geoDownloadTimeout`: `http.Client.Timeout` covers the
body read and is not extended by a longer context, so the shared 30s client would otherwise have
capped a multi-MiB transfer regardless of the context deadline.

## Ad-account discovery

`ListAdAccounts` (`accounts.go`) enumerates every Microsoft Advertising account these
credentials can reach, so a connection that holds only credentials — or one being
re-pointed at a different account — can ask which accounts are available.

**A second service, on a second host.** Unlike every other call in this package,
discovery is not a Campaign Management call. It is
`POST clientcenter.api.bingads.microsoft.com/CustomerManagement/v13/AccountsInfo/Query`.
Microsoft splits its API by service across DIFFERENT hosts, so `msCustomerBaseURL` and
`WithCustomerBaseURL` sit alongside the campaign base rather than replacing it, and the
tests point the two at different servers — a call routed to the wrong service would
otherwise look correct. Reporting is a THIRD service again
(`reporting.api.bingads.microsoft.com`, reached via `msReportingBaseURL` /
`WithReportingBaseURL` / `doReportingRequest`) — see the metrics section below. It is
REST/JSON like the other two, NOT SOAP; what makes it different is that it is
ASYNCHRONOUS (submit, poll, then download a zipped CSV). The version segment is NOT a
second knob: `c.apiVersion` is a single field shared by all three hosts (Campaign Management,
Customer Management, and Reporting — initialised to the `v13` constant at construction),
because Microsoft versions all three services in lockstep — any version change applies to all.

**The request asks about the CREDENTIALS, not about an account.** `doCustomerRequest`
deliberately does NOT call `validateAccountIDs` and does NOT send `CustomerAccountId`
— it validates only `customer_id`, and only when one is set. Requiring a valid account
id would make discovery unreachable exactly when it is needed, which is the state it
exists to resolve. The header is OMITTED rather than sent empty: an empty
`CustomerAccountId` is still a claim about an account.

Which calls omit it is decided by the **operation's scope**, not by whether the connection
happens to hold an account — discovery omits it even when `AccountID` is set. That is not
a detail: discovery exists partly to RE-POINT a connection that already has an account, so
the configured-account case is half the traffic. A client that sent the header "whenever
there is one to send" would look reasonable, pass the empty-config assertion, and scope
every re-point to the account the user is trying to move away from, returning that account
and hiding the rest. `attempt` takes an explicit `accountScoped` flag rather than inferring
this; `TestListAdAccounts_OmitsTheAccountHeaderEvenWhenOneIsConfigured` pins the case, and
a separate test pins that the campaign path still sends its account header.

**"Every account" needs one query per customer.** `AccountsInfo/Query` is scoped to ONE
customer whichever way it is called: Microsoft documents it as returning the accounts
"accessible from the specified customer", and omitting `CustomerId` does not widen it —
"if not set, the user's credentials are used to determine **the** customer", still
singular. So a user who administers several customers used to get one customer's
accounts and no sign the rest existed. `ListAdAccounts` therefore runs
`discoveryCustomerIDs` first: `POST CustomerManagement/v13/User/Query` with `UserId`
omitted returns the authenticated user's `CustomerRoles`, one entry per customer the
credentials reach, and each id gets its own `AccountsInfo/Query`. A configured
`customer_id` short-circuits that — the operator scoped the connection deliberately, and
widening it back out would undo the scoping and pay for a `User/Query` it cannot use.

`OnlyParentAccounts=false` is **not** a substitute for the loop, and the distinction is
easy to lose: a linked account is one attached to the customer BEING QUERIED, which is a
different relationship from a second customer the same user administers. Only
`User/Query` names the latter. It is still sent false, because otherwise the picker
narrows to the accounts that customer owns outright.

Only the `CustomerRoles` field of the `User/Query` envelope is decoded. The `User` object
carries a password field, a secret answer and an authentication token, and none of them
are needed here — so a malformed body is reported without ever echoing it, and a test
pins that the marker text in the response never reaches the error string.

The union is deduplicated by account id (first occurrence wins): the same account is
reachable under more than one customer whenever it is linked, which is exactly what
`OnlyParentAccounts=false` asks for, and offering it twice makes a user wonder which
entry is real. One customer erroring fails the WHOLE call — a partial union is the
false-absence bug this loop exists to remove, and it is indistinguishable from a complete
one at the boundary. `CustomerRoles` absent, `null` or `[]` is likewise an error, not zero
accounts: Microsoft documents at minimum one entry, so none of those is the answer "these
credentials reach no customers", and an unusable role id fails for the same reason a bad
account id does.

The call is marked idempotent — it creates nothing, so retrying a 429 cannot
double-create, and without the retry a transient rate limit fails a user's first attempt
to connect an account.

**Two health axes, kept apart.** `AccountLifeCycleStatus` (Active, Draft, Inactive,
Pause, Pending, Suspended) and `PauseReason` answer different questions and can
disagree — Microsoft returns a pause reason alongside a status that is not itself
"Pause", so an account can read as bindable and still not spend. `Usable()` is an
ALLOW-LIST (status exactly "Active" AND no pause reason), so an absent or unrecognized
status reads as "not confirmed usable" rather than as healthy. `StatusLabel()` is empty
for Active and for anything this package does not recognize; an empty label is not a
claim that the account is fine. `PauseLabel()` renders an undocumented flag value
verbatim ("paused (unrecognized reason 9)") rather than flattening it to "paused" —
that raw value is the only detail distinguishing a Microsoft-side change from a bug
here. Draft, suspended and paused accounts are all RETURNED with their reason, not
filtered: this feeds a picker, and dropping a user's only account answers "your
credentials reach no ad accounts" about an account sitting right there.

**Fail, do not truncate.** The endpoint is unpaginated, so there is no cursor walk to
bound; the two remaining modes both fail the whole call. `{}` (no answer) must stay
distinguishable from `{"AccountsInfo": []}` (zero accounts) — collapsing them is the
false-absence shape that sends a user looking for a permissions problem that does not
exist. The DECODER already preserves that distinction on its own: `encoding/json` leaves
a field whose key is ABSENT untouched and SETS a present `null` to nil — two different
operations, agreeing here only because the envelope is declared fresh per response — while
a present `[]` decodes to a non-nil empty slice. `AccountsInfo` is a POINTER to a slice for a reason
that is about the next reader rather than the mechanism: a plain slice invites a
`len(x) == 0` check that silently merges the two cases, while a nil pointer must be
dereferenced and the compiler makes that choice explicit. Do not "simplify" it away
without replacing the nil guard. And an id that `numberID` rejects errors rather
than skipping the row, because a response shape that far from the documented one is not
the response we think it is.

**`numberID`, not `accountIDRE`, and the distinction generalises.** `accountIDRE`
(`^[0-9]+$`) is a **transport** check: is this string safe to put in a header. It
therefore admits `0` and a forty-digit number, neither of which can name a Microsoft
entity — ids there are positive `int64`s. Discovery is an **identity** check: the id *is*
the answer, and the account it names gets bound to a connection and spends money.
`numberID` (`campaign.go`) enforces positivity and signed-64-bit range on top of the digit
shape, which is why the create path already uses it on returned ids. Everything `numberID`
accepts `accountIDRE` accepts too, so reusing the stricter one keeps the original property
— a discovered account cannot fail at bind time — while closing the gap. **A validation
borrowed from a transport concern is not automatically the right one for an identity
claim; check which question it was written to answer.**

The same rule reaches the CONFIGURED customer id, which is the easier half to miss.
`doCustomerRequest` validates it, so it looks covered — but that check is the transport one
again, and `discoveryCustomerIDs` does not use the value as a header: it returns it as the
answer to "whose accounts are these", to be enumerated under and offered as a picker.
Trusting a configured id more than a discovered one is backwards. A discovered id arrived
seconds ago from the API; a configured one has been sitting in a connection record since
whenever it was written. `discoveryCustomerIDs` therefore runs `numberID` over it and fails
the call rather than querying under an id that cannot name a customer.

That refusal is now **sentineled and exported**. `ValidateCustomerID` applies exactly the
`numberID` rule (positive `int64`; an EMPTY id is not an error, because "no customer configured"
is a supported state), and a failure carries `ErrInvalidCustomerID`. Both exist because two
callers need the same answer and must not each write their own: this package, which cannot
enumerate under a malformed id, and `internal/dispatch`, which has to decide before sending
anything whether the connection is testable at all. Before the sentinel, the refusal was an
unsentineled error that neither probe predicate recognised, so `ProbeInconclusive`'s
unrecognised-error default answered `true` and the connection test reported an unreachable
platform for a connection whose stored `customer_id` makes dispatch impossible — an outage to
wait out in place of the one field on the row that can be corrected.

**`account_id` carries the same rule, and used not to.** Its Goa pattern was `^[0-9]+$` with
`MaxLength(64)` — the transport rule — so the API could persist `0`, or a 64-digit number, on an
ACTIVE connection, and the header guard then confirmed only that it was made of digits. Holding a
stored id to a weaker rule than the discovered ones `ListAdAccounts` already runs `numberID` over
is backwards in exactly the way the paragraph above describes. The design now declares
`^[1-9][0-9]{0,17}$` with `MaxLength(18)`, the same as `customer_id`. Eighteen rather than
nineteen: a `Pattern` cannot express the int64 RANGE, and at nineteen digits it admitted values
above `MaxInt64` that `numberID` refuses — the API storing an id on an ACTIVE connection that
every probe and dispatch then rejects. Eighteen is the widest length every value of which is a
valid int64, so the design's rule is now a SUBSET of the runtime's. What it gives up is 19-digit
ids at or below `MaxInt64`, a range no Microsoft account id (seven to nine digits) occupies.

`ValidateAccountID` and `ValidateCustomerID` stay regardless, because the pattern binds the HTTP
transport alone and a row written by bootstrap, by a migration, or before the pattern existed
never met it. `TestValidateMicrosoftAdsConnectionConfig_IDPatterns` now asserts the overflow is
refused at BOTH layers, and asserts the new deliberate mismatch — a 19-digit value BELOW
`MaxInt64`, which both runtime validators accept and the pattern does not — so nobody widens the
pattern back on the grounds that it rejects something the platform layer allows.

**Both rules run on both ids at the request boundary.** `validateAccountIDs` applies the raw
anchored `accountIDRE` AND the identity validator to `AccountID` and to a set `CustomerID`, and
`doCustomerRequest` carries the customer-id pair inline (it drops only the ACCOUNT half, because
discovery must run for a connection that has no account id yet). Neither rule subsumes the other:
the identity validators `TrimSpace` before parsing while the headers are set from the RAW stored
value, so `"\n123"` is an id only the anchored regexp catches; and the regexp bounds charset
alone, so `0`, `007` and an above-`MaxInt64` value are ids only the validators catch.

Adding the exported function was not by itself enough for the probe, and the reason is worth
recording: `MicrosoftDispatcher.ProbeConnection` builds its discovery client with `CustomerID`
only, so `Client.validateAccountIDs` — the dispatch-path caller of `ValidateAccountID` — never
runs on that path. The probe therefore has to call it directly, and does, immediately after
`subject.accountID` is set and before the `customer_id` check or any upstream call. Without it a
stored `0` bought an enumeration it could not benefit from, and a transient 5xx on that
enumeration classified inconclusive and blamed an unreachable platform for a connection every
campaign request deterministically rejects.
`TestMicrosoftProbe_UnusableStoredAccountIDIsRefusedBeforeTheCall` asserts the not-attempted
marker AND that nothing was sent, against an upstream that would otherwise answer 503.

`Id` is decoded as a `json.Number`, not through `any`: Microsoft types
it as a `long`, and float64 silently loses precision above 2^53, producing a WRONG
account id that still looks like one (a test pins 2^53+1 round-tripping exactly).

## Scope

MS-1 is the scaffold (auth + request layer + error classification). MS-2 adds PAUSED
find-or-create campaign creation (`campaign.go`); MS-2.5 completes the ad group + ad
(`adgroup_ad.go`). MS-3 registers `microsoft-ads` and wires the stored
`connection-microsoft-ads` credential into the orchestrator dispatcher
(`internal/dispatch/microsoft.go`). MS-4 (LFXV2-3279) attaches KEYWORDS and an ad-group
CpcBid (`targeting.go`), which is what makes a created campaign able to serve at all. The
**status toggle** (LFXV2-2810) adds `UpdateCampaignAndChildrenStatus` on top: a cascade whose
ordering, child-id guard and outcome classification are described under Status toggle below. **Ad-account discovery**
(LFXV2-3064) adds `ListAdAccounts` against the separate Customer Management service, the
one call in this package that is NOT account-scoped. The **budget write** (LFXV2-2665) adds
`GetCampaignBudget` + `UpdateCampaignDailyBudget` (`budget.go`), described under Campaign budget
below.

## Dispatch adapter (internal/dispatch)

The `internal/dispatch` microsoft adapter (see [internal/dispatch](internal-dispatch.md))
interprets an OAuth2 app (clientId/secret) + a developer token + refreshToken;
AccountConfig comes from the connection's AccountID (the DIGITS-ONLY
`CustomerAccountId`, trimmed) plus an optional `customer_id` (the manager/`CustomerId`
header). The client builds the full Campaign → AdGroup → Ad hierarchy (all PAUSED) — so
the adapter's ad config is `microsoftConfig.budget` (the DAILY budget, in the ACCOUNT's
currency, no FX), an optional `timeZone`, the `keywords` the ad group needs in order to serve
at all, and an optional `cpcBid`. **`ToggleStatus` refuses to ACTIVATE a campaign whose
`keywordIds` are empty**, with `ErrCampaignNotProvisioned` (a 409) raised locally without
calling Microsoft — a Search campaign with no keywords cannot deliver, so enabling it would
report success for something that serves nothing. PAUSE requires no keywords: refusing it
would strand a campaign an operator is trying to stop. `NameSuffix = brief.ID` gives
deterministic retry-safe names (Microsoft enforces case-insensitive campaign-name
uniqueness, so a retry composes the SAME name and cleanly REUSES the existing campaign
rather than duplicating it — though `AlreadyExisted` stays false unless the ad group and
ad also both pre-existed). A non-nil result accompanied
by an error is a separate UNCONFIRMED partial (claim retained); (nil, err) means nothing
was created (claim released).

The persisted `config_snapshot` is a copy built by `microsoftSnapshotConfig`: the config
has no URL field of its own — the ad's `FinalUrls` is the brief's registration URL plus the
client's `utm_*` params and never enters the struct — and the one field reduced is `timeZone`,
which the client forwards verbatim without validating it against the enum, so it goes through
`sanitizeSnapshotText`, and so does every `keywords[].text`: a keyword is caller text, and a
link's path can carry a token as readily as its query, so the snapshot is a redacted record
(`k8s.io/docs tutorial` is stored as `k8s.io tutorial`), while what Microsoft receives is not
snapshot-redacted (only the client's own trim / match-type / de-duplication validation applies).
The snapshot redaction never reaches the values sent to Microsoft, which differ from the caller's
only by that validation. `CampaignResult` (the persisted `result`) carries
no caller URL: names, ids, `Steps` (none of which interpolate a URL) and the service-composed
`microsoftAdsUrl` deep link, whose `?aid=` is the account id.

It has a creation dispatcher; its status-TOGGLE capability is described next.

## Status toggle

`UpdateCampaignAndChildrenStatus` cascades a status across campaign → ad group → ad → keywords,
ordered by DIRECTION, like reddit's. **Keywords are in the cascade because MS-4 creates them
PAUSED**: an activate that skipped them would enable the campaign, ad group and ad while every
keyword stayed Paused, so the campaign would serve nothing while reporting Active — precisely
the lie the cascade exists to prevent. An EMPTY keyword-id slice skips the PUT rather than
sending an empty one, and every id is validated BEFORE any mutation (a bad id found mid-cascade
would fail after the campaign and ad group had already flipped, turning a rejectable input
error into a partial cascade). Keywords are addressed THROUGH their ad group, so ids supplied
without one are refused, exactly as an orphan ad is.

- **PAUSE gates the parent FIRST** so delivery stops immediately, even if a child call then fails.
  A failure after the campaign flipped is a PARTIAL apply, reported as `Unconfirmed` rather than a
  plain error, because the parent change did land and a blind retry would misread the state.
- **ACTIVATE sends AdGroups, then Ads, then Keywords, then Campaigns last** (descendants before the parent gate) —
  NOT a strict leaf-to-root walk: Ads is deeper than AdGroups in the tree, yet AdGroups PUTs first.
  The campaign is only un-gated once its children are already serving; the reverse would briefly
  serve nothing under a live campaign.
- **On ACTIVATE, keyword ids are narrowed to the LIVE ones first** (LFXV2-2665, dispatcher side).
  Keyword REMOVE deletes keywords without touching the row, so the recorded `keywordIds` can name
  a deleted keyword, which UpdateKeywords would reject. `ToggleStatus` reads `GetAdGroupKeywords`
  for EVERY ad group (the first and each further one) BEFORE ANY status write, all under ONE
  shared budget (`microsoftActivateReadContext`: `microsoftActivateKeywordReadBudget`, 10s of the
  toggle's 45s, capped at half the caller's remaining deadline), so however many groups there
  are the reads cannot leave the PUTs without time. It passes only ids still present and not
  `Deleted`; a failed or timed-out read refuses DEFINITELY (nothing changed yet) and an emptied
  set is `ErrCampaignNotProvisioned`.
- **PAUSE never reads** — stopping delivery must not wait on, or be starved by, a read (an earlier
  revision read on pause too and could exhaust the toggle deadline before the gate was sent). The
  recorded ids are sent as they are; the gate flips FIRST, and a failure at the trailing KEYWORD
  stage after the gate, ad group and ad were confirmed Paused is marked
  (`IsPausedBeforeKeywordStage`) and reported by the dispatcher as a successful pause with a
  warning — Microsoft confirmed nothing under the gate can serve. A failure at the gate, ad group
  or ad stage is reported exactly as before. **⚠️ Known limitation (documented, not
  fixed — see [internal/dispatch](internal-dispatch.md), "Microsoft keyword levers"): ACTIVATE
  re-enables a keyword an operator PAUSED through keyword-actions — nothing records that pause.**
- **Unknown children are SKIPPED, not guessed**, with direction-dependent rules. An ad can only be
  addressed when its parent ad-group id is also known. **ACTIVATE requires both child ids** — if
  either `adGroupId` or `adId` is missing, it is refused locally with `ErrCampaignNotProvisioned`
  before any upstream call, since a missing child would stay paused while the row claimed "active".
  **PAUSE only refuses the orphan-ad case** (an `adId` with no `adGroupId`): the Ads PUT is scoped
  by `AdGroupId`, so the ad cannot be addressed; sending the campaign anyway would report success
  while the ad kept serving. **PAUSE with a missing `adGroupId` also skips the ad group**: only the
  campaign PUT runs — no ad group PUT is sent. In both directions, a persisted value is refused
  rather than sent empty (which would address a different entity entirely). An ad group with no ad
  is the one asymmetric shape that IS allowed: it is addressable via its `CampaignId`.
- **Each child PUT is scoped to its OWN parent** — the ad group to the campaign, the ad to the AD
  GROUP. Passing the campaign id as `AdGroupId` would silently toggle the wrong thing.
- **The campaign must belong to the account the connection resolves to** (LFXV2-3260). Campaign
  ids are unique only within an ad account, so after `UpdateMicrosoftAds` re-points a project's
  connection the stored id can address an unrelated campaign in the NEW account — pausing or
  activating something this project does not own. The dispatcher's `verifyMicrosoftAccountMatch`
  refuses that with `domain.ErrCampaignAccountMismatch` (409) above BOTH branches, before any
  credential resolution or upstream call, and the same helper guards `ReadMetrics`. The account
  the campaign was created under is carried by `CampaignResult.AccountID` (`accountId` in the
  persisted blob), which `namePartial` stamps on every result path — success and partial alike —
  from `c.account.AccountID`. A row recording no account is treated as "unknown, proceed", so
  campaigns created before the field existed still toggle; the `microsoftAdsUrl`'s `aid=`
  parameter is read as a fallback before concluding a row is unrecorded.

Two further details belong to this layer specifically:

- **The status PUT is IDEMPOTENT, so a 429 IS retried.** Re-applying `Active`/`Paused` converges on
  the same state and cannot double-commit a paid resource, unlike the creates — which is exactly why
  retry eligibility is an explicit parameter here rather than derived from the HTTP method. Passing
  it as non-idempotent turned routine throttling into an `Unconfirmed` toggle the dispatcher then had
  to verify before retrying. Matches the sibling reddit status setter.
- **A DECODABLE success body is not an ANSWERED one.** `{"PartialErrors": null}` is Microsoft
  affirming no entity failed; `{}` or a top-level `null` never spoke to the question, yet both
  unmarshal cleanly and leave the field zero. `updateStatusResponse` therefore tracks the field's
  PRESENCE separately and reports absence as unconfirmed — otherwise a proxy error page that happens
  to parse would let the service persist a status Microsoft never confirmed. The valid empty forms
  (`null`, `[]`) are still accepted.

## Campaign budget read + write (LFXV2-2665)

`budget.go` serves `MicrosoftDispatcher.WriteBudget` (see [internal/dispatch](internal-dispatch.md),
"Microsoft — FIELDS ON THE CAMPAIGN"). The client reports facts; the dispatcher decides refusals.

- **Read: `GetCampaignBudget(ctx, campaignID) (*CampaignBudget, error)`** — GetCampaignsByIds as
  `POST CampaignManagement/v13/Campaigns/QueryByIds`, body
  `{"AccountId":…,"CampaignIds":[<id>],"CampaignType":"Search"}` (CampaignType sent explicitly
  rather than relying on the documented Search default). Idempotent, so a 429 is retried; every
  failure is DEFINITE. It reports `SharedBudgetID` (a `BudgetId` > 0; `null`/absent/`0` are
  Microsoft's documented "own budget" forms), `BudgetIDUnreadable` (present but neither — never
  read as "not shared"), the reported `BudgetType` (`""` when unreported) and `ExperimentID`.
  `(nil, nil)` ONLY for `CampaignServiceInvalidCampaignId` (1100), as a 200 PartialError or a 4xx
  fault. An omitted `Campaigns`, an unexplained null slot, any other PartialError, or a slot whose
  `Id` is not the one requested is an error: a guard reasoning about a campaign it did not read is
  a guard in name only.
- **Write: `UpdateCampaignDailyBudget(ctx, campaignID, amount, budgetType) error`** —
  UpdateCampaigns as `PUT CampaignManagement/v13/Campaigns`, body
  `{"AccountId":…,"Campaigns":[{"Id":…,"BudgetType":…,"DailyBudget":…}]}`. Only Id plus the two
  budget fields are sent ("If no value is set for the update, this setting is not changed").
  `budgetType` must be `DailyBudgetStandard` — the only daily type a Search campaign can have,
  since Microsoft's BudgetLimitType reference documents `DailyBudgetAccelerated` as available only
  to Audience campaigns — and is the one the read reported, so the PUT changes the amount and
  nothing else. Any other value is refused before a request is made. `BudgetTypeDailyAccelerated`
  stays named so the dispatcher can recognize, and refuse, a Search campaign reporting it. The amount is validated by `ValidateDailyBudget` (finite,
  > 0, ≤ `maxBudget` — the create path's bounds) and sent UNROUNDED: this client does not know
  the account currency, so rounding to an assumed two decimals would change a JPY amount; Microsoft's
  own validation decides the smallest settable amount. Its over-maximum refusal names the amount
  and the maximum through the same plain-decimal `formatBudgetAmount` as the mutate's refusals —
  never `%.2f`, which would state a rounded figure for an amount that is never rounded.
- **The PUT goes through `putUpdate`** — the body of `putStatus`, extracted so the status toggle
  and the budget write share ONE reading of the UpdateCampaigns envelope (unanswered
  `PartialErrors` → unconfirmed; `[null]`/`[{}]` → unconfirmed; a coded PartialError → a definite
  `*partialUpdateError`). `putStatus`'s error texts are unchanged and pinned by a test.
- **A RETRIED PUT never reports a definite refusal.** The loop (`doCounted`) retries ONLY a 429
  (including a 429 whose body was unreadable or oversized) — never a 5xx, 3xx, timeout or transport
  failure, which are returned on the attempt that produced them. But a mutating 429 is itself
  ambiguous under this package's contract (`createOutcomeAmbiguous`), so a definite 4xx,
  PartialError, pre-send failure or token failure on a LATER attempt answers that attempt alone
  and cannot confirm the earlier one changed nothing. `putUpdate` therefore calls
  `doRequestCounted`, which also returns how many attempts were retried. After a retried 429
  every failure is unconfirmed: only errors not already unconfirmed are wrapped in
  `retriedUnconfirmedError` (`Unconfirmed()` true, the final refusal still reachable through
  `Unwrap`); one already unconfirmed (an exhausted 429, a 5xx, a transport failure) is returned
  as it is. Idempotence makes a retry converge when it eventually succeeds — 429-then-success
  still returns nil — but it does not make a later refusal speak for prior attempts. This covers
  the status toggle too, since it shares `putUpdate`.
- **Classification of a failed write:** `IsOutcomeUnconfirmed` first (5xx, transport, mutating
  redirect, exhausted 429, unanswered body, or ANY failure after a retried 429). Then, from a
  PartialError OR a definite 4xx's codes:
  `CampaignServiceCannotUpdateSharedBudget` (1159) → `ErrSharedBudget`;
  `CampaignServiceInvalidDailyBudget` (1106) or
  `CampaignServiceCampaignBudgetAmountIsLessThanSpendAmount` (1123) → an `ErrBudgetAmountInvalid`
  whose client-safe sentence `BudgetAmountReason` returns. That sentence renders the amount as a
  plain decimal (`strconv.FormatFloat(amount, 'f', -1, 64)`), never `%g`'s exponent form —
  seven-figure daily budgets are ordinary in JPY, KRW, IDR and VND, and `1.5e+06` is not a figure
  to hand a caller. Both are DEFINITE refusals of a PUT that was sent: Microsoft confirmed nothing
  was applied, which is what lets the dispatcher map them to the "platform unchanged"
  `ErrBudgetShared` / `ErrBudgetAmountRejected`. Anything else is returned as the definite failure
  it is.

The endpoint names, field names and error codes come from Microsoft's published v13 reference
(GetCampaignsByIds, UpdateCampaigns, the Campaign object, the operation error-code list). The
numeric `Code` matched beside each symbolic name (1100, 1106, 1123, 1159) was checked against
that error-code list on 2026-10-05 and is cited in `budget.go`; a wrong number would misclassify
a refusal (1100 as "deleted upstream", 1159 as the shared-budget 409). None has been exercised against a live Microsoft Advertising account; the transport (PUT `Campaigns`,
the `PartialErrors` envelope) is the one the status toggle already uses.

## Keyword levers on a live campaign (LFXV2-2665)

`keyword_levers.go` serves `MicrosoftDispatcher.ApplyKeywordActions` and
`MicrosoftDispatcher.AddNegativeKeywords` (see [internal/dispatch](internal-dispatch.md),
"Microsoft keyword levers"). Endpoints, all Campaign Management v13 REST on the usual host and
request layer, checked against Microsoft's reference on 2026-10-05:

| Operation | Wire | Reference |
|---|---|---|
| GetKeywordsByAdGroupId | `POST Keywords/QueryByAdGroupId` `{AdGroupId}` | learn.microsoft.com/en-us/advertising/campaign-management-service/getkeywordsbyadgroupid |
| UpdateKeywords | `PUT Keywords` `{AdGroupId, Keywords:[{Id, Status:"Paused"}]}` (≤1,000) | …/updatekeywords, …/keyword |
| DeleteKeywords | `DELETE Keywords` `{AdGroupId, KeywordIds}` (≤1,000) | …/deletekeywords |
| AddNegativeKeywordsToEntities | `POST EntityNegativeKeywords` `{EntityNegativeKeywords:[{EntityId, EntityType:"Campaign", NegativeKeywords:[{MatchType, Text}]}]}` (one entity per call) | …/addnegativekeywordstoentities, …/entitynegativekeyword, …/negativekeyword |

- **NOT ATOMIC, so reported per item.** Microsoft answers each batch 200 with `PartialErrors`
  (keywords) or `NestedPartialErrors[].BatchErrors` (negatives) naming, by `Index`, the items it
  did NOT apply; every other item in the call DID apply. Outcomes are therefore positional
  (`APPLIED` / `ALREADY_PRESENT` / `FAILED` / `UNCONFIRMED`) and the error return is reserved for
  "no call was answered per item". Errors are decoded by a dedicated `indexedErrors` (bounded at
  4× the request cap, truncation recorded) because `boundedErrorItems` keeps no `Index` and
  retains only 16 entries. An error with a null/absent/out-of-range `Index`, or a truncated
  array, makes every UN-named item `UNCONFIRMED` — an error that could be any item's means no
  un-named item can be called applied. `Index` is a pointer so "absent" is never read as item 0.
- **PAUSE first, then REMOVE**, as two calls: the reversible half lands first. The DELETE is
  sent only when the PAUSE call was answered item by item and the caller's context is still live;
  after a whole-call PAUSE failure (definite OR unconfirmed) its items are `FAILED` with
  `error_code` `NOT_SENT` (definitely not applied), so a failure never leaves only the
  irreversible half applied. One call answered and the other ambiguous yields a 200
  with the second call's items `UNCONFIRMED` — never a whole-request error hiding the pauses
  that did land.
- **Update/Delete are IDEMPOTENT (429 retried); a refusal after a retry is UNCONFIRMED** — the
  `putUpdate` rule (PR #255): a whole-call refusal becomes `retriedUnconfirmedError`, and a
  per-item `FAILED` becomes `UNCONFIRMED`, because the earlier rate-limited attempt may have
  applied it. A 200 that omits `PartialErrors` or will not decode is UNCONFIRMED, and so is a
  NON-empty `PartialErrors` naming no rejection (`[null]`, `[{}]`): it is not the `[]`/null that
  affirms none, and read leniently it would report every item APPLIED — the same fail-closed
  answer `UpdateCampaignStatus` gives that shape.
- **The negative add is NOT retried on 429** (`idempotent=false`, the create rule): a 429, 5xx,
  transport failure or unreadable 200 is UNCONFIRMED. Per item: an id → `APPLIED` (with
  `NegativeKeywordID`); an already-exists as the item's ONLY error → `ALREADY_PRESENT` (the
  requested state holds) — matched strictly: a present symbolic `ErrorCode` must be
  `CampaignServiceNegativeKeywordAlreadyExists`, and the numeric `4335` counts only when
  `ErrorCode` is absent; any other attributed error → `FAILED`; neither → `UNCONFIRMED`. An
  ENTITY-level error on the collection (the campaign itself refused) is a DEFINITE whole-call
  failure (`negativeKeywordEntityError`) ONLY when no id came back at all: a zero or empty
  collection `Code` is absent (the field is a non-nullable int), and an entity code alongside a real
  id falls through to per-item attribution rather than discarding ids for negatives that exist. 4335 was confirmed
  from the operation-error-codes reference via search on 2026-10-05; the full table page did not
  render past code 2946 in the fetch tool, so the number is the least-verified constant here.
- **Validation before any request.** `ValidateKeywordActions` mirrors the google-ads rules
  (canonical positive int64 ids, PAUSE/REMOVE, ≤60, no keyword twice). `ValidateNegativeKeywords`:
  1–60; text trimmed, whitespace collapsed, ≤100 runes (Microsoft's NegativeKeyword.Text limit);
  letters, marks, digits, spaces and `& ' - .` only, no two punctuation characters adjacent
  (Microsoft's text policy: about.ads.microsoft.com/en-us/policies/text-guidelines); match type
  `Exact`/`Phrase` in any casing (Broad is not a negative match type upstream and is refused, not
  mapped); the same (match type, case-folded text) twice is REFUSED, not de-duplicated, because
  de-duplication would shift every later positional result.
- **`GetAdGroupKeywords` refuses a body without `Keywords`, or with `"Keywords": null`** —
  Microsoft documents an empty array for an empty ad group, so absence (or null) is an
  unanswered read, not "no keywords"; only `[]` confirms emptiness. Entries carry `Id`
  and `Status`; `IsDeleted()` reads `Status == "Deleted"`. The RAW body goes through
  `identityjson.Check` before any decode — the campaign lookup and settings reads' guard — so a
  duplicated `Keywords`, `Id` or `Status` (case-folded included), malformed UTF-8 or an unpaired
  surrogate escape is a definite read failure, and `ApplyKeywordActions` sends no mutation on a
  last-wins reading of the ownership read.

None of the four has been exercised against a live Microsoft Advertising account; the transport
and the 200-with-PartialErrors envelope are the ones the status toggle and creates already use.

**Negative-keyword add: what the dispatcher adds, and the tests that pin it.** The dispatcher
(`MicrosoftDispatcher.AddNegativeKeywords`, [internal/dispatch](internal-dispatch.md), "Reddit, X
and Microsoft negative-keyword adapters") validates with `ValidateNegativeKeywords`, refuses a
non-empty `revision`, takes the campaign id from the row only, and fails closed on provenance
before the account check. It makes no read before the add, so duplicates against the campaign are
caught only by Microsoft's 4335 (`ALREADY_PRESENT`). There is no last-keyword guard: a negative
only narrows delivery. `AddCampaignNegativeKeywords` also re-runs `ValidateNegativeKeywords`
itself and refuses a non-numeric campaign id before any request. On main the add's 200 body is
decoded with `encoding/json` and no `identityjson` check. Tests in `keyword_levers_test.go`:
`TestValidateNegativeKeywords_Bounds`, `TestAddCampaignNegativeKeywords_RequestShapeAndOutcomes`,
`_AlreadyExistsWithAnotherErrorIsFailed`, `_EntityErrorIsDefinite`, `_AmbiguityIsUnconfirmed`,
`_InvalidInputSendsNothing`, `_ZeroCollectionCodeIsAbsent`, `_EntityCodeWithAnIDFallsThrough` and
`_AlreadyExistsIsMatchedStrictly`. The dispatcher's are in `internal/dispatch/microsoft_keywords_test.go`.

**Also at create (#563).** `AddCampaignNegativeKeywords` is also called by the create path,
right after a confirmed `CreateCampaign`, for `microsoftConfig.negativeKeywords` (see
[internal/dispatch](internal-dispatch.md), "Microsoft negative keywords at create"). The
dispatcher records its positional outcomes on `CampaignResult.NegativeKeywords`, which is why
`NegativeKeywordOutcome` carries camelCase JSON tags (`text`, `matchType`, `outcome`,
`negativeKeywordId`, `errorCode`). `CreateCampaign` itself never sets the field.

## Ad-group max CPC bid read + write (LFXV2-2665)

`bid.go` backs `MicrosoftDispatcher.WriteBid`. The bid lives on the AD GROUP (`AdGroup.CpcBid`,
the default bid for its keywords); the STRATEGY lives on the CAMPAIGN (since April 2021 ad group
and keyword strategies are ignored). Only `EnhancedCpc` and `ManualCpc` use the ad group bid;
for the automated types "your bid and ad rotation settings are ignored". Citations are in the
file header (learn.microsoft.com: adgroup, campaign, biddingscheme, enhancedcpcbiddingscheme,
manualcpcbiddingscheme, updateadgroups, operation-error-codes).

- `GetCampaignBidStrategy(ctx, campaignID)` — the SAME `Campaigns/QueryByIds` read and answer
  validation as `GetCampaignBudget`, now shared through `queryCampaignByID`. `BiddingScheme` and
  `BidStrategyId` are decoded RAW in the shared struct, so an unexpected shape can fail only the
  bid guard, never the budget read. Both `EnhancedCpc` and `EnhancedCpcBiddingScheme` spellings
  are recognized (Microsoft documents both). `BidStrategyId` is a CampaignAdditionalField —
  returned only when requested — so this read sends `ReturnAdditionalFields: "BidStrategyId"`
  (the budget read's body is unchanged); once requested, an absent/null value is Microsoft's
  documented "not using a portfolio bid strategy". `UsesAdGroupBid()` is true only for the campaign's
  OWN EnhancedCpc/ManualCpc — an absent scheme (Microsoft omits it for MaxConversionValue and
  TargetImpressionShare), an unreadable one, or any portfolio is false.
- `ValidateMaxCPCBid(amount)` — the create path's `[minCpcBid, maxCpcBid]` (0.01–1000) with no
  "zero = unset" case; refusals are `ErrBidAmountInvalid` with a sentence (`BidAmountReason`).
- `UpdateAdGroupCpcBid(ctx, campaignID, adGroupID, amount)` — `PUT AdGroups` naming ONLY `Id`
  and `CpcBid` (plus `UpdateAudienceAdsBidAdjustment`/`ReturnInheritedBidStrategyTypes` false),
  through `putUpdate`, so the outcome rules — and the retried-429 → unconfirmed rule — are the
  budget PUT's. Floor (602/1515), ceiling (1516) and invalid-bid (633/1017/1538) codes →
  `bidAmountError`; 1229 CannotSetSearchBidOnAdGroup and 605/1201 invalid ad group →
  `ErrBidNotSettable`.

## Account monitor (report-backed, default-OFF)

`monitor.go` gives the account monitor three stateless primitives over the same Reporting
pipeline, because the monitor cannot wait minutes for a report inside one request — the
orchestrator saves the state between requests instead (see
[Account-Monitor Endpoints](../architecture/account-monitor-endpoints.md#microsoft-a-report-backed-monitor)):

- `ListAccountCampaigns` — `Campaigns/QueryByAccountId` across every campaign type, decoded
  as a stream and fail-closed; Deleted campaigns dropped; a shared budget (`BudgetId` set)
  flagged rather than its pool amount reported as this campaign's.
- `SubmitAccountCampaignReport` — the per-campaign read's report definition with
  `Scope.AccountIds` instead of `Campaigns` (the account-wide union is the point here), over
  `days-1` days ending today in UTC from the injected clock.
- `CheckAccountCampaignReport` — exactly ONE Poll; on Success, download and fold PER CAMPAIGN.
  An empty or header-only report is a real "nothing served" at account scope. "Potential
  Incomplete Data" is reported as `Partial` rather than refused, unlike the per-campaign read,
  because the monitor's window always includes today.

`monitor_flight.go`'s `ReadCampaignFlights` (#1122) gives the monitor each campaign's flight:
the v13 Campaign has none, so it reads the campaign's ad groups (`AdGroups/QueryByCampaignId`,
one read per campaign, at most 4 at a time, within 4 s or a quarter of the caller's remaining
deadline). Start is the earliest ad group `StartDate`, end the latest `EndDate`; either is empty
when any ad group lacks a usable one. Fail-soft: a failed read leaves that campaign out of the
answer, and one summary warning says how many of the requested campaigns were read. The
dispatcher's `FillAccountCampaignFlights` calls it, through the orchestrator, only on the rows a
response returns and only once a report has finished. Unverified against a live account.

`account_currency.go`'s `AccountCurrency` reads the account's currency for the monitor's
`currency` field — the campaign list and the report carry none — with ONE Customer Management
`Account/Query` (`GetAccount`, `doCustomerRequest`, idempotent). The body must pass
`identityjson` and its `Account.Id` (bare or quoted) must be the client's account, else
`errAccountCurrencyUntrusted`; errors carry no upstream text. `CurrencyCode` (read RAW) is a
three-letter code from Microsoft's v13 value set and is published only when
`microsoftPublishableCurrencies` lists it — the value set's current ISO 4217 codes, HRK included
(accurate for an unconverted account), the withdrawn/non-ISO AZM, BGL, BYB, EEK, LTL, LVL, ROL,
RUR, SIT, SKK, VEF, YUN and ZWD excluded; anything else (absent, null, not a string, unlisted) is
`""` with no error. Sent with `idempotent=false` so a 429 is not backed off and retried. A
recognised code is cached on the client per account for `accountCurrencyCacheFor` (6h — an
account's currency does not change), a `""` answer only for `accountCurrencyUnrecognisedCacheFor`
(5m); failures are never cached. Unverified against a live account, like the rest of the monitor. See
[Account-Monitor Endpoints § Currency](../architecture/account-monitor-endpoints.md#currency).

`ValidateMonitorAccountID` is the strict, Pattern-identical account-id check for this path.

## Keyword report (report-backed, default-OFF, LFXV2-2665)

`keyword_report.go` gives the project-scoped keyword read the account monitor's two stateless
report primitives, for the same reason (minutes to build, 20s to answer); the orchestrator keeps
the saved report (see [Microsoft keyword insights](../architecture/microsoft-keyword-insights.md)):

- `SubmitKeywordReport(window, campaignIDs)` — a `KeywordPerformanceReportRequest`, `Summary`
  aggregation, `ReturnOnlyCompleteData=false`, the shared `reportTime` (UTC dates, the London
  report time zone), and a `Scope` of **`Campaigns` only** — each entry `{AccountId, CampaignId}`
  as quoted `long`s. Never `AccountIds`: `AccountThroughAdGroupReportScope` is documented as the
  UNION of its elements, so adding the account would read every campaign on it. An empty scope,
  more than `MaxKeywordReportCampaigns` (300, the documented `Campaigns` ceiling) or a non-id is
  refused before any request (`ErrKeywordReportScope`; `ValidateKeywordReportCampaignID` is the
  exported id check the dispatcher runs first). A 2027 scope rejection wraps
  `ErrKeywordReportScopeRejected` so the caller can treat it as permanent. Columns: `CampaignId`, `CampaignName`,
  `AdGroupId`, `AdGroupName`, `KeywordId`, `Keyword`, `BidMatchType`, `KeywordStatus`,
  `QualityScore`, `Impressions`, `Clicks`, `Spend`, `ConversionsQualified` — not the deprecated
  `Conversions`, not `DeliveredMatchType` (it splits a keyword per query), and not `Ctr` /
  `AverageCpc` (per-row ratios; recomputed from summed counters instead). No `Filter` and no
  `MaxRows`: both would cut before the fold.
- `CheckKeywordReport(reportID)` — exactly ONE Poll; on Success, download and fold PER
  (ad group, keyword): counters summed with overflow checks, `Deleted` keywords dropped, a `--`
  or off-scale `QualityScore` is nil, a blank conversion cell withdraws that keyword's
  conversions only, an unattributable id fails the whole read. Empty or header-only is an empty
  Success; "Potential Incomplete Data" is reported as `Partial`.
- `ValidateKeywordReportWindow` — the clock-free window check (`reportDateRange`; `yesterday`
  and `last_14_days` have no mapping).

`metrics.go`'s report submission was split so all three report types share one tail
(`submitReportRequest`, the fail-closed `ReportRequestId` decode) and one `reportTime`.
Contract verified against learn.microsoft.com on 2026-10-05 (KeywordPerformanceReportRequest,
KeywordPerformanceReportColumn, AccountThroughAdGroupReportScope, KeywordStatusReportFilter);
NOT exercised against a live account.

## Age/gender audience report (report-backed, default-OFF, LFXV2-2665)

`audience_report.go`: `SubmitAgeGenderReport(window, campaignIDs)` — an
`AgeGenderAudienceReportRequest` with columns `CampaignId, AgeGroup, Gender, Impressions, Clicks,
Spend` (no `TimePeriod`: not allowed with Summary; there is NO device column in this report), sent
through `submitCampaignScopedReport`, the keyword report's request tail extracted so both share
the `Campaigns`-only scope, `Summary`, `ReturnOnlyCompleteData=false`, no `Filter`/`MaxRows` and
`reportTime`; scope refusals wrap `ErrAudienceReportScope`, a 2027 rejection
`ErrAudienceReportScopeRejected`. `CheckAgeGenderReport(reportID)` — one Poll, then
`foldAgeGenderReportRows`: one row per (campaign, age group, gender), repeats summed, every column
required by name (a repeated header refused), and the whole read refused for a non-id campaign, a
blank / invalid-UTF-8 / control- or format-character (Cc/Cf, e.g. a bidi override — checked on the RAW cell before ordinary spaces are trimmed, so `\tMale` or `Male\r` is refused, not read as `Male`) / over-64-byte label (identityjson's raw-bytes
discipline in CSV form: the JSON encoder would otherwise silently substitute U+FFFD), a negative
or non-finite counter, an overflow, or more than `MaxAgeGenderBuckets` (64) distinct pairs.
Verified against learn.microsoft.com on 2026-10-07 (AgeGenderAudienceReportRequest,
AgeGenderAudienceReportColumn); NOT exercised against a live account.

## Metrics read (asynchronous, default-OFF)

`GetCampaignMetrics(ctx, campaignID, window)` answers the same question as every other client
platform clients, but Microsoft is the only one whose reporting is ASYNCHRONOUS. The
pipeline is `POST Reporting/v13/GenerateReport/Submit` (returns a `ReportRequestId`) ->
`POST .../Poll` (`Pending` | `Success` | `Error`, plus a pre-signed download URL) -> `GET`
that URL for a **ZIP containing one CSV**. It is REST/JSON, not SOAP.

The `service.MetricsReader` contract is synchronous, so the submit+poll phase is bounded by
`reportPollBudget` (15s) and gives up with `ErrReportNotReady`. The binding deadline is NOT
the 60s platform ingress but `Orchestrator.ReadCampaignMetrics`'s 20s `metricsCallTimeout`;
the budget must stay under THAT or the caller's context cancels first and the sentinel
becomes dead code. The DOWNLOAD is deliberately outside that budget: once `Success` is
reported the file exists, and cutting off the transfer would discard a report already paid
for. `ErrReportNotReady` is NOT mapped to either metrics sentinel — both mean 400, and a
report still building is retryable, not unsupported.

The budget covers the SUBMIT as well as the polling, and that is a property of where the
deadline is taken: `GetCampaignMetrics` computes it before `submitReport` and threads it into
`pollReport`, which also checks it before its first poll. Taking it inside `pollReport` (the
shape this file described until LFXV2-3260) left submit unbounded, so a slow submit spent the
caller's 20s and produced `context deadline exceeded` rather than the retryable sentinel.
`TestPollBudgetCoversTheSubmitPhase` pins it; the clock it uses advances only across the
submit, because a clock that advances on every reading expires the budget under both
placements and would pass against the defect.

Several parsing properties are load-bearing and each is pinned by a test. The CSV is
**ragged** — a two-column metadata preamble, then the four-column header and data, then a
one-column copyright trailer — so `FieldsPerRecord = -1` is required; the default field-count lock
rejects the whole file at the header row, which would fail every real report. Columns are
resolved by header NAME, never by position, because Microsoft's writer chooses its own order
and a positional read would swap Clicks and Spend into plausible wrong numbers; a missing
metric column is refused rather than defaulted to zero — with ONE deliberate exception,
`ConversionsQualified`, which is resolved but not required. That column is only populated for
accounts set up with Universal Event Tracking, so demanding it would turn an ordinary read into
a hard failure for advertisers who simply do not track conversions; an absent column leaves the
count nil, which is the honest answer rather than a fabricated zero. The column is
`ConversionsQualified` and NOT `Conversions`: Microsoft's own column reference marks the latter
deprecated as of 2022, directs callers to the qualified column, and warns the legacy values "may
be inaccurate" because it cannot represent the decimal conversion values Microsoft now supports
— so reading the obvious-looking column would have been the wrong number, not merely an older
one. It is typed **double**, and its fraction is KEPT: rounding each row before summing
compounds the error across a multi-row report, turning twenty rows of 0.4 into a reported zero
for a campaign that converted eight times. And the download request carries NO
bearer token: the URL is pre-signed storage, so attaching our OAuth credential would disclose
it to a host that neither needs nor expects it.

The DECOMPRESSED CSV is read into a buffer and size-checked before parsing, not streamed
through a bare `io.LimitReader`: `io.LimitReader` signals EOF at its limit rather than
erroring, so a prefix cut on a row boundary is syntactically complete and `csv.ReadAll`
accepts it — yielding a short total that reads as authoritative. The trailer is identified
POSITIVELY (blank, or a first cell starting with a copyright marker) rather than by being
narrower than the header. **Both `©` and `@` are accepted as that marker**: Microsoft's
published sample report and its `ExcludeReportFooter` description both render the footer with
an `@`, while this repo's fixtures had assumed `©` throughout, so the suite could only prove
the parser agreed with itself. An unrecognised footer is not dropped quietly — it survives the
filter, folds in as a data row and fails `parseReportInt`, turning every otherwise-successful
report into a parse error.

Width is not evidence of a trailer **at any width**, including one column. Dropping short rows
discarded real data whose metrics then vanished into a clean-looking total; a later revision
narrowed that rule to single-cell rows only, which is the same defect — a data row truncated to
its `CampaignId` has exactly that shape. Every non-blank, non-marker row therefore reaches the
column check and is REPORTED as an error rather than silently dropped. The running TOTALS are
overflow-checked as well as the per-row values, mirroring
`reddit/metrics.go` — per-row guards bound each value but say nothing about the sum the
dashboard renders.

Three properties of the SUBMIT request are load-bearing in the same way. The report is scoped
by `Scope.Campaigns` ALONE — `Scope.AccountIds` is not sent alongside it, because Microsoft
documents the scope as a union and sending both would return account-wide totals reported as
this campaign's. If Microsoft rejects the campaign-only scope (error 2027 /
`InvalidAccountThruCampaignReportScope`) the error names that tradeoff explicitly, so the first
live run diagnoses it in one read. Scope ids go out as **quoted strings**, not bare JSON
numbers — the opposite of `campaign.go`, deliberately: that is Campaign Management v13 and this
is Reporting v13. Reporting's JSON reference quotes every `long` while leaving `ReportTime`'s
`int` fields bare, and quoting also avoids the precision loss a 64-bit id would suffer past
2^53, which would scope the report to the WRONG campaign.

`ReportTimeZone` is sent explicitly because Microsoft otherwise defaults it to Pacific, which
would aggregate a different day than the UTC-computed dates the request names — a silent
off-by-one-day on every window. The value used,
`GreenwichMeanTimeDublinEdinburghLisbonLondon`, is the CLOSEST the enum offers to UTC but is
**not** UTC: it maps to `Europe/London` and observes British Summer Time, so from late March to
late October the report day boundary sits one hour before ours. No fixed-offset UTC value
exists to use instead — the published `ReportTimeZone` value set has 75 entries and contains no
UTC or Reykjavik member, and the only other UTC+0 entry (`CasablancaMonrovia`) maps to
`Africa/Casablanca`, which observes its own offset changes. The residual error is bounded at
one hour at the two ends of the window and can move an event between adjacent days; it cannot
lose one, since the range is aggregated as a whole.

There is no path in this file where a zero is synthesized. Both empty shapes — a `Success`
status naming no download URL, and a downloaded CSV whose header is followed by no data rows
— answer `ErrNoRowsInReport`, which the dispatcher maps onto `domain.ErrNoMetricsInWindow`.
The adapter cannot tell "the campaign served nothing" from "no such campaign in this
account's scope", and the two shapes carry identically little information, so neither is
rendered as a measured zero.

**Completeness (live, #167).** `ReturnOnlyCompleteData` depends on the window
(`windowIsSettled`). A window that ended at least two days before today (in practice
`last_month` from the 2nd) is requested with `true`, which returned "Potential Incomplete
Data: false" live. If Microsoft still flags such a report, the parser answers
`ErrReportDataIncomplete` instead of returning the numbers. If Microsoft has not finished the
window yet and answers the complete-data submit with `NoCompleteDataAvaliable` (2004), for
example `last_month` early on the 2nd, the read resubmits once with `false` and reads the
window as in progress. Any other window is requested with
`false`, because `true` on a window that includes today fails outright with
`NoCompleteDataAvaliable` (2004). The live read showed that with `false`, Microsoft sets
"Potential Incomplete Data: true" on every report, even a closed month, so that flag carries no
information and is not refused. Those windows read as in progress, as Reddit, LinkedIn and
Google already do.

**File shape (live, #167).** The CSV opens with a UTF-8 byte-order mark in front of the first
quoted header line. `downloadReportRecords` strips it; before that, `encoding/csv` refused every
real report with `bare " in non-quoted-field`.

Reads are gated behind `MICROSOFT_METRICS_ENABLED` (chart default `"false"`), mirroring
`REDDIT_METRICS_ENABLED`. On 23 Nov 2026, `cmd/verify-metrics` ran in the dev cluster
against the LF system account (138011001) for campaign 568362105. `last_30_days` read 20,569
impressions, 953 clicks and $2,053.03 over 25 Oct–23 Nov. Fivetran's 24 Oct–22 Nov total, minus
24 Oct, is 19,931 / 936 / $2,024.95; the rest is the partial 23 Nov. `last_month` read 34,887 /
973 / $1,984.37. Still to confirm: the October total against Fivetran, and the report's
"Time Zone" header, which says Eastern although `ReportTimeZone` asks for London.

## Connection-probe predicates (LFXV2-2665)

`probe.go` exports `ProbeCredentialRejected(err) bool` and `ProbeInconclusive(err) bool` over this
package's own error types. `internal/dispatch` consults them **in that order** for every platform
— `ProbeInconclusive` defaults to `true` for an unrecognised error (an error nobody classified
proves nothing about the credential), so a revoked credential usually satisfies both and only the
order decides whether the operator is told their connection is broken or that the check did not
complete. Neither predicate true is a third outcome: the platform refused a request this service
BUILT, which is a service defect rather than a verdict.

`probe.go` exports a FOURTH predicate, `ProbeConfiguredCustomerRejected(err) bool`, and it is this
package's one departure from the shared vocabulary — the same shape of departure
`reddit.ProbeAccountUnreachable` and `twitter.ProbeAccountUnreachable` are, and for the same
reason: a confirmed failure neither standard predicate can state correctly. It is named for the
customer, not the account, because Microsoft is the only platform here with a second operator-
settable identity ABOVE the account. `customer_id` scopes the enumeration itself, so a refusal of
it is not the account being missing — `probeMembership` already answers that — but the question
being unaskable as the connection is configured.

Microsoft answers a well-formed `AccountsInfo/Query` with an ordinary `400` when the `CustomerId`
it carries does not exist or these credentials cannot reach it. Both are reachable states:
`customer_id` is settable through the connection config API, and access to a customer can be
revoked long after the value was stored. That `400` matched NEITHER predicate — `ProbeCredentialRejected`
claims `401`/`403`, `ProbeInconclusive` claims `429`/`408`/`5xx` — so `probeClass` fell to its
default arm and answered `domain.ErrServiceDefect`, a typed `500` that pages the service team for
a field the operator can see and correct. Claiming it as a rejection instead would have been wrong
the other way: it renders "microsoft ads rejected the stored credential" and sends the operator to
re-authorise a credential Microsoft honoured well enough to answer with.

`markConfiguredCustomerRejection` attaches `errConfiguredCustomerRejected`, and gates it on two
conditions that are both load-bearing. The status must be `400` — `401`/`403` stay with the
credential, `429`/`408`/`5xx` stay inconclusive, anything else stays the defect. And the id must
be the CONFIGURED one, which is why `discoveredCustomer` carries a `configured` flag: the request
body this client composes is constant apart from that value, so when the id came from the
connection row it is the only variable Microsoft can be objecting to, while an id this client read
out of `User/Query` itself means a `400` is the shape of a request only this service builds. Marking
both provenances would have told an operator to repair a field that is not broken and silenced the
one class of `400` that genuinely is ours. No error-code allowlist is layered on top: `apiError`
does carry parsed `ErrorCodes`, but the Customer Management codes for a missing or unreachable
customer are pinned by nothing in this repo or by any test against the live API, and a guessed
literal that never matched would have restored the paging `500` while looking handled — so the
check follows `classifyTokenRefusal`'s own discipline, status first and the body only where an
allowlist has earned it.

What that costs is stated rather than hidden. A `400` Microsoft raised for some OTHER reason — a
moved contract, an operation-level validation this build stopped meeting — reaches the operator
as "your `customer_id` is unreachable", pointing them at a field that may be fine while a real
service defect goes unpaged. `ConfiguredCustomerRejectionCodes(err) []string` is the answer to
that: it hands the dispatcher the parsed codes the PREDICATE refused to read, and
`MicrosoftDispatcher.ProbeConnection` logs them at warn every time it renders the verdict. The
codes decide nothing — the verdict is still the status and the provenance — but the first real
occurrence in any environment now leaves behind exactly the evidence an allowlist would need,
which is the only way one can ever be written honestly. It returns a copy, and `ErrorCodes` is
bounded at parse time and holds no upstream body text, so this carries none of the material
`apiError` drops the raw body to avoid. `customer_id` itself is deliberately NOT logged: it is
the operator's own identifier, and the verdict already names the field.

`probe.go` also exports `ProbeNotSent(err) bool`, the third and lowest-stakes member of the
vocabulary: it answers only whether the request whose failure ENDED the probe ever left this
process, and it changes nothing an operator sees. `internal/dispatch` has to ask it at the same boundary because the platform error
chain is DROPPED there, so no later layer could tell a provider that answered badly from one that
was never contacted; the answer reaches `Orchestrator.ProbeConnection`'s metrics arm alone, which
keeps a local DNS or dial failure off `campaign_upstream_call_duration_seconds` rather than
charging it to the provider's error rate. Its default runs OPPOSITE to `ProbeInconclusive`'s on
purpose: `false` for an unrecognised error, so an error nobody classified stays on the upstream
series instead of vanishing from it.

A caller that gives up BEFORE the probe starts is the one context error this predicate claims.
The token path's entry check answers a context already done by returning
`errTokenContextAlreadyDone` wrapped around `ctx.Err()`, and `ProbeNotSent` reads that marker.
Unmarked, the bare `ctx.Err()` fell through the `false` default and `probeReachedThePlatform`
found no local sentinel to name, so this deployment's own cancellation was booked as a
`campaign_upstream_call_duration_seconds{outcome="error"}` sample against Microsoft for a call
that never left the process. `errRequestNotSent` could NOT have carried this: its own doc scopes
it to the REST path alone, and widening it to the token leg would have made a written contract
false to save a declaration. The marker sits at the entry check and nowhere else — the waiter
select inside the refresh returns `ctx.Err()` too, but a detached refresh may already be on the
wire there, so the same claim would be false. It WRAPS rather than replaces, so
`errors.Is(err, context.Canceled)` keeps answering for every existing caller.

The subject is the FAILING request, not "no bytes at all". This client probes on two legs — a
token refresh, then an account read — so a refresh that SUCCEEDED before the account read failed
to dial still answers true here, and the sample is still suppressed. That is deliberate and it is
the cheap direction: `recordUpstream` is handed the probe's non-nil error, so the suppressed
sample is an ERROR sample, and recording it would book this deployment's own DNS or egress fault
against Microsoft's error rate — the exact inflation the predicate exists to prevent. What is
given up instead is one SUCCESSFUL token call, which hides no Microsoft failure from anyone. See
`domain.ErrConnectionProbeNotAttempted`, which carries the same reasoning and an explicit warning
against narrowing the marker to a never-sent FIRST leg.

**This is the one platform whose `ProbeNotSent` reads a REST-path marker as well as the two every
sibling reads, because this client reaches the network on two legs that fail through different
machinery.** `errRequestNotSent` carries the REST
leg, whose pre-send arm flattens the cause through `safeCause` into a plain string — deliberately,
so a custom RoundTripper's text can never reach a persisted campaign step — which also erases the
`*net.OpError` a classifier would match on. That erasure is why the marker had to exist here and in
no sibling package.

The TOKEN leg is the opposite, and reading the paragraph above onto it was the defect. A fresh
probe refreshes before it reads, so the token endpoint is the FIRST host this client dials and the
first that can be unreachable; a dial failure there returns `tokenTransportError`, which renders
only `safeCause` but whose `Unwrap` DOES preserve the cause — so `isPreSendDialError` sees through
it perfectly well, while `errRequestNotSent` is never attached, because the REST arm is what
attaches it and the probe never got that far. Reading only the marker therefore answered `false`
for a token host that does not resolve, and `Orchestrator.ProbeConnection` booked an upstream-call
sample against Microsoft for a probe that never left the deployment — inflating Microsoft's error
rate on `campaign_upstream_call_duration_seconds` with this network's own fault, which is the one
thing the predicate exists to stop. It now answers
`errors.Is(err, errRequestNotSent) || isPreSendDialError(err)`.

`ProbeInconclusive` needed no equivalent change — its `tokenTransportError` arm already answers
true — but its doc comment had generalised the REST leg's "the dial classifier cannot see through
this" to the whole client, which is what made the gap look intended. The claim is now scoped to the
leg it is true of. `isPreSendDialError` matches only DNS failures and dial-op
`ECONNREFUSED`/`EHOSTUNREACH`/`ENETUNREACH`, so a TLS handshake failure — a real conversation with a
real host — stays off it and remains Microsoft's sample.

`fetchToken` splits non-2xx by status as Google's and Reddit's do — `errTokenEndpointUnavailable`
for `5xx` and for `429`, and `classifyTokenRefusal` for everything else — and its token error
carries status only, since the request body holds the client secret and refresh token. The `429`
belongs on the retryable side for the reason a rate limit always does here: it is Microsoft
declining to answer, not answering, and classifying it as a refusal told an operator to
re-authorise a credential Microsoft never evaluated.

The status split alone was not enough, and the second split is the same one Google's package
carries, for the same reasons and with the same conservative fallback — see
*The two token-refusal sentinels, and why the name changed* in `internal-platform-googleads.md`.
In short: `ErrCredentialRejected` is Microsoft evaluating the stored credential and refusing it,
and is the only class reported as a confirmed failed test; `ErrTokenRequestRejected` is the token
endpoint refusing the SHAPE of the request this service built (a `3xx` that was not followed, a
`404`/`405` from a moved endpoint, or RFC 6749's `invalid_request`, `unsupported_grant_type` and
`invalid_scope`), matches neither predicate, and raises `domain.ErrServiceDefect`. The sentinel
kept its name but reversed its meaning to match `domain.ErrTokenRequestRejected` and
`linkedin.ErrTokenRequestRejected`; the credential verdict took the name that describes it.
`ProbeInconclusive` therefore needs its explicit `ErrTokenRequestRejected → false` arm, since its
default for an unrecognised error is `true` and would report a service defect as an unreachable
platform.

`ProbeInconclusive` here deliberately OMITS the `isPreSendDialError` arm its Google, Reddit and X
siblings carry. This client's pre-send arm renders the cause through `safeCause` into a plain
string rather than wrapping it with `%w`, so the dial classifier cannot see through such an error
and an arm calling it would assert a match that can never happen. The classification is unchanged
either way — the default is inconclusive too — only the claim would be false.
`TestProbeInconclusive_PreSendDialErrorIsNotClaimed` keeps that note executable, and fails if the
pre-send shape ever changes.

## Adoption read (`campaign_lookup.go`, LFXV2-2665)

`GetCampaign` is the read `MicrosoftDispatcher.LookupCampaign` makes to adopt an existing campaign.
It rides the budget read's `GetCampaignsByIds` (`queryCampaignByIDGuarded`, `Campaigns/QueryByIds`,
EVERY documented `CampaignType` — `allCampaignTypes`, the space-delimited eight-value v13 set
(ObjectiveBased included) SHARED with the account monitor in `monitor.go` — rather than the budget and bid reads' Search, AccountId in the body and `CustomerAccountId` on the request), so it inherits
every answer rule that read applies, plus `identityjson.Check` over the raw 200 body before it is
decoded — the budget and bid reads pass no guard and are unchanged. `Name`, `Status` and `CampaignType` were
added to `msCampaignBudgetRead` as RAW fields so a shape this package does not expect in either can fail
only the adoption read. `ValidateCampaignID` (canonical positive int64, no padding) runs first and
returns `ErrNotACampaignID` with no request. `CampaignServiceInvalidCampaignId` (fault or
PartialError) and status `Deleted` are `(nil, nil)`; Active, Paused, BudgetPaused,
BudgetAndManualPaused and Suspended are a ref; any other status, a missing or blank Name, and every
error the shared read raises are errors. The read is account-scoped and the Campaign object carries
no account id, so the request's scope IS the provenance check — a campaign in another account is
answered absent, as on Google. Because every type is requested, a live non-Search campaign comes
back and is refused with `ErrNotSearchCampaign` — a DEFINITE answer the dispatcher maps to
`domain.ErrAdoptionCampaignTypeUnsupported` (409 "adoption supports Microsoft Search campaigns
only"), never an absence and never an adoption into the Search slot. Requesting Search alone left
that answer resting on undocumented behaviour: a null slot (503) or, worse, an
`InvalidCampaignId` PartialError read as absent (404 → a duplicate of a live campaign). A missing
`CampaignType` is unverifiable, not assumed Search. The flags list is the monitor's documented spelling; whether Microsoft rejects a type the account is not
enabled for has not been exercised live.

## Settings readback read (LFXV2-2665)

`GetCampaignSettings` (`campaign_settings.go`) reads ONE campaign for the settings readback
through the same `queryCampaignByIDGuarded` (`GetCampaignsByIds`) the budget, bid and adoption
reads use, with `identityjson.Check` over the raw body and EVERY documented `CampaignType`
requested (a Search-only filter could turn a live non-Search campaign into an apparent absence).
It returns `Name`, `Status`, `BudgetType`, `DailyBudget` (decoded from a new RAW `DailyBudget`
field on `msCampaignBudgetRead`, so an unexpected shape fails only this read), `Shared` (the
same `BudgetId` three-way reading `GetCampaignBudget` makes; nil when unreadable) and
`BiddingSchemeType`. Absent fields are nil, never zero; a present field of the wrong kind, or a
negative/non-finite `DailyBudget`, is an error. `(nil, nil)` only on
`CampaignServiceInvalidCampaignId`.

## Campaign image extension (LFXV2-2665)

`AttachCampaignImage` (`image_extension.go`) attaches one stored creative image to a campaign
this client created, as a campaign-level `ImageAdExtension`. A ResponsiveSearchAd carries no
image, so this is the only image surface on the Search campaign type. `ValidateImage` (also
called by the dispatcher before the campaign is created) checks size, PNG/JPEG with header
format matching the MIME type, GenericImage dimensions and the 35-character alt text. Then:
`AdExtensionsAssociations/Query` (an image extension already associated means nothing is
uploaded, and a failed read refuses rather than uploads), `Media` (AddMedia, never retried),
`AdExtensions` (ImageMediaIds + `SearchSingle` layout, no URL) and
`AdExtensionsAssociations/Set` (`Campaign`). A failure on a mutating step is wrapped so
`IsOutcomeUnconfirmed` reports ambiguity; a failed lookup is rendered with `%v` so a read's 5xx
is not mistaken for an ambiguous mutation. `CampaignResult.ImageMediaID`/`ImageAdExtensionID`
are set by the dispatcher, never by `CreateCampaign`. See
[Microsoft Creative Image Assets](../architecture/microsoft-creative-assets.md).

## Campaign sitelink and callout extensions (#563)

`AttachCampaignTextExtensions` (`text_extensions.go`) attaches caller sitelinks and callouts to a
campaign this client created, as campaign-level `SitelinkAdExtension` and `CalloutAdExtension`
entries. `ValidateTextExtensions` (also run by the dispatcher's preflight and Dispatch, behind
`MICROSOFT_AD_EXTENSIONS_ENABLED`) holds the v13 limits: sitelinks 1–20, text 25 with a
description and 35 without, both descriptions or neither at 35 each, an absolute http/https
`FinalUrls` entry of at most 2,048 characters (code points) with no userinfo, its control
characters checked before the trim; callouts 2–20 at 25 each. Any double-width
character switches a field to the reduced limits (11/15, 15, 12), applied conservatively as the
RSA caps are. Every refusal is a `*TextExtensionError` naming the `microsoftConfig` field.

Per type: one `AdExtensionsAssociations/Query` filtered to that type (`findCampaignExtension`,
the image lookup generalised by type) — an extension of the type already on the campaign skips
the type, and a failed lookup adds nothing of it. Then, per extension, one `AdExtensions` add
(classified by `adExtensionIdentity`) and one `AdExtensionsAssociations/Set`
(`associateCampaignExtension`, now shared with the image attach). One item per call keeps every
response on the single-item Index-0 classifiers. A failure never stops the run: each extension
is counted `Failed` or `Unconfirmed` and named in `Steps`, and `Degraded()` tells the dispatcher
to mark the campaign `created_degraded`. So does `CalloutsBelowMinimum`: fewer than two callouts
on the campaign, after this run or as a retry's lookup counted them (`findCampaignExtension`
returns the count), serve none. `CampaignResult.SitelinkAdExtensionIDs` /
`CalloutAdExtensionIDs` are set by the dispatcher. Not verified live.

## Campaign structured snippet extensions (`structured_snippets.go`, #563 gap 13)

`microsoftConfig.structuredSnippets` adds campaign-level `StructuredSnippetAdExtension` entries
(`{Type, Header, Values}`) on the sitelink/callout transport: `AttachCampaignStructuredSnippets`
runs `attachTextExtensionsOfType` for the type, so one association read decides whether the
campaign already has a snippet (then none is added, with a step), and each snippet is then one
`AddAdExtensions` and one `SetAdExtensionsAssociations`, classified definite or UNCONFIRMED like
the image extension. When the campaign already has snippets, the lookup's `Header`/`Values`
(`findCampaignExtensionContents`) decide the outcome (`reportExistingSnippets`): a requested
snippet counts as present only when an existing one has its header and every one of its values;
otherwise it is counted Failed, or Unconfirmed when an existing snippet that may be it came back
unreadable (no recognized header, or the requested header with missing, null or empty `Values`, or `Values` with a null or blank entry — a null decodes as "", so `["Keynotes","Talks",null]` is not a complete list; visible values that already cover the request still count as present), so a reused campaign holding a different snippet is degraded, not a clean create. `ValidateStructuredSnippets` holds the rules before any request: at most 10
snippets (this service's cap, as for Google); `Header` one of Microsoft's 13 English headers,
matched ignoring case and inner-space runs and sent in Microsoft's spelling, each once; 3-10
`Values`, each trimmed, 1-25 characters (12 with a double-width character), no control character,
no repeat ignoring case. The dispatcher (`internal/dispatch/microsoft_structured_snippets.go`)
refuses a wrong JSON type and the list while `MICROSOFT_STRUCTURED_SNIPPETS_ENABLED` is off (a 400,
re-checked in Dispatch), attaches only to a confirmed campaign right after the sitelinks and
callouts, records `StructuredSnippetAdExtensionIDs`, and degrades the campaign on any shortfall.
The snapshot reduces header and values as caller free text. Not verified live; not role-gated.

## Campaign logo extension (`logo_extension.go`, #563 gap 13)

`microsoftConfig.logoAssetId` names a stored creative asset of the brief and `logoBusinessName` the
`BusinessName` Microsoft requires beside it (both or neither). `AttachCampaignLogo` runs the image
extension's sequence for a `LogoAdExtension`: one `AdExtensionsAssociations/Query` filtered to
`LogoAdExtension` on the campaign (Microsoft allows one logo per level, so a campaign that has one
gets nothing uploaded or added, with a step, and `existingLogoOutcome` compares it: the read
(`findCampaignExtensionContents`) carries its `BusinessName` and `BusinessLogo` media id but not
the image, so another business name is a definite failure and a matching or unreported one is
UNCONFIRMED; never a clean success, so a reused campaign is `created_degraded` (#613 review); a lookup that cannot answer adds nothing and is a
definite failure), then `AddMedia` with one `Image` of `MediaType` `Image1x1` (the 1:1 sub type,
minimum 128x128), `AddAdExtensions` with one `{Type "LogoAdExtension", BusinessLogo <media id>,
BusinessName}` and `SetAdExtensionsAssociations` at `Campaign` level, each failure classified
definite or UNCONFIRMED by `classifyImageStep`. No `DomainName` is sent. `ValidateLogo` holds the
limits before any request: at most `MaxImageBytes` (76,800) decoded bytes, the upload path's
102,400-base64-character `Image.Data` ceiling, which is tighter than the 5,120 KB the
`LogoAdExtension` reference allows; PNG or JPEG only, header decoded and matched to the recorded
MIME type (any other type, `video/mp4` included, is refused); width equal to height; 128-2048 px a
side (2048 is Microsoft's maximum height); `ValidateLogoBusinessName` trims and allows 1-25
characters with no control or format character.

The dispatcher (`internal/dispatch/microsoft_logo_extension.go`) refuses a non-string value, either
field while `MICROSOFT_LOGO_EXTENSION_ENABLED` is off, a non-UUID id, one field without the other
and a bad business name as a synchronous 400 (`domain.WrapPreflightRefusal` over
`ErrCreateConfigInvalid`), re-checked in Dispatch. `resolveMicrosoftLogo` then loads the asset
like `resolveMicrosoftImage` (brief-scoped, priced on `byte_size`, charged to the shared
`AssetReserver`) and validates it, so a missing or unusable asset fails the job before any
Microsoft call. The logo is attached to a confirmed campaign after the structured snippets;
`CampaignResult.LogoMediaID` / `LogoAdExtensionID` record the ids, and a shortfall marks the
campaign `created_degraded` with a "NOT attached" or "UNCONFIRMED" step. The snapshot reduces the
business name as caller free text and records the canonical asset id. Not role-gated (the image is
uploaded new). Not verified live: that `BusinessLogo` takes an `AddMedia` id of an `Image1x1`.

## Create-time campaign bid strategy (`CampaignInput.BiddingScheme`, LFXV2-2665)

`BiddingScheme` sets the CAMPAIGN's `BiddingScheme` (`msBiddingScheme`, `{"Type": ...}`) on the
create. `MaxClicks` is AUTOMATIC ("you don't need to set ad group or keyword bids") and must come
with no ad-group `CpcBid`; `EnhancedCpc` is MANUAL and must come with one — the ad group's `CpcBid`
is the bid, and `EnhancedCpc` is one of the two schemes `CampaignBidStrategy.UsesAdGroupBid`
accepts. MANUAL is not `ManualCpc` because Microsoft documents that ManualCpc on any campaign type
but audience display/video and lodging "will be ignored without error and the bid strategy will be
set to enhanced CPC" (ManualCpcBiddingScheme reference). `""` sends no scheme (the pre-LFXV2-2665
body; Microsoft's Search default is EnhancedCpc). `validateBiddingScheme` refuses MaxClicks with a
bid, EnhancedCpc without one, or any other value before any request. A campaign reused by name
keeps its existing scheme.

`CampaignResult.BidApplied` is true only when the run created BOTH the campaign (the scheme) and
the ad group (the bid); a reused campaign — found by name or by the duplicate-name self-heal — or a
reused ad group sets it false and adds the step "Warning: bid NOT applied to reused campaign|ad group
<id>; its existing bidding is unchanged".

## Caller ad copy and display paths (`ad_copy.go`, #563)

`CampaignInput.Headlines` / `Descriptions` have always been accepted leniently (an empty entry is
skipped and a short list is padded by `composeAdCopy`). Since #563 the dispatcher forwards
`microsoftConfig.headlines` / `descriptions` / `path1` / `path2`, and holds them first to the
STRICT caller rules in the exported `ValidateCallerAdCopy`: a supplied list must have 3–15
headlines / 2–4 descriptions, an empty or whitespace-only entry is refused rather than skipped
(a placeholder beside approved copy is worse than a refusal), and `checkAdCopyList`'s width-aware
caps, control-character and case-insensitive-uniqueness rules apply. Each refusal is an
`*AdCopyError` naming the request field, which the dispatcher turns into the synchronous 400.

`CampaignInput.Path1` / `Path2` are sent on the ResponsiveSearchAd as `Path1` / `Path2`
(`omitempty`, so an ad without paths sends the pre-#563 body). `validatePaths` runs in the
`CreateCampaign` prologue, before any request: one segment each (no `/`), trimmed, a letter or
digit, at most 15 characters (7 with a double-width character), and Path2 only with Path1 — the
v13 ResponsiveSearchAd element rules. The display-URL check that already held the final URL's
host to 67 characters (33 wide) now measures `displayURL(host, Path1, Path2)` — the host plus
`/Path1/Path2`, separators counted, the conservative reading of "the domain portion of the URL in
combination with the path 1 and path 2 strings cannot exceed 67 characters" — and refuses an
overflow as a `PreflightRefusal` with nothing created.

A responsive search ad REUSED by its final URL on a retry keeps the copy it was created with (as a
reused ad group keeps its bid); when the caller sent copy the result carries the step "Warning:
caller ad copy NOT applied to reused ad <id>". The whole input is behind
`MICROSOFT_AD_COPY_ENABLED` in the dispatcher (`internal/dispatch/microsoft_ad_copy.go`), off by
default: no live create has sent caller copy or Path1/Path2.

**Withheld error codes (#565 review).** `indexedErrorItem.code()` and `meaningfulCode` pass every
code through `outputCode`: a value that is not code-shaped (`[A-Za-z0-9_.-]+`, i.e. a symbolic
name or a number) is replaced by `withheldErrorCode`. The codes reach persisted steps, the
positional outcomes and logs, and they come from the response body, so a URL or token there is
never passed on. Classification (`isNegativeKeywordAlreadyExists`, `isError`, the entity-level
"was there a code") still reads the raw values, and the replacement is non-empty, so an entity
refusal stays definite and an item stays FAILED.

## Remarketing lists at create (`audiences.go`, #563 gap 4)

`microsoftConfig.audienceIds` (observed), `excludedAudienceIds` and `audienceBidAdjustment` put
remarketing lists on the ad group a create makes or reuses. `ValidateAudiences` holds the pure
rules once: each id is the canonical spelling of a positive int64, compared exactly; at most 50
per list; no repeat; no id in both lists; an adjustment is a whole percent from -90 to 900
(Microsoft's `BidMultiplier` range) and is accepted only with observed lists.

`CheckRemarketingLists` runs BEFORE anything is created. The dispatcher calls it after the client
is built and before `CreateCampaign`. It is ONE `POST Audiences/QueryByIds` (`GetAudiencesByIds`,
at most 100 ids, which is why each list is capped at 50) with `Type: "RemarketingList"`, exclusions
first. Every id must come back, index-aligned, as a `RemarketingList`. A null slot, a partial
error or another type is a `PreflightRefusal` naming the field, the id and Microsoft's code (or
the type, rendered only if code-shaped). An answer that cannot be believed is a plain error: too
many entries, no `Audiences` array at all, an id other than the one asked for, or an error with
no usable index. Microsoft
documents that the system lists (All Visitors, All Converters, Smart lists) are not returned by
`GetAudiencesByIds`, so they cannot pass this check.

`AttachAdGroupAudiences` runs on the CONFIRMED ad group after the keywords. It makes two
`POST AdGroupCriterions` calls with `CriterionType: "Audience"`: the exclusions as
`NegativeAdGroupCriterion` first, then the observed lists as `BiddableAdGroupCriterion` with a
`BidMultiplier`. No `TargetSetting` is ever sent, and Microsoft's documented default for the
Audience group is then bid only, so an observed list never narrows who sees the ad. Each list
gets a positional `AudienceOutcome`:
- `APPLIED` when it has an id.
- `ALREADY_PRESENT` when every error naming it is 4152 (`CampaignServiceDuplicateAdGroupCriterion`,
  matched strictly as the negative-keyword 4335 is) and the error evidence is complete, which means
  the ad group already carries it. With incomplete evidence it is `UNCONFIRMED` instead. It is a
  defensive case: the dispatcher sends no list to a reused ad group.
- `FAILED` when a `NestedPartialErrors` collection names its index, when the call was refused, or
  when it was `NOT_SENT` because the context ended.
- `UNCONFIRMED` otherwise, including an ambiguous call or an unreadable 2xx, and every list
  without an error of its own when the evidence cannot cover all of them: an outer or nested
  error array was truncated, or an error carried no usable index (the rule geo.go's criterion add
  follows). Codes are read with `audienceErrorCode`: a zero, empty or null default is not an error,
  and a present code this client cannot read still counts as one (rendered `withheld`). In the
  lookup, such an unreadable code makes the whole answer unreadable.

The calls are not retried on 429, like every add here. `CampaignResult.AdGroupReused` reports an
ad group found by name rather than created by this run. On such an ad group the dispatcher sends
NO list (`NOT_SENT_REUSED_AD_GROUP`): its status and audience setting are not read, it may already
be serving, and target-and-bid would turn an observed list into a restriction. The dispatcher
(`applyMicrosoftAudiences`) records the outcomes as `CampaignResult.Audiences`. Anything but
APPLIED or ALREADY_PRESENT makes the campaign
`created_degraded`, with a step, and an extra "do not enable" step when an exclusion is short. It
never fails the job.

Not verified live: no Microsoft call was made. The dispatcher keeps all three fields behind
`MICROSOFT_AUDIENCES_ENABLED` (default off). The lists belong to the shared LF account, so they
also need `global_marketing_ops` (`service.MicrosoftMarketingOpsInputs`).

## Remarketing-list picker read (`remarketing_lists.go`, #563 gap 4 follow-up)

`ListRemarketingLists` is the read behind `GET /projects/{project_id}/microsoft-ads/remarketing-lists`
(`list-microsoft-ads-remarketing-lists`), for picking `audienceIds` / `excludedAudienceIds`. It is
the call `CheckRemarketingLists` makes, `POST Audiences/QueryByIds` with `Type: "RemarketingList"`,
but with `AudienceIds: null`, which v13 documents as "every audience of the type". There is no
paging, so the answer is complete. It is a read, retried on 429. Each row carries `Id`, `Name`,
`Description`, `Scope`, and `MembershipDuration` and `SearchSize` when sent (nil otherwise, never
0). Both are decoded raw and read by `wholeNumberField` (SearchSize, int64) and `wholeInt32Field`
(MembershipDuration, parsed at 32 bits so the conversion to int never narrows), which accept a JSON
number or a quoted one (Microsoft's REST JSON quotes a long: `"SearchSize":"12000"`); a fraction, a
negative, text or an overflow (MembershipDuration above int32) makes the answer unbelievable (#613 review). An answer this client cannot believe is `ErrRemarketingListsMalformed` with no rows, and the
service answers 503 with nothing partial: no `Audiences` array, a null entry, an id that is not the
canonical spelling of a positive int64 or repeats, an entry of another type (the filter was not
applied), more than 5,000 entries, or any partial error with a present code. A zero or null
placeholder code is not an error (`audienceErrorCode`). The body is decoded token by token
(`decodeCappedList`, client.go), so the 5,000-row cap refuses the answer at the first row past it
and no further rows are decoded or allocated. The cap stops row decoding only: `doRequest` has
already buffered the whole body (up to 8 MiB) before decoding starts. The decoder, shared with the conversion-goal picker, also
refuses a `PartialErrors` entry that is a non-null object naming no outcome (`{}`,
`{"Code":null}`), since it does not establish a complete read; a JSON `null` slot and an explicit
zero-code placeholder still pass. After the capped scan it applies `decodeTrusted`'s identity check
(`identityjson.Check`) to the whole body, so a key declared twice under the decoder's case fold
(`PartialErrors` then `partialerrors`, or a row's `Id` twice) is refused rather than resolved to
its last value (#613 review).

The dispatcher (`internal/dispatch/microsoft_remarketing_lists.go`,
`ListMicrosoftRemarketingLists`) answers `ErrTargetingLookupUnsupported` (400 "not supported")
before resolving anything unless `MICROSOFT_REMARKETING_LISTS_ENABLED` is exactly `"true"`, then
resolves credentials as a create does (`creds.resolve`, LF system fallback included) and validates
them with `validateMicrosoftConnection`, so every listed id is one a create for the project can
send. The service (`internal/service/microsoft_ads_lookups.go`) sorts by name ignoring case, then
id, and records the upstream call only when Microsoft was contacted. The shared LF account holds
every foundation's lists, so the route is in the gateway's `marketing-ops-api` rule
(`global_marketing_ops`), like the Reddit and X custom-audience pickers. Not verified live.

## Shared negative keyword lists at create (`shared_negative_lists.go`, #563 gap 9)

`microsoftConfig.sharedNegativeKeywordListIds` associates EXISTING account-level negative keyword
lists with the campaign. `ValidateSharedNegativeKeywordLists` holds the pure rules: at most 20
(Microsoft's per-campaign limit), each the canonical spelling of a positive int64, no repeat.

`CheckSharedNegativeKeywordLists` runs BEFORE anything is created, right after the remarketing-list
check: ONE `POST SharedEntities/Query` (`GetSharedEntities`, `SharedEntityType:
"NegativeKeywordList"`, `SharedEntityScope: "Account"`). Every requested id must be in
`SharedEntities` with that type; a missing id, or one of another type, is a `PreflightRefusal`
naming the field and the id. An answer that cannot be believed (no array, a null entry, an entry
with no usable id, more than 5,000 entries) is a plain error. Either way the job fails with nothing
created.

`AttachCampaignSharedNegativeKeywordLists` runs on the CONFIRMED campaign, after the create-time
negatives: ONE `POST SharedEntityAssociations/Set` with an association per list (`EntityType:
"Campaign"`, account scope), not retried on 429. Outcomes are positional (`SharedListOutcome`):
`FAILED` with the code for a `PartialErrors` entry naming the index (or every list on a definite
refusal, or `NOT_SENT` when the context ended first); `UNCONFIRMED` for every list without its own
error when an error carries no usable index or the array was truncated, and for all of them on an
ambiguous call or an unreadable 2xx; `APPLIED` otherwise. A `PartialErrors` entry whose codes
are both defaults (absent, null, 0, "" or the quoted "0" — `isDefaultCode` — the
`audienceErrorCode` rule `indexedErrorItem.isError` now shares) is a placeholder, not an error (the keyword lever's `keywordMutation` treats an
answer of only explicit zero-code placeholders, `isZeroCodePlaceholder`, as APPLIED, while `[{}]`
or `[null]` stays UNCONFIRMED), here and in the conversion-goal picker read. A placeholder
clears only the slot it names: one with no index or an index outside the request (or any entry
naming an out-of-range index) makes `attribute` unattributable, so every list without its own
error is UNCONFIRMED, and `keywordMutation` treats such a placeholder-only answer as UNCONFIRMED
as a whole (#613 review). An UNREADABLE entry — codes explicitly null (`codePairUnreadable`), `{}`
or an index with no code — makes the item it names UNCONFIRMED (every un-named item when it names
none), keeping known failures. The only padding is a JSON `null` slot in a fully positional array:
exactly one entry per request item, at least one of them coded, not truncated. So a
code-less-only array (`[null]`, `[{}]`) is UNCONFIRMED, and so is an indexed all-null entry beside
another item's rejection (#613 review). A null or empty `PartialErrors` is no
error, but a 200 that omits the field (`{}`) is `UNCONFIRMED` for every list: it answered nothing
about the associations (#613 review). The dispatcher (`applyMicrosoftSharedNegativeLists`) records them as
`CampaignResult.SharedNegativeKeywordLists`; anything but `APPLIED` makes the campaign
`created_degraded` with a step, and the job never fails here. It runs on a campaign reused by name
too, as the create-time negatives do, since a negative list only narrows serving; what Microsoft
answers for a list that is already associated is undocumented and is reported as the call yields.

Not verified live. The dispatcher keeps the field behind `MICROSOFT_SHARED_NEGATIVE_LISTS_ENABLED`
(default off; a 400 while off, re-checked in Dispatch before any call). The lists belong to the
shared LF account, so the field also needs `global_marketing_ops`
(`service.MicrosoftMarketingOpsInputs`, pinned field for field to the dispatcher by
`TestMicrosoftSharedAccountInputDetectionAgreesWithTheCreateGate`).

## Excluded countries, radius targets and campaign languages (`create_targeting.go`, #563 gaps 5-6)

`ValidateCreateTargeting` holds the pure rules once, so the dispatcher's synchronous preflight and
`CreateCampaign` agree:
- `excludedGeoTargets` follows the geoTargets rules (`validateGeoTargets`) and may not repeat a
  geoTargets code. Microsoft applies exclusions after inclusions, so a repeated code would never
  serve.
- `proximityTargets`: at most 10. Latitude -85..85, longitude -180..180, a whole radius of 1-500
  Miles or 1-800 Kilometers (Microsoft's `RadiusCriterion` bounds), an optional name of at most 50
  characters. The dispatcher decodes the coordinates as pointers and refuses a missing or null
  one, because 0 is a real place. The name is reduced (`redact.SnapshotText`) in the persisted
  step and in the config snapshot, and sent to Microsoft as given.
- `languages`: 1-10 of Microsoft's Search `Campaign.Languages` values, or `All` alone, matched
  ignoring case and sent in Microsoft's spelling.

In `CreateCampaign`, the excluded codes resolve through `resolveGeoTargets` with the positive ones,
before anything is created. On a campaign this run created, the exclusions
(`NegativeCampaignCriterion` with `LocationCriterion`) and then the radii
(`BiddableCampaignCriterion` with `RadiusCriterion`) are attached right after the positive
locations and before the ad group, one `AddCampaignCriterions` call each (`CriterionType:
Targets`). The positive locations and both new kinds share `postCampaignCriterions`, so their
outcome rules cannot drift: a truncated or rejecting error array, a short id array or an id-less
slot never reads as success. `criterionStepError` classifies a failure the way the positive geo is
classified (UNCONFIRMED, aborted, partially attached, rejected), and the create stops with the
campaign as a partial. `languages` goes on the new campaign's `Languages`. The ad group is then
created with no `Language`, which `msAdGroup.Language` now omits when empty, because an ad group
language overrides the campaign's. Without `languages` the ad group is English, as before.

All three apply only to a campaign this run creates. A create that finds its campaign by name
stops before the ad group, with a step naming the fields and the campaign as a partial. A
possibly live campaign's exclusions, radii and languages are an operator's to change, and an ad
group created under it could be left without a language or could mask its languages.

Not verified live: no Microsoft call was made. The dispatcher keeps all three behind
`MICROSOFT_CREATE_TARGETING_ENABLED` (default off). They name no account resource and are not
role-gated.

## Search network at create (#563 gap 11)

`CampaignInput.SearchPartners` (`*bool`) sets the new ad group's `AdGroup.Network` through
`adGroupNetwork`: true is `OwnedAndOperatedAndSyndicatedSearch`, false `OwnedAndOperatedOnly`, and
nil sends no `Network` at all (`msAdGroup.Network` is `omitempty`), so a create without the field is
byte-for-byte what it was and Microsoft's default (partners included) applies.
`SyndicatedSearchOnly` is not offered. The value travels in `targeting.network`;
`findOrCreateAdGroup` now takes the whole `targeting` instead of its fields one by one. Like the
flight dates, the network is set only on an ad group this run creates: a reused ad group is not
written to, and a warning step says its network is unchanged.

The dispatcher (`internal/dispatch/microsoft_search_network.go`) refuses a non-boolean, and the
field (false included) while `MICROSOFT_SEARCH_NETWORK_ENABLED` is off, with a synchronous 400.
Not verified live; not role-gated.

## Ad schedule at create (#563 gap 10)

`CampaignInput.AdSchedules` (`ad_schedule.go`) is checked by `ValidateAdSchedules` before anything
is created: at most seven windows on any one day and 49 in total (Microsoft's per-day limit of
seven day-time criteria, which it would otherwise refuse only after the campaign exists), a `Day` enum value matched
ignoring case, whole hours `[StartHour 0-23, EndHour 1-24)` with the end after the start, a
whole-percent `BidAdjustment` of -90..900, and no two windows overlapping on one day (touching is
fine). The windows come back sorted by day and start hour, which is the order they are sent.

On a campaign this run created, `createAdScheduleCriterions` attaches them right after the radius
targets and before the ad group, one `AddCampaignCriterions` call (`CriterionType: Targets`) of
`BiddableCampaignCriterion` entries carrying a `DayTimeCriterion` (both minutes `Zero`) and a
`BidMultiplier` `CriterionBid`; `msTargetCampaignCriterion` gained the optional `CriterionBid` for
it. The call goes through `postCampaignCriterions` and a failure is classified by
`criterionStepError`, so the schedule is fail-closed exactly like the exclusions and radii: a
campaign whose schedule did not land would serve at every hour. `adSchedules` joins the fields
(`CreateTargeting.fields`) that stop a create on a campaign found by name before its ad group.
The ids are recorded as `AdScheduleCriterionIDs`.

The windows run in the Microsoft Advertising ACCOUNT's time zone, not `CampaignInput.TimeZone`:
the create omits `AdScheduleUseSearcherTimeZone`, and Microsoft then reads day-time criteria in
the account's zone. The hours are sent as given, never translated; the comments, the result step
("in the Microsoft Advertising account's time zone, not the campaign's") and the API catalog
say so (#613 review).

The dispatcher (`internal/dispatch/microsoft_ad_schedule.go`) decodes the hours as `*float64`, so a
missing hour (0 is midnight) or a fractional one is refused on its own, refuses an explicit
`"bidAdjustment": null` from the raw entries (it would decode as 0; omitting it is still 0), and
gates the list behind
`MICROSOFT_AD_SCHEDULE_ENABLED`. Not verified live; not role-gated.

## Device, age and gender bid adjustments at create (#563 gap 8)

`CampaignInput.BidAdjustments` (`bid_adjustments.go`) holds three maps of segment name to whole
percent. `ValidateBidAdjustments` matches each key ignoring case against Microsoft's enum
(`DeviceName` Computers, Smartphones, Tablets; the five adult `AgeRange` values; `GenderType` Male,
Female), refuses a segment named twice, and holds devices to -100..900 and age and gender to
-90..900. Keys are visited sorted so a refusal is deterministic, and the result comes back in send
order: devices, ages, genders, each in enum order.

They are set on the CAMPAIGN, not the ad group the issue sketched: the one ad group inherits them,
and the campaign-criterion path already has the fail-closed outcome rules. On a campaign this run
created, `createBidAdjustmentCriterions` sends them in one `AddCampaignCriterions` call
(`CriterionType: Targets`) of `BiddableCampaignCriterion` entries with a `BidMultiplier`, right
after the ad schedule and before the ad group, through `postCampaignCriterions` and
`criterionStepError`. Microsoft requires all three `DeviceCriterion` types in the same add, so
`bidAdjustmentCriteria` expands any device request to Computers, Smartphones and Tablets (an
unrequested one at 0, no change); every result is checked and every id recorded, and the step
names the requested adjustments plus the devices sent at +0% (#613 review). Microsoft's `AgeRange`
enum misspells 35-49 as `ThirtyFiveToFourtyNine`; the public key stays `ThirtyFiveToFortyNine`
and `ageRangeWire` sends Microsoft's spelling (the other four adult ranges match the v13
reference as spelled). The `AddCampaignCriterions` response decode (`boundedGeoIDs` and
`boundedNestedErrorItems`) retains up to `maxCampaignCriterionResults` (64) ids and error
collections, covering a 49-window ad schedule (an entry with an explicitly null code and no other — `{"Code":null}`, `{"ErrorCode":null}` or both null, `codePairUnreadable` — makes the
outcome UNCONFIRMED even beside a coded rejection, keeping the returned ids); the geographic input limit stays `maxGeoTargets`
(30). Its error entries, at the collection and nested `BatchErrors` levels, are classified by
`nestedErrorState` with `audienceErrorCode`'s rule: a zero-code placeholder is not a rejection, an
unreadable code is one (never success), and an entry with an explicitly null code and no other is
UNCONFIRMED, while a key-less pair or null slot is index-aligned padding; the ad schedule, bid adjustments and geo criteria all share it (#613 review). The three keys join the fields that stop a create on a campaign found by
name. The ids are recorded as `BidAdjustmentCriterionIDs`.

The dispatcher (`internal/dispatch/microsoft_bid_adjustments.go`) refuses a value that is not an
object of numbers, checking each raw segment value for null first (encoding/json would decode a
null as 0, a real adjustment), and any of the three while `MICROSOFT_BID_ADJUSTMENTS_ENABLED` is off. Not
verified live. In particular it is unconfirmed whether Microsoft accepts an ADD of a device
criterion on a new campaign; a refusal would stop the create, fail-closed. Not role-gated.

## Multiple ad groups at create (`ad_groups.go`, #563 gap 12)

`microsoftConfig.adGroups` builds 1-5 ad groups under the campaign instead of the single one, each
with its own `nameSuffix`, keywords and responsive search ad copy (`AdGroupInput`); the
dispatcher attaches each group's negatives (ad-group level, `AddAdGroupNegativeKeywords`,
EntityType `AdGroup`) and remarketing lists afterwards. With no `AdGroups` the client takes the
single-group path unchanged: the same `createAdGroupAndAd` call, the same ad group name, and no
`adGroups` key in the result.

`validateAdGroups` runs inside CreateCampaign's up-front checks, before anything exists: the
suffixes (`ValidateAdGroupNameSuffixes`: 1-40 characters, a letter or digit, no control character
or `|`, no URL or credentials (nothing `redact.SnapshotText` would change, and no `scheme://` or
`www.` host, which the redactor keeps as written; a bare host such as `example.com` alone is
allowed, indistinguishable from a label like `Node.js`), unique by the composed name: compared after `sanitizeNamePart` with `strings.EqualFold`,
so suffixes differing only in case or spacing are refused), each composed name (`composeAdGroupName` plus ` | <suffix>`)
against the 256-character limit, at least one keyword per group, the copy, and each group's
display paths against the registration URL's domain. That display check also runs at the create
preflight (#613 review): `ValidateAdGroupDisplayURLs` (sharing `displayAuthority` and
`displayURLOverflow` with CreateCampaign) is called by `MicrosoftDispatcher.PreflightCreateBrief`,
the new optional `service.BriefCreatePreflighter`, which `Orchestrator.PreflightCreateBrief` runs
after `PreflightCreate` with the loaded brief (fail-open: it refuses only on
`ErrCreateConfigInvalid`), so an overflow is a synchronous 400.

`createAdGroups` calls `createAdGroupAndAd` once per group, in order, on a per-group copy of the
input, sharing the campaign-wide bid, flight, language and network. PARTIAL RULES (owner decision:
degraded success, no rollback): the first group failing returns today's partial and error; a later
group failing is recorded (`AdGroupResult.Status` `failed`, with the error), the remaining groups
are still built unless the context ended (`not_attempted`), and the result is returned without an
error; `FailedAdGroups` names those with no confirmed ad group of their own ("NOT created": create
them), `IncompleteAdGroups` names those whose ad group Microsoft confirmed before the ad or
keyword step DEFINITELY failed (the group exists upstream: finish its ad or keywords there, never
create it again), `UncertainAdGroups` names those whose ad group Microsoft confirmed but whose ad
or keyword step was UNCONFIRMED (`AdGroupResult.StepUnconfirmed`, set from `IsOutcomeUnconfirmed`
when an ad group id was recorded: a timeout or unreadable success leaves no `AdID` although the ad
may exist, so the step says to verify in Microsoft Advertising before adding anything, never "add the
missing ad"), and the dispatcher marks the campaign `created_degraded` with one step for each kind. A later group whose `AdGroupID` equals an earlier group's (it resolved to that ad group
by name, which the suffix check should already prevent) is recorded `failed` the same way, never
`created`, so the toggle, bid and keyword levers cannot address one ad group twice. The top-level `AdGroupID`/`AdID`/`KeywordIDs` are the first group's; `BidApplied`,
`FlightApplied` and `AlreadyExisted` hold only when they hold for every group.

`UpdateAdGroupChildrenStatus` sets one further group's ad group, ad and keywords without the
campaign. The dispatcher's toggle activates every further created group (narrowed to its live
keywords) BEFORE `UpdateCampaignAndChildrenStatus` opens the gate, and pauses them AFTER the gate
is closed (a failure there is logged; delivery is already stopped); it addresses only `created`
groups (`microsoftExtraAdGroups`), so activation never opens a partly built one. Once any
further group has activated, every later failure (a definite rejection of a later group or of
the first group; the keyword reads all run before the first write, so they are always definite)
is a partial toggle, returned as
`unconfirmedToggleError` without the `ErrCampaignNotProvisioned` sentinel. The service then holds
the lock for its cooldown and does not say nothing changed. An already-active campaign reaches
this loop too, so an activated group may already be serving. The bid lever
re-bids, and the keyword lever accepts (one per batch), every distinct group with a CONFIRMED
`AdGroupID` (`microsoftConfirmedExtraAdGroupIDs`), a `failed` one included: a group whose ad or
keyword step failed after Microsoft confirmed it still exists at the old bid with its confirmed
keywords (#613 review). A bid failure after the first group is UNCONFIRMED. A later group whose
create was ambiguous and confirmed no id (a timeout, a 5xx, or an accepted create with an
unreadable body, errNoID; `createAdGroupAndAd` marks its UNCONFIRMED steps with
`hierarchyStepUnconfirmedError` so `IsOutcomeUnconfirmed` agrees) is recorded `failed` with
`Unconfirmed`; while any is,
the bid lever first reconciles it (`reconcileMicrosoftUnaddressedAdGroups`): `FindAdGroupByName`
looks up its recorded `adGroupName` under the campaign (`createAdGroups` composes and records
every group's name up front, whatever its step returns; a legacy row with none recomposes it from
a sibling's recorded name and suffix via `SiblingAdGroupName`, and with no sibling to recompose
from the 409 says a retry will not clear it); found, its id is written into the result
(`unconfirmed` cleared, status still `failed`) and it is re-bid; definitely absent (a complete,
readable list without it), the flag is cleared — but only after
`microsoftUnconfirmedSettleWindow` (1 hour) measured from the row's `UpdatedAt` (never earlier
than the dispatch result that recorded the group; `CreatedAt` is the claim, before the create
ran), since a timed-out create can still commit; inside it, or with no `UpdatedAt`, absence keeps
the 409 (the dispatcher's `bidNow` clock is the test seam). Inside the window the refusal is a
`settlingBidWriteError`, which update-campaign-bid answers as a 409 saying it is temporary, with
the retry time first in a service-authored reason clipped to 200 runes (`safeErrSummary`). The reconciled result is persisted with the new
bid by update-campaign-bid's `ReplaceCampaign` (absence needs every listed entry to carry a
readable name: an entry with none, such as `{"Id":656}` or `null`, may be the group, so
`FindAdGroupByName` reports it unestablished via `lookupNamedEntityCounted`, and it first applies
`decodeTrusted`'s identity check (`identityjson.Check`) to the whole list, so an entry declaring
`Name` twice cannot stream as another name and hide the group; the create's find-first keeps
`lookupNamedEntity` unchanged, since Microsoft's duplicate-name refusal backs it) (the BidWriter contract now allows the adapter to
update `campaign.Result`), and dropped on any error. Only a lookup that cannot establish it (a
failed or unreadable read, a match with no usable id, an id another entry records, no recorded
name) keeps the `ErrBidUnwritable` refusal naming the entry, which a later retry can clear. The keyword lever needs no such rule: it acts only on a group the caller names, and an id
the row does not record is already refused. The monitor, metrics and keyword report are campaign-level.

Not verified live. Behind `MICROSOFT_AD_GROUPS_ENABLED` (default off); each per-group field also
stays behind its single-group flag, and a group's lists need `global_marketing_ops`
(`service.MicrosoftMarketingOpsInputs` names them `adGroups entry N audienceIds`).

## Conversion goals and conversion bidding at create (`conversion_goals.go`, #563 gap 7)

`microsoftConfig.conversionGoalIds` names EXISTING conversion goals on the shared account; this
service creates no UET tag and no goal (marketing ops owns both). `ValidateConversionGoalIDs`
holds the pure rules: at most 20, each the canonical spelling of a positive int64, no repeat.

`CheckConversionGoals` runs BEFORE anything is created, after the shared-list check: ONE
`POST ConversionGoals/QueryByIds` (`GetConversionGoalsByIds`) with every id and
`ConversionGoalTypes` set to every type, space-delimited (the monitor's precedent for a flags
enum): all eight v13 members, `Url Duration PagesViewedPerVisit Event AppInstall OfflineConversion
InStoreTransaction AppDownload` (the picker sends the same set, so no goal type is hidden). `ConversionGoals` must be index-aligned with the request; a null entry (Microsoft's "not
retrieved") or a goal whose status is not `Active` (an allow-list: `Paused`, `InActive`, `Deleted` or any
later status) is a `PreflightRefusal` naming the id. An
answer that cannot be believed (no array, a different length, an entry naming another goal) is a
plain error, as is a body the identity check refuses (a key declared twice, case variants included,
such as `{"Status":"Paused","status":"Active"}`), which last-key-wins decoding would otherwise read
as an Active goal. The answer is decoded with `decodeCappedList` capped at the number of ids (at
most 20), so an answer longer than the request stops decoding at the first extra entry rather than
allocating every one, and a `PartialErrors` entry naming no outcome is refused as for the pickers. Partial errors are not attributed: Microsoft documents that they do not follow the
request order, and the null entry already refuses the id. Either way nothing is created.

The ids are then sent as the new campaign's `GoalIds` (`msCampaign.GoalIds`). A campaign found by
name keeps its goals (a warning step); only goals THIS RUN set are recorded as
`CampaignResult.ConversionGoalIDs`.

`microsoftConfig.bidding` gains `strategy` `"maxConversions"` and `"targetCpa"` (with
`bidding.targetCpa`), resolved by the dispatcher's `microsoftConversionPlan` before the generic
`resolveBidding` (which still refuses both strategies, and the `targetCpa` key, on every other
platform; `checkBiddingShape` refuses the key outside `microsoftConfig`). Both are sent as
`BidSchemeMaxConversions` (`{"Type":"MaxConversions","TargetCpa":…}`, no `MaxCpc`): Microsoft
retired `TargetCpaBiddingScheme` for new campaigns and converts it to MaxConversions with the
target. `validateBiddingScheme` refuses MaxConversions with a `CpcBid` or with no goal, and a
target CPA under any other scheme. They are recorded as `automatic` bidding, so the bid lever
answers 409, as for MaxClicks.

`ListConversionGoals` is the picker read (`GET /projects/{project_id}/microsoft-ads/conversion-goals`,
the same call with no ids): every goal on the account, or `ErrConversionGoalsMalformed` (503) for
a null entry, an unusable or repeated id, more than 5,000 rows (decoded with `decodeCappedList`,
which stops decoding at the first row past the cap), any partial error, a `PartialErrors` entry naming no
outcome, or a key declared twice (the decoder's rules, described under the remarketing-list picker).

Not verified live, in particular `Campaign.GoalIds` (the reference describes it only as "A list of
goal IDs") and the JSON spelling of the `ConversionGoalTypes` flags. Everything is behind
`MICROSOFT_CONVERSION_GOALS_ENABLED` (default off; a 400 while off, re-checked in Dispatch; the
picker answers 400). `conversionGoalIds` also needs `global_marketing_ops`
(`service.MicrosoftMarketingOpsInputs`, pinned to the dispatcher by
`TestMicrosoftSharedAccountInputDetectionAgreesWithTheCreateGate`), and the picker route is on the
gateway's `marketing-ops-api` rule.
