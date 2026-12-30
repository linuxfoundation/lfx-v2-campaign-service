---
type: "Architecture Doc"
title: "Meta Ad-Set Monitor and Pause/Resume"
description: "Ad-set-level monitor-and-optimize for Meta: a live read of a campaign's ad sets with status, own budget and delivery counters, and a single-ad-set pause/resume guarded by the campaign row's ETag, provenance proven before any write, ACTIVATE limited to the recorded ad set, one unretried write answered APPLIED / ALREADY_IN_STATE or a 503 when unconfirmed, and a deliberate pause of the recorded ad set kept on the campaign row so a campaign resume leaves it paused."
resource: "internal/service/meta_ad_sets.go"
---

# Meta Ad-Set Monitor and Pause/Resume

`GET /projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/meta-ad-sets?window=…`
(`list-meta-ad-sets`) and
`POST …/campaigns/{campaign_id}/meta-ad-sets/{ad_set_id}/status` (`toggle-meta-ad-set-status`),
both `campaign_manager`, LFXV2-2665. On Meta the ad set — not the campaign — holds the budget,
the schedule and the targeting, so a campaign-level read hides which ad set is spending and a
campaign-level pause stops all of them. These two endpoints work one level down.

Both are capabilities only `MetaDispatcher` implements (`service.MetaAdSetReader`,
`service.MetaAdSetStatusToggler`); every other platform is `400` before anything is contacted.
Neither route needed a chart edit: both nest under `/briefs/**` (RuleSet) and `briefs(/.*)?`
(HTTPRoute); `parity_test.go` pins both paths.

## The read

Three kinds of GET, all or nothing (`meta.Client.ListCampaignAdSets`):

| Request | Bound | Checks |
|---|---|---|
| `GET /{campaign_id}/adsets?fields=id,name,status,effective_status,issues_info,learning_stage_info,daily_budget,lifetime_budget,bid_strategy,campaign_id,account_id&limit=100` | 10 pages (`after` cursor, never Meta's `paging.next` URL, which carries the token) | canonical unique id; `campaign_id` = this campaign; `account_id` = the connection's (else `ErrAdSetAccountMismatch` → `ErrCampaignUpstreamIdentityMismatch`, 409); status tokens `^[A-Z][A-Z0-9_]{0,63}$`; integer budgets, not both; `issues_info` (Meta brief E4) is bounded free text; a malformed one, or an unreadable `learning_stage_info` (#993), is dropped, never failing the read (see `internal-platform-meta.md`) |
| `GET /act_{id}?fields=currency` | one | ISO 4217 code |
| `GET /act_{id}/insights?level=adset&fields=adset_id,campaign_id,impressions,clicks,spend,account_currency&filtering=[campaign.id EQUAL id]&date_preset=…&limit=500` | 20 pages | `campaign_id` = this campaign; canonical `adset_id` at most once; `account_currency` = the account's; counter ABSENT = 0, explicit `null` or non-string refused |

Every page passes `identityjson.Check` on its RAW bytes before decoding. A `paging.next` on the
last allowed page, a missing or repeated cursor, or a missing `data` field fails the read rather
than truncating it. The window maps through the metrics read's `date_preset` allow-list.

An Insights row for an ad set the listing did not return (deleted or archived since) is reported
with `listed: false` and its counters only, so the campaign's spend is never under-reported.
Budgets are rendered by `formatMinorUnits` with the account currency's offset — the settings
readback's rendering — and are absent (never guessed) for an unmapped currency or a CBO ad set.

Provenance is the settings readback's: unknown provenance (`ErrCampaignProvenanceUnknown`) is 409
before a credential is resolved; a recorded account that differs from the connection is 409 with
zero requests. Graph 100/33 on the campaign is unverifiable (503), never a 404: the only 404 is a
missing campaign row — or a project with no Meta connection at all (404, as on every sibling
lever), matched on `domain.ErrConnectionAbsent`, which only the connection lookup's absence
(`noOwnConnection`) carries, never on a bare `ErrNotFound`. A stored platform campaign id that is
not a canonical Meta id is refused locally with `ErrStoredPlatformIDInvalid` (409) — Meta is never
asked, so the answer never claims Meta reported anything.

## The toggle

Order, every refusal before the write:

1. Service: If-Match parsed (428), status enum and `ad_set_id` format (400), row loaded (404),
   version compared (412), capability (400), the campaign toggle's row-state rule (pending /
   orphan 409; `created_degraded` may only pause), no platform campaign id (409). Then the
   campaign's write lock is claimed at the version.
2. Dispatcher: provenance as for the read (409, zero requests); `ACTIVE` on a row that records no
   ad set — an ADOPTED campaign — refused (`ErrCampaignNotProvisioned`, 409, zero requests), the
   campaign toggle's rule; `ACTIVE` on any ad set OTHER than the recorded one refused
   (`ErrMetaAdSetNotRecorded`, 409, zero requests) — a hand-added ad set's targeting was never
   verified here; `PAUSED` allowed on any of the campaign's ad sets.
3. `GET /{ad_set_id}?fields=id,campaign_id,account_id,status`: must report this campaign under
   the connection's account (`ErrMetaAdSetNotInCampaign`, 409); `DELETED`/`ARCHIVED` is
   `ErrMetaAdSetUnwritable` (409); any other unrecognised status, or any read failure (100/33
   included), is a definite 503 — nothing was written.
4. Already at the requested status → `ALREADY_IN_STATE`, nothing sent.
5. The service's `beforeWrite` hook, when it passed one (a PAUSE of the recorded ad set not yet
   on record — see below): run once, here, after every guard; if it fails nothing is sent.
