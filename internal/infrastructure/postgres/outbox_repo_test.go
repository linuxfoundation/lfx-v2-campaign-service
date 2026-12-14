// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package postgres

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/indexer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestIndexObjectTypesMatchTheIndexer pins the duplicated object-type constants.
//
// This package must not import the indexer (the dependency runs the other way), so the values
// are copied. A copy that drifts routes every outbox row to the wrong subject — silently, since
// nothing else compares them.
func TestIndexObjectTypesMatchTheIndexer(t *testing.T) {
	assert.Equal(t, indexer.ObjectTypeBrief, indexObjectTypeBrief)
	assert.Equal(t, indexer.ObjectTypeCampaign, indexObjectTypeCampaign)
}

// TestDrainClaimsOneRowPerResourceInOrder pins the two properties that make the drain correct
// with multiple replicas. Both were verified against a live PostgreSQL 16 before being written
// down here; this test guards them from silent edits.
//
//  1. EXCLUSIVITY: FOR UPDATE SKIP LOCKED makes the CLAIM atomic between pods, but its row locks
//     end when the short claim transaction commits — the publish runs outside any transaction, so
//     the leased_until stamp is what carries exclusivity across it. See
//     TestClaimStampsALeaseThatOutlastsAPass.
//
//  2. PER-RESOURCE ORDER (the NOT EXISTS predecessor check): exclusivity alone is NOT enough.
//     SKIP LOCKED will skip an older locked row for object X and hand a second pod the NEWER row
//     for the same X — publishing an update before its create. Gating on "no older pending row
//     for this object" is what stops that. Confirmed empirically: with pod A holding b1's create,
//     a concurrent pod claimed ZERO rows rather than b1's update.
//
// Ordering is by id, NOT created_at: created_at defaults to now(), which is TRANSACTION-START
// time in PostgreSQL, so a transaction that began earlier but wrote later gets an earlier
// created_at and sorting by it can invert the committed order.
//
// Asserted against the SQL text because this package has no live-database harness in CI; the
// alternative is no regression coverage at all for the properties that make the drain correct.
func TestDrainClaimsOneRowPerResourceInOrder(t *testing.T) {
	q := drainClaimQuery

	assert.Contains(t, q, "FOR UPDATE SKIP LOCKED",
		"an unclaimed read lets every replica drain the same rows")
	assert.Contains(t, q, "published_at IS NULL",
		"the drain must only consider unretired rows")

	// The predecessor check, keyed on the SAME resource and a LOWER id.
	assert.Contains(t, q, "NOT EXISTS",
		"without a predecessor check, SKIP LOCKED hands a second pod a newer row for a locked object")
	assert.Contains(t, q, "p.object_type = o.object_type")
	assert.Contains(t, q, "p.object_id = o.object_id")
	assert.Contains(t, q, "p.id < o.id",
		"the predecessor check must compare ids, the commit-ordered key")

	// Order by id, never created_at — see the doc comment.
	orderIdx := strings.Index(q, "ORDER BY")
	limitIdx := strings.Index(q, "LIMIT")
	if orderIdx < 0 || limitIdx < orderIdx {
		t.Fatalf("expected ORDER BY before LIMIT in the drain query, got:\n%s", q)
	}
	order := q[orderIdx:limitIdx]
	assert.Contains(t, order, "o.id", "id is the commit-ordered key")
	assert.NotContains(t, order, "created_at",
		"created_at is transaction-START time; sorting by it can invert the committed order")
}

// TestPendingIndexPartialIndexSupportsTheClaim pins the migration's index against the query it
// exists to serve. The predecessor check probes (object_type, object_id, id) — a (created_at)
// index cannot serve that, so every pass would re-scan retained published history, which is the
// bulk of the table.
// Reads migration 000011, which REPLACED 000010's idx_index_outbox_pending with the
// lease-aware idx_index_outbox_claimable. Asserting against 000010 would pass forever while the
// index the claim actually uses went unchecked.
func TestPendingIndexPartialIndexSupportsTheClaim(t *testing.T) {
	sql, err := os.ReadFile(filepath.Join("migrations", "000011_index_outbox_lease.up.sql"))
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	got := string(sql)
	assert.Contains(t, got, "ON index_outbox (object_type, object_id, id)",
		"the partial index must key the predecessor check's probe columns")
	assert.Contains(t, got, "WHERE published_at IS NULL",
		"the index must stay PARTIAL so it does not grow with published history")
}

