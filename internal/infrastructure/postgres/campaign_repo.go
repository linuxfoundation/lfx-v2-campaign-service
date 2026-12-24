// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package postgres

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// CampaignRepo is a pgx-backed implementation of domain.CampaignRepository.
type CampaignRepo struct {
	db *Pool
}

// claimRollbackTimeout bounds the best-effort rollback of a just-inserted pending
// claim when the follow-up read fails; it runs on a context detached from the
// (possibly-cancelled) request context.
const claimRollbackTimeout = 5 * time.Second

// stuckClaimReportAge is how old a still-'pending' campaign row must be before it is REPORTED
// as stuck. Named for reporting, not staleness: "stale" implies expiry/reclaim semantics that
// this code deliberately does not have, and that wrong assumption is exactly what an earlier
// revision of this change got wrong.
//
// Deliberately NOT auto-reclaimed: 'pending' is overloaded. It marks both a claim that is
// merely in flight AND an AMBIGUOUS dispatch outcome, which the orchestrator persists as
// 'pending' precisely because the provider MAY already have created a paid campaign
// (see the retained-claim path in service.dispatchOne). No column distinguishes the two, so
// a time-based reclaim would eventually authorize a duplicate paid create on a campaign that
// already exists upstream — the exact failure the claim exists to prevent. Safe automatic
// recovery needs provider idempotency keys or an authoritative reconcile first (LFXV2-2665);
// until then a human decides, and this threshold is what tells them there is something to
// decide about.
//
// The value is derived, not guessed: a claim is taken AFTER the dispatch semaphore is
// acquired, and the provider call it wraps is hard-bounded by the orchestrator's
// providerCallTimeout (2m), so a healthy claim never lives this long. The 2x headroom covers
// the post-call persist/finalize write plus replica clock skew.
const stuckClaimReportAge = 4 * time.Minute

// DefaultStuckClaimLimit bounds StuckDispatchClaims when a caller passes no limit, so a
// diagnostic query can never scan or allocate without an upper bound. Exported so a caller
// can tell whether a returned batch SATURATED the cap (i.e. more rows exist).
const DefaultStuckClaimLimit = 100

// NewCampaignRepo returns a CampaignRepo backed by pool.
func NewCampaignRepo(pool *Pool) *CampaignRepo { return &CampaignRepo{db: pool} }

var _ domain.CampaignRepository = (*CampaignRepo)(nil)

// claimCampaignDispatchQuery inserts the placeholder 'pending' claim row.
//
// The conflict target names (brief_id, platform, variant, SLOT_VERSION): 000022 added
// variant so one brief can hold a Search AND a Demand Gen campaign on google-ads, and
// 000037 added slot_version so a slot can hold a deliberate second campaign. The four
// columns and the predicate must match the index EXACTLY -- Postgres infers the arbiter
// by matching both.
//
// Since 000051 dropped 000022's three-column index, the four-column one is the ONLY unique
// index on the slot, so a claim for the next slot version simply inserts alongside the
// earlier ones, and a retry of an existing slot version conflicts on the arbiter and is
// swallowed as before. It runs under lockCampaignSlotQuery — see there for what the lock
// adds that the index cannot.
//
// The conflict target carries the partial index's predicate (`WHERE status <>
// 'deleted'`) because 000013/000014 replaced the full UNIQUE (brief_id, platform)
// constraint with a partial unique index over LIVE rows only. Postgres infers the
// arbiter index by matching the conflict target AND its predicate, so a bare
// `ON CONFLICT (brief_id, platform)` now matches no index and fails at runtime with
// "there is no unique or exclusion constraint matching the ON CONFLICT
// specification". The predicate is also what makes a soft-deleted campaign's slot
// reusable: a deleted row sits outside the index, so it does not conflict and this
// INSERT wins the claim cleanly. Pinned by
// TestCampaignRepo_OnConflictCarriesLivePredicate.
//
// funnel_stage and tactic (000054) are written by this INSERT, and otherwise only by the INSERT
// arm of upsertCampaignQuery (which recreates a row whose claim was cleared mid-flight, carrying
// the claimed row's labels): on a conflict the INSERT does nothing, so a slot version that already
// has a row keeps that row's labels, and no UPDATE names the two columns. That is what makes them
// immutable after the claim.
const claimCampaignDispatchQuery = `INSERT INTO campaigns
	(project_id, brief_id, job_id, platform, variant, slot_version, campaign_name, status, created_by, updated_by,
	 funnel_stage, tactic)
	VALUES ($1, $2, $3, $4, $5, $7, '', 'pending', $6, $6, $8, $9)
	ON CONFLICT (brief_id, platform, variant, slot_version) WHERE status <> 'deleted' DO NOTHING`

// deletedSlotVersionExistsQuery reports whether one slot version is held by a SOFT-DELETED row and
// by no live one. Only a new_version claim asks: claimCampaignDispatchQuery's arbiter ignores
// deleted rows, so without this a version a concurrent request used and deleted would be claimed a
// second time. A live row at the version is left to that arbiter, which hands it back for the
// caller's reuse or reconciliation answer.
const deletedSlotVersionExistsQuery = `SELECT
	EXISTS (SELECT 1 FROM campaigns
	  WHERE brief_id=$1 AND platform=$2 AND project_id=$3 AND variant=$4 AND slot_version=$5 AND status = 'deleted')
	AND NOT EXISTS (SELECT 1 FROM campaigns
	  WHERE brief_id=$1 AND platform=$2 AND project_id=$3 AND variant=$4 AND slot_version=$5 AND status <> 'deleted')`

// slotUnseenLiveQuery reads the latest live row of a slot, at any version but the claimed one, that
// is not among the ids the request's read saw. Only a claim with a domain.SlotSeen asks, under the
// slot lock: such a row was adopted or created after the read (#740).
var slotUnseenLiveQuery = `SELECT ` + campaignCols + ` FROM campaigns
	WHERE brief_id=$1 AND platform=$2 AND project_id=$3 AND variant=$4 AND slot_version <> $5 AND status <> 'deleted'
	  AND NOT (id::text = ANY($6::text[]))
	ORDER BY slot_version DESC LIMIT 1`

// lockCampaignSlotQuery takes the per-slot advisory lock: transaction-scoped, keyed by
// (brief, platform, variant) — the slot WITHOUT its slot_version.
//
// Why a lock at all. The four-column unique index arbitrates races on ONE slot version, and
// until 000051 the three-column index also refused a second live row on the slot whatever its
// version. With that index gone nothing in the schema says "an adopt binds only an EMPTY
// slot": an adopt (always slot_version 1) and a claim of slot_version 2 do not conflict on
// any index, so an adopt racing a new-version claim — or landing on a slot whose only live
// campaign is version 2 — would leave two live campaigns for one logical slot, one of them
// bound by an adopt whose whole contract is "this slot had none". So every statement that
// can create a live row for a slot (the claim, the upsert's INSERT arm, the adopt) first
// takes this lock, and the adopt checks for ANY live row on the slot under it. DeleteCampaign,
// which frees a slot version for the live-row index, takes it too, so a delete cannot land
// between a new-version claim's deleted-version check and its INSERT. Because the
// lock is held until COMMIT, and READ COMMITTED takes a fresh snapshot per statement, the
// adopt's check sees every row a previous holder wrote: a claim that got there first makes
// the adopt a 409, and an adopt that got there first is a live row the claim's caller read
// (or will read) as the slot's latest.
//
// Transaction-scoped (pg_advisory_xact_lock), so it cannot leak past COMMIT or ROLLBACK the
// way the session locks ClaimCampaignVersion holds can, and it is held only across local
// statements — no caller does platform I/O inside one of these transactions — so a waiter
// waits for a few round-trips at most. Blocking rather than TRY for the same reason: the
// loser of a TRY would have to be told something, and "retry" is what blocking already does.
//
// The TWO-int form puts these keys in their own space: the bigint session locks keyed by
// hashCampaignID can never collide with a slot lock. Within the namespace, a hashtext
// collision between two different slots only serializes them needlessly; it can never let two
// writers on the SAME slot through together. brief_id goes through ::uuid::text so a caller
// that spelled the id in upper case locks the same key as one that read it back from the
// table; variant is normalized by every caller.
const lockCampaignSlotQuery = `SELECT pg_advisory_xact_lock($1::int4,
	hashtext($2::uuid::text || '|' || $3::text || '|' || $4::text))`

// campaignSlotLockNamespace is the first key of every slot lock ("slot" in ASCII). Any int32
// would do; a fixed, recognisable one makes the locks findable in pg_locks (classid).
const campaignSlotLockNamespace int32 = 0x736c6f74

// slotLiveRowExistsQuery reports whether a slot has ANY live campaign, at any slot version.
// AdoptCampaign runs it under lockCampaignSlotQuery; see there.
const slotLiveRowExistsQuery = `SELECT EXISTS (
	SELECT 1 FROM campaigns WHERE brief_id=$1 AND platform=$2 AND variant=$3 AND status <> 'deleted')`

// slotOwnershipQuery answers UpsertCampaign's ownership check in one round-trip: whether the
// live row at this slot version is the writer's own claim (job_id = $5; a NULL job id never
// matches), and whether the slot has ANY live row at any version.
const slotOwnershipQuery = `SELECT
	EXISTS (SELECT 1 FROM campaigns WHERE brief_id=$1 AND platform=$2 AND variant=$3 AND slot_version=$4
		AND status <> 'deleted' AND job_id = $5::uuid),
	EXISTS (SELECT 1 FROM campaigns WHERE brief_id=$1 AND platform=$2 AND variant=$3 AND status <> 'deleted')`

// lockCampaignSlot takes the per-slot advisory lock inside tx. variant must already be
// normalized.
func lockCampaignSlot(ctx context.Context, tx pgx.Tx, briefID string, platform model.Provider, variant string) error {
	if _, err := tx.Exec(ctx, lockCampaignSlotQuery, campaignSlotLockNamespace, briefID, string(platform), variant); err != nil {
		return fmt.Errorf("lock campaign slot: %w", err)
	}
	return nil
}

// platformCampaignUniqueIndex is 000020's index: one live row per upstream Google Ads campaign
// id. Its violation is what ErrPlatformCampaignAlreadyBound means.
const platformCampaignUniqueIndex = "uq_campaigns_platform_campaign_live"

// linkedInCampaignUniqueIndex is 000042's index: one live row per LinkedIn campaign id (LinkedIn
// ids are globally unique). Its violation means ErrPlatformCampaignAlreadyBound too.
const linkedInCampaignUniqueIndex = "uq_campaigns_linkedin_campaign_live"

// platformCampaignBindingIndexes are the per-provider "one upstream campaign, one live row"
// indexes: 000020 (Google Ads) and 000042 (LinkedIn), both global; 000043 (Meta), global; and
// 000044-000046 (Microsoft, Reddit, X), keyed on the ad account too. Each provider keeps its OWN
// index — see 000042 for why they are not one widened predicate — and a violation of any of them
// means the same thing to a caller: ErrPlatformCampaignAlreadyBound.
var platformCampaignBindingIndexes = []string{
	platformCampaignUniqueIndex,
	linkedInCampaignUniqueIndex,
	"uq_campaigns_meta_campaign_live",
	"uq_campaigns_microsoft_campaign_live",
	"uq_campaigns_reddit_campaign_live",
	"uq_campaigns_twitter_campaign_live",
}

// isPlatformCampaignBindingViolation reports whether err violates one of
// platformCampaignBindingIndexes.
func isPlatformCampaignBindingViolation(err error) bool {
	for _, name := range platformCampaignBindingIndexes {
		if isUniqueViolationOn(err, name) {
			return true
		}
	}
	return false
}

// accountKeyedBindingSQL is, per provider whose binding index is keyed on the ad account
// (000044-000046), the SQL that extracts that account from a row's result JSON — the same
// expression as the index key. A live row where it is NULL records no account (a legacy row) and
// so is invisible to that provider's index; refuseLegacyBinding uses it to refuse binding an id
// such a row already holds, on adoption and dispatch alike, rather than let a second binding slip
// past the index.
var accountKeyedBindingSQL = map[model.Provider]string{
	model.ProviderMicrosoftAds: `COALESCE(NULLIF(result ->> 'accountId', ''), NULLIF(substring(result ->> 'microsoftAdsUrl' from '[?&]aid=([^&#]+)'), ''))`,
	model.ProviderRedditAds:    `NULLIF(result ->> 'accountId', '')`,
	model.ProviderTwitterAds:   `NULLIF(result ->> 'AccountID', '')`,
}

// legacyBindingQuery reports whether a live row of the platform OTHER than the slot being
// written already holds the upstream id while recording NO account (the %s is the provider's
// account expression). The slot exclusion keeps a dispatch's own claim row — the row UpsertCampaign
// is about to fill — from counting against itself.
const legacyBindingQuery = `SELECT EXISTS (SELECT 1 FROM campaigns
	WHERE platform = $1 AND platform_campaign_id = $2 AND status <> 'deleted' AND (%s) IS NULL
	AND NOT (brief_id = $3 AND variant = $4 AND slot_version = $5))`

// legacyBindingLockQuery serializes every writer binding one (platform, upstream id) for the rest
// of the transaction, so the legacy-row check and the INSERT/UPSERT that follows are atomic
// against another writer doing the same — the index cannot arbitrate against a NULL key.
const legacyBindingLockQuery = `SELECT pg_advisory_xact_lock(hashtextextended($1 || ':' || $2, 0))`

// refuseLegacyBinding is the account-keyed providers' guard for the gap their index leaves: a
// live row recording NO account (written before the field existed) is NULL in the key, so the
// index lets a second binding of the same upstream campaign through. Run inside the writer's
// transaction, under legacyBindingLockQuery, it returns ErrPlatformCampaignAlreadyBound when such
// a row holds the id — for adoption (AdoptCampaign) and for dispatch (UpsertCampaign) alike: X's
// create path reuses campaigns by a name built from the event and project, so a second brief's
// dispatch can resolve to the very campaign a legacy row binds. A no-op for providers whose
// binding index is not account-keyed.
func refuseLegacyBinding(ctx context.Context, tx pgx.Tx, op string, c *model.Campaign) error {
	expr, ok := accountKeyedBindingSQL[c.Platform]
	if !ok || c.PlatformCampaignID == "" {
		return nil
	}
	if _, err := tx.Exec(ctx, legacyBindingLockQuery, string(c.Platform), c.PlatformCampaignID); err != nil {
		return fmt.Errorf("%s: lock the upstream binding: %w", op, err)
	}
	var held bool
	if err := tx.QueryRow(ctx, fmt.Sprintf(legacyBindingQuery, expr), string(c.Platform), c.PlatformCampaignID,
		c.BriefID, model.NormalizeVariant(c.Variant), model.NormalizeSlotVersion(c.SlotVersion)).Scan(&held); err != nil {
		return fmt.Errorf("%s: check legacy bindings: %w", op, err)
	}
	if held {
		return fmt.Errorf("%s: %w: %s campaign %s is already bound to a brief (by a row that records no ad account)",
			op, domain.ErrPlatformCampaignAlreadyBound, c.Platform, c.PlatformCampaignID)
	}
	return nil
}

// ClaimCampaignDispatch atomically claims the right to dispatch one slot version of
// (brief, platform, variant) by inserting a placeholder 'pending' campaign row. The
// four-column unique index makes the claim single-winner across all replicas. The INSERT
// runs in a short transaction under the per-slot advisory lock (lockCampaignSlotQuery), so
// it is serialized against an adopt of the same slot; nothing is held once it commits.
//
// The claim is held until explicitly released and is NOT reclaimed on a timer — see
// stuckClaimReportAge for why a time-based takeover would be unsafe. The consequence is that a
// dispatcher which dies between claiming and releasing strands a 'pending' row that blocks
// that (brief, platform) until a human intervenes; StuckDispatchClaims surfaces those rows.
//
// RowsAffected()==1 means this caller won the claim; 0 means the pair is already claimed or
// already has a campaign. No RETURNING is used because ON CONFLICT DO NOTHING returns no row
// on conflict, so we detect the winner via RowsAffected and then read the current row.
// The actor is stamped HERE, on the claim, because this is the row's FIRST insert — the
// upsert that follows takes the conflict arm, which deliberately leaves created_by alone.
// (The upsert's INSERT arm stamps it too, but it is nearly always THIS statement that does
// the stamping. A retry claims again first, so the row is back and the conflict arm takes it.
// A re-dispatch after a soft delete is the same story, not an exception: the deleted row sits
// outside the partial unique index, so THIS INSERT wins and stamps created_by on the fresh
// campaign, and the upsert then conflicts with it — and a 'pending' row cannot be deleted at
// all, since CampaignStatusDeletable is a whitelist of settled statuses. The upsert's INSERT
// arm is reached only when the row this statement just wrote is gone by the time the upsert
// runs: an operator clearing an apparently-stuck claim (ClearDispatchClaim, or by hand).
// DeleteDispatchClaim cannot cause it from another job: it deletes only its own job's claim.
// See orchestrator.dispatchPlatform. Both arms setting it is what keeps the column populated
// on every path that can create the row.)
//
// Both actor columns are set from the same value, matching createBriefQuery: at creation the
// author IS the last mover, and leaving updated_by NULL on a freshly claimed row would make
// "nobody has touched this since it was made" indistinguishable from "we never recorded who".
//
// `by` may be nil, and that is an ordinary outcome rather than a defect. It comes from
// attributedActor(ctx, "dispatch campaign brief") in Orchestrator.Start, which returns nil —
// after logging a warning — when the request carries no authenticated principal. NULL then
// means "not recorded", which is the honest value; inventing a placeholder actor would make
// the audit trail claim a principal that never acted.
func (r *CampaignRepo) ClaimCampaignDispatch(ctx context.Context, projectID, briefID string, platform model.Provider, variant string, slotVersion int, jobID string, by *model.Actor, labels model.CampaignLabels) (bool, *model.Campaign, error) {
	return r.claimDispatch(ctx, projectID, briefID, platform, variant, slotVersion, jobID, by, labels, false, nil)
}

// ClaimNewCampaignVersion is ClaimCampaignDispatch that also refuses, under the slot lock, a
// slot version a soft-deleted row already holds (domain.ErrSlotVersionUsed), and, with a non-nil
// seen, a slot with a live row elsewhere that the request's read did not see
// (domain.ErrSlotChangedSinceRead). See the port.
func (r *CampaignRepo) ClaimNewCampaignVersion(ctx context.Context, projectID, briefID string, platform model.Provider, variant string, slotVersion int, jobID string, by *model.Actor, labels model.CampaignLabels, seen *domain.SlotSeen) (bool, *model.Campaign, error) {
	return r.claimDispatch(ctx, projectID, briefID, platform, variant, slotVersion, jobID, by, labels, true, seen)
}