6. ONE `POST /{ad_set_id} {"status": …}` via `do(..., retryThrottle=false)` — never repeated.

### Write-safety classification (`meta.ClassifyAdSetWrite`)

REJECTED is OPT-IN: only a Graph error envelope that DECODED CLEANLY (no `json.Unmarshal` error —
a type mismatch such as `"is_transient":"true"` leaves a half-read envelope) from a body
`identityjson.Check` accepted (`APIError.EnvelopeParsed`); unknown extra fields are fine, the
decoder does not disallow them; with a non-zero code other than 1
(unknown error) or 2 (service temporarily unavailable), `is_transient` false, a 4xx status other
than 408, and not a throttle, says "nothing was changed". Every other `*APIError` — including a
missing, zero or non-numeric code and a duplicated or case-folded key — is UNCONFIRMED. APPLIED
likewise requires a 2xx body that passes the identity check and carries `"success": true`; a
duplicated or case-folded `success` is UNCONFIRMED.

| What happened | Class | Answer |
|---|---|---|
| 2xx with `{"success":true}` | APPLIED | 200 `APPLIED` |
| Read showed requested status | — (not sent) | 200 `ALREADY_IN_STATE` |
| 2xx without `success:true`, or undecodable | UNCONFIRMED | 503 "unconfirmed — read the ad sets before retrying", lock held 30 s |
| 429, or a Graph rate-limit code (not retried) | UNCONFIRMED | same |
| 5xx, 3xx, 408, unreadable/HTML body, `is_transient`, code 1 or 2 | UNCONFIRMED | same |
| Transport failure / timeout after connect | UNCONFIRMED | same |
| Context already done, pre-connect dial error, request build | NOT_SENT | 503 "nothing was changed" |
| Definite 4xx (parsed envelope, not transient, not code 1/2/throttle) | REJECTED | 503 "nothing was changed" |

UNCONFIRMED is answered exactly as `toggle-campaign-status`, the budget lever and keyword actions
answer it: a 503 with fixed text and no result (so no ETag), with the write lock held for
`unconfirmedLockCooldown`. The ambiguity rule underneath is the create path's
(`IsOutcomeUnconfirmed` → `createOutcomeAmbiguous`). Client messages are fixed sentences; Meta's
text is logged.

### Other failures

| Case | Answer |
|---|---|
| Pre-write ad-set read fails or is unverifiable (100/33 included) | 503 "nothing was changed" |
| No Meta connection | 404 |
| Connection unusable / no ad account selected | 409 |
| LF system connection unusable or missing, credential decryption, service defect | 500 |
| Provenance unknown, account mismatch, invalid stored id, ad set not this campaign's/account's, not recorded (ACTIVE), adopted (ACTIVE), DELETED/ARCHIVED | 409 |
| APPLIED, but `VerifyClaimedVersion` finds the row changed or deleted | 409 "the ad set's status WAS changed on Meta, but this campaign was modified or deleted by another request meanwhile; read the ad sets before retrying" |
| APPLIED, but the row verification itself errors | 503 stating the status WAS changed on Meta |