// TestPruneNeverTouchesPendingRows pins the most consequential boundary in the retention path.
//
// PENDING rows are undelivered work and this service has NO full-reindex path, so discarding one
// is unrecoverable. The cases that matter are precisely the ones with no later write to repair
// them: a terminal brief archive (the brief would stay searchable forever) and a
// created-then-never-edited campaign.
//
// An age-based sweep cannot distinguish "the indexer has been down for a month" from "this
// message is obsolete", and guessing wrong loses data permanently — so it must not guess. An
// earlier revision aged pending rows out after 30 days; that was wrong, and this test exists so
// it does not come back. Unbounded growth from a DELIBERATELY disabled indexer is handled at the
// source instead (the service enqueues nothing when NATS_URL is explicitly empty).
func TestPruneNeverTouchesPendingRows(t *testing.T) {
	assert.Contains(t, pruneQuery, "published_at IS NOT NULL",
		"only DELIVERED history is eligible for pruning")
	assert.NotContains(t, pruneQuery, "published_at IS NULL",
		"a pending row must never be selected for deletion, at any age")
	assert.Contains(t, pruneQuery, "superseded_at IS NOT NULL",
		"a superseded row is delivered history: the row that replaced it carries its content (#776)")
	assert.NotContains(t, pruneQuery, "created_at",
		"aging by created_at would sweep undelivered work, which is unrecoverable here")
}

// TestDrainBacksOffFailedRows pins the anti-starvation guard.
//
// `attempts` was recorded but never affected ELIGIBILITY, so a row that can never be delivered
// (a poison message) was re-selected on every pass. Once enough of them accumulate as the oldest
// resource heads they consume the entire batch forever — at which point a failure no longer
// "blocks only its own resource", it starves every newer write in the table.
//
// Reproduced on a live PostgreSQL 16 with 50 poison heads plus one new valid write:
//
//	without backoff -> batch = 50 poison rows, new write NOT included (never indexed)
//	with backoff    -> batch = the new write alone
//
// The cap on the exponent is separate from the cap on seconds ON PURPOSE: attempts is unbounded,
// so POWER(2, attempts) would overflow int long before the seconds cap applied. Verified with
// attempts=999999, which stays eligible on an hourly retry rather than erroring.
func TestDrainBacksOffFailedRows(t *testing.T) {
	// A never-attempted row must always be eligible: backoff may only delay RETRIES.
	assert.Contains(t, drainClaimQuery, "o.last_attempt_at IS NULL",
		"a row that has never been attempted must never be held back")
	assert.Contains(t, drainClaimQuery, "o.last_attempt_at < clock_timestamp()",
		"a failed row must wait before it is eligible again, measured against WALL-CLOCK time: "+
			"now() is frozen at transaction start and the drain holds one tx across the whole pass")
	assert.Contains(t, drainClaimQuery, "POWER(2,",
		"the wait grows with attempts, so a persistently failing row yields its slot")

	// Both caps must be present, and the exponent cap must be the smaller of the two.
	assert.Contains(t, drainClaimQuery, "LEAST(o.attempts, "+maxBackoffShiftSQL+")",
		"the EXPONENT must be capped independently: attempts is unbounded and 2^n overflows int")
	assert.Contains(t, drainClaimQuery, maxBackoffSecondsSQL,
		"a long-failing row must still retry periodically; the outage may end at any time")

	shift, err := strconv.Atoi(maxBackoffShiftSQL)
	require.NoError(t, err)
	secs, err := strconv.Atoi(maxBackoffSecondsSQL)
	require.NoError(t, err)
	assert.Less(t, shift, 31, "2^shift must fit in an int32 to avoid overflow in POWER()")
	assert.Greater(t, 1<<shift, secs,
		"the exponent cap must exceed the seconds cap, or the seconds cap could never apply")
	assert.LessOrEqual(t, secs, 3600, "a failing row must retry at least hourly")
}