func (r *CampaignRepo) claimDispatch(ctx context.Context, projectID, briefID string, platform model.Provider, variant string, slotVersion int, jobID string, by *model.Actor, labels model.CampaignLabels, freshVersion bool, seen *domain.SlotSeen) (bool, *model.Campaign, error) {
	variant = model.NormalizeVariant(variant)
	slotVersion = model.NormalizeSlotVersion(slotVersion)
	createdBy, err := marshalActor(by)
	if err != nil {
		return false, nil, fmt.Errorf("claim campaign dispatch: %w", err)
	}
	claimed, unseen, err := r.insertDispatchClaim(ctx, projectID, briefID, platform, variant, slotVersion, jobID, createdBy, labels, freshVersion, seen)
	if errors.Is(err, domain.ErrSlotVersionUsed) {
		return false, nil, err
	}
	if errors.Is(err, domain.ErrSlotChangedSinceRead) {
		return false, unseen, err
	}
	if err != nil {
		// The transaction rolled back, so no row of ours exists and there is nothing to
		// release. The one exception is a COMMIT whose acknowledgement was lost, which can
		// leave the row committed after all — the same exposure the claim had when it was a
		// single autocommit statement, and StuckDispatchClaims is what surfaces such a row.
		return false, nil, fmt.Errorf("claim campaign dispatch: %w", err)
	}

	// Read back THIS slot version, not the latest: the row that won (ours or the
	// conflicting one) is the one at slotVersion.
	row, gerr := r.getCampaignBySlot(ctx, projectID, briefID, platform, variant, slotVersion)
	if gerr != nil {
		// The row must exist now (we or someone else just wrote it); a read failure
		// here is a genuine error. If WE just inserted the pending row, roll it back
		// (best effort) so a failed claim doesn't leave a pending row that blocks the
		// pair forever; report claimed=false so the caller treats it as a clean
		// failure with nothing to release.
		if claimed {
			// Roll back on a context detached from ctx: the read likely failed
			// BECAUSE ctx was cancelled, and reusing it for the DELETE would fail
			// too, leaking the just-committed placeholder.
			rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), claimRollbackTimeout)
			if derr := r.DeleteDispatchClaim(rbCtx, briefID, platform, variant, slotVersion, jobID); derr != nil {
				cancel()
				// Double failure: both the post-insert read AND the rollback delete
				// failed, so a 'pending' placeholder is orphaned and will block every
				// future claim for this (brief, platform) — no sweeper reaps pending
				// campaigns rows. This is a rare double-fault, but its blast radius is
				// total for the pair, so log at ERROR with enough context to alert and
				// reconcile manually (delete the stuck row) rather than swallowing it.
				slog.ErrorContext(ctx, "orphaned pending campaign claim: read-after-claim AND rollback both failed; manual cleanup required",
					"project_id", projectID, "brief_id", briefID, "platform", string(platform), "job_id", jobID,
					"read_err", gerr.Error(), "rollback_err", derr.Error())
				return false, nil, fmt.Errorf("read campaign after claim: %w (and failed to roll back pending claim: %v)", gerr, derr)
			}
			cancel()
		}
		return false, nil, fmt.Errorf("read campaign after claim: %w", gerr)
	}
	return claimed, row, nil
}

// insertDispatchClaim runs claimCampaignDispatchQuery in its own transaction under the
// per-slot advisory lock and reports whether this caller's row went in. The read-back stays
// OUTSIDE the transaction, as it always was: the lock is released at COMMIT, so the winner's
// row — ours or a concurrent claimant's — is committed and visible by then. With
// domain.ErrSlotChangedSinceRead it also returns the live row the request did not see.
func (r *CampaignRepo) insertDispatchClaim(ctx context.Context, projectID, briefID string, platform model.Provider, variant string, slotVersion int, jobID string, createdBy []byte, labels model.CampaignLabels, freshVersion bool, seen *domain.SlotSeen) (bool, *model.Campaign, error) {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return false, nil, fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if lerr := lockCampaignSlot(ctx, tx, briefID, platform, variant); lerr != nil {
		return false, nil, lerr
	}
	if freshVersion {
		// Under the lock, so no delete of a concurrent claim's campaign can land between this
		// check and the INSERT below.
		var used bool
		if qerr := tx.QueryRow(ctx, deletedSlotVersionExistsQuery, briefID, string(platform), projectID, variant, slotVersion).Scan(&used); qerr != nil {
			return false, nil, fmt.Errorf("check deleted slot version: %w", qerr)
		}
		if used {
			return false, nil, domain.ErrSlotVersionUsed
		}
	}
	if seen != nil {
		// Under the lock too: an adopt takes it, so one that bound the slot after this request's read
		// has committed by now and shows here, and one that comes later sees this claim's row and
		// refuses (#740).
		seenIDs := seen.LiveIDs
		if seenIDs == nil {
			seenIDs = []string{}
		}
		unseen, qerr := scanCampaign(tx.QueryRow(ctx, slotUnseenLiveQuery, briefID, string(platform), projectID, variant, slotVersion, seenIDs))
		switch {
		case errors.Is(qerr, pgx.ErrNoRows):
			// Every live row elsewhere on the slot is one the read saw. A seen row deleted since
			// refuses nothing: the claim cannot add a campaign the request did not know about.
		case qerr != nil:
			return false, nil, fmt.Errorf("check the slot for a live campaign the read did not see: %w", qerr)
		default:
			return false, unseen, domain.ErrSlotChangedSinceRead
		}
	}
	tag, err := tx.Exec(ctx, claimCampaignDispatchQuery, projectID, briefID, jobID, string(platform), variant, createdBy, slotVersion,
		funnelStageArg(labels.FunnelStage), tacticArg(labels.Tactic))
	if err != nil {
		return false, nil, err
	}
	if cerr := tx.Commit(ctx); cerr != nil {
		return false, nil, fmt.Errorf("commit: %w", cerr)
	}
	return tag.RowsAffected() == 1, nil, nil
}

// StuckDispatchClaims returns 'pending' campaign rows older than stuckClaimReportAge, OLDEST
// first. It is READ-ONLY: nothing here reclaims, deletes, or redispatches.
//
// Cardinality: it returns up to limit+1 rows, NOT limit. The extra row is a deliberate
// truncation probe — receiving limit+1 is how a caller distinguishes "exactly limit are stuck"
// from "at least limit are stuck and the true total is unknown and larger", which matters
// because a flat count would understate a crash-looping incident. Callers must therefore treat
// len(result) > limit as the truncated signal and slice back to limit before reporting a count
// (see scanStuckDispatchClaims in internal/container). Passing limit <= 0 uses
// DefaultStuckClaimLimit, so the probe row makes that case return up to
// DefaultStuckClaimLimit+1.
//
// Oldest-first is deliberate and interacts with the cap: a row seconds past the threshold may
// still be a slow-but-live owner, whereas one stuck for days is unambiguously dead and is what
// an operator should clear first. Newest-first would invert that triage order AND, once the
// cap saturates, silently drop the longest-stuck rows — the worst cases — entirely.
//
// It exists because a stuck claim is otherwise INVISIBLE. A pod that crashes or is evicted
// between claiming and releasing strands a 'pending' row, and since the claim is
// ON CONFLICT (brief_id, platform) that row blocks every future dispatch for the pair — with
// no signal anywhere that it happened. Operators currently discover it only when someone
// reports that a campaign will not dispatch.
//
// Reporting rather than auto-reclaiming is deliberate: see stuckClaimReportAge. A row returned here
// may be an abandoned claim (safe to delete) OR an ambiguous outcome where a paid campaign
// already exists upstream (deleting it would authorize a duplicate). Distinguishing them
// requires checking the ad platform, so a human decides until provider idempotency or
// reconcile lands (LFXV2-2665).
func (r *CampaignRepo) StuckDispatchClaims(ctx context.Context, limit int) ([]*model.Campaign, error) {
	if limit <= 0 {
		limit = DefaultStuckClaimLimit
	}
	// limit+1 so the caller can tell "exactly limit rows" from "at least limit, truncated".
	// A bad deploy that crash-loops mid-dispatch is exactly the incident where reporting a
	// flat count=100 would understate a possibly-thousands-row outage.
	// make_interval(secs => $1), NOT $1::interval with a Go duration string. Postgres does
	// accept the "4m0s" Go renders for this particular value, so this is not a bug fix at
	// the current constant — it removes a standing dependency on Go's duration formatting
	// happening to match Postgres's interval grammar, which nothing enforces and which does
	// diverge: Go renders sub-microsecond durations as "100ns" and microseconds with a
	// Unicode mu ("1µs"), both of which Postgres rejects outright, and it truncates
	// nanosecond precision ("1.000000001s" parses as 1s). Changing stuckClaimReportAge to
	// such a value would break the scan at runtime, not at compile time. Binding numeric
	// seconds sidesteps the grammar entirely and matches JobRepo.FailStuckJobs.
	q := `SELECT ` + campaignCols + ` FROM campaigns
		WHERE status = 'pending' AND created_at < now() - make_interval(secs => $1)
		ORDER BY created_at ASC
		LIMIT $2`
	rows, err := r.db.Query(ctx, q, stuckClaimReportAge.Seconds(), limit+1)
	if err != nil {
		return nil, fmt.Errorf("list stuck dispatch claims: %w", err)
	}
	defer rows.Close()

	var out []*model.Campaign
	for rows.Next() {
		c, serr := scanCampaign(rows)
		if serr != nil {
			return nil, fmt.Errorf("scan stuck dispatch claim: %w", serr)
		}
		out = append(out, c)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("iterate stuck dispatch claims: %w", rerr)
	}
	return out, nil
}

// DeleteDispatchClaim releases THIS job's still-'pending' claim row so a failed dispatch
// doesn't permanently block the slot. The status guard means it can only ever delete a
// placeholder claim, never a created campaign.
//
// slot_version is in the WHERE clause so releasing a failed claim for a second campaign can
// never touch the first campaign's row on the same slot, even if that one is still pending.
//
// job_id is in it so a STALE release is a no-op. Both callers (dispatchPlatform's pre-create
// release and the claim's read-back rollback) run after the claim committed, and the claim can
// be cleared by an operator in between; a successor job may then claim the slot. Releasing by
// the slot coordinates alone would delete the SUCCESSOR's pending row while it is creating
// upstream, letting a third job claim and pay for a duplicate. The stored job_id is what the
// claim INSERT stamped, so it identifies the claimant exactly as in upsertCampaignQuery's
// conflict arm. An empty jobID is refused rather than matched: it identifies no claim, and the
// operator's job-less clear is ClearDispatchClaim. Pinned by
// TestLiveStaleClaimReleaseNeverDeletesASuccessorsClaim.
func (r *CampaignRepo) DeleteDispatchClaim(ctx context.Context, briefID string, platform model.Provider, variant string, slotVersion int, jobID string) error {
	if strings.TrimSpace(jobID) == "" {
		return fmt.Errorf("delete dispatch claim: a job id is required to release a claim (use ClearDispatchClaim to clear one without it)")
	}
	q := `DELETE FROM campaigns WHERE brief_id=$1 AND platform=$2 AND variant=$3 AND slot_version=$4 AND status='pending' AND job_id=$5`
	if _, err := r.db.Exec(ctx, q, briefID, string(platform), model.NormalizeVariant(variant), model.NormalizeSlotVersion(slotVersion), jobID); err != nil {
		return fmt.Errorf("delete dispatch claim: %w", err)
	}
	return nil
}

// ClearDispatchClaim is the OPERATOR's clear: it deletes a slot version's still-'pending' claim
// whichever job holds it, which is what acting on a StuckDispatchClaims report means (the owning
// job is presumed dead, so there is no live claimant to name). It is the repository form of the
// manual DELETE an operator would otherwise run, kept separate from DeleteDispatchClaim so no dispatch
// path can release a claim it does not own. Only a 'pending' row is ever deleted; a dispatch
// whose claim this clears and that later returns gets ErrDispatchClaimLost from UpsertCampaign
// once another row holds the slot, and its own release is then a no-op.
func (r *CampaignRepo) ClearDispatchClaim(ctx context.Context, briefID string, platform model.Provider, variant string, slotVersion int) error {
	q := `DELETE FROM campaigns WHERE brief_id=$1 AND platform=$2 AND variant=$3 AND slot_version=$4 AND status='pending'`
	if _, err := r.db.Exec(ctx, q, briefID, string(platform), model.NormalizeVariant(variant), model.NormalizeSlotVersion(slotVersion)); err != nil {
		return fmt.Errorf("clear dispatch claim: %w", err)
	}
	return nil
}

// reclaimRetainedPartialLockQuery reads, under FOR UPDATE OF c, the row ReclaimRetainedPartial
// would hand to a new job, with the claiming job's status the way abandonCampaignLockQuery reads
// it: LEFT JOINed, so a job the retention sweep pruned reads as finished.
const reclaimRetainedPartialLockQuery = `SELECT c.status, COALESCE(c.platform_campaign_id, ''), c.job_id::text, j.status
	FROM campaigns c LEFT JOIN campaign_jobs j ON j.id = c.job_id
	WHERE c.id=$1 AND c.brief_id=$2 AND c.project_id=$3 AND c.platform=$4 AND c.variant=$5 AND c.slot_version=$6
	FOR UPDATE OF c`

// reclaimRetainedPartialQuery moves the row's claim to the new job and names who moved it
// (updated_by, COALESCE as in the upsert's conflict arm), and changes nothing else: the upstream id,
// its binding stamp, the result and the version all stay as the failed attempt left them.
const reclaimRetainedPartialQuery = `UPDATE campaigns SET job_id=$2::uuid, updated_by=COALESCE($3, updated_by) WHERE id=$1
	RETURNING ` + campaignCols

// ReclaimRetainedPartial hands a retained partial to jobID (#898). See domain.CampaignRepository.
//
// The slot lock orders it against a claim, an adopt and an upsert of the same slot, and the row
// lock against an abandon of the row (which takes FOR UPDATE on it too). Every condition is
// re-read under them: two retries that both read the row reclaim it once, because the second
// finds job_id is no longer the job it read.
func (r *CampaignRepo) ReclaimRetainedPartial(ctx context.Context, c *model.Campaign, jobID string, by *model.Actor) (*model.Campaign, error) {
	if c == nil || c.JobID == nil || strings.TrimSpace(jobID) == "" || c.PlatformCampaignID == "" {
		return nil, nil
	}
	variant := model.NormalizeVariant(c.Variant)
	slotVersion := model.NormalizeSlotVersion(c.SlotVersion)
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("reclaim retained partial: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if lerr := lockCampaignSlot(ctx, tx, c.BriefID, c.Platform, variant); lerr != nil {
		return nil, fmt.Errorf("reclaim retained partial: %w", lerr)
	}
	var (
		status, upstreamID string
		heldBy, jobStatus  *string
	)
	serr := tx.QueryRow(ctx, reclaimRetainedPartialLockQuery, c.ID, c.BriefID, c.ProjectID, string(c.Platform), variant, slotVersion).
		Scan(&status, &upstreamID, &heldBy, &jobStatus)
	if errors.Is(serr, pgx.ErrNoRows) {
		return nil, nil
	}
	if serr != nil {
		return nil, fmt.Errorf("reclaim retained partial: lock campaign: %w", serr)
	}
	var js *model.JobStatus
	if jobStatus != nil {
		s := model.JobStatus(*jobStatus)
		js = &s
	}
	if status != model.CampaignStatusPending || upstreamID != c.PlatformCampaignID || heldBy == nil || *heldBy != *c.JobID ||
		!model.CampaignAbandonable(status, true, js) {
		return nil, nil
	}
	updatedBy, err := marshalActor(by)
	if err != nil {
		return nil, fmt.Errorf("reclaim retained partial: %w", err)
	}
	row, err := scanCampaign(tx.QueryRow(ctx, reclaimRetainedPartialQuery, c.ID, jobID, updatedBy))
	if err != nil {
		return nil, fmt.Errorf("reclaim retained partial: %w", err)
	}
	if cerr := tx.Commit(ctx); cerr != nil {
		return nil, fmt.Errorf("reclaim retained partial: commit: %w", cerr)
	}
	return row, nil
}

// reserveDispatchCampaignQuery writes the upstream id on the job's own pending claim, unless the
// claim already holds a different one. platform_bound_at is stamped as upsertCampaignQuery stamps
// it, when the row gains an id it did not hold; the later upsert of the same id keeps the stamp.
// The version and the index are left alone: the row is still a pending claim, and the dispatch's
// own upsert writes the version and the index message when it records the result.
const reserveDispatchCampaignQuery = `UPDATE campaigns SET platform_campaign_id=$1,
	platform_bound_at=CASE WHEN NULLIF(platform_campaign_id, '') IS NULL THEN clock_timestamp() ELSE platform_bound_at END
	WHERE brief_id=$2 AND project_id=$3 AND platform=$4 AND variant=$5 AND slot_version=$6
	  AND status='pending' AND job_id=$7::uuid
	  AND (NULLIF(platform_campaign_id, '') IS NULL OR platform_campaign_id=$1)`

// ReserveDispatchCampaign binds an upstream id to the job's pending claim before the dispatch
// writes to it (#898). See domain.CampaignRepository.
//
// The rule is AdoptCampaign's, in its order: the slot lock, then refuseLegacyBinding's binding
// lock and check, then the write the per-provider unique index arbitrates. A violation of that
// index is ErrPlatformCampaignAlreadyBound, exactly as it is for an adopt or an upsert.
func (r *CampaignRepo) ReserveDispatchCampaign(ctx context.Context, projectID, briefID string, platform model.Provider, variant string, slotVersion int, jobID, platformCampaignID string) error {
	if strings.TrimSpace(jobID) == "" || strings.TrimSpace(platformCampaignID) == "" {
		return fmt.Errorf("reserve dispatch campaign: %w: a job id and an upstream id are required", domain.ErrDispatchClaimNotReservable)
	}
	variant = model.NormalizeVariant(variant)
	slotVersion = model.NormalizeSlotVersion(slotVersion)
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("reserve dispatch campaign: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if lerr := lockCampaignSlot(ctx, tx, briefID, platform, variant); lerr != nil {
		return fmt.Errorf("reserve dispatch campaign: %w", lerr)
	}
	if lerr := refuseLegacyBinding(ctx, tx, "reserve dispatch campaign", &model.Campaign{
		BriefID: briefID, Platform: platform, Variant: variant, SlotVersion: slotVersion, PlatformCampaignID: platformCampaignID,
	}); lerr != nil {
		return lerr
	}
	tag, err := tx.Exec(ctx, reserveDispatchCampaignQuery, platformCampaignID, briefID, projectID, string(platform), variant, slotVersion, jobID)
	if err != nil {
		if isPlatformCampaignBindingViolation(err) {
			return fmt.Errorf("reserve dispatch campaign: %w: %s campaign %s is already bound to another brief",
				domain.ErrPlatformCampaignAlreadyBound, platform, platformCampaignID)
		}
		return fmt.Errorf("reserve dispatch campaign: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("reserve dispatch campaign: %w: no pending claim of job %s on %s slot version %d that is free for campaign %s",
			domain.ErrDispatchClaimNotReservable, jobID, platform, slotVersion, platformCampaignID)
	}
	if cerr := tx.Commit(ctx); cerr != nil {
		return fmt.Errorf("reserve dispatch campaign: commit: %w", cerr)
	}
	return nil
}

