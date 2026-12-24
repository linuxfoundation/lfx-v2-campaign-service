---
type: "Go Package"
title: "internal/platform/googleads"
description: "Google Ads API REST client: OAuth2 refresh-token auth, request layer with 429 retry, GAQL search (GA-1), PAUSED campaign creation via campaignBudget→campaign :mutate with the no-idempotency-key ambiguity contract (GA-2), Responsive Search Ad copy generation + redacted final-URL building (GA-3a), ad group + responsive search ad creation (Campaign->AdGroup->Ad, create-then-catch-duplicate idempotency, composite AdGroupAd resourceName) (GA-3b), a dispatcher-level status-toggle cascade over whichever serving resources the campaign actually has — the ad group/ad on Search, Demand Gen, Video and Display, the asset group on Performance Max — behind a channel-specific activation gate (GA-3c), keyword/audience-segment targeting on that ad group via adGroupCriteria:mutate, with ad-group-level targetingSetting keeping audience criteria observation-only rather than restrictive (GA-4), read-only campaign metrics via GAQL googleAds:search with a validated campaign id and window allow-list (GA-5), ad-account discovery — customers:listAccessibleCustomers plus manager (MCC) hierarchy expansion via customer_client, on an account-agnostic request path that validates only the manager id so a caller with no customer id yet can still enumerate; geo/location targeting from ISO alpha-2 country codes resolved to Google geo target constants, attached at campaign level for Search and ad-group level for Demand Gen (LFXV2-3283); project-scoped keyword-performance and age/gender/device audience reads plus atomic pause/remove keyword actions over adGroupCriteria:mutate, with a truncation-signalling row cap, per-dimension bucket aggregation, and resource-name verification on every applied mutation (LFXV2-2641); and a read-only campaign settings readback via GAQL with campaign_budget attributed from campaign, whose every field is optional so a setting Google did not return stays ABSENT rather than defaulting to zero (LFXV2-3067); and Search serving readiness — an optional manual CPC bid on the ad group (0 means unset, no default invented), an optional campaign flight window rendered into the v23 startDateTime/endDateTime request fields on both channels, and optional campaign-level negative keywords batched into one atomic campaignCriteria:mutate with negative:true, all three validated before the first paid mutate and each a no-op when absent; and Search campaign completeness — geo exclusions on both channels, raw geo target constant ids alongside country codes so a caller can target a city, region or postal code, Search-only proximity radius targeting, campaign-level language/ad-schedule/device/demographic criteria (of which Demand Gen takes languages on its ad group and ad schedules and device exclusions at campaign level, and refuses demographics) whose schedule bid modifier is pointer-typed so unset stays distinct from a value (0.1..10.0; 0 is a device-only exclusion), sitelink/callout/structured-snippet extension assets linked by the resource name the create returned, and multiple themed ad groups each carrying multiple responsive search ads that inherit the campaign-level fields PER FIELD, every one of them optional, refused on Demand Gen where it is a Search capability, and validated before the first paid mutate (LFXV2-2665); Demand Gen ad-group audience and language criteria — one existing Audience checked against this account, plus languages, in one atomic adGroupCriteria:mutate after geo (#459); and Demand Gen ad creation — an optional caller-supplied creative (marketing/square/portrait/tall-portrait/logo image URLs, 1-5 headlines and 1-5 descriptions refused rather than truncated, business name, call to action) whose locally-decidable half validates in the PURE preflight while its images are fetched by this service over a hardened credential-free transport (https only, no redirects, public-IP dial guard, 5 MiB cap, decoder-set format allowlist, geometry checked against the decoded image) and uploaded as base64 image assets still BEFORE the first budget mutate, then assembled into a PAUSED DemandGenMultiAssetAd whose asset ids are reported even when the ad create fails, refused on Search as the mirror of every Search-only field (LFXV2-2665); and selectable bidding with conversion selection — one of six UI-vocabulary strategies (manual-cpc, maximize-clicks, maximize-conversions, target-cpa, maximize-conversion-value, target-roas) resolved in the pure preflight into a single proto oneof carried by an anonymously-embedded biddingFields on both channel payloads, defaulting byte-identically to the legacy per-channel payloads, with a target CPA in micros and a target ROAS as a RATIO inside Google's own documented bounds, a CPC bid refused under any automated strategy at campaign or ad-group level, Demand Gen limited to the four strategies validateOnly probes accepted, its target CPA sent as a standalone targetCpa, and conversion actions applied on every channel as a campaign-level conversion goal after the create, one shared custom goal per action set with the campaign's goal config pointed at it and a failure reported as a partial result, replacing campaign.selective_optimization (bare ids qualified to the campaign's account, foreign-account names refused, duplicates deduplicated) alongside a strictly read-only ListConversionActions for building a picker (LFXV2-2665); and Performance Max campaign creation — a third channel whose creative is an ASSET GROUP rather than an ad (the assets first, then the group together with its assetGroupAssets links carrying an AssetFieldType in ONE atomic googleAds:mutate under a temporary group resource name, because Google refuses a non-retail asset group created on its own) created over two mutates against positional responses, with both marketing image shapes and a square logo required rather than reciprocal, headlines/long headlines/descriptions kept as three distinct asset field types, a PERFORMANCE_MAX shell that sends brandGuidelinesEnabled false explicitly so an account with Brand Guidelines on does not reject the create for unlinked business-name and logo assets after the budget has already been paid for, sends no networkSettings and bids maximize-conversions by default, with v23's removal of url_expansion_opt_out answered by opting out of FINAL_URL_EXPANSION_TEXT_ASSET_AUTOMATION through campaign.asset_automation_settings at create, so the opt-out ships with the campaign rather than waiting on a manual per-campaign toggle in the Google Ads UI, campaign-level geo as on Search, a PAUSED asset group, and an empty creative supported as a campaign that says NO ASSET GROUP rather than one that silently cannot serve (LFXV2-2665); and creative-URL containment across the three channels that carry caller-supplied URLs — Video is the exception, referencing a YouTube video by id and fetching nothing — every image-fetch error renders the URL through redactURLForError and wraps its cause in redactedCause so a signed query string reaches neither the message nor the *url.Error underneath it, every image asset (Display, Demand Gen, Performance Max, Search) is named from a hash of its bytes, never its source URL, because Google refuses an unnamed image asset and a URL-derived label would export the URL to Google as a permanent asset label (#491), a 64 MiB running total caps the whole creative rather than only each image, and a 5xx on the Demand Gen assets:mutate reports UNCONFIRMED rather than failed (LFXV2-2665); and Video (YouTube) — CREATION IS REFUSED, because the Google Ads API cannot create or mutate a Video campaign at all: CreateVideoCampaign returns the ErrVideoCreateUnsupported sentinel in its FIRST statement, before any request, so not one orphaned budget is stranded, while fetching, reporting, ADOPTION, the activation gate, the variant slot and monitoring are untouched — only creation is impossible; the cascade is RETAINED unexported, unreachable and still fully tested, preserving the channel's shape against the day Google supports it: a fourth channel whose shell is VIDEO/VIDEO_ACTION bidding maximize-conversions by default and accepting only that strategy or target-cpa, the narrowest set VIDEO_ACTION documents and one this client has NOT verified against the live API, whose creative is a VIDEO_RESPONSIVE ad built from YouTube video ids the caller already owns — no URL, no fetch phase and no network at all before the budget mutate, which is what lets the whole Video preflight stay pure — with 1-5 YouTube videos, 1-5 headlines (15), long headlines (90) and descriptions (70) each kept as its own asset field type and 0-5 call-to-action texts (10) where ABSENT means Google's default and empty means no text, campaign-level geo including proximity and the whole un-narrowed campaign-criteria set exactly as on Search, conversion actions accepted, keywords/audience segments/CPC bid/negative keywords refused, a PAUSED ad group as on every channel (#535) and a PAUSED ad over two mutates whose ids are reported even when the ad create fails, under a PAUSED campaign, and its own adoption slot so a VIDEO campaign is never filed as the default one (LFXV2-2665); and Display campaign creation — a fifth channel whose shell is DISPLAY with NO advertisingChannelSubType at all (the deliberate contrast with Video's pinned VIDEO_ACTION), a PAUSED DISPLAY_STANDARD ad group (#535) and a PAUSED responsive display ad whose longHeadline is a SCALAR rather than a list — the one place this channel's shape departs from its siblings — built from marketing, square marketing, logo and square logo images this service fetches over the same hardened transport BEFORE the first budget mutate, with a landscape AND a square marketing image each required and the two logo arrays capped at five combined (Google states both rules on ResponsiveDisplayAdInfo), 1-5 headlines (30), 1-5 descriptions (90), a required long headline (90) and business name (25) and an optional call to action, campaign-level geo including proximity and the whole campaign-criteria set as on Video, conversion actions accepted, user-list audience segments plus custom audiences, custom affinities and user interests on this account accepted as targeting criteria and bare-domain placement exclusions as campaign-level negatives (#462), several named ad groups each with its own creative and audiences, and user-list exclusions on the campaign and on a named ad group (#475), keywords/negative keywords/extensions/the Search ad-group list refused, five automated bidding strategies live-verified by a validateOnly probe on 2026-11-11 (#578, a target CPA sent as the standalone targetCpa), manual CPC with a per-ad-group CPC bid only behind GOOGLE_ADS_DISPLAY_MANUAL_CPC_ENABLED (C9), CONNECTED_TV refused as a named limitation of this client rather than of Google, and its own adoption slot (LFXV2-2665); and the remaining extension types — call, promotion and price assets created and linked by the same two-mutate account-asset shape as sitelinks, with vanity phone numbers refused because Google rejects them, both of a promotion's Google oneofs enforced locally (exactly one discount arm, at most one eligibility arm), a percentage sent as micros of a FRACTION so 25% is 250,000, the serving and redemption windows ordered INDEPENDENTLY because an offer may outlive the ad, 3..8 price offerings each carrying its own tagged and bounded destination, and the occasion/type/qualifier/unit enums checked for SHAPE only on the structured-snippet-header precedent — all SEARCH only, and location extensions left as a NAMED gap because they cannot be created through this API at all, image extensions having since arrived as the #477 Search campaign assets (LFXV2-2665); and lead form extensions — the seventh asset type and the only one that changes WHERE THE LEAD GOES, collecting the user's details inside Google rather than at the registration URL, at most ONE per campaign because Google links a single form and a second would be created as an asset and then refused at the link, with business name/headline/description/call-to-action description required and rune-bounded, at least one de-duplicated input-type field because a form collecting nothing cannot generate a lead, a post-submit headline and description that are ALL-OR-NOTHING while the post-submit button stands alone, the call-to-action/intent/field enums SHAPE-checked on the same precedent, and a REQUIRED privacy-policy URL run through validateServableURL — split out of buildTaggedFinalURL so one implementation decides what this client will send — validated and snapshot-reduced like every other caller URL but deliberately NOT UTM-tagged, since a policy read is not an ad click (LFXV2-2665). Plus the two post-create levers this client exposes without a create: an ad group max CPC bid write through adGroups:mutate carrying cpc_bid_micros under the create path's own 0.01-100,000 bound, sent retry-safe because re-applying the same amount converges, and confirmed by checking that the returned resource name is an adGroups name in this account and names the ad group that was asked for; and campaign-level negative KEYWORD criteria through campaignCriteria:mutate, which is ATOMIC with no partialFailure, so a GAQL read of the campaign's live negatives (REMOVED is excluded by default) runs first and a negative already present is reported as such rather than failing the whole batch (LFXV2-2665); and budget-name ADOPTION on all five creating channels — a CampaignBudgetError DUPLICATE_NAME at campaignBudgets:mutate no longer dead-ends the brief, because a non-shared budget left behind by a failed attempt has no Google Ads UI surface to delete it from and the composed name is deterministic, so the name would block that brief forever; instead the budget holding the name is looked up by GAQL and reused only after every scoping gate passes — it is in this customer, live, explicitly non-shared with an OMITTED sharing flag refused rather than read as false, DAILY/STANDARD/STANDARD so its amount means what the create meant, carries a positive amount, has reference_count 0, is confirmed unattached a second time from the campaign side because reference_count counts campaigns ACTIVELY using a budget and this client creates every campaign PAUSED, and is the only live budget of that name — with zero rows treated as a CONTRADICTION of Google's own refusal rather than a clean absence, an amount differing from the brief aligned through UpdateCampaignBudget and recorded in the steps rather than silently inherited, and a declined reuse leaving the previous already-exists refusal, its partial result and Performance Max's final-URL-expansion hedge exactly as they were (LFXV2-2665). ImageSlotCatalog() republishes the same per-channel image geometry the create path enforces -- built from the existing slot tables, never re-typed -- as a platform-agnostic creative.Catalog, including the shared marketing-image ceilings, Display's combined logo ceiling, the Search ad images' combined twenty (#538) and Demand Gen's reciprocal landscape-or-square requirement no per-slot minimum can express (LFXV2-2665). Search campaign assets and shared negative keyword lists (#477): square and landscape AD_IMAGE images, at most twenty together (#538), one square BUSINESS_LOGO and one BUSINESS_NAME text asset, fetched through the shared image pipeline before the budget mutate and created with their campaign links in ONE atomic googleAds:mutate under temporary asset ids, and EXISTING shared negative keyword lists attached by resource name through campaignSharedSets:mutate, never created or edited, with another account's set refused before the budget; both Search only, both under the partial-result and UNCONFIRMED contracts."
resource: "internal/platform/googleads"
tags:
  - platform-client
  - google-ads
  - oauth2
  - gaql
  - go-package
timestamp: "2026-07-18T00:00:00Z"
---

# internal/platform/googleads

Package googleads provides a Go client for the Google Ads API, ported from the
upstream TypeScript `google-ads-api` gRPC usage (`campaign-proxy.service.ts` /
`campaign-metrics.service.ts`) to a **REST** client that speaks the Google Ads
REST transport directly (`googleAds:search` / `:mutate`). REST — rather than the
official gRPC SDK — is deliberate so the client matches the meta/reddit/twitter/
linkedin clients' structure and avoids a large generated gRPC dependency.
Credentials and account configuration are injected via `NewClient`; the client
never reads the process environment.

## Auth

Google Ads auth is richer than a single Bearer token. `Credentials` carries the
OAuth2 `client_id`/`client_secret` + `developer_token` + `refresh_token`;
`AccountConfig` carries the `customer_id` (digits only) and an optional
`login_customer_id` (manager/MCC access). Every call sends the bearer access
token, the `developer-token` header, and — when set — the `login-customer-id`
header. The refresh-token→access-token exchange is coalesced with a single-flight
leader/follower (the token mutex is never held across the network call, and the
refresh runs on a `WithoutCancel`-detached context so one caller's cancellation
can't tear down a shared refresh). The OAuth response body is never echoed into
errors (it can carry the `client_secret`/`refresh_token` back).

**`WithCallerScopedTokenRefresh()` opts one client out of that detach.** Detaching is right for a
client that OUTLIVES a request and is shared by many: one caller's cancellation must not tear down
a refresh the other waiters are parked on, and the token it produces is reused long after that
caller is gone. Neither reason holds for the client `internal/dispatch` builds for a single
connection probe and drops — nothing else will ever read its cache, so the detached refresh buys
nobody anything while it OUTRUNS its caller, running on `googleAdsRequestTimeout`, which is longer than the bound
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

`doRequest` applies the repo's standard discipline: no-follow redirects
(unconditional, on a shallow copy so a supplied client isn't mutated), bounded
response reads (`maxResponseBytes+1`), and the pre-send (`isPreSendDialError`) vs
ambiguous (`transportError`) vs definite (`apiError`, status-only `Error()`)
classification. A definite refusal is also LOGGED once where it happens (#577): `doRequest`
writes "google-ads request refused" with the method, path, status and `google_errors`. It writes the
same line when a 429 with an over-long `Retry-After` aborts, adding `retry_after` (capped at 64 runes
and stripped, while the raw header still drives retry parsing).
`parseErrorSummaries` renders each of Google's errors as `<category>.<CODE>: <message> (<field
path>)`, at most 16, each message capped at 200 runes, the field path capped at 32 elements of at most 128
bytes each, and everything stripped of control characters. Before
this, `Error()` named only the method, path and status, and the orchestrator's "platform dispatch
failed" line said which step failed but never why. Google's text stays in the log only: `Error()`
and the job result are unchanged (#208). A rate-limited (429) **idempotent** call is retried up to
`retryMax` times with a bounded backoff honoring `Retry-After`; retry eligibility
is an explicit parameter (not the HTTP method) because GAQL `:search` is
POST-but-read-only — a `:mutate` create must NOT be retried (double-create risk).
A 400 whose only Google error code is `CONCURRENT_MODIFICATION` is the exception: Google refused
the whole mutate and applied nothing, and its remedy is to retry, so it is retried on every call,
creates included, with the same backoff and `retryMax` (#760). Those retries are not counted as
rate-limited ones, so they never make a later failure UNCONFIRMED. A refusal naming any other code
beside it is returned at once, and so is one whose code list reached the `maxRetainedErrorCodes`
parse cap, since a dropped code could be a real one. A backoff cut short by the caller's context
logs the refusal before returning it.
`customer_id`/`login_customer_id` are validated as digits-only before any request.

### A retried mutate's failure is UNCONFIRMED (#347)

`doRequest` returns only `(body, err)`, so its caller cannot tell a first-attempt
failure from one that followed a retry. That distinction is the whole outcome on a
mutate: a 429 is Google acknowledging **receipt**, and a `:mutate` carries no
idempotency key, so the rate-limited attempt may still have been applied. A later
definite refusal — including the `400` a second attempt can earn *precisely because*
the first one already took effect — proves only that the **last** attempt changed
nothing. Reporting it as "the platform was not modified" is then false, and on the
budget and bid levers it is false about money.

`doRequestCounted` is `doRequest` additionally returning how many attempts were
**answered with a 429 and retried**, so `0` means no earlier attempt can have been applied. A
`CONCURRENT_MODIFICATION` retry (#760) is not counted, because Google refused that attempt whole. `doRequest` and
`doRequestValidated` are thin delegations to the counted forms, so no existing caller
changed. `retriedUnconfirmed(what, retries, err)` is the single place the rule is
applied, and it wraps in `retriedUnconfirmedError` (`Unconfirmed() bool` → true,
`Unwrap()` keeping the final `*apiError` reachable) only when **all three** hold:
`err != nil` (a success is confirmed however many 429s preceded it), `retries > 0`
(an unretried `400` stays exactly as definite as it was), and
`!IsOutcomeUnconfirmed(err)` (an error already ambiguous by shape — 5xx, exhausted
429, transport timeout — or already carrying one of this package's explicit markers
needs no second layer).

One consequence of the third clause reads wrong at a glance and is deliberate: an
`errRequestNotTransmitted` failure on a **later** attempt reports `NotAttempted()`,
which makes `IsOutcomeUnconfirmed` return false, so it **is** wrapped. "Not attempted"
is true of the attempt that failed; attempt 0 was transmitted and answered 429. That
marker is already gated on `attempt == 0` for exactly this reason.

Five of the six idempotent mutating call sites are routed through the counted form —
`assetGroups:mutate` (`pmax_creative.go`), `adGroups:mutate` in the status cascade
(`adgroup_ad.go`), `campaignBudgets:mutate` (`budget_update.go`), `adGroups:mutate` for
the CPC bid (`bid_update.go`) and `campaigns:mutate` (`campaign.go`). The sixth,
`adGroupAds:mutate`, is deliberately left on `doRequest`: every failure there is already
wrapped in `partialCascadeError`, which reports `Unconfirmed()`, so the wrap would be a
guaranteed no-op. Every CREATE passes `idempotent=false` and is never retried on a 429 (only a
`CONCURRENT_MODIFICATION`-only 400, which applied nothing, is retried; #760), and reads
have no commit to be ambiguous about. This mirrors the `reddit`, `twitter` and
`microsoft` clients, which already carry the same type and gate.

## GAQL search

`gaqlSearch` runs a cursor-paginated GAQL query (POST) with a repeated-token guard,
a page cap, and BOTH an aggregate-row cap and an aggregate-byte cap so a many-page
result can't OOM the service. The byte cap counts each page's FULL raw payload
(not just result rows), so it also bounds the retained nextPageToken strings — a
row cap alone doesn't bound memory, so the byte cap is the real memory guard.

**GAQL gotcha:** in API v23, `campaign.start_date` / `campaign.end_date` were
replaced by `campaign.start_date_time` / `campaign.end_date_time` — the old fields
are rejected as unrecognized.

### Interpolating free text into a query

Until campaign lookup, every GAQL query here interpolated a digits-only id (`customerIDRE`) or
a closed allow-list value (`validMetricsWindows`), so nothing needed escaping. A campaign
**name** is the first genuinely caller-controlled string to reach a `WHERE` clause.
`gaqlStringLiteral` renders it single-quoted, escaping backslash **first** and then the quote —
the reverse order re-escapes the backslash the quote escape introduced and releases the quote.

It rejects only **NUL, LF and CR**, exactly what Google Ads prohibits in `Campaign.name`. A
blanket "reject every control character" rule is wrong here and was corrected in review: this
lookup serves **adoption**, whose targets never passed through `sanitizeNamePart`, and Google
accepts TAB, U+2028/U+2029 and zero-width joiners — rejecting one answers "no such campaign"
about a campaign that exists. (`unicode.IsControl` covers category **Cc only**, so the line
separators slip past it and invite an explicit check that over-rejects twice over.) Allowing
them risks nothing: the query rides in a JSON body that `encoding/json` escapes.

**Invalid UTF-8 is the one rejection that is not about what Google forbids.** It is about what
*this process* would change. `encoding/json` substitutes U+FFFD for each malformed byte and
returns **no error**, so a name carrying one is silently rewritten between the guard and the
wire: the query asks about a name the caller never passed, and its inevitable miss is reported
as the clean `("", nil)` absence that licenses a create. Nothing downstream catches it — the
rune loop sees `utf8.RuneError`, which is none of NUL/LF/CR; the length check counts it as one
rune; and the row-level name re-check needs a row, which a query that matches nothing does not
return. Rejecting costs no reachable lookup either, since Google Ads' JSON and proto surfaces
both require valid UTF-8, so no stored campaign name can contain a malformed byte. The general
form: *an encoder that lossily repairs its input is a silent query rewriter, and a fail-closed
lookup must validate against what will actually be transmitted, not what it was handed.*

**A repeated JSON key is a self-disagreement the decoder settles for you.** RFC 8259 leaves
duplicate object keys undefined and `encoding/json` keeps the LAST one, so a row reading
`{"id":"999","id":"555","resourceName":"customers/1/campaigns/555"}` decodes as campaign 555,
agrees with its own resource name, passes every identity guard, and is returned as a confirmed
lookup — while the same bytes also identify 999 to any reader following the equally-permitted
first-wins convention. Every other guard on these two paths exists to refuse a row that
contradicts itself; this is the one contradiction the decoder resolves silently rather than
reporting. `hasDuplicateKeys` therefore walks the raw bytes before `Unmarshal` on **both**
lookup paths, and it walks the WHOLE row, not just the fields this client reads: a duplicate
anywhere is evidence the producer is not emitting what we think it is, and the selected-field
set changes over time, so a guard scoped to today's fields would quietly stop covering
tomorrow's. Malformed JSON reports false and defers to `Unmarshal`, whose error is the better
diagnostic.

**Sameness is the decoder's, not the bytes'.** `encoding/json` prefers an exact tag match and
falls back to a CASE-INSENSITIVE one, so `{"id":"999","ID":"555"}` assigns the same field twice
and leaves 555 — two contradictory ids and no repeated key for a byte-comparing guard to see.
Keys are therefore folded (`foldKey`) before comparison, including the two runes the decoder
special-cases, KELVIN SIGN and LATIN SMALL LETTER LONG S, which simple-fold onto `k` and `s`.
Folding cannot over-reject here: Google's JSON is lowerCamelCase throughout, so no legitimate
object carries two keys differing only in case.

**The guards also run on the ENVELOPE, and there the reason is stronger.** The row checks run
on rows the envelope has already produced, so no row guard can see a corruption that destroys a
row on the way out. `{"results":[<campaign 555>],"results":[]}` is that corruption: last-wins
leaves zero rows, the guard loop never executes, and what reaches the caller is a clean,
trustworthy absence — the one answer a fail-closed lookup must never manufacture, because its
callers read an absence as a licence to create a real paid campaign. A duplicated
`nextPageToken` silently truncates or redirects pagination the same way. `gaqlSearchForCustomer`
therefore runs `utf8.Valid`, the surrogate scan and `hasDuplicateKeys` on the raw page before
decoding it, which covers every GAQL reader in the package rather than the two lookup paths.
Neither of the first two can over-reject a page: invalid UTF-8 bytes make the document malformed
per RFC 8259 §8.1, and Google Ads cannot store an unpaired surrogate in any field. The per-row
checks stay where they are — they name the campaign in their diagnostics, which the envelope
check cannot.

The name is queried **verbatim**, no `TrimSpace`: trimming is a no-op for the create path
(`composeName` already trims), so it only ever alters adoption, answering `"  foo  "` with the
campaign named `"foo"`. `TrimSpace` only *detects* whitespace-only input. Anything new
interpolating free text into GAQL must go through the helper.

## Campaign lookup by name

`FindCampaignByName` returns the id of the single live campaign with exactly that name. The
fail-closed logic mirrors the other clients' lookups (meta's `findCampaignByName`, linkedin's
`findMatch`, twitter's and microsoft's) because callers make the same decision from the
result. It is the first one **exported** — the others are called only from inside their own
create path; this one is exported because `GoogleAdsDispatcher.Dispatch` calls it before
creating, to adopt a campaign that already carries the composed name rather than create a
second paid one (LFXV2-3042). Since #786 a convention-named create adopts through
`FindOwnCampaign` instead, which adds the identity-label check (below).

Adoption is **opt-in** — `googleAdsConfig.adoptExisting`, default `false` — and the default
is a correctness property, not a convenience. `ComposeName` is deterministic in
Project/EventName/NameSuffix and does not change when the local campaign row is soft-deleted,
while `getCampaignByPlatformQuery` excludes deleted rows. So after a documented delete the
orchestrator reads the pair as "never dispatched" and re-enters `Dispatch`; an unconditional
lookup would there re-attach to the still-live upstream campaign the delete walked away from
and persist the new request's budget/config against it while pushing nothing upstream. With
the flag off, that dispatch goes down the create path. There the client's pre-write campaign
check (#540, below) finds the live campaign and returns a retained `campaign_name_taken`
partial without writing anything. That is visible, which the silent rebind is not. An adopted row is persisted `created_degraded`, never `created`: nothing was wired
upstream (no budget, no ad group, no ad, and not this request's config), the same reason
`twitter.go` degrades its `Reused` case.

| outcome | result |
|---|---|
| exactly one live (`ENABLED`/`PAUSED`) match | `(id, nil)` |
| no live match — only `REMOVED` rows, or none | `("", nil)` — a clean, trustworthy absence |
| more than one match | `("", error)` — ambiguous, never a silent pick |
| a row whose name is **not** the queried name | `("", error)` — the filter was not honoured |
| unrecognised status (`UNSPECIFIED`, `UNKNOWN`, empty) | `("", error)` |
| unverifiable (undecodable row, no usable id, non-canonical id, malformed or cross-customer resource name, identity fields that disagree) | `("", error)` |

**Why absence and ambiguity must differ.** The one caller acts destructively on an absence.
`("", nil)` is not reported upward as "nothing to adopt" — `Dispatch` **falls through to
`CreateCampaign`** on it, so a verified absence is a licence to create and a false absence
produces a **duplicate paid campaign**. An arbitrary pick binds a brief to the wrong one. Two live campaigns sharing a name is **anomalous, not routine** — v23 rejects a
mutate whose name another `ENABLED`/`PAUSED` campaign holds (`DUPLICATE_CAMPAIGN_NAME`) — so
this branch fail-closes on a response that should not be possible. Rows are deduplicated by id
first, so one campaign on several rows is not ambiguous.

The name filter and `REMOVED` exclusion are applied **server-side** (a miss costs one page
instead of an account walk) and **re-checked client-side** — not redundant, since an injected
query still returns 2xx rows for OTHER campaigns. **The disposition matters as much as the
check:** a name mismatch is an **error**, never a skip, because skipping every injected row
leaves `("", nil)` — *a skip that reduces an unverifiable response to a clean absence is a
false-absence bug.* Status is the deliberate asymmetry: `REMOVED` **is** a per-row skip,
because a tombstone is unadoptable — but only once you know it IS a tombstone of some
identifiable campaign. `campaignRowIdentity` validates the id and resource name BEFORE it
reports `live == false`, so "however it arrived" describes the STATUS, not the row: a
`REMOVED` row with a malformed, cross-customer or self-disagreeing identity is an error like
any other, because such a row is not evidence that anything was removed. Skippability is a
property of an identified tombstone.

Identity is validated **whenever present**, not only as a fallback: both fields are selected,
so both are evidence of what the row is, and a malformed or cross-customer resource name beside
a plausible id — or two fields naming different campaigns — errors. The shape check is the full
documented one (`customers/{this account}/campaigns/{digits}`), **not** `resourceID`, which
returns the trailing segment: right for a mutate response we issued, wrong here, where it reads
`garbage/4242` as `4242`.

Presence is tested on the **raw** field. Trimming it first would fold a whitespace-only
resource name into "field absent" and let the row be adopted on its id alone — a row whose two
selected identity fields do not agree, accepted as though only one had been asked for. Absent
and present-but-garbage are the distinction the guard exists to draw.

**Digits-only is not the id test.** Both ids go through `canonicalCampaignID`, which requires
the canonical base-10 spelling of a **positive int64** — the type Google exposes campaign ids
as. `customerIDRE` (`^[0-9]+$`) is the package's *interpolation-safety* matcher and passes
`"0"`, a value past `math.MaxInt64`, and `"007"`. The last is the one with teeth: `"007"` and
`"7"` are one campaign to the server and two strings to the identity comparison, so a string
compare reports a disagreement that does not exist — or an agreement between two spellings only
one of which is real. Canonicalising collapses the spellings, so the comparison is about
campaigns. `campaign.id` is also **not** trimmed: a padded value is a malformed row, and
`TrimSpace` would answer with campaign `4242` for a response this API does not produce.

A JSON `null` is refused at **three** levels: `gaqlSearch` rejects a top-level `null` body,
`results` decodes through `searchRows`, and `nextPageToken` decodes through `pageToken`. Each
would otherwise unmarshal without error into a zero-valued field, indistinguishable from a
genuine response, therefore a licence to create. An **omitted** key stays legal at every
level: `{}` and `{"results":[]}` are Google's own empty page, and a final page omits the
cursor.

The cursor case fails by a different route and is worth stating separately. `"nextPageToken":
null` decodes to `""`, which is exactly the value the pagination loop reads as "that was the
last page". The result set is not empty and is not misread as empty — it is read as
COMPLETE, and paging stops at page 1. A campaign on page 2 is then reported absent, and
`FindCampaignByName` treats absence as a licence to create a duplicate PAID campaign. Same
false absence as the other two, reached by silent truncation rather than by an empty page.
proto3 JSON emits an unset string as `""` or omits it and never emits `null`, so refusing it
costs nothing a conformant server would send.

## Campaign lookup by id

`GetCampaign` is the by-id counterpart of `FindCampaignByName`, and exists for **verify
before bind**: an operator supplying a campaign id is shown what that id resolves to *in this
account* before any binding is written, rather than having the id stored and the mismatch
discovered at dispatch time. It returns a `CampaignRef{ID, Name, Status}` — the name and
status are there because the decision is a human one; an id alone is not confirmable.

| outcome | result |
|---|---|
| one live (`ENABLED`/`PAUSED`) campaign with that id | `(ref, nil)` |
| no such campaign, or only a `REMOVED` one | `(nil, nil)` — a clean, trustworthy absence |
| a row for a **different** campaign | `(nil, error)` — the id filter was not honoured |
| the same id returned twice with different details | `(nil, error)` |
| unverifiable (undecodable row, unrecognised status, bad identity fields) | `(nil, error)` |

A `REMOVED` campaign reads as an absence here exactly as it does by name: the id names a real
record, but not one a brief can be bound to, and "you cannot adopt this" is what the caller
needs either way.

**The row-level checks are shared, not duplicated.** `campaignRowIdentity` answers "which
campaign is this row, and is it adoptable" for both entry points. Duplicating them would let
the by-id path become the lenient one, which is the worse direction to drift — a caller
handing over an id is about to attach real spend. `live == false` is returned for `REMOVED`
alone, the one skippable state; every other unrecognised status is an error, per the
enumerate-and-default-deny rule above. And it is returned only AFTER identity is
established — status is read last, so a tombstone whose identity does not check out errors
rather than skipping. Callers may rely on `live == false` meaning "this identified row is
unadoptable", never "there was something here, unclear what".

**The caller's id is validated as an identity, not merely as safe text.** `canonicalCampaignID`
runs *before* interpolation, so `"0"`, a value past `math.MaxInt64` and the leading-zero
spelling `"007"` are all refused despite being digits. `"007"` is why rejecting beats querying:
it matches campaign 7 server-side and would then trip the filter-not-honoured check, reporting
a confusing conflict for what is really a malformed request. `campaign.id` is an int64 in GAQL,
so the value is compared **unquoted** — quoting it would make this a string comparison against
a numeric field — and no escaping question arises, because the value has been proven to be
nothing but digits.

`GetCampaign` deliberately does **not** report whether the campaign is already bound to some
other brief. That is this service's own state, not Google's, and answering it from here would
be answering a database question with an ad-platform call.

## Campaign creation (GA-2)

`CreateCampaign` (in `campaign.go`) creates a PAUSED search campaign as two
sequential `:mutate` calls: `campaignBudgets:mutate` (a non-shared `STANDARD`
budget, `amountMicros` = budget × 1,000,000) then `campaigns:mutate` (status
`PAUSED`, `advertisingChannelType` `SEARCH`, referencing the budget's
`resourceName`, and a bidding strategy resolved in the preflight — `manualCpc {}`
by default, because a broker can't assume conversion tracking, which
`maximizeConversions` requires; see **Bidding strategies and conversion actions**
below for the five other strategies a caller may name). The
`CampaignInput.Budget` field is denominated in the ad ACCOUNT's currency, NOT USD —
Google interprets the resulting `amountMicros` in the account's own currency and
the client does no FX conversion, so a value of 50 is 50 of whatever the account is
denominated in. (The field was renamed from `BudgetUSD`, which implied a conversion
this client does not perform; mirrors the meta client's `Budget`.) The
campaign create also sets `containsEuPoliticalAdvertising:
DOES_NOT_CONTAIN_EU_POLITICAL_ADVERTISING` — v23 REQUIRES this on every create
(omitting it fails with `FieldError.REQUIRED`, and since 2026-04-01 an account with
any undeclared campaign has ALL mutate calls rejected). v26 makes it optional for some
campaigns that do not target the EU; it is still sent on every create (#996). It also sets
`networkSettings` with `targetGoogleSearch: true` (search/content networks
explicitly false): a SEARCH campaign that targets NO network — which is what an
omitted `networkSettings` resolves to (proto3 bools default false) — is rejected with
`CampaignError.CAMPAIGN_MUST_TARGET_AT_LEAST_ONE_NETWORK` AFTER the budget mutate has
committed, an avoidable orphan. Google Search only is the conservative default for a
PAUSED broker shell; `targetSearchNetwork` (Search partners, which requires
`targetGoogleSearch`) is sent true only when the caller sets `CampaignInput.SearchPartners`
(#457), and that field is refused on every other channel. (Search is not the only channel that sends this field — Display does too, and the
other three reject it; see the Display section for the full matrix.) Both resource ids are
surfaced (`campaignBudgetId` + `campaignId`) via `firstResourceName`, which decodes
`results[0].resourceName` and returns both the resource name and its trailing-id
segment. It errors when the body is malformed, carries no result/resourceName, OR
the resourceName is present but MALFORMED (e.g. `customers/1/campaigns/` or
`noslash`) such that no id can be extracted — accepting a present-but-malformed
name would let creation continue with an empty, unreconcilable id (or report
success with a blank id), so it is treated as UNCONFIRMED like the no-resourceName
case. Between the two calls, if the
caller's context is already done, the campaign `:mutate` is skipped and the created
budget is returned as a reconcilable partial rather than fired on a dead context.

Input is validated up front, before any paid `:mutate` call: the budget must be
finite (NaN/Inf rejected — NaN passes every ordered comparison, so it would
otherwise slip through and create a zero-unit budget) and must round to a positive
`amountMicros` (a sub-micro value like 0.0000001 is > 0 but converts to 0 micros);
and BOTH Project AND EventName must be non-empty (independently — mirrors the
meta/twitter/reddit clients). `CampaignInput.EventSlug` (plus the newer
`RegistrationURL`/`Headlines`/`Descriptions` fields) feeds the GA-3 ad-group/ad
step below — the campaign `:mutate` itself still ignores them. Project is the canonical attribution key the data
pipeline parses out of the campaign name, so a campaign with only one segment is
mis-attributed, not just "less descriptive". Caller-supplied name segments are
sanitized (`sanitizeNamePart`) to strip the `|` delimiter AND any control character
(incl. NUL — v23 forbids NUL/LF/CR in `Campaign.name`; `strings.Fields` only folds
whitespace control chars, so NUL is mapped to a space explicitly) before composing,
so a raw `|` can't inject extra pipe-fields (breaking name-based
attribution/reconciliation that splits on `|`) and a control char can't reach a paid
`:mutate` as a guaranteed-invalid name.

The composed name is length-validated against **per-entity** limits IN THEIR OWN
UNITS, not a single shared number (verified against the v23 System Limits table +
RPC field references): `CampaignBudget.name` is 1..255 UTF-8 BYTES (`len`), and
`Campaign.name` is up to 256 CHARACTERS (`utf8.RuneCountInString`,
`StringLengthError.TOO_LONG`). The unit difference is load-bearing — a multibyte name
hits the budget's byte ceiling sooner than 256 characters — so `validateEntityName`
is told the measured length and unit per name. Both are validated before either
`:mutate`; the budget name is composed+checked first, so its 255-byte cap is the
binding preflight guard for an ASCII name, and an oversized name never wastes a paid
call or orphans a budget.

Because `:mutate` has NO idempotency key, a blind retry double-creates. So every
create outcome is classified: an ambiguous failure (a mutating 3xx/5xx `apiError`,
a mutating **429** — `doRequest` deliberately does NOT retry a non-idempotent 429
because the throttled request may already have committed — a `transportError`, or a
2xx with no `resourceName`) is reported UNCONFIRMED (verify before retrying) with a
partial result carrying whatever exists so an orphan is reconcilable. The partial
carries BOTH deterministic names (`CampaignName` and `CampaignBudgetName`) alongside
any known ids. Before attachment the two names DIFFER (`LFX | Budget | …` vs `LFX |
Search Campaign | …`), so a caller reconciling a possibly-orphaned BUDGET **at the
budget stage** (no id yet) uses `CampaignBudgetName`. IMPORTANT: once the campaign
attaches, a non-shared (`explicitlyShared=false`) budget's name SYNCHRONIZES to the
campaign name — so at a CAMPAIGN-stage ambiguous failure the budget's current name is
unknown (it may already be `campaignName`). That is exactly why the budget-stage
partial also carries `CampaignBudgetID`: past attachment, reconcile the budget by ID,
not by its original name. A definite 4xx means only THAT `:mutate` was rejected — for a
campaign-create 4xx the budget from the first mutate still exists, so the partial
carries `campaignBudgetId` for reconcile/cleanup (it is NOT "nothing was created"
overall). Before the FIRST mutate, an already-cancelled context is caught explicitly
(`ctx.Err()`) and returns a clean `(nil, err)` — otherwise, with a cached OAuth token
the cancellation would only surface inside `httpClient.Do` as a `transportError` and
be mis-reported as UNCONFIRMED, implying a budget might exist when nothing was sent.
`createOutcomeAmbiguous` (5xx/429/transport always; 3xx only on a mutating method),
`isDuplicateBudgetNameErr` (a 4xx `CampaignBudgetError.DUPLICATE_NAME`), and
`isDuplicateCampaignNameErr` (a 4xx `CampaignError.DUPLICATE_CAMPAIGN_NAME` — a
DIFFERENT code from the budget's) drive this: a retry with a stable `NameSuffix`
that collides on the family-appropriate duplicate code is surfaced as
already-exists (reconcile by name). Error codes are parsed from
`error.details[GoogleAdsFailure].errors[].errorCode` (a single-key category→enum
object) from the FULL error body in `doRequest` and retained on
`apiError.ErrorCodes` — NOT re-parsed from the truncated `apiError.Body` (a real
Google error JSON exceeds `maxErrorBodyChars`, so parsing the truncated snapshot
would silently drop the codes). Codes are length/count bounded; the raw body is
never surfaced by `apiError.Error()`. Composed names are deterministic (`LFX |
<kind> | Project | Event | NameSuffix`, with `StageToken` and `Tactic` as their own
segments before the suffix when set — a labelled campaign, cs-2) so a retry with the
same inputs collides on the duplicate code rather than double-creating. The
dispatcher passes `NameSuffix` = the brief id on slot 1 and `<brief id>-<n>` on slot
≥2, so a second campaign's budget, campaign and Search ad group names never equal the
first's. With a caller's `NameBase` (`googleAdsConfig.campaignName`, #697) the head is that
convention name instead: the campaign is `<base> | NameSuffix`, and the budget and ad group keep
their kind (`<base> | <kind> | NameSuffix`) so the three stay distinct; the stage and tactic segments
are left out, since the convention carries funnel and targeting. The dispatcher then passes the brief
id's first 12 hex characters, `-<channel>` on every channel but Search, and `-<n>` on slot ≥2 as the
suffix (`googleAdsNameSuffix`); `HasNameBase` is the one test both sides use for "a name was sent".
Length refusals name `campaignName` as the field to shorten. Since #786 a convention-named
campaign's OWN name is the base alone (8 segments, no suffix, so utm_term carries no tail either):
the dispatcher also sends `IdentityLabel` = `lfx:<brief-id>:<channel>:<slot>` (only while
`GOOGLE_ADS_CLEAN_CAMPAIGN_NAMES_ENABLED` is `"true"`; without it the client composes the
suffixed name and looks it up by name alone, as before #786, then refuses, by name alone and with
no label call, a create whose bare `campaignName` is held by a live campaign: `cleanNameHeldError`,
so turning the flag off never runs a second campaign beside a clean-named one), and identity moves to
that Google Ads label (`campaign_identity.go`). The budget and ad group names keep the suffix. Before
the first write `refuseIfCampaignExists` runs `findOwnCampaign`, which only reads: the pre-#786
`<base> | <suffix>` name first (an older row's retry; ours when it carries no LFX label or this
slot's), then the clean name, which is this attempt's own only when it carries this slot's label.
Any other holder (no LFX label, or another brief's or slot's) is refused with an operator-safe
`PreflightRefusal` naming the campaign id and the label an operator can attach if it is this brief's.
A label row with no name fails the read rather than counting as "no label". The label is found or
created (`labels:mutate`) and attached (`campaignLabels:mutate`, confirmed only by the exact
`<campaign>~<label>` resource name) as the first step after the campaign; a failure there returns
the campaign as a partial (`campaign_created_setup_incomplete`), whose row keeps the id for
reconciliation, which needs no label. Nothing claims an unlabelled campaign of the clean name. The
pre-#786 name still matches an unlabelled campaign, as before #786, and a `campaignName` whose last
segment has a suffix shape (`legacySuffixShape`, or the full brief id `briefIDSuffixShape`) is refused so no clean name can equal another
brief's legacy name. Ownership rests on the label name, so anyone with write access to the account
could forge it; account users are trusted operators.
adoptExisting uses the same lookup (`FindOwnCampaign`). REMOVED campaigns never match; whether
Google counts them toward DUPLICATE_CAMPAIGN_NAME is unprobed, so that refusal on a labelled create
says a removed campaign (or a concurrent same-name create) may hold the name and that the
unattached budget accrues no spend (`duplicateCampaignNameHint`).
A second slot or channel sent the same convention name is refused, not given a marker (#786; LF Ads'
answer pending). Microsoft's `composeName` keeps its suffix for now. NOTE: a non-shared
budget's name syncs to the campaign name once attached; Google does NOT document
that the original budget name is then freed for reuse, so for at-most-once retries
callers should pass a stable-per-logical-campaign `NameSuffix` (which makes the
retry collide on `DUPLICATE_NAME`) rather than relying on name reuse.

### Campaign existence check before the first write (`campaign_precheck.go`, #540)

The budget-name key holds only until a campaign attaches. After that, Google renames the
non-shared budget to the campaign's name, so after a create that SUCCEEDED nothing carries
the composed budget name. A retry's `campaignBudgets:mutate` is accepted, a second budget is
created, and the duplicate surfaces one step later as `DUPLICATE_CAMPAIGN_NAME`. The
2026-11-06 #518 probe left budget `16011237348` (5.00/day, `reference_count 0`) exactly this
way, reported as `campaign_name_taken` carrying the new budget's id. A budget-name lookup
can't close this: the budget of interest no longer has the name, and the new create is never
refused.

So every creating channel (`campaign.go`, `demandgen.go`, `display.go`, `pmax.go`, `video.go`)
calls the shared `refuseIfCampaignExists` immediately before its first write. That is after
the preflight and the image fetch, and before Demand Gen's demographic Audiences and the
budget. It runs the same read-only `FindCampaignByName` the dispatcher's adoption uses:

- **No live campaign of the composed name.** The create proceeds exactly as before. The
  DUPLICATE_NAME reuse, the ambiguous-create resolution and Audience reuse by name are
  unchanged.
- **A live campaign.** `GetCampaignSettings` reads its attached `campaign_budget.id`, and the
  create returns the channel's name partial with `CampaignBudgetID` set to that budget and
  `CampaignID` left empty. The error is `campaignExistsBeforeCreateError`, which
  `CreateOutcome` classifies as `campaign_name_taken`, the same token as Google's own
  `DUPLICATE_CAMPAIGN_NAME`. **No mutate of any kind is sent.** The client never adopts. Binding
  the brief to that campaign stays the dispatcher's decision, behind `adoptExisting`.
- **Anything unverifiable.** This covers a failed or untrustworthy lookup, a campaign whose
  budget can't be read, or one removed between the two reads. The result is `(nil, err)`: a
  pre-create failure, so the claim is released and a retry asks again. Going ahead would
  rebuild the orphan the check exists to prevent.

The cost on the ordinary path is one GAQL search per create. Tests that aren't about the
check answer it through `noExistingCampaignTransport` (`campaign_precheck_test.go`), so fakes
that count or order their searches see the same requests as before.

### Budget-name adoption on DUPLICATE_NAME (`budget_lookup.go`)

`DUPLICATE_NAME` used to be terminal for a brief. The budget name is this client's
idempotency key and `ComposeName` is deterministic, so every later dispatch of the same
brief recomposes the same name and is refused again — and a budget created with
`explicitlyShared=false` and no campaign on it appears in **no** Google Ads UI surface
(Shared Library → Budgets lists only explicitly-shared budgets; with no campaign there is
no campaign row to open it from; change history is read-only). There is no manual cleanup
path, so the name stays taken forever. That is the state the 2026-10-16 and 2026-10-20
Performance Max dispatches left behind.

`reuseBudgetAfterDuplicateName` is the single entry point all five creating channels
(`campaign.go`, `pmax.go`, `display.go`, `demandgen.go`, `video.go`) call from that arm.
It ADOPTS the budget holding the name instead of failing — but only after
`findReusableBudget` proves, from the account rather than from the argument, that the
budget is one this brief may spend from.

The search and the gates live in `findBudgetByName`, which has three exits —
`(budget, true, nil)`, a clean `(nil, false, nil)` for zero rows, and `(nil, false, err)`
for everything else. `findReusableBudget` is a thin wrapper over it that owns the one
judgement that belongs to the DUPLICATE_NAME caller alone: zero rows there is a
CONTRADICTION (Google says the name is taken and the account says it is not; both cannot
be true), so the wrapper turns the clean absence into an error. Every OTHER gate failure
is reported as an error by the core itself — a budget that exists but is shared, attached,
wrong-shaped or unreadable is never `(nil, false, nil)`. That is what makes the clean
absence safe for the second caller below: absence means the account was read successfully
and held no such budget, never that a gate was quietly skipped.

| gate | why refusing is the only safe answer |
|---|---|
| exactly one live row of that name | two live budgets sharing a name is anomalous — the worst moment to guess |
| identity before status | a cross-customer, self-disagreeing or non-canonical row identifies no budget here; the returned `resourceName` is REBUILT from our customer id, never echoed |
| `explicitly_shared` present **and** false | an OMITTED field is refused rather than read as false — a shared budget is a Shared Library object other campaigns draw on |
| `period`/`delivery_method`/`type` all `DAILY`/`STANDARD`/`STANDARD` | the create sends no `Period`, so only this shape means what the create meant; a `CUSTOM_PERIOD` budget holds a whole-flight cap in a different field |
| `reference_count` parses and is 0 | a budget with a campaign on it is being spent from |
| a second, campaign-side check (`campaign.campaign_budget = <ours>`) finds no live campaign | `reference_count` counts campaigns ACTIVELY using the budget and this client creates every campaign PAUSED — the shape that phrase is least clear about is the one most likely to exist. `REMOVED` campaigns are skipped; a row for a DIFFERENT budget means the filter was not honoured and invalidates the response |

A budget whose amount differs from the brief's is ALIGNED through `UpdateCampaignBudget`
(idempotent, and its non-shared precondition is exactly what the gates just established)
and the change is recorded in `Steps`; a failed alignment fails the create rather than
attaching a campaign to an amount nobody asked for. Refusing on a mismatch instead would
re-impose the dead end, and the end state after adoption equals a clean first-time create:
one non-shared daily budget at the brief's amount, one PAUSED campaign on it.

**An AMBIGUOUS alignment failure is marked at this call site, not inside
`UpdateCampaignBudget`** (#384). The method marks only the three 2xx exits where Google
ACCEPTED the mutate and answered untrustworthily; its ordinary ambiguous failures — a 5xx,
an exhausted 429, a mid-flight transport timeout on `campaignBudgets:mutate` — return a
plain wrapped error, because ambiguity of that SHAPE is what `createOutcomeAmbiguous`
reads and what the method's other caller, `dispatch/googleads_budget.go`, already asks for
via `IsOutcomeUnconfirmed`. Marking inside would be redundant there and would change the
error type that path returns. The create path cannot reach the same answer by shape —
`carriesUnconfirmedWrite` reads the explicit marker only, for the reason in the bullet
below — so the write that may have landed has to say so itself. The wrap is therefore
gated on `createOutcomeAmbiguous(err) && !carriesUnconfirmedWrite(err)`, which leaves the
DEFINITE failures unmarked: a 4xx Google rejected, and the pre-send unsupported-period
refusal that never left the process. Those changed nothing, so `budget_name_taken` stays
true of them and the operator keeps the precise token.

A DECLINED reuse changes nothing: the original already-exists error is returned, the
partial result still carries the names, and Performance Max still appends
`expansionActionRequiredIfExists`. That hedge is deliberately absent on the ACCEPTED path —
a successful reuse has just proved from the campaign side that no campaign references the
budget, so there is nothing to warn about.

Two details of that declined-reuse error are load-bearing for `CreateOutcome`, which reads
it to classify what the account now holds:

- **Both errors are wrapped with `%w`, the DUPLICATE_NAME refusal FIRST.** Every predicate
  in `create_outcome.go` reaches its target with `errors.As`, which stops at the FIRST
  `*apiError` in the chain — so wrapping the reuse verdict ahead of the refusal would let
  an `apiError` from the lookup READ shadow the duplicate code, and the failure would lose
  `budget_name_taken` for the generic `create_unconfirmed`.
- **The `budget_name_taken` arm is additionally gated on `!carriesUnconfirmedWrite(err)`.**
  That token's operator sentence says nothing new was created, and one reason a reuse
  declines is an amount alignment Google ACCEPTED without a usable acknowledgement
  (`*unconfirmedBudgetMutateError`): the budget create did fail, but the EXISTING budget's
  amount may have moved. The guard consults only that explicit marker and deliberately not
  `IsOutcomeUnconfirmed`, which also shape-infers ambiguity from a 5xx or transport error —
  on this path usually the lookup read failing, which wrote nothing, and weakening a clean
  `budget_name_taken` would cost the operator the one token that says exactly what to
  look for. That narrowness is why an ambiguous alignment failure has to be marked
  explicitly where it happens (above): until #384 the marker existed only on the three
  2xx exits, so a 5xx on `campaignBudgets:mutate` reached this arm unmarked and was
  reported as "nothing new was created" when the existing budget's amount may have moved.

### Resolving an AMBIGUOUS budget create (`budget_lookup.go`, #385)

The DUPLICATE_NAME arm above handles a budget Google admits exists. The sibling arm is
the one where Google says nothing at all: `campaignBudgets:mutate` failed with a 5xx, an
exhausted 429, or a transport error after the request was on the wire, so whether the
write landed is unknown. That arm used to return a partial carrying NO budget id — which
is how the 2026-10-16/2026-10-20 orphans were created and never reported: a committed
budget became invisible (non-shared and unattached, so it appears in no Google Ads UI
surface) and silently blocked the next retry by name one call later.

`ambiguousBudgetCreateOutcome(ctx, channel, budgetName, namePartial, createErr)` is now
the WHOLE of that arm for all five channels — resolution, partial, and sentence — so the
five cannot drift on a failure none of them can exercise against the live account.
`channel` is the channel word the existing messages already use ("campaign",
"performance max", "demand gen", "display", "video"); `namePartial` is the caller's own
pre-budget partial builder.

**Reading the account is licensed here, and more strongly than in the DUPLICATE_NAME
arm.** This is Step 1: `campaigns:mutate` has not been issued on this attempt or on any
attempt that reached this arm. A non-shared budget's name synchronises to its campaign's
name on attach, so no campaign can have taken this name and renamed its budget — a live
budget found under `budgetName` is this client's own, and so is an absence. And unlike
the DUPLICATE_NAME arm, Google refused nothing, so nothing can contradict the answer.

`resolveBudgetAfterAmbiguousCreate` is the three-outcome adapter over `findBudgetByName`,
and `ambiguousBudgetCreateOutcome` switches on it:

| account says | partial | sentence | `CreateOutcome` |
|---|---|---|---|
| budget found | caller's partial **plus `CampaignBudgetID`** | "...budget `<id>` (`<name>`) **WAS created** despite an unconfirmed create response, and the campaign was never attempted; the budget is unattached so it accrues no spend, and a retry of this brief will reuse it" | `CreateOutcomeBudgetCreatedCampaignUnconfirmed` |
| not visible after the re-reads | caller's partial (names only) | "...budget creation **UNCONFIRMED** (…)" plus "no budget of that name is live in the account, checked `N` times, so most likely nothing was created" | `CreateOutcomeUnconfirmed` |
| the account did not settle it | caller's partial (names only) | "...budget creation **UNCONFIRMED** (…)" plus "and the account did not settle it" — the read failed, OR a budget of the name exists and failed a gate | `CreateOutcomeUnconfirmed` |

Four details are load-bearing:

- **`CreateOutcome` is driven by the partial's ids, not by a per-arm annotation.** Row one
  differs from rows two and three only because `CampaignBudgetID` is set on it; nothing in
  the error text is parsed. So the id on the partial IS the classification.
- **The create error is wrapped FIRST in all three sentences**, for the reason the
  DUPLICATE_NAME bullets above spell out: `errors.As` stops at the first `*apiError`, so
  an `apiError` from the lookup READ must not shadow the create's and cost the failure its
  outcome token.
- **An absence is reported, never claimed.** Every arm returns a partial and keeps the
  brief's claim; none returns `nil`. The temptation is row two — campaigns:mutate was
  never issued and the account shows nothing, so a nil result would release the claim for
  a clean retry — but an absence is a property of the READ, and this same file refuses to
  act on a zero-row answer from this same query where it can be contradicted, naming a
  stale read replica, the wrong account, and a name that does not round-trip. The repo's
  rule is explicit: an ambiguous mutating create must produce a partial and retain the
  claim (`docs/reviews/knowledge-base/context-and-cancellation.md`,
  `presend-clean-inflight-unconfirmed`). A nil there would report a budget that committed
  but was briefly invisible as never created — the exact orphan the arm exists to close.
  What DID change for the operator is the sentence: "no budget of that name is live in the
  account" is a far better starting point than "it may exist".
- **Only the no-row outcome is retried, on a detached, bounded context.** A budget
  committed moments before is exactly the one a single immediate read misses, and it is
  the one that most needs reporting, so the re-reads run on a 250ms→1s schedule (4
  attempts, 1750ms of sleep) under a 20s ceiling, mirroring
  `reconcileAmbiguousAudienceCommit`'s precedent in `audience_repo.go`. A found budget or
  any gate error settles the question immediately and is never retried. The schedule itself
  lives in `retryFindBudgetByName`, shared with the unreadable-2xx recovery below. The
  two delays are `Client` fields defaulting to those consts, which tests shrink via the
  unexported `withBudgetResolveDelays` exactly as they shrink `retryBaseDelay`; the
  **attempt cap is not overridable**, because tests assert on how many reads the account
  was given before an absence is reported. Meanwhile,
  `resolveBudgetAfterAmbiguousCreate` adds only the **detachment**
  (`context.WithoutCancel`), which belongs to this arm alone, because one of the three
  shapes that reach it is a transport error — which a cancelled caller context produces —
  and reusing `ctx` would make the feature inert in exactly the shape most likely to leave
  an orphan.

The cost is up to four `googleAds:search` calls on the ambiguous path, plus one more when
a budget IS found (`assertBudgetUnattached` asks the campaign side independently), paid
only on a failure that was previously unresolvable.

### Recovering a budget from an UNREADABLE 2xx (`budget_lookup.go`, #387)

The third dead end at Step 1, and the only one of the three where Google answered
**success**. `campaignBudgets:mutate` returns 2xx, but the response carries no
`results[0].resourceName`, or one with no id segment, so `firstResourceName` can hand back
nothing to attach a campaign to. Before #387 all five channels failed on the spot with a
sentence saying the budget was "UNCONFIRMED (may exist)" — leaving the same orphan class the
DUPLICATE_NAME arm closes, arrived at from the opposite direction: a non-shared, unattached
budget that appears in no Google Ads UI surface and holds the composed name that blocks
every later retry of the same brief.

`budgetFromCreateResponse(ctx, channel, budgetName, amountMicros, body)` is now the WHOLE of every
channel's "read the budget out of a 2xx" step, returning `(resourceName, budgetID,
recoveryStep, err)`. On the ordinary path it is `firstResourceName` and nothing else — no
search is issued, which the tests pin. Only when the parse fails does it call
`recoverBudgetAfterUnreadableCreate`. The `recoveryStep` is returned separately rather than
appended inside, because the five channels word their own "Campaign budget created" line
differently and a readback deserves its own sentence in `Steps`.

Three things distinguish this arm from the ambiguous one above:

- **An absence here is a CONTRADICTION, not an answer.** There, Google said nothing, so
  "no such budget" is evidence that nothing was created and the arm reports it as such.
  Here Google said 2xx, so a budget of this name provably exists; an account that shows none
  has returned two answers that cannot both be true, and `recoverBudgetAfterUnreadableCreate`
  refuses rather than classifying. That is why it is modelled on `findReusableBudget`'s thin
  wrapper and not on `ambiguousBudgetCreateOutcome`'s three-outcome adapter.
- **The re-reads matter MORE here, not less.** The commit is confirmed, so a first read that
  misses can only be replica lag. It shares `retryFindBudgetByName` — the same 4 attempts and
  20s ceiling — but **not** the detachment: nothing on this path is reached by way of a
  cancelled caller context, and the caller's own deadline is a legitimate bound on a readback
  that is holding up a campaign mutate.
- **The gates are still checked**, even though "Google committed this moments ago" predicts
  they will pass. The argument is an argument; the row is the evidence. A shared or
  already-attached budget is refused by `findBudgetByName` exactly as on the DUPLICATE_NAME
  path, and the resource name handed back is the one `reusableBudget` rebuilds from this
  client's customer id and the canonical budget id — never the string the unreadable response
  happened to carry. **The amount is a gate here too**, and this is the one place it refuses
  instead of aligning: the create that just succeeded set the amount, so a row carrying a
  different one is not this create's budget. The realistic shape is a same-named budget
  removed shortly before, still served as ENABLED and unattached by a lagging replica —
  every other gate passes on it, and `assertBudgetUnattached` reads the campaign side, which
  lags with it, so the amount is the only field separating the two. On the DUPLICATE_NAME
  path the budget pre-dates the brief, which is why `reuseBudgetAfterDuplicateName` aligns
  it there instead.

When recovery fails, both errors are wrapped with the parse failure first — the order they
happened in, and the order the two arms above read in. Here that order is **not** an
`errors.As` guard as it is there: `firstResourceName` returns only a `json.Unmarshal` wrap
or a plain `fmt.Errorf`, never an `*apiError`, so the chain's first `apiError` is the
lookup's whichever way the two `%w` are written. What this arm does newly admit is the
lookup READ's `*apiError` into a chain that previously carried none, which makes
`domain.UpstreamStatus` resolvable and lets `DispatchFailureMessage` say "the platform
answered HTTP N" about a create that answered 200 — accepted because the read's status is
the only upstream signal this path has, and the sentence it decorates already names which
call succeeded and which did not. The partial still carries no `CampaignBudgetID`, so
`CreateOutcome` is `CreateOutcomeUnconfirmed` and the campaign is never attempted — the
behaviour before #387, minus the false sentence. The refusal now says
the budget **WAS** created and only its identity is unsettled: telling an operator it "may
exist" sends them looking for something that is definitely there.

Out of scope, deliberately: the campaign-side arms where a 2xx **campaign** resource name
fails to parse (`pmax.go` and siblings, plus `validateCampaignResource`). A billable campaign
is already running by then, and recovering its identity is a harder problem than recovering a
budget's.

## Responsive Search Ad copy + final URL (GA-3a)

`ad_copy.go` holds the pure, side-effect-free helpers GA-3's ad-group/ad
creation cascade consumes: `composeAdCopy` resolves caller-supplied
headlines/descriptions into a valid RSA content set and reports every change it
made (#441): caller copy over Google's weight (CJK/full-width runes count double)
is REFUSED, never cut; blanks are skipped; duplicates and lines past the count cap
are dropped; a short set is padded with deterministic `eventName`/`project`-derived
lines. Each drop and each added line is an `adPlan.copyNotes` entry, which the
cascade reports as an "Ad copy: …" step beside the ad, and
`buildAdFinalURL` builds the ad's destination URL from the brief's
registration URL, UTM-tagging it: `utm_source`/`utm_medium` are set
unconditionally to `google` and the channel's medium — `paid-search` on Search,
`display` on Demand Gen, Display and Video, `cpc` on Performance Max
(`utmMediumFor`, #476) — so a Google click attributes to this channel, never to a
`utm_source`/`utm_medium` the registration URL already carried, while
`utm_campaign`/`utm_term`/`utm_content` are set only when the registration URL does not
already carry them (`setIfAbsent`), except that a HubSpot token always becomes `utm_campaign`
(#736, below).

`buildAdFinalURL` rejects a registration URL that: fails to parse; uses a
scheme other than http/https; has no host; carries embedded userinfo
(`user[:password]@host` — an ad destination never needs URL credentials, and
forwarding them downstream would leak a basic-auth secret); or has a
malformed query string (an unparsable percent-escape in `RawQuery` is
silently dropped by `u.Query()`, which would otherwise alter the actual
destination the ad points to). Every validation error redacts the raw
registration URL via `redactURLForError` (scheme+host+path only) before
including it in the message — the URL may carry a token in its query string
or userinfo, and this error can be logged or persisted in a result
step/snapshot. Mirrors the twitter client's `redactURLForError` and the
reddit/meta clients' equivalent `redactURL` (userinfo/credentials-in-caller-
URL pattern, see `docs/reviews/knowledge-base/credentials-and-untrusted-text.md`).

**The same discipline applies to every caller-controlled string this package puts in an
error, not only to URLs**, because these errors persist unencrypted as `Steps` entries.
Two helpers, and which one applies is decided by what the surrounding code has already
ESTABLISHED about the value:

- `redactURLForError` where the value is, or may be, a URL. This includes arms that fire
  *because* a value is URL-shaped — `validateYouTubeVideoIDs` refuses a pasted share link
  and reports it reduced to scheme+host+path, since the `?si=…` or signing query it carries
  is exactly what must not be written to the database, and the host alone already tells the
  caller what they pasted.
- `capForError` everywhere else: business names, asset-group names, display paths,
  headlines, descriptions, calls to action, bidding strategies, conversion actions, and the
  extension fields in `assets.go` / `assets_extended.go` / `assets_leadform.go` — country
  codes, language tags, occasion names, price types, price qualifiers, unit names, currency
  codes (`validateMoney`) and the asset date window (`validateAssetDateWindow`). A
  SHAPE-anchored regex is not a length bound and does not exempt an arm: `enumShapeRE` in
  `assets_leadform.go` matches `A` followed by any number of underscores, and
  `currencyCodeRE` is checked on a value the error then echoes. These
  arms have established the value is NOT a URL, but nothing bounds its LENGTH — and a
  length-limit error is emitted in precisely the case where the value exceeds the limit, so
  echoing it raw is unbounded by construction. `capForError` cuts on a rune boundary rather
  than a byte one, because several of these fields are validated by DISPLAY WIDTH and
  multibyte copy is expected in them.

`validateEntityName` shows the third option, which remains available and is stricter still:
report the measured width and the limit and do not echo the value at all. The LENGTH-LIMIT
arms in the extension validators take that option rather than `capForError`: they already
carry the extension's INDEX in the message, the index locates the offending entry on its own,
and a capped echo of an over-long value adds nothing the caller does not already have.

## Ad group + responsive search ad creation (GA-3b)

`CreateCampaign` extends the GA-2 campaign shell with a real
Campaign→AdGroup→Ad hierarchy, in `adgroup_ad.go`: after the campaign
`:mutate` commits, `createAdGroupAndAd` sends `adGroups:mutate` (a single
`SEARCH_STANDARD` ad group referencing the campaign's resourceName, status
`PAUSED`) then `adGroupAds:mutate` (a `PAUSED` Responsive Search Ad on that
ad group). After the ad is created, if the caller supplied any
`Keywords`/`AudienceSegments`, `createAdGroupTargeting` (GA-4, below) attaches
them to the same ad group before `CreateCampaign` returns — without it, the ad
group carries no targeting and the campaign can never serve, even once
enabled. Both the ad-group/ad steps run unconditionally after every
successful campaign create; there is no way to create a campaign shell with
no children through this path today.

**All ad-group/ad input validation runs BEFORE the first (budget) mutate.**
`CreateCampaign` calls `precomputeAdGroupAdInputs` — which validates the
destination URL (`buildAdFinalURL`), ad copy (`composeAdCopy`), and ad-group
name (`validateEntityName`) with no network calls — immediately after the
budget/campaign name validation and before `campaignBudgets:mutate` is sent.
`createAdGroupAndAd` then takes the precomputed `finalURL`/`headlines`/
`descriptions`/`adGroupName` as arguments and performs no local validation of
its own. This ordering matters: `createAdGroupAndAd` runs LAST, after the
budget and campaign already committed, so validating its inputs only at that
point would let a bad `RegistrationURL` or an over-length ad-group name orphan
a real, already-created budget+campaign for what is purely a local input
error — every other precondition in this file (budget/campaign name length,
attribution fields) is likewise checked before its first upstream call for
the same reason.

**Idempotency** mirrors the budget/campaign convention (create-then-catch,
not Microsoft's find-by-name-first): the ad group has a deterministic
composed name (`composeName("Ad Group", in)`), so a retry with the same
`NameSuffix` collides on Google's `AdGroupError.DUPLICATE_ADGROUP_NAME` and is
reported "already exists, reconcile by name" (`isDuplicateAdGroupNameErr`) —
exactly like the budget/campaign duplicate branches. Unlike those, a
duplicate/ambiguous ad-group outcome is NOT looked up by name to recover its
id, so a retry after that outcome cannot re-attempt the ad create either (no
ad-group id to attach it to) — a documented, intentional limitation requiring
manual reconciliation, consistent with the existing budget/campaign-duplicate
precedent. The ad itself has no unique name (Google permits duplicate ad
content within an ad group) and gets no find-first safety net: a duplicate or
ambiguous ad-group-create always bails out BEFORE the ad-create step runs, so
within a single `CreateCampaign` call — or across retries, which re-hit the
same ad-group duplicate check and bail at the same point — the ad `:mutate`
can never be attempted twice against one ad group.

**AdGroupAd resource names are a composite key**: unlike every other Google
Ads resource (a single trailing numeric id split by `resourceID`), an
AdGroupAd's resourceName trailing segment is `{adGroupId}~{adId}` (tilde-
separated, e.g. `customers/1/adGroupAds/111~222`). `adGroupAdID` splits on
`~` after `resourceID`'s slash-split and requires EXACTLY two components, both
a non-empty run of ASCII digits (`numericID`) — a third tilde-separated
component or a non-numeric half is rejected as malformed (returns `("", "")`)
rather than silently accepted, since the extra/non-numeric text would
otherwise be carried into `res.AdGroupID`/`AdID` and later interpolated into a
`resourceName` path by `UpdateAdGroupAndAdStatus`. `createAdGroupAndAd` also
verifies the returned ad-group-id HALF of the adGroupAd resourceName matches
the ad-group id the ad was actually created under — a mismatch means the
response doesn't describe the ad this call just created, so it is reported
UNCONFIRMED rather than persisted. This composite shape is the single
highest-risk unverified assumption in this slice (no live fixture in-repo to
confirm it against) — if wrong, both `UpdateAdGroupAndAdStatus`'s resourceName
construction and `firstResourceName`'s extraction on ad create would silently
misbehave.

**Ad copy** (`composeAdCopy`) accepts caller-supplied `Headlines`/
`Descriptions` (#441). `callerCopy` trims them, skips blanks, REFUSES a line over
the weight limit in the pure preflight (before the budget mutate), and drops a
duplicate or a line past the maximum (15 headlines, 4 descriptions) — dropped
rather than refused because lfx-self-serve's Add buttons have no cap and the
create works today. `padUnique` then tops the set up from deterministic
eventName/project-derived lines (`defaultHeadlines`/`defaultDescriptions`) to
Google's v23 RSA minimums (3 headlines ≤30, 2 descriptions ≤90); only these
service-written lines are ever truncated. Every added line is a note on the
`adPlan`, reported as an "Ad copy: …" step (or "Ad N copy: …" when a group has
several ads); drops are one note for the duplicates and one for the overflow, and
the walk stops at the cap: the rows after it are counted, never read past the first,
so both the steps and the work stay bounded. The preflight composes the caller's
top-level copy only where it can be sent: not off Search, and not on Search when
every requested ad group brings its own Ads (`everyAdGroupBringsAds`), since each
group's ads then replace it. A caller with zero usable copy AND an empty EventName is
a hard error (there is nothing to advertise).

Those limits are WEIGHTED character counts, not plain rune counts:
`googleAdsCharWeight` scores CJK/full-width runes (Hangul Jamo and Syllables,
CJK Radicals through Yi, CJK Compatibility Ideographs and Forms, Fullwidth
Forms and Signs, CJK Ext. B-G) as 2 and everything else as 1; `textWeight`
measures caller copy against that budget, and `truncateWeighted` cuts only the
service's own default lines to it on a rune boundary. All-wide-character
copy therefore fits 15 headline / 45 description characters. This matches the
Microsoft client's equivalent rule rather than differing from it — an earlier
version of this file claimed there was no double-width halving here, which
contradicted `ad_copy.go` and is corrected.

**The ad's final URL** (`buildAdFinalURL`) is the brief's `RegistrationURL`
tagged with `utm_source=google`, `utm_medium=<channel medium>` (see above),
`utm_campaign`, `utm_term` and `utm_content` (#736). The values come from
`CampaignInput.finalURLTags(medium, kind)`, which sitelinks, promotions and price rows share:

- `utm_campaign` is `CampaignInput.HSToken`, the HubSpot UTM token the dispatcher reads with
  `requestHSToken` (the envelope `hsToken`, else the brief's), as every other paid platform does.
  It is written as sent through `utm.EncodeQuery`, never escaped a second time, and it REPLACES
  any `utm_campaign` the URL carried, as on Microsoft. With no token it is the slug: EventSlug,
  falling back to EventName, then `UTMCampaignFallback` (the bare brief id the dispatcher passes
  on every slot) or, when that is unset, NameSuffix.
- `utm_term` is the composed campaign name through `utm.CampaignNameTerm`, LinkedIn's rule. The
  preflight sets the unexported `utmTerm` from the name it composes, so callers cannot set it.
- `utm_content` is `events-<slug>-conv` on the ad and `sitelink-`, `promotion-` or
  `price-<slug>` on an extension, matching the team's hand-built event campaigns. The slug is
  the event slug, else the event name made URL-safe. With neither it is the project, the value
  every URL carried before #736.

The account's tracking template still appends its own `utm_campaign={_utmcampaign}`,
`utm_term={keyword}`, `utm_source=google` and `utm_medium=ppc` at click time, after the final
URL's query, so the final URL's values come first. Since #828 no campaign sets `utmcampaign`,
so the template's `utm_campaign` is empty (see "Click tracking" below).

`utm_source` and `utm_medium` are set UNCONDITIONALLY
(`q.Set`), overwriting any values the registration URL carried — a click on
a Google ad must be attributed to Google and this channel's medium, never to an
earlier channel's tag. `utm_term` and `utm_content` use `setIfAbsent`, so a caller-supplied
value wins. With no token, a caller-supplied `utm_campaign` wins too unless it is empty: an
empty one is replaced like a missing one (#828), because the template's `utm_campaign` is now
empty as well. Every other query param the URL
already carries is preserved untouched. An empty/non-http(s)/no-host registration URL is rejected
before any mutate runs, so a bad input never orphans an ad group with no ad.

`Client.UpdateAdGroupsAndAdsStatus` takes a list of `AdGroupStatusTarget`
(one ad group with that group's OWN ad ids — nested, because an adGroupAd
resource name is the composite `{adGroupId}~{adId}`, so an ad only addresses
correctly alongside the group it belongs to) and sends every ad group in ONE
`adGroups:mutate`, then every ad in ONE `adGroupAds:mutate`: two calls whatever
the group count, stopping on the first failure without attempting the second —
the caller owns the all-or-nothing cascade semantics, not this method. Duplicate
groups and duplicate `{group}~{ad}` composites are collapsed rather than refused,
because the scalar `AdGroupID`/`AdID` pair in a stored result IS a copy of the
first `AdGroups` entry and a caller merging the two sources legitimately repeats
it. Because one operation is sent per resource, a 2xx carrying fewer results than
operations covers only some of them: `checkStatusMutateResults` reports that as a
`partialCascadeError` (`stage` `"ad group"` or `"ad"`), which satisfies
`IsOutcomeUnconfirmed` — the groups it covered really did flip. MORE results than
operations is accepted without complaint, so Google reporting extra work never
fails a correct toggle. `Client.UpdateAdGroupAndAdStatus` remains as a thin
single-pair wrapper over it with no logic of its own, so the two cannot drift.

## Status toggling (GA-3c)

`GoogleAdsDispatcher.ToggleStatus` (`internal/dispatch/googleads.go`) implements
PAUSE cascading for the campaign-level pause that GA-2 introduced down to whichever serving
resources the campaign actually has — the ad group + ad GA-3b creates on Search, Demand Gen and
Display (and that an ADOPTED Video campaign carries, since GA-3b never creates one),
or the asset group the Performance Max creative builds — mirroring the reddit adapter's
child-cascade contract:

- **PAUSE flips the campaign first**, then the ad group/ad. Pausing the
  parent stops delivery immediately regardless of whether the child update
  that follows succeeds — if that child update fails or is UNCONFIRMED, the
  error still surfaces to the caller (the campaign is left paused, the child
  status is unresolved) rather than being swallowed. If no child id is
  present (e.g. a campaign shell with no fully-created ad group/ad — see
  GA-3b's duplicate/ambiguous-outcome limitations), there is nothing to pause
  downstream and only the campaign is toggled.

- **The campaign mutate is held to the same short-2xx standard as the children.**
  `UpdateCampaignStatus` checks its own response with `checkStatusMutateResults`
  rather than discarding the body: a 2xx that does not acknowledge the one
  operation is UNCONFIRMED, not a confirmed flip. This matters MOST at the
  campaign stage, because on PAUSE it runs FIRST and its success is what gates the
  child cascade — an unacknowledged campaign flip taken as confirmed would send
  the children on from a state nobody verified. The refusal is wrapped in a
  dedicated `unconfirmedCampaignStatusError` rather than `partialCascadeError`,
  whose message asserts the PRECEDING stages succeeded — on PAUSE there are none,
  and the claim would be false. It satisfies the same `Unconfirmed() bool`
  behavioural interface `IsOutcomeUnconfirmed` honours, so the claim stays
  RETAINED and a retry re-applies the same idempotent status.

- **The cascade covers EVERY ad group, not just the first.** `googleAdsToggleTargets`
  recovers the whole `AdGroups` list from the persisted result blob, each group with its
  own ads, and falls back to the scalar `adGroupId`/`adId` pair for rows written before
  that field existed (single-group by construction). Toggling only the scalar pair — a
  copy of the first group's — left every later group and ad PAUSED while the campaign
  reported ENABLED. A group recorded in the blob but not fully created (no id, or no ad)
  cannot be toggled; nor is a Demand Gen group with fewer `AdIDs` than its `PlannedAds`
  (#474) complete, though its created ads are toggled. Either is logged by name as
  `incomplete_ad_groups` and the toggle still applies to every group that CAN take it,
  because refusing the whole campaign over one failed group would strand a campaign that
  is otherwise ready.

- **ACTIVATE is refused** with `domain.ErrCampaignNotProvisioned` (mapped to a 409 without
  calling Google) unless this campaign's own serving resources are fully provisioned. When the
  guard passes, ACTIVATE cascades children-first (children activated before campaign) so a
  campaign never reports ENABLED before the resources that actually deliver already do.

- **Every create path leaves its ad groups PAUSED, so the activate cascade is load-bearing
  (#535).** Search, Display (each `displayAdGroups[]` entry), Demand Gen (each
  `demandGenAdGroups[]` entry) and the retained Video cascade all create the ad group PAUSED,
  and Performance Max creates its asset group PAUSED. Before #535 Display, Demand Gen and
  Video created theirs ENABLED, for no stated reason beyond copying one another, and a live
  Display ad group read back ENABLED under its PAUSED campaign. The ADS were PAUSED on every
  channel then as now, so enabling only the campaign never started a freshly created campaign
  serving; the PAUSED ad group is an additional safeguard, and makes the tree uniform with
  Search: an ENABLED ad group meant that once someone had enabled the ad (in the Google Ads
  UI, say), enabling the campaign alone was enough to spend. The decision: ad groups do NOT stay ENABLED under a PAUSED campaign. The service's enable
  path already enables them — ACTIVATE flips every recorded ad group and ad (or the asset
  group) before the campaign — so no caller relies on an ENABLED ad group, and a campaign
  activated through this service serves exactly as before. Serving outside this service now
  takes enabling all three levels in the Google Ads UI, which is the Search behaviour. Pinned by
  `TestToggleStatus_ActivateEnablesTheAdGroupsTheCreatePathPaused`.

- **What "fully provisioned" means is CHANNEL-SPECIFIC**, because the five channels this
  dispatcher RESOLVES do not have the same serving resources. It creates four of them — Video
  reaches this gate only by ADOPTION, because the Google Ads API cannot create a Video campaign. `googleAdsActivationGate` keys on
  the campaign's `Variant` — part of its identity rather than its config, so a row cannot drift
  into the wrong arm through a config edit — and a row written before variants existed
  normalises to `VariantDefault` and keeps the Search rules it was created under:

  - **Search** needs at least one fully-provisioned ad group/ad AND at least one keyword
    criterion persisted by GA-4's targeting step in ANY of the campaign's groups — the gate asks
    whether the campaign can deliver, and it delivers if one group has keywords, so asking only
    about the first would refuse a campaign that would have served (audience criteria alone are
    observation-only and don't qualify — see "Keyword + audience targeting (GA-4)" below). A
    Search campaign without keyword targeting cannot deliver, so enabling it would report false
    success.
  - **Demand Gen** keeps the ad-group gate and drops the keyword one. Keywords are REFUSED on
    this channel (the Search-only fence in `campaign.go`), so a keyword gate here is
    unsatisfiable BY CONSTRUCTION: it would instruct the operator to supply the very field the
    create path rejects, leaving every Demand Gen campaign this service can create permanently
    un-launchable through this service. Its targeting is audience- and creative-driven.
  - **Video** takes the same gate as Demand Gen, for the same reason: a Video campaign
    serves from an ad group with an ad under it, so the ad-group and ad gates are both
    meaningful — they are reached by ADOPTED Video campaigns only, since this service cannot
    create one (see the Video section below) — but keywords are
    REFUSED on this channel too (the same Search-only fence), so a keyword gate here would be
    unsatisfiable by construction.
  - **Display** takes that same gate again, and for the third time the same reason: it creates
    an ad group and a responsive display ad, and keywords are refused on it as well.
    `googleAdsActivationGate` says all of this by listing the THREE channels in one `case`,
    rather than by repeating the Demand Gen arm twice — a second copy is where they would drift
    apart.
  - **Performance Max** has no ad groups and no ads at all, so the ad-group gate can never pass
    and the resource whose absence means nothing can serve is the ASSET GROUP. The refusal names
    the asset group in those words rather than describing an ad-group provisioning failure that
    cannot have happened on this channel. **An asset group id is not enough**: the group and
    its links are created in one atomic request (#437), but a 2xx whose links cannot all be
    confirmed keeps the id with a recorded zero, and rows from the earlier three-call cascade
    can hold an id whose link step failed with nothing attached; a gate reading only the id
    would un-pause a campaign that cannot serve. It also reads `assetGroupAssetLinks` — the confirmed link count, written by the
    create path on both its success and its failure arms — and refuses on a recorded zero. Nil
    is NOT zero: a row written before the field existed cannot distinguish "no links" from "not
    recorded", and refusing it would be an over-refusal on a campaign that is provisioned fine,
    so absence activates.

- **The Performance Max asset group cascades like an ad group, through its own mutate.**
  Asset groups are created PAUSED (`performanceMaxAssetGroupPaused`), for the same reason every
  other create in this client is paused — so without a way to un-pause one, the campaign
  resource could be flipped to ENABLED while its asset group stayed PAUSED, reporting a launch
  that cannot deliver: precisely the false success `ErrCampaignNotProvisioned` exists to
  prevent. `Client.UpdateAssetGroupStatus` sends a single `assetGroups:mutate` UPDATE masked to
  `status` — an update must send ONLY the masked field, because the create shape's required
  name/campaign/finalUrls would either be rejected or, worse, rewrite them. It is held to the
  same standard as `UpdateCampaignStatus`: sent idempotent so bounded 429 retries do not turn
  ordinary throttling into an avoidable UNCONFIRMED, and a 2xx that does not acknowledge the one
  operation is wrapped in `unconfirmedAssetGroupStatusError` — the Performance Max counterpart of
  `unconfirmedCampaignStatusError`, satisfying the same `Unconfirmed() bool` interface. The
  dispatcher reads the id from the persisted `Result` blob's `assetGroupId` and checks it FIRST:
  a Performance Max campaign has an asset group and no ad groups, every other channel has ad
  groups and no asset group, so the two are mutually exclusive by construction. Keying the
  cascade on what the blob RECORDED rather than on the variant keeps it consistent with
  `googleAdsToggleTargets`, which has always derived the cascade from what was created rather
  than from what was asked for.

- **Both directions are refused** with `domain.ErrCampaignAccountMismatch` (409, Google never
  contacted) when the campaign was created under a different customer than the project's
  connection currently resolves to. `googleAdsCreationCustomerID` recovers the creation-time
  customer id from the persisted `Result` blob — its `customerId` field, falling back to the
  customer segment of the stored `googleAdsUrl` for campaigns written before that field existed —
  and compares it with `client.CustomerID()`; the
  check sits ABOVE the PAUSE/ACTIVATE branch deliberately, because it is not about which way the
  status is moving. The stored campaign/ad-group/ad ids are bare numerics, unique only within the
  customer they were created under, and `UpdateGoogleAds` can re-point a connection between create
  and toggle — so on an id collision the mutate would succeed against ANOTHER account's resources,
  pausing or enabling something this project does not own. `ReadMetrics` enforces the same
  invariant for the same reason (see "Metrics reads (GA-5)"); it matters more here because this
  path mutates. A campaign whose blob carries no creation customer id (created before the id was
  recorded) skips the check rather than failing closed.

`googleAdsChildIDs` recovers the ad-group/ad ids from the campaign's
persisted `Result` blob (the JSON GA-3b's create path stores) — a
missing/unparseable blob yields empty ids, which is what drives the "nothing
to cascade to" branches above.

## Keyword + audience targeting (GA-4)

**Search segments (C26, #1091).** Behind `CampaignInput.SearchSegments`
(GOOGLE_ADS_SEARCH_SEGMENTS_ENABLED, off by default), `validateSearchAudienceSegments` also admits
`customers/{id}/userInterests/{id}` (affinity, in-market) and `customers/{id}/customAudiences/{id}`
in a Search ad group's `AudienceSegments` (and each `AdGroups` entry's), and `searchAudienceArm`
sends each as a `userInterest` or `customAudience` arm of `adGroupCriterionCreate`, observed like
user lists. Off, the refusals are as before and name the flag. Not probed; see #1091.

`createAdGroupTargeting` (in `targeting.go`) attaches positive Search
keywords and/or existing audience segments to the ad group `createAdGroupAndAd`
just built, as a SINGLE `adGroupCriteria:mutate` call carrying one operation
per criterion — batched (not one call per criterion) so the whole set shares
one atomic outcome, the same "no partial state" reasoning as every other
mutate here, just extended to N operations. Input is validated up front
(`validateKeywords`/`validateAudienceSegments`), before any mutate call in
`createAdGroupAndAd` runs, alongside the existing URL/copy/name checks — a bad
keyword or audience value must not leave a created ad group + ad with a
failed targeting step the caller has to puzzle out separately.

Since #473 the same mutate also carries the group's negative keywords and its income and
parental-status exclusions; see "Search parity" under Search campaign completeness.

**Keywords** (`Keyword{Text, MatchType}`) are positive Search criteria only;
`MatchType` is one of `EXACT`/`PHRASE`/`BROAD`. `Text` is capped at v23's
80-rune `KeywordInfo.text` limit. Up to 60 keywords per call (a sanity cap on
this broker's input, not a Google Ads platform limit; raised from 20 in
LFXV2-3259, which the brief generator's ~38-keyword output exceeded); duplicates (same
matchType+text) are deduped rather than rejected.

**Audience segments** are EXISTING Google Ads audience resource names — this
client does not create audiences. This section is the SEARCH ad group's; Display attaches
the same field, plus three more segment kinds, as TARGETING criteria through its own path
(see "Display campaign creation" below, #462). For SEARCH campaigns,
`.../userLists/{id}` (Customer Match / remarketing list) resource names are accepted, and with
`GOOGLE_ADS_SEARCH_SEGMENTS_ENABLED` on (C26, #1091) also `.../userInterests/{id}` (affinity,
in-market) and `.../customAudiences/{id}`, those two on the campaign's own account only. Any
other shape (`combinedAudience`, `detailedDemographic`, …), and the two C26 kinds with the flag
off, are rejected. Capped at 20 per call, deduped by resource name.

`adGroupCriterionCreate` carries a `userList`, `userInterest` and `customAudience` arm, and
`createAdGroupTargeting` picks one per segment through `searchAudienceArm`, which sets exactly
one; validation has already refused every shape it has no arm for, so no criterion leaves with
NO oneof set (a 4xx that would arrive only after the budget, campaign, ad group and ad exist).
With the flag off, `audienceCriterionField` still recognizes `customAudiences` so the refusal
can give its reason instead of the generic unrecognized-resource-name error, which would send a
caller hunting for a typo in a perfectly well-formed name.

These resource names are Google Ads' own, arriving through this dispatcher's
configuration. They are NOT the `campaign_audiences` resource in
`docs/api-catalog.md`: that resource's `platform` enum is `hubspot` only
(`design/audience.go`), so it holds HubSpot master-list pointers, which can
never appear as a Google Ads criterion.

**Observation vs targeting — the audience-restriction gotcha**: a Search ad
group's audience criteria default to TARGETING (restrictive — narrows
delivery to ONLY that audience) unless a `targetingSetting.targetRestrictions`
with `targetingDimension: "AUDIENCE", bidOnly: true` is declared at the SAME
level the criteria are attached. GA-4's audience criteria are created as
`AdGroupCriterion`s, so this must be set on the AD GROUP `:mutate` create, not
the campaign create — Google requires `targetingSetting` live at the same
level as the criterion, and even rejects setting it on an `AdGroup` while the
parent `Campaign` has one (per Google's `UpdateAudienceTargetRestriction`
sample, which reads/writes `ad_group.targeting_setting`, not
`campaign.targeting_setting`). `createAdGroupAndAd` (`adgroup_ad.go`) sets it
on the ad group create WHENEVER the validated `audienceSegments` list is
non-empty (and omits it entirely otherwise) — so an audience segment added for
bid/reporting purposes doesn't silently narrow delivery to that segment alone.
(An earlier version of this code set it on the campaign create instead, which
Google's docs confirm has no effect on ad-group-level criteria.)

Every criterion is created `ENABLED` (not `PAUSED` like the ad group/ad
shell): a criterion's own status is one more gate on top of its ancestors (ad
group, ad, campaign) already being enabled — Google won't serve it while any
ancestor is PAUSED, so creating it ENABLED now means the campaign is
immediately serve-ready the moment a human flips the ad group/ad/campaign to
ENABLED, with no separate targeting-activation step.

**AdGroupCriterion resource names share AdGroupAd's composite shape**
(`{adGroupId}~{criterionId}`) — `compositeResourceID` (factored out of GA-3's
`adGroupAdID` in `adgroup_ad.go`) is reused here to extract the criterion id.

**Duplicate-criterion classification is unverified** for this resource
(unlike the budget/campaign/ad-group `DUPLICATE_NAME` family): any 4xx on
`adGroupCriteria:mutate` — including a possible duplicate on retry — is
reported as a straightforward failure, not reconciled by a duplicate
predicate. An ambiguous outcome (5xx/429/transport, or a 2xx with a
malformed/short mutate response) is reported UNCONFIRMED, same convention as
GA-2/GA-3.

Demand Gen does not use this path: its ad group is audience-grouped and refuses a
user list, so it takes one Audience resource instead — see "Demand Gen audience and
language criteria (#459)".

`CampaignResult.KeywordCriteriaIDs`/`AudienceCriteriaIDs` are populated from
the mutate response only when targeting was attempted and succeeded; both are
empty if targeting was never attempted (no `Keywords`/`AudienceSegments`
supplied) or failed before any criterion resource name could be parsed. The
per-platform dispatcher config (`internal/dispatch/googleads.go`,
`googleAdsConfig.Keywords`/`.AudienceSegments`) maps the wire JSON shape 1:1
into `CampaignInput.Keywords`/`.AudienceSegments`.

### Campaign-level observed user lists (#513)

`CampaignInput.CampaignAudienceSegments` (`search_campaign_audiences.go`) observes user lists
at the Search CAMPAIGN level, as the live KubeCon NA 2026 Search campaign (24188338792) does,
instead of on each ad group. The campaign create carries `targetingSetting.targetRestrictions
[{AUDIENCE, bidOnly: true}]` (`campaignCreate.TargetingSetting`, sent only with the field), and
each list is a positive ENABLED `campaignCriterion.userList` in ONE `campaignCriteria:mutate`
after the language, schedule, device and demographic criteria, before the extensions and any ad
group (`createCampaignAudienceObservation`). The ids are `CampaignAudienceCriteriaIDs`; a
definite refusal is a partial result with the campaign recorded, an ambiguous one or a result
naming another campaign is UNCONFIRMED.

`validateCampaignAudienceSegments` refuses before any request: the field off Search; beside
`AudienceSegments` or any `AdGroups` entry's `AudienceSegments` (a list is observed at one
level); an entry that is not `customers/<this account>/userLists/<id>` with canonical ids
(Google refuses a custom audience as a Search campaign criterion); more than 20 distinct lists
(duplicates are dropped first, so 21 entries that collapse to 20 are accepted; a raw list over 80
entries is refused before parsing). The lists name the shared account's resources, so the create path requires
`global_marketing_ops` (`service.GoogleAdsMarketingOpsInputs`). No deployment flag: the exact
create, criteria and ad group bodies passed a validateOnly probe on 2026-11-06, which also
showed a campaign `targetingSetting` and an ad group's own (`observedDemographics`) coexist.
Bid modifiers on the lists are not sent: the live campaign's 0.8 / 1.3 have no effect under its
Maximize conversion value strategy.

### Campaign-level user-list exclusions on Search (#762)

`CampaignInput.ExcludedAudienceSegments` also excludes user lists from a Search campaign
(`search_audience_exclusions.go`), so a campaign can be kept off the event's current registrants
(a user list built in Google Ads from Segment or HubSpot). It is the request the Display cascade
sends (#475, `createCampaignAudienceExclusions`): each list a negative `campaignCriterion.userList`
in ONE `campaignCriteria:mutate`, after the campaign's observed lists and before the extensions and
any ad group. The ids are `ExcludedAudienceCriteriaIDs`; a definite refusal is a partial result with
the campaign recorded, an ambiguous one or a result naming another campaign is UNCONFIRMED.
`validateSearchExcludedUserLists` applies Display's rules (`validateDisplayExcludedUserLists`: user
lists only, on this account, canonical ids, at most 20 distinct) and refuses a list the campaign or
an ad group also observes. Unlike Display's, they are not behind
`GOOGLE_ADS_DISPLAY_AUDIENCES_ENABLED`, as Search's observed lists are not; they name the shared
account's user lists, so the create path requires `global_marketing_ops`
(`service.GoogleAdsMarketingOpsInputs`, which already named the field on every channel). The Search
request has not been run with validateOnly; Display's identical criterion was.

## Keyword bids and responsive search ad pins (G8, G11, #869)

Both are create-only and optional; omitted, the payloads are the bytes sent before.

**Keyword bids (G8).** `Keyword.CPCBid` is a positive keyword's own manual max CPC, in whole
units of the account currency, under `validateCPCBid`'s rules (0.01..100,000; 0 is unset).
`validateKeywordList` converts it to micros (`cpcBidMicros`, unexported) and the criteria mutate
sends it as the keyword criterion's `cpcBidMicros`, `omitempty`, so a keyword without one bids its
ad group's bid as before. Refused: under any strategy but `manual-cpc` (`validateBiddingPlan`,
campaign and ad-group keywords alike, because Google stores a criterion bid under automated
bidding and never uses it); on any negative keyword list (`bids=false`); and when two entries
that dedupe to one keyword name different bids. Search only, because keywords are.

**Pins (G11).** `CampaignInput.HeadlinePins` / `DescriptionPins` and the same pair on each
`AdSpec` are `TextPin{Text, PinnedField}`, matched to a line of the composed ad by its exact
trimmed text (`ad_pins.go`, `applyAdPins`). Headline pins take only `HEADLINE_1..3`, description
pins only `DESCRIPTION_1..2` (Google's other `ServedAssetFieldType` values are output-only). The
fill rule is Google's, from the Responsive Search Ads guide: every position must be fillable by a
line pinned to it or by a distinct unpinned line, so the positions no pin names need that many
unpinned lines (`resolvePins`). A pin naming no line, a line pinned to two positions, or an
unfillable set is refused before the budget mutate. Each `AdTextAsset` carries `pinnedField`,
`omitempty`, so unpinned lines and every other ad type are unchanged. Search only: pins on any
other channel are refused; campaign-level pins are dropped with the campaign-level copy when every
ad group brings its own ads. Not yet run with `validateOnly`; the probe cases are listed in the PR.

## Countdown headline (G12, #916)

`CampaignInput.HeadlineCountdown` (`ad_countdown.go`) adds one headline counting down to the event
to every responsive search ad a Search create builds. `resolveHeadlineCountdown` runs once in
`preflightCampaignInput`, on the client clock (`c.now`), and stores the result in the unexported
`countdownHeadline`; `applyHeadlineCountdown` appends it to the campaign-level ad
(`precomputeAdGroupAdInputs`) and to each `AdSpec` ad (`validateAdSpecs`), after pins are
resolved, so it is never pinned and never fills a pinned position. The tag is Google's
`{COUNTDOWN(yyyy-MM-dd HH:mm:ss,daysBefore)}` (or `GLOBAL_COUNTDOWN`), to 00:00:00 of the event
start date, `daysBefore` defaulting to Google's 5. Length follows Google's help page: the
countdown renders as up to 8 characters, so the text around the `{COUNTDOWN}` marker plus 8 must
fit `maxHeadlineWeight`; the tag's own characters do not count. Refused before the budget: a
missing, malformed or not-future date, a marker not present exactly once, any other brace, over
the limit, an ad already at 15 headlines, an ad whose pins fill `HEADLINE_1..3` (Google serves
only pinned lines in a pinned position, so the countdown could never show), and any channel but
Search. Google's two pages disagree
on which of COUNTDOWN and GLOBAL_COUNTDOWN uses the searcher's timezone, so the field is named by
the tag (`Global`). Not yet run with `validateOnly`; the probe request is in the PR.

## Campaign settings readback (LFXV2-3067)

`GetCampaignSettings` (in `campaign_settings.go`) reads a campaign's CURRENT
configuration — budget amount, budget period, delivery method, sharing, channel type,
bidding strategy, name, status and flight date-times — via a single GAQL
`googleAds:search`. It is the read metrics cannot be: impressions, clicks, cost and CTR
do not describe a campaign's *configuration*, so no reading of them can show that the
budget upstream is not the budget the campaign row records.

**Every field on `CampaignSettings` is a POINTER.** A setting Google did not return is
ABSENT (nil), never a zero value. This is the type's central decision: a `0` standing in
for an unread budget is indistinguishable from a campaign with a genuinely zero budget,
and the two mean opposite things to an operator. The readback is partial in a way a
metrics read is not — `campaign_budget` is a separate resource joined onto the campaign,
so its fields can be missing while the campaign's own fields are present.

**The field names are version-scoped to the client's API version (`googleAdsAPIVersion`; v26
since #996, every field re-checked as Selectable in the v26 reference), and two are not the
request-side spellings:**

* `campaign.start_date_time` / `campaign.end_date_time` — in v23 these REPLACED
  `campaign.start_date` / `campaign.end_date`, which are rejected as unrecognized. Format
  is `yyyy-MM-dd HH:mm:ss` in the ad account's timezone, so they are carried verbatim and
  never parsed here: a timezone this client does not know makes any computed instant a
  guess. The pre-v23 `2037-12-30` no-end-date sentinel is gone — no end date is an absent
  field.
* `campaign_budget.amount_micros` and `campaign_budget.total_amount_micros` are MUTUALLY
  EXCLUSIVE — the first for a `DAILY` budget, the second for `CUSTOM_PERIOD`. Reading only
  the first reports a lifetime-budget campaign as having no budget at all.
* `campaign_budget.period` is `DAILY` or `CUSTOM_PERIOD`; there is no `LIFETIME` value.
  The translation into `model.BudgetType` lives in the dispatcher, not here.

**Two budget guards, not one.** A row is refused when it carries BOTH amounts, and
separately when the amount it carries CONTRADICTS the period: `DAILY` beside a
`total_amount_micros`, or `CUSTOM_PERIOD` beside an `amount_micros`. The second is a
RESPONSE-INTEGRITY check about the row contradicting ITSELF — the two identity halves of the
budget disagree, so no reading of it can be trusted, and there is no way to tell which half is
the wrong one. It is not a stand-in for careful field selection downstream: since LFXV2-3067
`googleAdsUpstreamBudgetAmount` selects the amount THROUGH `googleAdsBudgetTypeFromPeriod`
rather than by presence, so the two are independent. A malformed row is still refused here
rather than passed on, because reporting a budget from it — by either field — would attribute
to the campaign a number the platform's own invariant says cannot describe it.

The period is `strings.TrimSpace`d for THIS COMPARISON ONLY (LFXV2-3067). `blankToNil` keeps
a non-blank value VERBATIM, so a padded `" DAILY "` matched neither arm of the exact-equality
switch and slipped past BOTH refusals — the precise pair the second guard exists to catch,
leaving an operator chasing a phantom budget divergence. Trimming is correct HERE and wrong
elsewhere, and the distinction is the value's KIND, not the operation: `period` is a
closed-set ENUM, so recognising `" DAILY "` as `DAILY` DISCOVERS what the value already
unambiguously is, and the trimmed string only CHOOSES A REFUSAL — it is never written back
onto `settings` and never populates a compared field. `blankToNil`'s warning is about the
opposite case, where trimming an opaque IDENTIFIER or a strictly-parsed date INVENTS a
well-formed value the platform never sent, manufacturing agreement instead of detecting
contradiction. That is also why `googleAdsBudgetTypeFromPeriod` still does NOT trim: it
produces a COMPARED value and now also SELECTS the budget amount, so a padded period must keep
yielding an `unknown` verdict on both.

An ABSENT period PASSES both guards, and so do `UNKNOWN`/`UNSPECIFIED`. Absence already
means "Google did not report this field" on every `CampaignSettings` pointer — a partial
read is the ordinary case — so it cannot also start meaning "inconsistent pair" without
breaking that meaning. It is SAFE downstream too, and that half is ENFORCED rather than
assumed: `googleAdsUpstreamBudgetAmount` selects the amount through
`googleAdsBudgetTypeFromPeriod`, so a period naming neither real value selects no amount and
the field reads `unknown` rather than comparing a quantity of unestablished meaning. A value
Google explicitly declined to name contradicts nothing, and selects nothing either. See
`docs/knowledge/log/2026-08-24-LFXV2-3067-the-period-decides-which-amount.md`.

`campaign_budget` is an ATTRIBUTED resource of `campaign`, which is what allows its fields
in a `FROM campaign` query. Attribution does not segment, so the at-most-one-row guard
still holds — and the query deliberately selects no `metrics.*` or `segments.*` field,
either of which would segment the result and make that guard fire on healthy campaigns.

Same fail-closed contract as `GetCampaign`: one campaign yields settings, a genuine
absence yields `(nil, nil)`, and anything unverifiable is an error. The same
decode-integrity guards run too (invalid UTF-8, unpaired surrogate escapes, duplicate JSON
keys, an unhonoured id filter). Unlike `GetCampaign`, REMOVED campaigns are NOT filtered:
"removed upstream" is the most actionable divergence this read can surface, and excluding
it would report the campaign as absent and hide the finding.

A budget that is PRESENT but unparseable is an error rather than an absence —
`parseSettingsInt` differs from `parseMetricInt` in exactly this way, because a budget is
not a counter: an empty one is a field that could not be read, and answering `0` would be
a claim about the campaign rather than about the read. The malformed value is never echoed
into the error, only the field name.

## Campaign budget update (LFXV2-2665)

`UpdateCampaignBudget` (in `budget_update.go`) sets a budget resource's amount with one
`campaignBudgets:mutate`. It is the write side of the settings readback, and it addresses the
BUDGET, not the campaign: Google's `campaign_budget` is a separate resource, so the call takes a
`budgetID` rather than a campaign id — which is why `settingsQueryFields` now selects
`campaign_budget.id` and `CampaignSettings` carries `BudgetID`. Without that id there is nothing
to write, and the dispatch layer refuses rather than guessing.

`campaignBudgetUpdate` carries BOTH amount fields as pointers with `omitempty`, and the period
switch selects exactly one: `amount_micros` for DAILY, `total_amount_micros` for
CUSTOM_PERIOD. **The two are mutually exclusive** — `campaign_settings.go` already refuses a
READ row carrying both — so the update mask names exactly the one field being set and the other
is absent from the body rather than sent as zero. Nothing else is in the payload: no `create`,
no `period`, no `delivery_method`, no `explicitly_shared`, so the mutate cannot change the
pacing model or the sharing of a budget it was only asked to re-price.

Input is guarded before the request is built — accounts validated, a non-empty numeric budget id
(checked against `customerIDRE`, which also rejects a path-traversal or query-string payload in
the id), and strictly positive micros — and each guard returns without issuing an API call. The
amount arrives already converted by **`ValidateBudgetMicros`**, extracted from the create path
rather than duplicated so the create and the update can never disagree about what a valid budget
is (`maxBudget`, `microsPerUnit`, and the refusal of NaN/Inf/non-positive values all live in the
one function). The mutate is sent with `idempotent=true`: re-applying the same amount converges
on identical state, which is what lets the retry layer retry it and what lets the service tell a
caller an unconfirmed outcome is safe to re-send once verified.

**A 2xx is not by itself a confirmed write.** The response is decoded through the same
`firstResourceName` the create path uses, and then — **before** the id is compared —
the WHOLE resource name is validated with `validateResourceKind("campaignBudgets", rn, true)`,
the guard the campaign create path has made since it was written. `firstResourceName` extracts
only the trailing path segment, so `customers/OTHER/campaignBudgets/555` and
`customers/{ours}/adGroups/555` both carry the id that was addressed and both pass an id-only
comparison — the service would then persist a new amount on the strength of an acknowledgement
about another account's resource, or about a resource that is not a budget at all. A success
carrying no result, a malformed resource name, an untrustworthy one, or one naming a
different budget returns `unconfirmedBudgetMutateError`, which reports `Unconfirmed()` and so
flows through `IsOutcomeUnconfirmed` like any ambiguous transport failure. The classification is
ambiguous rather than definite on purpose: the request reached Google and was accepted, so
"nothing was modified" is precisely the claim that cannot be made — and the caller's contract is
that a nil return means the amount was APPLIED, because it persists the new figure on that basis.

## Ad group max CPC bid update (LFXV2-2665)

`UpdateAdGroupCPCBid` (in `bid_update.go`) sets one ad group's `cpc_bid_micros` with a
single `adGroups:mutate`. It is the bid analogue of the budget update, and it is modelled
on it line for line — the same guard order, the same acknowledgement contract, the same
reason for each.

The amount arrives as micros from **`ValidateMaxCPCBid`**, which is where the create path's
own bounds live rather than a second copy: NaN and ±Inf are refused, anything below
`minCPCBid` (0.01) or above `maxCPCBid` (100,000) is refused, and the conversion is
`math.Round(bid * microsPerUnit)` so the figure the operator typed is the figure Google
stores. A bid the create path would not accept must not be reachable by editing.

`adGroupCPCBidUpdate` carries `CpcBidMicros` with **no** `omitempty`, for `negative`'s
reason inverted: the update mask names `cpc_bid_micros`, so a dropped field would clear the
bid rather than set it. The guards run before the request is built — accounts validated, a
non-empty ad group id checked against `customerIDRE`, strictly positive micros — and each
returns without issuing a call. The mutate is sent **idempotent**: re-applying the same bid
converges on identical state, which is exactly what makes it safe for the retry layer, and
it is the opposite of the negative-keyword mutate below, which creates and so cannot be.

**A 2xx is not a confirmed write.** The response goes through `firstResourceName`, then —
**before** the id comparison — `validateResourceKind("adGroups", rn, true)`, because
`firstResourceName` returns only the trailing segment and `customers/OTHER/adGroups/555`
and `customers/{ours}/campaignBudgets/555` both carry the id that was addressed. A missing
result, an untrustworthy resource name, or one naming a different ad group returns
`unconfirmedBidMutateError`, which reports `Unconfirmed()` and so flows through
`IsOutcomeUnconfirmed` like any ambiguous transport failure. Ambiguous, not definite: the
request was accepted, so "nothing changed" is the one claim that cannot be made.

## Campaign negative keywords, read and add (LFXV2-2665)

`negative_keywords.go` holds the post-create exclusion lever and the shared mutate core the
create path now calls too.

**`ListCampaignNegativeKeywords`** reads the campaign's live negatives with one GAQL query.
It carries **no status predicate** — GAQL excludes REMOVED resources from
`campaign_criterion` by default, so what comes back is exactly the set that would collide on
a duplicate. (`GetCampaignSettings` is the opposite case and names `campaign.status`
explicitly to opt REMOVED back IN, because there the question is whether the campaign exists
at all.) Every WHERE predicate is **re-applied in code** on each row — negative, KEYWORD
type, the campaign id — for `GetKeywordPerformance`'s reason: the predicate is a request and
the rows are the answer, and a positive, foreign or malformed row folded into the present-set
would silently suppress a keyword the caller asked to add. Zero rows means "no negatives OR no such campaign"; the query cannot tell them
apart, so the caller must not read an empty result as proof the campaign exists.

**Each row must also be able to serve as a KEY, which is a separate question from whether it
matches the predicate.** Three fields carry that weight, and each is refused independently:
the text must be valid UTF-8 **and** non-blank (`utf8.ValidString("")` is true, so the second
check is not implied by the first); the match type must be one of `EXACT`, `PHRASE`, `BROAD`,
because an unrecognised one — `UNSPECIFIED`, `UNKNOWN`, a new enum member — cannot match any
key the caller builds; and the criterion id must be the base-10 spelling of an integer, not
merely present, because it is handed back as an `ALREADY_PRESENT` outcome's identifier and the
mutate path on this same resource already refuses that spelling (`compositeResourceID`). A row
that passes the predicate but cannot be keyed is as untrustworthy as a foreign one: the
keyword it names would read as ABSENT, be sent again, and fail the entire atomic batch —
presenting as a platform rejection of keywords that were perfectly acceptable.

**`AddCampaignNegativeKeywords`** re-validates at the package boundary (an exported method
must not let editing reach a keyword the create path would refuse), then delegates to
`mutateCampaignNegativeKeywords`. The one thing it passes that the create path does not is
the **definite-failure note**: the create path's sentence names a brand-new campaign left
with no exclusions at all, which is false here — this campaign's existing exclusions are
untouched by a batch that never applied. Sharing the core without parameterising that
sentence would tell the operator something untrue about the state a failure left behind.

**Why the caller must pre-read.** `partialFailure` is never set in this client, so the
mutate is ATOMIC: one duplicate criterion fails the ENTIRE batch, including the keywords
Google would have accepted. Sending a keyword the campaign already excludes is therefore not
a harmless no-op, and the only way to avoid it is to know what is there first. The mutate is
sent NON-idempotent for the usual create reason — `campaignCriteria:mutate` has no
idempotency key, so a bounded retry after a 429 whose first attempt may have committed would
double-create the criteria.

Verification mirrors the create path exactly: a short or malformed mutate response, a
resource name whose kind or account is wrong, or a `campaignCriterion` name reporting a
different campaign id each yields `unconfirmedNegativeKeywordError`. Everything proven to have
left the batch unsent yields `notAttemptedNegativeKeywordError` instead — the method's own
boundary guards, an already-cancelled context, whatever `ProbeNotSent` recognises after
`doRequest` returns (a pre-send dial failure, or a context found already done at token
acquisition), and whatever `RequestNotTransmitted` recognises (a body that would not encode, a
token that could not be acquired, a request that would not build, each on the first attempt).
Those four are every error exit of the path that is NOT a reply from Google; what stays unmarked
is an `apiError` carrying a 4xx, which is Google genuinely refusing the batch.
`IsOutcomeUnconfirmed` gives that precedence over every shape-based inference,
because such a failure otherwise looks exactly like a request cut off in flight — and because
the dispatcher's definite arm stamps an unmarked error onto every keyword as `REJECTED`, which
would claim Google refused keywords it was never sent.

## Metrics reads (GA-5)

`GetCampaignMetrics` (in `metrics.go`) reads live impressions, clicks, cost,
CTR, CONVERSIONS and CONVERSION VALUE for one campaign over a predefined
date-range window (e.g. `LAST_30_DAYS`) via a single GAQL `googleAds:search`
query, and derives ROAS from the last two.

`metrics.conversions` is handled differently from the other metrics in two ways,
both of which are properties of the upstream encoding. It is declared **DOUBLE**
in Google's field reference — Google credits fractional conversions under
data-driven and position-based attribution — so it arrives as a BARE JSON NUMBER
rather than one of the quoted int64 strings, and its fraction is carried through
UNROUNDED: a campaign holding 0.4 of a conversion that was rounded to 0 would be
reported as converting nobody, and the `no_conversions` rule reads exactly this
number. Second, because the field is ALWAYS in the SELECT list and Google Ads
REST is proto3 JSON (which omits default-valued fields), an **absent conversions
member is the encoding of a measured 0.0**, not "unmeasured" — the adapter
materialises a non-nil zero, the same way `parseMetricInt` treats an omitted
impressions value as a measured 0. A nil conversions count is reserved for the
platforms that cannot report one at all (X, Reddit, email, and Meta outside its #550 read), which is what
the pointer in `model.CampaignMetrics` exists to distinguish. The window and campaign id are
both validated as constrained (an allow-list of GAQL predefined-date-range
literals, and digits-only respectively) BEFORE string concatenation into the
query, since GAQL has no parameterized queries. int64 metric fields arrive as
JSON strings in the v23 REST response and are parsed via `parseMetricInt`, which
treats empty strings (Google Ads omits zero-valued optional metrics) as zeros
rather than parse errors. CTR is computed client-side (Clicks/Impressions, 0
when Impressions is 0 — never divides by zero). The return type `CampaignMetrics`
is distinct from the domain type `model.CampaignMetrics` (an application-level
neutral staging area), converted at the dispatcher boundary.

`metrics.conversions_value` follows the conversions encoding exactly — DOUBLE, a
bare JSON number, always selected, so an absent member is a measured 0.0 — and
differs from it in one way that matters to every consumer: it is reported in
**WHOLE units of the account's currency, not micros**, so it is deliberately
asymmetric with `cost_micros` beside it. It is not scaled to micros here,
because scaling would invent precision the upstream figure does not carry.
**ROAS is therefore derived in the adapter**, `conversions_value` over
`cost_micros/1e6`, so that no caller ever has to reconcile the two units or
decide for itself what a zero-cost window means. ROAS is a POINTER and is
WITHHELD — nil — whenever the division would not be a measurement: no conversion
value, or no spend. A window that earned value without spending has an UNDEFINED
return on ad spend, and both available substitutions state something false (0
says the campaign earned nothing; an infinity says it earned without limit). A
negative `cost_micros` withholds it too: `parseMetricInt` wraps
`strconv.ParseInt`, which accepts a leading minus, so a corrupt cost would
otherwise divide into a negative ROAS that renders as a real, terrible result.
Google Ads is currently the only adapter that populates either field, and that
is a scope boundary rather than a finding about the other six platforms — the
doc comment on `model.CampaignMetrics.ConversionValue` says so explicitly, so
that a nil there is never read as the kind of claim a nil `Conversions` carries.
`Conversions` states its nil over the read as well, but backs it with a
vendor-by-vendor audit — four channels cannot report a campaign-level count,
and two more withdraw a total on an incomplete response. `ConversionValue` was
audited for neither, so its nil asserts nothing about any platform. Neither field is consumed by `internal/service/rules`:
no rule evaluates a return on ad spend, so nothing fires or fails to fire on
them. They are reporting surface only, on the `campaign-metrics` response.

ROAS is a RATIO, not a percentage (2.4 is 240%), on the same scale as the
`TargetROAS` `bidding.go` sends, so a read compares against the target
directly. Its nil adds no new meaning to the response: which of the three
cases withheld it is read off the sibling fields (`conversion_value` absent,
`cost_micros` 0, `cost_micros` below 0), so it does not repeat the overloaded
nil #175 records for `conversions`, and a PRESENT 0 is always a measurement —
the campaign spent and earned no conversion value.

`WindowFor` maps the platform-agnostic `model.MetricsWindow` (`last_30_days`, …)
onto this package's GAQL literals. It lives HERE, not in the dispatcher, so
Google's dialect never escapes the platform package — the API surface and the
`MetricsReader` interface both speak only the neutral vocabulary. It is a
translation, not a security boundary: the mapped literal still goes through the
`validMetricsWindows` allow-list in `GetCampaignMetrics`, which is what actually
guards the GAQL concatenation. A window it cannot map yields
`ErrUnsupportedWindow`, which the dispatcher joins with
`domain.ErrMetricsWindowUnsupported` so the service layer answers 400 (caller
input) rather than 503, without contacting Google Ads at all. Every branch of that
mapping is pinned by `TestWindowFor_CoversEveryModelWindow` against the literal GAQL
strings, and the table is size-checked against `validMetricsWindows`: a wrong literal
would compile, pass the allow-list, and silently report the WRONG REPORTING PERIOD,
whose only symptom is plausible numbers for the wrong dates.

**A decode error names the failing field, never its value.** Metric values arrive as
strings in the upstream body, and the service's default failure branch renders a
platform error into a warning log — so interpolating the raw value into the error text
is a log-injection path from an attacker-influenceable response. `GetCampaignMetrics`
reports which of `impressions` / `clicks` / `costMicros` failed to parse and stops
there; the value stays out of the log stream. Pinned by
`TestGetCampaignMetrics_NonNumericMetricFieldIsTransportError`, which asserts both
halves — the field name present, the value absent.

`Client.CustomerID` exposes the ad account the client is bound to, and
`CampaignResult.CustomerID` records the one a campaign was CREATED under (stamped on
every partial too, so an ambiguous create is reconcilable in the right account). The
pair exists because a Google Ads campaign id is unique only WITHIN a customer, while
the project's connection is mutable — `UpdateGoogleAds` can re-point it at another
account. `ReadMetrics` compares the two before querying: mismatched, it returns
`domain.ErrCampaignAccountMismatch` (409) rather than issuing a GAQL query that
Google answers with an empty result set indistinguishable from genuinely zero
activity — or, on an id collision, with another account's numbers. Campaign rows
predating the field fall back to the `ocid` parameter of the stored
`googleAdsUrl`; when neither is present the identity is unknown, which cannot prove
a mismatch, so the read proceeds.

**UNVERIFIED ASSUMPTION**: a `segments.date` WHERE-filter without `segments.date`
in SELECT returns one row aggregated over the whole window, not one row per day.
Not yet verified against a live Google Ads account with >1 day of data in the
window.

## Geo targeting (LFXV2-3283)

**Who the criteria reach (#699).** Every channel create sets
`geoTargetTypeSetting.positiveGeoTargetType`, from `CampaignInput.positiveGeoTargetType()`:
`PRESENCE` unless the caller sends `GeoTargetType` `presence-or-interest`, which sends
`PRESENCE_OR_INTEREST`. Any other value is refused in `preflightCampaignInput` by
`validateGeoTargetType`, before the budget mutate. Google's own default is the permissive reading,
so this client never leaves the setting out.

`geo.go` owns location targeting for BOTH channels. Before it, neither create
path attached location criteria: `CampaignInput` carried no geo field at all, so
a campaign created through the service served wherever the ACCOUNT's defaults
allowed — for an event campaign, most of the budget spent outside the region it
was bought for.

**Country codes in, Google constants out.** Callers pass ISO 3166-1 alpha-2
codes (`CampaignInput.GeoTargets`), the vocabulary `metaConfig`/`redditConfig`
already use. Google Ads does not address locations that way: a location
criterion carries `geoTargetConstants/{id}`, a NUMERIC constant from Google's
published table. `geoTargetConstants` maps between them, ported verbatim from the
legacy Express implementation's `GEO_TARGET_MAP` (`lfx-self-serve`
`campaign-proxy.service.ts`) so both paths target the same places during the
cutover. The ids bear NO arithmetic relation to the code (`US`→2840,
`GB`→2826), so a mis-transcribed entry targets the WRONG COUNTRY while looking
entirely valid — which is why the map is a curated country subset that is
reviewed, rather than a fetched data file.

**The attach LEVEL differs per channel, and that is the trap.** Search takes
CAMPAIGN-level criteria (`campaignCriteria:mutate`); Demand Gen REJECTS those and
takes the same criterion on the AD GROUP (`adGroupCriteria:mutate`). A single
implementation attaching at the campaign level works on Search and is refused on
Demand Gen — after the budget and campaign have already been created and cost
money. Hence two payload types and two functions named for their level
(`createCampaignGeoTargeting` / `createAdGroupGeoTargeting`) rather than one with
a level parameter that a caller could get wrong.

**An unmapped code is REFUSED, not dropped.** `validateGeoTargets` runs in the
PREFLIGHT, before the first (budget) mutate, so a typo like `"USA"` fails while
nothing paid exists. Dropping it instead would create a campaign with no criteria
that spends worldwide and reports success — the exact defect this slice fixes.
This is the opposite of meta's default-to-`US`, which is safe there only because
Meta's criteria attach during creation rather than after it. It also runs in
`ValidateCampaignInput`, so the ADOPTION path (which returns before
`CreateCampaign`) cannot accept an input the create path would refuse.

**Empty stays a no-op.** No geo targets means no criteria request at all and the
pre-LFXV2-3283 behaviour, because every caller predating the field omits it and
failing them outright would break dispatches that work today. The dispatcher logs
a WARN instead, so an untargeted create is findable in the logs rather than
inferred from a Google Ads bill. `CampaignResult.GeoCriterionIDs` records what
was created — campaignCriterion ids on Search, adGroupCriterion ids on Demand
Gen, so reconcile against the level the channel uses.

Failures follow the same contract as every other post-campaign step: the criteria
call happens AFTER the campaign exists, so an error is returned ALONGSIDE the
non-nil result, never as `(nil, err)` that would discard the claim on a campaign
that spends.

## Search serving readiness: CPC bid, flight window, negative keywords

Three independent gaps that each kept a created campaign from being something a
human could simply un-pause. All three are OPTIONAL and all three are no-ops
when absent, because every caller that predates them omits them and failing
those creates would break dispatches that work today.

**CPC bid (`adgroup_ad.go`).** `CampaignInput.CPCBid` is a manual CPC bid in
whole units of the ad ACCOUNT's currency — the same denomination as `Budget`,
with no FX conversion — converted to `adGroup.cpcBidMicros` by
`validateCPCBid`. `0` means UNSET and omits the field entirely rather than
inventing a default: an explicit `"cpcBidMicros": 0` is a different request (a
zero bid), not an absent one. The omission is performed by `omitempty` on
`adGroupCreate.CpcBidMicros`, not by a presence flag out of the validator —
`minCPCBid` is what stops the two meanings colliding, since an accepted bid
never rounds below 10000 micros. (`internal/platform/microsoft/targeting.go`'s
`validateCpcBid` does return such a flag; its payload is not `omitempty`-driven,
so it has to.) The accepted window is `0.01`..`100000.0`, and NaN/Inf are
rejected explicitly because they pass every ordered comparison. The window is
not a Google platform limit — Google documents no account-currency minimum to
fall back to, so unlike the Microsoft client there is no second clause that
substitutes one. It is deliberately loose: it exists to catch the
micros-vs-units mistake (a caller passing `2_500_000` meaning 2.50), and
over-refusal — refusing a bid Google would have accepted — is the worse
failure.

**The ceiling is sized for the weakest currency, not for USD.** It started at
`1_000.0`, copied from the Microsoft client's window, and that is the one place
copying it was wrong: the value is in the ACCOUNT's currency and is never
converted, so a dollar-shaped ceiling refuses ordinary bids in the zero-decimal
and low-unit currencies an LF account can be opened in — 1000 JPY is under $7,
2000 KRW under $2. That is the over-refusal the paragraph above calls the worse
failure, committed by the guard meant to avoid it. `100_000.0` still catches
what the guard is for, since a micros-shaped bid starts at `1_000_000` for one
unit — an order of magnitude above the ceiling in every currency — while
clearing any real bid in any of them. The Microsoft window is unchanged; the
two are no longer the same number, and that is deliberate.

**A bid is REFUSED on Demand Gen, not dropped.** `demandGenAdGroupCreate` has no
`cpcBidMicros` field and `demandgen.go` never reads `pf.cpcBidMicros`, so
accepting one there would validate it, convert it, and silently discard it —
the same defect LFXV2-3283 fixed for geo. The refusal keys on a SUPPLIED bid,
not on the channel, so the unset shape every existing Demand Gen caller sends
still validates. It costs nothing upstream either: Demand Gen has no manual CPC
strategy here (`demandGenBiddingStrategies`), so no bid supplied here could have
reached a Google call that wanted it. The ad-group step string says what was set or that nothing was, and
does NOT claim a serving consequence; whether a bid is what makes a given ad
group eligible has not been verified live.

**A bid is also refused under an automated strategy**, for the same
refuse-don't-drop reason: Google keeps an ad-group bid under `maximizeConversions`
and friends but never bids it, so accepting one would take an instruction and
make it inert. The check covers a per-group `cpcBid` in `AdGroups` as well as the
campaign-level field, because a campaign-field-only check would miss exactly the
override a caller reaches for first.

**Flight window (`campaign.go`, `demandgen.go`).** `StartDate`/`EndDate` are
`YYYY-MM-DD` — spelled as the meta and reddit configs spell them —
and `validateFlightWindow` renders them into the **v23** `startDateTime` /
`endDateTime` request fields as `"<date> 00:00:00"` and `"<date> 23:59:59"`.
Those boundaries are what make the end date INCLUSIVE — the campaign serves
through the end of the named day — and the instant is read in the AD ACCOUNT's
timezone, which this client is never told, so the wall-clock string is passed
through unconverted; guessing a zone would move either end by a day.
Those are the same v23 names the settings readback documents above: the pre-v23
`startDate`/`endDate` spellings are rejected as unrecognized, so the request
side had to be written against the new names from the start. The flight window
is a property of the campaign, not of the channel, so BOTH the Search and the
Demand Gen create carry it. Each date is independently optional: an absent
start leaves Google's default (the campaign starts when enabled), an absent end
leaves it running until someone stops it — there is no `2037-12-30` sentinel
to write any more.

Validation is a format regex THEN `time.Parse`, not `time.Parse` alone:
`time.Parse("2006-01-02", …)` accepts single-digit months and days, so
`2026-1-5` would otherwise pass and reach Google in a shape it rejects (the
meta client pairs them for the same reason). The only cross-check is
`!end.Before(start)` when both are present — a SAME-DAY window is accepted,
because the explicit day boundaries make it a real 24-hour flight (a one-day
event promo), and refusing it would both contradict the reason those boundaries
exist and refuse a create Google accepts. There is deliberately **no
past-start-date check**, diverging from the meta client: Google interprets
these in the ad account's timezone, which this client does not know, so a UTC
"today" would refuse creates Google accepts — over-refusal again being the
worse failure.

**Negative keywords (`targeting.go`).** `NegativeKeywords` become CAMPAIGN-level
`campaignCriteria` with `negative: true`, batched into ONE atomic mutate by
`createCampaignNegativeKeywords` — since LFXV2-2665 a thin wrapper over the shared
`mutateCampaignNegativeKeywords` in `negative_keywords.go`, so the create path and
the post-create lever below build byte-identical operations and cannot drift on
`negative`, on the match-type mapping, or on how a mutate response is verified.
Campaign level is a choice, not a constraint:
an exclusion attached there keeps applying to any ad group added later, which an
ad-group criterion would not. It is also deliberately NOT folded into the
existing geo `campaignCriteria:mutate` — a shared mutate would make either
list's failure discard the other, and geo's failure sentence ("it has NO
location criteria and would serve worldwide if enabled") would be false for a
dropped negative.

`negative` carries **no** `omitempty`. The field's whole purpose is to be
`true`, and a serialisation that dropped it on a `false` would create a
POSITIVE keyword — i.e. buy the traffic the caller asked to exclude. A test
pins both values on the wire.

Validation shares `validateKeywordList(noun, keywords, max)` with the positive
path, which is what keeps the positive path's four error strings
byte-identical while every negative-path message says "negative keyword". The
cap is `maxNegativeKeywords = 60`, matched to the positive cap rather than set
tighter: the 2026-08-13 incident where a 20-keyword cap blocked every default
create is the reason a cap here is sized for real inputs, not for tidiness.
Dedupe is **per list** — a term may legitimately be both a positive and a
negative keyword, so a cross-list collision is not refused.

SEARCH only, and **refused** on Demand Gen rather than ignored.
`createCampaignNegativeKeywords` is reached only from `CreateCampaign`'s
cascade; `CreateDemandGenCampaign` never reads `pf.negativeKeywords`, so
accepting the list there would validate every term and discard the lot while
the operator reads "campaign created" and believes the exclusions are live.
This deliberately does NOT follow `Keywords`, which IS ignored on that channel:
Demand Gen creates no ad and no keyword criteria, so a positive keyword has
nothing to attach to and the closing step says so, whereas an exclusion exists
to STOP spend and a silent drop keeps the campaign paying for exactly the
queries the caller named. The refusal keys on a *supplied* list, so a Demand Gen
caller who omits the field is unaffected.

All three are validated inside `preflightCampaignKind`, BEFORE the first budget
`:mutate`, so a bad local input can never orphan a paid resource; the same
validation runs in `ValidateCampaignInput`, so the adoption path cannot accept
an input the create path would refuse. The negatives mutate itself runs after
the campaign exists and so follows the usual partial-result contract: an error
comes back ALONGSIDE the non-nil `*CampaignResult`, never as `(nil, err)`.
`CampaignResult.NegativeKeywordCriteriaIDs` records the criterion ids created,
with the same three-way presence convention `GeoCriterionIDs` documents.

## Search campaign completeness: geo depth, criteria, extensions, ad groups

Four further slices, each optional and each a no-op when absent, that take the
Search create from "a campaign a human can un-pause" to one that expresses what a
real event campaign is bought for. Everything here is validated inside
`preflightCampaignKind` — before the first budget `:mutate` — and therefore also
by `ValidateCampaignInputKind`, so the adoption path refuses exactly what the
create path refuses.

**Validate with the KIND, not `ValidateCampaignInput`.** These slices are what
made `preflightCampaignKind`'s `kind` parameter load-bearing: it used to feed
only `ComposeName`, and now it gates every Search-only refusal below — proximity,
the four criteria kinds, the extension assets, the ad-group list and the CPC bid.
`ValidateCampaignInput` assumes Search and so validates a Demand Gen request
against the wrong gates; `ValidateCampaignInputKind` takes the kind and is what
the dispatcher calls. The distinction only matters on the ADOPTION path, where
it matters entirely: the create path would still have been refused by
`CreateDemandGenCampaign`, but adoption returns before any create runs, so
validating as Search accepted a Demand Gen request carrying Search-only fields
and snapshotted config that is never applied. An unknown kind is deliberately
NOT rejected — it gates nothing and falls through to the un-restricted Search
treatment, which cannot refuse a create Google would have accepted.

**Geo depth (`geo.go`).** Three additions to the country-code targeting above.

`GeoTargets` now also accepts a RAW numeric geo target constant id, which is the
only way to address a city, region, metro or postal code: the curated country map
cannot express them, and curating them here would mean shipping ~100k rows Google
revises. `resolveGeoList` tells the two spellings apart by SHAPE — two letters
versus all digits — so they cannot collide and no caller has to declare which
kind an entry is.

A numeric id is not merely digit-shaped, though: `resolveGeoEntry` puts it
through `canonicalCampaignID` — REUSED, not reimplemented, because it is already
this package's answer for exactly this class of value (see its use on ad group
and criterion ids in `ValidateKeywordActions`). That collapses every spelling to
one and refuses the three faults that are decidable WITHOUT a lookup: `"0"` names
nothing, `"02840"` is a non-canonical spelling of `2840`, and a 21-digit run
overflows the int64 Google exposes these ids as. All three are permanent local
input faults that Google would otherwise reject at `campaignCriteria:mutate` —
which runs AFTER the budget and campaign are committed — so catching them in the
preflight is what keeps a typo from stranding a paid campaign.

What is still NOT checked is existence: whether `1014044` names a real place
needs Google, and `ValidateCampaignInput`'s contract forbids sending a request,
so a well-formed id naming nothing is refused upstream AFTER the campaign exists.
That is the honest cost of reaching past the curated map, and it is why the
country path — which this client CAN check locally — still fails before any
mutate.

`ExcludedGeoTargets` is the exclusion list, going through the same
`resolveGeoList` with a different noun so a rejection names the list the operator
has to fix; `validateExcludedGeoTargets` exists as its own entry point for the
same reason `validateNegativeKeywords` does. A location appearing in BOTH lists
is refused: Google resolves that contradiction by letting the exclusion win, so
the campaign would silently not serve where the caller plainly asked it to.
Exclusions work on BOTH channels — an excluded location is the same criterion at
either level — which is why the `maxGeoTargets` cap bounds each list separately.

`ProximityTargets` is radius targeting, the one location shape that is not a place
in Google's table and hence a struct rather than another entry in a geo list.
Decimal degrees in, microdegrees out (`microDegreesPerDegree`, the same shape
`microsPerUnit` has for currency). `RadiusUnit` is required with no default,
because a radius of 50 is two very different campaigns depending on the unit and
guessing would silently buy ~2.5x or 0.4x the intended area. It is REFUSED on
Demand Gen rather than dropped: that channel attaches location criteria on the ad
group, where proximity has not been verified against a real account, and the two
honest options were to refuse locally where refusing is free or to find out after
a paid campaign exists. Lift it the moment someone confirms the behaviour live.

An exact repeat COLLAPSES, keyed on the rendered `proximityInfo` — microdegree
coordinates, radius and normalised unit — which is the same rule `resolveGeoList`
applies by resolved id, and for the same reason: Google rejects a duplicate
criterion, and it rejects it at the criteria mutate, after the campaign exists.
Collapsing rather than refusing is what separates this list from `AdSchedules` and
`DeviceBidModifiers`, which refuse a repeat whose bid modifiers DISAGREE. The
difference is in the payload, not the policy — a proximity target carries no bid
modifier, so two entries rendering to one tuple say the same thing and nothing is
dropped by keeping one. Units are deliberately not converted: 10 MILES and 16.09
KILOMETERS is a conversion rather than a spelling, and whether Google treats them
as one criterion is not locally decidable — the line `validateAdSchedules` draws at
interval overlap. The `maxProximityTargets` cap is checked against the SUBMITTED
count, before collapsing, exactly where `resolveGeoList` checks its own.

`maxGeoTargets` rose from 30 to 60 with this slice. The old value carried the note
that the map's 30 entries made it unreachable without duplicates — which stopped
being true the moment raw ids were accepted, since a metro-level campaign targets
far more than 30 places. The 2026-08-13 incident is the standing precedent: a cap
the product's own callers exceed by default refuses creates Google would have
accepted.

`maxGeoTargets` rose again, from 60 to 500 (#515). The live KubeCon NA 2026 Demand
Gen YouTube campaign targets 63 locations (50 US state-level ids and 13 Canadian
provinces and territories), and a DMA-level US campaign needs about 210. The
one-mutate rule holds at the cap: 500 inclusions, 500 exclusions and 20 radius
targets in one `campaignCriteria:mutate` (Search), and 500 + 500 in one
`adGroupCriteria:mutate` (Demand Gen ad group), passed validateOnly probes on
2026-11-06. `TestResolveGeoList_CapIsFiveHundredPerList` and the two
`FullGeoListsStayInOneMutate` tests pin both.

**Language, schedule, device and demographic criteria
(`campaign_criteria.go`).** Four more campaign-level criterion kinds, all built by
`validateCriteriaPlan` and posted in ONE `campaignCriteria:mutate` separate from
the geo and negative-keyword calls — the same reasoning the negatives section
gives: a shared mutate would make either list's failure discard the other, and
each call's failure sentence would then be false for the other's contents.

**Search sends no languages (#977).** Google ends manual language targeting on Search in
January 2027 and then refuses the criterion with `OPERATION_NOT_PERMITTED_FOR_CONTEXT`. In
this one batch that would lose the schedules, devices and demographics too, and stop the
create before its ad group. So `validateCriteriaPlan` validates the list on Search, leaves it
out of the plan and counts it in `languagesNotSent`, and the cascade adds the step
`Languages not applied: N requested, …`. It is dropped rather than refused because self-serve
sends EN by default. Display, Video, Performance Max and Demand Gen still send theirs.

`Languages` resolve ISO 639-1 codes or raw numeric constant ids by the same
shape test the geo list uses, deduped by resolved id — and, exactly as on the
geo side, a numeric entry must be the CANONICAL spelling of its id.
`resolveLanguageList` puts it through the same reused `canonicalCampaignID`,
refusing the same three locally-decidable faults: `"0"` names nothing,
`"01000"` is a non-canonical spelling of `1000` that would send TWO criteria
for English, and a 21-digit run overflows the int64. Collapsing every spelling
to one is also what makes the dedupe below it correct — a leading zero would
otherwise defeat it. `AdSchedules` carry
Google's enum-valued minutes (`ZERO`/`FIFTEEN`/`THIRTY`/`FORTY_FIVE`), an end
hour that reaches 24 only at minute 0, and an end strictly after the start.
Intervals on one day are checked for OVERLAP and counted against Google's
per-day limit, both refused upstream and both locally decidable, so leaving
them to Google would mean discovering a typo at the criteria mutate with the
budget already committed. The half-open window is what makes overlap decidable,
and the test matches it exactly — `startA < endB && startB < endA` — so
09:00-12:00 and 12:00-17:00 do NOT overlap and the ordinary split-day schedule
a naive "do they touch" test would refuse still passes; that over-refusal is
pinned by its own test rather than left to the reader. Comparison is on minutes
of the day, the same form the empty-window check uses, so 24:00 is 1440.
`maxAdSchedulesPerDay` is the half of the ceiling `maxAdSchedules` cannot
express: 42 is 6x7, so a list satisfying the global cap can still put seven
intervals on Monday and none on Sunday. An EXACT repeat is a different question
again, and is collapsed BEFORE the overlap test so the caller is told which
defect they actually have:
the same day with the same half-open window is one criterion written twice, and
Google refuses the second as an overlapping ad schedule after the campaign
exists. It is collapsed when the two entries agree and REFUSED when they
disagree about the bid modifier — the device rule, for the device reason: one
of the two values would be the one silently dropped. `sameBidModifier` compares
by value so a repeat carrying the same adjustment through a separate pointer
still collapses; NaN cannot reach it, because `validateBidModifier` runs
earlier in the same loop iteration. `DeviceBidModifiers` refuse a repeated
device, which Google rejects as a criterion conflict only after the campaign
exists.

The accepted device vocabulary is MOBILE, DESKTOP and TABLET (`deviceTypes`), plus
CONNECTED_TV on Demand Gen (`demandGenDeviceTypes`, #474; see "Demand Gen
parity" below) and Performance Max (`performanceMaxDeviceCriterionIDs`, #500; see
"Performance Max device exclusions" below). `OTHER` is absent because it is a reporting bucket rather than
something a campaign bids on, and TV screens are absent elsewhere because Google
documents that device only for Display and Video campaigns — a sentence the Demand Gen
probe contradicts, since it accepted CONNECTED_TV there, so that documentation is not a
reliable boundary in either direction. When this vocabulary was
written, Demand Gen refused every criterion in the group and Search was the only kind
that reached the map, so the omission merely restated an upstream rule and cost
nothing. **Video and Display now reach it too** (`validateCriteriaPlan` narrows only
Demand Gen and Performance Max), and on exactly those two channels Google DOES support
TV screens — so the omission has become this client's own limitation rather than
Google's. It stays closed deliberately: Google's documentation does not settle
whether a `CONNECTED_TV` campaign criterion carries a BID MODIFIER, this client
cannot send the criterion without one, and a wrong guess lands at the
`campaignCriteria:mutate` AFTER the budget and campaign are committed, with the
only reachable account a production one where even a `validateOnly` mutate is a
POST. Closing it needs a verification this client cannot currently run — which
is a different thing from the Demand Gen case, where offering the knob meant a
value whose best case was silently inert and whose worst case was a rejected
mutate after the spend was committed. Neither is the over-refusal this package
guards against: over-refusal is failing a create Google would have accepted and
MEANT, and no caller has yet asked this service to bid on a TV screen.
The device list is capped at the size of the channel's vocabulary (3, or 4 on Demand
Gen) rather than Google's enum — the cap's claim is "a longer list must contain a
duplicate", which is true by construction when the cap IS the vocabulary's size.
`ExcludedAgeRanges`/`ExcludedGenders` are exclusions by construction, because
Google targets demographics by excluding the buckets you do not want.

`AdSchedule.BidModifier` is a `*float64` on BOTH this type and the dispatcher's
wire type, and the pointer is load-bearing: an explicit `0` must stay distinct from
"unset", and a value-typed hop anywhere along the path would make every unadjusted
interval look like a `0`. `DeviceBidModifier` takes a plain `float64` because a
device listed without a modifier would say nothing at all. `validateBidModifier`
mirrors Google's own rule — `0.1`..`10.0`, the ONE range both criteria share — and
takes `allowZero` for the one difference: exactly `0` is the -100% opt-out on a
DEVICE only. An ad schedule passes `false`, because Google's CampaignCriterion
contract admits only `0.1`..`10.0` for a schedule modifier, so a `0` would fail the
criteria mutate after the budget and campaign exist (lfx-self-serve #5088). The
refusal names the schedule index and, for a `0` only, the escape: omit `BidModifier`
to serve at the normal bid in that window; to stop serving in it, remove the interval
and keep at least one other — an empty schedule serves around the clock, so there is
no schedule-level "never serve". Any other out-of-range value gets the plain range
message. No validateOnly probe of
a `0` schedule modifier exists; the rule rests on Google's documented contract.

Demand Gen takes four of the five, at two levels, each verified by a validateOnly probe
on 2026-11-03. Languages go on its AD GROUP (#459): Demand Gen refuses a CAMPAIGN-level
language and its ad group accepts `language` criteria, so the cascade attaches
`plan.languages` there — see "Demand Gen audience and language criteria" below. Ad
schedules and devices go on the CAMPAIGN (#474), in the probed shapes only; the
demographic exclusions stay refused — see "Demand Gen parity" below.

**A device bid ADJUSTMENT is refused by the bidding strategy, not by the channel,
and the two rules must not be folded together.** `validateBiddingPlan` refuses a
NON-ZERO `DeviceBidModifier` whenever the strategy is anything but manual CPC: Google
stores the adjustment and never bids it while the campaign bids automatically, so the
operator who asked for "-30% on tablet" reads "campaign created" and gets neither the
adjustment nor a signal. It is the `CPCBid` arm's rule one field over, and it is keyed
on the strategy because that is where the constraint lives — Video and Display both
default to `maximizeConversions`, and Search can be switched to one, so keying it on
Performance Max (as the criteria-side arm reads) silently under-refused on three
channels. A modifier of exactly `0` is NOT refused: that is the -100% opt-out, a device
EXCLUSION is honoured under automated bidding, and refusing it would be the
over-refusal these guards exist to avoid. The separate Performance Max arm in
`campaign_criteria.go` stays, and is about the CHANNEL: Google refuses a non-zero device
modifier on Performance Max outright (`OPERATION_NOT_PERMITTED_FOR_CAMPAIGN_TYPE`), so
that arm refuses it whatever the strategy and accepts only the 0 exclusion (#500).

**Ad extensions (`assets.go`).** Sitelinks, callouts and structured snippets are
created as account-level `assets:mutate` operations and then LINKED to the
campaign by `campaignAssets:mutate` with an `AssetFieldType`. The link operation
references the resource name the create RETURNED, never one rebuilt from an id —
a rebuilt name that happened to be wrong would link a different asset and the
mutate would still succeed. Both calls verify `len(results) == len(ops)` and that
each returned name parses to this account and this campaign.

Text limits are RUNE counts, not the double-width WEIGHT `ad_copy.go` uses for RSA
copy: Google applies the same CJK doubling to extension text, so a 25-rune
Japanese sitelink is refused upstream. That is deliberate under-refusal — counting
weight locally would refuse mixed-script text Google might accept. And over-long
extension text is REFUSED rather than truncated, as caller RSA copy is since #441:
only the RSA path's own generated default lines may be cut (this service wrote them),
while extension text was written by a human for a reason.

A sitelink needs both description lines or neither: Google renders one line as if
it had none, silently discarding copy. A structured snippet needs 3..10 distinct
values, below which Google will not serve it, and its header is checked for SHAPE
only — the valid header vocabulary is LANGUAGE-DEPENDENT and Google revises it, so
a local allow-list would refuse headers Google accepts.

**Call, promotion and price extensions (`assets_extended.go`).** The same two-mutate
shape carries three more asset types, each its own `assetCreate` oneof arm.

A call extension is a country code plus a phone number. Letters are REFUSED: Google
rejects vanity numbers such as 1-800-FLOWERS, and accepting one locally would create
an asset that can never serve. Numbers de-duplicate on country plus digits-only form,
so the same line written two ways counts once.

A promotion carries two Google oneofs, and both are enforced locally rather than left
to upstream to pick: exactly one of `DiscountPercent` / `DiscountAmount` (both and
neither are refused), and at most one of `PromotionCode` / `OrdersOverAmount` — an
offer cannot be both code-gated and spend-gated. A percentage is sent as micros of a
FRACTION (`percentOffScale = 10_000`, since Google's 1,000,000 means 100%), so 25%
becomes 250,000; writing it as micros of a percentage would discount by a hundredth
of what the caller asked.

The promotion's two date windows — serving and redemption — are ordered
INDEPENDENTLY, each requiring only its own start before its own end. Nesting one
inside the other would refuse the ordinary case of an offer that stays redeemable
after the ad stops running.

A price extension needs 3..8 offerings, below which Google will not serve the table,
and headers de-duplicate case-insensitively because Google serves one row per header.
Every offering carries its OWN clickable destination, so each one is tagged by
`buildTaggedFinalURL` and bounded by `maxFinalURLBytes` exactly as a sitelink is.

`Occasion`, the price `Type`, `PriceQualifier` and an offering's `Unit` are checked
for SHAPE only (`enumShapeRE`), on the same reasoning as structured-snippet headers:
Google revises these enums, and a local allow-list would refuse values Google accepts.

**Lead forms (`assets_leadform.go`).** The seventh asset type, and the only one that
changes WHERE THE LEAD GOES: a sitelink sends the user to the advertiser's site, a
lead form collects their name and email inside Google and holds them for retrieval.
Attaching one silently changes what "a conversion" means for a campaign whose brief
assumed site registrations, which is why the privacy-policy URL is required by Google
rather than optional and why a form with NO fields is refused rather than created
empty — a form that collects nothing cannot generate a lead.

At most ONE per campaign. Google links a single lead form, so a second would be
created as an account-level asset and only then refused at the LINK, leaving exactly
the "litter rather than a leak" this package already names. `maxLeadFormExtensions`
is therefore an UPSTREAM limit, not a payload bound.

The post-submit headline and description are ALL-OR-NOTHING, on the sitelink
description precedent: one without the other renders a half-written thank-you screen
the caller cannot see before it is live. The post-submit BUTTON stands alone, because
Google renders it on its own default screen too. `CallToActionType`,
`PostSubmitCallToActionType`, `DesiredIntent` and every field's input type are
SHAPE-checked only, like `Occasion` above.

The privacy-policy URL is the reason `validateServableURL` exists. It must be held to
exactly the same checks as an ad destination — http(s) only, host required, no
embedded userinfo, no malformed query, never echoed back into an error — but must NOT
be UTM-tagged: it is a link Google renders inside the form, not a destination this
campaign claims a click on, and tagging it would attribute a policy read as an ad
click and could break a query the policy host parses itself. Rather than write a
second, laxer URL validator, the non-tagging half was split out of
`buildTaggedFinalURL`, which now calls it and reuses the parsed `*url.URL` it returns.
The validator is PURE, so Search's preflight stays pure.

IMAGE and LOCATION extensions — and the lead form's optional BACKGROUND IMAGE — are
deliberately absent. Each of the first two carries bytes, as does the background
image, so supporting any of them would give the SEARCH preflight a network fetch phase
it does not have today — a change to this package's central "Search preflight is PURE"
claim, and so its own commit. A location extension cannot be created through this API
at all: it is derived from a Business Profile linked to the account. A lead form
without a background image renders on Google's default and is servable. All are named
gaps, not oversights.

Sitelinks, callouts and structured snippets are accepted on Search and on Performance Max
(#461), linked at the campaign level by the same two mutates; sitelinks alone are accepted on
Demand Gen (#474), verified by a validateOnly probe and created by the same
`createCampaignAssets`, and Demand Gen refuses the other six. The other four types are
SEARCH only, and every other channel refuses all seven, since those channels use different
asset models entirely. The fence names the three channels it admits
(`kind != campaignKindSearch && kind != campaignKindDemandGen && kind !=
campaignKindPerformanceMax`), so a channel added later refuses them automatically rather
than inheriting Search's treatment by default.

**Multiple ad groups and multiple RSAs (`adgroup_plan.go`).**
`CampaignInput.AdGroups` turns the single-group cascade into one group per theme,
each with up to `maxAdsPerAdGroup` (3) responsive search ads. `validateAdGroupPlans`
takes the group the campaign-level fields already produced as its `base` and uses
it as BOTH the no-`AdGroups` answer and the source of every per-group fallback —
which is what keeps "inherit" meaning exactly what the single-group path would
have done, rather than a second set of defaults that could drift from it.

Inheritance is PER FIELD, not all-or-nothing: a group that sets only `Keywords`
keeps the campaign's bid, audiences and ad copy. `CPCBid: 0` inherits too, since 0
already means "unset" at the campaign level. Each override is validated by the
same function as its campaign-level counterpart — `validateKeywords`,
`validateAudienceSegments`, `validateCPCBid` — so a group's vocabulary cannot
drift from the campaign's.

A group's name is a THEME LABEL appended to the composed campaign name (on a
convention-named campaign, #697, the label alone since #766: `namedAdGroupName`), and
duplicates are refused CASE-INSENSITIVELY: Google's own duplicate check is, and a
collision surfaces at the mutate, by which point the earlier groups in the list
already exist. The key is `adGroupNameKey` (`textfold.Key`, the `strings.EqualFold`
relation, shared with the Display list since #475's review and the Demand Gen list since
#480), and an over-long composed name is refused by `namedAdGroupNameTooLong`, which names
the group by position and says to shorten `Project`, `EventName` or the label — Search's
base is `ComposeName`, which carries both caller fields, where the Demand Gen and Display
bases carry `EventName` alone. Duplicate ad COPY across two
ads in one group is NOT refused —
Google accepts it, it is wasteful rather than invalid, and a guard upstream would
not apply is the expensive kind of wrong.

The groups are created in order, and because every one of them is created after
the campaign exists, the partial-result contract covers them: a failure at group
N returns the error alongside the non-nil result, and says which group of how many
failed with how many were created before it.

**Search parity: display paths, ad-group negatives, income and parental exclusions
(#473).** Four inputs close the gap between an LFX-built Search campaign and the live
KubeCon NA 2026 one. Each is optional, validated before the budget mutate, and refused off
the channels named below. The live behaviour each encodes was checked with validateOnly
probes on 2026-11-03 (v23). The 15/16 path boundary was probed in ASCII; the double-width
weighting and the refused characters follow the RSA headline and Performance Max path rules
and were not probed separately.

- `CampaignInput.Path1`/`Path2` and `AdSpec.Path1`/`Path2` are the responsive search ad's
  display paths, sent as `responsiveSearchAd.path1`/`path2` (omitted when unset, so an ad
  without them is the old payload). `validateSearchAdPaths` (`ad_copy.go`) caps each at 15
  in the headline's double-width weight (`textWeight`); the probe accepted 15 and refused 16
  with `TOO_LONG`. It refuses the same characters as the Performance Max paths — any
  whitespace (`unicode.IsSpace`, so NBSP and U+3000 too), any control character, and
  `/?#&=`, through the shared `displayPathRefusedRune` — and refuses `path2` without
  `path1`. An `AdSpec` that sets
  neither path takes the campaign-level pair. Refused off Search before
  `precomputeAdGroupAdInputs`, so an off-Search caller hears about the channel, not a length.
- `AdGroupSpec.NegativeKeywords` are one group's own exclusions, sent as
  `{adGroup, negative: true, keyword}` with no status, beside the campaign-level list. They
  are never inherited from it: that list already applies to every group. Same rules and cap
  as the campaign list (`validateKeywordList`, `maxNegativeKeywords`).
- `ExcludedIncomeRanges` (Google's `IncomeRangeType` enum) and `ExcludedParentalStatuses`
  (`ParentalStatusType`) are AD-GROUP exclusions, not campaign criteria like the age and
  gender ones: the ad group is the level the probes verified.
  `validateAdGroupDemographicExclusions` (`campaign_criteria.go`) takes income ranges on
  Search and Display and parental status on Display only, because Google refused a
  parental-status criterion on a Search ad group with `OPERATION_NOT_PERMITTED_FOR_CONTEXT`.
  Demand Gen, Video and Performance Max refuse both. An entry carrying any non-ASCII rune is
  refused before it is upper-cased, because Unicode case folding maps the dotless `ı` onto
  `I`. Observation on Search is `ObservedDemographics` (#497) and positive targeting on
  Display is `DisplayDemographics` (#499), both below.
- `ObservedDemographics` (#497, SEARCH ONLY) names whole dimensions — `AGE_RANGE`, `GENDER`,
  `INCOME_RANGE` — to observe on every Search ad group. `validateObservedDemographics`
  (`campaign_criteria.go`) resolves it after both exclusion plans into an
  `adGroupObservationPlan`: the dimensions, which `createAdGroupAndAd` declares bidOnly in the
  ad group's `targetingSetting` after `AUDIENCE`, and one positive ENABLED `ageRange` /
  `gender` / `incomeRange` criterion per value of each dimension that is NOT excluded (so an
  exclusion keeps working and no value is sent both ways). A dimension whose every value is
  excluded, `PARENTAL_STATUS` (refused on a Search ad group upstream), any other value, and
  any non-Search channel are refused before the budget. Built from the v23 field names;
  not yet probed.
- `DisplayDemographics` (#499, DISPLAY ONLY) is positive demographic TARGETING on every
  Display ad group. `validateDisplayDemographics` (`campaign_criteria.go`) resolves its four
  lists with the exclusion vocabularies into an `adGroupDemographicTargetingPlan`, after both
  exclusion plans, and refuses a value both targeted and excluded (naming both fields) and any
  non-Display channel. Google requires every demographic dimension to target all: a
  validateOnly probe on 2026-11-05 refused `bidOnly: false` on one
  (`TARGETING_SETTING_DEMOGRAPHIC_CRITERION_TYPE_GROUPS_MUST_BE_SET_TO_TARGET_ALL`). So
  `displayAdGroupTargetingSetting` (`display_targeting.go`) is the pre-#499 setting again
  (the five-entry list with audiences, nil without), and a targeted dimension narrows through
  NEGATIVE criteria instead: the plan holds the positive criteria for the named values and a
  negative for every other value of that dimension, less values an exclusion list already
  excludes. Both ride in the group's exclusion mutate, after the exclusions
  (`adGroupCriteriaSet.targeted`), which the same probe accepted as a mix. Their ids land in
  `AdGroupResult.DemographicTargetingCriteriaIDs` and
  `CampaignResult.AdGroupDemographicTargetingCriteriaIDs`, positives first.

On Search all of a group's criteria share ONE atomic `adGroupCriteria:mutate`:
`createAdGroupTargeting` now takes an `adGroupCriteriaSet` and sends keywords, audiences,
negative keywords, the exclusions, then the observed demographics (#497), splitting the
index-aligned results back by kind (`AdGroupResult.ObservedDemographicCriteriaIDs`,
`CampaignResult.AdGroupObservedDemographicCriteriaIDs`).
Positive criteria keep `status: ENABLED`; negative ones carry `negative: true` and no status.
Display calls the same function with the exclusions and its #499 demographic targeting,
right after its ad group is created and before the images. The ids land in
`AdGroupResult.NegativeKeywordCriteriaIDs`, `DemographicCriteriaIDs` and
`DemographicTargetingCriteriaIDs`, and in `CampaignResult.AdGroupDemographicCriteriaIDs` and
`AdGroupDemographicTargetingCriteriaIDs` (the first group's). A failure follows the partial-result contract, and a 5xx, transport
error or short response is UNCONFIRMED.

**Search campaign assets and shared negative keyword lists (#477).** The live KubeCon NA
2026 Search campaign also carries seven image assets, a business logo and a business name as
CAMPAIGN assets, and three shared negative keyword lists. Both inputs are optional, validated
before the budget mutate, and refused on every channel but Search.

- `CampaignInput.SearchAssets` (`search_assets.go`) takes `AdImages` (field type `AD_IMAGE`,
  square 1:1, at least 300x300), `LandscapeAdImages` (#538: the same `AD_IMAGE` field type,
  1.91:1, at least 600x314), at most 20 ad images of the two shapes TOGETHER,
  `BusinessLogoImages` (`BUSINESS_LOGO`, square, at least 128x128, at most one) and
  `BusinessName` (`BUSINESS_NAME`, at most 25 in the double-width `textWeight`). The images go
  through `searchImageSlots`, `validateImageEntries`, `fetchSlotImages` and
  `validateImageBytes` — the machinery Display, Demand Gen and Performance Max use — in one
  bounded pass before the budget mutate, and stored-asset entries arrive as
  `ResolvedImages`.
- The assets and their campaign links are ONE atomic `googleAds:mutate`: an
  `assetOperation` per asset under a temporary name (`customers/<cid>/assets/-1`, `-2`, …;
  images in slot order — square, landscape, logo — then the name as a `textAsset`), then a `campaignAssetOperation`
  per asset naming that temporary name and its field type. A definite refusal therefore
  leaves no unlinked asset; an ambiguous failure is UNCONFIRMED with no id; a 2xx whose
  results do not describe each asset and each link (this campaign, the asset at the same
  index, the field type) is UNCONFIRMED and keeps every same-account asset id it did
  describe. Ids land in `CampaignResult.SearchAssetIDs`. The step runs after the extensions
  and before the ad group.
- `CampaignInput.SharedNegativeKeywordLists` (`shared_negative_lists.go`) ATTACHES existing
  `customers/<cid>/sharedSets/<id>` lists through one `campaignSharedSets:mutate`
  (`{campaign, sharedSet}` per list). This client never creates or edits a shared set: a
  list is maintained once and attached to many campaigns. Each name must be that exact
  shape, with a set id that passes `canonicalCampaignID` (a positive int64, no leading zero,
  no overflow), and in THIS account; Google refuses another customer's set
  (`INVALID_CUSTOMER_ID`) only at the attach, after the budget, so it is refused locally.
  Duplicates are de-duplicated, and the cap then counts at most 20 DISTINCT lists (#487
  review: it ran on the raw input before, refusing 21 entries naming 20 lists). The cap is
  checked inside the walk, which stops at the 21st distinct list. The attach
  runs right after the campaign-level negative keywords. Confirmed shared set ids land in
  `CampaignResult.SharedNegativeKeywordListIDs`; a result that does not name
  `<campaignId>~<sharedSetId>` for the operation at its index is UNCONFIRMED and keeps the
  ids matched before it. That check holds each list to the connected Google Ads account
  (same customer id), which every foundation shares, so create-campaigns also requires
  `global_marketing_ops` on the project for any shared list
  (`service.GoogleAdsMarketingOpsInputs`). The dispatch adapter refuses any non-empty `sharedNegativeKeywordLists`, on any
  channel and before the budget, unless `GOOGLE_ADS_SHARED_NEGATIVE_LISTS_ENABLED` is exactly
  `"true"`: a per-deployment opt-in the chart sets to `"false"`, turned on in lfx-v2-argocd.
  `searchAssets` names no account resource and is not gated.
- **Type check (#548).** A resource name says nothing about its set's type, and Google attaches a
  `NEGATIVE_PLACEMENTS` or `BRANDS` set without complaint (#536). So `CreateCampaign`, right
  after the preflight and before the image fetch and the budget mutate, calls
  `checkSharedNegativeKeywordListTypes`. It sends ONE `googleAds:search` on the connection's
  account (`SELECT shared_set.resource_name, shared_set.type, shared_set.status FROM shared_set
  WHERE shared_set.resource_name IN (...)`, the validated names as literals). A list whose row is
  not `NEGATIVE_KEYWORDS`, is not `ENABLED`, or is missing is refused as a
  `WrapQuotedPreflightRefusal`. The refusal names the list by its full name and its set id, each
  quoted, and the stored account id, quoted as #528 does. Only the set id
  survives into the job result. The type is named only from a fixed vocabulary
  (`sharedSetTypesNamed`), never echoed from the response. A read that fails, or rows that do not
  decode, name a set not asked for, or repeat one, fail the create as a plain error before any
  write. The status stays on the chain for the dispatch layer's "answered HTTP n" mapping, and the
  claim is released. No list means no read.
- `googleAdsMutateOperation` gained the `assetOperation` and `campaignAssetOperation` arms
  and `googleAdsMutateResponse` the `assetResult` and `campaignAssetResult` arms.

Evidence, from the 2026-11-03 validateOnly probes recorded on #477 (v23): accepted were a
`campaignAsset` with `AD_IMAGE` and one with `BUSINESS_LOGO`, each naming an EXISTING square
image asset; a `BUSINESS_NAME` link naming a text asset created by temporary id in the same
`googleAds:mutate`; and a `campaignSharedSet` naming an existing `NEGATIVE_KEYWORDS` set.
Another customer's set was refused. A 2026-11-06 validateOnly probe (#514) accepted the exact
image request sent: named IMAGE assets (AD_IMAGE and BUSINESS_LOGO) and a BUSINESS_NAME text
asset created by temporary id and linked in the same `googleAds:mutate`. A live create on
2026-11-06 (#520) persisted that request on paused campaign 24444541804, and GAQL read back two
`AD_IMAGE`, one `BUSINESS_LOGO` and one `BUSINESS_NAME` `campaign_asset` row, all `ENABLED` and
naming the asset ids the response returned. Google answered the `BUSINESS_NAME` text create with an
existing text asset of the same text, the reuse case the result check accepts. A live create on
2026-11-06 (#536) sent the multi-operation `campaignSharedSets:mutate`. It attached two
`NEGATIVE_KEYWORDS` sets to paused campaign 24433949469. Google answered with
`<campaignId>~<sharedSetId>` results in operation order, and the positional check passed. GAQL read
back both `campaign_shared_set` rows `ENABLED`, and the sets' BROAD, PHRASE and EXACT keyword
criteria as created. Google does not refuse a shared set of another type on a Search campaign:
validateOnly accepted a `NEGATIVE_PLACEMENTS` and a `BRANDS` set. Since #548 this client refuses
one itself through the type read above. Such an attach has not been made for real, and its effect is
unobserved. NOT LIVE-VERIFIED: the type read's GAQL against the live account (unit-tested against
the documented v23 `shared_set` fields only).

The image geometry and the counts were probed at their boundaries on 2026-11-06 (#538):
validateOnly `googleAds:mutate` requests on account 8666746580 carrying `buildSearchAssets`' own
operations under a temporary-id PAUSED campaign and budget, so nothing existing was named and
nothing persisted. Google enforces the spec on the `campaignAsset` link's `field_type`:

| Rule | Accepted | Refused (error) |
|---|---|---|
| `AD_IMAGE` square min | 300x300 | 299x299, 300x299, 299x300 (`DIMENSIONS_NOT_ALLOWED`) |
| `AD_IMAGE` landscape min | 600x314, 1200x628 | 599x314, 600x313 (`IMAGE_CONSTRAINTS_VIOLATED`) |
| ±1%, boundary included | 303x300, 1188x628 (-0.96%), 1209x628 | 304x300, 1218x628, 2:1, 4:5 (`ASPECT_RATIO_NOT_ALLOWED`) |
| `AD_IMAGE` count | 20 (square, landscape, or 10 + 10) | 21st, also 19 + 2 (`RESOURCE_LIMIT`) |
| `BUSINESS_LOGO` | one; 16x16 to 1200x1200; 129x128 | a 2nd (`RESOURCE_LIMIT`); 15x15 (`DIMENSIONS_NOT_ALLOWED`); 130x128, 4:1 (`ASPECT_RATIO_NOT_ALLOWED`) |

Two mismatches were fixed: the landscape shape was refused here although Google accepts it
(`LandscapeAdImages` now carries it), and an image exactly 1% off was refused by a float
division (`creative.AspectWithin` now decides the boundary exactly, for every channel's slots).
One stays on purpose: the API takes a `BUSINESS_LOGO` down to 16x16, while this client keeps
128x128, the size Google's business-logo specification documents.

## Image asset names (#491)

Google refuses an image asset with no name: `assets:mutate` answers `AssetError`
`NAME_REQUIRED_FOR_ASSET_TYPE` ("Name is required for this asset type."). Until #491 no image
asset create here set one, so every image-bearing creative failed in prod after its budget,
campaign and ad group existed — a Display create on 2026-11-05 left campaign 24431381015 with
no ad. Every image asset create now sends `imageAssetName(data)` (`image_assets.go`, beside
`base64Image`): `LFX image ` and the first 16 hex characters of the bytes' SHA-256. That
covers Display (`createDisplayAd`), the Demand Gen image ad (`createDemandGenAd`), the Demand
Gen video ad's logo, Performance Max (`buildPerformanceMaxAssets`) and the Search campaign
assets (`buildSearchAssets`); text, video and call-to-action assets still send no name. The
name comes from the bytes, never the source URL, so no creative URL is exported to Google as
an asset label, and the same bytes always get the same name. validateOnly probes on 2026-11-05
(account 8666746580) established the facts it relies on: a named image asset is accepted,
names need not be unique in the account (a name already used, and one name twice in one
request, were both accepted), and 128 characters is accepted while 129 is refused `TOO_LONG`;
the name is always 26.

## Pre-flight refusals reach the job result (#494)

Until #494 no refusal this client raised before its first request was a `domain.PreflightRefusal`,
so the async create job reported every one of them as "platform campaign creation failed": the
dispatcher wraps a no-result error `notCreated` and releases the claim, but
`DispatchFailureMessage` copies only a `PreflightRefusal`'s text. In prod on 2026-11-05 two
Performance Max creates were refused for having no description of 60 display units or less, and
the operator saw only the generic sentence.

The fix marks them at the two boundaries every channel's create passes, not at each of the ~370
error sites behind them:

- `preflightCampaignKind` checks the connection's account ids first and returns that failure
  as it is (the connection's fault, not the operator's input). Everything after it moved into
  `preflightCampaignInput`, whose errors are wrapped with `domain.WrapQuotedPreflightRefusal`.
  `ValidateCampaignInputKind`, which the dispatcher runs before every create, goes through the
  same function.
- Each channel's pre-budget image fetch (`fetchSearchAssetImages`, `fetchDemandGenGroupImages`,
  `fetchSlotImages` on Performance Max, `fetchDisplayGroupImages`) returns through
  `imageFetchRefusal`, which marks what the slot refused (size, format, geometry, a repeat, the
  HTTP status, the fetch's share of the deadline) and leaves two failures as they are: a
  transport failure, whose `redactedCause` text is net/http's and can name the caller's host
  unquoted, and a fetch the job's own context ended.
- `CreateVideoCampaign`'s `ErrVideoCreateUnsupported` is a fixed sentence, wrapped with plain
  `WrapPreflightRefusal`; it is still the sentinel underneath.

All three are raised before any Google mutate. They are not always before any Google request:
when the caller asks to adopt an existing campaign, the dispatcher's `FindCampaignByName` (a GAQL
read) runs first. The `PreflightRefusal` contract allows that, because a read creates nothing.

The validators quote every caller value with `%q` (a headline via `capForError`, an image URL
via `redactURLForError`, an ad group name, a code), so `WrapQuotedPreflightRefusal`'s operator
message withholds anything `CallerValue` would: a headline with a space, any URL or path. A
caller value is formatted unquoted only after a check has narrowed it to a safe alphabet: a
YYYY-MM-DD date, an ISO country code, a canonical geo target id, a schedule day or a device from
its enum. The two excluded-placement refusals were the exception, a redacted URL formatted with
`%s`; they now use `%q`. Keep both rules for any new pre-send refusal: quote caller values, and
format nothing unquoted that a check has not already narrowed. A Display user-list exclusion
naming another collection now names it only once it is a known one; before, it echoed the
caller's path segment unquoted. The five foreign-account refusals (conversion action,
Performance Max audience signal, Demand Gen Audience, Display audience resource, shared negative
keyword list) now quote the caller's customer id too: the `\d+` match narrowed its alphabet but
not its length, and a 32-digit run is a value `CallerValue` withholds. `redactedCause` caps a
net/url error at 100 bytes, and the error's own quote around the caller's text (an invalid port)
can lose its closing mark to that cap; `quotedCallerValues` withholds a quote left open to the end
of its line, so the cut fragment does not show. `TestPreflightCampaignKind_NoCallerTextReachesTheOperatorMessage`
holds the class: it puts a sentinel into every caller string of each channel's input, one at a
time, and fails if any refusal's operator message shows it. `Error()` is unchanged, so logs and
tests that pin a message see exactly what they saw before. A headline longer than
`capForError`'s 100 bytes is quoted with a trailing `…`, and the operator message withholds any
cut value outright, since the cut may have removed the digit that made it an opaque token (#495
review).

The foreign-account refusals also quote the connection's OWN account id (#511): conversion
action, Demand Gen Audience, Demand Gen demographics user list and custom audience, Display
audience resource, Performance Max audience signal, shared negative keyword list and Search
audience segment, eight call sites. That id comes from stored connection config, not the
operator, but `validateAccountIDs` checks its alphabet and not its length, so a mis-stored
40-digit value formatted with `%s` reached the job result as it was. Quoted, the operator
message withholds it as it would a caller's. `Error()` now quotes it too, so the pinned
messages read `account "1234567890"`.
`TestPreflightCampaignKind_StoredAccountIDIsQuotedInForeignAccountRefusals` sweeps an ordinary
resource name in each collection through every caller string slot against a 40-digit stored id,
fails if any operator message shows it, and fails if any of the eight sites is never reached.
It keys reach by channel and refusal text, since the Demand Gen demographics user list and the
Search audience segment end in the same words (#528 review).

## Demand Gen ad creation (LFXV2-2665)

`demandgen_creative.go`. Before this, a Demand Gen campaign was a shell: budget,
campaign, ad group, geo — and no ad, so it could not serve even once a human
enabled it. `DemandGenCreative` on `CampaignInput` closes that, and is the
**mirror** of every Search-only field above: supplying it on a Search campaign is
REFUSED, not ignored, exactly as extensions and proximity are refused on Demand
Gen. Absent, the old no-ad shape is produced byte for byte, which is what every
caller written before this field still sends.

**The file is split along the preflight boundary, and that split is the point.**
`preflightCampaignKind` is PURE — no network, no `ctx` — because the orphan
guarantee depends on everything being decidable before the first budget mutate
spends money. Image bytes cannot be validated without fetching them, so the
locally-decidable half (`validateDemandGenCreative`, counts, copy widths, URL
shape) runs in the preflight, and the fetch (`fetchDemandGenGroupImages`, which since
#460 walks every ad group's images in one `fetchSlotImages` call) runs in the cascade
but **still before the budget mutate**. A bad image therefore
fails with `result == nil` and nothing created, which
`TestCreateDemandGenCampaign_BadImageFailsBeforeAnyMutate` pins.

**The service fetches the images; Google never sees the URL.** Google Ads takes
image assets as base64 bytes, so a caller-supplied https URL is downloaded here
and uploaded as an `imageAsset`. A slot entry carrying `ResolvedImageRefPrefix` is
the one exception and is never fetched at all: its bytes come from this service's
own creative-asset store, loaded before the dispatch began, and
`validateImageEntries` takes them from `CampaignInput.ResolvedImages` — see
[Google Ads Creative Image Assets](../architecture/google-creative-assets.md).
Everything in this list is therefore about the URL path; the checks that are a
property of the BYTES rather than of the download — the per-image cap, the decode
and the geometry — run on both, in the shared `validateImageBytes`.

A downloaded URL makes this the one place the service fetches a caller-controlled
address, and that transport is hardened accordingly:

- **https only**, refused at validation. A plaintext fetch is one an on-path
  attacker can replace with an image of their choosing, which then becomes a real
  ad creative under the Foundation's account.
- **No credentials.** The creative transport is separate from the API client and
  sends no `Authorization`, `developer-token` or `login-customer-id`.
  `TestFetchOneImage_SendsNoCredentials` asserts all three.
- **No redirects**, so a validated public host cannot bounce the fetch to an
  internal one.
- **`checkPublicIP` on every dial.** Loopback, RFC1918, link-local (including
  `169.254.169.254`, the cloud metadata address), CGNAT, multicast, ULA, the
  reserved and documentation ranges, and their IPv4-mapped IPv6 spellings are all
  refused. It is wired as the `Client`'s `imageDialGuard` field, defaulting to the
  real guard, so a zero-value `Client` is safe —
  `TestImageFetchClient_DefaultsToTheRealGuard`.

  **It is `eventurl`'s judgement, not a second one.** `checkPublicIP` is
  `eventurl.NewAddressGuard()`, so this path and the event-URL fetcher judge the
  same address space and a range added to `forbiddenNets` protects both. It was
  previously a local enumeration of predicates, and the enumeration was wrong in a
  way no list of predicates catches: none of them decode an RFC 6052 address, so
  `64:ff9b::a9fe:a9fe` — the well-known NAT64 prefix naming `169.254.169.254` —
  matched nothing and was allowed. `TestCheckPublicIP` pins that address, and pins
  `64:ff9b::808:808` (public `8.8.8.8`) as still ALLOWED, because decoding the
  prefix must not become refusing it.

  **Operator-specific NAT64 prefixes must be declared.** The default judges the
  well-known `/96` alone, which is NARROWER than the fetcher's. A deployment that
  sets `EventURLNAT64Prefixes` must pass them to `googleads.WithNAT64Prefixes`, as
  `internal/container` does; otherwise an address under an operator prefix cannot
  be decoded and the private IPv4 it encodes is never seen. The option swaps the
  ADDRESS JUDGEMENT rather than the whole client — unlike
  `hubspot.WithNAT64Prefixes` — because this path needs its own transport (redirects
  refused with a redacted target, a TLS config the tests inject).
  `TestWithNAT64Prefixes_ReachesTheCreativeFetchGuard` asserts on ELAPSED TIME, not
  just on an error: an undecodable address fails either way, and only refusal is
  immediate.
- **5 MiB cap** via `io.LimitReader(body, max+1)`, which binds whether or not a
  `Content-Length` was declared.
- **64 MiB running total** across every slot, checked as the walk goes rather than
  after it, so an oversized creative never becomes resident.
- **Half the caller's remaining deadline**, and no more, for the whole fetch phase.
  The per-image timeout is 20s and the walk is sequential, so a 30-image group
  against slow hosts is ten minutes — far past the dispatcher's per-provider
  budget. Capping the phase moves that exhaustion to BEFORE the first mutate,
  where it costs an error; without it the deadline expires inside the cascade,
  which is the orphaned campaign the preflight guarantee exists to prevent. The
  share is derived from what the caller has left, never a constant, so a caller
  with no deadline is unaffected and nothing that used to fit is now refused.
- **The decoder set IS the format allowlist.** Only `image/png`, `image/jpeg` and
  `image/gif` are imported, so `image.DecodeConfig` fails on anything else; there
  is no separate list to drift.
- **Animated GIFs are refused (#808).** Google takes static images only, and
  `image.DecodeConfig` reads a GIF's header alone, so an animated GIF used to pass
  and fail at the asset or ad mutate after the budget and campaign existed.
  `validateImageBytes` (shared by Display, Demand Gen, Performance Max and the Search
  image assets) counts a GIF's frames with `gifFrameCount` and refuses more than
  one, or none. It walks the block structure and skips the LZW data instead of
  calling `gif.DecodeAll`, which allocates every frame at full size: a few MiB of
  compressed frames could expand to gigabytes. Fetched URLs and stored assets
  (`imageAssetId`) are walked alike, since both reach `validateImageBytes`.

`imageTLSConfig` and `imageDialGuard` are both **unexported** `Client` fields with
unexported options. Tests use them to trust one `httptest` TLS certificate and to
allow loopback for that one server; no caller outside the package can reach them,
so there is no way to weaken either in a running service.

**Geometry is checked against the decoded image, not trusted from the caller.**
`demandGenImageSlots` carries each slot's ratio and minimum as the two documented
integers (1.91:1 min 600x314, square 1:1 min 300x300, portrait 4:5 min 480x600,
tall portrait 9:16 min 600x1067, logo 1:1 min 128x128); `checkImageGeometry`
divides once, here, so the documented value stays the value in the code, and
allows Google's documented ±1%.

**The counts are NOT the RSA counts, and the coincidence is a trap.** Demand Gen
takes 1–5 headlines and 1–5 descriptions where an RSA takes 3–15 and 2–4, but the
display-width limits are the same 30 and 90. A width-only test would therefore
pass even if `maxHeadlines` had been wired in by mistake, so
`TestValidateDemandGenCreative_CountsAreNotTheRSACounts` asserts the constants
differ and then refuses six headlines. The weighting helper IS shared
(`googleAdsCharWeight`, `maxHeadlineWeight`, `maxDescriptionWeight`) because that
contract genuinely is the same.

The marketing ceiling of 20 is **combined across the four marketing arrays**, not
per array — four arrays of 19 is 76 images and satisfies every per-array reading.
Logos sit outside it, 1–5 and at least one required. At least one of
`marketingImages` or `squareMarketingImages` must be present: Google's wording is
reciprocal (each required when the other is absent), so neither alone is
mandatory and the pair is.

**Over-long copy is REFUSED, not truncated**, as caller RSA copy is since #441. Only
the RSA path pads, with lines the service generated; a Demand Gen ad is built from
exactly what the caller named, and silently shortening a headline there publishes
something nobody wrote.

**The ad is sent under the Ad oneof FIELD name, `demandGenMultiAssetAd`** (`ad.proto`,
`demand_gen_multi_asset_ad = 62`), not under the name of the message it carries. Until #437
it went out as `demandGenMultiAssetAdInfo`, which Google's REST layer refuses as an unknown
field — after the budget, the campaign and the ad group exist — while the fake server
accepted it, so every Demand Gen create with creative failed at the ad.
`TestAdTypeWireKeysMatchTheAdOneof` now pins the key of every channel's ad-type arm.

The ad is created **PAUSED**, like everything else this client creates — and for a
concrete reason beyond symmetry: `googleAdsToggleTargets` falls back to the scalar
`AdGroupID`/`AdID` when the result carries no `AdGroups`, so a paused ad is one the
existing toggle cascade can enable without any further change.

`CampaignResult` gained `CreativeAssetIDs` alongside `AdID`, and the partial-result
contract covers both: an ad create that fails after the assets uploaded still
returns a non-nil result carrying the asset ids, so a retry does not lose them
(`TestCreateDemandGenCampaign_AdFailureStillReportsTheAssets`). `demandGenClosingStep`
now has four branches over (geo, ad) rather than one, so the step text stops
telling an operator to upload images for a campaign that already has an ad.

## Demand Gen audience and language criteria (#459)

`demandgen_targeting.go`. The live KubeCon NA 2026 Demand Gen campaigns are built on
audiences and English; a Demand Gen campaign built here could carry neither. The shape
of the fix is set by three facts, each verified by a **validateOnly** probe on
2026-11-03 at v23 (validateOnly only — nothing was created):

- A Demand Gen ad group is **AUDIENCE-GROUPED**. Google refuses a user list or a
  custom audience attached to it directly
  (`CANNOT_ADD_AUDIENCE_SEGMENT_CRITERION_WHEN_AUDIENCE_GROUPED_IS_SET`), and setting
  the ad group's `audienceSetting.useAudienceGrouped=false` does not change that. The
  segments live INSIDE a Google Ads Audience (`customers/{cid}/audiences/{id}`).
- The ad group takes exactly **ONE** `audience` criterion
  (`adGroupCriterion.audience.audience`); a second is refused
  (`ONE_AUDIENCE_ALLOWED_PER_AD_GROUP`).
- The ad group takes `language` criteria next to the audience, while a
  **campaign-level** language on Demand Gen is refused. So on Demand Gen, languages
  attach at the ad group.

A foreign customer id in the resource name is refused by Google too
(`INVALID_CUSTOMER_ID`) — but only at the criteria mutate, after the budget.

**Inputs.** `CampaignInput.DemandGenAudience` (dispatch `googleAdsConfig.demandGenAudience`)
is ONE existing Audience resource name: singular because Google admits one, and named
after its channel like `DemandGenCreative`. `validateDemandGenAudience` runs in
`preflightCampaignKind`: it refuses the field on every channel but Demand Gen (the
fence is `!= campaignKindDemandGen`, so a new channel inherits it), refuses any shape
but `customers/<id>/audiences/<id>` with a positive canonical id, and refuses a
resource under another customer — the `validateConversionActions` check, for the same
reason. The connected Google Ads account (same customer id) is the boundary that check
enforces. That account is shared by every foundation and `campaign_manager` includes
foundation executive directors, so create-campaigns also requires `global_marketing_ops` on
the project for any Demand Gen audience (`service.GoogleAdsMarketingOpsInputs`). The dispatch adapter refuses the
field — and, since #460, every `demandGenAdGroups[].audience` — unless
`GOOGLE_ADS_DEMAND_GEN_AUDIENCE_ENABLED` is exactly `"true"`: a per-deployment opt-in the
chart sets to `"false"`, turned on in lfx-v2-argocd (still off everywhere).
This client never creates that Audience (the one it creates is `DemandGenDemographics`'s,
below). `AudienceSegments` stays refused on
Demand Gen, now with a message that says why (audience-grouped) and names
`DemandGenAudience`; Performance Max and Video keep the generic reason (audience criteria
attach only on the Search and Display cascades), and Display accepts them as targeting
criteria (#462).
`Languages` reach Demand Gen through `validateCriteriaPlan`, which refuses only the
demographic exclusions and the unprobed modifier shapes there (#474).

**The step.** After geo and before the creative, `createDemandGenAdGroupTargeting`
sends ONE `adGroupCriteria:mutate`: the audience first, then the languages in order,
each operation `{adGroup, audience|language}` with no `status` (like the location
payload on the same ad group). One batch, so an ad group never ends up with its
languages but not its audience. It is deliberately NOT folded into
`createAdGroupGeoTargeting`'s mutate, for the reason `createCampaignTargetingCriteria`
is kept apart from geo on Search: a shared mutate makes either set's failure discard
the other, and geo's failure sentence ("would serve worldwide") would be false for a
refused audience; it also leaves the geo request byte for byte what it was. The
partial-result contract is the usual one — a failure returns the non-nil result
(campaign, ad group and any geo ids) with no criterion ids recorded; a 5xx, a short
2xx or a criterion naming another ad group or account is UNCONFIRMED.

**Results.** The audience criterion id goes in `CampaignResult.AudienceCriteriaIDs` and
the language ids in `TargetingCriterionIDs` — adGroupCriterion ids on this channel, as
`GeoCriterionIDs` already is. The step line is `Audience and language targeting
applied: N ad-group criteria (audience …; K language(s))`, naming only the half that
was asked for. `demandGenClosingStep`'s two no-geo arms now say "add geo targeting"
rather than "add targeting": an audience or languages may already be attached, so the
advice names the half that is actually missing.


## Demand Gen video ads and multiple ad groups (#460)

The live KubeCon NA 2026 YouTube campaign is a Demand Gen campaign with video
responsive ads in two ad groups (Retargeting, Prospecting). Neither could be built here.
Both shapes were checked by **validateOnly** probes on 2026-11-03 at v23 (nothing was
created); the code encodes what those accepted and claims nothing beyond it.

**The video ad.** `demandgen_video_creative.go`. `CampaignInput.DemandGenVideoCreative`
(dispatch `demandGenVideoCreative`) becomes an Ad whose oneof arm is
`demandGenVideoResponsiveAd` — not the Video channel's `videoResponsiveAd`, which hangs off
a campaign type the API cannot create. The probe fixed the shape: `videos` and
`logoImages` as `[{asset}]`, the three text lists as `[{text}]`, `businessName` as an
AdTextAsset **object**, optional `callToActions` as `[{asset}]` naming a CALL_TO_ACTION
asset, and a **required `ad.name`** (Google refuses the ad without it). The name is
deterministic: `<ad group name> - Video ad`, and `validateDemandGenVideoAdName` refuses it
before the budget when it passes Google's 255-character Ad.name limit (probed: 256 is
TOO_LONG).

`validateDemandGenVideoCreative` runs in the pure preflight beside the other creatives:
refused off Demand Gen, and refused beside `DemandGenCreative` — the pair describes one ad;
several ads on one group are named in `DemandGenAds` or a group's `Ads` (#474). YouTube ids
go through the shared `validateYouTubeVideoIDs` (bare ids only, 1-5, the length not pinned —
the same answer the Video and Performance Max creatives give). Headlines are 1-5 at width 40
(`maxDemandGenVideoHeadlineWeight`: a probe accepted 40 and refused 41 — the image ad keeps
30, its own limit unprobed); descriptions 1-5 at 90; long headlines 1-5 at 90 and required
(the probe accepted 90 for both); the business name is required at 25. The call to action is
limited to `demandGenVideoCallToActions`: SIGN_UP, LEARN_MORE, BOOK_NOW, VISIT_SITE,
WATCH_NOW, APPLY_NOW, CONTACT_US, DOWNLOAD, GET_QUOTE, SUBSCRIBE and SHOP_NOW, exactly the
values a validateOnly `googleAds:mutate` probe accepted on 2026-11-14 (#604, v23, account
8666746580; see `log/2026-11-14-604-google-video-cta-probe.md`). The field is a
CallToActionType enum, not free text like Display's and Demand Gen image's
`callToActionText` (#575): Google accepted the lower-case enum names too ("sign_up"), but
refused label spellings ("Sign up", "SIGN UP", "Learn more") with 400 "Invalid value". This
client takes only the canonical spelling and sends it unchanged. The 2026-11-03 probe showed
REGISTER and GET_STARTED are not CallToActionType values at all. Two choices are deliberately conservative and say so in the code: exactly ONE logo
(the probe sent one, and no cited source gives this ad type's range) and a required long
headline (the probed shape).

The logo is an image, so it is fetched before the budget mutate by `fetchSlotImages`
(`demandGenVideoLogoSlot`: the image ad's logo geometry under its own label) and uploaded
by `assets:mutate`, exactly as the image ad's images are. Then `createDemandGenVideoAd`
sends ONE `googleAds:mutate`, `partialFailure` false: an `assetOperation` per YouTube
video and one for the call to action, each under a temporary `customers/<cid>/assets/-N`
name, then the `adGroupAdOperation` whose ad references those names and the logo's
returned resource name. The probe accepted the YouTube and call-to-action assets created
by temporary name in the same request; an IMAGE asset created that way was not probed,
which is why the logo goes first in its own call. A definite failure of the atomic request
means none of its assets or the ad exist (the logo does); a 5xx, a short or malformed 2xx,
an asset result that is not this account's asset, or an ad naming another ad group is
UNCONFIRMED. `CreativeAssetIDs` carries the logo, then the videos, then the call to action.
A short 2xx that parsed still records every asset id it carried that passes `assetID`'s
account and shape checks (`parsedMutateAssetIDs`, #481), as the logo upload's short arm
records `parsedAssetIDs`; a foreign-account or malformed name, and any non-asset result,
is not recorded. An unparseable 2xx records the logo only. A full-length 2xx with an
unusable asset result is walked to the end the same way: every same-account id in it is
recorded, once (`uniqueIDs`), before or after the bad result, and the UNCONFIRMED error
names the FIRST bad index (#481 review). The same holds for the Demand Gen image ad, Display,
Video and Performance Max asset mutates; see "Unusable asset results" below.
`googleAdsMutateOperation`/`googleAdsMutateResponse` gained the `assetOperation` and
`adGroupAdOperation` arms; the Performance Max request is unchanged because the new arms are
omitted when nil.

**Several ad groups.** `demandgen_adgroups.go`. `CampaignInput.DemandGenAdGroups`
(dispatch `demandGenAdGroups`) names up to `maxDemandGenAdGroups` (5, a service bound:
every group's images are held before the budget mutate and every group adds mutates after
the campaign exists). Each `DemandGenAdGroup` has a `Name` label, an optional `Audience`
under `validateDemandGenAudience`'s rules (shape and this account; the dispatch adapter
refuses any group's Audience unless `GOOGLE_ADS_DEMAND_GEN_AUDIENCE_ENABLED` is exactly
`"true"`, as it does `DemandGenAudience`), and exactly one of `Creative` / `VideoCreative`, or an `Ads`
list (#474) — a named group with no ad cannot serve, and the list has no older callers to
keep. Names
are `sanitizeNamePart`ed and appended to the single group's name
(`<event> - Demand Gen | <label>`, `<event> - Display | <label>` before #781, or the label
alone on a convention-named campaign since #766,
as the Search list does); a duplicate under simple case
folding (`adGroupNameKey`, shared with the Search and Display lists since #480) is refused
before the budget, because Google's `DUPLICATE_ADGROUP_NAME` arrives after the earlier
groups exist, and a composed name over 255 characters is refused by
`namedAdGroupNameTooLong`, which names the group and says to shorten `EventName` or the
label. With the list, the campaign-level `DemandGenCreative`,
`DemandGenVideoCreative` and `DemandGenAudience` must be empty. Geo and languages stay
campaign-level and are attached to EVERY group: Demand Gen takes both only on the ad group,
and a group created without them would serve worldwide in every language. The Search
`AdGroups` list on Demand Gen is refused with a message naming `DemandGenAdGroups`.

`validateDemandGenAdGroups` returns `pf.demandGenGroups` — the ONE group the campaign-level
fields describe when the list is empty — so `CreateDemandGenCampaign` walks one shape: per
group, the ad group, geo, the Audience and languages, then the image or video ad. For the
single group every request, step line and result field is what the cascade produced before
(the existing Demand Gen tests are unchanged). With a list, each group's `AdGroupResult`
(now also carrying `GeoCriterionIDs`, `TargetingCriterionIDs` and `CreativeAssetIDs`, and
since #474 `PlannedAds` and the per-ad `Ads`) is appended BEFORE its mutate, so a failure on
group k returns groups 1..k-1 complete and what exists of k; the scalar fields stay the
FIRST group's; each group step line ends `[ad group "<name>"]`; and a context that ends
between groups stops before the next group with `aborted after k of N ad group(s)`.
`AdGroups` is left empty for a single group with one ad, as before (#474 records it when
that group has several ads). The launch toggle already reads `AdGroups` entries and their
`AdIDs`, so activation flips every group's ad. `fetchDemandGenGroupImages` fetches every
group's images in one walk, sharing one fetch-phase deadline and the 64 MiB total, and
re-indexes each image to its slot within its own creative. The closing step reads the first
group and is true for all: every group gets the same geo, every named group must have an ad,
and the loop returns on the first failure.

Click tracking (#476) needs nothing per group or per ad: every ad in every group, image or
video, takes `pf.finalURL`, which the preflight tagged with Demand Gen's
`utm_medium=display` and its own `utm_campaign`; the campaign create sends no `utmcampaign`
custom parameter (#828). `TestCreateDemandGenCampaign_TwoAdGroups` pins both.

## Demand Gen parity: conversion bidding, campaign criteria, sitelinks, several ads (#474)

The live KubeCon NA 2026 Demand Gen campaigns bid maximize conversions, exclude Connected
TV, carry an ad schedule and sitelinks, and run several ads per ad group. Each shape below
was accepted by a `validateOnly` probe on 2026-11-03 (v23), and the refusals name what was
not probed — with ONE exception, stated here plainly: ad multiplicity was probed with two
VIDEO ads in one group, and several IMAGE ads, or image and video ads mixed, in one group
were not probed. The code admits them all the same, on purpose (see "Several ads per ad
group").

**Bidding.** `demandGenBiddingStrategies` holds `maximize-clicks` (still the default),
`maximize-conversions`, `target-cpa` and `maximize-conversion-value`. A target CPA renders as
the standalone `targetCpa` strategy on this channel; target ROAS is refused unless
`GOOGLE_ADS_DG_TARGET_ROAS_ENABLED` is on (C8, #1002), when it renders as the standalone
`targetRoas`. See "Bidding
strategies" below. The conversion-goal step (#436) runs as before: under a conversion
strategy it is what the campaign bids toward, and with no `ConversionActions` the campaign
bids toward the account's goals, so it needs conversions recorded there.

**Ad schedules and devices, at the CAMPAIGN level.** Unlike Demand Gen's geo, Audience and
languages, which go on each ad group, these are campaign criteria: the cascade calls
`createCampaignTargetingCriteria` with `pf.criteria` minus its languages, after the goal and
before the first ad group, and reports the ids in the new
`CampaignResult.CampaignTargetingCriterionIDs` (`TargetingCriterionIDs` keeps the first ad
group's language ids on this channel). `validateCriteriaPlan` admits only the probed shapes:
an ad schedule with no bid modifier, and a device with bid modifier 0 — the exclusion — with
`CONNECTED_TV` added to the vocabulary for this channel alone (`demandGenDeviceTypes`). A
schedule modifier or a non-zero device modifier is refused with a Demand Gen message; the
automated-bidding device refusal in `validateBiddingPlan` would refuse the latter anyway,
but its escape (`manual-cpc`) does not exist on this channel, which is why the criteria arm
answers first.

**Demographics stay refused**, with a message that says where they go: Google refuses age,
gender, income and parental criteria on the audience-grouped Demand Gen ad group
(`CANNOT_ADD_AUDIENCE_SEGMENT_CRITERION_WHEN_AUDIENCE_GROUPED_IS_SET`), and the campaign
level was not probed, so `ExcludedAgeRanges`/`ExcludedGenders` belong inside an Audience:
the one `DemandGenDemographics` builds, or one `DemandGenAudience` or a group's `Audience`
references.

**Demographics inside the Audience (#498).** `CampaignInput.DemandGenDemographics`
(`demandgen_demographics.go`) takes age ranges, genders, income ranges and parental statuses
in the `excluded*` vocabularies, plus optional user lists and (#516) custom audiences on this
account. Both go in ONE `audienceSegments` dimension, user lists then custom audiences, each
sorted (`validateDemographicCustomAudiences` refuses a user list, Audience, legacy
`customInterests` resource, user interest, another customer's or a non-canonical id; a custom
audience in `AudienceSegments` is refused toward `CustomAudiences`). A user-list-only plan
sends the bytes it sent before #516, so its name hash and retry reuse are unchanged, and the
reuse comparison keys segments by either arm's resource name.
C28 (#974) adds `UserInterests`, `LifeEvents` and `DetailedDemographics`
(`validateDemographicGoogleSegments`, `demographicGoogleSegmentKinds`), behind
`CampaignInput.DemandGenAudienceSegments` (`GOOGLE_ADS_DG_AUDIENCE_SEGMENTS_ENABLED`): each a
canonical name on this account, deduped and sorted, appended after the custom audiences as the
`userInterest`, `lifeEvent` and `detailedDemographic` arms, with a 20-segment cap over every kind
only when one is present, so earlier plans keep their bytes and name hash. `segmentKey` keys the
new arms too. Not probed; the probe is on #974.
`validateDemandGenDemographics` runs in `preflightCampaignKind` and builds an `audienceCreate`:
one `AudienceDimension` per non-empty list, values in enum order, `UNDETERMINED` as the
dimension's `includeUndetermined` (Google refuses it as a value, `INVALID_ENUM_VALUE`, and
refuses the flag on a dimension with no value, `DIMENSION_INVALID`, so a list of only
`UNDETERMINED` is refused), and adjacent age brackets merged into one `AgeSegment` (the live
KubeCon NA 2026 Audience stores 25-54 that way). A dimension naming every value and `UNDETERMINED` (`coversEveryone`) is left
out, because Google drops it from the stored Audience (#519: a real create sent parental status
PARENT + NOT_A_PARENT + undetermined and read back without it; an Audience of four such
dimensions and a user list read back as the user list alone), and a plan left with no dimension
at all is refused; sending it made the NAME_ALREADY_IN_USE reuse below find "different"
dimensions and dead-end every retry. It refuses the field off Demand Gen, an
empty object, and the field beside `DemandGenAudience` or any group `Audience` (one Audience
per ad group, and an existing one is never edited). The name is
`<campaign name> | Demographics <16 hex of SHA-256(campaign name, dimensions)>`, with the
campaign part shortened to fit Google's 255-character limit (TOO_LONG at 256).
`CreateDemandGenCampaign` calls `ensureDemandGenDemographicAudience` after the image fetch and
before the budget: `audiences:mutate`; on a definite `NAME_ALREADY_IN_USE` it reads the
Audience by exact name (`demographicAudienceNamed`) and reuses it only when it is this
account's, ENABLED, CUSTOMER-scoped, without exclusions, and holds the planned dimensions
(compared order-insensitively, since Google's read-back order is not verified live). A
definite failure returns `(nil, err)`, since nothing was created; a create that may have
landed returns a partial naming the planned Audience (UNCONFIRMED), and a budget refusal
after the Audience returns `namePartial()`, which names it. The cascade then attaches the resource name to
every group through `createDemandGenAdGroupTargeting`, exactly as a `DemandGenAudience`.
Result: `CampaignResult.DemandGenDemographicAudience` and `DemandGenDemographicAudienceName`
(the planned name; on every partial too, the UNCONFIRMED one included). `CreateOutcome` never
reports `budget_name_taken` ("nothing new was created") for a partial carrying the Audience;
it falls through to `create_unconfirmed`. A lost claim keeps both in `reconcileRef`. And a
`Demographic Audience created|reused: …` step. Every create body shape was accepted by a
validateOnly probe on 2026-11-05, including a temporary Audience attached to a Demand Gen ad
group; a persisted create and its read-back are not yet verified, which is why
`GOOGLE_ADS_DEMOGRAPHIC_TARGETING_ENABLED` still gates it.

**An Audience per ad group (#518).** `DemandGenAdGroup.Demographics` is the same
`DemandGenDemographics` object on one `DemandGenAdGroups` entry. `validateDemandGenGroupDemographics`
runs in `preflightCampaignKind` after `validateDemandGenDemographics` and puts a plan on that
group's `demandGenGroupPlan.demographics`. Both validators share `buildDemographicPlan` (the
dimensions, the #529 everyone-dimension rule, the segment validators and the name); a
`demographicOwner` names the object in each refusal (`DemandGenDemographics.AudienceSegments`,
or `Demographics.AudienceSegments of Demand Gen ad group "<name>"`). A group's Audience is named
`demographicAudienceName(<campaign name> | <label>, dims)`, so each group gets a name of its own.
The group's plan is refused beside that group's `Audience` and when empty. A group's own
demographics override the campaign-level ones for that group, and the campaign-level Audience
still goes on every other group. `validateDemandGenDemographics` therefore refuses the
campaign-level field only when every group sets its own, and still refuses it beside any group
`Audience`. `CreateDemandGenCampaign` runs `ensureDemandGenDemographicAudience` for the
campaign-level plan, then for each group's plan, all before the budget. When a create fails,
`audienceFailed` returns `(nil, err)` only when nothing is in place. Otherwise it returns
`namePartial()`, which carries `DemandGenAdGroupAudiences` (`{AdGroupName, DemographicAudience,
DemographicAudienceName}`, with an UNCONFIRMED entry holding the name only).
`demographicAudiencesInPlace` lets `CreateOutcome` and the budget-failure arm count either kind.
`reconcileRef` keeps each entry's `demographicAudience` (an exact key) and
`demographicAudienceName`.

**Sitelinks.** `validateAssetPlan` admits `Sitelinks` on Demand Gen and refuses every other
extension type there (callouts and snippets were not probed). The cascade calls the Search
path's `createCampaignAssets` after the campaign criteria; the probe sent the asset and its
SITELINK campaign asset in one `googleAds:mutate` by temporary id, and this client sends the
same two resources in the two mutates Search uses. Ids go to `ExtensionAssetIDs` /
`ExtensionLinkIDs` with Search's partial semantics. The sitelink's final URL goes through the
same per-channel tagging as the ads (#476), so it carries `utm_medium=display`, not Search's
`paid-search`.

**Several ads per ad group** (`demandgen_ads.go`). `CampaignInput.DemandGenAds` (the single
group, instead of `DemandGenCreative`/`DemandGenVideoCreative`) and `DemandGenAdGroup.Ads` (a
named group, instead of its `Creative`/`VideoCreative`) list up to `maxDemandGenAdsPerGroup`
(5, a service bound like the group cap) `DemandGenAd`s, each a `Name` label and exactly one
image or video creative. Labels are `sanitizeNamePart`ed and unique ignoring case within the
group; a video ad's required `ad.name` is `<ad group name> - <label>`, refused before the
budget past 255 characters, while an image ad still sends no name (its `ad.name` was not
probed). `demandGenGroupPlan` now carries `ads []demandGenAdPlan` — the legacy creative pair
becomes one unnamed ad (`singleDemandGenAd`), so the single-ad path sends exactly what it did.
`fetchDemandGenGroupImages` walks every ad of every group in one fetch and returns images
indexed `[group][ad]`. The cascade creates the ads in order, each by its own requests; each
step line ends `[ad "<label>"]`, and a failure on ad j returns ads 1..j-1 complete. Several
image ads, or a mix, in one group are admitted though only two video ads were probed. The
reason: each extra image ad is sent by exactly the requests the single image ad sends
(`createDemandGenAd`: its own `assets:mutate`, then its own `adGroupAds:mutate`), so no
request shape is new and only the count per group is unverified. A refusal of a later ad
lands after the campaign and ad group exist and is reported per ad (`PlannedAds` against
`Ads`). The fetch walk then spans up to `maxDemandGenAdGroups` × `maxDemandGenAdsPerGroup`
(25) creatives, still in one `fetchSlotImages` call under one fetch-phase deadline and one
64 MiB total.

Assets are recorded PER AD. Each `AdGroupResult` entry gets `PlannedAds` (the ad count, set
before any ad exists) and `Ads []DemandGenAdResult`, one `{Name, ID, CreativeAssetIDs}` per
ad attempted, appended before its requests: an ad that failed is there with an empty `ID`
and whatever assets it got, the per-ad form of the "assets with no ad" orphan signal, and an
ad never reached has no entry. The scalar `CreativeAssetIDs` and the entry's own are the
FIRST ad's alone, beside `AdID`, so the scalar signal still names the ad it belongs to: one
flat list of every ad's assets could not say which of them are orphaned. `reconcileRef`
keeps `adGroups[i].ads[j]`'s ids (depth 3, its limit). A single group with several ads is
recorded in `AdGroups` so the launch toggle reaches every ad id, not only the scalar `AdID`;
with ONE ad in `DemandGenAds` it is not, exactly as the single creative is not.
`googleAdsToggleTargets` reads a group whose `AdIDs` is shorter than its `PlannedAds` as
incomplete: it toggles the ads that exist and logs the group under `incomplete_ad_groups`,
rather than launching ad 1 and saying nothing about ad 2. `PlannedAds` 0 (Search, older
rows) keeps the old reading, because a Search group's ads come from one atomic mutate.

## Unusable asset results (#481 review)

An `assets:mutate` (or the Demand Gen video ad's atomic `googleAds:mutate`) whose 2xx has
the expected number of results can still carry an asset result `assetID` refuses — another
account's asset, another kind, a non-numeric id. That result makes the create UNCONFIRMED,
but every OTHER same-account asset id in the response is a real handle on an account-level
asset that may exist with nothing referencing it. The loops used to return at the first bad
entry, keeping only the ids before it: a foreign-account video result followed by this
account's call to action 951 recorded only the logo 900.

Each loop now walks the whole response, records every usable id in order, notes the FIRST
bad index, and returns after the loop with `uniqueIDs(assetIDs)` — so an id named twice is
recorded once — and an error naming that index. The sites: the Demand Gen image ad
(`createDemandGenAd`), the Demand Gen video ad's atomic request (`createDemandGenVideoAd`),
Display (`createDisplayAd`), Video (`createVideoAd`) and the Performance Max asset mutate
(`createPerformanceMaxAssetGroup`). `parsedAssetIDs` and `parsedMutateAssetIDs`, which the
short arms return, also drop repeats.

Left as they are, on purpose:

- `createCampaignAssets` (sitelinks, callouts, snippets and the other extensions, Search,
  Demand Gen and Performance Max) returns NO asset ids from an unusable or short 2xx: an
  all-or-nothing contract `TestCreateCampaign_ShortAssetResponseIsUnconfirmed` pins. It
  never keeps the ids before the bad entry and drops the ones after, so it is not this
  defect.
- The Demand Gen video ad's logo upload takes exactly one logo (`maxDemandGenVideoLogos`),
  so its one result has no later id to drop.
- The criteria loops (geo, languages, schedules, devices, demographics, keywords, negative
  keywords, audiences, placements) return no ids from an unconfirmed response, the
  three-way ambiguity `CampaignResult.GeoCriterionIDs` documents. A criterion is a child of
  its campaign or ad group, not an account-level asset left behind. The Performance Max
  asset group signals (`createPerformanceMaxSignals`, #461) are the same case: each is an
  `AssetGroupSignal` criterion on its asset group, recorded in `AssetGroupSignalIDs` under
  the same three-way ambiguity, so an unusable result records no id.
- The campaign-asset link loop and the Performance Max link count confirm links, not assets;
  the asset ids are already returned in full.

**A repeated id in a confirmed result (#470 review, fixed on #480).** Every loop above, and
every criteria loop, checked that a 2xx had one result per operation and that each result was
a well-formed resource of the right kind, in this account and under the right parent. None
checked that the results were DISTINCT: n operations create n resources, so a response naming
one resource twice leaves another operation unaccounted for, and it was confirmed with one id
recorded where two resources may exist. `result_ids.go` adds the one shared check,
`resultIDSet.repeat`, and a repeat is UNCONFIRMED, naming both indexes. Each loop keeps its own
id contract on that path: the criteria loops (`createCampaignTargetingCriteria`, both geo
loops, `mutateCampaignNegativeKeywords`, `createAdGroupTargeting`,
`createDemandGenAdGroupTargeting`, `createDisplayAudienceCriteria`,
`createCampaignPlacementExclusions`, both #475 exclusion loops and
`createPerformanceMaxSignals`), the Search ads loop in `createAdGroupAndAd` and the extension
asset loop in `createCampaignAssets` return no ids; the creative asset loops (Demand Gen image,
the Demand Gen video ad's atomic request, Display, Video, Performance Max) treat the repeat as
an unusable entry and return every valid id once — except the reused asset below. Not
changed, because each already matches every result against the exact resource its operation
named, so a repeat leaves one expected name unmatched: the extension link loop and the
Performance Max link count (each link against the asset and field type at its own position),
`goalMutateConfirmed`, `checkStatusMutateResults` and the keyword actions.
The Demand Gen video logo upload sends exactly one operation. `result_ids_test.go` has one
repeated-id case per changed loop, and each fails with that loop's check removed.

The #477 loops joined on its rebase. `attachSharedNegativeKeywordLists` runs
`resultIDSet.repeat` on the shared set id of each link result before its positional match, so a
repeat is UNCONFIRMED and named as one, keeping the ids confirmed before it
(`TestCreateCampaign_SharedListRepeatedLinkIsUnconfirmed`). `createSearchCampaignAssets` keeps
its asset ids POSITIONAL while it matches each campaign link to the asset at its own index, and
reports them once each through `uniqueIDs`, as the creative asset loops do.

**A reused creative asset is not a repeat (promised on #480's review, fixed on #477).** Google
returns the EXISTING asset for a duplicate asset create instead of creating a second one
(Google Ads Developer Blog, "Changes to handling duplicate assets in the Google Ads API",
2022-03). So one image used in two slots — a square marketing image that is also the square
logo or the logo — legitimately comes back with ONE asset id at two indexes, and no operation is
unaccounted for: both asked for that asset. Rejecting it stopped the cascade before the ad or
asset group, over a correct response. Assets and criteria therefore differ:

- A criterion or a link is created per operation and never shared, so in the criteria and link
  loops (and the Search ads loop) a repeated id still means an operation is unaccounted for,
  and `resultIDSet.repeat` keeps it UNCONFIRMED.
- In the creative asset loops — Display (`createDisplayAd`), Demand Gen image
  (`createDemandGenAd`), Performance Max (`createPerformanceMaxAssetGroup`), the Demand Gen
  video ad's atomic request (`createDemandGenVideoAd`), Video (`createVideoAd`) and the #477
  Search assets (`createSearchCampaignAssets`) — `resultIDSet.reuse` accepts a repeat when the
  operation at the id's first index sent the SAME content (the image bytes; the YouTube id or
  call to action; the image or text with the temporary resource name ignored; the Performance
  Max asset create). The asset is referenced at every slot and field-type position it fills,
  and its id is reported once (`uniqueIDs`' contract). A repeat for DIFFERENT content is still
  UNCONFIRMED: no duplicate explains it.
- The positional matchers already work with a repeated asset: the Performance Max links are
  built from `assetResources[i]` per position and `isAssetGroupAssetLink` checks each against
  its own index and field type, so the link count is every link sent; the Search campaign links
  check `assetIDs[i]` per position. Neither needed a change.
- The extension asset loop (`createCampaignAssets`) keeps the rejection. The preflight refuses
  a sitelink, callout or other extension listed twice, and two identical extensions would be
  two links with the same campaign, asset and field type, which Google refuses; there is no
  legitimate reuse to accept.
- On Video and the Demand Gen video ad the preflight already refuses a YouTube id listed twice,
  so a validated input never reaches the accepted repeat there; the loops follow the same rule
  so the contract is one.

Tests (`asset_reuse_test.go`): one image fills two slots and the ad or group is created with
both slots referencing it, on Display, Demand Gen image, Performance Max (both links name the
asset, under their own field types, and all links are counted), Video, the Demand Gen video
ad and Search; and a Search repeat for different content stays UNCONFIRMED. The existing
`result_ids_test.go` cases, every one a repeat for different content, still reject on each
creative loop and on every criteria and link loop. Mutations: accepting no repeat fails each
reuse test; accepting every repeat fails each loop's different-content test; recording a
reused id twice, comparing the Search or Demand Gen video temporary names, or dropping the
Performance Max link position each fail a reuse test.

**The same bytes twice in ONE slot are refused before the budget (#487 review).** The reuse
above is ACROSS slots. Inside one slot, `validateImageEntries` refuses an entry string listed
twice, but two different strings could carry the same bytes: two URLs serving one file, or a
URL and a stored asset (two stored assets cannot collide: the library is unique on
`(brief_id, checksum)`). Both then resolve to one asset (Google's duplicate-asset
answer), and the slot carries it twice: a repeated `(campaign, asset, AD_IMAGE)` link on
Search, a repeated asset-group link on Performance Max, a repeated asset in one field of the
Display or Demand Gen ad. Each request runs after the budget and campaign exist. So
`fetchSlotImages` calls `refuseRepeatedSlotImage` after each image's bytes are in hand: a
SHA-256 of the bytes, keyed per slot index of the walk, refuses the second entry naming both
positions, before any mutate. Keyed per slot index, not across the walk, so cross-slot reuse
stays accepted, and so two groups or ads in one Display or Demand Gen walk (each group's slots
are their own indexes) may each carry the same image. The Demand Gen video logo is at most one
per ad, so it cannot repeat. Video has no image fetch; its YouTube ids are the content, and
`validateYouTubeVideoIDs` already refuses one listed twice. Not live-verified: Google's own
refusal of each repeat was not probed; the package's premise, stated at `validateImageEntries`,
is that the same image twice on one ad is refused.

Tests (`asset_reuse_test.go`): Search, Display, Demand Gen image and Performance Max each
refuse two entries with identical bytes in one slot, naming positions 0 and 1, with no mutate
sent; `fetchSlotImages` refuses a URL and a stored asset with the same bytes, and accepts the
same bytes in two slots or in two copies of one slot. The byte-cap fixtures that filled one
slot with copies of one image now tag each copy (`taggedImage`). Mutations: disabling the
check fails every refusal test; keying one map across the walk fails each channel's
cross-slot reuse test.

## Bidding strategies and conversion actions (LFXV2-2665)

`bidding.go` makes the bidding strategy selectable. Until it existed the choice
was hard-coded per channel — `manualCpc {}` on Search, `targetSpend {}` on Demand
Gen — which is why no campaign this service created could bid toward a
conversion at all.

**A campaign carries EXACTLY ONE strategy.** It is a proto `oneof`: the create
names one of `manualCpc`, `targetSpend`, `maximizeConversions`,
`maximizeConversionValue` or (Demand Gen, #474, and Display, #578) `targetCpa`, and naming two is
rejected — AFTER the budget mutate, which is why the resolution happens in the pure
preflight. `biddingFields` is one
shared type embedded ANONYMOUSLY into both channel payloads so its keys flatten
into the campaign object, rather than a copy per channel: the oneof is a property
of the campaign resource, not of a channel, and two copies would be two places to
break it. `biddingPlan.fields()` sets exactly one pointer, and
`TestBiddingPlan_SendsExactlyOneStrategy` is what holds that.

**The vocabulary is the Google Ads UI's, not the proto's** — `manual-cpc`,
`maximize-clicks`, `maximize-conversions`, `target-cpa`,
`maximize-conversion-value`, `target-roas` — because the operator choosing one is
reading that UI. `target-cpa`/`target-roas` are where the two vocabularies
genuinely disagree: Google folded the standalone TargetCpa and TargetRoas
strategies into MaximizeConversions and MaximizeConversionValue with a target
set, and the UI still uses the old names. Both spellings resolve to the surviving
strategy, except on Demand Gen and Display, which send the standalone `targetCpa` (#474,
#578, below); the
only difference is that the target is REQUIRED under the
target-bearing label and optional under the maximize- one.

**The defaults are byte-identical to the legacy payloads.**
`defaultBiddingStrategy(kind)` returns exactly what each channel hard-coded, and
`TestBiddingPlan_DefaultsAreTheLegacyPayloads` pins the marshalled JSON strings
(`{"manualCpc":{}}` / `{"targetSpend":{}}`). Every campaign this service has
created bid by manual CPC, so a default that drifted would silently re-bid them
all. `manualCPC` and `targetSpend` are deliberately EMPTY structs: their only
remaining proto fields are deprecated, and sending a deprecated field risks a
rejection landing after the budget mutate. That is also why `cpcBidCeiling` is
not offered — `target_spend.cpc_bid_ceiling_micros` is marked deprecated.

**Demand Gen takes four strategies (#474)**: `maximize-clicks`, `maximize-conversions`,
`target-cpa` and `maximize-conversion-value`, each accepted by a `validateOnly`
`campaigns:mutate` on 2026-11-03 (v23) with a NON-shared budget, which is what every LFX
create makes. Its target CPA is sent as the standalone `targetCpa: {targetCpaMicros}`
(`targetCPA`, rendered when `biddingPlan.standaloneTargetCPA` is set, on Demand Gen and Display)
because the same probe refused `maximizeConversions: {targetCpaMicros}`
(`OPERATION_NOT_PERMITTED_FOR_CONTEXT`). `target-roas`, and a `TargetROAS` under
`maximize-conversion-value`, are refused there: only the targetless strategy was probed.
Display (#578) sends the same standalone form: a `validateOnly` probe on 2026-11-11 (v23)
found DISPLAY refuses `maximizeConversions: {targetCpaMicros}` with the same error and accepts
`targetCpa`, `targetSpend`, `maximizeConversions: {}` and `maximizeConversionValue` with and
without `targetRoas`, after a Display create with a target CPA failed in prod once its budget
existed. SEARCH and PERFORMANCE_MAX are the opposite, accepting only the folded form, so
`standaloneTargetCPA` is set per channel (`kind == campaignKindDemandGen || kind ==
campaignKindDisplay`).
History: a 2026-08-14 check had DEMAND_GEN reject `maximizeConversions` with
`BIDDING_STRATEGY_TYPE_INCOMPATIBLE_WITH_SHARED_BUDGET`, which fenced the channel to
`maximize-clicks` until #474 — that refusal was about a shared budget, not the channel.
Widening `demandGenBiddingStrategies` further is a live-API question, not a reading of
the proto.

**Targets.** `validateTargetCPA` is micros like every other currency field here,
bounded `0.01`..`1_000_000.0` — this client's sanity bound, not a Google limit.
`validateTargetROAS` is the exception: `target_roas` is a proto double and Google
takes the RATIO as written, so it is NOT converted to micros, and its
`0.01`..`1000.0` window is Google's own documented one. `400` is accepted even
though it is also how `400%` is commonly mis-typed — refusing it would refuse a
target Google accepts, the over-refusal these guards exist to avoid — so the
ratio spelling is documented on the field and named in the out-of-range error
instead. Both treat `0` as UNSET and reject NaN/Inf first, since those pass every
ordered comparison. A target the named strategy cannot carry is REFUSED rather
than dropped.

**Conversion actions become a campaign-level conversion goal after the create**
(`conversion_goal.go`, #436), on every channel. `applyCampaignConversionGoal` finds or
creates one `CustomConversionGoal` per action SET — named `LFX | conversion goal | <hash>`
from the sorted set, so every campaign naming the same actions shares it. Then ONE atomic
`googleAds:mutate` updates the campaign's `ConversionGoalCampaignConfig`
(`customers/<cid>/conversionGoalCampaignConfigs/<campaignId>`) to `goal_config_level`
CAMPAIGN with that goal AND sets every inherited `CampaignConversionGoal` still biddable to
`biddable=false`: the custom goal is added to what the campaign bids toward, so without the
second half the account's goals stay biddable beside it. Google refuses the biddable half on
its own (`EMPTY_CONVERSION_GOALS`); both halves together pass `validateOnly` against the LF
account (2026-11-03), as does the custom goal create. The campaign goals are read first
(`biddableCampaignConversionGoals`) and each must belong to this account and campaign.

**Display without a conversion action says whose goals it bids toward** (`display.go`, #813).
With no action named, `applyCampaignConversionGoal` writes nothing and the campaign inherits the
ad account's goals, which every foundation on a shared account shares. Display defaults to
maximize conversions, so `displayAccountGoalsStep` adds a step-line warning whenever a Display
strategy bids toward conversions (`biddingOptimizesConversions`) with no action. A warning, not a
refusal: the self-serve event brief seeds maximize conversions for every campaign manager but only
seeds a conversion action for marketing ops, so a refusal would fail every other Display create.

**Display and Demand Gen record their bounding geo criteria apart** (`geo.go`, #812).
`CampaignResult.GeoCriterionIDs` holds every location criterion, exclusions included, so on these
two channels `positiveGeoIDs` also records `PositiveGeoCriterionIDs`: the included-location and
proximity ids, picked by position (both geo create helpers send included, then excluded, then
proximity, and get one id back per operation). A `*[]string`: nil is not recorded (an older row,
another channel, a partial before the geo step, a failed geo step), empty is nothing bounding the
campaign (no geo asked, or exclusions only). The dispatch activation gate reads it, and
`resultBoundsGeo` drives the two channels' closing steps from it.

**A pick that is exactly one account goal uses that goal, not a custom one**
(`conversion_goal_standard.go`, #763). An account goal is a category and origin pair (PURCHASE /
WEBSITE), and it bids toward that pair's ENABLED actions marked `primary_for_goal`. Before any
custom goal lookup, `standardGoalFor` reads every enabled action's category, origin and primary
flag. When the pick is exactly one pair's primary actions, `applyStandardCampaignGoal` sends ONE
`googleAds:mutate` that sets that pair's `CampaignConversionGoal` `biddable=true` (first) and
every other biddable one `biddable=false`. It writes no `ConversionGoalCampaignConfig` and creates
no custom goal: Google moves the campaign to `goal_config_level` CAMPAIGN itself when one of its
campaign goals is updated, and the target stays biddable, so the write cannot leave the campaign
with no goal. The pair is read from the goal's resource name
(`<campaignId>~<category>~<origin>`), which `campaignGoalRows` checks belongs to this campaign.
Any other pick (part of a goal, two goals, an action that is not primary or not enabled), a read
with a primary action missing its category or origin (it could be one the pick leaves out), or a
campaign with no row for the pair, takes the custom-goal path below, as before. The campaign then
follows the account goal rather than a fixed set: on the shared account, marking another action of
the pair primary, or a picked one not, changes its bidding with no LFX write. A pick that must stay
fixed is any other pick, and gets a custom goal. A refused write
reports the goal NOT applied, and an unknown outcome or a result naming anything else reports it
UNCONFIRMED, as the custom-goal write does. The paid-media reviewer picked the account's
purchase goal on 11 Dec and found the campaign on a new LFX goal instead. This write follows
Google's documented campaign-goal pattern but has not yet been checked with `validateOnly`
against the LF account.

NO GOAL IN USE IS EVER WRITTEN. The Google Ads account is shared by every foundation
(`docs/architecture.md`, Account Tenancy), so an enabled goal may be counting conversions for
live campaigns in other projects, and a goal edited by hand was edited on purpose. The LFX goal
named for the set is reused when it is enabled and still holds the set. Otherwise the goal
holding exactly the set under ANY name is used (`goalHoldingActionSet`, enabled preferred): an
enabled one is reused as it is; a REMOVED one, including the LFX goal itself and one someone
removed by hand, is re-enabled with a status-only update (`useGoalHoldingActionSet`). That is
the one write, and it is safe: Google refuses to remove a goal linked to a campaign
(`CANNOT_REMOVE_LINKED_CUSTOM_CONVERSION_GOAL`), so a removed goal counts for no campaign. The
re-enable is counted for retries and must name that goal, or it is UNCONFIRMED and the campaign
is not pointed at it. Whether Google lets a removed goal's status be updated is not verified
live, so a DEFINITE refusal of the re-enable (`definitelyRefused`) falls back to the second
name below; an unknown outcome does not. Both goal lookups ask for
`status IN ('ENABLED', 'REMOVED')` explicitly, so neither depends on whether Google returns
removed rows unasked. With no goal holding the set (the named one was edited), a new goal is
created under the set's second name (`<name> | 2`), which later campaigns find the same way;
with the second name also held by an edited goal, the goal is NOT applied. A create that loses
a `CUSTOM_GOAL_DUPLICATE_NAME` race uses the winner if it is enabled and holds the set;
otherwise a race on the set's own name is resolved as if the first lookup had seen the winner
(`useGoalNamedForSet`), so the answer does not depend on timing, and a removed winner under the
second name that holds the set is re-enabled. Google refuses a second goal holding the same
action list under ANY name (`DUPLICATE_CONVERSION_ACTION_LIST`, confirmed live against an
enabled goal; whether a removed goal counts is unverified, and the lookup covers both); the
goal holding the set is then used the same way, and the step line says which. That refusal
takes no second-name fallback: Google has just refused the list and the lookup found no enabled
goal holding it, so the removed holder is what Google counted, and a create under any name
would be refused too. The fallback is therefore an attempt, not a guarantee: if Google both
counts a removed goal toward the duplicate check and definitely refuses to re-enable it, the
second-name create is refused, its recovery reaches the same refused re-enable, and the goal is
NOT applied (the campaign stays a PAUSED partial with nothing past it built, and no goal is
created or edited). A create answered 2xx without a usable name may still have made the goal,
so it is UNCONFIRMED about the goal while NOT applied to the campaign, which is pointed at
nothing; a retry finds the goal by name.

The goal step runs FIRST after the campaign create and every channel returns on its
failure, so the error also says nothing past the campaign was built (no location targeting,
ad group, asset group or ads). It is a partial result: the campaign id comes back with an
error saying the goal was NOT applied. An atomic write whose outcome is unknown (a 5xx, a
transport failure, an exhausted 429, or a refusal after a retried 429, through
`retriedUnconfirmed`) is UNCONFIRMED, as is a 2xx whose results do not name the config and
each goal taken out of bidding, in order. Under a click
strategy (manual CPC, maximize clicks — Demand Gen's default) the step line says the goal
sets what counts as a conversion, not what the campaign bids for.

This replaced `campaign.selective_optimization`, sent at create time on Search, Video and
Display and refused on Demand Gen and Performance Max. Google documents that field for App
campaigns only, and it never ran against the live account. `validateConversionActions`
still takes either a bare numeric id or the full `customers/<cid>/conversionActions/<id>`
name, qualifies the bare one with the campaign's own account, refuses a full name owned by
a DIFFERENT customer, and deduplicates across the two spellings. Since the #487 review the id
in either spelling must pass `canonicalCampaignID` (`nonCanonicalConversionAction`): the regexes
took any digit run, so an id past int64, 0, or `0555` (a second spelling of 555 that slipped
past the de-dupe) reached the conversion goal write, after the budget and campaign exist
(`TestValidateConversionActions_RequiresACanonicalID`; disabling either arm's check fails it).
The 100-action cap counts DISTINCT actions, after the two spellings are de-duplicated, and is
checked inside the walk, which stops at the 101st distinct action
(`TestValidateConversionActions_CapCountsDistinctActions`). The goal path has run
against the live account only under `validateOnly`; a real create is still unexercised.

`conversions.go` is the read half and is strictly read-only:
`ListConversionActions` is one GAQL search returning id, resource name, name,
status, type, category, origin (#770) and `primaryForGoal`, so a caller can build a picker
instead of hand-copying an id out of the Google Ads UI. It is served as
`GET /projects/{project_id}/google-ads/conversion-actions` (#458; see the Google Ads
Targeting Lookups architecture concept). Only ENABLED actions are selected, in the
WHERE clause rather than row-side, so a dropped action never takes a slot against
the 500-row cap: a removed action cannot be attached at all, and the picker offers
only actions enabled now (#458 dropped PAUSED, which the read used to keep;
`validateConversionActions` checks no status, so a paused id can still be entered
directly). A row missing its id
or resource name fails the WHOLE response: both are what the caller sends back on
a create, and an absent id means the SELECT and the row struct have drifted,
which is a fact about every row. **Creating** a conversion action is deliberately
not offered: it is half a measurement setup, and one created without its site tag
reports as configured while recording nothing.

`shared_negative_lists_read.go` is the shared negative keyword list picker read (#714), also
strictly read-only: `ListSharedNegativeKeywordLists(limit)` is one GAQL search on `shared_set`
filtered in the WHERE clause to `type = 'NEGATIVE_KEYWORDS'` and `status = 'ENABLED'`, ordered by
name with `LIMIT limit`. The dispatcher passes `MaxSharedNegativeKeywordListRows` (500) + 1 so the
service can report `truncated`, as `ListUserLists`' callers do. `member_count` (int64, a JSON
string) is parsed like `sizeForSearch` and left nil when absent. Like `ListConversionActions`, a
row that cannot be offered fails the whole read: a missing id or resource name, a resource name
that is not `customers/<this account>/sharedSets/<the row's canonical id>`, or a type or status
the WHERE clause excluded. So every name it returns passes `validateSharedNegativeKeywordLists`
and `checkSharedNegativeKeywordListTypes` as of the read. Served as
`GET /projects/{project_id}/google-ads/shared-negative-keyword-lists` (see the Google Ads
Targeting Lookups architecture concept).

`audiences.go` is the audience-picker read (#496), also strictly read-only:
`ListAudiences(kind)` is one GAQL search on `custom_audience`, `combined_audience`,
`audience` (CUSTOMER scope), `user_interest` (AFFINITY and IN_MARKET) or `custom_interest`
(ENABLED and CUSTOM_AFFINITY; the legacy custom affinity segments `customAffinities` takes, #517), usable entries
only, bounded at `MaxAudienceScanRows` (10000; more fails the read). It returns resource
name, id, name, Google's subtype, status (none for `user_interest`) and description,
sorted by name ignoring case; a row outside this customer's collection is dropped. Served
as `GET /projects/{project_id}/google-ads/audiences` (see the Google Ads Targeting Lookups
architecture concept).


## Performance Max campaign creation (LFXV2-2665)

`pmax.go` and `pmax_creative.go` add the third channel. It is the first one whose
creative is NOT an ad: **Performance Max has no ad groups and no ads at all.** Its
creative is an ASSET GROUP — assets created first, then the group TOGETHER WITH its
`assetGroupAssets` links, each carrying an `AssetFieldType` that says what the asset
is for. Two mutates, and both halves of the split are forced. Google refuses a
non-retail asset group created on its own — "an AssetGroup and all associated
AssetGroupAsset objects must be created in the same bulk mutate request" — so the
group and its links go in ONE `googleAds:mutate` (GoogleAdsService.Mutate), the group
named by a temporary resource name (`assetGroups/-1`) that the links reference and
Google replaces. And a link must name an asset that exists, so the assets go first.
`partialFailure` is off, so that request is atomic: no empty group can be left behind,
and a definite refusal means neither the group nor any link exists (#437). Until
#437 the group and the links were two separate mutates; the fake server accepted that,
Google did not, and every create that sent creative failed at the group.
`pmaxCascade` in `pmax_test.go` now REFUSES a standalone `assetGroups:mutate` or
`assetGroupAssets:mutate` create the way Google does, and turns any ad-group or ad path
into a test failure rather than serving it, so a cascade that grew one would be caught
rather than quietly pass.

**The assets:mutate response is POSITIONAL** — result *i* describes operation *i* —
so the link step uses `assetResources[i]`, the resource name Google returned, never
one rebuilt from the parsed id. Rebuilding would be this client asserting what Google
said rather than repeating it. `c.assetID` checks kind, ACCOUNT and trailing numeric
id and answers `""` for anything else, so a wrong-account asset can neither be linked
into this campaign's group nor persisted as one of its ids; every other same-account id
in the response, before or after the bad one, is still returned under the partial-result
contract (see "Unusable asset results").

**Google requires each of the two marketing shapes, not either.** Unlike Demand Gen's
reciprocal pair, `marketingImages` (1.91:1) AND `squareMarketingImages` (1:1) are both
mandatory, `logoImages` (1:1) is 1–5 with at least one, and `portraitImages` (4:5) and
`landscapeLogoImages` (4:1) are optional. The three marketing shapes share one combined
cap of 20. Headlines (3–15), long headlines (1–5) and descriptions (2–5, at least one
inside the short slot's display width) are **three distinct asset field types**, not one
list bucketed by length, and a business name is required. Everything above is validated
in the PURE preflight; the image bytes are supplied by `fetchSlotImages` — downloaded
through the same hardened credential-free transport Demand Gen uses, or, for an entry
carrying `ResolvedImageRefPrefix`, read from `CampaignInput.ResolvedImages` with no
fetch at all — still BEFORE the first budget mutate, so a bad image fails with
`result == nil` and nothing created.

**The campaign shell differs from Search's in five ways that all matter.**
`advertisingChannelType: PERFORMANCE_MAX`; `brandGuidelinesEnabled: false`, sent
explicitly and never omitted, because the account has Brand Guidelines on and a
Performance Max campaign created under it must link a BUSINESS_NAME and a square LOGO
as CAMPAIGN assets, so the create would 400 with
`REQUIRED_BUSINESS_NAME_ASSET_NOT_LINKED` AFTER the budget mutate had already committed
and been paid for. The gap is not that the client cannot build those two assets —
`pmax_creative.go` builds both — but that it links them as ASSET-GROUP assets at Step 5,
after the Step 2 campaign create, so satisfying Brand Guidelines needs a campaign-level
`campaignAssets:mutate` link AND a reordering of the cascade; `assetAutomationSettings`,
which only this channel carries and which the next paragraph covers on its own because
the field it replaced is gone from v23 entirely; no `networkSettings`, which Performance
Max does not take; and `maximizeConversions` by default — `defaultBiddingStrategy`
answers a different strategy per channel, and manual CPC and maximize-clicks are both
REFUSED here because Performance Max does not offer them. Geo is attached at CAMPAIGN
level, as on Search, which is why proximity stays allowed on this channel; of the
Search-only fields, only the sitelink, callout and structured-snippet extensions below are
accepted, and, behind their C15 flags, the call, promotion, price and lead form extensions.

**Performance Max device exclusions (#500).** Google creates four device rows on every
Performance Max campaign itself, `negative: false`, with the fixed platform criterion ids
Google publishes in the codes-and-formats "Platforms" table: DESKTOP `~30000`, MOBILE
`~30001`, TABLET `~30002`, CONNECTED_TV `~30004` (`performanceMaxDeviceCriterionIDs`,
pinned by `TestPerformanceMaxDeviceCriterionIDs_AreGooglesPlatformIDs`). A device is
excluded by setting `bidModifier: 0` on its existing row, the way the account's own
UI-built campaigns store it. So `DeviceBidModifiers` on this channel take `0` only, for
those four devices: `createCampaignTargetingCriteria` sends each as an UPDATE of
`customers/{cid}/campaignCriteria/{campaignId}~{id}` with `updateMask: bid_modifier`
(`criteriaPlan.devicesUpdateExisting`), in the same atomic Step 4 `campaignCriteria:mutate`
as the language and schedule creates, after the campaign exists because the rows do not
exist before it. The result check also insists each update's result names the row the
request named. Refused before the budget: any modifier but 0 (a probe saw Google refuse 1.2
with `OPERATION_NOT_PERMITTED_FOR_CAMPAIGN_TYPE`; 1, which Google accepted, adjusts nothing
and gets its own message) and excluding all four devices (Google's `validateOnly` accepts it,
but the campaign could not serve). A Step 4 failure returns the PAUSED campaign with the
error, under the usual partial-result contract, and names the missing kind "device
exclusion" because Google's rows exist either way. validateOnly
probes on 2026-11-05 against a paused LFX campaign accepted each single update, all four
in one request, and a create plus an update in one request, and refused bidModifier 1.2.
The rows do not wait for an asset group: 24410310689, created by this service and
never given one, carries all four. Not verified live: that they exist the instant
`campaigns:mutate` returns (`change_event` does not log Google's own rows).

**Demand Gen optimized targeting (C16, #1106).** `CampaignInput.DemandGenOptimizedTargeting` sends
`optimizedTargetingEnabled: true` on every Demand Gen ad group create (`demandGenAdGroupCreate`,
omitempty), and a step line follows each ad group step (`demandGenOptimizedTargetingOnStep`).
`validateGoogleChannelSettings` refuses `true` on every other channel. Not yet probed; the probe is
on #1106.

**Performance Max call, promotion, price and lead form assets (C15, #1102).** `validateAssetPlan`
lets each of the four types through on Performance Max only while its own `CampaignInput` flag is
set (`refusePMaxExtraAssets`), and then validates and links it exactly as on Search, through
`createCampaignAssets` in Step 4b, before the asset group. One type's flag opens no other, and
Demand Gen is unchanged. Not yet probed; the probes are on #1102.

**Performance Max age exclusions (C10, #1010).** While `CampaignInput.PMaxAgeExclusions`
(GOOGLE_ADS_PMAX_AGE_EXCLUSIONS_ENABLED) is set, `validateCriteriaPlan` lets `ExcludedAgeRanges`
through on Performance Max, and they ride the same Step 4 batch as negative `ageRange` creates
(the shape Search and Video send). Excluding all seven ranges, `UNDETERMINED` included, is
refused, as excluding every device is. `ExcludedGenders` stays refused on PMax, and its probe is
listed on #1010. Flag off, age is refused naming the flag. Not yet probed.

**Display creative options (C13, #1096).** `DisplayCreative` takes `YouTubeVideoIDs` (bare ids,
at most 5, checked by `validateYouTubeVideoIDs`), `MainColor` and `AccentColor` (`#RRGGBB`, both
or neither, as Google requires), `AllowFlexibleColor` (false only with both colours) and
`FormatSetting` (ALL_FORMATS, NON_NATIVE or NATIVE), validated in
`display_creative_options.go`. The videos are created in the images' `assets:mutate`, after them,
and referenced as `youtubeVideos`; with no option set the payload is unchanged. The Display resume
reads and compares the colours and format only when the brief sets them. With colours,
`allowFlexibleColor` is always sent, true when the caller left it out. A resumed ad that reads
back colours without it is refused, because an absent boolean cannot be told from false. The
preflight decodes each option value, so `[ ]` and `""` read as unset as they do in Dispatch.
The dispatcher gates
them behind GOOGLE_ADS_DISPLAY_CREATIVE_OPTIONS_ENABLED. Not yet probed.

**Performance Max URL exclusions (C11, #1085).** `CampaignInput.PerformanceMaxURLExclusions`
(`pmax_url_exclusions.go`) are sent in the same Step 4 batch as negative `webpage` criteria, each
with a generated `criterionName` and one `URL` condition: `CONTAINS` (default) or `EQUALS` (a full
http(s) URL). They are refused off Performance Max, while `PerformanceMaxFinalURLExpansion` is
off, past 100 entries, and for an empty, spaced, credential-bearing or malformed entry. Exact repeats collapse. The
dispatcher's flag gates the field. Not yet probed; the probe is on #1085.

**Performance Max page feeds (C11 part 2, #1092).** `CampaignInput.PerformanceMaxPageFeed`
(`pmax_page_feed.go`) becomes, at Step 4c, one atomic `googleAds:mutate`: a `pageFeedAsset` per
page, one `PAGE_FEED` asset set named "LFX page feed <campaign id>" (short whatever the campaign name), an `assetSetAsset` per page and one
`campaignAssetSet`, all by temporary ids, before the asset group. Every result is checked by
position (UNCONFIRMED otherwise), and the ids land in `PageFeedAssetIDs` and `PageFeedAssetSetID`.
Pages must be full http(s) URLs without credentials, named once, at most 100, with at most 10
labels each. Refused off PMax. The create sends no TEXT_ASSET_AUTOMATION setting, so it is unset;
Google allows the campaign link only while it is OPTED_IN or unset. Not yet probed; the probe is on #1092.

**`urlExpansionOptOut` is GONE; the control it carried moved.** This shell used to send
`urlExpansionOptOut: true` so the campaign served the final URL it was given rather than
URLs Google picks off the site. Google Ads API v23 removed that FIELD outright, on the
campaign and the asset group alike — `googleAdsFields:search` for `%url_expansion%`
returns only the reporting view `final_url_expansion_asset_view`. It did not remove the
control: that lives in `campaign.asset_automation_settings`, which is settable at CREATE
and supported on this channel, verified against the live API on 2026-10-19 with a
`validateOnly` mutate. So the shell sends `assetAutomationSettings` with one entry,
`FINAL_URL_EXPANSION_TEXT_ASSET_AUTOMATION` / `OPTED_OUT`. What guarantees the opt-out
ships is that one-element slice LITERAL, pinned by
`TestCreatePerformanceMaxCampaign_CampaignShape` — not the absence of `omitempty` on the
field, which on a repeated field decides nothing: a nil slice (`null`), an empty slice
(`[]`) and an omitted key are all read identically by proto3 JSON, and all three mean "no
opt-out", which is the bug `urlExpansionOptOut: true` existed to prevent. The tag is
dropped for consistency with `brandGuidelinesEnabled`, where it genuinely does decide an
outcome. This is not a like-for-like rename: the entry opts out of ONE
asset-automation type, and Google may add others this payload then leaves at their
default.

The `Steps` still carry a final-URL-expansion sentence on EVERY path that hands back a
campaign that exists, but there are two of them and the difference is whose campaign the
path is describing. Paths where THIS request created the campaign — the confirmed create
and every later return, plus the unconfirmed return where `campaigns:mutate` answered 2xx
but the resource name came back unusable and no `CampaignID` is carried — get an
informational step recording that the opt-out went out at create. The three arms that send
the operator to the Google Ads UI to check — a duplicate campaign name, an ambiguous
campaign create, and a duplicate BUDGET name, which fails one mutate earlier, before
`campaigns:mutate` is attempted — keep a hedged `ACTION REQUIRED:`, because the campaign
they describe was created by an earlier attempt that may predate this service ever sending
the setting.

**Asset groups are created PAUSED**, matching the campaign — the same intent every
other create in this client has: nothing serves until a human enables it.

An EMPTY creative is a supported input, not a half-finished one: the campaign is
created with no asset group and the closing step says `NO ASSET GROUP` loudly, because
a Performance Max campaign without one cannot serve and an operator reading a quiet
success would not know that.

**A group id alone cannot answer "can this campaign serve?", so the result carries the
LINK COUNT too.** `createPerformanceMaxAssetGroup` returns the group's resource name
(`pmax.go` records the id) whenever Google answered 2xx, even when not every link could be
read back — the group then exists, and
clearing the id would hide it (rows from the earlier three-call cascade can also hold a
group whose link step failed outright) — but that left the one campaign that cannot serve
looking, to the activation gate, exactly like one that can. `CampaignResult.AssetGroupAssetLinks` records
how many `assetGroupAssets` links Google CONFIRMED, written on BOTH paths in `pmax.go`
and written even when it is zero, which is what lets the gate tell the two apart. It is a
`*int`: **nil means "this row predates the field"** — every Performance Max campaign
created before it has no such key, and reading absence as zero would refuse activation on
correctly provisioned campaigns, which is an over-refusal and the one failure mode these
guards must never have. A non-nil zero is the refusal. An UNCONFIRMED link outcome — a
2xx whose response does not name, at each index, exactly the link that operation asked for
(`<groupId>~<assetId>~<fieldType>` in this account, #439) — records zero rather than nothing:
links may exist, this client cannot say they do, and "cannot say" belongs in the Google
Ads UI, not in a claimed launch.

**Campaign-level extensions (#461).** `Sitelinks`, `Callouts` and `StructuredSnippets` are
accepted on this channel and run through Search's own validators, `createCampaignAssets`
and step sentence, after the campaign criteria and BEFORE the asset group, so a failure
there leaves no group. With no recorded asset group id, `googleAdsActivationGate`
(`internal/dispatch/googleads.go`) refuses to activate the campaign, so a campaign whose
extensions failed cannot be un-paused by this service; the operator re-runs the create or
completes both by hand. The error says the asset group was NOT attempted, and wraps the
extension error with `%w`, so an ambiguous extension outcome still reads as UNCONFIRMED.
`validateAssetPlan` admits the channel for those three and refuses
call extensions, promotions, prices and lead forms on it. What was verified, by a
`validateOnly` probe on 2026-11-03 (v23): `campaignAssets` creates with field types
`SITELINK`, `CALLOUT` and `STRUCTURED_SNIPPET` on a Performance Max campaign are accepted.
The probe created the assets and their links in one `googleAds:mutate` by temporary id;
this client sends the same create operations as Search's two mutates, unchanged.

**Asset group signals (`pmax_signals.go`, #461).** `PerformanceMaxSearchThemes` and
`PerformanceMaxAudienceSignal` become `AssetGroupSignal`s on the group Step 5 CONFIRMED —
`{assetGroup, searchTheme: {text}}` per theme and `{assetGroup, audience: {audience}}` for
the one audience — in ONE `googleAds:mutate` (`assetGroupSignalOperation`), themes first in
input order. `partialFailure` is off, so a definite refusal means no signal exists and an
ambiguous outcome is UNCONFIRMED; either way the campaign, the group and its links exist
and come back on the result. The group is named by the resource name Google returned for
it, which is why `createPerformanceMaxAssetGroup` now returns that name rather than the
bare id. Each result must be an `assetGroupSignals` name in this account whose composite
`<groupId>~<criterionId>` names this group; anything else is UNCONFIRMED and records no id.
Confirmed criterion ids go to `CampaignResult.AssetGroupSignalIDs`, and the step reads
`Asset group signals applied: N signal(s) on asset group <id> (…)`, naming only what was
asked for. A group that failed or was unconfirmed — including a 2xx naming the group
whose links could not all be confirmed — gets no signals request at all, and
`createPerformanceMaxSignals` itself refuses to send without a group resource name and id.

`validatePerformanceMaxSignals` runs in the pure preflight. It refuses both fields on every
other channel, and on Performance Max when the creative is empty, since no group will exist
to attach them to. Themes are trimmed, must be non-empty and ≤80 runes, and duplicates
compared case-insensitively are REFUSED, as callouts and sitelinks are, so the count in the
UI is the count sent. At most 50 per group, verified by a `validateOnly` probe on
2026-11-03 (a 51st theme → `resourceCountLimitExceededError` `RESOURCE_LIMIT`); Google's help
page still says 25. The audience is a bare numeric id (resolved in this account) or a
`customers/<id>/audiences/<id>` name (`resolvePerformanceMaxAudience`, matching the name
with Demand Gen's `demandGenAudienceRE`), and a name in another account is refused, as
`validateConversionActions` refuses a foreign conversion action. Either spelling's id must
pass `canonicalCampaignID` — positive, base-10, no leading zero — the rule #459 set for
`DemandGenAudience`, and a value that is only whitespace is refused rather than read as
absent, as a blank `DemandGenAudience` is. The connected Google Ads account is the boundary
that check enforces; it is shared by every foundation, so create-campaigns also requires
`global_marketing_ops` on the project for a signal (`service.GoogleAdsMarketingOpsInputs`). The dispatch
adapter refuses any non-empty `performanceMaxAudienceSignal` unless
`GOOGLE_ADS_PMAX_AUDIENCE_SIGNAL_ENABLED` is exactly `"true"`: a per-deployment opt-in the
chart sets to `"false"`. The search themes (free text) and the
extensions (text and the campaign's own URLs) name no account resource and are not gated.
One audience at most is
enforced by the type, a string, because Google allows one per asset group. Verified by
`validateOnly` probes on 2026-11-03 (v23): the theme and audience create shapes, a theme
over 80 characters refused with `stringLengthError` `TOO_LONG`, several themes in one request,
one audience per group (`ONE_AUDIENCE_ALLOWED_PER_ASSET_GROUP`), and themes with one
audience in the same request.

### Negative keywords at create (C7, #999)

`CampaignInput.NegativeKeywords` is accepted on Performance Max as well as Search
(`preflightCampaignKind`; Demand Gen, Video and Display still refuse it), with the same
`validateNegativeKeywords` rules. `CreatePerformanceMaxCampaign` attaches them at Step 4a,
after the campaign criteria and before the extensions and the asset group, through
`createPerformanceMaxNegativeKeywords`: the Search request (`mutateCampaignNegativeKeywords`,
one atomic `campaignCriteria:mutate`) with a failure sentence that names no positive keywords.
A failure returns the PAUSED campaign and says the asset group was not attempted. Absent, nothing
is sent. The dispatcher refuses the list on `performance-max` unless
`GOOGLE_ADS_PMAX_NEGATIVE_KEYWORDS_ENABLED` is exactly `"true"`; Search is outside that gate.
Shared negative keyword lists stay Search only. The shape is not yet probed on PMax.


## Video (YouTube) campaign creation (LFXV2-2665)

**CREATION IS REFUSED. The Google Ads API cannot create a Video campaign.** Google's
[Video overview](https://developers.google.com/google-ads/api/docs/video/overview) says it
without qualification — "You cannot create new Video campaigns or update existing ones
using the Google Ads API", and "Video campaigns cannot be created or mutated using the
Google Ads API" — and directs new video creation to Google Ads scripts or Demand Gen.
FETCHING and REPORTING on Video campaigns *are* supported, which is why adoption, the
activation gate, the variant slot and monitoring below are all untouched: only creation is
impossible.

So `CreateVideoCampaign`'s first statement returns `ErrVideoCreateUnsupported`, a sentinel
rather than a bare `fmt.Errorf` so dispatch and its tests can tell "Google cannot do this"
apart from "this request was malformed". The refusal is placed there and not in
`preflightCampaignKind`/`ValidateCampaignInputKind`, because that validator runs BEFORE the
adoption branch (`internal/dispatch/googleads.go`) and a refusal inside it would kill
legitimate Video ADOPTION along with creation.

Refusing in the FIRST statement is the whole point, and the cost of refusing one step later
is money rather than an error: the budget is step 1 and `campaigns:mutate` is step 2, so
every Video request would leave a real `CampaignBudget` behind on the account before
failing — one orphaned budget per attempt — and a retry composes the same budget name and
fails at `DUPLICATE_NAME` instead, so the retry path never reconciles the orphan it made.
That is exactly the stranding the refuse-don't-drop doctrine exists to prevent, and it does
not become acceptable because the refusal comes from upstream rather than from a field
value. `TestCreateVideoCampaign_RefusesWithoutSendingAnything` fails the test if Google is
contacted at all, and the dispatch-level test asserts `!cap.sawBudget`, because "returns an
error" is satisfied equally well by a cascade that bought a budget first.

The cascade below is RETAINED, unexported and unreachable, as
`createVideoCampaignCascade`, and `video_test.go` still exercises it in full. It is kept
rather than deleted so that the day Google opens creation the change is removing one block
and re-verifying `videoBiddingStrategies` — not rebuilding a channel from the documentation
a second time. Everything the rest of this section describes is a description of that
retained cascade.

`video.go` and `video_creative.go` add the fourth channel, and it is the first one whose
creative costs this service **no network at all**. A YouTube video is referenced by its
eleven-character id, which the caller already owns and Google already hosts, so there is
no fetch phase, no transport to harden, no byte cap to enforce and no URL to redact. That
is not a simplification of the Demand Gen and Performance Max paths — it is what makes the
whole Video preflight PURE, with every refusal decided before the first budget mutate
rather than merely before it by construction.

**The shell is VIDEO plus VIDEO_ACTION.** `advertisingChannelType: VIDEO` on its own is
ambiguous — it covers reach, views and action products that bid toward entirely different
things — so the sub-type is sent with it and the wiring test asserts both. The campaign
bids `maximizeConversions` by default, as Performance Max does, and
`validateBiddingPlan` accepts only that strategy or `target-cpa` on this channel: the
narrowest pair VIDEO_ACTION documents. Unlike the Demand Gen fence, that pair is **NOT
backed by live-API evidence from this client** — no Video campaign has been created
against a real account from here — so the refusal says `NOT yet verified a wider set
against the live API` rather than borrowing the `only combination verified against the
live API` wording the other two channels earned. The distinction is load-bearing: a reader
widening the set later needs to know which channels have evidence behind them and which
have only Google's documentation. Conversion actions ARE accepted here and become a
campaign-level goal after the create, as on every channel (#436).

**Targeting is the un-narrowed set, deliberately (Search sends no languages, #977).** Geo is attached at CAMPAIGN
level, proximity included, and all five campaign-criteria kinds — languages, ad schedules,
device bid modifiers, excluded age ranges, excluded genders — are attached on the criteria
step. That is why the two fences that name Demand Gen by name (`geo.go`'s proximity
refusal and `validateCriteriaPlan`'s narrowing) still name one channel rather than every
non-Search one: widening either to `!= campaignKindSearch` would refuse a campaign Google
creates happily, which is the over-refusal these guards exist to avoid. Keywords, audience
segments, a CPC bid and campaign-level negative keywords are all REFUSED — refused, not
silently dropped, under the same doctrine as every other channel-incapable input.

**The creative is a VIDEO_RESPONSIVE ad over two mutates.** Each YouTube id becomes a
`youtubeVideoAsset` in one `assets:mutate` against the same positional response contract
Performance Max reads, then the ad is assembled in one `adGroupAds:mutate`. Four text
lists stay four distinct asset field types — headlines (display width 15, not the RSA's
30), long headlines (90), descriptions (70), call-to-action texts (10) — because merging
any two would still produce an ad Google accepts, with the wrong field type on half the
copy. Counts are 1–5 videos, 1–5 headlines, 1–5 long headlines and 1–5 descriptions, all
required; call-to-action texts are **0–5, and absent is not empty**: an omitted list means
Google supplies its own default, while an empty one would mean no text at all. The AD is
created PAUSED, and so is the AD GROUP — as on every channel since #535, which found a live
Display ad group reading back ENABLED under its PAUSED campaign. The PAUSED ad was already
enough to keep a new campaign dark; the PAUSED ad group is an additional safeguard, so serving
outside this service takes enabling every level, as on Search. The activation path is `GoogleAdsDispatcher.ToggleStatus`, whose cascade enables every recorded ad
group and ad BEFORE the campaign (see "Status toggling (GA-3c)"). Both ids are reported even when the
ad create fails, under the partial-result contract.

**Video has its own adoption slot.** `googleAdsVariantForChannelType` maps `VIDEO` to
`video`, so adopting an upstream Video campaign fills the Video slot rather than the
default one — the mis-filing that would otherwise leave the real slot open and let the
next dispatch create a second paid campaign for the same brief.


## Display campaign creation (LFXV2-2665)

`display.go` and `display_creative.go` add the fifth channel, and the shell is defined as
much by what it does NOT carry as by what it does: `advertisingChannelType: DISPLAY` with
**no** `advertisingChannelSubType` at all. That is the deliberate contrast with Video,
which pins `VIDEO_ACTION`, and the wiring test asserts the ABSENCE — a cascade copied from
the Video shell would send a sub-type Google reads as a different product. The campaign
bids `maximizeConversions` by default. The ad group is typed `DISPLAY_STANDARD`
(`adGroupTypeDisplayStandard`) and is created PAUSED, as every channel's ad group is (#535);
the AD is created PAUSED and the campaign is PAUSED, so nothing serves until the activate
cascade enables all three, children first.

**Display is the ONLY non-Search channel that sends `networkSettings`, and the obvious
inference is the wrong one.** Exactly two of the five channels carry the field: SEARCH with
`targetGoogleSearch: true`, and DISPLAY with `targetContentNetwork: true` — the Google
Display Network *is* the content network. Demand Gen, Performance Max and Video all REJECT
it outright, because their network is implied by the channel and has no knobs, and each of
those three has a test asserting the field is ABSENT from its campaign create. So "Display
is not Search, therefore omit it like the other three" reads as the consistent choice and
is a shipping defect: an omitted `networkSettings` is not a benign default. The flags are
proto3 bools, so absent resolves to a campaign targeting NO network, which Google rejects
with `CampaignError.CAMPAIGN_MUST_TARGET_AT_LEAST_ONE_NETWORK` — AFTER the budget mutate
has committed. That is a stranded billable budget, exactly the orphan this cascade's
ordering exists to prevent, and it never reconciles itself: a retry composes the same
budget name and dies at `DUPLICATE_NAME`. `targetGoogleSearch` and `targetSearchNetwork`
stay explicitly false, because a Display campaign has no business opting itself into Search
inventory. `TestCreateDisplayCampaign_HappyPath` asserts all three flags by name rather
than the field's mere presence, so a later "simplify" that flips one fails locally instead
of at Google.

**`longHeadline` is a SCALAR, and it is the one place this channel's shape departs from
its siblings.** A responsive display ad takes exactly one long headline, not a list, so
`DisplayCreative.LongHeadline` is a `string` where Performance Max and Video both carry
`[]string`. A mapper copied from either compiles, and either drops the field or keeps only
its first element — which is why both the dispatch mapper test and the wiring fixture spell
it out as a string rather than reusing a sibling's helper.

**Images are fetched, so the preflight is not pure — but the fetch still precedes the
budget.** `fetchDisplayGroupImages` runs over `displayImageSlots` — once per ad group, in one
walk (#475) — through the same hardened
transport Demand Gen and Performance Max use (https only, no redirects, public-IP dial
guard, 5 MiB per image and 64 MiB across the creative, decoder-set format allowlist,
geometry checked against the decoded image within Google's documented ±1%), and it runs
BEFORE the first budget mutate, so a refused image strands nothing. An entry carrying
`ResolvedImageRefPrefix` is read from `CampaignInput.ResolvedImages` instead of fetched,
so the first three of those — https, no redirects and the dial guard — do not apply to
it; the rest are properties of the bytes and run on both, through the shared
`validateImageBytes` and the same running creative total. The four slots are
marketing 1.91:1 ≥600x314, square marketing 1:1 ≥300x300, logo 4:1 ≥512x128 and square
logo 1:1 ≥128x128; at most 15 marketing images COMBINED across the two marketing arrays
and at most 5 logos COMBINED across the two logo arrays — v23 states "Combined with
`square_logo_images`, the maximum is 5" and no per-array limit. A marketing image **and** a
square marketing image are EACH required — "At least one `marketing_image` is required"
and "At least one square `marketing_image` is required" — as on Performance Max and unlike
Demand Gen's reciprocal pair. Both logo arrays are optional. Until #437 Display copied
Demand Gen's reciprocal reading and a per-array logo cap, so a one-shape or 3+3-logo
creative passed preflight and was refused at `adGroupAds:mutate`, after the budget, the
campaign and the ad group existed.

Text counts are Display's own: 1–5 headlines (≤30 weighted), 1–5 descriptions (≤90), a
REQUIRED long headline (≤90) and a REQUIRED business name (≤25). `callToActionText` is
optional and, when set, must name one of `displayCallToActions` (#575); see "Call-to-action
text" below. Over-long copy is REFUSED, not truncated.

**Call-to-action text (#575).** `callToActionText` on a responsive display ad and on a Demand
Gen image (multi-asset) ad is free text in the API, but Google accepts only a fixed, unpublished
set of phrases and refuses anything else at `adGroupAds:mutate` with
`INVALID_CALL_TO_ACTION_TEXT`, after the budget, campaign, ad group and images exist ("Register"
left a half-built paused campaign on 2026-11-07). `displayCallToActions` and
`demandGenCallToActions` (`call_to_action.go`) are exactly what a validateOnly probe on
2026-11-13 (v23, account 8666746580) accepted, and they differ: Display alone takes Install,
Order now, Try now, Read more and Explore; Demand Gen alone takes Donate now. Both refuse
Register, Get started, Watch now, Buy tickets, Join now and the enum spellings.
`resolveCallToActionText` matches the caller's text ignoring case and runs of spaces and sends
the PROBED spelling, because Google's own matching is irregular ("learn more" refused on both,
"LEARN MORE" accepted on Display only). An unaccepted value fails the pure preflight; blank
sends none. This replaces the earlier 30-rune bound on both ad types.

**Targeting is the un-narrowed set, as on Video.** Campaign-level geo INCLUDING
proximity, and all five campaign-criteria kinds. Conversion actions are ACCEPTED and become
a campaign-level goal after the create, as on every channel (#436). Keywords, campaign-level
negative keywords, a CPC bid and extension assets are all REFUSED by the pre-existing
`!= campaignKindSearch` fences, which Display inherits correctly. Audience segments are the
exception since #462, below. Search's ad-group list, `AdGroups`, is refused too, by a Display
arm that names Display's own list, `DisplayAdGroups` (#475, below).

**Audiences and placement exclusions (#462) are Display's own targeting, and the audiences are
attached as TARGETING where Search's observe.** `display_targeting.go` adds four segment lists
— `AudienceSegments` (user lists), `CustomAudiences`, `CustomAffinities` (`customInterests`
resources) and `UserInterests` — and `ExcludedPlacements`. Every list is EXISTING resource
names; this client creates no audience. What Google accepts was established by `validateOnly`
probes on 2026-11-03 and nothing beyond them is claimed: a `DISPLAY_STANDARD` ad group took
`userList`, `customAudience`, `customAffinity` and `userInterest` criteria alone and together;
it REFUSED an `audience` criterion with
`AUDIENCE_NOT_ALLOWED_TO_ATTACH_WHEN_AUDIENCE_GROUPED_SET_TO_FALSE`, because Display is not
audience-grouped and takes segments directly; a negative `placement` criterion naming a bare
domain was accepted at the campaign and the ad group level; and an ad group created with
`targetingSetting` AGE_RANGE, GENDER, PARENTAL_STATUS and INCOME_RANGE `bidOnly: true` plus
AUDIENCE `bidOnly: false`, together with the four criteria, was accepted.

- **Preflight.** `validateDisplayTargeting` refuses the three new lists and the placements on
  every other channel, by field name, offering a Display campaign. On Display,
  `validateDisplayAudienceList` holds each entry to exactly
  `customers/{customerId}/{collection}/{id}` with numeric ids and the customer equal to THIS
  client's account — the account check `validateAudienceSegments` does not make. Another
  customer's list is not expected to be accepted (not probed); any refusal would come at the
  criteria mutate, after the ad group exists. The connected Google Ads account is the boundary
  the check enforces; it is shared by every foundation, so create-campaigns also requires
  `global_marketing_ops` on the project for every gated list, and for Search
  `audienceSegments` (`service.GoogleAdsMarketingOpsInputs`). The dispatch
  adapter refuses Display user lists,
  custom audiences and custom affinities — and since #475 the user-list exclusions and every
  `DisplayAdGroups` entry's lists but user interests — unless
  `GOOGLE_ADS_DISPLAY_AUDIENCES_ENABLED` is exactly `"true"`, and the chart sets it to
  `"false"` (a per-deployment opt-in); user interests (Google's own categories) and
  placements (public domains) are not gated. A well-formed name of the wrong kind
  is refused with the field it belongs in, and an Audience resource with Display's reason.
  Display's `AudienceSegments` are judged here, not by the Search validator:
  `preflightCampaignKind` clears them from the Search inputs on Display, so the off-Search
  audience fence sees an empty list there by construction. Placements must be bare domains — a
  scheme, path, query, fragment, port, credentials, wildcard, trailing dot, non-ASCII name or
  IPv4 literal is refused rather than rewritten, and the scheme and path refusals render the
  entry through `redactURLForError` so a query or credentials never reach the error text. ASCII
  is checked on the entry as sent, before lower-casing, because `strings.ToLower` folds some
  non-ASCII runes to ASCII (KELVIN SIGN U+212A to `k`). The only change is lower-casing;
  `www.example.com` and `example.com` are both sent as written and neither is folded into the
  other (whether Google's exclusion of one covers the other is Google's rule, not checked here).
  Caps: 20 per segment list (Search's `maxAudienceSegments`), 500 placements (a broker cap, not
  Google's).
- **Targeting, not observation.** When any audience list is supplied, the ad group is created
  with `targetingSetting.targetRestrictions` = AGE_RANGE, GENDER, PARENTAL_STATUS and
  INCOME_RANGE `bidOnly: true`, then AUDIENCE `bidOnly: false`
  (`displayAdGroupTargetingSetting`; never a demographic dimension bidOnly false, which Google refuses). The AUDIENCE entry is the setting the human-built
  reference campaign carries explicitly; Search's ad group sends `bidOnly: true` to observe
  instead. It is sent, not left to a default, because a read of LFX-created Display ad groups
  (no setting sent) found exactly those four demographic entries, `bidOnly: true`, and no
  AUDIENCE restriction, so the default is not established. The four are restated unchanged so
  the create keeps Google's demographic default rather than relying on how Google merges a
  partial list. With no audience input (demographic targeting, #499, does not change it) the
  ad-group payload is byte-identical to the pre-#462 one. `optimizedTargetingEnabled` is sent
  only as `true`, when `DisplayOptimizedTargeting` asks for it (#830); left out, a read-back of
  three LFX Display ad groups showed optimized targeting off. An explicit `false` on every
  create waits on a validateOnly probe of that shape.
- **Demographic exclusions (#829).** On Display, `ExcludedAgeRanges`/`ExcludedGenders` are
  moved from the campaign criteria to every ad group's demographic exclusions by
  `displayAdGroupDemographicExclusions` (after `validateDisplayDemographics`, so a targeted
  dimension's complement never repeats an excluded value), and go out as negative `ageRange` /
  `gender` adGroupCriteria in the same mutate as the income and parental-status exclusions.
  Search and Video keep them as campaign criteria.
- **Cascade.** After the ad group (every criteria step runs before the ad, the only step that
  makes the campaign servable, so a failure leaves a paused campaign with no ad): #473's
  income and parental-status exclusions in their own `adGroupCriteria:mutate` when asked for,
  then one atomic `adGroupCriteria:mutate` of the segments (user lists, custom audiences, custom affinities,
  user interests, each ENABLED), then one atomic `campaignCriteria:mutate` of negative
  placements (`negative` sent explicitly, no `omitempty`), then the image assets and the ad.
  Each step is skipped when its lists are empty, records its ids (`AudienceCriteriaIDs`,
  `ExcludedPlacementCriteriaIDs`) and adds a step line; a failure returns the partial result, a
  definite 4xx as failed and an ambiguous outcome, a short 2xx or a resource name for another
  ad group, campaign or account as UNCONFIRMED. The closing step's no-geo remedy now says "add
  geo targeting", since a campaign without geo may carry audiences.

**Several ad groups and audience exclusions (#475).** `display_adgroups.go`. Two
`DISPLAY_STANDARD` ad groups under one Display campaign, each with its own audience criteria,
were accepted by a `validateOnly` probe on 2026-11-03, and so were a negative user list on a
Display ad group (`{adGroup, userList:{userList}, negative:true}`) and on the campaign
(`{campaign, userList:{userList}, negative:true}`). Nothing beyond those is claimed.

- **Inputs.** `CampaignInput.DisplayAdGroups` (at most `maxDisplayAdGroups` = 5, a service
  bound) names groups, each with a `Name`, a REQUIRED `Creative` under `DisplayCreative`'s
  rules, the four audience lists under #462's rules, and `ExcludedAudienceSegments` for that
  group alone. `CampaignInput.ExcludedAudienceSegments` excludes user lists from the whole
  campaign. Both are DISPLAY ONLY and refused elsewhere by name, except that a Search campaign
  takes the campaign-level list too (#762, see "Campaign-level user-list exclusions on Search"). Only USER LISTS can be
  excluded — the probed exclusion — so `validateDisplayExcludedUserLists` refuses another
  segment kind with its own reason before `validateDisplayAudienceList` applies the shape and
  account rules; the same deployment gate applies. That validator also refuses an id not in
  canonical form (`userLists/011`), which would otherwise pass its de-dupe and
  `refuseExcludedOverlap` as a second list beside `userLists/11`; Search's
  `validateAudienceSegments` refuses the same for both of its ids. `DisplayAdGroups` off Display
  is refused with a hint naming that channel's own shape (`adGroupShapeHint`, which the
  `DemandGenAdGroups` refusal shares since #480, so `DemandGenAdGroups` on Display names
  `DisplayAdGroups` rather than Search's `AdGroups`).
- **Preflight.** `validateDisplayAdGroups` runs last in `preflightCampaignKind`. Without the
  list it returns ONE group built from the campaign-level creative and audience lists, named
  `displayAdGroupName`, which keeps that path byte-identical. With it: the campaign-level
  `DisplayCreative` and five audience lists (`CombinedAudiences` since #972) must be empty; each group is named
  `"<event> - Display Network | <label>"` (the label alone on a convention-named campaign,
  #766), held to 255 characters (`namedAdGroupNameTooLong`,
  which the Search and Demand Gen lists share, names the group and says to shorten `EventName`
  or the label) and unique under `adGroupNameKey` — `textfold.Key`, the `strings.EqualFold`
  relation, also shared with Search and Demand Gen, so `ſ`/`s` and final sigma `ς`/`Σ` collide
  where `strings.ToLower` kept them apart;
  each list and creative is validated with the group named in the error. `refuseExcludedOverlap`
  refuses a user list a group both targets and excludes, one the campaign excludes while a group
  (or the single group's `AudienceSegments`) targets it, and one excluded at both levels.
- **Cascade.** `fetchDisplayGroupImages` fetches every group's images in ONE `fetchSlotImages`
  walk before the budget, so the wall-clock budget and the 64 MiB total span the campaign, and
  re-indexes each image to its own creative's slot. After the campaign criteria, per group: the
  ad group (with `displayAdGroupTargetingSetting` only when THAT group has audiences), #473's
  income and parental-status exclusions (the campaign's `ExcludedIncomeRanges` /
  `ExcludedParentalStatuses`, applied to every group since #480's rebase onto #478), its
  audience criteria, then its exclusions as one atomic `adGroupCriteria:mutate` of negative
  user lists (`createAdGroupAudienceExclusions`). Every group's ad is built from the one
  tagged final URL, so each carries #479's `utm_medium=display`. Then the campaign-level placement exclusions,
  then the campaign-level user-list exclusions as one atomic `campaignCriteria:mutate`
  (`createCampaignAudienceExclusions`), then per group the image assets and ad — a second pass,
  so every criteria step still runs before any ad. Why a second pass: the ad is the only step
  that makes the campaign servable, so the campaign-level exclusions must land before any ad —
  creating each group's ad with its group would leave group 1 servable with no exclusions
  applied if a later criteria step failed. A group with exclusions but no audiences sends no
  targetingSetting — not probed; the setting governs positive criteria only. `negative` is
  sent explicitly and no status is sent on either exclusion payload. The context is checked
  between groups in both passes.
- **Result.** With the list, `AdGroups` holds one entry per group, appended BEFORE its mutate
  (`ID`, `AdIDs`, `DemographicCriteriaIDs`, `AudienceCriteriaIDs`,
  `ExcludedAudienceCriteriaIDs`, `CreativeAssetIDs`), and the scalar ad group, ad,
  demographic, audience and creative fields are the FIRST group's; without it
  `AdGroups` stays empty, as before. `ExcludedAudienceCriteriaIDs` on the result holds the
  campaign-level exclusions. Group step lines end ` [ad group "<name>"]`. Every failure after
  the campaign returns the partial result; a definite 4xx is failed and an ambiguous outcome, a
  short 2xx or a resource name for another ad group, campaign or account is UNCONFIRMED. A group
  whose ad group create failed is listed with no id; a failure in the ad pass leaves that group
  and every later one listed with its id and no `AdIDs`, and with more than one group the error
  names the later groups created with no ad. The
  dispatcher's status toggle already reads `AdGroups[].AdIDs`, so it cascades over every group.

**Display content targeting (C25, #1088).** `display_content_targeting.go` adds
`DisplayPlacements` (bare domains, the `validateExcludedPlacements` rules through the shared
`validatePlacementDomains`), `DisplayTopics` (`topicConstants/{id}`) and `DisplayKeywords` (Search
keyword text rules, sent BROAD) as positive criteria on the single Display ad group, in one
`adGroupCriteria:mutate` after the audiences (`createDisplayContentCriteria`, ids in
`ContentCriteriaIDs`). `displayAdGroupTargetingSetting` now takes the group's plan and adds
PLACEMENT / TOPIC / KEYWORD bidOnly false for each kind present. Refused off Display, beside
`DisplayAdGroups`, and unless `CampaignInput.DisplayContentTargeting`
(GOOGLE_ADS_DISPLAY_CONTENT_TARGETING_ENABLED) is set. The Display resume reads and matches the
three kinds. Not probed; the probe is listed on #1088.

**Named gaps, each a client limitation rather than Google's rule — and said so in place.**
Google accepts MANUAL CPC on Display; this client refused it while the Display ad-group
payload carried no bid field. C9 (#1006) adds `cpcBidMicros` to `displayAdGroupCreate` and
admits `manual-cpc` (`displayBiddingStrategiesWithManualCPC`) only while
`CampaignInput.DisplayManualCPC` (GOOGLE_ADS_DISPLAY_MANUAL_CPC_ENABLED) is set: the bid is
`CPCBid`, or `DisplayAdGroup.CPCBid` per group, and `preflightCampaignKind` refuses any Display
group left without one; a bid under an automated strategy is still refused. The live bid
strategy change keeps `displayBiddingStrategies`, without manual CPC. The five automated
strategies it does accept were live-verified by a validateOnly probe on 2026-11-11 (#578),
and, with the flag off, the refusal message names manual CPC as this client's limitation. `CONNECTED_TV` is the second: Google supports TV screens on Display and Video
campaigns, so the `deviceTypes` omission that merely restated an upstream rule while Search
was the only kind reaching that map became this client's own limitation the moment Video
and Display started reaching it (Demand Gen takes CONNECTED_TV since #474, on its own
probe). It stays closed because the documentation
does not settle whether a CONNECTED_TV campaign criterion carries a BID MODIFIER, this
client cannot send one without, and a wrong guess lands at the `campaignCriteria:mutate`
AFTER the budget and campaign are committed — the orphan the preflight exists to prevent —
with the only reachable account a production one where a `validateOnly` mutate is still a
POST. The comment names the closing procedure rather than leaving the next reader to
rediscover it. `youtubeVideos` on a responsive display ad and the `pricePrefix`/`promoText`
fields are not sent at all.

**Display's ad group is named `"<event> - Display Network"`, not `"<event> - Display"`.**
Demand Gen composed `"<event> - Display"` off the same `EventName` until #781, from when it
*was* the Display channel, so with both under one brief the two names would have been equal
byte for byte and indistinguishable in Google Ads reports. Display, the newer channel, took
the longer suffix. Since #781 Demand Gen's default is `"<event> - Demand Gen"`, through
`sanitizeNamePart` like the other channels (closing the control-character stranding at
`adGroups:mutate` it used to leave open), and `demandGenAdGroupName` still exists so the
Display collision test asserts against the real composition instead of a literal that goes
stale silently. Nothing looks a Demand Gen ad group up by name: groups are created only
inside the campaign the same request created, and the stored result and launch toggle
address them by id, so campaigns created before #781 keep their names.

**The single Demand Gen ad group can be named (#781).** `CampaignInput.DemandGenAdGroupName`
(dispatch `googleAdsConfig.demandGenAdGroupName`, no deployment flag) names the one group the
campaign-level creative and Audience describe, as a named group's label is composed: the
label alone on a convention-named campaign, `<event> - Demand Gen | <name>` otherwise. Self-serve
sends its Targeting choice (Prospecting, Retargeting), as LF Ads asked. `demandGenSingleGroupName`
refuses it before the budget off Demand Gen, beside `DemandGenAdGroups`, when blank, or over
255 characters; the single ad's name is built on the resolved group name.

**The single Display ad group can be named, and its default is length-checked (#810,
#809).** `CampaignInput.DisplayAdGroupName` (dispatch `googleAdsConfig.displayAdGroupName`, no
deployment flag) names the one Display group the campaign-level creative and audience lists
describe, composed as `DemandGenAdGroupName` is: the label alone on a convention-named
campaign, `<event> - Display Network | <name>` otherwise. `displaySingleGroupName` refuses it
before the budget off Display, beside `DisplayAdGroups`, when blank, or over 255 characters.
With no name the default `<event> - Display Network` is held to 255 characters too when a
Display campaign will create it: on a convention-named campaign (#697) the campaign name
comes from `NameBase`, so the campaign-name check never saw a long `EventName`, and the group
failed at `adGroups:mutate` after the budget and campaign existed.

**Derived names are sanitized; caller-supplied names are refused.** Performance Max is the
only path taking an operator's own `AssetGroupName`, and `sanitizeNamePart` would hand back
a different name than they typed — it also maps `|` to a space and collapses whitespace
runs, neither of which Google rejects in an asset group name. That branch therefore refuses
exactly NUL, LF and CR (the three runes `returnedCampaignName` names) and passes TAB, `|`
and format characters through unchanged. Widening it to `unicode.IsControl` or to
`sanitizeNamePart`'s rule would be over-refusal — a create upstream accepts, stopped here.

**Display has its own adoption slot**, keyed on `advertising_channel_type` alone like every
other: ANY `DISPLAY` campaign fills the `display` slot. One slot per channel TYPE is the
model, not a Display-specific gap.

**Editorial policy is checked before the budget mutate (#833).** Google reads responsive
display ad copy against its editorial policy at `adGroupAds:mutate`, the LAST mutate of the
Display cascade, so a policy refusal there left a campaign with an ad group and no ad, and
`refuseIfCampaignExists` blocked the retry. `validateDisplayCreative` now runs every text
field through `DisplayCopyPolicyViolation` (`display_copy_policy.go`), an exported pure
function self-serve mirrors row for row against its table test. It refuses only what Google's
policy pages document: emoji — Unicode's default-emoji-presentation symbols, the pictograph
planes, and a symbol-block or other Emoji=Yes base (↗, ℹ, ‼ …) followed by U+FE0F, but not a
text symbol such as ✓, ★ or ♯ on its own, nor ©/®/™ with a stray selector — and half-width katakana (every field); an exclamation mark in a
headline or the long headline (descriptions may carry one); bullet glyphs and
asterisk-wrapped words; the same punctuation or symbol twice in a row, or two or four-plus
periods (`...` is an ellipsis); letters separated by periods (`F.L.O.W.E.R.S`); and gimmicky
capitals — an all-capitals word of six letters or more that is not a listed name (AGNTCY,
CAMARA, CHAOSS, ELISA, FINOS, NVIDIA, OPNFV, SPIFFE, SPIRE; a missing name is a false refusal, so add it with a pass row), a whole
line in capitals (three or more words, 15+ capitals, at least one word of five letters;
listed names, caseless scripts and any token carrying a digit — a coupon code such as
"SUMMER26" — are not counted), or alternating case. The business name gets only the character rule,
because Google lets brand names keep their own punctuation and capitals. Each rule cites its
Google page in the file comment; the headline exclamation rule is the one the current
consolidated pages do not restate, so it is the first a validateOnly probe should confirm.

**A policy refusal at the ad mutate names the field and topic (#833).** `doRequest` parses
`policyFindingError` POLICY_FINDING (`policyFindingDetails.policyTopicEntries[].topic`) and
`policyViolationError` POLICY_ERROR (`policyViolationDetails.key.policyName`,
`externalPolicyName`) out of the full error body into `apiError.PolicyFindings`
(`policy_finding.go`), labelling the asset from its field path — `headlines[1]` is
"headline 2". Only field names, indexes and identifier-shaped topics are kept; Google's
`trigger` / `violatingText` echo of the copy never is. `apiError.UpstreamReason` renders them
("Google Ads policy refused headline 2 [TOPIC]"), `createDisplayAd`'s error carries the same
phrase, and `service.DispatchFailureMessage` appends the reason to the
`campaign_created_setup_incomplete` sentence. With several `displayAdGroups` the refused
group is named by position (`adGroupPolicyError`: "ad group 2 of 3: ..."), never by its
caller-written name. `UpstreamReason` is client-wide, so a policy
refusal on any Google Ads channel is named the same way; `policyReason` stops before
`domain.UpstreamReason`'s 600-character shape and counts the rest ("; and N more"). A retry that adds the ad to the existing ad
group instead of leaving the slot stuck is the resume below (#839).

**A stuck create can be resumed (`display_resume.go`, #839).** With
`CampaignInput.DisplayResume` (the dispatcher sets it from `GOOGLE_ADS_DISPLAY_RESUME_ENABLED`,
off by default), a Display create whose `refuseIfCampaignExists` found this brief and slot's
own campaign (`campaignExistsBeforeCreateError`) does not stop there. Read-only GAQL then has to
prove the state a refused ad mutate leaves: a fresh `GetCampaignSettings` says the campaign has
the found name, is `PAUSED`, is `DISPLAY` and is still on the budget the check reported, at this brief's daily
amount on a non-shared `DAILY` budget, with this input's flight dates (an omitted start is not
compared) and positive geo target type, and the found name is the one this create composed (the
ad's `utm_term` carries it); its
live ad groups are exactly the ones the input names, one for one by name with no id read twice, each
`DISPLAY_STANDARD`, with this input's optimized-targeting choice and, on a group with audiences,
the targeting setting that makes them restrict delivery (`AUDIENCE` not bid-only); every group
with a creative has no ad or exactly one `RESPONSIVE_DISPLAY_AD` with this input's landing page
(and no other mobile one) and text (a `DisplayAdGroups` ad pass that stopped at group k), a group without a creative has
none, and at least one ad is missing; and the campaign's and every ad group's live criteria are
all `ENABLED` and match, by type, sign and value, what this input's plan creates
(`displayResumeCampaignCriteria`, `displayResumeAdGroupCriteria`): location, proximity point and
radius, language, schedule and device with their bid adjustments (at float32
precision, as Google stores them), demographic bracket, list,
audience, interest and placement. Bidding and the conversion goal are not compared;
a warning says the bidding and goals were left as the first attempt set them. The resume tests
build the stuck account from the operations a full create sends, not from those builders. Every criteria step runs
before the first ad as one atomic mutate, so a full match is what shows the earlier attempt
reached the ad pass rather than stopping at, say, its audience exclusions. Any mismatch, or a
read that fails, returns the `campaign_name_taken` refusal unchanged, nothing written, plus one
`Resume not attempted: <why>` step. Otherwise the images the create already fetched again are
uploaded and the ad is added to each existing group missing one (`createDisplayAd`, the ad
pass's own call). The result records the campaign, ad group, ad and asset ids, the campaign's
geo criterion ids with `PositiveGeoCriterionIDs` (the activation gate's record, #812), its
other campaign criteria and each group's audience criteria (not the demographic ones, whose
exclusion and targeting halves cannot be told apart from the read), and a
warning naming the added ads, which the job result carries. From the first write the create's
contract holds: the partial carries the campaign id, so a refusal or an UNCONFIRMED ad keeps
the claim as `campaign_created_setup_incomplete`. The GAQL shapes are unprobed, so a shape
Google answers differently fails a check and falls back to the refusal. A create reaches this
only while it holds the slot's claim at the same slot version. Since #898 a plain retry does:
the orchestrator reclaims the failed create's `pending` row once its job has finished (see the
service package), so the retry keeps the slot version and identity label. `abandon-campaign`
(#774) still numbers a later create past the version, which then does not reach the resume.
Once every check has passed and before the first write, `reserveDisplayResume` calls
`CampaignInput.ReserveCampaignID` (the orchestrator's `model.DispatchCampaignReservation`, set by
the dispatcher only with the flag on) with the found campaign id: a campaign another brief has
adopted, one other than the campaign a reclaimed row holds, a missing reservation or a failed
one all return the refusal with a `Resume not attempted` step and nothing sent. On a reclaimed
retry `CampaignInput.DisplayResumeOnly` holds the row's campaign id: a found campaign with another
id is refused the same way, and finding no campaign of the name returns `(nil, err)` before the
budget step, so a reclaimed retry never creates a campaign.

**Demand Gen channel controls ride on every ad group (`demandgen_channels.go`, G14, #965).**
`CampaignInput.DemandGenChannels` (the dispatcher's `googleAdsConfig.demandGenChannels` behind
`GOOGLE_ADS_DEMAND_GEN_CHANNELS_ENABLED`) is checked by `validateDemandGenChannels` in the shared
preflight, after the Demand Gen ad groups: refused off Demand Gen, empty, with a value other than
the six v23 `DemandGenSelectedChannels` booleans (`YOUTUBE_IN_STREAM`, `YOUTUBE_IN_FEED`,
`YOUTUBE_SHORTS`, `DISCOVER`, `GMAIL`, `DISPLAY`; Maps came after v23) or a repeated one, and when
it selects only `YOUTUBE_IN_STREAM` while any group holds an image ad, since Demand Gen image ads
have no in-stream format. Accepted, `demandGenAdGroupCreate.DemandGenAdGroupSettings` carries
`{channelControls: {selectedChannels: {...all six booleans}}}` on every group and a
`Demand Gen channels:` step follows each ad group step; without the list the field is omitted and
the ad group create is the one sent before, which Google serves on all channels.

**A frequency cap rides on the Display campaign (`frequency_cap.go`, G13, #918).**
`CampaignInput.FrequencyCap` (`{Impressions, TimeUnit}`, the dispatcher's
`googleAdsConfig.frequencyCap` behind `GOOGLE_ADS_FREQUENCY_CAP_ENABLED`) is checked by
`validateFrequencyCap` in the shared preflight: refused on every channel but Display, with
`Impressions` outside 1..1000 (Google documents only an int32; the ceiling is this service's) or a
`TimeUnit` other than `day`, `week` or `month`. Accepted, `displayCampaignCreate.FrequencyCaps`
carries one `{key: {level: CAMPAIGN, eventType: IMPRESSION, timeUnit: DAY|WEEK|MONTH,
timeLength: 1}, cap}` entry and a `Frequency cap:` step follows the campaign step; with no cap the
field is omitted and the payload is the one sent before. Demand Gen is refused, not sent: Google's
Campaign reference names no channels for `frequency_caps`, its Demand Gen guides do not mention it,
and its help center describes frequency capping for Display and Video only, so it waits on a
validateOnly probe. With a cap, the Display resume (#839) also reads `campaign.frequency_caps` and
refuses unless they equal the brief's (it writes no campaign field, so it would otherwise finish
an uncapped campaign); without one it reads nothing more.

**Demand Gen takes the same cap behind a flag (C16, #1106).** While
`CampaignInput.DemandGenFrequencyCap` is set, `validateFrequencyCap` accepts a Demand Gen cap under
the same range and unit rules. `demandGenCampaignCreate.FrequencyCaps` then carries the same entry,
and the same `Frequency cap:` step follows the campaign step. While it is not set, Demand Gen
refuses the cap naming `GOOGLE_ADS_DEMAND_GEN_FREQUENCY_CAP_ENABLED`. Google's documentation still
does not place `frequency_caps` on Demand Gen, so the flag stays off until the validateOnly probe on
#1106 accepts it. Demand Gen has no resume, so nothing else reads the cap.

**IP and app category exclusions are campaign criteria (`ip_app_exclusions.go`, C14, #1100).**
`CampaignInput.ExcludedIPAddresses` become negative `ipBlock` creates on Search, Display and
Performance Max (an address or a CIDR range in canonical form, host bits refused, at most 500),
and `ExcludedMobileAppCategories` negative `mobileAppCategory` creates on Display, all in the Step
4 `campaignCriteria:mutate`. Other channels are refused by name. The Display resume reads and
matches both types. Not yet probed; the probes are on #1100.

**Content label exclusions are campaign criteria (`content_labels.go`, G15, #966).**
`CampaignInput.ExcludedContentLabels` (the dispatcher's `googleAdsConfig.excludedContentLabels`
behind `GOOGLE_ADS_CONTENT_SUITABILITY_ENABLED`) is resolved by `validateContentLabelExclusions`
inside `validateCriteriaPlan`: refused on every channel but Display and Demand Gen, and for any
name outside `contentLabelTypes` (Google's ContentLabelTypeEnum at v23 minus UNSPECIFIED, UNKNOWN
and the BRAND_SUITABILITY_* values, which wait on a validateOnly probe). Accepted, each label is a
`{negative: true, contentLabel: {type}}` create in the same `campaignCriteria:mutate` as the
schedules and devices (`createCampaignTargetingCriteria`), on both channels, and the step names
"N content label exclusion(s)". Performance Max is refused because Google's Performance Max
criteria guide does not list content labels; Video because Google's help center says new Video
campaigns take content exclusions at the account level only. The Display resume (#839) reads
`campaign_criterion.content_label.type` and counts the labels like any other campaign criterion.
No live create has sent one yet: the flag stays off until a paused create has.

**Combined audiences on Display (`display_targeting.go`, #972).** `CampaignInput.CombinedAudiences`
and `DisplayAdGroup.CombinedAudiences` (the dispatcher's `combinedAudiences` behind
`GOOGLE_ADS_COMBINED_AUDIENCES_ENABLED`) are a fifth Display segment list: checked by
`validateDisplayAudienceList` with the `combinedAudiences` collection (shape, this account, canonical
id, at most 20, deduped), refused off Display, and sent as `{combinedAudience: {combinedAudience}}`
creates after the user interests in the same `createDisplayAudienceCriteria` mutate. Google's
AdGroupCriterion has a `combined_audience` (CombinedAudienceInfo) arm, and Google's criteria guide
lists combined audiences at the campaign and ad group levels; no validateOnly probe has sent one, so
the flag stays off until a paused create has. The Display resume (#839) reads
`ad_group_criterion.combined_audience.combined_audience` and counts them as `COMBINED_AUDIENCE`.

**A campaign total budget at create (`total_budget.go`, G16, #956).** `CampaignInput.LifetimeBudget`
(the dispatcher's `googleAdsConfig.lifetimeBudget` behind `GOOGLE_ADS_TOTAL_BUDGET_ENABLED`) makes
`Budget` the total for the flight. `validateTotalBudget` in the shared preflight refuses it on
Display and Video (Google offers total budgets on Search, Performance Max, Demand Gen, Shopping and
YouTube; this client's Video campaign is a Video action campaign), without both `StartDate` and
`EndDate` (Google's `END_DATE_TIME_REQUIRED_FOR_TOTAL_BUDGET` would land after the budget), and for
a flight outside 3..90 days, both days counted (365 on Demand Gen; Google's
`DURATION_TOO_LONG_FOR_TOTAL_BUDGET`). Accepted, the Search, Performance Max and Demand Gen
cascades send the budget through `campaignBudgetCreate.withTotal`: `period: CUSTOM_PERIOD` and
`totalAmountMicros` instead of `amountMicros`, still `explicitlyShared: false`, and the step
reads `… total for the flight`. A daily budget's body is unchanged (`amountMicros` is
`omitempty`, and a daily amount is always > 0). A total-budget create never adopts an existing
budget: its DUPLICATE_NAME arm goes through `reuseBudgetForCreate`, which refuses before any
lookup (the reuse path adopts only a DAILY budget and aligns its daily amount, so adopting one
would spend the whole-flight total every day). A 2xx that names no budget goes through
`budgetFromTotalCreateResponse`, which refuses instead of calling the unreadable-2xx recovery
(`budget_lookup.go`): that recovery accepts a DAILY budget at the amount passed in, the total here,
so a stale same-named daily budget at that amount would be attached. Either way a total-budget
orphan must be removed in Google Ads before a retry, as before #540's reuse existed. Pinned by
`TestCreateCampaign_TotalBudgetNeverReusesABudget`,
`TestCreateCampaign_TotalBudgetUnreadableCreateNeverRecovers` and the per-channel
`…_TotalBudgetOnTheBudget` wire tests (Search, Performance Max, Demand Gen). The account monitor
reads `campaign_budget.total_amount_micros` into `AccountCampaignRow.BudgetTotalUSD`
(`model.AccountCampaignMetrics.TotalBudget`), so `EvaluateGoogleMonitor` reports a total-budget
campaign's pacing as unknown and raises no placeholder-daily-budget item for its 0 daily amount
(`TestListAccountCampaigns_ReadsTotalBudget`, `TestEvaluateGoogleMonitor_TotalBudgetIsNotAPlaceholder`).

**Caller tracking rides on every campaign create (`tracking.go`, G34, #953).**
`CampaignInput.Tracking` (`{TrackingURLTemplate, FinalURLSuffix, CustomParameters}`, the
dispatcher's googleAdsConfig fields behind `GOOGLE_ADS_TRACKING_ENABLED`) is checked by
`validateURLTracking` in the shared preflight: a template must start with a final-URL tag
(`{lpurl}` and its variants) or https:// and contain one; a suffix is `key=value` pairs joined by
`&` with no leading `?`/`&` and no `#`; neither may hold whitespace, run past 2048 characters, or
set one of the utm_ keys `buildTaggedFinalURL` puts on every final URL (the automatic UTMs stay
and are never duplicated, the template checked across every `?`/`&` part after its base, each
parameter name percent-decoded first and refused when it holds a `{tag}` or a malformed escape,
in `checkTrackingKeys`: `utm%5Fsource` and `utm_{_k}` would both reach the landing page as an
LFX key). A template may not hold `{unescapedlpurl}` anywhere, nor a custom parameter value
(LFX final URLs already carry a utm_ query, so the unescaped insertion repeats every LFX key),
and an https:// template must name a redirect host (`hasEmptyHost`: `https://?url={lpurl}` and
`https:///r?…` are refused, a `{_host}` tag is not) and may not carry userinfo (`hasUserinfo`); a suffix may not hold a
final-URL tag or `{ignore}`, which Google rejects there only on the campaign mutate, after the
budget; the template, suffix and values must be valid UTF-8, since `json.Marshal` would rewrite a
bad byte to U+FFFD after the checks passed. At most 8 custom
parameters with unique alphanumeric keys of 1–16 characters (Google's limits), none of them
`utmcampaign` in any case (the account template fills utm_campaign from it, #828), and values of
1–200 bytes of UTF-8 (the Google Ads API's limit, so 100 `é` fit and 101 do not) without
whitespace, `&`, `=`, `?` or `#` (which would add query keys when substituted). A value whose
`{_key}` tag sits in an https:// template's authority also may not hold `@`, `/`, `\`, `{` or `}`
(`inAuthority`, #962): substituted, it would carry userinfo that `hasUserinfo` cannot see in the
unexpanded template, or end the host early. Pinned by `TestValidateURLTracking_*`, `TestCampaignCreate_TrackingOnEveryChannel`
and the "campaign tracking set" row of `TestCreateDisplayCampaign_ResumeRefusals`. Accepted, the
embedded `trackingFields` puts `trackingUrlTemplate`, `finalUrlSuffix` and `urlCustomParameters`
on all five channel payloads and a `Campaign tracking set:` step follows the campaign step; the
zero value omits all three. The Display resume (#839) refuses a brief with tracking set, since it
writes no campaign field.


## Click tracking: one owner per utm parameter, and utm_medium per channel (#476, #828)

The Google Ads account has an ACCOUNT-level tracking template that every campaign
inherits and that this service cannot change:
`{lpurl}?campaignid=…&utm_term={keyword}&utm_campaign={_utmcampaign}&utm_source=google&utm_medium=ppc&utm_id={campaignid}&hsa_…`.
Google appends its parameters after the final URL's query, so every `utm_*` key the final
URL carries comes first on a click, and HubSpot reads the first value of a repeated key.

`utm_campaign`: #476 (2026-11-03) made every channel's campaign create send
`urlCustomParameters: [{key: "utmcampaign", value: url.QueryEscape(<composed name>)}]`, so
the template's `utm_campaign={_utmcampaign}` was not empty. #736 (10 Dec) then put the
HubSpot token (else the event slug or name) on every final URL as `utm_campaign`, so each
click carried two different values. #828 removed the parameter and its plumbing (the
`urlCustomParameters` payload field on all five campaign creates, the preflight decision and
the over-250-characters omission step). The preflight refuses a blank event name, so every
final URL always carries a non-empty `utm_campaign`
(`TestBuildTaggedFinalURL_AlwaysCarriesUTMCampaign`); the template's key still appears, empty,
after it. The probe facts, should the parameter ever come back: a `url.QueryEscape`'d name was
accepted on Search, Demand Gen, Display and Performance Max (validateOnly, 2026-11-03, v23);
a raw name was refused with `ILLEGAL_CHARS`; the key `_utmcampaign` was refused; and a
251-character value was `TOO_LONG`.

`utm_source` / `utm_medium`: the final URL owns them. `utm_source` is `google` on both
sides; `utm_medium` is the channel's on the final URL and `ppc` in the template, and the
final URL's comes first, so HubSpot keeps the channel's. The only way to make each appear once
from code would be to drop them from the final URL, which would hand attribution to the
template's generic `ppc` and leave a click with no source or medium wherever the template does
not reach (a campaign-level template override, or a change to the account's). Removing the
three keys from the account template is an account change for the ads team.

`utmMediumFor` maps the kind to the `utm_medium` every tagged final URL carries:
the ad's, on Search each sitelink, promotion and price-offering destination, and on
Performance Max each sitelink destination (#461) — `validateAssetPlan` passes
`utmMediumFor(kind)` to the extension validators, so a Performance Max sitelink
carries `cpc`. Their `utm_campaign`, `utm_term` and `utm_content` are set by
`finalURLTags` (#736; see the ad's final URL above).

## Scope

GA-1 is the scaffold (auth + request layer + GAQL search); GA-2 is campaign
creation (`:mutate`); GA-3a is ad-copy generation and final-URL building
(`ad_copy.go`, this file's previous section); GA-3b is the ad-group/ad
creation cascade that consumes it; GA-3c is the dispatcher-level
status-toggle cascade over that ad group/ad; GA-4 is keyword/audience-segment
targeting on that same ad group; GA-5 is metrics reads (`metrics.go`, see
above); geo/location targeting (`geo.go`, LFXV2-3283) spans both channels and
attaches at a different level in each (see "Geo targeting" above). The orchestrator dispatcher (registering
`google-ads` so briefs dispatch upstream) is wired in
`internal/dispatch/googleads.go` (LFXV2-2636). Keyword actions
(pause/adjust an individual keyword post-creation) follow in later GA
slices.

## Dispatch adapter (internal/dispatch)

The `internal/dispatch` googleads adapter (see [internal/dispatch](internal-dispatch.md))
interprets an OAuth2 application (clientId/secret + refreshToken) PLUS a Google Ads API
developer token; AccountConfig comes from AccountID (the customer id) + an OPTIONAL
`login_customer_id` (the manager/MCC account, from the connection's ProviderConfig).
Budget (`googleAdsConfig.budget`) is in the ACCOUNT's currency (no FX). The client today
creates a PAUSED search-campaign shell (budget → campaign); its two-step hierarchy means a
PRE-attachment (budget-stage) orphan is reconciled by its deterministic
`CampaignBudgetName`, but once the campaign attaches a non-shared budget's name
synchronizes to the campaign name, so a campaign-stage partial reconciles the budget by
`CampaignBudgetID` instead (the partial carries both). Either way the dispatcher returns a
non-nil result (retaining the claim) on an ambiguous/duplicate-name create rather than
releasing on an empty id.

It implements PAUSE/ACTIVATE cascading — see "Status toggling (GA-3c)" above for the
cascade order and the ACTIVATE provisioning gate. Note the vocabulary: Google spells the
serving state **ENABLED**, not ACTIVE.

Microsoft Ads has a creation dispatcher; its status-TOGGLE capability lands separately.

## Account discovery

`Client.ListAccessibleCustomers` enumerates the ad accounts reachable with the credential,
returning `AccessibleCustomer{ResourceName, DescriptiveName}`. Two things make it unlike every
other call in this package.

**It runs with no `CustomerID`.** `doRequest` validates `c.account.CustomerID` as digits-only
before building any request, but this call is how a caller LEARNS a customer id — a connection
is authorized first and an account chosen afterwards, from this very list. So the
account-agnostic paths call `doRequestValidated`, which is `doRequest` with the id precondition
discharged by the caller. It exists only so those paths still share one copy of the URL
construction, header set, body bounding, retry gating, and `apiError`/`transportError`
classification; `validateLoginCustomerID` still runs, because the `login-customer-id` header is
still attached and still has to be well-formed. `gaqlSearchForCustomer` is the same idea for
searches: it takes an EXPLICIT customer id (validated there, since it is interpolated into the
resource path) rather than the client's configured one, and `gaqlSearch` is now a thin
delegation to it.

**A manager credential needs the hierarchy walked, and the flat list is not consulted at all.**
`customers:listAccessibleCustomers` returns the accounts the authenticated user can act on
DIRECTLY; a `login-customer-id` header does not make it enumerate that manager's children —
that is a property of the endpoint, not of the header. On an MCC connection the flat list is
therefore often just the manager itself, with every child ad account missing.

So `ListAccessibleCustomers` has two modes, they do not merge, and **each consults exactly one
data source**. That is not the same as one HTTP request: the manager mode's GAQL read pages
until `nextPageToken` is empty, and either mode retries a 429. What the invariant rules out is
a mode issuing a request whose response it will not read. The mode is decided from
`login_customer_id` before anything goes over the wire:

- **No `login_customer_id`.** The direct list IS the answer. Every account in it is one the
  credential addresses on its own behalf. A manager account can still be in there and cannot
  hold campaigns, but the response carries no `manager` flag, so there is nothing to recognise
  it by; a round-trip per row to find out would cost more than it saves on a list this short.
- **`login_customer_id` set.** `expandManagerHierarchy` returns immediately, and the flat endpoint
  is **never called**. The selectable set is exactly `listManagerClients`' output: a
  `customer_client` GAQL query scoped to the manager, requesting only `status = 'ENABLED'`
  clients and dropping rows where `customer_client.manager` is true.

Not calling it is the point, not an oversight. `listAccessibleCustomers` is UNSCOPED — the
header does not filter it — while every OTHER request this client makes carries that header, so
an account is addressable through this client only if it sits under the configured manager. An
account the user reaches directly but which belongs to a different hierarchy comes back in the
flat list and then fails `PERMISSION_DENIED` the moment anything is done with it. Merging it in
offers the caller a choice that cannot work, and the failure lands at first dispatch — long
after the connection was saved — where it reads as a credential problem rather than a
wrong-account one. Nothing addressable is lost by dropping it: an account under the manager is
in the expansion too.

The expansion is also the only source of `descriptive_name` — the flat endpoint returns resource
names alone — so accounts come back labelled in manager mode and unlabelled without one.

**That filter is the picker's, and only the picker's.** `listManagerClients` sends
`campaignCapableClientsQuery`; `ProbeAccountReach` sends `allClientsQuery`, the same projection
with no `WHERE`, and does its own `manager`/`status` reading on the rows. The two queries are
separate constants over one shared decoder (`queryCustomerClients`) rather than one query with a
flag, so neither caller can silently acquire the other's row set. Flat mode reads a DIFFERENT
resource entirely — `selfCustomerQuery`, `SELECT customer.id, customer.manager, customer.status
FROM customer`, scoped to the configured account — because there it is not a hierarchy walk at
all but a read of one account's own record, which is how the manager flag and status are
obtained where no manager exists to walk.

It reads `customer` rather than a narrowed `customer_client`, and that is the correction rather
than a naming choice. `customer_client` is documented as a link resource that exists for MANAGER
customers; asking for it under the ordinary direct account flat mode exists to serve rests on
behaviour the contract does not promise, and an empty result there is indistinguishable from an
account the credential cannot reach — so a perfectly good direct connection answers inconclusive
and tests amber. `customer` carries no such condition: it is the queried customer's own record,
defined for managers and non-managers alike, and it carries the same two properties under the
same names. Being a manager is still detected, because `customer.manager` is on the record
whether or not a hierarchy hangs beneath it. The query needs no `WHERE` and no interpolated id —
`FROM customer` is already scoped to the customer the search runs under — and it decodes through
its own `selfCustomerRow` rather than `customerClientRow`, because the two resources nest under
different JSON keys and a mismatched decode would yield a zero value that reads as a reached,
non-manager, not-enabled account: a confirmed verdict manufactured from a field name that did
not match. Why the probe cannot reuse the filtered walk is in
`internal-dispatch.md` — *Why Google Ads is the one probe that does not check
membership* — and the short form is that absence from a filtered list is not absence.
Expansion rows are deduplicated by resource name, since `customer_client` reports a client once
per path through the hierarchy and a client of a sub-manager that is itself a client of the root
appears twice. A row with no id is a hard error rather than a silent drop, since dropping it
would understate the list the operator chooses from.

Flat-list resource names are validated as `customers/{digits}` in direct mode, where a caller
persists the value as the connection's account id and interpolates it into later request
paths. That validation used to run in manager mode too, on rows nothing would consume — which
only meant the discarded response had one more way to fail the request. Manager-mode ids are
validated inside `queryCustomerClients`, the decoder both manager-mode callers share, instead.

**Only one data source means only one failure mode.** Fetching the flat list and then throwing
it away spent request quota and whatever deadline the caller passed down, but the behavioural
cost was worse: a timeout, 429, or 5xx on a response that was never going to be read still
propagated out and failed the whole discovery, even though the hierarchy query alone would
have answered correctly. `TestListAccessibleCustomers_ManagerModeNeverCallsTheFlatList` pins
this by failing the flat endpoint with a 500 and requiring discovery to succeed anyway —
every other manager-mode test serves both endpoints and so passes either way.

The REST binding is GET (not the POST used by `:search` and `:mutate`), it takes no request
body at all, and it is sent with `idempotent=true` — a pure read, so retrying a 429 cannot
double-apply anything.


## Keyword and audience insights, and keyword actions (LFXV2-2641)

`keywords.go` adds two GAQL reads and one mutation. None of them creates a keyword — criterion
creation remains GA-4's `createAdGroupTargeting`.

**The reads are scoped to the caller's own CAMPAIGNS, not to the connected account, and that
distinction is the authorization boundary.** An earlier version scoped them only to the client's
customer id, on the reasoning that "the connection IS the scope". That reasoning does not hold
here: Google Ads is ONE customer shared across every foundation (see `docs/architecture.md`,
"Account Tenancy"), so a connection-scoped query returns every project's keyword text, campaign
ids, spend and demographic distribution to any `campaign_manager`. Both reads now take the
`platform_campaign_id`s the service holds for the project — read with `project_id` in the SQL
WHERE clause, never filtered in Go after an unscoped read — and render them into a
`campaign.id IN (...)` predicate via `campaignScopePredicate`.

`campaignScopePredicate` REFUSES an empty list rather than returning an empty string, because an
empty predicate concatenated into the query silently restores the account-wide read — and it does
so for the input most likely to occur, a project that has dispatched nothing. The orchestrator
answers that case earlier still, returning an empty result WITHOUT issuing any upstream query;
the adapter's refusal is defence in depth for a future caller in another package. Ids are
validated digits-only for the same reason `GetCampaignMetrics` validates its campaign id: GAQL
has no parameterized queries and these values reach the string by concatenation.

The consequence worth stating plainly is a BEHAVIOUR CHANGE: a campaign created outside this
service, or claimed but not yet dispatched, has no dispatched row and is therefore not in scope,
so its keywords and demographics no longer appear.

**Sending the filter is only half of the boundary; the response has to be re-checked against
it.** `campaignScopePredicate` returns the canonical scope SET alongside the predicate string,
and both scoped reads pass every response row through `assertCampaignInScope` before using it.
The predicate is the filter REQUESTED; the set is the filter ENFORCED. On a customer shared
across every foundation, a response carrying a campaign outside the requested set means the
WHERE clause was not honoured, and the rows on offer are another project's keywords, spend and
demographics — so the check errors on the whole response rather than skipping the row. Skipping
would reduce an unhonoured query to "this project has little data", which is the clean partial
answer a caller totals and acts on. This is the rule `campaign_lookup.go` already applies to its
own id filter, and the two surfaces are deliberately written the same way.

Presence is NOT membership, and that distinction is the whole finding. An earlier revision
guarded `campaign.id` only for being non-empty, on the reasoning that an absent id means the
SELECT and the decode struct have drifted apart. That reasoning is sound and still holds, but it
answers "does this row name a campaign", not "does it name one of the campaigns asked for" — so
a row for campaign 999 returned against a request scoped to 555 was admitted as a successful
read. The set membership check subsumes the presence check rather than replacing it: an empty
id does not canonicalise and fails the same guard.

**The truncation PROBE row is a returned row, so it is checked like every other one.**
`GetKeywordPerformance` asks for `maxKeywordRows+1` and reports the extra row as `Truncated`.
A first revision discarded the probe with `rows = rows[:maxKeywordRows]` BEFORE the loop that
calls `assertCampaignInScope`, which exempted the one row most worth checking: a response whose
51st row named an out-of-scope campaign returned a clean, capped answer with `truncated: true`
and no error. "Every response row is re-checked" was therefore true of 50 rows out of 51, and
the hole sat precisely where a caller reads the result as "this project has more keywords than
we can show" — a claim sourced from a row proving the filter was not honoured. The cap now
governs the APPEND, not the validation: all `maxKeywordRows+1` rows are decoded and
tenant-checked, and rows at index `>= maxKeywordRows` are skipped only when building the output
slice. A cap is a presentation concern; a tenant check is not, and the two must not share a
control-flow decision.

The ids are canonicalised on BOTH sides before comparison (`canonicalCampaignID`), so the
comparison compares campaigns rather than text — otherwise `0555` would read as a foreign
campaign, and the boundary would depend on how the upstream chose to spell a number.

`GetAudienceInsights` selects `campaign.id` even though no bucket reports it, purely to make
this check possible: without that column the response carries no evidence of which campaign a
bucket's impressions and spend came from, so an unhonoured filter is indistinguishable from a
correct answer. Its check runs BEFORE the row's metrics are aggregated — once a foreign row's
impressions are summed into a bucket they cannot be told from the project's own. Note that a
stub server answers whatever fixture a test wrote regardless of the SELECT, so the projection
needs a test of its own; asserting `campaign.id` appears anywhere in the query text matches the
WHERE clause and proves nothing about the SELECT.

**Location and time breakdowns (#1043, C23).** `GetAudienceInsights(ctx, window, campaignIDs,
dimensions...)` reads the named breakdowns in order; none is `DefaultAudienceDimensions` (age,
gender, device), so the default read sends the same three queries. `country` selects
`geographic_view.country_criterion_id` FROM `geographic_view` (one row per country, location
type and campaign, summed per country), `hour` `segments.hour` FROM `campaign` (not selectable
with `geographic_view` at v26; an INT32 read as a number, absent is hour 0, outside 0-23 fails
the read) and `day_of_week` `segments.day_of_week` FROM `campaign`. An unknown or repeated name
is `ErrAudienceDimensionUnknown` (`ValidateAudienceDimensions`) before Google is contacted. Each
new query carries the scope predicate and the per-row campaign check.

**The narrowing has to be swept across every surface that DESCRIBES these reads, not only the
one that performs them.** The scope predicate landed with the type godocs, method godocs, test
rationales, the API catalog row and this file still calling the results "account-wide", "the
account's keywords" or "the whole account's spend" — a published boundary WIDER than the one
the code enforces. That is not a cosmetic lag. A consumer reading `AudienceInsights` as the
account's audience presents another foundation's demographics under this project's name; a
future author reading `campaignIDs` as a filter rather than as the tenant boundary drops it as
an optimisation; and a test whose stated reason is "an ACCOUNT-WIDE read returns keywords this
service never created" rests on a premise that is now false, even where its conclusion survives
(adopted campaigns and UI edits reach the same place). The rule is that whoever narrows a read
adopts every claim about it they leave standing.

The distinction to preserve while sweeping: a comment saying these reads WOULD be account-wide
without the predicate is TRUE and load-bearing — `campaignScopePredicate`'s own refusal, the
orchestrator's empty-scope early return and the dispatcher's post-filter guard are all written
that way on purpose. What must go is any claim that the RESULT is account-wide.

**The keyword read is capped, and says so.** `GetKeywordPerformance` orders by impressions
descending and asks for `maxKeywordRows+1` rows; the extra row is dropped and reported as
`Truncated`. That probe is the whole mechanism: without it a caller receiving exactly the cap
cannot distinguish a small result set from a truncated large one, and would total the slice as
the project's whole spend. The status predicate is an ALLOW-LIST (`ENABLED`, `PAUSED`), not an exclusion of `REMOVED`:
`AdGroupCriterionStatus` also carries `UNSPECIFIED` and `UNKNOWN`, and an omitted proto field
decodes to `""` — all three survive `!= 'REMOVED'` and would be offered as actionable rows
carrying a pause/remove that cannot apply. `status` and `match_type` are additionally
NORMALISED onto the closed vocabularies the API contract declares. That is not cosmetic: Goa
emits response validation in the generated CLIENT, not the server, so one out-of-enum value
makes a client reject the ENTIRE response. Unrecognised values fold onto `UNKNOWN` rather than
dropping the row, following this package's existing reading — a caller must be able to tell
"Google said something we don't handle" from "Google said nothing". A row missing
its criterion or ad-group id is a hard error rather than a returned row, because the
keyword-actions endpoint needs BOTH ids to address a criterion.

**Only POSITIVE keywords are published, and POLARITY is not TYPE.** `keyword_view` being
type-scoped is what makes a criterion-type predicate unnecessary, and that was mistaken for
"everything the view returns is actionable". It is not: the view carries BOTH polarities, so
NEGATIVE keywords come back through the same read. The read now selects
`ad_group_criterion.negative`, restricts the query with `negative = FALSE`, AND re-checks the
field before publishing a row — the same requested/ENFORCED split `assertCampaignInScope` draws,
because a WHERE clause is what was asked for, not what was honoured. **Absence means POSITIVE**:
`negative` is a proto bool, protobuf JSON omits it when false, so the ordinary keyword arrives
with the key missing; reading absence as "unknown" would empty the endpoint, the same defect
that shipped once on the mutate path. A negative row is DROPPED rather than failing the whole
response — unlike a foreign campaign, which proves the campaign filter was not honoured and
invalidates every row. It matters because each row is published as the `criterion_id` +
`ad_group_id` handle `keyword-actions` takes, and that endpoint REFUSES a negative criterion:
publishing one offers a handle whose only advertised use cannot succeed, and it consumes a
capped slot, making `Truncated` describe a set containing unactionable rows.

**Audience is three queries, and partial success is not an outcome.** Age and gender are
criterion views (`age_range_view`, `gender_view`); device is a SEGMENT of the `campaign`
resource, which is why it selects `segments.device FROM campaign` while the others select a
criterion field from a `*_view`. Because the device query segments campaigns, it returns one
row per (campaign, device) pair, so buckets are AGGREGATED by value rather than assumed unique
— taking the last row per device would report a single campaign's numbers as the whole
SCOPE's, i.e. as every campaign the project owns. (Never as the ACCOUNT's: both reads in this
file are campaign-scoped, which is what `campaignScopePredicate` is for.)
CTR is computed after aggregation, never averaged per row. A failure in any one breakdown
fails the whole read: each dimension independently covers the same traffic, and a caller shown
two of three cannot tell the third is missing rather than empty. Google's
`UNDETERMINED`/`UNKNOWN` buckets are returned as-is, since they are real unattributed traffic
and dropping them makes the buckets silently under-sum.

**The rows carry display names, a quality score and conversions, and two of those have
absence semantics that are not zero.** `ad_group.name` and `campaign.name` accompany the ids
for display only — a name is not unique across campaigns, so anything acting on a keyword still
addresses it by `ad_group_id` + `criterion_id`, the pair `keyword-actions` takes.

`quality_score` is a POINTER the whole way down, and every layer that flattened it to 0 would be
a defect: Google withholds the 1-10 rating until a keyword has accrued enough impressions, so an
unrated keyword is the ordinary case, and 0 is off the scale — a zero-defaulted score presents
every unrated keyword as the worst-rated one. Absence arrives at TWO levels (the `qualityInfo`
block omitted entirely, and the score omitted within a present block) and both collapse to nil.
A score OUTSIDE 1-10 is likewise dropped rather than published, and that guard protects the whole
response rather than one field: the design declares `Minimum(1)`/`Maximum(10)`, Goa emits
response validation in the generated CLIENT, so one out-of-range row would reject the ENTIRE
keywords response. The row itself is kept — its impressions and spend are real and unaffected by
an unusable score. `TestKeywordQualityScoreBoundsMatchTheDesign` reads the bounds out of
`design/brief.go` rather than restating them, so the guard cannot drift from the declaration that
makes it necessary.

`conversions` is NOT a pointer, and the asymmetry is deliberate: Google always measures
conversions for a served keyword, so an omitted field is a measured zero rather than an unknown.
It keeps its FRACTION — Google credits fractional conversions under data-driven and
position-based attribution — and it carries the same magnitude validation `GetCampaignMetrics`
applies, in the metrics helper both reads share. NaN, ±Inf, a negative count and a value beyond
int64 each fail the whole response rather than being folded into a total: on the keyword path
such a value renders as a measurement, and on the audience path it is SUMMED into a bucket, where
one bad row corrupts every figure in that bucket rather than only its own. Audience conversions
are aggregated with the other counters for the same reason the counters are — the device query
returns one row per (campaign, device) pair, so assigning rather than summing would report one
campaign's conversions as the whole device's.

**A campaign-ref lookup bridges the two id spaces.** The keyword rows this file publishes carry
GOOGLE's numeric campaign id, because that is what the GAQL rows hold, while every mutation route
is keyed by this service's own campaign UUID under its brief. Nothing else connects them, so a
caller looking at a keyword table could not address the campaign a keyword belongs to.
`GET /projects/{projectId}/google-ads/campaign-ref` answers it from this service's own tables —
no dispatcher, no connection, the ad platform is never contacted, which is why
it declares no 409 — there is no connection to be unusable and no ad account to
mismatch.

It DOES declare a 503: `resolveBackendWithOrch` refuses
before storage and the orchestrator are wired. That is USUALLY cold start, and
retrying is then the right answer — but not always. In the supported
no-database mode `NewContainer` leaves the repository and orchestrator nil
deliberately, so these routes stay mounted and answer this same typed 503
rather than a bare 404, and there it persists for the life of the process. A
client must read 503 as "not available", never as "not available yet" — the word
"yet" is a promise this route cannot keep. A
storage FAULT is a 500 instead — a failure in a service already up, where
retrying does not help — and is reported directly rather than through
`classifyInsightsError`: every arm of that classifier describes a platform
failure, so routing a local table fault there would advertise it as a retryable
Google Ads problem, in a message naming keyword insights. The two statuses are
deliberately distinct because a caller should branch on them differently.

An unowned id answers 200 with an empty `matches`, not 404: "this project owns no campaign with
that id" is an answer the caller acts on by refusing, while a 404 says the route or project is
wrong. `matches` is an ARRAY even though `uq_campaigns_platform_campaign_live` (migration 000020)
makes more than one impossible in a valid database — the index is global over
`(platform, platform_campaign_id)` for live Google Ads rows, so scoping to a project can only
narrow one row to zero or one. The array shape exists so that if the invariant ever lapses the
extra row is refusable rather than silently resolved by taking the first.

**Keyword actions are atomic and can only reduce delivery.** `PAUSE` and `REMOVE` are the only
supported actions; there is deliberately no `ENABLE`, because re-enabling a keyword restarts
spend and this surface exists to reduce what serves. `partialFailure` is never set, so one
rejected operation rolls the whole batch back — a caller pausing eight keywords to stop a
budget leak is never told that five were paused and left to work out which three still spend.
`PAUSE` is an update carrying `updateMask: "status"`; without that mask Google ignores the
field and the keyword keeps serving while the call reports success. `REMOVE` is a `remove`
operation, and it is IRREVERSIBLE upstream — a removed criterion cannot be re-enabled, only
re-created with a new id.

`ValidateKeywordActions` is split out from `ApplyKeywordActions` so the batch can be rejected
before any credential work happens. Both ids must be digits-only, for the same reason
`customerIDRE` guards the metrics query: they are concatenated into a resource name. A batch
naming the same criterion twice is REFUSED rather than de-duplicated — unlike the create
path's dedupe, two entries can carry different actions and there is no defensible way to pick
one.

Every result is verified against the operation that produced it: `adGroupCriterionID` rejects a
resource name whose customer id is not this client's, and a returned criterion that does not
match the one addressed is reported UNCONFIRMED rather than as success. A short or malformed
mutate response is UNCONFIRMED for the same reason — the mutations may have been applied, and
this path changes spend, so the caller is told to verify in Google Ads rather than to assume
nothing happened.

**Every criterion's TYPE is resolved before the mutate, and only a POSITIVE KEYWORD is
actionable** (`resolveKeywordCriteria`, LFXV2-2641). Matching the ad group is not sufficient: an
ad group also holds the userList criteria GA-4 creates, and NEGATIVE keywords share the
`adGroupCriteria` resource family and the same `adGroupId~criterionId` handle. Acting on either
through this endpoint would PAUSE or REMOVE an EXCLUSION, which WIDENS delivery and spend —
the opposite of the endpoint's guarantee, and irreversible for `REMOVE`. The type is established
with the same mechanism the READ path uses rather than a second one: a `keyword_view` query,
Google's type-scoped resource, which is why neither path needs a criterion-TYPE predicate —
the view holds keywords and nothing else. `ad_group_criterion.negative` is selected on top of it
because `keyword_view` carries both POLARITIES, and type alone does not separate them.
**Both paths select it.** The read originally did not, and returned exclusions as ordinary rows
— see the polarity note under the keyword reads above. **An UNRESOLVABLE id FAILS CLOSED; an OMITTED `negative` field does not** —
these are different facts and conflating them broke the happy path. `negative` is a proto bool,
so protobuf JSON omits it whenever it is false: the omission IS the positive answer, and every
ordinary positive keyword arrives that way. Absence already means "false" in this wire format, so
reading it as "unknown polarity" gives absence a second meaning it cannot carry and refuses every
keyword the read path just handed the caller — a re-read produces the identical omission and
cannot repair it. Only an explicit `negative: true` is refused as an exclusion. An id the view
returns NO ROW for is still refused, which is the guard's whole purpose (a userList criterion
returns no row): refusing costs a caller one re-read, while admitting one risks an irreversible
removal of an exclusion. The
sentinel is `ErrKeywordCriterionNotPositiveKeyword`, which the dispatcher folds onto
`domain.ErrKeywordActionInvalid` — a permanent 400, since no retry turns an audience criterion
into a keyword.

**The type-resolution query carries the READ path's status ALLOW-LIST (`ENABLED`, `PAUSED`),
and it is load-bearing on a mutating path in a way it is not on a read.** `keyword_view` DOES
return `REMOVED` criteria, and Google rejects a pause or removal of an already-removed
criterion as permanently unmutable. Without the predicate such a row resolved as an ordinary
positive keyword, the mutate was sent, and that PERMANENT rejection came back through the
transport-error path as a RETRYABLE 503 — a stale handle advertised as "try again", which no
number of retries can repair. Excluded by the allow-list the row is simply absent, so the
fail-closed `!ok` arm answers `ErrKeywordCriterionNotPositiveKeyword` (a 400) before anything
is mutated. Enumerating the live states rather than excluding `REMOVED` also default-denies
`UNSPECIFIED`, `UNKNOWN` and the `""` an omitted proto field decodes to — the same reasoning
`GetKeywordPerformance` documents. Asserting only that a query lacks `!= 'REMOVED'` does not
pin this: a predicate-free query satisfies that assertion, which is the trap the settings
readback's REMOVED test fell into.

**Both ids are PARSED as positive `int64`s, not merely length-capped**
(`ValidateKeywordActions` calls `canonicalCampaignID`). Digits-only bounds the character
class; it does not bound the VALUE, and neither does a digit count. `math.MaxInt64` has
NINETEEN digits, so a twenty-digit id is digits-only, injection-safe, within a
twenty-digit cap, and still incapable of naming a criterion that exists — and so are
`"9999999999999999999"` (nineteen digits, above `math.MaxInt64`), `"0"`, and the
leading-zero spelling `"0305729261"`. A cap of 20 was the first attempt here and it
admitted every one of those. Left unrefused they were interpolated into the
type-resolution request, and Google's PERMANENT rejection came back through the read arm
that classifies as a RETRYABLE 503 — a handle no number of retries can make valid,
advertised as "try again". `canonicalCampaignID` is REUSED rather than reimplemented, so
the two surfaces cannot drift, and its round-trip through `ParseInt`/`FormatInt` collapses
every spelling to one — which is also what makes the `adGroupID+"~"+criterionID` keys
compare criteria rather than text. `maxKeywordIDLen` is now 19 and exists only to keep the
design's `MaxLength` honest so Goa refuses the clearly-impossible ids before a handler
runs; the design was corrected from 20 in the same change. Two general rules meet here:
**a non-HTTP validation backstop must mirror every design constraint, not only the
character class** — whatever it lets through becomes an upstream error this code then has
to classify, and a permanent upstream fault reached by a request we should have refused
reads as transient — and **a proxy for a constraint is not the constraint: if the real
rule is "names a positive int64", check that, because a digit count only approximates it
and the gap is where the invalid ids live.**

**Ambiguous outcomes are marked STRUCTURALLY, not just in prose, and so is the ABSENCE of
ambiguity.** `unconfirmedKeywordError` implements `Unconfirmed() bool`, the behavioural
interface `IsOutcomeUnconfirmed` and the service's `classifyKeywordActionError` match with
`errors.As`. Its counterpart `notAttemptedError` implements `NotAttempted() bool` and is checked
FIRST, because ambiguity is otherwise INFERRED from an error's shape: `createOutcomeAmbiguous`
reads any `transportError`, 5xx or exhausted 429 as "the mutation may have committed", which is
the right default for a MUTATE and the wrong answer for the pre-mutation `resolveKeywordCriteria`
read, which fails with those same shapes before `adGroupCriteria:mutate` is ever built. Marking
the read arm keeps a failed type-resolution reported as a definite, safely retryable failure
instead of sending the caller to verify a batch that was never sent. It changes only the
CONFIRMED/UNCONFIRMED axis, not retryability — a failed read is still a 503. This matters because the two 2xx
arms (malformed/short response, mismatched resource name) carry NO underlying error for
`createOutcomeAmbiguous` to classify — labelling them "UNCONFIRMED" in the message alone left
them falling through to the DEFINITE-failure 503 ("could not be applied"), telling a caller to
retry a batch Google may already have run. The dispatcher preserves the marker rather than
returning the client error raw, mirroring the status-toggle path.

## Positive keyword add on a live ad group (`keyword_add.go`, G28 #926)

`ValidateKeywordAdditions` is the create path's `validateKeywordList` plus the negative add's
character rule, whitespace collapsed, and 1–`MaxKeywordAdditions` (20) distinct keywords.
`ListAdGroupKeywords` reads one ad group's live positive KEYWORD criteria from `ad_group_criterion`
and refuses the read when any row names another campaign or ad group, a negative, a non-keyword
criterion, a malformed id or an unknown match type. `AddAdGroupKeyword` sends ONE create (ENABLED,
`cpcBidMicros` when bid) through `adGroupCriteria:mutate`, non-idempotent and without
`partialFailure`; a boundary refusal or pre-send failure is `NotAttempted`, an ambiguous answer or
an acknowledgement naming another ad group is UNCONFIRMED, any other error is Google's refusal.
Pinned by `keyword_add_test.go`. Not exercised against a live account.

## Account-monitor read

`monitor.go`'s `ListAccountCampaigns` backs the account-scoped
`GET .../connection-google-ads/account-monitor` endpoint, ported from the LFX One
BFF's `campaign-metrics.service.ts`. It is a GAQL read over the WHOLE ad account the
resolved credential reaches (including `campaign_url`, an optional field only this
platform's response carries), not one project's own campaigns. See
[Account-Monitor Endpoints](../architecture/account-monitor-endpoints.md) for the
credential-scoping (`resolveGoogleAdsMonitorClient`: the row configured for the monitored
customer, which can be the LF system row since #591), the GAQL query-scope
fix (missing `advertising_channel_type`/`status`/`impressions>0` filters found during
differential verification), and the rule engine
(`internal/service/rules/monitor_google.go`). Its local 50/90/100 pacing literals
were replaced by the shared `pacingLabelFor` in `monitor_shared.go`
(`linuxfoundation/lfx-self-serve#3019`), and its `zz`-prefix scratch-campaign filter
no longer drops a campaign whose name merely begins with those two letters. The
low-CTR pair is now the named `googleLowCtrPct`/`googleMinImpressions` rather than
inline literals — same values, same behaviour.

**Campaign flight (#932).** `readFlightDates`, an attribute-only enrichment query beside
`readPrimaryStatus`, reads `campaign.start_date_time` and `campaign.end_date_time` (the v23+
names; `start_date`/`end_date` are rejected) for the read's campaigns, and each
`AccountCampaignRow` carries them as `StartDate`/`EndDate`, the account-local YYYY-MM-DD day
(`monitorCalendarDay`). It is fail-soft: a refused query leaves the dates absent and the read
succeeds. Either is `""` when Google sent none (an open-ended campaign has no end)
or a value that is not a `yyyy-MM-dd HH:mm:ss` date-time. The dispatcher puts them on the
monitor row's `start_date`/`end_date`, and `EvaluateGoogleMonitor` paces from them (#789).

**Scoped read (#744).** `ListAccountCampaignsIn(ctx, customerID, days, campaignIDs)` is the
same read for the given campaign ids only, behind `GoogleAdsDispatcher.ReadAccountMonitorIn`
(`service.ScopedAccountMonitorReader`), which a project-scoped monitor uses. It drops
`metrics.impressions > 0` for `campaign.id IN (...)`, then makes a second, attribute-only
query for the same ids with no `segments.date` (GAQL returns no row for a campaign with no
metrics in a date window) and appends any id the first query did not return as a zero-metric
row with nil `Conversions`. Every campaign this service creates starts PAUSED, so before this
change a project's own new campaigns were invisible in its monitor until they had served. Both
queries carry the shared `monitorCampaignFilter` (channel types and ENABLED/PAUSED), only ids
in canonical form (`canonicalCampaignID`) reach the GAQL string, an empty scope makes no request, and the second
query is skipped when every id served. Both share `readAccountMonitorRows`, which holds the row
folding described below, and `appendUnservedMonitorRows`, which runs the attribute-only query.

**Account read (#751).** `ListAccountCampaigns` (the account-wide `scope=account` read) returns
every ENABLED campaign on the customer, served in the window or not, and no PAUSED one. Its
metrics query filters on `monitorChannelFilter` and `campaign.status = 'ENABLED'`
and `campaign.serving_status != 'ENDED'` (`monitorEnabledFilter`: a campaign past its end date stays
ENABLED, and the old impressions filter was what kept those out) instead of ENABLED/PAUSED plus
`metrics.impressions > 0`, and
`appendUnservedMonitorRows` adds each enabled campaign with no metrics in the window as a
zero-metric row. The scoped read keeps `monitorCampaignFilter` (ENABLED and PAUSED).

The query also selects `customer.currency_code` (#454) — `customer` is an attributed resource
of `campaign`, so the code rides on every campaign row of the same request — and each
`AccountCampaignRow` carries it as `CurrencyCode`. The field is decoded on its own
(`monitorCurrencyField`), so a non-string value costs only the currency, never the read; across
repeated rows for one campaign the first row's code is kept only while every later row agrees,
and any mismatch or missing code clears it for good. `GoogleAdsDispatcher.ReadAccountMonitor`
(`service.AccountMonitorReader`) publishes it as the monitor's `currency` only when every row
carries the same well-formed code (`googleAdsAccountCurrency`), and the rule engine sizes its
money thresholds in it.

See [internal/platform/googleads](../../../internal/platform/googleads).

## Connection-probe predicates (LFXV2-2665)

`probe.go` exports `ProbeCredentialRejected(err) bool` and `ProbeInconclusive(err) bool` over this
package's own error types. `internal/dispatch` consults them **in that order** for every platform
— `ProbeInconclusive` defaults to `true` for an unrecognised error (an error nobody classified
proves nothing about the credential), so a revoked credential usually satisfies both and only the
order decides whether the operator is told their connection is broken or that the check did not
complete. Neither predicate true is a third outcome: the platform refused a request this service
BUILT, which is a service defect rather than a verdict.

`probe.go` also exports `ProbeNotSent(err) bool`, the third member of the vocabulary: it answers
only whether the failure ever left this process. `internal/dispatch` has to ask it at the same
boundary because the platform error chain is DROPPED there, so no later layer could tell a
provider that answered badly from one that was never contacted; that answer reaches
`Orchestrator.ProbeConnection`'s metrics arm, which keeps a local DNS or dial failure off
`campaign_upstream_call_duration_seconds` rather than charging it to the provider's error rate.
In this package it has a second caller that IS operator-visible:
`mutateCampaignNegativeKeywords` asks the same question to separate `NOT_SENT` from `REJECTED`
on a per-keyword outcome returned over HTTP 200, so a batch that never left the process is not
reported as keywords Google refused. Its default runs OPPOSITE to `ProbeInconclusive`'s on
purpose: `false` for an unrecognised error, so an error nobody classified stays on the upstream
series instead of vanishing from it.

A caller that gives up BEFORE the probe starts is the one context error this predicate claims.
The token path's entry check answers a context already done by returning
`errTokenContextAlreadyDone` wrapped around `ctx.Err()`, and `ProbeNotSent` reads that marker. Unmarked, the bare
`ctx.Err()` fell through the `false` default and `probeReachedThePlatform` found no local
sentinel to name, so this deployment's own cancellation was booked as a
`campaign_upstream_call_duration_seconds{outcome="error"}` sample against Google for a call
that never left the process. The marker sits at THAT check and nowhere else: the waiter select
inside the refresh returns `ctx.Err()` too, but a detached refresh may already be on the wire
there, so the same claim would be false. It WRAPS rather than replaces, so
`errors.Is(err, context.Canceled)` keeps answering for every existing caller.

`client.go` carries a SECOND, narrower marker for the same family of facts:
`errRequestNotTransmitted`, exported through `RequestNotTransmitted(err) bool`.
`doRequestValidated` attaches it at the three returns that happen before `httpClient.Do` —
encoding the body, acquiring the token, building the `*http.Request` — and, for the latter two,
only on attempt 0, because the retry loop re-acquires the token after a 429 backoff and a failure
on a later attempt says nothing about the attempt that already transmitted. A
`CONCURRENT_MODIFICATION` retry (#760) keeps the same rule: the refused attempt applied nothing, but
it was sent, so a later failure is not reported as never sent. `ProbeNotSent`
deliberately does NOT read it: the metrics/connection-test arm must keep seeing a refused
credential as `ProbeCredentialRejected` so the operator is told to replace it, while the
per-keyword outcome arm needs the opposite reading of the same fact — Google never saw these
keywords, so `NOT_SENT` is the true sentence there. Same fact, two consumers, two correct answers,
which is why this is its own marker rather than a widening of `ProbeNotSent`.

This package's token path was split to make the predicates answerable at all. `fetchToken`
previously returned one untyped error for every non-2xx from the token endpoint, so a refresh
Google had permanently revoked fell to `ProbeInconclusive`'s default and the connection test
reported it healthy. Non-2xx now splits by status: `errTokenEndpointUnavailable` for `5xx`
**and for `429`** (retryable, inconclusive) and, for everything else, whichever sentinel
`classifyTokenRefusal` picks. The `429` sits on the retryable side for the reason a rate limit
always does in this repo — it is Google declining to answer, not answering — and putting it with
the refusals made a throttled refresh claim the stored credential had been permanently rejected,
which a rejection's own contract says is a fact that retrying cannot change. The
token error deliberately carries STATUS ONLY — its request body holds the client secret and the
refresh token — which is also why the dispatcher authors confirmed-verdict text rather than
echoing anything from here.

### The two token-refusal sentinels, and why the name changed

The status split above is necessary and was not sufficient. Every non-`429` sub-`500` status
carried ONE sentinel, so three things that are not verdicts on the credential were reported as
one: a `3xx` (this client does not follow redirects, so a redirect surfaces as a status), a `404`
or `405` (the endpoint moved), and RFC 6749 §5.2's three REQUEST-shaped error codes
(`invalid_request`, `unsupported_grant_type`, `invalid_scope`). Each of those is a failure of
what **this service** sent, and each told the operator to go replace a credential Google never
looked at — while the defect that actually broke the refresh went unreported.

`classifyTokenRefusal` makes the second split, and the vocabulary now matches the rest of the
repo:

- **`ErrCredentialRejected`** — Google evaluated the stored credential and refused it. Permanent,
  the operator's to fix, and the one class reported as a confirmed failed test.
  `ProbeCredentialRejected` matches it.
- **`ErrTokenRequestRejected`** — the token endpoint refused the SHAPE of the request. It matches
  **neither** predicate, which routes it to `domain.ErrServiceDefect`, a typed `500` that pages
  us, because nobody re-authorising anything can repair a request only this service composes.

The name is the load-bearing part of that change. `domain.ErrTokenRequestRejected` and
`linkedin.ErrTokenRequestRejected` already meant *service defect, file a bug*; this package used
the identical name for the opposite meaning, so reading one told you nothing about the other.
`ErrTokenRequestRejected` now means here what it already meant there, and the credential verdict
got the name that describes it.

`ProbeInconclusive` has a dedicated `ErrTokenRequestRejected → false` arm, and it is not
redundant. That function answers `true` for anything it does not recognise, so without the arm
the new sentinel would inherit the default and be answered as a platform that could not be
reached — a defect in a request this service built, rendered to the operator as somebody else's
outage to wait out instead of the `500` that names its owner.

The fallback is deliberately **conservative**, and that asymmetry is the whole safety argument.
The **status gates the body**, never the reverse: only `400`, `401` and `403` are statuses a
token endpoint genuinely uses to refuse, so only for those is the body read at all. Everything
else is the request, whatever arrived with it — an OAuth-shaped body CAN accompany a `404` or a
`302`, from a proxy, a gateway error page, or whatever now answers at the moved address, and
reading the body first let `{"error":"invalid_grant"}` on a `404` report a credential the
platform never evaluated as refused. An unrecognised body
on a `400`, `401` or `403` stays a credential verdict — promoting it would turn the ordinary
revoked-token case, the failure this whole endpoint exists to catch, into a `500` that pages us
instead of an answer the operator can act on. Only the allowlisted `error` code is ever read out
of the body, and it is compared against rather than rendered: that request carried the client
secret and the refresh token, and an OAuth or proxy diagnostic body may reflect them.

A body this client cannot use — a read failure, or one past `maxResponseBytes` — must not erase
the STATUS either. Returning a bare read or size error ahead of the classification dropped the
failure out of BOTH predicates, so `ProbeInconclusive`'s default answered `true` and a plain
`401` with an oversized body reported the connection as an unreachable platform, hiding the
refusal this endpoint exists to surface. The status is kept and
classified with a **nil** body, which carries no allowlisted code and so takes the conservative
fallback. The read error is still returned for a `2xx`, where the body IS the answer and there is
no status to fall back on.

`408 Request Timeout` never reaches that classifier. It joins `5xx` and `429` on the
`errTokenEndpointUnavailable` arm — the inconclusive one — because a `408` is the endpoint or an
intermediary giving up waiting for the request, so nothing evaluated the credential and the same
refresh can succeed on a retry. Classified as a refusal it was neither predicate's, which made it
`domain.ErrServiceDefect`: a typed `500` paging us for a timeout, when the probe contract says a
timeout is inconclusive. `TestTokenRefresh408IsInconclusive` pins it beside the `429` sibling in
all three packages, and `linkedin/token.go` carries the same arm.

Reddit and Microsoft carry the same pair and the same classifier, duplicated rather than shared
because each platform package owns its own error vocabulary and the sentinel sets are not
interchangeable.

## `ImageSlotCatalog()`: publishing the image rules the create path already enforces (LFXV2-2665)

`slot_catalog.go` republishes the same geometry the campaign-creation code validates against,
in the platform-agnostic vocabulary of [internal/creative](internal-creative.md), so a brief's
stored library can be matched against it BEFORE anything is dispatched.

**It is built from the existing tables, never re-typed.** `performanceMaxImageSlots`,
`demandGenImageSlots`, `displayImageSlots` and `searchImageSlots` (#538) stay the single source of every ratio, floor and
wire key; `shapeOf`/`slotFrom` convert a row, and the counts come from the channels' own
`max*` constants. A drift between what the catalog publishes and what the create path enforces
is a test failure (`slot_catalog_test.go`), which is the only reason it is safe to have the
rules readable in two places at all.

The direction of the dependency is `googleads → creative`, never the reverse: the classifier
imports no platform package, and the registry that names them all lives in
[internal/service](internal-service.md).

Three details the conversion has to get right:

- **A shared ceiling, not a per-slot one.** Google caps the marketing shapes at twenty images
  *between them* on Performance Max and Demand Gen, fifteen on Display, and the Search
  square and landscape `AD_IMAGE` shapes at twenty between them (#538, where Google's
  `RESOURCE_LIMIT` counts both). Every Search slot is optional; the business logo carries a
  per-slot ceiling of one. They carry one
  `Group` name and a per-channel `GroupMax`; the classifier scopes a group by platform AND
  channel, so one name cannot leak one channel's budget into another's. Display's two logo
  arrays share a second group, `logo image`, at five, and publish no per-slot maximum,
  because Google states only the combined limit (#437).
- **Demand Gen states a RECIPROCAL requirement** — landscape marketing image or square, each
  required only if the other is absent — which no per-slot `MinCount` can carry, so it
  publishes an `AnyOfRule` over the two keys. Performance Max and Display require both
  outright and so carry two per-slot minimums and no rule, which is the contrast proving the
  distinction is real rather than bookkeeping.
- **The shape carries no label.** Every Google slot has exactly one shape and the slot's label
  already names its channel, so labelling both renders the operator's sentence with its subject
  twice over. `TestImageSlotCatalog_DescribesEachSlotOnce` pins it.
- **Logo slots are marked on the row (#716).** `imageSlot.logo` is set by hand on exactly six
  rows — Performance Max `LOGO` and `LANDSCAPE_LOGO`, Demand Gen `logoImages`, Display
  `logoImages` and `squareLogoImages`, Search `businessLogoImages` — and `slotFrom` publishes it
  as `creative.SlotSpec.Logo`. It is never inferred from the wire key or label. The create path
  does not read it; only the asset plan does, to keep a logo-role asset in these slots and an
  image-role asset out of them. `TestImageSlotCatalog_LogoSlotsArePinned` pins the exact set in
  both directions.

## Named ad groups are their theme on convention-named campaigns (#766)

The paid-media reviewer found Search ad group names such as `Events | KubeCon + CloudNativeCon
Europe | EMEA | Conversions | Prospecting | Search | CNCF | BoFU | Ad Group | e9292fed3858-2 | Event`
too long to read, and asked for the theme alone. On a campaign with a convention name
(`NameBase`, #697), `namedAdGroupName` now names every Search, Demand Gen and Display ad group
from a list (`AdGroups`, `DemandGenAdGroups`, `DisplayAdGroups`) by its label alone (`Event`,
`Topics`). It is safe because:

- Google needs ad group names to be unique only within their campaign, and the list validators
  already refuse two labels equal under `adGroupNameKey`.
- Nothing in the service looks an ad group up by name. A `DUPLICATE_ADGROUP_NAME` is reported,
  not reconciled.
- Ad groups are only created inside the campaign the same request just created. An existing
  campaign is adopted or refused as a whole (`refuseIfCampaignExists`).

A request without a convention name keeps the legacy `<base> | <label>`. Single-group names are
unchanged, and so are live ad groups, which are never renamed. An over-long label is refused by
`namedAdGroupNameTooLong` with advice to shorten the label only (`namedAdGroupBaseFields`). The
composed single-group name `<campaignName> | Ad Group | <suffix>` is not sent when there is a named
list, so `precomputeAdGroupAdInputs` does not hold it to the 255-character limit there either.

**Ad Strength (#768, `ad_strength.go`).** `GetAdStrength(ctx, campaignID)` first checks that the campaign is
`ENABLED` or `PAUSED` on Google (no row → `(nil, nil)`, which the dispatcher reports as
`ErrPlatformCampaignAbsent`, a 404). It then runs two read-only GAQL searches:
- `ad_group_ad.ad_strength` with `action_items`;
- `asset_group.ad_strength`, for Performance Max.

Each is filtered by `campaignScopePredicate` and live status, and capped at `maxAdStrengthRows`
(50) with a probe row. Every row, the probe included, passes `assertCampaignInScope` and the
UTF-8, surrogate and duplicate-key guards. A strength outside `adStrengthValues` becomes
`UNKNOWN`, and a missing one stays nil. Blank suggestions are dropped and the list is capped at
20.

**Search terms (#935, `search_terms.go`).** `GetSearchTerms(ctx, campaignID, window)` runs the same
campaign check as `GetAdStrength`, then one `search_term_view` search over the window
(`segments.date BETWEEN`, not selected, so one row per ad group and term), ordered by impressions
and capped at `maxSearchTermRows` (200) with a probe row. Every row passes `assertCampaignInScope`
and `decodeGuardedRow`; a missing term, a non-canonical ad group id, a repeated (ad group, term) or a negative metric
fails the read. A status outside `searchTermStatusValues` becomes `UNKNOWN`.
`SearchTermAdded` / `SearchTermExcluded` derive the flags. The campaign check
(`readLiveCampaign`) also reads the channel type; a `PERFORMANCE_MAX` campaign is read from
`campaign_search_term_view` instead (#1022), with no ad group or status per row and
`campaignViewMissingFields` reported as `MissingFields`. See
[Google Ads Search Terms Read](../architecture/search-terms-google.md).

**Results by channel (#1026, `results_by_channel.go`).** `GetResultsByChannel(ctx, campaignID,
window)` runs `readLiveCampaign` with the channel type, refuses any type but Performance Max and
Demand Gen with `ErrResultsByChannelCampaignType`, then one `campaign` search segmented by
`segments.ad_network_type` over the window. `AdNetworkTypeLabel` maps the v26 networks to labels
and passes an unknown one through. A repeated network, a foreign campaign, a negative metric or
more than `maxResultsByChannelRows` (50) rows fails the read. See
[Google Ads Results by Channel Read](../architecture/results-by-channel-google.md).

**Results per asset (#1034, `asset_results.go`).** `GetAssetResults(ctx, campaignID, window)` runs
`readLiveCampaign` with the channel type, refuses Display with `ErrAssetResultsDisplay` (joined with
`ErrAssetResultsCampaignType`) and any other type but Search, Demand Gen and Performance Max with
`ErrAssetResultsCampaignType`, then one search on `ad_group_ad_asset_view` (per ad) or
`asset_group_asset` (per asset group). The view's unreported fields stay empty and are named in
`MissingFields`. A repeated slot, a foreign campaign, a non-canonical id or a negative metric fails
the read; more than `maxAssetResultRows` (200) sets `Truncated`. See
[Google Ads Results per Asset Read](../architecture/asset-results-google.md).

**Placements (#1028, `placements.go`).** `GetPlacements(ctx, campaignID, window)` runs
`readLiveCampaign` with the channel type, refuses any type but Display, Demand Gen and Performance
Max with `ErrPlacementsCampaignType`, then one search on `detail_placement_view` (per ad group, four
metrics) or `performance_max_placement_view` (impressions only; `pmaxPlacementMissingFields` names
the rest, which stay nil). A repeated placement, a foreign campaign, a negative metric or a missing
placement fails the read; more than `maxPlacementRows` (200) sets `Truncated`. See
[Google Ads Placements Read](../architecture/placements-google.md).

**Recommendations (#1098, `recommendations.go`).** `GetRecommendations(ctx, campaignID)` reads the
live campaign row with `optimization_score`, its weight and the currency, then one search on
`recommendation` filtered on `recommendation.campaign`. A foreign campaign or customer, a repeated
resource name, a score outside 0..1 or an unusable figure fails the read; more than
`maxRecommendationRows` (100) sets `Truncated`. `ValidateRecommendationResourceName` checks a
`customers/{this customer}/recommendations/{id}` name. See
[Google Ads Recommendations Read](../architecture/recommendations-google.md).

**Recommendation apply or dismiss (#1098 part 2, `recommendation_apply.go`).** `GetRecommendation`
reads one recommendation by resource name and proves it names this customer's campaign (and ad
group). `ApplyKeywordRecommendation` sends `recommendations:apply` with `keyword {adGroup, matchType}`
and no `cpcBidMicros`; `DismissRecommendation` sends `recommendations:dismiss`. Both send one
operation once: not sent is NotAttempted, an ambiguous outcome or a result naming anything else is
unconfirmed, a definite 400 is `ErrRecommendationRefused`.

**Conversions by action (#952, `conversions_by_action.go`).** `GetConversionsByAction(ctx,
campaignID, window)` runs `checkLiveCampaign` (shared with `GetSearchTerms`), then one `campaign`
search segmented by `segments.conversion_action` over the window, ordered by conversions then all
conversions, sorted locally (probe row included, id last) and only then capped at
`maxConversionsByActionRows` (100), then one unsegmented search for
`metrics.view_through_conversions`. Every row passes `assertCampaignInScope` and
`decodeGuardedRow`; an action that is not a canonical resource of this customer or of its conversion-tracking owner
(`customer.conversion_tracking_setting.google_ads_conversion_customer`), a repeated action id, an
unusable figure or more than one view-through row fails the read. See
[Google Ads Conversions by Action Read](../architecture/conversions-by-action-google.md).

## Flight-date update (`schedule_update.go`, #925)

`UpdateCampaignSchedule` sends one `campaigns:mutate` updating `end_date_time` (mask `end_date_time`),
or `start_date_time` and `end_date_time` together, in the 'yyyy-MM-dd HH:mm:ss' form the create sends
(`StartDateTime` 00:00:00, `EndDateTime` 23:59:59). Sent idempotent (bounded 429 retries); a failure
after a retry, a transport failure, or a 2xx with other than exactly one result, a key declared twice (`hasDuplicateKeys`)
or naming another resource is unconfirmed;
a definite 400 is `ErrScheduleRefused` (a 401/403/404, or a 400 that is only CONCURRENT_MODIFICATION, is not). `GetCustomerTimeZone` reads `customer.time_zone`, the zone
Google holds the dates in (an absent zone is `ErrCustomerTimeZoneNotReported`, a 409), and `ParseCampaignDateTime` reads a start/end in it. `Now` exposes the
client clock. Google's own rules (v23 `CampaignError`): `CANNOT_MODIFY_START_DATE_IF_ALREADY_STARTED`,
`CANNOT_SET_DATE_TO_PAST`. Not probed live; the dispatcher's gate is off by default.

## Bid strategy read and change (`bid_strategy_update.go`, G27, #954)

**Search target impression share (C27, #1093).** `GOOGLE_ADS_TARGET_IMPRESSION_SHARE_ENABLED`,
passed as `CampaignInput.TargetImpressionShare`, adds `target-impression-share` to a Search
create's set (`searchBiddingStrategiesWithImpressionShare`; `knownBiddingStrategies` is built from
it). `validateImpressionShare` requires `ImpressionShareLocation`, `ImpressionSharePercent` (1..100,
sent as `locationFractionMicros`, 65 is 650,000) and `MaxCPCBidLimit` (under `validateCPCBid`,
sent as `cpcBidCeilingMicros`), and refuses them under any other strategy. `biddingStrategiesFor`
keeps `searchBiddingStrategies`, so `PlanBidStrategyChange` refuses it as not offered. Not
probed; the probe is on #1093.

**Display viewable CPM (C27 part 2, #1104).** `GOOGLE_ADS_DISPLAY_VIEWABLE_CPM_ENABLED`, passed as
`CampaignInput.DisplayViewableCPM`, adds `manual-cpm` to a Display create's set
(`displayStrategies`), sent as `manualCpm: {}`. `CPMBid` (and `DisplayAdGroup.CPMBid` per group,
under `validateCPMBid`, the CPC bounds) is sent as each group's `cpmBidMicros`; it is REQUIRED on
every group under `manual-cpm`, and refused under any other strategy, off Display and with the flag
off (the preflight fence names the flag). The Display resume compares `ad_group.cpm_bid_micros` as
it does the CPC bid, and selects that field only when the brief carries a CPM bid. `PlanBidStrategyChange` keeps `displayBiddingStrategies`, so it is not offered
live. Not probed; the probe is on #1104.

**Demand Gen target ROAS (C8, #1002).** `GOOGLE_ADS_DG_TARGET_ROAS_ENABLED`, passed to the client
as `CampaignInput.DemandGenTargetROAS` and as the last argument of `PlanBidStrategyChange` and
`AllowedBidStrategies`, adds `target-roas` (and a target under `maximize-conversion-value`) to
Demand Gen's set (`demandGenStrategies`). Both the create and the live change send it as the
standalone `targetRoas: {targetRoas}` (`biddingPlan.standaloneTargetROAS`), the form Demand Gen
accepted for target CPA, and the live change masks `target_roas.target_roas`. Off, Demand Gen
refuses a target ROAS as before. Not probed; the probe is on #1002.

`GetCampaignBidStrategy` reads `bidding_strategy_type`, `bidding_strategy` (portfolio), the channel,
the status and the four target fields in one GAQL query (REMOVED included; identity, duplicate-key and
UTF-8 guards). It names the strategy in the create path's vocabulary: MAXIMIZE_CONVERSIONS with a
target is `target-cpa`, MAXIMIZE_CONVERSION_VALUE with one is `target-roas`. `PlanBidStrategyChange`
maps the channel to its create kind and runs `validateBiddingPlan`, so a live change follows the
create path's strategy sets and target bounds. `UpdateCampaignBidStrategy` sends one `campaigns:mutate`
with the plan's one strategy field, always masked by a leaf: `manual_cpc.enhanced_cpc_enabled`,
`target_spend.cpc_bid_ceiling_micros` (both messages have subfields, and Google refuses a
whole-message mask on an update with FIELD_HAS_SUBFIELDS), or the target leaf
(`maximize_conversions.target_cpa_micros`, `target_cpa.target_cpa_micros`,
`maximize_conversion_value.target_roas`). The leaf is omitted from the body, so a change with no target
clears it. Outcomes are
`UpdateCampaignSchedule`'s, with `ErrBidStrategyRefused`. The plan names itself in the read's
vocabulary too (`maximize-conversions` with a target CPA is `target-cpa`), so a repeat of the current
state matches and sends nothing. A strategy the channel does not offer is refused with its own sentence
listing the channel's strategies, not the create path's. Not probed live; the gate is off by default.
The probe, on a paused campaign, must switch from a different strategy into each of the five masks
(`manual-cpc`, `maximize-clicks`, `maximize-conversions` with no target, `target-cpa` on Search and on
Display, `maximize-conversion-value` with and without a target ROAS) and confirm the leaf mask selects
the new strategy. The dispatcher re-reads after every write, so a leaf mask Google accepts without
switching is reported as unconfirmed, not as written.

## Location read and change (`location_update.go`, C18 / G30, #1060)

`ListCampaignLocations` reads the campaign's LOCATION and PROXIMITY criteria (not REMOVED) and
re-checks every row: this campaign, a canonical criterion id, a `geoTargetConstants/{id}`, no location
twice. `PlanLocationChange` runs `validateGeoPlan` for the channel's create kind (country codes or
constant ids, 500 per list, no place both targeted and excluded), keeps the current exclusions when
none are given, refuses Demand Gen and a result with no targeted location and no radius target, and
diffs against the read: a gone location or one changing polarity is removed, a new one created.
`UpdateCampaignLocations` sends every remove, then every create, in ONE atomic `campaignCriteria:mutate`
(sent once, `sendNegativeEdit`'s outcome markers; a definite 400 that is not only
CONCURRENT_MODIFICATION wraps `ErrLocationsRefused`). Only an ENABLED radius target counts towards the
no-location rule.
Languages, proximity and the geo target type setting are never touched. Not probed live: the probe
must confirm a remove and a create in one request, the criterion id of a created location, and a
polarity flip (remove then create of the same place) in one request.

## Sitelink, callout and snippet read and change (`asset_update.go`, C19 / G32, #1069)

`ListCampaignExtensionAssets` reads the campaign-level SITELINK, CALLOUT and STRUCTURED_SNIPPET
`campaign_asset` links (not REMOVED) with their asset content and re-checks every row: this campaign, a
link name naming this campaign, the row's asset and field type, the content the field type needs, no
link twice. A link whose `source` is reported and is not ADVERTISER is Google's own: counted, never
removed. `PlanAssetChange` refuses a channel outside `AssetEditableTypes` (Search and Performance Max all
three, Demand Gen sitelinks only), a type the channel does not take and a type holding a paused link,
runs `validateAssetPlan` on the full new list of each type sent, and diffs by content (text,
descriptions, final URLs, header, values). `UpdateCampaignExtensionAssets` sends the new assets by
temporary id, then their links, then the old links' removes, in ONE atomic `googleAds:mutate` (sent once;
a definite 400 that is not only CONCURRENT_MODIFICATION wraps `ErrAssetsRefused`). Not probed live: the
probe must confirm the read's fields on v26, a link remove beside the creates, and that a 20-sitelink
campaign can replace one in one request.

## Search theme read and change (`search_theme_update.go`, C20 / G33, #1076)

`ListSearchThemeAssetGroups` reads a Performance Max campaign's asset groups (not REMOVED, at most
100; more is refused rather than cut), then their `asset_group_signal` rows, and re-checks every row:
this campaign, a canonical group id, a signal resource on one of those groups, exactly one of a theme
or an audience, no theme twice. `PlanSearchThemeChange` runs `validateSearchThemes` (shared with the
create in `pmax_signals.go`: trimmed, not empty, 80 characters, no case-insensitive repeat, at most
`maxSearchThemes` = 50) and diffs by exact text: a gone theme is removed, a new one created, so a change
of case is a remove and a create. `UpdateSearchThemes` sends every remove, then every create, in ONE
atomic `assetGroupSignals:mutate` (`sendNegativeEdit`'s outcome markers; a definite 400 that is not
only CONCURRENT_MODIFICATION wraps `ErrSearchThemesRefused`). Audience signals are counted, never
touched. Not probed live: the probe (on #1076) must confirm the signal read, a remove and a create in
one request, a case-only change, and a swap at the 50-theme cap.

## Ad schedule read and change (`ad_schedule_update.go`, C18 / G30, #1079)

`ListCampaignAdSchedules` reads the campaign's AD_SCHEDULE criteria (not REMOVED) and re-checks every
row: this campaign, the type, a canonical criterion id, a known day and minute enum, no interval twice.
A bid modifier Google reports as 1.0 reads as none. `PlanAdScheduleChange` runs `validateAdSchedules`
(the create's rules: overlaps, 6 per day, 42 in all, 0.1..10.0 modifiers), refuses a modifier on Demand
Gen, a channel the create does not make and an interval that is not ENABLED, and diffs by day and
window: a gone interval is removed, a new one created, and a kept one whose modifier changed is updated
in place (clearing sends 1.0; refused on Demand Gen when Google holds an adjusted interval).
`UpdateCampaignAdSchedules` sends removes, then updates (mask `bid_modifier`, as the Performance Max
device update), then creates, in ONE atomic `campaignCriteria:mutate` (`sendNegativeEdit`, whose
operation now also carries `update`/`updateMask`; a definite 400 that is not only CONCURRENT_MODIFICATION
wraps `ErrAdSchedulesRefused`). Not probed live: the probe (on #1079) must confirm a remove and an
overlapping create in one request, the in-place modifier update, and how an unadjusted interval reads.

## One ad's text read and change (`ad_text_update.go`, C17 step 2, #1101)

Google updates an ad in place through `ads:mutate` (AdService), keeping its id; only text, image,
expanded dynamic search and Gmail ads are immutable, and LFX creates none of them, so no ad is replaced.
`GetAdText` reads the campaign's status and channel, then the one `ad_group_ad` (REMOVED included)
with the responsive search, responsive display and Demand Gen multi-asset text fields; the row must
name the campaign, ad group and ad asked for. `PlanAdTextChange` takes the fields that type has
(`AdTextEditableFields`), validates only those sent with the create's rules (counts and widths per
type, `validateCreativeText`'s duplicate refusal, `resolvePins`'s fill rule, the display path rules,
the Display copy policy), and keeps only the fields that differ. `UpdateAdText` sends one update whose
mask names those fields (`responsive_search_ad.headlines`, ...), so images and URLs are untouched; a
definite 400 that is not only CONCURRENT_MODIFICATION wraps `ErrAdTextRefused`. Not probed live: the
probe (on #1101) must confirm each type's update, that a Display update keeps its images, and how
unpinned lines read.

## One ad's status, and a campaign's ads (`ad_status.go`, C17 #1021)

`ListCampaignAds` reads the campaign's status and channel, then every `ad_group_ad` of it (REMOVED
included, ordered by ad group then ad, at most 1000; more is refused rather than cut). Every row must
name the campaign, carry numeric ids and appear once, under the duplicate-key and UTF-8 guards.
`UpdateAdStatus` sends one `adGroupAds:mutate` with mask `status` for one `{adGroupId}~{adId}`, the
operation the campaign cascade already sends per ad: a definite 400 wraps `ErrAdStatusRefused`; a
retried 429, transport failure, 5xx or a 2xx that does not name the ad is unconfirmed. An
`AdGroupStatusTarget` with `NoAds` toggles the group alone, and `UpdateAdGroupsAndAdsStatus` sends no
ad mutate when no ad remains. Not probed live; the probe is on #1021.

## One ad group's status, and a campaign's ad groups (`adgroup_status.go`, C17 #1111)

`ListCampaignAdGroups` reads every `ad_group` of a campaign (REMOVED included, by id, at most 1000;
more is refused), including groups with no ad, under the same row guards as `ListCampaignAds`.
`UpdateAdGroupStatus` sends one `adGroups:mutate` with mask `status` for one group, the first stage
of the campaign cascade: a definite 400 wraps `ErrAdGroupStatusRefused`; a retried 429, transport
failure, 5xx or a 2xx that does not name the group is unconfirmed. An `AdGroupStatusTarget` with
`AdsOnly` toggles the group's ads without the group, and `UpdateAdGroupsAndAdsStatus` sends no group
mutate when every target is `AdsOnly`. Not probed live; the probe is on #1111.

## Adding a Search ad group to a live campaign (`adgroup_add.go`, C17 step 3 #1116)

`PlanSearchAdGroupAddition` validates one `SearchAdGroupAddition` by the create's rules
(`namedAdGroupNameTooLong`, `validateCPCBid`, `validateKeywords` with at least one keyword,
`validateAdSpecs` with 1-3 ads) against an empty `CampaignInput`, so short copy is refused, never
padded, and a repeated keyword is refused rather than dropped; refusals are restated without the create's "campaign creation aborted" wording.
`AddSearchAdGroup` runs `createAdGroupAndAd` for that one plan: the group PAUSED, its ads ENABLED
inside it (`adGroupPlan.adsEnabled`; the create leaves it false, so its ads stay PAUSED), then its
keywords. A definite 4xx on the group (not 401 or 403) wraps `ErrAdGroupAddRefused`, and a group
mutate never sent (context done first, request not transmitted) wraps `ErrAdGroupAddNotSent`; any
other failure is an
`AdGroupAddIncompleteError` carrying the confirmed `AdGroupResult`. `ListCampaignSearchAdFinalURLs`
reads the distinct final URLs of the campaign's non-REMOVED responsive search ads. Not probed live;
the probe is on #1116.
