---
type: "Go Package"
title: "internal/platform/hubspot"
description: "HubSpot API client (email channel): bearer auth, request layer with 429 retry, marketing-email + CRM-list + event-def + marketing-campaign operations, and marketing-email statistics reads — a UTC calendar range selects which emails are in scope BY SEND DATE and the counters returned are that email's totals to date, behind fail-closed guards for untrustworthy bytes (identityjson), a dishonoured filter, an unrecognized or partially renamed counter vocabulary, a negative or explicitly null counter, and an empty match set (no SENT email with that id in the span — a send outside it, a draft, and a nonexistent id are indistinguishable). Also reads list MEMBERSHIPS (paged, with truncation reported rather than swallowed), the legacy v1 NAME of a list v3 can no longer see, and the lists a prior marketing email actually targeted. The same statistics read also serves the email account monitor over an explicit send-date span. It also clones an Automation v4 workflow into a disabled send series (CloneFlowWithEmails): read-only on the source, steps walked from its start action, emails, dates and enrollment replaced, suppressions merged, and a source with parallel arms, a loop, an unreachable send or dated step, or an unrecognised step refused before anything is created."
resource: "internal/platform/hubspot"
tags:
  - platform-client
  - hubspot
  - email
  - go-package
timestamp: "2026-07-20T00:00:00Z"
---

# internal/platform/hubspot

Package hubspot is the HubSpot API client for the EMAIL channel (LFXV2-2770). It
drives HubSpot's email surface: marketing-email search/get/clone, draft-update
(subject + sender) and draft rich-text CONTENT read/write (GetEmailHTMLWidgets /
SetEmailHTMLWidgets, added with UTM link tagging in LFXV2-2775 — the write READS the
draft first and PATCHes the whole `content` object back with only body.html changed,
every other byte re-sent verbatim, because HubSpot treats submitted content as
AUTHORITATIVE on a drag-and-drop email: a partial patch destroys the draft rather than
merging into it. GetEmailHTMLWidgets returns []EmailHTMLBlock in the layout reading
order flexAreas records, not an unordered map — a Go map's iteration order is randomised
and the per-widget `order` field is absent on every drag-and-drop template observed.
"The first block" is well defined ONLY where the layout places one: a CLASSIC template
has no flexAreas, so every block falls through to sorted key order and blocks[0] is
whichever opaque module id sorts first — as likely the footer as the opening paragraph.
Each block therefore carries `Placed`, reporting whether its position came from the
layout or only from that sort, and a caller that means "the top of the email" must
require it rather than trust the index), CRM
contact-list search/get/create/filter-update (no delete), and event-definition
lookups. Credentials and account
configuration are injected via `NewClient`; the package never reads environment
variables or touches the database. In production the bearer token is a field inside the
connection's ENCRYPTED credentials blob (there is no `private_app_token` column on
`hubspot_connections`); the connection layer decrypts it and injects it here.

## Auth (simplest of all the clients)

Unlike the ad-platform clients — Google Ads (OAuth2 refresh→access flow), X (OAuth
1.0a signing) — HubSpot authenticates with a **static private-app bearer token**.
There is no token-exchange endpoint: `doRequest` just attaches
`Authorization: Bearer <token>` from the injected `Credentials.PrivateAppToken`. A
missing token is a definite pre-send error.

## Request layer

`doRequest` applies the repo's standard discipline, mirroring the
googleads/reddit/meta/twitter clients:

- **No-follow redirects** enforced on whatever client is in use — including one
  supplied via `WithHTTPClient` — by rebuilding a FRESH `*http.Client` from the
  caller's reusable exported fields (Transport/Jar/Timeout) + `noFollow`, so the
  caller's client is never mutated. A 3xx is surfaced, not followed.
- **Bounded reads** (`maxResponseBody+1`, 10 MiB).
- **Typed body-free errors:** a non-2xx surfaces an `apiError` whose `Error()`
  renders only method/path/status — the response body is not retained (the request
  layer drains it for connection reuse but keeps no snapshot), with one exception: for a
  400, up to 16 KiB of the body is read to classify it, and when HubSpot categorises it as
  `VALIDATION_ERROR` its `message` (whitespace-collapsed, at most 300 runes, cut on a rune
  boundary) is kept on the unexported `apiError.validation` — absent from `Error()`,
  readable only through `ValidationMessage`, and returned by the custom-audience handlers
  in their 400 body (`"HubSpot rejected the request: " + ValidationMessage(err)`), so that
  HubSpot-authored text DOES reach an API response there. Nothing else is kept from the
  body, and that 400 `VALIDATION_ERROR` category is the only classification this client
  makes on it; retaining the body on an exported field could leak a HubSpot error
  envelope's request material via reflection/JSON of the error even though `Error()`
  omits it. A new caller of `ValidationMessage` must treat its result as upstream text.
  A round-trip failure after the request was plausibly sent, or a 2xx whose body can't
  be read, is a `transportError`; it is ambiguous ONLY for a
  MUTATING call (`IsUnconfirmed` returns `transportError.Mutating`) — an idempotent
  read/search that failed in transit landed no mutation and is safely retryable. Its
  `Error()` peels
  every nested `*url.Error` layer (`safeCause`) so the request URL — which can carry
  query secrets — never leaks, while `Unwrap()` keeps the cause for `errors.Is/As`.
  A DNS/connect-time dial failure (`isPreSendDialError`) is a clean pre-send error
  (definitely not sent), rendered URL-free.
- **429 retry gated on an explicit `idempotent` flag:** a rate-limited idempotent
  call (a GET read) is retried up to `retryMax` with a bounded backoff honoring
  `Retry-After` (a server value over `maxRetryWait` aborts rather than sleeping
  pointlessly). A NON-idempotent call (a list/email create/clone) is NOT retried —
  HubSpot creates have no idempotency key, so a 429 whose first attempt may already
  have committed would double-create; it returns the 429 as an `apiError`
  immediately.

## Marketing-email operations (LFXV2-2779)

`email.go` builds on `doRequest`: `SearchEmails`/`GetEmail` (idempotent reads),
`CloneEmail` (`POST /marketing/v3/emails/clone`), `PatchEmailSettings`
(subject + the v3 `from` object's `fromName`/`replyTo`; preview/preheader text is
NOT a first-class v3 field, so it is deliberately not offered — see LFXV2-2775), and
`SetSendList`. Both `PatchEmailSettings` and `SetSendList` PATCH the DRAFT route
(`/marketing/v3/emails/{id}/draft`) — the base `/{id}` route mutates the LIVE email,
so draft edits must go through `/draft`. Creates/clones/PATCHes pass
`idempotent=false` (no idempotency key → a retried 429 could double-create). A clone
with a 2xx-no-id, and a clone/PATCH with an UNDECODABLE 2xx body, are surfaced as
UNCONFIRMED (a PATCH that returns a 2xx with no id just substitutes the requested id —
the update applied, so that is NOT unconfirmed). A mutating 429/3xx/5xx apiError is
flagged `Ambiguous` (see `IsUnconfirmed`), so the caller verifies rather than
blind-retrying. A GET (read) is never UNCONFIRMED — a malformed read is a plain error,
safely retryable.

`SearchEmails` and `SearchEmailsMatching` share one walk (`walkEmails`) over
`paging.next.after`, up to `maxListPages` (200). Two behaviours
differ by whether a query was given, and the split is deliberate (LFXV2-3197). A FILTERED search
reads far more pages -- `maxFilteredScan` (2000) rows or `maxFilteredPages` (20), whichever comes
first -- because truncating it early would answer "no such email" about an email on a later page,
and the callers of a lookup act on that absence. It is not unbounded: unbounded, a query matching
nothing walked the entire portal and died on the request deadline, so the caller saw a connection
error instead of "no matches". An UNFILTERED one — an empty `q`, the picker's
default first screen, where every row matches and the walk is therefore at its worst — stops at
`maxUnfilteredEmails` (500) rows taken in SERVER order and sorted client-side afterwards. Those
500 are NOT a guarantee of the newest in the portal: under a bound the two cannot both hold, and
the trade is acceptable only because a degraded order on a picker is a less useful list rather
than a wrong answer. Nothing that must be correct depends on it.