const campaignCols = `id::text, project_id::text, brief_id::text, job_id::text, platform, variant, slot_version, platform_campaign_id, campaign_name,
	status, budget_amount, budget_type, start_date, end_date, config_snapshot, result, version,
	created_by, updated_by, ran_on_system_account, created_at, updated_at, max_cpc_bid::float8, bidding_strategy,
	funnel_stage, tactic`

// getCampaignQuery and getCampaignByPlatformQuery both exclude soft-deleted rows;
// pinned by TestCampaignRepo_ReadsExcludeSoftDeleted.
const getCampaignQuery = `SELECT ` + campaignCols + ` FROM campaigns
	WHERE id=$1 AND brief_id=$2 AND project_id=$3 AND status <> 'deleted'`

// getCampaignByPlatformQuery's exclusion of deleted rows is load-bearing for
// dispatch, not just cosmetic: the orchestrator uses this lookup to decide whether a
// (brief, platform) pair has ALREADY been dispatched. A deleted campaign's slot is
// free by design, so it must read as "not dispatched" — otherwise the idempotency
// check would see the deleted row and refuse the re-dispatch that deleting the
// campaign exists to enable.
//
// Since 000037 a slot can hold several live rows, one per slot_version, so this returns the
// LATEST: that is the campaign a retry is retrying, and the one a new-version request builds
// on. slot_version is unique among a slot's live rows (the partial unique index), so the
// ORDER BY is total and LIMIT 1 is deterministic.
const getCampaignByPlatformQuery = `SELECT ` + campaignCols + ` FROM campaigns
	WHERE brief_id=$1 AND platform=$2 AND project_id=$3 AND variant=$4 AND status <> 'deleted'
	ORDER BY slot_version DESC
	LIMIT 1`

// getCampaignByPlatformWithMaxSlotVersionQuery is getCampaignByPlatformQuery plus, as a scalar
// subquery in the SAME statement (one snapshot), the highest slot_version ever used on the slot.
// The subquery deliberately does NOT exclude deleted rows: a deleted campaign's version is used,
// since its upstream campaign still carries the name that version composed. See
// GetCampaignByPlatformWithMaxSlotVersion.
//
// The outer read does NOT filter deleted rows either: it ranks live rows first and returns the
// latest one, falling back to the latest DELETED row, flagged by is_live. When every version on
// the slot is deleted there is still a row to carry the maximum; filtering would return none,
// and a new_version would restart at version 1 and recompose the deleted campaign's name.
//
// live_ids, a third subquery in the same statement, lists every live row on the slot for a
// claim's domain.SlotSeen (#740).
const getCampaignByPlatformWithMaxSlotVersionQuery = `SELECT ` + campaignCols + `,
	(SELECT COALESCE(MAX(h.slot_version), 0) FROM campaigns h
	  WHERE h.brief_id=$1 AND h.platform=$2 AND h.project_id=$3 AND h.variant=$4) AS max_slot_version,
	status <> 'deleted' AS is_live,
	(SELECT COALESCE(array_agg(l.id::text), '{}') FROM campaigns l
	  WHERE l.brief_id=$1 AND l.platform=$2 AND l.project_id=$3 AND l.variant=$4 AND l.status <> 'deleted') AS live_ids
	FROM campaigns
	WHERE brief_id=$1 AND platform=$2 AND project_id=$3 AND variant=$4
	ORDER BY (status <> 'deleted') DESC, slot_version DESC
	LIMIT 1`

// getCampaignBySlotQuery reads ONE slot version's live row. It is what the claim reads back:
// the row that won (ours, or the one we conflicted with) is the one at that slot version,
// which is not necessarily the latest. At most one live row matches
// (uq_campaigns_brief_platform_variant_slot_version_live).
const getCampaignBySlotQuery = `SELECT ` + campaignCols + ` FROM campaigns
	WHERE brief_id=$1 AND platform=$2 AND project_id=$3 AND variant=$4 AND slot_version=$5
	  AND status <> 'deleted'`

// listCampaignsForBriefQuery excludes soft-deleted rows for the same reason
// getCampaignQuery does: a deleted campaign is invisible to reads.
//
// The ORDER BY is a CONTRACT, not a nicety. The caller renders these rows as a table and
// reads it repeatedly while a campaign runs; without a total order Postgres may return the
// same rows in a different sequence between two reads and the table would reshuffle under
// the operator.
//
// (platform, variant, slot_version) is total here because
// uq_campaigns_brief_platform_variant_slot_version_live (migration 000037) is UNIQUE on
// (brief_id, platform, variant, slot_version) WHERE status <> 'deleted' — the SAME predicate
// this query filters on — so no id tie-break is needed.
//
// created_at would NOT be total: rows dispatched in one job share a transaction timestamp,
// because now() is TRANSACTION-start time.
const listCampaignsForBriefQuery = `SELECT ` + campaignCols + ` FROM campaigns
	WHERE brief_id=$1 AND project_id=$2 AND status <> 'deleted'
	ORDER BY platform ASC, variant ASC, slot_version ASC`

// ListCampaignsForBrief returns every live campaign under a brief.
func (r *CampaignRepo) ListCampaignsForBrief(ctx context.Context, projectID, briefID string) ([]*model.Campaign, error) {
	rows, err := r.db.Query(ctx, listCampaignsForBriefQuery, briefID, projectID)
	if err != nil {
		return nil, fmt.Errorf("list campaigns for brief: %w", err)
	}
	defer rows.Close()

	// Non-nil zero-length rather than a nil slice: this is the "brief has no campaigns"
	// answer, and it is an ordinary state rather than an absence of data.
	out := make([]*model.Campaign, 0)
	for rows.Next() {
		c, serr := scanCampaign(rows)
		if serr != nil {
			return nil, fmt.Errorf("scan campaign for brief: %w", serr)
		}
		out = append(out, c)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("iterate campaigns for brief: %w", rerr)
	}
	return out, nil
}

// listProjectPlatformCampaignIDsQuery returns the PLATFORM ids of a project's live campaigns on
// one provider.
//
// project_id is in the WHERE clause, not applied by the caller after the fact: a Go-side filter
// over an unscoped read is the same cross-tenant exposure one layer up, and it would be invisible
// in review because the call site would look identical.
//
// Two columns are selected, platform_campaign_id and result, and nothing else. The caller scopes a
// GAQL query with the ids; result carries their provenance (see below). Selecting whole rows would
// hand it credentials-adjacent fields it has no use for.
//
// Rows with an EMPTY platform_campaign_id are excluded: a claimed-but-not-yet-dispatched campaign
// has no upstream id, and an empty string in an IN list would either match nothing or, worse,
// widen the predicate depending on how it is rendered. status <> 'deleted' matches every other
// read here — a soft-deleted campaign is invisible.
//
// DISTINCT because a caller only needs each upstream id once; ORDER BY makes the generated query
// text stable, which keeps it comparable between reads and in tests.
// `result` travels with each id because the id ALONE cannot be scoped safely: a
// platform_campaign_id is a bare numeric unique only within the customer it was created
// under, and the creating customer is recorded in this JSON blob. The caller matches it
// against the connection's CURRENT customer before querying, exactly as ReadMetrics does —
// without it, a re-pointed connection can select an unrelated campaign of the same id.
//
// DISTINCT is on the PAIR rather than the id alone: two rows may share an upstream id only
// if they also share provenance, and collapsing on the id would discard the evidence.
const listProjectPlatformCampaignIDsQuery = `SELECT DISTINCT platform_campaign_id, result FROM campaigns
	WHERE project_id=$1 AND platform=$2 AND status <> 'deleted'
	  AND platform_campaign_id IS NOT NULL AND platform_campaign_id <> ''
	ORDER BY platform_campaign_id ASC`

// ListProjectPlatformCampaignIDs returns the upstream campaign ids this project owns on platform.
//
// Returns an EMPTY slice, not an error, when the project has dispatched nothing to that platform.
// That is an ordinary state — a project that has not run a campaign yet — and the caller renders
// it as an empty result rather than a failure.
func (r *CampaignRepo) ListProjectPlatformCampaignIDs(ctx context.Context, projectID string, platform model.Provider) ([]model.ProjectCampaignScope, error) {
	return r.queryProjectCampaignScope(ctx, listProjectPlatformCampaignIDsQuery, "project platform campaign ids", projectID, platform)
}

// listProjectPlatformDeletedCampaignIDsQuery is listProjectPlatformCampaignIDsQuery's complement
// on status: the project's SOFT-DELETED campaigns with an upstream id, scoped by project_id and
// platform in SQL for the same reason. A local delete does not touch the ad platform, so the
// account monitor reads these too — a deleted campaign may still be spending.
//
// The NOT EXISTS hands the campaign to its LATEST owner. The per-platform binding indexes cover
// live rows only, so once this project deletes its row another project can adopt the same
// upstream campaign; from then on it is that project's campaign and must not stay in this
// project's monitor. Another project's row takes it over when it is live, OR when it bound the
// id later than this one whatever its status: if the adopter then deletes its row too, a
// live-only test would find no owner left and hand the campaign — with the adopter's budget and
// spend — back to this project.
//
// "Bound later" is platform_bound_at (000048), NOT created_at. A dispatch's created_at is its
// claim INSERT, made before the platform call; a dispatch that binds an EXISTING upstream
// campaign (Google's adoptExisting, Meta's same-name reuse) can claim, wait out another
// project's adopt-then-delete, and only then bind, so ordering by created_at would rank the
// current owner first and expose its budget and spend to the former one. COALESCE to created_at
// for rows with no stamp — written before 000048 or by an N-1 binary during a rollout — which is
// exact for adoptions and the only evidence those rows carry. Matched on the id
// alone, not its provenance: on Reddit and X an id is only unique within an account, so another
// account's row with the same id also hides this one — the conservative direction for a read
// that exists to keep projects apart.
// Shared by the deleted precheck and the final monitor snapshot; the ownership rule
// must not drift between the two reads.
const monitorCampaignNotTakenOver = `NOT EXISTS (SELECT 1 FROM campaigns l
	    WHERE l.platform = c.platform AND l.platform_campaign_id = c.platform_campaign_id
	      AND l.project_id <> c.project_id
	      AND (l.status <> 'deleted'
	        OR COALESCE(l.platform_bound_at, l.created_at) > COALESCE(c.platform_bound_at, c.created_at)))`

const listProjectPlatformDeletedCampaignIDsQuery = `SELECT DISTINCT c.platform_campaign_id, c.result FROM campaigns c
	WHERE c.project_id=$1 AND c.platform=$2 AND c.status = 'deleted'
	  AND c.platform_campaign_id IS NOT NULL AND c.platform_campaign_id <> ''
	  AND ` + monitorCampaignNotTakenOver + `
	ORDER BY c.platform_campaign_id ASC`

// ListProjectPlatformDeletedCampaignIDs returns the upstream campaign ids of this project's
// soft-deleted campaigns on platform. Returns an EMPTY slice, not an error, when there are none.
func (r *CampaignRepo) ListProjectPlatformDeletedCampaignIDs(ctx context.Context, projectID string, platform model.Provider) ([]model.ProjectCampaignScope, error) {
	return r.queryProjectCampaignScope(ctx, listProjectPlatformDeletedCampaignIDsQuery, "project platform deleted campaign ids", projectID, platform)
}

// listProjectPlatformMonitorCampaignIDsQuery sees live rows, deleted rows and competing
// bindings in one statement snapshot. Repeating the two precheck queries would allow a
// delete/adopt between them to retain an id that was live only in the first snapshot.
const listProjectPlatformMonitorCampaignIDsQuery = `SELECT DISTINCT c.platform_campaign_id, c.result FROM campaigns c
	WHERE c.project_id=$1 AND c.platform=$2
	  AND c.platform_campaign_id IS NOT NULL AND c.platform_campaign_id <> ''
	  AND (c.status <> 'deleted' OR ` + monitorCampaignNotTakenOver + `)
	ORDER BY c.platform_campaign_id ASC`

// ListProjectPlatformMonitorCampaignIDs returns the project's current monitor bindings.
func (r *CampaignRepo) ListProjectPlatformMonitorCampaignIDs(ctx context.Context, projectID string, platform model.Provider) ([]model.ProjectCampaignScope, error) {
	return r.queryProjectCampaignScope(ctx, listProjectPlatformMonitorCampaignIDsQuery, "project platform monitor campaign ids", projectID, platform)
}

// recordedCampaignOwnersQuery lists every row recording one of the ids, each id's rows ranked
// as monitorCampaignNotTakenOver ranks owners: live first, then the latest binding
// (platform_bound_at, else created_at). Deliberately NOT scoped by project: it serves the
// account-wide monitor (#672; any campaign_manager since #748), and it returns only the id,
// project and provenance blob.
const recordedCampaignOwnersQuery = `SELECT platform_campaign_id, project_id, result FROM campaigns
	WHERE platform=$1 AND platform_campaign_id = ANY($2)
	ORDER BY platform_campaign_id, (status <> 'deleted') DESC, COALESCE(platform_bound_at, created_at) DESC, id DESC`

// RecordedCampaignOwners lists the rows recording ids on platform, in preference order per id.
// An empty ids answers an empty slice without a query.
func (r *CampaignRepo) RecordedCampaignOwners(ctx context.Context, platform model.Provider, ids []string) ([]model.RecordedCampaignOwner, error) {
	out := make([]model.RecordedCampaignOwner, 0, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := r.db.Query(ctx, recordedCampaignOwnersQuery, string(platform), ids)
	if err != nil {
		return nil, fmt.Errorf("list recorded campaign owners: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var o model.RecordedCampaignOwner
		if serr := rows.Scan(&o.PlatformCampaignID, &o.ProjectID, &o.Result); serr != nil {
			return nil, fmt.Errorf("scan recorded campaign owners: %w", serr)
		}
		out = append(out, o)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("iterate recorded campaign owners: %w", rerr)
	}
	return out, nil
}

// queryProjectCampaignScope runs one of the (platform_campaign_id, result) scope queries above;
// what names the read in its errors.
func (r *CampaignRepo) queryProjectCampaignScope(ctx context.Context, query, what, projectID string, platform model.Provider) ([]model.ProjectCampaignScope, error) {
	rows, err := r.db.Query(ctx, query, projectID, platform)
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", what, err)
	}
	defer rows.Close()

	out := make([]model.ProjectCampaignScope, 0)
	for rows.Next() {
		var (
			id     string
			result []byte
		)
		if serr := rows.Scan(&id, &result); serr != nil {
			return nil, fmt.Errorf("scan %s: %w", what, serr)
		}
		out = append(out, model.ProjectCampaignScope{PlatformCampaignID: id, Result: result})
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("iterate %s: %w", what, rerr)
	}
	return out, nil
}

// listRecentProjectPlatformCampaignsQuery returns a project's dispatched campaigns on one
// provider, NEWEST FIRST, at most $3 of them — soft-deleted ones INCLUDED. It feeds the HubSpot email account monitor
// (LFXV2-2665), which reads statistics per recorded email and so must bound how many it asks
// about.
//
// project_id and platform are in the WHERE clause for the reason given on
// listProjectPlatformCampaignIDsQuery: a Go-side filter over an unscoped read is the cross-tenant
// exposure one layer up. Rows with no upstream id are excluded (nothing to read). Soft-deleted
// rows are deliberately KEPT, unlike every other read here: deleting a campaign is local-only and
// neither stops nor deletes the HubSpot email, so an email sent after the delete is still the
// project's send, and dropping the row would hide it (a project whose only campaign was deleted
// would read as empty without HubSpot being asked). The caller marks such rows from `status`.
//
// Whole rows, unlike the scope query above: the monitor needs the campaign's own id and name to
// label each email, and the Result blob for the creating portal and any A/B variant email.
//
// The caller passes its cap PLUS ONE as $3 and treats an extra row as "there were more" — the
// plus-one read is how it learns rows exist beyond the cap without counting the whole table.
// The monitor reports it as emails_truncated. The ORDER BY is
// total: created_at alone is not (rows dispatched in one transaction share now()), so id breaks
// the tie and a repeated read selects the same rows.
const listRecentProjectPlatformCampaignsQuery = `SELECT ` + campaignCols + ` FROM campaigns
	WHERE project_id=$1 AND platform=$2
	  AND platform_campaign_id IS NOT NULL AND platform_campaign_id <> ''
	ORDER BY created_at DESC, id DESC
	LIMIT $3`

// ListRecentProjectPlatformCampaigns returns at most limit of the project's dispatched campaigns
// on platform (soft-deleted included), newest first. An EMPTY slice, not an error, when there are none. A
// non-positive limit is refused rather than read as "no limit".
func (r *CampaignRepo) ListRecentProjectPlatformCampaigns(ctx context.Context, projectID string, platform model.Provider, limit int) ([]*model.Campaign, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("list recent project platform campaigns: limit must be positive, got %d", limit)
	}
	rows, err := r.db.Query(ctx, listRecentProjectPlatformCampaignsQuery, projectID, string(platform), limit)
	if err != nil {
		return nil, fmt.Errorf("list recent project platform campaigns: %w", err)
	}
	defer rows.Close()

	out := make([]*model.Campaign, 0)
	for rows.Next() {
		c, serr := scanCampaign(rows)
		if serr != nil {
			return nil, fmt.Errorf("scan recent project platform campaign: %w", serr)
		}
		out = append(out, c)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("iterate recent project platform campaigns: %w", rerr)
	}
	return out, nil
}

