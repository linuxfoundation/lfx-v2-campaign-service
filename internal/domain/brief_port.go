// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package domain

import (
	"context"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// BriefReader reads campaign briefs.
type BriefReader interface {
	// GetBrief returns a brief by id (scoped to the project), or ErrNotFound.
	GetBrief(ctx context.Context, projectID, id string) (*model.CampaignBrief, error)
	// FindBriefByEventSlug returns the non-archived brief for
	// (projectID, eventSlug, deliveryType, stage), or ErrNotFound when none exists. ErrNotFound is
	// an ORDINARY outcome here, not a failure: it is how the caller learns this surface has no
	// brief yet for this event and one should be generated.
	//
	// The delivery type and stage are REQUIRED rather than optional, because one event holds a
	// paid brief and an email series at the same time (000030). A lookup that named only the
	// event would have to choose one of them arbitrarily.
	FindBriefByEventSlug(
		ctx context.Context,
		projectID, eventSlug string,
		deliveryType model.DeliveryType,
		stage string,
	) (*model.CampaignBrief, error)
	// ConfirmBriefApproved reports nil when the brief is STILL approved at expectedVersion,
	// ErrStaleApproval when it is not, and ErrNotFound when it is missing or archived.
	//
	// expectedVersion is not a version the caller chose. Its only producer today is the
	// second return value of AudienceRepository.CreateAudienceForApprovedBrief — the brief
	// version that call OBSERVED under its own lock, at the moment it took the build lease.
	// That pairing is what the check means: not "the brief is approved" but "the brief has
	// not changed since the claim that authorised this build". Passing a version read at any
	// other time answers a different question and would not catch a withdrawal that landed
	// between the claim and this call, which is the entire window this guard exists for.
	//
	// It exists because GetBrief cannot answer this question safely. GetBrief is a plain
	// SELECT, so under READ COMMITTED it returns the last COMMITTED row and an in-flight
	// ReplaceBrief — updated, not yet committed — is invisible to it. A caller that reads
	// "still approved" and then does something irreversible (creating real HubSpot lists)
	// can therefore act on an approval that is already being withdrawn in another
	// transaction, and lose the race by milliseconds.
	//
	// Implementations must take a ROW LOCK (`SELECT ... FOR UPDATE`) so the read serializes
	// against brief mutations: an in-flight writer blocks this read until it commits, and
	// the value read afterwards is the writer's. That converts a silent stale read into the
	// correct ErrStaleApproval.
	//
	// It cannot close the window entirely — the lock is released when the confirming
	// transaction ends, and holding a database transaction open across an upstream HTTP call
	// is not an option. What it removes is the ALREADY-DECIDED case: a withdrawal that has
	// happened and simply has not committed yet no longer reads as an approval.
	ConfirmBriefApproved(ctx context.Context, projectID, id string, expectedVersion int64) error
}

// BriefWriter mutates campaign briefs.
type BriefWriter interface {
	// CreateBrief inserts a brief. Returns ErrConflict on the
	// UNIQUE(project_id, event_slug, delivery_type, stage) violation -- the full identity since
	// 000030, so one event's paid brief and each stage of its email series are separate rows.
	CreateBrief(ctx context.Context, b *model.CampaignBrief, indexPayload IndexPayloadFunc) (*model.CampaignBrief, error)
	// ReplaceBrief replaces a brief's mutable fields, gating on expectedVersion.
	ReplaceBrief(ctx context.Context, b *model.CampaignBrief, expectedVersion int64, indexPayload IndexPayloadFunc) (*model.CampaignBrief, error)
	// Approve marks a brief approved, recording the actor. It is gated on
	// expectedVersion (optimistic concurrency): approving a stale version returns
	// ErrPreconditionFailed so a concurrent replace can't be approved by accident.
	Approve(ctx context.Context, projectID, id string, by *model.Actor, expectedVersion int64, indexPayload IndexPayloadFunc) (*model.CampaignBrief, error)
	// ArchiveBrief soft-archives a brief (status = archived) and RETURNS the archived row.
	// Returning it (rather than just an error) is what lets the caller index the state that
	// was actually committed: a concurrent ReplaceBrief/Approve can commit between a
	// read-then-archive pair, so a separately-read snapshot would publish stale content and a
	// version that never existed.
	ArchiveBrief(ctx context.Context, projectID, id string, by *model.Actor, indexPayload IndexPayloadFunc) (*model.CampaignBrief, error)
}

// CampaignIndexPayloadFunc builds the index message for a campaign that has just been written,
// co-committed with the row like IndexPayloadFunc does for briefs.
//
// Campaign creation is ASYNC: the dispatch runs on the orchestrator's root context, long after
// the request returned. Publishing directly with the caller's captured JWT could therefore fail
// on an EXPIRED token — and with no outbox row there was nothing to retry, leaving a new
// campaign permanently unsearchable. The relay stamps a service credential at publish time.
type CampaignIndexPayloadFunc func(*model.Campaign) ([]byte, error)

// IndexPayloadFunc builds the index message for a brief that has just been written. It is
// invoked INSIDE the write transaction and its result is enqueued to the outbox alongside the
// row, so the message co-commits with the change it describes.
//
// EVERY brief mutation takes one — not just the terminal archive. A direct post-commit publish
// cannot be ordered against an outbox replay: a replace could commit, stall before publishing,
// and land its update AFTER an archive was replayed and retired, resurrecting a deleted brief in
// the index. Routing all writes through the outbox gives each row ONE ordered sequence, which is
// also why this is safe across replicas — ordering comes from the table, not from any
// process-local lock.
//
// A nil func means the caller does not want the write indexed; the write still commits.
type IndexPayloadFunc func(*model.CampaignBrief) ([]byte, error)

// BriefRepository is the full persistence port for briefs.
type BriefRepository interface {
	BriefReader
	BriefWriter
}

// CampaignReader reads campaigns.
type CampaignReader interface {
	// GetCampaign returns a single campaign under a brief, or ErrNotFound.
	GetCampaign(ctx context.Context, projectID, briefID, id string) (*model.Campaign, error)
	// GetCampaignByPlatform returns the LATEST live campaign for a (brief, platform,
	// variant) slot — the one with the highest SlotVersion — or ErrNotFound. Latest,
	// because that is the campaign a retry is retrying and the one a new_version request
	// builds on; and any live row at all is enough for a caller asking "is this slot
	// taken". Used to make dispatch idempotent: a brief already dispatched to
	// a platform must not create a second upstream (paid) campaign on retry. Scoped
	// by projectID for tenant isolation, matching GetCampaign/ClaimCampaignDispatch.
	// `variant` names WHICH of that platform's campaign types is wanted — Google has
	// several and its UI offers them together, so (brief, platform) alone is not a
	// unique slot. Empty is normalized to model.VariantDefault, which is what every
	// provider that does not sub-divide uses.
	GetCampaignByPlatform(ctx context.Context, projectID, briefID string, platform model.Provider, variant string) (*model.Campaign, error)
	// GetCampaignByPlatformWithMaxSlotVersion is GetCampaignByPlatform plus the highest
	// SlotVersion any row on the slot has ever held, soft-deleted rows INCLUDED, read in ONE
	// statement so both come from the same snapshot. A new_version request numbers its campaign
	// past that maximum: deleting a campaign only unbinds it locally, so its upstream campaign
	// keeps the name its slot version composed (model.SlotNameSuffix), and reusing that version
	// would let a name-based lookup hand the deleted campaign back as the new one. One snapshot,
	// because two reads let a concurrent request's claim land between them: both requests would
	// see the same completed latest, but the second would count the first's pending claim in
	// its maximum and pick a DIFFERENT next version, so the claim could no longer dedupe them.
	// With no live campaign it returns ErrNotFound and STILL reports the maximum, so a slot
	// whose campaigns were all deleted is numbered past them too.
	//
	// liveIDs lists every live campaign on the slot at any version, from the same snapshot, for a
	// claim's SlotSeen (#740). It is empty with ErrNotFound.
	GetCampaignByPlatformWithMaxSlotVersion(ctx context.Context, projectID, briefID string, platform model.Provider, variant string) (latest *model.Campaign, maxUsed int, liveIDs []string, err error)
	// ListCampaignsForBrief returns every live campaign under a brief, ordered so a
	// consumer's rows are stable across reads. Soft-deleted rows are excluded, matching
	// GetCampaign — a deleted campaign is invisible to reads.
	//
	// Returns an EMPTY slice, not an error, when the brief has no campaigns: a brief that
	// has never been dispatched is an ordinary state, and the caller (a brief-wide metrics
	// read) must be able to answer "nothing to measure yet" without it being a failure.
	ListCampaignsForBrief(ctx context.Context, projectID, briefID string) ([]*model.Campaign, error)
	// ListProjectPlatformCampaignIDs returns the UPSTREAM campaigns this project owns on
	// platform, across every brief, excluding soft-deleted rows and rows with no platform id
	// yet (claimed but not dispatched).
	//
	// Each entry carries its provenance blob alongside the id, because the id ALONE is not a
	// safe scope: it is a bare numeric unique only within the customer it was created under.
	// The adapter matches that provenance against the connection's current customer before
	// querying, the same invariant ReadMetrics enforces.
	//
	// It exists so an account-wide platform read can be narrowed to the caller's own campaigns.
	// Google Ads is ONE customer shared across every foundation (docs/architecture.md,
	// "Account Tenancy"), so a query scoped only by the connection returns every project's
	// data; these ids are what scope it to the authorized project. The scoping is applied in
	// SQL — a Go-side filter over an unscoped read would leave the same exposure one layer up.
	//
	// Returns an EMPTY slice, not an error, when the project has dispatched nothing to that
	// platform. The caller must render that as an empty result and must NOT fall back to an
	// unscoped read: an empty id list means "this project owns no campaigns here", which is
	// precisely when an unscoped query would expose everyone else's.
	ListProjectPlatformCampaignIDs(ctx context.Context, projectID string, platform model.Provider) ([]model.ProjectCampaignScope, error)

	// ListProjectPlatformDeletedCampaignIDs is ListProjectPlatformCampaignIDs for the rows it
	// excludes: the project's SOFT-DELETED campaigns on platform that have an upstream id, with
	// the same provenance blob and the same project_id/platform scoping in SQL. A local delete
	// neither stops nor deletes the upstream campaign (BriefService.DeleteCampaign), so the
	// account monitor still shows such a campaign while it may be spending. A campaign another
	// project now holds live, or recorded later than this project's row whatever its status
	// (adopted after this project's delete, and possibly deleted again since), is excluded: it is
	// that project's campaign. Returns an EMPTY slice, not an error, when there are none.
	ListProjectPlatformDeletedCampaignIDs(ctx context.Context, projectID string, platform model.Provider) ([]model.ProjectCampaignScope, error)

	// ListProjectPlatformMonitorCampaignIDs reads live and eligible soft-deleted campaign
	// bindings in ONE database snapshot, using the same takeover rule as the deleted scope.
	// Monitors revalidate after upstream work and intersect with their initial scope so a
	// concurrent delete/adopt cannot leave a formerly live id authorized. Errors fail closed.
	ListProjectPlatformMonitorCampaignIDs(ctx context.Context, projectID string, platform model.Provider) ([]model.ProjectCampaignScope, error)

	// RecordedCampaignOwners returns every row on platform, across EVERY project, that records one
	// of ids, with its project and provenance, for the account-wide monitor's row labels (#672).
	// Ordered per id by preference: live rows first, then the latest binding (the takeover rule of
	// the deleted monitor scope). The caller picks the first whose provenance fits the monitored
	// account, because on Reddit and X an id is unique only within an account. An id no row
	// records has no entries.
	RecordedCampaignOwners(ctx context.Context, platform model.Provider, ids []string) ([]model.RecordedCampaignOwner, error)

	// ListRecentProjectPlatformCampaigns returns at most limit of the project's campaigns on
	// platform that have an upstream id — SOFT-DELETED ONES INCLUDED (a local delete does not
	// stop or delete the upstream email; Status says which) — NEWEST FIRST (created_at, then id,
	// descending).
	// Scoped by project_id in SQL like the read above. It feeds the HubSpot email account
	// monitor, which reads per recorded email and must bound how many it asks about: the caller
	// passes its cap plus one and reads an extra row as "there were more than the cap", which
	// sets the monitor's emails_truncated. Returns an EMPTY slice, not an error, when there are none.
	ListRecentProjectPlatformCampaigns(ctx context.Context, projectID string, platform model.Provider, limit int) ([]*model.Campaign, error)

	// ResolvePlatformCampaign maps ONE upstream campaign id back to this service's own
	// campaign rows, so a caller holding a keyword row (which carries the platform's numeric
	// campaign id) can address the brief-scoped mutation routes.
	//
	// Returns EVERY live match rather than one, and an empty slice rather than an error when
	// the project owns none. For Google Ads, LinkedIn and Meta a valid database holds at most one
	// match — 000020, 000042 and 000043 are global UNIQUE indexes on (platform,
	// platform_campaign_id) over live rows of that provider only. For Microsoft Advertising,
	// Reddit and X more than one live match is reachable (their binding indexes, 000044-000046,
	// also key on the ad account, so two accounts' rows can share an id), so the slice is
	// load-bearing: a caller must refuse more than one. "This
	// project does not own that campaign" is an ordinary answer a caller acts on, not a fault.
	//
	// Scoped by projectID, which is what stops it answering questions about another
	// foundation's campaigns on the shared ad account.
	ResolvePlatformCampaign(ctx context.Context, projectID string, platform model.Provider, platformCampaignID string) ([]model.LocalCampaignRef, error)
	// ClaimCampaignDispatch atomically claims the right to dispatch one slot version of
	// (brief, platform, variant) by inserting a placeholder campaign row (status 'pending')
	// via INSERT ... ON CONFLICT (brief_id, platform, variant, slot_version) ... DO NOTHING.
	// Exactly one worker wins across all replicas — the four-column unique index arbitrates.
	// The INSERT runs in a short transaction under the per-slot advisory lock, so it waits
	// only for local statements on the same slot (or one whose key hashes alike) and holds
	// nothing once it commits. It returns:
	//   - claimed=true, row=the pending row  → this worker owns the dispatch;
	//   - claimed=false, row=the existing row → another worker already claimed or
	//     completed it; the caller reuses that row instead of dispatching again.
	// The placeholder row also survives an upstream-create-then-crash, making the
	// orphan recoverable (its status stays 'pending').
	//
	// `by` is the human who asked for the dispatch, stamped as the row's created_by.
	// It is a PARAMETER rather than something the repository reads from ctx because
	// dispatch runs on the orchestrator's root context, long after the request
	// returned — an actor read from this ctx would be nil for every campaign ever
	// created. Orchestrator.Start captures it while the request context is still in
	// hand and threads it down. nil is legitimate: Start reads the actor with
	// attributedActor, which returns nil — after logging a warning — when the request
	// carried no authenticated principal, and NULL means "not recorded", not "nobody".
	//
	// slotVersion names WHICH campaign on the slot is being claimed (model.Campaign.
	// SlotVersion); 1 for the first. A claim is serialized per (brief, platform, variant)
	// against AdoptCampaign, so an adopt never lands beside a claimed row on the same slot.
	//
	// labels (migration 000054) are written on the row ONLY when this call inserts it. A slot
	// version that already has a row keeps that row's labels — the row this returns carries the
	// STORED ones — so a retry carrying a different funnel stage or tactic can never relabel, or
	// through the upstream name rename, a campaign that exists.
	ClaimCampaignDispatch(ctx context.Context, projectID, briefID string, platform model.Provider, variant string, slotVersion int, jobID string, by *model.Actor, labels model.CampaignLabels) (claimed bool, row *model.Campaign, err error)
	// ClaimNewCampaignVersion is ClaimCampaignDispatch for EVERY new_version claim (a fresh
	// version, an unfinished latest one's, or slot 1 on a never-used slot), plus one check under
	// the same per-slot lock: a slotVersion held by a soft-deleted row and by no live row refuses
	// the claim with ErrSlotVersionUsed. Such a row is a campaign a concurrent request completed and
	// deleted after this request read the slot; the live-row index would admit a second row there,
	// recomposing the deleted campaign's upstream name. A live row at the version is handed back as
	// ClaimCampaignDispatch does. A plain create keeps ClaimCampaignDispatch.
	//
	// seen, when non-nil, adds a second check under the lock: every live row at a version other
	// than slotVersion must be one of seen.LiveIDs. Otherwise the claim writes nothing and returns
	// the latest such row with ErrSlotChangedSinceRead (#740). A seen row deleted since the read
	// refuses nothing. nil skips the check.
	ClaimNewCampaignVersion(ctx context.Context, projectID, briefID string, platform model.Provider, variant string, slotVersion int, jobID string, by *model.Actor, labels model.CampaignLabels, seen *SlotSeen) (claimed bool, row *model.Campaign, err error)
	// DeleteDispatchClaim removes the still-'pending' claim row jobID took on (brief,
	// platform, variant, slot version) so the slot can be retried after a dispatch fails
	// before the upstream campaign is created. It only deletes rows still in 'pending'
	// status, so it can never remove a real (created) campaign, and only the row whose
	// stored job_id is jobID, so a stale release after an operator cleared the claim can
	// never delete a successor job's claim. An empty jobID is an error.
	DeleteDispatchClaim(ctx context.Context, briefID string, platform model.Provider, variant string, slotVersion int, jobID string) error
	// ReclaimRetainedPartial hands a retained partial (#898) to jobID so a plain retry can finish
	// it: the row c, still 'pending', still holding c.PlatformCampaignID and still claimed by
	// c.JobID, whose job has FINISHED (terminal, or pruned by the retention sweep, the rule
	// abandon-campaign uses: model.CampaignAbandonable). Under the per-slot lock and a row lock it
	// sets the row's job_id to jobID and changes nothing else, so the row keeps its upstream id,
	// its binding and its result, at the same slot version. It returns the reclaimed row, or
	// (nil, nil) when the row no longer qualifies (another retry took it first, its job is still
	// queued or running, or it changed). The orchestrator calls it only for a dispatcher that
	// says it can finish the row (RetainedPartialResumer).
	//
	// by is the retry's actor, stamped as updated_by (nil keeps the stored one).
	ReclaimRetainedPartial(ctx context.Context, c *model.Campaign, jobID string, by *model.Actor) (*model.Campaign, error)
	// ReserveDispatchCampaign binds platformCampaignID to jobID's still-'pending' claim on (brief,
	// platform, variant, slot version) before the dispatch writes to a campaign it found rather than
	// created (#898). It is the binding rule adoption uses: the per-provider unique index on live
	// rows (any project) and, for the account-keyed providers, refuseLegacyBinding, both under the
	// slot lock. Another live row binding the id is domain.ErrPlatformCampaignAlreadyBound; no
	// such claim, or one that already holds a different id, is domain.ErrDispatchClaimNotReservable.
	// Reserving the id the claim already holds is a no-op success.
	ReserveDispatchCampaign(ctx context.Context, projectID, briefID string, platform model.Provider, variant string, slotVersion int, jobID, platformCampaignID string) error
}

// CampaignLockToken is an opaque handle identifying one successful ClaimCampaignVersion call.
// ReleaseCampaignLock and ReleaseCampaignLockAfterCooldown must be passed the exact token
// returned by the claim they are releasing, never a bare campaign ID — that is the whole point
// of the token. Releasing by campaign ID alone cannot tell "the lock I claimed" from "whatever
// lock is in the map right now": if this claimant's session dies during a cooldown and a NEW
// claimant claims and overwrites the same campaign's entry, a delayed release keyed only by
// campaign ID would load and release the successor's live lock instead of a no-op. The token
// carries this claim's own identity so a stale release can never touch a different claim. The
// zero value denotes "no lock held" and is always a safe no-op to release.
type CampaignLockToken struct {
	CampaignID string
	handle     any
}

// NewCampaignLockToken constructs a CampaignLockToken wrapping a repository-internal lock
// handle. Only CampaignWriter implementations, which own the concrete handle type, should call
// this; every other caller must treat CampaignLockToken as opaque.
func NewCampaignLockToken(campaignID string, handle any) CampaignLockToken {
	return CampaignLockToken{CampaignID: campaignID, handle: handle}
}

// Handle returns the opaque lock handle for use by the CampaignWriter implementation that
// created this token.
func (t CampaignLockToken) Handle() any {
	return t.handle
}

// CampaignWriter mutates campaigns.
type CampaignWriter interface {
	// UpsertCampaign records a dispatch's result on its (brief, platform, variant, slot
	// version), under the per-slot advisory lock. It updates the live row at that version ONLY
	// when that row is the claim this write's JobID took — the row's stored job_id equals
	// c.JobID. When this job's claim is gone, it INSERTs only into a WHOLLY EMPTY slot: no live
	// row at ANY version. A live row at another version (an adoption, which takes slot 1, or
	// another dispatch's claim) makes the write ErrDispatchClaimLost even though this version
	// has no row, so a stale slot-2 write can never land beside an adopted slot 1. Any refused
	// write leaves every row untouched, and a write with no JobID never updates an existing row.
	UpsertCampaign(ctx context.Context, c *model.Campaign, indexPayload CampaignIndexPayloadFunc) (*model.Campaign, error)

	// AdoptCampaign INSERTs the campaign row for a (brief, platform) pair that has no live
	// campaign yet, binding an already-existing upstream campaign to the brief.
	//
	// It is deliberately NOT UpsertCampaign. The upsert's conflict arm overwrites the live
	// row in place, which is right for a re-dispatch of a campaign this service created and
	// wrong for adoption: the caller supplies a platform campaign id, and silently
	// repointing an existing binding at a different upstream campaign would orphan the old
	// one — still spending, with nothing in this service referring to it. AdoptCampaign
	// returns ErrConflict instead and leaves the existing binding alone.
	//
	// The check is a read made SAFE by a lock, then the INSERT as the final guard. The
	// implementation takes the per-slot advisory lock (brief, platform, variant) — the same lock
	// ClaimCampaignDispatch and UpsertCampaign take — and, holding it, refuses with ErrConflict
	// if ANY live row exists on the slot, at any slot version. That locked read is load-bearing:
	// it is what stops an adopt from landing beside a claim of another slot version, which no
	// unique index covers once slot versions are allowed. The INSERT keeps ON CONFLICT DO NOTHING
	// against the live partial unique index as the final same-version guard. An implementation
	// that drops either the lock or the any-version check reopens the race. A second live index rejects binding the same
	// upstream campaign to a DIFFERENT brief (ErrPlatformCampaignAlreadyBound) -- in any project,
	// not just this one, because providers like Google Ads put every project on one shared
	// upstream account, and a project-scoped rejection would miss the collisions that follow.
	//
	// expectedVersion is the brief version the caller verified as approved. The implementation
	// re-checks it under a row lock inside the same transaction and returns ErrStaleApproval on
	// a mismatch: approval is read before a platform lookup bounded at 20 seconds, and without
	// the re-check a concurrent replace or archive inside that window would leave a paid
	// campaign bound to an unapproved brief.
	AdoptCampaign(ctx context.Context, c *model.Campaign, expectedVersion int64, indexPayload CampaignIndexPayloadFunc) (*model.Campaign, error)
	// ReplaceCampaign replaces a campaign's mutable fields, gating on version. lockToken is the
	// token returned by ClaimCampaignVersion when the caller holds the claim lock for this
	// campaign (the zero CampaignLockToken otherwise) — implementations that reuse the lock
	// holder's own connection for this write MUST use lockToken's own handle, never a lookup by
	// campaign ID, so a write can never attach to a different claimant's connection.
	ReplaceCampaign(ctx context.Context, c *model.Campaign, expectedVersion int64, lockToken CampaignLockToken, indexPayload CampaignIndexPayloadFunc) (*model.Campaign, error)
	// VerifyClaimedVersion checks that a row still matches the version claimed under
	// lockToken, without modifying it. Used after a platform call to detect if the claimed
	// connection died and the row was modified by a successor between the platform call and
	// the persist. Returns the current campaign row if the version still matches, or
	// ErrPreconditionFailed if the version has changed, or ErrNotFound if the row is gone.
	//
	// lockToken MUST be the token from the preceding ClaimCampaignVersion call for the same
	// campaign. Implementations MUST use the claimed connection (the one holding the lock),
	// never a separate connection, so a pool under pressure cannot starve the verification
	// behind the claimed write.
	VerifyClaimedVersion(ctx context.Context, projectID, briefID, campaignID string, expectedVersion int64, lockToken CampaignLockToken) (*model.Campaign, error)
	// ConfirmBriefApprovedUnderClaim is BriefReader.ConfirmBriefApproved for a caller that holds a
	// campaign claim: same answers, read on the claimed connection (lockToken's), never on a second
	// one, so a pool under pressure cannot starve it behind its own claim.
	ConfirmBriefApprovedUnderClaim(ctx context.Context, projectID, briefID string, expectedVersion int64, lockToken CampaignLockToken) error
	// ClaimCampaignVersion reserves EXCLUSIVE write ownership of a campaign row, gated on
	// expectedVersion, and returns the row plus a CampaignLockToken. It returns
	// ErrPreconditionFailed if expectedVersion is stale, or ErrNotFound if the row is gone;
	// the two must be told apart while ownership is still held, or a concurrent delete
	// racing the release turns a stale-version caller's 412 into a 404.
	//
	// Ownership is a LOCK, not a version bump. The claim explicitly leaves version
	// UNCHANGED: the increment belongs to ReplaceCampaign, inside the same transaction that
	// writes the outbox event, so the invariant that every campaign write co-commits its
	// index event is preserved. Implementations must therefore hold ownership across the
	// caller's external I/O (the Postgres implementation takes a session advisory lock on a
	// dedicated connection) and must not rely on the version alone to exclude a second
	// writer.
	//
	// Every writer that must do external I/O (an ad-platform call) BETWEEN reading
	// the row and persisting its outcome — currently only BriefService.
	// ToggleCampaignStatus — calls this FIRST, before that I/O, instead of comparing
	// the read-time version in memory. An in-memory comparison only rejects a stale
	// caller; it does nothing to stop a SECOND caller reading the same version and
	// also proceeding to call the platform, so two toggles (or a toggle and an
	// update-campaign) can both pass the check and both mutate the platform before
	// either persists. The claim closes that window by EXCLUSION, not by bumping the
	// version: while one caller holds the claim for a campaign, a second caller's claim
	// FAILS, so the second one is stopped before it ever reaches the platform rather
	// than after. Implementations must not make the loser WAIT: the claim is held across
	// external I/O, so a waiter would tie up whatever resource the claim itself consumes
	// (for Postgres, a second pooled connection) for that whole span, and a burst against
	// one campaign could exhaust a finite pool. Answer immediately with
	// ErrCampaignWriteInProgress, which the service maps to a retryable 409 — not
	// ErrPreconditionFailed, since the loser's expectedVersion may be perfectly current.
	// Do not read this as durable ownership — the exclusion lasts only as
	// long as the implementation's lock (for Postgres, the lifetime of the session
	// holding it), and what makes a lost lock safe is the compare-and-swap in the
	// subsequent ReplaceCampaign, which rejects any writer whose expectedVersion has
	// since moved.
	//
	// BriefService.UpdateCampaign — which has no I/O between its read and its write —
	// also claims first so its single-statement write can never land in the gap
	// between a toggle's claim and that toggle's own post-platform persist; without
	// this, UpdateCampaign's plain ReplaceCampaign could win that gap's freshly
	// bumped version out from under the in-flight toggle, so the toggle's own
	// persist would then lose (a real divergence between the platform and the row,
	// even though every individual write was individually consistent).
	//
	// Callers MUST call ReleaseCampaignLock, passing back the returned token, after claiming.
	// Use defer for guaranteed release, even on panic or cancellation.
	ClaimCampaignVersion(ctx context.Context, projectID, briefID, campaignID string, expectedVersion int64) (*model.Campaign, CampaignLockToken, error)
	// ReleaseCampaignLock releases the advisory lock identified by token, as returned by
	// ClaimCampaignVersion. Callers MUST call this after claiming, either directly or via
	// defer, to allow other writers to proceed.
	//
	// It is a complete no-op only for the zero CampaignLockToken and for an already-released
	// token. When token no longer identifies the lock currently held for its campaign — a
	// SUCCESSOR claimed it after this token's session ended (see CampaignLockToken) — the
	// call must leave that successor's lock and resources alone, but it must still release
	// whatever THIS token holds. Implementations that return early in that case leak their
	// own held resource (in Postgres, a checked-out pool connection) with nothing left
	// referencing it.
	ReleaseCampaignLock(ctx context.Context, token CampaignLockToken) error
	// ReleaseCampaignLockAfterCooldown releases the advisory lock identified by token after
	// cooldown elapses, or immediately once the process starts shutting down — whichever
	// comes first. Used instead of a bare ReleaseCampaignLock call when a caller must hold the
	// lock past its own request's lifetime (see BriefService.ToggleCampaignStatus's UNCONFIRMED
	// path) without leaking the held connection past process shutdown.
	ReleaseCampaignLockAfterCooldown(token CampaignLockToken, cooldown time.Duration)
	// DeleteCampaign SOFT-deletes a campaign (status = 'deleted'), gating on
	// expectedVersion. The row is retained: it holds platform_campaign_id, the only
	// local record of a campaign that may still exist (and still be spending) on the
	// ad platform, so hard-deleting would destroy both the audit trail and the
	// pointer needed to reconcile it. Deleting is LOCAL ONLY — it never contacts the
	// ad platform.
	//
	// Its purpose is to free the (brief_id, platform) slot: the partial unique index
	// added in 000013 excludes deleted rows, so a brief whose campaign was created
	// with the wrong budget (or whose upstream create failed ambiguously) can be
	// re-dispatched to that platform instead of being blocked forever.
	//
	// Returns ErrNotFound if absent or already deleted, ErrConflict if the campaign
	// is mid-dispatch (status 'pending' — an active claim owned by an in-flight
	// dispatch, whose deletion could let a concurrent claim double-create upstream),
	// and ErrPreconditionFailed on a version mismatch. The guards are evaluated under
	// a SELECT ... FOR UPDATE row lock, which is required to close the TOCTOU race
	// against a concurrent claim/finalize under READ COMMITTED (see the
	// implementation for the full isolation reasoning).
	//
	// The campaign is ALWAYS co-indexed on delete, just as every other write,
	// so the indexer can remove it and keep search consistent. A nil indexPayload
	// means the caller does not want the delete indexed; the soft delete still commits.
	// `by` is stamped onto updated_by so the audit trail names who retired the row
	// rather than whoever last edited it; nil (an unauthenticated, system-initiated
	// delete) leaves the column at its previous value rather than clearing it.
	DeleteCampaign(ctx context.Context, projectID, briefID, id string, expectedVersion int64, by *model.Actor, indexPayload CampaignIndexPayloadFunc) error

	// AbandonCampaign soft-deletes a campaign whose create was left UNRESOLVED (#774): its
	// status is a reconciliation marker and the job that claimed it has finished
	// (model.CampaignAbandonable). DeleteCampaign refuses exactly these rows, so without this a
	// stranded orphan blocks its slot for good. Same locks, version gate, soft delete and
	// index delete as DeleteCampaign; the row keeps platform_campaign_id and result. LOCAL
	// ONLY: the upstream object is left as it is.
	//
	// Returns ErrNotFound if absent or already deleted, ErrConflict if the row is settled or
	// its dispatch may still be running, ErrPreconditionFailed on a version mismatch, and
	// ErrCampaignWriteInProgress while a toggle holds the campaign's claim.
	AbandonCampaign(ctx context.Context, projectID, briefID, id string, expectedVersion int64, by *model.Actor, indexPayload CampaignIndexPayloadFunc) error
}

// SlotSeen is what a create read of its campaign slot before it claimed a version there, for
// ClaimNewCampaignVersion to check under the slot lock (#740). LiveIDs are the ids of every live
// campaign the read found on the slot (GetCampaignByPlatformWithMaxSlotVersion's liveIDs), empty
// when it found none.
type SlotSeen struct {
	LiveIDs []string
}

// CampaignRepository is the full persistence port for campaigns.
type CampaignRepository interface {
	CampaignReader
	CampaignWriter
}

// JobRepository persists async dispatch jobs.
type JobRepository interface {
	// CreateJob inserts a queued job for a brief.
	CreateJob(ctx context.Context, briefID string) (*model.CampaignJob, error)
	// CreateJobForApprovedBrief inserts a queued job ONLY if the brief is still
	// approved at expectedVersion, re-verifying the approval atomically with the job
	// insert inside one transaction. This closes the approve→dispatch TOCTOU race:
	// a concurrent ReplaceBrief (which resets the brief to draft and bumps version)
	// or ArchiveBrief committing between the caller's approval read and job creation
	// bumps the brief's version and must prevent the job from being created against
	// that stale approval, returning ErrStaleApproval instead of launching paid
	// campaigns from a stale "approved" snapshot. The guard takes a SELECT ... FOR
	// UPDATE row lock on the brief before the insert so it serializes against any
	// concurrent replace/archive of that row — a lone guarded INSERT ... WHERE
	// EXISTS would NOT, because under READ COMMITTED its snapshot can miss a mutation
	// that commits just before the statement runs (see the implementation for the
	// full isolation reasoning). The lock is keyed on (briefID, projectID), so a brief
	// owned by another project is refused with ErrStaleApproval.
	CreateJobForApprovedBrief(ctx context.Context, projectID, briefID string, expectedVersion int64) (*model.CampaignJob, error)
	// GetJob returns a job by id, or ErrNotFound.
	GetJob(ctx context.Context, projectID, id string) (*model.CampaignJob, error)
	// UpdateJobStatus sets a job's status (any JobStatus, e.g. running or a
	// terminal succeeded/partial/failed) and its result/error.
	UpdateJobStatus(ctx context.Context, id string, status model.JobStatus, result []byte, jobErr string) error
	// FailStuckJobs marks every non-terminal (queued/running) job as failed with
	// the given error, returning the count. Called on startup to recover jobs
	// orphaned by a pod restart (their in-memory dispatch goroutine is gone).
	FailStuckJobs(ctx context.Context, jobErr string) (int64, error)
	// PruneTerminalJobs deletes TERMINAL (succeeded/partial/failed) jobs whose
	// terminal state is older than olderThan, at most limit rows per call,
	// returning the count. campaign_jobs is otherwise append-only and unbounded.
	//
	// Non-terminal (queued/running) jobs are NEVER eligible at any age: an old
	// non-terminal row is a stuck job, which is the record an operator needs to
	// investigate, not stale history. Implementations must enumerate the terminal
	// statuses as an allow-list so a status added later is not swept in silently —
	// these rows are the audit trail of real ad spend.
	//
	// A non-positive olderThan or limit selects the implementation's default rather
	// than meaning "unbounded": an unset configuration value must not read as
	// "retain nothing" or "delete everything in one statement".
	PruneTerminalJobs(ctx context.Context, olderThan time.Duration, limit int) (int64, error)
}