// TestClaimStampsALeaseThatOutlastsAPass pins the lease that replaced row locks as the carrier of
// exclusivity.
//
// The publish now runs with no transaction and no pool connection held, so FOR UPDATE SKIP LOCKED
// only makes the CLAIM atomic — its locks are gone by the time deliver runs. leased_until is what
// stops a second pod from taking a row this pod is still publishing, and the claim must stamp it in
// the SAME statement that selects the rows: a split SELECT-then-UPDATE leaves a window where two
// pods both read an unleased row.
//
// The duration must comfortably exceed the worst-case pass, or a lease expires mid-publish and a
// peer republishes rows behind this pod. relayPassBudget mirrors the relay's own bound (this package
// must not import indexer), so this is where the two are held together: if the relay's pass budget
// ever grows past the lease, the lease stops covering a publish and this fails.
func TestClaimStampsALeaseThatOutlastsAPass(t *testing.T) {
	assert.Contains(t, drainClaimQuery, "leased_until IS NULL OR o.leased_until < clock_timestamp()",
		"a row is claimable only when its lease is ABSENT or EXPIRED, or two pods publish it at once")
	assert.Contains(t, drainClaimQuery, "SET leased_until = clock_timestamp()",
		"the lease must be stamped by the claim itself; a split select-then-update races")
	assert.Contains(t, drainClaimQuery, "RETURNING",
		"the claim must return the rows it leased in the same statement")
	assert.NotContains(t, drainClaimQuery, "now()",
		"now() is transaction-START time; it understates elapsed time and double-leases a row")

	assert.Greater(t, leaseDuration, relayPassBudget,
		"a lease shorter than a pass expires mid-publish, letting a peer republish behind this pod")
	assert.Greater(t, leaseDuration, relayPassBudget+settleTimeout,
		"the lease must still be live for the settle that FOLLOWS a worst-case publish, or the "+
			"retire is refused as expired and a delivered message republishes")
}

// The relay passes a lease sized to its own pass. The repo never claims for less than
// leaseDuration, so a caller that passes zero, or too little, still gets a lease that outlasts
// the switch-off pass and its settle. The floor is the 60s every claim used before
// request/reply, so the switch-off relay claims exactly as it did.
func TestClaimLeaseHasAFloor(t *testing.T) {
	assert.Equal(t, 60*time.Second, leaseDuration)
	assert.Equal(t, leaseDuration, claimLease(0))
	assert.Equal(t, leaseDuration, claimLease(time.Second))
	assert.Equal(t, 380*time.Second, claimLease(380*time.Second))
}

// An abandoned request may still be applying on the indexer. Its settle records the attempt
// but KEEPS the lease: the lease outlasts the indexer's timeout, so no pod resends the row (or
// lets its successor through) while the first attempt could still land.
func TestAbandonedDeliveryKeepsItsLease(t *testing.T) {
	assert.NotContains(t, recordAbandonedSQL, "leased_until = NULL")
	assert.NotContains(t, recordAbandonedSQL, "leased_by = NULL")
	assert.Contains(t, recordAbandonedSQL, "attempts = attempts + 1")
	assert.Contains(t, recordAbandonedSQL, "last_attempt_at = clock_timestamp()")
	assert.Contains(t, recordAbandonedSQL, "leased_by = $3")
	assert.Contains(t, recordAbandonedSQL, "leased_until > clock_timestamp()")
	assert.Contains(t, recordAbandonedSQL, "published_at IS NULL")
}