// resolvePlatformCampaignQuery finds the campaign rows a project owns for one upstream id.
//
// It selects the BRIEF and the campaign's own id, which is what makes an action addressable:
// the mutation routes are brief- and campaign-scoped, while the keyword rows a caller acts on
// carry only the platform's numeric id.
//
// FOR GOOGLE ADS, LINKEDIN AND META, AT MOST ONE ROW CAN MATCH, enforced by the schema rather
// than by this query: migrations 000020, 000042 and 000043 create UNIQUE indexes on
// (platform, platform_campaign_id) scoped to each of those platforms. They are GLOBAL — no
// project_id column — so adding project_id can only narrow one row to zero or one.
//
// FOR MICROSOFT ADVERTISING, REDDIT AND X MORE THAN ONE LIVE ROW CAN MATCH: their binding indexes
// (000044-000046) are keyed on the AD ACCOUNT too (Microsoft mints ids per account; Reddit and X
// do not document theirs as global), so a project whose connection was re-pointed to another
// account can hold one live row per account for the same id — and a legacy row that records no
// account is not constrained at all. The return-every-row shape is therefore LOAD-BEARING there,
// not merely defensive: no LIMIT and no DISTINCT, so the caller
// sees every match and refuses rather than acting on whichever row sorted first. Ordered by id so
// a repeated call answers identically.
const resolvePlatformCampaignQuery = `SELECT id, brief_id FROM campaigns
	WHERE project_id=$1 AND platform=$2 AND platform_campaign_id=$3 AND status <> 'deleted'
	ORDER BY id ASC`

// ResolvePlatformCampaign returns every live campaign this project holds for one upstream
// campaign id on platform.
//
// EMPTY is not an error, for the same reason it is not in ListProjectPlatformCampaignIDs: a
// caller naming a campaign this project does not own is an ordinary refusal the service layer
// reports, not a database fault. Soft-deleted rows are excluded, matching every other read.
func (r *CampaignRepo) ResolvePlatformCampaign(ctx context.Context, projectID string, platform model.Provider, platformCampaignID string) ([]model.LocalCampaignRef, error) {
	rows, err := r.db.Query(ctx, resolvePlatformCampaignQuery, projectID, platform, platformCampaignID)
	if err != nil {
		return nil, fmt.Errorf("resolve platform campaign: %w", err)
	}
	defer rows.Close()

	out := make([]model.LocalCampaignRef, 0)
	for rows.Next() {
		var ref model.LocalCampaignRef
		if serr := rows.Scan(&ref.CampaignID, &ref.BriefID); serr != nil {
			return nil, fmt.Errorf("scan local campaign ref: %w", serr)
		}
		out = append(out, ref)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("iterate local campaign refs: %w", rerr)
	}
	return out, nil
}

// GetCampaign returns a single campaign under a brief. Soft-deleted campaigns are
// invisible to reads: a deleted campaign returns ErrNotFound (404), matching
// domain.ErrNotFound's contract ("does not exist, or has been soft-deleted") and
// the brief layer, where an archived brief is likewise unreadable. The row is
// retained in the table for audit and for its platform_campaign_id, not for serving.
func (r *CampaignRepo) GetCampaign(ctx context.Context, projectID, briefID, id string) (*model.Campaign, error) {
	c, err := scanCampaign(r.db.QueryRow(ctx, getCampaignQuery, id, briefID, projectID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("get campaign: %w", err)
	}
	return c, nil
}

// GetCampaignByPlatform returns the LATEST live campaign for a (brief, platform, variant)
// slot — see getCampaignByPlatformQuery. It is scoped by
// project_id for tenant isolation (defense-in-depth), matching GetCampaign and
// ClaimCampaignDispatch — brief_id is a globally-unique UUID, so this guards a
// future direct caller from reading across tenants with an attacker-influenced
// briefID.
func (r *CampaignRepo) GetCampaignByPlatform(ctx context.Context, projectID, briefID string, platform model.Provider, variant string) (*model.Campaign, error) {
	c, err := scanCampaign(r.db.QueryRow(ctx, getCampaignByPlatformQuery, briefID, string(platform), projectID, model.NormalizeVariant(variant)))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("get campaign by platform: %w", err)
	}
	return c, nil
}

// GetCampaignByPlatformWithMaxSlotVersion returns the slot's latest live campaign and the
// highest slot version it has ever used, deleted rows included, from one statement. When the
// slot has no live campaign it returns ErrNotFound WITH that maximum (0 for a slot never used):
// a new_version on a slot whose campaigns were all deleted must still number past them. liveIDs
// are every live row's id on the slot, from the same statement.
func (r *CampaignRepo) GetCampaignByPlatformWithMaxSlotVersion(ctx context.Context, projectID, briefID string, platform model.Provider, variant string) (*model.Campaign, int, []string, error) {
	var (
		maxUsed int
		live    bool
		liveIDs []string
	)
	row := r.db.QueryRow(ctx, getCampaignByPlatformWithMaxSlotVersionQuery, briefID, string(platform), projectID, model.NormalizeVariant(variant))
	c, err := scanCampaign(trailingScanRow{row: row, extra: []any{&maxUsed, &live, &liveIDs}})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, 0, nil, domain.ErrNotFound
		}
		return nil, 0, nil, fmt.Errorf("get campaign by platform with max slot version: %w", err)
	}
	if !live {
		return nil, maxUsed, nil, domain.ErrNotFound
	}
	return c, maxUsed, liveIDs, nil
}

// trailingScanRow lets scanCampaign read a row that carries extra columns after campaignCols:
// it appends extra's destinations to the ones scanCampaign passes.
type trailingScanRow struct {
	row   pgx.Row
	extra []any
}

func (t trailingScanRow) Scan(dest ...any) error {
	return t.row.Scan(append(dest, t.extra...)...)
}

// getCampaignBySlot returns the live campaign at one slot version, or ErrNotFound.
func (r *CampaignRepo) getCampaignBySlot(ctx context.Context, projectID, briefID string, platform model.Provider, variant string, slotVersion int) (*model.Campaign, error) {
	c, err := scanCampaign(r.db.QueryRow(ctx, getCampaignBySlotQuery, briefID, string(platform), projectID,
		model.NormalizeVariant(variant), model.NormalizeSlotVersion(slotVersion)))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("get campaign by slot: %w", err)
	}
	return c, nil
}

// upsertCampaignQuery's conflict target carries the partial index's predicate — see
// claimCampaignDispatchQuery for why it is mandatory. A soft-deleted row sits outside
// the index, so an upsert after a delete INSERTs a fresh campaign rather than
// resurrecting the deleted one; the deleted row is preserved as the audit trail of
// whatever may still exist upstream.
const upsertCampaignQuery = `INSERT INTO campaigns
	(project_id, brief_id, job_id, platform, variant, platform_campaign_id, campaign_name, status,
	 budget_amount, budget_type, start_date, end_date, config_snapshot, result, created_by, updated_by,
	 ran_on_system_account, slot_version, max_cpc_bid, bidding_strategy, platform_bound_at,
	 funnel_stage, tactic)
	VALUES ($1,$2,$3,$4,$16,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$17,$18,$19,$20,
	        CASE WHEN NULLIF($5::text, '') IS NOT NULL THEN clock_timestamp() END,
	        $21, $22)
	ON CONFLICT (brief_id, platform, variant, slot_version) WHERE status <> 'deleted' DO UPDATE SET
		job_id=EXCLUDED.job_id, platform_campaign_id=EXCLUDED.platform_campaign_id,
		-- platform_bound_at (000048) is stamped when this write gives the row an upstream id it
		-- did not hold — on a normal dispatch, this arm finalizing the claim. created_at cannot
		-- stand in for it: the claim INSERT set that before the platform call, and a dispatch
		-- that binds an EXISTING upstream campaign can finish after another project adopted and
		-- deleted it (see listProjectPlatformDeletedCampaignIDsQuery). The owning job's re-upsert
		-- of the same id keeps the first stamp. clock_timestamp(), not now(): the stamp orders
		-- bindings, so it is when this statement ran, not when its transaction began.
		platform_bound_at=CASE
			WHEN NULLIF(EXCLUDED.platform_campaign_id, '') IS NOT NULL
			 AND EXCLUDED.platform_campaign_id IS DISTINCT FROM NULLIF(campaigns.platform_campaign_id, '')
			THEN clock_timestamp()
			ELSE campaigns.platform_bound_at
		END,
		campaign_name=EXCLUDED.campaign_name, status=EXCLUDED.status,
		budget_amount=EXCLUDED.budget_amount, budget_type=EXCLUDED.budget_type,
		start_date=EXCLUDED.start_date, end_date=EXCLUDED.end_date,
		config_snapshot=EXCLUDED.config_snapshot, result=EXCLUDED.result,
		-- The create path's bidding choice (000050) and its starting manual bid (000039), FILLED
		-- ONLY WHILE EMPTY: the STORED value wins. On a normal dispatch this arm lands on the
		-- claim row, whose two columns are still NULL, so the create's values are written. A
		-- bid the update-campaign-bid endpoint set later lives in the same column, and an
		-- upsert reaching this row afterwards (none does today; see created_by below) must not
		-- put the create's starting bid back over it, nor a NULL over either value.
		max_cpc_bid=COALESCE(campaigns.max_cpc_bid, EXCLUDED.max_cpc_bid),
		bidding_strategy=COALESCE(campaigns.bidding_strategy, EXCLUDED.bidding_strategy),
		-- created_by is NOT in the update list. What this arm does, on every path the
		-- orchestrator actually takes, is FINALIZE THE CURRENT CLAIM: dispatchPlatform
		-- reaches an upsert only when ClaimCampaignDispatch returned claimed=true, and
		-- that INSERT stamped created_by moments earlier. Every !claimed branch returns
		-- before this statement — a reusable campaign is reported as a reuse, a retained
		-- partial as a reconcile, a bare pending claim as a skip — so a LATER dispatch of
		-- the same (brief, platform) never reaches here at all. The same holds for the
		-- cases that look like exceptions: a retry re-claims first (the released row is
		-- gone, so the INSERT wins and re-stamps), and a re-dispatch after a soft delete
		-- inserts a fresh row outside the partial unique index.
		--
		-- So the omission is not preventing an overwrite the orchestrator would otherwise
		-- perform; it is REPOSITORY SEMANTICS. UpsertCampaign is a general-purpose method
		-- on a repository, not a private half of dispatchPlatform, and its conflict arm
		-- must be safe for a future caller that reaches it WITHOUT a claim in front of it.
		-- For that caller, copying EXCLUDED.created_by would rewrite the original author
		-- with whoever triggered the most recent write — exactly the information updated_by
		-- exists to carry, and the one thing created_by exists NOT to carry. Under shared
		-- system accounts the ad platform cannot supply the original author, so once
		-- overwritten it is gone for good; the column is worth defending against a caller
		-- that does not exist yet.
		--
		-- COALESCE, not a bare assignment, for the same reason from the other side. The
		-- actor threaded into this arm is whatever attributedActor produced back in
		-- Orchestrator.Start — nil whenever that request carried no authenticated
		-- principal — and a NULL means "not recorded", so writing one over a real actor
		-- would turn "we know who" into "we do not". Unlike created_by above, this one is
		-- reachable TODAY without inventing a caller: the claim and the upsert are two
		-- statements, and only the second can be re-run against a row the first already
		-- stamped (the retained-partial persist and the success persist are both upserts
		-- over the same claim). An unattributed re-persist is an ordinary event.
		updated_by=COALESCE(EXCLUDED.updated_by, campaigns.updated_by),
		-- ran_on_system_account is WRITE-ONCE: this arm fills it only while the stored value
		-- is still NULL, and never revises a value already there.
		--
		-- The column records which ad account actually served this campaign, which is a
		-- historical fact about money already spent. Re-deriving it on a later write would
		-- let a project that connects its own ad account today rewrite who paid for a
		-- campaign the LF funded months ago, turning an audit record into a description of
		-- the current config. Hence the campaigns.ran_on_system_account IS NULL guard
		-- rather than a bare assignment.
		--
		-- It must be a guard rather than a bare OMISSION, though, because the INSERT arm
		-- above is NOT the arm that runs on a normal dispatch. dispatchPlatform reaches an
		-- upsert only after ClaimCampaignDispatch won, and that claim ALREADY INSERTED a
		-- 'pending' row on this exact (brief_id, platform, variant) slot — so the row exists
		-- and the upsert lands HERE, on the conflict arm. Omitting the column therefore did
		-- not protect a historical fact; it discarded the dispatcher's value on every
		-- dispatch and left the column NULL forever, which is the "unknown" state the
		-- three-way column exists to distinguish from a real answer. The claim row is
		-- precisely a row whose provenance is still NULL, so the guard stamps it there.
		-- Pinned by TestLiveClaimThenUpsertPersistsProvenance.
		--
		-- And it must be the IS NULL guard rather than a COALESCE on EXCLUDED. COALESCE is
		-- right for updated_by above but wrong here: it only defends against an incoming
		-- NULL, so a row legitimately holding FALSE ("ran on the project's own account")
		-- would still be upgradable to TRUE by a later write that happens to carry one.
		-- Guarding on the STORED value freezes false and true alike, and an incoming NULL
		-- over a stored NULL is a no-op either way. Pinned by
		-- TestLiveProvenanceIsWrittenOnceThenFrozen.
		ran_on_system_account=CASE
			WHEN campaigns.ran_on_system_account IS NULL THEN EXCLUDED.ran_on_system_account
			ELSE campaigns.ran_on_system_account
		END,
		version=campaigns.version+1, updated_at=now()
	-- The conflict arm finalizes ONLY the claim this write owns. The claim INSERT stamped the
	-- dispatching job's id on the pending row, and that id is what identifies the claimant:
	-- an adopted row has job_id NULL (adoptCampaignQuery does not set it), and a later
	-- dispatch's claim carries ITS job's id. Without this guard a dispatch whose claim was
	-- cleared mid-flight (StuckDispatchClaims → manual delete) would DO UPDATE whatever row
	-- took the slot since — repointing an adoption, or another dispatch's claim, at this
	-- dispatch's upstream id and silently untracking the campaign that row bound.
	--
	-- job_id, not status = 'pending' or an empty platform_campaign_id: those describe the
	-- row's STATE, not who owns it, so they would also match another job's pending claim; and
	-- the owning job legitimately re-upserts its own row after finalizing it. Strict '=', so
	-- a write carrying no job id (NULL) can never match — least of all an adoption's NULL.
	-- Zero rows back is ErrDispatchClaimLost (see UpsertCampaign). Pinned by
	-- TestLiveStaleDispatchUpsertNeverOverwritesAnAdoption.
	WHERE campaigns.job_id = EXCLUDED.job_id
	RETURNING ` + campaignCols

// replaceCampaignQuery refuses to touch a soft-deleted row, so a stale client cannot
// mutate (and effectively resurrect) a campaign that has been deleted.
// claimCampaignVersionQuery reads the campaign at an expected version under the
// advisory lock, without bumping it (ReplaceCampaign does that, co-committed with the
// outbox message).
//
// `status <> 'deleted'` is not decoration here, it is what keeps the claim honest. A
// soft-deleted campaign reads as ABSENT everywhere else — getCampaignQuery,
// getCampaignByPlatformQuery, and replaceCampaignQuery all carry this predicate.
// Without it, a claim on a deleted row whose version happens to match SUCCEEDS, the
// caller goes on to make its paid platform call, and only then does ReplaceCampaign
// (which does exclude deleted rows) fail — leaving the campaign mutated upstream with
// no local record of it. That is the same failure the advisory-lock protocol exists to
// prevent, reached from the other direction.
//
// Declared as a named constant rather than inlined so TestCampaignRepo_ReadsExcludeSoftDeleted
// can hold it to the predicate along with every other campaigns read.
const claimCampaignVersionQuery = `SELECT ` + campaignCols + ` FROM campaigns
	WHERE id=$1 AND brief_id=$2 AND project_id=$3 AND version=$4 AND status <> 'deleted'`

// claimCampaignExistsQuery classifies a no-rows claim as 404 vs 412, and MUST use the
// same liveness predicate as claimCampaignVersionQuery. If the two disagree a
// soft-deleted row counts as "exists" and a correct 404 becomes a 412 — telling the
// caller to reload and retry a campaign that is gone for good.
const claimCampaignExistsQuery = `SELECT EXISTS (
	SELECT 1 FROM campaigns WHERE id=$1 AND brief_id=$2 AND project_id=$3 AND status <> 'deleted')`

const replaceCampaignQuery = `UPDATE campaigns SET
	campaign_name=$1, status=$2, budget_amount=$3, budget_type=$4, start_date=$5, end_date=$6,
	config_snapshot=$7, result=$8,
	-- max_cpc_bid (000039) is written from the loaded row, so every caller that does not
	-- change the bid writes back exactly what it read. Only update-campaign-bid changes it.
	max_cpc_bid=$14,
	-- bidding_strategy (000050) likewise round-trips the loaded row: no update path changes it.
	bidding_strategy=$15,
	-- Same COALESCE reasoning as the upsert's conflict arm: an update whose caller had no
	-- authenticated principal (attributedActor returned nil, having logged it) is an
	-- ordinary unattributed write, not an instruction to forget the last actor we know.
	updated_by=COALESCE($9, updated_by),
	version=version+1, updated_at=now()
	WHERE id=$10 AND brief_id=$11 AND project_id=$12 AND version=$13
	  AND status <> 'deleted'`

