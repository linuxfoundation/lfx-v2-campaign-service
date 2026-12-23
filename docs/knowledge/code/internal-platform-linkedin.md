---
type: "Go Package"
title: "internal/platform/linkedin"
description: "LinkedIn Marketing API client: OAuth2 dark-post campaigns (Campaign Group -> Campaign -> Dark Post -> Creative) with targeting, up-front validation, campaign status toggle, live analytics reads, ad-account discovery, budget reads and writes against the campaign's own dailyBudget/totalBudget fields through the same validator the create path uses, an identity-checked single-campaign read behind the settings readback, adoption and a send-once unitCost bid write, explicit create-time bidding whose objective follows the strategy (automatic WEBSITE_VISIT + MAX_CLICK + CPM, manual WEBSITE_CONVERSION + CPC/NONE/unitCost) unless the caller asks for automatic website conversions (WEBSITE_CONVERSION + MAX_CONVERSION + CPM, only with a conversion to associate) or a manual bid on website visits (WEBSITE_VISIT + CPC/NONE/unitCost), either automatic one optionally with a target cost sent as unitCost, where the create once sent no optimizationTargetType, a boost create whose one creative references an existing organization post read and checked before the campaign group (best-effort: a connection that cannot read posts lets LinkedIn's creative POST decide, then has the creative's author checked on read-back), and optional single-flight access-token refresh."
resource: "internal/platform/linkedin"
tags:
  - platform-client
  - linkedin
  - linkedin-ads
  - oauth2
  - go-package
  - metrics
  - account-discovery
  - token-refresh
timestamp: "2026-08-09T20:00:00Z"
---

# internal/platform/linkedin

Package linkedin provides a Go client for the LinkedIn Marketing API, ported
from the upstream TypeScript `linkedin-ads.service.ts` client. Credentials and
the full runtime config are injected via `NewClient`; the client never reads the
process environment or files.

Authentication is a Bearer access token; every request also sends the
`LinkedIn-Version` and `X-RestLi-Protocol-Version` headers required by the
Marketing API.

