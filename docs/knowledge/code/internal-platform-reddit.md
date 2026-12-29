---
type: "Go Package"
title: "internal/platform/reddit"
description: "Reddit Ads API v3 client: OAuth2 token refresh, Campaign -> Ad Group -> Ad creation (can AUTHOR a promoted image post from an image URL, or promote a supplied post URL), the campaign status toggle, campaign-level budget (goal_value) write and ad-group manual bid (bid_value) write, campaign metrics reads built to Reddit's public OpenAPI spec (gated pending a live-account run), the project-scoped audience and keyword performance reads (GENDER, COUNTRY, COMMUNITY and KEYWORD report breakdowns through one shared reader, same gate), and ad-account discovery (businesses, then each business's ad accounts)."
resource: "internal/platform/reddit"
tags:
  - platform-client
  - reddit
  - reddit-ads
  - oauth2
  - go-package
  - metrics
timestamp: "2026-10-05T00:00:00Z"
---

# internal/platform/reddit

Package reddit provides a Go client for the Reddit Ads API v3, porting the
upstream TypeScript `reddit-ads.service.ts` client. Credentials and account
configuration are injected via `NewClient`; the client never reads the process
environment.

Authentication uses OAuth 2.0 refresh-token exchange with a cached access token
and an expiry buffer (refresh shortly before the stated expiry). The token
endpoint and API base URL are overridable via functional options for `httptest`.

A resource-server **401 invalidates the cached access token**, on the STATUS LINE and before
the response body is read. Expiry alone is not enough: a revoked or rotated token keeps its
advertised `expires_in`, so the fast path would go on serving it long after the platform
started rejecting it. That only became reachable once the dispatcher began caching CLIENTS
across operations — a client rebuilt per operation started with an empty cache, so one
rejection cost one failure. Reading the body first would buy no accuracy (a 401 is a 401
whether or not its body arrives) and would hold the rejected token available to every
concurrent caller for the rest of the attempt timeout, so the unreadable and oversized arms
need no guard of their own.

**`WithCallerScopedTokenRefresh()` opts one client out of that detach.** Detaching is right for a
client that OUTLIVES a request and is shared by many: one caller's cancellation must not tear down
a refresh the other waiters are parked on, and the token it produces is reused long after that
caller is gone. Neither reason holds for the client `resolveRedditClientWithCredsCache`
builds on its cache-bypassing probe branch and drops — nothing else will ever read its cache, so the detached refresh buys
nobody anything while it OUTRUNS its caller, running on `redditRequestTimeout`, which is longer than the bound
`ProbeConnection` puts on the whole probe. Cancel the probe and the goroutine, its socket and its
file descriptor stay alive to finish work whose result is already unreachable, per probe, on every
connection. With the option set, the leader's refresh stays derived from the calling context
instead. It is safe ONLY on a client no other caller shares; on a shared one it reintroduces
exactly the tear-down the single-flight exists to prevent. `token_refresh_scope_test.go` asserts
both directions — that the option cancels the in-flight token request and that the default does
not — because flipping the default would be as much a regression as the leak.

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
on the CURRENT leader path it is NOT reachable. `refreshToken` sets `inflight.token`, retracts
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

`CreateCampaign` drives the Campaign -> Ad Group -> Promoted Post (Ad) hierarchy,
creating everything PAUSED with a lifetime budget and objective-aware bid params.
It normalizes geo targets once (trimmed, uppercased) so the ad-group label,
targeting, and region derive from a single source of truth, and computes the
start time up front so a same-day (past midnight-UTC) start is nudged to
now+buffer before the campaign POST. On that same flight it applies Reddit's $5 daily
minimum (`budget_floor.go`, #703) before any request: a lifetime budget must be at least
$5 × the flight's length in days (start_time to end_time, fractional, end date exclusive) and
a daily budget at least $5; anything less is a `PreflightRefusal` naming the smallest budget
that passes. `ValidateBudgetFloorDates` derives the same flight from the request's dates for
the dispatch preflight, which answers it as a synchronous 400. No separate lifetime minimum
is enforced, since none is confirmed. Post URLs are validated by parsing the URL
authority (`reddit.com`/`redd.it` and subdomains only) to prevent host spoofing,
and UTM parameters are merged into the URL query while preserving any fragment.

Supplied subreddit names (`r/golang` or `golang`) are sent to the ad-group
`communities` targeting field as NAMES with the `r/` prefix stripped (and
case-insensitive duplicates removed) -- Reddit's Ads API targets communities by
name, not `t5_` ID, and rejects `t5_` values as "invalid communities". This
matches the reference TS implementation, which sends the stripped names
directly.

TWO targeting dimensions can be rejected wholesale, and both are handled by one
retry. Communities are rejected when a subreddit name does not resolve;
`interests` are rejected because Reddit wants opaque ids (`technology_v3`) while
the brief generator produces human labels ("Machine Learning"), so in practice
every AI-generated brief sends values Reddit refuses. Either rejection returns a
400 that would otherwise ORPHAN the PAUSED campaign created moments earlier.

`baseTargeting` deliberately carries NEITHER dimension and is the retry payload;
`optionalTargeting` adds both for the first attempt. A 400 naming either one
therefore drops BOTH on a single retry rather than chaining two — retrying per
dimension sends a second doomed request, and every extra ad-group POST is another
chance to create one nothing points at. The Steps trail distinguishes what Reddit
REJECTED from what was proactively dropped alongside it, because an operator
re-adding targeting by hand needs to know which is which, and the two are re-added
in different places in Reddit Ads Manager.

This makes the failure SURVIVABLE, not the targeting correct: a campaign whose
interests and communities were dropped runs on keywords and geo alone. Resolving
labels to Reddit's ids is tracked separately (LFXV2-3261).

A conversion pixel is required by Reddit on EVERY campaign create, not only for
the `conversions` objective its documentation describes. It is read from the
CONNECTION (`conversion_pixel_id`, migration 000025) rather than per campaign,
because it identifies the advertiser: one pixel per ad account, the same for every
campaign created through it. A per-campaign value still overrides when present. A
create with none configured is refused BEFORE any upstream call, with a message
naming the connection — an operator reading it is looking at the campaign they
were editing, which is not where the fix lives.

Because create calls are mutating and paid, a FAILED create is classified by
whether the request may have reached Reddit. `isPreSendDialError` reports a Do
error as pre-send (request definitely NOT sent → clean not-created failure) ONLY
for proofs that no bytes left the client: DNS resolution failure, and
connection-refused/no-route/network-unreachable dial failures. NO TLS error is
treated as pre-send (matching the merged Meta client): a TLS error is not a
reliable pre-send proof for an arbitrary caller-supplied transport — a custom
transport can enable renegotiation, and a wrapping/retrying `RoundTripper` can
surface a `*tls.CertificateVerificationError` or `tls.RecordHeaderError` while
reading a response after forwarding the POST — so both flow to the UNCONFIRMED
path. Redirect following is still force-disabled on every client used, including
one supplied via `WithHTTPClient`: `NewClient` builds a fresh `*http.Client`
carrying the caller's reusable exported fields (`Transport`, `Jar`, `Timeout`) with
`CheckRedirect: noFollow`, rather than mutating the caller's client. The rebuild
depends only on `http.Client`'s documented exported fields (layout-independent) and
never mutates the caller's client, so the override is unconditional — which keeps
3xx handling well-defined. Failures that
prove NEITHER pre-send NOR rejection are treated as UNCONFIRMED (may have been
applied): a 3xx on a MUTATING request (it reached a responder and may have
committed before redirecting — a 3xx on a GET is not a create), a
mid-flight/`Do`-time context error (the per-attempt timeout wraps the whole round
trip, so it can fire after the POST reached Reddit), and a read/decode failure on
a 2xx body are wrapped as `transportError`; a 5xx status is returned as an
`apiError` and classified by status. `createOutcomeAmbiguous` treats all of these
as "may exist", so callers require verification before a manual retry. A definite
4xx is NOT UNCONFIRMED — Reddit received and REJECTED the request, so nothing was
created and the caller gets a clean failure.

**429 is the exception, and it is not a definite 4xx.** A throttle is not a
semantic rejection: Reddit received the request and shed it, which says nothing
about whether the mutation committed first. Every path that can surface one is
therefore UNCONFIRMED — the exhausted retry, the over-cap `Retry-After` abort,
and a context cancelled inside the backoff sleep. This matches the Meta client,
which documents the same reasoning.

**CREATES DO NOT RETRY A THROTTLE, and that is a separate rule from the
classification above.** Classifying the exhausted outcome describes the error a
caller finally sees; it says nothing about what happened inside `request`, and
there the automatic retry was itself the duplicate — a 429 on a create may
already have made the campaign, and the retry makes a second one before any
classification runs. Measured rather than reasoned: with retries enabled a
throttled create is sent FOUR times.

So the five non-idempotent POSTs — campaign, ad group and its community
fallback, ad, promoted post — go through `requestNoThrottleRetry`, while every
read and PATCH keeps the backoff, because retrying those is safe and is what
the backoff exists for. Meta reached the same split first: its `doCreate`
passes `retryThrottle=false`.

Two tests hold it, and they cover different things. One counts REQUESTS on a
throttled create, since an assertion on the returned error passes whether the
retry ran or not. The other reads the source for `c.request(ctx,
http.MethodPost` call sites, because the behavioural test invokes the helper
directly and would stay green if a call site were switched back — and the
guarantee depends entirely on which helper each site picked.

## Authoring a promoted post (brief -> servable ad)

`CreateCampaign` can create the ad's creative itself, so a caller can go from a
brief to a servable ad without first hand-making a post in Reddit Ads Manager —
the parity path with the Google/Meta clients (which author their own creatives).
There are two ways an ad gets a creative, and an explicit post always wins:

- **`PostURL` supplied**: the given post is validated (`extractRedditPostID`) and
  promoted as-is. `ImageURL`/`CallToAction` are ignored.
- **`ImageURL` supplied, no `PostURL`**: the client AUTHORS an IMAGE post via
  `POST /profiles/{accountID}/posts`, then attaches its `t3_` id as the ad's
  `post_id`. Reddit's profile id IS the ad-account id (`t2_...`). Reddit marks
  this endpoint **legacy** (superseded by the structured-post job flow); not
  migrated, recorded so the next editor knows.

Reddit has NO LINK post type and will not auto-fetch an image from the
destination, so authoring requires an image URL; Reddit INGESTS that image at
post-create time and re-hosts it to `i.redd.it` (there is no separate
media-upload step). The post body is
`{"data":{"type":"IMAGE","headline":..,"allow_comments":false,"content":[{"media_url":..,"call_to_action":..,"destination_url":..}]}}`.

**`allow_comments:false` disables comments, and that is ALL Reddit documents it to
do.** An earlier version of this page said it marked the post promoted-only and
kept it out of feeds. That is two claims and both fail: the causal one is
**contradicted** (a separate PATCH exists purely to flip `allow_comments` on an
existing post — if it governed dark status, that PATCH would toggle a live ad
between hidden and public), and "the endpoint inherently creates promoted-only
posts" is **undocumented** (no visibility, publication or distribution field
exists on the create body or the GET that reads a post back). Reddit's "promoted
posts are only placed in feeds" wording belongs to the SELF-SERVE
promote-an-existing-post flow and does not transfer. Nothing in the client relies
on the post being invisible; see the ordering note below.

`call_to_action` must be one of Reddit's title-case labels (e.g.
"Learn More", "Sign Up", "Buy Tickets"); the client accepts a case-insensitive
value and resolves it to Reddit's exact label against `redditCTAs` (captured live
from the API; a caller typo fails locally with the accepted set named).
`destination_url` is the SAME UTM'd click URL the ad's `click_url` uses
(`buildRedditUTMURL`), so the post and ad agree on the landing URL. The headline
is the first ad variant's headline, else the event name, capped at
`maxRedditHeadlineRunes` (300).

The authored post's image URL, CTA, and headline are validated UP FRONT (before
any mutating call), so a bad value fails fast rather than after paid resources
exist. The post itself is created BEFORE the paid campaign (`Step 1.5`), and the
argument for that ordering is the **billing asymmetry**, not invisibility: an
unattached post carries no spend of its own while a campaign does, so a
post-authoring FAILURE degrades to a campaign + ad group with NO ad rather than
orphaning a PAID resource. Because a stray post's visibility is undocumented
rather than known-benign, it is treated as a stray to REMOVE: every arm where a
post may exist tells the operator to DELETE a post not attached to an ad, which is
correct whether or not the post is distributed.