// UpsertCampaign records a dispatch result on its (brief, platform, variant, slot
// version), under the per-slot advisory lock. It conflict-updates the live row only when
// that row's job_id is this write's claim (c.JobID); with the claim gone it INSERTs only
// into a slot with no live row at any version. Otherwise it returns
// domain.ErrDispatchClaimLost having written nothing. See domain.CampaignWriter.
func (r *CampaignRepo) UpsertCampaign(ctx context.Context, c *model.Campaign, indexPayload domain.CampaignIndexPayloadFunc) (*model.Campaign, error) {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("upsert campaign: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	createdBy, err := marshalActor(c.CreatedBy)
	if err != nil {
		return nil, fmt.Errorf("upsert campaign: %w", err)
	}
	updatedBy, err := marshalActor(c.UpdatedBy)
	if err != nil {
		return nil, fmt.Errorf("upsert campaign: %w", err)
	}
	// The per-slot lock, because the INSERT arm can create a live row for the slot (on the
	// orchestrator's path only when the claim row is gone by the time the result is
	// persisted — see ClaimCampaignDispatch). The lock ORDERS this write against an adopt or a
	// claim of the same slot; it refuses nothing by itself. What refuses is the ownership check
	// below, which runs under it.
	variant := model.NormalizeVariant(c.Variant)
	if lerr := lockCampaignSlot(ctx, tx, c.BriefID, c.Platform, variant); lerr != nil {
		return nil, fmt.Errorf("upsert campaign: %w", lerr)
	}
	// OWNERSHIP, decided under the slot lock and before any write. Either:
	//   - this job's own claim is the live row at this slot version (same job_id): the
	//     conflict arm finalizes it. Live rows at OTHER versions are expected here — a
	//     new_version claim of slot N is only ever made while slot N-1 is live and complete
	//     (dispatchPlatform), so they were there when this job claimed and say nothing about
	//     whether the claim is still ours; or
	//   - this job's claim is GONE (an operator cleared it), and then the write may only
	//     create a row in a slot that is wholly EMPTY — no live row at any version. Anything
	//     live there now is either a row created after the clear (an adopt, which always takes
	//     slot 1, or another job's claim) or a version this job's slot was claimed beside; in
	//     both cases inserting would put a second live campaign on the slot beside one this
	//     service already tracks, so it is ErrDispatchClaimLost.
	// This is the rule 000022's three-column index used to enforce for the INSERT arm (one live
	// row per slot). Since 000051 dropped that index this check is the ONLY thing enforcing it:
	// the advisory lock alone would let the stale slot-2 INSERT land beside an adopted slot 1.
	// The conflict arm's job_id guard below stays as the statement-level backstop for the same
	// slot version. Pinned by TestLiveStaleSlot2UpsertAfterAnAdoptionIsALostClaim and
	// TestLiveStaleSlot2UpsertIsALostClaimWithoutTheLegacyIndex.
	var ownClaim, occupied bool
	if qerr := tx.QueryRow(ctx, slotOwnershipQuery, c.BriefID, string(c.Platform), variant,
		model.NormalizeSlotVersion(c.SlotVersion), c.JobID).Scan(&ownClaim, &occupied); qerr != nil {
		return nil, fmt.Errorf("upsert campaign: check slot ownership: %w", qerr)
	}
	if !ownClaim && occupied {
		return nil, fmt.Errorf("upsert campaign: %w: %s campaign %s (slot version %d) is no longer held by job %s",
			domain.ErrDispatchClaimLost, c.Platform, c.PlatformCampaignID,
			model.NormalizeSlotVersion(c.SlotVersion), derefStr(c.JobID))
	}
	// The legacy account-less binding gap, closed on the DISPATCH path too, in this transaction
	// and before the upsert (see refuseLegacyBinding).
	//
	// AFTER the slot lock, never before: AdoptCampaign takes the slot lock, then the brief's row
	// lock, then this binding lock, so every transaction that takes both advisory locks takes
	// slot -> binding and none can hold the binding lock while waiting for a slot. The brief row
	// is not a third edge here: this method touches it only through the INSERT arm's FK check
	// (FOR KEY SHARE), after both locks, and an adopt that holds the brief FOR UPDATE and waits
	// for this binding lock is on the same brief and platform — for every account-keyed provider
	// (the only ones refuseLegacyBinding locks for) that is the same default-variant slot, so the
	// slot lock has already serialized the two.
	if lerr := refuseLegacyBinding(ctx, tx, "upsert campaign", c); lerr != nil {
		return nil, lerr
	}

	row := tx.QueryRow(ctx, upsertCampaignQuery,
		c.ProjectID, c.BriefID, c.JobID, string(c.Platform), nullStr(c.PlatformCampaignID),
		c.CampaignName, c.Status, c.BudgetAmount, budgetTypeArg(c.BudgetType),
		c.StartDate, c.EndDate, nullJSON(c.ConfigSnapshot), nullJSON(c.Result),
		createdBy, updatedBy, variant,
		// Passed as *bool so a nil stays a SQL NULL ("unknown") rather than collapsing to
		// false. BOTH arms consume it, and on a normal dispatch it is the CONFLICT arm that
		// does — the claim already INSERTed the row — where a write-once IS NULL guard stamps
		// it if and only if the stored value is still unrecorded. See upsertCampaignQuery.
		c.RanOnSystemAccount,
		// The slot version the claim took. It is part of the conflict target, so a wrong
		// value here would land the result on a different campaign of the same slot.
		model.NormalizeSlotVersion(c.SlotVersion),
		c.MaxCPCBid, biddingStrategyArg(c.BiddingStrategy),
		// The labels (000054) reach ONLY the INSERT arm — a claim cleared mid-flight leaves the
		// slot empty, and the recreated row must keep the stage its upstream name carries. The
		// conflict arm does not name them, so an existing row's labels never change.
		funnelStageArg(c.FunnelStage), tacticArg(c.Tactic),
	)
	upserted, err := scanCampaign(row)
	if err != nil {
		// A dispatch whose platform resolved to an upstream campaign ANOTHER live row already
		// binds (LinkedIn's create path reuses a same-name campaign in its group) violates a
		// per-provider binding index. Named, so the orchestrator reports "already bound" rather
		// than an anonymous persist failure; the caller still retains the claim.
		if isPlatformCampaignBindingViolation(err) {
			return nil, fmt.Errorf("upsert campaign: %w: %s campaign %s is already bound to another brief",
				domain.ErrPlatformCampaignAlreadyBound, c.Platform, c.PlatformCampaignID)
		}
		// The INSERT arm always returns its row, so no row back means the conflict arm's
		// ownership guard declined: the live row on this slot version is not this job's claim.
		// Nothing was written, and the upstream id is named so the caller can keep it.
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("upsert campaign: %w: %s campaign %s (slot version %d) is no longer held by job %s",
				domain.ErrDispatchClaimLost, c.Platform, c.PlatformCampaignID,
				model.NormalizeSlotVersion(c.SlotVersion), derefStr(c.JobID))
		}
		return nil, fmt.Errorf("upsert campaign: %w", err)
	}
	if eerr := enqueueCampaignIndex(ctx, tx, upserted, indexPayload); eerr != nil {
		return nil, fmt.Errorf("upsert campaign: %w", eerr)
	}
	if cerr := tx.Commit(ctx); cerr != nil {
		return nil, fmt.Errorf("upsert campaign: commit: %w", cerr)
	}
	return upserted, nil
}

// adoptCampaignQuery binds an already-existing upstream campaign to a (brief, platform)
// pair that has none. It carries the SAME conflict target and predicate as
// upsertCampaignQuery — see claimCampaignDispatchQuery for why the predicate is mandatory
// — but DO NOTHING where the upsert does DO UPDATE.
//
// That one word is the whole point. Adoption's input is a caller-supplied platform
// campaign id; letting it take the upsert's update arm would repoint an existing binding
// at a different upstream campaign, orphaning the previous one — which keeps spending,
// with nothing in this service left pointing at it. Zero rows back therefore means "this
// pair is already bound", which AdoptCampaign reports as ErrConflict.
//
// A soft-deleted row sits outside the partial index, so a pair whose campaign was deleted
// can be adopted afresh, exactly as it can be re-dispatched.
//
// slot_version is omitted, so the column default makes every adoption the slot's FIRST
// campaign; the conflict target names it because the four-column index is the arbiter
// (000037). Adoption only ever binds an EMPTY slot, so slot 1 is the right answer, not a
// simplification. The service refuses with 409 when GetCampaignByPlatform finds a live row,
// but that read happens outside any lock; what ENFORCES it is AdoptCampaign checking
// slotLiveRowExistsQuery under the per-slot advisory lock. The ON CONFLICT arm stays as the
// statement-level backstop: the four-column index is the arbiter every slot statement names,
// and DO NOTHING is what answers a same-slot-version collision as "already bound" rather than
// as a raw unique violation.
// The variant is BOUND ($4), not the literal 'default' it used to be. Adoption establishes
// the slot from what the platform reports the campaign actually is, and hardcoding 'default'
// here silently discarded that: an adopted Demand Gen campaign landed in the Search slot,
// leaving 'demand-gen' free for a later dispatch to fill with a SECOND paid campaign — the
// exact duplicate the caller-side fix was written to prevent. The conflict target reads the
// same column, so a hardcoded literal also made the DO NOTHING arm arbitrate the wrong slot.
// ran_on_system_account is absent from the column list, so a row bound by THIS entry point
// reads back NULL ("unknown"). That is the honest answer rather than a gap: AdoptCampaign
// binds a campaign that already exists upstream, created outside this service's dispatch path
// — possibly by hand in the platform's own UI — so which credential paid for it is genuinely
// not known here. Stamping the adopting caller's current connection would assert a fact about
// spend that already happened on an account this service never observed.
//
// The service's OTHER adoption path deliberately differs, and the divergence is the point
// rather than an inconsistency. `GoogleAdsDispatcher.Dispatch` can adopt an existing upstream
// campaign mid-dispatch (campaignFromGoogleAdsAdoption); that return happens with the
// resolved credential in scope, so the deferred stampProvenance DOES record which account
// served it. The two paths answer differently because they genuinely know different things:
// one resolved a credential and used it, the other was handed an id by a caller.
//
// platform_bound_at (000048) is stamped unconditionally: an adoption always carries its
// upstream id, so the row is bound the moment it exists. See upsertCampaignQuery.
const adoptCampaignQuery = `INSERT INTO campaigns
	(project_id, brief_id, platform, variant, platform_campaign_id, campaign_name, status, result, created_by, updated_by,
	 platform_bound_at)
	VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$9,clock_timestamp())
	ON CONFLICT (brief_id, platform, variant, slot_version) WHERE status <> 'deleted' DO NOTHING
	RETURNING ` + campaignCols

// lockAdoptBriefQuery re-reads the brief's CURRENT committed state under a row-level exclusive
// lock. Identical in purpose to CreateJobForApprovedBrief's lock: see the long comment there for
// why FOR UPDATE — not a plain re-read, and not the single-statement atomicity of the INSERT — is
// what makes a check-then-write atomic against a concurrent replace or archive.
// Scoped by project_id for tenant isolation: if the brief exists but belongs to another project,
// the lock returns no rows and the caller gets ErrStaleApproval (the existing sentinel for
// "brief not found"), not a success path.
const lockAdoptBriefQuery = `SELECT status, version FROM campaign_briefs WHERE id = $1 AND project_id = $2 FOR UPDATE`

// AdoptCampaign inserts the campaign row binding an existing upstream campaign to a brief.
//
// It returns domain.ErrConflict when the (brief, platform) pair already has a live campaign,
// domain.ErrPlatformCampaignAlreadyBound when a DIFFERENT live row already binds the same upstream
// campaign -- in ANY project, since 000020's index is not project-scoped, and domain.ErrStaleApproval when the brief is no longer approved at
// expectedVersion.
func (r *CampaignRepo) AdoptCampaign(ctx context.Context, c *model.Campaign, expectedVersion int64, indexPayload domain.CampaignIndexPayloadFunc) (*model.Campaign, error) {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("adopt campaign: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// NormalizeVariant, matching every other write path: the column is NOT NULL, and a bare
	// "" would become a THIRD slot alongside 'default' rather than an error.
	variant := model.NormalizeVariant(c.Variant)

	// The per-slot lock FIRST, before the brief's row lock below, and the order is
	// load-bearing. The claim takes this lock and THEN inserts, and that INSERT's foreign-key
	// check takes FOR KEY SHARE on the brief row, which FOR UPDATE blocks. An adopt that held
	// FOR UPDATE on the brief while waiting for this lock would wait on a claim that is
	// waiting on it: a deadlock Postgres breaks by aborting one of them. Lock order
	// slot -> brief, in every transaction that takes both, has no cycle.
	if lerr := lockCampaignSlot(ctx, tx, c.BriefID, c.Platform, variant); lerr != nil {
		return nil, fmt.Errorf("adopt campaign: %w", lerr)
	}

	// The service checked approval BEFORE a platform lookup bounded at 20 seconds, so a
	// ReplaceBrief or ArchiveBrief can commit inside that window and the insert below would
	// bind a paid campaign to a brief that is no longer approved — the approval gate routed
	// around by nothing more than latency. Re-check it here, under the lock, where the check
	// and the insert are one transaction.
	var (
		status  string
		version int64
	)
	if serr := tx.QueryRow(ctx, lockAdoptBriefQuery, c.BriefID, c.ProjectID).Scan(&status, &version); serr != nil {
		if errors.Is(serr, pgx.ErrNoRows) {
			// The brief was deleted between the service's read and this lock, or belongs to
			// another project. There is nothing approved at expectedVersion to bind to, which
			// is what stale means.
			return nil, domain.ErrStaleApproval
		}
		return nil, fmt.Errorf("adopt campaign: lock brief: %w", serr)
	}
	if status != "approved" || version != expectedVersion {
		return nil, domain.ErrStaleApproval
	}

	// LEGACY ROWS on an account-keyed binding index (000044-000046): a live row that records no
	// account is NULL in the index key, so it can neither block nor be blocked by it. Adoption must
	// not use that gap to bind the same upstream campaign a second time, so an id such a row holds
	// is refused as already bound — conservatively, since the legacy row's account is unknown.
	if lerr := refuseLegacyBinding(ctx, tx, "adopt campaign", c); lerr != nil {
		return nil, lerr
	}

	// Both actor columns from ONE value: adoption creates the row and is also the last
	// thing to have touched it, so created_by and updated_by are the same actor. nil is an
	// ordinary outcome and stores NULL — see ClaimCampaignDispatch for why.
	adoptedBy, aerr := marshalActor(c.CreatedBy)
	if aerr != nil {
		return nil, fmt.Errorf("adopt campaign: %w", aerr)
	}
	// THE occupancy check: under the slot lock, ANY live row on the slot — at any slot
	// version — means it is taken. The ON CONFLICT arm alone cannot say this: it compares
	// slot_version 1 only, so a slot whose only live campaign is version 2 (version 1 deleted)
	// would let the adopt in beside it.
	var occupied bool
	if qerr := tx.QueryRow(ctx, slotLiveRowExistsQuery, c.BriefID, string(c.Platform), variant).Scan(&occupied); qerr != nil {
		return nil, fmt.Errorf("adopt campaign: check slot: %w", qerr)
	}
	if occupied {
		return nil, fmt.Errorf("%w: brief %s already has a live %s campaign", domain.ErrConflict, c.BriefID, c.Platform)
	}
	row := tx.QueryRow(ctx, adoptCampaignQuery,
		c.ProjectID, c.BriefID, string(c.Platform), variant,
		nullStr(c.PlatformCampaignID),
		c.CampaignName, c.Status, nullJSON(c.Result), adoptedBy,
	)
	adopted, err := scanCampaign(row)
	if err != nil {
		// The ON CONFLICT clause names ONE index, so uq_campaigns_platform_campaign_live
		// is not swallowed by it — it raises an ordinary unique violation. That is the wanted
		// behaviour and it must be classified separately: the DO NOTHING conflict means "this
		// BRIEF is taken", the unique violation means "this upstream CAMPAIGN is taken", and
		// reporting the second as the first sends the caller to look at the wrong brief.
		// Classified by INDEX, not by "any 23505", so a unique violation on some other index
		// is never misreported as an upstream campaign bound elsewhere.
		if isPlatformCampaignBindingViolation(err) {
			// The other brief is deliberately not named, and neither is its project. Both
			// binding indexes are global (000020 for Google Ads — one shared upstream account
			// across every foundation; 000042 for LinkedIn — globally unique campaign ids), so
			// the conflicting row may belong to a project this caller cannot see. Naming it would turn a 409 into a cross-project disclosure of
			// which briefs exist elsewhere. The caller already knows the campaign id they
			// asked for, which is the part they can act on.
			return nil, fmt.Errorf("%w: %s campaign %s is already bound to a brief",
				domain.ErrPlatformCampaignAlreadyBound, c.Platform, c.PlatformCampaignID)
		}
		// DO NOTHING returns no row on conflict, which pgx reports as ErrNoRows. That is
		// the ONLY way this statement declines: the pair is already bound. Every other
		// scan failure is a real error and must not be reported as a conflict, or a
		// column/type defect would surface to the caller as "already adopted" and send
		// them looking for a campaign that isn't there.
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("%w: brief %s already has a live %s campaign", domain.ErrConflict, c.BriefID, c.Platform)
		}
		return nil, fmt.Errorf("adopt campaign: %w", err)
	}
	if eerr := enqueueCampaignIndex(ctx, tx, adopted, indexPayload); eerr != nil {
		return nil, fmt.Errorf("adopt campaign: %w", eerr)
	}
	if cerr := tx.Commit(ctx); cerr != nil {
		return nil, fmt.Errorf("adopt campaign: commit: %w", cerr)
	}
	return adopted, nil
}

// enqueueCampaignIndex writes a campaign's index message to the outbox inside tx.
//
// EVERY campaign write co-commits, exactly as the brief writes do. Mixing paths does not work:
// while creates went through the outbox and updates published directly, a replayed create could
// land AFTER a newer update or status toggle and overwrite it in the index, leaving search stale
// until some later write happened to repair it. One ordered sequence per row removes that.
//
// It also removes a second hazard specific to campaigns: creation is ASYNC, so the caller's JWT
// could be EXPIRED by publish time and the message rejected outright, with no row to retry.
//
// A nil builder means the caller does not want this write indexed; the write still commits.
func enqueueCampaignIndex(ctx context.Context, tx pgx.Tx, c *model.Campaign, indexPayload domain.CampaignIndexPayloadFunc) error {
	if indexPayload == nil {
		return nil
	}
	payload, err := indexPayload(c)
	if err != nil {
		return fmt.Errorf("build index payload: %w", err)
	}
	return enqueueIndexMessage(ctx, tx, indexObjectTypeCampaign, c.ID, payload)
}

// indexObjectTypeCampaign mirrors indexer.ObjectTypeCampaign. Duplicated rather than imported
// for the same reason as indexObjectTypeBrief: the postgres package must not depend on the
// indexer. Pinned by a test.
const indexObjectTypeCampaign = "campaign"

// replaceCampaignExistsQuery classifies a guarded ReplaceCampaign UPDATE that matched no row.
// status <> 'deleted' mirrors replaceCampaignQuery's own guard (and GetCampaign/DeleteCampaign):
// a soft-deleted row is treated as absent, so a replace against it reports 404 rather than 412.
// Pinned by TestCampaignRepo_ReadsExcludeSoftDeleted.
const replaceCampaignExistsQuery = `SELECT EXISTS (SELECT 1 FROM campaigns WHERE id = $1 AND brief_id = $2 AND project_id = $3 AND status <> 'deleted')`