// TestSettleRequiresStillHoldingTheLease pins the guard on BOTH settle paths.
//
// A lease can expire during a long broker stall, after which another pod legitimately owns the row.
// An unguarded retire would let this pod's late write race the peer's; an unguarded failure stamp
// would corrupt the peer's backoff accounting. Delivering twice is safe (the indexer overwrites by
// object id) — retiring or stamping a row you no longer own is not.
func TestSettleRequiresStillHoldingTheLease(t *testing.T) {
	for name, sql := range map[string]string{
		"markPublished": markPublishedSQL,
		"recordFailure": recordFailureSQL,
		"markFailed":    markFailedSQL,
	} {
		t.Run(name, func(t *testing.T) {
			assert.Contains(t, sql, "leased_by = $",
				"the write must be guarded on THIS pod still owning the lease")
			assert.Contains(t, sql, "leased_until > clock_timestamp()",
				"an EXPIRED lease means another pod owns the row; the write must become a no-op")
			assert.Contains(t, sql, "published_at IS NULL",
				"an already-retired row must not be written again")
			assert.Contains(t, sql, "leased_by = NULL",
				"settling must RELEASE the lease so the row does not wait out a stale one")
		})
	}
}

// TestRecordFailureStampsTheAttemptTime pins the other half of the backoff: the predicate is
// inert unless every failure stamps last_attempt_at. Without it a poison row keeps a NULL
// timestamp and stays permanently eligible — exactly the starvation the backoff prevents.
func TestRecordFailureStampsTheAttemptTime(t *testing.T) {
	assert.Contains(t, recordFailureSQL, "last_attempt_at = clock_timestamp()",
		"the stamp must be WALL-CLOCK: now() would record when the PASS began, not when the "+
			"attempt failed, understating every backoff by up to the pass duration")
	assert.NotContains(t, recordFailureSQL, "= now()",
		"verified on live PostgreSQL: now() does not advance within a transaction")
	assert.Contains(t, recordFailureSQL, "attempts = attempts + 1",
		"and must advance the attempt count that sizes the backoff")
}

// TestFailedRowsLeaveTheClaim pins the failed state. A row the indexer rejected fails the same
// way on every retry, so it is neither claimed again nor allowed to block its resource's later
// rows through the predecessor check. It stays in the table (prune is unchanged, see
// TestPruneNeverTouchesPendingRows) so an operator can inspect it.
func TestFailedRowsLeaveTheClaim(t *testing.T) {
	assert.Contains(t, drainClaimQuery, "o.failed_at IS NULL",
		"a failed row must not be claimed again")
	assert.Contains(t, drainClaimQuery, "p.failed_at IS NULL",
		"a failed row must not block its resource's later rows")

	assert.Contains(t, markFailedSQL, "failed_at = clock_timestamp()")
	assert.Contains(t, markFailedSQL, "last_error = $2", "the rejection reason is kept on the row")
	assert.Contains(t, markFailedSQL, "attempts = attempts + 1")
	assert.NotContains(t, markFailedSQL, "published_at =", "a failed row is not delivered")
}

// TestMigration000061_AddsANullableFailedAt pins the expand-only shape: one nullable column,
// no index or constraint change, and a down that retires failed rows and drops only that column.
func TestMigration000061_AddsANullableFailedAt(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join("migrations", name))
		require.NoError(t, err)
		var lines []string
		for _, line := range strings.Split(string(b), "\n") {
			if trimmed := strings.TrimSpace(line); trimmed != "" && !strings.HasPrefix(trimmed, "--") {
				lines = append(lines, trimmed)
			}
		}
		return strings.Join(lines, " ")
	}
	assert.Equal(t, "ALTER TABLE index_outbox ADD COLUMN IF NOT EXISTS failed_at TIMESTAMPTZ;",
		read("000061_index_outbox_failed_at.up.sql"))
	assert.Equal(t, "UPDATE index_outbox SET published_at = failed_at WHERE failed_at IS NOT NULL AND published_at IS NULL; "+
		"ALTER TABLE index_outbox DROP COLUMN IF EXISTS failed_at;",
		read("000061_index_outbox_failed_at.down.sql"))
}

// TestMigration000062_AddsSyncRequestedWithADefault pins the expand-only shape: one column whose
// constant default rewrites no row, and a down that drops only that column.
func TestMigration000062_AddsSyncRequestedWithADefault(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join("migrations", name))
		require.NoError(t, err)
		var lines []string
		for _, line := range strings.Split(string(b), "\n") {
			if trimmed := strings.TrimSpace(line); trimmed != "" && !strings.HasPrefix(trimmed, "--") {
				lines = append(lines, trimmed)
			}
		}
		return strings.Join(lines, " ")
	}
	assert.Equal(t, "ALTER TABLE index_outbox ADD COLUMN IF NOT EXISTS sync_requested BOOLEAN NOT NULL DEFAULT false;",
		read("000062_index_outbox_sync_requested.up.sql"))
	assert.Equal(t, "ALTER TABLE index_outbox DROP COLUMN IF EXISTS sync_requested;",
		read("000062_index_outbox_sync_requested.down.sql"))
}

