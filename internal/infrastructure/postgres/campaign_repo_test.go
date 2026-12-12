// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package postgres

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/postgres/migrations"
)

// livePredicate is the partial-index predicate that migration 000013 attached to
// uq_campaigns_brief_platform_live. Every ON CONFLICT targeting (brief_id, platform)
// must repeat it verbatim, and every campaigns read must filter by it.
const livePredicate = `status <> 'deleted'`

// onConflictBriefPlatform finds an ON CONFLICT clause whose target is the
// (brief_id, platform, variant, slot_version) slot, capturing whatever follows it up to the
// action keyword (DO). The capture is what the assertions inspect for the predicate.
//
// slot_version joined the target in 000037. All three statements name the four-column index
// as their arbiter, because 000051 dropped the three-column one and a statement still naming
// it would fail at runtime with "no unique or exclusion constraint matching the ON CONFLICT
// specification" — the same failure this test exists for.
var onConflictBriefPlatform = regexp.MustCompile(`(?is)ON\s+CONFLICT\s*\(\s*brief_id\s*,\s*platform\s*,\s*variant\s*,\s*slot_version\s*\)(.*?)\bDO\b`)

// TestCampaignRepo_OnConflictCarriesLivePredicate pins the single most dangerous
// coupling introduced by the soft-delete migration.
//
// Migration 000014 DROPS the full `UNIQUE (brief_id, platform)` constraint, leaving
// only 000013's PARTIAL unique index (`WHERE status <> 'deleted'`). PostgreSQL infers
// an arbiter index for ON CONFLICT by matching the conflict target AND its predicate:
// once the constraint is gone, a bare `ON CONFLICT (brief_id, platform)` matches
// NOTHING and the statement fails at runtime with
//
//	ERROR: there is no unique or exclusion constraint matching the ON CONFLICT specification
//
// Nothing catches that at compile time, and the two statements it would break are the
// two that matter most: ClaimCampaignDispatch (every dispatch claim) and
// UpsertCampaign (every campaign persist). Verified against PostgreSQL 16: with only
// the partial index present, the predicated form inserts/no-ops correctly and the bare
// form raises the error above.
func TestCampaignRepo_OnConflictCarriesLivePredicate(t *testing.T) {
	for name, q := range map[string]string{
		"ClaimCampaignDispatch": claimCampaignDispatchQuery,
		"UpsertCampaign":        upsertCampaignQuery,
		"AdoptCampaign":         adoptCampaignQuery,
	} {
		t.Run(name, func(t *testing.T) {
			m := onConflictBriefPlatform.FindStringSubmatch(q)
			require.NotNil(t, m, "query has no ON CONFLICT (brief_id, platform, variant, slot_version) clause; if the conflict target moved, update this test deliberately:\n%s", q)
			require.Contains(t, normalizeWS(m[1]), livePredicate,
				"ON CONFLICT (brief_id, platform, variant, slot_version) is missing the partial index predicate %q. "+
					"Migration 000014 drops the full UNIQUE constraint, so a bare conflict target infers no arbiter "+
					"index and this statement fails at runtime with \"no unique or exclusion constraint matching the "+
					"ON CONFLICT specification\".", livePredicate)
		})
	}
}

// TestClaimVersionIsBackedByACompareAndSwap pins the durable half of the serialization
// protocol. ClaimCampaignVersion's advisory lock is SESSION-scoped: a failover, a pool
// eviction, or a dropped TCP connection releases it server-side while the holder is still
// inside its external platform call, and a successor can then claim the same version. The
// lock is a contention guard, not durable ownership.
//
// What makes a lost lock survivable is this compare-and-swap: ReplaceCampaign must both
// PREDICATE on the claimed version and BUMP it in the same statement. Whichever writer
// commits first wins; the other matches zero rows and gets ErrPreconditionFailed. Drop
// either half and two writers that both held the "same" claim can both persist — two
// campaign writes at one version, two outbox rows, and the later one silently overwriting
// the earlier. Asserted against the SQL text because this package has no live-database
// harness in CI.
// TestReplaceCampaignWritesTheBidColumn pins that the full-row replace carries max_cpc_bid
// (000039). update-campaign-bid persists through ReplaceCampaign; a SET list without the column
// would answer 200 and a bumped ETag while recording nothing, and every other caller writes back
// the value it loaded, so including it costs them nothing.
func TestReplaceCampaignWritesTheBidColumn(t *testing.T) {
	assert.Regexp(t, `max_cpc_bid=\$\d+`, normalizeWS(replaceCampaignQuery),
		"ReplaceCampaign must SET max_cpc_bid, or a confirmed bid change is silently not recorded")
	assert.Regexp(t, `bidding_strategy=\$\d+`, normalizeWS(replaceCampaignQuery),
		"ReplaceCampaign must round-trip bidding_strategy (000050), or every update would null it")
}

// TestUpsertCampaignFillsBiddingOnlyWhileEmpty pins the dispatch upsert's treatment of the two
// bidding columns (LFXV2-2665). The create path now records its bidding choice and its starting
// manual bid, so the upsert writes them — but the STORED value must win: max_cpc_bid also holds
// whatever update-campaign-bid set later, and an upsert that put the create's starting bid (or a
// NULL) back over it would erase that record. COALESCE(EXCLUDED, campaigns) would do exactly that.
func TestUpsertCampaignFillsBiddingOnlyWhileEmpty(t *testing.T) {
	q := normalizeWS(upsertCampaignQuery)
	assert.Contains(t, q, "max_cpc_bid=COALESCE(campaigns.max_cpc_bid, EXCLUDED.max_cpc_bid)",
		"the upsert may fill max_cpc_bid only while it is empty; a bid set through the bid endpoint must win")
	assert.Contains(t, q, "bidding_strategy=COALESCE(campaigns.bidding_strategy, EXCLUDED.bidding_strategy)",
		"the upsert may fill bidding_strategy only while it is empty")
}

func TestClaimVersionIsBackedByACompareAndSwap(t *testing.T) {
	q := replaceCampaignQuery

	assert.Contains(t, q, "version=version+1",
		"without the bump, a second claimant at the same version also passes the version predicate "+
			"and both writers persist — the advisory lock cannot prevent this, it is only session-scoped")
	// Matched by shape, not by "$12": the placeholder number shifts whenever a column is added
	// ahead of it in the SET list (adding updated_by moved it from $12 to $13), and a test that
	// pins the literal number fails on a change that preserves the property it exists to
	// protect — training the next person to "fix" it by editing the number rather than by
	// checking the predicate is still there.
	assert.Regexp(t, `AND version=\$\d+`, q,
		"without the version predicate, a writer whose lock was lost mid-call overwrites a newer "+
			"state rather than failing with ErrPreconditionFailed")
	assert.Contains(t, claimCampaignVersionQuery, "version=$4",
		"the claim must read AT the caller's expected version; reading the current version instead "+
			"would hand every racing writer a claim that then passes the swap")
}

