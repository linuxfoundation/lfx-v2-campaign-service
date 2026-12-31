---
type: "Go Package"
title: "internal/service"
description: "Campaign service business logic, including Readyz (DB-backed readiness) and Livez (process-only liveness)."
resource: "internal/service"
---

# internal/service

Package service contains the campaign service business logic, including the
implementation of the generated Goa service interfaces.

`GET /readyz` ANDs an optional `ReadinessChecker` (the PostgreSQL pool when
wired) into readiness with a ~2s timeout and returns `503` when the dependency
is unhealthy. `GET /livez` remains process-only so database outages do not
trigger Kubernetes restarts.

`AudienceService` implements the built-audience endpoints (the "B2" resource,
epic LFXV2-2770): create/get/list/update of a `campaign_audiences` row subordinate
to a brief. An audience is a POINTER + provenance to a platform-side audience (a
HubSpot master contact list), NOT its contents. Update is optimistic-concurrency
gated on `If-Match` (same strong-validator parsing as briefs); the ETag mirrors the
row version. Like the other services it late-binds via `SetBackend` after a
cold-start DB retry and returns a typed `503` (routes mounted) when no repo is wired.

## Event URL metadata (LFXV2-3043)

`FetchEventURL` (`event_url.go`) fetches an event page and returns the metadata extracted
from it, for pre-filling a brief form. It bridges `internal/platform/eventurl`'s fetcher and
parser to the API surface.

**It creates and persists NOTHING.** The caller reviews what was extracted and submits it
through the ordinary `create-brief`. There is no `EventDetails` → `CampaignBrief` mapper in
this service, and the absence is deliberate: a page's metadata is a *suggestion* to a human
authoring a brief, not a brief. Writing the mapper before a caller existed produced code that
compiled, passed and linted while being reachable from nothing, so it was removed rather than
shipped. Add it with the caller that needs it, not before.

- The collaborators are injected by `SetEventURL`, separately from `NewBriefService`, for the
  same reason as `SetIndexer` — the ~40 existing constructor call sites keep compiling, and a
  `BriefService` without them still serves every other method.
- Because it consults no repository, it stays available during the cold-start window before
  the database binds. Its `503` covers only the case where the fetcher itself was never wired.
- An absent field is a nil pointer, never a pointer to `""`: "the page did not say" and "the
  page said nothing" are different answers to a UI deciding whether to leave a field free.
- `mapEventURLErr` maps the `eventurl` sentinels onto the advertised errors. A forbidden
  address is `400`, not `403` — nothing about the caller's permissions is at issue; the URL
  they supplied names an address this service will not connect to.

`BriefService` implements brief CRUD and campaign endpoints. `FindBrief` looks a brief up by
`(project_id, event_slug, delivery_type, stage)` rather than by id — the key a caller holds when re-visiting an event
page — returning `ErrNotFound` when THAT SURFACE AND STAGE has no brief yet. Since 000030
widened the key, a 404 no longer means the event has no brief at all: it may already carry a paid
brief and other stages of its email series. That 404 is an ordinary
outcome (first-time generation), not a failure. It never generates or mutates: regeneration is
an explicit `UpdateBrief`, so edits to the AI-generated copy are never silently overwritten. Campaign creation
(`CreateCampaigns`) requires an approved brief, rejects empty and duplicate
platform sets (a duplicate would create two paid upstream campaigns), then hands
off to the `Orchestrator`, which persists a job and dispatches per platform
asynchronously (bounded concurrency). The orchestrator records dispatch outcomes,
job state transitions and upstream platform latency through the `DispatchMetrics`
interface — declared in THIS package rather than importing
[internal/infrastructure/metrics](internal-infrastructure-metrics.md), so orchestrator
tests do not drag in a Prometheus registry, and injected via `SetMetrics` from the one
`newOrchestrator` helper both construction paths route through. It defaults to a no-op,
never nil, so every record site is unconditional. A recovered dispatcher panic gets its
OWN outcome rather than folding into `failure`: a panic is a bug in this service, not an
upstream refusal, and the two want different responses from whoever is on call. A panic
raised AFTER a dispatch has completed is a different case: a `dispatched` flag makes the
recover arm leave the stored result alone, because the campaign really was created
upstream and reporting it failed would invite a retry that could double-create a PAID
campaign — losing one metric is strictly cheaper. Upstream
calls are timed only AFTER the pre-platform guards pass, so local refusals (which return
in nanoseconds) do not drag the latency quantiles toward zero.

`ProbeConnection` is the one path whose local refusals cannot be hoisted above the timer,
because they are decided inside the DISPATCHER: a connection that names no ad account, or
whose account id or customer id cannot form a valid request for its platform, is refused
before anything is built. Those verdicts carry `domain.ErrConnectionProbeNotAttempted`
alongside their confirmed-failure sentinel — otherwise a platform with a few misconfigured
rows shows an upstream error rate and near-zero latency samples for calls it never received.
The operator's answer is unchanged: these stay `OK: false` with their own wording, and only
the metric moves.

The same is true of everything the dispatcher's own resolver refuses — an unreadable row, an
undecryptable credential, an inactive connection, a malformed blob — all of which also happen
inside the measured call, and none of which the platform ever saw. Without excluding those, a
datastore or key-management incident reads as a provider outage on the one series that is
supposed to mean the provider.

`probeReachedThePlatform` is the gate, and it names the LOCAL outcomes rather than
allow-listing the probe vocabulary. The two directions fail differently: an allow-list drops
whatever it does not recognise, so a post-call error a future dispatcher returns outside the
probe vocabulary would disappear from the series silently — a real platform failure going
unseen. Naming the local set keeps the default on *record it*, which is wrong only in the cheap
direction. What makes that default safe is that the local set is closed and **checked**:
`TestProbeLocalRefusalsCoverTheResolverVocabulary` scans `internal/dispatch/creds.go` for its
domain sentinels and requires each to be either in `probeLocalRefusalSentinels` or named in the
test's exemption map with a reason, so a sentinel added to the resolver later fails loudly
instead of quietly re-entering the upstream series.

The RUNNING and TERMINAL job transitions are recorded with deliberately OPPOSITE rules.
RUNNING is recorded on **attempt** (dispatch proceeds whether or not the status write
lands, so gating it would under-count during a database blip). The terminal one is
recorded only after a **successful** write, via the single `terminalize` helper both
finalize paths route through: `campaign_job_transitions_total` exists so a stuck job
shows up as the gap between `running` and the terminal statuses, and a job whose terminal
write failed is still `running` in the database — counting its terminal would close the
gap for exactly the rows the alert hunts. The recovery sweeper (`runRecoverySweep`)
then records one terminal transition per row it recovers — that is where the gap
CLOSES. Both halves are needed: guarding only the finalize side would leave the gap
permanently open, so a stuck-job alert would keep firing after the rows were already
terminal in the database. Dispatch is idempotent: a brief already
carrying a COMPLETED campaign for a platform is reused rather than re-created. The
idempotency fast-path lookup (`GetCampaignByPlatform`) distinguishes its outcomes: an
existing campaign with an upstream id AND a terminal status (`created` /
`created_degraded`) short-circuits to reuse; a `pending` row — even one carrying an
upstream id or a Result reconcile blob — is a retained partial ORPHAN, not a
completed campaign, so it does NOT short-circuit (on retry it is reported as
reconciliation-required rather than a false success, except that a dispatcher implementing
`RetainedPartialResumer` may take over a `pending` row holding an upstream id once its job has
finished: the Google Ads Display resume with `GOOGLE_ADS_DISPLAY_RESUME_ENABLED` on, #898, see
below); `ErrNotFound` (no row yet) falls
through to `ClaimCampaignDispatch`; but a REAL DB error (anything else) is surfaced as
a platform failure (logged at ERROR) rather than silently treated like "no existing
campaign" — proceeding to
claim/dispatch when an existing campaign merely couldn't be loaded could duplicate an
upstream create, so it fails loud instead. Replacing a brief's
content resets it to `draft` (re-approval required). Optimistic concurrency is enforced via
version/If-Match (`428` when missing, `412` on mismatch).