// migrationVersions returns every migration's numeric version, sorted ascending.
func migrationVersions(t *testing.T) ([]int, map[int]string) {
	t.Helper()
	entries, err := filepath.Glob(filepath.Join("migrations", "*.up.sql"))
	require.NoError(t, err)
	require.NotEmpty(t, entries)

	versions := make([]int, 0, len(entries))
	byVersion := map[int]string{}
	for _, e := range entries {
		base := filepath.Base(e)
		v, _, ok := strings.Cut(base, "_")
		require.True(t, ok, "migration %q does not follow the NNNNNN_name.up.sql convention", base)
		n, convErr := strconv.Atoi(v)
		require.NoError(t, convErr, "migration %q has a non-numeric version %q", base, v)
		if prev, dup := byVersion[n]; dup {
			t.Fatalf("migrations %q and %q share version %06d; golang-migrate applies one and SILENTLY "+
				"SKIPS the other, so a migration never runs and the schema drifts with no error anywhere", prev, base, n)
		}
		versions = append(versions, n)
		byVersion[n] = base
	}
	sort.Ints(versions)
	return versions, byVersion
}

// TestMigrations_UniqueNumbering guards against two migration files sharing a version.
// golang-migrate applies one and silently skips the other. This nearly shipped: this branch
// and feat/LFXV2-campaign-delete independently both defined a 000015, which no CI check on
// either PR could catch (see TestMigrations_NoVersionGaps for why).
func TestMigrations_UniqueNumbering(t *testing.T) {
	versions, _ := migrationVersions(t) // duplicate detection lives in the helper
	require.NotEmpty(t, versions)
}

// TestMigration000020_HasNoIfNotExists pins the one index in this chain built WITHOUT
// `IF NOT EXISTS`, because the clause looks like an omission and the next person to touch
// this file will want to add it back.
//
// A failed CONCURRENTLY build leaves an INVALID index holding the name. The version is then
// dirty, so the recovery is to force back to 19 and re-run — and with `IF NOT EXISTS` that
// re-run sees the name, skips the build, and records version 20 CLEAN over an index that
// enforces nothing. 000013 has the same clause and survives only because 000014 follows it
// with an explicit indisvalid + definition guard. Nothing follows 000020, so its protection
// has to be the absence of the clause: the retry fails with 42P07 until the debris is
// dropped. golang-migrate runs each version exactly once, so there is no legitimate re-run
// the clause would be protecting.
func TestMigration000020_HasNoIfNotExists(t *testing.T) {
	const name = "000020_campaigns_unique_platform_campaign.up.sql"
	b, err := os.ReadFile(filepath.Join("migrations", name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	// Only the statement, not the comment above it that explains the choice.
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "--") {
			continue
		}
		if strings.Contains(strings.ToUpper(line), "IF NOT EXISTS") {
			t.Fatalf("%s uses IF NOT EXISTS: %q\n"+
				"That makes a retry after a failed CONCURRENTLY build record version 20 clean "+
				"over an INVALID index, leaving adoption's uniqueness guard unenforced. Either "+
				"drop the clause or add a follow-up migration that checks indisvalid, as 000014 "+
				"does for 000013.", name, strings.TrimSpace(line))
		}
	}
}