// TestCampaignRepo_ReadsExcludeSoftDeleted pins that every campaigns read filters out
// soft-deleted rows. A soft delete only flips a status column, so a read that forgets
// the filter keeps serving the deleted campaign — a 200 where the contract promises
// 404 — and, in GetCampaignByPlatform's case, does real damage: the orchestrator uses
// it to decide whether a (brief, platform) pair was already dispatched, so a leaked
// deleted row would report the pair as taken and block the very re-dispatch that
// deleting the campaign exists to enable.
func TestCampaignRepo_ReadsExcludeSoftDeleted(t *testing.T) {
	for name, q := range map[string]string{
		"GetCampaign":                         getCampaignQuery,
		"GetCampaignByPlatform":               getCampaignByPlatformQuery,
		"ReplaceCampaign":                     replaceCampaignQuery,
		"ReplaceCampaign (no-row classifier)": replaceCampaignExistsQuery,
		// The claim pair matters most of the three: it gates the run-status toggle,
		// which makes a PAID platform call between claiming and replacing. A claim that
		// admitted a soft-deleted row would mutate the campaign upstream and then fail
		// the local write, because ReplaceCampaign does filter deleted rows.
		"ClaimCampaignVersion":                     claimCampaignVersionQuery,
		"ClaimCampaignVersion (no-row classifier)": claimCampaignExistsQuery,
		// The brief-wide read feeds a metrics table an operator reads to decide whether to
		// pause a campaign. A soft-deleted row surfacing there would offer them a campaign
		// that no longer exists to act on.
		"ListCampaignsForBrief": listCampaignsForBriefQuery,
		// The project-scope read is what CONFINES the Google Ads keyword/audience endpoints
		// to the calling project — they would be account-wide without it, on a customer
		// shared across every foundation. A soft-deleted campaign here would keep widening
		// those reads after the campaign was removed.
		"ListProjectPlatformCampaignIDs": listProjectPlatformCampaignIDsQuery,
	} {
		t.Run(name, func(t *testing.T) {
			require.Contains(t, normalizeWS(q), livePredicate,
				"query does not exclude soft-deleted campaigns (missing %q); a deleted campaign would remain "+
					"readable/updatable and, for the by-platform lookup, would keep its (brief, platform) slot "+
					"looking occupied.", livePredicate)
		})
	}
}

// TestMaxSlotVersion_CountsSoftDeletedRows pins the one read that must NOT filter deleted rows.
// A deleted campaign still holds its upstream name, so a new_version numbered from live rows
// alone would compose that name again and get the deleted campaign back by name lookup.
//
// And both values must come from ONE statement: read separately, a concurrent new_version's
// claim can land between them and the two requests pick different next versions.
func TestMaxSlotVersion_CountsSoftDeletedRows(t *testing.T) {
	q := normalizeWS(getCampaignByPlatformWithMaxSlotVersionQuery)
	sub := q[strings.Index(q, "(SELECT"):strings.Index(q, "AS max_slot_version")]
	require.NotContains(t, sub, livePredicate,
		"the max subquery must count soft-deleted rows, or a new_version can reuse a deleted campaign's slot version and name")
	require.Contains(t, sub, "h.project_id=$3", "the max subquery must stay scoped by project like GetCampaignByPlatform")
	outer := q[strings.Index(q, "AS max_slot_version"):]
	require.Contains(t, outer, "ORDER BY ("+livePredicate+") DESC, slot_version DESC",
		"the campaign it returns must still be the latest LIVE one when the slot has one")
	require.Contains(t, outer, livePredicate+" AS is_live", "a deleted fallback row must be flagged, or it would be reused as live")
	outerWhere := outer[strings.LastIndex(outer, "FROM campaigns WHERE"):strings.Index(outer, "ORDER BY")]
	require.NotContains(t, outerWhere, livePredicate,
		"the outer WHERE must not drop deleted rows: with every version deleted it would return no row, "+
			"lose the maximum, and a new_version would restart at slot 1")
	// live_ids (#740): every LIVE row on the slot, from the same statement, for a claim's SlotSeen.
	liveIDs := outer[strings.Index(outer, "(SELECT COALESCE(array_agg"):strings.Index(outer, "AS live_ids")]
	require.Contains(t, liveIDs, "l.status <> 'deleted'", "live_ids must list live rows only")
	require.Contains(t, liveIDs, "l.project_id=$3", "live_ids must stay scoped by project like the rest of the read")
}

// TestListProjectPlatformCampaignIDs_IsScopedInSQL pins the authorization boundary for the
// Google Ads keyword and audience endpoints.
//
// Those reads run against a customer SHARED by every foundation (docs/architecture.md, "Account
// Tenancy"), so the ids this query returns are the only thing narrowing them to the caller. The
// scoping must be in the WHERE clause: filtering in Go after an unscoped read leaves the same
// cross-tenant exposure one layer up, and the call site would look identical in review.
//
// It also excludes rows with no upstream id yet. A claimed-but-undispatched campaign has an empty
// platform_campaign_id, and an empty string in the rendered IN list is at best dead weight and at
// worst a widening.
func TestListProjectPlatformCampaignIDs_IsScopedInSQL(t *testing.T) {
	q := normalizeWS(listProjectPlatformCampaignIDsQuery)

	require.Contains(t, q, "project_id=$1",
		"the project scope must be applied in SQL; a Go-side filter over an unscoped read is the "+
			"same cross-project exposure one layer up")
	require.Contains(t, q, "platform=$2",
		"the platform must be part of the scope, or one provider's ids would scope another's query")
	require.Contains(t, q, "platform_campaign_id <> ''",
		"rows with no upstream id must be excluded: an empty id in the rendered IN list is not a "+
			"campaign this project owns")
	require.Contains(t, strings.ToUpper(q), "SELECT DISTINCT PLATFORM_CAMPAIGN_ID, RESULT",
		"the id and its provenance are needed and nothing else; selecting whole rows hands the caller "+
			"fields it has no use for")
	// `result` carries the creating customer, which the adapter matches against the customer
	// the project's connection NOW resolves to. Without it the caller has only a bare numeric
	// id — unique only within its own customer — and a re-pointed connection would let that id
	// address a different account's campaign of the same number.
	require.Contains(t, q, "result",
		"the provenance blob must travel with each id, or the adapter cannot apply the "+
			"creation-customer check that ReadMetrics already enforces")
}

// TestListProjectPlatformDeletedCampaignIDs_IsScopedInSQL pins the account monitor's soft-deleted
// scope to the same boundary as the live one above, with the status predicate inverted: only
// this project's deleted rows on this platform that have an upstream id, and none that another
// project now holds live or bound later.
func TestListProjectPlatformDeletedCampaignIDs_IsScopedInSQL(t *testing.T) {
	q := normalizeWS(listProjectPlatformDeletedCampaignIDsQuery)
	outer, sub, ok := strings.Cut(q, "NOT EXISTS")
	require.True(t, ok, "a campaign another project holds live must be excluded")

	require.Contains(t, outer, "c.project_id=$1", "the project scope must be applied in SQL")
	require.Contains(t, outer, "c.platform=$2", "the platform must be part of the scope")
	require.Contains(t, outer, "c.status = 'deleted'", "this read returns the soft-deleted rows the live scope excludes")
	require.NotContains(t, outer, livePredicate, "the live predicate would make this read always empty")
	require.Contains(t, outer, "c.platform_campaign_id <> ''", "rows with no upstream id must be excluded")
	require.Contains(t, strings.ToUpper(outer), "SELECT DISTINCT C.PLATFORM_CAMPAIGN_ID, C.RESULT",
		"the id and its provenance are needed and nothing else")

	// The latest owner wins: the same upstream id on ANOTHER project's row hides this one when
	// that row is live, or BOUND the id later whatever its status — so an adopter deleting its
	// own row does not hand the campaign back. Bound, not created: a dispatch's created_at is its
	// claim, made before it binds anything (000048).
	require.Contains(t, sub, "l.platform = c.platform")
	require.Contains(t, sub, "l.platform_campaign_id = c.platform_campaign_id")
	require.Contains(t, sub, "(l."+livePredicate+
		" OR COALESCE(l.platform_bound_at, l.created_at) > COALESCE(c.platform_bound_at, c.created_at))",
		"a live row elsewhere, or one of any status that bound the id later, takes the campaign over")
	require.NotContains(t, sub, "l.created_at > c.created_at",
		"claim insertion order is not binding order")
	require.Contains(t, sub, "l.project_id <> c.project_id", "this project's own live row is in the live scope already")
}