`SearchEmailsMatching` is the same walk under a CALLER-SUPPLIED predicate, with identical
bounds and the identical `ErrSearchIncomplete` contract; a nil filter is the unfiltered case.
It exists because the `query` `SearchEmails` takes is never sent upstream -- the request
carries `limit`/`sort`/`includedProperties`/`after` and nothing else, and matching is entirely
client-side. So a caller needing a richer rule than "substring of name or subject" gains
nothing from calling `SearchEmails` once per term: every term re-reads the SAME pages. The
last-sent listing (`internal/dispatch`) was doing exactly that, paying up to 40 page GETs for
what one walk answers in 20. `SearchEmails` is now only the substring match rule expressed
over this walk, which keeps the template picker's published behaviour identical by
construction rather than by inspection. A predicate sees a COMPLETE row -- `AppURL` is built
before the filter runs. Note that a stricter predicate reaches the bound with nothing accepted
more often than a substring does, so `ErrSearchIncomplete` is MORE likely on a very large
portal: an event with no prior send in a portal over `maxFilteredScan` emails now yields a
recoverable failure rather than an empty list, which is the right side of that trade.

`SearchEmailsAnyPhrase` (`email_phrase.go`) is that walk under a WHOLE-WORD, ANY-OF-PHRASES
predicate: the template picker's brand-and-event scope. One event is named several ways across its
own templates ("Open Source Summit Japan + AutoLinux + Embedded Linux" ships emails named "OS Summit
Japan + AutoLinux + ..."), so no single substring finds them all, and one walk serves every phrase
for the reason above. Matching is on words, not substrings: both sides are lower-cased and every
run of non-letter, non-digit characters collapses to one space (`normalizePhrase`), and the test is
`" "+name+" "` containing `" "+phrase+" "` -- so `KubeCon+CloudNativeCon` matches `kubecon`, while
`KubeConference` and `Open Source Summitry` do not. At most `maxSearchPhrases` (8) phrases; a set
that normalises to nothing is refused before any request, because walked it would be the
unfiltered listing presented as a scoped one. Same bounds and `ErrSearchIncomplete` contract as
`SearchEmails`.

`includedProperties` restricts the projection to `name`, `subject`, `updatedAt`, `state` and
`publishDate`. The
list endpoint returns FULL email content by default, which at `limit=100` can exceed the client's
response cap. `state` is REQUESTED rather than assumed — `Email.State` decodes to `""` for any
field not named here, so a consumer promised a lifecycle state would otherwise read an empty
string from every row.

`publishDate` is named for the same reason and on the same terms: `updatedAt` is when an email
was last EDITED, so the last-sent listing ranking on it read an ancient email touched last week
as the most recent send. Projecting it puts the send date on the LIST rows, where it can
influence WHICH rows are selected rather than only the handful already chosen. `Email.PublishDate`
is an `EmailTime`, whose `""` means UNKNOWN and never the zero time — a portal that ignores
`includedProperties` leaves every row blank, and reading that as 1970 would sort a real send
behind nothing at all. `ParseEmailTime` (shared with `sortEmailsByUpdatedDesc`) reads RFC 3339
and epoch millis and returns the zero time for anything else, so callers can tell unknown from
old.

**`EmailTime` is a decode HAZARD defused, not a convenience.** It is a `string` underneath, with
an `UnmarshalJSON` that accepts a JSON string, a bare number or `null` and carries the raw text
through for `ParseEmailTime` to interpret. The type matters because `walkEmails` decodes a whole
PAGE in one `json.Unmarshal` and returns on ANY error, and `SearchEmails` shares that walk: a
plain `string` field would fail the entire page — taking the connection-service template picker
down with it — the first time one row's `publishDate` arrived as epoch millis rather than
merely leaving that row's date blank. `ParseEmailTime` already reads epoch millis, which a
`string` field can never receive, so the wire shape was being guarded against in one place and
assumed in the other. A shape that is neither string, number nor null is still a real error and
is reported as one. `Email.UpdatedAt` stays a plain `string` deliberately: it is consumed as a
string by `internal/dispatch` and `internal/service`, and its quoted shape is proven in
production.

`GetEmailSendLists` decodes `publishDate` as `EmailTime` too, and that is the site where the
hazard actually bites. It reads the SAME field from the SAME endpoint, but its value is the
AUTHORITATIVE send date — what the last-sent ranking re-sorts on after the fan-out and what
its second future-date gate tests. Left as a plain `string`, one numeric date would fail that
read for every candidate row; each row would come back `ListsUnavailable`, the authoritative
gate would never run, and an email merely BOOKED for next month would be reported as a past
send. Defusing the shape on the list rows alone would have left exactly that path open.

**`GetEmailType` and `EmailTypeLocalTime`:** `GetEmailType` reads one email and returns only its
`type` (`BATCH_EMAIL`, `LOCALTIME_EMAIL`, and so on). The type is HubSpot's DERIVED send mode, and
`CloneEmail` copies it, so an email cloned from a template inherits the template's mode. That matters
because HubSpot does not allow an A/B test on an email set to send "based on recipients' time zones"
(`EmailTypeLocalTime`, `LOCALTIME_EMAIL`): `ab-test/create-variation` answers HTTP 400 for it. The read
decodes `id` and `type` alone rather than going through `GetEmail`, because `Email` is also the shape
the dispatcher persists in the campaign `Result` blob and a new field there would change what is
stored. A response with no `type` returns `""` and a nil error: absence means "cannot tell", and the
caller (the dispatcher's A/B pre-check, which fails open) decides what to do with it. A 2xx with no
`id` is a plain malformed-response error, not UNCONFIRMED, because it is a read. That a live portal's
v3 read returns a top-level `type` has not yet been confirmed from this client's own request.

**`SetSendList` recipients (ILS-only):** a HubSpot email's recipient list goes in
`contactIlsLists` (ILS list ids). HubSpot's ILS migration removed functional support
for the legacy `contactLists` recipient field after 2024-10-31 (it's silently
non-functional now), so this client NEVER emits `contactLists` — callers resolve an
ILS list id from the Lists v3 API. The client sends a COMPLETE `to` (clearing
`contactIds` so no clone-source contacts leak) with `contactIlsLists.include` = the
send lists + `.exclude` = suppressions.

`SetSendList(ctx, id, ilsListIDs []string, suppressionListIDs []string)` takes EVERY include list,
because `contactIlsLists.include` is an array and an audience attached from several existing lists
(`include_list_ids`) sends to all of them with no composed master. The ids are trimmed and
de-duplicated in order (`uniqueIDs`, a fresh slice — never an in-place compaction of the
caller's), at least one must remain, and an include id that is ALSO a suppression is refused for
every include id, not just the first: HubSpot applies exclusions after inclusions, so that list
would be sent nothing while the send reports success. Single-list callers pass a one-element slice.

## CRM contact-list + event-definition operations (LFXV2-2780)

`lists.go`: `SearchLists` (`POST /crm/v3/lists/search` — constrains to contact lists
SERVER-SIDE via the `objectTypeId "0-1"` request field (a valid `ListSearchRequest`
field per HubSpot's v3 docs), with a per-hit `ObjectTypeID` check kept as
defense-in-depth; follows `offset`/`hasMore` pagination with a repeated-page guard;
`includeFilters` is a GET-single-list field, NOT a search field, and is not sent;
`SearchListsAnyType` is the same search with no `objectTypeId` and no per-hit drop, for asking
whether a NAME is taken, since list names are unique per portal across object types),
`GetList` (with `includeFilters=true`
so the filterBranch + processingType come back),
`CreateList` (`POST /crm/v3/lists` — canonical no-trailing-slash path, since the client
refuses redirects; DYNAMIC, contact objectTypeId `0-1`),
`UpdateListFilters` (`PUT …/update-list-filters`), and `ListEventDefinitions` (whose
human label is nested under `labels.singular`/`.plural`, not a top-level field, and
which does NOT request `includeProperties` — that payload is discarded). **List size
has TWO shapes** (`List.resolveSize` normalizes both): GET/CREATE
(`PublicObjectList`) carry a top-level integer `size`; SEARCH hits have no top-level
size and instead expose `hs_list_size` as a STRING under `additionalProperties`,
requested explicitly. `ListEventDefinitions` resolves `fullyQualifiedName` for
BEHAVIORAL_EVENT filters, and decodes each definition's `objectTypeId` -- the id a list's
`UNIFIED_EVENTS` branch carries as its `eventTypeId` -- so a list description can name the event
a rule is about. `SubscriptionDefinitionNames` (`subscriptions.go`, `GET
/communication-preferences/v3/definitions`) maps email subscription ids to names for the same
reason -- GDPR and opt-out suppressions are built from subscription-status filters -- and accepts
the id as a string or a number; it needs the communication-preferences read scope, and its
caller treats any failure as "no names".

`filterBranch` is passed through as OPAQUE JSON — HubSpot's shape invariants (OR-root
with AND sub-branches, no nested ORs, `IN_LIST` not `LIST_MEMBERSHIP` in membership
branches) belong to the audience-builder (LFXV2-2774), not this transport client. A
create's 2xx-with-no-id is UNCONFIRMED. List/get responses are decoded from BOTH the
`{"list":{…}}` wrapper and the bare top-level shape HubSpot variously returns.

## Marketing-email statistics (LFXV2-3058)

`statistics.go` adds `GetEmailMetrics`, the read that backs the email channel's metrics:
`GET /marketing/v3/emails/statistics/list?startTimestamp&endTimestamp&emailIds`, an
idempotent read (so a 429 IS retried). It returns the same `model.CampaignMetrics`
every ad platform returns, plus an `Email` sub-object of six email-specific counters. Two
of the six deliberately overlap the shared fields: `Opens` also populates `Impressions`
(an open IS the recipient rendering the creative) and `Clicks` is the same event in both
channels, so a consumer reading the sub-object never has to know which ad-shaped field the
email channel was mapped onto. The other four — `Sent`, `Delivered`, `Bounces`,
`Unsubscribes` — have no ad-platform analogue.

The v3 contract was verified against HubSpot's own generated client rather than the
docs (which are auth-gated): the response is
`{"emails": [int], "campaignAggregations": {...}, "aggregate": {"counters": {...},
"ratios": {...}, "deviceBreakdown": {...}, "qualifierStats": {...}}}`.

**`counters` is an OPEN map** — the v3 schema types it `map[string]int` and enumerates
no keys. That is the whole reason for the guards below.

### The span selects emails by SEND date; it does not window the counters

This is the single most important thing to know before reading a number out of the
result, and it is easy to get backwards. The generated contract describes the operation
as returning "aggregated statistics of emails SENT in a specified time span", and
`emails` as the list of emails sent during it. So `startTimestamp`/`endTimestamp` choose
WHICH EMAILS are in scope, by send date. The counters that come back are that email's
totals to date — not the opens and clicks that occurred inside the span.

Two consequences, and neither may be papered over:

- A span containing the send date returns the email's aggregate counters. `today` and
  `last_30_days` on an email sent this morning return the SAME numbers.
- A span not containing the send date returns nothing at all, reported as
  `ErrNoSentEmailInWindow` (below) rather than as zeros.

`model.CampaignMetrics.Window` therefore records what was ASKED, not a period the
counters are scoped to. Presenting these as "opens in the last 7 days" would be false.
Genuine event-time windowing needs a different HubSpot source — the email-events API,
which timestamps each open and click — and is deliberately not attempted here.

### The five fail-closed guards, and why zeros were the wrong answer

A metrics read has a caller that acts on an absence: zeros read as "this campaign is
not performing", which is a decision-grade statement. So an answer this client cannot
VERIFY must be an error, never a clean zero.

- **`ErrUnrecognizedCounters`** — a `counters` map carrying not one key from HubSpot's
  counter vocabulary. Because the map is open, a renamed key set decodes cleanly to
  zeros: an email that really sent would report as having sent nothing. The probe set
  (`knownCounterVocabulary`) is deliberately WIDER than the six keys this client maps.
  An email that WAS sent in the window can legitimately return only `notsent`/`pending`
  — every recipient still pending, or suppressed per-recipient — with the six mapped
  counters zero and therefore omitted, and treating that as a vocabulary change would
  turn an ordinary all-zero result into an error. (Not the never-sent case: that one has
  an empty `emails` list and returns `ErrNoSentEmailInWindow` well above this guard, as
  the paragraph below says.) The guard distinguishes "the vocabulary is intact and
  these numbers are zero" from "the vocabulary changed and we are reading nothing" — so
  it must recognize the whole vocabulary while mapping only part of it.
  The guard is **not** conditioned on the map being non-empty. A renamed or dropped
  `counters` FIELD decodes to a nil map, which a `len(counters) > 0` test waves through
  — and that is the same schema break, arriving in the one shape the narrower check
  cannot see. Nothing licenses zeros here: an empty `emails` list returns
  `ErrNoSentEmailInWindow` before this guard is reached, so there is no path on which
  an all-zero counter map is a legitimate answer.
- **`ErrNoSentEmailInWindow`** — an EMPTY `emails` list. Per the contract above, the span
  selects by SEND time, so all this establishes is that no SENT email matched the id
  within it. It is deliberately not narrowed to "the send was outside the window": three
  states arrive in this identical shape — sent outside the span, a staged draft never
  sent, and an id that does not exist — and the response separates none of them. Naming
  it after the first would send a caller hunting for the right window for an email no
  window will ever find. What it is NOT is "the email earned no engagement": the email
  that really had no engagement comes back PRESENT, carrying a `sent` (or `notsent`)
  counter. Zeroing the empty case would make those two the same answer, which is the one
  where a live campaign reads as a dead one.
- **`ErrStatisticsFilterNotHonored`** — the response's `emails` list is non-empty and is
  not EXACTLY the id we filtered on. Omitting it is the obvious case; naming it
  alongside others is the same failure and the one a presence check admits. The request
  supplies a single `emailIds` value and `aggregate` is the aggregation over the emails
  the response covers, so a wider list means the aggregate carries strangers' sends —
  attributing them to this campaign is exactly what the guard exists to prevent. Either
  the filter was honoured, in which case the list is what we asked for, or it was not,
  in which case none of the response is trustworthy. An EMPTY list is a different
  failure and is handled by the guard above, not by this one. An ABSENT `emails` field
  is a third case and belongs here rather than with the empty one: the field is the only
  evidence the filter was applied, so its disappearance means the aggregate describes an
  unknown set. `emails` is therefore decoded as a POINTER — a value slice would decode
  both `null` and `[]` to nil and collapse "the schema broke" into "wrong window",
  sending the caller off to retry other windows against a shape that can never answer.
- **`ErrRenamedCounter`** — the PARTIAL rename the vocabulary guard cannot see. A map
  like `{"sent":1000,"emailsOpened":400}` keeps a recognized key, so
  `ErrUnrecognizedCounters` passes, while the `open` lookup returns an authoritative 0
  for an email with 400 opens. The guard fires only when a MAPPED key is absent AND an
  unrecognized key is present, and requiring both is the design rather than a
  convenience. A missing mapped key alone proves nothing — HubSpot may omit a
  zero-valued counter, and the spec that would settle it is auth-gated, so rejecting
  absence would fail ordinary quiet emails. An unknown key alone proves nothing either:
  ADDING a counter is the likeliest way this vocabulary evolves, and rejecting additive
  change would break the client on a release that removed nothing. Only the conjunction
  carries the signature of a rename, because a renamed key does not vanish — it
  reappears under another name. What still slips through is a rename with no new key
  visible in the same response; the widened `ErrUnrecognizedCounters` catches the whole-
  vocabulary version of that, and nothing catches a silent single-key drop.
  The two signals CAN co-occur innocently — an upstream release adds a counter in the
  same week an email omits a zero-valued one — and that case errors on purpose. With
  both present the client cannot distinguish addition-plus-omission from a rename, and
  the rule this section opens with applies: an answer it cannot verify is an error, not a
  clean zero. The asymmetry is what settles it — a false "cannot read this" is recovered
  by adding the new key to the probe set, while the false zero is a live campaign
  reported as dead and nobody goes looking. The quiet `notsent`/`pending` path is
  untouched by all of this: those keys are KNOWN, so no unknown key is present and the
  guard cannot fire however many mapped keys are absent.
- **`ErrNegativeCounter`** — any counter below zero. These are event counts, so a
  negative is malformed upstream data; passed through it becomes negative impressions
  and a negative CTR that reads as authoritative. Checked across the WHOLE map rather
  than the six mapped keys: a negative anywhere is evidence the payload is wrong, and
  the keys we read are no more trustworthy for having stayed positive. The LinkedIn,
  Meta and Reddit readers reject negatives for the same reason.

`campaignAggregations` is deliberately NOT decoded: it is keyed by email-CAMPAIGN id,
not by email id, so indexing it with the id we filtered on would silently miss and fall
through to a zero value. Since the request filters to exactly one email, `aggregate`
already IS that email's aggregate.

The `emailID` (the campaign's `PlatformCampaignID`) is validated as a CANONICAL
positive decimal integer — the round-trip compare rejects `+42`, `042` and padded forms
that `ParseInt` otherwise accepts. HubSpot types `emailIds` as an integer list, so a
value that is not one would either be rejected upstream or, worse, ignored — widening
the filter to the whole portal.

### Windows

`timeRangeForWindow` maps all seven `model.MetricsWindow` values; HubSpot takes
arbitrary ISO-8601 instants, so there is no platform vocabulary to translate. Windows
are anchored to the UTC calendar date, matching the LinkedIn adapter, even though
HubSpot's own UI reports in the PORTAL's timezone — a portal on America/Los_Angeles and
a `today` read here can legitimately disagree at the day boundary. UTC is chosen because
a cross-channel report needs one answer across every platform, and matching each
portal's zone is not achievable anyway (the ad platforms have their own). `end` is the
last millisecond of the final day rather than next-midnight: HubSpot does not document
whether `endTimestamp` is inclusive, and under either reading this range is wrong by at
most a millisecond, where next-midnight would gain a whole extra day if the bound is
inclusive. Month boundaries are computed from the first of the month, never
`AddDate(0, -1, 0)` on today's day-of-month — `AddDate` normalizes an invalid
day-of-month into the following month, which would shift `this_month`/`last_month` on
the 29th–31st.

`ValidateMetricsWindow` is exported so a caller can reject an unsupported window BEFORE
resolving credentials: an unsupported window is a permanent 400 whatever the
connection looks like, and resolving first would surface a connection problem instead
and invite the caller to retry a request that can never succeed.

### `cost_micros` is 0, and that is not "free"

HubSpot bills no per-send cost, so there is nothing to read and the field is 0. The
meaning is "this platform bills no per-send cost", NOT "this campaign was free" — email
spend lives in the subscription. A consumer blending this 0 into a cross-channel
cost-per-acquisition understates the real cost, and the field's shape gives no hint of it,
so it is stated wherever a consumer might meet the field: the model doc and here.

The Goa description at `design/brief.go` is **not** one of those places yet — it still
carries the generic per-platform cost wording, which says nothing about an email channel
that reports zero. Saying so there is part of the endpoint work in part 2, where the email
window reaches the API surface; recorded here so the gap is a known one rather than an
oversight.

### The email account monitor's read (LFXV2-2665)

`GetEmailCounters(ctx, emailID, start, end)` serves `monitor-hubspot-account`: the same request
and the same guards as `GetEmailMetrics` — both now go through one `readEmailCounters` — over an
explicit `[start, end]` from `MonitorSpan(days)` (trailing `days` UTC days including today, from
the injected clock, end at the last millisecond) rather than a
`MetricsWindow`. It returns `EmailCounters`, the six mapped counters plus `spamreport`
(`SpamReports`). `ValidateEmailID` exports the canonical-positive-integer rule so the dispatcher
can set a malformed stored id aside before contacting HubSpot. `MonitorSpan` returns no as-of:
the dispatcher reads `Client.Now()` after each upstream response and publishes the latest, so
`metrics_as_of` is an upper bound on when every counter was read, not a single snapshot instant.

Two guards were added to `readEmailCounters`, so they apply to the per-campaign read too:

- **Raw-bytes check.** `checkStatisticsBytes` runs before decoding: `identityjson.CheckExactKeys`
  over the whole document (exact duplicate keys, malformed UTF-8, unpaired surrogates), then
  `identityjson.FoldedKeyCollision` on the two levels decoded into STRUCTS (the envelope and
  `aggregate`). The open maps (`counters`, `ratios`, `deviceBreakdown`, `qualifierStats`,
  `campaignAggregations`) are keyed exactly by encoding/json, so a case-distinct pair there is
  two entries and is accepted.
- **Explicit null.** `counters` decodes into `map[string]*int64`; a `null` value is
  `ErrNullCounter` (the key named only when it is in the static vocabulary). An ABSENT key keeps
  its omitted-zero meaning. The check runs BEFORE the empty-`emails` answer, so a body that lists
  no email and carries a null counter is refused rather than read as `ErrNoSentEmailInWindow`.

`renamedCounter` now takes the list of counters the CALLER reads: `GetEmailMetrics` passes the
six it maps, `GetEmailCounters` the seven including `spamreport`, so a response that drops
`spamreport` while carrying an unrecognised key is a rename to the monitor and not to the
per-campaign read, which never looks it up.

## Authenticated portal resolution (LFXV2-3058)

`AuthenticatedPortalID` resolves the HubSpot hub (portal) id that the private-app
bearer token actually authenticates against, by POSTing the token as `tokenKey` to
`/oauth/v2/private-apps/get/access-token-info` and reading `hubId` from the reply. This is
deliberately NOT `AccountConfig.PortalID`, which is an optional operator-supplied string
used only to build app URLs; nothing keeps it in step with the token, so a credential
swap can leave the configured value pointing to one portal while the token reaches
another. Only the token's authenticated identity is authoritative, and this method is
how to query it.

The id is returned as a string because it is compared against stored campaign
`Result.PortalID` values (which are also strings) at metrics-read time. HubSpot email
IDs are bare numerics unique only within a portal, so an email id can collide across
portals — reading it under the wrong portal silently returns another portal's counters
or false "no data". Both are wrong, so the dispatcher records the authenticated portal
at dispatch time and refuses a metrics read when the token has moved to a different
portal.

**Why not `/account-info/v3/details`.** That endpoint returns the same id as
`portalId` and was the first implementation, but HubSpot documents it as requiring
the `oauth` scope, and `oauth` is not a scope a private app can hold — it does not
appear in the private-app scope picker, being the implicit scope of an
OAuth-installed public app. A private-app token is rejected there in every account,
not merely under-scoped ones. Because both callers treat a failed lookup as "portal
unknown", shipping it would have meant `Dispatch` never recording a portal and
`ReadMetrics` fail-closing on `ErrCampaignProvenanceUnknown` permanently: a guard
correct in every test, wired end to end, returning nothing in production. Caught in
review on PR #113 before it shipped.

The token travels in the request BODY rather than only the `Authorization` header.
That is safe here because this client's errors are typed (`preSendError`,
`transportError`, `apiError`) and render method and path only — no request body
reaches an error string. Re-check that property before putting any other secret in
a body. The token-info endpoint needs no scope a private app cannot have, which is
the point of using it.

This call is sent by both code paths: `Dispatch.cloneEmail` (best-effort, wrapped in
a short timeout and logged as a warning if it fails, so a provenance lookup cannot
block an otherwise-ready send) and `ReadMetrics` (fail-closed, so a token credential
problem is discovered at metrics time, not at send time). Best-effort does not mean
expected to fail: with the correct endpoint that warning should be rare, and a
steady stream of it is a real signal.

Malformed responses (non-JSON or missing/non-numeric `hubId`) do not leak upstream
data into logs; the error message is fixed text + response length.

Since LFXV2-2665 `AuthenticatedPortalID` also runs `identityjson.Check` on the raw token-info
answer before decoding: it is identity evidence, and `{"hubId":1,"hubId":2}` would otherwise
decode to the last value.

## App-link portal fallback

`Client.WithLinkPortalFallback(ctx)` (`link_portal.go`) gives a client whose connection stores no
`portal_id` the portal its token authenticates into, so `ListURL`, `EmailDetailsURL` and the
email edit link are built instead of coming back `""`. `portal_id` is optional and nothing that
checks a connection reads it — the connection test answers OK with it blank, and every API call
authenticates on the token alone — so a row installed without it looks healthy while every app
link is blank. The LFX BFF refuses a composed or attached master list with no link, which is how
prod's LF system row produced `500`s on compose and attach-existing on 2026-10-09 while list
search and UTM lookups worked.

- **A stored `portal_id` wins** and is not even looked up; the connection test still reports a
  configured value that disagrees with the token.
- **Best-effort.** A failed lookup returns the client unchanged (blank links, the old behaviour)
  and logs a warning; it never fails the request.
- **Cached process-wide** by a SHA-256 digest of base URL + token (the token itself is never a
  key), because the dispatcher and the audience builder build a fresh client per request: an
  hour on success, a minute on a DEFINITIVE failure (a 4xx, or no usable `hubId`). A transient
  failure — transport error, 429, 5xx, timeout — is never cached, since a cached blip would be a
  minute of blank-link 500s. The lookup is detached from the caller's cancellation, so one
  cancelled request cannot decide the shared answer; concurrent cold misses for one token share a
  single call (`singleflight`); expired entries are removed on read and the map is capped at 256.
  The receiver is never mutated.
- **Wired only where links are built:** `AudienceBuilder.client` (every audience-builder
  response except `Capabilities`, which uses `resolveClient`) and the dispatcher's
  `ResolveEmailClient` / `ResolveEmailClientWithOrigin`. `Dispatch` does not look up at all: it
  applies the portal `assertAudiencePortal` just verified via `Client.WithLinkPortal`, keeping
  dispatch at one token-info call. The shared `resolveHubSpotClientVia` does not opt in, so
  `ReadMetrics`, `PreflightCreate`, `ProbeConnection`, the monitor and `SearchEmails`
  (`model.MarketingEmail` carries no URL) spend no budget on it; nor does the email-reference
  resolver, which renders no links.

## Marketing campaigns and the utm token (LFXV2-2641)

`campaign.go` adds the two operations that read back an existing campaign's `hs_utm`, and they
sit on **two different surfaces**. HubSpot models marketing campaigns as the CRM object type
`0-35`, so the SEARCH goes through `/crm/v3/objects/0-35/search` — but there is no campaign
create operation there, and HubSpot documents creation at `/marketing/v3/campaigns`, which is
where `CreateCampaign` posts.

That asymmetry looks like an oversight and is not one. The legacy UI path running in production
uses exactly this split, which is the strongest evidence available for what the live API accepts;
pointing the create at the CRM object endpoint fails every real call while every fixture-based
test still passes.

This is NOT the same thing as `internal/utm`. That package GENERATES utm parameters for links
this service tags (`Apply`) and decides the campaign value (`Resolve`). These read the token an
existing UPSTREAM campaign already carries. That closes the endpoint gap `resolve.go` used to
name: the client CAN now reach campaigns. The reason `SourceHubSpotCampaign` is still never
emitted is narrower — resolution starts from a source EMAIL, and nothing reads the association
from an email to the campaign it belongs to. Searching by the email's name would be a guess, so
closing it needs an association read, not another search endpoint.

**The namespace is PORTAL-WIDE, and that shapes both methods.** HubSpot campaigns are not
scoped to a project or a sub-account, so every campaign in a portal is visible to any caller
holding that portal's token. `projectID` selects which connection's credential to use — and
therefore WHICH portal is visible, not merely whether the caller is allowed to look. Connections
are stored per project with their own token and `portal_id`, and a project with none resolves the
LF system connection via `credsSource`, so two projects see the same campaigns when configured
against the same portal. That is the ordinary case under the LF umbrella, whose foundations share
one portal. That is HubSpot's data
model rather than a gap in this service's scoping, which is why the create path is documented as
requiring an operator warning rather than being narrowed here.

**The search is loose, unranked, and every match is returned.** HubSpot's `query` searches its
default searchable properties, not an exact name, so a hit can merely share a token with the
term. It is NOT relevance-ranked: the CRM v3 search API has no relevance sort, and no `sorts` is
sent, so rows arrive in whatever order HubSpot chooses — UNSPECIFIED, and not a documented
guarantee this request establishes. **The first row is not the
best match**, and any ranking a caller shows is its own (the UI scores locally).

Matches come back whole rather than narrowed to a best one: choosing between similarly-named
campaigns needs a human reading the names, and collapsing them here would hide the ambiguity
from the only party able to resolve it.

**An empty result is an answer, a malformed one is an error.** The caller branches on
empty-vs-found to decide whether to offer a create, so a `2xx` with no `results` array is
refused rather than reported as "nothing matched" — a broken response silently answering empty
would prompt a duplicate in a namespace shared portal-wide. For the same reason a campaign
with an EMPTY `hs_utm` is kept: a campaign with no token configured is a real campaign, and
dropping it would hide an existing one.

**Create never checks first, deliberately.** A search-then-create inside one call still races a
concurrent caller and cannot prevent a duplicate, so the check belongs with the human who can
read the candidate names. The method always creates, and says so. It is issued NON-idempotently
— a replayed create makes a second campaign — and `hs_utm` is assigned by HubSpot rather than
supplied, read back from the create response so the returned token is the one HubSpot actually
assigned. A `2xx` carrying no id is an ERROR: the campaign may or may not exist and cannot be
addressed either way, so the caller must check HubSpot rather than retry into a second copy.

## Membership, legacy names, and what a prior send targeted (LFXV2-2770)

`list_memberships.go` answers a question list SIZES cannot: how many DISTINCT people would this
selection reach. Summing sizes over-counts, because registrant/speaker overlap is the normal case
rather than the exception, so the caller needs ids to union. Only ids are collected — pulling
contact properties for tens of thousands of records in order to COUNT them would move real
personal data through this service for no reason.

`ListMembershipIDs` returns `(ids, truncated, err)` and **`truncated` is the important half of
that return.** Callers must not discard it: a truncated membership makes a union an UNDER-count,
and understating how many people an email reaches is the one error direction that must never be
presented as exact. Paging is the legacy endpoint's maximum 250 per page, bounded at 100 pages —
25,000 records, matching the exact-count cap the caller reports as `25,000+` beyond.

`LegacyListName` exists because a years-old list can still be REFERENCED by a current list's
filters while being invisible to v3. A name this service cannot read is a suppression it cannot
credit, which would turn a correctly-excluded audience into a QA finding about a missing
exclusion. `IsNotFound` lets a caller tell "deleted" apart from "unreadable", which are
different answers for an operator.

`ListIDForLegacy` maps a legacy id to its v3 (ILS) id through `GET /crm/v3/lists/idmapping`, and
returns `""` on any failure so the caller falls back to `LegacyListName`. Both helpers return the
error beside that `""`: still best-effort, in that the empty string is the answer and no caller is
failed because one list could not be named, but a caller that must tell "HubSpot reported no such
list" from "the lookup never reached an answer" can ask `IsNotFound` about it instead of reading a
throttled call as a deletion (#238). A caller that only wants a name discards it.
`ListIDForLegacy` exists because a marketing email carries the SAME list in both
`contactIlsLists` and the legacy `contactLists`, under two different ids — reading them as two
lists rendered every inclusion and suppression of a pre-cut-off send twice
([[2026-09-30-audience-suppression-and-last-sent-scoping]]).

`email_sendlists.go` reads the same `to.contactIlsLists` object `SetSendList` WRITES — otherwise
the builder would report a precedent the sender never used. The legacy `to.contactLists`
selection is read only here: it has been non-functional for sending since 2024-10-31, but a
prior edition's email may predate that cut-off, and its ids resolve through a different API. They
are therefore carried in separate fields (`LegacyInclude`/`LegacyExclude`); mixing them with the
v3 ids would produce rows reported as deleted when they exist perfectly well under the legacy
endpoint.

`GetEmailSendLists` deliberately does NOT use `includedProperties`: `to` is a nested object
rather than a property, so asking for it by name returns an email with an empty selection —
indistinguishable from a send that targeted nothing.

The same `to` object carries two recipient SETTINGS beside the lists: `suppressGraymail` ("Don't
send to unengaged contacts") and `limitSendFrequency` (the portal's send-frequency cap).
`SendSettings` holds them as pointers, nil meaning not stated. `GetEmailSendSettings` reads them
and, unlike the list read, accepts an email with no `to` object: that states no settings, which is
a usable answer. `SetSendList` does not write them, so HubSpot's defaults apply.
`SetSendListWithSettings` writes the ones given in the SAME PATCH as the lists, because `to` is
written whole and a second PATCH naming only a setting would be a complete `to` with no recipients
in it; it returns the settings HubSpot reports in its answer. Two things about that answer,
measured on an unsent clone in the LF portal on 2026-11-25. A clone starts with
`suppressGraymail` true whatever its source had. And the PATCH lands on the DRAFT buffer
(`GET .../draft`), which is what the editor shows and what is sent; the base resource
(`GET /marketing/v3/emails/{id}`) keeps the clone's initial state, the source's subject and
content included, until the email is published. So a write to a draft is confirmed from the PATCH
answer or from `.../draft`, never from the base read. Tests: `email_send_settings_test.go`.

That hazard is specific to `to`, and the distinction is what makes the list-row projection above
safe: `publishDate` is a plain top-level SCALAR, a sibling of `id` and the same shape as `state`,
so naming it returns it. A NESTED object named in `includedProperties` comes back empty, which is
why the selection read projects nothing at all while the list walk projects five scalars.

## Content rebuild and image re-hosting (LFXV2-2775)

`RebuildEmailContent` REPLACES the draft's whole widget tree rather than patching into it. That
wholesale wipe is deliberate: it is what stops the clone source's stale hero, CTA, sponsor logos
and preview text leaking into the new draft. The consequence is that a rebuild carrying no body
cannot preserve the clone's body — writing an empty `staging_body` blanks it, omitting the
section drops it — so the dispatcher does not call this at all when it has no content to write,
and a preheader-only change is silently not applied. Preview text has no first-class field on the
Marketing Emails v3 object, so there is no narrower path for it today.

`ReplaceEmailBodyKeepingChrome` (`content_chrome.go`) is the other content writer, for a draft
whose own header and footer must survive: a newsletter issue cloned from the brand's previous one.
It keeps two runs of the layout exactly as they are, section styles included, and replaces
everything between them:

- The **footer** starts at the first section that places a social (`follow_me_email`) or footer
  (`email_footer`, stock or custom) module, and reaches back over the sections directly above it
  that are only its lead-in: a divider, or a short text block that says to follow or connect. A
  longer text block, an image or a button above the social links is content.
- The **header** is the leading sections that hold no text, button or divider: a view-in-browser
  module, and the ONE image the email opens with. A second image section is content.

Modules are told apart by module path first and body shape second (`chromeWidget.kind`), because
modules placed by older editors carry no path, only a module id and a body. Measured against five
sent newsletters in the LF portal (LF, OpenSSF, PyTorch Foundation, CNCF, Valkey) on 2026-11-25:
each ends in the same run, in a different order and under different section backgrounds.

The new content is one rich-text module per top-level `<h2>` (`splitAtTopLevelHeadings`; a
top-level `<hr>` is a boundary and is dropped), so each item can be moved or deleted on its own in
the editor. Inline `style` attributes are removed (`stripInlineStyles`): the generated body arrives
in this service's palette, and inside a brand's newsletter that overrides the brand's fonts and
link colour, while unstyled tags take the draft's own style settings, as text typed in the editor
does. Each new module is a copy of the replaced content's first standard rich-text module with its
html swapped (its padding and module settings), each new section takes that content section's
style, and a button is a copy of the replaced content's first button with its text and destination
swapped, so it keeps the brand's colours. `templatePath` and `styleSettings` are sent back
unchanged, where `RebuildEmailContent` resets the template path.

`ErrNoBrandChrome` is returned, with nothing written, when the layout places no footer module:
there is then nothing to keep, and the caller decides whether to rebuild instead. The write is
verified by the same `verifyContentSaved` (every placed key, and this write's marker on
`staging_body`). Tests: `content_chrome_test.go`.

`ReplaceEmailBodyInput.HeaderImage` (optional; its `Src` is a URL HubSpot already hosts) is the
one change the writer makes to the kept header: the image the draft opens with is REPLACED IN
PLACE (`replaceImageWidget`), so the brand's header keeps its section, its padding and its module
settings while the file, the link and (when given) the alt text change; the stored width is reset
to the content column's (`emailContentWidth`) and the height dropped, so the editor measures the
new file instead of fitting it into the old one's box. A draft that opens with text gets one image
section ahead of the content (`headerImageWidget`, key `staging_header_image`, built from the
hero's `addHeroSection` shape). `KeptChrome.HeaderReplaced` says which happened, and
`KeptChrome.HeaderImage` is then the written image. nil keeps the draft's own header untouched.
Tests: `content_chrome_header_test.go`.

**Image slots** (`content_images.go`). The images between the previous issue's header and footer
are NOT dropped with its text: each is a slot, numbered in reading order, and the staged draft
keeps the module in its slot (byte for byte, in its own section when that section held nothing
else; a run of kept images that together make up one whole image-only section — a logo grid,
three logos across — in that section's order is written as that section byte for byte, columns
and styles included, `keptImageRow`, and `KeptChrome.ImageRowsKept` counts the sections kept
whole, because one section per image stacked the PyTorch Foundation's six logos in six rows; a
section only partly kept, kept in another order, with one of its images replaced, or placed above
every text block of a headerless draft, where legacy keys are re-keyed, falls back to one section
per image) unless `ReplaceEmailBodyInput.BodyImages[slot-1]` supplies an image, which is written into
that module by `replaceImageWidget` (settings kept, size reset) or, for a slot past the previous
issue's images, as a new module (`bodyImageWidget`, key `staging_image_N`). Where a slot sits in
the new text is said by a slot line in the body, a top-level paragraph reading `[Image N]` or
`[Image N: caption]` (`imageSlotMarker`, `splitAtImageSlots`), which the newsletter surface writes
into the generated copy and the operator can move or delete; a body with slot lines is taken at
its word, so a previous image whose line was removed is left out (`KeptChrome.BodyImagesDropped`),
and an image supplied for a slot the body did not place goes after the text, ahead of the button.
A body with no slot line at all places each previous image at its old relative position among
the text blocks (`planContentLayout`). `KeptChrome.BodyImages` lists what each slot holds (kept
or `Replaced`); kept modules are placed but not written, so they are not in `ContentKeys`.
A written slot's key is `imageSlotKey`'s `staging_image_N`, unless that key is taken: a previous
issue staged here carries keys of that shape numbered by ITS slots, and a kept image keeps its key,
so when that issue dropped or reordered slots the plain key can belong to a kept image. A taken key
gets a letter suffix (`staging_image_2_a`), and the section ids follow the key, so no two sections
place one widget. `headerEndIndex` reads a `staging_image_` module (`isSlotImageKey`) as content,
never header: an issue with no header whose body opened with `[Image 1]` would otherwise hand that
image to the next issue as its header. The reader uses the SAME function: `draftHeaderImage`
(behind `LeadingHeaderImage` and `NewestIssueHints`) is the image `headerEndIndex` reports for the
sections above the footer run, so a slot image, an image sharing its section with text, an image
beside text in a two-column row and a second image are content on both sides, and the picker can
never offer as "last issue's header" anything the writer would not keep as the header. A KEPT image under a key this service
did not write (a hand-built issue's module) that the body places above every text block of a draft
with no header image is re-keyed into the slot family (`imageSlotSection`, `aboveText`), for the
same reason; anywhere else a kept image keeps its key. A body that goes through the full rebuild
instead (`RebuildEmailContentInput.ImageSlots`) has its slots written as image modules of the same
family (`addSlottedBodySections`), so the next issue reads them as slots too; `UnfilledImageSlots`
counts the slot lines it had to leave out.
What counts as a newsletter body is ONE rule, `HasNewsletterContent`: visible text outside the
slot lines, or at least one `[Image N]` line. A body of slot lines alone is valid (the issue is
its images; the write's marker then rides a rich-text module holding only the marker, after the
content, on both writers); a body with neither is refused before anything is read or written,
with `ErrNoNewsletterContent`, by `ReplaceEmailBodyKeepingChrome` and by the slot-aware rebuild
alike. Slot lines alone also need an image: when no slot has one, this issue's or (keeping the
chrome) the previous issue's, both writers refuse with the same error before the PATCH, because the
write would delete the previous content and put nothing in its place (#754). `NewsletterBodyPlaces`
answers the same question read-only, so the dispatcher knows before it creates a variant. The module cap (`maxContentModules`, `capTextModules`) merges text only within a run
between two images, never across one, so every slot image keeps its exact place among the text;
each run keeps at least one module and the leftover budget goes to the runs in reading order.
`NewestIssueHints` reports the newest issue's slots as `NewestIssue.BodyImages` (`ContentImage`:
the image and its `Position`, 0..1 among the text blocks) for the surface to draw the slot lines
at the same places. Tests: `content_images_test.go`.

`RebuildEmailContentInput.HeroImageAlt` (LFXV2-2775 follow-up) sets the hero image's alt text.
`addHeroSection` trims it and falls back to a generic "Event banner" when blank, replacing the
prior hardcoded "Email Banner" — which described the widget rather than the event and shipped
identically on every campaign regardless of what the image actually showed.

The CTA button's and footer link's `background_color`/`link_font.color` moved from `#0094ff` to
`#2563eb` (Tailwind blue-600, matching the frontend preview) in the same change: the old value
contrasted white text at only ~3.14:1, failing the WCAG AA 4.5:1 text threshold, where `#2563eb`
clears it at ~5.17:1.

`RebuildEmailContentInput.Layout` (`EmailLayout`) selects the chrome built around the body. The zero
value, `LayoutEvent`, is what every earlier caller got: a footer divider, a "FOLLOW US" header,
black circle social icons including the LFX Insights mark, "sent by: The Linux Foundation Events"
and the native footer, with sponsor tiers when supplied. `LayoutSurvey` (`content_survey.go`)
reproduces the LF Research survey email as sent: HubSpot's View-in-browser strip (`module_id`
2794854, written with no `path`, in a section with an empty `backgroundColor` so it sits on the
grey page), the LF Research logo band, the hero linked to the survey, the body, the button, a navy
`#23496d` divider, a seven-entry colour social row, a second divider, and a footer section holding
"sent by: The Linux Foundation" and the native footer. It has no sponsor tiers (`Sponsors` is
ignored) and no "FOLLOW US" header. The page colours (`#efefef` page, `#ffffff` content) are not
written: the rebuild carries the clone source's `styleSettings` forward, so they come from
whichever LF survey email was cloned. Two deliberate departures from the sent emails: the native
footer module stands in for the sent `/email_footer no links` custom module, whose id belongs to
one portal and would break a draft in a project's own portal; and the button and footer link stay
`#2563eb` rather than the sent `#0094ff` / `#00a4bd`, which contrast white at only ~3.1:1; for the
same reason the View-in-browser link and the social row's text are navy `#23496d`, not the sent
`#00a4bd`.
`nativeFooterWidget` builds the footer for both layouts, so only its colours can differ between
them. The layout was read from a sent email's `/draft` content, not from the live view: a cloned
draft's live view still shows the clone source's content, so reading it there hides what the
rebuild wrote. The logo and the GitHub icon are not re-hosted per project: they are served from portal 8112310's
public file CDN, so deleting either file there breaks that artwork in every project's survey drafts.

`verifyContentSaved` re-reads the draft afterwards, because HubSpot has in practice accepted a
content PATCH with a 2xx and silently reverted it. It requires EVERY widget it wrote to be
referenced from `flexAreas`, not merely one: the keys are fixed, so a single surviving key from
an earlier generation used to confirm a rebuild whose new content was lost. The body also carries a
marker, an HTML comment `<!-- lfx-staged:<16 hex of sha256(body + per-rebuild nonce)> -->`
(`stagedBodyMarker`), and the read-back body must CONTAIN it. The fresh `crypto/rand` nonce makes
the token differ on every rebuild, so a rebuild that changes only the button cannot reuse the
earlier write's token and pass a silent revert.
The marker exists because a template cloned from an earlier generated email already carries a
placed `staging_body`, so a reverted PATCH passed the key check while the draft held the earlier
body. A marker rather than a comparison of the whole html, because HubSpot may re-serialise markup
on save (`&amp;`, `<br />`, attribute order). Any earlier staging's marker is stripped from the
input body first, and the token this write computed is passed to the check directly (never found
in the html), so an edited body carrying an old marker cannot vouch for a reverted draft. A widgets value that does not decode is
`errVerifyReadFailed`, not a revert. It distinguishes two
outcomes — a proven revert (`ErrContentNotPersisted`, unrecoverable, logged at ERROR by the
dispatcher as needing manual repair) and a failed verification read (`errVerifyReadFailed`,
retryable, because the write's outcome is unknown rather than known-bad).

`UploadImage` fetches a CALLER-SUPPLIED URL and re-hosts the bytes in the portal as a
`PUBLIC_INDEXABLE` file, which makes it both an SSRF sink and a publication channel. It therefore
uses `eventurl`'s dial-time address guard (shared, not reimplemented), follows redirects only
through a bounded policy with the guard judging every hop, and decides the format by DECODING the
bytes rather than trusting `Content-Type` — the responding server chooses that header, so HTML
served as `image/png` would otherwise be re-hosted under a caller-chosen extension. The stored
filename takes its extension from the decoded format and carries a content hash, because uploads
share one folder with `overwrite:true` and source basenames (`hero.png`) collide constantly.
Error paths never render the source URL verbatim: hero URLs are frequently signed, and both
`url.Parse` and `http.Client.Do` embed the complete input in their error text.

`UploadImageBytes` re-hosts an image this service already holds (a creative asset stored for the
brief) under the same `/email-staging` folder, for `hubspotConfig.heroAssetId`. The bytes are
sniffed exactly as a downloaded image's are (`sniffImageFormat`: the extension and MIME type come
from the image header, a format this service does not re-host is refused) and bounded by
`MaxImageUploadBytes`, the download cap, so a stored asset and a fetched one are held to one
limit; the file name is the caller's stem plus a content hash, so one image uploads to one file
and two different images never share a name in the shared folder.

`UploadUserImageBytes` is the same re-host for bytes a USER supplied rather than ones this service
fetched or already holds (the hero image a user uploads for a survey or report email), and it keeps the same rule:
what the caller declares is a claim, and what the bytes ARE decides. It refuses, before any request,
an empty or over-`MaxUploadedImageBytes` (2 MiB) body, bytes that are not a decodable PNG, JPEG or
GIF, a declared type that differs from the sniffed one, and a side outside 1 to 8192 pixels (all
`ErrInvalidImage`, a defect in the request and deliberately none of the upstream-outcome
predicates). The 2 MiB bound is set by the request body, not by HubSpot: the bytes arrive as base64
JSON under the 4 MiB cap every non-upload route is held to. The file name is
`email-hero-<12 hex of the content hash>.<ext>`, with no caller-supplied stem, so a caller can
neither place text of its choosing under an LF domain nor overwrite another campaign's file by
guessing its name, and the same bytes always map to the same file, which is what makes a retry
safe. `deriveImageFilename` strips a trailing `-<12 hex>` before appending its own hash, so
re-hosting a file this service already hosted (an uploaded hero is fetched again when its campaign
is staged) does not stack a second hash onto the name. When the CDN serves the bytes back unchanged
that is the SAME file; HubSpot's CDN serves a losslessly optimised copy of a PNG (measured against
the LF portal: a 12,906-byte upload was served as 1,125 bytes of the same dimensions), and then the
re-host hashes the optimised bytes and writes a second, smaller file that the email uses. At most
two small public files per hero, never a growing chain.

The download advertises `Accept: image/jpeg,image/png,image/gif;q=0.9,*/*;q=0.1`, and a source that
still answers `image/avif` or `image/webp` gets exactly ONE retry with `lfx_fmt=1` appended to the
URL (`downloadImage` over the single-fetch `fetchImage`). The standard library decodes neither format,
so the sniff refuses both, and `UploadImage`'s caller treats any failure as "no hero section" — the
email ships without a banner while the in-app preview, rendered by a browser that reads AVIF, still
shows one. The cause is a CDN that ignores `Vary: Accept`: it caches whichever format the first
visitor got under the plain `.jpg` URL and serves it to everyone, while the origin still holds the
JPEG. A new cache key reaches the origin, which negotiates on the Accept header. The retry is
bounded to one attempt, scoped to those two declared types (HTML claiming to be a PNG is refused
after a single fetch), uses the same guarded client as the first fetch, and on failure reports the
FIRST response's error — naming the declared type — rather than the retry's. The sniff still decides
what is re-hosted; no format was added to `allowedImageFormats`. An origin that serves ONLY AVIF/WebP
is still refused: accepting one would need transcoding and an image-codec dependency.

## Scope

Auth + request layer + the email/list/event-def operations above, plus marketing-email
statistics reads and authenticated portal resolution. Consumers: the audience-building
logic (LFXV2-2774, uses lists + event-defs) and the email staging dispatcher
(LFXV2-2777, uses the marketing-email ops) and the metrics reader (LFXV2-3058, uses the
statistics read plus `AuthenticatedPortalID` for the portal-provenance guard).

The membership, legacy-name and prior-send reads above serve the audience EXPLORER (LFXV2-2770), which unions memberships for a preview count and reads a prior edition's targets as precedent.

## Dispatch adapter (internal/dispatch)

The `internal/dispatch` hubspot adapter (see [internal/dispatch](internal-dispatch.md)) is
the EMAIL channel (not an ad platform), using a single private-app token. Unlike the ad
adapters (which CREATE a campaign) it STAGES a marketing email: it CLONES a
caller-specified template (`hubspotConfig.sourceEmailId`) and points the clone's send list
at the brief's BUILT audience — resolved from the `campaign_audiences` resource
(LFXV2-2773) via an injected `audienceReader`, taking the newest hubspot audience and
refusing if it is not yet `built` (`PlatformMasterListID` → the send list,
`SuppressionListIDs` → exclusions). The audience must also record the PORTAL its lists were
built in (`BuiltInPortalID`, migration `000032`), and dispatch refuses when that does not match
the portal its own client authenticates against: it resolves credentials afresh and prefers a
project connection added since the build, so an audience built on the LF portal can otherwise be
handed to a client authenticated elsewhere and `SetSendList` receives ids that portal cannot see.
An audience recording NO portal is refused too, with the narrower `ErrCampaignProvenanceUnknown`
— there is nothing to reconnect to, so the remedy is a rebuild. Both refuse BEFORE `CloneEmail`,
so nothing is created, and both compare against the client Dispatch already holds rather than
resolving a second one. The cloned email's HubSpot id is the campaign's
`PlatformCampaignID`; the clone is a DRAFT (a human sends it). AI body content
(LFXV2-2775) and audience building (LFXV2-2774) are separate steps. Claim contract: an
UNCONFIRMED clone (2xx-no-id / transport) retains the claim with a name-only partial; a
post-clone send-list failure is a partial (the email exists — retain + reconcile); a
definite pre-clone failure releases the claim.

It has no `StatusToggler` implementation — the email channel has no run state to pause or
resume.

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

HubSpot has no token-refresh arm at all — connections here hold a private-app token, not an OAuth
pairing — so the token-endpoint sentinels its siblings carry have no analogue, and that absence is
a documented property rather than an omission. A `403` sits with the rejections rather than the
defects, because private-app scopes are chosen when the token is issued: a scope refusal is a
verdict about this token.

`AuthenticatedPortalID` posts the token to HubSpot's token-info endpoint, so a revoked, rotated or
mistyped token fails here and nowhere else. That is the WHOLE probe: the hub id it returns is not
compared against `providerConfig["portal_id"]` as a verdict, because `portal_id` routes nothing.
It is optional operator-supplied text whose only readers (`email.go`, `lists.go`) interpolate it
into `app.hubspot.com` links for assets that already exist, while the portal a campaign lands in
is the token's own — the same reasoning `ReadMetrics`' provenance guard records. A mismatch is
therefore logged as a warning about dead deep links, not returned as a failed connection test; a
token "pasted from the wrong portal" is a token whose portal the operator chose by pasting it,
and nothing in this package would send a campaign anywhere else.

## Contact property definitions (`properties.go`)

`GetContactProperty` (`GET /crm/v3/properties/contacts/{name}`, read-only) returns a property's
name, type and options. A 404 is `(nil, nil)` rather than an error, because callers validate a SET
of names and report every missing one together; a 2xx with no name is an error. The custom
audience builder uses it so a property filter is never built on a guessed name, and so its
operation type matches the property's type, and so an enumeration `country_dropdown`'s options
can be checked against the countries asked for. It needs the token's contact-schema read scope.

The custom-audience handlers' shared error mapper (`customErr` in
`internal/service/audience_custom.go`, used by interpret, preview and create) is the one caller of
`ValidationMessage`: when HubSpot refuses any request on those paths with a `VALIDATION_ERROR` 400
(preview's property and list reads as well as create's list definition), its bounded message is the
only part of an error body that leaves this client (see "Typed body-free errors" above).

`EventTypeProperties` pages `/events/v3/event-definitions?includeProperties=true` (50 per page) and
returns the properties of the definition whose `objectTypeId` matches, or `(nil, nil)` when none
does.

## Workflows (Automation v4 flows) — `flows.go`

`CloneFlowWithEmails` turns a source workflow into a NEW, always-disabled workflow that sends one
survey series. The v4 Flows API has no clone endpoint, so it is read-then-recreate: `GetFlow`
reads the definition as an opaque map (a struct would drop fields it does not declare), the
rewrite happens in memory, and the result is POSTed field by field without the source's
server-owned fields. The source is never PATCHed.

- **Order is the canvas, not the id.** `flowSeriesSteps` walks from `startActionId` along EVERY
  edge -- the plain `connection` and each arm of `staticBranches`, `listBranches` and
  `defaultBranch` -- and ranks the sends (`0-4`) and, separately, the wait-until-date steps
  (`0-35`) by how many of their own kind each can reach. A step inserted later has the highest id
  while running earlier, so an id sort would map emails to the wrong sends. A branch is walked
  through, not refused: the survey sequence gates a later send on one. Two steps of one kind on
  parallel arms share a rank, have no order, and are `ErrFlowShapeUnsupported`, as are a loop, a
  plain edge of a type other than STANDARD or GOTO, and a send or dated step the walk does not
  reach (which includes one behind a branch spelling the walk does not read: it fails closed). A
  GOTO edge -- a jump to an action elsewhere, e.g. a branch rejoining the main line -- is followed
  like a STANDARD one.
- **Counts pair exactly** (`ErrFlowStepCountMismatch`): one email per send step and one date per
  dated step. The source's own dates are never kept — they belong to another campaign and are
  usually past, where HubSpot moves a contact straight on. Only the date is replaced; each step's
  `time_of_day` stays the source's.
- **Enrollment is replaced** when list ids are given, as an OR of one IN_LIST branch per list, and
  only on a `LIST_BASED` source (an event-based one would keep its own triggers). Re-enrollment
  triggers are dropped and `shouldReEnroll` forced false.
- **Suppressions are merged**, never replaced: the source's `suppressionListIds` are portal policy
  and the caller's are appended once each, in the source's element type (numbers stay numbers).
- **No leftover references.** After the rewrite, any remaining value equal to one of the source's
  original email ids (a goal, a branch, another step) is `ErrFlowShapeUnsupported`.
- **`BeforeCreate`** receives the merged suppression set just before the POST, so the caller can
  run its send-time checks against what the workflow will actually apply.
- A 2xx create with no readable id is UNCONFIRMED: a workflow may exist, and a blind retry would
  enrol the same contacts twice.

## Email sender (`Email.From`, `DefaultSentByOrg`)

`Email.From` (`*EmailFrom{FromName, ReplyTo}`) is the sender a marketing email carries. It is
filled ONLY by `GetEmail`, from a separate decode of the response's `from`, and is `json:"-"` in
both directions: an `Email` is embedded whole in the dispatch result blob that get-job returns,
and a reply-to address must not land there. `DefaultSentByOrg` exports the standard footer's
default "sent by" line for the email configuration's summary.
