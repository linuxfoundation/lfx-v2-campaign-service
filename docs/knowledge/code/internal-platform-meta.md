---
type: "Go Package"
title: "internal/platform/meta"
description: "Meta (Facebook/Instagram) Ads Graph API client: Campaign -> Ad Set -> Ad creation with objective mapping and geo/budget validation, optional single-image ad creatives attached EITHER by URL as `link_data.picture` OR by stored bytes uploaded to `/adimages` as `link_data.image_hash` (mutually exclusive per creative, both supported), campaign status toggle cascade over ad set and ads, live campaign metrics reads, ad-set budget reads and writes in the account currency's minor units through the same currency-offset resolver and encoder the create path uses, an ad-set bid_amount write made only when the ad set is a link-click bid cap (the shape a create with manual bidding now produces, CampaignInput.BidCap), and ad-account discovery — a paginated `/me/adaccounts` walk that asks about the TOKEN rather than any one account, returns known-bad accounts with their reason instead of filtering them, and fails rather than truncating when the walk cannot be completed."
resource: "internal/platform/meta"
tags:
  - platform-client
  - meta
  - facebook-ads
  - graph-api
  - go-package
timestamp: "2026-07-13T19:22:00Z"
---

# internal/platform/meta

Package meta provides a Go client for the Meta (Facebook/Instagram) Ads Graph
API, ported from the upstream TypeScript `meta-ads.service.ts` client.
Credentials and account configuration are injected via `NewClient`; the client
never reads the process environment and uses only the standard library.

Authentication is a Graph API Bearer access token. `CreateCampaign` drives the
Campaign -> Ad Set -> Ad(s) hierarchy, creating everything PAUSED, with
objective->parameter mapping (awareness/traffic/engagement/leads/conversions),
placement/promoted-object building, and UTM URL construction that preserves any
URL fragment.