// The HubSpot email monitor reads per recorded email, so its scope query is the tenant boundary
// (a HubSpot portal is shared across projects) and the bound on how many emails one read asks
// about. Both live in the SQL.
func TestListRecentProjectPlatformCampaigns_IsScopedBoundedAndOrdered(t *testing.T) {
	q := normalizeWS(listRecentProjectPlatformCampaignsQuery)
	require.Contains(t, q, "project_id=$1", "the project scope must be applied in SQL")
	require.Contains(t, q, "platform=$2", "the platform must be part of the scope")
	require.Contains(t, q, "platform_campaign_id <> ''", "a row with no upstream id has no email to read")
	require.Contains(t, q, "ORDER BY created_at DESC, id DESC",
		"newest first, with id breaking created_at ties (one transaction shares now()), so the cap keeps the same rows on every read")
	require.Contains(t, q, "LIMIT $3", "the bound must be a bound parameter applied in SQL")
	require.NotContains(t, q, livePredicate,
		"soft-deleted rows must be KEPT: a local delete does not stop the HubSpot email, so its sends are still the project's")
}

// The resolver answers "which of MY campaigns is this upstream id", and the tenant scope has
// to live in the SQL for the same reason it does above: the Google Ads customer is shared
// across foundations, so an unscoped lookup would confirm whether ANOTHER project owns a given
// campaign id — a question that must not be answerable at all, not merely filtered afterwards.
//
// It also pins what the query must NOT do. For Google Ads, uq_campaigns_platform_campaign_live
// (migration 000020, google-ads rows only) guarantees at most one match; for Microsoft
// Advertising two live rows CAN match (per-account ids, no covering index). No LIMIT, because a
// LIMIT 1 would pick one of those Microsoft rows — or, on Google, turn a lapsed invariant into a
// confident wrong answer — and the caller would mutate a campaign nobody named instead of
// refusing. And no DISTINCT: unlike the scope query above, a repeated id
// here would be the finding rather than noise.
func TestResolvePlatformCampaign_IsScopedInSQL(t *testing.T) {
	q := normalizeWS(resolvePlatformCampaignQuery)

	require.Contains(t, q, "project_id=$1",
		"the project scope must be applied in SQL; a Go-side filter over an unscoped read would let "+
			"one foundation confirm another's campaign ids on the shared ad account")
	require.Contains(t, q, "platform=$2",
		"the platform must be part of the scope, or one provider's numeric id could match another's")
	require.Contains(t, q, "platform_campaign_id=$3",
		"the upstream id must be a bound parameter, never interpolated")
	require.Contains(t, q, "status <> 'deleted'",
		"soft-deleted rows must be invisible here as they are to every other read; resolving one "+
			"would offer a handle to a campaign this service considers gone")
	require.Contains(t, strings.ToUpper(q), "SELECT ID, BRIEF_ID",
		"only the two ids a mutation route needs; selecting whole rows hands the caller fields it "+
			"has no use for")
	require.NotContains(t, strings.ToUpper(q), "LIMIT",
		"a LIMIT would collapse an ambiguous answer into one row, and the caller could not tell "+
			"that it had been given a guess")
	require.NotContains(t, strings.ToUpper(q), "DISTINCT",
		"two rows sharing an upstream id is exactly what this query exists to reveal")
}

// TestDeleteCampaign_IsSoftDelete pins that the delete is a status UPDATE and never a
// row DELETE. The retained row holds platform_campaign_id — the only local pointer to
// a campaign that may still exist and still be spending on the ad platform, since this
// service never deletes upstream. A DELETE FROM here would free the slot but destroy
// the sole record needed to find and stop that campaign.
func TestDeleteCampaign_IsSoftDelete(t *testing.T) {
	q := normalizeWS(deleteCampaignQuery)
	require.NotContains(t, strings.ToUpper(q), "DELETE FROM CAMPAIGNS",
		"DeleteCampaign must SOFT-delete: the row carries platform_campaign_id, the only local pointer to a "+
			"campaign that may still be spending upstream (this service never deletes upstream).")
	require.Contains(t, q, "status='deleted'", "DeleteCampaign must set status='deleted'")
	require.Contains(t, q, "version=version+1", "a soft delete is a mutation and must bump the optimistic-concurrency version")
}

// TestDeleteCampaign_LocksRowBeforeGuards pins the FOR UPDATE row lock.
//
// This asserts on the locking read's SQL only. The guard DECISION it protects — which
// statuses may be deleted — is pure logic and is tested exhaustively as
// model.CampaignStatusDeletable (see TestCampaignStatusDeletable); that split is
// deliberate, because this repo has no DB-backed test harness and the predicate is the
// part that actually had the bug.
//
// A 'pending' campaign is an ACTIVE dispatch claim. Deleting one would free the
// (brief, platform) slot while an in-flight dispatch still owns it, letting a
// concurrent claim win the same pair and DOUBLE-CREATE a paid campaign upstream.
// Under READ COMMITTED a plain guarded UPDATE does not prevent this: each statement
// takes a fresh snapshot, so a claim that commits just before the statement runs is
// invisible to the predicate — and because the claim INSERTs a new row rather than
// updating this one, there is no row-level conflict for Postgres to serialize on. Only
// an explicit FOR UPDATE lock, taken before the guards, closes the window.
func TestDeleteCampaign_LocksRowBeforeGuards(t *testing.T) {
	q := strings.ToUpper(normalizeWS(deleteCampaignLockQuery))
	require.Contains(t, q, "FOR UPDATE",
		"the pre-delete read must take a FOR UPDATE row lock; without it the 'pending' (mid-dispatch) guard "+
			"is a TOCTOU race under READ COMMITTED and a concurrent claim could double-create upstream.")
	require.Contains(t, q, "SELECT STATUS, VERSION",
		"the locking read must fetch status and version so both guards are evaluated against the locked row")
}