### ETag

The ad set's STATUS is not a column of the campaign row. When a call records or clears the
deliberate pause (below) the row is written through `ReplaceCampaign` on the claim holder's
connection — version bumped, index event co-committed — and the `200`'s `ETag` is the new
version. An error response carries NO `ETag` (Goa writes it in the 200 encoder only), yet the row
may still have been bumped on some 503 paths (an UNCONFIRMED pause, or a definite refusal after the
record was written and withdrawn), so after any error a caller re-reads the campaign for its
current version before retrying. Otherwise nothing
is persisted and the `ETag` is the row's unchanged version — the precedent of pausing a
`created_degraded` campaign — after `VerifyClaimedVersion` has proved no other writer changed the
row under the claim (409 if one did). If-Match still serialises this write with every other
campaign writer through the claim.

## A deliberate ad-set pause survives a campaign pause/resume (decided 2026-10-13)

Product decision: **a deliberate pause of the campaign's recorded ad set made here survives a
campaign pause and resume.** `toggle-campaign-status` ACTIVE on Meta normally cascades to the
recorded ad set and its ads (`UpdateCampaignAndChildrenStatus`); when the row holds a pause of
that ad set it instead calls `meta.Client.ActivateCampaignHolding` with the ad set held, which activates the ads
and then the campaign (last, as always) but never posts the ad set. Its ads are activated so a
later resume of the ad set alone is enough to serve; the paused ad set gates them meanwhile. A
campaign PAUSE cascades exactly as before.

**The record is checked against Meta before it is honoured.** It is this service's record, not
Meta's: an UNCONFIRMED pause that never applied, or an ad set re-activated in Ads Manager, leaves
it over an ACTIVE ad set, and a holding activation would then switch on the ads and the campaign
over a serving ad set. So before a holding activation the dispatcher READS the held ad
set (`GET /{ad_set_id}?fields=id,campaign_id,account_id,status`, `verifyMetaHeldAdSetPaused`). Its
CONFIGURED status decides, because an ad set under a paused campaign is effectively
`CAMPAIGN_PAUSED` whatever it is configured to, and the configured status is what serves once the
campaign is ACTIVE:

- `PAUSED`, or `DELETED`/`ARCHIVED` (which cannot serve): proceed.
- `ACTIVE`: `domain.ErrMetaHeldAdSetActive`, a definite 409, and nothing is written. Refusing
  rather than pausing it here keeps the campaign toggle from writing an ad set's status the
  operator did not ask for in this call. The 409 names the remedy: pause the ad set, or clear the
  record by resuming it, through `toggle-meta-ad-set-status`, then resume the campaign.
- Unreadable, reported under another campaign or account, or an unrecognised status: the
  toggle's 503 "the campaign was not modified". Only a read preceded it, and nothing is activated.

The ad set must be reported under the connection's account or, when that selection was cleared
after the pause, the account the campaign was created under (its recorded provenance), as the
toggle itself supports a cleared selection. With neither known it fails closed.
Without a record nothing extra is read (`TestMeta_ToggleStatus_HeldActivationReadsTheAdSetFirst`,
`…UnheldActivationDoesNotReadTheAdSet`).

**Where it lives.** In the row's existing `result` JSON (the create path's untagged
`meta.CampaignResult` blob) under the extra key `UserPausedAdSetID` — no migration, no new
column (the column is Meta-only state; `metaAdSetID` records why the ad set id itself is not a
column either). `model.WithMetaUserPausedAdSet` rewrites only that key, preserving every other;
`model.MetaAdSetHeldPaused` is true only when the key names the recorded `AdSetID`. A
re-dispatch writes a fresh `result` with a fresh ad set, so a record cannot outlive its ad set.