// ReplaceCampaign replaces mutable fields, gating on expectedVersion. lockToken is the
// CampaignLockToken returned by ClaimCampaignVersion when the caller holds the claim lock for
// this campaign (the zero token otherwise); see the connection-reuse comment below.
func (r *CampaignRepo) ReplaceCampaign(ctx context.Context, c *model.Campaign, expectedVersion int64, lockToken domain.CampaignLockToken, indexPayload domain.CampaignIndexPayloadFunc) (*model.Campaign, error) {
	// RETURNING keeps the write and the snapshot that gets indexed in ONE statement, so the
	// outbox payload is exactly what committed. The prior implementation re-read via
	// GetCampaign after the UPDATE, which could observe a LATER concurrent write and index a
	// snapshot this call never produced.
	//
	// This reuses replaceCampaignQuery (rather than a second, independently-maintained copy)
	// so the soft-delete guard it documents is the guard actually executed here, not just the
	// one a test happens to inspect.
	q := replaceCampaignQuery + `
		RETURNING ` + campaignCols
	// If the caller holds the claim lock for this campaign, the write MUST run on that
	// SAME pooled connection rather than acquiring a second one from the pool: the lock
	// holder pins one connection for the whole claim window, so opening a second here
	// would need a second connection from the pool at the same time. Under a small or
	// saturated pool (pool_max_conns=1 makes it certain) that starves this write behind
	// its own lock holder, blocking every toggle until persistResultTimeout.
	//
	// Use the caller's OWN claimed connection (via lockToken), never activeCampaignLocks.Load
	// by campaign ID: if this caller's session died and a successor's ClaimCampaignVersion
	// already overwrote the map entry, a lookup-by-ID would silently attach this write to the
	// SUCCESSOR's connection instead of this caller's — corrupting the mutual exclusion the
	// lock exists to provide (both writers' effects could land, or one write silently uses the
	// wrong session). lockToken pins the exact connection this caller owns.
	var beginner interface {
		Begin(context.Context) (pgx.Tx, error)
	} = r.db
	if lock, ok := lockToken.Handle().(*campaignLock); ok && lock != nil {
		beginner = lock.conn
	}
	tx, err := beginner.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("replace campaign: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Lock the parent brief FIRST, as the opening statement of this transaction, to order this
	// write against a concurrent CreativeAssetRepo.DeleteAsset. This statement writes EVERY
	// mutable column, config_snapshot included, so every caller -- the config edit, the budget
	// and bid updates, the status toggle's persist -- rewrites the snapshot DeleteAsset reads to
	// decide whether an asset is still referenced. Nothing else orders the two: this UPDATE
	// touches `campaigns` only, and the advisory lock the caller may hold is
	// ClaimCampaignVersion's, keyed on the CAMPAIGN.
	//
	// Being the OPENING statement is load-bearing, not incidental: it is one of the two named
	// claims that make the lock graph acyclic. Both live above lockBriefForAssetWriteQuery, which
	// owns lock order for all three sites; the cost of holding this for the rest of the
	// transaction is in the internal-infrastructure-postgres concept under ReplaceCampaign. Do not
	// restate either here.
	//
	// It is taken unconditionally rather than only when config_snapshot changed, because this
	// statement cannot tell: it writes the column either way, and a caller that "did not change"
	// the config still re-writes the value it read, which is exactly how a concurrently-added
	// reference gets dropped back out.
	//
	// THE ERROR IS CHECKED; THE STATUS IS NOT. briefStatus is read and deliberately never
	// consulted -- the column is projected only because a SELECT ... FOR UPDATE has to select
	// something. The asset-side callers of the sibling query DO act on it (CreateAsset refuses an
	// archived brief), so the asymmetry is worth stating rather than leaving a reader to infer a
	// status check from the variable's name. A replace under an archived brief stays allowed; that
	// is pre-existing behaviour and this change does not alter it. Why the predicate is
	// (brief_id, project_id), and what this scan adds on top of it, are above
	// lockBriefRowForReplaceQuery.
	var briefStatus string
	if lerr := tx.QueryRow(ctx, lockBriefRowForReplaceQuery, c.BriefID, c.ProjectID).Scan(&briefStatus); lerr != nil {
		if errors.Is(lerr, pgx.ErrNoRows) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("replace campaign: lock brief: %w", lerr)
	}

	// Position is the whole point: after the brief lock above, before the UPDATE below. The lock
	// orders this replace against a concurrent DeleteAsset but does not say which of the two won,
	// and when the delete won the snapshot about to be written can name a row that is already
	// gone. See checkNewSnapshotAssetRefs for why the question has to be asked inside this
	// transaction and why it covers only newly introduced ids — do not restate it here.
	if aerr := r.checkNewSnapshotAssetRefs(ctx, tx, c); aerr != nil {
		return nil, aerr
	}

	updatedBy, err := marshalActor(c.UpdatedBy)
	if err != nil {
		return nil, fmt.Errorf("replace campaign: %w", err)
	}
	updated, err := scanCampaign(tx.QueryRow(ctx, q,
		c.CampaignName, c.Status, c.BudgetAmount, budgetTypeArg(c.BudgetType), c.StartDate, c.EndDate,
		nullJSON(c.ConfigSnapshot), nullJSON(c.Result), updatedBy, c.ID, c.BriefID, c.ProjectID, expectedVersion,
		c.MaxCPCBid, biddingStrategyArg(c.BiddingStrategy),
	))
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("replace campaign: %w", err)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		// Distinguish missing from stale version THROUGH THIS TRANSACTION. Calling GetCampaign
		// would acquire a SECOND pool connection while this one still holds the first — with a
		// saturated pool (pool_max_conns=1 makes it certain) an ordinary stale-version request
		// would block until its context expired instead of returning 412.
		var exists bool
		if serr := tx.QueryRow(ctx, replaceCampaignExistsQuery, c.ID, c.BriefID, c.ProjectID).Scan(&exists); serr != nil {
			// Surface a transient read error rather than masking it as a precondition failure,
			// which would make the caller retry with a fresh ETag instead of backing off.
			return nil, fmt.Errorf("replace campaign: classify guarded update: %w", serr)
		}
		if !exists {
			return nil, domain.ErrNotFound
		}
		return nil, domain.ErrPreconditionFailed
	}
	if eerr := enqueueCampaignIndex(ctx, tx, updated, indexPayload); eerr != nil {
		return nil, fmt.Errorf("replace campaign: %w", eerr)
	}
	if cerr := tx.Commit(ctx); cerr != nil {
		return nil, classifyCommitErr("replace campaign", cerr)
	}
	return updated, nil
}

// classifyCommitErr tells the two kinds of COMMIT failure apart.
//
//   - The SERVER answered the COMMIT with an error that settles the transaction (a
//     *pgconn.PgError — e.g. a deferred constraint or trigger raising — or
//     pgx.ErrTxCommitRollback, the server reporting the transaction rolled back): the rollback is
//     CONFIRMED and the error carries no sentinel.
//   - Anything else means the acknowledgement was LOST and the server may have committed: a broken
//     connection, an I/O error, the context ending while the answer was awaited — and the
//     PgErrors whose SQLSTATE itself says the outcome is not known (commitOutcomeUnknownState).
//     Only these carry domain.ErrWriteOutcomeUnknown — the hazard the audience repo's
//     reconcileAmbiguousAudienceCommit handles for its own writes.
func classifyCommitErr(op string, cerr error) error {
	var pgErr *pgconn.PgError
	if errors.As(cerr, &pgErr) && commitOutcomeUnknownState(pgErr.Code) {
		return fmt.Errorf("%s: commit (SQLSTATE %s, outcome unknown): %w: %w", op, pgErr.Code, domain.ErrWriteOutcomeUnknown, cerr)
	}
	if pgErr != nil || errors.Is(cerr, pgx.ErrTxCommitRollback) {
		return fmt.Errorf("%s: commit rolled back by the server: %w", op, cerr)
	}
	return fmt.Errorf("%s: commit: %w: %w", op, domain.ErrWriteOutcomeUnknown, cerr)
}

// commitOutcomeUnknownState reports whether a SQLSTATE answered to a COMMIT leaves the
// transaction's fate unknown, rather than confirming a rollback:
//
//   - 08007 transaction_resolution_unknown and 40003 statement_completion_unknown say so
//     outright.
//   - The rest of class 08 (connection_exception: 08000, 08003 connection_does_not_exist, 08006
//     connection_failure, 08P01 protocol_violation, …) describes the CONNECTION, not the
//     transaction: whatever reported it, it does not establish that the COMMIT was not
//     processed, so the whole class is treated as unknown.
//   - 57P01 admin_shutdown and 57P02 crash_shutdown: the server was going down around the COMMIT,
//     and whether its commit record reached disk before it did is not something the client can
//     establish.
//
// Erring towards "unknown" is the safe side: it costs a reconciliation, never a wrong answer.
func commitOutcomeUnknownState(code string) bool {
	switch {
	case code == "40003", strings.HasPrefix(code, "08"):
		return true
	case code == "57P01", code == "57P02":
		return true
	}
	return false
}

// VerifyClaimedVersion checks that a row still matches the version claimed under
// the given lockToken, without modifying it. Used to detect if the claimed connection
// died and a successor modified the row between the platform call and the persist.
//
// On success, it returns the current campaign row (which should match the claimed
// version if no concurrent modifications occurred). If the version has changed or the
// row is no longer present, it returns ErrPreconditionFailed or ErrNotFound respectively,
// classifying the failure THROUGH THE SAME locked connection (see ReplaceCampaign for the
// reasoning: acquiring a second connection under pool pressure can starve the locked one).
func (r *CampaignRepo) VerifyClaimedVersion(ctx context.Context, projectID, briefID, campaignID string, expectedVersion int64, lockToken domain.CampaignLockToken) (*model.Campaign, error) {
	// Use the same connection that holds the lock, just like ReplaceCampaign does.
	var conn interface {
		QueryRow(context.Context, string, ...any) pgx.Row
	} = r.db
	if lock, ok := lockToken.Handle().(*campaignLock); ok && lock != nil {
		conn = lock.conn
	}

	// Read the campaign at the expected version, using the same query and predicates
	// as ClaimCampaignVersion so the classification is consistent.
	c, err := scanCampaign(conn.QueryRow(ctx, claimCampaignVersionQuery, campaignID, briefID, projectID, expectedVersion))
	if err != nil {
		// Classify no-rows as 404 vs 412, matching ClaimCampaignVersion's behavior.
		if errors.Is(err, pgx.ErrNoRows) {
			var exists bool
			probeErr := conn.QueryRow(ctx, claimCampaignExistsQuery,
				campaignID, briefID, projectID).Scan(&exists)
			if probeErr != nil {
				// Cannot tell the two apart; surface the probe failure.
				return nil, fmt.Errorf("verify claimed version: classify read failure: %w", probeErr)
			}
			if !exists {
				return nil, domain.ErrNotFound
			}
			return nil, domain.ErrPreconditionFailed
		}
		return nil, fmt.Errorf("verify claimed version: %w", err)
	}
	return c, nil
}

// ConfirmBriefApprovedUnderClaim is BriefRepo.ConfirmBriefApproved on the connection lockToken holds.
// The claim pins one pooled connection, so asking the pool for a second would block a saturated pool
// (pool_max_conns=1 makes it certain) behind the claim itself; see ReplaceCampaign.
func (r *CampaignRepo) ConfirmBriefApprovedUnderClaim(ctx context.Context, projectID, briefID string, expectedVersion int64, lockToken domain.CampaignLockToken) error {
	if lock, ok := lockToken.Handle().(*campaignLock); ok && lock != nil {
		return confirmBriefApproved(ctx, lock.conn, projectID, briefID, expectedVersion)
	}
	return confirmBriefApproved(ctx, r.db, projectID, briefID, expectedVersion)
}

var activeCampaignLocks sync.Map // maps campaignID to *campaignLock

// campaignLock holds the session-scoped advisory lock for a campaign.
type campaignLock struct {
	conn    *pgxpool.Conn
	lockKey int64
	// released guards conn/lockKey disposal so a second ReleaseCampaignLock call with
	// this SAME token (e.g. a caller's explicit release racing the UNCONFIRMED cooldown
	// path, or any other duplicate release) is a true no-op instead of re-unlocking and
	// re-releasing a connection the pool may have already handed to a different caller.
	released atomic.Bool
}

// ClaimCampaignVersion gates a writer's exclusive access to a campaign version,
// enforcing that only one writer can win a given expectedVersion. It acquires an
// advisory lock on a dedicated connection and returns the campaign row at the
// current version; the caller is responsible for gating all mutations on this
// version number until the lock is released.
//
// Serialization is enforced via Postgres advisory locks held on a dedicated
// connection, which prevents concurrent writers from claiming and executing
// side-effecting calls (e.g., platform toggling) on the same campaign row
// simultaneously. Only the lock holder can proceed to call external services or
// perform ReplaceCampaign with the claimed version. The claim does NOT queue: it is
// pg_try_advisory_lock, so any other caller attempting to claim while a lock is held
// is refused IMMEDIATELY with ErrCampaignWriteInProgress, which the service maps to a
// retryable 409. Nothing parks and resumes after release — the loser retries as a new
// request. See the TRY, never wait note at the acquisition site for why.
//
// The lock is stored in a package-level map and MUST be released via
// ReleaseCampaignLock to unblock other writers. Failure to release will strand
// the session lock.
//
// CRITICAL: the version bump itself happens in ReplaceCampaign, not in this claim.
// This keeps the version increment inside the outbox transaction, preserving the
// invariant that EVERY campaign write co-commits its index event (see
// campaign_repo.go:273-278).
//
// DURABILITY BOUNDARY — read this before treating the lock as ownership. A session
// advisory lock lives only as long as its connection: a failover, a pool eviction, or a
// severed TCP connection releases it server-side while the holder is still inside its
// external platform call. A successor can then claim the SAME version and issue a second
// platform call. The lock is therefore a CONTENTION guard (it makes the common case one
// writer at a time), not durable ownership.
//
// What is durable is the compare-and-swap in replaceCampaignQuery: the `version=` term of its
// WHERE clause, paired with `version=version+1` in the SET list. (Named by term rather than by
// placeholder ordinal on purpose — this comment read `version=$12` until the actor parameter
// shifted the CAS to `$13` and left `$12` binding `project_id`, so the load-bearing sentence
// pointed at the wrong column. Ordinals renumber; the column name does not.)
//
// Whichever writer commits first bumps the version; the other's
// ReplaceCampaign matches zero rows and surfaces ErrPreconditionFailed, so a lost lock can
// never produce two persisted writes at the same version, two outbox rows, or a stale
// overwrite. TestClaimVersionIsBackedByACompareAndSwap pins that predicate.
//
// In the specific case where the lock was lost because the CONNECTION died, the CAS is not
// even reached by the first writer: ReplaceCampaign begins its transaction on the claimant's
// own connection (taken from the lock token — see the reasoning at the `beginner` selection
// above), which is the dead one, so that writer's persist fails outright and only the
// successor reaches the row. The CAS covers every other route to two writers at one version.
//
// The residual exposure is exactly one duplicated platform call, and every guarded
// mutation today is DECLARATIVE (set status to active/paused) rather than incremental, so
// a repeat converges on the same upstream state instead of compounding. That is a
// deliberate trade, not an oversight: making ownership itself durable needs a lease row
// with expiry and reconciliation semantics — a design change, tracked separately, not
// something to graft onto this claim.
//
// POOL COST — the second thing to know before adding callers. The claim checks a connection
// out of the SERVICE-WIDE pool and holds it for the whole guarded operation: the platform
// call (up to 45s) plus, on an UNCONFIRMED result, unconfirmedLockCooldown after that. It is
// therefore not free to spread this claim over more code paths. Concurrent guarded writes on
// DIFFERENT campaigns consume one pool slot each, and enough of them starve ordinary reads,
// readiness probes, and every other write in the process.
//
// Contention on the SAME campaign costs nothing extra, and that is the point of the try-lock:
// a loser returns its connection before it does any waiting, so a hot campaign cannot pile up
// waiters each pinning a slot for the length of someone else's platform call. The bound on pool
// consumption is therefore the number of campaigns being written concurrently, not the number
// of in-flight requests.
//
// The two callers today cost very different amounts, and the cheap one is why the hold time
// above is stated as an upper bound rather than a typical one. service.ToggleCampaignStatus
// is the expensive one: it holds the claim ACROSS the ad-platform call, which is where the
// 45s and the UNCONFIRMED cooldown come from. service.UpdateCampaign claims too — it must,
// or a name/config edit could take the version a toggle already reserved — but it performs
// no I/O between the claim and ReplaceCampaign, so its hold is a single local round-trip.
// What bounds the concurrent claim count is that both are one operation per campaign per
// request; it is not bounded by request volume, and it is not bounded by anything
// structural. Making that bound structural instead of incidental
// (a reserved sub-pool, or a durable lease that holds no connection across external I/O)
// belongs to the same tracked design change as durable ownership above; a new caller added
// before then must be weighed against pool capacity, not just against correctness.
func (r *CampaignRepo) ClaimCampaignVersion(ctx context.Context, projectID, briefID, campaignID string, expectedVersion int64) (*model.Campaign, domain.CampaignLockToken, error) {
	// Acquire a dedicated connection from the pool. This connection is held for the
	// duration of the claim and must be released by ReleaseCampaignLock on the same
	// session (advisory locks are connection-scoped).
	conn, err := r.db.Acquire(ctx)
	if err != nil {
		return nil, domain.CampaignLockToken{}, fmt.Errorf("acquire connection for claim: %w", err)
	}

	// Acquire an advisory lock on the dedicated connection. Use a deterministic
	// hash of the campaign ID so the same campaign always gets the same lock key.
	//
	// TRY, never wait. pg_advisory_lock blocks only AFTER this request has checked out a
	// dedicated pool connection, so every loser would sit on a second pooled connection for
	// as long as the winner's platform call runs (up to 45s). A small burst against one
	// campaign would then exhaust a finite pool and stall unrelated API work and the
	// readiness probe. pg_try_advisory_lock returns immediately and the loser gets its
	// connection back, so contention costs one held connection per campaign rather than one
	// per request. See domain.ErrCampaignWriteInProgress.
	lockKey := int64(hashCampaignID(campaignID))
	var acquired bool
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", lockKey).Scan(&acquired); err != nil {
		// pg_try_advisory_lock itself can be reported as failed to the client (e.g. the
		// request context is cancelled mid-call) while Postgres actually granted the lock
		// server-side. A plain conn.Release() would return that connection to the pool with
		// the lock still held on its session — permanently stranding it, since a session
		// advisory lock is NOT released just by returning the connection. Destroy the
		// connection instead, mirroring the pattern used below when the guarded read fails
		// after a successful lock acquire.
		closeLockConn(ctx, conn, campaignID, "failed to close campaign connection after advisory lock acquire error")
		conn.Release()
		return nil, domain.CampaignLockToken{}, fmt.Errorf("claim advisory lock: %w", err)
	}
	if !acquired {
		// A definite "someone else holds it": Postgres answered, so no lock is stranded on
		// this session and the connection is safe to return to the pool as-is.
		conn.Release()
		return nil, domain.CampaignLockToken{}, domain.ErrCampaignWriteInProgress
	}

	// Read the campaign at the expected version. Do NOT bump the version yet; that
	// happens in ReplaceCampaign so it co-commits with the outbox message.
	c, err := scanCampaign(conn.QueryRow(ctx, claimCampaignVersionQuery, campaignID, briefID, projectID, expectedVersion))
	if err != nil {
		// Classify no-rows as 404 vs 412 BEFORE unlocking, on the SAME locked connection.
		// The advisory lock is what makes the classification trustworthy: once it is
		// released a waiting delete can run, and a row that was merely at the wrong
		// version at claim time would then be reported ErrNotFound (404) instead of the
		// contract's ErrPreconditionFailed (412). Probing under the lock pins the row's
		// existence to the same instant the version comparison was made.
		claimErr := fmt.Errorf("claim campaign version: %w", err)
		if errors.Is(err, pgx.ErrNoRows) {
			var exists bool
			probeErr := conn.QueryRow(ctx, claimCampaignExistsQuery,
				campaignID, briefID, projectID).Scan(&exists)
			switch {
			case probeErr != nil:
				// Cannot tell the two apart; surface the probe failure rather than
				// guessing a status the caller would act on.
				claimErr = fmt.Errorf("classify campaign claim failure: %w", probeErr)
			case exists:
				claimErr = domain.ErrPreconditionFailed
			default:
				claimErr = domain.ErrNotFound
			}
		}

		// Release the lock immediately on error, on a detached bounded context: the
		// caller's ctx may already be cancelled (e.g. the read above failed because the
		// request context expired), and an unlock issued with a dead context fails
		// immediately. A session advisory lock is NOT released just because the
		// connection is returned to the pool, so a failed unlock here would strand the
		// lock on a now-pooled connection and block every future claim for this
		// campaign. If the unlock itself errors, destroy the connection instead of
		// releasing it, so the lock-bearing session can never be reused.
		unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), claimRollbackTimeout)
		_, unlockErr := conn.Exec(unlockCtx, "SELECT pg_advisory_unlock($1)", lockKey)
		cancel()
		if unlockErr != nil {
			slog.WarnContext(ctx, "failed to release campaign advisory lock after claim error; destroying connection",
				"campaign_id", campaignID, "error", unlockErr)
			closeLockConn(ctx, conn, campaignID, "failed to close campaign advisory lock connection after unlock failure")
		}
		conn.Release()

		return nil, domain.CampaignLockToken{}, claimErr
	}

	// Store the lock in the package-level map. The advisory lock ensures only
	// one writer can hold a lock for a given campaign at a time, so this map
	// is safe from concurrent modification for the same key.
	lock := &campaignLock{
		conn:    conn,
		lockKey: lockKey,
	}
	activeCampaignLocks.Store(campaignID, lock)

	return c, domain.NewCampaignLockToken(campaignID, lock), nil
}