// TestAbandonCampaign_LocksRowAndReadsItsJob pins abandonCampaignLockQuery (#774): it takes the
// same FOR UPDATE lock on the campaign row as the delete read, scoped to the campaign so the
// job row is only read, and it LEFT JOINs the job so a job the retention sweep removed reads as
// absent (finished) instead of dropping the campaign row from the result, which would answer 404.
func TestAbandonCampaign_LocksRowAndReadsItsJob(t *testing.T) {
	q := strings.ToUpper(normalizeWS(abandonCampaignLockQuery))
	require.Contains(t, q, "FOR UPDATE OF C",
		"the abandon read must lock the campaign row, as the delete read does, and only that row")
	require.Contains(t, q, "SELECT C.STATUS, C.VERSION",
		"the guards and the version check must read the locked row")
	require.Contains(t, q, "LEFT JOIN CAMPAIGN_JOBS",
		"an inner join would make a campaign whose job was pruned unreadable, so it could never be abandoned")
	require.Contains(t, q, "C.JOB_ID IS NOT NULL",
		"a row with no job id must be told apart from one whose job was pruned")
}

// TestMigration000014_GuardChecksIndexDefinition pins that the drop-guard verifies the
// replacement index's DEFINITION and not merely its name.
//
// The hole this closes: 000013 builds uq_campaigns_brief_platform_live with
// CREATE UNIQUE INDEX CONCURRENTLY *IF NOT EXISTS*. Any pre-existing index that happens to
// carry that name therefore makes 000013 a silent no-op — and a guard that checks only
// name/namespace/indisvalid accepts it, after which this migration drops the sole full
// UNIQUE (brief_id, platform) constraint. The table is then left with NO enforceable
// uniqueness on the pair: every ClaimCampaignDispatch wins, and concurrent retries
// double-create paid campaigns upstream, silently, because nothing errors.
//
// Verified against PostgreSQL 16.10: with a NON-unique index of the right name in place,
// the old name-only guard returned true (would have dropped the constraint) while the
// current guard returns false and the migration RAISEs with the constraint left intact.
// The same run confirmed the guard rejects a superset key list (brief_id, platform, id), a
// reversed column order, a non-partial index, a wrong predicate, an index on a different
// table, and an INVALID index — while still accepting an equivalent predicate spelled
// `!=` or with an explicit ::text cast, since the comparison is against the text Postgres
// itself deparses.
func TestMigration000014_GuardChecksIndexDefinition(t *testing.T) {
	b, err := fs.ReadFile(migrations.FS, "000014_drop_campaigns_full_unique_platform.up.sql")
	require.NoError(t, err)
	sql := normalizeWS(string(b))

	// Each check is load-bearing; a guard missing any one of them accepts an index that
	// does not enforce what the dropped constraint enforced.
	for _, want := range []struct{ frag, why string }{
		{"i.indisunique", "a NON-unique index of the right name would pass and arbitrates no dispatch claim"},
		{"i.indnkeyatts = 2", "without pinning the key count, a superset like (brief_id, platform, id) passes and permits two live rows for the pair"},
		{"i.indrelid = 'public.campaigns'::regclass", "without pinning the relation, an index of the same name on ANOTHER table satisfies the guard"},
		{"i.indisvalid", "a failed CONCURRENTLY build leaves an INVALID index that Postgres refuses to use"},
		{"'brief_id'", "the first key column must be proven to be brief_id"},
		{"'platform'", "the second key column must be proven to be platform"},
		{"i.indpred IS NOT NULL", "a non-partial index covers deleted rows too and does not free the slot"},
		{`= '(status <> ''deleted''::text)'`, "the predicate must match what Postgres deparses for WHERE status <> 'deleted'; a different predicate covers a different row set"},
	} {
		require.Contains(t, sql, want.frag,
			"migration 000014's drop-guard is missing %q: %s", want.frag, want.why)
	}

	// The guard must still gate the DROP. A guard that RAISEs correctly but whose
	// exception is unreachable, or a DROP that runs outside it, protects nothing.
	require.Contains(t, strings.ToUpper(sql), "RAISE EXCEPTION",
		"the guard must RAISE (failing the migration and the pod's startup) rather than skip the drop silently")
	require.Contains(t, strings.ToUpper(sql), "DROP CONSTRAINT CAMPAIGNS_BRIEF_ID_PLATFORM_KEY",
		"the migration must still drop the old constraint once the guard is satisfied")
}

// normalizeWS collapses all whitespace runs to a single space so assertions are
// insensitive to the SQL literals' line breaks and indentation.
func normalizeWS(s string) string { return strings.Join(strings.Fields(s), " ") }

// TestDeleteCampaign_ParticipatesInAdvisoryLockProtocol pins that DeleteCampaign takes
// the campaign advisory lock, and that it runs its transaction on the SAME connection
// that holds it.
//
// This repo has no DB-backed test harness (see TestDeleteCampaign_LocksRowBeforeGuards),
// so this asserts on the source of the method body rather than by racing two real
// transactions. Both properties it pins are structural, and both were real defects:
//
//  1. Without the advisory lock, FOR UPDATE serializes delete against the dispatch path
//     (which UPDATEs the row) but NOT against an in-flight run-state toggle. A toggle
//     holds its claim ACROSS the platform call, and between ClaimCampaignVersion and
//     ReplaceCampaign it holds no row lock at all. A delete committing inside that
//     window bumps version, so the toggle's ReplaceCampaign(expectedVersion) fails after
//     the paid side effect already landed upstream.
//
//  2. Beginning the transaction with r.db.Begin would take a SECOND pool connection
//     while this one is held, self-deadlocking whenever the pool is saturated
//     (pool_max_conns=1 guarantees it) — the delete would block waiting for a
//     connection only it could release.
func TestDeleteCampaign_ParticipatesInAdvisoryLockProtocol(t *testing.T) {
	src, err := os.ReadFile("campaign_repo.go")
	require.NoError(t, err)

	const start = "func (r *CampaignRepo) retireCampaign("
	i := strings.Index(string(src), start)
	require.NotEqual(t, -1, i, "retireCampaign (the body behind DeleteCampaign and AbandonCampaign) not found; update this test if it was renamed")
	body := string(src)[i:]
	// Bound the body at the next top-level func so later methods cannot satisfy these
	// assertions on DeleteCampaign's behalf.
	if j := strings.Index(body[len(start):], "\nfunc "); j != -1 {
		body = body[:len(start)+j]
	}

	require.Contains(t, body, "pg_try_advisory_lock",
		"DeleteCampaign must take the campaign advisory lock: FOR UPDATE alone does not serialize it "+
			"against an in-flight toggle, which holds its claim across the platform call and no row lock at all.")
	// The TRY form, never the blocking one. This connection is already checked out of the
	// pool, so waiting here would pin a SECOND pooled connection for the length of the
	// winner's platform call (up to 45s) — a small burst against one campaign could then
	// exhaust the pool and stall unrelated requests and the readiness probe.
	require.NotContains(t, body, `"SELECT pg_advisory_lock(`,
		"DeleteCampaign must not BLOCK on the advisory lock; use pg_try_advisory_lock and return "+
			"ErrCampaignWriteInProgress so a loser never holds a pooled connection while it waits")
	require.Contains(t, body, "domain.ErrCampaignWriteInProgress",
		"a lost claim must surface as 409 retry-shortly, not as a 412 that would send a caller with "+
			"a perfectly current ETag off to refetch")
	require.Contains(t, body, "pg_advisory_unlock",
		"DeleteCampaign must release the advisory lock; a session lock left held strands every future "+
			"claim and delete for this campaign.")
	require.Contains(t, body, "conn.Begin(ctx)",
		"the delete transaction must begin on the connection already holding the advisory lock")
	require.NotContains(t, body, "r.db.Begin(",
		"beginning on the pool takes a SECOND connection while holding the lock, which self-deadlocks "+
			"on a saturated pool")
}