**What is tracked.** Only the RECORDED ad set — the only one the campaign cascade touches. A
hand-added ad set (pause allowed, activate refused) and every ad set of an ADOPTED campaign (which
records none; #288's rule — PAUSED allowed, ACTIVE refused) record nothing, and those calls
behave exactly as before.

**When it is set, kept and cleared** (service `ToggleMetaAdSetStatus`, all under the campaign's
write lock):

| Lever call on the recorded ad set | Record |
|---|---|
| PAUSED, write about to be sent | SET first, through the dispatcher's `beforeWrite` hook (after every guard and the pre-write read); if that row write fails nothing is sent — 503 "nothing was changed on Meta", or 409 if the row changed |
| PAUSED → APPLIED | stays set; `VerifyClaimedVersion` at the new version |
| PAUSED → ALREADY_IN_STATE (e.g. the campaign pause already paused it) | SET after the answer; a failed row write is 503/409 saying the ad set is already paused but the pause was not recorded |
| PAUSED → **UNCONFIRMED** | **stays set** (settled before the 503 if its own write was unconfirmed) — unknown is treated as paused, so a later campaign resume does not re-activate an ad set the user may have paused; the usual 503 and 30 s lock cooldown. NOT guaranteed when that 503 says the record could not be confirmed, or the write lock was lost: clients re-read `deliberately_paused` rather than assume it |
| PAUSED → REJECTED / NOT_SENT (definite) | withdrawn; if the withdrawal cannot be established the answer is a 503 saying the ad set may be shown deliberately paused while active (resume it here to clear), never "nothing was changed" |
| ACTIVE → APPLIED or ALREADY_IN_STATE | CLEARED (the `ReplaceCampaign` compare-and-swap is the row check); a failed clear is 503/409 saying the ad set WAS resumed (it is ACTIVE) and that, if `deliberately_paused` is still true, it must be resumed here again to clear the stale hold — until then a campaign resume is refused with 409 |
| ACTIVE → **UNCONFIRMED** or any failure | **stays set** — the ad set may still be paused; keeping it held never spends unasked |

**Ambiguous commits (PR #309).** `ReplaceCampaign` tells two COMMIT failures apart. If the
SERVER answers the COMMIT with an error (a `*pgconn.PgError`, such as a deferred trigger raising,
or `pgx.ErrTxCommitRollback`) whose SQLSTATE does not itself leave the outcome open (08007, 40003,
class 08, 57P01/57P02 do), the rollback is CONFIRMED: a definite failure, so nothing is on
record and the pause is not sent. If the acknowledgement is LOST (a broken connection, an I/O
error, the deadline passing while the answer is awaited), PostgreSQL may have committed; only
that case is marked `domain.ErrWriteOutcomeUnknown` (the hazard `reconcileAmbiguousAudienceCommit`
handles for audiences). Every record write
goes through `writeMetaAdSetRecord`, which never reads that as "not written". It reconciles ON THE
CLAIMED CONNECTION, never a second pooled one beside it — the claim pins its connection for the
whole request, so a fresh one would starve on a saturated pool (certain with `pool_max_conns=1`),
the trap `ReplaceCampaign`'s own connection reuse avoids. Each step is bounded by
`persistResultTimeout`:

1. The same version-guarded write is repeated on the claimed connection — which doubles as the
   usability check. Success means the first attempt rolled back and the record is now written;
   `ErrPreconditionFailed` (a guarded UPDATE waits on the row lock of a transaction still
   resolving) means it landed, accepted only when `VerifyClaimedVersion` on the claimed
   connection shows exactly the next version with the intended record.
2. Any other failure means the claimed connection is unusable: the claim is handed back
   (`ReleaseCampaignLock`, which destroys a broken connection and frees its slot) and exclusive
   ownership is TAKEN AGAIN with `ClaimCampaignVersion` — a try-lock, as every writer takes it.
   Nothing continues without a SUCCESSFUL re-claim: another writer (a campaign resume, say) may
   take the claim in the gap, so a failed re-claim FAILS CLOSED — nothing is sent to Meta and
   nothing more is written, and the 503 says the record and the ad set's status are unconfirmed
   and to re-read the ad sets. Once re-claimed the answer is definite wherever it can be:
   - At the old version, the first attempt is proven not to have landed. The write is made on
     the new claim, and only that write's own ambiguous commit counts as "unknown"; any other
     failure is a definite "not recorded", and nothing is sent.
   - At the next version, the first attempt landed if that row carries the record. If it does
     not, another writer moved the row and the first attempt did not land (had it landed, that
     writer would have moved it to +2). That is a definite 409 and nothing is sent.

   The request's deferred release, cooldown and later writes follow the new claim.

   When the claim is lost while recording AFTER Meta's confirmed answer (the record of an
   ALREADY_IN_STATE pause, or the clear after a resume), the 503 states the confirmed status
   outcome and reports only the record as unconfirmed. It is not the pre-write answer, which
   says the status is unconfirmed and nothing was sent.

   Every answer where the record could not be brought in line with Meta's confirmed outcome
   (`pauseRecordErr`: lost claim, unknown write, failed write, row changed) ends with advice
   that depends on the OPERATION, because the flag means opposite things. After a pause, re-read
   `deliberately_paused` (always a boolean in the read, so a missing record reads `false`) and,
   if it is `false`, pause again, since a campaign resume would otherwise re-activate the ad set.
   After a resume, `false` means the clear succeeded; only a flag STILL `true` needs another
   resume of the ad set. The message says the ad set is ACTIVE and that a campaign resume is
   refused with 409 while that stale hold stands, never that the ad set is still paused. Every
   variant, including the row-changed 409, ends by telling the caller to re-read the CAMPAIGN for
   a fresh ETag before retrying: the ad-set read returns none, and a record write may have bumped
   the version, so the old If-Match would get a 412
   (`TestAdSetRecordErr_AdviceIsOperationSpecific` pins the exact texts for every branch).

Anything else is "unknown". The state that must never arise is a pause on record over an ad set
that was never paused (`deliberately_paused` while it serves), so a pause whose record may have
landed is ALWAYS sent — pausing never spends: landed or rewritten → the normal path; unknown → the
pause is still sent, then the record is settled from a read at the old or next version on the
claim's connection (a 503 "could not be confirmed" if even that fails, with the ad set paused on
Meta, so it cannot serve despite the record). The record is settled the same way when Meta's own
answer is UNCONFIRMED or unrecognised, BEFORE the 503 and before the cooldown starts: an
unconfirmed pause counts as paused, so the record must be on the row, or a later campaign resume
would re-activate an ad set Meta may have paused. If even that settlement cannot be confirmed,
the 503 says so (re-read `deliberately_paused` and pause again before resuming the campaign).
Only a DEFINITE rollback (any error without the sentinel, including a server-rejected commit)
suppresses the pause. A withdrawal and a clear-on-resume are reconciled the same way. On a
ONE-connection pool, `TestLiveMetaPauseRecordConfirmedRollbackSendsNothing`,
`TestLiveMetaPauseRecordReconcilesWithoutASecondPooledConnection` (a real lost acknowledgement,
after which pgx closes the claimed connection, so the claim is re-taken) and
`TestLiveMetaPauseRecordRejectedOnTheReTakenClaimSendsNothing` cover these outcomes. The unit test
`TestToggleMetaAdSetStatus_ConcurrentToggleInTheReclaimGapStopsThePause` runs a real campaign
resume that takes the claim in the gap: the pause is not sent.