// ReleaseCampaignLock releases the advisory lock identified by token, as returned by
// ClaimCampaignVersion. Callers MUST call this after claiming, either directly or via defer,
// to allow other writers to proceed.
//
// It is a complete no-op only for the zero CampaignLockToken, and for a token already
// released by an earlier call. When the entry currently held for token.CampaignID is a
// SUCCESSOR's lock rather than this one, the call is a no-op with respect to the MAP and the
// successor — the CompareAndDelete below deliberately fails and the successor's lock and
// connection are left untouched — but it still unlocks and disposes THIS token's own
// connection. That connection is checked out of the pool and referenced by nothing else, so
// returning early without disposing it would leak the slot permanently. Do not "simplify"
// this into an early return.
func (r *CampaignRepo) ReleaseCampaignLock(ctx context.Context, token domain.CampaignLockToken) error {
	return r.releaseCampaignLock(ctx, token, lockReleaseTimeout)
}

// releaseBoundObserver, when set, receives the unlock budget every release runs under. It is a
// test seam, and it exists because the property it exposes cannot be observed any other way:
// which of the two budgets a release path picks is a pure timing decision, invisible in the
// return value, and a release with no live Postgres connection returns before the budget is
// ever spent. Nothing sets it in production, so the load is one atomic read per release.
var releaseBoundObserver atomic.Pointer[func(time.Duration)]

// lockReleaseTimeout bounds the pg_advisory_unlock round-trip on the ordinary release path.
// Generous, because the alternative to a slow-but-successful unlock is destroying the
// connection.
const lockReleaseTimeout = 5 * time.Second

// releaseCampaignLock is ReleaseCampaignLock with the unlock round-trip's bound supplied by
// the caller. Exposed internally only so the shutdown path can pass Close's own (much
// smaller) budget: if the unlock cannot finish inside it, the Exec fails and the branch
// below DESTROYS the connection — which is what actually returns the pool slot pgxpool.Close
// blocks on. A destroyed connection at shutdown is strictly better than a Close that
// overruns its budget and gets SIGKILLed mid-drain (Postgres drops a dead session's advisory
// locks on its own, so nothing is stranded upstream either).
func (r *CampaignRepo) releaseCampaignLock(ctx context.Context, token domain.CampaignLockToken, timeout time.Duration) error {
	if obs := releaseBoundObserver.Load(); obs != nil {
		(*obs)(timeout)
	}
	lock, ok := token.Handle().(*campaignLock)
	if !ok || lock == nil {
		// No lock claimed (zero token), or a token from a different implementation.
		return nil
	}
	if !lock.released.CompareAndSwap(false, true) {
		// This exact token was already released (e.g. by a prior call, or a concurrent
		// caller racing this one) — conn was already unlocked and returned to the pool,
		// so touching it again here would reuse a connection the pool may have since
		// handed to a different caller.
		return nil
	}
	campaignID := token.CampaignID

	// CompareAndDelete, not LoadAndDelete: a delayed release (the UNCONFIRMED cooldown path
	// in service.ToggleCampaignStatus schedules one up to unconfirmedLockCooldown after this
	// lock's own session may have ended) must not blindly delete whatever is in the map now.
	// If this session's connection died during the cooldown, Postgres drops its advisory lock
	// on its own, and a NEW claimant can then Store its own *campaignLock under the same
	// campaignID key. token pins the EXACT *campaignLock this caller claimed (not whatever is
	// freshly loaded from the map), so CompareAndDelete only succeeds if that same lock is
	// still the live entry — an unconditional delete-by-key here would otherwise remove and
	// release a successor's lock and connection out from under it, re-opening the exact
	// concurrent-write window the lock exists to prevent.
	//
	// A failed CompareAndDelete only means SOMEONE ELSE'S lock now occupies the map slot — it
	// says nothing about this token's own connection, which this call still exclusively owns
	// and must dispose of below regardless. Returning early here without disposing lock.conn
	// would leak that pool slot forever, since nothing else references it.
	activeCampaignLocks.CompareAndDelete(campaignID, lock)

	// Release on a bounded detached context to guarantee the unlock runs even
	// if the original context was cancelled (which may happen during platform
	// calls or other operations with independent lifecycle). The bound is
	// explicit rather than fixed at lockReleaseTimeout so the shutdown path can
	// hold the round-trip inside Close's much smaller budget — see
	// releaseTimeoutForShutdown.
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()

	if _, err := lock.conn.Exec(releaseCtx, "SELECT pg_advisory_unlock($1)", lock.lockKey); err != nil {
		// A session advisory lock is NOT released just because the connection goes back
		// to the pool — it stays held for the life of the underlying Postgres session, so
		// returning this connection to the pool after a failed unlock would strand the
		// lock on a connection future claims can be handed, permanently blocking them.
		// Destroy the connection instead of releasing it.
		slog.WarnContext(ctx, "failed to release campaign advisory lock; destroying connection",
			"campaign_id", campaignID, "error", err)
		// releaseCtx, NOT context.WithoutCancel(ctx). pgx uses Close's context to bound how
		// long it waits for a graceful shutdown of the session, and on the cooldown paths ctx
		// is context.Background() — so WithoutCancel would hand Close no deadline at all. The
		// pool slot is not returned until Close returns, so an unbounded Close lets
		// pgxpool.Close block past ContainerCloseTimeout even after StopCooldownsForShutdown
		// finished its wait. releaseCtx is already bounded by the caller's timeout, which on
		// the shutdown path IS Close's own budget; an expired context still closes the
		// underlying socket, which is what actually frees the slot.
		if closeErr := lock.conn.Conn().Close(releaseCtx); closeErr != nil {
			slog.WarnContext(ctx, "failed to close campaign advisory lock connection after unlock failure",
				"campaign_id", campaignID, "error", closeErr)
		}
	}
	lock.conn.Release()
	return nil
}

// cooldownWG tracks in-flight cooldown releases (releaseAfterSharedCooldown: the campaign claim's
// ReleaseCampaignLockAfterCooldown and the Reddit keyword-targeting lock's ReleaseAfterCooldown) so
// StopCooldownsForShutdown can wait for them to finish releasing their held connection.
// cooldownShutdown is closed exactly once, by StopCooldownsForShutdown, to make every pending
// cooldown release immediately instead of waiting out the rest of its cooldown.
var (
	cooldownWG       sync.WaitGroup
	cooldownShutdown = make(chan struct{})
	cooldownOnce     sync.Once
	// cooldownMu guards cooldownStopped, and serializes it against every cooldownWG.Add(1) in
	// ReleaseCampaignLockAfterCooldown. sync.WaitGroup requires that any Add(1) which starts
	// when the counter is zero happen before the matching Wait — but Wait can already have
	// observed a zero counter and returned by the time a straggler ReleaseCampaignLockAfterCooldown
	// call (racing shutdown) reaches its Add(1), violating that contract. Gating every Add(1) on
	// cooldownStopped, set under the same mutex before StopCooldownsForShutdown's Wait, makes the
	// two mutually exclusive in real time: a straggler either completes its Add() before stopped
	// is set (so Wait — locked out until the Add's critical section ends — is guaranteed to
	// observe it), or observes stopped already set and skips the WaitGroup entirely.
	cooldownMu      sync.Mutex
	cooldownStopped bool
	// cooldownReleaseDeadlineNanos carries the ABSOLUTE instant StopCooldownsForShutdown's
	// wait expires, so a cooldown goroutine woken by shutdown bounds its unlock by the budget
	// Close actually has LEFT rather than by lockReleaseTimeout. Read via shutdownReleaseBound.
	//
	// Absolute, not the relative duration: goroutines do not all wake at the same instant, and
	// each one creates its unlock timeout only when it is scheduled. Handing every straggler a
	// fresh full-length budget means one that wakes 200ms in can keep its connection for the
	// whole timeout AGAIN, past the point StopCooldownsForShutdown returned — and pgxpool.Close
	// then blocks on that connection outside ContainerCloseTimeout, which is the exact overrun
	// this budget exists to prevent. A shared deadline is the only form that composes across an
	// unknown number of wake-ups.
	//
	// Published by publishCooldownReleaseDeadline, which keeps the EARLIEST deadline rather than
	// the latest — see that function for why a plain Store is wrong under concurrent callers.
	cooldownReleaseDeadlineNanos atomic.Int64
)

// shutdownReleaseBound returns the unlock budget REMAINING for a cooldown release cut short by
// shutdown, or lockReleaseTimeout if a release somehow runs before the deadline is published
// (belt-and-braces; the store happens before the channel close that wakes these goroutines).
//
// A non-positive remainder is returned as-is rather than floored. The resulting context is
// already expired, so the unlock fails immediately and releaseCampaignLock destroys the
// connection — which is precisely what frees the pool slot. Waiting politely for a graceful
// unlock past the point Close stopped waiting would hold the slot pgxpool.Close is blocked on,
// so out-of-budget is the one case where destroying the connection is the FASTER answer.
// publishCooldownReleaseDeadline records deadline as the shared cooldown-release expiry, keeping
// whichever published deadline is EARLIEST.
//
// StopCooldownsForShutdown is documented safe to call more than once, and Close is not the only
// caller — a test harness or a second shutdown path can call it with a different timeout. A plain
// Store lets the LAST caller win regardless of when it expires: a second call carrying a longer
// timeout would hand every woken straggler a deadline past the point the FIRST call's wait
// returns, so that first caller reports the cooldowns drained while a release is still holding a
// connection — and pgxpool.Close then blocks on it outside ContainerCloseTimeout. That is the
// exact overrun the shared deadline exists to prevent, reintroduced through the back door.
//
// Keeping the earliest is the conservative direction and the only one that is safe for BOTH
// callers: the shorter budget still expires before either wait does, and an expired context makes
// releaseCampaignLock destroy the connection, which frees the pool slot faster than a graceful
// unlock would. CAS rather than a mutex because shutdownReleaseBound reads this on the woken
// goroutines' path and must not contend with them.
func publishCooldownReleaseDeadline(deadline time.Time) {
	nanos := deadline.UnixNano()
	for {
		cur := cooldownReleaseDeadlineNanos.Load()
		// cur == 0 is "nothing published yet"; any real deadline supersedes it. Otherwise only a
		// strictly earlier deadline replaces what is there.
		if cur != 0 && cur <= nanos {
			return
		}
		if cooldownReleaseDeadlineNanos.CompareAndSwap(cur, nanos) {
			return
		}
	}
}

func shutdownReleaseBound() time.Duration {
	if d := cooldownReleaseDeadlineNanos.Load(); d > 0 {
		return time.Until(time.Unix(0, d))
	}
	return lockReleaseTimeout
}

// ReleaseCampaignLockAfterCooldown releases the advisory lock identified by token after
// cooldown elapses, or immediately if StopCooldownsForShutdown is called first — whichever
// comes first. Used by the UNCONFIRMED toggle path (see service.ToggleCampaignStatus) to hold
// the claim lock past the request's lifetime without leaking it past process shutdown:
// pgxpool.Close blocks until every checked-out connection is returned, so an unbounded-looking
// time.Sleep here would otherwise make Container.Close overrun its shutdown budget waiting for
// this one connection.
func (r *CampaignRepo) ReleaseCampaignLockAfterCooldown(token domain.CampaignLockToken, cooldown time.Duration) {
	releaseAfterSharedCooldown(cooldown, func(bound time.Duration) {
		_ = r.releaseCampaignLock(context.Background(), token, bound)
	})
}

// releaseAfterSharedCooldown runs release after cooldown elapses, or immediately once
// StopCooldownsForShutdown is called — whichever comes first — tracked by the same shutdown
// machinery for every caller (the campaign claim's UNCONFIRMED cooldown, and the Reddit
// keyword-targeting lock's). release receives the bound its unlock round-trip must fit in.
func releaseAfterSharedCooldown(cooldown time.Duration, release func(bound time.Duration)) {
	cooldownMu.Lock()
	if cooldownStopped {
		cooldownMu.Unlock()
		// Shutdown has already been signaled, and StopCooldownsForShutdown's Wait may already
		// have returned — joining cooldownWG now could race a Wait that already saw zero.
		// Release synchronously instead of spawning a tracked goroutine.
		//
		// shutdownReleaseBound(), not the ordinary 5s: this branch runs only AFTER shutdown
		// published its budget, and nothing waits for this release, so a 5s unlock here keeps
		// a connection checked out well past the point pgxpool.Close is blocking on it.
		// Before shutdown the bound falls back to lockReleaseTimeout, so this is never
		// tighter than the ordinary path.
		release(shutdownReleaseBound())
		return
	}
	cooldownWG.Add(1)
	shutdown := cooldownShutdown
	cooldownMu.Unlock()
	go func() {
		defer cooldownWG.Done()
		select {
		case <-time.After(cooldown):
			// shutdownReleaseBound() here too, and not because this is the shutdown case.
			// If the cooldown timer fires at the same instant shutdown closes
			// cooldownShutdown, BOTH select cases are ready and Go picks one at random — so
			// this branch can be the one that runs during shutdown, and using the ordinary
			// 5s bound there would overrun Close's budget exactly as the other branch
			// would. Before shutdown the bound falls back to lockReleaseTimeout, so the
			// normal cooldown release is unchanged.
			release(shutdownReleaseBound())
		case <-shutdown:
			// Woken by shutdown: StopCooldownsForShutdown only waits so long for this
			// goroutine, so the unlock must be bounded by that same budget rather than by
			// lockReleaseTimeout. Otherwise Close returns after its wait elapses while this
			// connection stays checked out for up to lockReleaseTimeout, and pool.Close
			// blocks on it — pushing shutdown past ContainerCloseTimeout by the difference.
			release(shutdownReleaseBound())
		}
	}()
}

// StopCooldownsForShutdown signals every in-flight UNCONFIRMED lock cooldown (see
// ReleaseCampaignLockAfterCooldown) to release its held connection immediately instead of
// waiting out the rest of its cooldown, then waits up to timeout for them to finish. MUST be
// called, and awaited, before the pool is closed: pgxpool.Close blocks until every checked-out
// connection is returned, and a cooldown goroutine otherwise holds one for up to
// unconfirmedLockCooldown. Safe to call more than once; only the first call's close takes
// effect, and every call still waits for outstanding releases.
func StopCooldownsForShutdown(timeout time.Duration) {
	// Publish the deadline BEFORE closing the channel: the woken goroutines read it to bound
	// their own unlock, and a goroutine that woke first and read a zero would fall back to
	// the default rather than to Close's actual budget. It is stamped here, where the wait
	// starts, so every straggler shares one expiry no matter when it is scheduled.
	//
	// Published through the earliest-wins helper, not stored directly: a concurrent or repeat
	// call carrying a longer timeout must not extend a deadline an earlier caller is already
	// waiting against.
	publishCooldownReleaseDeadline(time.Now().Add(timeout))
	cooldownMu.Lock()
	cooldownStopped = true
	cooldownMu.Unlock()
	cooldownOnce.Do(func() { close(cooldownShutdown) })
	done := make(chan struct{})
	go func() {
		cooldownWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		slog.Warn("pending UNCONFIRMED lock cooldowns did not release promptly; pool close may block",
			"timeout", timeout)
	}
}