// TestAdoptCampaign_RefusesToRepointALiveBinding pins the one thing that separates
// adoption from an upsert.
//
// UpsertCampaign's conflict arm UPDATES: re-running a create for a (brief, platform)
// pair that already has a row is how a retried dispatch converges, and overwriting is
// correct there because the row being overwritten describes the same campaign this
// service is provisioning. Adoption is the opposite case — the caller names an
// ARBITRARY upstream campaign — so the same conflict arm would repoint an existing
// binding at a different campaign, and the one it used to name keeps spending with
// nothing in this service pointing at it. DO NOTHING turns that into zero rows, which
// the Go code classifies as domain.ErrConflict and the handler as a 409.
func TestAdoptCampaign_RefusesToRepointALiveBinding(t *testing.T) {
	q := normalizeWS(adoptCampaignQuery)
	upper := strings.ToUpper(q)

	require.Contains(t, upper, "DO NOTHING",
		"AdoptCampaign must DO NOTHING on conflict. DO UPDATE would repoint a live binding at a "+
			"different upstream campaign and orphan the one it used to name, which this service cannot "+
			"stop because it never deletes upstream.")
	require.NotContains(t, upper, "DO UPDATE",
		"AdoptCampaign must never take an updating conflict arm")
	require.Contains(t, upper, "RETURNING",
		"the insert must RETURN the stored row: the handler's conflict classification is 'no rows "+
			"came back', so without RETURNING a refused adoption is indistinguishable from a successful one")
	require.Contains(t, upper, "INSERT INTO CAMPAIGNS",
		"adoption creates a NEW binding row; it must not mutate an existing one")
}

// TestUpsertCampaignDoesNotRewriteCreatedBy pins the one property of the actor columns that
// SQL alone decides and no service-layer test can reach.
//
// A campaign row is INSERTed by ClaimCampaignDispatch, and upsertCampaignQuery's conflict arm
// FINALIZES that same claim: dispatchPlatform reaches an upsert only when the claim was won,
// and every !claimed branch returns first (reuse, reconcile, skip). So no orchestrator path
// takes this arm against a row some EARLIER dispatch created — a retry re-claims and re-stamps,
// and a re-dispatch after a soft delete inserts a fresh row outside the partial unique index.
//
// The assertion is therefore about the repository's contract rather than about today's caller.
// UpsertCampaign is a general-purpose method, and a future caller reaching this arm without a
// claim in front of it would, if created_by were in the SET list, rewrite the original author
// with whoever triggered the most recent write. That is precisely what updated_by is for, and
// precisely what created_by is not: under shared system accounts the ad platform cannot supply
// the original author, so once overwritten it is gone. Pinning it now costs one assertion;
// discovering it later costs the column.
//
// The mistake is a one-word edit (copying the neighbouring EXCLUDED lines) and produces no
// build error, no test failure elsewhere, and no wrong-looking data until someone asks who
// authorized a campaign months later. This package has no live-database harness in CI, so the
// assertion is against the SQL text.
//
// Note the asymmetry the third assertion below turns on. The reasoning above — "the claim
// INSERTed the row, so this arm only ever FINALIZES it" — is exactly why created_by can be
// safely OMITTED here: the claim already stamped it. That same fact makes omission the wrong
// answer for ran_on_system_account, which the claim does NOT stamp and cannot, since
// fromSystem is not known until the dispatcher resolves credentials after the claim is won.
// Omitting a column the INSERT arm would have written means it is never written on any real
// path. Hence: created_by absent, ran_on_system_account present but guarded.
func TestUpsertCampaignDoesNotRewriteCreatedBy(t *testing.T) {
	_, updateArm, found := strings.Cut(upsertCampaignQuery, "DO UPDATE SET")
	require.True(t, found, "upsertCampaignQuery has no DO UPDATE SET arm; if the statement was "+
		"restructured, update this test deliberately:\n%s", upsertCampaignQuery)

	assert.NotContains(t, updateArm, "created_by=",
		"created_by is assigned in the conflict arm: any caller reaching this arm without a "+
			"claim in front of it would overwrite the original author with whoever triggered "+
			"the latest write, and under system accounts nothing else records it")

	assert.Contains(t, normalizeWS(updateArm), "updated_by=COALESCE(EXCLUDED.updated_by, campaigns.updated_by)",
		"updated_by must move on the conflict arm, and must COALESCE: an unattributed "+
			"re-dispatch passes NULL, and writing that over a real actor turns "+
			"\"we know who\" into \"we do not\"")

	// ran_on_system_account is protected for a stronger reason still: it records which ad
	// account actually PAID for this campaign, at creation. But unlike created_by it must be
	// PRESENT in this arm, because this arm is the only one a real dispatch ever reaches —
	// ClaimCampaignDispatch has already INSERTed the row by the time the upsert runs, so the
	// INSERT arm is unreachable on the normal path and an absent column is never written at
	// all. This assertion previously demanded the column be ABSENT, and passed for the whole
	// period during which the value was silently discarded on every dispatch.
	//
	// So the guard is on the SHAPE of the assignment, not on its presence. It must be
	// conditional on the STORED value being NULL, which is what makes the write happen once
	// and never again. The two wrong shapes are a bare `=EXCLUDED.` copy (revises freely) and
	// the plausible-looking COALESCE on EXCLUDED, which is wrong here in a way it is not for
	// updated_by: a row holding FALSE ("ran on the project's own account") is not NULL, so a
	// later write carrying TRUE would still overwrite it. Both are pinned live by
	// TestLiveProvenanceIsWrittenOnceThenFrozen alongside
	// TestLiveClaimThenUpsertPersistsProvenance, which drives the real claim-then-upsert
	// sequence; this keeps the guard in the unit suite, which runs without a database.
	//
	// Asserted against the SET LIST ALONE, with SQL comments stripped. Two things would
	// otherwise defeat it, and neither is hypothetical — both were observed while writing
	// this test. The comment explaining the assignment necessarily names the column, so a
	// check over the raw text matches the PROSE and passes whatever the statement does. And
	// the RETURNING clause is `campaignCols`, which legitimately SELECTS the column, so a
	// check over the whole arm matches a READ and reports it as a write. Cutting at
	// RETURNING leaves only the assignments, which is what the guard is about.
	setList, _, cut := strings.Cut(stripSQLComments(updateArm), "RETURNING")
	require.True(t, cut, "upsertCampaignQuery's conflict arm has no RETURNING clause; if the "+
		"statement was restructured, update this test deliberately")

	assert.Contains(t, normalizeWS(setList),
		"ran_on_system_account=CASE WHEN campaigns.ran_on_system_account IS NULL "+
			"THEN EXCLUDED.ran_on_system_account ELSE campaigns.ran_on_system_account END",
		"ran_on_system_account must be assigned in the conflict arm, guarded on the STORED "+
			"value being NULL. Omitting it does NOT protect the column: a dispatch always "+
			"claims (INSERTing the row) before it upserts, so the INSERT arm never runs and "+
			"an absent column is never written at all. Guarding on the stored value is what "+
			"stamps the claim row once and freezes it — including a stored FALSE, which a "+
			"COALESCE on EXCLUDED would still let a later TRUE overwrite")
}