**Concurrency.** The record and the campaign toggle are serialised by `ClaimCampaignVersion`: a
campaign resume racing a pause in flight is refused (409, nothing sent), one on the ETag read
before the pause is 412, and the next one reads the record
(`TestToggleMetaAdSetStatus_RacesTheCampaignToggleThroughTheWriteLock`).

**Read.** `list-meta-ad-sets` reports `deliberately_paused` on the recorded ad set — this service's
record, not Meta's — so the UI can explain why an ad set stayed paused after a campaign resume and
that resuming it here is the way to clear it. Meta's `status` alone cannot say that.

## The ads under one ad set

A read-only listing of one ad set's ads (`list-meta-ads`, decision D7 first step) reuses this
read's provenance, raw-body checks and error mapping; see
[Meta Ad Read Under an Ad Set](meta-ads.md).

## Per-ad pause/resume (#550, gap 14)

`POST …/meta-ad-sets/{ad_set_id}/ads/{ad_id}/status` (`toggle-meta-ad-status`) is this lever for one
ad, behind `META_AD_PAUSE_ENABLED` (default off; off, the endpoint is 400 before the row is read). It
is `BriefService.ToggleMetaAdStatus` → `Orchestrator.ToggleMetaAdStatus` →
`MetaDispatcher.ToggleMetaAdStatus` (`internal/dispatch/meta_ad_status.go`), mirroring each ad-set
step: If-Match and the claim, provenance, `GET /{ad_id}?fields=id,adset_id,campaign_id,account_id,status`
proving the ad is under `ad_set_id`, this campaign and the connection's account
(`ErrMetaAdNotInAdSet`), ACTIVATE only under the recorded ad set (`ErrMetaAdNotRecorded`; an adopted
row is `ErrCampaignNotProvisioned`), `DELETED`/`ARCHIVED` refused (`ErrMetaAdUnwritable`),
ALREADY_IN_STATE sending nothing, and one unretried `POST /{ad_id}` (`meta.Client.UpdateAdStatusOnce`,
which shares `updateStatusOnce` with the ad-set write) classified by `meta.ClassifyAdSetWrite`.