// closeLockConn destroys a connection that may still hold a session advisory lock, on a
// bounded context of its own.
//
// Close's context is not decoration: pgx uses it to bound how long Close waits for a
// graceful shutdown of the session, and the pool slot is NOT returned until Close returns.
// Every call site below is reached precisely BECAUSE something already failed or was
// cancelled, so the caller's ctx is routinely dead — and context.WithoutCancel strips the
// deadline along with the cancellation, handing Close no bound at all. That is backwards:
// it turns a failure path into one that can hold a request goroutine and a pool slot
// indefinitely, and can push pgxpool.Close past ContainerCloseTimeout during shutdown. An
// expired context still closes the underlying socket, which is what actually frees the slot.
func closeLockConn(ctx context.Context, conn *pgxpool.Conn, campaignID, msg string) {
	closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), claimRollbackTimeout)
	defer cancel()
	if closeErr := conn.Conn().Close(closeCtx); closeErr != nil {
		slog.WarnContext(ctx, msg, "campaign_id", campaignID, "error", closeErr)
	}
}

// hashCampaignID returns a stable hash of a campaign ID suitable for use as a
// Postgres advisory lock key. Uses a simple hash to produce an int64.
func hashCampaignID(id string) int64 {
	// Use Go's built-in hash for strings, then convert to a positive int64
	// suitable for pg_try_advisory_lock. The UUID format ensures good distribution.
	h := int64(0)
	for i := 0; i < len(id); i++ {
		h = h*31 + int64(id[i])
	}
	// Ensure non-negative
	if h < 0 {
		h = -h
	}
	return h
}

// deleteCampaignLockQuery takes the row lock and reads the state the guards check.
// FOR UPDATE is required, not decorative: see DeleteCampaign's isolation reasoning.
// Pinned by TestDeleteCampaign_LocksRowBeforeGuards.
const deleteCampaignLockQuery = `SELECT status, version FROM campaigns
	WHERE id=$1 AND brief_id=$2 AND project_id=$3 FOR UPDATE`

// abandonCampaignLockQuery is deleteCampaignLockQuery for AbandonCampaign (#774): the same
// FOR UPDATE read of the campaign row, plus whether it records a claiming job and that job's
// status. The job is LEFT JOINed because the retention sweep deletes old terminal jobs, so an
// absent job reads as finished (model.CampaignAbandonable). FOR UPDATE OF c locks only the
// campaign row: the job row is read, not written.
const abandonCampaignLockQuery = `SELECT c.status, c.version, c.job_id IS NOT NULL, j.status
	FROM campaigns c LEFT JOIN campaign_jobs j ON j.id = c.job_id
	WHERE c.id=$1 AND c.brief_id=$2 AND c.project_id=$3 FOR UPDATE OF c`

// deleteCampaignSlotQuery reads the slot a campaign is on, so DeleteCampaign can take the slot
// lock before its row lock. platform and variant never change after the row is written, so
// reading them before the lock is safe.
const deleteCampaignSlotQuery = `SELECT platform, variant FROM campaigns
	WHERE id=$1 AND brief_id=$2 AND project_id=$3`

// deleteCampaignQuery performs the SOFT delete. It must never become a DELETE FROM:
// the row holds platform_campaign_id, the only local pointer to a campaign that may
// still exist and still be spending upstream. Pinned by
// TestDeleteCampaign_IsSoftDelete.
//
// updated_by is stamped here for the same reason the row is kept at all. A soft delete
// is the most consequential thing anyone does to a campaign — it retires the local
// record of something that may still be spending — and it is the one mutation where
// "who did this" is asked after the fact. Leaving the column alone would leave it
// naming whoever last EDITED the campaign, so the audit trail would attribute the
// deletion to someone who did not perform it: worse than NULL, because it reads as
// knowledge. COALESCE for the usual reason (see the upsert's conflict arm): a delete
// with no authenticated principal records nothing rather than erasing the last actor
// we do know about.
const deleteCampaignQuery = `UPDATE campaigns SET status='deleted',
	updated_by=COALESCE($2, updated_by), version=version+1, updated_at=now()
	WHERE id=$1`

// DeleteCampaign soft-deletes a campaign (status = 'deleted'), gating on
// expectedVersion. The row is RETAINED: it carries platform_campaign_id, the only
// local record of a campaign that may still exist — and still be spending — on the
// ad platform. Hard-deleting would destroy both the audit trail and the sole
// pointer needed to reconcile it upstream. The partial unique index from 000013
// excludes deleted rows, so this frees the (brief_id, platform) slot for a
// legitimate re-dispatch.
//
// Isolation reasoning — why this needs a transaction and a row lock rather than a
// single guarded UPDATE. A 'pending' campaign is an ACTIVE dispatch claim: an
// in-flight dispatch owns it and is about to write the real campaign (and may have
// already created a paid campaign upstream). Deleting it would free the slot while
// that dispatch is still running, letting a concurrent claim win the same pair and
// double-create upstream — and the finalizing dispatch would then UPDATE a row it
// no longer exclusively owns. So 'pending' must be refused.
//
// A lone `UPDATE ... WHERE status <> 'pending'` does NOT close this race. Under
// PostgreSQL's default READ COMMITTED each statement takes a fresh snapshot at
// command start, so a concurrent ClaimCampaignDispatch that COMMITS its 'pending'
// insert just before this statement runs is invisible to the predicate's snapshot;
// worse, the claim INSERTs a new row rather than updating this one, so there is no
// row-level conflict for Postgres to serialize on at all.
//
// Fix: SELECT ... FOR UPDATE inside one transaction. The lock re-reads the row's
// CURRENT committed state (FOR UPDATE always sees the latest committed version,
// waiting out any in-flight writer holding it) and serializes this against the
// dispatch path, which UPDATEs the same row by id when it finalizes — that writer
// either committed before our lock (our re-read then sees its real status, not a
// stale 'pending') or blocks until we commit. The status/version check and the
// soft delete are therefore atomic with respect to dispatch.
//
// Returns domain.ErrNotFound if the campaign is absent or already deleted,
// domain.ErrConflict if its status is an unresolved reconciliation marker (a
// mid-dispatch 'pending' claim, or a 'group_created'/'unconfirmed' partial orphan —
// see model.CampaignStatusNeedsReconciliation), and domain.ErrPreconditionFailed on a
// version mismatch.
func (r *CampaignRepo) DeleteCampaign(ctx context.Context, projectID, briefID, id string, expectedVersion int64, by *model.Actor, indexPayload domain.CampaignIndexPayloadFunc) error {
	return r.retireCampaign(ctx, projectID, briefID, id, expectedVersion, by, indexPayload, false)
}

// AbandonCampaign soft-deletes a campaign whose create was left unresolved (#774): its status is
// a reconciliation marker and the job that claimed it has finished (model.CampaignAbandonable).
// It is DeleteCampaign with the opposite status guard, and everything else the same: the advisory
// lock, the slot lock before the row lock, the FOR UPDATE read, the version check, the soft
// delete that keeps platform_campaign_id and result, and the index delete. Returns
// domain.ErrConflict for a row that is settled or whose dispatch may still be running.
func (r *CampaignRepo) AbandonCampaign(ctx context.Context, projectID, briefID, id string, expectedVersion int64, by *model.Actor, indexPayload domain.CampaignIndexPayloadFunc) error {
	return r.retireCampaign(ctx, projectID, briefID, id, expectedVersion, by, indexPayload, true)
}

// retireCampaign is the soft delete behind DeleteCampaign and AbandonCampaign. abandon selects
// the status guard: false admits only a settled row (model.CampaignStatusDeletable), true only an
// unresolved row whose claiming job has finished (model.CampaignAbandonable).
func (r *CampaignRepo) retireCampaign(ctx context.Context, projectID, briefID, id string, expectedVersion int64, by *model.Actor, indexPayload domain.CampaignIndexPayloadFunc, abandon bool) error {
	op := "delete campaign"
	if abandon {
		op = "abandon campaign"
	}
	// Participate in the SAME advisory-lock protocol as ClaimCampaignVersion before
	// taking the row lock. FOR UPDATE alone serializes this against the dispatch path
	// (which UPDATEs the row) but NOT against an in-flight run-state toggle: a toggle
	// holds its claim across the platform call, and between ClaimCampaignVersion and
	// ReplaceCampaign it holds no row lock at all. Deleting inside that window bumps
	// version, so the toggle's ReplaceCampaign(expectedVersion) then fails AFTER the
	// paid side effect already landed upstream — the campaign is changed on the
	// platform with no local record of it. Refusing here while the toggle holds its claim
	// keeps the delete out of that window entirely.
	//
	// TRY, never wait — same reason as ClaimCampaignVersion: this connection is already
	// checked out of the pool, so blocking would pin a second pooled connection for the
	// length of the winner's platform call. The caller gets 409 and retries once the toggle
	// finishes, which is also a better answer than the 412 that waiting would produce: the
	// delete never had a stale ETag, it merely arrived mid-toggle.
	conn, err := r.db.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("%s: acquire connection: %w", op, err)
	}
	lockKey := hashCampaignID(id)
	var acquired bool
	if lerr := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", lockKey).Scan(&acquired); lerr != nil {
		// Postgres may have granted the lock server-side even though the client saw a
		// failure (e.g. the request context was cancelled mid-call). Returning this
		// connection to the pool would strand a session-scoped lock on it forever, so
		// destroy it instead — same reasoning as ClaimCampaignVersion.
		closeLockConn(ctx, conn, id, "failed to close campaign connection after delete advisory lock acquire error")
		conn.Release()
		return fmt.Errorf("%s: claim advisory lock: %w", op, lerr)
	}
	if !acquired {
		// Postgres answered, so nothing is stranded on this session: release, don't destroy.
		conn.Release()
		return domain.ErrCampaignWriteInProgress
	}
	// Unlock on a context detached from the request: the caller's ctx may already be
	// cancelled by the time we get here, and an unlock issued on a dead context fails
	// immediately, stranding the lock on a pooled connection and blocking every future
	// claim AND delete for this campaign. If the unlock itself errors, destroy the
	// connection so the lock-bearing session can never be reused.
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), claimRollbackTimeout)
		_, unlockErr := conn.Exec(unlockCtx, "SELECT pg_advisory_unlock($1)", lockKey)
		cancel()
		if unlockErr != nil {
			slog.WarnContext(ctx, "failed to release campaign advisory lock after delete; destroying connection",
				"campaign_id", id, "error", unlockErr)
			closeLockConn(ctx, conn, id, "failed to close campaign connection after delete unlock failure")
		}
		conn.Release()
	}()

	// Begin the transaction on the SAME connection that holds the advisory lock.
	// r.db.Begin would take a SECOND connection from the pool while this one is held,
	// which self-deadlocks whenever the pool is saturated (pool_max_conns=1 guarantees
	// it): the delete would wait for a connection that only it could free.
	tx, err := conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("%s: begin tx: %w", op, err)
	}
	// Roll back unless we explicitly commit. A no-op after a successful Commit
	// (pgx returns ErrTxClosed, which we ignore) — this guards every error path.
	defer func() { _ = tx.Rollback(ctx) }()

	// Take the per-slot lock BEFORE the row lock, the order every slot write uses. A soft delete
	// frees the row's slot version for the live-row index, so without the lock it could commit
	// between ClaimNewCampaignVersion's deleted-version check (which saw the row live) and its
	// INSERT, and the claim would take the deleted campaign's version, and its upstream name, again.
	var (
		slotPlatform string
		slotVariant  string
	)
	if serr := tx.QueryRow(ctx, deleteCampaignSlotQuery, id, briefID, projectID).Scan(&slotPlatform, &slotVariant); serr != nil {
		if errors.Is(serr, pgx.ErrNoRows) {
			return domain.ErrNotFound
		}
		return fmt.Errorf("%s: read slot: %w", op, serr)
	}
	if lerr := lockCampaignSlot(ctx, tx, briefID, model.Provider(slotPlatform), slotVariant); lerr != nil {
		return fmt.Errorf("%s: %w", op, lerr)
	}

	var (
		status    string
		version   int64
		hasJob    bool
		jobStatus *string
	)
	var serr error
	if abandon {
		serr = tx.QueryRow(ctx, abandonCampaignLockQuery, id, briefID, projectID).Scan(&status, &version, &hasJob, &jobStatus)
	} else {
		serr = tx.QueryRow(ctx, deleteCampaignLockQuery, id, briefID, projectID).Scan(&status, &version)
	}
	if serr != nil {
		if errors.Is(serr, pgx.ErrNoRows) {
			return domain.ErrNotFound
		}
		return fmt.Errorf("%s: lock campaign: %w", op, serr)
	}
	// Already deleted reads as absent, matching GetCampaign — a second DELETE of the
	// same campaign is a 404, not a silent success that would imply it deleted
	// something.
	if status == model.CampaignStatusDeleted {
		return domain.ErrNotFound
	}
	// Only retire a row whose status is a settled, complete record — CampaignStatusDeletable
	// is a WHITELIST, not the complement of "needs reconciliation": campaigns.status is
	// unconstrained TEXT, so an unrecognized status (typo, future addition, upstream drift)
	// must fail closed here rather than pass through as deletable. Soft-deleting overwrites
	// status with 'deleted', which both erases the only local record of WHAT went wrong and
	// frees the (brief, platform) slot — so a re-dispatch then creates a fresh campaign with
	// no indication that a half-created one may already exist upstream. An unresolved row
	// (a live/died dispatch claim, or a partial orphan) must be reconciled first. This
	// mirrors the run-state toggle's refusal to act on an unreconciled row.
	//
	// Abandoning (#774) is the deliberate exception: it admits ONLY an unresolved row, and only
	// once the job that claimed it has finished, so no dispatch still owns it. The row keeps its
	// platform_campaign_id and result, which are what reconciling upstream needs.
	if abandon {
		var js *model.JobStatus
		if jobStatus != nil {
			s := model.JobStatus(*jobStatus)
			js = &s
		}
		if !model.CampaignAbandonable(status, hasJob, js) {
			return domain.ErrConflict
		}
	} else if !model.CampaignStatusDeletable(status) {
		return domain.ErrConflict
	}
	// Version is checked AFTER the state guards so a caller holding a stale ETag for
	// a mid-dispatch campaign gets the actionable "it is dispatching" conflict rather
	// than a 412 that suggests a simple reload would fix it.
	if version != expectedVersion {
		return domain.ErrPreconditionFailed
	}

	deletedBy, merr := marshalActor(by)
	if merr != nil {
		return fmt.Errorf("%s: %w", op, merr)
	}
	if _, uerr := tx.Exec(ctx, deleteCampaignQuery, id, deletedBy); uerr != nil {
		return fmt.Errorf("%s: soft delete: %w", op, uerr)
	}
	// Enqueue the deletion to the index, just as every other write does. A nil
	// indexPayload means the caller does not want this delete indexed; the write
	// still commits. This ensures the search index stays in sync: a campaign that
	// was previously indexed must be removed when soft-deleted.
	if indexPayload != nil {
		deleted := &model.Campaign{
			ID:        id,
			BriefID:   briefID,
			ProjectID: projectID,
			Status:    model.CampaignStatusDeleted,
		}
		if ierr := enqueueCampaignIndex(ctx, tx, deleted, indexPayload); ierr != nil {
			return fmt.Errorf("%s: %w", op, ierr)
		}
	}
	if cerr := tx.Commit(ctx); cerr != nil {
		return fmt.Errorf("%s: commit: %w", op, cerr)
	}
	return nil
}

func scanCampaign(row pgx.Row) (*model.Campaign, error) {
	var (
		c          model.Campaign
		platform   string
		pcID       *string
		budgetType *string
		// bidding_strategy (000050): NULL on a legacy or adopted row.
		biddingStrategy *string
		// funnel_stage / tactic (000054): NULL on a legacy, unlabelled or adopted row.
		funnelStage *string
		tactic      *string
		createdBy   []byte
		updatedBy   []byte
	)
	err := row.Scan(
		&c.ID, &c.ProjectID, &c.BriefID, &c.JobID, &platform, &c.Variant, &c.SlotVersion, &pcID, &c.CampaignName,
		&c.Status, &c.BudgetAmount, &budgetType, &c.StartDate, &c.EndDate,
		&c.ConfigSnapshot, &c.Result, &c.Version, &createdBy, &updatedBy, &c.RanOnSystemAccount,
		&c.CreatedAt, &c.UpdatedAt, &c.MaxCPCBid, &biddingStrategy,
		&funnelStage, &tactic,
	)
	if err != nil {
		return nil, err
	}
	if c.CreatedBy, err = unmarshalActor(createdBy); err != nil {
		return nil, fmt.Errorf("decode campaign created_by: %w", err)
	}
	if c.UpdatedBy, err = unmarshalActor(updatedBy); err != nil {
		return nil, fmt.Errorf("decode campaign updated_by: %w", err)
	}
	c.Platform = model.Provider(platform)
	if pcID != nil {
		c.PlatformCampaignID = *pcID
	}
	if budgetType != nil {
		bt := model.BudgetType(*budgetType)
		c.BudgetType = &bt
	}
	if biddingStrategy != nil {
		bs := model.BiddingStrategy(*biddingStrategy)
		c.BiddingStrategy = &bs
	}
	if funnelStage != nil {
		fs := model.FunnelStage(*funnelStage)
		c.FunnelStage = &fs
	}
	if tactic != nil {
		t := model.Tactic(*tactic)
		c.Tactic = &t
	}
	return &c, nil
}

// funnelStageArg and tacticArg bind an optional label as NULL when unset.
func funnelStageArg(s *model.FunnelStage) *string {
	if s == nil {
		return nil
	}
	v := string(*s)
	return &v
}

func tacticArg(t *model.Tactic) *string {
	if t == nil {
		return nil
	}
	v := string(*t)
	return &v
}

// biddingStrategyArg passes a nil strategy as SQL NULL ("not recorded") rather than "".
func biddingStrategyArg(bs *model.BiddingStrategy) *string {
	if bs == nil {
		return nil
	}
	v := string(*bs)
	return &v
}

func budgetTypeArg(bt *model.BudgetType) any {
	if bt == nil {
		return nil
	}
	return string(*bt)
}