// TestCampaignWritesStampPlatformBoundAt pins where platform_bound_at (000048) is written. The
// deleted-campaign scope orders ownership by it, so a write that binds an upstream id without
// stamping it falls back to created_at — the claim time — and reopens the ordering it replaced.
//
// The conflict arm is the one a real dispatch takes (the claim INSERTed the row), and it must
// stamp only when the id CHANGES: the owning job re-upserts its finalized row with the same id,
// and re-stamping then would move its binding later than a takeover that really came after it.
func TestCampaignWritesStampPlatformBoundAt(t *testing.T) {
	insertArm, updateArm, found := strings.Cut(upsertCampaignQuery, "DO UPDATE SET")
	require.True(t, found, "upsertCampaignQuery has no DO UPDATE SET arm")
	assert.Contains(t, normalizeWS(insertArm),
		"CASE WHEN NULLIF($5::text, '') IS NOT NULL THEN clock_timestamp() END",
		"the INSERT arm must stamp a row it creates with an upstream id, and only then")

	setList, _, _ := strings.Cut(stripSQLComments(updateArm), "RETURNING")
	assert.Contains(t, normalizeWS(setList),
		"platform_bound_at=CASE WHEN NULLIF(EXCLUDED.platform_campaign_id, '') IS NOT NULL "+
			"AND EXCLUDED.platform_campaign_id IS DISTINCT FROM NULLIF(campaigns.platform_campaign_id, '') "+
			"THEN clock_timestamp() ELSE campaigns.platform_bound_at END",
		"the conflict arm must stamp when the write binds a new upstream id and keep the stamp otherwise")

	assert.Contains(t, normalizeWS(adoptCampaignQuery), "platform_bound_at) VALUES",
		"an adoption binds its id on INSERT and must stamp it")
	assert.Contains(t, normalizeWS(adoptCampaignQuery), "$9,$9,clock_timestamp())")
}

// stripSQLComments removes `-- ...` line comments so an assertion can be made about the
// STATEMENT rather than about the prose explaining it. Without it, a guard that forbids a
// column name is defeated by the comment that documents why the column is absent.
func stripSQLComments(sql string) string {
	var b strings.Builder
	for _, line := range strings.Split(sql, "\n") {
		if i := strings.Index(line, "--"); i != -1 {
			line = line[:i]
		}
		b.WriteString(line)
		b.WriteString("\n")
	}
	return b.String()
}

// TestClaimCampaignDispatchStampsBothActorColumns pins that the row's first INSERT sets
// updated_by alongside created_by, matching createBriefQuery's `$11,$11`.
//
// The two columns are written from the same placeholder, which is the point: at creation the
// author IS the last mover. Setting only created_by would leave a freshly claimed campaign
// with updated_by NULL, and NULL on that column already means "we never recorded who" — so a
// reader could not tell an untouched-since-creation campaign from one whose attribution was
// lost. The upsert that follows a successful claim takes the conflict arm and cannot repair
// it, because that arm only moves updated_by when it has a non-NULL actor to move.
func TestClaimCampaignDispatchStampsBothActorColumns(t *testing.T) {
	q := normalizeWS(claimCampaignDispatchQuery)
	require.Contains(t, q, "created_by, updated_by,",
		"the claim INSERT must name both actor columns:\n%s", claimCampaignDispatchQuery)
	assert.Contains(t, q, "$6, $6,",
		"both actor columns must be written from the SAME placeholder; two placeholders would "+
			"let a caller set them independently at creation time, when there is only one actor")
}

// TestDeleteCampaignStampsTheDeletingActor pins the actor on the soft delete.
//
// The row is KEPT on delete precisely because it may still point at a campaign spending real
// money upstream, so "who retired this" is a question actually asked of it later. Leave
// updated_by alone and the answer is whoever last EDITED the campaign — worse than NULL,
// because it reads as knowledge and names the wrong person. COALESCE for the usual reason:
// an unauthenticated delete records nothing rather than erasing the actor we do know.
func TestDeleteCampaignStampsTheDeletingActor(t *testing.T) {
	q := normalizeWS(deleteCampaignQuery)
	assert.Contains(t, q, "updated_by=COALESCE($2, updated_by)",
		"the soft delete must stamp updated_by, and must COALESCE so an unattributed delete "+
			"does not clear a known actor:\n%s", deleteCampaignQuery)
}

// campaignColumnOrder mirrors campaignCols, in order. Same contract as briefColumnOrder:
// changing one of campaignCols / scanCampaign's destination list without the other is a
// silent data-corruption bug, and this constant makes the third edit deliberate.
var campaignColumnOrder = []string{
	"id", "project_id", "brief_id", "job_id", "platform", "variant", "slot_version", "platform_campaign_id",
	"campaign_name", "status", "budget_amount", "budget_type", "start_date", "end_date",
	"config_snapshot", "result", "version", "created_by", "updated_by", "ran_on_system_account",
	"created_at", "updated_at", "max_cpc_bid", "bidding_strategy",
	"funnel_stage", "tactic",
}

// fakeCampaignRow is a pgx.Row handing scanCampaign a fixed, positionally ordered result set.
// Separate from brief_repo_test.go's fakeRow because the diagnostics name the campaign column
// at each index.
type fakeCampaignRow struct{ vals []any }

func (r fakeCampaignRow) Scan(dest ...any) error {
	if len(dest) != len(r.vals) {
		return fmt.Errorf("scanCampaign requested %d destinations, row has %d columns: the "+
			"destination list and campaignCols have drifted apart", len(dest), len(r.vals))
	}
	for i, d := range dest {
		if r.vals[i] == nil {
			continue // leave the destination at its zero value, as a SQL NULL would
		}
		dv := reflect.ValueOf(d).Elem()
		sv := reflect.ValueOf(r.vals[i])
		if !sv.Type().AssignableTo(dv.Type()) {
			return fmt.Errorf("column %d (%s): cannot scan %s into %s — the destination at this "+
				"position does not match the column campaignCols selects there",
				i, campaignColumnOrder[i], sv.Type(), dv.Type())
		}
		dv.Set(sv)
	}
	return nil
}

// TestCampaignCols_MatchesTheDeclaredOrder proves the SELECT list is what campaignColumnOrder
// says. On its own it says nothing about scanCampaign — that is what the next test is for.
func TestCampaignCols_MatchesTheDeclaredOrder(t *testing.T) {
	var got []string
	for _, c := range strings.Split(normalizeWS(campaignCols), ",") {
		c = strings.TrimSpace(c)
		if i := strings.Index(c, "::"); i != -1 { // id::text and friends
			c = c[:i]
		}
		got = append(got, c)
	}
	require.Equal(t, campaignColumnOrder, got,
		"campaignCols and campaignColumnOrder disagree; if a column moved, move it in "+
			"scanCampaign's destination list too")
}