// TestMigration000020_ScopesTheIndexToGoogleAds pins the `platform = 'google-ads'` term in
// 000020's predicate, because the index reads as a general one-upstream-campaign-one-brief
// guard and the scope looks like a limitation someone would helpfully remove.
//
// The global key is correct ONLY for Google Ads, and only because Google Ads is one shared
// customer id across every foundation — two projects there really are the same account.
// Microsoft campaign ids are ACCOUNT-scoped and this service supports separate per-project
// Microsoft connections, so an unscoped index raises 23505 when account B mints an id
// account A already used. That is an ordinary dispatch, not a conflict, and only
// AdoptCampaign classifies 23505 as adoption-specific — on the dispatch path it surfaces as
// a generic 409 and leaves an UNCONFIRMED partial behind. The live-db counterpart is
// TestLiveOneUpstreamCampaignBindsToOneBrief/"microsoft is not constrained"; this test runs
// without a database so the scope is pinned even where the live suite is skipped.
func TestMigration000020_ScopesTheIndexToGoogleAds(t *testing.T) {
	const name = "000020_campaigns_unique_platform_campaign.up.sql"
	b, err := os.ReadFile(filepath.Join("migrations", name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	// Only the statement, not the comment above it that explains the choice.
	var stmt []string
	for _, line := range strings.Split(string(b), "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" && !strings.HasPrefix(trimmed, "--") {
			stmt = append(stmt, trimmed)
		}
	}
	joined := strings.Join(stmt, " ")
	if !strings.Contains(joined, "platform = 'google-ads'") {
		t.Fatalf("%s statement is missing the google-ads scope: %q\n"+
			"Without it the index covers every provider. Microsoft campaign ids are "+
			"account-scoped, so two per-project Microsoft accounts minting the same id "+
			"collide on an ordinary dispatch — a 23505 that surfaces as a generic 409 and "+
			"strands an UNCONFIRMED partial. A second provider needs its own constraint; do "+
			"not widen this predicate.", name, joined)
	}
}

// allowedVersionGaps records gaps that are KNOWN and transitional: versions claimed by a
// sibling PR that has not merged yet. A gap listed here is a merge-ORDERING obligation, not a
// numbering bug — this branch must not merge before the PR that fills it, or those migrations
// are skipped forever. The list must shrink to empty as siblings land.
// Empty is the resting state: TestMigrations_AllowedVersionGapsAreStillOpen fails on a stale
// entry, so the merge that closes a gap cannot be green while its excuse survives.
var allowedVersionGaps = map[int]string{
	// 19 — REMOVED (LFXV2-3056). 000019_audience_actor_columns was claimed by PR #103
	// (LFXV2-3055) while it was unmerged, and this entry excused the gap so this branch could
	// stay green ahead of it. #103 has merged, so 000019 exists in the tree and the ordering
	// obligation is discharged.
	// 18 — REMOVED (LFXV2-3056). 000018_audience_build_lease was claimed by PR #106
	// (LFXV2-3059) while it was unmerged, and this entry excused the gap so this branch could
	// stay green ahead of it. #106 has merged, so 000018 exists in the tree and the ordering
	// obligation is discharged. This branch's own migration moved 000017 -> 000018 -> 000019
	// -> 000020 as those siblings landed: this branch is the one that renumbers, because its
	// migration is named only in its own test and two doc lines, which is the cheaper edit.
	// 16 — REMOVED (LFXV2-3068). 000016_campaign_actor_columns was claimed by PR #95
	// (LFXV2-3038) while it was unmerged, and this entry excused the gap so #93 could stay
	// green. #95 has merged, so 000016 exists in the tree, the ordering obligation is
	// discharged, and TestMigrations_AllowedVersionGapsAreStillOpen correctly refused to keep
	// tolerating it — an entry that outlives its gap re-permits, at that exact version, the
	// silent-skip hazard TestMigrations_NoVersionGaps exists to catch.
	// 27 — REMOVED (LFXV2-3295). 000027_campaigns_ran_on_system_account was claimed by PR #164
	// (LFXV2-3050) while it was unmerged, and this entry excused the gap so this branch could
	// stay green ahead of it. #164 has merged, so 000027 exists in the tree ahead of this
	// branch's 000028_create_creative_assets and the MERGE ORDER obligation is discharged in
	// the direction it required — golang-migrate applies 000027 before 000028, so neither is
	// silently skipped.
	//
	// The comments above are the record of what has been retired; empty is the map's resting
	// state and it has now returned to it. A gap is a legitimate transitional state, so the
	// next sibling PR to need one should add an entry here rather than re-deriving why the
	// mechanism exists.
}

// TestMigrations_NoVersionGaps guards against numbering a migration ABOVE versions that do not
// exist yet in this tree.
//
// golang-migrate records the HIGHEST version it has applied and thereafter only applies
// versions above it. So if a tree carrying a gap deploys first, the migrations that later fill
// that gap are skipped SILENTLY and permanently — Up() reports success and the schema is simply
// missing them.
//
// Note the limit of this test and TestMigrations_UniqueNumbering: both see only THIS branch's
// migrations directory. Neither can detect that a SIBLING branch has claimed the same number —
// which is exactly how the 000015 collision with feat/LFXV2-campaign-delete arose, green on
// both PRs and red only on whichever merged second. Choosing a version therefore requires
// checking every open PR branch, not just main.
func TestMigrations_NoVersionGaps(t *testing.T) {
	versions, byVersion := migrationVersions(t)

	require.Equal(t, 1, versions[0], "migrations must start at version 1, got %d (%s)", versions[0], byVersion[versions[0]])
	for i := 1; i < len(versions); i++ {
		prev, cur := versions[i-1], versions[i]
		if cur == prev+1 {
			continue
		}
		why, allowed := allowedVersionGaps[prev+1]
		require.True(t, allowed,
			"migration versions must be contiguous: %s jumps from %06d to %06d. golang-migrate records the "+
				"highest applied version and never applies a lower one afterwards, so if this tree deploys first, "+
				"any migration later filling versions %06d-%06d is skipped silently and permanently. Renumber to "+
				"the next consecutive version above every version claimed in main AND in every open PR branch, or "+
				"record the gap in allowedVersionGaps with the sibling PR that fills it.",
			byVersion[cur], prev, cur, prev+1, cur-1)
		t.Logf("tolerating known transitional gap %06d-%06d before %s: %s", prev+1, cur-1, byVersion[cur], why)
	}
}

// TestMigrations_AllowedVersionGapsAreStillOpen keeps allowedVersionGaps honest. An entry there
// suppresses a real contiguity failure, so a stale entry silently re-permits the exact hazard
// the test above exists to catch.
func TestMigrations_AllowedVersionGapsAreStillOpen(t *testing.T) {
	_, byVersion := migrationVersions(t)
	for gapStart, why := range allowedVersionGaps {
		_, exists := byVersion[gapStart]
		require.False(t, exists,
			"allowedVersionGaps[%d] is stale: version %06d now exists in this tree, so the gap it excused is "+
				"closed (%s). Delete the entry — leaving it would let a future genuine gap at this version pass "+
				"unnoticed.", gapStart, gapStart, why)
	}
}

// TestMigration000042_IsASeparateLinkedInIndex pins 000042's shape the way 000020's guards pin
// that one: its OWN index name, the `platform = 'linkedin-ads'` scope (LinkedIn ids are globally
// unique, so the key carries no account), CONCURRENTLY, and NO `IF NOT EXISTS` (a retry over an
// INVALID leftover must fail, not record the version clean). It also pins that 000020 was NOT
// widened to cover LinkedIn — each provider's binding rule is its own constraint.
func TestMigration000042_IsASeparateLinkedInIndex(t *testing.T) {
	stmt := func(name string) string {
		b, err := os.ReadFile(filepath.Join("migrations", name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		var lines []string
		for _, line := range strings.Split(string(b), "\n") {
			if trimmed := strings.TrimSpace(line); trimmed != "" && !strings.HasPrefix(trimmed, "--") {
				lines = append(lines, trimmed)
			}
		}
		return strings.Join(lines, " ")
	}
	up := stmt("000042_campaigns_unique_linkedin_campaign.up.sql")
	for _, want := range []string{
		"CREATE UNIQUE INDEX CONCURRENTLY uq_campaigns_linkedin_campaign_live",
		"ON campaigns (platform, platform_campaign_id)",
		"status <> 'deleted'", "platform_campaign_id IS NOT NULL", "platform = 'linkedin-ads'",
	} {
		if !strings.Contains(up, want) {
			t.Errorf("000042 up is missing %q: %q", want, up)
		}
	}
	if strings.Contains(strings.ToUpper(up), "IF NOT EXISTS") {
		t.Errorf("000042 up uses IF NOT EXISTS: a retry after a failed CONCURRENTLY build would record the version clean over an INVALID index: %q", up)
	}
	if n := strings.Count(up, ";"); n != 1 {
		t.Errorf("000042 up has %d statements; the runner needs exactly one per file for CONCURRENTLY", n)
	}
	if down := stmt("000042_campaigns_unique_linkedin_campaign.down.sql"); down != "DROP INDEX CONCURRENTLY IF EXISTS uq_campaigns_linkedin_campaign_live;" {
		t.Errorf("000042 down = %q", down)
	}
	if strings.Contains(stmt("000020_campaigns_unique_platform_campaign.up.sql"), "linkedin") {
		t.Error("000020 was widened to cover LinkedIn; LinkedIn's binding rule belongs in its own index (000042)")
	}
}

// TestMigrations000043To000046_ArePerProviderBindingIndexes pins each provider's binding index the
// way 000020/000042 are pinned: its own name and platform scope, CONCURRENTLY, one statement, no
// IF NOT EXISTS, a CONCURRENTLY down — and the KEY decision: Meta global; Microsoft, Reddit and X
// keyed on the ad account extracted from result exactly as each *CreationAccountID reads it.
func TestMigrations000043To000046_ArePerProviderBindingIndexes(t *testing.T) {
	stmt := func(name string) string {
		b, err := os.ReadFile(filepath.Join("migrations", name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		var lines []string
		for _, line := range strings.Split(string(b), "\n") {
			if trimmed := strings.TrimSpace(line); trimmed != "" && !strings.HasPrefix(trimmed, "--") {
				lines = append(lines, trimmed)
			}
		}
		return strings.Join(lines, " ")
	}
	for _, tc := range []struct{ version, provider, platform, key string }{
		{"000043", "meta", "meta-ads", "ON campaigns (platform, platform_campaign_id) WHERE"},
		{"000044", "microsoft", "microsoft-ads", "(COALESCE(NULLIF(result ->> 'accountId', ''), NULLIF(substring(result ->> 'microsoftAdsUrl' from '[?&]aid=([^&#]+)'), '')))"},
		{"000045", "reddit", "reddit-ads", "(NULLIF(result ->> 'accountId', ''))"},
		{"000046", "twitter", "twitter-ads", "(NULLIF(result ->> 'AccountID', ''))"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			base := tc.version + "_campaigns_unique_" + tc.provider + "_campaign"
			up := stmt(base + ".up.sql")
			for _, want := range []string{
				"CREATE UNIQUE INDEX CONCURRENTLY uq_campaigns_" + tc.provider + "_campaign_live",
				tc.key, "status <> 'deleted'", "platform_campaign_id IS NOT NULL", "platform = '" + tc.platform + "'",
			} {
				if !strings.Contains(up, want) {
					t.Errorf("%s up is missing %q: %q", base, want, up)
				}
			}
			if strings.Contains(strings.ToUpper(up), "IF NOT EXISTS") {
				t.Errorf("%s up uses IF NOT EXISTS (see 000020): %q", base, up)
			}
			if n := strings.Count(up, ";"); n != 1 {
				t.Errorf("%s up has %d statements, want 1", base, n)
			}
			if down := stmt(base + ".down.sql"); down != "DROP INDEX CONCURRENTLY IF EXISTS uq_campaigns_"+tc.provider+"_campaign_live;" {
				t.Errorf("%s down = %q", base, down)
			}
		})
	}
	for _, older := range []string{"000020_campaigns_unique_platform_campaign.up.sql", "000042_campaigns_unique_linkedin_campaign.up.sql"} {
		s := stmt(older)
		for _, p := range []string{"meta-ads", "microsoft-ads", "reddit-ads", "twitter-ads"} {
			if strings.Contains(s, p) {
				t.Errorf("%s was widened to cover %s; each provider keeps its own index", older, p)
			}
		}
	}
}