The `leads` objective has four paths. With `CampaignInput.LeadFormID` (an existing Instant Form,
#550 gap 8, `lead_forms.go`) it is a real lead ad: OUTCOME_LEADS, a LEAD_GENERATION ad set with
destination ON_AD and a page_id promoted object, and every creative's button opens the form — see
`CampaignInput.LeadFormID` under "Delivery options" below. With `CampaignInput.ConversionEvent` and
`PixelID` (#1134, `website_leads.go`) it is a website leads campaign: OUTCOME_LEADS, an
OFFSITE_CONVERSIONS ad set with destination WEBSITE and a pixel promoted object — see "Website leads"
below; `CampaignInput.CustomConversionID` (#1139) does the same with the custom conversion promoted. With
`CampaignInput.CallPhoneNumber` (#1226, `call_ads.go`) its ads call a number — see "Phone call ads" below. With none of them it INTENTIONALLY DIVERGES from the `@lfx-one/shared` TS
contract (`campaign.constants.ts` maps leads -> LEAD_GENERATION with a page_id promoted object,
which needs a form on every creative) and runs a WEBSITE-TRAFFIC campaign: OUTCOME_TRAFFIC
optimizing for LINK_CLICKS to the registration (lead-capture) URL, with no promoted object.
OUTCOME_TRAFFIC is used (not OUTCOME_LEADS) because OUTCOME_LEADS + LINK_CLICKS requires a
`pixel_id` + `custom_event_type`, which would create the campaign then fail at the ad set,
orphaning it.

Ad creatives are website-click ads built from `object_story_spec.link_data`
(page id, the UTM click URL, primary text, headline, optional description). A
variant may additionally carry an image, which turns the ad into a SINGLE-IMAGE
ad. There are TWO ways to supply one and they COEXIST, because Meta documents two
different creative fields for them:

- `AdVariant.ImageURL` — attached to that variant's creative as
  `link_data.picture`. No upload; Meta fetches the URL server-side.
- `AdVariant.ImageAssetID` — a creative asset previously uploaded against the
  brief. The dispatcher resolves it to `ImageBytes`, the client POSTs those bytes
  to `/act_<id>/adimages`, and the returned account-scoped hash is attached as
  `link_data.image_hash`.

Both are additive — a variant with neither produces exactly the previous bare-link
creative. They are MUTUALLY EXCLUSIVE per variant (see below), which is a
restriction on one creative, not on the codebase: each variant independently
chooses a route, and a campaign may mix by-URL and by-bytes variants.

`picture` is the DOCUMENTED by-URL field on `AdCreativeLinkData`: "URL of a
picture to use in the post. Specify this field or `image_hash` but not both. ...
The image specified at the URL will be saved into the ad accounts image library."
META fetches the image server-side, so the client never dereferences the caller's
URL and acquires no outbound-fetch (or SSRF) surface, and the whole creative stays
one JSON create inside the ordinary hardened request path — no second transport.
Because the reference makes `picture` and `image_hash` mutually exclusive, a
single creative carries exactly one of them. `validateVariantImage` REFUSES a
variant supplying both, locally and before any upstream call, rather than letting
Meta reject it after the campaign and ad set already exist. `objectStorySpec`
then encodes the same exclusivity structurally: `picture` is set only when no hash
was uploaded.

`image_hash` comes from `POST /act_<id>/adimages`, with the image sent as a
multipart FILE part.

The body is FRAMED AROUND the image, never copied around it. Multipart framing for a
single part is a small fixed prefix (boundary + headers) and suffix (closing boundary),
both independent of the payload, so `multipartFraming` generates them once with an empty
part and the request body becomes prefix + image + suffix with the payload referenced in
place. Each retry attempt builds a FRESH `io.MultiReader` over the same three slices —
a reader is consumed by its send, so reusing one would post a truncated body and the
failure would be misread as a rejection rather than a replay bug — and `ContentLength` is
set explicitly, because `net/http` cannot infer it from a `MultiReader` and would
otherwise send the upload chunked.

This matters beyond tidiness: the earlier version buffered the whole encoded body, so
every in-flight image was resident twice and the second copy sat OUTSIDE
`dispatch.AssetReserver`'s process-wide budget — five concurrent dispatches added ~150 MiB
that no bound accounted for. Measured at ~0.5% of the payload now, against ~100% before.

ON THE PART'S FIELD NAME — the docs do not settle it, and an earlier version of
this entry claimed they did. The reference documents exactly two CREATE
parameters, `bytes` ("Image file", typed "Base64 UTF-8 string") and `copy_from`,
and documents NO multipart file field: it is SILENT on multipart upload
altogether. So "the parameter list says `bytes`, therefore the part must be named
`bytes`" does not follow — that list describes a different (base64-in-a-scalar)
way of sending the image.

What shows the name is not load-bearing is that Meta's two OFFICIAL SDKs send
DIFFERENT names against this same endpoint, both in production: the Python SDK's
`FacebookRequest.add_file` builds `file_key = 'source' + str(self._file_counter)`
and uploads under `source0`, while the PHP SDK's `AdImage.php` sets
`AdImageFields::FILENAME` and uploads under `filename`. Two vendor SDKs, two
names, one endpoint ⇒ the upload handler accepts any file part. The client's
current name is therefore not a defect and is left alone.

What IS load-bearing is that the part carries a FILENAME: that is what makes
Graph treat it as a file upload rather than a scalar field, and Meta echoes the
filename's BASENAME back as the key of the `images` map (the PHP SDK reads
`images[basename($filename)]`). Whether that filename needs a real EXTENSION is
undocumented in both directions — no authoritative source states a rule, and Meta
sniffs content for format — so nothing in the code or tests asserts one.

The response is `Map { string: Map { string: Struct { hash, url, ... } } }` under
`images`. Because the key's contract lives in SDK source rather than in the
reference, `uploadImage` does not derive it: it ENFORCES that exactly one entry is
present (one upload yields one entry) and reads that entry BY VALUE. The count
guard is not decoration. The earlier revision iterated the map and returned the
first non-empty hash, which under Go's RANDOMIZED map iteration returned an
arbitrary hash from a multi-entry response — and that hash becomes
`link_data.image_hash` on a creative that spends money, so the failure mode was
the wrong creative on a live paid ad, silently. Anything other than exactly one
entry, or an entry whose hash is empty, is now refused as a `transportError`.

CORRECTING AN EARLIER OVER-GENERALISATION: an earlier revision called the same
edge with a `url` field, which is NOT an accepted input (`url` is a field on the
RETURNED image object), so it would have been rejected against a live account
after the campaign and ad set already existed. That verdict is about the `url`
PARAMETER and was recorded as if it disqualified the ENDPOINT — the note read
"nothing in the repo calls `/adimages` any more", which is no longer true and was
never the necessary conclusion. `/adimages` is the only route that attaches an
image the service holds as STORED BYTES rather than as a URL, so it is called
again — this time on the multipart transport the official SDKs use.

Be precise about which transport, because the reference and the code do not
match and the mismatch reads as a bug: Meta's `/adimages` reference documents
two create parameters, `bytes` (a Base64 UTF-8 SCALAR) and `copy_from`, and
documents no multipart file field at all. `uploadImage` does not use the `bytes`
parameter — it sends a raw multipart file part named `source`. That is not the
documented parameter and is not claimed to be; the published docs are SILENT on
the multipart mechanism, and the evidence for it is that Meta's own SDKs ship it
(Python uploads under `source0`, PHP under a filename param). See
`docs/knowledge/log/2026-08-21-LFXV2-3295-adimages-part-name-and-one-entry-guard.md`
for the full derivation — including why "the parameter list says `bytes`, so the
part must be named `bytes`" does not follow.

The URL is validated up front alongside the copy-limit checks (absolute, https,
no embedded userinfo) so a malformed URL is rejected BEFORE any paid resource
exists, rather than at the per-variant creative step where the campaign and ad
set are already created. Meta fetches the URL, so userinfo is rejected
specifically to avoid handing a basic-auth secret to Meta. The both-supplied
refusal runs in the same pre-spend pass.

Neither path logs caller bytes, a byte count, or a checksum: an upload failure
names only which variant failed, so the by-bytes path needs no analogue of
`scrubURLFromErr` — there is no caller-supplied value in its error text to scrub.

A creative rejected over its picture URL is non-fatal per-variant and is reported
in `Steps` like any other per-variant failure. Because the URL now travels as a
creative parameter, Meta can echo it back in `error.message`, which `do` copies
verbatim into `APIError.Message`; every per-variant failure step therefore renders
through `scrubURLFromErr`, which replaces the caller's URL (verbatim or
percent-encoded) with its `redactURL` form before the message reaches the
persisted `Steps` sink. A caller URL may be pre-signed — the signature is a
bearer credential — and `Steps` are persisted and logged, so the step keeps the
identifying scheme+host+path and drops the query, fragment, and userinfo. This
mirrors `displayMetaUTMURL`: the full value still goes to Meta, only the persisted
copy is sanitized.

`scrubURLFromErr` FAILS CLOSED, and it does so STRUCTURALLY rather than by
searching the text for the secret. When the image URL carries a query or fragment
— the components that hold a pre-signed signature — upstream-derived text is never
emitted at all: the step becomes the URL's `redactURL` form plus a fixed
"message withheld" note. When the URL has no query or fragment there is nothing
secret to protect, so the message is kept with the URL replaced in place.

The structural rule replaced an earlier verify-the-text approach, which was not
sound. The text reaching this sink has been through transformations that
replacement cannot invert and a verifier cannot enumerate: `do` truncates a
non-Graph body at 300 runes (clipping a signature mid-value), and a proxy or WAF
may re-encode or line-wrap the echo. A substring verifier only rejects the residues
it thought to look for — an echo of `?sig=SECRET_SIG` wrapped to `?sig=SEC\nRET_SIG`
defeats both the replacement and a prefix scan, because no contiguous run of the
value survives to be found. Arbitrary transformed text cannot be proven clean by
substring checks, so the scrubber no longer tries; it withholds on the input's
shape. An unparseable URL is likewise treated as secret-bearing. Every return path,
including the withheld one, is clamped to the caller's `max`, since `redactURL`
preserves the caller-controlled path.

Inputs are validated up front, before any mutating call: geo targets are checked
against ISO 3166-1 alpha-2 and comprehensively-sanctioned countries are
excluded; per-variant copy is rejected up front when it exceeds Meta's limits
(primary text 125, headline 40, description 30 characters, counted by rune) so
over-limit copy fails before any paid campaign/ad-set exists rather than at
non-fatal creative creation; `CampaignInput.Budget` is denominated in the ad
ACCOUNT's own currency — the client does NO foreign-exchange conversion, so the
caller must pass an amount already in that currency — and it is bounded
(rejecting below-one-minor-unit, finer-than-one-minor-unit and overflow-scale values — a
fraction of a minor unit is refused, never rounded, #235) then converted to minor
units by multiplying by the account's minor-unit offset
(`AccountConfig.CurrencyOffset`) rather than a hardcoded ×100. That offset is
DERIVED from the account's ISO 4217 currency code, not fetched: the Meta AdAccount
node exposes only `currency` (the ISO code) — it does NOT expose a
`currency_offset` field (only the separate Currency node does). CreateCampaign
maps the code through an AUTHORITATIVE supported-currency table
(`currencyMinorUnitOffset`), which is the single source of truth: the zero-decimal
currencies (JPY, KRW, CLP, VND, and the rest of the standard set) map to 1, and the
enumerated two-decimal currencies (USD, EUR, GBP, and the other supported majors)
map to 100. There is NO fall-through default — a code absent from the table
(blank, or a well-formed-but-unknown code such as `ZZZ`) is treated as unsupported.
The offset is never guessed: when `AccountConfig.CurrencyOffset` is unset (zero) — the normal
case for a dispatch built from a persisted connection, which carries only
account/page/app IDs — CreateCampaign fetches the account's `currency` (ISO code)
from the ad-account object during the account preflight, BEFORE any mutating call,
derives the offset from it, and fails closed if the currency is unknown or absent.
Silently defaulting to 100 would encode a zero-decimal-currency
(JPY/KRW/CLP) budget 100× too high, and a warning after resource creation cannot
prevent that budget from being activated. The account currency is
authoritative: a caller MAY set a positive `CurrencyOffset` as a FALLBACK, but if
the preflight returns a recognized currency whose true offset differs, the request
is REJECTED (a stale override would mis-scale the budget). The explicit offset is
only used when the preflight fails or its currency isn't in the supported map. The
preflight GET always runs (it also verifies access). A negative offset is
rejected as malformed. The preflight also reads `account_status`: a
successful GET is not treated as "active" — if the account is in a known-inactive
state (disabled, closed, pending review/settlement, etc.) CreateCampaign fails
BEFORE any mutating call rather than creating a paid campaign Meta would reject
later; an unreported status (0) or any value not known to be bad is allowed
through. `CampaignInput.Project` is
also required (rejected up front if empty/whitespace): the campaign name's
Project segment must be the caller-supplied canonical LFX project slug, so the
client never silently substitutes a placeholder that could mis-attribute a
campaign to the wrong project.
Dates are parsed strictly (impossible calendar dates rejected) and a
past start date is refused, with a same-day ad-set `start_time` nudged to
now+buffer. `doRequest` retries HTTP 429 and Graph rate-limit envelope codes
(4/17/32/341/613/80004) with bounded backoff, draining the body before close, and a
truncated response body is surfaced rather than reported as a false success.
**Creates go through `doCreate`, which suppresses that throttle retry.** The retry
and `createOutcomeAmbiguous` would otherwise hold opposite premises about the same
response: the classifier calls a throttle UNCONFIRMED precisely because Meta may have
committed the node before reporting it, while the retry loop would re-POST the create
on that same signal — producing two campaigns (or ad sets, or ads) with one name
inside a single call, which the start-of-flow name lookup cannot see or reconcile. A
throttled create therefore returns immediately and is classified UNCONFIRMED. What
happens to whatever Meta committed is then an OPERATOR question, not an automatic one:
`findCampaignByName`/`findAdSetByName` is the mechanism that could adopt it, but that
lookup is opt-in and off at every call site today (see "Campaign and ad-set idempotency
by name" below), and nothing re-dispatches a retained partial — so the UNCONFIRMED result
is surfaced for verification in Ads Manager rather than reconciled on a next run. The
suppression is scoped to creates, not to POST as a method — the status-update POSTs
assert a desired state, so repeating them changes nothing and they keep the retry.

The test the suppression actually applies is IDEMPOTENCY, not the HTTP method and not
the word "create": a request may be retried exactly when repeating it cannot bring a
second thing into existence. Creates fail that test because Meta exposes no create
idempotency key, so a re-POST of a shed create can duplicate a PAID object — which is
why the rule stands as written above.

`POST /act_<id>/adimages` is the one create-shaped call that PASSES it, and therefore
DOES retry throttles (`uploadImage`/`uploadImageAttempt`, outside `doCreate`). Meta
content-addresses ad images: posting identical bytes twice returns the same hash and
creates nothing the first post did not, so the duplicate-paid-object hazard the
suppression exists to prevent cannot arise. The exception is justified by that property
alone — it is not a general softening of the create rule, and a future endpoint earns
the same treatment only by demonstrating the same idempotency. Not retrying here is the
costly choice: the campaign and ad set already exist by the time the upload runs, so a
transient throttle drops the variant into a terminal `created_degraded` campaign that no
re-dispatch repairs. The retry uses the same bounded schedule as `do()` — the same
`Retry-After` policy including its over-cap abort, and the same capped exponential
fallback via the shared `backoffDelay` helper, which both paths call so the two cannot
drift apart. Only the THROTTLE arm retries; every other classification stays final.

Throttle classification does NOT depend on reading the body completely, matching `do()`.
A truncated read (a mismatched `Content-Length` makes `io.ReadAll` return "unexpected
EOF") does not imply an unusable envelope, since the common shape is a complete JSON body
followed by an early close. Both arms therefore ignore `readErr`: the status-only 429 arm,
and the Graph-envelope arm that catches the MORE common shape — Meta reports rate limiting
as a 400 carrying a rate-limit code more often than as a 429, so gating the envelope parse
would leave that shape terminal. A truncated envelope keeps whatever parsed and also sets
`EnvelopeUnreadable`, so a caller never reads a short body as a complete rejection.
Redirect following is force-disabled (a shared `noFollow` `CheckRedirect` policy).
For a `WithHTTPClient`-supplied client, `NewClient` builds a FRESH `*http.Client`
carrying the caller's reusable exported fields (`Transport`, `Jar`, `Timeout`) with
`CheckRedirect: noFollow`, rather than value-copying the caller's client (an
`http.Client` must not be copied after first use — a copy duplicates its internal
mutex while sharing the request-cancellation map). So a 3xx on a mutating POST is
surfaced rather than followed to a different target; `createOutcomeAmbiguous`
classifies a mutating 3xx (gated on the method) and any 5xx/transport failure as
UNCONFIRMED, so a create that may have committed is not blind-retried into a
duplicate. The status is preserved even when the response body is unreadable or
oversized, so an ambiguous outcome is never downgraded to a definite failure.

## Campaign and ad-set idempotency by name

Unlike Google Ads, Microsoft, and LinkedIn — which reject campaign name duplicates
and let a retry discover the existing id via a name query — Meta's Graph API does
NOT enforce campaign-name uniqueness and exposes NO create-idempotency key. A
blind retry would silently create a second paid campaign with the identical name.
To close this window, `CreateCampaign` can run a "poor-man's idempotency"
reconciliation: before POSTing to create a campaign or ad set,
`findCampaignByName` / `findAdSetByName` (using Graph API
`filtering=[{"field":"name","operator":"EQUAL","value":name}]` lookups) check
whether the name already exists. If found, the existing id is reused and the
resource is not re-created.

The lookup is OPT-IN, gated on `CampaignInput.ReconcileByName`, which is false at
every call site today. An unconditional lookup cannot help the case it exists for
and can only harm the cases it does reach. It cannot help because the orchestrator
never re-dispatches a retained partial — it answers "reconciliation required"
(`internal/service/orchestrator.go`) — so no retry arrives here to be reconciled.
It harms because the campaign name is not brief-unique (below), so a different
brief sharing the four name segments would be silently adopted; and because DELETE
frees the (brief, platform) slot LOCALLY without touching the ad platform
(`docs/api-catalog.md`), so the documented delete → re-dispatch flow — the supported
way to correct a campaign created with the wrong budget — would find the old
campaign by name (budget is not a name segment), reuse it and its ad set, and report
success while re-running the old budget. When LFXV2-2665's reconcile path lands it
is the caller, which knows it is resuming a specific dispatch generation, that sets
the flag; the client cannot infer it.

When the lookup does run and FAILS, for any reason, an UNCONFIRMED partial result is
returned (the resource MAY exist, verify before retrying). The line is not
transport-vs-4xx and it is not pre-send-vs-sent: a 2xx with no `data` field, a
`paging.next` with no cursor, exceeding the page cap with pagination still pending, a
single match whose id is empty or non-numeric, context cancellation mid-enumeration, a
definite 4xx and a pre-send dial error all fail closed the same way. The lookup exists to
establish that a NAME IS ABSENT so a prior ambiguous attempt can be adopted instead of
duplicated, and a request that never left the process establishes absence no better than a
timeout does. (`createOutcomeAmbiguous` asks a different question — *could this request
have created something* — which is the right question for a POST and the wrong one for a
GET, where it collapses to "was the transport ambiguous".)

The one clean error is a definite CONFLICT, marked with `errLookupConflict`: the lookup
succeeded, enumerated the name and read a match that is not `PAUSED`, or whose objective
differs from the requested one. Absence is not unconfirmed there — presence is confirmed,
with a stated reason. Nothing was created, nothing can be adopted, and a retry re-reads the
same stable conflict rather than POSTing a duplicate, so no partial is retained and no one
is sent to Ads Manager to verify what the error already says. The ad-set lookup splits the
same two ways.

Both names are deterministic, but they are composed differently and carry different
uniqueness guarantees. The CAMPAIGN name is the attribution name (`Events | event |
region | objective | Intent | Social | project | MoFU`, the region being that of the first country
`nameregion` lists, #726, so Spain, Portugal or Ireland is EMEA and `Global` only when none is; a labelled or later-slot campaign
— multi-campaign cs-3 — carries its stage token in place of `MoFU` and its tactic and
`#<slot>` token appended to `Intent`, always 8 segments, read from the claimed row via
`CampaignInput.StageToken` / `Tactic` / `SlotToken`; such a name over 255 runes,
`maxLabelledCampaignNameRunes`, is refused before the account GET) — deterministic for a given
brief and slot, but NOT brief-unique: two briefs sharing event name, region, objective and
project produce the same name. The AD-SET name is only `"<EventName> - <objective
label>"`; it is disambiguated by the campaign it is queried under, not by the name.
Because a name match alone therefore cannot prove a campaign belongs to this brief,
`findCampaignByName` fails CLOSED on anything it cannot pin down: more than one match,
a non-numeric id, a status other than `PAUSED`, or an objective other than the
requested one all abort rather than reuse. Only a single PAUSED campaign with a
matching objective is reused. The ad-set lookup runs only when the campaign was in
fact reused — a campaign created moments ago in the same call cannot already have a
child ad set, so the extra GET would add a failure point with nothing to find.

Both ids the create path produces are gated with `numericIDRE` before they are used
or published. The lookups already gate the ids they return, and every consumer of a
STORED id gates it again, which leaves a FRESHLY CREATED id as the only one that
would otherwise reach `CampaignResult` — and from there durable storage and
`"/{id}/..."` paths on later calls — unvalidated. A 2xx carrying `"123?fields=x"` or
a padded `"123 "` would be persisted now and rejected much later, at a call site with
no idea a campaign was created. Both gates classify the outcome as a malformed
SUCCESS rather than a failure: the resource almost certainly exists (Meta answered
2xx), it simply is not addressable by id, so a name-carrying partial is returned and
the dispatcher keeps the claim instead of freeing it for a duplicating retry.

This builds the client-layer half of LFXV2-2665 for campaign- and ad-set-level
resources. Reaching it on a production retry needs the other half: the orchestrator
re-invoking the dispatcher on a RETAINED claim (today `ClaimCampaignDispatch` hits
`ON CONFLICT DO NOTHING` and the orchestrator returns "reconciliation required"
without calling the dispatcher) AND that caller setting `ReconcileByName`. Until
both land the lookup is exercised only by tests, which is the intended state — the
capability is in place and deliberately unreached rather than on by default.

`CampaignResult` carries `AccountID` (LFXV2-3050), stamped at all six construction sites
including the partial-result paths, so the dispatcher's provenance guard can refuse a toggle or
metrics read whose connection has since been re-pointed. It is stored VERBATIM as the connection
carries it — the `act_<digits>` form comes from `design/connection.go`'s `^act_[0-9]+$`
constraint, not from this field — and the field is UNTAGGED like the rest of this struct, so the
persisted key is the Go field name. Rows written before it existed stay checkable via the `act=`
parameter of `metaUrl`, which carries the digits with the `act_` prefix STRIPPED; the dispatcher
normalises both sides. See `internal-dispatch.md` for the guard itself.

## Budget read and write (`budget_update.go`, LFXV2-2665)

Meta's budget lives on the **ad set**, in the account currency's **minor units**, sent as a
decimal string. The currency-offset precedence described above is no longer inline in
`CreateCampaign`: it lives in `resolveCurrencyOffset`, **shared with the budget-write path** —
same rules, same error texts — so an amount this service would refuse to create with cannot be
reached by editing a live campaign. The scaling is likewise shared, as `budgetToMinorUnits`,
which rejects NaN explicitly rather than relying on an ordered comparison (NaN fails every one,
so it previously reached the `int64` conversion), refuses an amount below one minor unit,
refuses one that overflows the representable range after scaling, and refuses one FINER than one
minor unit (`1.4` on a JPY account, `25.505` on a USD one) instead of rounding it — it used to be
written as ¥1 / $25.51 and answered 200 (#235). The whole conversion is EXACT
(`minorUnitsExact`, PR #316 review): amount×offset is computed with `math/big.Rat` from the
amount's shortest round-tripping decimal form (the digits the caller sent), and that exact product
decides every refusal — above `MaxExactMinorUnits` (999,999,999,999,999 minor units) "too large to
represent exactly", below 1 too small, a non-integer fractional — and is the integer encoded. So
`19.99` is 1999 although `19.99*100` is `1998.9999999999998` as a float. The ceiling exists
because the amount arrives already decoded into a float64, which keeps a decimal exactly only to
15 significant digits: past it the caller's digits may be gone before any check runs (JSON
`9007199254740992.4` decodes to `9007199254740992`; `90071992547253.9` USD was written as
9007199254725391). 2^53 is not enough once the offset is above 1 — `90071992547409.91` USD is
below 2^53 cents yet decodes to `…409.9`. More than 15 significant digits in a request cannot be
made exact by any bound; that precision is lost in JSON decoding. No float tolerance is chosen,
for any offset. `MinorUnitsExact` exports it for the settings readback
(`dispatch.metaRecordedMinor`), which encodes the recorded amount the same way, falling back to
`round(amount × offset)` only for a pre-#235 row the encoder would now refuse. The sentence ends "enter whole amounts for this currency" (offset 1) or
"enter at most 2 decimal places for this currency" (offset 100). Because the encoder is shared,
the create path refuses the same amounts. **Those four refusals wrap
`ErrBudgetAmountInvalid`** and expose their sentence through `BudgetAmountReason(err)`; the
currency-offset failures deliberately do NOT, because an unknown account currency is upstream
configuration, not the caller's amount.

`ResolveBudgetMinorUnits(ctx, budget)` runs the account GET and returns the encoded amount. It
refuses an empty account id — the account's CURRENCY is what determines the scale, so there is
no value that could be assumed — but **deliberately does NOT gate on `account_status`**, unlike
the create path: lowering the budget of an account under review is precisely the action that
reduces exposure, and refusing it would leave the spend running.

Its currency failure is **split into two distinct errors**, because the caller answers them
differently. A currency the offset map does not know wraps `ErrAccountCurrencyUnresolvable` —
the amount is valid and the remedy is in Meta Ads Manager or in this service's map. A failed
account preflight is left as the underlying error, since nothing about the currency was
established at all. The texts are rewritten rather than reused from `resolveCurrencyOffset`:
those are written for the CREATE path, where an explicit `AccountConfig.CurrencyOffset` is a
real remedy, and **this path has no such fallback** — its client is built from the connection row
alone and the offset is carried on neither the row nor the campaign. So a project whose account
uses an unmapped currency can be created with an explicit offset and never edited here; that is
the fail-closed side of the trade, since a budget encoded at the wrong scale is off by a factor
of a hundred.

`GetAdSetBudget(ctx, adSetID)` returns an `AdSetBudget` that **deliberately carries BOTH
levels** — the ad set's `daily_budget`/`lifetime_budget` and the parent campaign's — fetched in
**one request** via field expansion (`campaign{id,daily_budget,lifetime_budget}`, braces
percent-encoded). One request rather than two is the point: a campaign-level budget appearing
between two separate calls would slip past the `CampaignBudgetOptimized()` guard that exists to
catch it, and CBO is Meta's form of the shared-budget problem. A response echoing a different
ad-set id is refused, and so is one echoing **no** id (absent, `null` or `""`): it proves nothing
about which ad set its fields describe, and an absent `daily_budget` or campaign budget would
otherwise read as "not used" / "not CBO". This matches `GetAdSetBid` on the same object. A
non-numeric id is refused before any call.

`parseMinorUnits` keeps "no budget" and "a budget this client could not read" distinct: an empty
value yields `nil` (not reported), while a present-but-unparseable one yields `nil` **and** sets
`AmountUnparseable`. A fractional value such as `"25.50"` is REFUSED rather than truncated —
truncation is a silent change to money. `"0"` is also `nil` (#799). Graph reports the field a
level does not use as `"0"` instead of omitting it, and Meta's floor is one minor unit. Read as a
value, every ad set looked like it held both budgets and every campaign looked like CBO, so the
settings read (`GetCampaignSettings`) answered 503 and the budget edit refused every campaign. The
settings read and the ad-set list reach it through `parseOptionalMinorUnits`, and the Monitor
already read `"0"` as no budget (`adSetBudgetField`, `positiveMinor`).

`UpdateAdSetBudget(ctx, adSetID, budgetMinor, lifetime)` writes exactly one field as a string,
guards at construction against an amount that did not come from the encoder (naming
`ResolveBudgetMinorUnits`), and **sends no `end_time`**: it only ever writes `lifetime_budget`
on an ad set that already reports one, which already has its end time. Its errors are returned
unwrapped so the caller can classify them through `IsOutcomeUnconfirmed`.

## Ad-set bid write (`bid_update.go`, LFXV2-2665)

Backs `MetaDispatcher.WriteBid`. Source: the Marketing API Ad Set reference (Graph API v25.0),
<https://developers.facebook.com/docs/marketing-api/reference/ad-campaign>, fetched 2026-10-05 —
`bid_strategy` is `LOWEST_COST_WITHOUT_CAP` ("also known as automatic bidding"),
`LOWEST_COST_WITH_BID_CAP` ("limiting actual bid to your specified amount ... you must provide a
bid cap with the bid_amount field"), `COST_CAP` or `LOWEST_COST_WITH_MIN_ROAS`; `bid_amount` is
"the maximum bid you want to pay for a result based on your optimization_goal", in "cents for
currencies like USD, EUR, and the basic unit for currencies like JPY, KRW", and "for ads with
IMPRESSION or REACH as billing_event is per 1,000 occurrences ... For ads with other
billing_events, the bid amount is for each occurrence, and has a minimum value 1 US cents."

**Decision**: a Meta bid cap is a max CPC only when `bid_strategy == LOWEST_COST_WITH_BID_CAP`
AND `billing_event == LINK_CLICKS` AND `optimization_goal == LINK_CLICKS` (`AdSetBid.CPCBidCap`).
An impression-billed cap is a CPM, `CLICKS` billing is any click rather than a link click,
`COST_CAP` is a target average. **An AUTOMATIC create sends `billing_event: IMPRESSIONS` and
`bid_strategy: LOWEST_COST_WITHOUT_CAP`** (`COST_CAP` with a cost cap, #1038; `LOWEST_COST_WITH_MIN_ROAS` with a minimum ROAS, #1187), which is refused (409) until an operator moves its ad
set to a link-click bid cap; a MANUAL create (`CampaignInput.BidCap`, below) produces the bid cap
this write accepts.

- `ResolveBidMinorUnits(ctx, amount)` — refuses an account id that is not `act_<digits>`
  (`ErrInvalidAccountID`) before any request, since the id is spliced into the Graph path; then
  the account preflight plus `resolveCurrencyOffset` (the
  create/budget scale), then `bidToMinorUnits`: finite, positive, at most 1,000,000, at least one
  minor unit, and no finer than one — the same exact `minorUnitsExact` conversion as
  `budgetToMinorUnits` (a ¥1.4 bid is refused, never written as ¥1, #235; a product past
  `MaxExactMinorUnits` is refused "too large to represent exactly", so nothing near the int64
  range is ever converted; the bid encoded is the exact product, not a rounded float); refusals are `ErrBidAmountInvalid` with a sentence (`BidAmountReason`); an unknown
  currency wraps `ErrAccountCurrencyUnresolvable`.
- `GetAdSetBid(ctx, adSetID)` — `GET /{id}?fields=id,campaign_id,status,bid_strategy,billing_event,optimization_goal,bid_amount`;
  a pure read; an answer for another ad set is an error; a non-numeric id is `ErrInvalidAdSetID`
  before any request; a non-integer `bid_amount` sets `BidAmountUnparseable`.
- `UpdateAdSetBid(ctx, adSetID, minor)` — `POST /{id}` with `{"bid_amount": minor}` ONLY (never
  strategy, billing or goal). Unlike `UpdateAdSetBudget` the throttle is NOT retried in-call
  (`do(..., retryThrottle=false)`): a 429 or HTTP-400 rate-limit code comes back as itself and is
  UNCONFIRMED, so a refusal from a retry can never be reported as "nothing changed". A definite
  4xx is an amount refusal (`bidAmountError`, this package's own sentence) ONLY when it is
  structured as one: `error.error_data.blame_field_specs` names `bid_amount` — the field-blame
  shape the Marketing API error reference
  (<https://developers.facebook.com/docs/marketing-api/error-reference>) documents, e.g.
  `[["daily_budget"]]`; a JSON-encoded-string `error_data` is accepted too. The message is never
  consulted (free text naming "bid" also matches a `bid_strategy` refusal, and a real floor can
  carry a generic message), and no subcode is matched because that reference lists no
  bid-AMOUNT subcode (its one bid subcode, 1885204, is a strategy refusal). To support this,
  `graphError` now parses `error_subcode` and `error_data`, and `APIError` carries
  `ErrorSubcode` plus an unexported, bounded `blameFields` (at most 16 specs, depth 8, names of
  at most 128 bytes) that `Error()` never renders. Every non-2xx path (normal, truncated-body,
  Retry-After-over-cap abort) copies these through the one helper `(*APIError).copyEnvelope`, so a
  truncated envelope blaming `bid_amount` still classifies. That includes the `/adimages` upload
  loop: its non-2xx parse goes through `copyEnvelope`, and its own over-cap abort
  (`throttleWait`) carries `ErrorSubcode` and `blameFields` as well as type, code and trace id.

## Campaign status toggle

`ActivateCampaignHolding(ctx, campaignID, adSetID, holdAdSet, heldAdIDs)` with `holdAdSet` true is
the ACTIVATE cascade below with the ad set's own POST skipped (its ads and the campaign are still activated, campaign last; every
other rule shared through `updateCampaignTree`). The dispatcher uses it when the campaign row
holds a deliberate pause of that ad set (LFXV2-2665, see
[Meta Ad-Set Monitor and Pause/Resume](../architecture/meta-ad-sets.md)).

`UpdateCampaignAndChildrenStatus(ctx, campaignID, adSetID, status)` pauses/resumes a campaign
AND cascades to its ad set + ads, because Meta's create PAUSES all three — toggling only the
campaign to ACTIVE would leave the ad set/ads PAUSED and the campaign would not serve. Each
entity is updated by POSTing to its node id with `{"status": "ACTIVE"|"PAUSED"}` (Meta's Graph
API updates a node by POSTing to the node id with the changed field; the same status enum the
create path sets). Meta persists the ad set id (in the campaign result) but NOT the individual
ad ids, so the ads are DISCOVERED via `GET /{adSetID}/ads` (paged; an unexpected/looping
cursor, the page cap, or an ad with no usable id fails the discovery rather than silently
truncating). Ordering is STATUS-DEPENDENT (Meta gates a child's serving by its parent's status
— a paused parent is inherited by all children) and DISCOVER-FIRST: the ads are enumerated (a
GET) BEFORE any mutation, then on ACTIVATE the ads are updated, then the ad set, and the campaign
is flipped ACTIVE LAST (every child stays gated by the paused campaign until that flip, so a
mid-cascade failure leaves NOTHING serving); PAUSE flips the campaign gate FIRST then the
children. Ids are validated numeric up front (nothing applied on a bad id); activating with no
ad set id — or with an ad set that has ZERO ads (a degraded broker campaign, since Meta treats
per-variant ad failures as non-fatal at creation) — is refused BEFORE any mutation via
`ErrCampaignNotServable` (the dispatcher maps it to a deterministic 409, so a degraded campaign
converges to a "reprovision" error instead of looping on a transient 503 that re-POSTs the ad
set each retry). A failure once an upstream change may have landed — the pause path, an ambiguous
5xx/transport outcome, OR any activate-path failure AFTER the first ad (or the ad set) was
updated — is a `partialCascadeError` (Unconfirmed). A DEFINITE (4xx) failure BEFORE any child has
been mutated (including a discovery failure, which now precedes all mutation) is a clean failure. `StatusActive`/`StatusPaused` are the
accepted values; ids are validated numeric (`numericIDRE`) before interpolation. The narrower
`UpdateCampaignStatus(ctx, campaignID, status)` (campaign node only) is retained as the
building block. `IsOutcomeUnconfirmed(err)` exposes the shared ambiguity classifier (and honors
the `Unconfirmed()` behavioral interface) so a caller can tell a maybe-applied outcome
(transport/5xx/3xx-mutating, or a partial cascade) from a definite rejection.

## Metrics reads

`GetCampaignMetrics` (in `metrics.go`) reads live impressions, clicks, spend (cost), and
CTR for one campaign over a predefined date-range window (e.g. `LAST_30_DAYS`) via a single
Graph API `GET /{campaignID}/insights` read with a `date_preset` parameter. Both interpolated
values are validated BEFORE they reach the request string, but by DIFFERENT means: the window
is checked against an allow-list of supported presets (`supportedMetricsWindows`), since Meta's
insights endpoint has a fixed preset vocabulary, while the campaign id is checked against a
numeric pattern (`numericIDRE`) — there is no enumerable set of valid ids to allow-list.
Numeric metric fields arrive as JSON strings, but are decoded as `json.RawMessage` and read
through `rawCounter` (shared with the ad-set Insights read): an ABSENT field is 0 (Meta omits
zero-valued fields), while an explicit `null` or a non-string value is an error — decoded
straight into a string field, `null` read as `""` and was reported as a measured zero (PR #316
review). `impressions` and `clicks` (integers) are then
parsed via `parseMetricInt`, which treats empty strings (Meta omits zero-valued optional
fields) as zeros rather than parse errors, and rejects both unparseable and negative values.
`spend` (decimal) is parsed separately via `strconv.ParseFloat`, then scaled to micros (cost
in whole units → ×1,000,000) and rounded (not truncated) to `CostMicros`, guarding against
non-finite (`NaN`/`Inf`) results.

No malformed-value error echoes the offending bytes. `parseMetricInt` and the spend guards
report the field name, the reason, and the value's byte LENGTH only, because these errors reach
`BriefService.GetCampaignMetrics`'s default branch and are logged — and `safeErrSummary` bounds
and normalises text without knowing whether the text is ours, so a short printable secret
sitting in an upstream field would pass through it intact. The tests that pin this pick
their inputs to REACH each guard: a value like `-1SECRETMARKER` never parses, so it lands on
the syntax branch and leaves `n < 0` untested while looking covered — the negative and
overflow cases plant a distinctive numeric literal instead. Cost
is expressed in micros of the ad account's currency (consistent with the Google Ads metrics
path, so a platform-agnostic dispatcher can normalize all platforms to the same unit). CTR
is computed client-side (Clicks/Impressions, 0 when Impressions is 0 — never divides by
zero). The return type `CampaignMetrics` is distinct from the domain type
`model.CampaignMetrics` (an application-level platform-agnostic staging area), converted at
the dispatcher boundary.

## Daily performance read (`daily_performance.go`, #1009)

`CampaignDailyPerformance` reads one campaign's delivery per day with `time_range` and
`time_increment=1`, up to 5 pages of 500 rows, all or nothing. See
[Meta Daily Performance](../architecture/meta-daily-performance.md).

## Audience insights read (`audience.go`, LFXV2-2665)

`GetAudienceInsights(ctx, accountID, window, campaignIDs, dimensions...)` issues, per breakdown,
`GET /act_<id>/insights?level=campaign&fields=campaign_id,impressions,clicks,spend,account_currency&breakdowns=<b>&date_preset=<p>&filtering=[{"field":"campaign.id","operator":"IN","value":[<ids>]}]&limit=500`
with `<b>` = `age,gender` then `publisher_platform,platform_position` when no dimension is named. Named dimensions
(#1003) are read instead, in order: also `country`, `region`, `device` (`device_platform`; Meta's reference says
`impression_device` cannot be requested by itself) and `hour` (`hourly_stats_aggregated_by_advertiser_time_zone`). Those four
set `Value`. An unknown or repeated token is `ErrAudienceDimensionInvalid` before any request. The window uses the
metrics read's `datePresetFor` map (Meta resolves it in the account's timezone). Before any
request: `ValidateAccountID`, a non-empty scope of canonical ids (`ErrAudienceScopeInvalid`),
de-duplicated, at most `MaxAudienceCampaigns` (250, a local URL bound — not a documented Meta
limit; `ErrAudienceScopeTooLarge`). Paging follows `paging.cursors.after` (never the `next` URL),
at most `audienceMaxPages` (20) pages per breakdown; a `next` on the last page, a missing or
repeated cursor all fail the read. Each page is fetched RAW and passed through
`identityjson.Check` before it is decoded: one linear, map-based pass that refuses a key repeated
at ANY level under the decoder's own folding (case, KELVIN SIGN → `k`, LONG S → `s`), plus
malformed UTF-8 and unpaired surrogates — so `{"data":[…],"data":[]}` or `"Data":[]` cannot read as
Meta's authoritative empty answer, and a repeated `paging` cannot end the walk early. Every row is
then checked: `campaign_id` in the requested scope, `account_currency` a consistent
ISO 4217 code, each breakdown value present and matching `^[A-Za-z0-9][A-Za-z0-9_+\-]{0,63}$`, or for a region any printable
name of at most 200 bytes without angle brackets, or for an hour `HH:00:00 - HH:59:59`
(kept verbatim, else the read fails — values never echoed), no repeated (campaign, segment),
counters via `parseMetricInt`/`parseSpendMicros` (spend → micros, the helper the metrics read
now shares). The counters are decoded RAW: an ABSENT `impressions`/`clicks`/`spend` is a measured
0, as in the metrics read (Meta omits zero counters), but an explicit JSON `null` or a non-string
value fails the read rather than publishing an authoritative zero. Rows are summed per segment
across campaigns with an overflow check; CTR is computed after aggregation; order is impressions
descending then values. Any failure — including any one breakdown's — returns no rows. No
conversions: Meta has no scalar conversions metric (the campaign metrics read takes them from a
recorded event's or custom conversion's action type; see below).

The whole call runs under the orchestrator's `metricsCallTimeout` (20s) — every
requested breakdown (at most three), up to 20 sequential pages each, and any 429 backoff — the
same budget as the Google audience read, so a very large project can 503 consistently on timeout. The earlier row-only `rejectDuplicateKeys`
(a pairwise `strings.EqualFold` scan, quadratic in keys and blind to the page envelope) was
replaced by the page-level `identityjson.Check` above (#283 review). Two tests guard it, and
neither uses an absolute wall-clock bound (#285).

- **Correctness:** a 50,000-key row is accepted. The same row is refused when a case-folded
  `Campaign_ID` naming the in-scope campaign is appended last over a foreign `campaign_id`. Both
  run under a 60s hang guard.
- **Ratio:** each size takes the fastest of five runs, each after a forced `runtime.GC()`, and 4x
  the keys must cost under 10x the time. Linear measures about 3-4x; the old pairwise scan measured
  about 16x.

## Credential scrubbing on error bodies

When an error response is NOT a Graph diagnostic — a proxy page, a WAF block, a
reflection of the request — the raw body is truncated into `APIError.Message`, and a
reflection can echo the `Authorization` header. Scrubbing runs in two passes, in this
order, and both are needed.

`Client.redactSecrets` replaces this client's OWN configured `Credentials.AccessToken`
by exact value first. That pass exists because the shape-based one cannot cover it:
`credentialRE`'s Bearer alternative matches `[A-Za-z0-9._~+/=-]`, while the access
token is accepted after trimming and nothing else. Meta's app access tokens are
`{app-id}|{app-secret}`, and `|` is outside that alphabet — shape-based redaction alone
turns `Bearer 12345|SECRET` into `Bearer [REDACTED]|SECRET`, carrying the app secret
through while wearing a redaction marker. Exact-value replacement cannot be defeated by
an unanticipated character. Secrets shorter than `minRedactableSecretLen` (8) are left
alone: at that length a substring replace matches ordinary prose and destroys the
diagnostic without protecting anything.

`redactCredentials` then runs the shape-based pass, which still matters — a reflected
body can carry credentials this client never held, such as a Meta-constructed
`paging.next` URL with its own `access_token`. It keeps the KEY and drops the VALUE,
and decides which alternative fired by scheme prefix rather than by delimiter search,
because base64 padding puts `=` inside a bearer token.

## Ad-account discovery (accounts.go)

`Client.ListAdAccounts` walks `GET /me/adaccounts?fields=id,name,account_status&limit=100`
and returns every ad account the access token reaches. It asks about the TOKEN, so
`AccountConfig` is not consulted — that is what lets it answer "which account should this
connection use?" for a connection that has not chosen one.

**An incomplete walk is an ERROR, never a short list.** Every one of the failure modes —
a 2xx body with no `data` field, a `next` link whose cursor is empty, a repeated cursor, an
id that is not `act_<digits>`, and the 20-page cap — returns `nil, error` rather than what
was collected so far. At the boundary a truncated list is indistinguishable from a complete
one, and the caller acts on the absence: the account they wanted is simply not offered, and
they conclude their token cannot reach it. That is the same false-absence discipline the
find-by-name lookups follow.

The `data` guard rests on a property of `encoding/json` that is easy to state backwards: a
PRESENT empty array decodes into a **non-nil** empty slice, while an absent or null field
leaves the slice **nil**. A plain slice therefore already separates `{"data":[]}` from `{}`,
as long as it starts nil — which is why the response struct is declared inside the page loop
rather than reused. `Data == nil` then means "this body carried no result set", so a
malformed `{}` cannot read as "fully enumerated, zero accounts". The
accumulator is `make([]AdAccount, 0, n)` for the mirror-image reason: a token that
legitimately reaches zero accounts is an ANSWER, and it has to stay distinguishable from
"no answer" all the way up to the HTTP body, where nil serializes as `null` instead of `[]`.

**`paging.next` is never followed.** Meta's own next-page URL carries `access_token` and
`appsecret_proof` as query parameters, so following it would put the credential into the
request URL and from there into `apiError`/`transportError` text that the discovery handler
logs. Each page's path is rebuilt locally from the opaque `after` cursor instead — the same
rule `listAdIDs` follows.

Known-bad accounts are RETURNED with their reason (`StatusLabel`, reading the same
`inactiveAccountStatusLabels` map `CreateCampaign`'s preflight refuses on), not filtered. This
feeds a picker, and a user whose only account is unsettled needs to see it and see why —
dropping it answers "your token reaches no ad accounts" about an account sitting right there.
The decision to REFUSE a campaign on such an account stays in that preflight, where it
already is. `Status == 0` means Meta omitted the field, not that the account is disabled.

## Publishability: Instagram identity and DSA disclosure

`CreateCampaign` builds an API-accepted hierarchy, but two additional fields decide
whether Meta will let a human PUBLISH the resulting ad. Both are optional
`CampaignInput` fields, checked and trimmed by `CheckPublishIdentity`
(`publish_identity.go`) before the first request and attached only when non-empty, so
Meta never receives an empty string it would reject. Field names and placement follow
Meta's Marketing API reference (ad creative; ad set):

- **`InstagramUserID`** (config `instagramUserId`) — the Instagram account (IGSID)
  bound to the ad creative as the top-level `instagram_user_id` adcreative field
  (Graph v22.0+; the legacy name is `instagram_actor_id`), SIBLING to
  `object_story_spec`, not nested inside it. It is sent only when the ad set runs on
  Instagram (`UsesInstagram`: Instagram Feed, Stories, Reels or an Instagram one of `MorePlacements`, after the defaults,
  which include Instagram Feed); a Facebook-only ad set's creative is unchanged. An ad
  on an Instagram placement without it is flagged "Please add Instagram account" and
  cannot be published. A SUPPLIED value must be numeric (`numericIDRE`), because the
  field is otherwise consumed only at the creative POST, after the campaign and ad set
  exist, where a 4xx leaves a `created_degraded` campaign with no publishable ad. An
  ABSENT value is not refused: requiring it would refuse every existing caller that has
  not yet collected an Instagram account. `list-meta-instagram-accounts` lists ids to pick
  from; the create does not check the value against that list.
- **`DSABeneficiary` / `DSAPayor`** (config `dsaBeneficiary` / `dsaPayor`) — the EU
  Digital Services Act advertiser/payer disclosures set on the ad set as
  `dsa_beneficiary` / `dsa_payor`. Meta: "For ad sets targeting the EU and/or
  associated territories, the dsa_payor and dsa_beneficiary fields are required."
  Refused: a one-sided pair; a value over 256 runes, or with a control character, a Unicode
  line/paragraph separator or a bidi control (`isLineBreakingOrControl`); and
  NEITHER value when `DSATargets(geoTargets)` is non-empty — any targeted country in
  `dsaTerritories` (the 27 member states, AX, GF, GP, MQ, RE, YT, MF, and the non-EU EEA
  states IS, LI, NO, so the list errs inclusive), read from the same `validateGeoTargets`
  list the ad set is built from. GB and CH are not listed. Both absent with no EU target is
  the ordinary flow.

These live in the per-campaign config (like `pixelId`) rather than the connection's
persisted `providerConfig`, so no new stored column is required.

Every refusal wraps `domain.ErrCreateConfigInvalid` and is a `domain.PreflightRefusal`.
The dispatcher's `PreflightCreate` runs the same check on the create request, so a
caller gets a synchronous 400 before any job exists; `Dispatch` and this client run it
again for any path that skipped the pre-check. In the client the refusal is a plain
error with a `nil` result, which the dispatch adapter marks `NoUpstreamCreate` so the
orchestrator RELEASES the claim (see below).

## Dispatch adapter (internal/dispatch)

The `internal/dispatch` meta adapter (see [internal/dispatch](internal-dispatch.md))
interprets a single OAuth2 accessToken; AccountConfig comes from AccountID (`act_...`) +
`page_id` (REQUIRED by the connection design — the dispatcher needs it to attach the
promoted-object page, so requiring it at connection time surfaces a 4xx instead of a
silent dispatch failure). Budget is in the ACCOUNT's currency (no FX), with an optional
CurrencyOffset.

It implements `StatusToggler` and CASCADES: its create PAUSES the campaign, ad set, and
ads, so `UpdateCampaignAndChildrenStatus` POSTs the status to the campaign, the persisted
ad set id, and each ad DISCOVERED via `GET /{adSetID}/ads`. Since LFXV2-3295 the result blob
also records the created ad ids (`CampaignResult.Ads`, one entry per successfully-created ad),
so the discovery is a deliberate choice rather than a necessity: the live enumeration also
covers ads added to the ad set after dispatch, and still works for rows written before that
field existed. It needs only the access token, not the page id.

## Account-monitor read

`monitor.go`'s `ListAccountCampaigns` backs the account-scoped
`GET .../connection-meta-ads/account-monitor` endpoint, ported from the LFX One BFF's
`meta-ads.service.ts`. Unlike the other three platforms, this is not a verbatim
port: it paginates fully via `paging.next` (the BFF silently truncates past 100
campaigns) and renders an explicit `time_range` from the caller's `days` using the
client's injected clock, rather than the BFF's hardcoded `date_preset=last_30d`. See
[Account-Monitor Endpoints](../architecture/account-monitor-endpoints.md) for both
departures, the credential rule (`credsSource.monitorResolver`, #615: the project's own row, or the LF system row for the system account only), and
the ported rule engine (`internal/service/rules/monitor_meta.go`).

**Which campaigns are listed (#707).** Every ACTIVE or PAUSED campaign, delivered or not, plus
any campaign that delivered in the window or whose insights row failed (`FetchFailed`). The
BFF's filter (`impressions>0 || status==='ACTIVE'`) dropped a PAUSED campaign that never
delivered, so every campaign this service creates (PAUSED, $0) was invisible to the
project-scoped monitor, while Reddit and LinkedIn list ACTIVE and PAUSED alike. The account-wide
read (#672) keeps only the ACTIVE rows in the orchestrator (#751,
`keepEnabledAccountWideRows`). A
zero-delivery campaign in any other status (ARCHIVED, for example) is still not listed. Only an
ACTIVE campaign is sent to the ad-set budget fallback: it counts ACTIVE ad sets only, and under a
PAUSED campaign every ad set is `CAMPAIGN_PAUSED`.

**Read order and the campaign list (PR #316 review).** `ListAccountCampaigns` reads Insights
FIRST, then the campaign list, then the account currency, then (only if needed) the ad sets. The
campaign list is the budget and `updated_time` snapshot and must be the LATER read: taken before
Insights, a CBO budget edited between the two calls showed neither in the budget nor in
`updated_time`. Nothing needs the ids first — the Insights read is account-level and unfiltered,
joined by `campaign_id` afterwards. Every campaign-list page now goes through `getChecked`
(`identityjson.Check` on the raw bytes before decoding), because `encoding/json` keeps the LAST
of a duplicated key: a recent `updated_time` followed by an old one would slip past the edit
guard. A refused or undecodable page is a `transportError` and fails the read, as the currency
read's refusal does. The page's `start_time`/`stop_time` are decoded RAW (`campaignFlightField`),
keeping the cases `adSetWindow` keeps apart: absent is no bound; an empty `stop_time` is "no end";
an empty `start_time`, an explicit `null`, a non-string, or a non-empty value that is not a whole
Meta timestamp is unreadable and leaves the campaign-level budget unknown (`FlightUnknown`) — not
`FetchFailed`, matching how the ad-set path treats an unreadable window (budget unknown, delivery
kept). Decoded into strings, null and malformed read as a missing flight and a daily CBO budget
was paced over the whole window.

**Budgets: where the campaign keeps them, in the account currency (LFXV2-2665).** The read makes
one `GET /{act}?fields=currency` (via `accountCurrency`, identity-checked: the raw body through
`getChecked`, and the answer's `id` — which Graph returns on every node read — must name the
requested account, `act_` prefix ignored on both sides, `sameMetaAccount`) per request and converts
every minor-unit budget with that currency's own offset (`minorToWhole`); the BFF-ported
`minorUnitsToWhole` divided by 100 unconditionally, reading a JPY/KRW budget 100x too small, and is
gone. A currency outside the supported map leaves every budget 0 (pacing unknown), never guessed.
So does an answer naming another account, or none (`errAccountCurrencyWrongAccount`, PR #316
review): the monitor reads it as currency unknown — budgets unconverted, no ad-set read, and the
published `currency` withheld by `monitorPublishableCurrency`, which compares the insights code
against this same validated read — rather than converting a USD account's budgets at JPY's offset
(100x off). The ad-set read (`ListCampaignAdSets`) fails on it, as it does on no currency.
`CreateCampaign` puts the budget on the AD SET unless `CampaignBudget` is set (#1205), so a campaign with ad set budgets reports no
campaign-level budget and used to be `PacingUnknown` forever. When any admitted, non-failed
campaign has neither a positive `daily_budget` nor `lifetime_budget`, `fetchAccountAdSetBudgets`
makes ONE account-level paged read, `GET /{act}/adsets?fields=id,campaign_id,daily_budget,lifetime_budget,effective_status,start_time,end_time,updated_time,created_time&limit=500`
(`id` is the duplicate-row proof), bounded at `monitorAdSetMaxPages` (20) × 500, every body through
`identityjson.Check` before decoding, and sums the ad sets per campaign when every one is
`effective_status == ACTIVE`; any other status (paused, campaign-paused, archived, in review)
leaves that campaign unknown, because its Insights spend still carries what a stopped ad set spent
earlier in the window and when it stopped is not on this read. Meta's default edge omits DELETED
ad sets, so one deleted inside the window is not seen — a residual only ad-set-level Insights
could close. The body is taken undecoded through `do`'s `rawBody` sink, so a syntax-invalid 2xx
is an `adSetBudgetsUnreadableError` (budgets unknown, metrics kept) rather than a
`transportError` that failed the whole monitor.
A CBO campaign keeps its own budget. Per-ad-set defects (explicit `null`, non-string, fractional or
negative amount, both or neither budget on an active ad set, an absent, null, non-string or
malformed `effective_status` — decoded as raw JSON so a bad status cannot fail the whole row's decode) make
only that campaign unknown; a mixed daily/lifetime sum is unknown; an untrustworthy answer as a
whole — page cap hit, identity-check failure, no `data`, an unattributable or repeated row, an
unfollowable cursor — is `adSetBudgetsUnreadableError` and leaves every campaign that needed it
unknown (never a partial sum) while the monitor read still succeeds. A failed REQUEST (transport,
Graph error) fails the monitor like its sibling reads. **Flight from the ad sets**: `CreateCampaign` writes `start_time`/`end_time` on the AD SET too, so
the campaign-list row has no dates and a lifetime budget could not be paced. The same read takes
the active ad sets' window: when they all share one it becomes the row's flight (and a lifetime
budget is paced on it); when they disagree, or one's `start_time` is absent/null/malformed or its
`end_time` null/malformed, the budget stays unknown, daily or lifetime — an absent or empty (`""`)
`end_time` is an
open-ended flight, and an open-ended window differs from a bounded one with the same start. A
daily ad-set budget is likewise used only with one shared window, since daily pacing now counts
the flight's days in the window too. "Malformed" is decided by `dateOnly`, which parses the WHOLE
timestamp as Graph's `2006-01-02T15:04:05-0700` or RFC 3339 and takes the date as written; it used
to check only the first 10 characters, so `"2026-10-01garbage"` passed as a flight date (it serves
the campaign list's `start_time`/`stop_time` too). A flight END — the campaign list's `stop_time`
and an ad set's `end_time` — goes through `endDateOnly` instead, which yields the LAST inclusive
day: a stop at exactly `00:00:00` (in the timestamp's own offset, the frame every flight date is
written in) is the instant that date begins, so the end is the day before. An externally managed
campaign stopping at `"2026-10-11T00:00:00+0000"` used to read as ending 2026-10-11, counting one
flight day too many — a 10-day, 1,000 lifetime flight spending exactly 700 over its first 7 days
paced ~110%, a false overspend (PR #316 review). `CreateCampaign`'s `23:59:59` end is unchanged. An unknown budget is 0/0, which `metaPacingPct` already reports as not
computable. A negative campaign-level budget is unreadable (`FetchFailed`), never "no budget" sent
to the ad-set fallback. `rules/monitor_meta.go` changed in two ways: its action-item text prints
money as "N.NN in account currency" (the shared `rules.accountMoney`, #435), never `$`; and lifetime
pacing (`metaExpectedSpend`) prorates the budget over the flight (end date inclusive) and expects
only the requested window's flight days — spend covers only that window, so the old
flight-to-date expectation reported every lifetime campaign past its first week as underspending.
An open-ended lifetime flight is unknown (no length to prorate over), and daily pacing expects
`BudgetDay` only on the window's flight days (an unreported start or end is the window's edge).
The window is the read's own: `fetchAccountCampaignInsights` returns the `since`/`until` it sent,
`ListAccountCampaigns` stamps them on every row (`MetricsSince`/`MetricsUntil`, carried to
`model.AccountCampaignMetrics.MetricsWindowStart`/`End`), and `EvaluateMetaMonitor(rows)` takes no
clock — so a request crossing UTC midnight cannot pace against different days than its spend.
The monitor's Insights `impressions`, `clicks` and `spend` are decoded as `json.RawMessage`:
an ABSENT field (or an empty string) is Meta's zero-delivery zero, but an explicit `null` or a
non-string value marks that campaign `FetchFailed` — decoded into a string field, `null` read as
`""`, so with the ad-set fallback supplying a budget a null spend paced at 0% and raised a false
underspend (PR #316 review). Counters go through `rawCounter`; spend through `rawMonitorSpend`,
then `parseMonitorSpend`, which accepts only a plain
decimal string (`^[0-9]+(\.[0-9]+)?$` — what Meta sends) that parses to a finite value;
`strconv.ParseFloat` alone admits `NaN`, `Inf`, negatives, exponents (`1e2`), hex floats
(`0x1p+2`) and underscores. Anything else is a per-row parse failure and the row is `FetchFailed`,
never paced. A campaign-list row reporting BOTH a positive `daily_budget` and `lifetime_budget`
(Meta documents them as mutually exclusive) keeps neither — 0/0, pacing unknown, delivery intact,
the same verdict as the mix on ad sets — and is not sent to the ad-set fallback;
`metaExpectedSpend` refuses a row with both budgets too. **Budget edits inside the window**:
pacing applies today's budget to every day of the window, and neither read carries budget
history, so both reads also request `updated_time` and `created_time`. `budgetEditCutoff` is the
window's first day at 00:00 UTC less one day (Meta reads since/until in the account timezone, up
to ±14h), and `editedSince` is true for an `updated_time` that is absent, null or not a whole Meta
timestamp, or that is at or after the cutoff — unless `created_time` is readable and
`updated_time` is within `creationStampTolerance` (60s) of it. Meta stamps `updated_time` at
creation, so without that exception every campaign or ad set CREATED inside the window looked
edited and a campaign this service just created could never be paced; an absent or unreadable
`created_time` keeps the conservative verdict, and an `updated_time` BEFORE a readable
`created_time` is inconsistent and counts as edited — checked first, since the negative difference
would otherwise always fall inside the tolerance. The CAMPAIGN's verdict also gates the ad-set
fallback: pausing and resuming only the campaign leaves its ad sets ACTIVE with an old
`updated_time`, so without the gate the paused days were expected to spend (a false underspend);
a campaign edited in the window gets no ad-set budget. Whether a STATUS change moves a campaign's
`updated_time` is not explicitly documented — Meta's Campaign reference describes the field only
as the last time the campaign was updated — and is not verified against a live account; if it
does not, this gate cannot see a pause/resume, a known residual. The guard is the conservative
choice either way. A CBO campaign so edited keeps its budget unknown (no ad-set fallback); an
ACTIVE ad set so edited makes its campaign's ad-set total unknown. `updated_time` moves on any
edit, not only a budget change, so this errs towards unknown. Meta's ad-account `/activities` edge
(AdActivity, with budget-update event types carrying old and new values) could reconstruct the
plan per day; it is not used. The campaign-list `daily_budget`/`lifetime_budget` are decoded RAW
(`campaignBudgetField`): absent is "no budget", but an explicit `null` or a non-string value is
unreadable — the row is `FetchFailed` and never sent to the ad-set fallback, matching the ad-set
parser's fail-closed nulls. The counters already refuse
negatives through `parseMetricInt`.

`ListAccountCampaignsWithCurrency` is the same read (the logic above lives in it) plus the account's currency for the
monitor's `currency` field: the insights call also requests `account_currency`, and
`metaAccountInsights.observeCurrency` keeps it only when every row names the same
three-upper-case-letter code — the field read RAW, so `null` or a non-string costs only the
currency, and each insights page checked with `identityjson`, an untrusted page withholding the
currency (its rows are kept) — absent, malformed or disagreeing rows leave it `""` without
failing the read. No extra request for the label (the `?fields=currency` read above serves the budget conversion). An account with no insights rows in the window (no delivery yet)
has no `account_currency` to disagree with, so — unless an insights page was refused as
untrusted (`noCurrencyEvidence`) — that `accountCurrency` read stands in for it, still under the
offset check below; a failed account read fails the monitor read, so it publishes nothing.
`monitorPublishableCurrency` then publishes the code only when `currencyOffsetFor` knows its
offset (1 or 100) and it equals the `accountCurrency` read above, the currency the budgets were
converted in; it withholds (and logs) an unknown code, whose budgets are left unconverted, and a
code the two reads disagree on. That disagreement — any row's readable insights code that is
not the `accountCurrency` read, even when other rows carry it and the rows' disagreement among
themselves already withholds the label (`conflictsWith`) — also leaves the budget currency unknown for the whole read (PR #316
review): spend is reported in the insights currency, so a budget converted in the other one (a
`"1000"` daily budget read as USD 10 against JPY spend) would raise a false pacing alert. No
campaign-level budget is converted and no ad-set fallback is read, so pacing is unknown, while
delivery (spend, impressions, clicks) is kept; insights with no readable code is not a disagreement.
`ListAccountCampaigns` wraps it and drops the currency. See
[Account-Monitor Endpoints § Currency](../architecture/account-monitor-endpoints.md#currency).

See [internal/platform/meta](../../../internal/platform/meta).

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

The one error it claims beyond a dial failure is a caller that had ALREADY given up: `Client.do`
checks `ctx.Err()` at its entry and returns `errRequestContextAlreadyDone` wrapped around it, and
`ProbeNotSent` matches that marker. Meta has no token leg for the sibling clients'
`errTokenContextAlreadyDone` to guard — the access token is long-lived and travels as a header —
and `do` is the single path every Graph call takes, so its entry is where the equivalent check
belongs. Only that entry is marked. A context error out of `http.Client.Do`, or on a retry
attempt after the first, can arrive with bytes already sent, and the marker's whole value is that
it PROVES otherwise.

The classification reads the Graph envelope, not just the status: code `190` under a `400` is a
credential rejection, while a rate-limit code under the same `400` is inconclusive. **The status
gates the code, never the reverse** — the same rule the token-refusal classifiers follow. HTTP
`400` is the only status Meta uses to deliver `190`/`200`/`10` as a verdict on the credential, so
`ProbeCredentialRejected` refuses to read the code under any other status. Without that gate a
`429` or a `5xx` that happened to carry code `190` — a shed or failed request that evaluated
nothing — was a CONFIRMED credential rejection, because this predicate is consulted before the
inconclusive one; the operator was told to reauthorize a credential Meta never looked at. An
`APIError` whose envelope could not be read (`EnvelopeUnreadable`) is inconclusive whatever the
status — nothing was parsed, so nothing was learned. `APIError.Message` falls back to the raw
response body, which is why the dispatcher never echoes it.

## Campaign-ref id rule (`campaign_ref.go`, LFXV2-2665)

`ValidateCampaignID` is the id rule `resolve-meta-ads-campaign` applies before any lookup:
digits only, no leading zero (`numericIDRE` admits one; a stored Meta id never has it, so
`"0123"` could only come back as a confident "not yours"), at most 32, untrimmed. Returns
`ErrInvalidCampaignID`. It contacts nothing.

## Adoption read (`campaign_lookup.go`, LFXV2-2665)

`GetCampaign` is the read `MetaDispatcher.LookupCampaign` makes to adopt an existing campaign:
one `GET /{campaign_id}?fields=id,name,status,effective_status,account_id,objective,daily_budget,lifetime_budget,bid_strategy`
through `doRequest`, so a 429 or HTTP-400 rate-limit code is retried and an exhausted one is an
error. `ValidateCampaignID` (the campaign-ref id rule above) runs first
and returns `ErrInvalidCampaignID` with no request. Only a `status` of `DELETED` or `ARCHIVED` is
`(nil, nil)`. Graph code 100 + `error_subcode` 33 is NOT an absence, on any HTTP status: Meta
documents it as "does not exist OR cannot be loaded due to missing permissions", so it cannot prove
the campaign is missing rather than invisible to this token, and it is an error (503) like any
401/403. `ACTIVE`/`PAUSED` is a ref;
any other status, a missing name, an id echo that differs, a body `identityjson.Check` refuses or
that does not decode, and — because the node read is NOT account-scoped — a missing or malformed
`account_id` are errors. `effective_status` is reported verbatim and never judged: Meta grows that
set without notice. The ref carries `account_id` normalised to `act_<digits>`; the dispatcher, not
the client, decides the account matches the connection.

## Settings readback read (LFXV2-2665)

`GetCampaignSettings(ctx, campaignID, adSetID)` (`campaign_settings.go`) reads the campaign node
(`id,name,status,account_id` plus the campaign-only fields that make Graph refuse a non-campaign
node) and, when the row recorded one, the ad set (`id,campaign_id,daily_budget,lifetime_budget,
start_time,end_time,bid_strategy`). Both bodies pass `identityjson.Check` and a strict id echo;
the campaign must report a readable `account_id` (GET /{id} is not account-scoped, so this is
the read's provenance proof). Graph 100/33 on the campaign is an ERROR (503) on every HTTP
status, exactly as on the adoption read: Meta documents it as "does not exist, cannot be loaded
due to missing permissions, or does not support this operation", and no further read resolves
which — an account that loads says nothing about whether THIS campaign is hidden from the token
— so no account probe is sent and the read never returns `(nil, nil)`. On the ad set 100/33 only leaves `AdSet` nil (its fields read `unknown`, a claim of
nothing). An ad set whose `campaign_id` is another campaign is
`ErrAdSetNotInCampaign`; both budgets on one ad set, or a non-integer budget, is an error.
Unlike adoption, DELETED/ARCHIVED is returned with its status, not as absent.
`AccountCurrencyOffset` is the read half of `ResolveBudgetMinorUnits`: the account currency's
minor-unit offset, `known=false` for a currency outside the supported map (never a guessed 100),
and an error when the preflight fails.

**Regions, cities and the ad schedule (#550).** `GetCampaignSettingsWithTargeting` is the same read
with `,targeting,adset_schedule` added to the ad set's fields; `decodeAdSetTargeting` fills
`AdSetSettings.Targeting` (`AdSetTargetingSettings`). Graph omits empty fields, so once targeting is
read as an object an absent `geo_locations`, `regions`, `cities` or `adset_schedule` is "none"
(an empty list); a list of an unexpected shape or a non-numeric key is unknown (`GeoUnreadable`,
`ScheduleUnreadable`), and a missing or non-object targeting leaves `Targeting` nil. None of these
fails the rest of the read. The dispatcher (`meta_settings.go`) calls it only while
`META_TARGETING_READBACK_ENABLED` is `"true"` and then appends three COMPARED fields, `regions`,
`cities` and `ad_schedule`, whose recorded side comes from the row's config snapshot
(`metaConfig.targeting.regions` / `.cities`, `adSchedule`; no snapshot → absent). Both sides render
through `renderSettingsKeys` (trimmed, de-duplicated, numeric order, comma-joined; none is `""`) and
`renderAdSchedule` (`days=<d,…> HH:MM-HH:MM <TIMEZONE_TYPE>`, days sorted, blocks sorted and joined
by `; `; the recorded schedule is ADVERTISER, what the create sends). While the flag is off the read
asks for no targeting and reports its seven fields as before. Not verified live: the answer shape
of `targeting.geo_locations` and `adset_schedule` on a read.

## Ad sets (`ad_sets.go`, LFXV2-2665)

`ListCampaignAdSets(ctx, campaignID, accountID, window)` reads a campaign's ad sets
(`GET /{campaign}/adsets`, ≤10 pages of 100), the account currency (`GET /act_{id}?fields=currency`)
and their delivery (`GET /act_{id}/insights?level=adset` filtered `campaign.id EQUAL`, ≤20 pages of
500). Every page goes through `getChecked` — `identityjson.Check` on the raw bytes BEFORE decoding
— and paging follows only the opaque `after` cursor. Rows must name the campaign, canonical ids
appear once, the account currency must agree, an absent counter is 0 and an explicit `null` is
refused (`rawCounter`). A listed ad set under another account is `ErrAdSetAccountMismatch`; an
Insights row for an unlisted ad set is returned with `Listed: false`. `GetAdSetState` reads
`id,campaign_id,account_id,status` for the toggle. `UpdateAdSetStatusOnce` POSTs `{"status": …}`
through `do(..., retryThrottle=false)` — exactly one request, a throttle never repeated — and
requires `{"success":true}` from a body that passes `identityjson.Check`; `ClassifyAdSetWrite` maps its error to APPLIED / NOT_SENT / REJECTED /
UNCONFIRMED using `IsOutcomeUnconfirmed`; REJECTED is opt-in — only a parsed Graph envelope
(`APIError.EnvelopeParsed`, set by `copyEnvelope` only when `do()` decoded the error body without
a `json.Unmarshal` error AND the raw body passes `identityjson.Check`; the partially decoded
fields are still copied for throttle detection and logging) with a non-zero code, that is not `is_transient` (`APIError.IsTransient`),
not code 1/2, not a 408 and not a throttle; every other `*APIError` is UNCONFIRMED. `ValidateAdSetID` is `ValidateCampaignID`'s rule and
returns the existing `ErrInvalidAdSetID`. Tests: `ad_sets_test.go`.

## Ad review, delivery issues and rankings (`ad_review.go`, Meta brief E4/E5)

Read-only additions to reads that already exist. The ad-set listing also asks for `issues_info`
(`AdSetSummary.Issues`) and `learning_stage_info` (`AdSetSummary.Learning`, #993: `status`, and `conversions` since the last
significant edit, left nil on SUCCESS because Meta documents a constant 0 there; `last_sig_edit_ts` is not read, its
unit is undocumented; Meta sends the object only for active, non-Dynamic-Creative ad sets on eligible accounts); the ad listing under one ad set (`ListAdSetAds`, `ads.go`) also asks for
`ad_review_feedback` and `issues_info` (`AdSummary.ReviewReasons`, `Issues`), and its level=ad
Insights read for `quality_ranking`, `engagement_rate_ranking` and `conversion_rate_ranking`. The
account monitor's campaign list also asks for `effective_status` (`AccountCampaignRow.EffectiveStatus`;
`Status` stays the configured status, which reads ACTIVE for a campaign Meta will not deliver).
Review reason keys, descriptions and issue texts are Meta's free text: `cleanText` strips control
characters and bounds them (200 bytes for a key, 1000 for a text), at most 10 per ad or ad set. A
malformed `ad_review_feedback`, `issues_info`, `learning_stage_info` or ranking value is dropped, never failing the read it
rides on; a ranking or effective_status is kept only when it is an enum-shaped token.
Both reads that carry `ad_review_feedback` (`ListAdSetAds`'s listing and `ReadAdReview`) use
`getCheckedFeedback`, not `getChecked`: reason keys are map keys that Go keys exactly, so two that
differ only in letter case are two reasons. Duplicate keys are compared exactly across the body and
under the decoder's case fold everywhere outside `ad_review_feedback`, so a repeated reason key or
a row field repeated in any case still fails the read.

`ReadAdReview(ctx, accountID)` is the account monitor's optional read (dispatch
`readMetaAdReview`, behind `META_MONITOR_AD_REVIEW_ENABLED`, 5 s, skipped with less than 8 s of the
call left): `GET /act_{id}/ads?fields=id,campaign_id,account_id,effective_status,ad_review_feedback,issues_info&effective_status=["DISAPPROVED","PENDING_REVIEW","WITH_ISSUES"]`,
≤20 pages of 500, all or nothing — a row under another account, a repeated ad, a missing
effective_status or one outside the filter fails it, so a campaign absent from the answer is a
measured zero. Per campaign it counts DISAPPROVED, PENDING_REVIEW and WITH_ISSUES ads and keeps the
distinct review reason keys and issue summaries (sorted, at most 10). Tests: `ad_review_test.go`.

`ReadAccountConversions(ctx, accountID, since, until)` (`monitor_conversions.go`, #1183) is the
monitor's other optional read (dispatch `readMetaMonitorConversions`, behind
`META_MONITOR_CONVERSIONS_ENABLED`, 6 s, skipped with less than 8 s of the call left). It lists the
account's ad sets with `optimization_goal` and `promoted_object`, maps each to the Insights
`action_type` of its result (`adSetResultAction`: OFFSITE_CONVERSIONS and VALUE by custom conversion
or event, LEAD_GENERATION and QUALITY_LEAD as on-Facebook leads), then counts that action in one
campaign-level Insights read. Ad sets with a listed goal that is not a conversion (clicks, views, reach,
engagement) do not take part. Any other goal, ad sets that want different results, a result it cannot
name, or no such action in the campaign's Insights row leaves the campaign absent. A countable campaign with no Insights row
is a measured zero, so a malformed row or a page past the cap fails the whole read. Not checked
against a live account. Tests: `monitor_conversions_test.go`.

## Create-time bidding (`CampaignInput.BidCap`, LFXV2-2665)

`BidCap` zero is AUTOMATIC: `billing_event` `IMPRESSIONS` with `LOWEST_COST_WITHOUT_CAP` and no
`bid_amount`, `COST_CAP` when `CostCap` is set, or `LOWEST_COST_WITH_MIN_ROAS` when `MinROAS` is (see Cost cap and Value bidding below). A positive `BidCap` is MANUAL: the ad set is
created as a link-click bid cap — `bid_strategy` `LOWEST_COST_WITH_BID_CAP`, `billing_event`
`LINK_CLICKS`, `bid_amount` in minor units — the one shape `AdSetBid.CPCBidCap` (and so the bid
lever) reads as a max CPC. Both checks run before the first mutating call: the objective must
optimize for `LINK_CLICKS` (`ManualBidSupported`: traffic, or leads, which runs as traffic), and
`CreateBidMinorUnits` encodes the amount at the account currency's offset with the same exact
encoder as the lever's `bidToMinorUnits` (`minorUnitsExact`, PR #316), REFUSING an amount that is
not a whole minor unit (`ErrBidAmountInvalid`).
Without a campaign budget (`is_adset_budget_sharing_enabled: false`, budget on the ad set) the strategy lives on
the ad set, not the campaign; see Campaign budget below for the other case.

`CampaignResult.BidApplied` is true only when the run created the ad set; a reused ad set (reachable
only with `ReconcileByName`) adds a "bid NOT applied to reused ad set" step. A daily budget under
`BidCapDailyBudgetMultiple` (5) × the bid is refused before any mutation — the Ad Set reference's
`LOWEST_COST_WITH_BID_CAP` minimum, "Clicks/Actions: 5x the bid_amount".

Both bid encoders (`CreateBidMinorUnits`, `bidToMinorUnits`) refuse a product past
`MaxExactMinorUnits` ("too large to represent exactly") before any conversion, as
`budgetToMinorUnits` does. The create path still refuses a bid whose 5× required daily budget
cannot be represented (`bidCapMinor > MaxInt64/5`) before forming the product; under the exact
bound no encoded bid reaches it, so it is a backstop against a later change to that bound
(PR #332 review).

## Special ad category (`special_ad_category.go`, #1029)

`CampaignInput.SpecialAdCategories` and `SpecialAdCategoryCountries` are sent as the campaign's
`special_ad_categories` and `special_ad_category_country`. Without a category the body is unchanged:
an empty `special_ad_categories` and no country. `NormalizeSpecialAdCategories` accepts `HOUSING`,
`EMPLOYMENT` and `FINANCIAL_PRODUCTS_SERVICES`; `CREDIT` is refused with its replacement named, and
`ISSUES_ELECTIONS_POLITICS` because it also needs Page and user authorization and an
`authorization_category` on every creative.

Meta judges a category's targeting at the ad set POST, after the campaign exists, so
`CheckSpecialAdCategoryTargeting` applies its rules before any request: default ages only, no single
gender, no interests (Meta allows only an approved list, which this service does not read), behaviors
or work positions, and no cities without a `CityRadius` of at least 15 miles or 25 kilometers.
Advantage+ audience is refused as untested. `checkCustomAudiences` refuses a `LOOKALIKE` audience, included
or excluded. `checkAudiencesForSpecialAdCategory` then asks Meta about each named audience
(`is_eligible_for_sac_campaigns`, with the ad account, categories and countries), because some customer
lists may not be used in a category: false is a refusal, and an answer without true or false stops the
create. Meta documents the inputs but not the answer's shape; it is read as a boolean, unverified live. The rules apply in every country, which is stricter than Meta outside the US, Canada and
Europe. Omitted countries become the targeted ones, a region's or city's country included; supplied ones must
cover them.

A campaign reused by name must already hold the same categories and countries
(`checkReusedSpecialAdCategories`). `update-campaign-targeting` applies the same rules to a campaign
Meta lists in a category, and refuses a location change, since the declared countries may not cover the
new ones; naming the locations the ad set already targets is not a change, and a targeting it already has
is recorded without a write. `SpecialAdCategoryOf` reads the category and its countries from Meta on every such update, never from the config
snapshot, which `update-campaign` can replace; it also covers one set in Ads Manager. `NONE` and
`ISSUES_ELECTIONS_POLITICS` restrict no targeting here, and a failed read stops the update.

## Account spending limit (`spending_limit.go`, #1036)

`Client.GetSpendingLimit` backs `GET /projects/{project_id}/meta-ads/spending-limit`: one
`GET /act_<id>?fields=id,currency,spend_cap,amount_spent`, converted from minor units with
`currencyOffsetFor`. `spend_cap` absent or `0` is no limit. An answer for another account, a missing or
fractional amount, or a currency outside the map is an error. This service never writes the limit: the
ad account is shared by every foundation.

## Audience estimate (`audience_estimate.go`, `ad_set_targeting.go`, #1128)

`Client.EstimateAudience` backs `POST /projects/{project_id}/meta-ads/audience-estimate`: the create's
validation reads, then one `GET /act_<id>/delivery_estimate` with `targeting_spec`, `optimization_goal`,
`promoted_object` and `fields=estimate_mau_lower_bound,estimate_mau_upper_bound,estimate_ready`.
`CreateCampaign` and the estimate share `resolveGeoCountries`, `checkTargetingReads` and
`adSetTargeting`, moved out of `CreateCampaign` unchanged. `PrepareAudienceEstimate` repeats only the
create's choice of goal and promoted object; `TestEstimateAudience_AsksForWhatTheCreateSends` runs both
and compares the reads, the targeting, the goal and the promoted object.

`decodeAudienceEstimate` gives a size only for a ready estimate with two ordered, non-negative bounds.
`estimate_ready` false is `not_ready`. Both bounds `-1`, or both `0`, is `unavailable`. A missing
`estimate_ready` or bound, a negative or inverted range, or any count of rows but one is an error. The EU
DSA disclosures are not asked for. The message of a failed estimate
request never carries the query string (`scrubAudienceEstimateError`), because the query is the whole
targeting.

Not `/reachestimate`: its page requires `countries`, which a create may leave out, and it takes no
optimization goal. Not verified live: the field names (documented on the ad set's own estimate and in
Meta's SDK, not on the ad account edge's page), what `-1` and `0` mean on this edge, and how long a
targeting Meta takes in a GET.

## Advantage+ placements (`automatic_placements.go`, #1037)

`Placement.Automatic` (the dispatcher sets it from `metaConfig.advantagePlacements`) makes
`buildPlacementTargeting` send no `publisher_platforms` or positions: Meta then considers all of its
default ones. `CheckAutomaticPlacements` refuses it beside a chosen placement, on or off. It counts as
Instagram (`UsesInstagram`), so `instagramUserId` is still sent.

## More manual placements (`more_placements.go`, #1145)

`MorePlacements` is embedded in `Placement`, so its 14 fields are keys of `metaConfig.placements` too: the
other Facebook and Instagram positions, and `ThreadsFeed`. All are off by default, behind
`META_MORE_PLACEMENTS_ENABLED`, which also refuses one set to `false`. Their positions follow today's, in
`list`'s order. The rules are those of Meta's Placement Targeting page, checked before a job exists and
again by the client:

- `CheckPlacements` (flag or not): Audience Network cannot be the only placement. Marketplace, search,
  in-stream, profile feed and notification need `FacebookFeed`; `ThreadsFeed` needs `InstagramFeed`.
- `CheckPlacementObjective`: no right column on awareness, engagement or a lead form, no in-stream on
  conversions. The audience estimate applies it too.
- `CheckPlacementVideo`: the right column cannot be a video ad's only placement. Adding a video ad to such
  a campaign (`AddMetaAd`) is refused the same way, on the ad set's placements as Meta reports them now.

Left to Meta, since the page does not call them invalid: a carousel on Instagram explore, profile or Reels
placements (the page names only `stream`, `story` and `ig_search` for carousels), an image ad in in-stream or
on Reels overlay, website leads in the right column or in-stream, the right column with mobile only, and a carousel with a
video card whose only placement is the right column (`CheckPlacementVideo` passes the `carousel` format).
The page also says `publisher_platforms` must include `facebook`, against its own Instagram-only examples;
nothing is refused for that. A boosted post's own format is not known here. Threads ads send only
`instagram_user_id`; the page names no Threads account. Not verified live.

## Cost cap (`cost_cap.go`, #1038)

`CampaignInput.CostCap` (whole account-currency units) creates the ad set with `bid_strategy:
COST_CAP` and `bid_amount` in minor units, still billed on `IMPRESSIONS`. Meta aims for that
AVERAGE cost per result; it is not a maximum bid, so `CPCBidCap` is false and the bid lever refuses
the ad set, and the campaign row records `automatic`. `CheckCostCap` refuses, before any request, an
amount not above zero, over 1,000,000 or not below the budget, and one beside a manual bid, an ad
schedule (Meta requires standard pacing; a schedule sends `day_parting`) or the awareness objective
(reach is not on Meta's list of compatible objectives). `costCapMinorUnits` refuses one finer than
the currency's minor unit after the account read and before the first write. Meta does not document
which optimization goals are compatible, nor a budget minimum, so a paused live create must confirm
each objective before the flag is turned on.

## Value bidding (`value_bidding.go`, #1187)

`optimizationGoal` `VALUE` on the conversions objective aims for the highest total purchase value.
`CheckValueGoal` allows it only for a pixel's `PURCHASE` event: not with a custom conversion or another
event. `CampaignInput.MinROAS`, a ratio, adds a floor: `bid_strategy: LOWEST_COST_WITH_MIN_ROAS` and
`bid_constraints: {"roas_average_floor": ratio × 10000}`, with no `bid_amount`. `CheckMinROAS` refuses,
before any request, one without `VALUE`, outside 0.01 to 1000, or finer than 0.0001. `VALUE` refuses a cost
cap, which Meta's pages do not pair with it; a manual bid is refused on conversions already, and dynamic
creative takes only `OFFSITE_CONVERSIONS`. The dispatcher gates both behind `META_VALUE_BIDDING_ENABLED`
(default off) alone. `CPCBidCap` is false for such an ad set, so the bid lever refuses it.

Left to Meta: an ad schedule beside the floor, which its pages do not mention, and the ad account's access
to value optimization, whose field they do not name. The audience estimate asks for the `VALUE` goal and
does not read `minRoas`. Not verified live.

## Spend cap and brand safety (`brand_safety.go`, #835)

`CampaignInput.SpendCap` (whole account-currency units, like `Budget`) is sent as the CAMPAIGN's
`spend_cap` in minor units, encoded by `budgetToMinorUnits` with the create's own offset (never
rounded). Meta documents it as a campaign create parameter with a minimum of 100 USD "or approximate
local equivalent"; the ad set create has no `spend_cap`. `CheckSpendCap` refuses a cap that is not
positive before any request; `spendCapMinorUnits` refuses one under 10000 cents on a USD account,
or finer than the minor unit, or at or above 922337203685478 (Meta's "remove the spend cap"
value), after the account read and before the first write. Other currencies'
minimum is left to Meta, at the campaign POST, which is the first write, so its refusal orphans
nothing. A campaign reused by name keeps its own cap: `checkReusedSpendCap` reads its `spend_cap` before
the first write and refuses the create unless it is exactly the requested cap (PR #848 review).

`CampaignInput.BrandSafety` adds `brand_safety_content_filter_levels` and
`excluded_publisher_list_ids` to the ad set's `targeting` (Placement Targeting reference).
`NormalizeBrandSafety` upper-cases and de-duplicates the levels (FACEBOOK_, AN_, FEED_ ×
RELAXED, STANDARD, STRICT; one per tier) and the numeric list ids (at most 200, the most a business
can own), before any request. `checkPublisherBlockLists` then lists the account's block lists once,
after the account read and before the first write, and refuses an id not among them, so a deleted
or foreign id cannot orphan a campaign at the ad set POST (the `checkCustomAudiences` pattern).
`Client.ListPublisherBlockLists` backs
`GET /projects/{project_id}/meta-ads/publisher-block-lists`: `GET /act_<id>/publisher_block_lists?
fields=id,name&limit=100`, all or nothing, at most 5 pages (`ErrPublisherBlockListTooLarge`).
Both create fields and the read are behind default-off flags in the dispatcher and service. Not
verified live: the payloads and the edge's field set.

## Pixel listing (`pixels.go`, #834)

`Client.ListPixels` backs `GET /projects/{project_id}/meta-ads/pixels` (`list-meta-pixels`), the
picker for `metaConfig.pixelId`: `GET /act_<id>/adspixels?fields=id,name,last_fired_time&limit=100`
(the Ad Account `adspixels` edge; AdsPixel `id`, `name`, and `last_fired_time`, a datetime), all or
nothing, following the opaque `after` cursor for at most 5 pages and failing with
`ErrPixelListTooLarge` past that. Each page passes `identityjson`; each row must carry a numeric id
and appear once, and a `last_fired_time` must parse as one of `metaTimestampLayouts` (it is returned
in UTC; absent when Meta sent none). Unlike the custom-audience walk it does not check a per-row
account, because the edge also lists pixels a business shares to the account. `MetaDispatcher`
resolves with `creds.resolve`, so every id is a pixel of the account a create runs on. The service
sorts by name, then id. The route is on the gateway's `marketing-ops-api` rule
(`global_marketing_ops`), because the LF Meta ad account is shared by every foundation. No flag. Not
verified live: the edge's default population (owned vs shared pixels).

## Instagram account listing (`instagram_accounts.go`, #1130)

`Client.ListInstagramAccounts` backs `GET /projects/{project_id}/meta-ads/instagram-accounts`
(`list-meta-instagram-accounts`), the picker for `metaConfig.instagramUserId`:
`GET /act_<id>/instagram_accounts?fields=id,username&limit=100`, walked like the pixel listing above
(all or nothing, at most 5 pages, `ErrInstagramAccountListTooLarge` past that). Each row must carry a
numeric id and appear once; a missing username is empty. `MetaDispatcher` resolves with `creds.resolve`, so the ad
account is the one a create runs on; the service sorts by username, then id. The route is on the
gateway's `marketing-ops-api` rule (`global_marketing_ops`), because the LF Meta ad account is shared
by every foundation. No flag.

Why this edge: Meta's v25.0 reference says `/{ad-account-id}/instagram_accounts` returns IGUser nodes,
and its Business Manager guide uses it "to check all the Instagram accounts associated with an ad
account" and calls the `id` "required for creating ads". The Page's `instagram_accounts` edge needs a
Page access token, and a connection has no separate field for one. Not verified live: that a creative accepts every
listed id as `instagram_user_id`, and whether an account connected only to the Page is listed.

## Custom conversion listing (`custom_conversions.go`, #1138)

`Client.ListCustomConversions` backs `GET /projects/{project_id}/meta-ads/custom-conversions`
(`list-meta-custom-conversions`): `GET /act_<id>/customconversions` with
`fields=id,name,custom_event_type,pixel{id},last_fired_time,is_archived,is_unavailable&limit=100`, walked
like the pixel listing above (all or nothing, at most 5 pages, `ErrCustomConversionListTooLarge` past
that). Meta documents at most 100 custom conversions per ad account but not whether archived ones count,
so the bound stays at the pixel walk's 500.

Each row must carry a numeric id and appear once; a pixel must carry a numeric id and a
`last_fired_time` must parse. What Meta leaves out stays absent: no pixel, no last fire, and an omitted
`is_archived` or `is_unavailable`, which is unknown, not false. A `custom_event_type` this service does
not know is returned as it is; one that does not match `statusTokenRE` is absent and does not fail the
read. Archived and unavailable rows are listed with their state.

`MetaDispatcher` resolves with `creds.resolve`, so the ad account is the one a create runs on; the
service sorts by name, then id. The route is on the gateway's `marketing-ops-api` rule
(`global_marketing_ops`), because the LF Meta ad account is shared by every foundation. No flag. The edge
and its fields come from Meta's reference and are not verified live.

## Page listing (`promote_pages.go`, #1148)

`Client.ListPromotePages` backs `GET /projects/{project_id}/meta-ads/pages` (`list-meta-pages`), the
Pages the ad account can advertise with: `GET /act_<id>/promote_pages?fields=id,name,is_published&limit=100`,
walked like the pixel listing above (all or nothing, at most 5 pages and 500 rows,
`ErrPromotePageListTooLarge` past that). Each row must carry a numeric id and appear once; a missing
name is empty, and a missing `is_published` stays unknown rather than false. An unpublished Page is
listed with its state. A Page node also has an `access_token` field: it is never requested, decoded,
logged or returned, and a test pins the exact field list.

`MetaDispatcher` resolves with `creds.resolve`, so the ad account is the one a create runs on, and
returns the connection's trimmed `page_id` beside the rows; the row with that id is `connected`. No
connected row means Meta did not list the connection's Page, and a connection without a `page_id` is
not an error here. The service sorts by name, then id. The route is on the gateway's
`marketing-ops-api` rule (`global_marketing_ops`), because the LF Meta ad account is shared by every
foundation. No flag.

Taken from Meta's reference (`ad-account/promote_pages` and the Page node) and not verified live. The
edge's reference documents no parameters, page size or limit, and does not say whether unpublished
Pages are included. It names the permissions `pages_show_list` and `pages_manage_ads`; whether the
connection's token holds them is not checked.

## Custom audience listing (`custom_audiences.go`, #550)

`Client.ListCustomAudiences` backs `GET /projects/{project_id}/meta-ads/custom-audiences`
(`list-meta-custom-audiences`), the picker for `metaConfig.targeting.customAudiences` and
`excludedCustomAudiences`: `GET /act_<id>/customaudiences?fields=id,name,subtype,description,
approximate_count_lower_bound,approximate_count_upper_bound,account_id&limit=100`, all or nothing. It
follows the opaque `after` cursor (never the token-bearing `paging.next` URL) for at most 20 pages
and fails with `ErrCustomAudienceListTooLarge` past that rather than truncating. Each page passes
`identityjson` on its raw bytes (`getChecked`), and each row must carry a numeric id, an audience
`subtype` token and the requested account (`canonicalAccountID`), and appear once. A missing `data`
field, a next page without a cursor or a repeated cursor fails the read. `MetaDispatcher` resolves
with the create's credential resolution (`creds.resolve`), so every id is on the account a create
reads its audiences from. The service filters by `q`, sorts by name and caps at 500 with
`truncated`. The route is on the gateway's `marketing-ops-api` rule (`global_marketing_ops`),
because the LF Meta ad account is shared by every foundation. Not verified live: the edge's field
names and default population.

## Call-to-action and conversion event (`creative_options.go`, #550)

`CampaignInput.CallToAction` sets every variant creative's `link_data.call_to_action.type`
(`NormalizeCallToAction`: LEARN_MORE when empty — the only value before #550 — else one of SIGN_UP,
BUY_TICKETS, APPLY_NOW, BOOK_NOW, SUBSCRIBE, DOWNLOAD, WATCH_MORE, CONTACT_US and, since #832,
GET_OFFER, GET_DETAILS, FIND_OUT_MORE: values of the Graph v25.0
`AdCreativeLinkDataCallToAction.Type` enum that send the click to the ad's link; REGISTER_NOW and
INTERESTED are not values, and EVENT_RSVP is left out as a Facebook Events button). `CampaignInput.ConversionEvent` replaces the promoted object's fixed `custom_event_type`
PURCHASE for the conversions objective (`NormalizeConversionEvent`: COMPLETE_REGISTRATION, LEAD,
SUBMIT_APPLICATION, SUBSCRIBE or PURCHASE). On leads it makes a website leads campaign (below), and it is refused on any other objective, where no pixel is
promoted and it would be silently ignored. Both are checked with the other deterministic inputs
before any request; refusals wrap `domain.ErrCreateConfigInvalid` (400) and are
`domain.PreflightRefusal`s. The dispatcher gates each behind its own default-off flag
(`META_CALL_TO_ACTION_ENABLED`, `META_CONVERSION_EVENT_ENABLED`) in `PreflightCreate` and `Dispatch`,
and type-checks both with the publish-identity strings (`checkMetaStringFieldShape`) so a wrong type is
a 400 rather than absent. `CampaignResult.ConversionEvent` records the event on the ad set THIS run created (empty when it
was reused by name, as `BidApplied` is), which is what a conversions read must filter on. Not live-verified: whether every listed button is accepted with every
objective; the three #832 buttons in particular wait on one paused create per objective.

## Advantage+ creative and multi-advertiser ads (`advantage_creative.go`, #831)

`CampaignInput.CreativeEnrollment` is OPT_OUT, OPT_IN or empty (`NormalizeCreativeEnrollment`,
refused otherwise before any request). Non-empty, every creative — single image, video and
carousel — carries `degrees_of_freedom_spec.creative_features_spec.<feature>.enroll_status` for
adapt_to_placement, enhance_cta and text_optimizations, plus image_animation and image_touchups on an
image creative or video_auto_crop and video_filtering on a video one (a carousel gets those of the media
its cards carry, both when mixed, #1144), and
`contextual_multi_ads: {"enroll_status": "OPT_OUT"}` whatever the status. Since v22 the
standard_enhancements bundle is deprecated, so each feature is set on its own; without
contextual_multi_ads Meta opts the creative in to multi-advertiser ads. Empty sends neither, so the
ad account's defaults apply (the payload before #831). Both are create-time only: whether an existing
creative can be changed is not documented. The dispatcher sets it from `metaConfig.advantageCreative`
(true → OPT_IN, false or absent → OPT_OUT) only while `META_ADVANTAGE_CREATIVE_ENABLED` is "true";
off, it is empty and advantageCreative true is a 400, and a non-boolean advantageCreative is a 400
either way (`checkMetaBoolFieldShape`). Not live-verified: the feature keys per creative type.

## Delivery options (`delivery_options.go`, #550)

`CampaignInput.OptimizationGoal` (`metaConfig.optimizationGoal`, gap 11) replaces the traffic
objective's fixed `optimization_goal` LINK_CLICKS (`NormalizeOptimizationGoal`,
`optimization_goals.go`: LINK_CLICKS or LANDING_PAGE_VIEWS, case-insensitive; empty keeps the
objective's own goal). Without an Instant Form, leads takes no choice: it keeps LINK_CLICKS on its
website-traffic mapping and OFFSITE_CONVERSIONS on a website leads campaign. #1159 adds goals, below. A manual bid is a link-click bid cap, so
`CreateCampaign`'s bid check now reads the EFFECTIVE goal: a bid with LANDING_PAGE_VIEWS is refused
after the account read and before any write, and the dispatcher's `metaBidPlan` refuses the pair
synchronously. The bid lever already reads the live ad set's goal (`AdSetBid.CPCBidCap`), so a
landing-page-views ad set is simply not bid-editable. Refusals wrap `domain.ErrCreateConfigInvalid`
and are `domain.PreflightRefusal`s; the dispatcher gates the field behind
`META_OPTIMIZATION_GOAL_ENABLED` (default off) in `PreflightCreate` and `Dispatch`, and type-checks
it with the other `metaStringConfigKeys`. Not live-verified: the OUTCOME_TRAFFIC +
LANDING_PAGE_VIEWS + billing_event IMPRESSIONS ad set.

**More goals (#1159, `optimization_goals.go`).** From Meta's objective mapping table: REACH and IMPRESSIONS on
traffic; REACH, IMPRESSIONS, AD_RECALL_LIFT and THRUPLAY on awareness; LEAD_GENERATION and QUALITY_LEAD on leads
with an Instant Form. All are billed on IMPRESSIONS. On awareness, every goal but REACH sends `promoted_object`
`{"page_id"}`, as the table asks (`goalPromotedObject`); REACH keeps the body it always had, without one.
`CheckGoalDelivery` refuses a frequency cap with IMPRESSIONS or AD_RECALL_LIFT (Meta takes it with REACH and
THRUPLAY only) and a cost cap with REACH or IMPRESSIONS. `CheckGoalCreatives` refuses THRUPLAY unless every ad is
a single video, and AD_RECALL_LIFT with images and videos mixed. `CampaignResult.OptimizationGoal` records the
chosen goal when the run created the ad set, and `AddMetaAd` applies the same rule to a new ad from that result
(the goal and each ad's `VideoID`), never from the config snapshot, which update-campaign can replace. The audience estimate sends the chosen goal and promoted object. The
dispatcher gates these goals behind `META_MORE_OPTIMIZATION_GOALS_ENABLED` (default off) alone
(`IsTrafficClickGoal` tells the two sets apart), and with them the conversions objective's own OFFSITE_CONVERSIONS,
which changes nothing sent. VALUE has a third flag (`IsValueGoal`, see Value bidding). Left out: EVENT_RESPONSES, PAGE_LIKES, and THRUPLAY on
engagement, whose destination type is in limited beta. Not verified live.

`CampaignInput.FrequencyCap` (`metaConfig.frequencyCap`, gap 18: `maxImpressions` per person every
`intervalDays`) is sent as the ad set's `frequency_control_specs`
(`[{"event":"IMPRESSIONS","interval_days":…,"max_frequency":…}]`). Meta takes it only on a REACH (or
THRUPLAY) ad set, so `NormalizeFrequencyCap` refuses it on every objective but awareness, and each
field outside 1–90 (Meta's documented range; a missing field reads as 0 and is refused). The
dispatcher gates it behind `META_FREQUENCY_CAP_ENABLED` (default off). `PreflightCreate` decodes the
object on its own (`decodeMetaFrequencyCap`, sharing `decodeMetaConfigObject` with
`decodeMetaTargeting`) so a wrong-typed cap is a 400, and checks that decode rather than the
best-effort one, which can leave a partly filled cap behind a type error. Not live-verified: the
payload and the 1–90 bounds.

`CampaignInput.AttributionSetting` (`metaConfig.attributionSetting`, #964: `clickThroughDays`,
`viewThroughDays`, `engagedViewDays`) is sent as the ad set's `attribution_spec` (`CLICK_THROUGH`,
then `VIEW_THROUGH` and `ENGAGED_VIDEO_VIEW` when set). `NormalizeAttributionSetting`
(`attribution.go`) refuses it on every objective but conversions (a website leads campaign included:
which windows Meta takes for OUTCOME_LEADS was not found), a click-through window other than 1 or 7 days, a view-through or engaged-view
window other than 0 or 1, and engaged-view without view-through. A reused ad set keeps its own
window, with a warning step. The dispatcher gates it behind `META_ATTRIBUTION_SETTING_ENABLED`
(default off) and `PreflightCreate` decodes it on its own (`decodeMetaAttributionSetting`). Not
live-verified: the payload.

`CampaignInput.AdSchedule` (`metaConfig.adSchedule`, gap 16: `days` 0–6 plus `startMinute` /
`endMinute`) is sent as the ad set's `adset_schedule`
(`[{"start_minute","end_minute","days","timezone_type":"ADVERTISER"}]`) with `pacing_type:
["day_parting"]`, so the hours are the ad account's time zone, as Ads Manager shows them.
`NormalizeAdSchedule` refuses it on a daily budget (Meta schedules only lifetime budgets), without
days, with a day outside 0–6, and unless the minutes are whole hours with 0 ≤ start < end ≤ 1440;
it de-duplicates and sorts the days. The dispatcher gates it behind `META_AD_SCHEDULE_ENABLED`
(default off) and decodes it on its own in `PreflightCreate` (`decodeMetaAdSchedule`). The budget
lever writes only the budget kind an ad set already reports, so it cannot move a scheduled ad set to
a daily budget. Not verified live: the payload and the whole-hour rule. The settings readback
reports the schedule as `ad_schedule` while `META_TARGETING_READBACK_ENABLED` is on (see the
settings readback section).

`CampaignInput.LeadFormID` (`metaConfig.leadFormId`, gap 8, `lead_forms.go`) names an existing
Instant Form of the connection's Page; the owner decided (2026-11-14) that LFX never creates a form
or accepts the Page's lead terms. On 2026-12-24 the owner changed the first half: LFX may create a form,
but only through the separate call of #1149 (Instant Form create, below), which is off by default. A
campaign create still never does, and LFX still never accepts the terms. `NormalizeLeadForm` refuses it on any objective but leads and when
it is not a numeric string of at most 20 digits; with it `CreateCampaign` swaps in
`leadFormObjectiveParams` (OUTCOME_LEADS, LEAD_GENERATION, a `page_id` promoted object), adds
`destination_type: ON_AD` to the ad set, and `withLeadForm` replaces every creative's
`call_to_action.value` with `{"lead_gen_form_id": …}` (the link stays the UTM registration URL).
On a video the value also holds the link `http://fb.me/`, and `withCarouselLeadForm` puts the form on a
carousel's button and on every card's (#1166); `CheckCarouselLeadForm` refuses a video card or a card's own
link beside a form. The dispatcher gates both behind `META_LEAD_FORM_MEDIA_ENABLED`.
`CheckLeadFormCallToAction` limits the button to LEARN_MORE, SIGN_UP, APPLY_NOW, SUBSCRIBE and
DOWNLOAD. The effective goal is LEAD_GENERATION, so the existing bid check refuses a manual
link-click cap after the account read, and `metaBidPlan` refuses it synchronously. After the
account preflight, before any write, `checkLeadForm` reads `GET /{form}?fields=id,page,status`: a
form of another Page or not ACTIVE is a refusal; a failed read or an answer that does not name the
form and its Page is an error. Without a form, leads reads nothing and keeps the interim traffic
mapping, unless a conversion event or a custom conversion is named (next). The dispatcher gates it behind `META_LEAD_FORMS_ENABLED` (default off) in
`PreflightCreate` and `Dispatch` and type-checks it with the `metaStringConfigKeys`;
`service.MetaMarketingOpsInputs` puts any value but null or `""` behind `global_marketing_ops`,
because for a project without its own connection the Page is the shared LF Page that holds every
foundation's forms (the same reason the form list is gated). Not verified
live: whether the connection's token may read the form node (it may need `pages_manage_ads` or
`leads_retrieval`), the lead-ad CTA subset, the ON_AD ad set payload, and lead ads on the Audience
Network placement.

**Phone call ads (#1226, `call_ads.go`, `calling_codes.go`).** `CallPhoneNumber` on the leads objective makes ads
whose button calls that number. `CreateCampaign` and `PrepareAudienceEstimate` swap in `callObjectiveParams`
(OUTCOME_LEADS, QUALITY_CALL) and a `page_id` promoted object, and target mobile devices; the create also sends
`destination_type: PHONE_CALL`, and `withCallButton` sets each creative's button to `CALL_NOW` with
`{"link": "tel:+…"}`. An image ad's own link stays the tracked registration URL; UTM parameters do not measure
calls. `NormalizeCallAd` refuses, before any request, a number not in E.164 form, another objective, a carousel,
boost, dynamic creative, several ad sets, Stories image, form, conversion, chosen goal or button, a bid cap,
desktop devices, and any placement Meta does not list for these ads. `callPlacementTargeting` drops two
positions the Stories and Reels switches add that Meta does not list: Facebook Stories and Instagram Reels.
The ad set must target exactly one country, and `callCountries` must find the number's calling code in it
(`CheckCallTargets` for whole countries, before any request; `checkCallCountry` again once Meta has named a
region's or city's country, before the first write). Countries that share a code, such as the United States and
Canada, cannot be told apart. The number is recorded in `CampaignResult.CallPhoneNumber`: a new ad on the
campaign calls the same number, and `update-campaign-targeting` refuses to change its locations. The dispatcher
gates it behind `META_CALL_ADS_ENABLED` (default off). Not verified live: Meta's ad set reference leaves
`PHONE_CALL` out of its `destination_type` list, and its Call Ads page lists `bid_amount` as required, which
automatic bidding does not send.

**Ads that open a chat (#1228, `message_ads.go`).** `MessageApp` (`messenger` or `instagram`) on the engagement
objective makes ads whose button opens a chat with the Page or with `InstagramUserID`. `CreateCampaign` and
`PrepareAudienceEstimate` swap in `messageObjectiveParams`: OUTCOME_ENGAGEMENT and CONVERSATIONS, or LINK_CLICKS
through `OptimizationGoal`, with a `page_id` promoted object; the create also sends `destination_type` MESSENGER or
INSTAGRAM_DIRECT. `withMessageButton` sets the button (`MESSAGE_PAGE` or `INSTAGRAM_MESSAGE`) and what it opens. A
Messenger image ad keeps the tracked registration URL as its link; an Instagram one carries no link, as in Meta's
guide, so `CheckMessageCreatives` asks for an image or video in every variant, and for the Instagram account.
`NormalizeMessageAd` refuses, before any request, another objective, app, format or button, a dynamic creative, and
Instagram without a placement there. The app is recorded in `CampaignResult.MessageApp`, and a new ad on the campaign
opens the same one. No greeting is sent, so Meta shows its default. The dispatcher gates it, its goals included,
behind `META_MESSAGE_ADS_ENABLED` (default off). Not verified live: either ad, whether `instagram_user_id` is taken
where Meta's guide writes `instagram_actor_id`, and whether Meta still limits CONVERSATIONS in Europe and Japan.

**Website leads (#1134, `website_leads.go`).** `ConversionEvent` on the leads objective makes a website
leads campaign (`IsWebsiteLeads`). `CreateCampaign` and `PrepareAudienceEstimate` swap in
`websiteLeadObjectiveParams` (OUTCOME_LEADS, OFFSITE_CONVERSIONS) and a promoted object of the pixel and
the event; the create also sends `destination_type: WEBSITE`. The creatives, billing on impressions,
the names and the `Leads` label are the traffic mapping's. The events are LEAD, COMPLETE_REGISTRATION,
SUBMIT_APPLICATION and SUBSCRIBE. `CheckWebsiteLeads` refuses the event with a lead form, or without a
usable `PixelID`, before any request. A cost cap is allowed; a manual link-click bid, an
`OptimizationGoal` and an `AttributionSetting` are refused. The event is recorded in
`CampaignResult.ConversionEvent`, so the conversions metrics read counts it. The dispatcher gates it
behind `META_WEBSITE_LEADS_ENABLED` (default off) and not `META_CONVERSION_EVENT_ENABLED`, and
`service.MetaMarketingOpsInputs` puts its `pixelId` behind `global_marketing_ops` (the shared account
lists every foundation's pixels); the conversions objective's `pixelId` is gated the same way only while
`META_CONVERSIONS_PIXEL_ROLE_ENABLED` is `"true"` (#1171, default off). Without an
event every leads request is as before. Not verified live: the ad set payload, and which events Meta
takes for OUTCOME_LEADS (its developer pages do not list them).

**Custom conversion (#1139, `custom_conversion.go`).** `CustomConversionID`
(`metaConfig.customConversionId`) makes a conversions or leads ad set optimize for a custom conversion
instead of a pixel's event: OFFSITE_CONVERSIONS billed on impressions, with
`promoted_object: {"custom_conversion_id"}` alone, so the conversions objective's pixel is not required.
On leads it is a website leads campaign (`IsWebsiteLeads`) in every other respect.
`NormalizeCustomConversion` refuses, before any request, another objective, a malformed id, and one
beside `PixelID`, `ConversionEvent`, `LeadFormID` or a manual bid; `CheckBoost` refuses it on a boost. A
cost cap is allowed, and an `AttributionSetting` on conversions only. `CampaignResult.CustomConversionID`
records the id under `ConversionEvent`'s rule (only when this run created the ad set), and
`ConversionEvent` is then empty. The dispatcher gates the field behind `META_CUSTOM_CONVERSION_ENABLED`
(default off) alone, and `service.MetaMarketingOpsInputs` puts any value but null or `""` behind
`global_marketing_ops` on every objective.

Meta's reference lists `custom_conversion_id` but does not say what must accompany it. Third parties
report that the id alone works for OUTCOME_SALES and OUTCOME_LEADS, and that Meta refuses it beside a
pixel and an event (the sources are in `custom_conversion.go`). Meta's docs do not confirm this and it is
not verified live. An ad set is also reported to read back with `pixel_id` and `custom_event_type` OTHER
added, so a read-back must not be compared with the exact shape sent; nothing here reads one back.

**Per-ad status (gap 14, `ad_status.go`).** `GetAdState` reads
`GET /{ad}?fields=id,adset_id,campaign_id,account_id,status` (id echoed, every field present and
canonical) and `UpdateAdStatusOnce` sends one unretried `POST /{ad} {status}`, sharing
`updateStatusOnce` (the raw-byte success check) with `UpdateAdSetStatusOnce`. `ValidateAdID` is the
campaign-id rule. `ActivateCampaignHolding(campaign, adSet, holdAdSet, heldAdIDs)` is the ACTIVATE
cascade that skips each held ad's POST (and the ad set's when held); `updateCampaignTree` /
`updateAdSetAndAds` carry the held set, which PAUSE never uses.

**Ad preview (`ad_preview.go`, #1132).** `GetAdPreview` reads `GET /{ad}/previews?ad_format=…` for one of
`adPreviewFormats`, needs exactly one row, and returns only the checked `src` and size of its one iframe
(`parseAdPreview`, `ErrAdPreviewUnusable`). No error carries the address. `PreviewDraftAd`
(`ad_draft_preview.go`, #1185) previews an ad that does not exist: it uploads the image, sends the create's
creative to `/generatepreviews` and strips the request's address from errors (`withoutDraft`). See
[Meta Ad Preview](../architecture/meta-ad-preview.md).

## Video ads (`video.go`, #550 gap 9)

`AdVariant.VideoAssetID` (config) with `VideoBytes`/`VideoMIME` (`json:"-"`, set by the dispatcher)
makes a variant a video ad. `ValidateVideoVariant` refuses an `imageUrl` alongside, an unresolved
video or thumbnail asset and a non-MP4 before any request. After the ad set exists, `prepareVideos` uploads each distinct video
once to `/act_<id>/advideos` (`uploadVideo`: one attempt, multipart `source` framed in place by
`multipartFramingNamed`), polls `video_status` within one shared wait (`WithVideoPolling`; defaults
3 s / 60 s) and reads the preferred auto-generated thumbnail; `createVariantAd` then builds
`videoStorySpec` (`video_data`) instead of `objectStorySpec`. A variant's own `imageAssetId` (#1031) is
its thumbnail: `prepareVideos` uploads it to `/adimages` beside the thumbnail reads, the creative sends `video_data.image_hash`, and the
thumbnail read is skipped for a video whose variants all bring one. Per-variant video failures are
non-fatal Steps lines; a cancelled caller returns the partial. When no ad was created, the last Steps line
says to create them by hand only if every failure was definite; if a creative or ad request had an unclear
outcome it is `noAdConfirmedStep`, which says to check Ads Manager first (#1166). `adOutcomeUnclear` decides
that for every kind of ad, by `ClassifyAdSetWrite`: an HTTP 408, a transient error, codes 1 and 2 and an answer
without a Graph error are unclear. `CampaignResult.VideoIDs` and
`AdResult.VideoID` record the minted ids. See [Meta Video Ads](../architecture/meta-video-ads.md).

## Carousel ads (`carousel.go`, #550 gap 10)

`CampaignInput.Format` (`NormalizeFormat`: single | carousel). A carousel is checked whole by
`ValidateCarousel` (2-10 cards, each an image or a video, one message) before the per-variant checks, which
then require `primaryText` only on card 1; the creative name `<event> - Carousel` is bounded too.
After the ad set, `createCarouselAd` replaces the variant loop: card images through the
`uploadCache`, then the videos through `prepareCardVideos` (`prepareVideos`, #1144), one `child_attachments` creative (`carouselStorySpec`), one ad. Failures are worded
by `carouselFailureStep` (card URLs scrubbed as `scrubURLFromErr` does). `CampaignResult.Format`
and `AdResult.CardImageHashes` / `CardVideoIDs` record it. See [Meta Carousel Ads](../architecture/meta-carousel-ads.md).

## Existing post ads (`boost.go`, #1136)

`CampaignInput.Format` `"boost"` with `BoostPost`. `CheckBoost` and `checkBoostPage` refuse before any
request, `checkBoostPost` reads the post before the first write, and `ensureBoostAd` replaces the variant
loop: one creative by `object_story_id` with `url_tags`, read back by `checkBoostCreative`, and one ad.
In an ad set reused by name `findBoostAd` returns the ad already promoting the post, so none is added.
`CampaignResult.Format` and `BoostedPostID` record it. `BoostInstagramMedia` (#1202) promotes an Instagram post the
same way, read by `checkBoostInstagramMedia` and recorded as `BoostedInstagramMediaID`. See [Meta Boost Ads](../architecture/meta-boost-ads.md).

## Partnership ads (`partnership.go`, #1224)

`CampaignInput.PartnerPageID` and `PartnerInstagramUserID` name a partner beside the connection's Page.
`NormalizePartner` holds the rules (numeric, not the connection's own Page or the create's own Instagram account, not
on a boost) and `applyPartner` puts `facebook_branded_content.sponsor_page_id` and
`instagram_branded_content.sponsor_id` on variant, carousel and dynamic creatives. `CampaignResult` records both, and
`partnerStep` says the ads may be held pending. `AddAd` sends the campaign's own partner: the dispatcher refuses a
config snapshot whose partner is not the result's, because replacing a snapshot does not check the role, and the service
asks for the role again, since the new copy runs under the partner's name.

The fields need `global_marketing_ops` (`MetaMarketingOpsInputs`): they put another organization's name on the ad, and Meta
may ask it for permission in the name of the shared Page.

From Meta's partnership ads guides, read 2026-12-30, never run live. Open: whether our token holds
`instagram_branded_content_ads_brand` and the other permissions the guide lists, and whether the creative is accepted
without `standard_enhancements`, which the guide's example calls required and Meta withdrew in v22.0. The partner being
the primary name, ad codes and boosting a partner's post are not built. The draft preview does not show the partner.

## Dynamic creative (`dynamic_creative.go`, #1154)

`CampaignInput.DynamicCreative` (`metaConfig.dynamicCreative`) replaces the variants: one ad whose creative
holds 1-10 images, 1-5 primary texts and headlines and up to 5 descriptions. Meta picks the combination. It is
a block of its own because a variant is one ad with one text of each kind, under shorter limits.

- `NormalizeDynamicCreative` holds every rule, for the dispatcher and the client: conversions or website leads
  (`IsWebsiteLeads`); no variants, other format, boost, Instant Form, Advantage+ creative opt-in or other
  optimization goal; the limits; no blank or repeated value. `checkDynamicCreativeResolved` then requires the
  stored bytes, refuses the same file twice and bounds the creative's name. All before the first request.
- The ad set gains `is_dynamic_creative: true`. `createDynamicAd` uploads stored images through the
  `uploadCache`, then sends one creative (`asset_feed_spec` beside an `object_story_spec` of only the Page and
  Instagram account) and one ad. An `imageUrl` goes to Meta as `url`; this service never fetches it.
- A failed image creates no creative, and the campaign is `created_degraded` with the reason in Steps.
- An ad set found by name is a conflict: Meta allows one ad per such ad set.
- `CampaignResult.DynamicCreative` and `AdResult.DynamicImageHashes` record it.

Meta does not let such an ad be deleted or archived by itself. This client deletes and archives nothing, so
no path changes; a creative left behind by a failed ad is named in Steps, as for a variant.

Without the option every request is unchanged (`TestCreateCampaign_NoDynamicCreativeChangesNothing`).

**From Meta's docs only** (Dynamic Creative and Asset Feed Spec options, read 2026-12-24), not verified against
a live account: the whole payload; an image by `url`, since the page also says images should be in the account's
image library; the Advantage+ features sent as OPT_OUT beside `asset_feed_spec` where
`META_ADVANTAGE_CREATIVE_ENABLED` is on; a cost cap, an attribution window and each placement on such an ad set;
and how many rows the ad preview returns. Meta's pages do not cover Instant Forms or Advantage+ creative here,
so both are refused.

## Stories image (`story_image.go`, #1167)

`AdVariant.StoryImageAssetID` or `StoryImageURL` is a second image of a single-image variant, shown in Stories.
The creative is an `asset_feed_spec` with `optimization_type` PLACEMENT, both images labelled, and exactly two rules.

- `storyPlacementRules` splits `buildPlacementTargeting`'s own output, the ad set's placements, into the Stories
  positions and all the others. Meta does not say what happens to a placement no rule matches, so together the rules
  name each position once (`TestStoryPlacementRules_CoverTheAdSet`, over every permitted combination). A
  platform without positions is an error. That is how the ad set names Audience Network, meaning all of them, and
  Meta's customization and targeting pages list different ones, so `CheckStoryImages` refuses that placement.
- `CheckStoryImages` holds the refusals, for the dispatcher and the client: placements that are off, alone,
  automatic or not on Meta's list; engagement; Instant Form, video, carousel, boost, Advantage+ creative opt-in; no
  own image, or the same one. `checkStoryImagesResolved` then compares the bytes. All before the first request.
- `applyStoryImage` uploads through the `uploadCache` and turns the variant's creative body into this one. The
  Instagram account goes inside `object_story_spec`, as in Meta's examples. The ad set body does not change.
- The other variants keep their creative, and several ad sets share it as any other. `AdResult.StoryImageHash`
  records the image. `ValidateAdAddVariant` refuses one: an added ad has one image.
- A targeting update keeps the ad set's placements, so it cannot make the rules stale. An edit in Ads Manager can.

**From Meta's docs only** (Placement Asset Customization and asset customization rules, read 2026-12-24), not
verified against a live account: the whole payload; an image by `url`; the Advantage+ features sent as OPT_OUT
beside the rules; website leads, whose older objective name (CONVERSIONS or LEAD_GENERATION) is listed either way; and how many rows the
ad preview returns.

## Several ad sets (`ad_sets_create.go`, `ad_sets_status.go`, #1161)

`CampaignInput.AdSets` (`metaConfig.adSets`) makes 2 to 5 ad sets, each with its own name, budget, geo targets and
targeting, that all run the same ads. `NormalizeAdSets` holds the rules of the list.

**One path for the checks.** `CreateCampaign` turns every input into `adSetPlan`s: one plan (entry 0) without
`AdSets`, else one per entry. Each per-ad-set check is a loop over the plans, so a check added there covers both kinds
of create. `AdSetEntryError` names the entry and keeps the error's kind (refusal, bid amount, budget amount); it
returns entry 0's errors unchanged. `checkPlanReads` reads the lead form and block lists once, and declares a special
ad category for the countries of ALL ad sets, because Meta takes that declaration on the campaign.

**Writes** (`createSeveralAdSets`): the campaign, every ad set, then each creative once and one ad per ad set
carrying it. The shared part of the ad set body is the one a create with one ad set sends. A refused or unclear
ad set stops the create before any ad; the partial result lists what exists. A creative no ad carries is named in
Steps.

**Result.** `CampaignResult.AdSets` lists them, `AdResult.AdSetID` says which one an ad is in, and `AdSetID` stays
EMPTY, so code that reads the one ad set refuses the campaign instead of acting on one of several.

**Status** (`UpdateAdSetsStatus`): ACTIVATE lists the ads of every ad set before its first write and refuses if one has
none, then activates each ad set's ads and the ad set, the campaign last, leaving held ones alone. PAUSE sends the
campaign first and tries every ad set.

Without `AdSets` the requests and the stored result are unchanged. Not verified live.

## Campaign budget (`campaign_budget.go`, #1205)

`CampaignInput.CampaignBudget` (`metaConfig.campaignBudget`) puts `Budget` and the bid strategy on the campaign, which
Meta calls Advantage campaign budget (formerly Campaign Budget Optimization). Meta's guide says to set them on the
campaign and leave them off the ad sets. `bid_amount`, `bid_constraints`, `billing_event`, the goal and the flight stay
on each ad set. `is_adset_budget_sharing_enabled` is sent only without a campaign budget.

`budgetPlans` is what the budget checks loop over: the ad set plans, or one entry 0 for the campaign, so a refusal of the
campaign's amount names no ad set. `createBidStrategy` picks the strategy for either level. `CheckCampaignBudget`
refuses no positive budget, and `AdSchedule`, `FrequencyCap` and `SpendCap`, which Meta does not document beside a
campaign budget. It also refuses `ReconcileByName`: a reused campaign keeps the budget it has.

`CampaignResult.CampaignBudget` marks the campaign, on a partial result too. The dispatcher picks the level of the budget
edit (`GetCampaignBudget`, `UpdateCampaignBudget`), of the checks before a bid edit, and of the settings readback (`CampaignSettings.Budget`) by it.
From Meta's docs only, not verified live.

## Advantage+ sales and leads (`advantage_plus.go`, #1233)

Meta counts a campaign as Advantage+ because of its settings, not a type, and takes neither `advantage_state` nor
`smart_promotion_type` on create. So `CampaignInput.AdvantagePlus` (`metaConfig.advantagePlus`) changes no request body.
`CheckAdvantagePlus` refuses, before any request, a create without the conversions objective (or leads with a form or a
website conversion), `CampaignBudget`, automatic placements, or an Advantage+ audience on at least one ad set. It also
refuses a phone number, a special ad category, and device or operating system targeting, which limits placements.

`GetAdvantageState` reads `advantage_state_info` after the last ad set is created, since the state covers the ad sets, and
`CampaignResult.AdvantageState` records it. A state that is off, or a failed read, is a warning step and never an error:
the campaign exists by then. The read, throttle retries included, stops after `advantageStateTimeout` (10 seconds), so it
cannot use up the time the ads still need, and its step leaves out a body that is not Meta's own error. Brand safety controls are not refused: whether they turn the state off is not documented, and
the readback says. The response shape was read from live campaigns on 2026-12-29 (v25.0 and v27.0), none of which counted.
Not verified live: a create, the two Advantage+ values, and how soon after the create the state is right.

## Audience targeting (`targeting.go`, #550)

`CampaignInput.Targeting` (`metaConfig.targeting`) adds an age range, a gender, custom audiences to
include and exclude, and the Advantage+ audience flag to the ad set's `targeting` spec:
`age_min`/`age_max` (18–65; pointers, so an explicit 0 is refused rather than read as omitted), `genders` (`[1]` male, `[2]` female; both or none sends nothing),
`custom_audiences` and `excluded_custom_audiences` (`[{"id": …}]`, numeric ids, at most 25
distinct each, never one id in both), and `targeting_automation.advantage_audience`. Lookalikes are
custom audiences, so they go in the same lists. Nil or empty targeting leaves the ad set exactly as
before.

**The Advantage+ flag.** From Graph v23.0 Meta defaults `advantage_audience` to 1 on a new ad set,
and a non-default age, gender, custom-audience inclusion or detailed-targeting inclusion WITHOUT
the flag is an ad-set create error (Advantage+ Audience reference; developer blog 2025-06-13). So
whenever an inclusion is set the flag is always sent, as 0 unless the caller said `true`: the
targeting the operator chose is then a hard constraint, not a suggestion Meta may widen. Without an
inclusion (exclusions only) it is sent only when the caller set it, so that create's payload is
unchanged. With the flag on Meta accepts `age_min` ≤ 25 only and fixes `age_max` at 65, so
`advantageAudience: true` with `ageMin` > 25 or `ageMax` < 65 is refused. Location, minimum age,
language and custom-audience exclusions stay hard constraints either way.

**Order.** `NormalizeAudienceTargeting` runs with the other deterministic checks, before any
request; each refusal wraps `domain.ErrCreateConfigInvalid` and is a `domain.PreflightRefusal`, so
the synchronous create answers 400 and the job reports it verbatim. After the account preflight
and BEFORE the campaign create, `checkCustomAudiences` reads every listed audience
(`GET /{id}?fields=id,account_id,subtype` through `getChecked`, so the raw body passes `identityjson`):
`subtype` is what proves the node is an audience — a same-account campaign, ad set or ad also has an
id and an `account_id` — so a node without one is a refusal, as is an audience reported under
another ad account and a read that fails (Graph 100/33
included, which cannot tell absent from not-visible) is an error. Either way nothing is created —
an id Meta would refuse at the ad set no longer orphans a campaign.

**Gates (dispatch and service).** The block is refused while `META_AUDIENCE_TARGETING_ENABLED` is not
exactly `"true"` (default off: the payloads are from Meta's docs and not yet live-verified), in
`PreflightCreate` (400) and again in `Dispatch` (not-created). `PreflightCreate` decodes the block
on its own (`decodeMetaTargeting`) so a wrong-typed block is a 400 rather than read as absent. The
two audience lists name custom audiences of the Meta ad account every foundation shares, so
`service.MetaMarketingOpsInputs` puts them behind `global_marketing_ops` with the Google inputs
(one check per request, 403/503); age, gender and `advantageAudience` are not gated
(`TestEveryMetaTargetingFieldIsClassifiedForTheMarketingOpsGate`).

**Not verified live.** The exact payloads, Meta's answer to `advantage_audience: 0` together with
custom audiences, and the `account_id` field of the audience read are from the docs only; the flag
stays off until a probe confirms them.

**Languages (gap 12).** `AudienceTargeting.Locales` (`metaConfig.targeting.locales`) is a list of
Meta locale keys — positive integers such as 6 (English US) or 1001 (English, all), as the
Targeting Search `adlocale` type lists them — de-duplicated in order, at most `MaxLocales` (50)
distinct, sent as `targeting.locales`. A language is a hard constraint with Advantage+ on, so it is
not an inclusion and sends no flag. It has its own flag, `META_LOCALE_TARGETING_ENABLED`
(default off): `checkMetaTargeting` refuses the list while that flag is off, and a block that sets
only locales does not need `META_AUDIENCE_TARGETING_ENABLED`, which still gates the six audience
fields (`HasAudienceFields`) and an empty block. Locales name no account resource, so they are not
behind `global_marketing_ops`. Not verified live: the `locales` payload.

**Devices (gap 15).** `AudienceTargeting.DevicePlatforms` (`metaConfig.targeting.devicePlatforms`)
is a subset of `mobile` and `desktop`, lower-cased and de-duplicated; one device is sent as
`targeting.device_platforms`, both or none is Meta's default and sends nothing. A device is a
placement control, not an inclusion, so it sends no Advantage+ flag. `CheckDevicePlacements`
refuses desktop-only with the Audience Network placement (mobile apps only), in the client after
normalizing and in `checkMetaTargeting`. It also refuses desktop-only with only Instagram placements
other than Instagram Feed (#1145): Meta's page says Instagram with desktop reaches no one, but also that
`stream` is shown on the desktop web. Other device/placement pairs are left to Meta until a probe.
Its own flag, `META_DEVICE_TARGETING_ENABLED` (default off), gates it exactly as
`META_LOCALE_TARGETING_ENABLED` gates locales. Not verified live: the payload, and whether Meta
refuses desktop-only with the Instagram, Stories or Reels placements.

**Mobile operating systems (gap 15, remainder, `user_os.go`).** `AudienceTargeting.UserOS`
(`metaConfig.targeting.userOs`) is sent as the ad set's `user_os`. `normalizeUserOS` accepts the
Advanced Targeting reference's format table only (`iOS`, `Android`, `<OS>_ver_<x.x>_and_above`,
`<OS>_ver_<x.x>_to_<y.y>` with x.x below y.y and both in the family's listed versions, `userOSVersions`),
case-insensitively, rewrites each to Meta's spelling, de-duplicates, caps at `MaxUserOS` (10) and
applies the reference's one combination rule: a versioned value of one family refuses any value of
the other. `CheckUserOS` (client and `checkMetaTargeting`, which now takes the objective) refuses
userOs with devicePlatforms `[desktop]` (a service rule: an OS list matches mobile devices only)
and a versioned value on the awareness objective (the reference's brand-awareness note). Not an
inclusion, so no Advantage+ flag. Its own flag, `META_OS_TARGETING_ENABLED` (default off). Not
verified live: the payload, and the reference's own inconsistency (a lowercase `android` example,
and SKAdNetwork's iOS 14+ ranges absent from the version list).

**Interests (gap 7, core).** `AudienceTargeting.Interests` (`metaConfig.targeting.interests`) is a
list of numeric detailed-targeting interest ids, de-duplicated, at most `MaxInterests` (25), sent
as ONE `flexible_spec` entry (`[{"interests": [{"id": …}]}]`, so matching any listed interest
qualifies). Detailed targeting is an inclusion under Meta's v23.0 rule, so `inclusion` counts it
and the Advantage+ flag is sent explicitly (0 unless the caller said `true`). After the account
preflight and before the campaign create, `checkInterests` sends every id in one
`GET /search?type=adinterestvalid&interest_fbid_list=[…]`: a row with `valid` false (or absent) is
a refusal, and a failed read or an answer missing an id is an error, so a retired interest cannot
orphan a campaign at the ad set. A row's `id` decodes through `graphID`, so Meta's JSON-number ids
match the caller's decimal strings. Its own flag, `META_INTEREST_TARGETING_ENABLED` (default off),
gates it like the locale flag; interests are Meta's taxonomy, not an account resource, so they are
not behind `global_marketing_ops`. Not verified live: the validation read's answer shape and the
`flexible_spec` payload.

**Behaviors and work positions (gap 7, remainder, `detailed_targeting.go`).**
`AudienceTargeting.Behaviors` and `.WorkPositions` (`metaConfig.targeting.behaviors` /
`.workPositions`) are numeric detailed-targeting ids, de-duplicated, at most `MaxBehaviors` /
`MaxWorkPositions` (25) each. `apply` puts them in the SAME `flexible_spec` entry as the interests
(`behaviors` / `work_positions`, `[{"id": …}]`): Meta ANDs top-level entries and ORs the keys inside
one, so any listed interest, behavior or work position qualifies. Both are inclusions. After the
account preflight and before any write, `checkDetailedTargeting` sends every id in ONE
`GET /act_<id>/targetingvalidation?targeting_list=[{"type":"behaviors"|"work_positions","id":…}]`
(ids as JSON numbers, the reference's int64): a row with `valid` false is a refusal; a failed read,
no `data`, an unanswered id or a row without `valid` is an error. Rows' ids decode from a string or
a number (`graphID`). Rows are matched to the request on type AND id, so an id listed as both a
behavior and a work position gets its own answer for each; a row without a `type` answers only an id
listed under one type, and two rows for one (type, id) that disagree on `valid` are an error. Its own flag, `META_BEHAVIOR_TARGETING_ENABLED` (default off), gates both like
the locale flag; not behind `global_marketing_ops`. Not verified live: the reference documents the
request's `targeting_list` but not the row fields (`id`, `valid` are inferred from the search page's
validation example), and the `flexible_spec` keys.

**Narrowing (#1052, `narrow_targeting.go`).** `AudienceTargeting.Narrow` (`metaConfig.targeting.narrow`)
is up to `MaxNarrowGroups` (3) groups of `interests`, `behaviors` and `workPositions`. `apply` sends each
as one more `flexible_spec` entry after the top-level one, so a person must match an item of every
entry. `allDetailed` gives `checkInterests` and `checkDetailedTargeting` each distinct id of all of them,
in the same reads; each list's cap of 25 covers the main list and the groups together, so those requests
grow no longer. An empty group and a group with nothing to narrow are refused. Behind
`META_NARROW_TARGETING_ENABLED`, and each list also needs the flag of its top-level namesake; a special
ad category refuses it. The targeting update already refuses a narrowed ad set
(`ErrTargetingNarrowed`). Not built: detailed targeting exclusions, which Meta's targeting pages do not
describe. Not verified live.

**Regions and cities (gap 13, `geo_targeting.go`).** `AudienceTargeting.Regions` and `.Cities`
(`metaConfig.targeting.regions` / `.cities`) are numeric Meta geo-location keys, de-duplicated, at
most `MaxGeoKeys` (25) each, ADDED to the ad set's `geo_locations` beside the countries
(`adSetGeoLocations`: `regions` / `cities` as `[{"key": …}]`). A location is a hard constraint, not
an inclusion. With no geoTargets supplied the US default is dropped (`allGeo = nil`), so a region-only
create sends no `countries` and names its campaign after the parents' region; the "all regulated"
refusal is skipped when a region or city remains. After the account preflight, before any write,
`checkGeoLocations` sends one `GET /search?type=adgeolocationmeta&regions=[…]&cities=[…]` and reads
`data.regions` / `data.cities` keyed by key: an unanswered key, a missing or non-ISO `country_code`,
missing `data` or a failed read is an error; a key of the other `type`, or a parent country that is
in `metaIneligibleCountries` (the sanctioned-country check), in `regulatedCountries`, already a
country target (Meta refuses overlapping locations) or a DSA territory without both disclosures is a
refusal, and so is a city whose `region_id` (decoded through `graphID`) is one of the request's
regions, the same overlap one level down. A city whose country also holds a listed region but whose
`region_id` is missing or null is an error: the overlap cannot be checked, so nothing is created. Its own flag, `META_REGION_TARGETING_ENABLED` (default off), gates it like the locale flag;
not behind `global_marketing_ops`. Not verified live: the lookup's answer shape, whether Meta refuses (rather than merges) an
overlap. The settings readback reports the regions and cities as `regions` / `cities` while
`META_TARGETING_READBACK_ENABLED` is on (see the settings readback section).

**Postal codes and excluded places (#1039, `geo_targeting.go`).** `AudienceTargeting.Zips`
(`US:94304`, at most `MaxZips`, 100) joins `geo_locations.zips` under every rule above, plus one: a
postal code whose `primary_city_id` is a listed city is an overlap, and one without that id beside a
listed city of its country is an error, as is an answer in another country than the key names. `ExcludedRegions` and
`ExcludedCities` are sent as `excluded_geo_locations`. All go in the same lookup, and
`checkGeoExclusions` refuses an excluded place outside every targeted country (or, for a city, listed
region), since it would do nothing, and a city inside an excluded region. Behind
`META_LOCATION_OPTIONS_ENABLED`. A special ad category refuses all three (Meta forbids postal codes;
exclusions are untested with one). The targeting update changes none of them: it refuses new
locations on an ad set that holds postal codes or excludes places (`ErrTargetingOtherLocations`:
the new ones could contradict them), and otherwise keeps both as Meta reports them. The settings
readback does not report them. Not verified live: that Meta takes `cities` in
`excluded_geo_locations` (its guide shows `regions` only), and the lookup's postal code fields.

**US metro areas (#1181, `geo_markets.go`).** `AudienceTargeting.GeoMarkets` (Comscore Market keys,
`COMSCORE_MARKET:2001`, at most `MaxGeoKeys`) joins `geo_locations.geo_markets`. Meta's docs (read
2026-12-29) no longer show the older `DMA:` keys, and `adgeolocationmeta` documents no geo market
parameter. So `checkGeoMarkets` takes the country as US, refuses the US as a country and any US region,
city or postal code beside them, targeted or excluded (an overlap could not be told), and confirms the keys with one
`GET /act_<id>/delivery_estimate` whose targeting is only them, before any write. Behind
`META_GEO_MARKET_TARGETING_ENABLED`. A special ad category refuses them: Meta's page lists `metro_area`
as unsupported and does not name geo markets. The targeting update refuses new locations on such an ad
set (`ErrTargetingOtherLocations`), and the settings readback does not report them. Not verified live:
the ad set field, and that the estimate refuses a key Meta does not know rather than ignoring it.

**City radius (#1048, `geo_targeting.go`).** `AudienceTargeting.CityRadius` (`distance`, `unit`) is sent
as `radius` / `distance_unit` on every listed city; without it Meta's default applies.
`normalizeCityRadius` holds Meta's range per unit (10 to 50 miles, 17 to 80 kilometers) and refuses a
radius with no city. Also behind `META_LOCATION_OPTIONS_ENABLED`. The targeting update keeps the radius
of a city that stays and sends an added one without (`recordMetaTargeting` then drops the recorded
radius, which stands for every city), and the settings readback does not report it. The
overlap and country checks (sanctions, DSA, special ad category countries) look at the city itself, not
the area its radius covers, so a border city can reach into a country they would refuse; check what Meta
does there before the flag goes on.

**A radius around a point (#1229, `custom_locations.go`, `country_outlines.go`).**
`AudienceTargeting.CustomLocations` holds up to 25 points, each with a distance of 1 to 50 miles or 1 to 80
kilometers, sent as `geo_locations.custom_locations`. Meta documents no call that names a point's country,
so `countriesWithin` works it out from `country_outlines.txt`: Natural Earth's public domain 1:10m country
polygons, simplified by `country_outlines_gen.go` to within about 3 km. It returns every country the circle
reaches, widened by `outlineMarginKm` (5 km). `normalizeCustomLocations` refuses a circle that reaches an
ineligible or regulated country, Donetsk or Luhansk (under US sanctions of their own; the generator draws
them a second time as `??`), an area without an ISO country code (Kosovo and a few disputed places), or
no country, so these are a 400 before any job exists. `checkCustomLocations` refuses one that reaches a
country targeted whole, or the EU without the DSA disclosures, and returns the countries as parents: the
special ad category countries and the phone call ad's one-country rule use them. Points are refused beside
regions, cities, postal codes and metro areas, since an overlap cannot be checked; whether two points overlap
is left to Meta. A special ad category asks for the city radius minimum. Crimea is drawn as RU. Overseas parts are
drawn as their state's (`outlineOf`): Réunion is FR, so it asks for the DSA fields, Meta is told FR for a
special ad category there, and a point in either is refused beside the other as a whole country. Behind `META_POINT_RADIUS_ENABLED`. The
targeting update refuses new locations on such an ad set, and the settings readback does not report them.
Not verified live: whether a point needs a country beside it, on which Meta's pages disagree, and how Meta
answers for several points (its reference mentions an error and recommends one ad for each). Not built:
street addresses and excluded points.

## Instant Form list (`lead_forms.go`, #550 gap 8 picker read)

`ListLeadForms(ctx, pageID)` lists every Instant Form of the connection's Page, all or nothing, for
the `metaConfig.leadFormId` picker: `GET /{page}/leadgen_forms?fields=id,name,status&limit=100`,
following the opaque `after` cursor (never Meta's token-bearing `paging.next`) for at most
`leadFormListMaxPages` (10) pages. Every page passes `identityjson`; every row needs a numeric id
(`graphID`) and a status token (`statusTokenRE`) and must appear once; a page id that is not numeric
is refused before any request; more than 1000 forms is `ErrLeadFormListTooLarge`. The dispatcher
(`internal/dispatch/meta_lead_forms_list.go`) resolves like a create and reads the same `page_id`
Dispatch does (missing → `ErrConnectionNotUsable` + `ErrProviderConfigInvalid`), so an ACTIVE id it
lists passes `checkLeadForm`. The service (`list-meta-lead-forms`) is behind
`META_LEAD_FORMS_ENABLED` and the gateway's `marketing-ops-api` rule. Not verified live: the Page
reference documents only POST on `leadgen_forms`; the read is the Lead Ads retrieval guide's and
may need a Page access token (`pages_manage_ads`, `leads_retrieval`) rather than the connection's.

## Instant Form create (`lead_form_create.go`, #1149)

`CreateLeadForm(ctx, spec)` builds one form on the client's own Page with `POST /{page_id}/leadgen_forms`.
From Meta's docs, never run live. A Meta form is live at once, has no draft or validate-only mode, and can
be archived but never edited or deleted, so everything is checked first and the POST is sent once.

- `NormalizeLeadFormSpec` is the pure rule set the service, dispatcher and client all run: an https privacy
  link always; a question list with a contact field (`EMAIL`, `WORK_EMAIL`, `PHONE`, `WORK_PHONE_NUMBER`),
  unique predefined fields and no label on them; custom text or multiple choice; optional intro, disclaimer
  with consents, thank-you page (`VIEW_WEBSITE` or `NONE`) and follow-up link. A blank optional field is
  refused, not dropped. Only the 70-character link text is Meta's limit; every other cap is this service's.
- Always sent: `block_display_for_non_targeted_viewer: true`, each checkbox's `is_required` (Meta defaults
  it to true, this service to false) and `is_checked_by_default: false`. Custom question, option and
  consent keys are positional.
- `leadFormPageToken` reads `GET /{page_id}?fields=id,access_token,leadgen_tos_accepted` with the
  connection's credential (10 s). Another Page's id, no token, or terms explicitly not accepted is a
  `PreflightRefusal`; terms Meta does not report are let through. A failed read is a
  `LeadFormNotCreatedError`, which never unwraps to the read's error, so it cannot be classed as a form
  that may exist.
- The Page token lives in a one-call copy of the client (`withAccessToken`) and goes only in the
  Authorization header. `withholdUpstreamText` drops every word of either answer from the errors, because
  `do` copies a Graph message verbatim and an echo can be truncated past an exact-value redaction; only the
  status and Meta's numeric codes stay.
- The POST uses `doCreate` and `ClassifyAdSetWrite`'s opt-in reading of a definite refusal: a transport
  failure, 3xx, 429, 5xx, a rate limit (`leadFormThrottleCodes` adds Meta's Page and lead form codes,
  80001 and 80005) or transient code, an error body that is not Meta's envelope, or a
  2xx without a usable id is unconfirmed (`IsOutcomeUnconfirmed`).

## Graph API version (`WithGraphV27`, #1223)

The client calls v25.0 (`DefaultBaseURL`). Meta's Marketing API version history, read 2026-12-30, ends v25.0 on
23 February 2027. `WithGraphV27`, set by the container and `verify-metrics` where `META_GRAPH_V27_ENABLED` is `"true"`,
moves every call to v27.0. The reads compared on 2026-12-30 against the LF account (GET only) answered with the same
fields on both versions. No write has been tried on v27.0. What the v26.0 and v27.0 changelogs change here:

- **Instagram Explore feed.** From v26.0 a request naming the `explore` position is an error. `CheckPlacements` refuses
  `InstagramExplore: true` on either version. Ad sets made before still report it (55 of 200 read), and a targeting
  update sends the whole object back, so on v27.0 `CheckPlannedTargeting` takes it out (`dropExplore`). An ad set with
  no other Instagram position is refused, since Meta reads an absent list as every position.
- **Operating systems.** From v27.0, and later on every version, a Sales ad set naming `user_os` also reaches other
  mobile devices unless `targeting_automation.individual_setting.device` is 0. `holdsUserOS` sends the 0 on either
  version, except in a special ad category, where Meta does not offer the setting. An existing ad set keeps its own.
- **Catalog products.** From v27.0 Meta may add products of the account's catalog to a creative that does not set
  `product_extensions`. On v27.0 `optOutCatalogProducts` sets it `OPT_OUT` on variant, carousel and dynamic
  creatives, whatever `advantageCreative` says. A boosted post's creative does not: Meta documents no such field
  beside an existing post, so check the first boost made on v27.0.
- **Lookalikes** name no country, on either version (below).

## Custom audience create (`custom_audience_create.go`, #1207)

`CreateCustomAudience(ctx, accountID, spec)` makes one audience with `POST /act_<id>/customaudiences`. From Meta's
audience guides, never run live. No personal data is sent.

- `NormalizeCustomAudienceSpec` is the pure rule set the service, dispatcher and client all run. `Kind` decides which
  fields apply, and another kind's field is refused. `audienceSources` holds each rule-based kind's Meta source type,
  longest retention (website 180 days, Page and Instagram 730, lead form 90) and events. Meta's guides also name 365
  days for a website rule; 180 is what they give for the audience's retention and prefill. `page_liked` is left out: it
  takes a retention of 0 and no other event.
- `rule` and `lookalike_spec` are sent as JSON text, as Meta types them. A website filter is an `or` of `url`
  `i_contains`; Meta documents no rule for every visitor, so the caller gives the site's domain. `prefill` is sent as
  true, its default. `subtype` is sent for a lookalike only. A lookalike
  names no country: Meta has ignored `location_spec` since 1 September 2026 and v27.0 refuses it, so the ad set's own
  locations decide (#1223).
- `checkAudienceSource` first reads a lookalike's origin (a custom audience of the account) or a lead form (on the
  connection's Page, active or not). Something else's is a `PreflightRefusal`; a failed read is a
  `CustomAudienceNotCreatedError`, which never unwraps, so it is not taken for an audience that may exist.
- The POST is sent once and classified as the Instant Form create's is, with Meta's custom audience rate limit (80003)
  read as unconfirmed. Meta's text is withheld from the errors.

## Automated rules (`ad_rules.go`, #1209)

The rules of one campaign on `/act_<id>/adrules_library`, from Meta's Ad Rules guides. The LF account's two rules made
in Ads Manager, read on 29 Dec 2026, fix what the guides leave open: a campaign rule is `entity_type` CAMPAIGN with a
`campaign.id` filter, the lifetime window is `MAXIMUM`, and values come back as text. No rule has been written through
this code.

- `NormalizeRuleSpec` is the pure rule set the service, dispatcher and client run. At least one condition must be
  `greater_than`, because a new campaign has no delivery and "below" alone would pause it at the first check.
- `ruleCreateBody` always filters on the one campaign and sends `PAUSE` and `ENABLED`. Spend and cost values are in the
  account currency's minor units, as Meta documents; a fraction of one is refused. `cost_per` is taken to be the cost
  per result, which Meta does not document.
- Click-through rate is not offered: Meta does not say whether it is a percentage or a fraction.
- `decodeAdRule` sets `CampaignID` only when an exact `campaign.id` filter, or an `id` filter on `CAMPAIGN`, holds one
  id. `ListCampaignRules` leaves every other rule out, and fails on a row of another account.
- `CreateRule`, `UpdateRuleStatusOnce` and `DeleteRuleOnce` are sent once and classified by `ClassifyAdSetWrite`.
  `confirmedOnce` is `postConfirmedOnce` for any method. Code 2703 is Meta's refusal of a cost condition on a rule that
  turns ads off; its own guide has such a rule, so none is refused here.

## Leads (`leads.go`, #1210)

`ListCampaignLeads` reads the leads of one campaign, all or nothing, from Meta's lead retrieval guide. There is no
campaign edge, and a form can serve many campaigns, so it lists the campaign's ads and reads `/{ad_id}/leads` of each.

- An ad must report this campaign and this ad account, and a lead must not name another ad.
- Archived ads are asked for by status: read on the LF account on 29 Dec 2026, Meta leaves them out otherwise and
  refuses a filter that names `DELETED`. A deleted ad's leads cannot be read this way.
- The time range goes to Meta as `time_created` filters and is checked again on every row, because Meta's guide and
  its reference disagree on whether the edge takes a filter.
- Bounds: 2000 leads in the range (`LeadsMax`), 200 ads, and 20000 rows whatever the range. Past any the read fails.
  Five ads are read at once, because each costs a request.
- `is_checked` is `"1"` or `""` in Meta's guide. Any value it does not show fails the read: a consent is not guessed.
- No error holds a value from a lead. No lead has been read through this code.

## Conversion events (`conversion_events.go`, #1211)

`SendConversionEvents(ctx, accountID, spec)` sends website conversions with Meta's Conversions API,
`POST /{pixel_id}/events`. From Meta's guides, never run live.

- `NormalizeConversionEvents` is the pure rule set the service, dispatcher and client all run; the hash, page address and
  IP address checks are [conversiondata](internal-platform-conversiondata.md)'s. Contact details are
  accepted only as 64 lower-case hex characters, and the hash of an empty text is refused. No error holds a value from
  an event. A page address with a query, fragment, login or `@` (encoded or not), or an `@` in an event's name or id, is refused,
  since those can hold personal details.
- Meta refuses a whole request over one event 7 days old, and an event with only a user agent and a rough place. Both
  are refused here first; at least one of an IP address, `fbc`, `fbp`, or a hashed email, phone or external id is needed.
- Limited Data Use is sent as `["LDU"]` with country 0 and state 0, which ask Meta to take the place from the IP address.
- `checkConversionPixel` first lists the ad account's pixels. A pixel that is not there is a `PreflightRefusal`; a
  failed read is a `ConversionEventsNotSentError`, which never unwraps.
- The POST is sent once. After a refusal Meta still keeps the valid events, so neither a refusal nor an unclear outcome
  says nothing was taken. Sending again is safe because Meta keeps the first copy of an `event_name` and `event_id`.
  Meta's text is withheld from the errors: it may quote an event.

## Targeting search (`targeting_search.go`, #550 gap 7 picker read)

`SearchTargeting(ctx, kind, query)` runs one Targeting Search for the metaConfig.targeting pickers:
`interest` → `GET /search?type=adinterest&q=&limit=50`, `work_position` →
`GET /search?type=adworkposition&q=&limit=50`, `behavior` →
`GET /search?type=adTargetingCategory&class=behaviors` (Meta ignores `q` there: a browse of the class,
filtered by name with `FilterTargetingOptions`; `SearchTargetingAll` returns it unfiltered for a
caching caller), `locale` → `GET /search?type=adlocale&q=&limit=50` (the keys `locales` takes) and
`location` → `GET /search?type=adgeolocation&q=&location_types=["region","city"]&limit=50` (the keys
`regions` and `cities` take); `postal_code` is the same with `location_types=["zip"]` (the keys `zips`
takes, `zipKeyRE`), the main city as its `Description`; `geo_market` is the same with
`location_types=["geo_market"]` (the keys `geoMarkets` takes, `geoMarketKeyRE`). Locale, location, postal code and geo market rows carry their identifier in `key`, not `id`, and
are kept only when that key is canonical (`canonicalCampaignIDRe`: no 0, no leading zero, as create
requires; a locale key must also fit an int64) and, for a location, only when its `type` is `region`
or `city`, de-duplicated by type and key; a location option also
carries `LocationType`, `CountryCode` and `Region` for the picker's label. `NormalizeTargetingQuery` (2–100 characters after trimming, valid UTF-8, no control
characters) is shared with the service layer. Rows keep a numeric id (`graphID`: string or number;
a postal code keeps its `US:94304` key) and a non-blank name, drop a behavior row of another `type`, de-duplicate by id, read a negative size
as absent and a work position's `subtext` as its description. The request is sent ONCE
(`c.do(..., false)`), so a throttle is not retried. An `interest` search then reads `adinterestvalid` once for the page's ids (`keepTargetableInterests`, #795) and drops, counted in `dropped`, every row Meta answers `valid` false: Meta's search offers some interests its own validation refuses (Kubernetes, `164167310623435`, on 15 Dec 2026), which `checkInterests` then refused at create. The validation read is sent once too (`readInterestValidation(..., false)`; `checkInterests` passes `true` and keeps its throttle retry), and a failed read fails the search, so no unfiltered page is answered or cached. An id the read answers no row for is kept, since `checkInterests` still guards the create. `checkInterests` and the search share `readInterestValidation`. Every failure is a `targetingSearchError` whose
message names only the kind and a fixed class (HTTP status and Graph code, throttle, unreadable
answer, timeout), with the chain kept for classification and the query cut off every
`APIError.Path`, `transportError.Path` and `url.Error.URL` in it (`scrubTargetingSearchError`). The
dispatcher (`internal/dispatch/meta_targeting_search.go`) resolves like a create without needing an
ad account and caches answers for an hour by kind and folded query (behaviors by kind alone) after
resolution. Not verified live: every answer shape (the reference shows ids as integers, which
`graphID` accepts), including the `adlocale` and `adgeolocation` rows.

## Ads under an ad set (`ads.go`, decision D7 first step)

`ListAdSetAds(ctx, adSetID, campaignID, accountID, window)` is read-only: `GET /{ad_set}/ads`
(fields include `creative{id,name}` and the parent ids `adset_id`, `campaign_id`, `account_id`,
each checked per row; another account is `ErrAdAccountMismatch`), the account currency, and one
`level=ad` Insights walk filtered by `adset.id`. Every body passes `identityjson.Check` raw
(`getChecked`). The listing is capped at `adListMaxPages` pages and reports `Truncated` past it;
the Insights walk fails past `adInsightsMaxPages`. The caller proves the ad set is the campaign's
first (`GetAdSetState`). See [Meta Ad Read Under an Ad Set](../architecture/meta-ads.md).

## Ad add (`ad_add.go`, #1105)

`AddAd` uploads one ad's media (`prepareVideos`, or `uploadCache` for an image) and calls the create's
`createVariantAd`, which sends the creative and then the ad, PAUSED. `NormalizeAdAddCampaign` applies the
create's rules to the settings a creative takes from its campaign, and `ValidateAdAddVariant` the
per-variant checks it shares with `CreateCampaign` (`checkVariantText`, `checkVariantLimits`).

Nothing is sent without `videoAdReserve` left (for a video, `videoWaitReserve` plus one request
timeout), and the creative is not started without `videoAdReserve` left after the media
(`ErrAdAddNoTime`). `WithSingleImageUpload` drops the image upload's throttle retry, so every write is
sent once. A failure from the first upload on is an `*AdAddError`; the creative and ad outcomes use
`ClassifyAdSetWrite`, and an answer without a canonical id is unconfirmed. Not run against a live ad
account.

Shared with `CreateCampaign`: `createForID` runs `identityjson.Check` on a creative's or an ad's 2xx body,
so one naming two ids is unconfirmed, never the last id; and `prepareVideos` classifies a failed video
upload with `ClassifyAdSetWrite`, so a transient 400 (code 1 or 2, `is_transient`) is unconfirmed. `AddAd`
classifies its image and thumbnail uploads the same way, and an `/adimages` 2xx body with a repeated key is
unconfirmed.

## Ad-set end date (`schedule_update.go`, #979)

`UpdateAdSetEndDate(ctx, adSetID, endDate)` sends `POST /{ad_set_id}` with `end_time` only: 23:59:59 UTC of
the date, the instant the create sends (`AdSetEndTime`, `adSetEndSuffix`). It goes through `postConfirmedOnce`, shared with
the ad-set and ad status writes: sent once, and applied only on a 2xx with `success: true`. Its error is
judged by `ClassifyAdSetWrite`, so anything but Meta's own definite refusal is unconfirmed. A definite
refusal with Graph code 100 is also `ErrScheduleRefused`, except subcode 33 (object missing or hidden),
which says nothing about the date. `GetCampaignSettings` reads the ad set's own `status` for the lever's
guard. Not verified live.

## Ad-set targeting update (`targeting_update.go`, #981)

`TargetingUpdate` names members by presence: nil is left alone, an empty list clears. `NormalizeTargetingUpdate` runs
the create's `NormalizeAudienceTargeting` on them, and refuses an ineligible country instead of dropping it as the
create does. `GetAdSetTargeting` reads `targeting` and the DSA disclosures; a missing targeting is
`ErrTargetingUnreadable`, never "none". `PlanTargetingUpdate` (no requests) merges into a copy of the read: unnamed
members are kept, a list entry that stays keeps Meta's object (a city's radius), detailed lists go into the single
`flexible_spec` entry (`ErrTargetingNarrowed` for more than one, or for any `detailedMembers` held at the top level),
turning Advantage+ on over held custom audiences needs the request to name them (which is what the service gates on), and an audience restriction with no Advantage+
setting gets the create's explicit `0`. Rules that span members (ages, Advantage+ limits, include/exclude overlap, one
location left) are judged on the result. `Changed` ignores key order and the order of set-like lists.
`CheckPlannedTargeting` runs the create's lookups on the named ids, and the geography rules on the whole resulting
location list. `UpdateAdSetTargeting` is one `postConfirmedOnce`; `refusedParameter` (shared with the end date) marks
`ErrTargetingRefused`.

## Conversions in the metrics read (`metrics.go`, #550 gap 6)

`GetCampaignMetricsWithConversions` is `GetCampaignMetrics` with `actions` added to the Insights
`fields`. Its body is decoded only after `identityjson` accepts it (`getChecked`), so a duplicated
key (a second `value`, `action_type` or `actions`, case variants included) fails the read instead
of being resolved last-wins into a false zero. It reports, in `Conversions`, the `value` (Meta's default attribution window) of the ONE
entry whose `action_type` is the one asked for. `ConversionActionType` maps a recorded
`custom_event_type` to that action type, using Meta's Ads Action Stats reference:
- PURCHASE: `offsite_conversion.fb_pixel_purchase`
- COMPLETE_REGISTRATION: `offsite_conversion.fb_pixel_complete_registration`
- LEAD: `offsite_conversion.fb_pixel_lead`
- SUBMIT_APPLICATION: `offsite_conversion.fb_pixel_submit_application`
- SUBSCRIBE: `subscribe_website`

`CustomConversionActionType` does so for a recorded custom conversion (#1139):
`offsite_conversion.custom.<id>`, and none for a malformed stored id.

A row with no matching entry, or with no `actions`, has no data: Meta lists nothing both for none and
for an event it does not receive (lfx-self-serve#1624). An entry of `0` and no delivery (`data: []`)
are a measured zero. These fail the read as a malformed row
(`transportError`) and never publish a number: two entries for the type, a null or non-list
`actions`, a null entry or one whose `action_type` is missing, null, not a string or blank (an
entry this client cannot identify could be the conversion itself), and a value that is not a JSON
string holding a non-negative finite number. The error
text never echoes a value.

`MetaDispatcher.ReadMetrics` uses it only for a campaign whose stored create result records a
conversion event (`CampaignResult.ConversionEvent`, set when this service created the ad set with
the conversions objective or for website leads) or a custom conversion (`CustomConversionID`, #1139, which
is then the only thing counted), and only while `META_CONVERSIONS_METRICS_ENABLED` is `"true"`. It
then sets `ConversionsReported`, and `ResolvedConversionsStatus` turns a zero against zero clicks
into `no_conversions` as for every channel. With no data it is `no_conversions` against zero clicks
and `unavailable` otherwise, so the `no_conversions` rule does not fire on it. Any other Meta campaign stays
`ConversionsUnavailable`, and has no `actions` requested unless the extended read below is on.

Not verified live: no Meta call was made, and the action-type mapping is from the reference.

**Extended read (#987).** `ReadCampaignMetrics` takes `MetricsOptions`; with `Extended` the same one request also asks for
`reach`, `frequency`, `actions` and `video_thruplay_watched_actions`. `extendedMetrics` fills `Reach`, `Frequency` (Meta's estimates),
`LandingPageViews` (`landing_page_view`; nil when not listed, which also happens without a pixel) and
`OnFacebookLeads` (`onsite_conversion.lead_grouped`; 0 when not listed). An unreadable value leaves its field nil and
does not fail the read, but a repeated key anywhere in the body fails all of it (`getChecked`); with no delivery (an empty list, or a row without impressions) all of them are nil. `MetaDispatcher.ReadMetrics` sets `Extended` only while
`META_EXTENDED_METRICS_ENABLED` is `"true"`, and reports `Leads` only for a row whose
create result records the form (`CampaignResult.LeadFormID`, set when this run created the ad set), so
never for a website leads or custom conversion campaign. The editable config
snapshot is not used, so a campaign created before #987 reports no `Leads`.
The same request asks for `video_thruplay_watched_actions` (#1201) into `ThruPlays`. Meta's reference types it as
`list<AdsActionStats>`, like `actions`, but names no `action_type` for it, so `soleActionValue` reports only a list of
exactly one readable entry. It is nil otherwise, also when Meta lists none, which happens for ads without a video.
A read of the LF ad account on 2026-12-29 (v25.0) returned that shape.

It also asks for `results` and `cost_per_result` (#1204), lists of `AdsInsightsResult`, which Meta's reference does not
describe. The same live read returned one entry per campaign: `{"indicator":"actions:<type>","values":[{"value":"188",
"attribution_windows":["default"]}]}`, without `values` on a campaign with no results, and the indicator `mixed`, also
without `values`, on some. `soleResult` accepts one entry with one value for at most one window, and not `mixed`.
`resultMetrics` sets `Results` and `ResultIndicator` from it, and `CostPerResultMicros` only when the cost names the same
indicator. Anything else leaves them out and keeps the rest of the read.