// TestScanCampaign_MapsEachColumnToItsField drives the real scanCampaign and asserts every
// column lands on the right field.
//
// The two actor columns are both JSONB and the two timestamps are both time.Time, so a
// destination-order swap inside scanCampaign cannot fail at the type level: created_by and
// updated_by would simply trade places and every existing test would stay green while the
// audit trail named the wrong person on every campaign in the database. Distinct values per
// column are what make the swap visible.
func TestScanCampaign_MapsEachColumnToItsField(t *testing.T) {
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	updated := time.Date(2026, 6, 7, 8, 9, 10, 0, time.UTC)
	start := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	jobID, pcID, budgetType := "j1", "gads-123", "daily"
	amount := 250.5
	ranOnSystem := true
	bid := 1.75
	biddingStrategy := "manual"
	funnelStage, tactic := "lower", "retargeting"

	c, err := scanCampaign(fakeCampaignRow{vals: []any{
		"c1", "cncf", "b1", &jobID, "google-ads", "demand-gen", 3, &pcID, "Spring launch", "created",
		&amount, &budgetType, &start, &end,
		json.RawMessage(`{"cfg":1}`), json.RawMessage(`{"res":2}`), int64(9),
		[]byte(`{"email":"ada@lf.dev"}`), []byte(`{"email":"grace@lf.dev"}`), &ranOnSystem,
		created, updated, &bid, &biddingStrategy,
		&funnelStage, &tactic,
	}})
	require.NoError(t, err)
	require.NotNil(t, c.BiddingStrategy)
	assert.Equal(t, model.BiddingManual, *c.BiddingStrategy)
	// funnel_stage and tactic (000054) are both nullable text, so a destination swap would scan
	// cleanly; distinct values are what make it visible.
	require.NotNil(t, c.FunnelStage)
	assert.Equal(t, model.FunnelStageLower, *c.FunnelStage)
	require.NotNil(t, c.Tactic)
	assert.Equal(t, model.TacticRetargeting, *c.Tactic)

	assert.Equal(t, "c1", c.ID)
	// max_cpc_bid (000039) and budget_amount are both *float64, so a destination swap would
	// scan cleanly; distinct values (1.75 vs 250.5) are what make it visible.
	require.NotNil(t, c.MaxCPCBid)
	assert.InDelta(t, 1.75, *c.MaxCPCBid, 0.000001)
	assert.Equal(t, "cncf", c.ProjectID)
	assert.Equal(t, "b1", c.BriefID)
	require.NotNil(t, c.JobID)
	assert.Equal(t, "j1", *c.JobID)
	assert.Equal(t, model.ProviderGoogleAds, c.Platform)
	// The variant round-trips as its own field rather than being folded into Platform —
	// (brief, platform, variant) is the slot key, so losing it here would let a Demand Gen
	// campaign read back as the Search one.
	assert.Equal(t, "demand-gen", c.Variant)
	// slot_version (3) and version (9) are both integers counting different things, so a
	// destination swap would scan cleanly. Distinct values are what catch it.
	assert.Equal(t, 3, c.SlotVersion)
	assert.Equal(t, "gads-123", c.PlatformCampaignID)
	assert.Equal(t, "Spring launch", c.CampaignName)
	assert.Equal(t, "created", c.Status)
	require.NotNil(t, c.BudgetAmount)
	assert.InDelta(t, 250.5, *c.BudgetAmount, 0.0001)
	require.NotNil(t, c.BudgetType)
	assert.Equal(t, model.BudgetType("daily"), *c.BudgetType)
	assert.Equal(t, &start, c.StartDate)
	assert.Equal(t, &end, c.EndDate)
	assert.JSONEq(t, `{"cfg":1}`, string(c.ConfigSnapshot))
	assert.JSONEq(t, `{"res":2}`, string(c.Result))
	assert.Equal(t, int64(9), c.Version)
	assert.Equal(t, created, c.CreatedAt)
	assert.Equal(t, updated, c.UpdatedAt)

	// The pair the type system cannot separate. Distinct emails are the only thing standing
	// between a swapped destination list and a silently inverted audit trail.
	require.NotNil(t, c.CreatedBy)
	assert.Equal(t, "ada@lf.dev", c.CreatedBy.Email,
		"created_by must come from the 16th column; a swap with updated_by would attribute "+
			"every campaign to whoever last touched it")
	require.NotNil(t, c.UpdatedBy)
	assert.Equal(t, "grace@lf.dev", c.UpdatedBy.Email)

	// ran_on_system_account sits between updated_by and created_at, and it is the one
	// column whose value decides whether this campaign's spend is billed to the LF. A
	// destination-order slip here reads a timestamp into it (a type error, caught) or —
	// the case worth testing — leaves it on the wrong side of the actor pair.
	require.NotNil(t, c.RanOnSystemAccount,
		"a non-NULL ran_on_system_account must survive the scan; nil would downgrade a known "+
			"fact to \"unknown\" and drop the campaign out of system-account spend reporting")
	assert.True(t, *c.RanOnSystemAccount)
}

// TestScanCampaign_NullActorsDecodeToNil pins that a NULL actor column is an ordinary value,
// not an error. Both columns are nullable by migration 000016 and every row written before it
// has both NULL, so a scan that failed here would make every pre-migration campaign unreadable.
func TestScanCampaign_NullActorsDecodeToNil(t *testing.T) {
	c, err := scanCampaign(fakeCampaignRow{vals: []any{
		"c1", "cncf", "b1", nil, "google-ads", "default", 1, nil, "n", "created",
		nil, nil, nil, nil, nil, nil, int64(1),
		nil, nil, nil, time.Time{}, time.Time{}, nil, nil,
		nil, nil,
	}})
	require.NoError(t, err)
	// A NULL max_cpc_bid means "never set through update-campaign-bid", which is nil.
	assert.Nil(t, c.MaxCPCBid)
	assert.Nil(t, c.CreatedBy, "a NULL created_by means \"not recorded\", which is nil, not an error")
	assert.Nil(t, c.UpdatedBy)
	// The other nullable columns travel the same path and must not be invented either.
	assert.Nil(t, c.JobID)
	assert.Empty(t, c.PlatformCampaignID)
	assert.Nil(t, c.BudgetType)
	// A NULL ran_on_system_account must stay nil rather than decoding to false. NULL is
	// reached two ways — rows written before migration 000027, and any write that cannot
	// know the answer, such as AdoptCampaign — and false is a POSITIVE claim ("ran on the
	// project's own account") that would silently move LF-funded campaigns out of
	// system-account spend. nil means "not recorded"; the two are not the same.
	assert.Nil(t, c.RanOnSystemAccount,
		"a NULL ran_on_system_account means \"provenance not recorded\" — decoding it to "+
			"false would fabricate a fact about who paid")
}

// TestScanCampaign_MalformedActorJSONIsAnError pins that undecodable actor JSON FAILS the scan
// rather than yielding a zero actor.
//
// The column is JSONB, so Postgres will not store a non-JSON value — but it will happily store
// a JSON value of the wrong SHAPE (an array, a bare string) if some future writer marshals the
// wrong thing. Swallowing that would hand callers a campaign whose CreatedBy is silently nil,
// i.e. indistinguishable from "not recorded", which is exactly the confusion the NULL semantics
// exist to avoid. The error names the column so the bad writer is findable.
func TestScanCampaign_MalformedActorJSONIsAnError(t *testing.T) {
	base := func(createdBy, updatedBy []byte) []any {
		return []any{
			"c1", "cncf", "b1", nil, "google-ads", "default", 1, nil, "n", "created",
			nil, nil, nil, nil, nil, nil, int64(1),
			createdBy, updatedBy, nil, time.Time{}, time.Time{}, nil, nil,
			nil, nil,
		}
	}
	_, err := scanCampaign(fakeCampaignRow{vals: base([]byte(`["not","an","actor"]`), nil)})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "created_by",
		"the error must name the column so the writer that stored the wrong shape is findable")

	_, err = scanCampaign(fakeCampaignRow{vals: base(nil, []byte(`"grace"`))})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "updated_by")
}