**The record.** The owner decided (2026-11-14) that the resume cascade follows #309's rule for ads
too: it must not re-activate an ad an operator paused. A pause of an ad of the recorded ad set adds
its id to `UserPausedAdIDs` in the row's Result blob (`model.WithMetaUserPausedAd`), under exactly
the ad-set record's rules — written by the beforeWrite hook before the pause is sent (or after
ALREADY_IN_STATE), withdrawn when the write definitely changed nothing, cleared only by a CONFIRMED
resume. The record writes reuse the ad-set lever's reconciliation (`writeMetaAdSetRecord` and its
helpers now take a `metaPauseRecord`: what to apply and how to recognise it landed). On ACTIVATE,
`ToggleStatus` reads every held ad first (`verifyMetaHeldAdsPaused`; ACTIVE is
`ErrMetaHeldAdActive` → 409, unreadable → 503, nothing written) and then runs
`meta.Client.ActivateCampaignHolding`, which skips each held ad's POST (and the held ad set's, when
both apply). PAUSE still cascades to every ad. The record is honoured whatever the flag says, so
turning the flag off never re-activates a paused ad. `list-meta-ads` reports `deliberately_paused`
per ad of the recorded ad set.

Gateway: the path nests under `/briefs/**`, so it inherits the HTTPRoute briefs match and the
`campaign_manager` RuleSet rule like its siblings; `parity_test.go` pins it.

## Campaigns with several ad sets (#1161)

A campaign made with `metaConfig.adSets` records each ad set in `Result.AdSets` and leaves `Result.AdSetID` empty.
Everything above that says "the recorded ad set" holds for each of them (`model.MetaAdSetRecorded`): `recorded` is true
on each, each can be activated and paused on its own, and a hand-added ad set still cannot be activated.

- Deliberate pauses are a list, `UserPausedAdSetIDs`. A campaign with one ad set keeps `UserPausedAdSetID`.
  `model.WithMetaAdSetPause` picks the key.
- A campaign resume first READS every held ad set and ad, then lists the ads of every ad set. A held one that is
  really active, or an ad set without ads that is not held, is a 409 with nothing written. A held ad set that is
  `DELETED` or `ARCHIVED` is left out, so it cannot stop the others. So are the ads the create recorded in it, held or not; with nothing left to serve it is a
  409. It then activates each ad set's ads and the ad set, and
  the campaign last.
- A campaign pause sends the campaign first, then every ad set and its ads.
- A change of the bid is a 409: the ad sets share one.