**A reused campaign whose upstream object is gone.** On a platform whose dispatcher can say so
(the HubSpot email channel, and Google Ads since #737) the fast-path reuse was permanent: a draft deleted in HubSpot came back from every later create as `reused`,
with an id that no longer resolves, and the brief could never stage another (observed live: a draft
staged on 2026-10-22 and since deleted was reported as staged on 2026-11-25). Before that reuse,
`retireIfGoneUpstream` asks the dispatcher through the optional `UpstreamPresenceChecker`
capability (bounded by `upstreamPresenceTimeout`, 15s). Only a definite "gone" retires the row,
with the same soft delete as the delete-campaign endpoint (`CampaignRepository.DeleteCampaign`,
which keeps the upstream id for the audit trail and co-commits a `deleted` index message); the
row's slot version is then claimed afresh and dispatched like a slot never used. Every doubt keeps
the reuse: a dispatcher without the capability, a check that errs, or a retirement that fails (a
version race, a toggle holding the row). A duplicate is the failure reuse exists to prevent, so
nothing short of a definite absence frees the slot. Google Ads is checked too (#737), though its
slots take versions: a campaign removed in Google Ads otherwise kept its slot and came back from
every plain create as that create's success (KubeCon EU 2027 probes, 2026-12-10), and `new_version`
is neither offered everywhere nor a fix for the plain create's false success. On a versioned slot
the replacement does not reuse the retired row's version: `nextVersionAfterRetire` reads the slot
again and claims past every version it has ever used (`max(retired, maxUsed) + 1`) with
`ClaimNewCampaignVersion`, because the retired campaign keeps its upstream name. The live read
returns the HIGHEST live version, so a row found by it is a concurrent create's replacement only
when its version is above the retired one (reused, or skipped while it is being created). A version
below it is an older campaign on the slot that was never checked: it is checked upstream in turn,
reused if still there and retired if gone, and an older unfinished row is passed over. The race
re-read in `retireIfGoneUpstream` applies the same rule, and a DIFFERENT row on the retired version
is a concurrent claim too. A plain create on a versioned slot also reads the highest used version:
when every campaign there was deleted (a retirement whose follow-up failed, or a delete by hand), it
claims past them with `ClaimNewCampaignVersion` rather than version 1, whose name the deleted
campaign still carries. Other slot-versioned platforms have no checker and are reused as before. The
claim-lost reuse is not checked either, since its row was completed by a concurrent worker moments
before. Tests: `orchestrator_upstream_gone_test.go`.

**A deliberate second campaign (`new_version`).** Reuse is right for a retry and wrong for an
operator who asks for another campaign on a platform the brief already has one on — the service
used to hand back the first campaign as a success. `create-campaigns` now takes `new_version`,
threaded as `StartOptions.NewVersion` (`Start` is `StartWithOptions` with the zero value). In
`dispatchPlatform` the lookup returns the slot's LATEST live campaign, and the claim takes a
`slotVersion`: the latest one's for a retry, and `1` on a slot never used. With `NewVersion` set
it is numbered past every version the slot has EVER used, deleted rows included: `max(latest,
maxUsed)+1` when the latest is complete, and `maxUsed+1` when every version was deleted (live 1
plus deleted 2 gives 3, not 2). A deleted campaign keeps its upstream name, which its version
composed, so reusing that version would let a name-based lookup hand the deleted campaign back.
For `NewVersion` the lookup is `GetCampaignByPlatformWithMaxSlotVersion`: the latest live row
and that maximum from ONE statement (one snapshot), falling back to the latest deleted row
(flagged by `is_live`) so the maximum survives when no row is live. Two reads would let a
concurrent request's claim land between them, and the two requests would pick different next
versions that the claim could no longer dedupe. Every `new_version` claim (a fresh version, an
unfinished latest one's, or slot 1 on a never-used slot) goes through `ClaimNewCampaignVersion`,
which also refuses, under the slot lock, a version held by a soft-deleted row and no live one
(`domain.ErrSlotVersionUsed`, reported as skipped): a concurrent request completed and deleted it
between this request's read and its claim, and the live-row index alone would admit a second row
there. A live row at the version is handed back as usual. `DeleteCampaign` takes the same slot
lock, so no delete lands between that check and the INSERT. The claims that number past every
used version (a `new_version` past a complete campaign, a replacement after a retirement, a plain
create past deleted versions) also pass a `domain.SlotSeen`: the ids of every live campaign the
read found, which `GetCampaignByPlatformWithMaxSlotVersion` returns from the same snapshot. Under
the same lock the claim refuses with `domain.ErrSlotChangedSinceRead` when a live row at another
version is not among them, which is how an adopt that bound slot 1 after the read shows (#740). A
seen campaign deleted since the read refuses nothing, even with older live ones beside it. The orchestrator reuses the row it hands back when it is complete,
and otherwise reports it as still being created or as needing reconciliation
(`slotChangedInFlight`). An UNFINISHED latest campaign is never built on — a retry's
claim targets its own slot version and gets the skip / reconciliation-required answer (a
new_version request answers the same from the row without claiming; see cs-1 below), because a second campaign beside an unresolved one would spend twice. The slot version
reaches the dispatcher on the context (`model.WithDispatchSlotVersion`). Since `000051` dropped
`000022`'s three-column index (one release after the per-slot adopt/claim lock shipped, so an
image-only rollback never returns to a lock-free binary on a schema without it — see the postgres
concept), the claim for the next version simply succeeds and the second campaign is created beside
the first; the expand-phase "not available yet" refusal and `domain.ErrSlotVersionUnavailable` are
gone. `CreateCampaigns`
refuses `new_version` synchronously (400, before a job exists) for any platform outside
`model.ProviderSupportsSlotVersions` — today Microsoft, Google (cs-2), Reddit and Meta (cs-3),
LinkedIn and X (cs-4), so every ad platform; only HubSpot, which clones an email under the same
name, is refused (see the dispatch concept).

**Multi-campaign per event: compare-and-set and labels (cs-1).** A `new_version` request must
also carry `expected_slot_versions` — per platform, the slot version of the latest live campaign
the caller saw, `0` for none — or `CreateCampaigns` refuses it (400, before a job exists;
`expectedSlotVersions` also refuses the map without `new_version`, an unselected key or a negative
value). It reaches `dispatchPlatform` as `StartOptions.ExpectedSlotVersions`, and the new_version
arm claims `max(latest, maxUsed)+1` ONLY while the latest live campaign is complete AND its slot
version equals the expectation; otherwise (`!hasExpected || expected != existing.SlotVersion`) the
latest campaign is returned as a reuse and nothing is claimed. Concurrent submits were already
deduplicated by the claim; this closes SEQUENTIAL repeats (a double click after the job finished, a
reload, a second tab, a late replay), each of which carries the stale expectation it was built
from. With no live campaign the expectation is not compared — there is nothing to duplicate. A
new_version request whose latest campaign is UNFINISHED claims nothing at all (unlike a plain
retry, which claims that version): it answers from the row it read — reconciliation required for
an orphan, skipped for a bare pending claim — because the unfinished row may be a LATER request's,
and re-claiming it after its owner released it would dispatch under a stale expectation. One
residual is accepted rather than closed: if the campaign a request created is DELETED before a
replay of that request arrives, the latest live campaign is the one the replay expected again, and
it creates another. Comparing against the highest version ever used instead would need the caller
to know deleted versions, which no read exposes, and would block every later deliberate create.
`campaignLabels` also refuses labels unless every selected platform names campaigns by stage
(`model.ProviderNamesByStage`, Microsoft, Google since cs-2, Reddit and Meta since cs-3, LinkedIn
and X since cs-4): a row labelled on a platform before its name carried the stage would compose a
different name once it did, and a re-dispatch would miss its upstream campaign.
`funnel_stage` and `tactic` (design Enums, re-checked by `campaignLabels`) become
`StartOptions.Labels` and are passed to the claim, which writes them only on a row it INSERTS
(migration `000054`); a slot version that already has a row keeps its labels. Both persists after
the dispatch copy the CLAIMED row's labels onto the campaign, so an upsert that takes its INSERT
arm (the claim was cleared mid-flight) recreates the row with the stage its name was composed from. The dispatcher
gets the CLAIMED ROW's labels on the context (`model.WithDispatchLabels`), never the request's,
so a name is always composed from what the row stores and an unlabelled row composes its legacy
name byte for byte. Every `platformResult` now names its row (`reuseResult` / `identifyRow`):
`campaign_row_id`, `slot_version`, `variant`, the stored `funnel_stage` / `tactic`, and `reused`
(true on every reuse path: a retry, a stale new_version, a claim lost to a completed row), and a
retained partial names the row it was recorded on too;
`campaign_id` stays the platform's id, and a retained partial that carries one (a Google Ads
`campaign_created_setup_incomplete`, say) now reports it on the failed result as well (#576),
so the operator can find the half-built campaign without searching the ad account; an id-less
partial leaves it absent (`TestOrchestrator_ARetainedPartialNamesItsUpstreamCampaign`). `campaignResult` and the indexed `CampaignDoc` gain
`variant`, `funnel_stage`, `tactic` and `created_at`. Pinned by
`orchestrator_multi_campaign_test.go`, `create_multi_campaign_test.go` and, live,
`TestLiveRepeatedNewVersionRequestsCreateExactlyOne`.

Dispatch is durable (LFXV2-2665): single-flight per (brief, platform) is
enforced by an atomic claim — `ClaimCampaignDispatch` does INSERT ... ON CONFLICT
DO NOTHING of a `pending` campaign row, so exactly one worker across replicas
wins the claim (the unique index arbitrates); the INSERT runs in a short transaction under a
per-slot advisory lock that `AdoptCampaign` also takes, so an adopt never lands beside a
claimed row, and nothing is held once it commits. If the claim is cleared mid-flight and another
row takes the slot, `UpsertCampaign` returns `domain.ErrDispatchClaimLost` without writing, and
`dispatchPlatform` (success and retained-partial persists alike) fails the platform with a
"claim was cleared ... untracked, reconciliation required" error that keeps the upstream id in
`CampaignID` (`TestOrchestrator_LostClaimIsReportedForReconciliationWithTheUpstreamID`). Because
the row that would have held the dispatch's `Result` blob is never written, `lostClaimResult`
also copies the blob's identifying fields (`reconcileRef`: fields whose key ends in
`id`/`ids`/`urn`/`urns`/`name`/`names`/`hash`, or whose key is exactly `mediaKey` (any case; X's
Media Library handle — deliberately not a `key` suffix, which would admit credential-shaped
fields) or `demandGenDemographicAudience` (Google Ads' Demand Gen demographic Audience, #498,
created before the budget), and whose value is a string, a string array — Google's
`creativeAssetIds`/`extensionAssetIds` — or a string map — LinkedIn's `imageUrns`; nested objects
and arrays of objects are descended to depth 3 and their identifiers kept under a dotted path —
HubSpot `abTestVariant.id`, Google `adGroups[0].adIds`, Meta `Ads[1].ImageHash`; plus the
campaign's name when the blob has none; never status, Steps text, URLs or other shapes; every
string capped at 1024 RUNES and truncated with a `<key>Truncated: true` flag rather than dropped;
the whole payload bounded at 256 strings / 32,768 runes, spent breadth-first — every depth's
identifier scalars before its collections, in sorted-key order — so the campaign's and budget's
top-level handles always survive and only the deepest or latest entries are cut, past which
`reconcile_truncated` is set) into the stored
platform result's `reconcile` map and the ERROR log. On the retained-partial path that log also
carries the provider's error as `dispatch_error` (logged the way the retained-partial path
always logs it), which the job result never does. An id-less partial gets its own message
saying no campaign id was captured
(`TestOrchestrator_IDLessPartialWithALostClaimKeepsItsReconcileDetail`). `GetJob` returns
`reconcile` as the typed `PlatformResult.reconcile` list (`{key, values | entries, truncated}`,
sorted by key; `reconcileIdentifiers` folds each `<key>Truncated` flag into its identifier) and
`reconcile_truncated`; the campaign's status goes to the lost-claim log only
(`TestBriefService_GetJob_LostClaimReconcileIsPolled`). A worker that loses the claim reuses the existing row instead of dispatching
again; the pending row also survives an upstream-create-then-crash, making the
orphaned upstream campaign recoverable. The orchestrator tracks in-flight runs
and its `Shutdown` drains them (bounded) before the DB pool closes, and on
startup jobs left non-terminal beyond a staleness cutoff are failed-forward (they
cannot be safely resumed without provider idempotency keys).

### Background sweepers

The orchestrator runs TWO periodic sweepers, both tracked by `wg` and both owned by
`sweeperCtx` — which `Shutdown` cancels FIRST, before the dispatch drain, so a sweep
already blocked in the database is interrupted promptly and its shutdown never eats
into the drain budget. Both run on every replica with no leader election.

- `StartRecoverySweeper` (every 5m) fails forward jobs stuck past `staleJobCutoff`,
  complementing the one-time startup scan.
- `StartJobRetentionSweeper` (hourly, LFXV2-3222) prunes TERMINAL `campaign_jobs`
  rows past the retention window via `JobRepo.PruneTerminalJobs`, bounding a table
  that is otherwise append-only. The window comes from `CAMPAIGN_JOB_RETENTION` via
  `SetJobRetention`, which IGNORES a non-positive value: zero is what an unset or
  unparseable variable produces, and it must mean "use the long repository default",
  never "retain nothing". A prune error is logged and dropped — retention failing
  costs disk, never correctness — and the goroutine keeps running rather than exiting
  on the first transient error. See the postgres concept for why only terminal
  statuses are eligible and why they are an allow-list.
- `StartPlatformActionRetentionSweeper` (hourly, #1209) deletes `platform_action_log` rows
  older than `domain.PlatformActionRetention` (365 days, a constant), at most 1,000 a pass, on both
  wiring paths. A failed pass is logged and tried again on the next tick.
- `StartArchivedAssetRetentionSweeper` (hourly, #171) deletes the creative assets of
  briefs archived more than `domain.ArchivedBriefAssetRetention` (90 days, a constant)
  ago, through `domain.ArchivedCreativeAssetPruner`, which the container binds to
  `CreativeAssetRepo` with `SetArchivedAssetPruner` on both wiring paths (unbound, the
  sweeper is inert). One pass (`runArchivedAssetPrune`) asks for batches of 100 until a
  batch comes back short, another replica holds the prune lock, 50 batches have run, or
  a batch fails; it logs the count deleted, a pass that runs out of its 2-minute budget
  while draining a backlog is a warning (progress, not a failure), and any other failure
  is an error retried next tick. The per-brief upload cap from #388 (100 assets / 512 MiB) is unchanged: the cap
  bounds a live brief, the prune reclaims an archived one.


## Creative asset upload (LFXV2-3295)

`BriefService.UploadCreativeAsset` (backing `POST .../briefs/{briefId}/creative-assets`)
validates and stores an uploaded image so a Meta ad creative can later reference it by id. It
touches NO ad platform — the bytes are held until dispatch, where Meta's per-ad-account
`image_hash` is resolved (see [internal/platform/meta](internal-platform-meta.md)).

The generated validator enforces what the CONTRACT can express: `content_type` is one of the
allowed MIME strings, and `bytes` is within `[1, 41,943,040]` CHARACTERS of base64.

The unit is now consistent, and it was not always. `bytes` is declared a `String`, so both the
published `maxLength` and the generated validator measure the ENCODED string — the same quantity.
While it was a Goa `Bytes` attribute they disagreed: the schema counted characters while the
validator applied that same figure to the DECODED slice (`len(body.Bytes)`), an effective ~40 MiB
decoded bound matching neither the published number nor the real ceiling.

What this handler ADDS is the decode itself — `decodeCreativeBytes`, which decodes the string,
releases it (it is the ~40 MiB allocation the admission weight is derived without), and applies
the true DECODED-size ceiling to the result (30 MiB, `maxCreativeStoredBytes`). Malformed base64
is a **400**, never a panic or a 500,
plus the proof that the BYTES are actually a decodable image of the DECLARED type. The encoded
and decoded ceilings agree by construction: `base64.EncodedLen(31457280) == 41943040`.

The `MaxLength` figure is the ENCODED ceiling on purpose, and the reason is a representation
mismatch worth stating. Goa publishes that attribute as `type: string` and emits `MaxLength` as
`maxLength` on the JSON string, where it counts CHARACTERS; base64 expands by 4/3, so declaring the
decoded 30 MiB there published a constraint rejecting uploads at ~22.5 MiB decoded — inside what
this endpoint accepts. Server and schema agreed only because the generated validator applied the
same number to the decoded slice, so both were wrong together and nothing local disagreed. The
design now declares `41943040` (= `base64.StdEncoding.EncodedLen(30 MiB)`), the unit that schema
actually measures, and the DECODED 30 MiB ceiling is **stage 0** in this handler
(`maxCreativeStoredBytes`) — a `len()` on an already-decoded slice, so it costs nothing and refuses
an oversize upload before `DecodeConfig` reads its header.

Note also what neither bound does: neither one bounds the bytes read off the WIRE, because both are
applied after the JSON decoder has read the whole request body. That bound is a separate, inbound
one — `constants.MaxRequestBodyBytes`, applied to the upload by `middleware.MaxBodyBytesPerRoute` (see
[internal/middleware](internal-middleware.md)). Validation then runs in three stages, and the ORDER is
the security property. **Stage 1**, `image.DecodeConfig`, reads only the header — enough to name
the format and read the declared dimensions — and rejects garbage a declared `content_type`
alone would wave through. **Stage 2** refuses an image whose decoded pixel buffer would
exceed `maxCreativeDecodedBytes` (80 MiB), or whose sides exceed `maxCreativeDimension`
(10,000 each, which also rejects a degenerate 1x20,000,000 strip inside the byte budget). The
budget is in BYTES, not pixels, because the pixels→bytes factor depends on bit depth: Go decodes
a 16-bit colour-type-6 PNG to `*image.NRGBA64` at EIGHT bytes per pixel, so a pixel-only cap
silently permits twice the memory it advertises. `bytesPerPixelFor` prices the image from
`DecodeConfig`'s `ColorModel` — available before any allocation — and charges any unrecognised
model the wide rate. 80 MiB admits ~21M pixels at 8-bit and ~10M at 16-bit, against a 4K UHD
creative of 8.29M pixels, which is accepted at both depths. This is the decompression-bomb gate:
PNG and JPEG
both compress a flat image enormously, so a body well inside the 42-MiB request cap can declare
dimensions decoding to gigabytes, and the check spends only the header read. **Stage 3** decodes
in FULL and discards the result, because stage 1 proves only that a HEADER parses — a PNG
truncated immediately after its IHDR passes `DecodeConfig` while carrying no recoverable pixel
data, and storing it yields a corrupt asset that fails much later at dispatch. Stage 2 exists so
that stage 3's allocation is bounded by the DECODED-BYTE budget rather than by whatever the
header claims — a byte budget, not a pixel count, because a 16-bit image decodes at 8 bytes per
pixel against an 8-bit image's 4, so a pixel-only cap silently admits twice the memory for a
16-bit upload;
running the decode first would make the gate worthless, since the allocation IS the attack.

**Stage 2b** sits between them and bounds the AGGREGATE. Stage 2 bounds ONE image and says
nothing about how many decode at once, and the upstream `middleware.UploadAdmission` cannot
cover it: that permit is priced from `Content-Length`, and compression severs the link between
wire bytes and decoded bytes (a flat 4000x4000 PNG is ~68 KiB on the wire and 61 MiB decoded, an
amplification over 900x, admitted deliberately by the dimension gate). Wire-priced admission
charges such an image the floor, so without a second bound enough of them decode concurrently to
exhaust the pod while the upload budget still reads as unspent. `DecodeReserver` therefore
reserves the DECLARED pixel cost — the same figure stage 2 computes from the header — against
the per-pod upload memory budget (`internal/membudget`, #179) — the SAME budget the upload
middleware charges for the wire side, via `NewSharedDecodeReserver(Container.UploadBudget)`. The
wire weight excludes the pixel buffer, so the two charges do not overlap and together bound the
process. The wait is bounded by `DecodeAdmissionWait` rather than by the caller's
context, because net/http gives a handler's `r.Context()` no deadline — `ReadTimeout`/
`WriteTimeout` are SOCKET deadlines — so an unbounded acquisition would hold the request's outer
upload permit until the client disconnected, converting a memory guard into permit exhaustion.
Capacity that cannot be reserved answers the same retryable `503` the admission middleware sheds
with. The reservation is released the moment `image.Decode` returns, on BOTH the success and the
400 arm, and NOT deferred to the method's return: the decoded image is discarded there, so
holding it across the checksum and the insert would shed concurrent uploads for memory already
free. Stage 2b is not redundant with the wire admission — they bound different quantities with
different worst cases, and neither subsumes the other.

**Stage 1's dimensions are PERSISTED, not discarded** (LFXV2-2665, migration `000047`). The
handler writes `cfg.Width`/`cfg.Height` onto the stored `model.CreativeAsset` alongside the
checksum. They are the per-platform slot classifier's entire input — which slot an image can
fill is a question about its shape — and recovering them later would mean detoasting a blob of
up to 30 MiB to re-read a header this request already parsed; stage 3 discards the decoded
image, so `cfg` is the only source left. Nothing unvalidated is stored: these are the same two
numbers stage 2 bounded and stage 3 then decoded successfully against.

On the way OUT the pair is optional, and that is the contract the rest of the stack depends on.
`creativeAssetResult` sets the response's `width`/`height` only when BOTH are `> 0`, copying to
locals first so a later mutation of the stored model cannot reach a result already handed to the
transport. A zero pair means UNKNOWN — what an asset stored before `000047` reads back as — so
publishing a literal `0` would be read downstream as "fails every slot minimum" rather than "not
classifiable". A half-known pair publishes as absent too; the table refuses to store one, and
the result would be unusable anyway. Pinned by
`TestBriefService_UploadCreativeAsset_PersistsHeaderDimensions` (a deliberately non-square
3x7 fixture, because every other fixture here is 2x2 and cannot detect a width/height
transposition) and `TestCreativeAssetResult_UnknownDimensionsAreAbsentNotZero`.

The set of registered decoders (`image/png`,
`image/jpeg`, blank-imported) is only the UPPER bound; `mimeForImageFormat` is the authoritative
allow-list, so another package importing `image/gif` cannot widen what this endpoint accepts.
That authority is TESTED rather than merely asserted: the service test package imports
`image/gif` itself — registering the decoder for the test binary only, reproducing exactly the
condition the claim must survive — feeds a real, decodable GIF, and requires the refusal. Without
it, widening `mimeForImageFormat` to accept any recognised format changed no test result. The
stored `mime_type` is the SNIFFED one, and a declared/sniffed mismatch is REFUSED (400), not
silently corrected. Three distinct 400s are kept apart: bytes that do not decode at all, bytes
that decode to a format outside the allow-list, and a declared type that disagrees with the
sniff. Meta's creative POLICY (minimum dimensions, aspect ratio) is deliberately NOT checked
here — it is Meta-specific and belongs at dispatch; this endpoint is storage integrity.

Unlike `CreateCampaigns`/`AdoptCampaign` there is no `validateProjectSlug`: an asset's
`project_id` is only a tenant-scoping predicate, never an attribution or connection-lookup key,
so it stays UUID-or-slug like the other nested brief routes. The `checksum` is the
lowercase-hex SHA-256 of the bytes (`sha256Hex`), which is the `(brief_id, checksum)` dedupe key
— a repeat upload of the same image returns the existing asset, and the RESPONSE STATUS says so:
**201** when this request stored the asset, **200** when it resolved to one that already existed.

That distinction cannot be read off the returned row — it is fully populated and identical on both
paths, carrying the same id and the FIRST upload's `created_at` — so it is recovered in SQL and
carried up. `createCreativeAssetQuery`'s `RETURNING` includes `(xmax = 0) AS inserted`, true for
exactly the rows the statement inserted (an INSERT leaves `xmax` 0; the `ON CONFLICT DO UPDATE` arm
writes a row version whose `xmax` is the current transaction). `CreateAsset` returns it as its
second value, and the handler renders it into the `created` attribute the generated encoder
switches on. An unconditional 201 gave a retrying client false creation semantics.

`created_by` is the attributed actor (NULL when none decodes, same as `CreateBrief`); on an
idempotent re-upload the repo preserves the FIRST uploader, so this attributes creation, not
re-sending. The `bytes` are
deliberately NOT echoed in the result (`creativeAssetResult` returns metadata only — the caller
already has the bytes it sent, and a multi-megabyte base64 body on every upload would be pure
overhead). Like the other late-bound methods, an unwired repo returns a typed `503`
(availability-neutral wording, since in the cold-start window the database is configured but the
repo has not bound yet); `SetCreativeAssetRepo` is on `briefBackendSetter` so the cold-start path
binds it in the same step as the brief repos, and BOTH startup paths bind through the single
`bindBriefLiveBackends` helper — the interface forces the method to exist, only the shared helper
forces it to be CALLED, and the handler's 503 is deliberately indistinguishable from the
no-database mode's, so a mis-wired live container cannot be detected from the outside.

## Reading and deleting stored creative assets (LFXV2-2665)

`ListCreativeAssets`, `GetCreativeAsset` and `DeleteCreativeAsset` sit beside the upload handler
and are deliberately thin: the quota arithmetic and the delete's reference check are both the
repository's, not theirs. All three take the same typed `503` on an unwired repo, for the reason
the upload handler gives.

`ListCreativeAssets` publishes `model.MaxCreativeAssetsPerBrief` and
`model.MaxCreativeAssetBytesPerBrief` as `count_limit`/`bytes_limit` beside the totals the repo
computed. It reads the SAME constants the repository enforces against, which is what makes a
drift between the published ceiling and the enforced one a test failure rather than a client
that is quietly told the wrong number
(`TestListCreativeAssets_PublishesTheEnforcedQuota`). The slice is always non-nil — an empty
library serializes as `[]`, never `null` — and an invisible brief is a 404 from the repo instead
(`TestListCreativeAssets_EmptyLibraryIsAnEmptyArray`).

`GetCreativeAsset` reads through the port's `GetAssetMetadata` rather than `GetAsset`. The
response carries no bytes, so the existing method would detoast up to 30 MiB of `BYTEA` only to
discard it; that is the whole reason the fifth port method exists. `created` stays nil here, as
it does everywhere but upload.

`mapBriefErr` gains two arms, both `409`, both carrying a `reason` from `conflictReason`:
`ErrCreativeAssetQuotaExceeded` → `creative_asset_quota_exceeded` and `ErrCreativeAssetInUse` →
`creative_asset_in_use`. Each message appends the remedy — delete an asset and retry; delete the
campaign or reconcile a stuck dispatch and retry — because "the brief is full" with no way to
empty it is not actionable, and because a folder upload has to branch on which refusal it got.
The discriminator, not the prose, is what it branches on.

A third arm, `ErrCreativeAssetReferenceMissing` → `creative_asset_reference_missing`, is the
inverse of `creative_asset_in_use` and closes the same window from the other side: the repo
refuses a replace whose configuration NEWLY names an asset that no longer exists for the brief
(see [internal/infrastructure/postgres](internal-infrastructure-postgres.md)). It is a 409 rather
than a 400 — the configuration was well-formed and was valid when the caller read the campaign;
what changed is the world, and re-uploading then retrying is the remedy, which is also why it
does not reuse `ErrCreateConfigInvalid`, whose contract is a create-time 400. Its `Message` is
`err.Error()` plus the remedy, so it carries the ids that failed to resolve: the caller supplied
them in that same request and the repo canonicalized them, so naming them discloses nothing a
platform or another tenant owns. `TestUpdateCampaign_ConfigNamingAMissingAssetIsRefused` pins the
status, the literal slug and the ids in the message, with
`TestUpdateCampaign_AConfigEditThatResolvesStillSucceeds` as the contrast that a blanket refusal
could not pass.

## The platform slot registry and `GetAssetPlan` (LFXV2-2665)

`creative_plan.go` holds two things: the registry of platforms whose image rules this service
publishes, and the handler that runs a brief's library against them.

**`slotCatalogs()` is the registry, and it lives HERE deliberately.**
[internal/creative](internal-creative.md) depends on nothing, each platform package publishes
its own rows (`googleads.ImageSlotCatalog()`), and this layer is the only one that already
imports every platform — so it is the one place that can name them all without an import cycle,
and without dragging six API clients into a binary that only wanted to classify an image.
Adding a platform is one entry here plus a `creative.Catalog` in that platform's package;
nothing in `internal/creative` changes.

`GetAssetPlan` reads through `ListAssets`, not a bytes-bearing port method: classifying needs an
id and two integers, all of them columns on the row, and detoasting up to 30 MiB of `BYTEA` per
asset to compare two numbers would be the entire cost of the endpoint. `Ordinal` comes from the
LIST INDEX — the repository's oldest-first order — because it is the classifier's last ranking
tie-break and therefore what makes a reloaded plan identical to the one the operator was looking
at; an index rather than a `created_at`, because two files uploaded in one batch can share a
timestamp and an index cannot. `classifierAssets` also copies the stored `Role` (#716) unchanged:
`model.CreativeAssetRole*` and `creative.Role*` are the same strings, pinned together by
`TestCreativeAssetRoles_MatchTheClassifier`, and the empty "unset" stays unset so that asset is
placed by shape in ad-image slots and never in a logo slot (#772). `TestGetAssetPlan_RoleReachesThePlan` pins the pass-through end to end.

**The upload carries the role (#716).** `UploadCreativeAsset` maps the optional `role` through
`creativeAssetRole` before any decode: absent is unset, and a value outside
`model.IsCreativeAssetRole` is a `400`. The generated decoder already refuses such a value from
the design's Enum (`TestUploadCreativeAssetRole_DecoderMatchesTheModel` in
`internal/apivalidation`), so the service check only covers an in-process caller, which would
otherwise reach `000063`'s CHECK as a `500`. `creativeAssetResult` publishes an unset role as an
absent field, never `""`, because the Enum has no empty member.

`requestedCatalog` resolves the `platforms` filter. An **empty** filter means every registered
platform. An **unknown** one is dropped rather than refused: it publishes no slots, so it can
produce neither an assignment nor a gap, and a client built against a newer release should get
the plan for the platforms this one does know rather than a 400 and nothing. The drop is visible
in the echoed `platforms`, so a caller can still tell that what it asked for is not what it got.
Duplicates are deduped and the result is **sorted**, because the classifier fills slots in
catalog order and an unsorted map range would otherwise let a shared group ceiling fall to a
different platform between two identical requests.

Every list on the wire is a non-nil slice (`idList`). An empty `gaps` is the answer that means
"this library can launch", so it must be distinguishable from a field the server declined to
compute — and a nil slice renders as JSON `null`, which is that other answer. `Channel` and
`SlotKey` are pointers set only when non-empty: a gap raised by a cross-slot requirement names
no slot at all, because Google's reciprocal landscape-or-square pair belongs to neither member
and naming one would send the operator to make exactly the image they did not need.

A route detail worth pinning rather than reasoning about: `/creative-assets/plan` sits under the
same prefix as `/creative-assets/{asset_id}`, and the generated muxer is the only layer that
decides between them. `TestGetAssetPlanRoute_WinsAgainstTheAssetIDWildcard` registers both on a
real `goahttp.NewMuxer()` and asserts the literal segment wins, because the failure mode —
arriving at the single-asset handler as `asset_id="plan"` — is a 404 that looks like a missing
asset.

## Campaign config update: the caller's config is redacted before `config_snapshot`

`BriefService.UpdateCampaign` (backing `PUT .../campaigns/{id}`) is DB-only and overlays the
caller's name and, when supplied, `config`. `config` is Goa `Any` (`CampaignUpdateInput`), so
any JSON value is accepted, and no dispatch adapter sees it on this path — the per-adapter
create-time scrubbing in [internal/dispatch](internal-dispatch.md) never runs. It used to be
persisted verbatim into `campaigns.config_snapshot`, which is stored UNENCRYPTED and carried
into the campaign's index document, so a token in a link's query, fragment, userinfo or path
landed in the clear.

`redactedConfigSnapshot` (`campaign_config_redact.go`) now sits between the payload and the
column. It is provider-agnostic: it marshals the value, decodes it with `UseNumber`, walks it
recursively and runs every STRING value AND every object KEY through `redact.SnapshotText` —
the same full redactor the adapters use for free text (scheme-ful URL → scheme+host;
scheme-less link with a query/fragment or a path → host; `user:password@` runs and URLs with
userinfo dropped). Keys are caller-typed too (a map keyed by landing-page URL carries its links
in the keys). Numbers, booleans and null pass through untouched; structure is preserved. A nil
`config` still leaves the stored snapshot unchanged.

Two keys can redact to the same string (`https://a.example/x?t=1` and `https://a.example/y`).
Nothing is silently merged or dropped: original keys are processed in sorted order, the first
keeps the redacted key and each later one is stored as `<redacted>#2`, `#3`, … (lowest free
suffix), so the output is stable across runs. The next suffix to try is remembered per redacted
base, so N keys sharing one host cost linear, not quadratic, work under the campaign lock
(`TestRedactedConfigSnapshot_ManyCollisionsAreLinear`); the occupied-key probe stays, since a
suffixed candidate can still be taken by a key whose own redaction produced that literal.
`SnapshotText` also covers non-http schemes, bracketed-IPv6 userinfo and sub-delim usernames
(see [pkg/redact](pkg-redact.md)), for keys and values alike. The only reader of `config_snapshot`
(`googleAdsRecordedChannelType`) reads the literal key `channel`, which redaction leaves alone.

The contract is deliberately NOT tightened: a non-object config (a bare string or array) is
still accepted and is redacted the same way. No caller in `lfx-v2-ui` was found sending this
PUT, so the shape a client sends is not pinned down well enough to justify refusing anything.
Rows written before this redaction are not backfilled.

**A config edit is refused outright while the campaign is `pending`**, with a `409` carrying
`reason: "campaign_dispatch_in_flight"` (`conflictReasonCampaignDispatchInFlight`). The
status-mismatch check above it does not cover this: `pending` is not a run status, so a
`pending → pending` edit carrying a config body passes it. `pending` means the dispatch claim is
committed but the platform call has not resolved — the dispatcher deliberately holds no lock
across it — so a config write landing there makes the row disagree with what the platform was
asked to create, and replaces the NULL `config_snapshot` the creative-asset delete guard reads as
"could reference anything" with a caller's object, making an asset the in-flight dispatch is
about to use look deletable. `deleteCreativeAssetQuery` now refuses on `pending` outright as well
(see [internal/infrastructure/postgres](internal-infrastructure-postgres.md)); this guard is the
other half, keeping the snapshot honest rather than relying on the reader to compensate. Only a
config-BEARING edit is refused — a name-only edit stays allowed while pending — and it is
validated BEFORE the claim, like every other check on this path. The slug is pinned in three
places that must move together: the `Enum` on `ConflictError.reason` in `design/connection.go`
(enforced by the GENERATED CLIENT decoder, so a drifting value is a 409 no client can read), the
service constant, and `TestUpdateCampaign_ConfigEditOnAPendingCampaignIsRefused`.

## Campaign status toggle

`BriefService.ToggleCampaignStatus` (backing `PATCH .../campaigns/{id}/status`
{active|paused}) pauses/resumes a campaign ON THE PLATFORM, then persists. Unlike
`UpdateCampaign` (DB-only), the platform call happens FIRST via
`Orchestrator.ToggleCampaignStatus` → the platform's `StatusToggler`; the DB row is written
only after the platform confirms. Only a fully-created campaign (`created`, or one already
`active`/`paused`) may be toggled FREELY (`model.CampaignStatusToggleable`); a `pending`
ambiguous orphan or a `created_degraded` campaign is rejected 409 on ACTIVATE — activating one
would put an incomplete campaign in front of an audience and overwrite its reconciliation
marker with the run state (a non-empty `PlatformCampaignID` alone is not sufficient, since a
partial/degraded campaign can carry an upstream id).

**PAUSE is the one exception, and only for `created_degraded`.** That status means the campaign
definitely EXISTS upstream while the service does not know its full wiring — and an ADOPTED
campaign (LFXV2-3042) reaches it by binding a campaign the lookup found, where `ENABLED` and
`PAUSED` are alike live. So an adopted campaign can already be serving and spending, and
refusing every toggle made the campaign most likely to need stopping the one campaign the
service could not stop, even though the dispatchers explicitly support pausing a campaign with
no child ids. A pause costs the guard nothing: it cannot activate anything. **The marker is
preserved rather than written over** — pausing reconciles nothing, so the row keeps
`created_degraded` (no version bump, no index event) and the response reports that unchanged
status. The exception lives at the call site, not inside `CampaignStatusToggleable`, which
stays direction-blind: a `toggleable(status, direction)` shape would invite an unrelated caller
to pass the wrong direction and silently gain the exception. `pending` and the partial-orphan
statuses stay refused in BOTH directions — they do not mean "exists upstream", so there is
nothing for a pause to act on.
Write ownership of the row is claimed via `CampaignRepo.ClaimCampaignVersion` BEFORE the
paid platform call, not by comparing the read-time version in memory (LFXV2-2901): an
in-memory comparison only rejects a stale caller, it does nothing to stop a SECOND
caller that read the same version from also passing its own check and also calling
the platform, so two toggles — or a toggle and `UpdateCampaign` — could both mutate
the platform before either persisted.

**The claim is a LOCK, not a version bump.** `ClaimCampaignVersion` takes a Postgres session
advisory lock (keyed by campaign id, on a dedicated pooled connection), reads the row at
`expectedVersion`, and leaves the version UNCHANGED. The increment happens later, in
`ReplaceCampaign`, inside the same transaction that writes the outbox event — which is what
preserves the invariant that every campaign write co-commits its index event. An earlier
design bumped at claim time (`UPDATE ... SET version=version+1 WHERE version=$expected`) and
could not hold that invariant; do not reintroduce it. Because ownership is the lock and not
the version, it survives the caller's external I/O: a second writer is REFUSED for the whole
duration of the first one's platform call instead of racing between the claim and the
post-platform persist. Refused, not queued — the claim is `pg_try_advisory_lock`, so the
loser gets `ErrCampaignWriteInProgress` immediately and the service returns a retryable 409.
Nothing resumes after release; the client retries as a new request. Queuing was rejected
because a waiter would pin a pool connection for the length of the holder's platform call. Callers MUST release via
`ReleaseCampaignLock` (deferred), and the not-found vs. stale-version classification is made
while the lock is still held — releasing first would let a concurrent delete turn a
stale-version caller's 412 into a 404. `UpdateCampaign`, which has no I/O between its read
and its write, claims first for the same reason — without it, its single-statement
`ReplaceCampaign` could win the row out from under an in-flight toggle's claim,
losing the toggle's own post-platform persist even though each write was
individually consistent. Both handlers validate BEFORE claiming, so a request that will be
rejected anyway never takes the lock and never blocks legitimate writers. A stale
`If-Match` fails BEFORE the paid platform call;
failures are classified (`ErrCampaignNotProvisioned` → 409 — a campaign with no upstream id yet,
OR one that on ACTIVATE lacks the child ad group/ad ids needed to serve, so not every 409 means
an unfinished create; `ErrToggleUnsupported` → 400, an UNCONFIRMED outcome → 503 "verify before
retrying", a definite platform failure → 503 "not modified") rather than all blamed on the
platform. An
UNCONFIRMED outcome is a transport/5xx/redirect error the PATCH may have applied — the client
exposes it via `reddit.IsOutcomeUnconfirmed`, the dispatcher wraps it in an error whose
`Unconfirmed()` reports true (same behavioral-interface pattern as `NoUpstreamCreate`), and
the handler surfaces it without lying either way and without writing the row. The post-platform
`ReplaceCampaign` runs on a `context.WithoutCancel` context BOUNDED by `persistResultTimeout`,
so the row can't diverge from the platform if the request is cancelled after the PATCH commits
and a stuck DB can't hang shutdown; a persist failure after the platform changed is logged as a
divergence reconcile signal.

**Actor attribution:** The toggle records WHO performed it (the person who paused/resumed the campaign)
in the `updated_by` column of the row, capturing the actor from the request context BEFORE the
detached context persists the row. A system-initiated toggle (e.g., a scheduled remediation, no authenticated
principal) records no actor rather than substituting a stand-in — the campaign's creator, a literal
"system" — because "not recorded" is a distinct state from naming a principal that never acted.
Note what the repo then does with that nil: `replaceCampaignQuery` writes
`updated_by=COALESCE($9, updated_by)`, so an unattributed toggle LEAVES the previous mover in
place rather than clearing the column. Nil means "this write records nothing", not "forget what
you knew" — the column only reads NULL if no attributed write ever reached the row.
The `created_by` column (the person who authorized the spend) is never touched
by a toggle. See `campaign_actor_test.go` and the `000016` migration (campaigns' actor columns).

## Campaign metrics read

`BriefService.GetCampaignMetrics` (backing `GET .../campaigns/{id}/metrics`) reads live
performance metrics (impressions, clicks, cost, CTR) directly from the campaign's ad
platform. Unlike `GetCampaign`, this is a pure read — `model.CampaignMetrics` is never
persisted, so there is no `If-Match`/version to check, mirroring `ToggleCampaignStatus`'s
always-live-not-cached semantics. `Orchestrator.ReadCampaignMetrics` type-asserts the
platform's dispatcher for the optional `MetricsReader` capability at call time (the same
optional-capability pattern as `StatusToggler`) rather than requiring every dispatcher to
implement it; a dispatcher that isn't a `MetricsReader` — or a platform with no dispatcher
registered at all — returns `ErrMetricsUnsupported` (400) without ever contacting the
platform. An unprovisioned campaign (`PlatformCampaignID` empty, or `campaign == nil`)
returns `ErrCampaignNotProvisioned` (409) before any platform call, same as the toggle. A
connection the dispatcher refuses before the TENANT-SCOPED metrics request itself —
`ErrCampaignAccountMismatch`, `ErrAccountNotSelected`, `ErrConnectionNotUsable` — is also a 409
(see the classification section below). This is not the same as "before any platform call":
HubSpot's `ErrCampaignAccountMismatch` path calls `AuthenticatedPortalID`
(`POST /oauth/v2/private-apps/get/access-token-info`) to resolve the token's portal before it can compare, so the
platform is reached even though the metrics read itself never runs. `ErrNoMetricsInWindow` is a fourth 409, and the one that is not about a
connection at all: the platform answered successfully and reported no data. It is kept off
the 503 default deliberately, because for the email channel it is the ORDINARY state (a
staged draft nobody has sent yet) and calling that an outage would send an operator to
investigate a healthy integration. Everything else propagates as-is (503) — a read has no
ambiguous mutation to protect, so there is no UNCONFIRMED classification here. The call is
bounded by `metricsCallTimeout` (20s, distinct from `toggleCallTimeout`'s 45s — reads should
fail fast rather than hold a request open).

Every synchronous call timeout is bounded ABOVE by `constants.DefaultWriteTimeout` (60s), the
server's write timeout: a platform call permitted to outlive it cannot have its result written
to the response it was issued for. That relationship is what the timeout tests assert against —
NOT the call-timeout constant itself. A test that brackets the observed deadline against the
same constant the code reads proves only that the deadline was derived from it, and stays green
when that constant is widened past the write timeout; the bound has to be pinned against the
independent constant the contract is actually defined in terms of.

The `window` query parameter is a closed, platform-agnostic vocabulary
(`model.MetricsWindow`: `today`, `yesterday`, `last_7_days`, `last_14_days`,
`last_30_days` [default], `this_month`, `last_month`) — never a platform's own dialect
(e.g. Google Ads' GAQL `DURING` literals, Meta's Insights `date_preset`). Each platform's
`MetricsReader` adapter is responsible for mapping this vocabulary to its own platform's
query syntax; the mapping (and any platform-specific validation, e.g. an allow-list guard
against GAQL injection) lives in the platform client package, not here.

## Brief-wide metrics read

`BriefService.GetBriefMetrics` (backing `GET .../briefs/{id}/metrics`) reads every campaign on
a brief in one request. It is the same read-through as the campaign-scoped handler above,
fanned out over `ListCampaignsForBrief` with an `errgroup` bounded by
`briefMetricsConcurrency` (4). That limit is deliberately local rather than the dispatch
semaphore: these are read-only GETs that create nothing, so they need none of dispatch's
spend-safety ceilings, and borrowing that semaphore would let a metrics read starve a paid
create waiting for a slot.

**The failure model is the whole point of the endpoint.** A brief spans several platforms and
each read can fail independently, so the states the campaign-scoped handler expresses as
distinct HTTP responses cannot be HTTP responses here — one campaign's 409 must not fail the
other five. `classifyBriefMetricsErr` maps each sentinel onto a per-row status instead:
`unsupported` (the 400s), `not_ready` (a 409 — the campaign has nothing to report yet),
`connection_problem` (a 404, three 409s or a 500 depending on the defect; they collapse because
the remedy is identical, an operator repairs the connection) and `failed` (the 503 default). `not_ready` and `failed` are
deliberately NOT merged — a staged email draft and an ad-platform outage produce the same
absence of numbers and want opposite responses.

`domain.ErrServiceDefect` takes `failed`, NOT `connection_problem`, and its own arm above the
connection ones. This row carries no status code — it carries the STRING an operator reads — and
`connection_problem` renders as "go fix your connection" for a connection that is fine, which is
the same provably useless remedy a 409 would have been. `failed` already means "not this
campaign's configuration, and retrying is the caller's only move"; the MESSAGE is what
distinguishes it, and it names the fault as ours and no remedy the reader owns.

Two sentinels reach this path WITHOUT `ErrConnectionNotUsable` and so need their own arms
above the connection ones, or they fall through to the retryable default and tell an operator
to retry something only a human edit clears: `domain.ErrNotFound` (no connection row for this
project and provider — a 404 on the campaign-scoped endpoint) and
`domain.ErrCredentialDecryptionFailed` (a corrupted row or a rotated
`CREDENTIAL_ENCRYPTION_KEY` — a 500). The decrypt case logs at ERROR rather than WARN, because
the cheap discriminator between one bad row and a key rotation breaking every project is the
COUNT of those lines, and it logs NO error text: `domain.Encryptor` is an interface, so its
error may quote ciphertext or key material, and `safeErrSummary` normalises rather than
redacts. `domain.ErrSystemConnectionNotUsable` keeps its own arm above the general
connection one for a different reason: the general wording tells the operator to reconnect,
and this fires precisely when the project has NO connection of its own to reconnect — it fell
back to the shared LF row. It logs at ERROR alongside the decrypt case, since a broken LF
system row fails every project depending on it.

`domain.ErrSystemConnectionMissing` needs an arm above **`ErrNotFound`** specifically, which is
the one ordering constraint the others do not have: it is wrapped ALONGSIDE `ErrNotFound` (the
absence is real), so the broad arm wins if placed first and answers "connect your project" for a
deployment-wide, operator-owned fault — force-system mode is on and nobody installed the LF row,
which is precisely the connection a project cannot create. 500 + ERROR log, like the
not-usable case; the repair differs (install a row, not fix one).

**The brief-wide row logs a defect at the SAME level as the synchronous paths, and the rule
is a property rather than a list.** Every sentinel whose remedy belongs to nobody the request
can reach — the shared-infrastructure ones above, and `domain.ErrServiceDefect` for a fault in
this service's own code — logs at ERROR in the fan-out, matching the 500 + ERROR the
campaign-scoped handler, the toggle and the discovery handler answer for the identical error.
The reason this endpoint in particular cannot afford to diverge: it returns a SUCCESSFUL
aggregate (a `failed` row inside a 200), so unlike every other consumer there is no status
code carrying the alarm and the log line is the entire signal that the defect happened. A row
logged at WARN sits below the threshold anyone watches while the caller is told the request
succeeded. Stated as the property because the arm previously carried a comment counting "all
three", which the next sentinel added to it falsified without failing anything.

**A non-`ok` row omits `metrics` entirely rather than carrying zeroes.** A zero is a
measurement; substituting one for a campaign that could not be read is indistinguishable from
a campaign that genuinely served nothing, and that substitution is what turns an outage into
an apparent performance result. `ok_count` exists so a consumer can see a cross-campaign total
covers 2 of 6 before presenting it.

Each `g.Go` returns `nil` even on error, and that is load-bearing rather than sloppy:
returning the error would cancel the errgroup's context and abandon campaigns whose reads had
not yet started, so the aggregate would report failures it never actually attempted.

`reason` is a fixed sentence chosen in `classifyBriefMetricsErr`, never the adapter's error
text, which can carry a platform's own response body or operator-supplied account identifiers
— the same redaction rule the campaign-scoped handler's account-mismatch arm follows. One
sentence is per platform: `ErrNoMetricsInWindow` goes through `noMetricsInWindowReason`, which
the campaign-scoped 409 shares, so HubSpot's `not_ready` row says "HubSpot has no send statistics
for this email yet. It is still an unsent draft, was sent outside the selected window, or was
deleted in HubSpot." while every ad platform keeps the generic "the platform reported no data
for this campaign in the requested window" sentence (2026-12-04).

There is no cross-channel cost total. `cost_micros` is micro-units of each platform's OWN
native currency and this service performs no FX conversion, so a sum would carry no currency.

## Window semantics, shared by both metrics reads

Everything below applies to `GetCampaignMetrics` AND `GetBriefMetrics` — it describes the
window vocabulary and the per-platform defaults, not either handler's own behaviour. It is
its own section so a reader tracing the campaign-scoped read does not miss it by stopping at
the brief-wide section above.

One caveat the vocabulary cannot express: for the HubSpot email channel the window selects
which EMAILS are in scope by send date, not which events are counted, so the counters are
the email's totals to date and two different windows containing the send date return
identical numbers. `Window` in the response records what was ASKED. The email channel also
adds an optional `email` object to the result, rendered by `emailMetricsResult` — a function
rather than an inline literal precisely so nil is the case the type system enforces, since
no ad adapter ever populates it and a dereference here would turn every ad-platform read
into a 500.

When the caller omits `window`, `defaultMetricsWindowFor` (`internal/service/brief.go`)
picks the default PER PLATFORM rather than applying one global constant: `last_30_days`
for every platform except X Ads, which defaults to `last_7_days` because its stats
endpoint caps queryable date ranges at 7 days per request — `last_30_days` is simply
unreachable there (see `internal/platform/twitter` and `internal/dispatch/twitter.go`
below). A single global default would make every omitted-window request against an X
campaign fail with a guaranteed 400.

## Keyword actions: which fault wins, and what an ambiguous one answers

`BriefService.ApplyKeywordActions` (`brief_keyword_actions.go`) pauses or removes Google Ads
keywords on one campaign. It MUTATES what serves, takes no `If-Match` and no write lock (it
persists nothing), and the batch is atomic upstream. Two ordering rules govern its error
surface, and both exist because a caller reads a status code as an instruction.

**A permanent input fault dominates a contingent state fault.** The Google Ads adapter validates
the batch BEFORE it checks provisioning or resolves a connection, deliberately — "so a permanent
input fault masks any contingent connection fault rather than the other way round"
(`dispatch/googleads.go`). `Orchestrator.ApplyKeywordActions` used to run its own
`ErrCampaignNotProvisioned` guard AHEAD of the dispatcher, which inverted that: a malformed batch
against an unprovisioned campaign answered 409 ("try later") instead of 400 ("fix your request"),
so the caller retried forever on input only they could correct. The orchestrator now refuses only
a nil campaign — not an input fault, and not a state any adapter should have to nil-check around
— and DELEGATES the empty-`PlatformCampaignID` case to the adapter, which raises the same
sentinel in more detail (it also requires an ad group) and raises it in the right order. A VALID
batch against an unprovisioned campaign still answers 409; only the malformed case moved. The two
layers must not disagree about which fault wins.

**An ambiguous outcome must not answer what a definite one answers.** The classifier's `default`
arm previously swallowed UNCONFIRMED errors — its own comment admitted it — so a mutate that MAY
already have been applied returned the same "could not be applied" 503 a definite failure gets.
A 503 reads as "retry", and retrying a `REMOVE` that already ran is precisely the wrong remedy:
Google cannot re-enable a removed criterion, only create a new one with a new id. UNCONFIRMED now
has its own arm, matched by BEHAVIOUR (`errors.As` on an `Unconfirmed() bool` method — the
dispatch wrapper is unexported, so no shared sentinel crosses the package boundary), sitting
ABOVE the default. It keeps the 503 rather than inventing a status: the endpoint's declared error
set (`commonBriefErrors`) is unchanged, so no design or `gen/` churn rides along, and the
ambiguity is carried by the MESSAGE, which tells the caller to VERIFY before retrying. This
mirrors the status toggle's unconfirmed arm exactly. A client must therefore read the message on
a 503 here rather than branch on the status alone, and `docs/api-catalog.md` says so.

## Keyword levers on Microsoft Advertising (LFXV2-2665)

`ApplyKeywordActions` now admits Microsoft Advertising campaigns as well as Google Ads; every other
platform is still a 400 before the orchestrator is reached. Microsoft's batch is NOT atomic, so
its adapter sets `Outcome` (and `ErrorCode`) on every `model.KeywordActionOutcome`, and the
handler renders `outcome`/`error_code` only when set, `resource_name` only when set, and counts
`applied_count` as the outcomes that are empty (Google's atomic batch) or `APPLIED`. A Google
response is therefore byte-for-byte the pre-change body — pinned against the generated encoder
by `TestApplyKeywordActions_GoogleResultsCarryNoOutcomeFields`. The 404 and the
unusable-connection 409 messages name the campaign's platform (Google's wording unchanged).

`AddNegativeKeywords` (`brief_negative_keywords.go`, `POST …/campaigns/{campaign_id}/negative-keywords`)
is the new sibling. It follows `ApplyKeywordActions`, not the toggle or budget write, because it
persists nothing: no `If-Match`, no campaign write lock, no ETag, no index event. Google Ads, Microsoft
Advertising, Reddit and X (`negativeKeywordPlatform`); any other platform is 400 at the handler,
and a
dispatcher without the capability is 400 via `Orchestrator.AddNegativeKeywords`'s type assertion on
the optional `NegativeKeywordAdder`. The payload's optional `revision` (Reddit's compare-and-set
token) is passed through untouched; each adapter validates it. Reddit/X-only refusals map to fixed
messages: a stale revision (`ErrKeywordTargetingChanged`), another LFX write to the same Reddit
ad group still holding its targeting lock after the wait (`ErrKeywordTargetingWriteInProgress`),
the excluded-keyword cap (`ErrNegativeKeywordLimit`) and an unaddressable ad group / line item
(`ErrKeywordTargetingUnaddressable`) are 409, and the 404 / unusable-connection 409 name the
campaign's own platform.
The orchestrator applies the same mutation timeout and the same outcome-count check
(`unconfirmedOutcomeCountError`, whose message no longer claims every batch is atomic), and
records the `negative_keywords` upstream op. `classifyNegativeKeywordError` mirrors the keyword
actions' arms in the same order; `applied_count` counts `APPLIED` and `ALREADY_PRESENT`, and an
outcome an adapter left empty is rendered `UNCONFIRMED`, never success. A credential-decrypt
failure is logged against the row that FAILED (`credentialOwnerProject`: the LF system project
when the error carries `domain.ErrSystemConnectionOrigin`) with `requested_by_project_id`
beside it, as the bid and budget handlers log it; `ApplyKeywordActions` and the keyword-targeting
handlers use the same helper, so one corrupt system row reads as one incident.

## Campaign adoption

`BriefService.AdoptCampaign` (backing `POST .../campaigns/adopt`) binds a campaign that ALREADY
exists on the ad platform to an approved brief; its one platform call is a read. Without it,
campaigns launched in a platform's own console are unreachable by the metrics read, the toggle
and delete, all of which resolve a campaign through its stored row.

`Orchestrator.LookupPlatformCampaign` discovers the optional `CampaignAdopter` capability by
type assertion (see `internal-dispatch.md`) and bounds the call with `adoptLookupTimeout`
(20s, matching `metricsCallTimeout`).

**Absence and unverifiability are distinct, and that is the whole design.** The
`CampaignAdopter` contract says `(nil, nil)` means the platform ANSWERED and there is no such
campaign; every other failure is an error. `LookupPlatformCampaign` converts a nil ref into
`ErrPlatformCampaignAbsent` at the boundary so no caller can dereference nil on a nil error,
and the handler maps that sentinel — and only that sentinel — to 404; everything unclassified
becomes 503. An operator told "no such campaign" goes and creates one, so a false absence
costs a duplicate PAID campaign while a false 503 costs a retry.

Every check that can be made locally precedes the platform call: project slug, platform
validity, a `TrimSpace` re-check of `platform_campaign_id` (the design's `MinLength(1)`
rejects `""` but not `" "`, and an effectively-empty filter on a lenient client returns
somebody else's campaign as the adoption target), then the brief load and its approved gate.
Loading the brief first stops adoption being an oracle for campaign ids on an ad account the
caller cannot otherwise see, and stops approval being bypassed.

What gets persisted:

- **`ref.ID`, which `LookupPlatformCampaign` has already proven equal to the requested id.**
  The first version of this rule was "record what the platform echoed, not what was asked for",
  which sounds like faithfulness and is not: a lookup answering with a DIFFERENT campaign then
  produced a 201 binding a real paid campaign nobody named. A mismatch is refused, and refused
  as UNVERIFIABLE rather than as a 404 — nothing in that response establishes the requested
  campaign is missing, and 404 is the answer an operator resolves by creating a duplicate. The
  Google Ads lookup already errors when its own id filter comes back unhonoured, so this is the
  second of two checks on the same hazard, in the layer that owns the contract rather than in
  one adapter. The comparison is `TrimSpace` on both sides and nothing else: any looser rule
  would be this service inventing an equivalence between two ids in the platform's vocabulary.
- **`Status` is `model.CampaignStatusCreated`, never the platform's run state.** That column is
  this service's lifecycle vocabulary, which `CampaignStatusDeletable` and
  `CampaignStatusNeedsReconciliation` both default-deny on an unknown value, so a stored
  `ENABLED` would be undeletable AND never reconciled. `model.PlatformCampaignRef` therefore
  carries no status: adoptability is the ADAPTER's decision, in its own vocabulary.
- **`ref.Result`, the adapter's provenance blob, and the adopting actor.** Google Ads puts the
  resolved customer id in `Result`; `googleAdsCreationCustomerID` reads it back on every later
  toggle and metrics read, and an empty `Result` reads there as "unknown", which those guards
  treat as permission to proceed. `created_by`/`updated_by` are stamped from
  `attributedActor`, as on every other campaign write.

Persistence goes through `CampaignRepository.AdoptCampaign`, deliberately not `UpsertCampaign`
— see `internal-infrastructure-postgres.md`. An already-live `(brief, platform)` pair is a 409.
The connection arms are ordered as in the metrics and toggle switches, and for the same reason:
`ErrAccountNotSelected` (409) then the broad `ErrConnectionNotUsable` (409) — WRAPPED alongside
each other, so a broad match placed first wins and names a scope the caller cannot address.
Ahead of both sits `ErrAdoptionRequiresOwnConnection` (409), which is not a defect at all: the
project has no connection of its own and adoption alone cannot accept the shared LF account
(`internal-dispatch.md` has the isolation argument). Placing it first keeps the connection arms
from sending an operator to repair something that is working as designed.

Without `account_id`, this switch's `ErrSystemConnectionNotUsable` arm is unreachable, and that is
the one place it departs from the metrics and toggle switches. Those resolve with the LF system fallback, so a defect in the LF
row genuinely reaches their callers and earns a 500 aimed at an operator. Adoption resolves the
project scope only (`credsSource.resolveOwned`), so the LF row is never loaded on this path and
cannot fail on it. An arm would be unreachable — and wrong even so, since it would answer a
caller whose remedy is "connect your own ad account" with a 500 about a row they do not own.
The arm existed until review caught it; it survived because
`TestAdoptCampaign_ConnectionDefectsAreDistinguished` injects errors straight into the adopter
fake, which asserts a switch's behaviour without establishing that anything can produce the
input. The mechanism is now pinned where it is real, in
`dispatch.TestAdoptionRefusesTheSystemFallback`, which asserts the system scope is never read.

The `account_id` path (#581, LinkedIn only) is the exception. `AdoptCampaign` refuses `account_id`
with 400 unless `LINKEDIN_ADS_ACCOUNT_SELECTION_ENABLED` is exactly `"true"` and the platform is
`linkedin-ads`, then requires `global_marketing_ops` (403, 503 when the check fails) before the
brief is loaded, and carries the account to the dispatcher as `model.WithAdoptionAccount`. The
lookup then reads that account through the LF system row (its default account or a grant), so a
missing or broken LF row is a 500 (`ErrSystemConnectionMissing` / `ErrSystemConnectionNotUsable`,
reachable only here), an account the row cannot address is a 400, and an exact repeat of an
adoption that already succeeded (same brief, campaign and account) returns the bound campaign
(201) without contacting LinkedIn. The repeat is found among every live campaign on the brief
(`ListCampaignsForBrief`), not the slot's latest version alone, so a later `new_version` create
does not hide it.
`ErrInvalidPlatformCampaignID`
is a 400: the adapter rejected the id locally and issued no query, so the 503 would invite a
retry of input that can never succeed. Two more 409s come back from the repository, which is
where they can be checked atomically: `ErrPlatformCampaignAlreadyBound` (the campaign is bound
to a different brief) and `ErrStaleApproval` (the brief lost approval during the platform read).
The handler passes `brief.Version` down for the second, and answers the first ahead of the plain
`ErrConflict` arm so the message names the OTHER binding rather than this brief.

What adoption does NOT buy is activation. On Google Ads the toggle refuses `ACTIVATE` unless the
row carries the ad-group, ad and keyword-criterion ids that prove targeting was provisioned, and
adoption records only the campaign it was asked about — it does not walk that campaign's
children. Activation is the ONLY thing adoption withholds: to every other handler an adopted
row is an ordinary campaign row, so the reads (metrics, settings readback), delete and pause
all work on it unchanged, and only activate answers `ErrCampaignNotProvisioned`. That is the
guard working, not a gap in it: this service has not verified the campaign can deliver, and
reporting a successful activation of something that cannot serve is exactly what the sentinel
exists to prevent.

### The `adopted` flag and the `campaign_adopted` resume refusal (lfx-self-serve #3741)

Clients could not tell an adopted campaign from a created one, and a refused resume answered the
same reason-less 409 as every other not-provisioned toggle, so the UI could neither disable Resume
on adopted rows nor say why it was refused. Both gaps are closed additively:

- **One marker, stamped on every platform.** `AdoptCampaign` passes `ref.Result` through
  `model.MarkResultAdopted` before persisting, which sets `"adopted": true` at the blob's top
  level and keeps every other key (the account provenance the mismatch guards read back). Only
  LinkedIn's adapter wrote that key before (`linkedin.AdoptedCampaignResult`); Google Ads'
  lookup recorded only `customerId`, and Meta/Microsoft/Reddit/X only a prose Steps line. A blob
  that is not a JSON object is refused (500, nothing bound) rather than overwritten.
- **One reader.** `model.CampaignAdopted` reads that key and nothing else — not the Steps
  prose. `campaignResult` maps it to the campaign's optional `adopted` (`adoptedFlag`: `true` or
  ABSENT, never `false`), `campaignDoc` to `indexer.CampaignDoc.Adopted` (`omitempty`), and the
  LinkedIn dispatcher's `linkedInAdopted` now delegates to it, so the bid/activate refusals and
  the public flag cannot disagree. A row adopted before the stamp on any platform but LinkedIn
  reads absent; absent therefore means "not recorded as adopted".
- **Its own 409 reason.** In `ToggleCampaignStatus`'s `ErrCampaignNotProvisioned` arm, a RESUME
  (`status == active`) of a row `model.CampaignAdopted` reports adopted answers
  `ConflictError{Reason: "campaign_adopted"}` (`conflictReasonCampaignAdopted`) with fixed text
  naming nothing upstream. It is decided from the ROW, never from the dispatcher's sentence, and
  only for ACTIVE: a not-provisioned refusal of a PAUSE is some other cause and keeps the general
  reason-less 409, as does every non-adopted row. Pause of an adopted campaign is unaffected.
  The slug is in the shared `ConflictError` Enum in `design/connection.go`.

Pinned by `campaign_adopted_test.go` (service) and `model/campaign_adopted_test.go`; each
behaviour was mutation-checked (dropping the stamp, the reason arm, the ACTIVE condition, the
index mapping, or the absent-not-false rule each fails a test).

## Account discovery

`ConnectionService.ListGoogleAdsAccounts`, `ListMetaAdsAccounts`, `ListLinkedinAdsAccounts`,
`ListMicrosoftAdsAccounts`, `ListTwitterAdsAccounts` and `ListRedditAdsAccounts` (backing
`GET .../connection-{google-ads,meta-ads,linkedin-ads,microsoft-ads,twitter-ads,reddit-ads}/accounts`)
enumerate the ad accounts reachable UPSTREAM with the connection's stored credential, so an
operator can pick one instead of pasting an account id by hand. LinkedIn and Microsoft joined in
LFXV2-3064, X in LFXV2-3319 and Reddit in LFXV2-2665. Reddit's handler uses its own
`redditAdsListDiscovery` descriptor (operation "account discovery", remedy naming
`client_id`, `client_secret`, `refresh_token`) rather than connection_monitor.go's
`redditAdsAccountDiscovery`, which names the account-monitor operation.

X's ids are ALPHANUMERIC handles (e.g. `18ce54d4x5t`), not digits like LinkedIn's and
Microsoft's, and are returned verbatim because that is the form its `account_id` stores. Its
`notUsableRemedy` names all FOUR OAuth 1.0a fields — `consumer_key`, `consumer_secret`,
`access_token`, `access_token_secret` — since X is the only OAuth1 provider here and naming one
field of a four-tuple would send an operator to fix a quarter of the problem.

**Every handler is three lines over one `listAccounts` helper**, parameterized by an
`accountDiscovery{provider, displayName, notUsableRemedy}` value. The mapping below encodes
several judgements that are individually easy to get wrong — 404 rather than 503 for a missing
connection, a 500 that logs but never echoes a decryption failure, a 400 rather than 503 for a
connection no waiting will fix — and a second copy is where one of them quietly diverges. What
IS per-provider is the caller-facing text: Meta's remedy names `access_token`, Google's names
`login_customer_id`, and pointing the second handler at the first's `accountDiscovery` would
tell a Meta operator to check a field their connection does not have.
`TestListMetaAdsAccounts_MessagesNameMetaNotGoogleAds` is the test for exactly that, because
every status-code assertion passes with the wiring wrong. It is a live read on the same
never-persisted discipline as `GetCampaignMetrics`, and `Orchestrator.ReadAccounts` uses the
same optional-capability pattern: it type-asserts the platform's dispatcher for `AccountLister`
at call time and returns `ErrAccountsUnsupported` (400) without contacting the platform when
that capability isn't wired.

Note what it does NOT list: anything this service stores. A project holds at most one connection
per provider, read via `GET .../connection-{provider}`.

Each outcome below is distinguished deliberately, because collapsing them misdirects the caller.

- `ErrAccountsUnsupported` → **400** — the platform has no discovery capability.
  `ErrAccountMetricsUnsupported` (the account-monitor endpoints' equivalent, for a platform with
  no `AccountMetricsReader` wired) is folded into this same arm rather than given its own — both
  say "this platform cannot do the thing you asked," just for different capabilities.
- `domain.ErrSystemConnectionMissing` → **500** — force-system mode is on and the LF system row
  is not installed for this provider. It must sit ABOVE the `ErrNotFound` arm below, which it is
  wrapped alongside: the broad arm would otherwise answer 404 "connect your project" for a fault
  the project cannot fix, since forced mode ignores its connection by construction.
- `domain.ErrNotFound` → **404** — the project has no stored connection. A setup state; a 503
  here would tell the caller to retry something that cannot succeed until a connection exists.
- `domain.ErrCredentialDecryptionFailed` → **500** — a well-formed credential blob failed
  AUTHENTICATED decryption, which means a wrong or rotated application encryption key, or tampered
  or corrupted data — and GCM's tag check CANNOT tell those apart. This arm sits ABOVE the
  `ErrConnectionNotUsable` one and is checked first on purpose: a wrong deployment key would fail
  every project's connection at once, and a 400 would send each of their operators to go fix a row
  that is fine, while a 503 would promise that waiting helps. That does NOT mean this status
  asserts an outage — one tampered or corrupted row produces exactly the same failure, and which
  it was is answered by the COUNT of failing projects, not by the status. The 500 is chosen because
  the ambiguity is asymmetric: over-escalating one bad row is recoverable, under-reporting a broken
  key is not. It logs at ERROR because it is the arm that should page someone, and the cause IS
  logged here — it is produced by the encryptor from ciphertext and key material only, never from
  plaintext.
- `domain.ErrServiceDefect` → **500** — matched ABOVE every connection arm below. The failure is
  in a request THIS SERVICE constructed, so nothing the caller or the operator owns is broken.
  Each arm below names a remedy belonging to someone who has nothing to repair: the 400 tells an
  operator their stored connection "cannot be used as configured" and lists fields to check that
  are all correct. That is the audit-a-correct-configuration outcome the reason vocabulary exists
  to prevent, and tagging the error `ErrConnectionNotUsable` reintroduced it while the reason token
  reached only the log. **The reason sentinel and the STATUS sentinel are separate axes.** A 5xx
  because the only actor who can act reads the log, not the response; the body names no remedy
  because the caller has none. Produced today by three arms, each wrapping `ErrServiceDefect`
  ALONGSIDE its own reason sentinel — never instead of one, or `unusableConnectionReason` logs
  `unclassified`:
  - `linkedinExpiry`, for a token request LinkedIn refused on protocol grounds — and, more
    broadly, for any token exchange that CANNOT succeed on a retry: a status outside
    400/401/429/5xx, a 2xx whose body yields no usable token, or a request this service could not
    build (`domain.ErrTokenRequestRejected` → `token_request_rejected`). Retryability is a second
    axis independent of which credential is implicated; routing the permanent failures here keeps
    them out of the inconclusive bucket, which reports a platform that could not be reached and so
    invites a retry that can never succeed.
  - `VerifyAccountOrg` (`internal/dispatch/linkedin.go`), for a **non-429, non-403 4xx** on the ad
    account discovery walk (`domain.ErrAccountDiscoveryRejected` → `account_discovery_rejected`).
    LinkedIn received and refused the request THIS SERVICE built, and the walk embeds neither the
    stored account id nor the configured org id, so the refusal is not a verdict about the pairing
    and must not reach the operator as one. A 403 is the exception and IS a verdict — see
    [`internal-platform-linkedin.md`](internal-platform-linkedin.md).
  - `Orchestrator.VerifyAccountOrg`, for a platform whose dispatcher is unregistered or does not
    implement `OrgReferenceVerifier` (`domain.ErrOrgVerificationUnwired` →
    `org_verification_unwired`). A build that cannot run a cross-check the platform requires is a
    wiring defect in this service; the operator's connection may be perfect.
- `domain.ErrConnectionNotUsable` → **400** — the connection EXISTS but cannot be used as it
  stands: inactive, an incomplete or undecodable credential blob, or a malformed stored config
  value such as a dashed `login_customer_id`. The platform is never contacted. This arm is what
  keeps the 503 below honest: a 503 promises that waiting might help, and none of these conditions
  change until a human edits the connection. The distinction cannot be made here — a setup failure
  and an upstream one arrive as the same type — so the dispatch layer wraps the pre-send failures
  with the sentinel and this arm reads it. Six adapters do:
  `internal/dispatch/{googleads,reddit,twitter,microsoft,meta,linkedin}.go`, each in its own shared
  resolve/validate helper, so every path that reaches THIS arm is covered rather than just the one
  that happened to be fixed. Meta joined them in LFXV2-3061 (`resolveMetaCredentials` for the
  credential-state three, `requireMetaAccountID` for the missing account). LinkedIn joined
  them in LFXV2-3196 (`resolveLinkedInCredentials`, covering the credential-state three plus the
  missing account, which it needs because its client is constructed with a RuntimeConfig naming
  the account) — for its two synchronous entry points, `ToggleStatus` and `ReadMetrics`.
  LinkedIn's `Dispatch` routes through the same helper too (since 2026-10-15), wrapping its
  error in `notCreated()` itself to release the dispatch claim; it is asynchronous, so it never
  reaches this arm and surfaces in the job result instead (`internal-dispatch.md`). In Google
  Ads the wrap has three owners:
  `validateGoogleAdsCredentials` tags the credential-state three (inactive, undecodable,
  incomplete), which is why they reach callers beyond discovery — but the SHAPE they reach them in
  depends on whether the caller is synchronous. The **status toggle** and the **metrics read**
  (`internal/service/brief.go`) are synchronous, so they answer a **409** off this same sentinel.
  **Campaign create is not**: it answers `202`, so the same failure can only surface later, in
  the polled job result, never as a 409 — see `docs/api-catalog.md`. Be precise about what
  reaches that result: since issue #208 `Orchestrator.dispatchPlatform` sets the platform's
  `error` from `DispatchFailureMessage` (see "Dispatch failure reasons in the job result"
  below), which never renders the error's text. A pre-create connection fault becomes a fixed
  sentence per class, completed with the `unusableConnectionReason` token (for example
  `(reason: account_not_selected)`); a `domain.PreflightRefusal` is echoed verbatim; a token
  refresh failure and an upstream status get their own fixed sentences; anything else is the
  generic `platform campaign creation failed`. Google Ads clients mark none of their errors
  yet, so a Google Ads failure reaches only the connection, unconfirmed and generic classes.
  Do not describe "campaign dispatch" as receiving a 409; the dispatch layer produces the
  error, only the two synchronous readers turn it into a status code, and the async path turns
  it into a fixed job-result sentence (plus the log line) rather than into a status code.
  `platformResult` also carries `HubspotURL string \`json:"hubspot_url,omitempty"\``, populated only
  for the HubSpot email channel via `hubspotURLFromResult(result json.RawMessage) string`. It reads
  back the `hubspotUrl` key that `campaignFromHubSpot` (`internal/dispatch/hubspot.go`) stashed into
  the campaign's persisted `Result` blob at dispatch time (`HubspotURL: e.AppURL`, restating
  `hubspot.Email.AppURL` — tagged `json:"-"` on the embedded type — under a real JSON key so it
  survives the round trip). Every other platform's `Result` blob has no `hubspotUrl` key, so
  `hubspotURLFromResult` decodes to `""` for them and the field is omitted from the response.
  `ABTestVariantID` (`ab_test_variant_id`) is read the same way by `abTestVariantIDFromResult`,
  from the `abTestVariant.id` the email dispatch stashed when it created variant B of an A/B
  test; `""`, and omitted, when no test was asked for or the variant was not created or
  confirmed, which the dispatch reports as a warning instead. LFX One shows the operator which
  of the two it was after staging.
  `validatedLoginCustomerID` in `internal/dispatch/googleads.go` tags the dashed `login_customer_id`,
  and it is now called by all three readers (toggle resolver, discovery resolver, and create dispatcher).
  Neither the cause NOR its text leaves the dispatch layer — not in the response and not in
  the log line. One of the wrapped errors is computed over the decrypted credential blob, and
  `encoding/json` quotes its input, so logging the cause would put credential-derived bytes into
  centralized logs for exactly the connection whose credentials are malformed. What the log line
  carries instead is `reason=`, from `unusableConnectionReason` — a fixed token
  (`connection_inactive`, `credentials_absent`, `credentials_undecodable`,
  `credentials_incomplete`, `provider_config_invalid`, `credential_blob_malformed`,
  `token_request_rejected`, `account_discovery_rejected`, `org_verification_unwired`,
  `application_credentials_invalid`, `credentials_expired`,
  `account_not_selected`, `unclassified`) read off the reason
  sentinel the dispatch layer wraps alongside `ErrConnectionNotUsable`. **The vocabulary is wider
  than this arm**: the last five are reached carrying `ErrServiceDefect` or a credential fault
  rather than `ErrConnectionNotUsable`, because the reason token and the status sentinel are
  separate axes (see the `ErrServiceDefect` bullet above). `unclassified` is what an error with a
  status sentinel but NO reason sentinel logs, which is why every new status wrap has to carry a
  reason alongside it rather than instead of it. A closed vocabulary is what
  a log line wants anyway: greppable, alertable, and with no payload to carry a secret in.
- `ErrAccountIDMalformed` → **400** — a caller-supplied account id, not a stored connection, is
  shape-invalid for its platform. Every dispatcher validates the shape itself before resolving
  any credential, as defense-in-depth for a non-HTTP caller that bypasses Goa — an ordinary HTTP
  request is already refused by the design attribute's own `Pattern` before the handler runs. See
  `domain.ErrAccountIDMalformed`'s doc comment and
  [Account-Monitor Endpoints](../architecture/account-monitor-endpoints.md).
- `ErrMonitorDaysInvalid` → **400** — a caller-supplied `days` window, not a stored connection, is
  outside the inclusive `domain.MonitorDaysMin`..`domain.MonitorDaysMax` bound. The service layer's
  own `validateMonitorDays` already rejects this for an HTTP caller before any dispatcher runs, and
  each of the six account-monitor dispatchers re-checks it themselves too — same defense-in-depth
  rationale as `ErrAccountIDMalformed` above, for a non-HTTP caller that bypasses Goa. See
  `domain.ErrMonitorDaysInvalid`'s doc comment.
- `ErrAccountNotManagedByConnection` → **400** — a caller-supplied account id is well-formed but
  names an account the project's own resolved connection does not manage (answerable by the
  Reddit, LinkedIn, Meta, Microsoft and X monitor reads, since a connection is bound to exactly
  one ad account; Reddit checked it first, and Google Ads is the remaining deliberate gap). Checked before `ErrConnectionNotUsable`
  below: the stored connection is fine here, the REQUEST named the wrong account, so
  `ErrConnectionNotUsable`'s "check that the stored credential is active and valid" message
  would point at the wrong remedy (round-18 review). See `domain.ErrAccountNotManagedByConnection`'s
  doc comment.
- Anything else → **503** — the platform was reached and did not answer.

**`account_not_selected` is the one reason in that vocabulary that is not a fault.** Every other
token describes something WRONG with stored state; this one describes state that is merely
UNFINISHED, and it is the only one a caller reaches by doing exactly what the API told them to
do. It is NAMED because `GoogleAdsConnectionConfig` dropped `Required("account_id")` to allow the
credentials-first bootstrap (`design/connection.go`): a connection can now be created with
credentials alone, discovery run against it, and the chosen account PUT back afterwards.

It was not, however, previously impossible — and the distinction matters, because the guard that
produces this token predates the bootstrap and used to return a bare error. Goa's `Required`
checks that the JSON KEY is present; the generated validator was `if body.AccountID == nil`, and
the Go field is a plain string, so `"account_id": ""` (or whitespace) satisfied it and was stored.
An account-less row was reachable all along as an unintended, undocumented state. What this change
did was turn it into a supported, omission-based lifecycle state — and, in doing so, make the
mis-classified 503 the common case rather than a latent one.

`createConn` and `updateConn` also carry the force-system reversibility guard,
`rejectForcedSystemAccountWrite(c.Provider, c.AccountID, currentAccountID)`. It takes the PROVIDER
as a parameter rather than reading `c.AccountID` alone, and that is a correctness requirement
rather than tidiness:
`model.Connection.AccountID` is SHARED by every provider, and `CreateHubspot`/`UpdateHubspot` copy
HubSpot's Required `account_id` — a list/audience id — into the same field. A provider-blind guard
therefore rejected every HubSpot create and update with 400 while the flag was on, blocking CRM
connection setup entirely, over an id no ad-account discovery ever produced and that turning the
flag off could not strand. The guard asks `IsPaidAds()` rather than naming HubSpot, per `Kind()`'s
own guidance: a provider added later answers false and is left alone instead of inheriting a
paid-ads policy. See internal-dispatch's Reversibility section for what the guard protects.

**The third parameter is the row's CURRENT `account_id`, and the guard fires on a CHANGE rather
than on presence.** The distinction is the whole endpoint, not an edge of it. `account_id` is
`Required` on LinkedIn and Reddit (`design/connection.go`, generated as a
non-pointer `string`), and PUT is a full replace, so a caller editing only the label MUST resend
the id already stored — the schema will not decode a body without it. A presence check therefore
returned 400 for **every update those providers can express**. X left that group in LFXV2-3319 and
Microsoft in issue #181; both are now credentials-first alongside Google Ads and Meta, and the
change-based check is what keeps re-sending a stored id a no-op for those four too, so it is not
merely a concession to the Required ones. Google Ads, Meta, X and Microsoft, whose `account_id` is
optional, could satisfy a presence check only by omitting the field — which, PUT being a full
replace, CLEARS the column. So the presence check's single permitted way to rename any of those
four connections was to destroy the account selection a rollback depends on: the guard, obeyed,
caused the loss it exists to prevent.

Re-sending the stored value persists nothing, so allowing it cannot violate the invariant. What
the invariant forbids is a system-discovered id ARRIVING on a project row, and every route to that
is a change — newly set, or different from what is stored.

Two sub-decisions are load-bearing:

- **"Unchanged" compares against the STORED VALUE, not recorded provenance.** `model.Connection`
  has no provenance for the account selection and no column records which credential discovered
  it, so there is nothing else to compare against. The stored value answers the only question the
  guard asks: does this write move the row?
- **The comparison is exact past a trim — deliberately NOT `internal/dispatch`'s
  `matchesAccount`.** That helper is permissive by design in two ways this guard must not be: an
  empty creation id returns `true` (here, empty→non-empty is precisely the newly-set case), and it
  folds Meta's `act_` prefix, so `act_123` and `123` compare equal. Meta's `account_id` is pinned
  to canonical `act_<digits>` by `Pattern`, so accepting the bare-digit form as "unchanged" would
  wave through a write that changes the column into a schema-invalid shape.

`createConn` passes `""`, and that is the accurate answer rather than a placeholder: create has no
prior row by construction, so every non-empty id on a create is newly set and stays refused. The
consequence is deliberate — while the flag is on the two `Required("account_id")` providers
(LinkedIn, Reddit) cannot be CONNECTED at all. X and Microsoft are no longer among them: since
LFXV2-3319 and issue #181 respectively their `account_id` is optional, so an account-less X or
Microsoft connection CAN be created under the flag, the guard being satisfied because `""` is not a newly-set id. That is the invariant working, not a second instance of the update
defect: the id would be landing fresh on a project row, which is exactly the write that outlives
the flag.

**`ProviderConfig` is assembled BY HAND in each provider's create and update, and that hand
assembly is where a field goes quietly missing.** The generated contracts, the `Pattern`
validation, `model.Provider.ConfigKeys()` and the repository's column loop are all generic — a
new provider-config key reaches storage the moment it joins `ConfigKeys()`, and the repository
writes whatever the map holds. What is NOT generic is the map literal in
`Create<Platform>Ads`/`Update<Platform>Ads` and the read-back in `build<Platform>Result`. X's
`as_user_id` (migration `000034`) shipped with every generic half in place and none of the three
hand-written ones: a POST carrying it validated against the Pattern, answered 200, and stored
NULL. GET never returned it, and `authorizedTwitterAsUserID` read `""` for every API-created
connection — which is its "this connection declares no identity" branch, the pre-feature
behaviour. The control was inert for every project connection while looking, from outside,
exactly like one that worked.

That failure mode is specific to an AUTHORIZATION field and worth naming as such. A dropped
routing value fails loudly on first use, because something downstream needs it; a dropped
authorization value fails silently and OPEN, because the code that reads it is written to treat
absence as "no restriction configured". The same shape applies to the update direction: PUT is a
full replace on these endpoints, and an omitted `as_user_id` used to CLEAR the declared identity
and widen what dispatch would accept. Since issue #300 that omission is refused with 400 while an
identity is stored (see "Omitting a stored config field is refused" below), and clearing takes an
explicit `""`; `TestUpdateTwitterAds_OmittedAsUserIDIsRefused` pins it. The round-trip test asserts the STORED row, not the returned
result: a handler that echoed the payload back without persisting it passes any result-only
assertion, and the stored row is what dispatch resolves.

`updateConn` reads the current row between `parseIfMatch` and `repo.Update`. Both boundaries are
chosen: AFTER the precondition parse, so a caller who omitted `If-Match` still gets 428 without
paying for a read; BEFORE the write, because a rejected update must not reach the database. A read
FAILURE is returned as-is rather than defaulting the current value to `""` — that default would be
the reverse of fail-closed, making every resubmission look newly set and reporting a transient
database fault as a 400 about the caller's body. Once the row is read, a version that differs from
`If-Match` is answered 412 before the guard runs (issue #300), so a stale ETag never earns a 400.

The read is gated on **`forcedSystemGuardApplies`** (or, since issue #300, on the payload omitting
a guarded config key), the guard's own scope predicate
(`IsPaidAds() && forcedSystemAdsAccount()`), extracted into a named function precisely so the gate
and the guard cannot be one expression written twice. The gate matters because the flag is
default-off: without it every connection update on every deployment would pay a round-trip for a
policy that is not running, and a missing row would start surfacing through the new read rather
than through `repo.Update`'s error, moving the 404 ahead of the version check. Naming the
predicate matters because the duplicated form is behaviour-preserving when it drifts — one copy
losing `IsPaidAds()` only buys a useless read on HubSpot updates, which no outcome-based test can
see — so the drift would have been invisible rather than caught.

Note that `status=active` on such a connection is deliberate, not a gap in the lifecycle.
**`active` says the connection is ENABLED for credential-based operations — it does not say the
credentials were verified.** Nothing on the WRITE path verifies them: `createConn` serializes,
encrypts and persists exactly what was supplied, so an active row can hold OAuth material the
platform will reject. Verification happens only when a connection test is run — since
LFXV2-2665 all seven `Test<Platform>Ads` handlers do verify upstream (see "The other six
connection tests verify upstream too" below), but a row that has never been tested, or was
tested before its credential was revoked, is `active` all the same. What `active`
buys is reachability — `validateGoogleAdsCredentials` refuses a non-active connection, so a
distinct "pending" status would make discovery unreachable for exactly the connections that need
it, and the bootstrap would dead-end at step two. Readiness to run a campaign is a separate,
derived fact — `account_id` being non-empty — and the operations that need it report its absence
with this reason rather than inventing a second status to carry the same bit.

**Only the two campaign handlers MAP this sentinel to a status, and both answer 409.** They are
not its only consumers — the asynchronous pre-create dispatch path reads it too (see the
job-result paragraph above), but it runs after the 202 and so records the reason in its log
rather than in any response. What follows is about the two that do answer a caller. The campaign
status toggle and the per-campaign metrics read each match `ErrAccountNotSelected` *before* the general
`ErrConnectionNotUsable` arm — it is always wrapped alongside that sentinel, so a broad match
would swallow it and return the ambiguous "no account selected, or the credentials need
attention" message for a connection whose credentials are fine. The CAMPAIGN is the resource
there, and an unfinished connection is a precondition conflict — the same classification those
handlers already give `ErrCampaignNotProvisioned`. Non-retryable is the property a client acts
on, and the one the original code got wrong: before this sentinel existed the empty-id guard
returned a bare error, which fell through to each handler's `default:` arm and answered
**503 "the platform did not respond"** — for a platform never contacted, with a remedy (wait)
that can never work, since only a human choosing an account changes the state.

**Account discovery does not map it at all.** Discovery calls `validateGoogleAdsCredentials`,
not `validateGoogleAdsConnection`, so the account-id check never runs: accepting an account-less
connection is exactly what makes the bootstrap work, since discovery is how the operator finds
the account to select. Discovery's 400 is reserved for its *other* unusable states (inactive,
credential blob absent/incomplete/malformed, provider config invalid).

The distinction here is carried in the response **message**, not a field, and that is now a
choice rather than a limitation. `ConflictError` (`design/connection.go`) carries an OPTIONAL
`reason` slug alongside `code` and `message`; being optional is what let it be added without
touching the eighteen other sites that construct the shared type. The audience build populates
it — three 409s with three opposite remedies — and these connection-usability 409s do not,
because their remedy is the same one in every case (fix the connection, the message says how)
and a slug per unusable state would be a taxonomy with no client reading it. The reason token
reaches operators here through the log. A client must treat an absent `reason` as "unspecified
conflict"; see `mapAudienceErr` in `internal/service/audience.go` for the populated case.

**The message names no accounts endpoint**, and that constraint is load-bearing rather than
stylistic. FIVE providers now have one — Google Ads, Meta, LinkedIn, Microsoft and X/Twitter Ads
(`design/connection.go`) — but Reddit still does not, and it tags this defect too, so it reaches
the same arm. A message pointing them at `.../accounts` would prescribe a route
that 404s, which reads as a service bug rather than a value the caller has to supply. "Save an ad
account id on the connection" is true of every provider, which is why the shared message says
that and nothing more. `assertNoAccountsEndpointPromised` pins it.

Note the earlier wording claimed Microsoft's `/accounts` would 404. That was true before
LFXV2-3064 and false after it; the same then happened to X, true before LFXV2-3319 and false
after. The constraint survives on Reddit ALONE, and stating it in terms of a provider that has
since gained the route is how a correct rule ends up cited as evidence for a wrong fact. Because
the rule now rests on a single provider, state it as "not every provider has one" rather than by
naming the members.

Two DIFFERENT guards protect the empty-vs-nil distinction, and they fail in opposite directions —
document them separately so a future change preserves each for its own reason:

1. **A nil from an `AccountLister`** is a contract violation, and `ReadAccounts` maps it to 503.
   A credential that legitimately reaches zero accounts must return an EMPTY list, so a nil from
   a dispatcher means the dispatcher did not answer, not that the answer was "none".
2. **A nil introduced LATER, by the service layer's own conversion loop**, never reaches that
   guard — it is created after it. Nothing rejects it, so it serializes as a successful `null`
   response body: clients were promised a list and get a null instead.

Hence the rule that covers both: every layer builds its slice with `make(..., 0, n)`. Guard 1
turns a missing answer into 503; guard 2 does not exist, which is exactly why the construction
convention has to hold on the service side rather than being checked there.

Both cold-start guards on this handler return 503 but mean different things:
`resolveBackendWithOrch` checks the repo first ("connection storage is unavailable") and the
orchestrator second. A test that leaves BOTH unset only ever exercises the first.

The orchestrator message names the OPERATION the caller attempted — `"<operation> service is
unavailable"` — rather than a fixed string. It was hard-coded to "account discovery" while that
was the only caller, and the HubSpot email search (LFXV2-3197) inherited it: a search hitting the
pre-wiring window was told about an operation it never performed. A 503 is read by someone
deciding whether to retry, so naming the wrong one sends them to the wrong subsystem. Callers pass
`accountDiscovery.label()`, the same value `classifyDiscoveryError` uses one layer up, so the two
messages a single request can produce always agree.

## LinkedIn org/account pairing verification (LFXV2-2665)

`TestLinkedinAds` verifies something no other handler does. All seven handlers now go beyond the
shared `testConn` baseline (connection exists, has credentials — `testConn` itself still verifies
nothing upstream); the other six do it through `ConnectionProber`, described in "The other six
connection tests verify upstream too" below. LinkedIn's check predates that path and is strictly
stronger — it verifies the org/account PAIRING, not merely that the credential reaches the
account — so it was left where it is rather than re-pointed at a weaker check, and it does not
call `ProbeConnection` at all. It calls `testConn` first and short-circuits on failure or `!result.OK`; only when
the baseline passes does it call `Orchestrator.VerifyAccountOrg`, which cross-checks the
connection's stored `org_id` against LinkedIn's own record of which organization sponsors the
stored `account_id` (`linkedin.Client.VerifyAccountOrgReference`, via
`LinkedInDispatcher.VerifyAccountOrg` — see `internal-platform-linkedin.md`'s "Org/account
reference verification" section for the client-level mechanics). This is the one piece of "org
id bootstrap" the service can verify today: `CreateLinkedinAds`/`UpdateLinkedinAds` persist a
caller-supplied `org_id` with no upstream check at write time, so a mistyped org id is otherwise
undetectable until it breaks a campaign create.

The outcome is not two-way. `TestLinkedinAds` sorts a verification error four ways, and mixing
them up gives an operator the wrong retry semantics — the failure mode this whole path exists to
prevent:

| Outcome | Examples | Result |
| --- | --- | --- |
| Confirmed verdict | a reference naming a different org, an account absent from a complete walk, a malformed or absent stored id, a `403` | `OK: false`, the message echoed |
| Credential / connection-state failure | expired or unrefreshable credentials, an unusable stored blob | `OK: false`, fixed remedy text |
| Inconclusive | dial, transport, `429`, `5xx`, a completeness guard, a retryable token exchange | **`OK: false`** with a fixed advisory naming the unreachability, never the pairing |
| Service defect | a non-429/non-403 `4xx` on the walk, an unwired verifier, a permanently failing token exchange | typed **500** with a `reason` token |

A 503 is separate again, reserved for `resolveBackendWithOrch` reporting the repo or orchestrator
itself unavailable — checked before the verification call is attempted — and for a failure to READ
the connection row (`domain.ErrConnectionLoadFailed`), which is retryable and proves nothing about
the connection's contents.

The inconclusive row is the one that most needs stating plainly, because it is the row that moved.
A failure of the `ListAdAccounts` enumeration walk ITSELF reaches this package as
`domain.ErrOrgVerificationInconclusive`, and `TestLinkedinAds` checks for that sentinel with
`errors.Is` FIRST, before folding anything into the echoing `OK: false` arm. It answers `OK: false`
too — `ok` is declared as a CONJUNCTION, the credential authenticated AND the configured account
passed that provider's own check, and an incomplete walk establishes neither half of it; this arm
is where the older credential-only justification was plainly false, because saying `ok` is false
"because the credential did not authenticate" asserts a verdict this path never obtained. The
correction is NOT the opposite assertion: the baseline gating entry here is local — `testConn`
reads the row and checks it carries a credential, and never touches a dispatcher — so it proves
nothing about what LinkedIn did, and the inconclusive class includes pre-send connection failures,
where LinkedIn received nothing to evaluate at all. Neither half is established, so the message
claims neither — it names the
unreachability and says nothing about the stored pairing, so no operator is told a pairing is wrong on the strength of a walk that
never compared it. The corollary is the standing hazard here: anything wrongly folded into that
sentinel is reported as somebody else's outage to wait out, and the remedy the operator does own is
never named — which is why each of the other three rows exists as its own outcome rather than a
fallthrough.

**That sentinel is a DOMAIN one, not the platform client's**, and the difference is the whole
safety story. `internal/platform/linkedin` returns its own `ErrOrgVerificationInconclusive`
wrapping a chain that can render the full discovery request URL, pagination cursor included;
`internal/dispatch`'s `VerifyAccountOrg` converts it at the boundary — the only layer that knows
both this package's contract and that client's types — attaching only the fixed, classified
string `linkedin.SafeInconclusiveDetail` produces and DROPPING the chain. That string is logged
under the key **`detail`, deliberately not `reason`**: `reason` carries the fixed, greppable token
vocabulary `unusableConnectionReason` owns, and putting a prose sentence there would break every
alert that matches on it while making the field mean two different things in two log lines. An
error carrying the
domain sentinel is therefore safe to render into a log line verbatim, which is a property of the
sentinel rather than a redaction rule every future caller has to remember. Consequently no file in package `service` — test files included, since they share the package's
import graph and an invariant a grep cannot confirm is not an invariant — imports
`internal/platform/linkedin`. That is the same layering `internal/domain/errors.go` states for
`ErrKeyUnavailable` and `ErrConnectionNotUsable`: the service layer classifies without importing
the package that produced the failure.

FOUR arms sit between the inconclusive one and the confirmed-verdict one, and every one of them
exists because echoing an error's own text into the caller's message is safe only for a verdict
whose text this service wrote. Two of them answer 500 and predate this sentinel work:
`domain.ErrCredentialDecryptionFailed`, whose chain can carry ciphertext, and
`domain.ErrServiceDefect`, which is a defect in this service rather than a verdict on the
connection. The other two are:

- **`domain.ErrConnectionLoadFailed`** — the stored connection row could not be READ. That is a
  datastore failure, NOT a verdict on the connection, and it is the one outcome here that
  retrying can fix, so it is a **503** (`ConnServiceUnavailableError`) rather than a failed test.
  The cause is logged without its chain, which can carry a query string.
- **`domain.ErrConnectionNotUsable`** — the row was read but cannot be used as configured
  (inactive, or an incomplete or undecodable credential blob). That IS a failed test
  (`OK: false`), but with a FIXED remedy message that quotes no part of the underlying error,
  because one of those conditions is detected by decoding the decrypted credential blob.

The echo itself is an **allowlist**, matched on `domain.ErrOrgVerificationFailed` — the tag
`internal/dispatch` attaches to every confirmed verdict (a reference naming a different
organization, an account absent from a complete walk, a malformed or absent stored account or
org id, and a `403` refusal). **A `403` is the only 4xx status in that list.** The other non-`429`
4xx refusals — `400`, `404` and the rest — are NOT verdicts: the discovery walk embeds neither the
stored account id nor the configured org id, so a refusal of that request says nothing about the
pairing, and it leaves through the `domain.ErrServiceDefect` arm above carrying
`domain.ErrAccountDiscoveryRejected` instead. A `403` differs because LinkedIn evaluated THIS
token and refused it on the merits. Those are the only errors whose own message reaches the
caller, and it has to: "verification failed" without saying WHICH of those happened leaves an
operator nothing to repair. The `default` arm below it fails the test with FIXED text and logs
the detail with `slog.ErrorContext` instead. That inversion is the point — the echo previously
lived in `default`, so each of the three classes above inherited it by simply not matching an
arm, and each was found only after it had already reached a response. An unrecognised class is
now silent by construction rather than by review, which also retires the self-contradicting
message a repo `ErrNotFound` from a connection deleted mid-test used to produce.

`VerifyAccountOrg`'s `nil` folds a genuinely CONFIRMED match together with exactly one
inconclusive outcome — LinkedIn having no comparable reference on the account (empty, or
person-scoped) — see `VerifyAccountOrgReference`'s own doc comment. Neither a MISSING nor a
MALFORMED stored account id or org id is among them: both are refused by shape guards inside
`VerifyAccountOrgReference` before the walk starts, and fail the test with `OK: false`. The
empty string is deliberately one of those guards rather than an early `nil` — a stored pairing
that is half-absent is not a pairing — and folding it in is what keeps `nil` at exactly two
meanings. A non-numeric value is a confirmed defect for the same reason `resolveOrgID` refuses
it: the connection cannot dispatch at all, whatever the enumeration would have said. The success message still says only "no
mismatch found", not "verified": that phrasing is the one that stays true of every `nil`,
including the one inconclusive case, where "verified" would claim a confidence the call never
actually establishes.

`OrgReferenceVerifier` (`orchestrator.go`) is the optional-capability outlier among this
package's dispatcher-discovered interfaces. `StatusToggler`, `MetricsReader`, `AccountLister`
and `CampaignAdopter` all treat a dispatcher NOT implementing them as an error the caller
explicitly asked for and didn't get (`ErrToggleUnsupported`, `ErrMetricsUnsupported`,
`ErrAccountsUnsupported`, …). `Orchestrator.VerifyAccountOrg` instead returns `nil` — silently —
for an unregistered platform OR a dispatcher that isn't an `OrgReferenceVerifier`, because it is
meant to be reachable from every platform's connection-test path, and only LinkedIn's `reference`
field gives this service anything to check; the other 5 platforms have no equivalent upstream
signal, and that must read as "nothing to report" rather than a degraded result the caller has
to special-case.

That silence is scoped by `orgVerificationRequired`, a map naming the platforms whose dispatcher
MUST implement the interface — LinkedIn, and only LinkedIn. Membership is a claim about the
PLATFORM, not about this service's wiring: LinkedIn EXPOSES the `reference` field, so there is a
check to run and a build that cannot run it is mis-wired rather than merely unequipped. It does
not claim every account populates that field — `reference` is optional per account, and one that
omits it produces the single inconclusive `nil` described above. Being unable to run the check is
a different failure from running it and finding nothing to compare. For a required platform, a
missing dispatcher or one lacking the interface returns `domain.ErrServiceDefect` wrapped
alongside `domain.ErrOrgVerificationUnwired`, which `TestLinkedinAds` already maps to a typed 500
and `unusableConnectionReason` logs as `org_verification_unwired`. The reason sentinel is not
decoration: `ErrServiceDefect` alone picks the status but leaves the log line `unclassified`,
and these two arms are precisely the ones an on-call reader has to tell apart from a genuine
platform refusal. Without that scoping the outlier swallowed its own
failure mode: `testConn` (`connection_handler.go`) reads only the stored row and never touches a
dispatcher, and `resolveBackendWithOrch` checks only that the orchestrator pointer is non-nil, so
a LinkedIn dispatcher missing from the registry would have passed the baseline, skipped the
cross-check silently, and answered `OK: true` — the same "broken connection reported healthy"
outcome the verification exists to prevent, and one invisible in the response.

## The other six connection tests verify upstream too (LFXV2-2665)

Until this change, `TestGoogleAds`, `TestMetaAds`, `TestRedditAds`, `TestTwitterAds`,
`TestMicrosoftAds` and `TestHubspot` returned the `testConn` baseline unchanged — `OK: true` the
moment a credential blob existed in the row. Not that it decrypts, not that it authenticates, not
that it reaches the configured account. A refresh token revoked months earlier tested clean and
failed at campaign creation, which is the one thing a connection test exists to prevent.

All six now call `Orchestrator.ProbeConnection` through one shared helper,
`testConnUpstream(ctx, projectID, d accountDiscovery)` (`connection.go`), modelled on the
LinkedIn switch above and classifying the same way:

| Probe error | Response |
| --- | --- |
| `nil` | `OK: true`, "verified against the platform" |
| `ErrConnectionProbeInconclusive` | `OK: false` with an advisory naming the unreachability and never the credential; the verification CONJUNCTION was not established, which is what the field reports — never that the credential failed to authenticate, since on a two-leg probe it may already have |
| `ErrConnectionProbeFailed` | `OK: false`, message ECHOED — the only echoable class |
| `ErrCredentialDecryptionFailed` | typed **500**, no error text (the chain can quote ciphertext and key material) |
| `ErrServiceDefect` | typed **500**, `reason=` logged; the operator owns nothing here to repair |
| `ErrConnectionLoadFailed` | **503** — the one outcome retrying can fix |
| `ErrConnectionNotUsable` | `OK: false` with a FIXED per-provider remedy, quoting no part of the error |
| `ErrNotFound` | **404** — the row was deleted between the baseline read and the prober's own |
| anything else | `OK: false` with fixed text, detail to the log |

**The `ErrNotFound` row is about a window, not about a platform.** This endpoint reads the
connection TWICE — the `testConn` baseline, then the prober's own `resolveOwned` — and a delete
landing between them makes the second read answer `domain.ErrNotFound`. Left in the default arm
that became a 200 saying "connection found, but ... verification could not be completed", whose
first clause is the half that stopped being true: the caller is told a connection it no longer
has is merely untested. The baseline read already maps this sentinel to 404, so the arm exists to
keep the two reads answering alike. Reading it as the CONNECTION's absence rather than some
platform-side 404 is safe because every prober resolves through `creds.resolveOwned`, which never
consults the LF system scope — so on this path the sentinel can only mean the project's own row
is gone.

**`TestLinkedinAds` carries the same arm, because it makes the same two reads.** LinkedIn is the
one test endpoint that does not route through `testConnUpstream`: its second read happens behind
`Orchestrator.VerifyAccountOrg`. Adding the arm to `testConnUpstream` alone left that endpoint
answering 200 for the identical race, and two endpoints answering the same question about the same
row must not diverge on it. `TestTestLinkedinAds_DeletedMidTestIs404` pins the LinkedIn half
beside `TestTestConnUpstream_DeletedMidTestIs404`.

**The inconclusive row answers `OK: false`, and it did not always.** The field is declared as a
CONJUNCTION — the credential authenticated AND the configured account passed the provider's own
check — and a probe that was rate-limited, met a `5xx`, or never reached the platform at all did
not establish that as a whole, so `true` was a claim the service had not earned.

The conjunction is the load-bearing word, and getting it wrong in the JUSTIFICATION was a
round-9 finding even though the verdict was right. Saying `ok` is false "because the credential
did not authenticate" is untrue on the paths that reach this arm most often: `googleads`,
`microsoft` and `reddit` probe on two legs, a token refresh and then an account read, and a
refresh that SUCCEEDED before the account read timed out means the provider accepted the
credential outright. `OK: false` still holds — the conjunction was not established — but the
message may claim only that the check is INCOMPLETE, never that the credential was left
untouched. The `TestLinkedinAds` arm is where the old wording was most plainly false: reaching it
requires only the LOCAL baseline to have passed — the row exists and carries a credential — which
is not LinkedIn having accepted
the credential and only the org cross-check failed to finish. Both messages now assert the
narrower fact, and `connection_test.go` and `connection_probe_test.go` each carry an INVERSE
guard asserting the overclaim has not come back. Reporting it as `true` with an advisory also depended on the caller reading
`message` — and a caller that branches on `ok` alone (a badge, a gate on "can this connection run a
campaign") got "fine" for a connection nothing had verified. The two sentinels moved TOGETHER,
`domain.ErrConnectionProbeInconclusive` here and `domain.ErrOrgVerificationInconclusive` in
`TestLinkedinAds`, so that `ok` cannot mean one thing on LinkedIn and another on the other six.
What keeps this honest rather than merely strict is the MESSAGE: an inconclusive outcome says the
platform could not be reached and says nothing about the stored credential or pairing, while a
confirmed rejection names the credential or the field. Both are `OK: false`; they are never
confused for one another, and only the rejection class echoes the underlying text.

The `ErrServiceDefect` row's `reason=` is the WHOLE diagnostic for that outcome — the response
is fixed text carrying no detail — so `unusableConnectionReason` grew an arm for each probe
sentinel that travels alongside it: `probe_request_rejected` for
`domain.ErrConnectionProbeRequestRejected` (the platform refused a request this service built)
and `probe_unwired` for `domain.ErrConnectionProbeUnwired` (a registered dispatcher that cannot
be asked). Without them both defects logged `reason=unclassified`, which in that vocabulary
means "no sentinel was attached" — and there were two.

The echo is an ALLOWLIST, not a default. Every class that reaches this switch without an arm of
its own used to inherit the echo simply by not matching one, so a class added later must opt in
rather than leak by omission. The `ErrConnectionNotUsable` arm matters for the same reason: one
of its conditions is found by decoding the DECRYPTED credential blob, and `encoding/json` quotes
its input — echoing there would put credential-derived bytes into an HTTP body for exactly the
connection whose credentials are malformed.

With no credential stored the platform is never contacted and the message names the absent
credential: "authorize this connection" and "re-authorize this connection" are different
remedies, and collapsing them sends an operator to the wrong place.

Because all seven endpoints now verify upstream, `testConn`'s own message became a false claim on
every path. It was made neutral ("upstream verification has not been run on this result") rather
than removed, since deleting it would make a nil `Message` the signal; every caller replaces it.

Two new `accountDiscovery` descriptors were added rather than reusing existing ones:
`redditAdsConnectionDiscovery` and `hubspotConnectionDiscovery`. Both name providers that already
had a descriptor — `redditAdsAccountDiscovery` (`operation: "account monitor"`,
`connection_monitor.go`) and `hubspotEmailDiscovery` (`operation: "email search"`) — and reusing
either would have given the connection test log lines and messages labelled with a surface the
caller never touched. The per-surface convention is the one `connection_monitor.go` already
establishes.

A failed READ of the connection row is a **503**, not a 500, and `testConn` now answers it
directly instead of routing through `mapErr` — whose default arm is `InternalServerError`. The
rule is `docs/api-catalog.md`'s own `/test` row: nothing was learned, and it is the one outcome
on this endpoint that retrying can fix, so a permanent-looking 500 both misdescribed it and paged
whoever owns the code rather than telling the caller to try again. `domain.ErrNotFound` keeps its
404: that read SUCCEEDED and returned the absence, which is an answer about the connection rather
than a failure to look. Nothing is sent upstream on the strength of a row nobody could read —
`TestTestConn_UnreadableRowIs503NotAn500` asserts the prober was not called at all, and its
sibling pins the 404.

`ConnectionProber` is declared here as a **required** capability, in contrast to
`OrgReferenceVerifier` directly above it: there is deliberately no per-platform table saying which
platforms support it, because every platform can be asked whether its credential still works. A
missing dispatcher, or a registered dispatcher that does not implement the interface, is
`ErrServiceDefect` + `ErrConnectionProbeUnwired` — never nil, which would answer `OK: true` having
verified nothing.

**Required means required of this call path, not of all seven providers.** LinkedIn's dispatcher
does not implement `ConnectionProber` and lacks nothing: `TestLinkedinAds` never reaches
`Orchestrator.ProbeConnection`, verifying through `OrgReferenceVerifier`/`VerifyAccountOrg`
instead, which asks the probe's question and adds the org cross-check to it. So the interface has
exactly six implementations, and `internal/dispatch/probe_owned_resolver_test.go` pins that roster
including LinkedIn's absence. Reading the interface doc alone and "repairing" LinkedIn with a
`ProbeConnection` method would give the one endpoint that already has the stronger check a second,
weaker verification path to drift against — which is why both the doc and the test say so.

## Create pre-check: refusing what can never succeed, before the job exists

`CreateCampaigns` (the synchronous half of `POST .../campaigns`) calls `Orchestrator.PreflightCreate`
after it has validated the platforms and before `Orchestrator.Start`. `CreateCampaigns` is the only
caller of `Start`, which is why the check sits at this seam. Dispatch runs after the `202`, and the
orchestrator reports every dispatcher failure as the single fixed job error `platform campaign
creation failed`, deliberately, since the upstream text can name connections and account ids. A
curated message must therefore NOT be put in the job result. A request shape that is knowably
unsatisfiable is only actionable where a typed 4xx can still reach the caller.

`CreatePreflighter` is an OPTIONAL dispatcher capability, discovered by type assertion like the
others (`StatusToggler`, `MetricsReader`, `AccountLister`, and so on). Only the HubSpot dispatcher
implements it today; see "A/B test pre-check" in [internal/dispatch](internal-dispatch.md) for what
it asks. A platform with no registered dispatcher, or whose dispatcher has no pre-check, is skipped
silently: `Start` reports an unregistered platform itself, and "no pre-check" is the normal case for
every ad platform.

- **A refusal is a sentinel and nothing else.** The orchestrator returns an error only when a
  dispatcher's error satisfies `errors.Is(err, ErrABTestUnsupportedSendType)` (an alias of
  `domain.ErrABTestUnsupportedSendType`).
- **"Nothing to check" is a second sentinel, and it is not recorded.** A dispatcher that looked at
  the request and had nothing to check, so made no platform call, returns
  `ErrPreflightNotApplicable` (an alias of `domain.ErrPreflightNotApplicable`). The orchestrator
  skips it silently: no error, no WARN, and no `recordUpstream`. HubSpot returns it for every
  create that does not ask for an A/B test; recording those would put a near-zero "ok" sample on
  the `preflight_create` histogram for each one and bury the latency and error rate of the lookups
  that really reach HubSpot. `nil` means a check was made and passed, and
  THAT is recorded.
- **Everything else fails open**, enforced by the orchestrator rather than trusted to each
  dispatcher: the platform unreachable, an unreadable credential, a deadline, a response that did not
  say. It is logged at WARN ("create pre-check could not be completed; continuing without it") and
  the create proceeds exactly as it did before the check existed. A pre-check that could block a
  create on its own malfunction would turn an improvement to an error message into an availability
  dependency on every create, for a condition that dispatch already tolerates.
- **Bounded.** Each platform's call runs under `preflightCallTimeout` (10 seconds), because it sits
  on the HTTP request goroutine. Timing out is a fail-open outcome, not a failure.
- **Instrumented as an upstream read.** A call that was made is recorded under the operation
  `preflight_create` via `recordUpstream` (one that was skipped as not applicable is not), and a
  REFUSAL is recorded as a SUCCESSFUL call: the
  platform answered and the answer was acted on. Counting it as an error would put a caller who
  chose an unsupported template on the same upstream-failure rate an operator alerts on for the
  platform being down. `TestUpstreamCallsAreInstrumented` enforces that every operation passed to
  `recordUpstream` has a table case, so this op has one, plus a method on its
  `upstreamCapableDispatcher`.

The refusal reaches the caller through `mapBriefErr` as a `409` `ConflictError` with
`reason="ab_test_unsupported_send_type"`. The message is fixed static text ("A/B testing is not
available for emails sent based on recipients' time zones; choose a source email that is not set to
send by time zone, or turn the A/B test off") and never embeds an id or anything HubSpot returned.
Clients should key on the reason slug, not the prose. The `mapBriefErr` case sits before the plain
`ErrConflict` arm because the sentinel is its own error, not a wrapped `ErrConflict`. A refused
request creates no job row and dispatches nothing.


`BriefCreatePreflighter` is a second OPTIONAL capability for the checks that need the BRIEF as well
as the config (#563 gap 12). `CreateCampaigns` calls `Orchestrator.PreflightCreateBrief` right after
`PreflightCreate`, with the brief it loaded. It is a pure, local check: it makes no platform call,
so nothing is recorded under `recordUpstream` and no timeout applies. It refuses only on
`ErrCreateConfigInvalid` (the synchronous 400 `mapBriefErr` already maps); `nil` and
`ErrPreflightNotApplicable` pass, and any other error is logged at WARN ("brief create pre-check
could not be completed; continuing without it") and ignored. The Microsoft dispatcher implements it
(`PreflightCreateBrief`) to check each `microsoftConfig.adGroups` entry's display URL, the brief's
registration domain plus that group's `path1`/`path2`, against Microsoft's limit
(`microsoft.ValidateAdGroupDisplayURLs`); `TestOrchestrator_PreflightCreateBrief_RefusesOnlyConfigInvalid`
pins the fail-open rules.

## HubSpot email search (LFXV2-3197)

`ListHubspotEmails` serves `GET /projects/{project_id}/connection-hubspot/emails`, returning the
marketing emails reachable through the stored HubSpot connection so a caller can pick the one an
email campaign will CLONE.

It is a TEMPLATE picker, not account discovery, and is deliberately not modelled as one: a HubSpot
connection is already scoped to the portal its private-app token authenticates against, so there
is no account to choose. What has no default is `hubspotConfig.SourceEmailID`, which campaign
create requires — without this endpoint the email channel cannot be driven from the UI at all.

**`match` -- the brand-and-event scope (2026-11-25).** With one or more `match` phrases the handler
runs `Orchestrator.SearchEmailsAnyPhrase` instead of `SearchEmails`: an email is returned when ANY
phrase appears in its name or subject as whole words, in one walk (see the `EmailPhraseSearcher`
capability). `match` with a non-blank `q` is a 400, as is a phrase set that normalises to nothing
(`hubspot.NormalizeSearchPhrases`), which would otherwise run as the unfiltered listing. Both
searches now share `emailSearchCallTimeout` (40s) rather than `accountsCallTimeout` (20s): a full
filtered walk is 20 sequential pages and measured 15-16s on the LF portal, so the shared 20s
ceiling failed real searches whenever HubSpot was slow. The BFF gives this route a 45s budget so
the service answers first.

The STATUS MAPPING is shared with discovery. `classifyDiscoveryError` was lifted out of
`listAccounts` unchanged and both callers pass it a descriptor, so 400/404/500/503 cannot drift
between the two; only the operation noun differs. One arm is not shared: a dispatcher with no
`EmailSearcher` yields `ErrEmailSearchUnsupported`, a separate sentinel from
`ErrAccountsUnsupported` because the capabilities are independent — HubSpot searches emails and
has no ad accounts, while the ad platforms that implement `AccountLister` are the reverse
(Google Ads, Meta, LinkedIn and Microsoft as of LFXV2-3064, plus X as of LFXV2-3319; Reddit
implements neither, having no `ListAdAccounts` in its client). Folding them into one sentinel would
make "this platform cannot do X" ambiguous about which X.

An omitted `q` lists rather than fails, because the first screen of a picker nobody has typed into
is the useful default. That screen is BOUNDED — see `internal-platform-hubspot.md` for the cap and
why a filtered search is deliberately not bounded — and the bound is part of the published
contract, since the endpoint has no pagination fields and a caller otherwise cannot tell a
complete portal listing from a capped one.

Draft emails are RETURNED with their `state`, for the same reason Meta returns disabled accounts:
hiding the row the user is looking for answers "your portal has no such email" about an email
sitting right there. Archived rows are a different case and are simply absent — HubSpot models
archival as a separate flag rather than a lifecycle state, so no `state` value can describe them.

## Campaign settings readback

`BriefService.GetCampaignSettings` (backing `GET .../campaigns/{id}/settings`) reads the
campaign's CURRENT configuration from the ad platform and reports where it diverges from what
the campaign row recorded. Like the metrics read it is pure — nothing is persisted, so there is
no `If-Match`/version — and like it, `Orchestrator.ReadCampaignSettings` type-asserts the
platform's dispatcher for an optional capability at call time, so a platform with no readback
wired returns `ErrSettingsReadbackUnsupported` (400) without contacting anything. Google Ads,
Microsoft Advertising, Meta, Reddit and X are wired (the last four by LFXV2-2665); LinkedIn and
HubSpot still answer 400. `TestOrchestrator_ReadCampaignSettings_MicrosoftMetaRedditXAreWired`
(internal/dispatch) drives the real orchestrator with the four real dispatchers.
`ErrCampaignUpstreamIdentityMismatch` has its own 409 arm, ahead of the account-mismatch arm,
with a fixed "re-dispatch the campaign" message: it is raised when the platform's answer
contradicts the recorded identity while the connection already IS the recorded account, where
"reconnect the original account" would be unactionable.

**It never writes back onto the row, and that is the point.** The row records what a dispatch
ASKED FOR; writing an observation into those columns would change their meaning from request to
observation and let one transient bad read destroy the only record of the request. There is
likewise no stored status and no polling: a status that goes stale is worse than none, so
divergence is answered on demand.

**The handler's error switch is ordered, and the ordering carries the meaning** — the same
discipline as `GetCampaignMetrics` and `ToggleCampaignStatus`, whose arms it mirrors. Three
places it deliberately differs from its siblings:

- `ErrPlatformCampaignAbsent` is a **404**, kept off the 503 default: the platform answered and
  holds no such campaign (deleted upstream, most likely), and 503 would invite retrying a read
  that will keep succeeding at reporting nothing.
- `ErrCampaignProvenanceUnknown` is a **409**, and this endpoint is STRICTER than the metrics
  read and the toggle, which wave an unstamped row through. `ReadSettings` fails closed BEFORE
  the platform call when the row records no creating customer. The reason is specific to what
  this endpoint returns: a stored platform campaign id is unique only WITHIN a customer, so
  querying it under an unverified account can, on an id collision, return ANOTHER account's
  campaign — and the response would then report a divergence between this campaign's recorded
  budget and a different campaign's actual one. A confidently wrong report about somebody
  else's account is precisely what a readback must not produce. It is returned joined with
  `ErrCampaignAccountMismatch` so existing mismatch callers keep matching while this handler's
  dedicated arm tells the two apart — the remedies differ (a mismatch has an original account
  to reconnect; unknown provenance has none, so the row must be re-dispatched).
- `ErrSystemConnectionNotUsable` and `ErrSystemConnectionMissing` sit ABOVE the plain
  `ErrNotFound` arm because `systemScoped` WRAPS rather than replaces: a broad match would win
  and tell the caller to repair "this project's connection", which they do not have.

Per-field verdicts come back as `match`, `diverged` or `unknown`. **Both `match` and `diverged`
require BOTH sides to have been read** — a side that could not be read is ABSENT from the
response, never zero-filled, and its verdict is `unknown`, because agreement asserted from an
observation nobody made is a fabricated match. `diverged_count` and `unknown_count` are reported
separately so "2 differ" is not read without "and 5 were not compared", and `unknown_count` is
NOT a read-failure count: the upstream-only fields plus the flight dates are permanently
`unknown` by construction, a constant floor a consumer cannot distinguish from a real failure.
The per-field `comparison` is what says which is which. `status` is reported upstream-only and
never compared — not for want of a column, since the campaign row has one, but because that
column holds this service's own lifecycle status (largely provisioning state) while Google's
`ENABLED`/`PAUSED`/`REMOVED` is delivery state. They are different axes, and comparing them
would flag a permanent, meaningless divergence on nearly every campaign.

Everything else defaults to 503, and that arm answers a MIXED population: pre-contact failures
(a refused dial, a timeout, a 5xx) alongside every response-validation refusal in the client —
more than one row for a unique id, an id filter Google did not honour, mutually exclusive budget
amounts, a period contradicting its amount, an unparseable budget. In the second class the
platform WAS reached and DID answer; the answer could not be trusted. The client message is
therefore deliberately generic — the settings could not be read — because naming connectivity
would send an operator to check a network and credentials that are all fine. The specific
refusal is preserved where it can be acted on: it reaches the LOG via `safeErrSummary`, not the
caller, who can act on neither. A retry is the right advice for both, since a contradictory
response can be transient as easily as a timeout.

## Campaign budget write (LFXV2-2665)

`BriefService.UpdateCampaignBudget` (backing `PATCH .../campaigns/{id}/budget`) changes how much
a campaign may spend ON THE AD PLATFORM, then persists the new amount. It is the
settings readback's mirror and the pair is deliberate: the readback makes a budget divergence
legible, and this is the only capability that can act on what it shows. Before it, an operator
who opened Monitor, saw a campaign pacing over budget and clicked through to Optimize had
exactly one action available — pause it.

**The platform call happens FIRST and the row is written only after it confirms**, exactly as
`ToggleCampaignStatus` works, so this service never reports a budget the platform never accepted.
**That invariant is ONE-WAY and the published description says so.** No refusal and no platform
failure can leave the row holding an amount the platform was never given; the converse is not
promised, because once the platform has confirmed, `ReplaceCampaign` can still fail. That case
answers **500** with the platform holding the new amount and the row the old one — it is logged
as a platform/DB divergence, the platform is authoritative, and re-applying the same amount
reconciles it. Claiming the symmetric guarantee in the API description would describe a
rollback this endpoint does not have.
**What is persisted is the REQUESTED amount, not a readback of the applied one** — the dispatcher
confirms acceptance and does not re-read, so the two can differ by less than the platform's
smallest settable unit (LinkedIn settles on two decimals, Meta on the account currency's minor
unit, Google on a micro, Microsoft on whatever its own validation of the account currency settles,
since that amount is sent unrounded). That is the same meaning the column already carries, and a sub-unit
drift is exactly what the settings readback exists to surface rather than to hide.
Writing those columns does NOT breach the readback's "never write an observation back" rule: the
budget columns record what a dispatch ASKED FOR, and a budget change is a new REQUEST, so the
column keeps meaning exactly what it already meant and the readback keeps comparing
live-against-requested rather than live-against-itself.

**Request validation is this layer's job, not the adapter's**, and it runs before anything is
loaded or claimed. The design's `Minimum`/`Maximum` bound the value for generated clients, but
Goa's range cannot express any of the three checks that actually matter — NaN, the infinities,
and strictly-greater-than-zero — and a direct caller reaches the method regardless. **NaN is
checked FIRST** because it fails every ordered comparison: both `budget <= 0` and
`budget > max` are false for NaN, so a later range check would pass it straight through to the
platform. **Zero is refused rather than forwarded**: it is not a budget but a request to stop
spending, which the status endpoint expresses — an ad platform would accept a zero amount as a
real instruction and stop delivery through an endpoint whose whole contract is "change how
much". `budget_type` is validated defensively against the two `model.BudgetType` values even
though the design's `Enum` restricts it, so a direct caller cannot push an unsupported pacing at
a platform.

**The state gate ALLOWS `created_degraded`**, unlike an activate. That status means the campaign
definitely exists upstream with unverified wiring, and it can be spending — so the campaign most
likely to need its budget cut would otherwise be the one this service could not cut. Nothing
here activates anything, and because only the budget is written (for one of several Meta ad sets, its amount in `Result` too), `status` is left
exactly as found and the reconciliation marker survives the change untouched.

**Ordering, and why each refusal sits where it does.** The `If-Match` version is checked against
the LOADED row before any state check, for the reason `ToggleCampaignStatus` spells out:
otherwise a stale ETag is validated against a row the client never saw and a state check reports
a 409 about that newer row for what is actually a 412. The platform-independent refusals — the
email channel (400: it stages a draft for a human to send, so there is no ad spend to set) and
an empty `platform_campaign_id` (409) — sit BEFORE the claim, because claiming takes the
campaign's advisory lock on a dedicated pooled connection and the lock is a TRY rather than a
wait, so a request that is going to be rejected anyway must never turn another writer's request
into a 409.

**The dispatcher error switch** maps `ErrBudgetWriteUnsupported` → 400 (no dispatcher, or one
that is not a `BudgetWriter`; no retry adds the capability), `ErrBudgetAmountRejected` → 400,
`ErrServiceDefect` → 500 and `ErrAccountNotSelected` → 409 **both ABOVE the general
`ErrConnectionNotUsable` arm** (each is always wrapped ALONGSIDE it by the credential resolvers,
so the general arm swallows either one that is missing — and then names a remedy belonging to
somebody who has nothing to repair: an operator told to fix credentials that are fine when the
defect is ours, or when the actual fix is selecting an ad account), `ErrBudgetShared` and
`ErrBudgetUnwritable` → 409, `ErrPlatformCampaignAbsent` → 404,
`ErrCampaignProvenanceUnknown` → 409 **above** the `ErrCampaignAccountMismatch` arm (a row that
names no account cannot be told to reconnect one; the remedy is a re-dispatch), the two system
connection sentinels and `ErrCredentialDecryptionFailed` → 500, `ErrConnectionNotUsable` → 409
above the unconfirmed check, and `ErrNotFound` → 404. The shared-budget and unwritable arms log
through `safeErrSummary` and return a generic message: each cause names upstream configuration,
which the caller can act on only in the ad platform.

**The SUCCESS path logs too, where the twin toggle's does not**, and the asymmetry is
deliberate: every other arm of this endpoint logs, so without it the one operation that actually
moved money was the only one leaving no trace beside the platform-call warnings. A status is
reconstructable from the campaign's current state; an amount's history is not. The line carries
the resource ids, the platform, the budget type and the amount — but **not the actor**, which is
already persisted on the row as `UpdatedBy`, the durable and queryable place for it, and which is
a different category of data from the resource ids these logs carry.

**The `ErrBudgetAmountRejected` arm is the one that returns a SPECIFIC message, and it is
specific by construction rather than by string-handling.** A platform's own floor — LinkedIn's
`$10` daily / `$100` lifetime, Meta's one minor unit, Microsoft's minimum in the account currency
(stated only by Microsoft's own definite refusal of the mutate, so the platform is still
unchanged) — has no equivalent at this layer, which
validates only what is true for every platform at once (finite, `> 0`, `<= 1e9`, `>= half a
micro`) and deliberately holds no per-platform floor. Without this arm such a refusal fell to the
default 503, inviting a retry of a request that can never succeed. The adapter therefore hands
up a client-safe sentence through a behavioural interface — `BudgetAmountReason() string`,
detected with `errors.As` exactly as `Unconfirmed() bool` already is — and only that sentence is
appended to the 400. **The rendered error chain is never interpolated into a client message**:
`safeErrSummary` strips non-graphic runes and bounds length, it does not redact, so returning a
wrapped chain would publish whatever an adapter or transport put in it.

**A positive amount that rounds to zero micros is refused 400 here too**, alongside NaN, Inf,
zero and the ceiling. Not every platform bills in micros — Google Ads does, LinkedIn settles on
whole cents, Meta on the account currency's minor unit — but one micro is the LOOSEST floor any
of them has, so it is the only floor the contract can state for every platform at once (the
design's `Minimum` says the same). Two different bounds are in play and they are not the same
number: the CONTRACT floor is 0.000001 (the design's `Minimum`, enforced by Goa's generated
decoder, so an HTTP caller below it never reaches this method), while this method's RUNTIME
cutoff is half a micro, because it compares the ROUNDED value — `math.Round(budget*1e6)` turns
[0.0000005, 0.000001) into one micro, which Google accepts. Only an amount that rounds to ZERO
micros reaches this refusal, and only a direct (non-HTTP) caller can send one below the contract
floor at all; its 400 wording is therefore seen by Go callers, not by the HTTP API, which answers
with Goa's validation error instead. LinkedIn and Meta already map their own (stricter) floors
to a 400 with the adapter's reason; Google does not. Its bounds ARE the service's own, so its
adapter would refuse such an amount with a bare error that the switch below can classify only as
503. That is an "unconfirmed upstream outcome" answer to a request that was never going to
succeed, inviting a retry that cannot. The check compares the
ROUNDED value rather than a literal floor so it stays in step with the adapter's own
`math.Round`, and it sits with the other validations, ahead of the load, the claim and the live
settings read: a doomed request must not take the write lock. This floor is also what the
design publishes as the attribute's `Minimum` — Goa's `Minimum` is inclusive, so declaring zero
there would advertise a value the service refuses unconditionally and leave a generated client
to discover the real bound from a 400.

**The UNCONFIRMED arm holds the claim lock for a bounded cooldown** rather than releasing it
inline, the same way the toggle does: an immediate release lets the next caller claim the SAME
still-unbumped version and write the platform again while this call's outcome is unknown. The
row is deliberately left untouched — it might already be right, or not — and the caller is told
to verify before retrying, even though re-applying the same amount CONVERGES (the client sends
the mutate as idempotent), because the amount this service reports and the amount the platform
holds may differ until they do.

The final persist runs on a cancel-detached context bounded by `persistResultTimeout`: the
platform change has already committed, so the row must catch up even if the client disconnected,
or the platform carries the new budget while the row still reports the old one with no
compensating rollback. The write is gated on the originally claimed version — the claim takes
the lock but does not bump — so `ReplaceCampaign` co-commits the index event as every campaign
write does.

## Campaign bid write (LFXV2-2665)

`BriefService.UpdateCampaignBid` (`brief_bid.go`, backing `PATCH .../campaigns/{id}/bid`) sets a
campaign's MANUAL max cost-per-click bid on its ad platform, then persists it. It is
`UpdateCampaignBudget`'s twin step for step — validation before load and claim (NaN first,
`> 0`, `<= maxCampaignBid` = 1,000,000, and the same half-a-micro rounding cutoff), `If-Match`
428/412 against the loaded row, `created_degraded` allowed, the email channel 400 and an empty
platform id 409 before the claim, platform FIRST then `ReplaceCampaign` on a cancel-detached
bounded context, and a success log — so the reasoning in the budget section above applies here
unchanged and is not repeated.

What differs:

- **Body**: `bid` (Float64, account currency, contract `Minimum` one micro / `Maximum` 1,000,000)
  and an OPTIONAL `bid_type` (enum `cpc`, NO Goa default — with `Default` plus `Enum` the
  generated CLI validated the empty value before defaulting and rejected `{"bid":2.5}` — so the
  service defaults it: omitted (nil) or empty → `cpc`). One unit exists today; it is named so an ad group bidding in another unit is
  refused rather than re-bid in a unit nobody asked for.
- **Persisted to `max_cpc_bid`** (migration `000039`, `model.Campaign.MaxCPCBid`), the bid
  lever's twin of `budget_amount`: a REQUEST the platform confirmed, never an observation. NULL
  means "never set through this endpoint", not "no bid" — a create-time bid lives in
  `config_snapshot` under each platform's own key, which this layer deliberately does not patch.
- **Sentinels**: `ErrBidUnsupported` → 400 (no `BidWriter`; the hubspot email channel today —
  Google Ads and LinkedIn both gained the capability in LFXV2-2665),
  `ErrBidUnwritable` → 409 (automated, unreported or non-per-click bid strategy, or an
  unaddressable ad group, ad set or line item — the message is NEUTRAL across both kinds ("its
  bidding setup is not a manual per-click bid, or the ad group, ad set or line item this service
  created for it could not be confirmed ... check the campaign in the ad platform"), says a bid
  strategy is never changed, and carries no upstream detail),
  `ErrBidAmountRejected` → 400 carrying ONLY the adapter's `BidAmountReason()` sentence. Every
  connection/provenance/system arm and the UNCONFIRMED → 503 "verify the bid in the platform
  before retrying" (lock held for `unconfirmedLockCooldown`) are the budget's, verbatim in shape.
- **`Orchestrator.WriteCampaignBid`** is `WriteCampaignBudget`'s twin: the same pre-platform
  guards, `bidWriteCallTimeout` (= `budgetWriteCallTimeout`), upstream metric op `write_bid`.
- **`BidWriter`** (orchestrator.go) carries the budget's three rules plus its own: never write a
  bid the platform will ignore, and never switch strategy — read the governing strategy first and
  refuse an automated or unreported one with `ErrBidUnwritable`; never send a strategy field.
  The bid goes to the level the create path put it (the one ad group — Google Ads, Microsoft,
  Reddit — ad set — Meta — or line item — X — this service created); a row recording none is
  refused rather than resolved upstream, and so is a row recording SEVERAL: Google Ads is the one
  platform whose create path can record more than one ad group, and siblings carry independent
  bids, so no single bid is named.

## Campaign delete

`BriefService.DeleteCampaign` (backing `DELETE .../campaigns/{id}`, `If-Match` required)
SOFT-deletes a campaign locally. Its purpose is slot recovery: the `(brief_id, platform, variant)`
uniqueness that makes dispatch idempotent also meant a campaign row occupied its brief's
slot for that platform permanently, so a wrong-budget campaign or an ambiguously-failed
upstream create blocked the pair forever. The partial unique index from `000010` excludes
deleted rows, so deleting frees the slot for a legitimate re-dispatch.

**It never touches the ad platform, by design.** No provider client in
`internal/platform/*` implements a campaign delete/remove call, and inventing an
unverified one is worse than not offering it: removing the local row while a real paid
campaign keeps spending is the worst available outcome. The API description says so
explicitly — a campaign already created upstream keeps running until it is stopped there
(pause it via the status toggle first). That is also why the delete is SOFT: the retained
row holds `platform_campaign_id`, the only local pointer to whatever may still exist
upstream, so a hard delete would free the slot but destroy the sole record needed to find
and stop the campaign still spending.

Guards, evaluated under a `SELECT … FOR UPDATE` row lock in one transaction: absent or
already-deleted → `ErrNotFound` (404, matching `GetCampaign`, which hides deleted rows);
mid-dispatch `pending` → `ErrConflict`, re-mapped by the service to an ACTIONABLE 409
("being dispatched … wait and retry") rather than `mapBriefErr`'s generic "already
exists"; then the version check → 412. The version check runs LAST so a stale ETag on a
dispatching campaign reports the dispatch, not a misleading "reload and retry". The row
lock is required, not decorative: a `pending` row is an active dispatch claim, and under
READ COMMITTED a plain guarded `UPDATE` cannot see a claim that commits just before the
statement (and the claim INSERTs rather than updates, so there is no row conflict to
serialize on) — deleting under an in-flight dispatch could let a concurrent claim
double-create upstream.

## Campaign abandon (#774)

`BriefService.AbandonCampaign` (backing `POST .../campaigns/{id}/abandon`, `If-Match` required,
`global_marketing_ops` only through `requireGlobalMarketingOps`) is the way out for the row the
delete refuses: a create that failed after the platform made something leaves a retained orphan
(`pending`, `group_created` or `unconfirmed`, usually with `platform_campaign_id` set). Until it
is resolved the slot is stuck: a plain create re-claims that version and answers
"reconciliation required", a `new_version` create answers the same because the latest campaign
is unfinished, and delete-campaign returns 409. `CampaignRepository.AbandonCampaign` soft-deletes
the row under `model.CampaignAbandonable`, which admits only an unresolved row whose claiming job
has finished (or was pruned, since retention deletes terminal jobs only), so no running create
loses its claim. Everything else is the delete's: locks, version gate, soft delete that keeps
`platform_campaign_id` and `result`, and the index delete. Like delete, it never contacts the
platform. The next create then numbers past every used version
(`TestOrchestrator_AbandoningAnOrphanLetsNewVersionCreateTheNextSlot`).

## FetchEventURL does not consult the repositories

`event_url.go` holds the one brief-service handler that does not call `ready()`. It needs
a fetcher and a parser, not a database, so it stays available through the cold-start
window when the backend has not yet bound — and its own 503 therefore means only "the
fetcher was never wired", which is a configuration fact rather than a transient one.

The collaborators arrive through `SetEventURL` for the same reason `SetIndexer` exists:
the ~40 `NewBriefService` call sites (nearly all tests) must keep compiling. The
difference from the indexer is that there is no Noop stand-in — a fetcher that silently
did nothing would report "no event details" for a page that is perfectly fine — so the
handler checks for nil and reports unavailable instead.

`EventFetcher` is narrow on purpose. `eventurl.NewFetcher` is the only constructor in
non-test code, so nothing can reach this seam with an unguarded HTTP client; the interface
exists so tests need no listening socket, not so the SSRF guard becomes swappable.

`mapEventURLErr` matches with `errors.Is`, because `eventurl` returns a multi-unwrap error
carrying both a sentinel and a redacted cause — a type switch sees only the wrapper. Its
default branch returns a FIXED message rather than formatting the cause: `eventurl` builds
URL-free messages because they are rendered to callers and to logs, and an unrecognized
error is exactly the one whose text nothing vouched for. Forbidden maps to 400 and not
403: nothing about the caller is at issue, so 403 would send an operator to look at tokens.

## Authentication is one guard, embedded three times (LFXV2-3053)

`JWTAuth` used to base64-decode the token payload and believe it. It now calls
[internal/infrastructure/auth](internal-infrastructure-auth.md) and refuses anything that
does not verify. `authGuard` (`auth.go`) holds the verifier and is EMBEDDED in the three
authenticated services — Goa wires a security handler per service, and three copies of a
security check is three places to drift; each keeps a thin `JWTAuth` only because the
error type is generated per package.

Two details that look incidental and are not. The mutex is `authMu`, not `mu`: every
embedding service already has a `mu`, and two same-named fields at different depths
resolve **silently** to the outer one, so a lock taken in the wrong place would compile
and protect nothing. And a nil verifier REJECTS, making missing wiring an outage rather
than a silent return to trusting unverified claims —
`TestNewContainer_AllPathsInjectTheTokenVerifier` pins that all three services get one on
the boot paths a test can reach — no-database and 503-mode — which is the only place that
bug is visible at runtime. It cannot reach the LIVE path: `wireLiveBackends` needs a
reachable PostgreSQL and constructs all three services independently, so "every boot path"
was a claim about code that had been read, not tested.
`TestNoServiceIsConstructedOutsideItsVerifierInjectingHelper` closes that half in the
source instead: it parses the `container` package and fails if any non-test call to
`service.NewBriefService` / `NewConnectionService` / `NewAudienceService` sits outside its
verifier-injecting helper. Reachability is a source property, so a new construction site is
caught whether or not a unit test can boot the path it is on.

Rejections are **401** as of LFXV2-3057, carrying a `WWW-Authenticate: Bearer` challenge
(RFC 9110 §15.5.2). `UnauthorizedError` is declared in `design/connection.go` and reaches
every method through `authErrors()` (connections) and `commonBriefErrors()` (briefs and
audiences). 400 conflated a refused credential with a malformed payload: a client could not
tell "token expired, refresh and retry" from "payload invalid, do not retry" — opposite
handling, and a refresh is exactly the retry a 401 should trigger — and status-based
alerting counted a REFUSED CREDENTIAL as a client payload error, so an expired or
malformed token read as a spike in malformed requests rather than an auth incident. (A
JWKS outage was never part of that: `domain.ErrKeyUnavailable` has always taken the
`unavailable` branch and answered 503, and this change does not touch it — see the 503
split below.)
BadRequest stays declared everywhere alongside it: it is still the status for payload and
path-parameter validation, which the bodyless reads reach through the generated decoder.

The challenge is a FIELD of the error, not a framework constant — Goa's Response-level
`Header()` maps an attribute onto a response header and has no fixed-string form, so
`www_authenticate` is a Required attribute on the type, mapped in
`connectionAuthErrorResponses`/`briefErrorResponses`, and filled from the one shared
`bearerChallenge` constant in `auth.go`. Drop that Header mapping and the field silently
serializes into the JSON body: the status is still 401, every encoder still has its
Unauthorized case, and the response violates the RFC —
`TestEveryConnectionUnauthorizedEncoderSetsTheChallenge` is what catches it. The challenge
is the bare scheme, with no `realm` and no `error="invalid_token"`: an `error` code names
WHICH check failed, which is exactly the reason-specific signal the opaque message keeps
off the wire.

But not every rejection is about the token. `authenticate` returns a third value, an
`unavailable bool`, saying whose fault the failure is: true when THIS service could not
perform the check — no verifier wired, or Heimdall's JWKS unreachable
(`domain.ErrKeyUnavailable`) — false when the token itself was refused. The three `JWTAuth`
impls map the first to `ConnServiceUnavailableError` (**503**) and the second to
`UnauthorizedError` (401). The SECOND was 400 before, which classified an absent or refused
credential as a MALFORMED REQUEST, and told the caller not to retry a token a refresh would
fix. The 503 case was never a 400 — only that branch can involve a credential that is
genuinely valid, because during a JWKS outage no token is checked at all. The 401 branch is
not that case: it answers a credential that was absent or genuinely refused.
The verdict is returned separately rather than sniffed from the message: "invalid bearer
token" is deliberately the *same* string for every token-side refusal, so it cannot carry
the distinction. The nil-actor branch — a verifier that accepts but names nobody — stays on
the 401 side on purpose: it is indistinguishable from a refusal seen from outside, and
`TestAuthenticate_RejectionMessagesAreOpaque` pins that a caller cannot learn which of the
two happened.
`attributedActor` still warns on a nil actor although no served route can reach it with
one — a tripwire for a future entry point wired without the security scheme, which would
present only as NULL attribution.

## HubSpot campaign lookup and create

`SearchHubspotCampaigns` and `CreateHubspotCampaign` let a caller read back an existing HubSpot
campaign's `hs_utm`, or make one when none exists. Both resolve the capability with a dynamic
type assertion (`CampaignSearcher`), so a platform without it answers a clean "not supported"
400 rather than a nil dereference — and because that assertion is dynamic, a mock whose signature
drifts stops satisfying the interface SILENTLY. `connection_campaigns_test.go` carries a
compile-time `var _ CampaignSearcher` for exactly that reason.

**The create classifies its own failures, and does not borrow the read classifier.** That helper
is written for reads: its default arm reports a retryable "could not be completed", which on a
NON-IDEMPOTENT write invites the retry that makes a duplicate. Four outcomes are separated
instead, and the distinction that matters is what a caller should DO:

- **400** — the request was wrong and retrying it unchanged will fail again: HubSpot rejected it
  on the merits, or the stored connection exists but is unusable. A 401/403 says so in its own
  words, since retrying another *name* cannot fix a permission problem.
- **404** — no HubSpot connection is configured. Different remedy from the 400: connect HubSpot.
- **500** — the stored credential could not be decrypted. Logged WITHOUT the cause, because the
  chain can carry ciphertext and `safeErrSummary` normalises rather than redacts.
- **503** — the outcome could not be confirmed, OR the request never left this service. Those
  share a status because both are retryable-when-things-recover rather than caller-correctable;
  the message distinguishes them, since a pre-send failure can promise nothing was created.

Anything this service cannot positively classify falls to the 503, deliberately: a create into a
namespace shared portal-wide fails CLOSED, and reporting an unrecognised error as a clean failure
is how a caller is invited to duplicate a campaign.

The classification itself is read from DOMAIN sentinels the dispatcher tags, never by importing a
platform client to inspect its unexported error types — that would invert service → dispatch →
platform. See [internal/dispatch](internal-dispatch.md).

## HubSpot image upload (`connection_hubspot_image.go`)

`UploadHubspotImage` backs the hero image a user uploads for a survey or report email: it decodes
the base64 body, hosts the image through the `ImageUploader` capability (HubSpot's dispatcher
implements it, resolved by the same dynamic type assertion as `CampaignSearcher`, with the same
compile-time `var _ ImageUploader` in the mock) and returns the public URL. The ENCODING is checked
before the connection is looked up (base64, emptiness, size); the format, declared-type match and
dimensions are checked by the platform client after the connection resolves, still before any request
reaches HubSpot. The decoded 2 MiB ceiling is enforced from the encoded length
first (so an oversized string never reaches the decoder) and from the real length after, because the
generated `MaxLength` bounds the encoded string and only after the JSON decoder has read all of it.

**The one classification difference from the campaign create is the unconfirmed arm.** The hosted
file's name is derived from the bytes and the upload overwrites, so repeating it lands on the same
file; an unconfirmed outcome is therefore a plain retryable 503 rather than "check HubSpot first".
Everything else answers the same question the same way, so one incident cannot look like two faults
depending on which write hit it: setup failures go through `classifyDiscoveryError`; a permission
refusal is a 400 that names the files write scope, except on the shared LF connection, which is a
500 and an ERROR log because no caller can repair that row; a refused image is a 400 that states
the whole rule and echoes none of the platform layer's text. The orchestrator records the call as
`upload_image` (and `TestUpstreamCallsAreInstrumented` drives it), so a missing scope shows up as a
failure rate rather than only as users reporting a missing banner.

## Audience-builder handlers (LFXV2-2770)

`audience_explore.go` serves fourteen of the twenty `audience-builder` endpoints
(`audience_custom.go`, below, serves the three custom ones and `audience_brand_master.go` the
three brand master ones), and all three do three things and
nothing else: it refuses unauthenticated callers, it maps the orchestration's transport-neutral
results onto the generated Goa types, and it turns failures into the statuses the contract
declares. Everything about WHICH lists an audience is made of lives in
[internal/audience](internal-audience.md), and everything that calls HubSpot lives in
[internal/dispatch](internal-dispatch.md).

`DescribeAudienceLists` (2026-11-25) serves `POST .../audience-builder/lists/describe`: it maps
`AudienceExplorer.DescribeLists`' plain-English descriptions onto the generated type, sending an
unreported size as ABSENT rather than 0 (a list HubSpot did not size is not an empty list), and
routes a whole-batch failure through `audienceExploreErr` like every other read here.

`ListAudienceUpcomingEvents` (2026-11-27) serves `GET .../audience-builder/events` from the
`EventCatalogue` bound with `SetEventCatalogue` (in production
[internal/platform/lfevents](internal-platform-lfevents.md)). It deliberately does NOT go through
`ready()`: the listing needs no explorer, so a project with no HubSpot connection can still
choose its event. Optional row attributes the listing lacks are sent absent, never as empty
strings. Two failures answer the contract's 503: no catalogue bound ("the events listing is not
configured") and a listing that could not be read with nothing held, whose message tells the
operator to enter the event page URL instead; the cause is logged and never returned. The
catalogue is late-bound, so a service built without it compiles and answers that 503 forever;
`TestNewAudienceExploreService_ServesTheContainersEventListing` in `internal/container` drives
the endpoint through the container's own constructor to pin the binding.

`audience_custom.go` adds the three custom-audience handlers (`interpret-custom-audience`,
`preview-custom-audience`, `create-custom-audience`). `customErr` maps this path's 400s with the
SPECIFIC reason (unknown property names, the criteria rule broken) instead of the shared
"check the event URL or list reference" text, which names neither thing a custom request has; a
missing model is a 503 that points the operator at the criteria form. Property types are never
read from the caller — `Enumeration` is set by the orchestration from the portal.

`audience_brand_master.go` (2026-12-30) adds the three brand master list handlers for the custom
builder's mailability gate when the brand's master was not found: `list-audience-master-lists`
(the portal's standing masters to pick from), `plan-audience-brand-master` (what the brand's own
would be built from, nothing created) and `create-audience-brand-master` (the create; a master the
brand already has comes back with `created: false`). The plan's `ready` is the orchestration's
`BrandMasterPlan.Ready()`. Refusals go through `customErr`, so "no opt-in list for this brand" is a
400 carrying that reason, and an unconfirmed create is the same `ComposePartial` the custom create
raises, which the UI must not retry.

The split matters most for error mapping. A 404 on a list an operator typed is an ANSWER they
act on; the same failure reported as a 500 sends them looking for an outage that does not exist.

`AudienceExplorer` is an interface here rather than a concrete dependency for two reasons: the
handlers stay testable without a live HubSpot portal, and a deployment with no connection store
degrades to the contract's typed 503 instead of a nil dereference.

A compose carrying `brief_id` records the master as that brief's built audience, and every
refusal it can raise happens BEFORE the orchestration is entered: a missing audience or brief
repository is a typed 503 rather than a silent downgrade to composing-unattached, and an unknown
brief is a 404 — both with zero HubSpot lists created, because compose is not idempotent and a
refusal raised after two real creates can be neither rolled back nor retried. That brief read uses
`composeBriefErr`, not `audienceExploreErr`, where `domain.ErrNotFound` means "no usable HubSpot
connection": a mistyped brief id reported as a connection outage sends the operator to reconnect
HubSpot over something no reconnection can fix. The insert is plain `CreateAudience` — the approval
gate exists to stop a build from CREATING platform state, and recording a pointer to lists that
already exist creates none.

`AttachExistingAudience` records lists an operator already has, and takes EXACTLY ONE of
`master_list_id` (one composed list, unchanged behaviour) or `include_list_ids` (up to 200 existing
lists sent to directly, with no composed master). `attachIncludeIDs` decides before any brief read
or HubSpot call, and every refusal is a 400: both given, neither given (or only blanks), a blank
include entry, or an include id that is also in `suppression_list_ids` (compared trimmed) — HubSpot
applies exclusions after inclusions, so that list would be sent nothing. A multi-include attach
persists `platform_master_list_id` = the first include and `include_list_ids` = all of them; a
single-master attach records no include list, so its row is byte-identical to before. The result
and the `Audience` view both carry `include_list_ids` when set, and the inclusion summary of a
multi-list attach reads "Reused N existing lists (first: …)" rather than naming one list.

`refuseProvenanceBreakingPatch` refuses a `platform_master_list_id` change on any row that records
include lists, stamped or not: the master there is only the first include, and moving it would
desynchronise the column from the send set the dispatcher actually uses. `include_list_ids` itself
is response-only — no PATCH can set it. The email wizard's `SetWizardSendList` resolves the
audience through `SendListIDs()` too, passes every list to `SetSendList`, and reports them as
`to.ils_list_ids` beside the existing `ils_list_id` (the first). Its explicit `send_list_ids`
override still refuses more than one id; that refusal predates multi-include and is unchanged. Before
`SetSendList`, `wizardStandingCoversSendList` runs `audience.StandingSendCheck`, as dispatch's
`standingCoversSendList` does: it reads the DYNAMIC send lists' filters (at most 50; the rest, and
static lists, by id only), finds the standing list among the supplied suppressions and the lists'
own NOT_IN_LIST exclusions (by name search or, when that misses, by reading them, at most 50), and
answers 409 naming the lists when it covers a send list (with the standing list among the
suppressions) or an IN_LIST source in an OR alternative where it is in effect: everywhere when the
email suppresses it, otherwise only in an alternative that excludes it itself. A failed read, or a
DYNAMIC list read back without a filter tree, is a 503 with the draft untouched. No send is refused for its size.

`GetAudienceBuilderCapabilities` returns no error on purpose — an unusable connection is this
endpoint's ANSWER, not its failure, and it is what lets the UI render one explanatory banner
with the actions disabled instead of nine broken buttons.

`ComposeAudienceMaster` is the one handler with two distinct 500s. Goa maps both the declared
`ComposePartial` error and `InternalServerError` to HTTP 500, discriminating with a `goa-error`
response header — which a proxying BFF does not see. So the BODY is the discriminator: a
`ComposePartial` body carries whichever of three fields describes what actually happened, and the
presence of ANY of them is the discriminator.

**A current deployment produces two shapes.** Since 2026-10-19 compose creates no suppression list
of its own (it excludes the project's standing lists, found by name and reused), so the only create
that can be left unfinished is the master's:

- `master_name` set — the master create is UNCONFIRMED (no id came back); search for it by name.
- `master` set, nothing else — a RECORDING compose (one carrying `brief_id`) whose master was
  created and whose attachment to the brief failed. `ComposeAudienceMaster` builds it as
  `ComposePartialError{Master}` and deliberately leaves `Suppression` out, even when the master
  excludes the project's STANDING standard list: that list is shared and reused, nothing of it is
  to reconcile, and a client built for the legacy field (lfx-self-serve main's partial banner says
  "orphaned ... delete it") would have the operator delete suppressions every other audience uses.
  The only shape with a CONFIRMED master object rather than a name: the operator attaches it by
  hand. Composing again is not the remedy, because a master created under its derived name is not
  found by a repeat, which creates a second master under the fingerprinted name.

The shapes that carry `suppression` or `suppression_name` are LEGACY, from the combined suppression
list compose used to create: they stay in the contract and `composePartialMessage` still words them
(without "combined"), but no current path produces them.
A caller must still key on the presence of ANY of the fields, never on `suppression.list_id`
alone. See `docs/api-catalog.md` for the authoritative list.
This is what lets a caller show the operator what WAS or MAY HAVE BEEN created rather than offering
a retry that would duplicate it — compose is not idempotent.

A successful compose returns `suppression_list_ids`: every list the master excludes, in the order
`composedSuppressionIDs` gives both compose and attach-existing (the standing standard list first
when used, then each other excluded list, the current-registrants list last, each list once in
first-seen order: the standing list's own id selected beside the full standard set is recorded
once, and `suppressionSummary` counts distinct lists), and the order the
recorded row holds. `suppression` alone is set only for a full standard set, so without the ids a
caller could not learn what else was excluded, including a current-registrants list compose just
created. attach-existing returns the same ids from the recorded row, which are therefore NOT the ids
it was sent, and it may itself CREATE up to two lists — the standing standard list and the
edition's current-registrants list, each on first use.

`audience.FieldError` (a request field that can never work, e.g. a yearless
`current_registrants_event`) and `audience.ExclusionOverlapError` map to `400` with their own
message, above the generic `ErrInvalidRequest` arm whose text names the event URL instead.
`audience.ErrStandingListConflict` (a `StandingListConflictError` naming the list) maps to `409`
`ConflictError` with that message in `audienceExploreErr`: a list already holds one of the standing
names but cannot be reused (not a DYNAMIC contact list, a standing list that must grow but is not a
plain union of lists, or a registrants list that does not select exactly that edition). A retry
hits the same list; an operator must rename or remove it.

There is no streaming variant: Goa v3 has no SSE encoding, so `discover` is a synchronous POST
here and any progress feel is the caller's own concern.

See [internal/service](../../../internal/service).

## Account-monitor currency (LFXV2-2665)

`AccountMonitorReader` (`orchestrator.go`) is `AccountMetricsReader`'s read plus the account's
currency (`model.AccountMonitorRead`); `Orchestrator.ReadAccountCampaignMetrics` now returns that
type, preferring `AccountMonitorReader` and falling back to `AccountMetricsReader` with no
currency, and normalizes the code (`model.NormalizeCurrencyCode`). When the read is scoped and the
dispatcher also implements `ScopedAccountMonitorReader` (Reddit, #659; Google Ads, #744), it calls
`ReadAccountMonitorIn` with the project's campaign ids instead, so the platform is asked only about
those campaigns; the rows are still filtered by the revalidated scope afterwards. On the account-wide
read it calls `ReadEnabledAccountMonitor` when the dispatcher implements
`EnabledAccountMonitorReader` (Reddit, #1178), so campaigns that read drops cost no upstream call.
`AccountCurrencyReader`
(`account_report.go`) is the report-backed counterpart: `ReadReportedAccountCampaigns` calls it
LAST, on what remains of the shared budget and capped at `accountCurrencyReadTimeout` (3s), through
`readAccountCurrency`, which records the
upstream operation `read_account_currency`, logs a failure as a warning and answers `""` — a
failed currency read never fails the monitor, and the currency is never saved with a report
(`ReportedAccountRead.Currency`). `buildAccountMonitor` takes the currency and sets
`AccountMonitor.Currency` only for a well-formed code. See
[Account-Monitor Endpoints § Currency](../architecture/account-monitor-endpoints.md#currency).

## Report-backed account monitor (`account_report.go`)

`AccountReportReader` is the optional dispatcher capability for a platform whose monitor
metrics come from an ASYNCHRONOUS report — Microsoft, whose Reporting service takes
minutes against a 20s call budget, and X, whose synchronous stats are capped at 7 days per
request and share one rate budget across every foundation, so its monitor reads asynchronous
stats jobs for every window. Both share the one orchestration and the one store below; nothing
in either is platform-specific. `Orchestrator.ReadReportedAccountCampaigns` lists the
account's campaigns live, checks a pending report once, submits a new one when nothing is
building and the last finished report's as-of (its SUBMISSION time) is older than
`accountReportFreshFor` (30m), abandons one still pending or uncheckable past
`accountReportAbandonAfter` (60m) — checked first, so a late-but-finished report is collected
rather than thrown away — and fills metrics from the last finished
report — all inside ONE `accountsCallTimeout`, because three per-step timeouts could together
outlast the 60s ingress. Only the live list can fail the call; a check, submit or save error
is logged and the response serves whatever was saved. The one write that does NOT share the
call budget is recording a completed submission: `MarkAccountReportPending` (and the lost-race
re-read after it) runs on `context.WithTimeout(context.WithoutCancel(ctx),
accountReportMarkTimeout)` — 5s of its own — because a submission can finish with the shared
budget spent (X's paced job creates take ~1s each), and a report built upstream but never
recorded would be resubmitted on every read and never collected
(`TestReadReported_MarkUsesItsOwnBudget`). A submission the dispatcher declines up front for
lack of budget (`domain.ErrAccountReportBudgetTooShort`) is logged at info as a skip, not a
failure. A PERMANENT refusal — `domain.ErrAccountTooManyActiveCampaigns` or
`domain.ErrAccountTimezoneUnsupported` (`isPermanentReportRefusal`; X is the producer) — instead
fails the read, since no later read could submit either, and `classifyDiscoveryError` answers
it with a 409 `AccountMonitorConflictError` (that method's own body, so the published example
is a refusal it can return; `reason` is required) whose `reason` is
`account_too_many_active_campaigns` or `account_timezone_unsupported` (`TestReadReported_PermanentRefusalFailsTheRead`,
`TestMonitorTwitterAdsAccount_PermanentRefusalsAre409`). `mergeAccountReport` also carries the finished report's calendar window as
`ReportedAccountRead.MetricsWindowStart/End`, and `monitorReportedAccount`'s evaluate callback
now receives the whole read, so `MonitorTwitterAdsAccount` evaluates X's rules on the report's
own account-local days rather than on `time.Now()`; Microsoft's callback still passes only the
rows and `days`. State lives in
`domain.AccountReportRepository` (`account_monitor_reports`), late-bound with
`SetAccountReportStore` through `Container.newOrchestrator`'s parameter so neither
construction path can forget it. `ConnectionService.monitorReportedAccount` is
`monitorAccount`'s twin for these platforms — same guards, classification, rules and totals
(`buildAccountMonitor`) — and adds `metrics_as_of` / `metrics_pending` to the response.
`MonitorMicrosoftAdsAccount` and `MonitorTwitterAdsAccount` are its two callers, each with its
own `operation: "account monitor"` descriptor (`microsoftAdsMonitorDiscovery`,
`twitterAdsMonitorDiscovery`). No new upstream-call operation tokens: X's three calls record as
`list_account_campaigns` / `submit_account_report` / `check_account_report` like Microsoft's. See
[Account-Monitor Endpoints](../architecture/account-monitor-endpoints.md#microsoft-a-report-backed-monitor).

## Report-backed keyword read (`keyword_report.go`, LFXV2-2665)

`KeywordReportReader` is `AccountReportReader`'s counterpart for the project-scoped keyword read
(Microsoft today): `KeywordReportAccount` (every trust-boundary refusal, no upstream call),
`SubmitKeywordReport`, `CheckKeywordReport`. `Orchestrator.ReadReportedKeywordPerformance`
resolves the project's campaign scope from the database (empty → empty result, no dispatcher or
store call, like `ReadKeywordPerformance`), asks the dispatcher for the bound account, and then
runs `ReadReportedAccountCampaigns`' sequence over `domain.KeywordReportRepository`
(`keyword_insight_reports`, keyed by project, platform, account and WINDOW): check a pending
report once, submit when nothing is building and the last finished report is missing, older than
`accountReportFreshFor`, or does NOT cover every campaign the project now owns; same
`accountsCallTimeout`, same detached `accountReportMarkTimeout` for the mark, same abandon rule.
A permanent refusal at submission (`isPermanentKeywordRefusal`: too-large or invalid scope,
unsupported window, account mismatch, service defect) fails the read; anything else is logged. `mergeKeywordReport` serves the ready report ONLY if it covers the current scope (the
response has no partial-coverage field), confined to the scope's campaigns, impressions-descending,
capped at `keywordReportRowCap` (50, Google's cap) with `Truncated`; cost is `Spend`×10⁶, `Ctr` a
fraction as on the Google read, and a nil conversion count publishes 0 with
`ConversionsComplete=false`. New upstream tokens `submit_keyword_report` / `check_keyword_report`.
`SetKeywordReportStore` is wired through `Container.newOrchestrator`'s new parameter.

`ConnectionService.GetMicrosoftAdsKeywords` (`connection_keyword_report.go`) maps the read onto
the Google row type plus `metrics_as_of`, `metrics_pending` and `conversions_complete`; it refuses
the reserved system scope and windows outside `today|last_7_days|last_30_days|this_month|last_month`
with 400 (`resolveMicrosoftKeywordWindow`, whose message is built from `microsoftKeywordWindows`
— not `resolveInsightsWindow`, whose message lists all seven), publishes `data_incomplete` from
the report's Partial flag, and classifies through `classifyInsightsErrorFor` with its own descriptor — the
Google path's `classifyInsightsError` now delegates to it unchanged, and the one new arm
(`ErrKeywordReportScopeTooLarge` / `ErrKeywordReportScopeInvalid` → 409) are unreachable from Google. See
[Microsoft keyword insights](../architecture/microsoft-keyword-insights.md).

The collect/refresh steps are now one generic implementation over both saved-report kinds
(`insight_report.go`: `insightReportDriver[R]`, `collectPendingInsightReport`,
`refreshInsightReport`), with the keyword read's log text, permanence rule and ordering unchanged;
both reads take `now` from `Orchestrator.SetInsightReportClock` (nil = `time.Now`) so tests pin it.
Both reader interfaces embed `InsightReportPeriod` (`ReportWindowDates(window, now)`), and
`discardOtherPeriod` drops a finished report whose saved dates are not the window's dates NOW
before refresh and merge, so a report from before a day or month rollover is resubmitted and
never served as the new period (#289 review). `supersedeOtherPeriodPending` (run before the
collect step) does the same for a report still PENDING for another period: it clears it via the
`fail` compare-and-set ("superseded: …"), so `refreshInsightReport` submits the current period's
report on the same read; losing the CAS re-reads and adopts the whole snapshot (ready half too) and
re-validates its pending half, superseding another old-period report at most
`maxSupersedeAttempts` (3) times, and a store error, failed re-read or exhausted bound returns an
error instead of continuing with the stale snapshot (#292 and #294 review).

## Report-backed age/gender audience read (`audience_report.go`, LFXV2-2665)

`AudienceReportReader` is `KeywordReportReader`'s twin for the Microsoft age/gender report.
`Orchestrator.ReadReportedAudience` runs the keyword read's sequence exactly (gate and window
first, empty scope → empty result with no store or dispatcher call, account refusals before the
store, check/submit through the shared driver) over `domain.AudienceReportRepository`
(`SetAudienceReportStore`, wired through `Container.newOrchestrator` with the same
`KeywordReportRepo`); `isPermanentAudienceRefusal` uses the audience scope sentinels.
`mergeAudienceReport` serves a covering ready report only, confined to the current scope, summed
per (age group, gender) in int64 micros with overflow refused, impressions-descending, no cap (the
fold bounds the bucket count). New upstream tokens `submit_audience_report` /
`check_audience_report`. `ConnectionService.GetMicrosoftAdsAudience`
(`connection_microsoft_audience.go`) reuses `resolveMicrosoftKeywordWindow` and
`classifyInsightsErrorFor` with a `microsoftAdsAudienceInsights` descriptor, and publishes
`MicrosoftAdsAudience` (`buckets`, `bucket_count`, `metrics_as_of`, `metrics_pending`,
`data_incomplete`; no currency, no device). `TestPublishedMicrosoftAudienceSpec` pins the
generated OpenAPI (route, window enum, required fields, composite example, no device/currency).

## Reddit and X keyword targeting (`brief_keyword_targeting.go`, LFXV2-2665)

`GetKeywordTargeting` and `RemoveKeywordTargeting` serve `get-keyword-targeting` and
`remove-keyword-targeting`. Like the other keyword levers they persist nothing (no If-Match, no
ETag, no campaign write lock — Reddit's per-ad-group targeting lock is the dispatcher's), refuse
any platform but Reddit and X with 400 before the orchestrator, and map failures through
`classifyKeywordTargetingError` — the keyword-action arms plus the targeting sentinels, among them
`ErrKeywordTargetingWriteInProgress` (409: another LFX write to the ad group outlasted the lock
wait; nothing was removed) — with fixed messages. The removal and the negative-keyword add record
their upstream call through `recordLockedUpstream`: a refusal AT the dispatcher's write lock
(`domain.IsKeywordTargetingLockRefusal` — in progress, or `ErrKeywordTargetingLockUnavailable`)
made no platform call and records nothing, and the time spent waiting for the lock
(`domain.WithLockWaitRecorder`) is taken out of the measured latency, so LFX's own contention
never shows as Reddit errors or latency; a stale revision is still recorded
(`TestKeywordTargetingLockIsNotUpstream`); adapter text is only logged. An outcome the adapter
did not name renders UNCONFIRMED. The orchestrator's `ReadKeywordTargeting` /
`RemoveKeywordTargeting` type-assert the capabilities, instrument `read_keyword_targeting` /
`remove_keyword_targeting`, and treat a short outcome slice as UNCONFIRMED. See
[Keyword Targeting on Reddit and X](../architecture/keyword-targeting-reddit-x.md).

## Meta audience read (`connection_meta_audience.go`, LFXV2-2665)

`GetMetaAdsAudience` (`GET .../meta-ads/audience`) is `GetGoogleAdsAudience`'s Meta sibling:
system scope refused (404), `resolveInsightsWindow` (all seven windows, default
`last_30_days`), `resolveMetaAudienceDimensions` (optional `dimensions`, 1 to 3 distinct known
values, else 400; omitted means `age_gender` and `placement`), backend check, then
`Orchestrator.ReadMetaAudienceInsights`, which type-asserts
`MetaAudienceReader` (absent → `ErrKeywordInsightsUnsupported`, 400), reads the project's scope
from `ListProjectPlatformCampaignIDs`, answers an EMPTY scope with an empty result and no
upstream call, times the call under `metricsCallTimeout`/`read_audience`, and rejects a nil
result / normalises nil buckets. Errors go through `classifyInsightsErrorFor` with the
`metaAdsAudienceInsights` descriptor; two arms were added there for the Meta-only sentinels
`domain.ErrAudienceScopeTooLarge` and `ErrAudienceScopeInvalid` (409, fixed text). Upstream
failures (transport, 5xx, 429 after retry, 401/403, malformed rows) take the default 503 arm.
Both audience reads share `readScopedAudience`, a small generic helper holding the scope, empty-scope, timeout, metrics, nil-result and normalise steps; only the capability assertion differs. The account-mismatch 409 text is route-neutral ("…to read this data…") since it is reached by the keyword, Google audience and Meta audience reads alike. Upstream calls run under `metricsCallTimeout` (20s). Buckets carry `dimension` (`age_gender` | `placement` | `country` | `region` | `device` | `hour`) plus only that dimension's value fields: `age` and `gender`, `publisher_platform` and `platform_position`, or the single `value` for the other four
(others absent via `optionalString`), and the envelope adds `account_currency`. Tests:
`meta_audience_test.go`.

## X audience read (`connection_twitter_audience.go`, LFXV2-2665)

`GetTwitterAdsAudience` (`GET .../twitter-ads/audience`) is the X sibling: system scope refused
(404); `resolveTwitterAudienceWindow` accepts only `today`, `yesterday` and `last_7_days` — the X
metrics read's windows — defaults to `last_7_days`, and answers anything else with the fixed 400
`twitterAudienceWindowMessage` (the design enum declares the same subset); then
`Orchestrator.ReadTwitterAudienceInsights`, which type-asserts `TwitterAudienceReader` and runs
the shared `readScopedAudience` (empty scope → 200 empty, X not contacted; `metricsCallTimeout`;
`read_audience`). Errors go through `classifyInsightsErrorFor` with the
`twitterAdsAudienceInsights` descriptor; an arm was added there for
`domain.ErrAccountTimezoneUnsupported` (409, the sentinel's fixed text, shared `ConflictError`)
alongside the audience-scope arms. Buckets are `dimension` (`age` | `gender` | `platform`) +
`value` (X's segment name, verbatim); the envelope adds `account_currency` (absent when X was not
contacted or the account carries none) and `all_counters_null`. The orchestrator asks the
reader's `AudienceEnabled()` BEFORE the scope lookup, so `TWITTER_METRICS_ENABLED` off is 400 even
for a project with no X campaigns (`TestGetTwitterAdsAudience_DisabledIs400EvenWithEmptyScope`).
Window NAMES match the X metrics read's; the instants do not on a non-UTC account (account-local
days here, UTC days there), so the two reads' totals are not directly comparable. Tests: `twitter_audience_test.go`;
`twitter_audience_wire_example_test.go` (`TestPublishedTwitterAudienceExamplesArePossible`) walks
every generated OpenAPI document and fails on an X audience example no response could contain.

## Reddit audience read (`connection_reddit_audience.go`, LFXV2-2665)

`GetRedditAdsAudience` (`GET .../reddit-ads/audience`) is the Reddit sibling: system scope refused
(404); `resolveRedditAudienceWindow` accepts `today`, `last_7_days`, `last_30_days` (default),
`this_month`, `last_month` — the Reddit report client's mapped windows — and answers anything else
with the fixed 400 `redditAudienceWindowMessage` (derived from the map; the design enum declares
the same subset); then `Orchestrator.ReadRedditAudienceInsights`, which type-asserts
`RedditAudienceReader`, asks its `AudienceEnabled()` BEFORE the scope lookup (so
`REDDIT_METRICS_ENABLED` off is 400 even with no Reddit campaigns), and runs the shared
`readScopedAudience`. Errors go through `classifyInsightsErrorFor` with the
`redditAdsAudienceInsights` descriptor. Two arms were added there, ahead of the mismatch arm: `domain.ErrCampaignProvenanceMixed` first → 409 naming BOTH remedies (re-dispatch the unrecorded campaigns, re-dispatch/reconcile or reconnect for the foreign ones; the Reddit read joins it with both other sentinels when a scope has both faults, `TestGetRedditAdsAudience_MixedProvenanceNamesBothRemedies`), then `domain.ErrCampaignProvenanceUnknown` → 409 with the re-dispatch remedy (the Reddit read joins it with the mismatch sentinel for rows that record no creation account). Buckets are `dimension`
(`gender` | `country` | `community`) + optional `value` (absent for Reddit's explicit null); no
`account_currency`. Tests: `reddit_audience_test.go`, including
`TestPublishedRedditAudienceExamplesArePossible` over every generated OpenAPI document.

## Reddit keyword performance read (`connection_reddit_keywords.go`, LFXV2-2665)

`GetRedditAdsKeywords` (`GET .../reddit-ads/keywords`): system scope refused (404), the audience
read's window subset and message (`resolveRedditAudienceWindow`), then
`Orchestrator.ReadRedditKeywordPerformance` — `RedditKeywordReader` type-asserted, `KeywordsEnabled()`
before the scope lookup, empty scope → 200 empty without a read, `metricsCallTimeout`,
`read_keywords`, nil result refused and nil rows normalised. Errors go through
`classifyInsightsErrorFor` with `redditAdsKeywordInsights`; the existing
`ErrKeywordReportScope*` arms give the scope 409s, and the provenance arms the audience read uses
give its provenance 409s — `ErrCampaignProvenanceMixed` first (both remedies), then
`ErrCampaignProvenanceUnknown`, then `ErrCampaignAccountMismatch`. Rows are `campaign_id`, optional `text`, counters and
`ctr`, plus `row_count` and `truncated`. Tests: `reddit_keywords_test.go` (including
`TestGetRedditAdsKeywords_MixedProvenanceNamesBothRemedies`).

## Campaign-ref lookups (Google, Microsoft, Meta, Reddit, X, LinkedIn)

`ResolveGoogleAdsCampaign`, `ResolveMicrosoftAdsCampaign`, `ResolveMetaAdsCampaign`,
`ResolveRedditAdsCampaign`, `ResolveTwitterAdsCampaign` and `ResolveLinkedinAdsCampaign`
(`GET .../{platform}/campaign-ref`; LinkedIn's id rule is `linkedin.ValidateCampaignID`, a positive
int64 with no leading zero — stricter than the decoder's Pattern, which cannot state the range) map one platform campaign id to this service's own campaign + brief.
All six are one helper,
`resolvePlatformCampaignRef(ctx, projectID, platform, id, validateID)` in
`connection_keywords.go`: system-scope refusal (404) first, then the id rule (400, before any
lookup), then the backend check (503 when not wired), then the project-scoped DB read (500 on a
storage fault; 200 with an empty `matches` for an unowned id; every live match returned, never
one picked). How many can match is the platform's binding index, and each method's published
description says so separately (`localCampaignRefMethod` takes the sentence per call): at most
one in a valid database on Google Ads, LinkedIn and Meta (global indexes 000020/000042/000043);
more than one on Microsoft, Reddit and X, whose indexes (000044-000046) allow one live row per
(id, ad account), so a re-pointed connection leaves one row per account for the same id, plus
legacy rows that record no account. The platform and the id rule are fixed by the method, never by the request. Google
and Microsoft keep `validatePlatformCampaignID` (canonical positive int64); Meta, Reddit and X
(LFXV2-2665) adapt each platform package's `ValidateCampaignID` through
`platformCampaignIDRule`, which returns a fixed per-platform 400 message and never echoes the
platform error. `internal/apivalidation/campaign_ref_id_drift_test.go` pins that the Goa
Pattern/MaxLength and the platform validator accept the same ids. Over HTTP that fixed message is
reached only by a caller the decoder lets through: the generated decoder applies the design's
Pattern/MaxLength FIRST, so a malformed id is answered by Goa's own `invalid_pattern` /
`invalid_length` 400. That one is non-echoing too, but because of the server-wide response encoder
in [cmd/campaign-service](cmd-campaign-service.md), not because of `platformCampaignIDRule`.

## HubSpot email account monitor (`hubspot_monitor.go`, `connection_hubspot_monitor.go`, LFXV2-2665)

`EmailMonitorReader` is an optional dispatcher capability (HubSpot only) separate from
`AccountMetricsReader` because the scope is opposite: the project's OWN recorded emails, chosen by
the orchestrator, not a raw account. `Orchestrator.ReadHubSpotEmailMonitor`: capability check
(else `ErrAccountMetricsUnsupported` → 400); scope from
`ListRecentProjectPlatformCampaigns(project, hubspot, hubspotMonitorMaxCampaigns+1)` (50+1);
EMPTY scope → empty read with no connection lookup or upstream call; more than the cap →
truncate to 50 and set `Truncated` (unconditionally: any unchecked email could have been sent
late inside the window; soft-deleted campaigns are in scope, since a local delete leaves the
HubSpot email in place); the dispatcher call inside `accountsCallTimeout`, recorded as
`read_email_monitor`; a nil read or nil `Emails` is a contract violation (503).

`ConnectionService.MonitorHubspotAccount` runs the monitor guards (`rejectSystemScope`,
`validateMonitorDays`, `resolveBackendWithOrch`) and classifies failures through
`classifyDiscoveryError` with `hubspotMonitorDiscovery` (operation "account monitor"): 404 no
connection (own or LF system), 400 unusable project-owned connection / days, 500 unusable LF
system fallback connection, 500 decryption, 503 anything else upstream with fixed
text. A HubSpot 401/403 is not in that 503: the dispatcher tags it `ErrConnectionNotUsable`, so it
is the 400 (project-owned token) or the 500 (LF fallback token) above, and the 400's remedy names
`private_app_token` and the token's validity and marketing-email scopes. `buildHubSpotEmailMonitor` sums the returned emails into the totals and computes the rates
from the sums; `metrics_as_of` and the window are set together, only when HubSpot was read.
`metrics_as_of` is formatted `RFC3339Nano`: truncating to whole seconds would publish an instant
earlier than the last response and break its upper-bound guarantee.

## Meta ad sets (`meta_ad_sets.go`, LFXV2-2665)

`ListMetaAdSets` and `ToggleMetaAdSetStatus` serve `list-meta-ad-sets` and
`toggle-meta-ad-set-status` through the optional `MetaAdSetReader` / `MetaAdSetStatusToggler`
capabilities (`Orchestrator.ReadMetaAdSets` under `metricsCallTimeout`,
`Orchestrator.ToggleMetaAdSetStatus` under `toggleCallTimeout`; upstream ops `read_meta_ad_sets`
and `toggle_meta_ad_set_status`). The orchestrator checks the capability before provisioning, so
a non-Meta row is 400 whatever its state. The toggle follows `ToggleCampaignStatus`'s
concurrency contract — If-Match (428/412 against the loaded row), validation and
`SupportsMetaAdSetToggle` before `ClaimCampaignVersion`, an UNCONFIRMED outcome holding the lock
for `unconfirmedLockCooldown` and answering a 503 with fixed text, as every money lever does. It
persists one thing: the deliberate-pause record of the campaign's RECORDED ad set
(`model.WithMetaUserPausedAdSet` on the row's `Result`, via `persistMetaAdSetRecord` →
`ReplaceCampaign` on the claim holder's connection). A PAUSE records it through the dispatcher's
`beforeWrite` hook before the write is sent (so an UNCONFIRMED pause stays on record) or after
`ALREADY_IN_STATE`, and withdraws it if the write definitely changed nothing; only a CONFIRMED
resume clears it. Every record write goes through `writeMetaAdSetRecord`, which reconciles a
commit marked `domain.ErrWriteOutcomeUnknown` (the guarded write redone and re-read on the
CLAIMED connection; if that connection is unusable, the claim is released and re-taken first) and, while a pause record may have landed, always lets the pause be sent. When it is written the ETag is the new version; otherwise a 200's ETag is the
unchanged version, checked with `VerifyClaimedVersion` after an APPLIED write. Hand-added ad sets
and adopted rows record nothing. `classifyMetaAdSetError` maps every failure to fixed text; its only 404 besides a
missing row is `domain.ErrConnectionAbsent` (no connection), never a bare `ErrNotFound`. See
[Meta Ad-Set Monitor and Pause/Resume](../architecture/meta-ad-sets.md).


**One body for the per-entity levers (`pause_lever.go`, #907).** The Meta ad set and ad levers and the
Reddit ad group and ad lever check their own flag and ids, then share `loadPauseLeverCampaign` (If-Match,
platform, state rule) and `runPauseLever` (claim, single write, deliberate-pause record, unconfirmed
cooldown, final version check). A `pauseLever` holds what differs: the noun, the record, the platform call
and the error classifier. The LinkedIn creative lever and the Google ad and ad group levers still have
their own copies.

**Per-ad lever (`meta_ad_status.go`, #550 gap 14).** `ToggleMetaAdStatus` serves
`toggle-meta-ad-status` through the optional `MetaAdStatusToggler` (`Orchestrator.ToggleMetaAdStatus`
under `toggleCallTimeout`, upstream op `toggle_meta_ad_status`). It answers 400 first unless
`META_AD_PAUSE_ENABLED` is exactly `"true"`, then runs `runPauseLever` as `ToggleMetaAdSetStatus` does. Its
record is `UserPausedAdIDs` (ads of the recorded ad set only), driven through the same
`writeMetaAdSetRecord` / `settleMetaAdSetRecord` / `withdrawMetaAdSetRecord` reconciliation, which now
takes a `metaPauseRecord` (`meta_pause_record.go`: `apply`, `holds`, `actor`) so both levers share it;
the fixed client messages are templated by `metaLeverNoun` ("ad set"/"ad sets", "ad"/"ads"), the
ad-set strings unchanged. `classifyMetaAdSetError` has a `toggle_ad` verb mapping the ad sentinels
(`ErrMetaAdInvalid` 400, `ErrMetaAdNotInAdSet`/`ErrMetaAdNotRecorded`/`ErrMetaAdUnwritable` 409).
`ToggleCampaignStatus` maps `ErrMetaHeldAdActive` to 409 next to `ErrMetaHeldAdSetActive`.
## Meta ad add (`meta_ad_add.go`, #1105)

`BriefService.AddMetaAd` serves `add-meta-ad` through the optional `MetaAdAdder`
(`Orchestrator.AddMetaAd`, op `add_meta_ad`, under `creativeAddCallTimeout`). It refuses with 400 unless
`META_AD_ADD_ENABLED` is exactly `"true"`, and a `replaces_ad_id` without `activate` or while
`META_AD_PAUSE_ENABLED` is off. If-Match and the claim are as on the per-ad lever. The brief must be
approved, as at create (400), and is confirmed again under the claim, on the claim's own connection
(`ConfirmBriefApprovedUnderClaim`, 409). A campaign whose create's result names a partner needs `global_marketing_ops`
(`requireMetaAdAddPartnerRole`, #1224), checked before the claim.
Adding writes nothing to the row; it is checked again at the claimed version before success is reported,
and a row that moved is a 409 saying the ad WAS added.

A replace releases the claim and calls `ToggleMetaAdStatus` for the old ad, only after the new ad is
confirmed ACTIVE, so that lever records the deliberate pause; its failure keeps its status code and is
prefixed with the new ad's id (`replacePauseErr`, shared with the LinkedIn add). `metaAdAddWriteErr`
answers every Meta failure after the first write with a 503 naming what exists; an unconfirmed one holds the
claim for the cooldown.

## Meta automated rules (`meta_ad_rules.go`, #1209)

`list-meta-rules`, `create-meta-rule`, `set-meta-rule-status` and `delete-meta-rule` go through the optional
`MetaRuleManager` (`Orchestrator.metaRuleManager`, ops `read_meta_rules`, `create_meta_rule`, `set_meta_rule_status`,
`delete_meta_rule`, 30 s). The three writes are a 400 unless `META_AD_RULES_ENABLED` is exactly `"true"`. They change
nothing on the campaign or its row, so there is no If-Match and no claim. `classifyMetaRuleError` maps the rule
sentinels and `*model.MetaRuleWriteError`: unconfirmed is a 503 that says so, a refused create is a 400 with Meta's
codes, any other refusal a 503. Each write is recorded first in `platform_action_log` with the caller's username
(`beginPlatformAction`, `platform_action.go`); if it cannot be, the write is a 503 and nothing is sent. The outcome is
filled in afterwards, best effort, and the username never reaches a log line. The rest is `classifyMetaAdSetError`'s (`read_rules`, `change_rule`). See
[Meta ad sets](../architecture/meta-ad-sets.md).

## Meta leads (`meta_leads.go`, #1210)

`list-meta-leads` returns personal data. In order: `META_LEADS_ENABLED` (400), the range (400), the
`global_marketing_ops` check (403, or 503 when it cannot be made; the gateway admits `campaign_manager` to every
briefs route, so this check is the one that counts), then the campaign row, the record of who asked in
`platform_action_log` (503 when it cannot be written, and Meta is not called) and the optional `MetaLeadReader`
(`read_meta_leads`, 90 s). Only the number of leads and the range are logged, and the response carries `Cache-Control: no-store`.
`classifyMetaLeadsError` turns too many leads or ads into a 409, a timeout into its own 503, and words the ownership
refusals for leads; the rest is `classifyMetaAdSetError`'s
(`read_leads`). See [Meta ad sets](../architecture/meta-ad-sets.md).

## Meta ads under an ad set (`meta_ads.go`, decision D7 first step)

`ListMetaAds` serves `list-meta-ads` through the optional `MetaAdReader` capability
(`Orchestrator.ReadMetaAds` under `metricsCallTimeout`, upstream op `read_meta_ads`). Read-only:
no If-Match, no ETag, nothing persisted. `window` and `ad_set_id` (`metaAdSetIDOK`) are 400 before
the row is loaded; the capability is checked before provisioning. Errors go through
`classifyMetaAdSetError` with verb `read_ads` (its own 503 and not-provisioned wording). See
[Meta Ad Read Under an Ad Set](../architecture/meta-ads.md).

## Meta ad preview (`meta_ad_preview.go`, #1132)

`GetMetaAdPreview` serves `get-meta-ad-preview` through the optional `MetaAdPreviewer` capability
(`Orchestrator.ReadMetaAdPreview` under `metricsCallTimeout`, upstream op `read_meta_ad_preview`), with
`ListMetaAds`'s order and `classifyMetaAdSetError` verb `preview_ad`. The response is `no-store`: its
`preview_url` may grant access to the preview. See [Meta Ad Preview](../architecture/meta-ad-preview.md).

`PreviewMetaAdDraft` (`meta_ad_draft_preview.go`, #1185) serves `preview-meta-ad-draft` through
`MetaAdDraftPreviewer`, under `creativeAddCallTimeout` and behind `META_AD_DRAFT_PREVIEW_ENABLED`. It needs
an approved brief and writes nothing to LFX.


## LinkedIn audience read (`connection_linkedin_audience.go`, LFXV2-2665)

`GetLinkedinAdsAudience` (`GET .../linkedin-ads/audience`) is the LinkedIn sibling, kept in its own
file together with its capability (`LinkedInAudienceReader`) and
`Orchestrator.ReadLinkedInAudienceInsights`, so `orchestrator.go` is untouched. Same order as the
Meta read: system scope refused (404); `resolveLinkedInAudienceWindow` accepts only the LinkedIn
metrics read's five windows (`today`, `last_7_days`, `last_30_days`, `this_month`, `last_month`),
defaults to `last_30_days` and answers anything else with the fixed 400
`linkedInAudienceWindowMessage`; backend check; then the capability assertion (absent →
`ErrKeywordInsightsUnsupported`, 400) and the shared `readScopedAudience` (empty scope → 200 empty,
LinkedIn not contacted). No `AudienceEnabled` gate — LinkedIn has no metrics flag. Errors go through
`classifyInsightsErrorFor` with the `linkedInAdsAudienceInsights` descriptor; no new arm was needed
(the scope 409s, account mismatch and connection-state arms already exist). `approximate` is always
`true` on the wire. Tests: `linkedin_audience_test.go`. See
[LinkedIn Audience Insights](../architecture/linkedin-audience-insights.md).

## Create-time bidding at the service (LFXV2-2665)

`CreateCampaigns` runs `refuseUnsupportedBidding` (`create_bidding.go`) before the preflight: a
`bidding` object under the config of a selected platform that does not implement it —
`googleAdsConfig` only — is a 400 naming `googleAdsConfig.biddingStrategy` and
`googleAdsConfig.cpcBid` (#156), rather than being
silently dropped by the Google decoder (no Google code changed). The lane platforms' own
`bidding` refusals arrive through `Orchestrator.PreflightCreate` as `ErrCreateConfigInvalid` (400).
`campaignResult` returns the row's `bidding_strategy` and `max_cpc_bid` (absent when not
recorded), and since #712 its `budget_amount` and `budget_type` as a pair (`budgetResult`: both,
or neither when either column is NULL). `UpdateCampaignBid` is unchanged: it still decides on what the platform reports, so a
campaign created manual passes its adapter's guard and one created automatic is refused 409.

## Omitting a stored config field is refused (issue #300)

PUT on a connection is a full replace, and each `Update<Provider>` adapter rebuilds
`ProviderConfig` from the payload alone, so an OPTIONAL key the caller left out used to be written
as `""` over whatever was stored. For Reddit that cleared `conversion_pixel_id`, which Reddit
requires on every campaign create, so a label-only edit disabled campaign creation for the project
while answering 200.

`updateConnGuarded` (`connection_handler.go`) keeps the full replace for every field a caller
SENDS and refuses only clearing by omission. Each adapter passes its optional keys as an
`optionalConfig` (`map[string]*string`, the payload pointers as decoded: nil means omitted or JSON
null). When any is nil, the handler reads the current row and:

- answers **412** if the row is not at the `If-Match` version, so neither guard judges a row the
  caller did not see. This check comes before both the force-system guard and the omission guard,
  so a stale `If-Match` is 412 whichever guard would otherwise have answered 400. `repo.Update` is itself conditioned on that version, so a writer that moves
  the row after the read makes the write fail with 412: the guard adds no race window and needs no
  extra lock;
- answers **400** naming every omitted key that has a non-empty stored value (`config.<key>`,
  sorted), telling the caller to resend the value or send `""` to clear it. Nothing is written.

An omitted key with nothing stored passes, since `""` over `""` changes nothing. A body that sends
every optional key performs no read, so a full body keeps the single-statement path. The read is
shared with the force-system guard when that applies.

`TestClearGuardProviders_CoverEveryConfigKey` requires every opted-in provider's Required plus
guarded keys to equal `Provider.ConfigKeys()`, with LinkedIn and Google Ads the only providers
outside the table, so a new optional key cannot be added without being classified.

Guarded keys, verified against the Required lists in `design/connection.go`:

| Provider | Optional keys guarded | Not guarded (Required) |
| --- | --- | --- |
| Meta Ads | `app_id` | `page_id` |
| Reddit Ads | `conversion_pixel_id` | |
| X / Twitter Ads | `as_user_id` | `funding_instrument_id` |
| Microsoft Ads | `customer_id` | |
| HubSpot | `portal_id`, `sender_email`, `sender_name`, `brand_kit` | |
| LinkedIn Ads | none | `org_id` |
| Google Ads | none yet | |

Google Ads is not opted in (`login_customer_id` still clears on omission). Opting it in is one
line: call `updateConnGuarded(ctx, m, p.IfMatch, optionalConfig{"login_customer_id":
cfg.LoginCustomerID})` instead of `updateConn`. X's `as_user_id` Pattern became `^([0-9]+)?$` so an
explicit `""` can clear it; with the old `^[0-9]+$` a declared identity could not be cleared at all
once omission was refused. The rule is in each guarded attribute's description (`keepOnUpdate` in
the design), so it reaches the generated OpenAPI. `account_id` and `label` are not
provider-config keys and keep the plain full-replace behaviour.

## Dispatch failure reasons in the job result (`dispatch_failure.go`, issue #208)

`dispatchPlatform` used to set every failed platform's `PlatformResult.error` to
`"platform campaign creation failed"`, logging the real cause and then dropping it. It now
calls `DispatchFailureMessage(p, derr, preCreate)`, which says WHY without quoting the error:

- `preCreate` is the orchestrator's own claim verdict (`dispatchErrIsPreCreate(derr) &&
  campaign == nil`), computed once and shared by the claim and the message, so the two cannot
  disagree. A retained failure (something may exist) is never reported as a refusal or a
  connection class, even if the chain has one. Its default is **could not be confirmed**, with
  the upstream HTTP status when the chain carries one, followed by `; <reason>` when
  `domain.UpstreamReason` admits one (#886: a LinkedIn creative refused after its campaign exists
  names LinkedIn's code and field) — but since the create-outcome carrier
  (below) a retained google-ads failure that the dispatcher CLASSIFIED says which state the
  account is in instead, because "something may have been created" is simply wrong for most of
  them: a budget-name collision created nothing at all, and a budget created then a campaign
  definitely refused is a known state, not an unknown one.
- `domain.UpstreamCreateOutcome(derr)` (`domain/dispatch_failure.go`) reads a
  `UpstreamCreateOutcomeCarrier` — the POST-request counterpart of `PreflightRefusal`, a
  separate type because `PreflightRefusal`'s contract is that it wraps only a refusal raised
  BEFORE the first upstream request, so reusing it would make "nothing was created" claims
  about requests that were sent. Its six tokens are service-authored constants
  (`budget_name_taken`, `campaign_name_taken`, `budget_created_campaign_refused`,
  `budget_created_campaign_unconfirmed`, `campaign_created_setup_incomplete`,
  `create_unconfirmed`), and this function **switches** on the token to pick one of five fixed
  sentences — it never formats the token into a message, so #208's rule holds whatever the
  carrier holds, and an unrecognised token can only fall through to the status/unconfirmed
  wording. `create_unconfirmed` deliberately has no sentence of its own: it means exactly what
  that fallback already says. Each sentence claims only what its token's evidence supports:
  `campaign_created_setup_incomplete` says the setup could not be CONFIRMED rather than that it
  is unfinished, because the cascade's last mutate can answer 2xx with a body this client
  cannot read (`pmax_creative.go`, `demandgen_creative.go`) and the step did commit — the id
  proves the campaign exists, not that its setup stopped short. Only `internal/dispatch`'s
  google-ads adapter tags today (`withCreateOutcome`, classified by `googleads.CreateOutcome`);
  every other provider reaches the unchanged wording, pinned by
  `TestDispatchFailureMessage_UnclassifiedOutcomeIsUnchanged`.
- On the pre-create path the arms follow `classifyDiscoveryError`'s order: service defect → LF
  system connection missing → no connection (`ErrConnectionAbsent`) → decrypt fault → LF
  system / own connection unusable (with the `unusableConnectionReason` token) → a
  `domain.PreflightRefusal`, **echoed verbatim** → token refresh failed
  (`domain.TokenRefreshFailure`, unless the chain is `context.Canceled`/`DeadlineExceeded`:
  a cancelled refresh says nothing about the credential and falls through) → an upstream
  status (`domain.UpstreamStatusCarrier`, status only): "refused the request (HTTP n) before
  anything was created" for a 4xx, or "answered HTTP n before anything was created (a retry
  may succeed)" for a 5xx or 429. The status may come from a read that preceded the create,
  so neither sentence says the create was refused. When the client also implements
  `domain.UpstreamReasonCarrier` (Reddit's `apiError`, #703; Google Ads' `apiError` when the
  body carried a policy refusal, #833; LinkedIn's `apiError`, its envelope's `code`,
  `serviceErrorCode` and input-error codes and field paths, #886), the reason follows the status, as
  `(HTTP n; <reason>)` on the 4xx sentence and `HTTP n (<reason>)` on the 5xx/429 one, only if
  `domain.UpstreamReason`'s shape check passes → the generic string.
- The connection arms precede the refusal arm so that a chain carrying credential-derived text
  can never be echoed, even if someone wraps it as a refusal.

The message is the only change. Claim release/retention, the retained row's status and the
job's aggregate status are decided before it runs. `TestOrchestrator_PreCreateFailureLogsAClassifiedReason`
now asserts that the job result carries `(reason: account_not_selected)` and not the error text.
Google Ads reaches the generic classes on the PRE-CREATE path (connection, unconfirmed,
fallback); its client errors still carry no `PreflightRefusal`. On the retained path it is now
the one provider that says more than "could not be confirmed": its `*apiError` implements
`domain.UpstreamStatusCarrier` (see [internal/dispatch](internal-dispatch.md)), so the status
sentence is reachable for it at all, and the dispatcher tags the failure with a create-outcome
token that selects one of the five fixed sentences above. The `campaign_created_setup_incomplete` sentence
alone also carries `; <reason>` when the chain implements `domain.UpstreamReasonCarrier` and
`domain.UpstreamReason`'s shape check passes (#833): a Display ad Google refused on policy reads
"…; Google Ads policy refused headline 2 [TOPIC]", field names and topic identifiers only.

### The survey delivery surface

`emailstage` owns two stage taxonomies, not one. `Names()`/`Templates` are the event surface's six
lifecycle stages; `SurveyNames()`/`SurveyTemplates` are the survey surface's four stages
(`Survey Promo`, `Survey Reminder`, `Survey Closing`, `Report Promo`), added with migrations
`000052` and `000053`. They are deliberately separate
maps: pooling them would admit `(email, "Survey Promo")` and `(survey, "Final Countdown")` — pairs
that occupy a real slot in the brief's unique key while naming an identity no generator can serve.

`briefIdentityPairProblem` is the HTTP-edge copy of the column's pair CHECK and judges the two
together rather than each alone. `generate-email-copy` never learns a brief's delivery type, so the
STAGE selects the map: `emailstage.IsSurveyStage` routes to `ResolveSurvey`, and without that a
survey stage would resolve against the event templates and return Registration Push copy under
a 200.

A survey brief's facts come from `event_details.sourceText` — the survey instrument or report text
the operator pasted — rendered into the prompt's facts block as `Source document` and bounded by
`maxFactSourceTextRunes`. Its call-to-action destination is the brief's own `url`, which is the
promoted asset, so it flows through `resolveRegistrationURL` unchanged. The prompts are ported from
the LF Research survey/report tool and reproduce its specification verbatim, including the 100-word
body cap and the anti-invention rule.

The three participation stages (`Survey Promo`, `Survey Reminder`, `Survey Closing`; not `Report
Promo`, which collects nothing) close with the research team's PRIVACY / VISIBILITY / QUESTIONS
block. The text is `emailstage.SurveyDisclosureHTML`, copied character for character from the team's
signed-off copy docs, and `emailstage.HasDisclosure(stage)` says which stages carry it. The prompt
embeds the block and asks for it unchanged, with an explicit exception so the anti-invention rule does
not delete it, but a prompt is not a guarantee: the first live generation paraphrased it under a
heading of its own and dropped the Privacy Policy link. So it is also put on the copy in code, on
BOTH generation paths, which do not share a parser. `GenerateEmailCopy` calls `ensureSurveyDisclosure`
(`email_survey_disclosure.go`) after the parse and styles the block with `styleEmailBodyHTML`;
`generateWizardVariant` calls `ensureWizardSurveyDisclosure` on each variant's blocks and sanitizes it
with `sanitizeWizardHTML`. Both remove every `rich_text` block that reads as a disclosure
(`isSurveyDisclosureHTML`, matched on the text as a reader sees it -- tags dropped, entities decoded:
it carries a phrase from any of the block's three parts -- "personally identifiable", "privacy
policy", "shared with all survey participants", "zenodo", `research@linuxfoundation.org` -- or it
LEADS with a block whose whole text is one of the block's headings, such as `<h3>VISIBILITY</h3>`.
A whole heading, never a first word, so survey copy that opens "Questions about..." is kept) and
append the approved block as the last one, so the result is the same whether the model paraphrased
it, copied it, omitted it or wrote it twice, and a second run changes nothing. A block is removed
whole: a model that folded another paragraph into its disclosure section loses that paragraph too,
which is why the replaced count is logged. The approved block never counts as the email's message: the
usable-copy check skips it, so a response whose own body was empty, or was removed whole as a disclosure,
is refused (503) rather than answered with a privacy notice alone; the wizard applies the same rule and
requires a non-blank `rich_text` block of the model's own, because a button alone renders as a body.

### The newsletter delivery surface

`newsletter` is a fourth `delivery_type` (migration `000060`), for one issue of a brand's recurring
HubSpot newsletter. `emailstage` gains a third taxonomy with a single stage, `Newsletter`
(`NewsletterNames()`/`NewsletterTemplates`/`ResolveNewsletter`/`IsNewsletterStage`); issues are told
apart by `event_slug`, not by stage. `briefIdentityPairProblem`, `deliveryChannelKind` (it rides the
email channel) and `resolveStageTemplate` all gained the newsletter arm.

A newsletter brief's facts are the operator's notes in `event_details.sourceText`, rendered as
`Source document` exactly as a survey's are. Its style reference is NOT the automatic most-recent
lookup: `event_details.referenceEmailIds` carries the brand's previous issues the operator chose
(from `get-audience-brand-newsletters`), and `EmailReferenceSource.BuildReferenceBlockFromIDs`
reads those, in order, with the FIRST as the structural template. Like `BuildReferenceBlock` it
REFUSES the shared LF connection: the brief's brand and ids are both caller-written, so on a portal
every project shares they prove nothing about ownership, and a project could otherwise name another
brand and have that brand's issue put in the model prompt. On the shared connection the copy is
written from the notes alone, without the previous issues' structure and voice (staging still
clones the previous issue in HubSpot). On the project's own connection each email still passes a
gate before its body is read: it must be an issue the brief's brand (`event_details.newsletterBrand`)
SENT, which is what the picker lists (`dispatch.IsSentBrandIssue`, passed to
`NewEmailReferenceSource` by `internal/container` because `service` cannot import `dispatch`; a
constructor argument so the wiring cannot be dropped silently). A draft, an automated email or a
non-newsletter email is skipped with a warning; no brand or no gate reads nothing. The ids are
honoured only on a newsletter brief; any other brief keeps the automatic lookup. The newsletter
prompt keeps facts to the notes and takes only structure and voice from the past issues.

`generate-email-copy` picks its prompt from the stage, and its `stage` parameter is optional. A
newsletter brief never takes the frozen legacy event prompt for want of one: `emailCopyStage`
resolves a newsletter brief to a newsletter stage whatever the caller sent (the requested stage when
it is one, else the brief's stored stage, else the surface default), so the notes reach the prompt
and the link rule runs. The rule runs the other way too: `Newsletter` sent for an event, survey or
paid brief is an unrecognised stage for that surface and resolves to Registration Push, so the
stored delivery/stage pairing cannot be bypassed from the query string. Every other value is kept as
given.

A completed HubSpot row whose draft is gone upstream is retired so the brief can stage again
(`retireIfGoneUpstream`). Two creates can both see that row and both confirm the draft is gone; the
one whose delete then fails as not-found, a stale version or a write in progress has lost a race,
not met doubt, and must not report the deleted draft's id as a reuse. It reads the slot again and
answers from what is there: empty (`retireFreed`, claim it; the single-flight claim lets one
through), a different completed draft (`retireReplaced`, reuse the winner's), or an unfinished row
(`retireInFlight`, skipped with a retry message). Only when the same row is still the live one does
the fail-safe reuse stand.

Three things are particular to how a newsletter's copy is generated (`email_copy.go`):

- **The notes keep their lines.** Every other source document is collapsed to one line
  (`factText`), which made eight items read as one run-on sentence with eight addresses in it.
  `newsletterFactsBlock` renders the notes one item per line (`factLines`, each line marked and
  indented so none starts at the margin the labelled fact lines start at), and falls back to the
  collapsed form when the per-line markers would not fit the bound, so the notes are never what
  the block leaves out.
- **The prompt says where links come from.** The shared link rules send a button to the
  Registration URL and inline links to the four labelled event URLs, and say to write plain text
  when none is given; a newsletter brief gives none, so read alone they ask for an issue with no
  links. `newsletterLinkRule` is appended to the system prompt for the newsletter stage and names
  the rules it replaces. The user prompt also drops the `Location:` and `Dates:` lines, which a
  newsletter printed as a blank and as "Date TBD".
- **The rule is enforced on the answer.** `enforceSourceLinks` (`email_source_links.go`) keeps an
  anchor's `href`, and a button's `url`, only when the address is one the notes carry. The
  comparison is on the whole address (`normalizeLinkForMatch`: scheme and host lower-cased, an
  empty path read as "/", and the query in `httpURL`'s sorted encoding, because every anchor is
  sanitised through `httpURL` first and that sorts its parameters), not its host: a host rule passes an invented path on a real site,
  which is the link a model writes when it wants one. A trailing slash, the query and the
  fragment all count: "/report/" can be a different page from "/report", "?file=reports/" a
  different resource from "?file=reports", and an invented "#section" sends the reader somewhere
  the operator did not choose. A link that differs in any of them loses its anchor. Trailing
  punctuation in the notes is read as prose ("see https://example.org/x.") except inside "<…>" or
  quotes, where it is the address's own: trimming it there would vouch for a shorter address the
  notes never gave. An anchor whose tag carries more than one `href` is never kept: a kept tag is
  written back from its raw bytes, and which `href` a mail client follows is its parser's choice. A removed link keeps its words, the issue
  is still returned, and the count is logged.

Tests: `email_source_links_test.go`.

### The send workflow (`CreateSendWorkflow`)

`send_workflow.go` turns an already-staged series into ONE disabled HubSpot workflow by cloning a
source workflow (`hubspot.Client.CloneFlowWithEmails`): each send step gets a brief's staged draft
(the campaign row's platform id, in `brief_ids` order), each wait-until-date step optionally a new
date. Enrolling a list in that workflow IS the send on this path — a workflow's send step does not
use the draft's own recipient or suppression settings — so `seriesAudience` reads each brief's
newest HubSpot audience exactly as the wizard does (`resolveWizardAudience`: newest decides, must
be built, every include list counts) and refuses unless every brief carries the same send lists,
suppressions and portal. The audience then runs the same send-time checks staging and
`SetWizardSendList` run before `SetSendList`: `assertWizardPortal` and
`wizardStandingCoversSendList` (the standing-suppression check, #396). The workflow enrolls every
send list (an OR of IN_LIST branches, replacing the source's enrollment) and adds the audience's
suppression lists to the source workflow's own. A brief with no built audience is refused rather
than falling back to the source's enrollment, which would send to the SOURCE campaign's audience.
The suppression and standing checks run in the clone's `BeforeCreate` hook, against the merged set
the workflow will actually apply (the source workflow's own lists included). Each draft must be
FULLY staged (`isReusableCampaign`) and its campaign result's `portalId` must equal the audience's
portal. `send_dates` must be after today (`s.now()`, UTC) and strictly increasing, and are required
for every dated step. `mapFlowCloneErr` maps `hubspot.ErrFlowStepCountMismatch` and
`ErrFlowShapeUnsupported` to 409, and a 404 on the deployment's default workflow to a 409 naming
`SURVEY_SEQUENCE_WORKFLOW_ID`.

On the shared LF connection (`fromSystem`), `CreateSendWorkflow` copies only the deployment's own
survey workflow (`SURVEY_SEQUENCE_WORKFLOW_ID`, or the in-code default): a workflow id is
portal-wide there, so a caller-named one could be another project's, and is a 409 telling the
caller to connect the project's own portal. This is the same boundary the wizard draws for
cross-turn ids on the shared row.

The email wizard resolves a brief's stage through `resolveStageTemplate` (`IsSurveyStage` →
`ResolveSurvey`, else `Resolve`) at every turn that reads it — plan, generate (stage prompt) and
clone (draft name) — as `generate-email-copy` does, and carries a survey brief's
`event_details.sourceText` into its prompt facts as a fenced `Source document`, bounded by
`maxFactSourceTextRunes`.

The wizard does not take a newsletter brief. Its clone step writes with `hubspot.ApplyEmailContent`
(one rich-text block replaced, events UTM tagging applied), which on a newsletter would leave the
previous issue's other items in the draft and mislabel its clicks. `refuseNewsletterWizard` answers
`400` at session start and wherever a session's brief is loaded; a newsletter issue is staged by the
dispatcher (`applyNewsletterContent`).

A survey's `event_details.sourceText` is never cut silently: `sourceTextTooLong` refuses one past
`maxFactSourceTextRunes` with a 400 naming the field and the limit, at brief create and replace
(`eventDetailsSourceTextTooLong`) and again at `generate-email-copy` and the wizard's generate step.
For a survey stage the wizard's reference variant also carries the stage's `ContentPrompt`, so
both variants are written to the survey specification.

**Targeting update (#666).** `BriefService.UpdateCampaignTargeting` (`brief_targeting.go`, backing
`PATCH .../campaigns/{id}/targeting`) is `UpdateCampaignBid`'s twin: If-Match, toggleable or
`created_degraded` rows only, claim, `Orchestrator.WriteCampaignTargeting` (optional
`TargetingWriter`, `ErrTargetingUnsupported` → 400, op `write_targeting`), then `ReplaceCampaign`
with the snapshot the adapter recorded, worked on a copy so a refusal leaves the loaded row as
found. `TargetingUpdateMarketingOpsInputs` names segment facets (`audienceMatchingSegments`,
`dynamicSegments`) in any clause or in exclude; any of them takes `requireGlobalMarketingOps`
before the row is loaded (403/503). A credential-decrypt failure is logged against `credentialOwnerProject` with
`requested_by_project_id` beside it and no error text, as the bid and budget handlers log it.
Since #903 it also takes `reddit_targeting` for Reddit rows (`targetingPayloadShape`: LinkedIn's
`targeting` plus `geo_targets`, or `reddit_targeting`, never both; `reddit_targeting` on a non-Reddit
row → 400), passed on as `TargetingChange.Reddit`; an adapter refusal carrying
`TargetingUnwritableReason` is a 409 in the adapter's own words.
Since #981 it also takes `meta_targeting` for Meta rows: exactly one of the three shapes (else 400),
`meta_targeting` on a non-Meta row → 400, passed on as `TargetingChange.Meta`.
`MetaTargetingUpdateMarketingOpsInputs` is its own `global_marketing_ops` check, before the row is loaded,
when either custom audience list is named, an empty list included.
Since #912 `GetCampaignTargeting` also reads Reddit rows: a readback with `Reddit` set renders through
`redditTargetingReadbackResult` (`reddit_targeting` only, each member's `*_editable`; `editable` and
its reason are the dispatcher's, true when any member is; the row-status check
`rowTargetingNotEditable` makes every member not editable). A Reddit row skips the
global_marketing_ops check, because `UpdateCampaignTargeting` applies none to `reddit_targeting` (its
checks are over LinkedIn's `targeting` and Meta's custom audience lists).
`geo_targets`, `location_facet` and `targeting` are optional in the schema since then, and a LinkedIn
response is byte-identical (`TestGetCampaignTargeting_LinkedInResponseBytesUnchanged`).
`targetingReadError` maps an adapter refusal carrying `TargetingRejectedReason` to 400 and
`TargetingUnwritableReason` to 409 in the adapter's words, and a Reddit read failure to a 503 naming
Reddit; LinkedIn's arms are unchanged.

**Targeting readback (#851).** `BriefService.GetCampaignTargeting` (`brief_targeting.go`, backing
`GET .../campaigns/{id}/targeting`) loads the row, then runs `requireGlobalMarketingOps` (403/503) on
every row whose platform is not Reddit (deny by default: LinkedIn and unsupported platforms alike),
before anything resolves credentials or reads the platform, then `Orchestrator.ReadCampaignTargeting` (optional `TargetingReader`,
`domain.ErrTargetingReadUnsupported` → 400, op `read_targeting`) and returns the readback with the row's
version and ETag for the update's If-Match; a row the update refuses for its status (provisioning,
needing reconciliation) is reported not editable. Errors map as `GetCampaignSettings`' do, plus
`domain.ErrTargetingUnreadable` → 409. Nothing is written.

**End-date update (#873).** `BriefService.UpdateCampaignSchedule` (`brief_schedule.go`, backing
`PATCH .../campaigns/{id}/schedule`) is `UpdateCampaignTargeting`'s twin without a role check (it names
no ad-account resource; the route's `campaign_manager` rule applies, as for budget and bid): If-Match,
a non-empty `end_date`, toggleable or `created_degraded` rows only, claim,
`Orchestrator.WriteCampaignSchedule` (optional `ScheduleWriter`, `ErrScheduleUnsupported` → 400, op
`write_schedule`), then `ReplaceCampaign` with the `end_date` and snapshot the adapter recorded, on a
copy. A refusal carrying `ScheduleRefusalReason()` answers with that sentence (400 for
`ErrScheduleRejected`, 409 for `ErrScheduleUnwritable`); unconfirmed holds the claim for the cooldown.

**Ad Strength (#768, `brief_ad_strength.go`).** `GetCampaignAdStrength` loads the
(project, brief, campaign) row and refuses any platform but Google Ads with a 400 before the
orchestrator runs. It then calls `Orchestrator.ReadCampaignAdStrength`:
- an unprovisioned row gets `ErrCampaignNotProvisioned`;
- `AdStrengthReader` is type-asserted, and a dispatcher without it gives
  `domain.ErrAdStrengthUnsupported`;
- the call uses the metrics timeout and is instrumented as `read_ad_strength`.

`classifyAdStrengthError` follows `GetCampaignSettings`'s arm order, and its default is a 503
with no platform text. Both arrays are always serialised, as `[]` when empty.

## Email configuration (`email_config*.go`, natural-language email Phase B)

`BriefService` implements the five email-configuration methods (get, resolve, validate, approve,
stage) over `domain.EmailConfigRepository`, bound with `SetEmailConfigBackend(repo, audiences)`
from `bindBriefLiveBackends` on both startup paths. `audiences` is `EmailConfigAudiences`, which
`*AudienceExploreService` satisfies: its explorer is fetched per call (`EmailConfigExplorer()`),
because on the cold-start path it binds after the brief service, and its
`AttachExistingAudience` records the audience at stage. HubSpot reads go through the wizard's
resolver (`wizardHubSpotClient`). `emailConfigResolver` turns the merged stated input into the
configuration plus `missing[]` questions; the mandatory suppressions are recomputed from the
standard rows on every resolve and have no input field. Validate reuses
`wizardStandingCoversSendList`, `resolveWizardAudience` + `assertWizardPortal` and the
orchestrator's `PreflightCreate` / `PreflightCreateBrief` on `emailConfigCreateConfig`, the same
config stage sends. Stage claims the row before any HubSpot write, then calls the attacher and
`CreateCampaigns`, and releases the claim on failure. `DeleteBrief` scrubs the configuration with
the wizard sessions. See [Email configuration](../architecture/email-configuration.md).

## Retry reach for the Display resume (#898)

A failed Display create (its ad refused, #833) leaves a `pending` row holding the campaign id,
claimed by the failed job. A plain retry claims the same slot version, loses to that row and
used to answer "reconciliation required" without dispatching. `dispatchPlatform` now asks the
dispatcher first (`RetainedPartialResumer.ResumesRetainedPartial`); only the Google Ads dispatcher
says yes, for a Display config with `GOOGLE_ADS_DISPLAY_RESUME_ENABLED` exactly `"true"` and a
`pending` row holding a campaign id. `reclaimRetainedPartial` then calls
`ReclaimRetainedPartial`, which under the slot lock and a row lock moves the row's `job_id` to
the retry's job when the row is unchanged and its job has finished (terminal or pruned, the rule
`abandon-campaign` uses), and changes nothing else. The retry dispatches holding that row, at the
same slot version and labels, so the resume's identity label still matches.

Every dispatch context also carries `model.WithDispatchCampaignReservation`, a closure over
`ReserveDispatchCampaign` for this job's claim. The Display resume calls it before its first
write: the campaign it found is bound to the claim under adoption's uniqueness rule, so a campaign
another brief has adopted is refused with nothing sent, and on a reclaimed row (which already
holds its id) any other campaign is refused. A reclaimed dispatch also carries
`model.WithDispatchResumeCampaign` (the row's campaign id): the Google Ads create then only
finishes that campaign, refusing before any write when the account no longer holds it (it would
otherwise create a new campaign the row cannot record) or holds another one. Should a dispatcher
still return another campaign, the row is kept and the job names that campaign as untracked.

On a reclaimed row the orchestrator never releases the claim (the row is the record of a campaign
that exists) and records a result only when it names the row's own campaign. A retry that writes
nothing, fails before any call or returns no campaign leaves the row exactly as it was, with only
its claim (and `updated_by`) moved; the job names the campaign, keeps the attempt's own failure
classification (a connection fault is logged by its reason token, not its cause) and carries the
dispatcher's `Resume not attempted` steps as warnings. The orchestrator remembers a successful
reservation: when the dispatch then records an id-less partial on a fresh claim (a Display resume
whose context ended after the reservation and before its first write), the row keeps the reserved
id, so the binding holds and a later retry can reclaim it; the outcome stays the dispatcher's. A resume that adds the ad saves the ad id on the
row as any success; one that stops again records the new partial. With the flag off nothing is
asked of the repository and the job result is byte for byte what it was. Pinned by
`orchestrator_resume_retry_test.go` and the live `TestLiveReclaimRetainedPartial` and
`TestLiveReserveDispatchCampaign`.

## Reddit per-entity levers (`reddit_entity_status.go`, cs#900)

`ToggleRedditAdGroupStatus` and `ToggleRedditAdStatus` serve `toggle-reddit-ad-group-status` and
`toggle-reddit-ad-status` through the optional `RedditEntityStatusToggler`
(`Orchestrator.ToggleRedditEntityStatus` under `toggleCallTimeout`, upstream ops
`toggle_reddit_ad_group_status` / `toggle_reddit_ad_status`). Both answer 400 first unless
`REDDIT_ENTITY_STATUS_ENABLED` is exactly `"true"`, then run `runPauseLever` as `ToggleMetaAdStatus` does
(If-Match, claim, cooldown after an UNCONFIRMED write). The record is the row's
`userPausedAdGroupIds` / `userPausedAdIds` (`model.WithRedditUserPausedEntity`, sharing
`withPausedIDList` with Meta's per-ad record), driven by `redditEntityPauseRecord` through the Meta
levers' `writeMetaAdSetRecord` / `settleMetaAdSetRecord` / `withdrawMetaAdSetRecord`. Every entity
the lever accepts is one the campaign cascade addresses, so every pause is recorded. `metaLeverNoun`
gained `platform`, so the shared fixed messages say "Reddit" for these levers and still "Meta" for
Meta's. It also gained `noListRead`: Reddit had no ad-group or ad list read when the levers shipped, so its
recovery advice (`recordAdvice`, `errUnconfirmed`, `errClaimLost`, the settle-failure 503) tells the
caller to re-read the campaign for an ETag and repeat the call (`repeatCallAdvice`), whose 200
reports `deliberately_paused`, and since cs#911 names `list-reddit-campaign-entities` as the
alternative (kept on purpose: that read is gated); Meta's wording is unchanged. `classifyRedditEntityError` maps the Reddit sentinels (`ErrRedditEntityInvalid` 400;
`ErrRedditEntityNotRecorded`, `ErrRedditEntityNotInCampaign`, `ErrRedditEntityUnwritable`,
`ErrRedditEntityStatusChanged` 409) and the connection errors. The optional `expected_status` (#910)
is passed to the toggler as `expected` (empty when omitted; anything but `ACTIVE`/`PAUSED` is 400
before the claim). The toggler compares it with its pre-write read BEFORE `beforeWrite`, so a
mismatch reaches the service with no record written (`intentRecorded` false, no version bump) and
nothing sent, and `classifyRedditEntityError` answers 409 telling the caller to re-read
`list-reddit-campaign-entities`. It stops "Hold paused" (PAUSED on an entity read as PAUSED) and
"Clear LFX pause" (ACTIVE on one read as ACTIVE), meant only to set or clear the record, from
becoming real Reddit writes when the entity changed in Reddit Ads Manager after the read. A failed
or unrecognised read keeps its own answer (503). The 200 carries `deliberately_paused`, the record after the call.
`ToggleCampaignStatus` maps `ErrRedditHeldAdGroupActive` / `ErrRedditHeldAdActive` to 409, and a held
entity reported under another campaign (`ErrRedditEntityNotInCampaign`) to a 409 advising to recreate
the campaign: its status endpoint refuses that entity for the same reason, so it cannot clear the
record (#910). When recording a deliberate pause before the write fails with `ErrPreconditionFailed` or
`ErrNotFound` (the row changed or was deleted concurrently), the answer is a 409 and nothing is sent to
Reddit; any other DEFINITE recording failure is a 503, also with nothing sent. When the record write's
own outcome is unknown (`errMetaAdSetRecordUnknown`), the pause is still sent (pausing never spends) and
the record is settled after Reddit answers, so a 503 on that path can follow a change Reddit applied:
read the entity before retrying. All of this is documented on the two levers' design descriptions (#910).

## Reddit ad creative lever (`reddit_ad_creative.go`, cs#945)

`ChangeRedditAdCreative` serves `change-reddit-ad-creative` through the optional
`RedditAdCreativeChanger` (`Orchestrator.ChangeRedditAdCreative` under `toggleCallTimeout`, upstream
op `change_reddit_ad_creative`). It answers 400 first unless `REDDIT_AD_CREATIVE_UPDATE_ENABLED` is
exactly `"true"`, then takes If-Match and the claim like the status levers (a toggleable or
`created_degraded` campaign with a platform campaign id). It records nothing new: on success, only
when the row's `variantAds` records the ad (`model.WithRedditVariantAdPost`) is that entry's
`postId` moved to the new post with one `ReplaceCampaign`; otherwise the claimed version is verified.
A failed write after Reddit applied the change is a 409/503 that says the creative WAS changed; a
`ReplaceCampaign` whose commit was not acknowledged (`domain.ErrWriteOutcomeUnknown`) may have
landed, so its 503 says the record and the ETag may or may not have moved and sends the caller to
re-read the campaign for a fresh ETag rather than repeat the change.
`redditAdCreativeWriteErr` answers a `model.RedditAdCreativeWriteError` with a 503 naming the new
post (the ad still shows its old post, or may — then the claim is held for the cooldown);
`classifyRedditAdCreativeError` maps the rest, an `ErrRedditAdCreativeInvalid` 400 carrying the
refusal's operator message.

## Reddit entity list (`reddit_entity_list.go`, cs#911)

`ListRedditCampaignEntities` serves `list-reddit-campaign-entities` (`GET
…/campaigns/{id}/reddit-entities`) through the optional `RedditEntityLister`
(`Orchestrator.ListRedditCampaignEntities` under `metricsCallTimeout`, upstream op
`list_reddit_entities`). A pure read: no If-Match, no claim, nothing written. It answers 400 first
unless `REDDIT_ENTITY_STATUS_ENABLED` is exactly `"true"` (the levers' flag), 404 for a missing row,
400 for a platform whose dispatcher has no lister, then `classifyRedditEntityListError` maps a fault
of the whole read (stored id, provenance, connection) as the levers do, with read wording and no
upstream text. The ETag is the row version read before Reddit is contacted, the one its
`deliberately_paused` values come from, so the UI can pass it to the levers as If-Match.
`redditCampaignEntity` renders `configured_status` only on a `read` entry and never Reddit's name
on a `conflict` one, and reports `targeting` only as `communities` or `keywords`.
`logRedditEntityListFaults` logs every entry that is not `read` (kind, id, read state, reason and a
`safeErrSummary` of the entry's `Err`; never Reddit's name), and any `unknown` entry records the
`list_reddit_entities` upstream call as an error, so a Reddit outage that still answers 200 is
visible; a `conflict` is logged but recorded ok, since Reddit answered.

## LinkedIn per-creative pause/resume (`linkedin_creative_status.go`, cs#982)

`ToggleLinkedinCreativeStatus` serves `toggle-linkedin-creative-status` behind
`LINKEDIN_ADS_CREATIVE_STATUS_ENABLED`, with the Reddit per-entity lever's If-Match, claim, cooldown
and record contract and the same record machinery (`writeMetaAdSetRecord`, driven by
`linkedInCreativePauseRecord`; the noun `linkedInCreativeLeverNoun`, `noListRead`). The record is the
row's `userPausedCreativeIds` (`model.WithLinkedInUserPausedCreative`). `classifyLinkedInCreativeError`
maps the dispatcher's sentinels, the in-review refusal to a 409. `toggleCampaignStatus` maps the
held-creative refusals of a LinkedIn ACTIVATE to 409.

## Google Ads per-ad pause/resume (`google_ad_status.go`, C17 #1021)

`ToggleGoogleAdStatus` serves `toggle-google-ad-status` behind `GOOGLE_ADS_AD_STATUS_ENABLED`, with the
LinkedIn creative lever's If-Match, claim, cooldown and record contract and the same record machinery
(`writeMetaAdSetRecord`, driven by `googleAdPauseRecord`; the noun `googleAdLeverNoun`, whose list
read is `list-google-ads`). The record is the row's `userPausedAdGroupAdIds`, composite
`{adGroupId}~{adId}` keys (`model.WithGoogleUserPausedAd`). The 200 carries
`ad_group_left_without_active_ad` and a `warning` when the ad group serves nothing after the call.
`ListGoogleAds` serves `list-google-ads` (not gated) with each ad's `deliberately_paused` and the row
ETag. `classifyGoogleAdError` maps both; `toggleCampaignStatus` maps the held-ad refusals of a Google
ACTIVATE to 409.

## Google Ads per-ad-group pause/resume (`google_ad_group_status.go`, C17 #1111)

`ToggleGoogleAdGroupStatus` serves `toggle-google-ad-group-status` behind
`GOOGLE_ADS_AD_GROUP_STATUS_ENABLED`, with the per-ad lever's If-Match, claim, cooldown and record
contract (`googleAdGroupPauseRecord`, the row's `userPausedAdGroupIds`). A `created_degraded`
campaign may only pause. The 200 carries `campaign_left_without_active_ad_group` and a warning, or a
warning when a resumed group has no enabled ad. `classifyGoogleAdGroupError` maps the group's own
refusals and hands the rest to `classifyGoogleAdError`. `list-google-ads` reports
`ad_group_deliberately_paused`; `toggleCampaignStatus` maps the held-group refusals to 409.

## Google Ads ad group add (`google_ad_group_add.go`, C17 step 3 #1116)

`AddGoogleAdGroup` serves `add-google-ad-group` behind `GOOGLE_ADS_AD_GROUP_ADD_ENABLED` through the
`GoogleAdGroupAdder` capability (`add_google_ad_group`). If-Match, a toggleable campaign and the
campaign claim, held through the dispatcher's reads and creates. A created group is recorded on the
row whatever else happened (`googleAddedAdGroupRecord`: `model.WithGoogleAddedAdGroup` appends it to
`adGroups` and puts it on `userPausedAdGroupIds`, through `writeMetaAdSetRecord`), so the campaign's
pause reaches it and its resume leaves it PAUSED until `toggle-google-ad-group-status` resumes it. An
outcome that is not definite holds the claim for the cooldown and answers 503 naming what exists.
`classifyGoogleAdGroupAddError` maps the refusals (400, 409, with their reasons) and hands the rest
to `classifyGoogleAdError`.

## LinkedIn creative add (`linkedin_creative_add.go`, cs#1035)

`AddLinkedinCreative` serves `add-linkedin-creative` behind `LINKEDIN_ADS_CREATIVE_ADD_ENABLED`
through the `LinkedInCreativeAdder` dispatcher capability (`add_linkedin_creative`), with the
per-creative lever's If-Match, claim and cooldown; it loads the brief for the dispatcher (landing
page, assets). Adding records nothing on the row (`VerifyClaimedVersion`). A replace
(`replaces_creative_id`, which needs `activate` and `LINKEDIN_ADS_CREATIVE_STATUS_ENABLED`) releases
the claim and then calls `ToggleLinkedinCreativeStatus` itself at the verified ETag, so the old
creative's pause is recorded by LC1's machinery; a failed pause keeps its status code and says the
new creative WAS added (`linkedInReplacePauseErr`). `linkedInCreativeAddWriteErr` names what exists
after a write failed, holding the claim for the cooldown when an outcome is unknown. The dispatch
runs under `creativeAddCallTimeout` (65 s), which with a replace's `toggleCallTimeout` stays under
`constants.DefaultWriteTimeout`; media that took too long (`ErrLinkedInCreativeAddNoTime`) is 503
saying nothing was created.

## LinkedIn campaign archive (`linkedin_campaign_archive.go`, cs#1040)

`ArchiveLinkedinCampaign` serves `archive-linkedin-campaign` behind
`LINKEDIN_ADS_CAMPAIGN_ARCHIVE_ENABLED` through the `LinkedInCampaignArchiver` dispatcher capability
(`archive_linkedin_campaign`), with the campaign levers' If-Match, claim and cooldown. It writes
`linkedInArchivedAt` into the row's Result (`writeLinkedInArchiveRecord`) in the `beforeWrite`
callback the dispatcher calls once its reads decide to send and before the write, so a refusal never
touches the row or its ETag and a failed row write sends nothing. It keeps the record when the archive
applied or is unconfirmed, and withdraws it (`withdrawLinkedInArchiveRecord`) when LinkedIn definitely
refused. ALREADY_IN_STATE with no record writes it after the read; every other success re-checks the
row with `VerifyClaimedVersion` at the version the call left it. The row's status column is left alone. An unconfirmed write holds the claim for the cooldown. `classifyLinkedInArchiveError` maps the archive's own sentinels and
delegates the connection classes to `classifyLinkedInCreativeError`.

## LinkedIn audience forecast (`linkedin_audience_forecast.go`, #985)

`ForecastLinkedinAdsAudience` serves `POST .../linkedin-ads/audience-forecast` through the
`LinkedInAudienceForecaster` dispatcher capability (`ReadLinkedInAudienceForecast`, 10 s, recorded
as `forecast_linkedin_audience` only when LinkedIn was reached). Order: the reserved LF scope, the
`LINKEDIN_ADS_AUDIENCE_FORECAST_ENABLED` gate (400), a required `targeting`, then, when any
`targeting.include[i]` or `targeting.exclude` sets `audienceMatchingSegments` or `dynamicSegments`,
`requireMarketingOpsForSegments`: the create's fail-closed `global_marketing_ops` check
(`LinkedInMarketingOpsInputs`), 403 on a denial, 503 with no checker
(`ConnectionService.SetMarketingOpsChecker`, wired by the container), no username or a failed
check. A dispatcher `PreflightRefusal` is a 400 with its sentence; any other error goes through
`classifyTargetingLookupError`. Under 300 members is `below_minimum` with `audience_count` absent.
A `bid_pricing` (#1005) is refused with 400 unless `LINKEDIN_ADS_SUGGESTED_BID_ENABLED` is
`"true"`, before any credential is resolved. While `LINKEDIN_ADS_ACCOUNT_SELECTION_ENABLED` is on, a
non-empty `bid_pricing.ad_account_id` joins the segment inputs in `requireMarketingOpsForSegments`
(`global_marketing_ops`, as the create gates `adAccountId`). It passes down as `model.LinkedInBidPricingQuery`
(`linkedInBidPricingQuery`) and the answer goes out as `bid_pricing`, each amount absent when
LinkedIn left it out (`linkedInAdsMoney`).

## Meta audience estimate (`meta_audience_estimate.go`, #1128)

`EstimateMetaAdsAudience` serves `POST .../meta-ads/audience-estimate` through the
`MetaAudienceEstimator` dispatcher capability (`ReadMetaAudienceEstimate`, 30 s, recorded as
`estimate_meta_audience` only when Meta was reached; a refusal after a validation read is not recorded as
a failure). Order: the reserved LF scope, the `META_AUDIENCE_ESTIMATE_ENABLED` gate (400), a `metaConfig`
that is an object (400), then, for every input `MetaMarketingOpsInputs` names (the create's own list:
custom audiences, a lead form, block lists, a website leads pixel, a conversions pixel while `META_CONVERSIONS_PIXEL_ROLE_ENABLED` is on, a custom conversion), `requireGlobalMarketingOps`, fail closed (403 or 503). A
dispatcher `PreflightRefusal` is a 400 with its sentence; any other error goes through
`classifyTargetingLookupError`. The two bounds are present only when `status` is `available`.

## LinkedIn Lead Gen Form create (`linkedin_lead_form_create.go`, #1067)

`CreateLinkedinAdsLeadForm` serves `POST .../linkedin-ads/lead-form-drafts` through the
`LinkedInLeadFormCreator` dispatcher capability (`Orchestrator.CreateLinkedInLeadForm`, 30 s,
recorded as `create_linkedin_lead_form` only when LinkedIn was reached). Order: the reserved LF
scope, the `LINKEDIN_ADS_LEAD_FORM_CREATE_ENABLED` gate (400), `requireGlobalMarketingOps` (403 on
a denial, 503 with no checker, no username or a failed check; the shared helper
`requireMarketingOpsForSegments` also calls), then `linkedin.NormalizeLeadFormDraft` (400, a null
list element included). `classifyLeadFormCreateError`: an unconfirmed outcome is a 503 saying the
form may exist, before anything else; LinkedIn's 403 is a 400 naming `rw_ads` and a non-VIEWER ad
account role (#1084; it fell through to a 503 before); a definite 4xx other than 401/403/429 is a
400 with only LinkedIn's status and reason; the rest goes through `classifyTargetingLookupError`.

## Meta Instant Form create (`meta_lead_form_create.go`, #1149)

`CreateMetaAdsLeadForm` serves `POST .../meta-ads/lead-form-creations` through the
`MetaLeadFormCreator` dispatcher capability (`Orchestrator.CreateMetaLeadForm`, 30 s, recorded as
`create_meta_lead_form` only when Meta was reached; a refusal after the Page read is not recorded as a
failure). Order: the reserved LF scope, the `META_LEAD_FORM_CREATE_ENABLED` gate (400, also answered by
`gateCreateRoute` before the body is read), `requireGlobalMarketingOps` (403, or 503 when it cannot be
checked), then `meta.NormalizeLeadFormSpec` (400, a null list element included).
`classifyMetaLeadFormCreateError`: a refusal after the Page read is a 400 with its sentence; a
`meta.LeadFormNotCreatedError` is a 400 when Meta refused the read, else a 503, both saying no form was
created; an unconfirmed outcome is a 503 saying the form may exist and to check `list-meta-lead-forms`; a
definite refusal is a 400 with only Meta's status and codes. From Meta's docs, never run live.

## Meta custom audience create (`meta_custom_audience_create.go`, #1207)

`CreateMetaAdsCustomAudience` serves `POST .../meta-ads/custom-audience-creations` through the
`MetaCustomAudienceCreator` dispatcher capability (`Orchestrator.CreateMetaCustomAudience`, 30 s, recorded as
`create_meta_custom_audience`). The order and the error mapping are the Instant Form create's above, with the
`META_AUDIENCE_CREATE_ENABLED` gate, `meta.NormalizeCustomAudienceSpec` and
`meta.CustomAudienceNotCreatedError`. A blank optional text or an explicit 0 is a 400, not an omitted field.

## Meta conversion events (`meta_conversion_events.go`, #1211)

`SendMetaAdsConversionEvents` serves `POST .../meta-ads/conversion-events` through the `MetaConversionEventSender`
dispatcher capability (`Orchestrator.SendMetaConversionEvents`, 30 s, recorded as `send_meta_conversion_events`). The
order is the custom audience create's above, with the `META_CONVERSION_EVENTS_ENABLED` gate, then `consent_confirmed`
(400 unless true), then `meta.NormalizeConversionEvents`, then the record of who asked in `platform_action_log` (503 when
it cannot be written, and Meta is not called). A refusal by Meta is recorded as `unconfirmed`, because Meta still takes
the valid events of a refused request. An unconfirmed send (503) and a refusal by Meta (400) both say
to send the same events again with the same `event_id` values. The log line holds the project, account, pixel and
counts, never anything from an event; it is a warning when Meta received fewer than were sent.

## Reddit conversion events (`reddit_conversion_events.go`, #1213)

`SendRedditAdsConversionEvents` serves `POST .../reddit-ads/conversion-events` through the
`RedditConversionEventSender` dispatcher capability (`Orchestrator.SendRedditConversionEvents`, 45 s, recorded as
`send_reddit_conversion_events`). The order is the Meta send's above, with the `REDDIT_CONVERSION_EVENTS_ENABLED` gate
and `reddit.NormalizeConversionEvents`. In `platform_action_log` a refusal is `unconfirmed`, except a 401 or 403, which
is `failed`. A refusal by Reddit is a 400 with its status and, when it gave one, the
identifier-shaped reason; a 401 or 403 names the `adsconversions` permission instead. The log line holds the project,
account, pixel and counts (`events_processed` -1 when Reddit named none), never anything from an event; it is a warning
unless Reddit says it processed every event.

## Reddit customer lists (`reddit_customer_lists.go`, #1214)

`CreateRedditAdsCustomerList` serves `POST .../reddit-ads/customer-lists` and `ChangeRedditAdsCustomerList` serves
`POST .../reddit-ads/customer-list-changes`, through the `RedditCustomerListManager` dispatcher capability (45 s each,
recorded as `create_reddit_customer_list` and `change_reddit_customer_list`). Both check, in this order: the reserved
scope, the `REDDIT_CUSTOMER_LISTS_ENABLED` gate, the `global_marketing_ops` role, then the input. `ADD` also needs
`consent_confirmed`, checked before the hashes; `REMOVE` does not, so a person who withdraws can always be taken off.
Last before Reddit, `platform_action_log` records who asked, an add and a removal as separate actions (503 when it cannot
be written). A refused change is `unconfirmed` there, a refused create or a 401 or 403 is `failed`. A
refusal by Reddit is a 400 with its status and, when it gave one, the identifier-shaped reason; a 401 or 403 names the
`adsedit` permission instead. The log lines hold the project, account, list, action and count, never a hash or a list name.

## LinkedIn conversion rule create (`linkedin_conversion_create.go`, #1073)

`CreateLinkedinAdsConversionRule` serves `POST .../linkedin-ads/conversion-rules` through the
`LinkedInConversionRuleCreator` dispatcher capability (`Orchestrator.CreateLinkedInConversionRule`,
30 s, recorded as `create_linkedin_conversion_rule` only when LinkedIn was reached). Same order as
the lead form create: the reserved LF scope, the `LINKEDIN_ADS_CONVERSION_CREATE_ENABLED` gate
(400), `requireGlobalMarketingOps` (403/503), then `linkedin.NormalizeConversionRuleDraft` (400, a
null URL rule included). `classifyConversionCreateError`: an invalid rule or a value in another
currency is a 400 and an unreadable account currency a 503 that says nothing was created, both
before the unconfirmed arm (the currency read is not the POST); an unconfirmed outcome is a 503
saying the rule may exist; LinkedIn's 403 (a token without the scope, a VIEWER member) is a 400 naming the fix;
a definite 4xx other than 401/429 is a 400 with only LinkedIn's status and reason; the rest goes
through `classifyTargetingLookupError`.
In `cmd/campaign-service`, both LinkedIn creates refuse an `account_id` the decoder would drop
(`refuseMalformedAccountQuery`) before it can resolve to the default account.