A caller context cancellation during authoring is fatal, but only in conjunction
with ambiguity: `ctx.Err() != nil && createOutcomeAmbiguous(err)` returns a
name-carrying PARTIAL result so `Dispatch` RETAINS the claim (release keys on
`result == nil` alone, and the request layer wraps ctx errors as `transportError`
because a ctx error from `Do` can fire after the POST reached Reddit — so
`(nil, err)` there released the claim on a post that may exist and a retry
duplicated it). A non-ambiguous cancellation still aborts with `(nil, err)`.
Every NON-cancellation failure, including a plain 5xx, stays non-fatal and
degrades. The degrade step reports ONLY the HTTP status, never the error body
— a reflective Reddit validation error can echo the `destination_url` (which
carries the caller's permitted secret-bearing query params).

That degraded outcome is NOT the same as the missing-`PostURL` state, and must not
be recorded as one. With no `PostURL` and no `ImageURL` the caller never asked for
an ad, so `AdWarning` stays empty and the campaign is a clean `created`. When
`ImageURL` WAS supplied, an ad was requested and does not exist, so authoring sets
`AdWarning` (seeding the same field the ad-create path uses) and the dispatch
adapter persists `created_degraded`. Leaving it empty made a no-ad campaign
persist as a clean success, and because `created` is terminal the orchestrator's
idempotency check then refused to re-dispatch it — the campaign was permanently
ad-less while every status an operator could see said it had succeeded.

Authoring classifies its failure with the SAME three-way rule **and the same arm
order** as the ad-create path, so an operator is never told to take a manual action
that could duplicate a post Reddit already holds. `createOutcomeAmbiguous(err)` is
asked FIRST; `errors.As(err, &apiErr)` is used only to EXTRACT the status for the
message, never to select the arm. The order is load-bearing because the two are not
disjoint: `createOutcomeAmbiguous` returns true for an `*apiError` carrying a 5xx or
a mutating 3xx, so testing the type first swallows both into the "Reddit rejected
it" arm and tells the operator to author a post that may already exist.

**`Steps` is read as a RUNBOOK, so its arms must not contradict each other.** Three
defects on this path were one surface: (1) Step 4's generic ad guidance still fired
after an authoring failure — on the ambiguous arm it said "create the ads" while
`AdWarning` said the post may exist and to verify first, and its "No ad variants or
post URL provided" wording was false whenever `Variants` were supplied; (2) the
definite-failure arms omitted the campaign/ad-group context, so an operator
following them literally builds a SECOND campaign while the first sits PAUSED and
orphaned; (3) nothing said to delete a stray post. Step 4 now emits nothing when
an authoring failure was recorded (guarded at the variant-LISTING level, which is the arm that
actually fired), and the ambiguous arms say DELETE.

**The campaign-state context is DEFERRED, not stated at Step 1.5.** Fixing (2) by
writing "campaign + ad group created (PAUSED)" into the Step 1.5 arms replaced a
missing-context defect with a premature-claim one — the same class, since Step 1.5
runs BEFORE the campaign POST (Step 2) and the ad-group POST (Step 3). The claim
became true only when both creates went on to succeed; on an ambiguous campaign
create the persisted runbook asserted both resources existed directly above
`"a PAUSED campaign may exist"`, and told the operator to attach an ad to a campaign
that may never have been created.

So the Step 1.5 arms confine themselves to the POST that actually happened
("continuing without an ad"), and a single step naming the real ids
(`Campaign <id> and ad group <id> were created (PAUSED)…`) plus an `AdWarning`
suffix are appended at **Step 4**, for an outcome row marked `CampaignContext`. Reaching Step 4 is
the proof the claim holds: every path between the campaign POST and it returns
early — ambiguous partial, malformed 2xx, definite failure, and the ad-group
equivalents — so control arrives only when both ids are decoded non-empty and both
resources are PAUSED. **A runbook sentence must be emitted from a point where its
claim is already known, not from where it is convenient to write.**

  - **UNCONFIRMED** — anything `createOutcomeAmbiguous` accepts: a `transportError`
    from an in-flight failure, a 2xx whose body carried no `data.id` (which
    `createPromotedPost` wraps as one precisely because the post may exist), or an
    `*apiError` with a 5xx / mutating 3xx. Verify BEFORE authoring again.
  - **FAILED** — an `*apiError` that is not ambiguous, i.e. a definite 4xx OTHER
    THAN 429. Reddit received and rejected it, so no post exists and the operator
    can remediate directly. A 429 is UNCONFIRMED, not failed: it means the request
    was shed, not refused.
  - **Pre-send** — the `default` arm (token refresh, body encode, request build, a
    refused/unresolvable dial). A new non-`apiError` shape must be checked against
    `createOutcomeAmbiguous` before it lands here.

**One outcome table (#173).** Every way the promoted-post leg ends — Step 1.5 authoring and
Step 4 ad create — is one row of `promoOutcomeRows` in `promo_outcome.go`: outcome class →
result shape (and so the persisted status: `not_created`, `pending`, `created_degraded` or
`created`), the exact `AdWarning`, the runbook step (with an HTTP-status variant), and whether
the deferred campaign-context sentence is rendered at Step 4. `classifyAuthorFailure` and
`classifyAdFailure` share one ordered rule (caller cancel + ambiguous → in flight; other cancel
→ before send; ambiguous → unconfirmed; `*apiError` → rejected; else pre-send). `CreateCampaign`
only classifies and renders; it no longer carries the AdWarning and runbook strings (the returned
error texts and the ad-created step are still built inline). Four rounds on PR #158 each fixed
one arm and broke another; `TestReddit_PromoOutcomeTable` (internal/dispatch) now drives every
row end to end through the real dispatcher against a fake Reddit, asserts each expectation as a
literal, and fails when a row has no scenario or a row's `Persisted` column disagrees with what
the dispatcher writes. The ordering invariant of the issue's second comment (deterministic
checks before the first mutating call) is pinned separately by
`TestCreateCampaign_DeterministicFailuresAuthorNoPost`.

The dispatch adapter SANITIZES
both `PostURL` and `ImageURL` (reduced to scheme+host) before snapshotting the
config, since a signed image URL can carry a secret and `config_snapshot` is
stored unencrypted. Since #245 it also runs the variants' `Headline`/`Body` and the
other caller strings through `sanitizeSnapshotText` (`redditSnapshotConfig`, see
[internal/dispatch](internal-dispatch.md)); the client receives the full values.

## Subreddit and keyword ad groups (#804)

A create with BOTH subreddits and keywords makes one ad group per targeting type, so each can be
measured and optimised on its own: the subreddit ad group first (`… | Intent | Communities`:
communities, interests and everything else but the keywords), then the keyword ad group
(`… | Intent | Keywords`: `baseTargeting`, keywords and no communities or interests). Both keep the
geo, placement, demographic, audience and exclusion targeting, and both get the same ads: the
same post, or every authored variant post (authored once). A create with only one of them keeps
the one ad group named `… | Intent | Communities + Keywords`, byte for byte as before. The budget
is the campaign's (CBO), so nothing is split.

Rejected communities on the subreddit ad group are NOT retried without them, as the single ad
group is: that retry would target by geography alone and widen spend. The subreddit ad group is
left out with a step saying so, and the keyword ad group still serves (not degraded). When only
the interests are rejected, the subreddit ad group is retried once with its communities and
without the interests, which stays community-narrow. If that retry then refuses the communities, the subreddit ad group
is skipped as above. If an ad fails to author, the runbook step
names both ad groups and says the same ad goes in each.
A refused keyword ad group returns the partial result with the subreddit ad group's id.

**Negative keywords at create (#901).** `CampaignInput.NegativeKeywords` are sent as
`targeting.excluded_keywords` beside the keywords, in `baseTargeting`, so the single ad group and
its interests retry carry them. A create with negatives and no keywords, with subreddits (it would
split, and the subreddit ad group would keep serving on the excluded terms), or with more than
`MaxExcludedKeywords` is a `PreflightRefusal` before any request. The steps report
"N negative keywords" on the targeting line. The dispatcher (`reddit_negative_keywords_create.go`) gates the field on
`REDDIT_NEGATIVE_KEYWORDS_AT_CREATE_ENABLED` and applies the add-negative-keywords batch rules
(Broad only, 1..60). Not verified live: no create has sent `excluded_keywords`.

`CampaignResult.AdGroups` lists each ad group (name, id, targeting type, its ad ids), appended
before its POST so a partial names it; `AdGroupID`/`AdGroupName` are the first, `AdIDs` every ad
of a split create, and `VariantAds` the first ad group's variant outcomes. Readers: see the status
toggle below and the keyword and bid levers in `internal/dispatch`.

## Single-entity paths and the account check (cs#800)

Reddit Ads API v3 serves ONE campaign, ad group or ad only at the top level —
`GET`/`PATCH /campaigns/{id}`, `/ad_groups/{id}`, `/ads/{id}` (Reddit's reference:
`ads-api.reddit.com/docs/v3/api/get-campaign`, `/update-campaign`, `/update-ad-group`). Only
collection create and list are account-scoped (`POST`/`GET /ad_accounts/{account}/campaigns`,
`/ad_groups`, `/ads`, and `/reports`). Every single-entity call here used to address
`/ad_accounts/{account}/{entity}/{id}`, which answered 404 in prod on 15 Dec 2026 (the settings
read of an LFX-created campaign, cs#800) — so the settings readback, budget and bid edits,
keyword targeting, adoption, and pause/resume (which since cs#806 walks every ad group) could not
work.

`entity_account.go` holds the replacement. `entityPath` builds `/{entity}/{id}` behind the same
letters/digits/underscores guard (the connection's account id is still validated: it is what the
answer is checked against). With no account segment in the path, ownership is CHECKED instead of
implied, and fails closed:

- **Reads** (`GetCampaignSettings`, `GetCampaignBudget`, `GetCampaign`, `GetAdGroupBid`,
  `GetAdGroupTargeting`) refuse an entity whose `ad_account_id` is not exactly the connection's
  account — another account, or none reported — with an `EntityAccountError`
  (`errors.Is(err, ErrEntityAccountMismatch)`; `Reported` is `""` when none was). The Reddit
  dispatchers map a REPORTED foreign account to the same domain errors their old "compared when
  reported" checks returned (`ErrCampaignAccountMismatch` for budget, bid and adoption,
  `ErrCampaignUpstreamIdentityMismatch` for the settings readback); an unreported one is an
  ordinary read failure. A toggle whose ownership read finds a foreign account is `ErrCampaignAccountMismatch` (409,
  definite). An ad group under another account is the targeting levers'
  `ErrKeywordTargetingUnaddressable` and the bid lever's `ErrBidUnwritable` (409). Every read
  that authorizes on `ad_account_id` runs `identityjson.Check` over the raw body first, so a
  duplicated `ad_account_id` or `data` key cannot resolve last-wins.
- **Writes** (`UpdateCampaignBudget`, `UpdateAdGroupBid`, and `updateEntityStatus`, which every
  status toggle goes through) first make an ownership read (`verifyEntityAccount`:
  `GET /{entity}/{id}`, raw body through `identityjson.Check`, id echoed, `ad_account_id` the
  connection's) and send nothing unless it
  passes. A failed ownership read — even a 5xx or transport failure — is a `preWriteReadError`,
  which `IsOutcomeUnconfirmed` reports as DEFINITE: no write was sent. An ACTIVATE cascade
  confirms EVERY node (ads, ad groups, campaign) before its first PATCH, so a foreign node is
  refused with nothing activated. On the pause cascade a
  child's failed ownership read after the campaign was paused is still a `partialCascadeError`
  (unconfirmed), as any child failure there is. The budget and bid 2xx echoes are also checked for
  a foreign `ad_account_id` (UNCONFIRMED). The keyword-targeting writes
  (`RemoveAdGroupKeywords`, `AddAdGroupExcludedKeywords`) make no read of their own: the `base`
  `GetAdGroupTargeting` returns records the account it confirmed, and a write refuses a base for
  another ad group or another account before any request; their 2xx echo is checked for a
  foreign `ad_account_id` too (UNCONFIRMED).

Cost: every write is one extra GET; a pause of a campaign with N ad groups and M ads makes
2·(1+N+M) requests. **Not yet run against the live API**: that a top-level single-entity read
reports `ad_account_id` (Reddit's v3 Campaign, AdGroup and Ad objects carry it); if one does not,
the read and the write are refused rather than trusted.

## Campaign status toggle

`UpdateCampaignAndChildrenStatus(ctx, campaignID, adGroupID, adID, status)` pauses/resumes a
campaign AND cascades to its child ad group + ad (it delegates to
`UpdateCampaignTreeStatus(ctx, campaignID, adGroupIDs, adIDs, status)`, which takes every ad of a
one-ad-per-variant create, #549 gap 6, and every ad group of a create that split subreddits and
keywords, #804, and applies the same ordering to each: activate lifts every ad, then every ad
group, then the campaign; pause flips the campaign first), because the create path PAUSES all three
entities — toggling only the campaign to ACTIVE would leave the ad group/ad PAUSED and the
campaign would not serve. Each entity is set via `PATCH /ad_accounts/{accountID}/{entity}/{id}`
with `{"data":{"configured_status": "ACTIVE"|"PAUSED"}}` — the same envelope + `configured_status`
field the create path sets (`configured_status` is the advertiser-set state, distinct from the
read-only `effective_status`). The cascade ordering is STATUS-DEPENDENT so a partial failure
never leaves paid delivery running unattended: on ACTIVATE it lifts the children first (ad, then
ad group) while the campaign gate is still PAUSED and gates them, then flips the CAMPAIGN gate
LAST — a child failure before the gate flip leaves nothing serving; on PAUSE it flips the CAMPAIGN
gate FIRST (delivery stops immediately), then the children. Two edge cases:
ACTIVATING requires the FULL servable tree: it is REFUSED before any PATCH when EITHER the ad
group id OR the ad id is missing (a reddit create can land a campaign + ad group but no ad — the
no-`PostURL` path returns AdCount 0 / empty AdID — yet still persist as "created"; activating it
would leave nothing to serve, so the caller must not persist "active"). The refusal returns
`domain.ErrCampaignNotProvisioned` (→ 409, a client/state error; the platform is never called).
PAUSING with no child id is fine (pausing the parent already halts delivery) and toggles the
campaign alone. On PAUSE (campaign-gate-first), if the campaign PATCH commits but a later child
PATCH fails, the result is a `partialCascadeError` whose `Unconfirmed()` is true (via
`IsOutcomeUnconfirmed`), so the service reports 503-unconfirmed ("verify before retry") rather than
"not modified" — a retry re-runs the idempotent cascade. (On ACTIVATE, children-first, a child
failure occurs BEFORE the campaign gate opens, so nothing is serving and it is a plain error, not
a `partialCascadeError` — `partialCascadeError` is PAUSE-only.) `StatusActive`/`StatusPaused`
are the two accepted values. Every id is validated with the letters/digits/underscores guard
(rejecting `/`, `?`, `#`) before interpolation. A PATCH is idempotent, so `request()` may
safely retry it on a 429. (`UpdateCampaignStatus(ctx, campaignID, status)` toggles the campaign
alone and is retained as the per-entity building block / for callers with only a campaign id.)
The child ids are read from the persisted `CampaignResult` (`adGroups`, else `adGroupId`; `adIds`
and each ad group's `adIds`, else `adId`) by the reddit dispatcher's `ToggleStatus`, which now
receives the full persisted `*model.Campaign`. `CampaignResult.AdGroups` (`AdGroupResult`: name,
id, targeting type `communities`/`keywords` or empty, ad ids) lists every ad group a create made;
`AdGroupID`/`AdGroupName` stay the first one (#804).

`CampaignResult` also carries `accountId` (LFXV2-3050), stamped from `c.account.AccountID` at
every construction site including the partial-result paths, so the dispatcher's provenance guard
can refuse a toggle or metrics read whose connection has since been re-pointed to another ad
account. Reddit has NO recoverable fallback for it: `redditUrl` is the bare
`https://ads.reddit.com` constant and never carried an account, so a row written before this
field existed records no provenance at all and is treated as "unknown, proceed". See
`internal-dispatch.md` for the guard itself.

## Campaign budget write (LFXV2-2665)

`budget_update.go` backs `RedditDispatcher.WriteBudget` (see
[internal/dispatch](internal-dispatch.md) for the guard order). The budget this service sets is
the one `CreateCampaign` sets: `goal_value` on the **campaign**, in integer micro-units of the
account currency, under `goal_type: "LIFETIME_SPEND"` (or `"DAILY_SPEND"` for a create with
`budgetType: "daily"`, #549 gap 9) with `is_campaign_budget_optimization: true`. The ad group
carries no budget.

- `BudgetMicros(amount)` — the create path's own bound (`redditMaxBudgetUSD`) and rounding
  (`toMicrodollars`), refusing an amount that rounds to zero. Refusals wrap
  `ErrBudgetAmountInvalid` and carry a client-safe sentence via `BudgetAmountReason`, the same
  split the Meta and LinkedIn clients make.
- `GetCampaignBudget(ctx, campaignID)` — `GET /campaigns/{campaignID}` (top-level, cs#800),
  a pure read that refuses a campaign not reported under the connection's account. Returns `goal_type`, `goal_value` (a present-but-unreadable value sets
  `GoalValueUnparseable` rather than reading as absent; a fractional value is never truncated),
  `is_campaign_budget_optimization` (nil when unreported — never assumed on) and
  `ad_account_id`. A 404 is `(nil, nil)`; a 2xx naming another campaign id is an error.
- `UpdateCampaignBudget(ctx, campaignID, micros)` — `PATCH /campaigns/{campaignID}`
  (top-level, cs#800) with exactly `{"data":{"goal_value": <micros>}}`, the same resource and
  envelope as the status toggle, after the `verifyEntityAccount` ownership read; a 2xx echo naming
  another `ad_account_id` is UNCONFIRMED. Never sends `goal_type` or a
  schedule field. Through `request()`, so a 429 is retried (setting the same amount converges)
  and an exhausted throttle is UNCONFIRMED. The 2xx echo is checked: another campaign id, another
  or unreadable `goal_value`, or a non-object `data` is an UNCONFIRMED `transportError`.

Both ids are checked with the letters/digits/underscores guard before interpolation
(`ErrInvalidAccountID` / `ErrInvalidCampaignID`), so no request is built for an unsafe id.

**Confidence.** Verified in this repo: the budget's location and units (the create body), the
`/campaigns/{id}` PATCH resource (the toggle; top-level since cs#800), and `goal_value` in micros (the
create body and the monitor read's `goal_value/1e6`). **Not verified against a live account or
the published spec** (Reddit's OpenAPI document could not be fetched from this environment): the
single-campaign GET on that path, whether it reports `is_campaign_budget_optimization` and
`ad_account_id`, the `DAILY_SPEND` token, and the PATCH response's echo shape. Each fails closed
— an unreported CBO flag or `goal_type` is refused 409, a mismatched echo is UNCONFIRMED.

## Ad-group bid write (LFXV2-2665)

`bid_update.go` backs `RedditDispatcher.WriteBid`. A Reddit ad group bids through `bid_strategy`
(BIDLESS, MANUAL_BIDDING, MAXIMIZE_VOLUME, TARGET_CPX), `bid_type` (CPC, CPM, CPV, ...) and
`bid_value` in micro-units; only MANUAL_BIDDING pays the `bid_value` given. **An automatic create
sends `bid_strategy: "BIDLESS"` on the campaign and the ad group**, so every such campaign is refused by the dispatcher until an operator switches BOTH the campaign's bid strategy (Campaign Budget Optimization is on unless the create set `AdGroupBudgets`, so the ad group must match it) AND the ad group to `MANUAL_BIDDING` in Reddit Ads Manager — the adapter checks the campaign first, then the ad group.
The field names and enum follow the OpenAPI document this package already cites
(`https://ads-api.reddit.com/api/v3/openapi.json`); it could not be re-fetched when this was
written (the host refuses automated fetches), so the guards fail closed on anything they do not
recognize.

- `BidMicros(amount)` — positive, finite, at most `redditMaxBid` (1,000,000), rounded like
  `BudgetMicros`, refused if it rounds to zero; refusals are `ErrBidAmountInvalid` with a sentence
  (`BidAmountReason`).
- `GetAdGroupBid(ctx, adGroupID)` — `GET /ad_groups/{id}` (top-level, cs#800); a pure read; 404
  → `(nil, nil)`; an answer for another ad group, or for an ad group not reported under the
  connection's account, is an error; an id that cannot address a path is
  `ErrInvalidAdGroupID` before any request.
- `UpdateAdGroupBid(ctx, adGroupID, micros)` — PATCH of the same path naming ONLY `bid_value`
  (never `bid_strategy`/`bid_type`), with `UpdateCampaignBudget`'s 429-retry and echo checks
  (another ad group or another `bid_value` in a 2xx → UNCONFIRMED). Only a definite 400 carrying
  a STRUCTURED field error, `{"error":{"fields":[{"field":"bid_value"}]}}`
  (`bidValueFieldError`), is a `bidAmountError` with this package's own sentence; a body that
  mentions `bid_value` anywhere else (a strategy race, an echoed payload) stays a definite
  refusal. The PATCH goes through `requestCounted` (`request()` plus the number of 429s retried;
  every other caller keeps `request()` unchanged), and ANY failure after a retried 429 is a
  `retriedUnconfirmedError` (UNCONFIRMED) before any amount mapping — the 429'd attempt may have
  applied. Known gap, the budget write only: `UpdateCampaignBudget` still classifies a definite
  4xx after a retried 429 as definite.
- `CheckAdGroupID(id)` — the path guard alone, so the dispatcher refuses a corrupt recorded id
  before its first request. `GetCampaignBudget` now also reports the campaign's `bid_strategy`
  (`CampaignBudget.BidStrategy`), which the bid write needs under CBO.

## Metrics reads — contract from Reddit's public OpenAPI spec (LFXV2-3282)

`GetCampaignMetrics(ctx, campaignID, window)` reads impressions, clicks, and spend for a
campaign. **It is unreachable in a default deployment**: the dispatcher above it
(`RedditDispatcher.ReadMetrics`) is gated on `REDDIT_METRICS_ENABLED == "true"` and otherwise
returns `domain.ErrMetricsUnsupported`.

The request and response shapes come from Reddit's **official public OpenAPI document**
(`https://ads-api.reddit.com/api/v3/openapi.json`, linked as "Download Specs" from
`https://ads-api.reddit.com/docs/v3/`), operation `POST /ad_accounts/{ad_account_id}/reports`,
schemas `Report` and `ReportMetric`. Reddit's own introduction states the Ads API "is open to
all developers and does not require allowlisting or approval from Reddit to access".

**This supersedes the LFXV2-2995 BLOCKED finding**, which recorded that Reddit published no
public documentation for v3 reporting and that the shape here was a guess inferred from this
client's own conventions. That finding is no longer accurate. Reading the spec falsified five
of the six things previously guessed:

| Element | Previous guess | Spec |
| --- | --- | --- |
| Path + method | `POST /ad_accounts/{id}/reports` | correct — the one guess that held |
| Campaign scoping | `campaign_ids` array | `filter` string DSL, `campaign:id==<id>` |
| Field names | lowercase `impressions`, `clicks`, `spend` | UPPERCASE enums `IMPRESSIONS`, `CLICKS`, `SPEND`, `CAMPAIGN_ID` |
| Response `data` | bare array of rows | object with a `metrics` array (plus `pagination`) |
| `spend` | decimal-currency string, scaled by 1e6 | `int64` already in **microcurrency** |
| `starts_at`/`ends_at` | bare `YYYY-MM-DD` | `YYYY-MM-DDTHH:00:00Z`, hourly granularity only |

The request schema sets `additionalProperties: false`, so the previous `campaign_ids` key
would have been rejected outright. `spend` being microcurrency (not a decimal string) is the
correction with the largest blast radius: the old code multiplied by 1e6, which against the
real contract would have reported every spend figure one million times too large had it
decoded at all. Note "microcurrency" means the **ad account's own billing currency**, which
this client does not read — `CostMicros` is therefore micros of an unspecified currency, as it
is for X, and must not be summed across platforms.

`CAMPAIGN_ID` is requested as a **field and as a breakdown** (`campaignReportBody`, shared with
the account monitor). The spec alone suggested the field was enough. But a live read on 23 Nov
2026 (#167) showed that, with the `filter` and no breakdown, Reddit aggregates the window into
one row **without** `campaign_id`, so every row failed the provenance check. `time_zone_id` is
omitted. The spec says it defaults to UTC, but the live read matched Fivetran's
account-time (America/New_York) daily totals exactly, so Reddit appears to apply the ad
account's time zone.

**Verified live (#167):** `cmd/verify-metrics`, run in the dev cluster against the LF system
account, read campaign 2577406841688564185 over `last_30_days` as 505,751 impressions, 1,365
clicks and 8,190,455,770 micros ($8,190.46). Reddit's reporting via Fivetran gave $8,190.45 for
the same days; the cent comes from Fivetran rounding each day. A campaign with no activity in
the window returns an empty `metrics` array, which reads as zero. Still unverified: whether
`ends_at` includes its final hour, and whether the account's attribution window shifts the
numbers.

### Refusing rather than reporting a plausible number

Every metric field is decoded as a **pointer**, and a missing or null field is an error. The
spec types `impressions`, `clicks`, and `spend` as `["integer","null"]`, so Reddit may send an
explicit null; a value field would decode that to `0`, which is indistinguishable from a
campaign that genuinely served nothing. This is stricter than the googleads client, which
treats an empty metric as a real zero — that is correct there because Google Ads is
*documented* to omit zero-valued metrics, and Reddit's spec documents no such behaviour.

The refusal names which requested fields were absent, so a wrong assumption is diagnosable in
one read rather than by debugging a decoder. No upstream value, id, or account id is echoed
into an error; errors report the bare `reports` path because the account id is interpolated
into the real one.

Response handling distinguishes:
- An **explicit empty `metrics` array** is real "no activity" (zero metrics), not an error.
- A **null or missing `data`**, a `data` that is not an object, or a **null/missing `metrics`
  array** are all decode errors. Consumers must not assume missing data means zero activity.

Rows are validated before accumulation: the row's `campaign_id` must match the requested
campaign (the `filter` is not trusted to have scoped the report), counters must be
non-negative, and a row reporting clicks with zero impressions is rejected as impossible —
the same guard the LinkedIn client applies. Checked additions stop a running total from
wrapping past `MaxInt64`. CTR is derived from the **totals**, not read from the row's own
`ctr` field nor averaged per row.

`dateRangeForWindow` maps the shared `model.MetricsWindow` literal
(`today`/`last_7_days`/`last_30_days`/`this_month`/`last_month`) to the required hourly
timestamp pair, anchored to the UTC calendar date and handling the last-month-at-month-end
boundary from a first-of-month anchor (never `AddDate(0,-1,0)`, which normalizes an invalid
day into the following month). The end bound is the `23:00` hour of its day, since midnight
would ask for a range stopping as the final day begins. `ValidateMetricsWindow` is
package-level and clock-free so a caller can reject a window without credentials, and it is
checked before the account is resolved so a permanent 400 is not masked as a retryable
connection failure. `ErrInvalidCampaignID`/`ErrUnsupportedWindow` are typed sentinels
(`errors.Is`-discriminable).

The campaign-id charset guard now protects two interpolation sites, not one: the URL path and
the `filter` DSL, where a comma would split one filter term into two and silently widen the
report's scope.

The `model.MetricsWindow`/`model.CampaignMetrics` types and the `service.MetricsReader`
interface this depends on come from the platform-agnostic metrics foundation
(LFXV2-2997, merged to `main`), not from a per-branch copy.

### Conversions on the metrics read (#857)

`GetCampaignMetricsWithConversions(ctx, id, window, event)` is the same report read plus one
field, `CONVERSION_<EVENT>_CLICKS` (Reddit's report field enum carries `_CLICKS` and `_VIEWS`
for each pixel event; rows return it lower case, typed integer-or-null). The sum is reported as
`conversions` with `conversions_status` `reported`. An empty report is a measured zero. A row
without the key, or with `null`, means Reddit did not measure it for that row, so the whole read
leaves conversions unreported rather than summing a partial total; a negative or non-integer value
fails the read, and so does a body that repeats a key, exact or case-folded (`identityjson.Check`,
as `readBreakdownReport` does), since a last-wins decode could hide a bad value behind a zero. An
event outside the pixel list is refused before any request.

`internal/dispatch` asks for it only behind `REDDIT_CONVERSIONS_METRICS_ENABLED` (exact `"true"`),
and only for a campaign whose `Result` records the event it was created toward: `CreateCampaign`
sets `CampaignResult.ConversionEvent` to `CountedConversionEvent(objective, event)`, the create's
`conversionEvent` or the objective's default `PURCHASE` goal, `LEAD` for a `lead_generation`
campaign (#946), and `""` for every other objective.
It is not read from `ConfigSnapshot`, which a later config edit replaces without a create. A row
with no recorded event (another objective, or created before #857) keeps the plain read. Click-through only: view-through conversions are
not counted, whatever attribution window the campaign was created with.

### Reach, frequency, engaged clicks and video counters (#868)

`ReadCampaignMetrics(ctx, id, window, MetricsReadOptions{ConversionEvent, Extended})` is the one
entry point behind `GetCampaignMetrics` (zero options, the request byte-identical to before) and
`GetCampaignMetricsWithConversions`. `Extended` appends, after the base and any conversion field,
`ENGAGED_CLICK`, `VIDEO_STARTED`, `VIDEO_WATCHED_3_SECONDS`, `VIDEO_WATCHED_25/50/75/100_PERCENT`,
`REACH` and `FREQUENCY` (`components_enums_report_field`; each row returns the lower-case key,
the counters and reach typed int64-or-null, frequency float-or-null). The model fields are new,
Reddit-only `CampaignMetrics` pointers (`Reach`, `Frequency`, `EngagedClicks`, `VideoStarted`,
`VideoWatched3Seconds`, `VideoWatched25/50/75/100Percent`); no existing attribute carried these
meanings.

- **Additive counters** are summed by `sumRowCounter`, the helper `sumConversionClicks` now uses:
  a null or missing value on any row leaves that counter nil (never 0), a negative or non-integer
  value or an overflowing total fails the read, and an empty report is a measured zero.
- **Reach and frequency** are not additive, so `applyExtendedMetrics` reads them only when the
  report is exactly one row (what the `CAMPAIGN_ID` breakdown returns for the window); with none
  or several rows both stay nil. A bad reach fails the read like any counter; a frequency that is
  not a non-negative finite number is left nil rather than failing it. Frequency is never derived.
- Any extended or conversions read runs `identityjson.Check` on the raw body before decoding.
- The read takes one page. When Reddit says the report continues (a non-empty `pagination.next_url`, or a pagination value it cannot read), conversions and every extended value stay absent rather than being published as a partial total.

`internal/dispatch` sets `Extended` only while `REDDIT_EXTENDED_METRICS_ENABLED` is exactly
`"true"` (chart default `"false"`; it also needs `REDDIT_METRICS_ENABLED`). The fields come from
Reddit's public OpenAPI document and have not been read against a live account.

## Dispatch adapter (internal/dispatch)

The `internal/dispatch` reddit adapter (see [internal/dispatch](internal-dispatch.md))
interprets OAuth2 (clientId/secret/refreshToken) credentials; AccountID comes from the
connection.

It implements `StatusToggler`: `resolveRedditClient` (shared with `Dispatch`, so a create
and a toggle accept exactly the same connections) builds the client, then
`client.UpdateCampaignTreeStatus` PATCHes `configured_status` on the campaign AND its
child ad groups + every ad (read from the persisted `CampaignResult` by `redditChildIDs`: every
ad group in `adGroups`, #804, else the one `adGroupId`; `adIds` from a one-ad-per-variant create,
#549 gap 6, and each ad group's `adIds`, else the one `adId`) — because the create path
PAUSES all three, so toggling only the campaign would not serve.

It also implements `BudgetWriter` (`reddit_budget.go`): the same credential resolution, with
provenance failed closed, then `GetCampaignBudget` → guards → one `UpdateCampaignBudget` PATCH.
See "Campaign budget write" above.

## Account-monitor read

`monitor.go`'s `ListAccountCampaigns` backs the
account-scoped `GET .../connection-reddit-ads/account-monitor` endpoint, ported from
the LFX One BFF's `reddit-ads.service.ts`. A Reddit connection is bound to exactly
one ad account, so the dispatcher additionally scopes the requested `account_id` to
that resolved connection's own account. See
[Account-Monitor Endpoints](../architecture/account-monitor-endpoints.md) for the
credential rule (`credsSource.monitorResolver`, #615: the project's own row, or the LF system row for the system account only) and the ported rule
engine (`internal/service/rules/monitor_reddit.go`). The three quirks it carried over
from the BFF were fixed rather than preserved: the hardcoded `conversions: 0` is now
absent — not a measured zero — on the row and in the account totals alike
(`linuxfoundation/lfx-self-serve#3020`); the underspend rule that fired at `<40` while
labelling itself `<50` is keyed off one shared ladder (`#3021`, `#3019`); and the
separate account-level totals call is gone (`#3022`) — `AccountMonitorTotals` sum the
returned rows on every platform, so the aggregate and the campaigns array beside it
can never describe different populations. `FetchAccountTotals`, the `AccountTotals`
type and the `AccountTotalsReader` plumbing were removed with it.

`ListAccountCampaignsWithCurrency` is the same read plus the account's currency for the
monitor's `currency` field. Neither the campaign list nor the reports carry one, so it makes ONE
more request after the campaign list, run CONCURRENTLY with the report fan-out on its own
`monitorCurrencyTimeout` (3s) and sent with `requestNoThrottleRetry` (a 429 is not waited out),
so it never delays or fails the rows — `readMonitorAccountCurrency`: `GET /ad_accounts/{id}`,
refused unless `identityjson` trusts the raw body and its `data.id` is the requested account,
with errors that carry no upstream text and redact the account id (`errMonitorAccountUntrusted`).
An absent, null or malformed `currency` is `""`; any error is dropped and the currency left `""`
— the rows are never affected. `ListAccountCampaigns` makes no such request. Unverified against
a live account, like discovery's use of the same field. See
[Account-Monitor Endpoints § Currency](../architecture/account-monitor-endpoints.md#currency).

`ListAccountCampaignsIn` (#659) is the same read limited to a set of campaign ids, applied to the
campaign list BEFORE the report fan-out: a campaign outside the set gets no report. The LF system
account is shared across foundations, and the unscoped read sent a report for every foundation's
campaign only for `Orchestrator.ReadAccountCampaignMetrics` to discard the rows afterwards — in prod
that was about 15 reports (up to 4 attempts each) for tlf's 7 rows, and every one ended in a 429.
A nil set reads every campaign; an empty one sends no report. The campaign list itself is still read
whole (one paginated call).

`ListActiveAccountCampaignsInWindow` (#1178) is the account-wide monitor's read: a report for every
ACTIVE campaign and none for a PAUSED one, whose row that read drops. Before it, the paused
campaigns' reports used up the ledger's 45 slots, so the active campaigns and the account totals
report were refused (`budget_refused`) and prod showed $0. An account with more ACTIVE campaigns
than free slots can still run out.

Every throttled report in one read is tallied by cause (`monitorThrottleTally`): a 429 from Reddit
after the bounded retry, or this service's ledger refusing the attempt (`ErrReportBudgetExhausted`).
A call that Reddit answered 429 and whose retry the ledger then refused counts as Reddit's 429
(`throttledThenRefusedError` carries that 429's headers through the ledger error); a 429 whose
`Retry-After` exceeds `maxRetryWait` is a `transportError`, classed `other`, and is in neither count.
Both counted causes class as `throttle` on the row; the read writes one warning, `reddit monitor: campaign reports
were throttled`, with `reddit_429`, `budget_refused` and the first 429's `rate_limit_headers`. Those
are `Retry-After` and `X-Ratelimit-*` only, numeric values only (`rateLimitHeaders`, kept on
`apiError.RateLimit` for a 429). The response body is still never logged.

**Error reason (#703).** `apiError.Error()` is `reddit API <method> <path> -> <status>`, followed,
when Reddit's error envelope has them, by `(reddit error code <code>; refused fields: <f1>, <f2>)`
(`apiError.Reason`, `safeErrorReason`). The code and each field name must match an identifier
shape (`redditErrorCodeRe`, `redditErrorFieldRe`); anything else is dropped, at most
`redditErrorMaxFields` (8) names are kept, and messages are left out, because Reddit's
messages can echo request values such as a `destination_url` query. The exception (#794): the
message of a refused enum field (`redditEnumErrorFields`: `objective`, `optimization_goal`,
`bid_strategy`, `bid_type`, `goal_type`) is added as `<field>: <message>`. A message matching
`redditErrorMessageRe` (words and `.,;: -`, at most 160 characters; no `/`, `?`, `=`, `@`,
quote or bracket) is kept whole. Any other is reduced to its plain words (`enumFieldMessage`,
`plainWords`, `redditErrorWordRe`): the punctuation around a word goes, a list without spaces gives
each of its values, a piece that is not a plain word (a URL, an address, anything with a digit) is
dropped and marked `...`, and the 160-character limit still holds. A message of that kind holding `=`
or `{` is dropped whole, because a value can stand apart from its key.

Messages are added only while the whole reason stays within the 600 characters
`domain.UpstreamReason` admits (`redditErrorReasonMaxLen`), so a refused `optimization_goal` says why. When the body lists no
usable field, the reason adds `message mentions: <names>` instead (#1173): the names in the fixed
`redditMentionableFields` list that the top-level message contains (`mentionedErrorFields`), never
the message's own text. So a refused campaign POST now
says which field Reddit refused without exposing the body. `apiError` also implements
`domain.UpstreamReasonCarrier`, so `DispatchFailureMessage` puts the same reason in the async job
error: `reddit-ads refused the request (HTTP 400; reddit error code 400; refused fields: goal_value) …`
(`domain.UpstreamReason` checks its shape again before it is rendered).

**Scope audit (2026-10-05, LFXV2-2665 Track M3).** The read's only scope filter
(`configured_status` ACTIVE/PAUSED) matches the BFF, so there is no Google-class scope
defect; five other defects were fixed:

- **Verified operation.** Each campaign's numbers come from `POST /ad_accounts/{id}/reports`
  — the operation LFXV2-3282 verified against the published spec — with
  `GetCampaignMetrics`' own body (`CAMPAIGN_ID`, `IMPRESSIONS`, `CLICKS`, `SPEND` as fields,
  `CAMPAIGN_ID` also as the breakdown (#167), `filter: campaign:id==<id>`), not the BFF's unverified nested
  `/campaigns/{id}/reports`. Rows pass through `sumReportRows`, shared with
  `GetCampaignMetrics`: a row attributed to another campaign, or missing a field, fails that
  campaign (`FetchFailed`), and all rows are summed (it used to read `metrics[0]` only). One
  call per campaign, five at a time, rather than one account report broken down by
  `CAMPAIGN_ID`, because a broken-down report would depend on unverified report pagination
  for completeness.
- **Window.** Rendered by `reportRange` (shared with `dateRangeForWindow`): today-(days-1)
  00:00 through today 23:00, inclusive of today. It used to end at today's midnight.
- **Pagination.** `apiResponse` now keeps the top-level `pagination` object.
  `walkPages` follows `pagination.next_url` for the campaign list and each report — same
  scheme and host as the API base only, so the bearer token never leaves the origin — and
  errors at `monitorMaxPages` (50), on a repeated page, or on a campaign listed twice, rather
  than returning a truncated result. **Verification level:** the `next_url` field name and
  re-POSTing a report body to it are Reddit's v3 convention, not checked against the spec by
  this repo and never run against a live account; an absent key reads as one page.
- **goal_type.** `LIFETIME_SPEND` → `TotalBudget`, `DAILY_SPEND` → `DailyBudget` (mapped to
  `BudgetDay`), anything else or absent → neither, so pacing is reported unknown.
  `LIFETIME_SPEND` is the literal this client's own create path sends by default; `DAILY_SPEND`
  is sent only by a create with `budgetType: "daily"` (#549 gap 9, flag-gated, not yet sent live).
- The stale comment that cited the superseded UNVERIFIED-CONTRACT banner on
  `GetCampaignMetrics` now says what is and is not verified: the reports operation is, the
  campaign-list operation is not.

See [internal/platform/reddit](../../../internal/platform/reddit).

### Ad review status (`ad_review.go`, #858)

`ReadAdReview` lists the account's ads with `GET /ad_accounts/{id}/ads?effective_status=REJECTED,PENDING_APPROVAL`
(`walkPages`, so every page under `monitorMaxPages`) and groups them by `campaign_id`. Reddit's ad
schema (`components_schema_ad`) has `effective_status` (`PENDING_APPROVAL`, `REJECTED` among
others) and `rejection_reason` (an enum, e.g. `BROKEN_URL`). A campaign absent from the map has none,
so only a complete listing is returned: a page with a repeated JSON key (`identityjson.Check` on the
raw body, before decoding), a missing, null or non-array `data`, an ad without an id, a valid
campaign id or an `effective_status`, or an ad listed twice fails the read. An ad in another status (a filter Reddit did not
apply) is skipped. Reasons are deduplicated, sorted and capped at `MaxAdRejectionReasons`; one that
is not an upper-case enum token is reported as `OTHER`, since it reaches the monitor view.

The dispatcher (`reddit_ad_review.go`) runs it only behind `REDDIT_MONITOR_AD_REVIEW_ENABLED`, after
the campaign list, and sets `AdsRejected`, `AdsPendingReview` and `AdRejectionReasons` on every row
that is not fetch-failed. It shares the monitor call's 20 s deadline with the account-wide totals
and currency reads after it, so it gets at most `redditAdReviewTimeout` (5 s) and is skipped when less
than that plus `redditAdReviewReserve` (8 s) is left. A failed or skipped read is logged with a fixed
reason token (`read_failed`, `timed_out`, `request_canceled`, `deadline_reserved`) and leaves them
nil (unknown). The rule engine (`rules/monitor_reddit.go`) raises a HIGH item for an ACTIVE campaign with
rejected ads. It does not replace the zero-delivery item: the read counts rejected ads, not all of
the campaign's, so some may be approved and not delivering for another reason.

## Ad-account discovery (`accounts.go`, LFXV2-2665)

`Client.ListAdAccounts` backs `list-reddit-ads-accounts`. It asks about the CREDENTIAL — the
client's `AccountConfig` is neither read nor validated — in two steps: `GET /me/businesses`, then
`GET /businesses/{business_id}/ad_accounts` for each business, both through `request()` (so the
bounded body read, 401 token invalidation, bounded 429 retry and the body-free `apiError` text
all apply) and both paged by `walkPagesCapped`, the monitor's `walkPages` with the cap made the
caller's (`next_url` must stay on the API origin and name the same resource).

- **All or nothing.** Any non-2xx (401, 403, 404, 5xx, a 429 still throttled after the retry),
  transport error, undecodable body, absent/null/non-array `data`, unusable id, duplicate within
  one list, page cap (`discoveryBusinessMaxPages` 10, `discoveryAccountMaxPages` 20) or item bound
  (`maxDiscoveredBusinesses` 100, `maxDiscoveredAccounts` 2000, read plus one) returns nil and an
  error. Decoded-but-unbelievable bodies wrap `ErrDiscoveryMalformed`. Empty answers (no
  businesses; businesses with no accounts) are an empty non-nil slice.
- Ad-account ids are validated RAW against `accountIDRe` and 64 characters — what the
  connection's `account_id` accepts — so discovery never offers an id bind would refuse. Business
  ids are checked against `^[A-Za-z0-9_-]+$` (≤128) before they become a path segment.
- An account reachable through two businesses is returned once, under the first.
- **Verification level:** the two operations are taken from Reddit's published v3 reference
  (List My Businesses / List Ad Accounts by Business); the element fields (`id`, `name`,
  `currency`) and `pagination.next_url` follow the same unverified conventions as the monitor
  read. Not exercised against a live account. A third-party report of `/me/businesses` answering
  404 exists; if true for a token, the endpoint answers 503, never an empty list.

`ValidateCampaignID` (`campaign_ref.go`) is the id rule `resolve-reddit-ads-campaign` applies:
`accountIDRe` and at most 64 characters, untrimmed, wrapping `ErrInvalidCampaignID`.

## Connection-probe predicates (LFXV2-2665)

`probe.go` exports `ProbeCredentialRejected(err) bool` and `ProbeInconclusive(err) bool` over this
package's own error types. `internal/dispatch` consults them **in that order** for every platform
— `ProbeInconclusive` defaults to `true` for an unrecognised error (an error nobody classified
proves nothing about the credential), so a revoked credential usually satisfies both and only the
order decides whether the operator is told their connection is broken or that the check did not
complete. Neither predicate true is a third outcome: the platform refused a request this service
BUILT, which is a service defect rather than a verdict.

`probe.go` also exports `ProbeNotSent(err) bool`, the third and lowest-stakes member of the
vocabulary: it answers only whether the failure ever left this process, and it changes nothing an
operator sees. `internal/dispatch` has to ask it at the same boundary because the platform error
chain is DROPPED there, so no later layer could tell a provider that answered badly from one that
was never contacted; the answer reaches `Orchestrator.ProbeConnection`'s metrics arm alone, which
keeps a local DNS or dial failure off `campaign_upstream_call_duration_seconds` rather than
charging it to the provider's error rate. Its default runs OPPOSITE to `ProbeInconclusive`'s on
purpose: `false` for an unrecognised error, so an error nobody classified stays on the upstream
series instead of vanishing from it.

A caller that gives up BEFORE the probe starts is the one context error this predicate claims.
The token path's entry check answers a context already done by returning
`errTokenContextAlreadyDone` wrapped around `ctx.Err()`, and `ProbeNotSent` reads that marker. Unmarked, the bare
`ctx.Err()` fell through the `false` default and `probeReachedThePlatform` found no local
sentinel to name, so this deployment's own cancellation was booked as a
`campaign_upstream_call_duration_seconds{outcome="error"}` sample against Reddit for a call
that never left the process. The marker sits at THAT check and nowhere else: the waiter select
inside the refresh returns `ctx.Err()` too, but a detached refresh may already be on the wire
there, so the same claim would be false. It WRAPS rather than replaces, so
`errors.Is(err, context.Canceled)` keeps answering for every existing caller.

One deliberate departure: this package exports a THIRD predicate, `ProbeAccountUnreachable`, for
a `404` on the configured ad account. Reddit's probe reads that account directly
(`GET /ad_accounts/{id}`), so a `404` is Reddit answering the exact question asked rather than
refusing a request this service built — but the answer it gives is *the credential was accepted
and the account was not found*, which is a different sentence from a rejection and points the
operator at a different field. Only X's probe shares this shape, and only these two packages
export the predicate; everywhere else the probe enumerates and checks membership, so a `404`
there could only mean an endpoint moved. Neither standard predicate can state it: the rejection
arm reads "reddit ads rejected the stored credential" about a credential Reddit honoured, and
neither-predicate is the service-defect arm, a typed 500 paging us about a connection the
operator needs to repoint. `apiError` is unexported, so the classification has to be made here;
the dispatcher consumes it and answers `accountNotReachable`.

`fetchToken` splits non-2xx by status the same way Google's does, and its token error carries
status only for the same reason — **except that 429 goes with the 5xx side, not the 4xx side.**
A rate limit is Reddit declining to answer, not answering, and `/api/v1/access_token` throttles
routinely; routing it to a refusal told an operator their stored credential had been permanently
refused when Reddit had never evaluated it.

Everything below `500` that is not a `429` then splits AGAIN, through `classifyTokenRefusal` —
the same second split Google's package carries, with the same conservative fallback and the same
reasons, written out in *The two token-refusal sentinels, and why the name changed* in
`internal-platform-googleads.md`. `ErrCredentialRejected` is Reddit evaluating the stored
credential and refusing it; `ErrTokenRequestRejected` is the token endpoint refusing the SHAPE of
the request this service built — a `3xx` the package-wide no-follow policy surfaces rather than
chases, a `404`/`405` from a moved endpoint, or RFC 6749's three request-shaped codes — and it
matches neither predicate, so it raises `domain.ErrServiceDefect` instead of blaming a credential
Reddit never looked at. The sentinel kept its name but reversed its meaning to match
`domain.ErrTokenRequestRejected`; `ProbeInconclusive` gained an explicit
`ErrTokenRequestRejected → false` arm because its default for an unrecognised error is `true`.
A body that could not be read is classified on status alone rather than guessed at.

`ErrInvalidAccountID` is deliberately outside BOTH predicates. `VerifyAccount` raises it from
this package's own path guard before anything is sent, so Reddit never evaluated the credential:
claiming a rejection would send an operator to re-authorise a connection whose credential is
fine, and the inconclusive default would blame an unreachable platform for an id no Reddit
request can address. The dispatcher settles it instead, with `accountIDNotUsable`.

## Ad-group keyword targeting (`keyword_targeting.go`, LFXV2-2665)

`GetAdGroupTargeting` reads the ad group's `targeting` object (the GET `GetAdGroupBid` makes),
keeping every member as raw bytes, returning `targeting.keywords` and a `Revision` — `sha256:` of
the object's canonical JSON. An absent, null or non-object targeting, or a `keywords` that is not
a string array (null elements are kept, not keywords), is `ErrTargetingUnreadable` — and so is a
body `identityjson.Check` refuses over the RAW bytes before any decode (a duplicated key at any
level, e.g. `keywords` inside `targeting` or the data-level `id`/`campaign_id`; malformed UTF-8; an
unpaired surrogate escape), the guard the campaign settings and lookup reads already apply. The
read feeds the whole-object write-back of both `RemoveAdGroupKeywords` and
`AddAdGroupExcludedKeywords`, so a last-wins reading would PATCH a targeting the bytes never
unambiguously said. A pure read: the refusal is definite, carries no response bytes, and no PATCH
follows.
`RemoveAdGroupKeywords` PATCHes `targeting` back with every read member — and every keyword element
it does not remove — unchanged, matching keywords exactly and sending the body pre-encoded with
HTML escaping off (`preEncodedBody`, honoured by the request loop), because Reddit replaces the
targeting object as a whole (secondary sources; the OpenAPI document cannot be fetched from the
authoring environment). The PATCH is sent ONCE (`requestNoThrottleRetry`): unlike a bid write it
replaces the WHOLE targeting from a pre-read snapshot, so a retry after a committed-but-throttled
first attempt could overwrite an operator's later change to another dimension and still pass the
final comparison against that stale snapshot. A 429 is therefore UNCONFIRMED at once; otherwise
the classification is `UpdateAdGroupBid`'s (transport, 3xx, 5xx UNCONFIRMED; any other 4xx
definite), plus an UNCONFIRMED echo naming another keyword list. The file's CONCURRENCY note
states what is and is not covered: two LFX writes on one ad group are serialized by the
dispatcher's per-ad-group lock (held from the fresh read through the re-read); an edit made
outside LFX between the read and the PATCH is still overwritten without the re-read noticing,
because Reddit offers no conditional write. See [Keyword Targeting on Reddit and X](../architecture/keyword-targeting-reddit-x.md).

## Ad-group positive keyword add (`keyword_add.go`, #891)

The client half of `RedditDispatcher.AddKeywordTargeting` (`add-keyword-targeting`). It works like
`AddAdGroupExcludedKeywords` below, but on the `keywords` member: `AddAdGroupKeywords(ctx, adGroupID,
base, add)` refuses before any request when `base` is another ad group's or account's read, when
`add` is empty, when it names a keyword already targeted (exact text — the dispatcher drops
case-insensitive repeats first), or when the member would pass `MaxKeywords` (1,000, Reddit's
`maxItems`) counting every element read, a `null` one included (`KeywordElements`). It appends the
encoded strings to the elements read and sends ONE whole-targeting PATCH with every other member
byte for byte (`requestNoThrottleRetry`: a 429 is not retried). A 2xx echo naming another ad group,
account or keyword list is unconfirmed, like a 429, 5xx or transport failure; another 4xx is
Reddit's refusal. Pinned by `keyword_add_test.go`. Not exercised against a live ad account.

## Ad-group audience targeting update (`targeting_update.go`, #903)

The client half of `RedditDispatcher.WriteTargeting` (`update-campaign-targeting` with
`reddit_targeting`). `NormalizeTargetingUpdate` holds the request rules: at least one member;
`communities` by `NormalizeSubreddits` and the subreddit-name shape, 1 to `MaxResolvedSubreddits`;
`interests` trimmed, none blank, at most `MaxResolvedInterests`, `[]` clears; `geolocations` (1 or
more) and `excluded_geolocations` (`[]` clears) trimmed and upper-cased. `CheckGeoPair` applies
create's geography rules (`NormalizeSubCountryGeoTargets`, `NormalizeTargetingExclusions`,
`NormalizeExcludedSubCountryGeoTargets`) to an ad group's final pair, with their messages reworded to
the update's field names. `ReplaceAdGroupTargetingMembers(ctx, adGroupID, base, set)` sends ONE
whole-targeting PATCH of `/ad_groups/{id}` with the named members replaced, an empty one left out, and
every other member byte for byte (`requestNoThrottleRetry`: a 429 is not retried); a 2xx echo that
`identityjson.Check` refuses (a duplicated or case-folded key — checked on the raw body BEFORE the
absent/null-`data` fast path since #910, so `{"data":{...},"data":null}` cannot pass as a bare
acknowledgement), or that names another ad group or account or a member other than the one sent, is
unconfirmed; a single absent or null `data` is a bare acknowledgement the dispatcher's re-read confirms. `StringMember`,
`FingerprintExceptMembers` and `SameMemberValues` (communities and geolocations ignoring case, interest
ids exactly) serve the dispatcher's plan and confirming re-read. UNVERIFIED: that Reddit reads these
members back in the form written and clears a member left out; no live write has run, so the
dispatcher's gate is off by default. Pinned by `targeting_update_test.go`.

## Ad-group excluded keywords (`excluded_keywords.go`, LFXV2-2665)

The client half of `RedditDispatcher.AddNegativeKeywords` (see [internal/dispatch](internal-dispatch.md),
"Reddit, X and Microsoft negative-keyword adapters"). A Reddit negative keyword lives in the same
ad-group `targeting` object as the positive keywords, as the member `excluded_keywords`: a plain
string list with no match type and no per-entry id, `maxItems` 2,000 (`MaxExcludedKeywords`). The
file's header cites the v3 OpenAPI schema it was read from (a SHA-256-pinned copy, because
ads-api.reddit.com refuses automated fetches); it has not been exercised against a live ad account.

- **Accessors on the `GetAdGroupTargeting` read.** `ExcludedKeywords()` returns the strings in
  Reddit's order — empty when the member is absent or `null`, a `null` element skipped — and
  `ExcludedKeywordElements()` counts every ELEMENT, a `null` one included, because the write keeps
  every element it read and Reddit's `maxItems` is measured on the array. A member that is not an
  array of strings is `ErrTargetingUnreadable`, decided only when one of these is called, so the
  positive-keyword read does not depend on a shape only the negative write needs.
  `FingerprintExceptExcluded()` fingerprints every other member, for the dispatcher's post-write
  comparison.
- **Request shape.** `AddAdGroupExcludedKeywords(ctx, adGroupID, base, add)` sends one
  `PATCH /ad_groups/{id}` with `{"data":{"targeting":{...}}}`: every member of
  `base` byte for byte, and `excluded_keywords` as the elements already read (a `null` kept) with
  the new strings appended. The body is encoded with HTML escaping off and sent pre-encoded, as the
  keyword removal's is.
- **Refused before any request:** an invalid ad-group id; a `base` that is nil or a read of a
  different ad group (`ErrTargetingUnreadable`); an unreadable `excluded_keywords`; an empty `add`;
  an `add` naming a keyword `base` already excludes, or the same keyword twice (exact string
  comparison — the caller decides `ALREADY_PRESENT`); more than 2,000 elements after the append,
  `null` elements counted.
- **Sent once, never retried on a 429** (`requestNoThrottleRetry`), for `RemoveAdGroupKeywords`'
  reason: the write replaces the whole targeting from a pre-read snapshot. A 429, transport
  failure, 3xx or 5xx is UNCONFIRMED (`IsOutcomeUnconfirmed`). `IsPlatformRefusal(err)` — new in
  this file — is true for any other 4xx: Reddit's own DEFINITE refusal, which the dispatcher reports
  per item as `REJECTED`.
- **Echo check.** A 2xx with no body is taken as the written list. A body that is not an ad-group
  object, names another ad group, or carries a targeting whose `excluded_keywords` differs from the
  list written (`SameKeywords`) is an UNCONFIRMED `transportError`. The dispatcher still re-reads
  to confirm.

The `GetAdGroupTargeting` read this write is built from runs `identityjson.Check` over the raw
body before decoding (#359); a refused body is `ErrTargetingUnreadable`, so no PATCH is sent.

**Tests** (`excluded_keywords_test.go`): `TestExcludedKeywords_Shapes` (absent, `null`, a `null`
element skipped, a string or a number list refused, and the positive read unaffected by any of
them); `TestAddAdGroupExcludedKeywords_RefusesBeforeAnyRequest` (nothing to add, already excluded,
over 2,000, `null` elements counted toward 2,000, a base read of another ad group — each with only
the read sent).

## Adoption read (`campaign_lookup.go`, LFXV2-2665)

`GetCampaign` is the read `RedditDispatcher.LookupCampaign` makes to adopt an existing campaign:
one `GET /campaigns/{id}` (top-level, cs#800) — the resource the budget read and the toggle
address — through `request()`, so a 429 is retried and an exhausted one is an error.
`ValidateCampaignID` (letters/digits/underscore, ≤64, no padding) runs first and returns
`ErrInvalidCampaignID` with no request. A `configured_status` of `DELETED` or `ARCHIVED` is
`(nil, nil)`, and so is a 404 — but only once ONE confirming read of the connection's own ad
account (`GET /ad_accounts/{account}`, `confirmAccountReadable`) answers 2xx naming that account;
an inaccessible or revoked account 404s the campaign path the same way, so any other answer to the
confirming read (404, 401/403, 5xx, throttle, a body naming another account) is an error. The
confirming read is made only after a campaign 404; `ACTIVE`/`PAUSED` is a ref; any other status, a missing name, an id echo that
differs, an empty `data`, a 401/403, and a body `identityjson.Check` refuses or that does not decode
are errors. The path no longer scopes the read (cs#800), so `ad_account_id` must be reported and
be the connection's account: a foreign or unreported one is an `EntityAccountError`, and the
dispatcher maps a foreign one to `ErrCampaignAccountMismatch`.

## Settings readback read (LFXV2-2665)

`GetCampaignSettings` (`campaign_settings.go`) reads the campaign at the same top-level
path (`GET /campaigns/{id}`, cs#800) the budget read, adoption read and toggle use, and refuses a
campaign not reported under the connection's account — name, `configured_status`, `goal_type`,
`goal_value`, `is_campaign_budget_optimization`, `start_time`, `end_time`, `bid_strategy`,
`ad_account_id` — with `identityjson.Check` over the RAW body and a strict id echo. No ad group
is read: the create path puts everything the readback compares on the campaign. A 404 is
`(nil, nil)`; a non-integer `goal_value` is an error; DELETED/ARCHIVED is returned with its
status rather than as absent.

## Audience read (`audience.go`, LFXV2-2665)

`Client.GetAudienceInsights(ctx, window, campaignIDs)` serves `get-reddit-ads-audience` (see
[Reddit Audience Insights](../architecture/audience-insights-reddit.md)). Per (campaign, breakdown)
it POSTs the verified reports operation on the client's bound account with
`filter: campaign:id==<id>`, `breakdowns: [CAMPAIGN_ID, GENDER|COUNTRY|COMMUNITY]` (#167) and
`fields: [CAMPAIGN_ID, IMPRESSIONS, CLICKS, SPEND, <DIM>]`, walking pagination with
`walkPagesCapped` (10 pages, `errBreakdownPageCap`), at most `reportBreakdownConcurrency` (3) in
flight, failing fast. Refused before any request: an unmapped window (`dateRangeForWindow`), an
unaddressable bound account, an empty or invalid scope (`ErrReportScopeInvalid`) and more than
`MaxReportCampaigns` (8) distinct campaigns (`ErrReportScopeTooLarge`). Each page's RAW body
(`apiResponse.raw`) goes through `identityjson.Check` before decoding; rows embed `reportRow`, so
`reportRow.validate` refuses a missing or explicit-null counter, a foreign or missing campaign id,
a negative counter and clicks without impressions. The breakdown value is kept raw: absent → error,
`null` → the unattributed bucket `""`, otherwise it must match `audienceValueRE`. A repeated value
within one report, a missing/null `data` or `metrics`, and int64 overflow when summing across
campaigns all fail the read; decode failures are `transportError`s with the literal path `reports`,
and request errors go through `redactReportPath`. Buckets are ordered gender, country, community,
then impressions descending, then value (unattributed last). AGE is not requested: the spec's
`breakdowns` enum has no AGE. Tests: `audience_test.go` (request shape, aggregation, empty report,
eighteen fail-closed bodies with no upstream text or account id in the error, upstream 403
redaction, page cap, pre-request refusals, concurrency bound).

Since the keyword performance read, the request, refusal and decoding steps above live in
`report_breakdown.go` (`prepareBreakdownRead`, `readBreakdownReports`, `readBreakdownReport`,
`breakdownValue`, `breakdownDecodeError`), parameterised by `reportBreakdown` (breakdown enum, row
key, value check); `audience.go` keeps only its three breakdowns, its charset and the cross-campaign
sum.

## Keyword performance read (`keyword_performance.go`, LFXV2-2665)

`Client.GetKeywordPerformance(ctx, window, campaignIDs)` serves `get-reddit-ads-keywords` (see
[Reddit Keyword Performance](../architecture/keyword-performance-reddit.md)): the shared reader with
the single `KEYWORD` breakdown — one report per campaign — then one `KeywordRow` per (campaign,
keyword), ranked by impressions, campaign id, text (unattributed last), capped at `MaxKeywordRows`
(50) with `Truncated`. `keywordTextErr` keeps text verbatim but refuses blank, over-200-character
(runes, as the removal's Goa `MaxLength(200)` counts), invalid-UTF-8, control-character, Unicode
`Cf` (zero-width, bidi), `Zl`/`Zp` (U+2028/U+2029) and `<`/`>` values. The breakdown value's row key
is matched case-insensitively (`rowKeyFold`), like the counters `encoding/json` decodes from the
same row. Tests: `keyword_performance_test.go`.

### Reporting budget (`report_budget.go`, PR #306)

`requestWithThrottleRetryCounted` calls `acquireReportSlot` on EVERY attempt — after the token
refresh and the request build, immediately before `Do` and before the per-attempt deadline starts,
so an attempt that fails before it could be sent (a failed refresh, a cancelled context) takes no
slot, and a wait for a slot does not eat the attempt's timeout. `acquire` also checks `ctx.Err()`
before every take (the first, and again after each wait). When the
path is the reports operation (`reportPathRE`, `/ad_accounts/{id}/reports`), the attempt takes a
slot from the account's ledger in the budget `WithReportBudgets` gave the client (sliding 60 s; 45 in all,
24 for attempts whose context carries `withInsightsReports` — the audience and keyword reads, set once in `readBreakdownReports`). So each page and
each 429 retry of the audience read, the campaign metrics read and the account monitor is counted.
A slot that will not free before the context's deadline fails at once with
`ErrReportBudgetExhausted`, nothing sent. `WithReportBudgets` / `NewReportBudgets` let tests use a
ledger of their own; the package's tests run on an unlimited default ledger
(`report_budget_main_test.go`) and `report_budget_test.go` exercises the real limits
(`TestReportBudgets_UnsentAttemptsSpendNothing`: cancelled before the take, cancelled during a
wait, a cancelled client read and a failing token refresh all leave `used` at zero).

**Shared across replicas (#380).** The service's budget is `NewSharedReportBudgets`: its slots
live in a `domain.RedditReportLedger` (`postgres.RedditReportLedger`, table `reddit_report_slots`)
that `BindLedger` binds — `dispatch.RedditDispatcher` builds one per dispatcher and passes it to
every client (`clientOptions`), and the container binds Postgres to it on both wiring paths
(`bindRedditReportLedger`). So the 45 (and the 24) are account-wide at any replica count. It
**fails closed**: with no ledger bound, or when the ledger errors or times out, the attempt is
refused with `ErrReportBudgetUnavailable` before anything is sent (unclassified → the same 503 as
`ErrReportBudgetExhausted`). A client given no ledger at all spends from `defaultReportBudgets`,
an unbound shared budget, so it refuses every report too. The wait loop, the deadline check and
the pre-send release stay in `reserve`; a full shared budget's wait comes from the ledger (the
database clock), floored at 10 ms so a "frees now" answer cannot hot-loop and jittered by up to a
tenth (at most 50 ms, `jitterReportWait`) so readers refused together do not ask again in the same
instant. A Take the caller's own deadline cut short is `ErrReportBudgetExhausted` (the budget did
not answer in time), not Unavailable; a genuine ledger failure is logged once at warn where it is
raised, so a fail-closed outage reads as "the ledger is down". In the account monitor an exhausted
budget classes as `throttle` (`monitorFailureClass`); Unavailable stays `other`. A shared release runs
on a context detached from the request's cancellation (5 s bound); if it fails the slot simply
ages out — the budget over-counts, never under-counts. `NewLocalReportBudgets` is a process-local
ledger at the production sizing, for `cmd/verify-metrics` (read-only database session). It is NOT
inside the 15-request headroom: an unshared 45 (an audience read alone needs 24), so a run while the
service is busy on the same account can overdraw Reddit's 60 — run it off-peak. Tests: `report_ledger_shared_test.go` — unbound and
erroring ledgers send nothing, production limits are passed, a pre-send dial failure releases the
shared slot, a full budget fails whole before the deadline, and two budgets ("two processes") on
one ledger send exactly 45 between them.

`acquireReportSlot` returns a release func (`ReportBudgets.reserve`; `acquire` is `reserve`
without it). The request loop calls it on exactly one branch: a `Do` error that
`isPreSendDialError` proves was never sent, so a DNS or connect outage does not burn the budget.
Every other `Do` error may have been sent and keeps its slot. Release removes exactly the
recorded slot (or, on the shared budget, deletes its row), once (`TestReportBudgets_PreSendDialFailureReleasesTheSlot`,
`TestReportBudgets_ReleaseIsExactAndIdempotent`).

The ledger map (`byAccount`) is bounded: a ledger left empty by a release is deleted, and at most
once per window `tryTake` runs `sweepLocked`, which prunes EVERY account and deletes the empty
ledgers. Without it only the account taking a slot was pruned, so every ad account ever seen kept
an entry and account churn grew the map without bound. Cleanup is demand-driven: it runs on the
next eligible `tryTake`, so while reporting traffic continues the map holds only accounts read in
the last two windows; if report requests stop, expired ledgers stay until the next request sweeps
them (`TestReportBudgets_InactiveLedgersAreDropped`: after the window an inactive account's
ledger is gone, and releasing the last slot returns the map to 0).

## Create-time bidding (`CampaignInput.ManualCPCBid`, LFXV2-2665)

`ManualCPCBid` zero is AUTOMATIC: campaign and ad group are created `BIDLESS` exactly as before. A
positive value is MANUAL and needs `AdGroupBudgets` (campaign budget optimization off,
`CheckManualBidBudgets`): the campaign carries no bidding and each ad group carries `MANUAL_BIDDING`
and `bid_value` in micro-units — what `RedditDispatcher.WriteBid` checks before it re-bids. Reddit
refused a paused prod create that sent `MANUAL_BIDDING` on a campaign budget optimized campaign
(2026-12-29, 400 with no field named, #881). `traffic` bids `CPC` (`ManualCPCBidSupported`); CPM and
CPV15 are in the #943 section below. `manualBidMicros` refuses an amount that is not a
whole number of micro-units; all of it runs before the first mutating call.

`CampaignResult.BidApplied` is always true on success: this client never reuses a campaign or ad
group by name.

### Manual CPM and CPV15 bids, and the 15-second video bid type (#943, #882)

Reddit's Ads API v3 OpenAPI document (fetched 2026-12-20) lists `MANUAL_BIDDING` only in the ad
group's `bid_strategy` enum, and the ad group's `bid_type` as `CPC`, `CPM`, `CPV`, `CPV6`, `CPV15`;
its CPM `bid_value` "Must be between $3.50 and $100 USD". `ManualBidSupported`
(`manual_bid_types.go`) therefore admits a manual bid only with campaign budget
optimization off (`AdGroupBudgets`, where the campaign carries no bidding): on `traffic` (CPC, #881),
on `awareness` (CPM, `CheckManualBidRange`) and on `video_views` with `VIDEO_VIEW_15S`
(CPV15). The dispatcher admits the last two behind `REDDIT_MANUAL_CPM_CPV_ENABLED`.
`createBidType` sends `CPV15` for a `VIDEO_VIEW_15S` goal on the campaign and the ad groups, which
the optimization-goal enum says that goal "requires" (#882), only when `CampaignInput.VideoCPV15` is
set (the dispatcher's `REDDIT_VIDEO_CPV15_ENABLED`, default off) or the create carries a manual
CPV15 bid; otherwise the payload keeps `CPM` as before. `VIDEO_VIEW_6S` documents no bid type and
keeps `CPM`. The CPM range assumes a USD account, like `MinDailySpendUSD`. `ManualCPCBid` keeps its name: it is the manual bid amount whatever the type. The
bid lever still re-bids CPC only. Live, 2026-12-29 (paused prod creates): a manual CPC bid on
`traffic` and a manual CPV15 bid on `VIDEO_VIEW_15S` were accepted; a manual CPM bid on `awareness` was refused with the goal below.

### Awareness sends no optimization goal (#1191)

`redditObjectiveParams["awareness"]` has no `optimizationGoal`, and `CreateCampaign` leaves
`optimization_goal` out of the campaign and the ad group when it is empty. It used to send
`IMPRESSIONS`, which Reddit's goal enum does not list. On 2026-12-29 Reddit refused the campaign
(budget optimization on, default settings) and the ad group (budget optimization off) with a 400 that
named no field. The spec requires a goal of conversions and video view campaigns only. The fix comes
from the spec: a paused awareness create still has to show that Reddit accepts it. Every other
objective sends its goal as before.

## Campaign bid strategies (`bid_strategy.go`, #880)

`CampaignInput.BidStrategy` is `TARGET_CPX` (a target cost) or `MAXIMIZE_VOLUME` (a cost cap), and
`BidValue` its amount in the account currency. Reddit's published Ads API v3 OpenAPI document puts
bidding on the campaign under campaign budget optimization, which every campaign here uses:
`components_schema_campaign_create_manual.bid_strategy` is "Required when
`is_campaign_budget_optimization` is `true`" with enum `BIDLESS`, `MAXIMIZE_VOLUME`, `TARGET_CPX`;
its `bid_value` is "Used when `is_campaign_budget_optimization` is `true`. Optional when
`bid_strategy` is `MAXIMIZE_VOLUME`. If set at campaign level, it **can't be set** at ad group
level"; and the ad group's `bid_strategy` and `bid_type` (`components_schema_ad_group_manual`) must
match the campaign's for CBO. So `CreateCampaign` sends the strategy and the objective's `bid_type`
(`createBidType`) on the campaign and every ad group (both of a split create, #804) and `bid_value` on the campaign
only. `ResolveCampaignBidStrategy` checks the strategy (exact), the objective (`awareness`,
`traffic`, `conversions`; `video_views` is refused because the spec requires `bid_type` `CPV15` for
`VIDEO_VIEW_15S` and no live create has sent a video target, #943) and the amount (finite, above zero, at most
1,000,000, whole micro-units), all before the first mutating call; `ManualCPCBid` with a strategy is
refused too. `TARGET_CPX` on `traffic` is refused as well (#1192): on 2026-12-29 Reddit answered a
paused prod create with "Target Cost is not supported for campaign budget optimized campaigns with
this objective. Use Lowest Cost or Cost Cap instead." `MAXIMIZE_VOLUME` on `conversions`, the default
objective, is refused for the same reason (#1196): that day Reddit answered "Cost Cap is not supported
for campaign budget optimized campaigns with this objective. Use Lowest Cost or Target Cost instead."
Omitted, the request is byte-for-byte as before
(`TestCreateCampaign_DefaultBidPayloadUnchanged`).

The dispatcher exposes them as `redditConfig.bidding.strategy` `"targetCost"` and `"costCap"` with
`bidAmount` (`internal/dispatch/reddit_bid_strategy.go`), behind `REDDIT_BID_STRATEGIES_ENABLED`
(default off): `redditBidPlan` resolves them before `resolveBidding`, so the refusal is the
synchronous 400 from `PreflightCreate` and is re-checked in `Dispatch` before any Reddit call. The
row records `automatic` with no `max_cpc_bid`, so the bid lever refuses the campaign. The config
snapshot keeps `bidding` verbatim and replays through the same plan. No new top-level redditConfig
key, so the marketing-ops field classification is unchanged.

Accepted in paused prod creates on 2026-12-29: `TARGET_CPX` on `conversions` with `bid_type` `CPM`, and
`MAXIMIZE_VOLUME` on `traffic`. Not verified: either strategy on `awareness`. The spec states no objective or
optimization-goal table for `TARGET_CPX` or `MAXIMIZE_VOLUME` (only that `bid_type` "must fit the
`optimization_goal` and campaign `objective`"), no minimum or maximum for a campaign-level
`bid_value` (the "$3.50 and $100 USD when `bid_type` is `CPM`" range is stated on the ad group's
`bid_value` only, so it is not applied), and nothing on whether a cost target can change after
publish. No manual bid is offered under CBO: `MANUAL_BIDDING` is absent from the campaign enum, and
Reddit refused a create that sent it there (#881).

## Conversion event (`CampaignInput.ConversionEvent`, #549)

A conversions campaign optimizes toward `PURCHASE` unless the caller names another pixel event.
`ResolveConversionEvent` accepts the web-pixel members of Reddit's optimization-goal enum
(`ConversionEvents`: PURCHASE, SIGN_UP, LEAD, PAGE_VISIT, VIEW_CONTENT, ADD_TO_CART,
ADD_TO_WISHLIST, SEARCH), case-insensitively, and only on the conversions objective. The value
replaces `optimizationGoal`, which both the campaign and the ad group bodies read, because
campaign budget optimization requires the two to match. Validation runs before the account
verification GET, so a refused event creates and sends nothing. The dispatcher refuses the same
cases synchronously (`checkRedditConversionEvent`) and keeps the field behind
`REDDIT_CONVERSION_EVENT_ENABLED`, which is off until a live create confirms that Reddit accepts
a non-PURCHASE goal on a CONVERSIONS CBO campaign.

## Create-time targeting exclusions (`targeting_exclusions.go`, #549)

`CampaignInput.ExcludedSubreddits` and `ExcludedGeoTargets` become the ad group's
`targeting.excluded_communities` (subreddit NAMES, like `communities`) and
`targeting.excluded_geolocations` (ISO alpha-2), the field names of `components_schema_targeting`
in Reddit's published v3 OpenAPI document. `NormalizeTargetingExclusions` is the one rule set:
`r/` stripped, blanks and malformed names (`[A-Za-z0-9_]{2,21}`) refused, case-insensitive
duplicates dropped, codes checked against the same `iso3166Alpha2` set as `geoTargets`, caps of
100 and 50, and an exclusion that is also targeted refused, including the `US` default when
`geoTargets` is empty. `CreateCampaign` applies it before any request, and refuses a breach as a
`domain.PreflightRefusal`. The dispatcher applies it in `PreflightCreate` so a breach is a
synchronous 400, and returns the refused field structurally (`ExclusionError.Field`).

Both go in `baseTargeting`, the payload of BOTH ad-group attempts. The retry that drops rejected
communities and interests exists to rescue the ad group, and rescuing it by widening into a
community or country the operator excluded would trade an orphan for a brand-safety breach.
If Reddit refuses an exclusion, the ad group fails like any other definite 4xx and the campaign is
left PAUSED with a partial result. Pinned by `TestCreateCampaign_RetryKeepsExclusions`.

The dispatcher keeps both behind `REDDIT_TARGETING_EXCLUSIONS_ENABLED` (default off): no live
create has sent either field. What Reddit answers for an excluded community that does not exist
is unknown, so it is not part of the communities-fallback match.

## Sub-country geolocations (`subcountry_geo.go`, #549 gap 11)

`CampaignInput.SubCountryGeoTargets` takes Reddit geolocation ids below country level, as
`GET /targeting/geolocations` lists them: a region (`US-CA`), a city (`CA:6167865`) or a DMA
(`662`, always in the US). `NormalizeSubCountryGeoTargets` is the one rule set: ids are trimmed,
uppercased and de-duplicated, and the cap is 50. It refuses a blank entry, a bare country, a postal
code or any other shape, and an unassigned country. It also refuses an id inside a country that
`geoTargets` targets (the country already covers it, the same overlap rule as Meta's #612 regions)
or that `excludedGeoTargets` excludes. `CreateCampaign` appends the ids to
`targeting.geolocations` after the countries. With no countries it drops the `US` default and names
the campaign's Region after the first id's country. The ad group name lists the countries, then
only the first id and a count of the rest (`redditGeoLabel`, `US-CA+2 more`), so a full list of 50
still fits the 200-rune name limit that only `CreateCampaign` checks. `NormalizeTargetingExclusions` reads the same
effective targeting, so excluding the US beside sub-country ids alone is not an overlap.

`ValidateGeolocations` confirms the ids with one `POST /targeting/geolocations_validations`
(together with any excluded ones, #865).
An id Reddit answers with an `error_message` is a `domain.PreflightRefusal` naming the entry, and
Reddit's text is not quoted. Anything else that leaves an id unconfirmed is a plain error: a failed
read, a body identityjson rejects, a row with no id, an id answered twice, an id the answer omits, an unattributed error,
or a country other than the id's. The dispatcher (`reddit_subcountry_geo.go`) gates the field on
`REDDIT_SUBCOUNTRY_GEO_ENABLED`. It runs the read like the targeting resolution: fail-open in
`PreflightCreate` and fail-closed in `Dispatch`, before anything is created.

Not verified live. Before the flag is turned on, a probe should confirm that the validations answer
echoes each id as sent, and that an ad group accepts region, city and DMA ids beside countries.

## Sub-country exclusions (`subcountry_exclusions.go`, #865)

`CampaignInput.ExcludedSubCountryGeoTargets` are region, city and DMA ids excluded inside a country
the create targets as a whole. `NormalizeExcludedSubCountryGeoTargets` applies the same id shapes,
trimming, de-duplication and cap (50) as `NormalizeSubCountryGeoTargets`; a bare country is refused
with "put it in excludedGeoTargets". It also refuses an id also in `subCountryGeoTargets`, an id
inside a country `excludedGeoTargets` excludes, and an id whose country is not in the effective
whole-country targeting (`effectiveGeoSet`: `geoTargets`, or the `US` default when neither
`geoTargets` nor `subCountryGeoTargets` is given), with its own message when that country is reached
only through `subCountryGeoTargets`. Refusals are `*ExclusionError` on
`excludedSubCountryGeoTargets`. `CreateCampaign` appends the ids to `targeting.excluded_geolocations`
after the country exclusions. `ValidateGeolocations` confirms the targeted and excluded ids in ONE
`geolocations_validations` read, and a refusal names the list the id came from;
`ValidateSubCountryGeoTargets` is that read with no exclusions. The dispatcher
(`reddit_subcountry_exclusions.go`) gates the field on `REDDIT_SUBCOUNTRY_EXCLUSIONS_ENABLED` and
checks the raw key (`redditConfigField`: a case variant, null, `[]` or a non-array is the 400). Its
`validateRedditSubCountryGeo` sends both lists, each only when its own flag is on. Not verified live.

## Gender, language and dayparting (`demographic_targeting.go`, #549 gap 13)

`CampaignInput.Gender`, `Languages` and `Schedule` come from Reddit's public v3 OpenAPI document.
`NormalizeDemographicTargeting` holds the rules: gender `FEMALE` | `MALE` (case-insensitive, a
blank value refused, nil = every gender); languages from `components_enum_targeting_language_codes`
(21 ISO 639-1 codes, upper-cased, de-duplicated, sent in enum order); schedule windows
`{startDay, startHour, endDay, endHour}` (days 0-6 from Sunday, hours 0-23, every field required,
at most `MaxScheduleWindows` = 50, a window that starts where it ends or an exact repeat refused).
Gender and languages go in `baseTargeting`, so the communities/interests retry keeps them. The
schedule goes on the CAMPAIGN create as `schedule: [{start_day, start_hour, end_day, end_hour}]`:
Reddit documents the campaign schedule as available only under campaign budget optimization,
where it replaces every ad group's, and every campaign here is budget-optimized. The Targeting
step names any choice. The document does not say whether a window's end hour is inclusive or
whether overlapping windows are accepted, so windows are sent as given. The dispatcher
(`checkRedditDemographicShape`, `checkRedditDemographicTargeting`) refuses a wrong JSON type, a bad
value, or any of the three while `REDDIT_GENDER_LANGUAGE_DAYPARTING_ENABLED` is off with a
synchronous 400, and `Dispatch` and the client re-check before any request. Not yet sent live.

## One ad per variant (`ad_variants.go`, #549 gap 6)

With `CampaignInput.AdPerVariant` set, a create that AUTHORS its post (`ImageURL` or
`ImageURLSource`, no `PostURL`) and has two or more `Variants` authors one post per variant (its
headline, `destination_url` with `utm_content=variant-N`) before the campaign, then one ad per
authored post in the single ad group (`click_url` with the same variant's UTM, name `<event> - Ad
N`). `ValidateAdVariants` refuses, before any upstream call, more than `MaxAdVariants` (5) or a
blank or over-300-character variant headline. Each variant's post and ad failure is classified with
the promo outcome table and its step is prefixed `Variant N:`. A failed variant does not roll back
the others: the result is a degraded success whose `AdWarning` and final `Variant ads:` step name
the failed variants. A caller cancellation still stops the create with a partial result naming
every post and ad already made, and its `AdWarning` names every variant left without a confirmed
ad, not only the cancelled one. A definite refusal of the campaign create after the variants'
posts were authored is also a partial result (no campaign id, `VariantAds` naming the posts), not
`(nil, err)`, so the claim is kept and a retry does not author the posts again. A late
`ImageURLSource` is called once per post. The result carries `AdIDs` (every confirmed ad, variant
order; `AdID` stays the first, so readers that know only `adId` still see a real ad) and
`VariantAds` (`{variant, postId, adId, outcome}`, `outcome` omitted on a variant a cancelled
create never reached); both are
omitted on a one-ad create. No migration: they live in the campaign row's result blob, like
Meta's per-variant `AdResult`s. `UpdateCampaignTreeStatus` cascades the status toggle over every
ad. The monitor, metrics and settings reads are campaign-level, and the bid, keyword, negative
keyword and budget levers address the single ad group or the campaign, so none of them reads an ad
id; adoption records no ad ids. The dispatcher sets `AdPerVariant` only behind
`REDDIT_AD_PER_VARIANT_ENABLED` (default off) until a live create confirms Reddit serves several
ads from authored posts in one ad group.

## Daily budget at create (`budget_type.go`, #549 gap 9)

`CampaignInput.BudgetType` chooses the campaign's `goal_type`: `""` or `"lifetime"` is
`LIFETIME_SPEND`, the long-standing create, and `"daily"` is `DAILY_SPEND`, which makes `BudgetUSD`
a per-day cap (`ResolveBudgetGoalType`, case-insensitive). `goal_value` is the same micro-unit
amount either way. It is refused before any upstream call when it is neither, and the
`Campaign created` step names the pacing. The dispatcher (`checkRedditBudgetType`) reads the raw
key like `conversionEvent` (exact key, non-blank string, refused while
`REDDIT_DAILY_BUDGET_ENABLED` is off, `"lifetime"` included) and records the row's `budget_type`
by the same resolution, so the budget lever, settings readback and account monitor, which
already map both goal types, compare against the right quantity. Reddit accepted `DAILY_SPEND` on
paused budget-optimized campaigns with an `end_time` on 2026-12-29.

## Placements, platforms and expansion (`placement_targeting.go`, #549 gap 7)

`CampaignInput.Placements`, `Platforms` and `ExpandTargeting` become the ad group's
`targeting.locations`, `targeting.platforms` and `targeting.expand_targeting`, which the create
used to fix at `FEED` + `COMMENTS_PAGE`, `ALL` and `true`. `NormalizePlacementTargeting` is the one
rule set: entries are trimmed and uppercased, must be in `Placements()` (FEED, COMMENTS_PAGE) or
`Platforms()` (DESKTOP, MOBILE_NATIVE, MOBILE_WEB), and are returned de-duplicated in that fixed
order; a blank or unknown entry is a `PlacementError` naming the field and the 1-based entry. An
empty list or a nil `ExpandTargeting` keeps the old default, and `ALL` is not an accepted entry, so
the default has one spelling. `CreateCampaign` applies it before any upstream call; the dispatcher
applies it in `PreflightCreate` (`checkRedditPlacementTargeting`, plus `checkRedditPlacementShape`
for a wrong JSON type) so a breach is a synchronous 400.

All three go in `baseTargeting`, so the communities/interests retry keeps them: a retry that turned
expansion back on would serve beyond what the operator limited the ad group to. Pinned by
`TestCreateCampaign_RetryKeepsPlacementChoices`. A non-default choice is added to the
`Targeting:` step. The dispatcher keeps the three behind `REDDIT_PLACEMENT_TARGETING_ENABLED`
(default off): no live create has sent a non-default value. The config snapshot omits an absent
choice (`omitempty`, `*bool`), so a stored snapshot replays through the gate as the request did.

## Lead generation objective (#946)

`redditObjectiveParams["lead_generation"]` is Reddit's `LEAD_GENERATION` objective as an offsite
lead campaign. Reddit's v3 OpenAPI document (fetched 2026-12-20) marks the lead-gen form endpoints
deprecated (form create answers 410 Gone since 2026-09-30) and points to offsite lead campaigns,
so no form is attached: the ad sends people to the registration page and the campaign optimizes
toward the pixel's `LEAD` event with a CPM bid, like conversions. That goal and bid type are this
service's reading, not documented for the objective. The campaign also carries
`view_through_conversion_type` `SEVEN_DAY_CLICKS_ONE_DAY_VIEW`, the conversions default: Reddit
refused a paused prod create without it on 2026-12-29 (#1174). `attributionWindow` stays
conversions-only, so the value is fixed. `CountedConversionEvent` returns `LEAD` for
it, so the metrics read counts lead conversions. The dispatcher keeps the objective behind
`REDDIT_LEAD_GENERATION_ENABLED` (`reddit_lead_generation.go`), refused as the synchronous 400
while off and re-checked at dispatch, on the decode-failure path too. The gate reads both the raw
`objective` key and the decoded value, so a duplicated key ending in `null` (raw lookup sees the
null, the decode keeps the string) cannot slip past it. No live create has been accepted yet.

## Attribution window (#854)

`CampaignInput.AttributionWindow` is a conversions campaign's `view_through_conversion_type`, which
`redditObjectiveParams` fixes at `SEVEN_DAY_CLICKS_ONE_DAY_VIEW`. Reddit documents two values for a
campaign, `SEVEN_DAY_CLICKS` and `SEVEN_DAY_CLICKS_ONE_DAY_VIEW` (`AttributionWindows`). It needs
campaign budget optimization, which every campaign here uses, and cannot change after publish.
Under CBO an ad group's value must match the campaign's, so the ad groups send none and inherit it.
`ResolveAttributionWindow` canonicalises the value (case-insensitive) and refuses it on any
objective but conversions before the first upstream call. The dispatcher reads
`redditConfig.attributionWindow` (`omitempty`) and keeps it behind
`REDDIT_ATTRIBUTION_WINDOW_ENABLED` (`reddit_attribution_window.go`): set while the flag is off
(either value), a case variant of the key, null, blank, not a string or not a documented value, it
is the synchronous 400 from `PreflightCreate` and is re-checked at dispatch before any Reddit call.
Omitted keeps the default.

## Traffic goal (#942)

`CampaignInput.TrafficGoal` is a traffic campaign's `optimization_goal`, which
`redditObjectiveParams` fixes at `CLICKS`. `CLICKS` is also the only value accepted (`TrafficGoals`).
Like the conversion event it is sent on the campaign and the ad group, which campaign budget
optimization requires to match. `ResolveTrafficGoal` canonicalises the value (case-insensitive) and
refuses it on any objective but traffic before the first upstream call.

`LANDING_PAGE_VISIT` is in Reddit's optimization-goal enum, but the v3 spec's table of goals per
objective ("Create Ad Group") lists it under none. Three paused prod creates on 2026-12-29 were refused
with "Optimization Goal is not valid for this campaign objective type": with bid type CPC, with CPM and
automatic bidding, and with per-ad-group budgets, where the campaign was made and its ad group refused.
So `ResolveTrafficGoal` refuses it by name, before the objective check, and the dispatcher before its
deployment gate, since the flag would not help (`CheckTrafficGoalRefused`, #1175).

The dispatcher reads `redditConfig.trafficGoal` (`omitempty`) and keeps it behind
`REDDIT_TRAFFIC_GOAL_ENABLED` (`reddit_traffic_goal.go`): set while the flag is off (any value), a case
variant of the key, null, blank, not a string or not an accepted value, it is the synchronous 400 from
`PreflightCreate` and is re-checked at dispatch before any Reddit call. Omitted keeps CLICKS.

## Per-ad-group budgets and the spend cap (`adgroup_budgets.go`, #902)

`CampaignInput.AdGroupBudgets`, when non-nil, turns campaign budget optimization OFF. The campaign
is sent `is_campaign_budget_optimization: false` and none of `goal_type`, `goal_value`,
`bid_strategy`, `bid_type`, `start_time`, `end_time`, `optimization_goal`
(`cboOnlyCampaignFields`), `conversion_pixel_id` or `view_through_conversion_type`. Reddit refused a
campaign that still carried the flight and the goal (2026-12-29, #1173); its spec says `start_time`
is "Required and only available when `is_campaign_budget_optimization` is `true`". Each ad group
carries the flight, goal, bidding and pixel, plus the objective's default
`view_through_conversion_type` when it has one; `buildAdGroupBody` also gives it `goal_type` (the create's pacing, `ResolveBudgetGoalType`) and `goal_value` in micro-units,
picked by the ad group's split role (`adGroupBudgetPlan.forTargeting`): `Communities` and
`Keywords` on a split create (#804, decided by `SplitsAdGroups`, the create's own rule), `AdGroup`
otherwise. The communities/interests retry re-sends the same budget. `resolveAdGroupBudgets`
applies the campaign budget's amount rules to each, refuses keys that do not match the ad groups
the create makes, and requires `BudgetUSD` to equal their micro-unit total, so the row's budget
stays the whole create's. `ValidateAdGroupBudgetFloors` holds each ad group to Reddit's $5 daily
minimum (`ValidateBudgetFloor`) over the flight as sent, beside the campaign-level check.
`CheckAdGroupBudgetsCompatible` refuses what Reddit documents only under CBO: an attribution
window (#854), a schedule (#549 gap 13) and a campaign bid strategy (#880). A manual bid is
kept on the ad groups, and the bid lever already defers to the ad group when CBO is off and the
campaign reports no strategy. All of it runs before the first upstream call.

If Reddit refuses a split create's communities, the subreddit ad group is skipped as before and its
budget is simply not spent; the keyword ad group keeps its own. The budget lever (`budget_update.go`
via the dispatcher's `WriteBudget`) keeps refusing a CBO-off campaign with 409
(`domain.ErrBudgetUnwritable`): it will not choose how to split an amount across ad groups. The
settings readback reports the budget unknown for a CBO-off campaign, as before, and since #1173 its
dates too, because the campaign carries no flight; the account monitor likewise shows no flight for
it, so its pacing is unknown. The end-date lever refuses it with 409 and the CBO-off reason.

`CampaignInput.SpendCap` (major units) is the campaign's `spend_cap` in micro-units, with CBO on
or off. Under CBO the spec takes it only with a daily budget, so `CheckSpendCapBudget` refuses it with
a lifetime one unless `AdGroupBudgets` is set (#1176).
`SpendCapMicros`: above zero, at most `redditMaxBudgetUSD`, whole micro-units (refused,
never rounded). The `Campaign created` step names the ad-group budgets and the cap.

Live, 2026-12-29 (paused prod creates): Reddit accepted a CBO-off traffic campaign with a lifetime
budget, and a `spend_cap` of 500 on a CBO traffic campaign with a daily budget of 10. It refused a
`spend_cap` of 60 on a lead generation campaign with a daily budget of 10, naming the field but no
minimum. Not verified live: `view_through_conversion_type` on a CBO-off ad group, and a spend cap
without CBO (Reddit's v3 spec: "Available for non-CBO campaigns and when `goal_type` is
`DAILY_SPEND` for CBO campaigns"). The dispatcher keeps each behind its own flag,
`REDDIT_ADGROUP_BUDGETS_ENABLED` and `REDDIT_SPEND_CAP_ENABLED`
(`internal/dispatch/reddit_adgroup_budgets.go`).

## Display URL of the authored post (#856)

`CampaignInput.DisplayURL` is the `display_url` that `createPromotedPost` sets on every content
item of the post it authors (image, video, carousel or text), next to that item's `destination_url`.
Reddit's post schema (`components_schema_post`, `content[].display_url`) says it "shows instead of
the destination URL" and "must match the destination URL domain". `ValidateDisplayURL`
(`display_url.go`) requires an absolute http(s) URL with no credentials whose host equals every
destination's host (the registration URL, or each carousel card's destination), a leading `www.`
ignored; `CreateCampaign` runs it, and refuses the field beside `PostURL`, before the first
upstream call. The dispatcher reads `redditConfig.displayUrl` (`omitempty`) behind
`REDDIT_DISPLAY_URL_ENABLED` (`reddit_display_url.go`): the type, gate, `postUrl` and URL-shape
rules are the synchronous 400 from `PreflightCreate`; the domain match needs the brief's
registration URL, so `Dispatch` checks it before any Reddit call. Omitted sends none. Both
checks take their destinations from `DisplayURLDestinations`; the value is capped at
`MaxDisplayURLRunes`, and the stored `config_snapshot` keeps only its scheme and host
(`redditSnapshotConfig`), while the full URL reaches Reddit.

## Comments on the authored post (#852)

`CampaignInput.AllowComments` is the `allow_comments` of the post `createPromotedPost` authors
(image, video, carousel or text), which the create used to fix at `false`. Reddit documents the field
only as whether comments are allowed on the post; it does not make the post promoted-only (see the
comment above Step 1.5 in `client.go`). The dispatcher reads `redditConfig.allowComments`
(`*bool`, `omitempty`) and keeps it behind `REDDIT_ALLOW_COMMENTS_ENABLED`
(`reddit_allow_comments.go`): set while the flag is off (`false` included), beside `postUrl` (the
existing post is not changed), or not a boolean, it is the synchronous 400 from
`PreflightCreate` and is re-checked at dispatch before any Reddit call. Omitted keeps `false`.

## Third-party event trackers (`event_trackers.go`, #861)

`CampaignInput.EventTrackers` are sent as `event_trackers` on every ad the create makes, the one-ad
path and one ad per variant alike. Reddit's ad schema (`event_trackers`) takes `[{type: CLICK|VIEW,
url}]` from approved measurement providers only, and `GET /third_party_trackers` lists the accepted
`click_tracker_domains` and `impression_tracker_domains`. `ValidateEventTrackers` checks the shape (at
most `MaxEventTrackers`, CLICK or VIEW, absolute https, no credentials, at most 2048 characters);
`CreateCampaign` runs it, then reads the domains and refuses a tracker whose host is not one of them,
or a subdomain of one, for its type. Both refusals come before the first write. A list the read
leaves out counts as empty; a domains read that fails or whose `data` is not an object fails the
create, as an upstream error rather than a caller refusal, before any write. Errors never quote a
URL. Repeats are not refused, because the config snapshot keeps only each URL's scheme and host and must replay.
The dispatcher reads `redditConfig.eventTrackers` behind `REDDIT_EVENT_TRACKERS_ENABLED`
(`reddit_event_trackers.go`): presence, type, gate and shape are the synchronous 400 from
`PreflightCreate`, re-checked at dispatch.

## Campaign name (multi-campaign cs-3)

`buildRedditCampaignName` composes the data pipeline's 8-segment name, `Events | <event> |
<region> | <objective> | Intent | Social | <project> | ToFU`, validated against
`redditMaxNameRunes` (200) before the first request. Three `CampaignInput` fields, which the
dispatcher reads from the CLAIMED row (never the request), change it for a labelled or later-slot
campaign without adding a segment: `StageToken` (ToFU / MoFU / BoFU) replaces the fixed `ToFU`,
and `Tactic` and `SlotToken` (`#<n>` from slot 2 on) are appended to the Targeting segment
(`Intent retargeting #2`). All three empty composes the legacy name byte for byte. The region is
that of the first country `nameregion` lists (#726; the first sub-country location's country when no
country is targeted), so Spain, Portugal or Ireland is EMEA; `Global` only when none is. Reddit never
looks a campaign up by name, so a second campaign is never bound to the first. Pinned by
`TestBuildRedditCampaignName_LabelTokens` and
`TestCreateCampaign_OverlongLabelledNameRefusedBeforeAnyRequest`; see the dispatch concept for the
dispatcher side.

## Custom audiences (`custom_audiences.go`, #549)

`CampaignInput.CustomAudienceIDs` / `ExcludedCustomAudienceIDs` go into `baseTargeting` as
`custom_audience_ids` / `excluded_custom_audience_ids`, so the communities/interests fallback
retry keeps them, and the "Targeting:" step counts them. `ValidateCustomAudienceIDs` (ids of
letters, digits and underscores in dot-separated runs, `customAudienceIDRe` (#802), at most 64 characters, at most 100 per list, no repeats, none in both lists)
runs before the account-verify GET. `ListCustomAudiences` reads
`GET /ad_accounts/{id}/custom_audiences` through `walkPagesCapped` with a 10-page cap; reaching
the cap returns what was read with `truncated` true rather than failing, unlike account
discovery, because the picker says so. A missing or non-list `data`, an unusable or repeated id,
or more than 5000 audiences is `ErrCustomAudiencesMalformed`. Both shapes come from Reddit's
public v3 OpenAPI document and are unverified live; the dispatcher gates them on
`REDDIT_CUSTOM_AUDIENCES_ENABLED`. See
[Reddit Custom Audiences](../architecture/reddit-custom-audiences.md).

## Pixel list (`pixels.go`, #549 gap 10)

`ListPixels` reads `GET /ad_accounts/{ad_account_id}/pixels` (`list_pixels_by_ad_account` in
Reddit's public v3 OpenAPI document: a required `data` array of `components_schema_pixel` and a
required `pagination`) on the client's account, following `pagination.next_url` with the same
walk as the custom-audience list for at most 10 pages and reporting `truncated` past that. Only
`id`, `name` and `business_id` are decoded. Each id must be 1-64 letters, digits or underscores
(`ValidPixelID`, the form `conversionPixelId` takes); a missing or non-array `data`, an unusable or
repeated id, or more than 5000 items is `ErrPixelsMalformed` with nothing partial. The dispatcher's
`ListRedditPixels` resolves credentials as a create does and is off unless
`REDDIT_PIXEL_LIST_ENABLED` is `"true"` (400 not supported otherwise). The service sorts by name
ignoring case, then id, and serves it as `GET /projects/{project_id}/reddit-ads/pixels`, which the
gateway admits only to `global_marketing_ops` (the shared account lists every foundation's
pixels). Not yet exercised against a live account.

## Retargeting audience create (`retargeting_audiences.go`, #947)

`CreateRetargetingAudience` sends ONE `POST /ad_accounts/{ad_account_id}/custom_audiences`
(`create_custom_audience`) with a `PIXEL_RETARGETING` (`pixel_audience_config`: `targetings`,
`lookback_window_days` 1-90, `pixel_ids` = the account config's `ConversionPixelID`) or
`ENGAGEMENT_RETARGETING` (`engagement_audience_config`: `tracking_types`, `lookback_window_days`
1-180, 1-500 `campaign_ids`) body. `NormalizeRetargetingAudience` checks every published rule first
(`ErrRetargetingAudienceInvalid`; no caller value in its text), and a pixel audience on an account
config without a usable pixel is `ErrConnectionPixelMissing`; neither sends anything. The POST goes
through `requestNoThrottleRetry`, so a 429 is not retried into a second audience. A 2xx whose raw
body repeats a key, whose `data` is not an object, or whose id fails `ValidCustomAudienceID` is
`ErrRetargetingAudienceUnconfirmed`: the audience may exist. Not yet exercised against a live
account; the dispatcher gates it on `REDDIT_AUDIENCE_CREATE_ENABLED`.

## Conversion events (`conversion_events.go`, #1213)

`SendConversionEvents(ctx, spec)` sends website conversions with Reddit's Conversions API,
`POST /pixels/{pixel_id}/conversion_events` (`post_conversion_events`, OAuth scope `adsconversions`). From Reddit's
public v3 OpenAPI document (copy of 2026-12-29), never run live.

- `NormalizeConversionEvents` is the pure rule set the service, dispatcher and client all run, on top of the shared
  [conversiondata](internal-platform-conversiondata.md) checks. Contact details are accepted only as SHA-256 hashes. The
  document does not say that hashes may be sent; Reddit's own Google Tag Manager template sends them in the same fields.
- At least one of `click_id`, `rdt_uuid`, an IP address or a hashed email, phone or external id is needed. The 7-day age
  limit and the 200-event cap are this service's; Reddit takes 1,000 events and its document names no age.
- `event_time` goes out in epoch **milliseconds**, `event_id` as `metadata.conversion_id`, and `action_source` is always
  `WEBSITE`. Limited Data Use is `modes: ["LDU"]`, with the country and region the caller gave.
- `checkConversionPixel` first lists the ad account's pixels. A pixel that is not there is a `PreflightRefusal`; a
  failed read, or a list too long to read whole, is a `ConversionEventsNotSentError`, which never unwraps. A
  refused token refresh is one too, definite, naming the credential or this service's request.
- The POST is sent once (`requestNoThrottleRetry`). Reddit answers with a sentence, not a count: the number in the
  documented sentence is returned, and any other sentence is nil, not an error. A 2xx without a message is unconfirmed.
- Reddit's description says a repeated `conversion_id` is not processed twice, so sending again is safe. It holds within one channel, so
  the browser pixel's `WEBSITE` event with the same id counts as the same one.

## Customer lists (`customer_lists.go`, #1214)

`CreateCustomerList(ctx, name)` makes an empty `CUSTOMER_LIST` audience (`POST /ad_accounts/{id}/custom_audiences`), and
`ChangeCustomerList(ctx, change)` adds people or removes them (`PATCH /custom_audiences/{audience_id}/users`, 204), both
under the `adsedit` scope. From Reddit's public v3 OpenAPI document (copy of 2026-12-29), never run live.

- People are named only by the SHA-256 hash of their email, sent in one `EMAIL_SHA256` column. `CheckCustomerListChange`
  takes 1-2,500 different hashes (Reddit's limit) and checks each with
  [conversiondata](internal-platform-conversiondata.md)'s `CheckHash`. No error holds a hash.
- `checkCustomerList` reads the audience before a change. One Reddit does not know, one of another ad account, or one of
  another type is a `PreflightRefusal`: the token may be able to edit other accounts' audiences.
- A failed read, or a request that was never sent, is a `CustomerListNotChangedError`, which never unwraps. A refused
  token refresh and a 4xx other than 408 and 429 are `Definite`, and their text names the remedy.
- Both writes are sent once (`requestNoThrottleRetry`). A create may have made a list after an unclear answer; a change can
  be sent again, since a person is on the list or not.

## Targeting search (`targeting_search.go`, #870)

`ListGeolocations` reads `GET /targeting/geolocations` (`list_geolocations`) with `country` and,
when given, `cities_search`; `postal_code` is never sent. `ListInterests` reads
`GET /targeting/interests` (`list_interests`). Both decode the documented `{"data":[...]}` body,
refuse a body `identityjson` rejects, and follow `pagination.next_url` for at most 10 pages
(the spec documents none); a geolocation next page must keep the same `country` and
`cities_search` and carry no `postal_code` (`walkPagesChecked`, which checks the continuation's filters and
that it repeats no earlier page (comparing paths with the query re-encoded, so a reordered
repeat is caught) before applying the page cap, so a bad or cyclic one on the last
page fails the read). At the cap a geolocation read
returns what it read with `truncated` set, while an interest read fails. A geolocation with `postal_code` set or a postal-shaped id is dropped;
every other entry must have a country, region (`US-VA`), DMA (`662`) or city (`CA:6167865`) id
of the country asked for (the kind is read from that shape, reusing `subcountry_geo.go`'s
patterns), a name with at least one visible character (not a space, format character or variation selector), a DMA row whose `dma` field equals its id, a name and region of at most 200 characters with no
control character (checked raw, before trimming), a DMA of 1-999 and no repeated id. An
interest needs a 1-64 character id of letters, digits and underscores, unique ignoring case, and
a name with at least one visible character and no control character. Anything else is `ErrTargetingListMalformed` with nothing partial and no Reddit
text. `NormalizeTargetingSearch` is the one parameter rule set, shared by the service (400) and
the dispatcher. The dispatcher (`internal/dispatch/reddit_targeting_search.go`) merges the
location reads, caches the interest list and each country's geolocation listing for 10 minutes
(#884; concurrent misses of one key share one walk, and a listing cut at the page cap is not
cached) and is off unless
`REDDIT_TARGETING_LOOKUP_ENABLED` is `"true"`; see
[Reddit Targeting Search](../architecture/reddit-targeting-search.md).

## End time update (`schedule_update.go`, #903)

`ScheduleEndTime` turns a `YYYY-MM-DD` end date into the `end_time` the create path sends (00:00 UTC
of that day) and `ParseTimestamp` reads a start/end in the `+00:00`, `Z` or fractional RFC 3339 forms.
`GetAdGroupSchedule` is a pure read of `GET /ad_groups/{id}` (id, account, `campaign_id`,
`start_time`, `end_time`; 404 → nil). `UpdateCampaignEndTime` and `UpdateAdGroupEndTime` PATCH
`/campaigns/{id}` and `/ad_groups/{id}` with `{"data":{"end_time":...}}` only, after the ownership read
(`verifyEntityAccount`). A 429 is retried (the PATCH converges), and any failure after a retried 429 is
unconfirmed; a definite 400/422 is `ErrScheduleRefused`; a 2xx body `identityjson.Check` refuses (a
duplicated `data`, `id` or `end_time` key, checked before the empty-data shortcut), or an echo naming
another entity, account or end instant, or an explicit `null` or non-string `end_time` (an omitted one
makes no claim), is unconfirmed. UNVERIFIED: that Reddit's update endpoints accept `end_time` is inferred
from the create bodies; no live PATCH has run, so the dispatcher's gate is off by default.

## Community validation and interest resolution (`targeting_resolution.go`, #549 gaps 4 and 8)

`NormalizeSubreddits` now holds the subreddit rules `CreateCampaign` applied inline (trim, strip
`r/`, drop blanks and case-insensitive duplicates), so the dispatcher resolves exactly the names a
create sends.

`ResolveCommunities` confirms each name with `GET /targeting/communities?names=a,b,…` (exact
names, comma-separated, at most 50 per call, `page.size=1000`). It follows `pagination.next_url`
through `walkPagesCapped` (same origin, at most 10 pages) and returns Reddit's own spelling in
request order. `ResolveInterests` reads `GET /targeting/interests` (`data[]` of
`{id, name, category}`). An entry equal to an id, ignoring case, is that id. Otherwise the entry
must equal exactly one name (trimmed, ignoring case), and that interest's id is used. Duplicates
after resolution are dropped.

Both return a `domain.PreflightRefusal` naming the 1-based entry for a value Reddit does not offer
(an unknown community, an unknown or blank interest, or a name two interests share), and for a
list over its cap (100 communities, 200 interests). Since #792 every community Reddit does not
list is named in one refusal (`entry 9 ("cncf") and entry 10 ("containerization") are not
targetable Reddit communities`; one entry keeps the singular wording), so the operator fixes them
all before resubmitting. Each keeps the `entry N (value)` form self-serve matches before showing
the refusal. A community entry counts the caller's list
as sent: `NormalizeSubredditEntries` carries each kept name's original position. A lookup that
fails or cannot be believed is a plain error: a body identityjson rejects, a missing data list, an
entry without a name or id, a repeated interest id, or a walk still paging at the cap. The
dispatcher refuses the caps on the config alone, before any credential or Reddit call.

The dispatcher (`reddit_targeting_resolution.go`) runs them twice while
`REDDIT_TARGETING_RESOLUTION_ENABLED` is `"true"`:
- In `PreflightCreate`: a refusal is the synchronous 400, marked `UpstreamConsulted` so the
  orchestrator records the read. A lookup that cannot run fails open.
- In `Dispatch`, before the campaign is created: here both kinds of failure fail the job with
  nothing created.

The ad-group 400 fallback that drops communities and interests is unchanged, as a last resort.

Not verified live: neither read has been exercised against a live account. Before the flag is
turned on, a probe should confirm the interests shape (that the ad group takes the listed ids,
and whether the list paginates) and whether the communities `names` filter ignores case. Names
are sent as the caller spelled them and matched ignoring case.

## Video posts (`CampaignInput.VideoURLSource` / `ThumbnailURLSource`, #549 gap 5)

When both sources are set, and `PostURL`, `ImageURL` and `ImageURLSource` are all empty, Step 1.5
authors a **VIDEO** post instead of an IMAGE one. The endpoint is the same one
(`createPromotedPost`, now taking a `promotedPostMedia`), with `"type":"VIDEO"`,
`content[0].media_url` set to the video, and the top-level `thumbnail_url` that
`components_schema_post` requires for video posts. Both URLs are obtained late (`lateMediaURL`,
video first) immediately before the post, and each gets `validateImageURL`'s shape check. A missing
source, a mix with a post URL or an image, a source error or a bad URL is `(nil, err)` before any
mutating request. A post failure follows the image path's outcome table unchanged. A definite
campaign refusal after a successful or unconfirmed video post returns a partial result naming the post, not
`(nil, err)`, so the claim is kept. The success
step reads "Authored promoted video post". The dispatcher keeps it behind `REDDIT_VIDEO_ENABLED`:
see [Reddit Video Posts](../architecture/reddit-video-posts.md).

## Carousel posts (`CampaignInput.CarouselCards`, #661)

When `CarouselCards` is non-empty, and `PostURL`, `ImageURL`, `ImageURLSource` and the video
sources are all empty, Step 1.5 authors a **CAROUSEL** post (`carousel.go`): `"type":"CAROUSEL"`
with one content entry per card (`media_url`, `caption` = the card headline, the post's
`call_to_action`, and the card's `destination_url` with the post's UTM parameters and
`utm_content=card-<k>`, via `carouselCardUTM` and `buildRedditUTMURLFrom`). `validateCarouselInput` checks 2 to 6 cards, each with a source, a
headline of at most 180 characters and an absolute http(s) destination without userinfo, before any
request; `resolveCarouselCards` mints every card URL late, in order. Outcomes are the video post's,
including the partial result after a campaign refusal; the success step reads "Authored promoted
carousel post". The dispatcher keeps it behind `REDDIT_CAROUSEL_ENABLED`: see
[Reddit Carousel Posts](../architecture/reddit-carousel-posts.md).

## Text posts (`CampaignInput.TextBody`, #1215)

When `TextBody` is set and every other creative is empty, Step 1.5 authors a **TEXT** post (`text_post.go`), which Reddit
calls a free-form ad: `"type":"TEXT"`, the text as `body`, `is_richtext` false, and one content entry with the
`call_to_action` and the UTM'd `destination_url` but no `media_url`. `validateTextInput` checks, before any request, that
it is the only creative, that the objective is not `video_views`, and the body (`NormalizeTextBody`: 1 to 40,000
characters, no control characters other than line breaks and tabs). Outcomes are the video post's, including the partial
result after a campaign refusal; the success step reads "Authored promoted text post".

`checkRedditTextChoice` (`internal/dispatch/reddit_text_ads.go`) applies the same rules for the synchronous 400, behind
`REDDIT_TEXT_ADS_ENABLED`, and refuses two or more variants while one ad per variant is on. Not offered: rich text, a
thumbnail, one text ad per variant. From Reddit's public v3 post schema, never sent live. **Probe before the flag goes
on:** one paused create, to learn whether Reddit takes a text post without a thumbnail and shows its button and
destination.

## One ad group's or one ad's status (`entity_status.go`, cs#900)

The per-entity pause/resume levers read before they write. `GetAdGroupStatus` and `GetAdStatus` read
`GET /ad_groups/{id}` and `GET /ads/{id}` (the top-level single-entity form, cs#800) with the
ownership read's checks — the raw body through `identityjson.Check`, the id echoed, `ad_account_id`
equal to the connection's (`EntityAccountError` otherwise) — and return an `EntityStatus` (`ID`,
`CampaignID`, an ad's `AdGroupID`, `ConfiguredStatus`). A pure read: any failure is definite.
`SetEntityStatus` sends ONE `PATCH {configured_status}` to the path of an `EntityStatus` such a read
produced; anything else is refused before a request, so the account check always precedes the
write. A 429 is retried through `requestCounted`, and any failure after a retried 429 is
`retriedUnconfirmedError` (UNCONFIRMED), as in `UpdateAdGroupBid`. Classify its failure with
`IsOutcomeUnconfirmed`. `ValidateEntityID` is the transport guard
(letters, digits, underscores, at most 64 bytes, nothing trimmed), pinned to the design's Pattern by
`internal/apivalidation`.

`ActivateCampaignTreeHolding` is the campaign ACTIVATE that leaves the held ad groups and ads
PAUSED: the activate guard runs on the full lists, then `activateCampaignTree` (the ACTIVATE half
`UpdateCampaignTreeStatus` now shares) skips the held ids, account-checks every node it sends before
the first PATCH, and keeps the order ads, ad groups, campaign last. It reads nothing about the held
entities; the dispatcher proves them paused first.

## One ad's creative (`ad_creative.go`, cs#945)

`ValidateAdCreative` applies the create path's rules to a new creative and sends nothing: a
required headline of at most 300 characters, a Reddit CTA label (default Learn More), exactly one of
an `ImageURL` (`validateImageURL`) or a late `ImageURLSource`, and an optional `ClickURL`
(`validateRegistrationURL`). Refusals are `PreflightRefusal` with fixed sentences that echo no URL.
`ChangeAdCreative` takes an `EntityStatus` from `GetAdStatus` (whose read now also carries the ad's
`PostID` and, unexported, its `click_url`), so the account check precedes the write. It authors ONE
IMAGE post through `authorPromotedPost` — the body `createPromotedPost` now builds through it from a
`promotedPostSpec`, unchanged — with the new click URL or else the ad's current one as destination
(none usable is a refusal before any write), never retried on 429. Then ONE `PATCH /ads/{id}
{post_id[, click_url]}` through `requestCounted` (a failure after a retried 429 is UNCONFIRMED). A
failure at or after the post is an `AdCreativeError`: `PostID` set when the post exists and the
PATCH failed (`AdUnconfirmed` says whether it may have applied), or `PostUnconfirmed` when the post's
own outcome is unknown (or its id is malformed). A definite post refusal is a plain error. The new
post is always an IMAGE post with comments off and no display URL: the original create's
`allowComments`, `displayUrl`, video or carousel are not carried over. The ad's previous post is
not deleted, and other ads may still use it: a split create points the ads of every ad group at the
same post. The PATCH shape follows
`components_schema_ad_patch` and is unverified live. The probe that `REDDIT_AD_CREATIVE_UPDATE_ENABLED`
waits on (GET the ad, PATCH `post_id`, GET again on a paused test campaign) must include a video- or
carousel-post ad, to learn whether Reddit lets such an ad point at an image post; if it refuses,
`getEntityStatus` must decode the ad's post type and the lever refuse non-image ads before
authoring.

`EntityStatus` also carries Reddit's `name` (cs#911), trimmed, for `list-reddit-campaign-entities`;
a name longer than `maxEntityNameLen` (512 bytes) is dropped rather than cut.