**API version.** `LinkedIn-Version` is `202611` (November 2026), named once as
`apiVersion` in `config.go` with no env override (no platform client here wires
its version from the environment). LinkedIn supports 202611 until November 16,
2027; the previous pin, 202602, sunsets February 15, 2027 (Marketing API
"Migrations", API Migration Status). The 202602 → 202611 Recent Changes audit
found no breaking change on any endpoint the package calls (#580); the header
test pins the literal so a future bump is a deliberate, audited edit. The live
probe of 202611 runs in dev after merge (dev follows main), and the next prod
release is held until it passes; rolling back is a one-line constant revert.

**Token refresh is OPTIONAL.** LinkedIn issues programmatic refresh tokens only
to approved Marketing Developer Platform partners, so `Credentials` may carry an
access token alone; `CanRefresh()` gates the whole path on `RefreshToken`,
`ClientID` and `ClientSecret` all being present, and a bearer-only connection
behaves exactly as it did before refresh existed.

**Every validator gates on the TRIMMED value, so padding is refused at the WRITE
boundary, never trimmed at the read.** `CanRefresh()` tests
`strings.TrimSpace(...) != ""`, so a stored `" client-id "` satisfies it and every
other presence check, while the store keeps the value verbatim — and the exchange
then fails at LinkedIn as `invalid_client` on every refresh, forever, with nothing
in the row looking wrong. Both write boundaries therefore REJECT surrounding
whitespace rather than canonicalizing it:
`validateLinkedInRefreshCredentials` (`internal/service/connection.go`, a 400) and
`validateConditionalGroups` (`internal/bootstrap/sysacct.go`, an install refusal).
The bootstrap site matters most: `requiredCredentialKeys[linkedin-ads]` is
`{"access_token"}` alone, so the refresh trio is reached ONLY through the
conditional-group loop, and the row it guards is the LF system account — the
fallback for every project with no connection of its own. Refusal is deliberate:
a credential is opaque to this service, so silently rewriting one would hide a
truncated paste.

**Both boundaries must also agree that SUPPLIED-BUT-EMPTY is a fault, not an absence.**
`validateLinkedInRefreshCredentials` counted only non-blank values, so `{"refresh_token": ""}`
scored `present == 0` — the arm meaning "all three omitted, a supported bearer-only
connection" — passed the all-or-none guard, and was stored. `CanRefresh()` then read the
blank as absent and the connection was bearer-only, while the operator had watched the field
be accepted and reasonably believed renewal was configured; they meet the same ~60-day expiry
the feature exists to prevent, with nothing reporting a fault. `present == 0` was carrying two
incompatible meanings — three nil pointers (legitimate) and supplied-but-empty (a defect) — so
nil and non-nil-but-blank are now distinguished rather than collapsed, and the blank case is
refused with its own message before the all-or-none verdict is reached. `sysacct.go` already
called this "a supplied key holding no credential" and faulted on it. **Two boundaries writing
the same trio must agree; one refusing while the other canonicalizes to absence is a difference
no operator can see until renewal silently never happens.** `fetchToken` also trims `ClientID`/`ClientSecret` as defence in
depth for rows written before those validators existed (`NewClient` already
trimmed `RefreshToken`). When refresh material IS
present the client exchanges it at LinkedIn's token endpoint before the access
token expires, coalescing concurrent callers single-flight (`tokenMu` is never
held across the network call) so N callers produce ONE exchange — the same
discipline as the google-ads and microsoft clients.

**A 401 that lands while a refresh is on the network poisons that flight (#180, fixed
2026-10-28).** `invalidateAccessToken` is unconditional — the 401 arms do not say which token
was refused — so it sets `tokenRefresh.poisoned` on any published flight as well as clearing
the cache. The leader writes the cache, checks the flag, sets `inflight.token` and tears the
flight down in ONE critical section (`fetchToken` returns the access token and expiry and no
longer caches it; it still adopts a rotated refresh token itself). A poisoned result is
neither cached nor handed out: waiters see a blank and re-lead exactly one fresh exchange.
Before this, an exchange that came back holding the just-refused value re-cached it for its
whole lifetime on the cached toggle/metrics clients. The price, pinned by
`TestRefresh_MidFlight401CostsOneReexchange`, is one extra exchange per mid-flight 401, the
same bound the unconditional clear already had for late 401s.

**The coalescing test needs a BARRIER, not a sleep.** Its assertion is a server-side
exchange COUNT of exactly 1, and that count has two possible causes: callers coalesced, or
callers arrived one at a time and each found the CACHE the previous one populated. A
`time.Sleep` in the handler cannot separate them — nothing forces the followers to arrive
during the leader's fetch, so under scheduler load a late caller observes the populated cache
and a NON-coalescing implementation reports 1 and passes. Demonstrated, not reasoned about:
with the `inflight` join deleted entirely and callers staggered past the leader's completion,
the sleep-based assertion still reported `exchanges == 1`.

A test-side arrival barrier — every caller signals a channel, the test waits for all N, then
releases the handler — does NOT close this. The signal is sent before the call, so it bounds
when callers START, not when they reach the cache check, and releasing the handler lets the
leader populate the cache while a straggler is still descheduled short of its own cache read.
Under the same join deletion with callers staggered past the leader, that barrier reported
`exchanges == 15` (the stragglers hit the warm cache) and, with enough stagger, `exchanges == 1`
— it passed its own negation exactly as the sleep did.

The barrier therefore signals from INSIDE `accessTokenValue`, under `tokenMu` and PAST the
cache read, through the nil-in-production `Client.pastCacheCheck` hook installed by
`withPastCacheCheck`. A caller that signals has provably already found the cache unusable, so
releasing the handler after the Nth signal orders the leader's completion strictly after every
caller's cache check and no caller can reach a warm fast path. Under the same deletion and the
strongest stagger it reports `exchanges == 25`. **A count that a cache can satisfy is not a
measurement of coalescing — and a barrier only rules the cache out if it sits past the cache
check.**

**No supported write persists an access-token expiry, and that is ENFORCED rather
than assumed.** `Credentials.AccessTokenExpiresAt` gates a branch in `token.go`
that reuses an injected access token instead of exchanging — dead while the field
is always the zero time, which it is for every API-written row, because
`design/connection.go`'s `linkedin-ads-credentials` declares no expiry attribute.
The bootstrap installer is the path that could falsify that: it folds every
supplied credential key and re-marshals it, and `linkedinCreds` is untagged, so
`access_token_expires_at` folds to `accesstokenexpiresat` and decodes straight
into the field. That matters because `invalidateAccessToken` clears only the
CACHE, never `c.creds` — sound only while the branch is dead. With an
operator-supplied expiry, a 401 on a revoked token invalidates the cache and the
next client re-serves the SAME rejected token from `c.creds`, attempting no
refresh until the timestamp passes; on the system row that disables LinkedIn for
every project without its own connection. `requireKnownCredentialKeys`
(`internal/bootstrap/sysacct.go`) refuses unsupported credential keys for exactly
this reason, so the branch's dead-ness is a checked property. Making the expiry
live is a schema and behaviour change, and it requires teaching
`invalidateAccessToken` to suppress the injected token too.

Because LinkedIn does NOT reset a refresh token's TTL when it is used, refresh
defers the 60-day access-token expiry but cannot remove the ~365-day deadline on
the connection itself; the client logs a warning inside the final 30 days —
**once per process per connection, not once per evaluation**. The dedupe is forced
by the client's lifetime rather than chosen: `internal/dispatch` builds a Client
PER DISPATCH and no access-token expiry is persisted, so every such client exchanges on
its first request and re-evaluates the window. Un-deduped, a 30-day window emits one
WARN per refresh-capable dispatch for a MONTH — a brief-level fan-out alone is one
per campaign. (Since LFXV2-3033 the toggle and metrics paths instead share a client
cached per connection row+version, so they re-evaluate once per cached client rather
than once per call; the fan-out is unaffected, and package scope is still required
because it must cover the SHORTEST-lived caller) — and thousands of identical lines is not a louder signal than one, it
is how the line gets filtered out and the credential dies silently anyway. State
therefore lives at package scope (`refreshExpiryWarned`), keyed on the CONNECTION ROW
ID (`Credentials.ConnectionID`, threaded from `resolved.connID`). The three fields
available before it each fail to identify a connection: `ConnectionLabel()` falls back
to a shared constant for unnamed connections, `ClientID` is the OAuth APPLICATION id
shared by every connection on one MDP app, and the runtime account id is empty on the
discovery path and CHANGES for one connection once an account is selected — so the
earlier composite key both MERGED distinct connections (the first to warn silenced the
others until restart) and SPLIT a single one (it warned twice). A row id does neither. `LoadOrStore` rather than check-then-set, since concurrent dispatches for one
connection race here. Narrowing the window was rejected (same per-operation shape,
bought by deleting the notice period the 30 days exist to provide); moving the
warning to a once-per-process sweep is the better long-term home but has no path to
live in this package, which never reads the database. A process restart re-arms it. A
credential that is expired and unrefreshable — including a mid-flight 401, which
revocation can trigger with no advance notice — fails CLOSED with the exported
`ErrCredentialsExpired`, naming the connection so an operator knows what to
re-authorize, rather than degrading into an unauthenticated call.

**A rejected token exchange is classified on the OAuth `error` code, not on status
alone.** A token endpoint answers 400/401 for both a dead refresh token and a wrong
application credential, and the two have opposite remedies, so `fetchToken` parses
RFC 6749 §5.2's `error`. Only the parsed code is matched against a local constant;
`error_description` is never read and no upstream byte reaches the message.

**All six §5.2 codes are handled, and they split THREE ways — by who can repair
them, not by taxonomy.** The codes are a CLOSED set, so enumerating them once means
only a body outside the RFC — or one that cannot be read — reaches a fallback.

| §5.2 code | sentinel | who repairs it |
| --- | --- | --- |
| `invalid_grant` | `ErrCredentialsExpired` | the MEMBER re-authorizes |
| `invalid_client` | `ErrApplicationCredentialsInvalid` | an OPERATOR corrects the stored pair |
| `unauthorized_client` | `ErrApplicationCredentialsInvalid` | an OPERATOR gets the app APPROVED (the pair is correct) |
| `invalid_request`, `unsupported_grant_type`, `invalid_scope` | `ErrTokenRequestRejected` | WE fix the service |

Exactly ONE code, `invalid_grant`, describes a dead grant: the RFC reserves it for an
authorization grant or refresh token that is "invalid, expired, revoked, does not
match the redirection URI ..., or was issued to another client", and that is the case
a member re-authorization repairs. A binary `invalid_client`-or-expired split sent
the other five to "re-authorize the connection" — advice that is actionable and
provably useless, and worse than no advice because the member repeats an
authorization whose result was never the problem.

**Correcting that produced a second, subtler version of the same defect, and the
three-way split is the fix.** Folding all five non-grant codes onto
`ErrApplicationCredentialsInvalid` is true in its negative claim — no member
re-authorization repairs any of them — but the positive claim does not follow. Only
`invalid_client` and `unauthorized_client` name the APPLICATION REGISTRATION, which is
something an operator stored and can go and correct. `invalid_request`,
`unsupported_grant_type` and `invalid_scope` name the REQUEST or the PROTOCOL: LinkedIn
refused the SHAPE of what this service constructed, so neither stored credential was
evaluated at all. Reporting them as an application-credential fault emits a
connection-repair 409 telling an operator their `client_id`/`client_secret` are wrong,
sending them to audit a correct configuration — the same actionable-and-useless remedy
one taxonomy level down. `invalid_scope` is the clearest case: this client sends **no
`scope` parameter at all** on a `refresh_token` grant, so there is no scope field on a
connection anyone could fix.

Those three therefore take `ErrTokenRequestRejected`, which reaches the caller as
`reason=token_request_rejected`. It is the only reason in the connection vocabulary
that points at this service rather than at the caller's configuration: the remedy is
"file a bug", and its message says so explicitly rather than naming any credential.
No sentinel here is wider than its name — each exists because a call site acts on it
differently.

**Retryability is a SECOND axis, independent of whether a credential is implicated, and a
token exchange that can never succeed must not be reported as inconclusive.** The classification
above answers "whose configuration is at fault"; it says nothing about "could a later attempt
work". Every token-exchange failure that matched none of the §5.2 codes used to carry only
`errTokenExchangeFailed`, and `VerifyAccountOrgReference` folds that into
`ErrOrgVerificationInconclusive` — which `TestLinkedinAds` reports as a platform it could not
reach. So a token endpoint answering `403`, `404` or `410`, or returning a `2xx` whose body yields
no usable token, sends the operator away to try again later, forever: that advisory is true of a
`429` and false of a `410`, and nothing about the connection would ever change to clear it. The
remedy the operator needs — re-authorise, or fix the field — is never named. That is the same
defect the whole path exists to close, reached by a different door.

`permanentTokenExchangeError` marks the subset that cannot succeed on a retry. Its `Is` answers
for TWO targets: `errTokenExchangeFailed`, so `SafeInconclusiveDetail`'s token-exchange branch
still fires and still describes the failure correctly, and `ErrTokenRequestRejected`, which does
the routing — `accounts.go`'s credential unwrap already tests for that sentinel, so the failure
leaves the inconclusive bucket and reaches the operator as a typed 500 with
`reason=token_request_rejected` through plumbing that already existed. No fourth sentinel was
invented; instead `ErrTokenRequestRejected`'s documented contract was WIDENED, here and in
`internal/domain`, to cover a token endpoint answering a status outside 400/401/408/429/5xx, a `2xx`
whose body yields no usable token, and a request this service could not build.

| token-exchange failure | retryable | sentinel |
| --- | --- | --- |
| request could not be built | no | `ErrTokenRequestRejected` |
| status outside `408`/`429`/`5xx` and not a parsed §5.2 code | no | `ErrTokenRequestRejected` |
| `2xx` with malformed JSON, or with an empty `access_token` | no | `ErrTokenRequestRejected` |
| `408`, `429`, any `5xx` | yes | `errTokenExchangeFailed` → inconclusive |
| response body unreadable, or over the size cap | yes | `errTokenExchangeFailed` → inconclusive |
| dial or transport failure | yes | `*tokenRefreshError` → inconclusive |

`408` joined the retryable half with the same fix that landed it in `googleads`, `microsoft` and
`reddit`: a `408 Request Timeout` is the endpoint, or an intermediary in front of it, giving up
waiting for the request, so nothing evaluated the credential and the same exchange can succeed on
a retry. Classified as permanent it reached the connection test as a typed 500 paging us for a
timeout, which the probe contract has always called inconclusive.

The retryable half is asserted in the SAME test table as the permanent half, so the two can never
drift apart silently.

**One sentinel can still owe two MESSAGES.** `invalid_client` and `unauthorized_client`
share `ErrApplicationCredentialsInvalid` correctly — both are permanent, both name the
application registration, both have the same owner — but they do not share a remedy, and
for a while they shared a message saying the stored `client_id`/`client_secret` "are wrong
or unknown to LinkedIn". On `unauthorized_client` that is false: the pair is correct and
the app simply lacks Marketing Developer Platform approval for the refresh-token grant. An
operator handed that text re-pastes a correct credential and never hears about the
approval. `applicationCredentialsError` therefore carries the §5.2 `Code` and selects the
message from it. The code is safe to render because it is matched against
`oauthAppFaultCodes` before it is stored, so only one of this file's own constants ever
reaches the field — no upstream free text travels with it. **A shared sentinel is a claim
about the OWNER, not about the remedy.**

**The fallback is a choice, not an accident.** An absent, non-JSON or unrecognised
code takes the EXPIRED arm. That asymmetry is picked because its failure mode is
self-correcting: if the guess is wrong the member re-authorizes, the real fault
resurfaces unchanged, and nothing was destroyed — whereas telling an operator their
application credentials are broken when a token merely aged out sends them auditing a
correct configuration. Note this is the opposite default from before the split, when
every unclassified 400/401 reached that arm by construction rather than by choice.

**Splitting the arm is only half the job: it must still be CLASSIFIABLE.** Every
consumer of this classification matches structurally (`errors.Is`), so an
`invalid_client` returned as a bare `fmt.Errorf` unwraps to nothing and is invisible
to all of them — it carries neither a reason sentinel nor `ErrConnectionNotUsable`
and falls through to the generic retryable 503, the same opaque surface the split
exists to retire. It is therefore its own typed error unwrapping to the exported
`ErrApplicationCredentialsInvalid`, and a refused token request its own typed error
unwrapping to `ErrTokenRequestRejected`. The dispatch layer (`linkedinExpiry`) re-tags
each with its own reason sentinel plus a STATUS sentinel — and the status sentinel is
**not the same for all three**. The two credential faults take `ErrConnectionNotUsable`,
whose consumers answer a caller-fault 4xx, because a human outside this codebase repairs
them. A refused token request takes `ErrServiceDefect` and a 5xx, because every
`ErrConnectionNotUsable` consumer answers "repair your connection" — a 409 on metrics,
toggle and adoption, a 400 on discovery — which for a request this service built wrongly is
the exact audit-a-correct-configuration remedy the split existed to retire. Tagging it
`ErrConnectionNotUsable` made the reason token visible only in a log while the RESPONSE
went on blaming the operator. **The reason sentinel and the status sentinel are separate
axes; getting the first right does not settle the second.** **`linkedinExpiry` and
`linkedinConnectionDefect` must list the same sentinels.** The predicate is what call
sites guard on, so a sentinel re-tagged by the first but missing from the second is
classified correctly and then never reached — which is exactly how `invalid_client`
was stranded on the generic arm before. No token, secret
or upstream body is ever logged or echoed into an error.

**A 401 answering a MUTATING request states two facts, not one.** "Reconnect this
connection" is the actionable half, but LinkedIn "reserves the right to revoke
Refresh Tokens or Access Tokens at any time", so a revocation can take effect
between LinkedIn committing a create POST and writing its response — which leaves
the create outcome genuinely UNKNOWABLE, the same position a mutating 5xx leaves
the caller in. `credentialsExpiredError` therefore carries `Method` and
`StatusCode` (never rendered by `Error()`; they exist only for classification),
and `createOutcomeAmbiguous` reads them under the SAME method gate the
`transportError`/`apiError` arms use. So a POST/PUT/PATCH/DELETE 401 is ambiguous
("a campaign group may exist — verify by name"), while a GET 401 created nothing
and stays a definite expiry. The PRE-SEND expiry arms (a known-past access-token
expiry, an expired refresh token, a rejected token exchange) leave both fields
ZERO, and a zero method is not a mutating method, so they stay definite failures
without a special case. Before this, the 401 arm discarded the in-scope method and
status, so a create cascade interrupted by a mid-flight revocation returned a clean
`(nil, err)` — the dispatcher took its `result == nil` arm, RELEASED the dispatch
claim, and a retry could orphan a second billable campaign group that nothing was
told to reconcile. Fail-closed is unchanged: the rejected request is still never
replayed inside the failing operation (see `invalidateAccessToken`).

**A 401 is classified on EVERY arm that can observe one, not only the arm that read
the body.** `doRequest` can leave a non-2xx response by three different exits — a
readable body, a body-read failure (a mid-flight reset after the status line), and a
body over `maxResponseBytes` — and the two unreadable-body exits return BEFORE the
status arm. `expiredCredentialsError` is therefore the single construction site all
three call: it returns `nil` when the status is not an expiry, so each arm uses it as
a guard ahead of its generic `apiError` return. The body argument is OPTIONAL (`""`
from the arms that never obtained one), because `isTokenExpiryResponse` uses
`serviceErrorCode` only as a positive signal and already treats an unparseable body as
an expiry — the 401 status alone is the operative signal. Concentrating it there is
what keeps the two halves inseparable: an unreadable 401 previously fell through to a
bare `apiError`, which (a) skipped `invalidateAccessToken`, leaving a token LinkedIn
had already rejected in cache for the next caller to replay, and (b) hit
`createOutcomeAmbiguous`'s `apiError` arm, whose status list covers only 3xx/429/5xx —
so a mutating POST answered 401 read as DEFINITE and released the dispatch claim, the
exact harm the method/status plumbing above exists to prevent. The `skipBody` (status
update) path is NOT exempt: its early returns are gated on a 2xx, so a non-2xx falls
into the same arms, and the cascade tunnels `PARTIAL_UPDATE` over POST. `metrics.go`'s
parallel request path shares the construction site for the cache-invalidation half; its
ambiguity classification is a no-op there because the method is a hard-coded GET, which
the method gate correctly keeps definite.

**Every error arm of `fetchToken` rebuilds its cause from CLASSIFICATION rather than
forwarding text**, because the token exchange is the one request whose body carries
`client_secret` and the refresh token and whose 2xx response carries the rotated refresh
token — and these errors persist into a campaign's `Steps`. The transport arm goes through
`redactHTTPDoError`, the body-read arm through `redactBodyReadError` (both preserving
`context.Canceled`/`DeadlineExceeded` for `errors.Is`), the non-2xx arm reports status only,
and the 2xx decode arm reports `malformed JSON (%d bytes)` rather than wrapping the
`encoding/json` cause. That last arm matters less than the others and is defence in depth
rather than a demonstrated leak: `json.UnmarshalTypeError` reproduces an out-of-range NUMBER
literal verbatim and unbounded, but a credential is not all-digits and any non-numeric byte
fails as a syntax error first, so no secret is expressible through it. It is redacted anyway
so the rule holds uniformly — `WithHTTPClient` accepts an arbitrary `RoundTripper`, which
makes both the transport error and the response it returns caller-controlled. The sibling
decode in `metrics.go` does the same for the same reason.

`CreateCampaign` builds the full sponsored-content hierarchy in
one call — Campaign Group (ACTIVE) -> Campaign (PAUSED) -> Dark Post
(`feedDistribution: NONE`) -> Creative — with targeting assembled from the
runtime config's profile (skills/groups/job-functions) and resolved geo URNs.
Cross-tenant org/account pairing fails closed. `GetCampaignMetrics` reads live
campaign analytics from LinkedIn's Ad Analytics API; the dispatcher's `ReadMetrics`
method implements the optional `service.MetricsReader` interface the orchestrator
discovers per dispatcher and delegates to this client method.

A deliberate divergence from the TS source is that geo resolution is a pure,
cache-only function (no network fallback). Beyond that, the Go port validates
strictly and fails BEFORE any permanent resource is created: budget minimums and
sub-cent/NaN/Inf; registration URL (absolute, http/https, real host); schedule
(malformed/past/reversed); event name and project (trimmed, length-bounded);
targeting facet URNs (numeric ids in the correct namespace); ad-account and org
ids (numeric); geo URNs; and the aliased `cloud-native` profile must exist for
`custom`. Find-or-create uses cursor pagination and propagates transient search errors
(rather than treating them as "not found") to reduce duplicates — including a response with no
`metadata` block, which on a NO-MATCH page is refused rather than read as exhaustion. That
refusal is the expensive half of the same guard: this walk's absence value is the licence to
create, so a dropped cursor envelope on an intermediate page would answer "no such campaign" for
a name sitting on a page never fetched, and the caller would create a DUPLICATE PAID CAMPAIGN.
A page that CONTAINS the match returns its id without consulting the envelope — the guard sits
after the element scan on purpose, because a hit is not an absence and no unread page could
change it. It is
best-effort and NOT atomic across calls: `CreateCampaign` re-POSTs every dark
post and creative on a repeat call, so this package does not itself guarantee
cross-call idempotency. Single-flight IS provided caller-side by the orchestrator's
per-(brief, platform) claim, but that claim is held until explicitly released and is
NOT reclaimed on a timer: a crashed holder strands it until a human acts, which
`StuckDispatchClaims` surfaces (see internal-dispatch.md). Provider-level idempotency
KEYS remain unimplemented (LFXV2-2665). A 429 (idempotent methods only) is retried
with bounded backoff.

`CampaignResult` carries `accountId` (LFXV2-3050), stamped in `buildResult` from the account the
create ran under, so the dispatcher's provenance guard can refuse a toggle or metrics read whose
connection has since been re-pointed to another sponsored ad account. Rows written before the
field existed stay checkable: the guard falls back to parsing the account out of `linkedInUrl`,
which `campaignManagerURL` builds as `/campaignmanager/accounts/<id>/campaigns[/<id>]`. See
`internal-dispatch.md` for the guard itself.

## Campaign status toggle

`UpdateCampaignAndCreativesStatus(ctx, campaignID, status)` pauses/resumes a campaign AND
cascades to its creatives, because CreateCampaign leaves creatives DRAFT (and the campaign
PAUSED) — activating only the campaign would not serve (a DRAFT creative never serves; a
creative's EFFECTIVE status is gated by its campaign). Ordering is STATUS-DEPENDENT so a
partial cascade never leaves paid delivery running: on ACTIVATE the creatives are lifted FIRST
(still gated by the paused campaign, so they can't serve yet) and the campaign is flipped
ACTIVE LAST — a creative failure then leaves nothing serving; on PAUSE the campaign gate is
flipped FIRST (delivery stops immediately) and the creatives paused after. Each PARTIAL_UPDATE
is `POST /adAccounts/{acct}/{adCampaigns|creatives}/{id}` (header `X-Restli-Method:
PARTIAL_UPDATE`, body `{"patch":{"$set":{"status"|"intendedStatus": …}}}`). Creatives are
DISCOVERED via the creatives FINDER (`GET /adAccounts/{acct}/creatives?q=criteria&campaigns=List(urn:li:sponsoredCampaign:{id})`,
`X-Restli-Method: FINDER` — LinkedIn persists only a creative count, not ids). Each finder id
(URN or bare-numeric) is normalized to its trailing numeric id and the URN is REBUILT from it,
so a malformed value (a suffix with `?`/`/`/percent-encoding/traversal) is rejected rather than
altering the request path; the URN key is then percent-encoded (`urn%3Ali%3A…`). A stuck/looping
cursor, the page cap, an element with no usable id, or a response carrying elements with NO
`metadata` block at all FAILS discovery rather than truncating. That last case matters because
an absent cursor envelope and an exhausted cursor decoded to the same empty token before
`linkedInMetadata` became a pointer, so a truncated walk reported itself as complete.
On a PAUSE a definite 400 on an in-review creative is tolerated (LinkedIn forbids pausing an
in-review creative; the campaign gate already stopped it). Any other failure after a first
successful mutation is a `partialCascadeError` (Unconfirmed). The narrower `UpdateCampaignStatus`
(campaign only) is retained as the building block. The account id is resolved+validated from
the runtime config (same as create); ids must be numeric. `IsOutcomeUnconfirmed(err)` exposes
the shared ambiguity classifier (and honors the `Unconfirmed()` behavioral interface) so a
caller can tell a maybe-applied outcome (including a partial cascade) from a definite rejection.
`doRequest` gained an optional per-call headers map to carry the `X-Restli-Method` header.

## Budget read and write (`budget_update.go`, LFXV2-2665)

LinkedIn's budget is **a pair of fields on the campaign**, not a separate resource:
`dailyBudget` and `totalBudget`, each `{"amount":"100.00","currencyCode":"USD"}` with the amount
a **two-decimal string** (`budgetWireDecimals = 2`). A campaign id therefore fully addresses its
budget, and there is nothing a budget can be shared with.

`ValidateBudgetAmount(amount, lifetime) (wire string, rounded float64, err error)` is the single
authority on what a valid LinkedIn budget is, and **the create path calls it too** — extracted
rather than copied, so the two cannot drift into disagreeing. It rejects non-finite and
non-positive amounts, rounds to the wire precision, refuses a sub-cent amount that would round
to zero at the API boundary, and enforces `minDailyBudgetUSD = 10.0` / `minLifetimeBudgetUSD =
100.0`. **The minimums are checked against the ROUNDED value, not the input** — `9.999` is sent
as `"10.00"` and so meets the $10 minimum; checking the raw float would refuse an amount the
platform accepts. The wire string it returns is what callers send verbatim.

**Every refusal it makes also wraps `ErrBudgetAmountInvalid`**, so a caller classifies the
refusal without matching on its text; `BudgetAmountReason(err)` returns the refusal's sentence
for a caller that needs to show one. The sentinel is attached through an `Unwrap` method rather
than a `%w` in the message: wrapping with `%w` would append the sentinel's own text to every
message and make the client-safe sentence indistinguishable from its chain — which matters
because the dispatcher hands exactly that sentence to an API client.

**A lifetime budget may carry a daily cap (#584).** `CampaignInput.DailyCapUSD` (zero for none)
is sent as the campaign's `dailyBudget` beside its `totalBudget`. `ValidateDailyCap(cap, total,
lifetime)` owns the rules:
- a cap exists only beside a lifetime budget;
- it obeys every daily rule, by running `ValidateBudgetAmount(cap, false)`, with the refusal
  prefixed "daily cap:";
- it may not exceed the lifetime total, compared with any finite positive total (even one under
  the lifetime minimum, which `ValidateBudgetAmount` refuses on its own).

`CreateCampaign` calls it before any POST, next to `ValidateBudgetAmount`, and passes the wire
string to `createSponsoredCampaign`. The edit-side twin `ValidateTotalCoversCap(total, cap)`
refuses a lifetime total below an existing cap. Both return `budgetAmountError`, so
`BudgetAmountReason` surfaces their sentence as a 400. The shape is not yet verified against a
live account (cs#579).

A capped campaign is sent on LinkedIn's continuous schedule: `runSchedule.start` and NO `end`
(Create and Manage Campaigns, Lifetime Pacing: "Use a Daily Budget and a Total Budget with a
Continuous Schedule"; since 2020 a total plus a daily budget on a fixed schedule is not
accepted). The end moves to the campaign group, which is shared by the event's campaigns, so
`ensureCampaignGroupCoversEnd` takes a `capped` flag and guards it (`group_capped.go`, ported
from Misha Rautela's #584 branch):
- capped and the reused group ends later, or never: refused with
  `ErrCampaignGroupScheduleConflict`; ending earlier, it is widened to exactly the campaign's end;
- before the FIRST widening write of any create, `findUnboundedCappedCampaignInGroup` searches
  the group's campaigns (`adCampaigns` `q=search` by group URN, fail-closed on an untrusted page
  or an element with no campaign id, which is what `null` and `{}` decode to) and refuses the widening when one carries both budgets and no end, skipping CANCELED, REMOVED,
  DELETED and PENDING_DELETION.

Before any write the refusal is a `PreflightRefusal` carrying `ErrCreateConfigInvalid`;
`CreateCampaign` returns it as `(nil, err)`. After this call's own write (another writer moved
the end past the campaign's in between) it is a plain error.

The sibling search only sees campaigns that exist, so a second create of the event could widen
the group between a capped create's check and its campaign POST. `CreateCampaign` therefore
holds `eventGroupLocks` (keyed on base URL, account and group NAME, since a group the create
makes has no id yet) from `findOrCreateCampaignGroup` through `createSponsoredCampaign`: within
the process, same-event creates run that span one at a time, and the next one's search sees the
campaign. A boost (#673) holds it on through `finishBoost`, so a same-name boost's creative
lookup cannot run while another's creative POST is in flight. It is a separate lock set from
`groupScheduleLocks` and always taken first. NOT
covered: a create on another replica in that window (LFXV2-2665), and a hand edit of the group
in Campaign Manager. Pinned by `group_capped_test.go` (including
`TestCreateCampaign_InterleavedCreatesCannotWidenUnderACappedCampaign`) and
`TestCreateCampaign_LifetimeBudgetWithDailyCap` (no `end`; an uncapped lifetime keeps it).

**A create may choose an existing campaign group (#1066).** `CampaignInput.CampaignGroupID`
(`campaign_groups.go`) replaces `findOrCreateCampaignGroup`: `checkChosenCampaignGroup` reads the
group before anything is created and refuses (`ErrCampaignGroupUnusable`, a PreflightRefusal) one
LinkedIn reports missing, one whose `account` is absent or another account's, one not ACTIVE,
PAUSED or DRAFT, and one starting after the campaign. `eventGroupLocks` is then keyed on the
group's own name, and the group is a reused one: `ensureCampaignGroupCoversEnd` and the
`group_capped.go` guards apply unchanged. A chosen group carries no brief id, so the campaign name
gets `" | " + briefShortID` instead (no brief id: refused before any request), and another brief's
campaign there is never found by name. `ListCampaignGroups` is the picker read; a page with no
`metadata` block fails it. The role gate counts every `campaignGroupId` spelling
(`anyKeyOccurrenceSet`), so a second key holding null cannot hide one. Pinned by
`campaign_groups_test.go` and `create_marketing_ops_linkedin_test.go`.

**An uncapped lifetime budget on a fixed schedule has a per-day floor (#633).** LinkedIn spreads
the total over the flight and needs $10 a day, so `ValidateFixedScheduleLifetime(total, startMs,
endMs)` (`budget_flight.go`) refuses a total under max($100, $10 × days) at wire precision. Days
are UTC calendar days from start through end inclusive (`flightDaysUTC`), which are the
campaign's own day boundaries because `toMs` sends UTC midnights. `CreateCampaign` calls it after
`validateSchedule` when there is no cap. `ValidateFixedScheduleLifetimeDates` is the
YYYY-MM-DD form the dispatch preflight uses, counting a begun start from now+startTimeBuffer, as `toMs` sends it. `GetCampaignBudget`
also returns `RunStartMs`/`RunEndMs`, so the budget write applies the floor to a campaign whose
schedule has an end. Pinned by `budget_flight_test.go`.

`GetCampaignBudget(ctx, campaignID)` reads the campaign under the resolved account
(`adAccounts/{acct}/adCampaigns/{id}`, numeric ids only) and returns a `CampaignBudget` carrying
`DailyBudget`, `TotalBudget`, `CurrencyCode` and `Status`, plus each field's own currency
(`DailyBudgetCurrency`, `TotalBudgetCurrency`): `CurrencyCode` prefers the daily one, so it says
nothing about the total's when both are present (#636). An **absent** field stays `nil`
rather than becoming zero — nil is what a caller reads as "this campaign does not use this
field" — while a field that is PRESENT but unparseable sets `AmountUnparseable` instead of
silently reading as absent; those are opposite facts and only one of them is safe to write
against. A response echoing a different campaign id is refused, and so is one echoing **no**
id (absent, `null` or `""`): it proves nothing about which campaign its fields describe, and an
absent `dailyBudget` would otherwise read as "this campaign does not use it". This matches
`GetCampaignSettings` on the same resource and the Reddit and X budget reads.

`UpdateCampaignBudget(ctx, campaignID, amount string, lifetime bool)` sends a single
`PARTIAL_UPDATE` setting exactly one of the two fields, with the caller's wire string passed
through untouched and `currencyCode` always `"USD"`. An amount that did not come from
`ValidateBudgetAmount` is refused at construction, naming the validator, so a caller that
formatted its own string cannot bypass every minimum. **The guard RE-RUNS the validator rather
than checking that the string parses as a number**, and requires the canonical wire form it
returns to equal the supplied string: a bare `ParseFloat` admits `NaN`, `1e2`, `100` and a
`"5.00"` daily budget against a published $10 minimum — precisely the amounts the guard exists
to stop — so it would have documented an intention rather than enforced one. The method is
EXPORTED, which is what makes "every caller goes through `ValidateBudgetAmount`" a convention
needing enforcement. The call returns **no body**, so the 2xx
itself is the confirmation; `IsOutcomeUnconfirmed` still separates a maybe-applied 5xx from a
definite 4xx.

## Campaign read, bid write and adoption (`campaign_settings.go`, `bid_update.go`, LFXV2-2665)

Sources: LinkedIn Marketing API "Create and Manage Campaigns" (li-lms-2026-09,
https://learn.microsoft.com/en-us/linkedin/marketing/integrations/ads/account-structure/create-and-manage-campaigns),
"Updated Marketing API Error Responses"
(https://learn.microsoft.com/en-us/linkedin/marketing/error-responses), "Create and Manage
Campaign Groups"
(https://learn.microsoft.com/en-us/linkedin/marketing/integrations/ads/account-structure/create-and-manage-campaign-groups)
and the error-handling guide
(https://learn.microsoft.com/en-us/linkedin/shared/api-guide/concepts/error-handling), all
consulted 2026-10-13.

`GetCampaignSettings(ctx, id)` is ONE `GET adAccounts/{acct}/adCampaigns/{id}` through
`doEntityGET` (single-entity, no Rest.li FINDER header, raw body kept). The body must pass
`identityjson.Check`, decode cleanly and echo the requested id; the `account` and `campaignGroup`
URNs must parse, and `status` must be one of the eight documented values — else the read is
unverifiable. Amounts (`unitCost`, `dailyBudget`, `totalBudget`) are parsed EXACTLY into
micro-units by `parseDecimalMicros` (string or number; sign, exponent, >6 significant decimals
or a value past int64 micro-units → unparseable, never rounded or wrapped); a budget object
PRESENT without an amount marks the budget unparseable. `runSchedule` epoch-ms → UTC instants. A **404 is (nil, nil) only
after `confirmAccountReadable`** answers 2xx naming the connection's account — LinkedIn documents
404 for restricted Ads access too. `Terminal()` is CANCELED/PENDING_DELETION/REMOVED (ARCHIVED and
COMPLETED can be revived). `ValidateCampaignID` and `ValidAccountID` require a positive int64
without a leading zero (`isPositiveLong`: the `^[1-9][0-9]{0,18}$` shape PLUS a `ParseInt`, as
`microsoft.ValidateCampaignID` does). The `resolve-linkedin-ads-campaign` Pattern is only the shape,
so the decoder is necessary, not sufficient — `internal/apivalidation` pins that the one class it
admits and the rule refuses is a 19-digit id past MaxInt64. `GetCampaignSettings` and
`UpdateCampaignUnitCost` re-check the resolved account id with `ValidAccountID`.
`AdoptedCampaignResult` builds the adopted row's blob, whose new `CampaignResult.Adopted` flag is
what the dispatcher's toggle and bid lever read.

**Bid.** `unitCost` is the campaign's bid ("amount to bid (for manual bidding) ... target cost ...
or cost cap"); `ManualCPC()` is costType CPC with optimizationTargetType NONE or
ENHANCED_CONVERSION — the two values the reference lists as keeping a campaign "in manual bidding
mode" (MAX_* is auto-bidding, TARGET_COST_PER_* target cost, CAP_COST_AND_* cost cap, always CPM).
**The create path sends costType CPC and no optimizationTargetType/unitCost**, which the schema
defaults to NONE and 0 — manual, and "if unitCost is 0, the campaign does not deliver"; whether
LinkedIn instead applies an objective-based automated default is unverified live, so the dispatcher
decides on the REPORTED value. `ValidateBidAmount` returns the wire string at whole cents (the create path sends it in USD; the bid write in the campaign's own currency, #821)
(the two-decimal wire form parsed back must EQUAL the requested float — no tolerance — so a
sub-cent amount is refused, never rounded; ≤ 1,000,000). `UpdateCampaignUnitCost` re-runs it,
then sends one PARTIAL_UPDATE `$set unitCost {amount, currencyCode}` under `withSendOnce`, where
the currency is the one the caller read off the campaign's current `unitCost` — its ad account's
(#821; it was always `USD`, and the dispatcher refused every other currency) — refused before
sending unless it is three upper-case letters, the context
opt-out that stops `doRequest` retrying a PARTIAL_UPDATE 429 — so a throttle returns as the 429
itself, which `createOutcomeAmbiguous` classifies unconfirmed (the budget write keeps its retry).
A definite 400 becomes `ErrBidAmountInvalid` only via `bidAmountRefused`: the FULL body
(`apiError.raw` — `Body` is cut at 400 chars) passes `identityjson`, decodes, its `status` equals
the HTTP status, and EVERY input error names `/Campaign/unitCost/amount` with
FIELD_VALUE_TOO_LOW/HIGH, CONDITIONAL_VALUE_TOO_LOW/HIGH or INVALID_VALUE_FOR_FIELD and
echoing a `decimalValue` (required, not optional) EXACTLY equal to the sent amount — compared as
rationals (`exactDecimal`, plain decimals only), never as float64, so `5.2500000000000001` is not
`5.25`. LinkedIn's text is never surfaced.

## Metrics read

`GetCampaignMetrics(ctx, accountID, campaignID, window)` is the platform-client helper behind
`dispatch.LinkedInDispatcher.ReadMetrics` — the dispatcher, not this method, is what satisfies
`service.MetricsReader` (the type-asserted, optional capability the orchestrator's live-read
metrics endpoint discovers per dispatcher — see `internal/service/orchestrator.go`); the two
signatures differ. `campaignID` is the BARE
NUMERIC id persisted by `campaignFromLinkedIn` (`trailingID` of the creation response's
campaign URN, not a URN) — this method builds the `urn:li:sponsoredCampaign:{id}` and
`urn:li:sponsoredAccount:{acctID}` URNs the Ad Analytics finder itself requires.

Conversions come from `externalWebsiteConversions`, which must be NAMED in the request's
`fields` list: LinkedIn returns only impressions and clicks by default, so an unrequested
metric comes back absent rather than zero. Unlike Google's and Microsoft's, the field is typed
`long` in the Ads Reporting schema and carries no fraction, so the running total is accumulated
in a local int64 for the WHOLE loop (keeping the exact overflow guard) and widened to the float64
the domain model uses exactly once, after aggregation — the same shape `CostMicros` uses. The
accumulator is deliberately NOT the `*float64` domain field itself: reading the running total back
out of it converts int64 to float64 and back on every element, and above 2^53 float64 cannot
represent every consecutive integer, so each round trip can silently drop increments and hand the
overflow check a value that is no longer the true sum. Separate booleans, not a non-nil pointer,
carry the presence state, so the nil-versus-measured-zero distinction survives without the
field doubling as storage.

The count is published ONLY when EVERY element carried the metric. One element omitting it
withdraws the whole total to nil, even if other elements reported values and even if the
omission is found after they were already summed — which is why the accumulator lives outside
the response field. Summing just the elements that carried the metric would hand consumers a
PARTIAL count labelled as a complete one: an element that omits the field followed by one
reporting `0` sums to exactly `0` while the clicks of BOTH elements still aggregate, so once
they clear `minClicksForConversions` the `no_conversions` rule fires HIGH against a campaign
whose real conversion count is unknown — the rule manufacturing its own finding. Treating an
absent element value as a zero addend is the substitution the pointer exists to prevent, and
it lands most often on exactly the responses where the field was never requested. This is the
same discipline `microsoft/metrics.go` applies with `convIncomplete`, where one blank
`ConversionsQualified` cell withdraws that report's entire total.

**Explicit conversions status (#175).** `nil` used to stand for two things — "LinkedIn did not
report the metric" and "LinkedIn reported it for part of the response" — and the documented
contract read nil as "the platform cannot report conversions", so an incomplete read of a
conversion-capable campaign looked like Meta. The adapter now sets
`model.CampaignMetrics.ConversionsStatus` on every read, and the total only with `reported`:

| Response | Status | Total |
|---|---|---|
| empty `elements` (an answered no-activity window) | `no_conversions` | none |
| every element carries the metric, zero clicks and zero conversions | `no_conversions` | none |
| every element carries the metric, otherwise | `reported` | the sum (a 0 is a measured 0 against real clicks) |
| some elements omit it | `incomplete` | none |
| no element carries it | `unavailable` | none |

An empty array is LinkedIn stating the campaign had no activity: the metric WAS asked for and
the window WAS answered, so it is neither `unavailable` nor `incomplete`. `no_conversions` does
not claim conversion was impossible (LinkedIn counts view-through conversions, and a zero-click
window that reports one is `reported`); it says a zero against zero clicks is not a finding. Before #175 it
materialised a non-nil zero; `no_conversions` says the same without publishing a 0 a consumer
could read as a finding. The `no_conversions` rule never fires on it: the rule reads only a
reported total (via `ReportedConversions`) and is also gated on
`Clicks >= minClicksForConversions`; `zero_delivery` covers a campaign that delivered nothing.
`TestGetCampaignMetrics_ConversionsStatusSeparatesEachCase` pins every row of the table.

The same Rest.li-vs-transport encoding split applies to the find-or-create name filter, and
`doRequest` handles it inline rather than by bypass. `restliEncode` produces the FINAL bytes
for a name embedded in a Rest.li literal — the COMPLETE query component via `url.QueryEscape`
with `+` rewritten to `%20`, the caller supplying the `(name:(values:List(` … `)))` syntax raw
— and `buildRawQuery` writes any parameter whose value came from `restliEncode` (the set is
`preEncodedParams`) to `RawQuery` verbatim. An enumerated escape list shipped first and missed
`&` and `#`, which truncate the query at the URL layer rather than inside the literal.
Both halves are load-bearing: `url.Values.Encode()` renders a space as `+`, which the
Rest.li parser reads as a
literal plus and rejects with `400 PARAM_INVALID`, while re-encoding an already-encoded value
turns `%20` into `%2520`, which matches a literally-different name and returns a
**clean-looking empty result set** — a false "not found" that drives a duplicate paid create.
Assertions about this encoding must read `r.URL.RawQuery`, never `r.URL.Query()`: the latter
percent-decodes, so a correct value and a bare one are indistinguishable through it.

The Ad Analytics finder (`GET /adAnalytics`) uses Rest.li 2.0 array/nested-object query
literals — `dateRange=(start:(day:D,month:M,year:Y),end:(...))`, `campaigns=List(urn:...)`,
`accounts=List(urn:...)` — that are not expressible through `url.Values.Encode()` (which would
percent-encode the structural parentheses/colons LinkedIn requires literally), so
`makeAdAnalyticsRequest` builds the raw query string directly and bypasses `doRequest`'s
flat `map[string]string` param model entirely, going through a dedicated
`doAdAnalyticsAttempt` GET path instead. It reuses the client's existing 429 retry policy
(`parseRetryAfter`/`retryBaseDelay`/`maxRetryWait`/`sleepCtx`), the same as `doRequest`'s
idempotent-method retry rule. **UNVERIFIED ASSUMPTION**: the finder name (`q=analytics`),
`pivot=CAMPAIGN`, and `timeGranularity=ALL` are LinkedIn's documented Ad Analytics contract,
flagged in code but not yet verified against a live Marketing API account.

The response's `elements` field is decoded via a `*[]AdAnalyticsElement` pointer so a
missing/null field (malformed response — empty body, `{}`, `null`) is distinguishable from an
explicit `{"elements": []}` (genuine zero activity in the window): a nil pointer is a decode
error, never silently reported as zero metrics. Spend (`costInLocalCurrency` since #821 — the ad
account's own currency, the unit the account monitor and the audience read report; it was
`costInUsd` before — a decimal returned as a JSON string representing a BigDecimal) is parsed with `big.Rat`, NOT `strconv.ParseFloat`: a
BigDecimal can carry more precision than float64 holds, so a float parse would round the
value twice. `decimalCostToMicros` multiplies the exact rational by 1e6, rounds — not truncates
— to the nearest integer, and rejects the result unless `big.Int.IsInt64` confirms it fits,
so an out-of-range spend is an error rather than a silently wrapped micro value.

`dateRangeForWindow` anchors both `this_month` and `last_month` off the first-of-month date
rather than `AddDate(0, -1, 0)` on today's day-of-month, since `time.AddDate` silently
normalizes an invalid day (e.g. subtracting a month from the 31st) into the following month —
that would otherwise shift both windows' boundaries on 29th/30th/31st-of-month days.

## Ad-account discovery

`ListAdAccounts` (`accounts.go`) enumerates every ad account the client's access token can
reach, so a connection that holds only credentials — or one being re-pointed at a different
account — can ask which accounts are available. The request is `GET /adAccounts?q=search`
with the `search` criteria OMITTED, which LinkedIn documents as returning every account the
caller has access to; no account id appears anywhere in the path or parameters, which is what
makes it callable before an account has been chosen. `newAccountsClient` in the test builds a
client with a deliberately ZERO `RuntimeConfig`, so a future edit that starts consulting a
configured account fails in the test rather than in production.

The two required headers cost nothing here: `doRequest` already sends `LinkedIn-Version` and
`X-RestLi-Protocol-Version: 2.0.0` on every call. Nor is there a no-`elements` guard in the
walk beyond a defensive nil check — `doRequest` already fails any GET whose body cannot prove
a result set. Restating either contract locally is exactly the drift risk the id check below
avoids.

**Two health axes, kept apart.** An ad account's lifecycle `status` (ACTIVE, CANCELED, DRAFT,
PENDING_DELETION, REMOVED) and its `servingStatuses` array answer different questions and can
disagree: an ACTIVE account on BILLING_HOLD is perfectly bindable but will not spend. So
`Active()`/`StatusLabel()` report the lifecycle and `Servable()`/`ServingHolds()` report the
serving state, rather than collapsing into one verdict that would either hide a usable account
or promise one that cannot serve. `Servable()` is an ALLOW-LIST — exactly `["RUNNABLE"]`, and
not a test account — so an absent or unrecognized value reads as "not confirmed servable"
rather than as healthy. The test-account term is not redundant: LinkedIn reports `RUNNABLE` on
test accounts, because they *are* runnable in the sense that field means, while a campaign
bound to one never serves. Without it, a picker built on `Servable()` would present a test
account as the one healthy choice — the most misleading answer available to it.
`ServingHolds()` stays empty in that case, which is how a caller tells "held" from "unknown". An absent lifecycle `status` is likewise not a claim either way: not `Active()`, and no label.

`test` accounts are surfaced through the `Test` field rather than filtered. A test account
never serves and never bills, so binding a real campaign to one produces a campaign that
silently does nothing — but a developer wiring up an integration is looking for precisely that
account, so the honest move is to show it and say what it is — surfaced, but never reported
as servable. Same reasoning applies to
canceled, draft and held accounts: this feeds a picker, and dropping a user's only account
answers "your token reaches no ad accounts" about an account sitting right there.

**Fail, do not truncate.** A repeated page cursor, an ABSENT `metadata` block, and the page cap
(`adAccountPageSize` x `adAccountMaxPages`) all return an error rather than the accounts
collected so far, because a short list is indistinguishable from a complete one at the boundary
and the caller acts on the absence. The metadata case is the least obvious of the three: a
response carrying `elements` but no cursor envelope decodes to an empty `nextPageToken`, which
reads exactly like exhaustion, so the walk stops and reports a partial enumeration as complete.
The field is therefore a POINTER — absence has to be representable before it can be rejected.
The cap is 20 pages, far tighter than `maxListPages`: that constant exists so a
find-by-name survives a server-side filter the API may ignore, and discovery has no filter to
be ignored, so a walk that long means something is wrong rather than that the collection is
large.

**The cursor is echoed back byte for byte**, and is one of the few strings in this walk that
is NOT trimmed. It is an opaque server token, so trimming can request a different page than
the one offered; worse, a token consisting only of whitespace would trim to `""`, read as
exhaustion, and return page one alone as the complete account list — the same false absence
the guards above exist to prevent, arriving through the pagination door instead. The two
older cursor walks in `client.go` (creative discovery, find-by-name) already preserve the
exact value. Trimming belongs on human-entered fields such as the account NAME, not on
anything the server minted.

The id check reuses `accountIDRE` from `targeting.go` — the same regexp a configured account
id is validated against — rather than restating `^[0-9]+$`. An account this walk offers must
be one the client will later accept, and a second copy of that contract could drift into
offering ids that fail at bind time. An unusable id fails the WHOLE walk rather than skipping
the row: a response shape that far from the documented one is not the response we think it is,
and the rest of it is not trustworthy either.

## Org/account reference verification (LFXV2-2665)

`CreateLinkedinAds`/`UpdateLinkedinAds` (`internal/service/connection.go`) persist a
caller-supplied `org_id` with no upstream check at write time — a manually mistyped org id is
otherwise undetectable until it silently breaks a campaign create. `AdAccount.OrgID` and
`Client.VerifyAccountOrgReference(ctx, accountID, configuredOrgID) error` close that gap using a
signal `ListAdAccounts` already decodes: `adAccounts`' optional `reference` field, an
account-only URN LinkedIn returns by default — `urn:li:organization:{id}` when the account is
sponsored by an organization, `urn:li:person:{id}` for a personal account, or absent.
`referenceOrgID(reference string) string` (`accounts.go`, reusing `orgIDRE` from
`targeting.go`) extracts the numeric id from the organization form and returns `""` for
anything else (person-scoped, malformed, or absent) — a person-scoped reference carries no org
signal to check, not a signal that disagrees.

`ListAdAccounts` and `VerifyAccountOrgReference` both delegate to a shared private helper,
`walkAdAccountPages(ctx, visit)` (there is no single-resource `GET /adAccounts/{id}` —
`doRequest`'s GET path requires an `elements` envelope, i.e. only the list/search response
shape). `visit` is called once per page and can return `done=true` to stop the walk early;
`ListAdAccounts` never does — it keeps its own "every account or an error" contract — but
`VerifyAccountOrgReference` stops the walk on the FIRST page that carries `accountID`, rather
than scanning every page `ListAdAccounts` would have collected. This matters because the two
callers have different needs: `ListAdAccounts` must enumerate everything, while
`VerifyAccountOrgReference` only needs the one account, as early as possible — and stopping
early is not just an optimization. A confirmed match or mismatch found on an early page must
not be undone by a LATER, unrelated page then failing; before this walk stopped as soon as the
target was found, a mismatch found on page one could be discarded by a page-two failure and
silently reported as an unreachable platform to retry, burying a mismatch already proven (see
[`docs/knowledge/log/2026-09-23-LFXV2-2665-linkedin-org-verify-early-exit-and-log-detail-fix.md`](../log/2026-09-23-LFXV2-2665-linkedin-org-verify-early-exit-and-log-detail-fix.md)). Follows the same
fail-closed-only-on-a-CONFIRMED-fact discipline as `resolveOrgID` (`targeting.go`): an
empty or person-scoped reference on the account is INCONCLUSIVE (`nil` — LinkedIn has nothing
to compare against), and it is the ONLY inconclusive `nil`, which is what makes the "`nil` means
exactly two things" claim across the bundle true. `account.OrgID != configuredOrgID` is one
CONFIRMED-fact case and returns an error; `accountID` never appearing anywhere in a walk that
completed without error is the other — a complete walk that never saw the target means this token
genuinely cannot reach the configured account, not that the walk merely missed it.

A stored `accountID` that fails `ValidateAccountID` or a configured org id that fails `orgIDRE` —
non-numeric, the empty string included — is a THIRD confirmed-fact case, and is
refused BEFORE the walk runs — no request is made, because the verdict follows from the stored
value alone. An absent id is deliberately one of these rather than an early `nil` return: a
stored pairing that is half-absent is not a pairing, and campaign creation on it cannot succeed. It was previously treated as inconclusive on the grounds that a non-numeric value
can never be the DIFFERENT organization a confirmed disagreement requires. That reasoning
answers the wrong question: it is sound about *mismatch*, but `orgIDRE` is this client's
configuration invariant, and `resolveOrgID` refuses the very same value because it cannot build
a valid `urn:li:organization:<id>` — so such a connection is already guaranteed to fail campaign
creation, and `TestLinkedinAds` — under the `ok` contract of the time, which reported an
inconclusive walk as `OK: true` — was calling it healthy. The error deliberately does NOT
describe it as a mismatch: the value never was a comparable org id, and naming a "different
organization" would send an operator hunting a tenant mixup instead of fixing a malformed field.

A non-authentication failure of the walk ITSELF (a pre-send connection failure, a mid-flight
transport error, a `429`, a `5xx`, the page cap on a very large token) is a distinct,
NON-CONFIRMED outcome that is not a verdict: it proves nothing about the pairing either way, so it is wrapped in the exported sentinel `ErrOrgVerificationInconclusive` rather than
returned as a bare error — callers must not fold "the check could not run" into the same bucket
as a confirmed contradiction (see `TestLinkedinAds` below, which reports these two outcomes
differently). A credential or authorization failure surfacing during that same walk — expired or
invalid credentials, an application-authorization rejection, or ANY `4xx` other than `429` — is
NOT folded into this inconclusive bucket: LinkedIn received the request and refused it on the
merits, so it will not start succeeding on its own. Calling that an incomplete walk would answer
"try again later" for a permanently broken cross-check forever — `OK: false` either way, since an
inconclusive outcome is not a healthy one, but an advisory inviting a retry rather than a verdict
naming what to repair. `429` is the one exempt status — a rate
limit genuinely says nothing about the pairing — and `5xx` likewise stays inconclusive.

Those refusals do not all mean the same thing, and the split is **by who can act on them**, which
is why the non-`429` `4xx` escape has two arms rather than one:

- **`403` → a confirmed verdict.** LinkedIn evaluated THIS token against its own authorization
  rules and refused it. That is a fact about the connection, so it carries
  `ErrOrgVerificationFailed` and the operator sees it.
- **Every other non-`429` `4xx` (`400`, `404`, …) → `ErrAccountDiscoveryRejected`.** LinkedIn
  refused the request THIS SERVICE built. The discovery call is
  `GET adAccounts?q=search&pageSize=…` and embeds **neither the stored account id nor the
  configured org id** — so a refusal of it cannot be a verdict about the pairing, and reporting one
  sends an operator to audit a connection that may be perfect. `internal/dispatch` converts this
  sentinel to `domain.ErrServiceDefect` wrapped alongside `domain.ErrAccountDiscoveryRejected`,
  which answers a typed 500 and logs `reason=account_discovery_rejected` — a defect routed to the
  only party who can fix it. It is exported precisely because that conversion happens in another
  package: callers test it with `errors.Is(err, ErrAccountDiscoveryRejected)`.

Everything not folded in is returned unwrapped instead.

The error wrapped by `ErrOrgVerificationInconclusive` is not safe to log verbatim: it can be a
`*transportError` whose `Error()` renders the underlying `*url.Error` via `%v`, including the
full LinkedIn request URL and any query parameters (e.g. a pagination cursor). Exported helper
`SafeInconclusiveDetail(err) string` classifies it into a fixed string instead (a pre-send
connection failure, a mid-flight transport failure, an HTTP status code from an `*apiError`, or a
generic completeness-guard failure) with no request- or response-derived text. Its FIRST branch is
the **token exchange**: a failure there means the discovery request was never built, let alone
sent, so every later branch would describe a response that does not exist. It is detected by TYPE
(`*tokenRefreshError`, or `errTokenExchangeFailed` — an internal no-text tag `fetchToken` attaches
to its otherwise-unclassified failures, wrapping rather than replacing the cause so `errors.Is`
still answers for the credential sentinels underneath). The three credential sentinels never reach
this helper at all — they are kept out of the inconclusive bucket entirely — so this branch is for
the REST: an unreachable token endpoint, a `5xx` from it, an unreadable body. The pre-send
branch is checked next and separately: `doRequest` deliberately does not wrap a pre-send dial
failure as a `*transportError` — that type means "may have been sent" — so a plain network
outage, the most common real cause of an inconclusive walk, would otherwise fall through to the
completeness-guard string and tell an operator to inspect a response that was never received.
The helper exists for callers — currently only `TestLinkedinAds`'s own server-side advisory
log — that want SOME diagnostic detail without risking a leak.

The sentinel itself does not cross into `internal/service`: `internal/dispatch`'s
`VerifyAccountOrg` converts it to `domain.ErrOrgVerificationInconclusive`, attaching only
`SafeInconclusiveDetail`'s fixed string and DROPPING the original chain, so the service layer
classifies without importing this package and the redaction is a property of the domain sentinel
rather than a convention each caller must remember.

The CONFIRMED verdicts carry a marker of their own, `ErrOrgVerificationFailed`: the two shape
guards, the `403` arm of the `4xx` escape, the not-found return and the mismatch. The escape's
OTHER arm is deliberately excluded — a rejected request is not a verdict — and
`accounts_test.go` asserts that direction explicitly rather than only the positive one. It is attached
through a small unexported error type whose `Error()` forwards to the wrapped error and whose
`Is` answers for the sentinel, so the marker adds NO text — the verdict's own sentence is the
whole value, and the service renders it behind its own prefix. `internal/dispatch` converts it
to `domain.ErrOrgVerificationFailed`, which is the allowlist `internal/service` checks before
echoing an error's text into an operator-visible message; a class that arrives there without
the marker gets fixed text and a log line instead of inheriting the echo. The credential
escapes and the inconclusive wrap are deliberately NOT marked — they are classified by their
own sentinels — and `accounts_test.go` pins both directions.

This is wired into exactly one place: `TestLinkedinAds`'s connection-test RPC (see
[internal-service.md](internal-service.md)'s "LinkedIn org/account pairing verification"
section for the service-layer half). `CreateCampaign` and every other LinkedIn path are
untouched.

## Dispatch adapter (internal/dispatch)

The `internal/dispatch` linkedin adapter (see [internal/dispatch](internal-dispatch.md))
interprets a single OAuth2 accessToken; it builds RuntimeConfig from the connection's
AccountID + `org_id` (must be the NUMERIC org id) plus caller-supplied targeting profiles
from config.

It implements `StatusToggler` and CASCADES: its create leaves the campaign PAUSED and its
creatives DRAFT, so a full ACTIVATE must lift the creatives too (a DRAFT creative never
serves, and a creative's EFFECTIVE status is gated by its campaign).
`UpdateCampaignAndCreativesStatus` PARTIAL_UPDATEs the campaign status, DISCOVERS the
creatives via the creatives FINDER (LinkedIn persists only a creative count, not ids), and
PARTIAL_UPDATEs each creative's `intendedStatus`. On a PAUSE, a definite 400 on an
in-review creative is tolerated (LinkedIn forbids pausing an in-review creative) — the
campaign is already the effective gate.

## Account-monitor read

`monitor.go`'s `ListAccountCampaigns` backs the
`GET .../connection-linkedin-ads/account-monitor` endpoint, ported from the LFX One
BFF's `linkedin-ads.service.ts`. The client reads the WHOLE ad account; since #581 the
orchestrator reduces that to the project's own recorded campaigns (`MonitorScopeForAccount`)
before rules and totals, and the dispatcher resolves the credential through
`resolveLinkedInMonitorCredentials` (the project's own connection on its account, else the LF
system row's default account or a grant) — see
[Account-Monitor Endpoints](../architecture/account-monitor-endpoints.md) for the
credential-scoping, the rule engine
(`internal/service/rules/monitor_linkedin.go` — the BFF's `MED`/`MEDIUM` sort-map
mismatch is NOT ported, items order through the shared `priorityRank`,
`linuxfoundation/lfx-self-serve#3018`; and its low-CTR rule no longer excludes a 0%
CTR, the worst case of the very condition it detects, now that an impressions floor
separates that from an unserved campaign), and the days-1-ending-today window
convention this dispatcher shares with Google/Reddit/Meta's monitor reads.

The monitor's Ad Analytics read asks for `costInLocalCurrency` (the account's currency, the one
its budgets are in) — as the single-campaign metrics read and the audience read do since #821 —
so `AccountCampaignRow.Spend` and the budgets share one currency on any account. It also projects
`oneClickLeads` and `oneClickLeadFormOpens` (#820) into `AccountCampaignRow.Leads` /
`LeadFormOpens`, nil when the element omits them, reports a negative, or the campaign had no
activity; the single-campaign metrics read projects the same two and publishes each total only
when every element carried it (`leadCounter`). Since #931 it also projects `videoViews`,
`videoCompletions`, `landingPageClicks`, `totalEngagements`, `documentFirstQuartileCompletions` and
`documentCompletions` (13 fields in all, within the finder's 20-metric limit) into
`AccountCampaignRow.Engagement` (`model.LinkedInEngagement`), each read by `wholeCount`, which matches the number's text
(digits, optionally `.0…`), so no float rounding can make a fraction a count: nil when
the element omits it or reports a null, a negative, a fraction, an exponent or a non-number, so an odd value
costs only that count, never the read. The per-creative read (`creative_performance.go`) shares
the field list and the decode. It also
projects `pivotValues` by name: at LinkedIn-Version 202611 the finder returns only projected
fields, and without it every row arrived with no campaign URN and the whole read failed to decode
(prod v1.0.38, #580).
`ListAccountCampaignsWithCurrency` is the same read plus that currency for the monitor's
`currency` field, from the `currencyCode` on every `dailyBudget`/`totalBudget` in the campaign
list (`budgetCurrencies`): the code when every budget names the same well-formed one, else `""`.
Two different codes also set `PacingUnknown` on every row whose budget named one. Each page is
checked with `identityjson` and decoded element by element (`monitorCampaignElement`), each
`currencyCode` RAW: an untrusted page withholds the currency, and an untrusted element or a code
that is `null` or not a string also sets that row's `PacingUnknown`; rows are never dropped for
it. No extra request. `ListAccountCampaigns` wraps it and drops the currency. See
[Account-Monitor Endpoints § Currency](../architecture/account-monitor-endpoints.md#currency).

**Spend before the window (#636).** When the list holds a lifetime budget with a daily cap and no
end date that started before the window, `fillSpendBeforeWindow` makes ONE more account-level
analytics read, from the earliest such start through the day before the window, and sets
`AccountCampaignRow.SpendBeforeWindow` on those rows (0 for one absent from the response). The
rules pace that campaign's window against what remains of its total, so the window that spends
its last dollars no longer reads as underspending. A remainder under a tenth of the daily cap
counts as spent (LinkedIn stops a lifetime budget a little short of its total, for example
$999.70 of $1,000), and a spent total gives unknown pacing rather than 0% underspending. The read
is best-effort: a failure is logged and leaves the field nil, and the rules fall back to the whole
total.

**Reach (#931, off).** `reach.go`'s `FillAccountReach` (pivot=CAMPAIGN, filtered by the account)
and `FillCreativeReach` (pivot=CREATIVE, filtered by the campaign and the account) each make ONE
more Ad Analytics call projecting `approximateMemberReach,pivotValues` over the rows' own window,
and set `Engagement.Reach` and `Frequency` (impressions / reach, nil when reach is 0) through
`LinkedInEngagement.SetReach`. The dispatcher calls them only when `LINKEDIN_ADS_REACH_ENABLED` is
exactly `"true"`, and the creative read calls it last, after the currency. The call has its own
5-second timeout (`sideReadTimeout`) inside the caller's deadline, so a slow answer delays only reach.
No call is made for a window over LinkedIn's documented 92-day reach limit. A
response that repeats a key, offers a next page, reaches the 15,000-element ceiling, or has an
element naming other than one pivot value of the read's type, or one twice, is refused whole.
Best-effort like the spend before the window: a failure or refusal is logged and leaves reach and
frequency nil; an element with an absent, null, negative or fractional reach leaves that row's nil.
The call and its checks are `side_read.go`'s `readSideCounts` / `decodeSideCounts`, shared with the member counts.

**Member counts (#1008, off).** `member_counts.go`'s `FillAccountMemberCounts` and
`FillCreativeMemberCounts` read `memberFollows` and `memberProfileClicks` (202610, some ad types
only) in ONE more side read each, on reach's pivots, filters, window, timeout and refusal rules
(no 92-day limit), and set `Engagement.MemberFollows` and `MemberProfileClicks`. Their own call,
not the main projection, because one field LinkedIn rejects fails a whole Ad Analytics read. The
dispatcher calls them only when `LINKEDIN_ADS_MEMBER_METRICS_ENABLED` is exactly `"true"`. A
failure leaves both nil; a value that is not a measured count leaves that row's nil, never 0.

**Creative counts (#693, off).** `monitor_creatives.go`'s `FillCreativeCounts` sets
`AccountCampaignRow.CreativeCount` on the ACTIVE, trustworthily read rows from the creatives finder
(`q=criteria`, 50 campaigns per `campaigns=List(...)`, at most 20 calls per read, pages included),
attributing each creative by the `campaign` its element names. The dispatcher calls it only when
`LINKEDIN_ADS_MONITOR_CREATIVES_ENABLED` is exactly `"true"`. Best-effort like the spend before the
window: a failed, untrusted or incomplete listing leaves its chunk nil (unknown), and the rules
raise "No ad creatives" only on a read zero. A campaign row whose list element identityjson refused
(`identityUntrusted`, set with or without a budget) is never asked about, since its id and status
may be the last of a repeated key. A failed read logs a fixed `reason` token and the HTTP `status`,
never the error: the credential tokens are `unusableConnectionReason`'s.

**Creative review (#874).** `countCreativesByCampaign` also decodes each finder element's `review`,
`isServing`, `servingHoldReasons` and `intendedStatus` as raw JSON (`creativeReviewFields`), so a
field of an unexpected type never fails the count; `monitor_creative_review.go`'s `creativeStatus`
maps them to `model.LinkedInCreativeStatus` (stable lower-case values beside the raw ones, only enum
tokens passed on) and `summarizeCreativeReview` sets `AccountCampaignRow.CreativeReview` on every
row given a non-zero count. Fields and enums are the Creatives API's at li-lms-2026-11.

`LinkedInDispatcher.VerifyAccountOrg(ctx, projectID, platform)` implements another optional
capability, `OrgReferenceVerifier` (`internal/service/orchestrator.go`) — LinkedIn is the ONLY
adapter that does, since it is the only platform with an upstream signal to check (see "Org/account
reference verification" above). It is the connection-test endpoint's per-project READ, so it resolves through
`resolveLinkedInOwnedDiscoveryCredentials` (`d.creds.resolveOwned`, no LF system fallback) rather
than the way `Dispatch` resolves (`d.creds.resolve`) — the forced-system fallback is a create-time
convenience, and honoring it here would let a connection-test on a project with no LinkedIn
connection of its own silently verify the LF SYSTEM row's pairing instead of reporting that the
project has nothing to test. It builds the client through the shared `linkedinCredentials` helper
(carrying the refresh token and connection identity, same as `ListAccounts`/
`ListAccountCampaignMetrics`) rather than a bare access token, so a connection whose access token
has aged out but still has refresh material is not misreported as failed, and an expired credential
is attributed to the connection row that owns it (`res.systemScoped(linkedinExpiry(...))`).
Missing `accountID`/`org_id` is still checked explicitly, because verifying a pairing needs both
ids present and the discovery resolver only requires the credential to be otherwise usable.

## Audience read (`audience.go`, LFXV2-2665)

`GetAudienceInsights(ctx, accountID, window, campaignIDs)` backs `get-linkedin-ads-audience` — see
[LinkedIn Audience Insights](../architecture/linkedin-audience-insights.md) for the endpoint,
trust boundary and error mapping. It reuses this package's Ad Analytics plumbing rather than a
second transport: `dateRangeForWindow` (so its windows are exactly the metrics read's, and
`yesterday`/`last_14_days` are `ErrUnsupportedWindow`), `restLiDate`, `decimalCostToMicros`,
`authorizedAttempt`, the redacted transport errors and `expiredCredentialsError` — through
`getAdAnalyticsRaw`, a single-attempt GET that returns the bounded 2xx body (the account
monitor's discipline: no 429 backoff inside a 20s read, no upstream body on `apiError`).

One `q=analytics` request per (pivot, campaign) — `pivot=MEMBER_JOB_FUNCTION`,
`MEMBER_SENIORITY`, `MEMBER_INDUSTRY`, `MEMBER_COMPANY_SIZE` or `MEMBER_COUNTRY_V2`, with a
`campaigns` facet naming that ONE campaign URN and an `accounts` facet of the bound account
(`accountID` is held to `ValidateAccountID` first), because LinkedIn campaign ids are unique only
within an ad account. The multi-pivot `q=statistics` finder cannot be used: its documented `pivots`
enum has no MEMBER_* value. An Analytics element carries only the demographic value, so
attribution comes from the per-campaign request; each element must carry exactly one
`pivotValue`, never a campaign URN. The answers are summed per value in `GetAudienceInsights`. At
most `MaxAudienceCampaigns` (10) campaigns, so at most 50 requests, run `audienceConcurrency` (5)
at a time through an `errgroup.WithContext` whose first failure cancels the in-flight requests;
queued tasks check the context before sending, so they never reach LinkedIn. `pivotValues` is named
in `fields` explicitly, as LinkedIn's documented fields list and its MEMBER_* samples show; the
400 `monitor.go` records is for the legacy singular `pivotValue`.

Decode is fail-closed: `identityjson.Check` on the raw body first (a repeated `elements` key
would otherwise decode as an authoritative empty answer), `elements` as a pointer, counters as
`json.RawMessage` so an ABSENT key reads 0 while an explicit `null` is refused, integers only
and non-negative, clicks with zero impressions refused (the metrics read's guard), `costInLocalCurrency` only as a string, the demographic value held to a charset and —
for the four pivots LinkedIn's URN-resolution table names — to its URN type, a value
repeated within one (pivot, campaign) answer refused, int64 overflow refused, a `next` paging link or a response at the
documented 15,000-element ceiling refused. Errors never echo upstream values (lengths only).
Scope is validated before any request: canonical ids (`ValidateAudienceCampaignID`,
`^[1-9][0-9]{0,18}$`), duplicates collapsed, at most `MaxAudienceCampaigns` (10 — a local bound
on request count, not a LinkedIn limit).

See [internal/platform/linkedin](../../../internal/platform/linkedin).

## Stored creative images (`images.go`)

`CreativeVariant.ImageAssetID` names a stored image supplied in `CampaignInput.Images`. It is
mutually exclusive with `ImageURN`. `CreateCampaign` validates the image up front with
`ValidateImage` (PNG/JPEG, at most `MaxImageBytes` = 5,000,000, per-orientation single image ad
bounds). After the campaign is ensured and before the first dark post, it uploads each distinct
image once through the Images API: initializeUpload, then the PUT, both never retried, then a
bounded wait for AVAILABLE (`WithImagePolling`). The upload PUT carries the bearer token, so it
is sent only to https `linkedin.com` hosts. The minted URNs go to `CampaignResult.ImageURNs`.
An image failure returns the partial result with zero creatives. See
[LinkedIn Creative Image Assets](../architecture/linkedin-creative-assets.md).

## Stored creative videos (`videos.go`, #586)

`CreativeVariant.VideoAssetID` names a stored MP4 supplied in `CampaignInput.Videos`; all variants
carry one or none (`isVideoInput` reads the first; `CreateCampaign` refuses a mix and a video
alongside an image). `ValidateVideo`: `video/mp4`, `MinVideoBytes` (75 KiB) to `MaxVideoBytes`
(500 MB), an `ftyp` box. A video input sends `format: SINGLE_VIDEO` on the campaign
(`createSponsoredCampaign`'s `format` argument) and composes the name with `Motion` in the Ad
Format segment. `findCampaignByNameInGroup` also takes the format: image and video campaigns are
both SPONSORED_UPDATES, so a same-name campaign reporting the other format (`responseElement.Format`,
SINGLE_VIDEO or not) is refused before any upload (`TestCreateCampaign_Video_RefusesSameNameImageCampaign`);
an unreported format is reused. `uploadVariantVideos` runs right after `uploadVariantImages`: initializeUpload,
the upload plan checked whole (contiguous, complete, LinkedIn hosts) before any part PUT, each
part's `ETag` kept, finalizeUpload, then `awaitMediaAvailable` (shared with images;
`WithVideoPolling`, default 60 s). `mediaRequest` (formerly `imageRequest`) returns the response
headers for the ETag. `createVideoDarkPost` shares `darkPostEnvelope`/`postDarkPost` with
`createDarkPost`. URNs go to `CampaignResult.VideoURNs`. See
[LinkedIn Video Sponsored Content](../architecture/linkedin-video-ads.md).

## Carousel creates (`carousel.go`, #665)

`CampaignInput.Format` `FormatCarousel` with `CarouselCards` and `CarouselIntroText` creates a
`SPONSORED_UPDATES` campaign of format `CAROUSEL` (`campaignFormatCarousel`, Ad Format segment
`Carousel`) with ONE creative. `CreateCampaign` refuses, before any request: variants beside the
cards, cards or intro text under another format, what `ValidateCarousel` refuses (2 to 10 cards,
headline at most 45, intro at most 255, destination per `validateLandingURL`, the rules
`validateRegistrationURL` now delegates to, at most 2,000 characters), a card image not supplied or
refused by `ValidateCarouselImage` (PNG/JPEG, at most 10 MB, at most 4320x4320, exactly square), a lead generation
carousel (`ValidateLeadGen`), and a tagged landing page over 2,000 characters
(`carouselLandingPages`, against the final campaign name). `uploadVariantImages` uploads each
distinct card image; `createCarousel` posts the dark post (`createCarouselDarkPost`: cards in
order, each `landingPage` tagged `utm_content=card-<k>` by `buildUTMURLWithContent`, which
`BuildUTMURL` now wraps; `contentLandingPage` card 1's) and the creative. `findCampaignByNameInGroup`
compares `sponsoredFormatKind`, so image, video and carousel campaigns never reuse one another. See
[LinkedIn Carousel Sponsored Content](../architecture/linkedin-carousel-ads.md).

## Document creates (`documents.go`, #665)

`CampaignInput.Format` `FormatDocument` with `Document` (a `DocumentUpload`), `DocumentAssetID`,
`DocumentTitle` and `DocumentIntroText` creates a document ad with ONE creative. Before any request
`CreateCampaign` resolves the objective through `documentObjective` (ENGAGEMENT by default,
LEAD_GENERATION as asked, anything else refused; ENGAGEMENT refused for every other format) and
`campaignBidding` gives ENGAGEMENT `MAX_REACH` / `CPM`, automatic only, name segment `Engagement`;
it refuses variants or carousel cards beside the document, what `ValidateDocumentFields` (title at
most 70, intro at most 600) and `ValidateDocument` (`application/pdf`, `%PDF-`, at most 100 MB)
refuse, and document fields under another format. The campaign is created without `format`
(`createSponsoredCampaign` never sends `campaignFormatDocument`), which `sponsoredFormatKind` uses
for the reuse check. `createDocumentAd` runs `uploadDocument` (initializeUpload, the PUT to a
trusted LinkedIn URL, `awaitMediaAvailable` with `documentMedia`; `WithDocumentPolling`, default
60 s), `createDocumentDarkPost` (`content.media`, no landing page) and `createDocumentCreative`
(`content.documentAd.reference`, through `postCreative`, which `createCreative` now shares; with the
lead gen form). The URN goes to `CampaignResult.DocumentURNs`. See
[LinkedIn Document Ads](../architecture/linkedin-document-ads.md).

## Create-time bidding (`CampaignInput.ManualCPCBid`, `campaignBidding`, LFXV2-2665)

**Bug fixed**: the create body used to send `WEBSITE_CONVERSION`, `costType` `CPC` and NO
`optimizationTargetType`, which LinkedIn defaults to `NONE` — manual bidding — with `unitCost` 0,
under which "the campaign does not deliver". `campaignBidding` now returns a `campaignBiddingPlan`
(body fields, `objectiveType`, name Objective segment) that `createSponsoredCampaign` merges.

**Decision (2026-10-13, Misha)**: automatic LinkedIn campaigns optimise for clicks via
`WEBSITE_VISIT`/`MAX_CLICK`, because `MAX_CONVERSION` — the only automated target
`WEBSITE_CONVERSION` allows — needs a conversion association this service doesn't create. So the
OBJECTIVE follows the strategy:

- AUTOMATIC (`ManualCPCBid` 0): `objectiveType` `WEBSITE_VISIT`, `optimizationTargetType`
  `MAX_CLICK`, `costType` `CPM`, no `unitCost`; name segment `Traffic`.
- MANUAL: `objectiveType` `WEBSITE_CONVERSION`, `costType` `CPC`, `optimizationTargetType` `NONE`,
  `unitCost` `{amount, USD}` at whole cents (`ValidateBidAmount`, refused never rounded) — what
  `CampaignSettings.ManualCPC` (the bid lever) accepts; name segment `Conversions`, as before.

Sources (li-lms-2026-09, consulted 2026-10-13): "Ad Budget Type Allowable Combinations",
Objective Type Descriptions rows `WEBSITE_VISIT` (NONE, MAX_CLICK, ENHANCED_CONVERSION,
TARGET_COST_PER_CLICK, CAP_COST_AND_MAXIMIZE_CLICKS) and `WEBSITE_CONVERSION` (NONE,
ENHANCED_CONVERSION, MAX_CONVERSION); "Create and Manage Campaigns", Website Traffic table rows
`STANDARD_UPDATE | AUTO | MAX_CLICK` (costType CPM, Bid Type CPC) and `STANDARD_UPDATE | CPC | NONE`
(costType CPC), plus "Campaigns optimizing for MAX_CONVERSION must have a conversion associated with
it to be activated". The bid lever refuses `MAX_CLICK` (not `NONE`/`ENHANCED_CONVERSION`).

**Reuse by name**: `findCampaignByNameInGroup` takes the plan's objective and ABORTS on a same-name,
same-group campaign reporting a different `objectiveType` (`responseElement.ObjectiveType`);
an unreported objective cannot contradict, so it is reused. The two strategies' names already
differ in the Objective segment, which also changes the automatic campaigns' `utm_term`. The bid is
resolved before the first POST. Neither shape is verified against a live account.

**Automatic website conversions (#582)**: `CampaignInput.Objective` (`""`, `ObjectiveWebsiteVisit`,
`ObjectiveWebsiteConversion`) is passed to `campaignBidding(manualBid, objective)`. Automatic with
`WEBSITE_CONVERSION` is `objectiveType` `WEBSITE_CONVERSION`, `optimizationTargetType`
`MAX_CONVERSION` (`OptimizationTargetMaxConversion`, LinkedIn's "Maximum delivery"), `costType`
`CPM`, no `unitCost`, name segment `Conversions`. `CreateCampaign` refuses it before any POST
without at least one conversion id (`ErrAutomaticConversionsNeedConversion`), because LinkedIn's
"Create and Manage Campaigns" says MAX_CONVERSION campaigns "must have a conversion associated with
it to be activated ... should be created and then associated with a conversion before activating"
— the create sends `PAUSED` and associates `Conversions` right after the campaign POST. Any
other objective is refused before any POST (manual with `WEBSITE_VISIT` was too, until #675). `campaignBiddingPlan`
now carries `optimizationTarget`, and since automatic and manual conversions share the
`Conversions` name, `findCampaignByNameInGroup` also aborts on a same-name, same-objective campaign
of the other bidding MODE (`manualBiddingTarget`: NONE / ENHANCED_CONVERSION versus automated,
`responseElement.OptimizationTargetType`); under `WEBSITE_CONVERSION` an unreported target aborts
an automatic create too, since it could be a manual campaign (PR #637 review), while a manual
create still reuses it (whether LinkedIn echoes `NONE` is unverified until the live probe). `CampaignResult.ObjectiveType` and
`OptimizationTarget` record what a created campaign was sent, beside `BidApplied`. The bid
lever already refuses MAX_CONVERSION (not a manual CPC). Sources (li-lms-2026-02, pinned when
written, before #639 moved to `202611`; the same text li-lms-2025-11..2026-10, consulted 2026-11-13): "Ad Budget Type Allowable
Combinations" (WEBSITE_CONVERSION allows NONE, ENHANCED_CONVERSION, MAX_CONVERSION; auto-bidding
`costType` is always CPM) and "Create and Manage Campaigns" row `STANDARD_UPDATE | AUTO |
MAX_CONVERSION` (costType CPM, Bid Type CPC, conversion tracking Required). Not verified live.

**Manual website visits (#675)**: manual with `ObjectiveWebsiteVisit` is `objectiveType`
`WEBSITE_VISIT`, `costType` `CPC`, `optimizationTargetType` `NONE`, `unitCost` = the bid — the
manual plan with only the objective and the name segment (`Traffic`) changed. "Ad Budget Type
Allowable Combinations" lists `NONE` for `WEBSITE_VISIT`, and "Create and Manage Campaigns" row
`STANDARD_UPDATE | CPC | NONE` is costType CPC; LF's KubeCon NA 2026 Text Ads campaign (894070046,
read 2026-11-26) ran exactly `WEBSITE_VISIT` / `CPC` / manual unit cost. `NONE` is sent explicitly,
as on the manual conversions create, so the bid lever (`ManualCPC`) and the reuse lookup read it.
This package does not read the flag; the dispatcher gates the pairing
(`LINKEDIN_ADS_TRAFFIC_MANUAL_BID_ENABLED`). Since manual and automatic traffic now share the
`Traffic` name, `findCampaignByNameInGroup` mirrors the conversions rule: under `WEBSITE_VISIT` a
same-name campaign of the other bidding mode aborts, and an UNREPORTED target aborts BOTH a manual
and an automatic create (PR #676 review): once manual traffic campaigns can exist, and outlive the
flag being switched off, an unreported target could be either mode, and reusing a manual one for
`MAX_CLICK` would attach creatives to a campaign still bidding its manual CPC. No `costType` or
`unitCost` is consulted (manual CPM exists, and automatic is CPM too), so reuse needs a reported
automated target; this is the same assumption the `WEBSITE_CONVERSION` rule has made for
`MAX_CONVERSION` since PR #637 — LinkedIn reports the target on a campaign created with one. Not yet
probed live from this service.

`CampaignResult.BidApplied` is false when `createSponsoredCampaign` reused a campaign found by name
in the group (it now returns `(id, reused, err)`), with a "bid NOT applied to reused campaign" step.

**#722 reuse reported.** `createSponsoredCampaign` now returns `(id, *ReusedCampaign, groupsOmitted,
err)`: non-nil exactly when the campaign was found by name (`findCampaignInGroup`, which
`findCampaignByNameInGroup` wraps, records the matched search element). `reusedCampaignFrom` reads
what LinkedIn reported about it: status lower-cased, the budget in whole USD (`totalBudget` as
lifetime, else `dailyBudget` as daily; left out in another currency or unreadable) and
`changeAuditStamps.created` as RFC 3339. Every result built after the campaign exists (and the
targeting stop's partial) carries the persisted `campaignReused` and `reusedCampaign`, so the
orchestrator's `platformReuseFromResult` sets the job result's `reused` and `reused_campaign` on a
fresh dispatch instead of reporting the campaign as created, and `reuseResult` returns the same
facts on every later reuse of that row (a repeat create, a claim conflict). Conversions and
creatives are still added to the found campaign; only its create-time settings are its own. Pinned by
`TestCreateCampaign_ReportsACampaignReusedByName`, `TestPlatformReuseFromResult` and
`TestOrchestrator_PlatformNameReuseIsReportedReused`.

**Automatic target cost (#674)**: `CampaignInput.TargetCost` (USD, 0 = none) is applied after
`campaignBidding` by `withTargetCost`, which adds `unitCost {amount, currencyCode USD}` to a copy of
the plan's fields and leaves `optimizationTargetType` (`MAX_CLICK` or `MAX_CONVERSION`) and
`costType` `CPM` as they were; zero returns the plan unchanged, so a create without a target sends
what it did before. A manual plan is refused (`ErrTargetCostNotAutomatic`), and the amount goes
through `ValidateTargetCost` (`ValidateBidAmount`'s rules via `validateCentAmount`, its sentences
naming "the target cost"; the bid's sentences are unchanged), all before any POST.
`CampaignResult.TargetCost` records the sent wire amount beside `BidApplied`. The shape mirrors
Campaign Manager campaigns on the CNCF account read 2026-11-26 (873501596: `MAX_CONVERSION`, `CPM`,
`unitCost` 10; 912330026: `MAX_CLICK`, `CPM`, 17.88). LinkedIn's "Create and Manage Campaigns"
(li-lms-2026-10) defines `unitCost` for manual, target-cost and cost-cap bidding only, says `MAX_*`
spends "without an advertiser specifying bid" and that auto-bidding `unitCost` has "no
validations"; `TARGET_COST_PER_CLICK` / `CAP_COST_AND_MAXIMIZE_CLICKS` exist for `WEBSITE_VISIT`
only, and `WEBSITE_CONVERSION` allows neither, so `MAX_*` + `CPM` + `unitCost` is the one shape for
both objectives. Whether LinkedIn treats that amount as a target is unverified until a live probe.
The optimization target is unchanged, so the name-reuse lookup (manual vs automated) and the bid
lever (refuses `MAX_*`) behave as for any automatic campaign; a reused campaign keeps its own
bidding and records no `TargetCost`. Tests: `target_cost_test.go`.

## Campaign name (multi-campaign cs-4)

`buildCampaignName` composes the data pipeline's 8-segment name, `Events | <event> | <region> |
<Objective> | Prospecting | Static | <project> | MoFU`, checked against `maxNameLen` (255) before
the first request. Three `CampaignInput` fields, which the dispatcher reads from the CLAIMED row
(never the request), change it for a labelled or later-slot campaign without adding a segment:
`StageToken` (ToFU / MoFU / BoFU) replaces the fixed `MoFU`, and `Tactic` and `SlotToken` (`#<n>`
from slot 2 on) shape the Targeting segment (`targetingSegment`: `Retargeting` for the retargeting
tactic, else `Prospecting <tactic>`, plus the slot token, e.g. `Retargeting #2`).

**#587 region and targeting.** The Region segment is `linkedinRegion`: the first geo target's region
from `linkedinGeoCountry` (every `geoResolveMap` URN mapped to its ISO code, whose region since #726
comes from the shared `nameregion` table) of the first target carrying a URN. Since #720 a URN outside that map (any country
or city picked from LinkedIn's location search) is named from the target's LinkedIn location name
instead (`linkedinLabelRegion`, `name_region.go`): the whole name, else its last comma-separated part,
looked up by name in the same `nameregion` table (`nameregion.OfName`; `linkedinCountryRegion` until
#726), the countries of self-serve's `BRIEF_GEO_REGION` folded into NA / EMEA / APAC / India / LATAM. `Spain` and `Madrid, Community of Madrid, Spain` are EMEA. A name
naming no listed country (a metropolitan area, a region) and a target with no URN-bearing entry stay
`Global`. lf-dbt reads an 8-segment name
by position and stores each segment as-is, so the literal `LinkedIn` was stored as the region and
`Prospecting retargeting` as the targeting value; both segments now carry vocabulary words. The
Region comes from the REQUEST's geo targets, not the claimed row: a retry whose first resolved geo
maps to another region composes a different name and is not reused by it, as a changed bidding
objective already is. Because every name changed, `CreateCampaign`
looks up `legacyCampaignName` (the pre-#587 shape, byte for byte) in a REUSED campaign group before
`createSponsoredCampaign`, and when it exists passes that name on, so a retry spanning the change
reuses the earlier campaign (step "Found campaign … under its earlier name"). A new group cannot
hold one and skips the lookup. `utm_term` follows the name, so it changes for new campaigns only;
lf-dbt maps each campaign's `utm_term` from the platform's own URL report, so attribution stays
consistent per campaign. The composed name is also the key
`createSponsoredCampaign` reuses a campaign by (`findCampaignByNameInGroup`, inside the event's
campaign group, which every slot shares because the group name carries no token): slot 2's name
differs from slot 1's, so it never finds slot 1's campaign and never has its creatives created
under it, while a retry of the same row still finds its own. An over-long labelled name is the
same `PreflightRefusal` as any over-long name, with zero requests sent. `BuildUTMURL` derives
`utm_term` from the campaign name, so a labelled or later-slot campaign has its own `utm_term`
(`…_prospecting-retargeting-#2_…`, the `#` query-escaped as `%23`); `utm_campaign` stays
event-level. Pinned by `TestBuildCampaignName_LabelTokens`,
`TestCreateCampaign_OverlongLabelledNameRefusedBeforeAnyRequest` and
`TestBuildUTMURL_SlotTokenIsEscaped`; see the dispatch concept for the dispatcher side.

**#721 edition in the names.** `CampaignInput.BriefID` and `EditionYear`, which the dispatcher reads
from the stored brief (`briefEditionYear`: the year segment of `event_slug`, else the first year
in `event_details.dates`), tie the names to one edition (`name_edition.go`). `campaignGroupName` is
`Events | <event> | <project> | <brief id>`, the brief id's first 12 hex characters as #697 shortens
it for Google (`briefShortID`; a non-hex id is left out), so every brief has its own group and the
group-scoped campaign lookup never returns another edition's campaign. `editionEventName` appends
the edition year to the Event segment of the group and campaign names when the event name names no
19xx/20xx year, keeping the 8 campaign segments. Both empty keeps the earlier names byte for byte.
A retry composes the same names from the same brief and finds its own group and campaign, even
after an in-flight campaign POST answered 500 (`TestCreateCampaign_RetryFindsItsOwnEditionCampaign`);
the 2027 and 2028 editions get different names (`TestCreateCampaign_EditionsGetTheirOwnNames`). A
`new_version` slot of a brief created before #721 lands in a new group named the new way.

A reused group's schedule is widened before the campaign POST. `findOrCreateCampaignGroup`
reports whether the group already existed, and for a reused one `CreateCampaign` calls
`ensureCampaignGroupCoversEnd`: an identity-checked single-entity GET of the group
(`doEntityGET` + `identityjson`, the body's id must be the group's) and, only when its
`runSchedule.end` is before the campaign's end, a Rest.li PARTIAL_UPDATE with a nested `$set`
of `runSchedule.end` alone (`{"patch":{"runSchedule":{"$set":{"end":…}}}}`), so the group's
start, usually already past, is never re-sent. An open-ended group or one already ending on or
after the campaign gets no write. That LinkedIn accepts the nested form on a started group is
Rest.li protocol, not yet seen against the live API.

Concurrency: campaigns of one event share the group and different briefs dispatch
independently, so two creates can widen it at once, and a write from a stale read could put back
a shorter end. The read, write and verify run under `groupScheduleLocks`, a process-wide lock per
(base URL, account, group) (the dispatcher builds a client per create, so a per-client lock would
serialize nothing): a second caller reads the first one's end and writes nothing. Across replicas,
each write is followed by a re-read, and a group found short again is widened again; each caller
only writes its own later end, so the rounds converge on the latest end needed, and a group still
short on the read after `groupScheduleAttempts` (3) writes is an error. A sibling's campaign
POST that lands between another replica's stale write and its re-widen can still be refused; cross-replica
serialization of same-group dispatches is LFXV2-2665's.

Any failure here returns `(nil, err)`, not a partial: the group existed before the call and no
campaign was sent, so nothing was created. A partial would be persisted as an orphan the
orchestrator refuses to retry ("reconciliation required"), when a plain retry, which re-reads the
group, recovers it; a widening write with an unknown outcome is safe to repeat. Only the end is
handled: a group whose start is after the new campaign's start is still refused by LinkedIn.
Pinned by `TestEnsureCampaignGroupCoversEnd` (and its `_WriteFailureIsAnError`,
`_ReWidensAfterAConcurrentShortening` and `_ConcurrentCallersKeepTheLaterEnd` siblings) and
`TestCreateCampaign_ReusedGroupScheduleCoversCampaign`.

## Text Ads (`text_ads.go`, #586)

`CampaignInput.Format` selects the campaign format: empty or `FormatSingleImage` is the
SPONSORED_UPDATES dark-post create, byte for byte as before; `FormatText` creates a TEXT_AD
campaign whose creatives are `CampaignInput.TextAds` (headline, description, optional image).
The contract is LinkedIn's li-lms-2026-02 "Text Ads API" page (creative `content.textAd` with
`headline` up to 25 characters, `description` up to 75, `landingPage`, optional `image` of
100x100 px, at most 2 MB, JPG or PNG) and the "Campaign Objectives" mapping, where the Text
format under Website Visits and Website Conversions has only MANUAL rows (optimizationTargetType
None, CPC or CPM); the client sends LinkedIn-Version 202611 since #639, and the live probe owed
in #586 confirms the shape there. So a text create requires `ManualCPCBid > 0` and uses the existing manual plan
(WEBSITE_CONVERSION / CPC / NONE / unitCost); the automatic MAX_CLICK plan is refused. No
`format` field is sent on the campaign, as LinkedIn's own Text ads example sends none.

Everything is checked before the campaign group: `NormalizeFormat`, `ValidateTextAds` (copy
normalised exactly as the wire copy is, counted in runes, REFUSED rather than truncated, at most
100 ads, image URN shape, not both image fields), and `ValidateTextAdImage` for stored assets
(it shares `decodeImageHeader` — bytes present, byte ceiling, PNG/JPEG, header format matches the
MIME type — with `ValidateImage`, and keeps only the exact-100x100 rule);
text ads under another format, and variants under the text format, are refused. The campaign
name's Ad Format segment is `Text` instead of `Static` (`adFormatNameSegment`), so a text campaign
never shares a name with a single-image one, and `findCampaignByNameInGroup` now also refuses a
same-name campaign of another `type`. A text or video create skips the pre-#587 legacy-name lookup (no
text or video campaign predates #587, and the legacy name is always `Static`), pinned by
`TestCreateCampaign_TextCreateSkipsTheLegacyLookup` and `TestCreateCampaign_VideoCreateSkipsTheLegacyLookup`.
`adFormatNameSegment` is the one source of the Ad Format segment: `Text`, `Motion` or `Static`. Stored images reuse `uploadVariantImages` — `uploadImage`
validates by format (`ValidateImageForFormat`). `createTextAds` posts one DRAFT creative per ad to
the same `adAccounts/{id}/creatives` endpoint, with the registration URL plus that ad's UTMs as
`landingPage`; with no dark post there is nothing else to orphan, and a failure returns the partial
with the same do-not-retry and UNCONFIRMED wording as the single-image loop. The status cascade,
metrics and monitor read campaigns and creatives by id only, so they are format-agnostic
(`TestUpdateCampaignAndCreativesStatus_TextAdCreatives`).

## Boost an existing post (`boost.go`, #673)

`FormatBoost` ("boost") creates the ordinary group and SPONSORED_UPDATES campaign — bidding,
objective, targeting, conversions unchanged — and ONE DRAFT creative whose
`content.reference` is `CampaignInput.BoostPost`, an existing post of the organization the ad
account serves, instead of a dark post. `ValidateBoostPostURN` accepts exactly `postURNRe`
(`urn:li:share:<digits>` or `urn:li:ugcPost:<digits>`); variants, text ads, carousel cards or a
document (#665) beside it, a lead generation objective (`ValidateLeadGen`: the creative is created
with no `leadgenCallToAction`), and a `BoostPost` under another format, are refused before any
request.

`verifyBoostPost` reads the post once (`doEntityGET` on `posts/<encodeURNForPath(urn)>`, the
single-entity GET the settings readback uses; `identityjson.Check` on the body) after every local
check and before `findOrCreateCampaignGroup`, under the event's group lock. It refuses, as an
`ErrBoostPostIneligible` pre-flight refusal with nothing created: an `author` other than
`orgURN(accountID)`; `lifecycleState` other than `PUBLISHED`; `visibility` other than `PUBLIC`; a
`reshareContext`; `feedDistribution` other than `MAIN_FEED` (a dark or container post); content
other than none, `article`, or `media` with an `urn:li:image:`/`urn:li:video:` id (poll,
multiImage and celebration named as unsponsorable). A 404 is a refusal of the post; an `id` that
is not the requested URN, a body `identityjson` refuses, and any other read failure are plain
errors (a 401 keeps `ErrCredentialsExpired`). A 403 is not a refusal: it means the connection
cannot read posts (its token lacks `r_organization_social`), not that the post is ineligible, so
`verifyBoostPost` returns `checked == false` with no format, logs one warning (post URN and ad
account, no body) that the pre-checks were skipped, and the create goes on with no campaign
`format` (step "Boost post … not pre-checked"). Probed 2026-11-26 (LinkedIn-Version 202611, LF
Events 509430019): such a token gets 403 `ACCESS_DENIED` on the read and 201 on the creative,
and LinkedIn sets the campaign's format to `STANDARD_UPDATE` itself. LinkedIn's creative POST then
decides; its refusal comes back through `finishBoost`'s creative-failure path below. Its
acceptance does not end the check. `judgeBoostCreative` GETs a creative and returns a verdict:
`creativeOK` (it sponsors a post authored by the account's organization, and the requested post
when one is named), `creativeWrong` (a trusted answer that fails), or `creativeUnknown` (a failed
read, an untrusted or undecodable answer, or an `id` other than the creative asked for).
`finishBoost` returns no result only when the call changed nothing upstream, and a partial whenever
it did, matching the dispatcher's claim rule. On every reused campaign, `checkReusedBoostCampaign`
first checks every creative the campaign holds (any post), through `listBoostCreativeURNs`, whose
pages must pass `identityjson`: wrong means the partial marked `BoostCreativeUnverified` (pending,
nothing posted, nothing deleted), unknown or a failed listing means no result. With no post read, a
found creative the scan did not list is judged on the same terms, and the creative the call posted
goes through `checkPostedBoostCreative`, which DELETEs it on any verdict but OK (a DRAFT can be
deleted, not archived; the DELETE is detached from the job's context with a 30 s timeout) and
returns the pending partial, except for an unknown verdict deleted again in a reused campaign, which
leaves nothing and returns no result. Errors wrap `ErrBoostPostIneligible` only for a wrong creative;
an unknown one wraps the read's own error (a 401 keeps `ErrCredentialsExpired`) or
`errBoostCreativeUnchecked`. Unverified:
a video post on this path gets no `SINGLE_VIDEO` format (the probe covered a share only), so a
video boost needs a token with `r_organization_social` until it is probed. Every quoted value passes through
`domain.CallerValue`, and an author that is not an `urn:li:organization:` (a member's person URN,
which the caller never supplied) is reported only as "a LinkedIn member". The create body sends
`content.reference`; LinkedIn reads such a creative back as `content.standardUpdateAd.reference`
(202610+), which only `judgeBoostCreative` decodes (`boostCreativeRead`). Sources (li-lms-2026-11, consulted 2026-11-26): the Posts API GET and
content table, and the Creatives API error table (`UGC_RESHARE_CANNOT_BE_SPONSORED`,
`UGC_INVALID_VISIBILITY_SETTING`, `UGC_INVALID_FEED_DISTRIBUTION`,
`REFERENCE_MEDIA_CATEGORY_AND_CAMPAIGN_FORMAT_MISMATCH`), cited in `boost.go`. A video post's
campaign gets `format: SINGLE_VIDEO` (the campaign format the post's media needs); otherwise
none is sent.

The name's Ad Format segment is `Boost` (`adFormatNameSegment`), or `Boost Motion` for a video post:
the name is composed before the post is read, so `CreateCampaign` recomposes it (and re-checks the
255-character limit) once `verifyBoostPost` returns `SINGLE_VIDEO`, through the unexported
`CampaignInput.boostVideoPost`. Without the read the segment stays `Boost`, and the reuse check's
format-kind comparison refuses a same-name `SINGLE_VIDEO` campaign. An ambiguous creative POST
without the post read marks the partial `BoostCreativeUnverified`. `postCreative` (every creative,
not only boosts) refuses a non-empty 2xx body `identityjson` rejects as UNCONFIRMED, since the id it
returns is what a boost reads back. A boost skips the pre-#587
legacy-name lookup. `finishBoost` attaches the creative through `ensureBoostCreative`: on a
campaign found by name it first calls `findCreativeURNs` (the creatives finder narrowed by
`contentReferences=List(<post>)`, a new `preEncodedParams` key; `listCreativeURNs` is the
unfiltered call) and reuses a creative already referencing the post, so a retry does not add a
second ad. The finder's body is checked with `identityjson` for this filtered call
(`linkedInResponse.raw`, the 2xx body `doRequest` decoded): a repeated key or malformed UTF-8 is
a failed lookup, never an absence. A failed lookup returns `(nil, err)`, like the group-widening
and legacy-name failures: it runs only on a campaign and group found by name, so the call
created nothing, and a partial would be recorded as `created_degraded` (reused as complete, the
lookup never repeated) or `pending` (every retry refused). The claim is released and the next
create repeats the lookup. `eventGroupLocks` is held through `finishBoost`, so two same-name
boosts in one process post one creative (`TestCreateCampaign_BoostConcurrentSameNameCreatesOneCreative`,
run with `-race`); other replicas are not covered (LFXV2-2665). A failed creative POST returns
the partial with the group and the PAUSED campaign, UNCONFIRMED when ambiguous, as the
single-image loop does (the dispatcher records it `created_degraded`). A definite failure whose
error envelope (`identityjson`-checked) carries one of `boostCreativeCodes` — `UGC_FORBIDDEN`,
`UGC_RESHARE_CANNOT_BE_SPONSORED`, `UGC_INVALID_VISIBILITY_SETTING`,
`UGC_INVALID_FEED_DISTRIBUTION`, as its `code` or an input error's — adds a step and error
sentence from `boostCreativeRefusal` ("LinkedIn refused to sponsor post X from ad account Y
(UGC_FORBIDDEN): the connection's LinkedIn member needs a sponsoring role …"); no other code is
quoted (`TestCreateCampaign_BoostUnreadablePost`).
`CampaignResult.BoostedPostURN` records the post once its creative exists.

## Profile targeting shape (`targeting.go`, #585)

`buildTargetingCriteria(profile, geoURNs, jobFns)` sends `include.and` as locations, then
`(skills OR groups)` from the profile, then `jobFunctions` in a clause of its own: Campaign
Manager's "narrow audience" (AND) structure, which LF's own campaigns use. The TypeScript port put
the job functions in the skills/groups `or`, which made every member in those functions eligible.
The skills/groups clause is omitted when both are empty rather than sent empty; the
`validatePrerequisites` non-empty check still holds because a job-function clause is always sent.
`jobFns` is `CampaignInput.JobFunctions` (`linkedInConfig.jobFunctions`), checked by
`ValidateJobFunctions` (the targeting facet's `urn:li:function:<id>` rule, via `cleanFacet`); nil
means the default three in `config.go`. `CreateCampaign` refuses `JobFunctions` with `Targeting`
as a pre-flight refusal, and the dispatcher refuses it, and a wrong JSON type
(`checkJobFunctionsShape`), as a synchronous 400. A campaign reused by name with `JobFunctions` set
stops before its creatives, as with `Targeting` (see Caller targeting).

**Groups beside an EEA location (`eea_groups.go`, #696).** LinkedIn refuses the groups facet when
the included locations hold any European Economic Area geo: the campaign POST answers 400
`TARGETING_EEA_GEO_FOR_FACET_NOT_ALLOWED`. Skills, job functions and the exclusions are accepted
with the same geos. Every LFX profile carries groups, so a brief recommending Germany failed after
its campaign group existed. `createSponsoredCampaign` now resends a profile create refused with
that code once, built by `buildProfileTargeting(..., omitGroups=true)`: the same body without the
groups key. It resends only when the first body sent groups (`sendsGroups`), the refusal is a
definite 400 on the POST (`eeaGroupsRefused`), which created nothing, and the resend keeps the
profile's skills (`sendsSkills`). A groups-only profile is not resent: it would go out with no
interest facet at all, so it keeps the definite failure. `CreateCampaign` records a
step naming the code. The EEA test is LinkedIn's, not a geo-id list kept here, because the
locations can be any region or city the location search returns. Caller targeting (#552) is never
resent: the caller chose its groups, so the refusal stays a definite failure.

`UpstreamErrorCode(err)` returns the top-level `code` of LinkedIn's error envelope on a definite
4xx, only when it is enum-shaped (`^[A-Z][A-Z0-9_]{2,79}$`), the body passes `identityjson` and
any `status` in it matches the response. It never returns the message, which can echo request
input. The LinkedIn dispatcher logs it with the status on every failed create (`linkedin create
request refused`, `linkedin_error_code`), with the brief's `project_id` and `brief_id` because
dispatch runs from the orchestrator's root context, so a refusal names LinkedIn's reason and the
brief it belongs to instead of only the status.

`apiError.UpstreamReason()` (#886) makes LinkedIn's `apiError` a `domain.UpstreamReasonCarrier`:
the envelope's `code` and `serviceErrorCode`, then up to eight input errors as `<field.path>
<CODE>` (slashes read as dots), held to identifier shapes and 600 characters, from a body that
passes `identityjson` and whose `status` matches the response. The message and every echoed value
are never read. `mediaRequest` keeps the bounded body for it as `doRequest` does, and every refused
document step writes it on the Steps (`; LinkedIn: <reason>`).

## Picker lookups (`lookups.go`, #552)

`ListAdSegments` and `ListConversionRules` read the ad segments and conversion rules on the
client's account for the create-form pickers. Both go through `offsetWalk`, which pages a finder
by `start`/`count` (100) and NEVER truncates: a short page that still carries a non-empty
`metadata.nextPageToken` (LinkedIn advertising more results this offset walk would not fetch), a
page whose first id was already seen (a finder ignoring `start`), a duplicate id, an id that is not a positive long, an element whose `account`
names another ad account (only when the optional `account` field is present; an absent one is accepted, and the request's account filter is then the only scoping), or more than `MaxLookupRows` (1000) entries fails the read
(`ErrLookupTooLarge` for the last). The `accounts=List(urn%3Ali%3A…)` value is a Rest.li literal,
so `accounts` joins `preEncodedParams`. A segment's `facet` is the `linkedInConfig.targeting` key
it goes under, from its type (RETARGETING → `dynamicSegments`; BULK, MARKET_AUTOMATION and
BUSINESS_OBJECTIVE_BASED_AUDIENCE → `audienceMatchingSegments`; anything else unclassified).
EXPIRED and FAILED segments are dropped; ARCHIVED stays, since LinkedIn documents it as usable
until it expires. The offset parameters are LinkedIn's documented ones but not verified live.

## Targeting typeahead (`targeting_entities.go`, #585)

`SearchTargetingEntities` runs LinkedIn's typeahead finder, `GET adTargetingEntities?q=typeahead&facet=urn%3Ali%3AadTargetingFacet%3A<key>&query=<text>&queryVersion=QUERY_USES_URNS`
(Ad Targeting › Find Entities by Typeahead; locale left at LinkedIn's en_US default), for the
`GET .../linkedin-ads/targeting-entities` picker. `typeaheadFacets` serves `skills`, `groups`,
`titles`, `interests`, `industries` and `employers`, and the search-gated facets of #1015
(whatever their deployment gate: the search is a read), each with its pattern taken from
`targetingFacets` (so a URN offered is one `ValidateTargeting` accepts), plus `locations` with
`geoURNRE` for `geoTargets`. `NormalizeTypeaheadQuery` (trim, then `MinTypeaheadQueryLen` = 2
to `MaxTypeaheadQueryLen` = 100 runes, valid UTF-8, no control characters) is the one query check,
shared with the service; the Goa design mirrors the bounds and the control-character ban on the
raw parameter, leaving only invalid UTF-8 and the post-trim floor to runtime. The request is sent
with `withSendOnce`, so a 429 comes back at once rather than after `doRequest`'s backoff: a
typeahead's caller has moved on by then, and each retry spends the shared quota again. The
query goes through `restliEncode` (`%20`, not `+`; reserved characters escaped) and `query`
joins `preEncodedParams`. Answers keep LinkedIn's relevance order, de-duplicated by URN, capped
at 100; an element with a URN of the wrong shape or no name is dropped and counted. A transport
error never carries the search text (`scrubQuery`): the `*url.Error`'s URL is cut back to the
path, and because `doRequest` wraps a pre-send dial failure (DNS, connection refused) with
`fmt.Errorf("%w")`, which has already copied the full URL into its message, the returned error's
message is rebuilt with that URL cut too, while it still unwraps to the original chain.

## Audience forecast (`audience_forecast.go`, #985)

`AudienceCount` runs LinkedIn's Audience Counts finder,
`GET audienceCounts?q=targetingCriteriaV2&targetingCriteria=(include:(and:List(...)),exclude:(or:(...)))`,
for `POST .../linkedin-ads/audience-forecast`. The criteria are the create's:
`ForecastTargetingCriteria` calls `customTargetingCriteria` (geo clause first under the location
facet, the caller's clauses, the employer exclusions merged into `exclude.employers`), adding
`{interfaceLocales: [UpdateLocale]}` when no clause names `interfaceLocales`, as
`PrepareTargetingUpdate` does: a create sends the campaign locale en_US instead, and
`audienceCounts` takes no locale, so without it the count would cover every interface language.
That runs after the dispatcher's create pre-flight (`linkedinTargeting`, `ValidateLocationFacet`)
and `ValidateForecastGeoURNs` (`geoURNRE`, 1 to 100, repeats dropped, as the targeting update). `restliValue`
renders the map in Rest.li 2.0 syntax with every key and value through `restliEncode`, keys
sorted, and `targetingCriteria` joins `preEncodedParams`; the output matches LinkedIn's encoded
sample byte for byte. LinkedIn answers `total: 0` under 300 members (`MinAudienceSize`), so
`parseAudienceCount` reports a 0 as `BelowMinimum`, never as a count; a body with no elements or a
total that is not a whole non-negative number (`wholeCount`), or a repeated key
(`identityjson.Check`), is an error. Sent with `withSendOnce`, as the typeahead is.

`doRequest` tunnels any GET whose query string is over `maxQueryStringBytes` (4000), which
LinkedIn would refuse with 414 past 4 KB: 100 geos and 100 skills already pass it. The request is
LinkedIn's documented query tunnel, a POST with `X-HTTP-Method-Override: GET`, content type
`application/x-www-form-urlencoded` and the unchanged query string as its body. It is still a GET
for retries (send-once callers stay send-once) and error messages.

## Suggested bid (`bid_pricing.go`, #1005)

`BidPricing` runs LinkedIn's Ad Budget Pricing finder, `GET adBudgetPricing?q=criteriaV2`, for the
audience forecast's `bid_pricing`, on the create's ad account and with the forecast's own criteria
(`ForecastTargetingCriteria`). `PrepareBidPricing` decides the rest with the create's code:
`NormalizeFormat`, the text format's manual-only rule (`errTextNeedsManualBid`, shared with
`CreateCampaign`), `campaignTypeFor` and `createBidding`, the create's bidding decision extracted
from `CreateCampaign` (document objective, engagement, brand awareness, `campaignBiddingFor`,
`withTargetCost`), whose plan gives `bidType` (the costType), `objectiveType` and
`optimizationTargetType`. A manual price uses `pricingManualBid` as a stand-in bid: only the plan's
enums are read. A lead generation price refuses the formats `ValidateLeadGen` refuses
(`leadGenFormatError`, shared), without requiring the form. `matchType` is `EXACT` and `currency` `USD`. A daily budget follows
`ValidateBudgetAmount`'s daily rules and is sent as `dailyBudget=(amount:…,currencyCode:USD)`
(`dailyBudget` joins `preEncodedParams`). `parseBidPricing` needs exactly one element and reads its
`suggestedBid`, `bidLimits` and `dailyBudgetLimits`: an amount LinkedIn leaves out stays nil, a
present one must be a decimal string with a known ISO-4217 code (`golang.org/x/text/currency`), and a body with no elements, no
amounts or a repeated key is an error. Sent with `withSendOnce`.

## Targeting entity names (`targeting_entity_names.go`, #887)

`ResolveTargetingEntityNames` names industry and geo URNs through LinkedIn's URN finder,
`GET adTargetingEntities?q=urns&urns=List(<restliEncode'd URNs>)&queryVersion=QUERY_USES_URNS`
(Ad Targeting › Find Entities by URNs; locale left at LinkedIn's en_US default), for the audience
read's optional `value_name`. Only URNs matching `nameableURNRE` (`urn:li:industry:<id>` or
`urn:li:geo:<id>`, canonical positive id; `IsNameableTargetingURN`) are sent, de-duplicated,
`MaxTargetingNameURNsPerRequest` = 50 per request, each with `withSendOnce`; `urns` joins
`preEncodedParams`. An element is kept only when its `urn` was asked for and its trimmed `name` is
non-empty valid UTF-8 of at most 200 runes with no control character and no U+FFFD (which
`encoding/json` substitutes for invalid bytes or a lone surrogate); the first answer per URN wins. Any failure (transport, non-2xx, no `elements`) returns an error and no names. Tests:
`targeting_entity_names_test.go` (request shape, nothing nameable sends nothing, element filtering,
batching at 50, failures sent once).

## Conversion association (`conversions.go`, #552)

`CampaignInput.Conversions` carries `linkedInConfig.conversions`, conversion rule ids.
`ValidateConversions` is the one authority (positive int64 without a leading zero via
`isPositiveLong`, the URN form refused so there is one spelling, at most `MaxConversions` = 20,
duplicates dropped); `CreateCampaign` runs it before the campaign group, and the dispatcher's
`PreflightCreate` runs it for the synchronous 400.

Once the campaign is ensured — created, or reused by name when `Targeting` is not set (with it
set, a reused campaign stops before this step; see Caller targeting) — and before images and dark posts,
`associateConversions` sends one `PUT campaignConversions/(campaign:<urn>,conversion:<urn>)` per
id, with both URNs percent-encoded by `encodeURNForPath` and `noResponseBody` (LinkedIn answers
204). `pathValidRE` admits `(`, `)` and `,` for that one Rest.li compound key. A PUT on the key is
idempotent, so a retry re-associates safely, and `doRequest` retries a PUT's 429 like a GET's. A
failure does not stop the create: discarding the campaign would orphan one that exists. A campaign
this run created is PAUSED, so the step says to associate before activating; one reused by name
keeps its own status, possibly ACTIVE, so its step says it may already be serving without the
conversion. Each failure is a step naming the
id and only the HTTP status or transport class (`associationFailureClass`), never LinkedIn's text,
and the split lands on every later result through `withConversions` as `ConversionsAssociated` /
`ConversionsFailed`; the dispatcher reports a non-empty `ConversionsFailed` as `created_degraded`.

## Caller targeting (`targeting_criteria.go`, #552)

`CampaignInput.Targeting` carries `linkedInConfig.targeting`, the caller's own `targetingCriteria`
in LinkedIn's shape (Targeting Criteria Facet URNs, li-lms-2026-10). `ValidateTargeting` is the
one authority on it and makes no request, so the dispatcher's `PreflightCreate` (a synchronous
400) and `CreateCampaign` (a pre-flight refusal before the campaign group) share it. Each
facet key has a full value pattern (numeric ids with no leading zero; `staffCountRanges` is the
closed set of LinkedIn's nine ranges); `groups` and `interfaceLocales` are include-only, as
LinkedIn's "Special Note" says. Duplicates in a list are dropped on a copy; the caller's value is
not mutated.

The two documented combination bans — titles with seniorities or job functions, employers with
industries or company sizes — are refused whenever both are INCLUDED, not only when they sit in
separate (ANDed) clauses. The docs forbid only ANDing them; refusing the ORed form too is
deliberately stricter until a live probe shows LinkedIn accepts it.

`ValidateTargeting` also takes the config's `EmployerExclusions` and checks them MERGED with
`exclude.employers` — well formed, within the 200-employer cap, and not naming an included
employer — because the build merges them after the campaign group exists, and a rule the merge
could break must be refused before it. Employers compare by id (`trailingID`), so a company and
an organization URN of one id are one employer — `cleanFacet` de-duplicates `employers` by that id
too, keeping the first URN, so the per-list 200 cap counts the identities the merge and the wire
count, not their spellings.

A campaign `createSponsoredCampaign` REUSES by name is not given `Targeting` — it reaches only the
body of a campaign this run creates, and the found campaign's `targetingCriteria` are not read
back. So with `Targeting` set, `CreateCampaign` stops right after the campaign is ensured, before
conversions, images, dark posts and creatives, and returns a partial result (group, campaign id
and name, no creative) with a `targeting NOT applied to reused campaign` error for reconciliation,
the conservative choice Microsoft makes for its create-time-only targeting
(`internal/platform/microsoft/campaign.go`). A profile create (no `Targeting`) still reuses the
campaign and attaches creatives: its criteria derive from the service's own profile, and that
retry path predates #552. Caller `JobFunctions` (#585) are per-campaign input too and reach only
a created campaign's criteria, so a reuse with them set stops the same way, its step and error
naming `linkedInConfig.jobFunctions`; only the default job functions keep reusing. Pinned by
`TestCreateCampaign_ReusedCampaignWithTargetingStopsBeforeCreatives`.

That partial sets `CampaignResult.TargetingNotApplied`. A campaign id with no creative would
otherwise read as `created_degraded` in the dispatcher, a status the orchestrator preserves and
REUSES, so a repeated request would report success for targeting never applied. The dispatcher
stamps the flagged partial `pending` instead (see internal-dispatch), keeping the campaign id for
repair.

On the targeting path the config's `employerExclusions` are read through
`targetingEmployerExclusions`: `validFacets` (non-blank, trimmed, company or organization
namespace) and then `cleanFacet`'s `employers` rule, so a configured exclusion meets the bar
`exclude.employers` does. `validFacets` alone took any digits, so `urn:li:company:01111` passed
and, compared by string id, escaped the overlap check beside an included
`urn:li:organization:1111`. `ValidateTargeting` and `buildCustomTargetingCriteria` share the
helper, so what is checked is what is merged. The profile path (`buildTargetingCriteria`,
`validatePrerequisites`) still reads the list through `validFacets` alone, unchanged. Pinned by
`TestTargetingEmployerExclusions_MeetTheEmployersRule`.

`buildCustomTargetingCriteria` renders the geo clause first, then one `include.and` clause per
entry with facet keys sorted (so the body is deterministic), and `exclude.or` from the caller's
excludes plus the runtime config's `EmployerExclusions`. With `Targeting` set, the profile is not
read at all — `validatePrerequisites` is skipped, but the org and the employer exclusions are
still validated, since both still reach the wire. The create path's role gate
(`service.LinkedInMarketingOpsInputs`) names the segment facets through
`FacetAudienceMatchingSegments` and `FacetDynamicSegments`, and is pinned to agree with the facet
list by `TestEveryLinkedInFacetIsClassifiedForTheMarketingOpsGate`.

`ValidateTargeting` walks each include clause and `Exclude` in sorted key order, so with two bad
facets the refusal names the same (alphabetically first) one on every attempt. Its "both included
and excluded" check treats `audienceMatchingSegments` and `dynamicSegments` as one namespace
(`segKey`): both take `urn:li:adSegment:<id>`, and one segment included under one facet and
excluded under the other is one audience both targeted and excluded, which would otherwise pass
and reach the campaign POST after the group exists (#557 review). Pinned by the cross-facet cases
in `TestValidateTargeting` and by `TestValidateTargeting_RefusalIsDeterministic`.

## Audience Expansion and Audience Network (`delivery_options.go`, #667)

`CampaignInput.DeliveryOptions` holds two optional booleans. `createSponsoredCampaign` writes them
with `DeliveryOptions.apply`: `offsiteDeliveryEnabled` always, `false` unless chosen (the value #133
pinned: `true` opts into the LinkedIn Audience Network's third-party placements, which nobody
chooses by default), and `audienceExpansionEnabled` only when chosen. The zero value is the body
every create sent before. `ValidateDeliveryOptions` refuses `offsiteDeliveryEnabled` true on a
`FormatText` create (the Audience Network serves Sponsored Content only), and `CreateCampaign`
runs it before the campaign group. A campaign reused by name keeps its settings, and the result
gets a warning step. `GetCampaignSettings` reads both into `CampaignSettings`, nil when not
reported. Neither has been sent as `true` to a live account.

## Creative rotation (`creative_rotation.go`, #963)

`CampaignInput.CreativeSelection` is `OPTIMIZED`, `ROUND_ROBIN` or `""` (not chosen).
`createSponsoredCampaign` writes it with `applyCreativeSelection` only when chosen, so the zero
value is the body every create sent before. `ValidateCreativeSelection` refuses any other value,
and `CreateCampaign` runs it before the campaign group. LinkedIn refuses OPTIMIZED only on
SPONSORED_INMAILS and Connected TV campaigns, which this client never creates. A campaign reused
by name keeps its rotation, and the result gets a warning step.

## Brand awareness (`brand_awareness.go`, #983)

`CampaignInput.Objective` `ObjectiveBrandAwareness` with `AwarenessGoal` `reach` or `impressions`
creates `BRAND_AWARENESS` / `MAX_REACH` or `MAX_IMPRESSION` (singular, as LinkedIn's API enum tables
spell it), costType CPM, no unitCost, name segment `Awareness`. `ValidateBrandAwareness` refuses a
missing goal, carousel reach, text, document, boost, a manual bid and a target cost before the
campaign group; a goal with another objective is refused too. The name-reuse lookup reuses a
same-name campaign only when it reports `BRAND_AWARENESS` and exactly the requested goal. Not yet
live-verified (probe on #983).

## Video views (`video_views.go`, #1000)

`CampaignInput.Objective` `ObjectiveVideoView` creates `VIDEO_VIEW` (singular, as LinkedIn's
allowable combinations page and create example spell it) / `MAX_VIDEO_VIEW`, costType `CPV`, no
unitCost, name segment `Video Views`, for a video create only. `ValidateVideoViews` refuses any
other create, a manual bid and a target cost before the campaign group. The name-reuse lookup
reuses a same-name campaign only when it reports `VIDEO_VIEW` and `MAX_VIDEO_VIEW`. Not yet
live-verified (probe on #1000).

## Bidding options and allowable combinations (`bid_options.go`, #1014)

`withManualCostType` turns a manual Website visits or Website conversions plan into costType `CPM`
(`CampaignInput.ManualCostType`). `withCostCap` turns an automatic plan into cost cap bidding: the
`CAP_COST_AND_MAXIMIZE_*` target `costCapTarget` picks for its objective, costType `CPM`, unitCost =
`CampaignInput.CostCap` at whole cents (`ValidateCostCap`). `checkBiddingCombination` then refuses
every plan whose objectiveType and optimizationTargetType LinkedIn's "Ad Budget Type Allowable
Combinations" does not allow (`allowedTargets`, plus the `MAX_REACH` pairings this service already
sends), and a manual, target cost or cost cap plan without a unitCost above zero, before any POST.
The name-reuse lookup takes the plan's costType: a cost cap create reuses only a campaign reporting
the same `CAP_COST_AND_*` target and objectiveType, and no other create reuses a cost cap campaign;
a manual CPM create reuses only a campaign reporting costType `CPM` and a manual target, and a
manual CPC create never one reporting `CPM`. Not yet
live-verified (probe on #1014).

## Extra targeting facets (`targeting_criteria.go`, #975)

`ageRanges`, `genders` and `yearsOfExperienceRanges` are `createOnly` entries of `targetingFacets`,
each a fixed value set (`ageRangeValues`, `genderValues`, `yearsOfExperienceValues`, 1 to 12).
`ageRanges` and `genders` are include-only (LinkedIn's "Special Note"); `yearsOfExperienceRanges`
takes at most two values (a lower and an optional upper limit). `ValidateTargeting` (a create)
accepts them; `PrepareTargetingUpdate` calls `validateTargeting` with `facetScope.create` false, so
the update lever refuses them as unknown facets and lists only the other facets, as before. The
deployment gate is in `internal/dispatch`.

## Search-based targeting facets (`targeting_criteria.go`, #1015)

`schools`, `degrees`, `fieldsOfStudy`, `titlesPast`, `employersPast` and `followedCompanies` are
`searchGated` entries of `targetingFacets` (schools, past employers and followed companies take
`urn:li:organization:<id>`; degrees `urn:li:degree:<id>`; fields of study
`urn:li:fieldOfStudy:<id>`; past titles `urn:li:title:<id>`), none include-only. `validateTargeting`
takes a `facetScope{create, search}`: `ValidateTargeting` accepts every facet (`allFacets`),
`ValidateCreateTargeting` takes both gates, and `PrepareTargetingUpdate` fails closed on them; the
dispatcher calls `PrepareGatedTargetingUpdate` with its gate, and the returned `TargetingUpdate`
records it (`SearchFacets`) so `UpdateCampaignTargeting`'s re-check accepts what was prepared. Out
of scope, a gated facet is an unknown facet and the accepted list does not offer it.
`SearchTargetingFacetsUsed` / `SearchTargetingFacetKeys` name them for the gate. Included
`titlesPast` and `employersPast` follow the `titles` and `employers` combination rules.

## List-based targeting facets (`targeting_criteria.go`, `targeting_entity_lists.go`, #1047)

`memberBehaviors` (`urn:li:memberBehavior:<id>`), `buyerGroups`
(`urn:li:standardizedProductCategory:<id>`), `companyCategory` (`urn:li:organizationRankingList:<id>`)
and `growthRate` (LinkedIn's five ranges, an enum) are `listGated` entries of `targetingFacets`, none
include-only, gated exactly like the search-gated ones: `facetScope` gains `list`,
`ValidateCreateTargeting` and `PrepareGatedTargetingUpdate` take a `listFacets` gate, and
`TargetingUpdate.ListFacets` records it. `ListTargetingEntities` runs LinkedIn's
`q=adTargetingFacet` finder (sent once) for one of them and keeps only entries a create accepts,
dropping `isTargetable: false`. `revenue` is not added: its value shape is undocumented.

## Lead Gen Form campaigns (`lead_gen.go`, #664)

`CampaignInput.LeadGen` (a form id and a button label) with `Objective` `ObjectiveLeadGeneration`
makes a lead gen create. `campaignBidding` plans it as `LEAD_GENERATION` / `MAX_LEAD` / `CPM` with
name segment `Leads`, automatic only. `ValidateLeadGen` runs before any POST: it normalises the
form (`<id>` or `urn:li:adForm:<id>`, a canonical positive int64), defaults the label to `REGISTER`
and checks it against `LeadGenCallToActionLabels`, and refuses a text format, a carousel or boost
(#673: the boost creative carries no form) format, the Audience Network,
a variant `CallToAction`, and the objective and form without each other. `checkLeadForm` then
reads `GET /rest/leadForms/{id}` before the campaign group: a form whose
`owner.sponsoredAccount` is not the account, an `ARCHIVED` one, or a 404 is a pre-flight
refusal; any other failure a plain error, nothing created. `createCreative` adds
`leadgenCallToAction: {destination: urn:li:adForm:<id>, label}` to every DRAFT creative.
`ListLeadForms` walks the owner finder (`q=owner&owner=(sponsoredAccount:<urn>)`, `owner` in
`preEncodedParams`) with `offsetWalk`, leaves out archived forms, fails on a form of another owner,
and sorts by name then id. All shapes are from the li-lms-2026-11 docs; none has been sent to a
live account.

## Lead Gen Form create (`lead_form_create.go`, #1067)

`NormalizeLeadFormDraft` checks a `LeadFormDraft` against LinkedIn's documented limits (the API
schema plus the Campaign Manager "Lead Gen Form specifications" page): headline 1-60, description
up to 160, an https privacy policy link (required), privacy text up to 2,000, up to 5 consents of
up to 500, 1-12 questions with at most 3 custom (prompts up to 100, `predefined_field` from
`LeadFormPredefinedFields`, each once; multiple choice 2-15 distinct options; text answer length
1-300), up to 20 hidden fields with distinct names up to 250, and an optional thank-you message
up to 300 with an https landing page and a `LeadFormThankYouCallToActions` button. The name,
option text and hidden value carry this service's own caps. Anything outside is refused, never
trimmed. `CreateLeadForm` normalises again, POSTs `/rest/leadForms` once (owner, creationLocale,
`state: DRAFT`, localized content keyed by the locale; questions named by their predefined field
or `customQuestion<n>`), and reads the id from `x-restli-id`; a 2xx without a positive integer id
is a `transportError`, so `IsOutcomeUnconfirmed` reports it. Not sent to a live account.

## Conversion rule create (`conversion_create.go`, #1073)

`NormalizeConversionRuleDraft` checks a `ConversionRuleDraft` against LinkedIn's documented values
(li-lms-2026-11 Conversion Tracking): `type` from `ConversionRuleTypes`, `attributionType` from
`ConversionAttributionTypes` (default LAST_TOUCH_BY_CAMPAIGN), both windows 1, 7 or 30 (defaults
30 and 7), `valueType` required from `ConversionValueTypes` (a value required with FIXED, refused
with NO_VALUE, optional with DYNAMIC; a positive decimal amount and an ISO 4217 code), and URL
rules as OR-of-AND groups of `ConversionMatchTypes` with no protocol. The name, group counts and
match value length carry this service's own caps. Anything else is refused, never dropped.
`CreateConversionRule` normalises again; a valued rule reads `CachedAccountCurrency` first and is
refused (`ErrConversionRuleInvalid`) unless the value's currency is the account's, or
(`ErrConversionCurrencyUnknown`) when the currency read fails in a way a retry may fix, with no POST
either way; a read refused on the credential or with a definite 4xx is returned as it is. It
then POSTs `/rest/conversions` once and reads the id from `x-restli-id`; a 2xx without a positive
integer id is a `transportError`, so `IsOutcomeUnconfirmed` reports it. Not sent to a live account.

## Variant name, call to action and description (`variants.go`, #588, #589)

`CreativeVariant` carries three optional strings. `Name` becomes the creative's `name` through
`creativeName` (whitespace runs collapsed, trimmed, cut to `maxCreativeNameLen` = 255; dashes kept,
unlike ad copy); empty keeps `<event> | variant-N`. `CallToAction` is sent by `createDarkPost` as
`contentCallToActionLabel` with `contentLandingPage` = the variant's UTM URL; empty sends neither,
the shape sent before. `Description` is `content.article.description`, normalized like intro text
(`normalizeCreativeText`) and cut to `maxDescriptionLen` = 300, LinkedIn's single-image ad maximum
(the Article Ads schema allows 4,085); empty sends `""` as before.

`ValidateVariantFields` is the one authority: every `CallToAction` must be exactly one of
`CallToActionLabels` (Posts API `ContentCallToActionLabel` at 202611, unchanged from 202602; `BUY_NOW`/`SHOP_NOW`
included since 202504), and no two names may match once normalized. `CreateCampaign` runs it
before the campaign group — LinkedIn would refuse a bad label only on the dark post, after the
group and campaign exist — and the dispatcher's `PreflightCreate` runs it for the synchronous 400.
A call to action on an article dark post has not been sent to a live account yet.

## Targeting update (`targeting_update.go`, #666)

`PrepareTargetingUpdate(t, geoURNs, employerExclusions)` is pure: 1-100 distinct canonical
`urn:li:geo:<id>` locations, `ValidateTargeting` with the exclusions merged, and — when no include
clause names `interfaceLocales` — one added clause `{interfaceLocales: [UpdateLocale]}`
(`urn:li:locale:en_US`, the locale every create sends); ten clauses without one are refused.
`UpdateCampaignTargeting` re-prepares, renders the criteria with `customTargetingCriteria` (the
create's builder, now taking the exclusions as an argument so the cached lever client, which has
none in its runtime config, can use it) and sends one `PARTIAL_UPDATE` whose `$set` holds
`targetingCriteria` alone (`withSendOnce`). A definite 400/422 is `ErrTargetingUpdateRefused`;
`TargetingUpdateReason` returns the client-safe sentence for it and for `ErrTargetingInvalid`. Not
probed live.

## Targeting readback (`targeting_read.go`, #851)

`GetCampaignSettings` keeps the campaign's raw `targetingCriteria` and its `locale` (`en_US`).
`ParseTargetingCriteria` is `customTargetingCriteria`'s inverse: the one include clause whose only facet
is `locations` or `profileLocations` becomes `GeoURNs` and `LocationFacet`, every other clause an
`Include` entry in LinkedIn's order (facet URNs shortened to their key, empty lists and empty clauses
dropped), `exclude.or` the `Exclude`; `interfaceLocales` values are listed apart. Facet names are not
checked (an unknown one is left for `PrepareTargetingUpdate` to refuse); a shape it cannot represent is
`ErrTargetingUnreadable`: not the and/or nesting, a key that is not a facet URN, non-string values, no
location clause, two, or a location facet beside another. `WithoutEmployerExclusions` drops given
employers (by id) from `exclude.employers`.

## End-date update (`schedule_update.go`, #873)

`PrepareScheduleUpdate(current, endDate, now)` is pure and decides the lever's rules from the campaign
`GetCampaignSettings` read. The end the campaign already has returns `Unchanged` first, before every
rule below, so a retry after a confirmed write whose row update failed reconciles even once that end has
passed or the campaign completed (the dispatcher's account/provenance checks still run). Refused as `ErrScheduleUnwritable` (409): status unreported, terminal,
`ARCHIVED` or `COMPLETED`; start or group unreported; already ended; an unreadable budget or none; or both
budgets (a daily-capped lifetime campaign, which LinkedIn runs only on a continuous schedule, so its
group's end bounds it). Refused as `ErrScheduleInvalid` (400): not a YYYY-MM-DD calendar date, an end
(23:59:59.999 UTC of the day, as `toMs` sends it) already past or not after the start, or a lifetime
total a longer flight (an end added or moved later; never a shorter or unchanged one) puts under
`ValidateFixedScheduleLifetime`'s $10-a-day floor (#633); a lifetime
total not reported in USD is `ErrScheduleUnwritable`, since that floor is USD-only (#636). LinkedIn
names no rule against shortening a fixed-schedule lifetime budget, so shorter ends pass.
`UpdateCampaignEndDate` sends nothing when the end is unchanged; otherwise it widens the campaign group
first when it ends earlier (`widenGroupForEnd`: refused before any write for a campaign with no end of its own, whose
group end stops it, or a group reported without a name; otherwise the event's `eventGroupLocks` by the group's name, a re-read of the group (a same-event create may
have widened it while the call waited; covering now means no widening), then
a refusal when the campaign's own end is later than the group's (the group's end stops it), then
`findUnboundedCampaignInGroup` with cappedOnly false and the group's end, which refuses when any other campaign of the
group that can still serve (statuses outside `cappedSearchIgnoredStatuses`) has no end of its own or one later than
the group's, a daily-only one included, then
`ensureCampaignGroupCoversEnd` with capped false, whose capped-sibling refusal becomes
`ErrScheduleUnwritable`; any other failure is `ErrScheduleGroupNotCovered`), then sends one
`PARTIAL_UPDATE` `{"patch":{"$set":{"runSchedule":{"start":<campaign's own>,"end":<new>}}}}`
(`withSendOnce`; LinkedIn makes the start immutable). A definite 400/422 is `ErrScheduleUpdateRefused`;
`ScheduleUpdateReason` returns the client-safe sentence. `readCampaignGroupSchedule` now also returns
the group's name. Not probed live.

## Pause or resume one creative (`creative_status.go`, cs#982)

`GetCreativeState` reads ONE creative (`GET /adAccounts/{a}/creatives/{urn}`, held to
`identityjson` and checked to describe the creative asked for; an answer with no usable campaign is
`ErrCreativeUnreadable`) and returns its campaign, account and `intendedStatus`. `SetCreativeIntendedStatus` sends one `PARTIAL_UPDATE` of `intendedStatus`
(`withSendOnce`): LinkedIn's in-review 400 (`isInReviewPauseRejection`) is `ErrCreativeInReview`, any
other 400/422 `ErrCreativeStatusRefused`, an ambiguous outcome `IsOutcomeUnconfirmed`.
`ActivateCampaignAndCreativesHolding` is the ACTIVATE cascade for a row holding deliberately paused
creatives: it discovers the campaign's creatives with every finder page held to `identityjson` (so a
repeated key cannot hide a held creative), reads each held one first (ACTIVE
`ErrHeldCreativeActive`; PAUSED, DRAFT, a terminal status, or a read reporting another campaign is
left as it is, so the record can always be cleared), refuses a campaign whose every creative is held (`ErrAllCreativesHeld`), then lifts the
rest (`applyCreativesStatus`, the loop `updateCreativesStatus` now shares) and the campaign last.
Not probed live.

## Add one creative (`creative_add.go`, cs#1035)

`AddCreative` builds ONE creative under an existing campaign exactly as `CreateCampaign` builds a
variant: `ValidateCreativeAdd` (the create's per-variant check, `validateVariantContent`, now shared,
plus `ValidateVariantFields`, the video/image kind and no call to action on lead gen), then
`uploadVariantImages` or `uploadVariantVideos`, `createDarkPost` or `createVideoDarkPost` and
`createCreative` (DRAFT, the lead gen button when given), every write `withSendOnce`. A failure after
the dark post may exist is a `CreativeAddError` naming it (its cause unexported, reachable through
`Unwrap`). With less than `CreativeAddWriteReserve` of the context's deadline left once the media is
ready, nothing is written (`ErrCreativeAddNoTime`). `CheckCreativeAddFit` decides from the
campaign read (now carrying `type` and `format`) whether it takes the creative;
`CountCampaignCreatives` is the strict finder's count. Not probed live.

## Archive a campaign (`campaign_archive.go`, cs#1040)

`DecideArchive` reads a `CampaignSettings`: ACTIVE is `ErrArchiveActive`, PAUSED, DRAFT and COMPLETED
are archived, ARCHIVED sends nothing, anything else is `ErrArchiveUnwritable`. `ArchiveCampaign`
sends one `PARTIAL_UPDATE {status: ARCHIVED}` (`withSendOnce`); a 400/422 is `ErrArchiveRefused`, an
ambiguous outcome `IsOutcomeUnconfirmed`. Not probed live.