Editing (#1163):

- The budget, targeting and add-ad requests name the ad set (`ad_set_id`; inside `meta_targeting` for targeting).
  `metaAdSetForEdit` picks it before any request: without an id, or with one the row does not record, 409. A campaign
  with one ad set needs no id and accepts its own. An adopted campaign keeps its own refusal.
- Every rule is judged on that ad set: its locations, audience and EU disclosures for targeting; its cost cap and
  link-click bid cap, as Meta reports them, for a budget (`checkMetaBudgetAgainstBid`, 400); its ads for the goal, the
  replaced ad and the variant number of a new ad. A special ad category is the campaign's and binds each.
- A new budget is recorded on the ad set in `Result.AdSets`, and the row's budget becomes the sum
  (`model.RecordMetaAdSetBudget`), so pacing stays right. If Meta took it but the result cannot record it, the answer is
  500 and the row is not saved. An ad set whose bid Meta reports incompletely is refused before the write. A new targeting is recorded in that ad set's entry of the
  snapshot's `adSets`, found by name; a snapshot `update-campaign` replaced is left alone.
- An end date goes to every recorded ad set. All are read and checked before the first write, and one that already has
  the end is not written. One that Meta reports deleted or archived is left out,
  because it cannot run again; when all are, the change is refused. If a write fails once some ad set has
  the new end, or its outcome is unclear, the answer is 503 and says which ad sets have the new end and which do not.
  The row keeps the old end, and sending the same end again finishes the change. After Meta's definite refusal
  it does not, so that 503 names the refusal and says to fix the ad set first. The write lock is held for the cooldown
  only when an outcome is unclear.

## Adding or replacing an ad (#1105)

`POST …/campaigns/{id}/meta-ads` (`add-meta-ad`, behind `META_AD_ADD_ENABLED`, default off) adds one ad to
the campaign's recorded ad set (with several, the one `ad_set_id` names), built as the create builds a variant. New copy or media on a live
campaign is a new ad; an existing creative is not edited. Adopted, carousel, boost and dynamic creative campaigns are
refused, and so is a brief that is not approved, because the brief supplies the landing page.

- The ad is created PAUSED; `activate` sends one ACTIVE. Adding records nothing on the row, so an ad left
  PAUSED is activated by the next campaign resume like the campaign's other ads.
- `replaces_ad_id` pauses an ad of the same ad set after the new one is confirmed ACTIVE, through the
  per-ad lever above, which records the deliberate pause.
- The button, lead form, Instagram identity, Advantage+ creative setting and partner (#1224) come from the row's
  config snapshot. A partner campaign also needs `global_marketing_ops` for this call, as for its create. A HubSpot token sent on the create request alone is not in it: the new ad's `utm_campaign`
  uses the brief's token, else its event slug.
- `utm_content` is `variant-<n>`, n the ads Meta lists in the ad set plus one. A number can repeat if Meta
  leaves deleted or archived ads out of that list (not verified live).

The whole flow is unverified against a live ad account.

## Automated rules (#1209)

`GET` and `POST …/campaigns/{id}/meta-rules`, `POST …/meta-rules/{rule_id}/status` and `DELETE …/meta-rules/{rule_id}`,
all `campaign_manager`. Meta checks a rule every half hour, every hour or daily, and pauses the campaign, its ad sets
or its ads when every condition holds. The writes are behind `META_AD_RULES_ENABLED`, default off.

- The ad account is shared, so a rule always names this campaign, and only a rule limited to it is shown or changed.
- Pausing is the only action made. A rule from Ads Manager that does something else can be turned off or deleted here,
  not turned on.
- LFX is not told when a rule pauses something. The row's status stays as it was, and no deliberate pause is recorded,
  so a campaign resume here also resumes the recorded ad sets and ads a rule paused.
- Who asked for each write is in `platform_action_log`, written before Meta is called. A write that cannot be recorded
  is not made.

No rule has been written against a live ad account.

## Leads (#1210)

`GET …/campaigns/{id}/meta-leads` returns what people sent through the Instant Forms of the campaign's own ads, with
each consent box. It is behind `META_LEADS_ENABLED`, default off, and needs `global_marketing_ops`, because the answers
are personal data. LFX keeps no copy and sends the leads nowhere else.

## Verified from Meta's docs only (not against a live account)

The `/adsets` edge's default population (whether DELETED/ARCHIVED ad sets are omitted — the
`listed: false` path covers either answer), `level=adset` Insights carrying `adset_id` and
`account_currency`, the `campaign.id EQUAL` filter, and `POST /{ad_set_id}` answering
`{"success": true}`.