// TestMigration000016_AddsCampaignActorColumns is the campaigns-side counterpart of
// TestMigration000015_AddsBriefActorColumns, and it exists for the same reason: every
// statement above that names created_by or updated_by on campaigns compiles against
// columns this migration is the ONLY thing that creates. A migration edited to add just
// one of the pair leaves the scan and the upsert failing at runtime on the other, with
// nothing in this package objecting first.
//
// It also pins the table. 000015 and 000016 are near-identical files touching different
// tables; a copy-paste that leaves ALTER TABLE campaign_briefs here would apply cleanly,
// be a no-op (000015 already added those columns IF NOT EXISTS), and leave campaigns
// without the columns the repository writes to.
func TestMigration000016_AddsCampaignActorColumns(t *testing.T) {
	up, err := fs.ReadFile(migrations.FS, "000016_campaign_actor_columns.up.sql")
	require.NoError(t, err)
	upSQL := normalizeWS(string(up))

	require.Contains(t, upSQL, "ALTER TABLE campaigns",
		"migration 000016 must alter campaigns; campaign_briefs got its columns in 000015")
	require.NotContains(t, upSQL, "ALTER TABLE campaign_briefs",
		"000016 alters campaign_briefs, which is 000015's table — a copy-paste that keeps the "+
			"sibling's target applies cleanly as a no-op and leaves campaigns without the columns")
	for _, col := range []string{"created_by", "updated_by"} {
		require.Regexp(t, regexp.MustCompile(`(?i)ADD COLUMN IF NOT EXISTS `+col+` JSONB`), upSQL,
			"000016 does not add %s as JSONB. marshalActor writes a JSONB document, matching "+
				"connections/campaign_audiences/campaign_briefs; a text column would round-trip "+
				"but lose the ability to query into the actor.", col)
	}
	// NOT NULL would be unrunnable, not merely strict: every campaign row that predates
	// this migration has no actor to backfill, so the ALTER would fail outright on any
	// deployed database. Nullability is load-bearing, and nothing else asserts it.
	require.NotRegexp(t, regexp.MustCompile(`(?i)(created_by|updated_by) JSONB[^,]*NOT NULL`), upSQL,
		"000016 declares an actor column NOT NULL; pre-existing campaign rows have no actor "+
			"to backfill, so the migration cannot run on a deployed database")

	down, err := fs.ReadFile(migrations.FS, "000016_campaign_actor_columns.down.sql")
	require.NoError(t, err)
	downSQL := normalizeWS(string(down))
	require.Contains(t, downSQL, "ALTER TABLE campaigns",
		"the down migration must drop from campaigns, the table the up migration altered")
	for _, col := range []string{"created_by", "updated_by"} {
		require.Regexp(t, regexp.MustCompile(`(?i)DROP COLUMN IF EXISTS `+col), downSQL,
			"down migration leaves %s behind, so a down-then-up cycle hits an already-present "+
				"column and the pair drift apart", col)
	}
}

// TestLockAdoptBriefQuery_IsProjectScoped pins the lock query's tenant isolation:
// if a brief exists but belongs to another project, the lock must return no rows,
// and the caller must get ErrStaleApproval (the existing sentinel for "brief not found"),
// not a success path. This prevents adoption attempts against briefs from other projects.
func TestLockAdoptBriefQuery_IsProjectScoped(t *testing.T) {
	q := normalizeWS(lockAdoptBriefQuery)
	upper := strings.ToUpper(q)

	require.Contains(t, upper, "AND PROJECT_ID",
		"lockAdoptBriefQuery must scope by project_id for tenant isolation: "+
			"a brief from another project must not be adopted")
	require.Contains(t, upper, "FOR UPDATE",
		"the lock must use FOR UPDATE to serialize concurrent mutations")
}

// TestBriefRowLocks_AreProjectScoped pins every SELECT ... FOR UPDATE on campaign_briefs to the
// caller's project (#534, the #165 audit's hardening). Each runs after a project-scoped read
// today; the project_id term means a future caller that skipped that read still cannot take a
// lock on, and then write under, another project's brief.
func TestBriefRowLocks_AreProjectScoped(t *testing.T) {
	for name, q := range map[string]string{
		"lockAdoptBriefQuery":          lockAdoptBriefQuery,
		"lockBriefForAssetWriteQuery":  lockBriefForAssetWriteQuery,
		"lockBriefRowForReplaceQuery":  lockBriefRowForReplaceQuery,
		"lockApprovedBriefForJobQuery": lockApprovedBriefForJobQuery,
	} {
		t.Run(name, func(t *testing.T) {
			upper := strings.ToUpper(normalizeWS(q))
			require.Contains(t, upper, "FROM CAMPAIGN_BRIEFS", "%s must lock the brief row", name)
			require.Contains(t, upper, "FOR UPDATE", "%s must take a row lock", name)
			require.Regexp(t, regexp.MustCompile(`WHERE ID = \$\d+ AND PROJECT_ID = \$\d+`), upper,
				"%s must key the brief lock on (id, project_id), never id alone", name)
		})
	}
}

func TestListProjectPlatformMonitorCampaignIDs_UsesOneScopedSnapshot(t *testing.T) {
	q := normalizeWS(listProjectPlatformMonitorCampaignIDsQuery)
	require.Contains(t, q, "c.project_id=$1 AND c.platform=$2")
	require.Contains(t, q, "c.platform_campaign_id IS NOT NULL AND c.platform_campaign_id <> ''")
	require.Contains(t, q, "(c.status <> 'deleted' OR "+normalizeWS(monitorCampaignNotTakenOver)+")",
		"live and eligible deleted bindings must be evaluated in the same statement snapshot")
	require.Equal(t, 1, strings.Count(q, "SELECT DISTINCT"))
	require.Contains(t, q, "SELECT DISTINCT c.platform_campaign_id, c.result")
}

func TestMigration000049_IndexesAllBindingHistoryConcurrently(t *testing.T) {
	for _, tc := range []struct {
		file string
		want string
	}{
		{"000049_campaigns_platform_campaign_history.up.sql", "CREATE INDEX CONCURRENTLY idx_campaigns_platform_campaign_history ON campaigns (platform, platform_campaign_id);"},
		{"000049_campaigns_platform_campaign_history.down.sql", "DROP INDEX CONCURRENTLY IF EXISTS idx_campaigns_platform_campaign_history;"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			data, err := fs.ReadFile(migrations.FS, tc.file)
			require.NoError(t, err)
			sql := regexp.MustCompile(`(?m)--.*$`).ReplaceAllString(string(data), "")
			require.Equal(t, tc.want, normalizeWS(sql),
				"one concurrent statement; all statuses; non-unique; no silent invalid-index reuse")
		})
	}
}
