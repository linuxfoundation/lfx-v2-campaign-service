// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/indexer"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// fakeJobRepo records job status transitions.
type fakeJobRepo struct {
	mu             sync.Mutex
	jobs           map[string]*model.CampaignJob
	counter        int
	failStuckCalls int
	// pruneCalls counts PruneTerminalJobs calls, and pruneOlderThan/pruneLimit record the
	// arguments of the LAST one, so a test can assert the sweeper passes the configured
	// window through rather than silently substituting its own.
	pruneCalls     int
	pruneOlderThan time.Duration
	pruneLimit     int
}

func newFakeJobRepo() *fakeJobRepo { return &fakeJobRepo{jobs: map[string]*model.CampaignJob{}} }

func (r *fakeJobRepo) CreateJob(_ context.Context, briefID string) (*model.CampaignJob, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.createLocked(briefID)
}

// createLocked inserts a queued job. Caller must hold r.mu.
func (r *fakeJobRepo) createLocked(briefID string) (*model.CampaignJob, error) {
	r.counter++
	id := "job-" + string(rune('a'+r.counter))
	j := &model.CampaignJob{ID: id, BriefID: briefID, Status: model.JobQueued}
	r.jobs[id] = j
	return j, nil
}

// CreateJobForApprovedBrief mirrors the unconditional create for the orchestrator
// tests (which don't wire a brief store, so the approval guard is exercised
// separately by the brief-service TOCTOU test with its own version-aware fake).
func (r *fakeJobRepo) CreateJobForApprovedBrief(_ context.Context, _, briefID string, _ int64) (*model.CampaignJob, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.createLocked(briefID)
}

func (r *fakeJobRepo) GetJob(_ context.Context, _, id string) (*model.CampaignJob, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	j, ok := r.jobs[id]
	if !ok {
		return nil, errors.New("not found")
	}
	// Return a snapshot so callers don't race with concurrent UpdateJobStatus.
	cp := *j
	return &cp, nil
}

func (r *fakeJobRepo) UpdateJobStatus(_ context.Context, id string, status model.JobStatus, result []byte, jobErr string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	j := r.jobs[id]
	j.Status = status
	j.Result = result
	j.Error = jobErr
	return nil
}

func (r *fakeJobRepo) failStuckCallCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.failStuckCalls
}

func (r *fakeJobRepo) FailStuckJobs(_ context.Context, jobErr string) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failStuckCalls++
	var n int64
	for _, j := range r.jobs {
		if j.Status == model.JobQueued || j.Status == model.JobRunning {
			j.Status = model.JobFailed
			j.Error = jobErr
			n++
		}
	}
	return n, nil
}

func (r *fakeJobRepo) pruneCallCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pruneCalls
}

func (r *fakeJobRepo) lastPruneArgs() (time.Duration, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pruneOlderThan, r.pruneLimit
}

// PruneTerminalJobs mirrors the real repo's CONTRACT, not just its signature: it deletes only
// jobs whose status is terminal and whose UpdatedAt is older than the window, and it honours
// the batch bound. A stub that deleted everything (or nothing) would let a broken sweeper pass
// — the point of these tests is that the wrong rows are not removed.
func (r *fakeJobRepo) PruneTerminalJobs(_ context.Context, olderThan time.Duration, limit int) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneCalls++
	r.pruneOlderThan = olderThan
	r.pruneLimit = limit
	if olderThan <= 0 {
		olderThan = 180 * 24 * time.Hour
	}
	if limit <= 0 {
		limit = 1000
	}
	cutoff := time.Now().Add(-olderThan)
	// Delete in a deterministic order so the batch bound is testable: map iteration order is
	// randomised, so an unordered stub would drop an arbitrary subset under a LIMIT.
	ids := make([]string, 0, len(r.jobs))
	for id := range r.jobs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var n int64
	for _, id := range ids {
		if n >= int64(limit) {
			break
		}
		j := r.jobs[id]
		if !j.Status.Terminal() || !j.UpdatedAt.Before(cutoff) {
			continue
		}
		delete(r.jobs, id)
		n++
	}
	return n, nil
}

// fakeCampaignRepo records upserted campaigns and simulates the claim table.
type fakeCampaignRepo struct {
	mu       sync.Mutex
	upserted []*model.Campaign
	// adopted records campaigns bound via AdoptCampaign, kept separate from upserted so a
	// test can tell "bound an existing upstream campaign" from "wrote one we created".
	adopted []*model.Campaign
	// indexPayloads records the co-committed index messages, so a test can assert a campaign is
	// indexed rather than only persisted.
	indexPayloads [][]byte
	// scopeIDs pins the project's campaign scope directly, for tests that need a specific
	// scope (or an EMPTY one) without dispatching campaigns to produce it. nil means "derive
	// it from the campaigns this fake holds".
	scopeIDs []string
	// deletedScopeIDs pins the project's soft-deleted scope (ListProjectPlatformDeletedCampaignIDs)
	// the same way, with provenance from scopeResults; deletedScopeErr makes it fail. nil derives
	// it from the held campaigns whose Status is "deleted".
	deletedScopeIDs []string
	deletedScopeErr error
	// resolveErr forces ResolvePlatformCampaign to fail, for the error-mapping case.
	resolveErr error
	// scopeResults pins the provenance blob for a scopeIDs entry, so a test can exercise the
	// adapter's creation-customer filter without dispatching a real campaign.
	scopeResults map[string]json.RawMessage
	// recent backs ListRecentProjectPlatformCampaigns (the HubSpot email monitor's scope), in
	// the newest-first order the real query returns; recentErr makes it fail and recentLimits
	// records every limit it was called with.
	recent       []*model.Campaign
	recentErr    error
	recentLimits []int
	// scopeErr makes the scope lookup fail, so a test can assert the read does not fall back
	// to an unscoped platform call when the scope cannot be established.
	scopeErr error
	// recordedProjects backs RecordedCampaignOwners (the account-wide monitor's row labels, #672)
	// with one owner per id and no provenance; recordedOwners, when set, is returned as is, in
	// order; recordedErr makes it fail.
	recordedProjects map[string]string
	recordedOwners   []model.RecordedCampaignOwner
	recordedErr      error
	// existing maps briefID+"|"+platform to a pre-existing campaign, letting a
	// test simulate a brief already dispatched to a platform (idempotency guard).
	existing map[string]*model.Campaign
	// deletedSlotVersions maps a slotKey to the highest slot version a soft-deleted row on that
	// slot held. Those rows are invisible to every read except MaxSlotVersion, as in Postgres.
	deletedSlotVersions map[string]int
	// afterSlotRead, when set, runs right after GetCampaignByPlatformWithMaxSlotVersion has
	// read, to land a concurrent request's claim between that read and this one's claim.
	afterSlotRead func()
	// beforeSlotRead, when set, runs as GetCampaignByPlatformWithMaxSlotVersion starts: it stands
	// in for a concurrent request whose write lands just before this request reads the slot.
	beforeSlotRead func()
	// adoptBriefVersion, when non-zero, is the brief version AdoptCampaign's locked re-read
	// would find. A mismatch against the caller's expectedVersion is ErrStaleApproval.
	adoptBriefVersion int64
	// byPlatformErr, when set, is returned by GetCampaignByPlatform to simulate a
	// transient lookup failure.
	byPlatformErr error
	// finishedJobs names the jobs ReclaimRetainedPartial treats as finished (#898); any other job
	// is still queued or running, so its row is never reclaimed. reclaims and reservations record
	// the calls; reserveErr, when set, is what ReserveDispatchCampaign returns.
	finishedJobs map[string]bool
	reclaims     []string
	reservations []string
	reserveErr   error
	// claimErr, when set, is returned by ClaimCampaignDispatch.
	claimErr error
	// byID, when set, backs GetCampaign so a test can drive the service's campaign-scoped
	// handlers (e.g. the status toggle) which look a campaign up by its own id.
	byID map[string]*model.Campaign
	// claimVersionErr, when set, is returned by ClaimCampaignVersion.
	claimVersionErr error
	// superseded holds a slot's EARLIER live campaigns, keyed slotVersionKey, once a later
	// slot version has been claimed on top of them. `existing` always holds the LATEST, which
	// is what GetCampaignByPlatform returns, so the many single-campaign fixtures are unchanged.
	superseded map[string]*model.Campaign
	// claimSlotVersions records the slotVersion argument of every ClaimCampaignDispatch call.
	claimSlotVersions []int
	// claimActors records the `by` argument of every ClaimCampaignDispatch call, so a
	// test can assert the DISPATCHING actor reached the claim INSERT — which is the
	// only INSERT this row ever gets — rather than only checking the model field.
	claimActors []*model.Actor
}

func (r *fakeCampaignRepo) GetCampaign(_ context.Context, _, _, campaignID string) (*model.Campaign, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.byID[campaignID]; ok {
		cp := *c
		return &cp, nil
	}
	return nil, errors.New("unused")
}

// ListRecentProjectPlatformCampaigns serves `recent`, already newest first, truncated to limit
// exactly as the SQL's LIMIT would.
func (r *fakeCampaignRepo) ListRecentProjectPlatformCampaigns(_ context.Context, _ string, _ model.Provider, limit int) ([]*model.Campaign, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recentLimits = append(r.recentLimits, limit)
	if r.recentErr != nil {
		return nil, r.recentErr
	}
	out := make([]*model.Campaign, 0, len(r.recent))
	for i, c := range r.recent {
		if i >= limit {
			break
		}
		cp := *c
		out = append(out, &cp)
	}
	return out, nil
}

// ListProjectPlatformCampaignIDs mirrors the SQL: the project's own live campaigns on one
// platform, across every brief, excluding rows with no upstream id yet. scopeIDs lets a test
// pin the scope directly; otherwise it is derived from the campaigns the fake holds, so a test
// that dispatches a campaign automatically has it in scope.
//
// The row's Result travels with each id, as the real query now selects it: it carries the
// creating customer, which the adapter matches against the connection's current one.
func (r *fakeCampaignRepo) ListProjectPlatformCampaignIDs(_ context.Context, projectID string, platform model.Provider) ([]model.ProjectCampaignScope, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.scopeErr != nil {
		return nil, r.scopeErr
	}
	if r.scopeIDs != nil {
		out := make([]model.ProjectCampaignScope, 0, len(r.scopeIDs))
		for _, id := range r.scopeIDs {
			out = append(out, model.ProjectCampaignScope{PlatformCampaignID: id, Result: r.scopeResults[id]})
		}
		return out, nil
	}
	out := make([]model.ProjectCampaignScope, 0)
	seen := map[string]bool{}
	for _, c := range append(append([]*model.Campaign{}, r.upserted...), r.adopted...) {
		if c == nil || c.ProjectID != projectID || c.Platform != platform || c.Status == "deleted" {
			continue
		}
		if c.PlatformCampaignID == "" || seen[c.PlatformCampaignID] {
			continue
		}
		seen[c.PlatformCampaignID] = true
		out = append(out, model.ProjectCampaignScope{PlatformCampaignID: c.PlatformCampaignID, Result: c.Result})
	}
	return out, nil
}

// ListProjectPlatformDeletedCampaignIDs mirrors its SQL: ListProjectPlatformCampaignIDs above for
// the project's soft-deleted rows only.
func (r *fakeCampaignRepo) ListProjectPlatformDeletedCampaignIDs(_ context.Context, projectID string, platform model.Provider) ([]model.ProjectCampaignScope, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.deletedScopeErr != nil {
		return nil, r.deletedScopeErr
	}
	if r.deletedScopeIDs != nil {
		out := make([]model.ProjectCampaignScope, 0, len(r.deletedScopeIDs))
		for _, id := range r.deletedScopeIDs {
			out = append(out, model.ProjectCampaignScope{PlatformCampaignID: id, Result: r.scopeResults[id]})
		}
		return out, nil
	}
	out := make([]model.ProjectCampaignScope, 0)
	held := append(append([]*model.Campaign{}, r.upserted...), r.adopted...)
	// The SQL's NOT EXISTS: an id another project holds live is that project's campaign.
	liveElsewhere := map[string]bool{}
	for _, c := range held {
		if c != nil && c.ProjectID != projectID && c.Platform == platform && c.Status != "deleted" {
			liveElsewhere[c.PlatformCampaignID] = true
		}
	}
	seen := map[string]bool{}
	for _, c := range held {
		if c == nil || c.ProjectID != projectID || c.Platform != platform || c.Status != "deleted" {
			continue
		}
		if c.PlatformCampaignID == "" || seen[c.PlatformCampaignID] || liveElsewhere[c.PlatformCampaignID] {
			continue
		}
		seen[c.PlatformCampaignID] = true
		out = append(out, model.ProjectCampaignScope{PlatformCampaignID: c.PlatformCampaignID, Result: c.Result})
	}
	return out, nil
}

func (r *fakeCampaignRepo) RecordedCampaignOwners(_ context.Context, _ model.Provider, ids []string) ([]model.RecordedCampaignOwner, error) {
	if r.recordedErr != nil {
		return nil, r.recordedErr
	}
	if r.recordedOwners != nil {
		return r.recordedOwners, nil
	}
	out := make([]model.RecordedCampaignOwner, 0, len(ids))
	for _, id := range ids {
		if p, ok := r.recordedProjects[id]; ok {
			out = append(out, model.RecordedCampaignOwner{ProjectCampaignScope: model.ProjectCampaignScope{PlatformCampaignID: id}, ProjectID: p})
		}
	}
	return out, nil
}

func (r *fakeCampaignRepo) ListProjectPlatformMonitorCampaignIDs(ctx context.Context, projectID string, platform model.Provider) ([]model.ProjectCampaignScope, error) {
	live, err := r.ListProjectPlatformCampaignIDs(ctx, projectID, platform)
	if err != nil {
		return nil, err
	}
	deleted, err := r.ListProjectPlatformDeletedCampaignIDs(ctx, projectID, platform)
	if err != nil {
		return nil, err
	}
	return append(live, deleted...), nil
}

// ResolvePlatformCampaign mirrors the real query rather than returning canned refs: it filters
// on the same four predicates (project, platform, upstream id, not-deleted) and returns EVERY
// match. That matters because the behaviour under test is what the service does with an
// ambiguous or empty answer, and a fake that could only ever return one row would make the
// multi-match refusal untestable.
//
// Deliberately NOT deduplicated, unlike ListProjectPlatformCampaignIDs above. That method
// answers "which upstream campaigns does this project own", where a repeated id is noise; this
// one answers "which of MY rows is this upstream id", where a repeated id is the whole finding.
func (r *fakeCampaignRepo) ResolvePlatformCampaign(_ context.Context, projectID string, platform model.Provider, platformCampaignID string) ([]model.LocalCampaignRef, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.resolveErr != nil {
		return nil, r.resolveErr
	}
	out := make([]model.LocalCampaignRef, 0)
	for _, c := range append(append([]*model.Campaign{}, r.upserted...), r.adopted...) {
		if c == nil || c.ProjectID != projectID || c.Platform != platform || c.Status == "deleted" {
			continue
		}
		if c.PlatformCampaignID == "" || c.PlatformCampaignID != platformCampaignID {
			continue
		}
		out = append(out, model.LocalCampaignRef{CampaignID: c.ID, BriefID: c.BriefID})
	}
	return out, nil
}

// ListCampaignsForBrief mirrors the real query's semantics rather than merely satisfying the
// interface: it excludes soft-deleted rows and returns the SAME (platform, variant) ordering
// the SQL guarantees. A fake that returned insertion order would let a brief-metrics test
// pass against a handler that had stopped depending on a stable order — which is the whole
// contract the ORDER BY exists to provide.
func (r *fakeCampaignRepo) ListCampaignsForBrief(_ context.Context, projectID, briefID string) ([]*model.Campaign, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*model.Campaign, 0)
	seen := make(map[string]bool)
	for _, c := range append(append([]*model.Campaign{}, r.upserted...), r.adopted...) {
		if c == nil || c.BriefID != briefID || c.ProjectID != projectID || c.Status == "deleted" || seen[c.ID] {
			continue
		}
		seen[c.ID] = true
		out = append(out, c)
	}
	for _, c := range r.existing {
		if c == nil || c.BriefID != briefID || c.ProjectID != projectID || c.Status == "deleted" || seen[c.ID] {
			continue
		}
		seen[c.ID] = true
		out = append(out, c)
	}
	// byID too: it is what the campaign-scoped handler tests populate, and a brief-wide read
	// that could not see those rows would report every such brief as empty — the fake would
	// then be answering a different question than the repository it stands in for.
	for _, c := range r.byID {
		if c == nil || c.BriefID != briefID || c.ProjectID != projectID || c.Status == "deleted" || seen[c.ID] {
			continue
		}
		seen[c.ID] = true
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Platform != out[j].Platform {
			return out[i].Platform < out[j].Platform
		}
		return out[i].Variant < out[j].Variant
	})
	return out, nil
}

func (r *fakeCampaignRepo) GetCampaignByPlatform(_ context.Context, _ string, briefID string, platform model.Provider, variant string) (*model.Campaign, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.latestLiveLocked(briefID, platform, variant)
}

func (r *fakeCampaignRepo) latestLiveLocked(briefID string, platform model.Provider, variant string) (*model.Campaign, error) {
	if r.byPlatformErr != nil {
		return nil, r.byPlatformErr
	}
	// The real slot key is (brief, platform, VARIANT) — migration 000022. This fake ignored
	// the variant and keyed on (brief, platform) alone, which made EVERY variant look
	// occupied once any one of them was: a Demand Gen adoption onto a brief holding a Search
	// campaign was reported as a conflict the real repository would have accepted. A fake
	// that does not model the constraint hides the bug the constraint exists to catch.
	//
	// Keys may be written either way. The variant-qualified form is preferred; the bare
	// (brief, platform) form is accepted as meaning the DEFAULT slot, so the many existing
	// single-variant fixtures keep working without being rewritten.
	if c, ok := r.existing[slotKey(briefID, platform, variant)]; ok {
		return c, nil
	}
	if c, ok := r.existing[legacySlotKey(briefID, platform)]; ok && model.NormalizeVariant(variant) == model.VariantDefault {
		return c, nil
	}
	return nil, domain.ErrNotFound
}

// ClaimCampaignDispatch simulates INSERT ... ON CONFLICT DO NOTHING: if an entry
// for (brief, platform) already exists it's a conflict (not claimed) returning
// the existing row; otherwise it inserts a pending placeholder and claims.
// storeRow writes a campaign under its variant-qualified slot key, and ALSO under the bare
// (brief, platform) key when it occupies the DEFAULT slot.
//
// The dual write is for the TESTS, not the schema: many assertions read a row back as
// existing["b1|linkedin-ads"], and those fixtures are single-variant, so the two keys name
// the same row. Writing only the qualified form would break them for a reason unrelated to
// what they assert. Writes are still keyed correctly — a demand-gen row never lands on the
// bare key, so it cannot be mistaken for a Search row.
// GetCampaignByPlatformWithMaxSlotVersion mirrors the real single statement: the latest live
// row and every version the slot has used — live (existing, upserted) or soft-deleted
// (deletedSlotVersions) — read under ONE lock, as Postgres reads them from one snapshot.
// afterSlotRead then runs, standing in for a concurrent request whose claim lands right after.
func (r *fakeCampaignRepo) GetCampaignByPlatformWithMaxSlotVersion(_ context.Context, _ string, briefID string, platform model.Provider, variant string) (*model.Campaign, int, []string, error) {
	if r.beforeSlotRead != nil {
		r.beforeSlotRead()
	}
	c, n, ids, err := r.slotRead(briefID, platform, variant)
	if r.afterSlotRead != nil {
		r.afterSlotRead()
	}
	return c, n, ids, err
}

func (r *fakeCampaignRepo) slotRead(briefID string, platform model.Provider, variant string) (*model.Campaign, int, []string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, err := r.latestLiveLocked(briefID, platform, variant)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return nil, 0, nil, err
	}
	var ids []string
	for _, l := range r.liveRowsLocked(briefID, platform, variant) {
		ids = append(ids, l.ID)
	}
	key := slotKey(briefID, platform, variant)
	n := r.deletedSlotVersions[key]
	if c != nil {
		if v := model.NormalizeSlotVersion(c.SlotVersion); v > n {
			n = v
		}
	}
	for _, u := range r.upserted {
		if u != nil && slotKey(u.BriefID, u.Platform, u.Variant) == key && u.SlotVersion > n {
			n = u.SlotVersion
		}
	}
	// Like the real read, no live row is ErrNotFound that still carries the maximum.
	return c, n, ids, err
}

// liveRowsLocked is every live row the fake holds on a slot: the latest, and the earlier versions
// in superseded. r.mu must be held.
func (r *fakeCampaignRepo) liveRowsLocked(briefID string, platform model.Provider, variant string) []*model.Campaign {
	var out []*model.Campaign
	if cur, err := r.latestLiveLocked(briefID, platform, variant); err == nil && cur.Status != model.CampaignStatusDeleted {
		out = append(out, cur)
	}
	prefix := slotKey(briefID, platform, variant) + "#"
	for k, c := range r.superseded {
		if strings.HasPrefix(k, prefix) && c != nil && c.Status != model.CampaignStatusDeleted {
			out = append(out, c)
		}
	}
	return out
}

func (r *fakeCampaignRepo) storeRow(c *model.Campaign) {
	if r.existing == nil {
		r.existing = map[string]*model.Campaign{}
	}
	r.existing[slotKey(c.BriefID, c.Platform, c.Variant)] = c
	if model.NormalizeVariant(c.Variant) == model.VariantDefault {
		r.existing[legacySlotKey(c.BriefID, c.Platform)] = c
	}
}

// slotKey is THE key for this fake, mirroring the real partial unique index from migration
// 000022: (brief_id, platform, variant). Every method that reads, writes or deletes a row
// goes through it.
//
// It exists because they drifted. GetCampaignByPlatform and AdoptCampaign were made
// variant-aware while ClaimCampaignDispatch, DeleteDispatchClaim and UpsertCampaign kept
// keying on (brief, platform) alone — so a Demand Gen dispatch missed on the read, then had
// its claim answered with the brief's SEARCH row, which is the duplicate-paid-campaign shape
// the slot key exists to prevent. A fake whose methods disagree about the key models no
// schema at all.
func slotKey(briefID string, platform model.Provider, variant string) string {
	return briefID + "|" + string(platform) + "|" + model.NormalizeVariant(variant)
}

// legacySlotKey is the bare (brief, platform) form many fixtures still use. It means the
// DEFAULT slot, so reads accept it for that variant only — new writes always use slotKey.
func legacySlotKey(briefID string, platform model.Provider) string {
	return briefID + "|" + string(platform)
}

// slotVersionKey names one slot version's row in fakeCampaignRepo.superseded.
func slotVersionKey(briefID string, platform model.Provider, variant string, slotVersion int) string {
	return fmt.Sprintf("%s#%d", slotKey(briefID, platform, variant), model.NormalizeSlotVersion(slotVersion))
}

// ClaimNewCampaignVersion mirrors the real check: a version a deleted row holds and no live row
// does is refused. deletedSlotVersions holds the HIGHEST deleted version per slot, so a version at
// or below it with no live row stands in for "held by a deleted row".
func (r *fakeCampaignRepo) ClaimNewCampaignVersion(ctx context.Context, projectID, briefID string, platform model.Provider, variant string, slotVersion int, jobID string, by *model.Actor, labels model.CampaignLabels, seen *domain.SlotSeen) (bool, *model.Campaign, error) {
	if r.slotVersionUsed(briefID, platform, variant, slotVersion) {
		return false, nil, domain.ErrSlotVersionUsed
	}
	if unseen := r.unseenLiveRow(briefID, platform, variant, slotVersion, seen); unseen != nil {
		return false, unseen, domain.ErrSlotChangedSinceRead
	}
	return r.ClaimCampaignDispatch(ctx, projectID, briefID, platform, variant, slotVersion, jobID, by, labels)
}

// unseenLiveRow is ClaimNewCampaignVersion's #740 refusal: with a seen, a live row at another
// version that is not among seen.LiveIDs refuses the claim and is handed back.
func (r *fakeCampaignRepo) unseenLiveRow(briefID string, platform model.Provider, variant string, slotVersion int, seen *domain.SlotSeen) *model.Campaign {
	if seen == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.liveRowsLocked(briefID, platform, variant) {
		if model.NormalizeSlotVersion(c.SlotVersion) != model.NormalizeSlotVersion(slotVersion) && !slices.Contains(seen.LiveIDs, c.ID) {
			return c
		}
	}
	return nil
}

// slotVersionUsed is ClaimNewCampaignVersion's refusal: a version a deleted row holds and no live
// row does. A wrapper that overrides ClaimCampaignDispatch calls it before its own claim, as the
// real repository runs both claims through one path.
func (r *fakeCampaignRepo) slotVersionUsed(briefID string, platform model.Provider, variant string, slotVersion int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	v := model.NormalizeSlotVersion(slotVersion)
	live := false
	if cur, err := r.latestLiveLocked(briefID, platform, variant); err == nil && model.NormalizeSlotVersion(cur.SlotVersion) == v {
		live = true
	}
	if _, ok := r.superseded[slotVersionKey(briefID, platform, variant, v)]; ok {
		live = true
	}
	return !live && v <= r.deletedSlotVersions[slotKey(briefID, platform, variant)]
}

func (r *fakeCampaignRepo) ClaimCampaignDispatch(_ context.Context, projectID, briefID string, platform model.Provider, variant string, slotVersion int, jobID string, by *model.Actor, labels model.CampaignLabels) (bool, *model.Campaign, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Recorded BEFORE the error and conflict returns: the question the binding test asks
	// is what the orchestrator PASSED, which it did on every one of these paths.
	r.claimActors = append(r.claimActors, by)
	slotVersion = model.NormalizeSlotVersion(slotVersion)
	r.claimSlotVersions = append(r.claimSlotVersions, slotVersion)
	if r.claimErr != nil {
		return false, nil, r.claimErr
	}
	key := slotKey(briefID, platform, variant)
	cur, ok := r.existing[key]
	// A fixture written in the bare form occupies the DEFAULT slot only.
	if !ok && model.NormalizeVariant(variant) == model.VariantDefault {
		cur, ok = r.existing[legacySlotKey(briefID, platform)]
	}
	if ok {
		curVersion := model.NormalizeSlotVersion(cur.SlotVersion)
		switch {
		case curVersion == slotVersion:
			// The four-column arbiter conflicts: DO NOTHING, hand back the winner.
			return false, cur, nil
		case slotVersion < curVersion:
			if c, ok := r.superseded[slotVersionKey(briefID, platform, variant, slotVersion)]; ok {
				return false, c, nil
			}
			return false, nil, fmt.Errorf("fake: claim of superseded slot version %d with no row", slotVersion)
		}
		if r.superseded == nil {
			r.superseded = map[string]*model.Campaign{}
		}
		r.superseded[slotVersionKey(briefID, platform, variant, curVersion)] = cur
	}
	// Both actor columns, because claimCampaignDispatchQuery inserts `created_by, updated_by`
	// from the SAME $5. A fake that stamped only CreatedBy would hand every orchestrator test
	// a claimed row production cannot create, and the creation-time updated_by invariant would
	// have no fake capable of catching a regression in it.
	// Labels are written ONLY on the row the claim inserts, as claimCampaignDispatchQuery does.
	pending := &model.Campaign{ID: fmt.Sprintf("claim-%s-%d", jobID, slotVersion), ProjectID: projectID, BriefID: briefID, Platform: platform, Variant: model.NormalizeVariant(variant), SlotVersion: slotVersion, JobID: &jobID, Status: "pending", CreatedBy: by, UpdatedBy: by,
		FunnelStage: labels.FunnelStage, Tactic: labels.Tactic}
	r.storeRow(pending)
	return true, pending, nil
}

func (r *fakeCampaignRepo) DeleteDispatchClaim(_ context.Context, briefID string, platform model.Provider, variant string, slotVersion int, jobID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	slotVersion = model.NormalizeSlotVersion(slotVersion)
	// The real DELETE also keys on slot_version, so releasing slot 2's claim leaves slot 1's
	// row live — and slot 1 is then the latest again.
	defer func() {
		prev := slotVersionKey(briefID, platform, variant, slotVersion-1)
		if c, ok := r.superseded[prev]; ok {
			if _, still := r.existing[slotKey(briefID, platform, variant)]; !still {
				delete(r.superseded, prev)
				r.storeRow(c)
			}
		}
	}()
	// Only this slot's claim: releasing on the bare key would free a DIFFERENT variant's
	// pending row, which the real DELETE (keyed on all three columns) cannot do.
	for _, key := range []string{slotKey(briefID, platform, variant), legacySlotKey(briefID, platform)} {
		if key == legacySlotKey(briefID, platform) && model.NormalizeVariant(variant) != model.VariantDefault {
			continue
		}
		// And only THIS job's claim, as the real DELETE keys on job_id: a stale release must
		// not free a successor's claim. A row with no job id (seeded directly by a test) is
		// treated as matching any release, since no test seeds a competing claimant that way.
		if c, ok := r.existing[key]; ok && c.Status == "pending" && model.NormalizeSlotVersion(c.SlotVersion) == slotVersion &&
			(c.JobID == nil || *c.JobID == jobID) {
			delete(r.existing, key)
		}
	}
	return nil
}

// ReclaimRetainedPartial mirrors the real method's conditions: the slot version's live row is
// still pending, holds c's upstream id, is claimed by c's job, and that job has finished.
func (r *fakeCampaignRepo) ReclaimRetainedPartial(_ context.Context, c *model.Campaign, jobID string, by *model.Actor) (*model.Campaign, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reclaims = append(r.reclaims, jobID)
	cur := r.slotRowLocked(c.BriefID, c.Platform, c.Variant, c.SlotVersion)
	if cur == nil || c.JobID == nil || cur.Status != "pending" || cur.PlatformCampaignID != c.PlatformCampaignID ||
		cur.JobID == nil || *cur.JobID != *c.JobID || !r.finishedJobs[*cur.JobID] {
		return nil, nil
	}
	job := jobID
	cur.JobID = &job
	if by != nil {
		cur.UpdatedBy = by
	}
	ret := *cur
	return &ret, nil
}

// ReserveDispatchCampaign mirrors the binding rule: another live row holding the id is
// ErrPlatformCampaignAlreadyBound; no pending claim of jobID, or one holding another id, is
// ErrDispatchClaimNotReservable.
func (r *fakeCampaignRepo) ReserveDispatchCampaign(_ context.Context, _ string, briefID string, platform model.Provider, variant string, slotVersion int, jobID, platformCampaignID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reservations = append(r.reservations, platformCampaignID)
	if r.reserveErr != nil {
		return r.reserveErr
	}
	cur := r.slotRowLocked(briefID, platform, variant, slotVersion)
	for _, other := range r.allLiveLocked() {
		if other != cur && other.Platform == platform && other.PlatformCampaignID == platformCampaignID {
			return domain.ErrPlatformCampaignAlreadyBound
		}
	}
	if cur == nil || cur.Status != "pending" || cur.JobID == nil || *cur.JobID != jobID ||
		(cur.PlatformCampaignID != "" && cur.PlatformCampaignID != platformCampaignID) {
		return domain.ErrDispatchClaimNotReservable
	}
	cur.PlatformCampaignID = platformCampaignID
	return nil
}

// slotRowLocked is the live row at one slot version, or nil. r.mu must be held.
func (r *fakeCampaignRepo) slotRowLocked(briefID string, platform model.Provider, variant string, slotVersion int) *model.Campaign {
	for _, c := range r.liveRowsLocked(briefID, platform, variant) {
		if model.NormalizeSlotVersion(c.SlotVersion) == model.NormalizeSlotVersion(slotVersion) {
			return c
		}
	}
	return nil
}

// allLiveLocked is every live row the fake holds, across briefs, plus the adopted ones. r.mu must
// be held.
func (r *fakeCampaignRepo) allLiveLocked() []*model.Campaign {
	var out []*model.Campaign
	for _, c := range r.existing {
		if c != nil && c.Status != model.CampaignStatusDeleted {
			out = append(out, c)
		}
	}
	for _, c := range r.superseded {
		if c != nil && c.Status != model.CampaignStatusDeleted {
			out = append(out, c)
		}
	}
	return append(out, r.adopted...)
}

func (r *fakeCampaignRepo) UpsertCampaign(_ context.Context, c *model.Campaign, indexPayload domain.CampaignIndexPayloadFunc) (*model.Campaign, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c.Version = 1
	r.upserted = append(r.upserted, c)
	// The real statement RETURNS a freshly scanned row, never the caller's struct: when its
	// conflict arm lands on the CLAIM row, that row keeps the claim's id and stored labels
	// (000054 — the arm never names funnel_stage/tactic). Returned as a COPY so a caller that
	// read identity from its own struct instead of the returned row would be caught.
	ret := *c
	if cur, err := r.latestLiveLocked(c.BriefID, c.Platform, c.Variant); err == nil &&
		model.NormalizeSlotVersion(cur.SlotVersion) == model.NormalizeSlotVersion(c.SlotVersion) {
		ret.FunnelStage, ret.Tactic = cur.FunnelStage, cur.Tactic
		if ret.ID == "" {
			ret.ID = cur.ID
		}
	}
	// Run the payload builder the way the real repo does — inside the "transaction", after the
	// row is written — and record it, so a test can assert the campaign is actually indexed
	// rather than merely persisted.
	if indexPayload != nil {
		payload, perr := indexPayload(c)
		if perr != nil {
			return nil, perr
		}
		r.indexPayloads = append(r.indexPayloads, payload)
	}
	// Mirror the real ON CONFLICT (brief_id, platform) DO UPDATE: the (brief,
	// platform) row is updated in place, so a subsequent lookup sees the new
	// platform_campaign_id/status.
	r.storeRow(&ret)
	return &ret, nil
}

// AdoptCampaign mirrors CampaignRepo.AdoptCampaign: an INSERT that DECLINES rather than
// updating when the (brief, platform) pair already has a live row. Modelling the refusal is
// the point — a fake that simply overwrote, as UpsertCampaign does, would let a handler that
// clobbers an existing binding pass every adoption test.
// It also models the two guards the real statement gets from the database and not from Go: the
// second live unique index (one upstream campaign, one live binding per project) and the locked
// re-read of the brief's approval. A fake missing either lets a handler that skips them pass.
func (r *fakeCampaignRepo) AdoptCampaign(_ context.Context, c *model.Campaign, expectedVersion int64, indexPayload domain.CampaignIndexPayloadFunc) (*model.Campaign, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.adoptBriefVersion != 0 && r.adoptBriefVersion != expectedVersion {
		return nil, domain.ErrStaleApproval
	}
	// Keyed by (brief, platform, VARIANT), matching the real partial unique index from
	// migration 000022. Keying on (brief, platform) alone made this fake reject a Demand Gen
	// adoption onto a brief holding a Search campaign -- a pair the real index accepts -- so
	// the fake enforced a constraint stricter than production and hid the bug that the
	// service-side pre-check was refusing the same pair.
	variant := model.NormalizeVariant(c.Variant)
	for _, key := range []string{
		c.BriefID + "|" + string(c.Platform) + "|" + variant,
		// The bare form means the DEFAULT slot, so existing single-variant fixtures still
		// collide correctly without being rewritten.
		func() string {
			if variant == model.VariantDefault {
				return c.BriefID + "|" + string(c.Platform)
			}
			return ""
		}(),
	} {
		if key == "" {
			continue
		}
		if existing, ok := r.existing[key]; ok && existing.Status != "deleted" {
			return nil, fmt.Errorf("%w: brief %s already has a live %s campaign", domain.ErrConflict, c.BriefID, c.Platform)
		}
	}
	for _, other := range r.existing {
		// No project comparison: 000020's index is keyed (platform, platform_campaign_id)
		// only, and a fake that filtered by project would accept a binding the real schema
		// rejects -- the exact cross-project collision the global key exists for.
		if other.Status != "deleted" &&
			other.Platform == c.Platform && other.PlatformCampaignID == c.PlatformCampaignID {
			return nil, fmt.Errorf("%w: %s campaign %s is bound to brief %s",
				domain.ErrPlatformCampaignAlreadyBound, c.Platform, c.PlatformCampaignID, other.BriefID)
		}
	}
	c.Version = 1
	if indexPayload != nil {
		payload, perr := indexPayload(c)
		if perr != nil {
			return nil, perr
		}
		r.indexPayloads = append(r.indexPayloads, payload)
	}
	if r.existing == nil {
		r.existing = map[string]*model.Campaign{}
	}
	// Stored variant-qualified so a later lookup for a DIFFERENT slot on the same brief does
	// not find this row -- the whole point of the slot key.
	r.storeRow(c)
	r.adopted = append(r.adopted, c)
	return c, nil
}

func (r *fakeCampaignRepo) ReplaceCampaign(context.Context, *model.Campaign, int64, domain.CampaignLockToken, domain.CampaignIndexPayloadFunc) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (r *fakeCampaignRepo) VerifyClaimedVersion(_ context.Context, _, _, campaignID string, expectedVersion int64, _ domain.CampaignLockToken) (*model.Campaign, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.byID[campaignID]
	if !ok {
		return nil, domain.ErrNotFound
	}
	if c.Version != expectedVersion {
		return nil, domain.ErrPreconditionFailed
	}
	cp := *c
	return &cp, nil
}

// ConfirmBriefApprovedUnderClaim: nothing dispatched through this fake holds a claim to confirm under.
func (r *fakeCampaignRepo) ConfirmBriefApprovedUnderClaim(context.Context, string, string, int64, domain.CampaignLockToken) error {
	return errors.New("unused")
}

// ClaimCampaignVersion mirrors CampaignRepo.ClaimCampaignVersion: it gates on the expected
// version and reports precondition-failed / not-found, and it returns the row's snapshot
// UNCHANGED.
//
// The version is deliberately not bumped here. Production leaves it to ReplaceCampaign so the
// increment co-commits with the outbox event; a fake that bumps at claim time models a
// lifecycle production cannot provide, and any test built on it would pass against code that
// double-bumps or that reads a version the real claim never produces.
func (r *fakeCampaignRepo) ClaimCampaignVersion(_ context.Context, _, _, campaignID string, expectedVersion int64) (*model.Campaign, domain.CampaignLockToken, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.claimVersionErr != nil {
		return nil, domain.CampaignLockToken{}, r.claimVersionErr
	}
	c, ok := r.byID[campaignID]
	if !ok {
		return nil, domain.CampaignLockToken{}, domain.ErrNotFound
	}
	if c.Version != expectedVersion {
		return nil, domain.CampaignLockToken{}, domain.ErrPreconditionFailed
	}
	cp := *c
	return &cp, domain.NewCampaignLockToken(campaignID, &cp), nil
}

func (r *fakeCampaignRepo) ReleaseCampaignLock(context.Context, domain.CampaignLockToken) error {
	return nil
}

func (r *fakeCampaignRepo) ReleaseCampaignLockAfterCooldown(domain.CampaignLockToken, time.Duration) {
}

// DeleteCampaign mirrors the real repo's guard ORDER and its soft-delete semantics:
// missing/already-deleted → ErrNotFound, mid-dispatch 'pending' → ErrConflict, then
// the version check, and finally a status flip to 'deleted' that leaves the row in
// place (so a re-dispatch to the same pair can claim the freed slot).
func (r *fakeCampaignRepo) DeleteCampaign(_ context.Context, _, _, campaignID string, expectedVersion int64, _ *model.Actor, _ domain.CampaignIndexPayloadFunc) error {
	return r.retire(campaignID, expectedVersion, func(c *model.Campaign) bool { return c.Status != model.CampaignStatusPending })
}

// AbandonCampaign mirrors the repository's guard (#774): only an unresolved row, and only when it
// records a job. The fake keeps no job rows, so every recorded job reads as finished (pruned).
func (r *fakeCampaignRepo) AbandonCampaign(_ context.Context, _, _, campaignID string, expectedVersion int64, _ *model.Actor, _ domain.CampaignIndexPayloadFunc) error {
	return r.retire(campaignID, expectedVersion, func(c *model.Campaign) bool {
		return model.CampaignAbandonable(c.Status, c.JobID != nil && *c.JobID != "", nil)
	})
}

// retire is the fake soft delete behind DeleteCampaign and AbandonCampaign; allowed is the status
// guard, ErrConflict when it refuses.
func (r *fakeCampaignRepo) retire(campaignID string, expectedVersion int64, allowed func(*model.Campaign) bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.byID[campaignID]
	if !ok || c.Status == model.CampaignStatusDeleted {
		return domain.ErrNotFound
	}
	if !allowed(c) {
		return domain.ErrConflict
	}
	if c.Version != expectedVersion {
		return domain.ErrPreconditionFailed
	}
	c.Status = model.CampaignStatusDeleted
	c.Version++
	// The freed slot: a deleted row no longer satisfies the live-only lookup, so
	// GetCampaignByPlatform/ClaimCampaignDispatch see the pair as undispatched. Both keys, as
	// storeRow writes both for a default-slot row.
	key := slotKey(c.BriefID, c.Platform, c.Variant)
	if cur, ok := r.existing[key]; ok && cur == c {
		delete(r.existing, key)
	}
	if cur, ok := r.existing[legacySlotKey(c.BriefID, c.Platform)]; ok && (cur == c || cur.ID == c.ID) {
		delete(r.existing, legacySlotKey(c.BriefID, c.Platform))
	}
	// And the version stays USED, as the real max-slot-version read counts deleted rows.
	if v := model.NormalizeSlotVersion(c.SlotVersion); v > r.deletedSlotVersions[key] {
		if r.deletedSlotVersions == nil {
			r.deletedSlotVersions = map[string]int{}
		}
		r.deletedSlotVersions[key] = v
	}
	return nil
}

// okDispatcher always succeeds.
type okDispatcher struct{}

func (okDispatcher) Dispatch(_ context.Context, _ *model.CampaignBrief, p model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	return &model.Campaign{PlatformCampaignID: "pc-" + string(p), Status: "active", CampaignName: "n"}, nil
}

// failDispatcher always fails.
type failDispatcher struct{}

func (failDispatcher) Dispatch(_ context.Context, _ *model.CampaignBrief, _ model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("boom")
}

// nilDispatcher returns (nil, nil) — a misbehaving dispatcher that must be
// handled as a failure rather than panicking on the ownership stamp.
type nilDispatcher struct{}

func (nilDispatcher) Dispatch(_ context.Context, _ *model.CampaignBrief, _ model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	return nil, nil //nolint:nilnil // deliberately exercises the nil-campaign guard
}

// partialOrphanDispatcher returns a retained-partial campaign carrying a degraded
// status + a reconcile Result but NO upstream id (a group-orphan / unconfirmed
// partial), ALONGSIDE an error. It exercises the orchestrator's status-preservation:
// the row must persist with the degraded status (not be flattened to "pending"), and
// must NOT be reusable on a retry (its status is non-terminal).
type partialOrphanDispatcher struct{ status string }

func (d partialOrphanDispatcher) Dispatch(_ context.Context, _ *model.CampaignBrief, p model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	return &model.Campaign{
			Status:       d.status,
			Result:       json.RawMessage(`{"campaignGroupId":"g1"}`),
			CampaignName: "n",
		}, // no PlatformCampaignID: the campaign was not created, only the group
		errors.New("campaign create ambiguous after group created")
}

// degradedCreatedDispatcher returns a campaign that WAS created (has an id) with a
// terminal created_degraded status ALONGSIDE an error — the LinkedIn shape when the
// campaign lands but fewer creatives than requested succeed.
type degradedCreatedDispatcher struct{}

func (degradedCreatedDispatcher) Dispatch(_ context.Context, _ *model.CampaignBrief, p model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	return &model.Campaign{
			PlatformCampaignID: "pc-" + string(p),
			Status:             "created_degraded",
			CampaignName:       "n",
		},
		errors.New("only 2 of 3 creatives created")
}

func waitForTerminal(t *testing.T, jobs *fakeJobRepo, id string) *model.CampaignJob {
	t.Helper()
	for i := 0; i < 100; i++ {
		j, _ := jobs.GetJob(context.Background(), "", id)
		if j.Status.Terminal() {
			return j
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("job did not reach terminal status")
	return nil
}

// waitForFinalized waits until the run's finalize write has landed (a non-empty
// result recorded), regardless of whether the resulting status is terminal. A
// job whose only outcomes are single-flight SKIPs finalizes to a non-terminal
// 'running' status (its skipped pairs are owned by another dispatch), so such a
// job never satisfies waitForTerminal — this helper observes its finalize instead.
func waitForFinalized(t *testing.T, jobs *fakeJobRepo, id string) *model.CampaignJob {
	t.Helper()
	for i := 0; i < 100; i++ {
		j, _ := jobs.GetJob(context.Background(), "", id)
		if len(j.Result) > 0 {
			return j
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("job result was never finalized")
	return nil
}

func TestOrchestrator_AllSucceed(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds:   okDispatcher{},
		model.ProviderLinkedInAds: okDispatcher{},
	})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, err := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds, model.ProviderLinkedInAds}, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	j := waitForTerminal(t, jobs, id)
	if j.Status != model.JobSucceeded {
		t.Errorf("status = %s, want succeeded", j.Status)
	}
	if len(camps.upserted) != 2 {
		t.Errorf("upserted %d campaigns, want 2", len(camps.upserted))
	}
}

func TestOrchestrator_PartialFailure(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds:   okDispatcher{},
		model.ProviderLinkedInAds: failDispatcher{},
	})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, _ := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds, model.ProviderLinkedInAds}, nil)
	j := waitForTerminal(t, jobs, id)
	if j.Status != model.JobPartial {
		t.Errorf("status = %s, want partial", j.Status)
	}
}

// TestOrchestrator_PreservesDegradedStatusOnRetainedOrphan verifies the fix for the
// PR #37 review finding: a dispatcher-set degraded status (group_created / unconfirmed)
// on a retained-partial orphan is PERSISTED on the campaign row (not flattened to
// "pending"). This runs the persist/preserve half end to end (Start -> retain ->
// UpsertCampaign). The "not reusable on a later dispatch" half is asserted directly via
// isReusableCampaign(row) below (the reuse gate itself is table-locked in
// TestIsReusableCampaign) rather than by driving a second Start.
func TestOrchestrator_PreservesDegradedStatusOnRetainedOrphan(t *testing.T) {
	for _, status := range []string{"group_created", "unconfirmed"} {
		t.Run(status, func(t *testing.T) {
			jobs := newFakeJobRepo()
			camps := &fakeCampaignRepo{}
			orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
				model.ProviderLinkedInAds: partialOrphanDispatcher{status: status},
			})
			brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
			id, err := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderLinkedInAds}, nil)
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			waitForTerminal(t, jobs, id)

			camps.mu.Lock()
			defer camps.mu.Unlock()
			// The group-orphan MUST be recorded (id-less rows were previously dropped):
			// exactly one row upserted, carrying the reconcile Result blob with the group
			// id — otherwise the orphan is undiscoverable and the claim blocks the pair
			// with no record.
			if len(camps.upserted) != 1 {
				t.Fatalf("upserted %d campaigns, want 1 (the id-less orphan must be persisted, not dropped)", len(camps.upserted))
			}
			row := camps.existing["b1|"+string(model.ProviderLinkedInAds)]
			if row == nil {
				t.Fatal("expected a persisted orphan row")
			}
			// The retained orphan row was persisted with the DEGRADED status, not pending.
			if row.Status != status {
				t.Errorf("persisted status = %q, want the preserved %q (not flattened to pending)", row.Status, status)
			}
			// PlatformCampaignID stays empty (no campaign created), keeping the row out of
			// the id-keyed idempotency fast-path; the reconcile detail rides in Result.
			if row.PlatformCampaignID != "" {
				t.Errorf("orphan must have no upstream campaign id, got %q", row.PlatformCampaignID)
			}
			if !strings.Contains(string(row.Result), "campaignGroupId") {
				t.Errorf("orphan Result must carry the group id for reconciliation, got %q", row.Result)
			}
			// And the orphan is NOT reusable: isReusableCampaign must reject a
			// non-terminal status so the fast path can't report a false success — a later
			// dispatch then hits the retained claim and returns reconciliation-required
			// rather than reusing the orphan as a completed campaign.
			if isReusableCampaign(row) {
				t.Errorf("a %q orphan must NOT be reusable as a completed campaign", status)
			}
		})
	}
}

// TestOrchestrator_PreservesCreatedDegradedWithID verifies that a terminal
// created_degraded status returned ALONGSIDE an error but WITH a real upstream id (the
// campaign was created, only a sub-step degraded) is preserved on the persisted row —
// not flattened to "pending" — and remains reusable (a re-dispatch can't repair the
// degraded sub-step, so it must not needlessly re-create). Addresses PR #37 copilot.
func TestOrchestrator_PreservesCreatedDegradedWithID(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderLinkedInAds: degradedCreatedDispatcher{},
	})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, _ := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderLinkedInAds}, nil)
	waitForTerminal(t, jobs, id)

	row := camps.existing["b1|"+string(model.ProviderLinkedInAds)]
	if row == nil {
		t.Fatal("expected a persisted row for the created-degraded campaign")
	}
	if row.Status != "created_degraded" {
		t.Errorf("status = %q, want the preserved created_degraded (not flattened to pending)", row.Status)
	}
	if row.PlatformCampaignID == "" {
		t.Error("the created campaign id must be persisted")
	}
	// created_degraded WITH an id IS reusable — the campaign exists and can't be repaired
	// by a re-dispatch.
	if !isReusableCampaign(row) {
		t.Error("created_degraded with an id must be reusable (the campaign exists)")
	}
}

// TestIsReusableCampaign locks the reuse gate: a completed campaign (an id + a status
// that is neither the bare 'pending' claim nor a partial-orphan status) is reusable;
// every partial-orphan/claim status, and any id-less row, is not.
func TestIsReusableCampaign(t *testing.T) {
	cases := []struct {
		status string
		id     string
		want   bool
	}{
		{"created", "pc-1", true},
		{"created_degraded", "pc-1", true},
		{"active", "pc-1", true},         // any non-claim, non-orphan status + id is complete
		{"", "pc-1", true},               // legacy: an id with no explicit status is complete
		{"pending", "pc-1", false},       // a bare/retained claim with an id
		{"group_created", "pc-1", false}, // partial-orphan status is never reusable, even with an id
		{"unconfirmed", "", false},       // ambiguous, no id
		{"group_created", "", false},     // group-only orphan, no id
		{"created", "", false},           // terminal status but no id (never created)
	}
	for _, tc := range cases {
		got := isReusableCampaign(&model.Campaign{Status: tc.status, PlatformCampaignID: tc.id})
		if got != tc.want {
			t.Errorf("isReusableCampaign(status=%q,id=%q) = %v, want %v", tc.status, tc.id, got, tc.want)
		}
	}
	if isReusableCampaign(nil) {
		t.Error("nil campaign must not be reusable")
	}
}

func TestOrchestrator_NoDispatcherFails(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{}
	orch := NewOrchestrator(camps, jobs, nil) // no dispatchers
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, _ := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
	j := waitForTerminal(t, jobs, id)
	if j.Status != model.JobFailed {
		t.Errorf("status = %s, want failed", j.Status)
	}
}

func TestOrchestrator_NilCampaignFailsWithoutPanic(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds: nilDispatcher{},
	})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, _ := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
	j := waitForTerminal(t, jobs, id)
	if j.Status != model.JobFailed {
		t.Errorf("status = %s, want failed", j.Status)
	}
	if len(camps.upserted) != 0 {
		t.Errorf("upserted %d campaigns, want 0 (nil campaign must not persist)", len(camps.upserted))
	}
}

// countingDispatcher records how many times Dispatch is called, to prove the
// idempotency guard skips the upstream create.
type countingDispatcher struct {
	mu    sync.Mutex
	calls int
}

func (d *countingDispatcher) Dispatch(_ context.Context, _ *model.CampaignBrief, p model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	d.mu.Lock()
	d.calls++
	d.mu.Unlock()
	return &model.Campaign{PlatformCampaignID: "pc-" + string(p), Status: "active", CampaignName: "n"}, nil
}

// TestOrchestrator_SkipsAlreadyDispatchedPlatform verifies that a brief already
// carrying a campaign with an upstream id for a platform does NOT re-invoke the
// platform's create API (which would spend money on a duplicate).
func TestOrchestrator_SkipsAlreadyDispatchedPlatform(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{existing: map[string]*model.Campaign{
		"b1|" + string(model.ProviderGoogleAds): {ID: "existing-c1", PlatformCampaignID: "pc-google-ads"},
	}}
	disp := &countingDispatcher{}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds: disp,
	})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, err := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	j := waitForTerminal(t, jobs, id)
	if j.Status != model.JobSucceeded {
		t.Errorf("status = %s, want succeeded", j.Status)
	}
	disp.mu.Lock()
	calls := disp.calls
	disp.mu.Unlock()
	if calls != 0 {
		t.Errorf("Dispatch called %d times, want 0 (existing campaign must be reused)", calls)
	}
	if len(camps.upserted) != 0 {
		t.Errorf("upserted %d campaigns, want 0 (no re-create)", len(camps.upserted))
	}
	// The reuse path must report the upstream platform campaign id (not the DB
	// row id), so campaign_id means the same thing as on the create path.
	if !strings.Contains(string(j.Result), "pc-google-ads") {
		t.Errorf("result = %s, want it to carry the upstream campaign id pc-google-ads", j.Result)
	}
	// campaign_id stays the UPSTREAM id; the row id has its own field, campaign_row_id (cs-1),
	// and the result says the campaign was reused rather than created.
	var got []platformResult
	if err := json.Unmarshal(j.Result, &got); err != nil || len(got) != 1 {
		t.Fatalf("decode result %s: %v", j.Result, err)
	}
	if got[0].CampaignID != "pc-google-ads" || got[0].CampaignRowID != "existing-c1" || !got[0].Reused {
		t.Errorf("result = %+v, want campaign_id pc-google-ads, campaign_row_id existing-c1, reused", got[0])
	}
}

// TestOrchestrator_PendingOrphanWithIDIsNotAFastPathSuccess verifies the fast path
// does NOT report a retained partial orphan as a completed success. A mid-flow failure
// persists a row with a `pending` status AND a non-empty upstream id (recorded for
// reconciliation). A later CreateCampaigns must NOT short-circuit to success on that id
// alone — the orphan is distinguishable from a concurrent claim, so it is classified as
// a reconciliation-required FAILURE (not a skip that would let the job report succeeded),
// which is what this test asserts.
func TestOrchestrator_PendingOrphanWithIDIsNotAFastPathSuccess(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{existing: map[string]*model.Campaign{
		// pending status WITH an upstream id — a retained orphan, not a completed campaign.
		"b1|" + string(model.ProviderGoogleAds): {ID: "c1", Status: "pending", PlatformCampaignID: "pc-orphan"},
	}}
	disp := &countingDispatcher{}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds: disp,
	})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, err := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	j := waitForTerminal(t, jobs, id)
	// A retained partial orphan (pending row WITH an upstream id) is distinguishable
	// from a concurrent claim, and NOTHING will revisit it — so the retry must NOT be
	// reported as successful. It is classified as a reconciliation-required FAILURE,
	// not a skip (a skip would let aggregateStatus mark an all-skipped job succeeded and
	// hide the orphan). Assert the job is not succeeded and the failure names the orphan
	// for reconciliation.
	if j.Status == model.JobSucceeded {
		t.Errorf("a retained orphan must not make the retry succeed; job=%s result=%s", j.Status, j.Result)
	}
	if !strings.Contains(string(j.Result), "reconciliation required") {
		t.Errorf("the result should flag the orphan for reconciliation, got: %s", j.Result)
	}
}

// TestOrchestrator_IDlessOrphanWithResultIsNotASkipSuccess covers the id-LESS orphan:
// an ambiguous create persists a pending row with an EMPTY PlatformCampaignID but a
// non-empty Result reconcile blob. On retry, ClaimCampaignDispatch returns not-claimed
// with that row; it must NOT be classified as a live concurrent SKIP (which would let
// aggregateStatus mark the retry job succeeded and hide the orphan) — it is a
// reconciliation-required FAILURE, distinguished from a bare claim by the Result blob.
func TestOrchestrator_IDlessOrphanWithResultIsNotASkipSuccess(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{existing: map[string]*model.Campaign{
		// pending, NO upstream id, but carries a Result reconcile blob.
		"b1|" + string(model.ProviderGoogleAds): {ID: "c1", Status: "pending", PlatformCampaignID: "", Result: []byte(`{"campaignName":"orphan-name"}`)},
	}}
	disp := &countingDispatcher{}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds: disp,
	})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, err := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	j := waitForTerminal(t, jobs, id)
	if j.Status == model.JobSucceeded {
		t.Errorf("an id-less orphan carrying a Result must not make the retry succeed; job=%s result=%s", j.Status, j.Result)
	}
	if !strings.Contains(string(j.Result), "reconciliation required") {
		t.Errorf("the result should flag the id-less orphan for reconciliation, got: %s", j.Result)
	}
}

// targetingStopDispatcher returns the row the LinkedIn dispatcher builds for its stop on a
// campaign found by name while linkedInConfig.targeting is set (#557 review): the reused campaign's
// id, no creative, the given status, and an error. calls counts the platform calls.
type targetingStopDispatcher struct {
	status string
	mu     sync.Mutex
	calls  int
}

func (d *targetingStopDispatcher) Dispatch(_ context.Context, _ *model.CampaignBrief, _ model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	d.mu.Lock()
	d.calls++
	d.mu.Unlock()
	return &model.Campaign{
			PlatformCampaignID: "777",
			Status:             d.status,
			CampaignName:       "n",
			Result:             json.RawMessage(`{"campaignId":"777","creativeCount":0,"targetingNotApplied":true}`),
		},
		errors.New("linkedin targeting NOT applied to reused campaign 777")
}

// TestOrchestrator_TargetingStopIsNotReusedOnRetry drives the orchestrator half of the #557
// review fix with two Starts. The LinkedIn dispatcher now stamps the targeting stop 'pending'
// (TestLinkedIn_ReusedCampaignTargetingStopIsNotReusable pins that): the row keeps campaign 777
// for repair, and a repeated request reports reconciliation required without calling the
// platform again. The created_degraded case is the shape before the fix, kept as the contrast:
// the orchestrator preserves it and the repeat reports a reused success for targeting that was
// never applied.
func TestOrchestrator_TargetingStopIsNotReusedOnRetry(t *testing.T) {
	for _, tc := range []struct {
		status           string
		wantRetrySucceed bool
	}{
		{model.CampaignStatusPending, false},
		{model.CampaignStatusCreatedDegraded, true},
	} {
		t.Run(tc.status, func(t *testing.T) {
			jobs := newFakeJobRepo()
			camps := &fakeCampaignRepo{}
			disp := &targetingStopDispatcher{status: tc.status}
			orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderLinkedInAds: disp})
			brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}

			id, err := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderLinkedInAds}, nil)
			if err != nil {
				t.Fatalf("first Start: %v", err)
			}
			if j := waitForTerminal(t, jobs, id); j.Status == model.JobSucceeded {
				t.Fatalf("the stop itself reported success: %s", j.Result)
			}
			camps.mu.Lock()
			row := camps.existing["b1|"+string(model.ProviderLinkedInAds)]
			camps.mu.Unlock()
			if row == nil || row.PlatformCampaignID != "777" || row.Status != tc.status {
				t.Fatalf("persisted row = %+v, want campaign 777 kept with status %q", row, tc.status)
			}

			id, err = orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderLinkedInAds}, nil)
			if err != nil {
				t.Fatalf("second Start: %v", err)
			}
			j := waitForTerminal(t, jobs, id)
			if got := j.Status == model.JobSucceeded; got != tc.wantRetrySucceed {
				t.Fatalf("retry succeeded = %v, want %v; job=%s result=%s", got, tc.wantRetrySucceed, j.Status, j.Result)
			}
			if !tc.wantRetrySucceed && !strings.Contains(string(j.Result), "reconciliation required") {
				t.Errorf("the retry should name reconciliation, got: %s", j.Result)
			}
			disp.mu.Lock()
			calls := disp.calls
			disp.mu.Unlock()
			if calls != 1 {
				t.Errorf("platform called %d times, want 1 (the retry must not re-dispatch)", calls)
			}
		})
	}
}

// TestOrchestrator_FastPathReuseCarriesHubspotURL drives dispatchPlatform's fast-path
// reuse (orchestrator.go:1425, `case lerr == nil && isReusableCampaign(existing):`)
// through the public Start API, not the hubspotURLFromResult helper directly. A HubSpot
// campaign already sits in GetCampaignByPlatform's row with a Result blob carrying
// "hubspotUrl" (the shape internal/dispatch/hubspot.go writes). Deleting the
// `res.HubspotURL = hubspotURLFromResult(existing.Result)` assignment at that call site
// would leave TestHubspotURLFromResult, TestHubSpot_ResultBlobCarriesTheClonedEmailAppURL
// and TestBriefService_GetJob_HubspotURL all green while this test fails. The same holds
// for the hero-image Warnings the Result blob carries: deleting this call site's
// `res.Warnings = platformWarningsFromResult(existing.Result)` fails this test alone.
func TestOrchestrator_FastPathReuseCarriesHubspotURL(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{existing: map[string]*model.Campaign{
		"b1|" + string(model.ProviderHubSpot): {
			ID: "existing-hs1", PlatformCampaignID: "999",
			Result: []byte(hubspotSeamResultBlob),
		},
	}}
	disp := &countingDispatcher{}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderHubSpot: disp,
	})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, err := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderHubSpot}, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	j := waitForTerminal(t, jobs, id)
	if j.Status != model.JobSucceeded {
		t.Fatalf("status = %s, want succeeded", j.Status)
	}
	if !strings.Contains(string(j.Result), "https://app.hubspot.com/email/8112310/edit/999/settings") {
		t.Errorf("result = %s, want it to carry the reused campaign's hubspot_url", j.Result)
	}
	assertJobCarriesHubspotWarning(t, j.Result)
	assertJobCarriesABTestVariantID(t, j.Result)
}

// TestOrchestrator_ClaimConflictReuseCarriesHubspotURL drives dispatchPlatform's OTHER
// reuse site (orchestrator.go:1470, inside `if !claimed { if isReusableCampaign(existing)`)
// in isolation from the fast path above. That requires GetCampaignByPlatform (checked
// first, at line 1416) to miss while ClaimCampaignDispatch (checked second) finds the row —
// exactly the race the comment above line 1461 describes: another worker completed the
// pair between this worker's lookup and its claim attempt. byPlatformErr set to
// domain.ErrNotFound simulates the stale/missed lookup; the row seeded in `existing` is
// what the subsequent claim conflicts against. Deleting the
// `res.HubspotURL = hubspotURLFromResult(existing.Result)` assignment at THIS call site
// (distinct from line 1425's) would leave every other hubspotUrl-seam test green while
// this test fails. Likewise for this site's `res.Warnings = platformWarningsFromResult(...)`.
func TestOrchestrator_ClaimConflictReuseCarriesHubspotURL(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{
		byPlatformErr: domain.ErrNotFound,
		existing: map[string]*model.Campaign{
			"b1|" + string(model.ProviderHubSpot): {
				ID: "existing-hs2", PlatformCampaignID: "999",
				Result: []byte(hubspotSeamResultBlob),
			},
		},
	}
	disp := &countingDispatcher{}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderHubSpot: disp,
	})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, err := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderHubSpot}, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	j := waitForTerminal(t, jobs, id)
	if j.Status != model.JobSucceeded {
		t.Fatalf("status = %s, want succeeded", j.Status)
	}
	if !strings.Contains(string(j.Result), "https://app.hubspot.com/email/8112310/edit/999/settings") {
		t.Errorf("result = %s, want it to carry the claim-conflict row's hubspot_url", j.Result)
	}
	assertJobCarriesHubspotWarning(t, j.Result)
	assertJobCarriesABTestVariantID(t, j.Result)
	disp.mu.Lock()
	calls := disp.calls
	disp.mu.Unlock()
	if calls != 0 {
		t.Errorf("Dispatch called %d times, want 0 (the claim conflict must reuse, not dispatch)", calls)
	}
}

// hubspotSeamWarning is the hero-image warning the three CarriesHubspotURL tests seed
// in the campaign's Result blob.
const hubspotSeamWarning = "The hero image was not attached: synthetic warning."

// hubspotSeamVariantID is the A/B variant B id the three CarriesHubspotURL tests seed in the
// campaign's Result blob, under abTestVariant.id (the shape campaignFromHubSpot writes).
const hubspotSeamVariantID = "1000"

// hubspotSeamResultBlob is the campaign Result blob the three CarriesHubspotURL tests seed: the
// deep link, the hero-image warning and the A/B variant, so one blob drives all three
// assignments at each of dispatchPlatform's call sites (fresh dispatch, fast-path reuse,
// claim-conflict reuse). Deleting `res.ABTestVariantID = abTestVariantIDFromResult(...)` at a
// site leaves TestABTestVariantIDFromResult and TestBriefService_GetJob_ABTestVariantID green
// while that site's test fails on assertJobCarriesABTestVariantID.
const hubspotSeamResultBlob = `{"hubspotUrl":"https://app.hubspot.com/email/8112310/edit/999/settings","warnings":["` + hubspotSeamWarning + `"],"abTestVariant":{"id":"` + hubspotSeamVariantID + `","name":"Issue (Variation B)"}}`

// assertJobCarriesABTestVariantID asserts the persisted job result carries the HubSpot
// platform's ab_test_variant_id, read from the campaign's Result blob at the dispatch call site.
func assertJobCarriesABTestVariantID(t *testing.T, result json.RawMessage) {
	t.Helper()
	var stored []struct {
		Platform        string `json:"platform"`
		ABTestVariantID string `json:"ab_test_variant_id"`
	}
	if err := json.Unmarshal(result, &stored); err != nil {
		t.Fatalf("job result is not a platform-result array: %v (%s)", err, result)
	}
	for _, p := range stored {
		if p.Platform == string(model.ProviderHubSpot) && p.ABTestVariantID == hubspotSeamVariantID {
			return
		}
	}
	t.Errorf("result = %s, want the HubSpot platform's ab_test_variant_id to be %q", result, hubspotSeamVariantID)
}

// assertJobCarriesHubspotWarning asserts the persisted job result carries the HubSpot
// platform's Warnings, read from the campaign's Result blob at the dispatch call site.
func assertJobCarriesHubspotWarning(t *testing.T, result json.RawMessage) {
	t.Helper()
	var stored []struct {
		Platform string   `json:"platform"`
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal(result, &stored); err != nil {
		t.Fatalf("job result is not a platform-result array: %v (%s)", err, result)
	}
	for _, p := range stored {
		if p.Platform == string(model.ProviderHubSpot) && slices.Contains(p.Warnings, hubspotSeamWarning) {
			return
		}
	}
	t.Errorf("result = %s, want the HubSpot platform's warnings to carry %q", result, hubspotSeamWarning)
}

// freshHubspotCreateDispatcher simulates a HubSpot dispatch that actually runs (no
// existing row to reuse) and succeeds, returning a campaign whose Result carries
// "hubspotUrl" — the shape internal/dispatch/hubspot.go's campaignFromHubSpot writes.
type freshHubspotCreateDispatcher struct{}

func (freshHubspotCreateDispatcher) Dispatch(_ context.Context, _ *model.CampaignBrief, p model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	return &model.Campaign{
		PlatformCampaignID: "pc-" + string(p),
		Status:             "created",
		CampaignName:       "n",
		Result:             json.RawMessage(hubspotSeamResultBlob),
	}, nil
}

// TestOrchestrator_FreshDispatchCarriesHubspotURL drives dispatchPlatform's THIRD
// hubspotURLFromResult call site (orchestrator.go:1792, at the end of a successful FRESH
// dispatch — no existing row to reuse) in isolation from the two reuse sites above.
// Deleting the `res.HubspotURL = hubspotURLFromResult(campaign.Result)` assignment there
// would leave every reuse-path and read-path hubspotUrl test green while this test fails,
// and so would deleting this site's `res.Warnings = platformWarningsFromResult(...)`.
func TestOrchestrator_FreshDispatchCarriesHubspotURL(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderHubSpot: freshHubspotCreateDispatcher{},
	})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, err := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderHubSpot}, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	j := waitForTerminal(t, jobs, id)
	if j.Status != model.JobSucceeded {
		t.Fatalf("status = %s, want succeeded", j.Status)
	}
	if !strings.Contains(string(j.Result), "https://app.hubspot.com/email/8112310/edit/999/settings") {
		t.Errorf("result = %s, want it to carry the freshly-dispatched campaign's hubspot_url", j.Result)
	}
	assertJobCarriesHubspotWarning(t, j.Result)
	assertJobCarriesABTestVariantID(t, j.Result)
}

// TestOrchestrator_ClaimErrorIsFailure verifies that a failure to claim the
// dispatch slot is recorded as a platform failure and the dispatcher is never
// called (so no create can duplicate).
func TestOrchestrator_ClaimErrorIsFailure(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{claimErr: errors.New("db down")}
	disp := &countingDispatcher{}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds: disp,
	})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, _ := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
	j := waitForTerminal(t, jobs, id)
	if j.Status != model.JobFailed {
		t.Errorf("status = %s, want failed", j.Status)
	}
	disp.mu.Lock()
	calls := disp.calls
	disp.mu.Unlock()
	if calls != 0 {
		t.Errorf("Dispatch called %d times, want 0 (must not create when the claim failed)", calls)
	}
}

// TestOrchestrator_IdempotencyLookupErrorIsFailure verifies that a REAL DB error
// from the idempotency lookup (GetCampaignByPlatform) — anything other than
// ErrNotFound — is surfaced as a platform failure and the dispatcher is never
// called. Otherwise a transient read failure would be treated like "no existing
// campaign" and dispatch could duplicate an existing-but-unloaded campaign.
func TestOrchestrator_IdempotencyLookupErrorIsFailure(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{byPlatformErr: errors.New("db connection reset")}
	disp := &countingDispatcher{}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds: disp,
	})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, _ := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
	j := waitForTerminal(t, jobs, id)
	if j.Status != model.JobFailed {
		t.Errorf("status = %s, want failed", j.Status)
	}
	disp.mu.Lock()
	calls := disp.calls
	disp.mu.Unlock()
	if calls != 0 {
		t.Errorf("Dispatch called %d times, want 0 (a lookup error must not fall through to dispatch)", calls)
	}
	if len(camps.upserted) != 0 {
		t.Errorf("upserted %d campaigns, want 0 (no create on a lookup error)", len(camps.upserted))
	}
}

// TestOrchestrator_AlreadyClaimedPendingSkips verifies that when another worker
// holds the pending claim (no upstream id yet), this worker does not dispatch and
// the skip is NOT recorded as a terminal failure: a single skipped platform is a
// deferral to the owning dispatch, so the job terminalizes as succeeded (not
// failed, which would be spurious; not left running, which the staleness sweeper
// would later fail), rather than the old behavior of falsely failing it.
func TestOrchestrator_AlreadyClaimedPendingSkips(t *testing.T) {
	jobs := newFakeJobRepo()
	// Seed a pending claim (no upstream id) for the pair, so ClaimCampaignDispatch
	// returns not-claimed with a still-pending row.
	camps := &fakeCampaignRepo{existing: map[string]*model.Campaign{
		"b1|" + string(model.ProviderGoogleAds): {ID: "c1", Status: "pending", PlatformCampaignID: ""},
	}}
	disp := &countingDispatcher{}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds: disp,
	})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, _ := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
	// A skipped platform (owned by a concurrent dispatch) is a deferral, not a
	// failure — the job terminalizes as SUCCEEDED (not stuck-running, which the
	// recovery sweeper would later fail; not failed, which would be spurious).
	j := waitForFinalized(t, jobs, id)
	if j.Status != model.JobSucceeded {
		t.Errorf("status = %s, want succeeded (a lone skipped platform is a deferral, terminalizes succeeded)", j.Status)
	}
	disp.mu.Lock()
	calls := disp.calls
	disp.mu.Unlock()
	if calls != 0 {
		t.Errorf("Dispatch called %d times, want 0 (another worker holds the claim)", calls)
	}
	if !strings.Contains(string(j.Result), "another concurrent dispatch owns") {
		t.Errorf("result = %s, want a concurrent-owner skip message", j.Result)
	}
	if !strings.Contains(string(j.Result), "\"skipped\":true") {
		t.Errorf("result = %s, want the platform marked skipped:true", j.Result)
	}
}

// TestClaimCampaignDispatch_ConcurrentSingleWinner exercises the ACTUAL race the
// single-flight claim guards against: N goroutines calling ClaimCampaignDispatch
// for the SAME (brief, platform) at the same time. Exactly one must win
// (claimed=true) and every loser must cleanly observe claimed=false with no error
// and the SAME pending row — the ON CONFLICT (brief_id, platform) DO NOTHING
// arbitration the design leans on. The prior claim tests only pre-seed a claimed
// row and call Start once, so they never run two claimers concurrently.
func TestClaimCampaignDispatch_ConcurrentSingleWinner(t *testing.T) {
	// The fake repo models ON CONFLICT DO NOTHING under a mutex: first caller
	// inserts + returns claimed=true; every later caller sees the existing row and
	// returns claimed=false — the same arbitration Postgres provides.
	repo := &fakeCampaignRepo{}

	const n = 32
	var (
		wg     sync.WaitGroup
		start  = make(chan struct{})
		mu     sync.Mutex
		wins   int
		errs   int
		rowIDs = map[*model.Campaign]struct{}{}
	)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start // release all goroutines at once to maximize contention
			claimed, row, err := repo.ClaimCampaignDispatch(
				context.Background(), "cncf", "b1", model.ProviderGoogleAds, model.VariantDefault, model.FirstSlotVersion, "job1", nil, model.CampaignLabels{})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs++
				return
			}
			if claimed {
				wins++
			}
			if row != nil {
				rowIDs[row] = struct{}{}
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if errs != 0 {
		t.Errorf("got %d errors; every claimer (winner or loser) must return nil error", errs)
	}
	if wins != 1 {
		t.Errorf("exactly one goroutine must win the claim, got %d winners", wins)
	}
	if len(rowIDs) != 1 {
		t.Errorf("all claimers must observe the SAME pending row, got %d distinct rows", len(rowIDs))
	}
}

// TestOrchestrator_SkipDoesNotFailAlongsideSuccess verifies that when one
// platform succeeds and another is skipped (owned by a concurrent dispatch), the
// job is not falsely reported failed/partial: with a real success and no real
// failure, an outstanding skip (a deferral to the owner) terminalizes the job as
// succeeded rather than a spurious failure/partial or a stuck running state.
func TestOrchestrator_SkipDoesNotFailAlongsideSuccess(t *testing.T) {
	jobs := newFakeJobRepo()
	// LinkedIn is already held pending by another dispatch; Google Ads is free.
	camps := &fakeCampaignRepo{existing: map[string]*model.Campaign{
		"b1|" + string(model.ProviderLinkedInAds): {ID: "c1", Status: "pending", PlatformCampaignID: ""},
	}}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds:   okDispatcher{},
		model.ProviderLinkedInAds: okDispatcher{},
	})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, _ := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds, model.ProviderLinkedInAds}, nil)
	j := waitForFinalized(t, jobs, id)
	if j.Status != model.JobSucceeded {
		t.Errorf("status = %s, want succeeded (a skip alongside a success terminalizes succeeded, not failed/partial/stuck)", j.Status)
	}
}

func TestAggregateStatus(t *testing.T) {
	cases := []struct {
		name    string
		results []platformResult
		want    model.JobStatus
	}{
		{"all ok", []platformResult{{OK: true}, {OK: true}}, model.JobSucceeded},
		{"all fail", []platformResult{{OK: false}, {OK: false}}, model.JobFailed},
		{"mixed", []platformResult{{OK: true}, {OK: false}}, model.JobPartial},
		// A single-flight SKIP is a deferral to the owning dispatch, not a failure
		// and not this job's work to finish: it terminalizes as succeeded (not stuck
		// running, which the sweeper would later fail).
		{"only skipped", []platformResult{{Skipped: true}}, model.JobSucceeded},
		{"skip + ok", []platformResult{{OK: true}, {Skipped: true}}, model.JobSucceeded},
		// A real failure still surfaces even when another platform was skipped.
		{"skip + fail", []platformResult{{OK: false}, {Skipped: true}}, model.JobPartial},
		{"ok + fail + skip", []platformResult{{OK: true}, {OK: false}, {Skipped: true}}, model.JobPartial},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := aggregateStatus(tc.results); got != tc.want {
				t.Errorf("aggregateStatus = %s, want %s", got, tc.want)
			}
		})
	}
}

// emptyIDDispatcher returns a non-nil campaign with no upstream id — a
// misbehaving dispatcher that must be recorded as a failure, not ok.
type emptyIDDispatcher struct{}

func (emptyIDDispatcher) Dispatch(_ context.Context, _ *model.CampaignBrief, _ model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	return &model.Campaign{PlatformCampaignID: "", Status: "active", CampaignName: "n"}, nil
}

// TestOrchestrator_EmptyUpstreamIDIsFailure verifies a dispatched campaign with
// no PlatformCampaignID is reported as a failure (not ok) and not persisted.
func TestOrchestrator_EmptyUpstreamIDIsFailure(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds: emptyIDDispatcher{},
	})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, _ := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
	j := waitForTerminal(t, jobs, id)
	if j.Status != model.JobFailed {
		t.Errorf("status = %s, want failed", j.Status)
	}
	if len(camps.upserted) != 0 {
		t.Errorf("upserted %d, want 0 (empty upstream id must not persist)", len(camps.upserted))
	}
}

// TestOrchestrator_ReusesExistingWhenDispatcherGone verifies the idempotency
// guard runs before dispatcher resolution: an already-persisted platform is
// reported ok on retry even if its dispatcher is no longer registered.
func TestOrchestrator_ReusesExistingWhenDispatcherGone(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{existing: map[string]*model.Campaign{
		"b1|" + string(model.ProviderGoogleAds): {ID: "c1", PlatformCampaignID: "pc-google-ads"},
	}}
	// No dispatchers registered at all.
	orch := NewOrchestrator(camps, jobs, nil)
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, _ := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
	j := waitForTerminal(t, jobs, id)
	if j.Status != model.JobSucceeded {
		t.Errorf("status = %s, want succeeded (existing campaign reused despite no dispatcher)", j.Status)
	}
	if !strings.Contains(string(j.Result), "pc-google-ads") {
		t.Errorf("result = %s, want the reused upstream id", j.Result)
	}
}

// panicDispatcher panics — a misbehaving dispatcher that must not crash the
// process; the orchestrator must record it as a failure.
type panicDispatcher struct{}

func (panicDispatcher) Dispatch(_ context.Context, _ *model.CampaignBrief, _ model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	panic("boom in dispatcher")
}

// TestOrchestrator_RecoversFromDispatcherPanic verifies a panicking dispatcher
// is recovered and recorded as a failure rather than crashing the goroutine.
func TestOrchestrator_RecoversFromDispatcherPanic(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds: panicDispatcher{},
	})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, _ := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
	j := waitForTerminal(t, jobs, id)
	if j.Status != model.JobFailed {
		t.Errorf("status = %s, want failed", j.Status)
	}
	// The panic value must not leak into the client-facing result.
	if strings.Contains(string(j.Result), "boom in dispatcher") {
		t.Errorf("result leaked the panic value: %s", j.Result)
	}
}

// persistErrCampaignRepo fails UpsertCampaign with a raw DB-like error.
type persistErrCampaignRepo struct{ fakeCampaignRepo }

func (r *persistErrCampaignRepo) UpsertCampaign(context.Context, *model.Campaign, domain.CampaignIndexPayloadFunc) (*model.Campaign, error) {
	return nil, errors.New("pq: duplicate key value violates unique constraint \"campaigns_pkey\"")
}

// TestOrchestrator_PersistErrorIsSanitized verifies a raw persistence error is
// not surfaced verbatim in the client-facing job result.
func TestOrchestrator_PersistErrorIsSanitized(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &persistErrCampaignRepo{}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds: okDispatcher{},
	})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, _ := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
	j := waitForTerminal(t, jobs, id)
	if j.Status != model.JobFailed {
		t.Errorf("status = %s, want failed", j.Status)
	}
	if strings.Contains(string(j.Result), "pq:") || strings.Contains(string(j.Result), "constraint") {
		t.Errorf("result leaked raw DB error: %s", j.Result)
	}
	// The message is sanitized but the upstream id is preserved so the orphaned
	// campaign isn't lost.
	if !strings.Contains(string(j.Result), "failed to record it") {
		t.Errorf("result = %s, want the sanitized message", j.Result)
	}
	if !strings.Contains(string(j.Result), "pc-google-ads") {
		t.Errorf("result = %s, want the upstream id preserved for reconciliation", j.Result)
	}
}

// claimCountingCampaignRepo records that each dispatch went through the claim.
type claimCountingCampaignRepo struct {
	fakeCampaignRepo
	cmu    sync.Mutex
	claims int
}

func (r *claimCountingCampaignRepo) ClaimCampaignDispatch(ctx context.Context, projectID, briefID string, p model.Provider, variant string, slotVersion int, jobID string, by *model.Actor, labels model.CampaignLabels) (bool, *model.Campaign, error) {
	r.cmu.Lock()
	r.claims++
	r.cmu.Unlock()
	// Forward the RECEIVED variant, not a hardcoded default. A wrapper that substitutes
	// the slot key would claim the default slot for every dispatch routed through it and
	// hide exactly the variant-routing regression this PR exists to prevent — the same
	// "a fake that does not model the key hides the bug" class the PR argues elsewhere.
	return r.fakeCampaignRepo.ClaimCampaignDispatch(ctx, projectID, briefID, p, variant, slotVersion, jobID, by, labels)
}

// ClaimNewCampaignVersion counts too: a versioned platform claims through it (#737).
func (r *claimCountingCampaignRepo) ClaimNewCampaignVersion(ctx context.Context, projectID, briefID string, p model.Provider, variant string, slotVersion int, jobID string, by *model.Actor, labels model.CampaignLabels, seen *domain.SlotSeen) (bool, *model.Campaign, error) {
	if r.slotVersionUsed(briefID, p, variant, slotVersion) {
		return false, nil, domain.ErrSlotVersionUsed
	}
	if unseen := r.unseenLiveRow(briefID, p, variant, slotVersion, seen); unseen != nil {
		return false, unseen, domain.ErrSlotChangedSinceRead
	}
	return r.ClaimCampaignDispatch(ctx, projectID, briefID, p, variant, slotVersion, jobID, by, labels)
}

// TestOrchestrator_DispatchGoesThroughClaim verifies each per-platform dispatch
// claims the (brief, platform) single-flight slot.
func TestOrchestrator_DispatchGoesThroughClaim(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &claimCountingCampaignRepo{}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds:   okDispatcher{},
		model.ProviderLinkedInAds: okDispatcher{},
	})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, _ := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds, model.ProviderLinkedInAds}, nil)
	waitForTerminal(t, jobs, id)
	camps.cmu.Lock()
	defer camps.cmu.Unlock()
	if camps.claims != 2 {
		t.Errorf("ClaimCampaignDispatch called %d times, want 2 (one per platform)", camps.claims)
	}
}

// blockingDispatcher blocks until released, to test shutdown draining.
type blockingDispatcher struct {
	started chan struct{}
	release chan struct{}
}

func (d *blockingDispatcher) Dispatch(_ context.Context, _ *model.CampaignBrief, p model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	close(d.started)
	<-d.release
	return &model.Campaign{PlatformCampaignID: "pc-" + string(p), Status: "active", CampaignName: "n"}, nil
}

// TestOrchestrator_ShutdownDrainsInFlight verifies Shutdown waits for an
// in-flight dispatch to finish before returning.
func TestOrchestrator_ShutdownDrainsInFlight(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{}
	disp := &blockingDispatcher{started: make(chan struct{}), release: make(chan struct{})}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds: disp,
	})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	_, _ = orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
	<-disp.started // dispatch is now in-flight

	shutdownReturned := make(chan error, 1)
	go func() {
		shutdownReturned <- orch.Shutdown(context.Background(), 5*time.Second)
	}()

	// Shutdown must NOT return while the dispatch is blocked.
	select {
	case err := <-shutdownReturned:
		t.Fatalf("Shutdown returned (err=%v) before in-flight dispatch finished", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(disp.release) // let dispatch complete
	select {
	case err := <-shutdownReturned:
		if err != nil {
			t.Errorf("Shutdown err = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Shutdown did not return after dispatch completed")
	}
}

// TestOrchestrator_ShutdownGraceHonorsContextCancel verifies that during the
// post-cancel grace wait, a caller CANCEL of ctx (not just its deadline) ends
// the wait promptly instead of blocking the full CancelGracePeriod.
func TestOrchestrator_ShutdownGraceHonorsContextCancel(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{}
	ctxSeen := make(chan context.Context, 1)
	disp := &ctxCapturingDispatcher{started: make(chan struct{}), release: make(chan struct{}), ctxSeen: ctxSeen}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderGoogleAds: disp})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	_, _ = orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
	<-disp.started
	<-ctxSeen

	// A cancelable ctx with no deadline; the dispatch never releases, so Shutdown
	// enters the grace wait. Cancelling ctx must unblock it well before the full
	// CancelGracePeriod.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- orch.Shutdown(ctx, 10*time.Millisecond) }()

	// Let the drain window elapse so Shutdown is in the grace wait, then cancel.
	time.Sleep(40 * time.Millisecond)
	start := time.Now()
	cancel()
	select {
	case <-done: //nolint:errcheck // only the timing after cancel is under test, not the returned error
	case <-time.After(2 * time.Second):
		t.Fatal("Shutdown did not return after ctx cancel during grace")
	}
	if elapsed := time.Since(start); elapsed >= CancelGracePeriod {
		t.Errorf("grace wait took %v after cancel; did not observe ctx cancellation", elapsed)
	}
	close(disp.release)
}

// TestOrchestrator_RecoverySweeperStopsOnShutdown verifies the background
// recovery sweeper is tracked by the wait group and stops promptly on Shutdown
// (it must not block the drain until a ticker fires), so Shutdown returns
// quickly with no in-flight dispatch.
func TestOrchestrator_RecoverySweeperStopsOnShutdown(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{}
	orch := NewOrchestrator(camps, jobs, nil)
	orch.StartRecoverySweeper()

	done := make(chan error, 1)
	go func() { done <- orch.Shutdown(context.Background(), 5*time.Second) }()

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Shutdown err = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Shutdown did not return promptly; sweeper likely blocked the drain")
	}
	// The sweeper interval (5m) is far longer than this test, so FailStuckJobs
	// must not have been called by a tick — it stopped on the stop signal.
	if c := jobs.failStuckCallCount(); c != 0 {
		t.Errorf("FailStuckJobs called %d times; sweeper should have stopped before any tick", c)
	}
}

// TestOrchestrator_StartRejectedAfterShutdown verifies Start refuses new work
// once Shutdown has been initiated.
func TestOrchestrator_StartRejectedAfterShutdown(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds: okDispatcher{},
	})
	if err := orch.Shutdown(context.Background(), 5*time.Second); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	if _, err := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil); err == nil {
		t.Fatal("expected Start to be rejected after Shutdown")
	}
}

// TestFailStuckJobs verifies the recovery scan fails only non-terminal jobs.
func TestFailStuckJobs(t *testing.T) {
	jobs := newFakeJobRepo()
	jobs.jobs["j-queued"] = &model.CampaignJob{ID: "j-queued", Status: model.JobQueued}
	jobs.jobs["j-running"] = &model.CampaignJob{ID: "j-running", Status: model.JobRunning}
	jobs.jobs["j-done"] = &model.CampaignJob{ID: "j-done", Status: model.JobSucceeded}

	n, err := jobs.FailStuckJobs(context.Background(), "restarted")
	if err != nil {
		t.Fatalf("FailStuckJobs: %v", err)
	}
	if n != 2 {
		t.Errorf("failed %d jobs, want 2 (queued+running)", n)
	}
	if jobs.jobs["j-done"].Status != model.JobSucceeded {
		t.Errorf("terminal job was altered: %s", jobs.jobs["j-done"].Status)
	}
	if jobs.jobs["j-queued"].Status != model.JobFailed || jobs.jobs["j-running"].Status != model.JobFailed {
		t.Error("non-terminal jobs were not failed")
	}
}

// TestOrchestrator_ShutdownCancelsOnTimeout verifies that when the drain deadline
// expires, Shutdown cancels the in-flight run's context (rather than leaving it
// running against a closing pool).
func TestOrchestrator_ShutdownCancelsOnTimeout(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{}
	ctxSeen := make(chan context.Context, 1)
	disp := &ctxCapturingDispatcher{started: make(chan struct{}), release: make(chan struct{}), ctxSeen: ctxSeen}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderGoogleAds: disp})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	_, _ = orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
	<-disp.started
	dctx := <-ctxSeen

	// Drain with an already-past deadline so Shutdown times out immediately and
	// cancels the run context.
	deadctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	_ = orch.Shutdown(deadctx, time.Millisecond)

	select {
	case <-dctx.Done():
		// good: the dispatch context was cancelled by Shutdown's timeout path.
	case <-time.After(time.Second):
		t.Error("dispatch context was not cancelled after drain timeout")
	}
	close(disp.release)
}

// TestOrchestrator_ShutdownGraceBoundedByContext verifies that when the drain
// deadline elapses while a dispatch is still stuck, the post-cancel grace wait
// does not exceed the caller's context budget (it must not add a full,
// wall-clock CancelGracePeriod on top of an already-expired deadline).
func TestOrchestrator_ShutdownGraceBoundedByContext(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{}
	ctxSeen := make(chan context.Context, 1)
	disp := &ctxCapturingDispatcher{started: make(chan struct{}), release: make(chan struct{}), ctxSeen: ctxSeen}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderGoogleAds: disp})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	_, _ = orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
	<-disp.started
	<-ctxSeen // drain the captured ctx so Dispatch can proceed to <-release

	// Short drain budget; the dispatch never releases, so Shutdown must hit the
	// deadline path and then wait at most the remaining budget for the grace,
	// NOT the full CancelGracePeriod (which is >> this budget).
	const budget = 50 * time.Millisecond
	deadctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()

	start := time.Now()
	_ = orch.Shutdown(deadctx, time.Millisecond)
	elapsed := time.Since(start)

	// Allow generous slack for scheduling, but it must be far below the full
	// wall-clock CancelGracePeriod that the old (unbounded) timer would impose.
	if elapsed >= CancelGracePeriod {
		t.Errorf("Shutdown waited %v (>= full CancelGracePeriod %v); grace not bounded by context", elapsed, CancelGracePeriod)
	}
	close(disp.release)
}

// TestOrchestrator_ShutdownGivesGraceWhenBudgetRemains verifies the two phases
// are budgeted separately: when the drain window elapses but the OUTER ctx still
// has budget, Shutdown actually spends a post-cancel grace waiting for the
// cancelled dispatch to unwind — it must NOT return immediately (which would let
// Container.Close close the pool mid-finalize). This guards the regression where
// Close passed a ctx limited to only the drain timeout, leaving zero grace.
func TestOrchestrator_ShutdownGivesGraceWhenBudgetRemains(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{}
	ctxSeen := make(chan context.Context, 1)
	disp := &ctxCapturingDispatcher{started: make(chan struct{}), release: make(chan struct{}), ctxSeen: ctxSeen}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderGoogleAds: disp})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	_, _ = orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
	<-disp.started
	dctx := <-ctxSeen // the dispatch's own context, cancelled by rootCancel

	// Outer budget comfortably exceeds the tiny drain window, so after drain
	// times out there is real grace budget left.
	outerCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	graceObserved := make(chan struct{})
	go func() {
		// The dispatch releases only once it observes its context cancellation —
		// i.e. during the grace phase, proving grace actually ran.
		<-dctx.Done()
		close(graceObserved)
		close(disp.release)
	}()

	start := time.Now()
	_ = orch.Shutdown(outerCtx, 20*time.Millisecond)
	elapsed := time.Since(start)

	select {
	case <-graceObserved:
	default:
		t.Fatal("dispatch context was never cancelled; grace phase did not run")
	}
	// Shutdown must have waited past the drain window (the grace phase happened),
	// but well within the outer budget.
	if elapsed < 20*time.Millisecond {
		t.Errorf("Shutdown returned in %v, before the drain window elapsed; grace phase was skipped", elapsed)
	}
	if elapsed >= time.Second {
		t.Errorf("Shutdown waited %v, at/over the full outer budget", elapsed)
	}
}

type ctxCapturingDispatcher struct {
	started chan struct{}
	release chan struct{}
	ctxSeen chan context.Context
}

func (d *ctxCapturingDispatcher) Dispatch(ctx context.Context, _ *model.CampaignBrief, p model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	d.ctxSeen <- ctx
	close(d.started)
	<-d.release
	return &model.Campaign{PlatformCampaignID: "pc-" + string(p), Status: "active", CampaignName: "n"}, nil
}

// TestOrchestrator_NoDispatcherDoesNotLeavePendingClaim verifies that when no
// dispatcher is registered, no pending claim row is left behind (which would
// permanently block the pair).
func TestOrchestrator_NoDispatcherDoesNotLeavePendingClaim(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{}
	orch := NewOrchestrator(camps, jobs, nil) // no dispatchers
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, _ := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
	waitForTerminal(t, jobs, id)
	camps.mu.Lock()
	defer camps.mu.Unlock()
	// No claim should have been inserted (dispatcher checked first), so existing
	// is empty and no pending row blocks the pair.
	if _, ok := camps.existing["b1|"+string(model.ProviderGoogleAds)]; ok {
		t.Error("a pending claim row was left behind for a platform with no dispatcher")
	}
}

// preCreateErrDispatcher fails with an error that signals no upstream create.
type preCreateErr struct{}

func (preCreateErr) Error() string          { return "invalid input" }
func (preCreateErr) NoUpstreamCreate() bool { return true }

type preCreateErrDispatcher struct{}

func (preCreateErrDispatcher) Dispatch(_ context.Context, _ *model.CampaignBrief, _ model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	return nil, preCreateErr{}
}

// TestOrchestrator_PreCreateErrorReleasesClaim verifies that a dispatcher error
// signalling no-upstream-create releases the claim (so the pair can be retried),
// unlike an ambiguous error which retains it.
func TestOrchestrator_PreCreateErrorReleasesClaim(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds: preCreateErrDispatcher{},
	})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, _ := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
	waitForTerminal(t, jobs, id)
	camps.mu.Lock()
	defer camps.mu.Unlock()
	// The pre-create error should have released the pending claim.
	if _, ok := camps.existing["b1|"+string(model.ProviderGoogleAds)]; ok {
		t.Error("pre-create dispatcher error should have released the pending claim")
	}
}

// partialResultDispatcher exercises the platform clients' partial-result
// contract: it returns a non-nil campaign carrying the created upstream id
// ALONGSIDE a (non-pre-create) error, as reddit/twitter clients do when the
// campaign POST succeeded but a later step failed.
type partialResultDispatcher struct{}

func (partialResultDispatcher) Dispatch(_ context.Context, _ *model.CampaignBrief, p model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	return &model.Campaign{PlatformCampaignID: "pc-orphan-" + string(p), Status: "active", CampaignName: "n"},
		errors.New("ad group creation failed after campaign was created")
}

// TestOrchestrator_PartialDispatchErrorPersistsUpstreamID verifies that when
// Dispatch returns a partial campaign (a created upstream id) together with an
// error, the retained pending row is stamped with that upstream id so the
// orphaned upstream campaign is reconcilable — and the claim is NOT released.
func TestOrchestrator_PartialDispatchErrorPersistsUpstreamID(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds: partialResultDispatcher{},
	})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, _ := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
	j := waitForTerminal(t, jobs, id)
	if j.Status != model.JobFailed {
		t.Errorf("status = %s, want failed", j.Status)
	}
	camps.mu.Lock()
	defer camps.mu.Unlock()
	// The claim must be RETAINED (not released) — the upstream campaign may exist.
	row, ok := camps.existing["b1|"+string(model.ProviderGoogleAds)]
	if !ok {
		t.Fatal("pending claim should be retained after a partial dispatch error, not released")
	}
	// The retained row must now carry the orphaned upstream id (reconcilable) and
	// remain 'pending' (a recoverable orphan, not a completed campaign).
	if row.PlatformCampaignID != "pc-orphan-"+string(model.ProviderGoogleAds) {
		t.Errorf("retained row PlatformCampaignID = %q, want the orphaned upstream id", row.PlatformCampaignID)
	}
	if row.Status != "pending" {
		t.Errorf("retained row Status = %q, want pending (recoverable orphan)", row.Status)
	}
	// The partial campaign must have been persisted via UpsertCampaign.
	if len(camps.upserted) != 1 {
		t.Errorf("upserted %d campaigns, want 1 (partial upstream id persisted)", len(camps.upserted))
	}
}

// idlessPartialResultDispatcher is partialResultDispatcher's id-less sibling: a campaign whose
// upstream id was never captured, carrying only a Result reconcile blob, alongside an error.
type idlessPartialResultDispatcher struct{}

func (idlessPartialResultDispatcher) Dispatch(_ context.Context, _ *model.CampaignBrief, _ model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	return &model.Campaign{Status: "unconfirmed", Result: json.RawMessage(`{"campaignName":"n"}`), CampaignName: "n"},
		errors.New("create could not be confirmed")
}

// A create that fails after the upstream campaign exists names that campaign on the job
// result (#576), not only the row it was recorded on, so the operator can find the half-built
// campaign in the ad account. An id-less partial has no id to give, and the field stays absent.
// When recording the partial fails, no row is named, and the job is the only place the id
// survives.
func TestOrchestrator_ARetainedPartialNamesItsUpstreamCampaign(t *testing.T) {
	cases := []struct {
		name       string
		repo       domain.CampaignRepository
		dispatcher PlatformDispatcher
		wantID     string
		wantRowID  bool
	}{
		{"with id", &fakeCampaignRepo{}, partialResultDispatcher{}, "pc-orphan-" + string(model.ProviderGoogleAds), true},
		{"id-less", &fakeCampaignRepo{}, idlessPartialResultDispatcher{}, "", true},
		{"with id, recording fails", &persistErrCampaignRepo{}, partialResultDispatcher{}, "pc-orphan-" + string(model.ProviderGoogleAds), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			jobs := newFakeJobRepo()
			orch := NewOrchestrator(tc.repo, jobs, map[model.Provider]PlatformDispatcher{
				model.ProviderGoogleAds: tc.dispatcher,
			})
			brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
			id, _ := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
			res := decodeResults(t, waitForTerminal(t, jobs, id))
			if len(res) != 1 || res[0].OK {
				t.Fatalf("result = %+v, want one failed result", res)
			}
			if res[0].CampaignID != tc.wantID {
				t.Errorf("campaign_id = %q, want %q", res[0].CampaignID, tc.wantID)
			}
			if (res[0].CampaignRowID != "") != tc.wantRowID {
				t.Errorf("campaign_row_id = %q, want set: %v", res[0].CampaignRowID, tc.wantRowID)
			}
		})
	}
}

// preCreateWithPartialDispatcher returns a NON-NIL campaign ALONGSIDE an error that
// claims NoUpstreamCreate. That pairing is self-contradictory: the error disowns the
// create while the campaign is evidence something was built for an upstream resource.
//
// This is the fixture shape the release guard must EXCLUDE, which is the whole point of
// writing it. PR #125's reap predicate was "verified" only against fixtures matching its
// own premise, so the test could never contradict the belief under test. A guard whose
// safety argument is a predicate is only pinned by a fixture that the predicate must
// refuse — so this dispatcher deliberately produces the disagreement, and the assertions
// below demand the claim survive it.
//
// withID toggles between the two real partial shapes: an id-carrying partial, and the
// id-less group-orphan whose id is empty BY DESIGN while a paid resource exists upstream.
// Both must retain; keying the guard on the id would release the second one.
type preCreateWithPartialDispatcher struct{ withID bool }

func (d preCreateWithPartialDispatcher) Dispatch(_ context.Context, _ *model.CampaignBrief, p model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	c := &model.Campaign{
		Status:       "unconfirmed",
		Result:       json.RawMessage(`{"campaignGroupId":"g1"}`),
		CampaignName: "n",
	}
	if d.withID {
		c.PlatformCampaignID = "pc-orphan-" + string(p)
	}
	return c, preCreateErr{}
}

// TestOrchestrator_PreCreateErrorWithPartialRetainsClaim pins the independent
// `campaign == nil` precondition on releasing a dispatch claim.
//
// Releasing here would delete the pending row and free the (brief, platform) slot, so the
// next dispatch would create a SECOND paid campaign for a brief that already has one. The
// dispatcher's NoUpstreamCreate is only its own assertion about its error; a non-nil
// campaign is evidence from the same return that contradicts it, and the money-losing
// direction is to believe the assertion.
//
// MUTATION CHECK (verified, compiling): reverting the guard to `if
// dispatchErrIsPreCreate(derr) {` fails both subtests — the claim is released and the row
// vanishes. Narrowing it to `campaign == nil || campaign.PlatformCampaignID == ""` still
// compiles and still fails id_less, which is why that subtest exists separately.
func TestOrchestrator_PreCreateErrorWithPartialRetainsClaim(t *testing.T) {
	for _, tc := range []struct {
		name   string
		withID bool
	}{
		{"id_carrying_partial", true},
		// The decisive case: the id is empty by design, so a guard keyed on the id
		// would route this straight back into the release path.
		{"id_less_group_orphan", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jobs := newFakeJobRepo()
			camps := &fakeCampaignRepo{}
			orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
				model.ProviderGoogleAds: preCreateWithPartialDispatcher{withID: tc.withID},
			})
			brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
			id, err := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			if j := waitForTerminal(t, jobs, id); j.Status != model.JobFailed {
				t.Errorf("status = %s, want failed", j.Status)
			}

			camps.mu.Lock()
			defer camps.mu.Unlock()
			row, ok := camps.existing[slotKey("b1", model.ProviderGoogleAds, model.VariantDefault)]
			if !ok {
				t.Fatal("claim was RELEASED after a pre-create error carrying a non-nil campaign; " +
					"the freed slot lets the next dispatch create a duplicate PAID campaign")
			}
			// Non-terminal, so a retry reconciles instead of reading it as a success.
			if row.Status != "pending" && row.Status != "unconfirmed" {
				t.Errorf("retained row Status = %q, want a non-terminal reconcilable status", row.Status)
			}
			// The orphan must be RECORDED, not just blocked — an anonymous claim is
			// indistinguishable from a live concurrent dispatch on a later retry.
			if len(camps.upserted) != 1 {
				t.Fatalf("upserted %d campaigns, want 1 (the partial must be persisted to be reconcilable)", len(camps.upserted))
			}
			if len(camps.upserted[0].Result) == 0 {
				t.Error("persisted partial carries no Result blob, so the orphan is not reconcilable")
			}
		})
	}
}

// gatedDispatcher holds the claim WINNER inside Dispatch until the test releases it.
//
// It is NOT an n-party rendezvous, and deliberately so: the single-flight claim means only
// ONE caller ever reaches Dispatch for a given (brief, platform) — the losers are skipped
// before the provider is called. A barrier sized to N could therefore never be satisfied by
// arrivals, and a test that appeared to wait for N of them would in truth be waiting for
// nothing. What this gate buys is real: it pins the winner INSIDE the provider call while
// the losing goroutines run their claim attempts, so the losers observe a live 'pending'
// row rather than a race that has already resolved. That is the ordering the skip path is
// specified against.
type gatedDispatcher struct {
	// entered is closed by the winner on arrival, so the test can wait for the dispatch
	// to be genuinely in flight rather than sleeping and hoping.
	entered chan struct{}
	// release gates the winner's return until the test opens it.
	release chan struct{}

	mu      sync.Mutex
	arrived int
}

// arrivals reports how many callers reached Dispatch. The single-flight claim makes the
// expected answer exactly 1, and the test asserts that rather than assuming it.
func (d *gatedDispatcher) arrivals() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.arrived
}

func (d *gatedDispatcher) Dispatch(_ context.Context, _ *model.CampaignBrief, _ model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	d.mu.Lock()
	d.arrived++
	first := d.arrived == 1
	d.mu.Unlock()
	if first {
		close(d.entered)
	}
	<-d.release
	return &model.Campaign{
		Status:       "unconfirmed",
		Result:       json.RawMessage(`{"campaignGroupId":"g1"}`),
		CampaignName: "n",
	}, preCreateErr{}
}

// TestOrchestrator_ConcurrentPreCreatePartialsKeepOneClaim proves the retain guard holds on
// the CONTENDED path: while one dispatch sits inside the provider call and will come back
// with the contradictory pairing, N-1 concurrent dispatches for the same (brief, platform)
// attempt the claim and must be SKIPPED — and none of them, nor the winner, may release the
// row.
//
// The losers are the point. They run their claim attempt against a live 'pending' row (the
// gate holds the winner in Dispatch until they have), so this exercises the skip path that
// the serial test cannot reach. With the guard reverted, the winner's release deletes the
// shared row and reopens the slot for a duplicate PAID create.
//
// MUTATION CHECK (verified, compiling): reverting the guard to `if
// dispatchErrIsPreCreate(derr) {` fails this test.
func TestOrchestrator_ConcurrentPreCreatePartialsKeepOneClaim(t *testing.T) {
	const parties = 4

	d := &gatedDispatcher{entered: make(chan struct{}), release: make(chan struct{})}

	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds: d,
	})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}

	ids := make([]string, 0, parties)
	var mu sync.Mutex
	var starters sync.WaitGroup
	start := func() {
		defer starters.Done()
		id, err := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
		if err != nil {
			return
		}
		mu.Lock()
		ids = append(ids, id)
		mu.Unlock()
	}

	// Launch the winner first and WAIT for it to be inside Dispatch. Without this the
	// losers could all run before any claim exists, and the test would degenerate into
	// the serial case that TestOrchestrator_PreCreateErrorWithPartialRetainsClaim
	// already covers.
	starters.Add(1)
	go start()
	select {
	case <-d.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("no dispatch reached the provider")
	}

	for range parties - 1 {
		starters.Add(1)
		go start()
	}
	starters.Wait()

	// Start returning is NOT the loser finishing: dispatch runs asynchronously, so a
	// loser's skip is recorded after its Start has already returned. Wait for every
	// LOSER's job to finalize BEFORE releasing the winner — that is what guarantees each
	// loser resolved its claim attempt against the still-held 'pending' row rather than
	// against a slot the winner had already settled. (The winner cannot finalize yet; it
	// is parked in Dispatch, so it is excluded here and waited for after the release.)
	mu.Lock()
	launched := append([]string(nil), ids...)
	mu.Unlock()
	if len(launched) != parties {
		t.Fatalf("Start succeeded for %d of %d parties; the contended path needs all of them", len(launched), parties)
	}
	// Poll until exactly one job remains unfinalized. That one is the winner, parked in
	// Dispatch behind the gate; every other job has recorded its skip. Polling rather
	// than sampling once is what makes this settled instead of racing — a loser that has
	// merely returned from Start has not yet written its result.
	deadline := time.Now().Add(5 * time.Second)
	var pending []string
	for time.Now().Before(deadline) {
		pending = pending[:0]
		for _, id := range launched {
			if j, _ := jobs.GetJob(context.Background(), "", id); len(j.Result) == 0 {
				pending = append(pending, id)
			}
		}
		if len(pending) == 1 {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if len(pending) != 1 {
		t.Fatalf("jobs still running = %d, want exactly 1 (the claim winner held in Dispatch)", len(pending))
	}

	// Every claim attempt has now resolved against the held row, so let the winner finish.
	close(d.release)

	for _, id := range launched {
		waitForFinalized(t, jobs, id)
	}

	if got := d.arrivals(); got != 1 {
		t.Errorf("dispatches that reached the provider = %d, want 1: the single-flight claim "+
			"must skip the losers rather than re-dispatching them", got)
	}

	// The losers must be recorded as SKIPPED, which is what makes this the contended
	// path rather than a second serial run. The count is compared against a literal, not
	// against `parties`, so shrinking `parties` cannot quietly turn this into the serial
	// case that TestOrchestrator_PreCreateErrorWithPartialRetainsClaim already covers —
	// it fails instead.
	var skipped int
	for _, id := range ids {
		j, _ := jobs.GetJob(context.Background(), "", id)
		var results []platformResult
		if err := json.Unmarshal(j.Result, &results); err != nil {
			t.Fatalf("decode job result: %v", err)
		}
		for _, r := range results {
			if r.Skipped {
				skipped++
			}
		}
	}
	const wantSkipped = 3 // parties-1 losers, pinned as a literal on purpose (see above)
	if skipped != wantSkipped {
		t.Errorf("skipped platform results = %d, want %d (one per claim loser); "+
			"without losers this test degenerates into the serial case", skipped, wantSkipped)
	}

	camps.mu.Lock()
	defer camps.mu.Unlock()
	if _, ok := camps.existing[slotKey("b1", model.ProviderGoogleAds, model.VariantDefault)]; !ok {
		t.Fatal("no claim survived the concurrent pre-create partials; the slot is free and " +
			"the next dispatch will create a duplicate PAID campaign")
	}
}

// blockingSweepJobRepo blocks inside FailStuckJobs until its context is
// cancelled, letting a test prove that cancelling the sweeper's context
// interrupts an in-flight sweep promptly (rather than the sweep running to its
// own timeout against a closing pool).
type blockingSweepJobRepo struct {
	fakeJobRepo
	entered chan struct{}
}

func (r *blockingSweepJobRepo) FailStuckJobs(ctx context.Context, _ string) (int64, error) {
	select {
	case r.entered <- struct{}{}:
	default:
	}
	<-ctx.Done() // block until the sweeper's context is cancelled
	return 0, ctx.Err()
}

// TestOrchestrator_SweeperInterruptedOnShutdown verifies that a sweep already
// blocked in the DB is interrupted PROMPTLY when Shutdown cancels the sweeper's
// dedicated context, and that Shutdown still completes within budget. Uses a
// tiny sweep interval so a sweep starts quickly, and a repo whose FailStuckJobs
// blocks until its context is cancelled.
func TestOrchestrator_SweeperInterruptedOnShutdown(t *testing.T) {
	jobs := &blockingSweepJobRepo{
		fakeJobRepo: fakeJobRepo{jobs: map[string]*model.CampaignJob{}},
		entered:     make(chan struct{}, 1),
	}
	camps := &fakeCampaignRepo{}
	orch := NewOrchestrator(camps, jobs, nil)
	// Drive the sweeper on a very short interval so a sweep begins promptly. The
	// sweeper reads sweeperCtx, so overriding the interval doesn't affect the
	// cancellation path under test.
	orch.sweeperCtx, orch.sweeperCancel = context.WithCancel(context.Background())
	orch.wg.Add(1)
	go func() {
		defer orch.wg.Done()
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-orch.sweeperCtx.Done():
				return
			case <-ticker.C:
				sctx, cancel := context.WithTimeout(orch.sweeperCtx, jobFinalizeTimeout)
				_, _ = jobs.FailStuckJobs(sctx, "x")
				cancel()
			}
		}
	}()

	// Wait until a sweep is actually blocked inside FailStuckJobs.
	select {
	case <-jobs.entered:
	case <-time.After(time.Second):
		t.Fatal("sweep never started")
	}

	// Shutdown must cancel the sweeper's context (interrupting the blocked sweep)
	// and return quickly — well under the jobFinalizeTimeout the sweep would
	// otherwise wait for.
	done := make(chan error, 1)
	start := time.Now()
	go func() { done <- orch.Shutdown(context.Background(), 5*time.Second) }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Shutdown err = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Shutdown did not return; blocked sweep was not interrupted")
	}
	if elapsed := time.Since(start); elapsed >= jobFinalizeTimeout {
		t.Errorf("Shutdown took %v (>= jobFinalizeTimeout %v); sweep was not interrupted promptly", elapsed, jobFinalizeTimeout)
	}
}

// ctxAssertingCampaignRepo asserts UpsertCampaign is invoked with a live (not
// cancelled) context — proving the post-provider persist runs on a context
// detached from the cancelled dispatch context.
type ctxAssertingCampaignRepo struct {
	fakeCampaignRepo
	upsertCtxErr error // context error observed inside UpsertCampaign
	upsertCalled chan struct{}
}

func (r *ctxAssertingCampaignRepo) UpsertCampaign(ctx context.Context, c *model.Campaign, indexPayload domain.CampaignIndexPayloadFunc) (*model.Campaign, error) {
	r.mu.Lock()
	r.upsertCtxErr = ctx.Err()
	r.mu.Unlock()
	// Pass the builder THROUGH rather than dropping it: swallowing it here would hide whether
	// a shutdown-window persist still co-commits its index message.
	got, err := r.fakeCampaignRepo.UpsertCampaign(ctx, c, indexPayload)
	// Signalled AFTER the embedded repo has recorded the row, not before. The waiting test
	// reads len(upserted) the moment this fires; closing first made that a race it usually
	// won on an idle laptop and lost on a loaded CI runner, reporting "persisted 0 campaigns"
	// against an implementation that was persisting correctly.
	close(r.upsertCalled)
	return got, err
}

// TestOrchestrator_PersistSurvivesDispatchCancel verifies that a provider result
// completing AFTER the dispatch context is cancelled (the phase-two shutdown
// grace) is still persisted: the upsert must run on a detached context, not the
// cancelled dispatch context, so the record of the created upstream campaign is
// not lost.
func TestOrchestrator_PersistSurvivesDispatchCancel(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &ctxAssertingCampaignRepo{upsertCalled: make(chan struct{})}
	ctxSeen := make(chan context.Context, 1)
	// The dispatcher returns its campaign only after observing cancellation, so the
	// persist step necessarily runs while the dispatch ctx is already cancelled.
	disp := &cancelThenReturnDispatcher{ctxSeen: ctxSeen}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderGoogleAds: disp})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, _ := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
	<-ctxSeen // dispatch is in-flight

	// Drain with an already-past deadline so Shutdown immediately cancels the run's
	// context, but give a real outer budget so the grace phase lets it finish.
	outerCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go func() { _ = orch.Shutdown(outerCtx, time.Millisecond) }()

	// The upsert must be reached and must see a LIVE context (detached), then the
	// job reaches a terminal state with the campaign persisted.
	select {
	case <-camps.upsertCalled:
	case <-time.After(2 * time.Second):
		t.Fatal("UpsertCampaign was never called; persist did not survive dispatch cancel")
	}
	camps.mu.Lock()
	upsertErr := camps.upsertCtxErr
	upsertCount := len(camps.upserted)
	camps.mu.Unlock()
	if upsertErr != nil {
		t.Errorf("UpsertCampaign ran on a cancelled context (%v); persist must use a detached context", upsertErr)
	}
	if upsertCount != 1 {
		t.Errorf("persisted %d campaigns, want 1 (created upstream campaign must be recorded)", upsertCount)
	}
	j := waitForTerminal(t, jobs, id)
	if j.Status != model.JobSucceeded {
		t.Errorf("status = %s, want succeeded", j.Status)
	}
}

// cancelThenReturnDispatcher waits until its context is cancelled, then returns a
// successful campaign — forcing the orchestrator's persist step to run while the
// dispatch context is already cancelled.
type cancelThenReturnDispatcher struct {
	ctxSeen chan context.Context
}

func (d *cancelThenReturnDispatcher) Dispatch(ctx context.Context, _ *model.CampaignBrief, p model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	d.ctxSeen <- ctx
	<-ctx.Done() // return only after Shutdown cancels the dispatch context
	return &model.Campaign{PlatformCampaignID: "pc-" + string(p), Status: "active", CampaignName: "n"}, nil
}

// TestBriefETagIsQuoted verifies the emitted ETag is a quoted entity-tag.
func TestBriefETagIsQuoted(t *testing.T) {
	if got := briefETag(3); got != `"3"` {
		t.Errorf("briefETag(3) = %q, want \"3\"", got)
	}
	// And the parser round-trips it.
	v, err := parseBriefIfMatch(strPtr(briefETag(7)))
	if err != nil || v != 7 {
		t.Errorf("round-trip of briefETag(7) = %d, %v; want 7, nil", v, err)
	}
}

// metricsOnlyDispatcher implements PlatformDispatcher + MetricsReader, recording the
// ReadMetrics call. Dispatch is never expected to be exercised by these tests.
type metricsOnlyDispatcher struct {
	metrics     *model.CampaignMetrics
	err         error
	gotWindow   model.MetricsWindow
	gotDeadline time.Time // deadline extracted from the context passed to ReadMetrics
}

func (metricsOnlyDispatcher) Dispatch(_ context.Context, _ *model.CampaignBrief, _ model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("Dispatch should not be called in these tests")
}

func (d *metricsOnlyDispatcher) ReadMetrics(ctx context.Context, _ string, _ model.Provider, _ *model.Campaign, window model.MetricsWindow) (*model.CampaignMetrics, error) {
	d.gotWindow = window
	// Record the deadline to verify the caller enforced a timeout.
	if deadline, ok := ctx.Deadline(); ok {
		d.gotDeadline = deadline
	}
	return d.metrics, d.err
}

// nonMetricsDispatcher implements only PlatformDispatcher — no MetricsReader — the same
// shape as a platform with no metrics-read capability wired (e.g. hubspot today).
type nonMetricsDispatcher struct{}

func (nonMetricsDispatcher) Dispatch(_ context.Context, _ *model.CampaignBrief, _ model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("Dispatch should not be called in these tests")
}

func TestOrchestrator_ReadCampaignMetrics_HappyPath(t *testing.T) {
	camps, jobs := &fakeCampaignRepo{}, newFakeJobRepo()
	disp := &metricsOnlyDispatcher{metrics: &model.CampaignMetrics{
		CampaignID: "555", Window: model.MetricsWindowLast30Days, Impressions: 1000, Clicks: 40, Ctr: 0.04,
	}}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds: disp,
	})
	campaign := &model.Campaign{PlatformCampaignID: "555"}

	m, err := orch.ReadCampaignMetrics(context.Background(), "proj-1", model.ProviderGoogleAds, campaign, model.MetricsWindowLast30Days)
	if err != nil {
		t.Fatalf("ReadCampaignMetrics: %v", err)
	}
	if m.Impressions != 1000 || m.Clicks != 40 {
		t.Errorf("got %+v", m)
	}
	if disp.gotWindow != model.MetricsWindowLast30Days {
		t.Errorf("window passed to dispatcher = %q, want last_30_days", disp.gotWindow)
	}
}

func TestOrchestrator_ReadCampaignMetrics_NotProvisioned(t *testing.T) {
	camps, jobs := &fakeCampaignRepo{}, newFakeJobRepo()
	disp := &metricsOnlyDispatcher{}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds: disp,
	})

	if _, err := orch.ReadCampaignMetrics(context.Background(), "proj-1", model.ProviderGoogleAds, &model.Campaign{}, model.MetricsWindowLast30Days); !errors.Is(err, ErrCampaignNotProvisioned) {
		t.Errorf("err = %v, want ErrCampaignNotProvisioned", err)
	}
	if _, err := orch.ReadCampaignMetrics(context.Background(), "proj-1", model.ProviderGoogleAds, nil, model.MetricsWindowLast30Days); !errors.Is(err, ErrCampaignNotProvisioned) {
		t.Errorf("err = %v, want ErrCampaignNotProvisioned", err)
	}
}

func TestOrchestrator_ReadCampaignMetrics_NoDispatcherRegistered(t *testing.T) {
	camps, jobs := &fakeCampaignRepo{}, newFakeJobRepo()
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{})

	campaign := &model.Campaign{PlatformCampaignID: "555"}
	if _, err := orch.ReadCampaignMetrics(context.Background(), "proj-1", model.ProviderGoogleAds, campaign, model.MetricsWindowLast30Days); !errors.Is(err, ErrMetricsUnsupported) {
		t.Errorf("err = %v, want ErrMetricsUnsupported", err)
	}
}

func TestOrchestrator_ReadCampaignMetrics_DispatcherNotAMetricsReader(t *testing.T) {
	camps, jobs := &fakeCampaignRepo{}, newFakeJobRepo()
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds: nonMetricsDispatcher{},
	})

	campaign := &model.Campaign{PlatformCampaignID: "555"}
	if _, err := orch.ReadCampaignMetrics(context.Background(), "proj-1", model.ProviderGoogleAds, campaign, model.MetricsWindowLast30Days); !errors.Is(err, ErrMetricsUnsupported) {
		t.Errorf("err = %v, want ErrMetricsUnsupported", err)
	}
}

func TestOrchestrator_ReadCampaignMetrics_DispatcherErrorPropagates(t *testing.T) {
	camps, jobs := &fakeCampaignRepo{}, newFakeJobRepo()
	wantErr := errors.New("boom")
	disp := &metricsOnlyDispatcher{err: wantErr}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds: disp,
	})

	campaign := &model.Campaign{PlatformCampaignID: "555"}
	if _, err := orch.ReadCampaignMetrics(context.Background(), "proj-1", model.ProviderGoogleAds, campaign, model.MetricsWindowLast30Days); !errors.Is(err, wantErr) {
		t.Errorf("err = %v, want %v", err, wantErr)
	}
}

func TestOrchestrator_ReadCampaignMetrics_NilNilReaderResultIsError(t *testing.T) {
	camps, jobs := &fakeCampaignRepo{}, newFakeJobRepo()
	disp := &metricsOnlyDispatcher{} // metrics == nil, err == nil
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds: disp,
	})

	campaign := &model.Campaign{PlatformCampaignID: "555"}
	m, err := orch.ReadCampaignMetrics(context.Background(), "proj-1", model.ProviderGoogleAds, campaign, model.MetricsWindowLast30Days)
	if err == nil {
		t.Fatal("expected an error when the MetricsReader returns (nil, nil), got nil")
	}
	if m != nil {
		t.Errorf("expected a nil result alongside the error, got %+v", m)
	}
}

func TestOrchestrator_ReadCampaignMetrics_EnforcesCallTimeout(t *testing.T) {
	camps, jobs := &fakeCampaignRepo{}, newFakeJobRepo()
	disp := &metricsOnlyDispatcher{metrics: &model.CampaignMetrics{
		CampaignID: "555", Window: model.MetricsWindowLast30Days, Impressions: 100, Clicks: 5, Ctr: 0.05,
	}}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds: disp,
	})
	campaign := &model.Campaign{PlatformCampaignID: "555"}

	callCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Bracket the call itself, not just the assertion, so the tolerance window covers exactly
	// the wall-clock span the deadline could have been derived from — computing it only after
	// the call let slow CI scheduling between the call and the check widen the window without
	// actually loosening the tolerance on the deadline's derivation.
	beforeCall := time.Now()
	_, err := orch.ReadCampaignMetrics(callCtx, "proj-1", model.ProviderGoogleAds, campaign, model.MetricsWindowLast30Days)
	afterCall := time.Now()
	if err != nil {
		t.Fatalf("ReadCampaignMetrics: %v", err)
	}

	// Verify the dispatcher received a context with a deadline approximately metricsCallTimeout.
	if disp.gotDeadline.IsZero() {
		t.Error("dispatcher did not receive a context with a deadline")
	}

	// The deadline should be within [beforeCall, afterCall] + metricsCallTimeout (20 seconds).
	expectedMinDeadline := beforeCall.Add(20 * time.Second)
	expectedMaxDeadline := afterCall.Add(20 * time.Second)
	if disp.gotDeadline.Before(expectedMinDeadline) || disp.gotDeadline.After(expectedMaxDeadline) {
		t.Errorf("deadline %v not within [%v, %v] (beforeCall/afterCall + 20s)",
			disp.gotDeadline, expectedMinDeadline, expectedMaxDeadline)
	}
}

// TestOrchestrator_CampaignIndexCoCommitsWithoutACallerToken pins that a created campaign is
// indexed via the OUTBOX, carrying no caller credential.
//
// Campaign creation is ASYNC: the dispatch runs on the orchestrator's root context, long after
// the request returned. Publishing directly with the JWT captured at Start meant a slow dispatch
// could publish with an EXPIRED token — which the indexer rejects — and with no outbox row there
// was nothing to retry, so the campaign stayed permanently unsearchable. Co-committing removes
// both the expiry dependency and the single-shot delivery.
func TestOrchestrator_CampaignIndexCoCommitsWithoutACallerToken(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds: okDispatcher{},
	})
	// A real (non-Noop) publisher: an orchestrator left on the default Noop deliberately
	// enqueues nothing (the NATS_URL="" path), which is not what this test is about.
	orch.SetIndexer(&failingIndexer{})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}

	id, _ := orch.Start(context.Background(), brief, brief.Version,
		[]model.Provider{model.ProviderGoogleAds}, nil)
	waitForTerminal(t, jobs, id)

	camps.mu.Lock()
	defer camps.mu.Unlock()
	if len(camps.indexPayloads) != 1 {
		t.Fatalf("a created campaign must co-commit exactly one index message, got %d", len(camps.indexPayloads))
	}

	var msg indexer.Transaction
	if err := json.Unmarshal(camps.indexPayloads[0], &msg); err != nil {
		t.Fatalf("co-committed payload is not valid JSON: %v", err)
	}
	if msg.Action != indexer.ActionCreated {
		t.Errorf("action = %q, want %q", msg.Action, indexer.ActionCreated)
	}
	// The stored payload must carry NO credential. The caller's token would be expired by the
	// time a delayed relay pass publishes it, and the outbox is JSONB retained for audit with
	// no pruning — so writing a live JWT there would persist it indefinitely. The relay stamps
	// a service credential at publish time instead.
	if auth := msg.Headers["authorization"]; auth != "" {
		t.Errorf("stored payload carries an authorization header (%q); the relay must stamp it at publish time", auth)
	}
}

// nilResultAccountLister is an AccountLister that returns (nil, nil) — the contract
// violation ReadAccounts has to convert into an error.
type nilResultAccountLister struct{}

func (nilResultAccountLister) Dispatch(_ context.Context, _ *model.CampaignBrief, _ model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	return nil, nil
}

func (nilResultAccountLister) ListAccounts(_ context.Context, _ string, _ model.Provider) ([]model.AccessibleAccount, error) {
	return nil, nil
}

// TestOrchestrator_ReadAccounts_NilNilListerResultIsError pins the guard that turns a
// (nil, nil) lister into a 503.
//
// A nil slice with no error is indistinguishable from "no accounts" at the call site but is
// not the same thing: the handler builds a response from the result, so a lister that lost
// its result without reporting a failure would surface as an empty account picker and the
// operator would conclude the credential can reach nothing. The metrics path has the exact
// same guard and the exact same test; the account tests otherwise only cover a non-nil
// EMPTY slice, which returns through the happy path and never evaluates this branch.
func TestOrchestrator_ReadAccounts_NilNilListerResultIsError(t *testing.T) {
	orch := NewOrchestrator(&fakeCampaignRepo{}, newFakeJobRepo(), map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds: nilResultAccountLister{},
	})

	accounts, err := orch.ReadAccounts(context.Background(), "proj-1", model.ProviderGoogleAds)
	if err == nil {
		t.Fatal("expected an error when the AccountLister returns (nil, nil), got nil")
	}
	if errors.Is(err, domain.ErrAccountsUnsupported) {
		t.Errorf("err = %v, but ErrAccountsUnsupported is a 400 meaning the platform has no "+
			"lister at all — this platform HAS one and it misbehaved, which is a 503", err)
	}
	if accounts != nil {
		t.Errorf("accounts = %+v, want nil alongside the error", accounts)
	}
}

// accountListerRecordingDeadline is an AccountLister that records the deadline it was
// handed, so the bound on the synchronous platform call can be asserted rather than
// assumed.
type accountListerRecordingDeadline struct {
	gotDeadline time.Time
	hadDeadline bool
}

func (d *accountListerRecordingDeadline) Dispatch(_ context.Context, _ *model.CampaignBrief, _ model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	return nil, nil
}

func (d *accountListerRecordingDeadline) ListAccounts(ctx context.Context, _ string, _ model.Provider) ([]model.AccessibleAccount, error) {
	d.gotDeadline, d.hadDeadline = ctx.Deadline()
	return []model.AccessibleAccount{{ID: "1234567890"}}, nil
}

type emailSearcherRecordingDeadline struct {
	gotDeadline time.Time
	hadDeadline bool
}

func (d *emailSearcherRecordingDeadline) Dispatch(_ context.Context, _ *model.CampaignBrief, _ model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	return nil, nil
}

func (d *emailSearcherRecordingDeadline) SearchEmails(ctx context.Context, _ string, _ model.Provider, _ string) ([]model.MarketingEmail, error) {
	d.gotDeadline, d.hadDeadline = ctx.Deadline()
	return []model.MarketingEmail{{ID: "112233"}}, nil
}

// TestOrchestrator_SearchEmailsBoundsThePlatformCall is the email-search half of the pair
// below, and it matters MORE here rather than less: SearchEmails walks cursor pages, so an
// unbounded call is not one hung request but up to maxListPages of them, and
// emailSearchCallTimeout is the only thing standing between a slow portal and a pinned request
// goroutine. Without this test, deleting the WithTimeout in Orchestrator.SearchEmails leaves
// every email test green — the mocks ignore the context entirely.
func TestOrchestrator_SearchEmailsBoundsThePlatformCall(t *testing.T) {
	disp := &emailSearcherRecordingDeadline{}
	orch := NewOrchestrator(&fakeCampaignRepo{}, newFakeJobRepo(), map[model.Provider]PlatformDispatcher{
		model.ProviderHubSpot: disp,
	})

	// No deadline on the caller's context, deliberately: the bound must be imposed here rather
	// than inherited from whatever the request happened to carry.
	beforeCall := time.Now()
	emails, err := orch.SearchEmails(context.Background(), "proj-1", model.ProviderHubSpot, "kubecon")
	afterCall := time.Now()
	if err != nil {
		t.Fatalf("SearchEmails: %v", err)
	}
	if len(emails) != 1 {
		t.Fatalf("emails = %+v, want the one the searcher returned", emails)
	}

	if !disp.hadDeadline {
		t.Fatal("the email searcher received a context with NO deadline; a slow portal would pin the request goroutine across every page of the walk")
	}
	expectedMin := beforeCall.Add(emailSearchCallTimeout)
	expectedMax := afterCall.Add(emailSearchCallTimeout)
	if disp.gotDeadline.Before(expectedMin) || disp.gotDeadline.After(expectedMax) {
		t.Errorf("deadline %v not within [%v, %v] (call bracket + emailSearchCallTimeout=%v)",
			disp.gotDeadline, expectedMin, expectedMax, emailSearchCallTimeout)
	}
}

// TestOrchestrator_ReadAccountsBoundsThePlatformCall pins that ReadAccounts hands the
// AccountLister a context bounded by accountsCallTimeout.
//
// Account discovery is a SYNCHRONOUS call made while an HTTP request is held open, and it
// reaches an external provider — Google Ads' listAccessibleCustomers plus, on an MCC
// credential, a second customer_client search. An unbounded call there does not fail, it
// HANGS: the handler's own context may carry no deadline at all, and nothing else in this
// path imposes one, so a provider that stops responding would pin a request goroutine
// indefinitely. The metrics path is asserted the same way; without this test the bound
// could be dropped in a refactor and every test would still pass.
func TestOrchestrator_ReadAccountsBoundsThePlatformCall(t *testing.T) {
	disp := &accountListerRecordingDeadline{}
	orch := NewOrchestrator(&fakeCampaignRepo{}, newFakeJobRepo(), map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds: disp,
	})

	// The caller's context deliberately carries NO deadline — the bound must come from the
	// orchestrator, not be inherited. Bracket the call so the tolerance window covers exactly
	// the span the deadline could have been derived from.
	beforeCall := time.Now()
	accounts, err := orch.ReadAccounts(context.Background(), "proj-1", model.ProviderGoogleAds)
	afterCall := time.Now()
	if err != nil {
		t.Fatalf("ReadAccounts: %v", err)
	}
	if len(accounts) != 1 {
		t.Fatalf("accounts = %+v, want the one the lister returned", accounts)
	}

	if !disp.hadDeadline {
		t.Fatal("the account lister received a context with NO deadline; a hung provider would pin the request goroutine")
	}
	expectedMin := beforeCall.Add(accountsCallTimeout)
	expectedMax := afterCall.Add(accountsCallTimeout)
	if disp.gotDeadline.Before(expectedMin) || disp.gotDeadline.After(expectedMax) {
		t.Errorf("deadline %v not within [%v, %v] (call bracket + accountsCallTimeout=%v)",
			disp.gotDeadline, expectedMin, expectedMax, accountsCallTimeout)
	}
}

// plainDispatcher implements ONLY PlatformDispatcher — none of the optional capabilities —
// standing in for the 5 platforms with no OrgReferenceVerifier.
type plainDispatcher struct{}

func (plainDispatcher) Dispatch(_ context.Context, _ *model.CampaignBrief, _ model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	return nil, nil
}

// orgReferenceVerifierStub implements OrgReferenceVerifier (and the bare PlatformDispatcher
// it composes with) so VerifyAccountOrg's type assertion can be exercised without a real
// LinkedIn client.
type orgReferenceVerifierStub struct {
	err error
	// gotProjectID/gotPlatform record what the orchestrator actually passed through.
	gotProjectID string
	gotPlatform  model.Provider
}

func (s *orgReferenceVerifierStub) Dispatch(_ context.Context, _ *model.CampaignBrief, _ model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	return nil, nil
}

func (s *orgReferenceVerifierStub) VerifyAccountOrg(_ context.Context, projectID string, platform model.Provider) error {
	s.gotProjectID = projectID
	s.gotPlatform = platform
	return s.err
}

// TestOrchestrator_VerifyAccountOrg_NoOpForUnsupportedPlatform pins that this is the ONE
// optional capability whose absence is silent, not ErrAccountsUnsupported-style — every
// other platform lacks any upstream signal to check, and that must read as "nothing to
// report", not as a failure the caller has to special-case.
func TestOrchestrator_VerifyAccountOrg_NoOpForUnsupportedPlatform(t *testing.T) {
	orch := NewOrchestrator(&fakeCampaignRepo{}, newFakeJobRepo(), map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds: plainDispatcher{},
	})
	if err := orch.VerifyAccountOrg(context.Background(), "proj-1", model.ProviderGoogleAds); err != nil {
		t.Errorf("VerifyAccountOrg: %v, want nil for a dispatcher with no OrgReferenceVerifier", err)
	}
}

// TestOrchestrator_VerifyAccountOrg_NoOpForUnregisteredPlatform mirrors the above for a
// platform with no dispatcher registered at all.
//
// The fixture is deliberately a platform NOT in orgVerificationRequired. Google has no
// upstream org reference to check, so nothing is skipped by staying silent here. LinkedIn
// would be the wrong fixture for this claim, and the two tests below say why.
func TestOrchestrator_VerifyAccountOrg_NoOpForUnregisteredPlatform(t *testing.T) {
	orch := NewOrchestrator(&fakeCampaignRepo{}, newFakeJobRepo(), map[model.Provider]PlatformDispatcher{})
	if err := orch.VerifyAccountOrg(context.Background(), "proj-1", model.ProviderGoogleAds); err != nil {
		t.Errorf("VerifyAccountOrg: %v, want nil when no dispatcher is registered for a platform with no org signal", err)
	}
}

// TestOrchestrator_VerifyAccountOrg_MissingRequiredDispatcherIsAServiceDefect pins the
// boundary the silent no-op above must NOT cross. LinkedIn is the platform this service has a
// cross-check FOR, so a build that cannot run it is mis-wired — and nil would make
// TestLinkedinAds answer OK: true with the check never run, the exact failure this
// verification exists to prevent. ErrServiceDefect routes it to that handler's typed 500
// instead. (Whether a given account populates `reference` is the check's own outcome, not a
// reason to skip running it — an account that omits it is the documented inconclusive nil.)
func TestOrchestrator_VerifyAccountOrg_MissingRequiredDispatcherIsAServiceDefect(t *testing.T) {
	t.Run("no dispatcher registered at all", func(t *testing.T) {
		orch := NewOrchestrator(&fakeCampaignRepo{}, newFakeJobRepo(), map[model.Provider]PlatformDispatcher{})
		err := orch.VerifyAccountOrg(context.Background(), "proj-1", model.ProviderLinkedInAds)
		if !errors.Is(err, domain.ErrServiceDefect) {
			t.Errorf("VerifyAccountOrg: %v, want a domain.ErrServiceDefect for an unregistered linkedin dispatcher", err)
		}
	})

	t.Run("dispatcher registered but not an OrgReferenceVerifier", func(t *testing.T) {
		orch := NewOrchestrator(&fakeCampaignRepo{}, newFakeJobRepo(), map[model.Provider]PlatformDispatcher{
			model.ProviderLinkedInAds: plainDispatcher{},
		})
		err := orch.VerifyAccountOrg(context.Background(), "proj-1", model.ProviderLinkedInAds)
		if !errors.Is(err, domain.ErrServiceDefect) {
			t.Errorf("VerifyAccountOrg: %v, want a domain.ErrServiceDefect for a linkedin dispatcher missing OrgReferenceVerifier", err)
		}
	})
}

// TestOrchestrator_VerifyAccountOrg_DelegatesToTheVerifier pins that a dispatcher which DOES
// implement OrgReferenceVerifier is actually consulted, and its answer (both success and
// failure) is propagated verbatim.
func TestOrchestrator_VerifyAccountOrg_DelegatesToTheVerifier(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		stub := &orgReferenceVerifierStub{}
		orch := NewOrchestrator(&fakeCampaignRepo{}, newFakeJobRepo(), map[model.Provider]PlatformDispatcher{
			model.ProviderLinkedInAds: stub,
		})
		if err := orch.VerifyAccountOrg(context.Background(), "proj-1", model.ProviderLinkedInAds); err != nil {
			t.Errorf("VerifyAccountOrg: %v, want nil", err)
		}
		if stub.gotProjectID != "proj-1" || stub.gotPlatform != model.ProviderLinkedInAds {
			t.Errorf("verifier saw (%q, %q), want (\"proj-1\", %q)", stub.gotProjectID, stub.gotPlatform, model.ProviderLinkedInAds)
		}
	})

	t.Run("failure propagates verbatim", func(t *testing.T) {
		wantErr := errors.New("account 1 advertises on behalf of a different organization")
		stub := &orgReferenceVerifierStub{err: wantErr}
		orch := NewOrchestrator(&fakeCampaignRepo{}, newFakeJobRepo(), map[model.Provider]PlatformDispatcher{
			model.ProviderLinkedInAds: stub,
		})
		if err := orch.VerifyAccountOrg(context.Background(), "proj-1", model.ProviderLinkedInAds); !errors.Is(err, wantErr) {
			t.Errorf("VerifyAccountOrg: %v, want %v", err, wantErr)
		}
	})
}

// accountNotSelectedErr is the shape Meta's requireMetaAccountID (and Google Ads' connection
// validator) produce for a connection parked in the credentials-only bootstrap state: a
// pre-create fault carrying the ErrConnectionNotUsable / ErrAccountNotSelected pair.
// It models internal/dispatch's preCreateError faithfully, Unwrap included — without that
// method errors.Is cannot reach the sentinels and unusableConnectionReason answers
// "unclassified" no matter what the production code does, which would make this test pass
// against the very thing it exists to pin.
type accountNotSelectedErr struct{ err error }

func (e accountNotSelectedErr) Error() string        { return e.err.Error() }
func (e accountNotSelectedErr) Unwrap() error        { return e.err }
func (accountNotSelectedErr) NoUpstreamCreate() bool { return true }

type accountNotSelectedDispatcher struct{}

func (accountNotSelectedDispatcher) Dispatch(_ context.Context, _ *model.CampaignBrief, _ model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	return nil, accountNotSelectedErr{err: fmt.Errorf("%w: %w: meta connection has no ad account selected",
		domain.ErrConnectionNotUsable, domain.ErrAccountNotSelected)}
}

// TestOrchestrator_PreCreateFailureLogsAClassifiedReason pins the ONLY place the
// account_not_selected classification is observable on the path that actually creates
// campaigns.
//
// Every mention of that token — Meta's requireMetaAccountID, Google Ads' connection
// validator, design/connection.go's rule for relaxing Required("account_id"), and the
// api-catalog paragraph that justifies credentials-only connections — rests on an operator
// being able to tell a missing account selection apart from a bad credential. Until issue
// #208 none of them could rest on the job result: dispatchPlatform set it to "platform
// campaign creation failed" for every dispatcher error alike. So the log line was the whole
// mechanism (the job result now carries the token too — asserted below), and
// before this it carried only err.Error() — the classification existed in prose describing a
// field that was never emitted.
//
// Asserting the ATTRIBUTE rather than the message text is the point: err.Error() happens to
// contain the sentinel's own wording, so a test that grepped the rendered line would pass
// against the unclassified version and prove nothing.
func TestOrchestrator_PreCreateFailureLogsAClassifiedReason(t *testing.T) {
	h := &capturingHandler{}
	prev := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(prev) })

	jobs := newFakeJobRepo()
	orch := NewOrchestrator(&fakeCampaignRepo{}, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderMetaAds: accountNotSelectedDispatcher{},
	})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, _ := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderMetaAds}, nil)
	j := waitForTerminal(t, jobs, id)

	// Since issue #208 the job result carries the CLASSIFICATION too — a fixed sentence plus
	// the same fixed-vocabulary token — and still never the error's text. The api-catalog and
	// design/connection.go paragraphs say so; if this changes back, they are stale again.
	if !strings.Contains(string(j.Result), "(reason: account_not_selected)") {
		t.Errorf("job result = %q; it should name the reason token (DispatchFailureMessage), as the "+
			"api-catalog and design/connection.go paragraphs now document", string(j.Result))
	}
	if strings.Contains(string(j.Result), "has no ad account selected") {
		t.Errorf("job result = %q echoes the dispatcher error's text; only the classification may reach it", string(j.Result))
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	for _, rec := range h.recs {
		if !strings.Contains(rec.Message, "before upstream create") {
			continue
		}
		// Filtered by job id: slog.Default is process-wide and a sibling test's dispatch
		// goroutine can still be draining into this handler.
		var reason, gotJob, gotProject string
		rec.Attrs(func(a slog.Attr) bool {
			switch a.Key {
			case "reason":
				reason = a.Value.String()
			case "job_id":
				gotJob = a.Value.String()
			case "project_id":
				gotProject = a.Value.String()
			}
			return true
		})
		if gotJob != id {
			continue
		}
		// The reason names the DEFECT; the project names the connection carrying it. run is
		// parented on o.rootCtx (Start), so nothing request-scoped survives into this record
		// and the attribute has to be passed explicitly — without it an operator holding
		// reason=account_not_selected still has to resolve the job id against the database
		// before they can repair anything.
		if gotProject != brief.ProjectID {
			t.Errorf("pre-create dispatch failure logged project_id=%q, want %q", gotProject, brief.ProjectID)
		}
		if reason != "account_not_selected" {
			t.Fatalf("pre-create dispatch failure logged reason=%q, want \"account_not_selected\". "+
				"Without a structured reason the classification reaches nothing at all: the job "+
				"result is collapsed to a fixed string, so this attribute is the only thing that "+
				"distinguishes an unselected account from an unusable credential", reason)
		}
		return
	}
	t.Fatal("no \"before upstream create\" log record was emitted, so the reason has nowhere to live")
}

// undecodableCredsDispatcher fails the way the credential path actually fails: the blob
// decrypted fine and then would not JSON-decode, so the error text is an encoding/json
// message — and encoding/json QUOTES ITS INPUT. The canary below stands in for what that
// quoting drags along, which on this path is decrypted credential material.
type undecodableCredsDispatcher struct{}

const credentialCanary = "sk_live_CANARY_DO_NOT_LOG"

func (undecodableCredsDispatcher) Dispatch(_ context.Context, _ *model.CampaignBrief, _ model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	return nil, accountNotSelectedErr{err: fmt.Errorf(
		"decoding meta credentials: invalid character 'x' looking for beginning of value in %q: %w: %w",
		credentialCanary, domain.ErrConnectionNotUsable, domain.ErrCredentialsUndecodable)}
}

// TestOrchestrator_ClassifiedPreCreateFailureLogsNoCause is the other half of the reason
// gate, and the half that makes the substitution real rather than decorative.
//
// The reason token is logged INSTEAD of the cause, not alongside it. That is not a style
// choice: two conditions in the vocabulary — credentials_undecodable and
// credentials_incomplete — are detected by decoding the DECRYPTED blob, and an
// encoding/json error quotes its input. internal/dispatch/creds.go states the rule at the
// point the 400 is built, in the imperative, because the tempting edit is precisely to add
// the cause back for debuggability: "it logs a fixed reason token and nothing else ... Do
// not 'restore' logging of the cause on the 400 path."
//
// A prose rule with no test is a rule that gets undone by the next person who wants a
// better error message — this PR's first draft of the gate is the proof, since it added
// "error", derr to exactly this arm. So the assertion sweeps EVERY attribute's rendered
// value for the canary rather than checking that one key is absent: the leak does not care
// which key carries it.
func TestOrchestrator_ClassifiedPreCreateFailureLogsNoCause(t *testing.T) {
	h := &capturingHandler{}
	prev := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(prev) })

	jobs := newFakeJobRepo()
	orch := NewOrchestrator(&fakeCampaignRepo{}, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderMetaAds: undecodableCredsDispatcher{},
	})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, _ := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderMetaAds}, nil)
	j := waitForTerminal(t, jobs, id)

	// The polled result is collapsed to a fixed string by dispatchPlatform, so it cannot
	// leak either — but assert it, because that collapse is what makes the log the only
	// channel and a future change there would move the leak rather than remove it.
	if strings.Contains(string(j.Result), credentialCanary) || strings.Contains(j.Error, credentialCanary) {
		t.Errorf("job result = %q / error = %q carries the credential canary", string(j.Result), j.Error)
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	for _, rec := range h.recs {
		if !strings.Contains(rec.Message, "before upstream create") {
			continue
		}
		var reason, gotJob string
		var leaked []string
		rec.Attrs(func(a slog.Attr) bool {
			switch a.Key {
			case "reason":
				reason = a.Value.String()
			case "job_id":
				gotJob = a.Value.String()
			}
			if strings.Contains(a.Value.String(), credentialCanary) {
				leaked = append(leaked, a.Key)
			}
			return true
		})
		if gotJob != id {
			continue
		}
		if reason != "credentials_undecodable" {
			t.Fatalf("logged reason=%q, want \"credentials_undecodable\"", reason)
		}
		if len(leaked) != 0 {
			t.Fatalf("attribute(s) %v carry the decrypted-credential canary %q. The reason token "+
				"replaces the cause on this arm precisely so a json decode error cannot quote the "+
				"blob it failed on into an operator-facing log", leaked, credentialCanary)
		}
		if strings.Contains(rec.Message, credentialCanary) {
			t.Fatalf("the log MESSAGE carries the canary: %q", rec.Message)
		}
		return
	}
	t.Fatal("no \"before upstream create\" log record was emitted")
}

// systemCredsDispatcher fails exactly as undecodableCredsDispatcher does, but on the
// LF-owned SYSTEM row rather than on the project's own connection.
//
// The sentinel order is the point. internal/dispatch/creds.go:188-191 wraps
// ErrSystemConnectionNotUsable ALONGSIDE ErrConnectionNotUsable rather than instead of it —
// domain/errors.go says so in as many words — so errors.Is reports BOTH, and a single broad
// arm matches first and answers a question nobody asked.
type systemCredsDispatcher struct{}

func (systemCredsDispatcher) Dispatch(_ context.Context, _ *model.CampaignBrief, _ model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	return nil, accountNotSelectedErr{err: fmt.Errorf(
		"decoding meta credentials: invalid character 'x' looking for beginning of value in %q: %w: %w: %w",
		credentialCanary, domain.ErrSystemConnectionNotUsable, domain.ErrConnectionNotUsable,
		domain.ErrCredentialsUndecodable)}
}

// TestOrchestrator_SystemConnectionPreCreateFailurePagesTheOperator pins the OTHER thing the
// reason gate must not throw away.
//
// Suppressing the cause is what that arm exists for. Suppressing the SCOPE was collateral:
// once every ErrConnectionNotUsable took one branch, a broken LF fallback row — which
// domain.ErrSystemConnectionNotUsable defines as the operator's page, and which means every
// project without its own connection is failing — logged identically to one project's
// misconfigured connection. The synchronous handlers had always split the two
// (brief.go:577, brief.go:914, connection.go:276); the asynchronous path is the only one on
// which a campaign is ever created, and it did not.
//
// The assertions are deliberately paired: the scope must be distinguished AND the cause must
// still be gone. A split that reintroduced the raw error on the new arm would be a
// regression of the fix this test sits next to, so the canary sweep runs here too.
func TestOrchestrator_SystemConnectionPreCreateFailurePagesTheOperator(t *testing.T) {
	h := &capturingHandler{}
	prev := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(prev) })

	jobs := newFakeJobRepo()
	orch := NewOrchestrator(&fakeCampaignRepo{}, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderMetaAds: systemCredsDispatcher{},
	})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, _ := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderMetaAds}, nil)
	waitForTerminal(t, jobs, id)

	h.mu.Lock()
	defer h.mu.Unlock()
	for _, rec := range h.recs {
		var reason, gotJob string
		var leaked []string
		rec.Attrs(func(a slog.Attr) bool {
			switch a.Key {
			case "reason":
				reason = a.Value.String()
			case "job_id":
				gotJob = a.Value.String()
			}
			if strings.Contains(a.Value.String(), credentialCanary) {
				leaked = append(leaked, a.Key)
			}
			return true
		})
		if gotJob != id {
			continue
		}
		if !strings.Contains(rec.Message, "the LF system connection is not usable") {
			t.Fatalf("logged message = %q, want the LF-system wording. A system-row defect that "+
				"reads like one project's broken connection sends nobody to the row that is "+
				"actually broken, and every project without its own connection is failing", rec.Message)
		}
		if reason != "credentials_undecodable" {
			t.Fatalf("logged reason=%q, want \"credentials_undecodable\"", reason)
		}
		if len(leaked) != 0 || strings.Contains(rec.Message, credentialCanary) {
			t.Fatalf("attribute(s) %v (message %q) carry the decrypted-credential canary %q on the "+
				"system arm — splitting the scope out must not restore the cause", leaked, rec.Message, credentialCanary)
		}
		return
	}
	t.Fatal("no pre-create failure log record was emitted for this job")
}

type malformedConfigDispatcher struct{}

func (malformedConfigDispatcher) Dispatch(_ context.Context, _ *model.CampaignBrief, _ model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	// Deliberately NOT an ErrConnectionNotUsable chain: a malformed platform config is
	// pre-create (nothing was sent upstream) but says nothing about the connection.
	return nil, accountNotSelectedErr{err: errors.New("metaConfig is not valid JSON")}
}

// TestOrchestrator_UnclassifiablePreCreateFailureOmitsTheReason is the other half of the
// contract pinned above, and the half that is easy to lose.
//
// dispatchErrIsPreCreate keys on NoUpstreamCreate, which is set by more than connection
// faults — a malformed platform config, a brief-validation failure and a
// connection-repository error all release the claim too. unusableConnectionReason is
// defined over ErrConnectionNotUsable chains, so emitting it unconditionally would stamp
// reason="unclassified" on every one of those.
//
// That is worse than carrying no attribute, which is why it is worth a test rather than a
// comment: an alert or dashboard grouping by `reason` cannot tell "we classified this and
// learned nothing" from "no classification applies here" — the first invents a bucket that
// looks like a real finding and grows with unrelated traffic. Omitting the key says which
// one it is.
func TestOrchestrator_UnclassifiablePreCreateFailureOmitsTheReason(t *testing.T) {
	h := &capturingHandler{}
	prev := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(prev) })

	jobs := newFakeJobRepo()
	orch := NewOrchestrator(&fakeCampaignRepo{}, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderMetaAds: malformedConfigDispatcher{},
	})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, _ := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderMetaAds}, nil)
	waitForTerminal(t, jobs, id)

	h.mu.Lock()
	defer h.mu.Unlock()
	for _, rec := range h.recs {
		if !strings.Contains(rec.Message, "before upstream create") {
			continue
		}
		var reason, gotJob string
		var hasReason bool
		rec.Attrs(func(a slog.Attr) bool {
			switch a.Key {
			case "reason":
				reason, hasReason = a.Value.String(), true
			case "job_id":
				gotJob = a.Value.String()
			}
			return true
		})
		if gotJob != id {
			continue
		}
		if hasReason {
			t.Fatalf("a non-connection pre-create failure logged reason=%q; it must carry no "+
				"reason attribute at all. unusableConnectionReason has no vocabulary for this "+
				"error, so any value it returns is a classification that was never made", reason)
		}
		return
	}
	t.Fatal("no \"before upstream create\" log record was emitted for the unclassifiable error")
}

// settingsReaderDispatcher implements PlatformDispatcher + SettingsReader, recording the
// context deadline so a test can verify the orchestrator bounded the call.
type settingsReaderDispatcher struct {
	readback    *model.CampaignSettingsReadback
	err         error
	called      bool
	gotDeadline time.Time
}

func (settingsReaderDispatcher) Dispatch(_ context.Context, _ *model.CampaignBrief, _ model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("Dispatch should not be called in these tests")
}

func (d *settingsReaderDispatcher) ReadSettings(ctx context.Context, _ string, _ model.Provider, _ *model.Campaign) (*model.CampaignSettingsReadback, error) {
	d.called = true
	if deadline, ok := ctx.Deadline(); ok {
		d.gotDeadline = deadline
	}
	return d.readback, d.err
}

// TestOrchestrator_ReadCampaignSettings_NotProvisionedNeverContactsThePlatform: a row with
// no upstream id has no counterpart, so the platform must not be contacted at all.
func TestOrchestrator_ReadCampaignSettings_NotProvisionedNeverContactsThePlatform(t *testing.T) {
	camps, jobs := &fakeCampaignRepo{}, newFakeJobRepo()
	disp := &settingsReaderDispatcher{}
	o := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderGoogleAds: disp})

	camp := &model.Campaign{ID: "c1", Platform: model.ProviderGoogleAds, PlatformCampaignID: "   "}
	_, err := o.ReadCampaignSettings(context.Background(), "p1", model.ProviderGoogleAds, camp)
	if !errors.Is(err, ErrCampaignNotProvisioned) {
		t.Fatalf("err = %v, want ErrCampaignNotProvisioned", err)
	}
	if disp.called {
		t.Error("the platform was contacted for an unprovisioned campaign")
	}
}

// TestOrchestrator_ReadCampaignSettings_DispatcherNotASettingsReader: a platform without the
// capability yields a clean, permanent "not supported".
func TestOrchestrator_ReadCampaignSettings_DispatcherNotASettingsReader(t *testing.T) {
	camps, jobs := &fakeCampaignRepo{}, newFakeJobRepo()
	o := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderGoogleAds: nonMetricsDispatcher{}})

	camp := &model.Campaign{ID: "c1", Platform: model.ProviderGoogleAds, PlatformCampaignID: "ga-1"}
	_, err := o.ReadCampaignSettings(context.Background(), "p1", model.ProviderGoogleAds, camp)
	if !errors.Is(err, domain.ErrSettingsReadbackUnsupported) {
		t.Fatalf("err = %v, want ErrSettingsReadbackUnsupported", err)
	}
}

// TestOrchestrator_ReadCampaignSettings_NilResultIsAnError: a SettingsReader returning
// (nil, nil) is a contract violation. The handler dereferences the result on a nil error,
// so this must become an ordinary error rather than a panic.
func TestOrchestrator_ReadCampaignSettings_NilResultIsAnError(t *testing.T) {
	camps, jobs := &fakeCampaignRepo{}, newFakeJobRepo()
	disp := &settingsReaderDispatcher{} // nil readback, nil error
	o := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderGoogleAds: disp})

	camp := &model.Campaign{ID: "c1", Platform: model.ProviderGoogleAds, PlatformCampaignID: "ga-1"}
	if _, err := o.ReadCampaignSettings(context.Background(), "p1", model.ProviderGoogleAds, camp); err == nil {
		t.Fatal("expected an error when the SettingsReader returns (nil, nil), got nil")
	}
}

// TestOrchestrator_ReadCampaignSettings_BoundsTheCall: the read runs on the HTTP request
// goroutine, so it must carry a deadline or a hung platform would outlive the response.
func TestOrchestrator_ReadCampaignSettings_BoundsTheCall(t *testing.T) {
	camps, jobs := &fakeCampaignRepo{}, newFakeJobRepo()
	disp := &settingsReaderDispatcher{readback: &model.CampaignSettingsReadback{CampaignID: "c1"}}
	o := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderGoogleAds: disp})

	camp := &model.Campaign{ID: "c1", Platform: model.ProviderGoogleAds, PlatformCampaignID: "ga-1"}

	// Bracket the call itself, not just the assertion, so the tolerance window covers exactly
	// the wall-clock span the deadline could have been derived from — the same discipline the
	// metrics timeout test applies.
	beforeCall := time.Now()
	_, err := o.ReadCampaignSettings(context.Background(), "p1", model.ProviderGoogleAds, camp)
	afterCall := time.Now()
	if err != nil {
		t.Fatalf("ReadCampaignSettings: %v", err)
	}

	if disp.gotDeadline.IsZero() {
		t.Error("ReadSettings was called with no deadline; a synchronous platform read must be bounded")
	}

	// Assert the deadline is approximately settingsCallTimeout after the call, not merely that
	// SOME deadline exists. A regression widening settingsCallTimeout past the server's write
	// timeout would leave the existence check green while defeating the bound this test pins.
	expectedMinDeadline := beforeCall.Add(settingsCallTimeout)
	expectedMaxDeadline := afterCall.Add(settingsCallTimeout)
	if disp.gotDeadline.Before(expectedMinDeadline) || disp.gotDeadline.After(expectedMaxDeadline) {
		t.Errorf("deadline %v not within [%v, %v] (beforeCall/afterCall + settingsCallTimeout)",
			disp.gotDeadline, expectedMinDeadline, expectedMaxDeadline)
	}

	// And pin the bound that actually matters, against a constant this test does NOT derive
	// from settingsCallTimeout. The check above brackets the deadline against the very
	// constant under test, so widening settingsCallTimeout moves the expectation with it and
	// the regression survives. The contract is that a synchronous read completes inside the
	// server's write timeout — exceed it and the platform call outlives the response it was
	// read for, which is the failure this test exists to prevent.
	if settingsCallTimeout >= constants.DefaultWriteTimeout {
		t.Errorf("settingsCallTimeout %v must be strictly less than the server write timeout %v; a read that outlives the response cannot be returned",
			settingsCallTimeout, constants.DefaultWriteTimeout)
	}
}

// TestOrchestrator_ProbeConnection_UnwiredIsAServiceDefect pins the deliberate asymmetry
// between this capability and OrgReferenceVerifier above.
//
// A missing OrgReferenceVerifier is silent, because only LinkedIn has an upstream org
// reference to cross-check and the other five have nothing to skip. ConnectionProber is the
// opposite: every platform can be asked whether its stored credential still works, so a
// dispatcher that cannot be asked is mis-wired, not exempt.
//
// Returning nil here would be the worst possible answer — the connection test would report
// OK: true having verified nothing, which is precisely the defect LFXV2-2665 removes, restored
// by a wiring mistake no test would otherwise catch.
func TestOrchestrator_ProbeConnection_UnwiredIsAServiceDefect(t *testing.T) {
	cases := []struct {
		name        string
		dispatchers map[model.Provider]PlatformDispatcher
	}{
		{
			name:        "no dispatcher registered for the platform",
			dispatchers: map[model.Provider]PlatformDispatcher{},
		},
		{
			// Registered, dispatches campaigns, but never implements ProbeConnection — the
			// shape a new platform has on the day it is added.
			name: "registered dispatcher does not implement ConnectionProber",
			dispatchers: map[model.Provider]PlatformDispatcher{
				model.ProviderGoogleAds: plainDispatcher{},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orch := NewOrchestrator(&fakeCampaignRepo{}, newFakeJobRepo(), tc.dispatchers)
			err := orch.ProbeConnection(context.Background(), "proj-1", model.ProviderGoogleAds)
			if err == nil {
				t.Fatal("ProbeConnection = nil; the connection test would report a verified connection having reached no platform at all")
			}
			if !errors.Is(err, domain.ErrServiceDefect) {
				t.Errorf("err = %v, want ErrServiceDefect so the service returns a typed 500 rather than telling the operator their connection is broken", err)
			}
			if !errors.Is(err, domain.ErrConnectionProbeUnwired) {
				t.Errorf("err = %v, want ErrConnectionProbeUnwired; ErrServiceDefect selects the status and the response carries no detail, so the reason token is all an operator reading the log gets", err)
			}
		})
	}
}

// TestHubspotURLFromResult guards the read side of the hubspotUrl seam: internal/dispatch's
// campaignFromHubSpot writes the cloned email's AppURL into the persisted Result blob under the
// JSON key "hubspotUrl" (hubspot.Email.AppURL is tagged json:"-" and would not otherwise
// serialize), and hubspotURLFromResult here reads that same key back out. The matching case
// below marshals a struct shaped like dispatch's own — not a literal `{"hubspotUrl":"..."}`
// string — so a rename of either side's JSON tag breaks this test rather than leaving it green.
// TestHubspotURLFromResult guards only the READ side of the hubspotUrl seam: it pins
// hubspotURLFromResult's own "hubspotUrl" tag by marshalling a test-local struct that carries
// that same literal tag, so a rename of hubspotURLFromResult's tag alone breaks this test. It
// does NOT catch a rename on the WRITE side — internal/dispatch's campaignFromHubSpot, which
// writes the cloned email's AppURL into the persisted Result blob under this key (hubspot.Email.
// AppURL is tagged json:"-" and would not otherwise serialize) — because dispatchShapedResult
// below is this test's own struct, not dispatch's. That side is pinned separately by
// TestHubSpot_ResultBlobCarriesTheClonedEmailAppURL in internal/dispatch/hubspot_test.go.
// TestPlatformWarningsFromResult pins the read side of the warnings seam, the same way
// TestHubspotURLFromResult does for the link: a HubSpot result blob carries the key, any other
// platform's blob has none, and unreadable input yields nil rather than an error.
func TestPlatformWarningsFromResult(t *testing.T) {
	type dispatchShapedResult struct {
		Warnings []string `json:"warnings"`
	}
	matching, err := json.Marshal(dispatchShapedResult{Warnings: []string{"hero missing"}})
	if err != nil {
		t.Fatalf("marshal dispatch-shaped result: %v", err)
	}
	// Google Ads' own result struct, so a rename of its "warnings" tag breaks this case (#812).
	googleShaped, err := json.Marshal(googleads.CampaignResult{CampaignID: "1", Warnings: []string{"no geo"}})
	if err != nil {
		t.Fatalf("marshal google ads result: %v", err)
	}
	cases := map[string]struct {
		result json.RawMessage
		want   []string
	}{
		"hubspot result carries the key":       {matching, []string{"hero missing"}},
		"google ads result carries the key":    {googleShaped, []string{"no geo"}},
		"another platform's result has no key": {json.RawMessage(`{"adSetId":"42"}`), nil},
		"empty result":                         {json.RawMessage(``), nil},
		"malformed json":                       {json.RawMessage(`{not json`), nil},
		"absent result (nil)":                  {nil, nil},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := platformWarningsFromResult(tc.result)
			if len(got) != len(tc.want) || (len(got) == 1 && got[0] != tc.want[0]) {
				t.Errorf("platformWarningsFromResult(%s) = %v, want %v", tc.result, got, tc.want)
			}
		})
	}
}

func TestHubspotURLFromResult(t *testing.T) {
	type dispatchShapedResult struct {
		PortalID   string `json:"portalId"`
		HubspotURL string `json:"hubspotUrl"`
	}
	matching, err := json.Marshal(dispatchShapedResult{PortalID: "8112310", HubspotURL: "https://app.hubspot.com/email/8112310/edit/999/settings"})
	if err != nil {
		t.Fatalf("marshal dispatch-shaped result: %v", err)
	}

	otherPlatform, err := json.Marshal(struct {
		AdSetID string `json:"adSetId"`
	}{AdSetID: "42"})
	if err != nil {
		t.Fatalf("marshal other-platform result: %v", err)
	}

	cases := map[string]struct {
		result json.RawMessage
		want   string
	}{
		"hubspot result carries the key":       {matching, "https://app.hubspot.com/email/8112310/edit/999/settings"},
		"another platform's result has no key": {otherPlatform, ""},
		"empty result":                         {json.RawMessage(``), ""},
		"malformed json":                       {json.RawMessage(`{not json`), ""},
		"absent result (nil)":                  {nil, ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := hubspotURLFromResult(tc.result); got != tc.want {
				t.Errorf("hubspotURLFromResult(%s) = %q, want %q", tc.result, got, tc.want)
			}
		})
	}
}

// preflightStub implements CreatePreflighter (and the bare PlatformDispatcher it composes with).
//
// Dispatch runs on the orchestrator's own goroutine, PreflightCreate on the caller's, so the
// fields each side writes are guarded separately and a test reads them only after the side that
// wrote them has finished.
type preflightStub struct {
	// err is what PreflightCreate returns.
	err error

	// Recorded by PreflightCreate (the caller's goroutine).
	calls        int
	gotProjectID string
	gotPlatform  model.Provider
	gotConfig    json.RawMessage
	gotBrief     *model.CampaignBrief
	hadDeadline  bool
	gotDeadline  time.Time

	// Recorded by Dispatch (the orchestrator's goroutine).
	mu               sync.Mutex
	dispatches       int
	dispatchedConfig json.RawMessage
}

func (s *preflightStub) Dispatch(_ context.Context, _ *model.CampaignBrief, _ model.Provider, config json.RawMessage) (*model.Campaign, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dispatches++
	s.dispatchedConfig = append(json.RawMessage(nil), config...)
	return nil, errors.New("stub dispatch: nothing to create")
}

func (s *preflightStub) PreflightCreate(ctx context.Context, projectID string, platform model.Provider, config json.RawMessage) error {
	s.calls++
	s.gotProjectID = projectID
	s.gotPlatform = platform
	s.gotConfig = append(json.RawMessage(nil), config...)
	s.gotBrief = model.CreatePreflightBrief(ctx)
	s.gotDeadline, s.hadDeadline = ctx.Deadline()
	return s.err
}

func (s *preflightStub) dispatchCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dispatches
}

func (s *preflightStub) dispatchedWith() json.RawMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dispatchedConfig
}

// A refusal is the one error the pre-check lets through, and it must arrive intact -- the
// sentinel is what the service maps to a 409, so losing it (or wrapping it into something
// errors.Is cannot see) would turn the guard back into the silent single email it replaces.
// The platform, project and config the dispatcher is handed are asserted too: the config is
// the caller's raw JSON, unparsed, because only the dispatcher knows its own config key.
func TestOrchestrator_PreflightCreate_RefusesWithTheSentinel(t *testing.T) {
	cfg := json.RawMessage(`{"hubspotConfig":{"sourceEmailId":"555","abTestEnabled":true}}`)
	stub := &preflightStub{err: fmt.Errorf("read the source email type for the A/B pre-check: %w", ErrABTestUnsupportedSendType)}
	orch := NewOrchestrator(&fakeCampaignRepo{}, newFakeJobRepo(), map[model.Provider]PlatformDispatcher{
		model.ProviderHubSpot: stub,
	})

	err := orch.PreflightCreate(context.Background(), "proj-1", []model.Provider{model.ProviderHubSpot}, cfg)
	if !errors.Is(err, ErrABTestUnsupportedSendType) {
		t.Fatalf("PreflightCreate = %v, want a refusal that errors.Is ErrABTestUnsupportedSendType", err)
	}
	if stub.calls != 1 {
		t.Errorf("pre-check calls = %d, want 1", stub.calls)
	}
	if stub.gotProjectID != "proj-1" || stub.gotPlatform != model.ProviderHubSpot {
		t.Errorf("pre-check saw (%q, %q), want (\"proj-1\", %q)", stub.gotProjectID, stub.gotPlatform, model.ProviderHubSpot)
	}
	if string(stub.gotConfig) != string(cfg) {
		t.Errorf("pre-check saw config %s, want the caller's JSON verbatim: %s", stub.gotConfig, cfg)
	}
}

// FAIL-OPEN is enforced by the orchestrator, not trusted to each dispatcher: only the sentinel
// refuses. Every other error -- including ones the brief service would map to a 404 or 409 if
// they escaped -- must be swallowed, or a malfunction in an optimisation of an error message
// becomes an availability dependency on every create.
func TestOrchestrator_PreflightCreate_FailsOpenOnEveryOtherError(t *testing.T) {
	cases := map[string]error{
		"ordinary error":    errors.New("hubspot is unreachable"),
		"deadline exceeded": context.DeadlineExceeded,
		"canceled":          context.Canceled,
		"not found":         domain.ErrNotFound,
		"conflict":          domain.ErrConflict,
		"service defect":    domain.ErrServiceDefect,
		"wrapped not found": fmt.Errorf("resolve hubspot client for the A/B pre-check: %w", domain.ErrNotFound),
		"wrapped conflict":  fmt.Errorf("read the source email type for the A/B pre-check: %w", domain.ErrConflict),
	}
	for name, perr := range cases {
		t.Run(name, func(t *testing.T) {
			stub := &preflightStub{err: perr}
			orch := NewOrchestrator(&fakeCampaignRepo{}, newFakeJobRepo(), map[model.Provider]PlatformDispatcher{
				model.ProviderHubSpot: stub,
			})
			if err := orch.PreflightCreate(context.Background(), "proj-1", []model.Provider{model.ProviderHubSpot}, nil); err != nil {
				t.Fatalf("PreflightCreate = %v, want nil: %v is not a refusal and must not block the create", err, perr)
			}
			if stub.calls != 1 {
				t.Errorf("pre-check calls = %d, want 1 (the error must come from a real call, not a skip)", stub.calls)
			}
		})
	}
}

// The loop must keep going after an absorbed error and stop at the first refusal. Returning on
// the first error would let a flaky first platform switch the check off for the rest; carrying
// on past a refusal would run a second platform's lookup for a request that is already refused.
func TestOrchestrator_PreflightCreate_ContinuesPastAnAbsorbedErrorAndStopsAtARefusal(t *testing.T) {
	t.Run("an absorbed error does not skip the next platform", func(t *testing.T) {
		flaky := &preflightStub{err: errors.New("hubspot is unreachable")}
		refusing := &preflightStub{err: ErrABTestUnsupportedSendType}
		orch := NewOrchestrator(&fakeCampaignRepo{}, newFakeJobRepo(), map[model.Provider]PlatformDispatcher{
			model.ProviderHubSpot:   flaky,
			model.ProviderGoogleAds: refusing,
		})
		err := orch.PreflightCreate(context.Background(), "proj-1",
			[]model.Provider{model.ProviderHubSpot, model.ProviderGoogleAds}, nil)
		if !errors.Is(err, ErrABTestUnsupportedSendType) {
			t.Fatalf("PreflightCreate = %v, want the second platform's refusal", err)
		}
		if flaky.calls != 1 || refusing.calls != 1 {
			t.Errorf("calls = (%d, %d), want (1, 1)", flaky.calls, refusing.calls)
		}
	})

	t.Run("a refusal stops the walk", func(t *testing.T) {
		refusing := &preflightStub{err: ErrABTestUnsupportedSendType}
		later := &preflightStub{}
		orch := NewOrchestrator(&fakeCampaignRepo{}, newFakeJobRepo(), map[model.Provider]PlatformDispatcher{
			model.ProviderHubSpot:   refusing,
			model.ProviderGoogleAds: later,
		})
		err := orch.PreflightCreate(context.Background(), "proj-1",
			[]model.Provider{model.ProviderHubSpot, model.ProviderGoogleAds}, nil)
		if !errors.Is(err, ErrABTestUnsupportedSendType) {
			t.Fatalf("PreflightCreate = %v, want the refusal", err)
		}
		if later.calls != 0 {
			t.Errorf("a platform after the refusal was checked %d times, want 0", later.calls)
		}
	})
}

// "No pre-check" is the normal case for every ad platform, and an unregistered platform is
// Start's to report. Neither may block, error, or count as an upstream call: nothing was asked
// of the platform, so recording one would put local no-ops on the upstream latency histogram.
func TestOrchestrator_PreflightCreate_SkipsWhatItCannotCheck(t *testing.T) {
	rec := &recordingMetrics{}
	orch := NewOrchestrator(&fakeCampaignRepo{}, newFakeJobRepo(), map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds: plainDispatcher{},
	})
	orch.SetMetrics(rec)

	err := orch.PreflightCreate(context.Background(), "proj-1",
		[]model.Provider{model.ProviderGoogleAds, model.ProviderHubSpot}, nil)
	if err != nil {
		t.Fatalf("PreflightCreate = %v, want nil for a platform with no pre-check and one with no dispatcher", err)
	}
	if got := rec.upstreamCalls(); len(got) != 0 {
		t.Errorf("a skipped platform recorded %d upstream calls, want 0: %+v", len(got), got)
	}
}

// A dispatcher that looked at the request and had nothing to check made no platform call, so it
// answers ErrPreflightNotApplicable and the orchestrator treats that like the skips above: no
// error, and NO upstream call recorded. That is what HubSpot answers for every create that does
// not ask for an A/B test, and recording it would add a near-zero "ok" sample to the upstream
// latency histogram for each one, burying the quantiles and error rate of the lookups that happen.
func TestOrchestrator_PreflightCreate_NotApplicableIsSkippedNotRecorded(t *testing.T) {
	cases := map[string]error{
		"bare":    ErrPreflightNotApplicable,
		"wrapped": fmt.Errorf("hubspot: %w", ErrPreflightNotApplicable),
	}
	for name, perr := range cases {
		t.Run(name, func(t *testing.T) {
			rec := &recordingMetrics{}
			stub := &preflightStub{err: perr}
			orch := NewOrchestrator(&fakeCampaignRepo{}, newFakeJobRepo(), map[model.Provider]PlatformDispatcher{
				model.ProviderHubSpot: stub,
			})
			orch.SetMetrics(rec)

			if err := orch.PreflightCreate(context.Background(), "proj-1", []model.Provider{model.ProviderHubSpot}, nil); err != nil {
				t.Fatalf("PreflightCreate = %v, want nil: nothing to check is not a refusal or a failure", err)
			}
			if stub.calls != 1 {
				t.Errorf("the dispatcher was asked %d times, want 1: only the RECORDING is skipped", stub.calls)
			}
			if got := rec.upstreamCalls(); len(got) != 0 {
				t.Errorf("a not-applicable pre-check recorded %d upstream calls, want 0: %+v", len(got), got)
			}
		})
	}

	// The skip must not end the walk: a later platform that does have something to refuse still does.
	t.Run("does not mask a later platform's refusal", func(t *testing.T) {
		rec := &recordingMetrics{}
		skipped := &preflightStub{err: ErrPreflightNotApplicable}
		refusing := &preflightStub{err: ErrABTestUnsupportedSendType}
		orch := NewOrchestrator(&fakeCampaignRepo{}, newFakeJobRepo(), map[model.Provider]PlatformDispatcher{
			model.ProviderHubSpot:   skipped,
			model.ProviderGoogleAds: refusing,
		})
		orch.SetMetrics(rec)

		err := orch.PreflightCreate(context.Background(), "proj-1",
			[]model.Provider{model.ProviderHubSpot, model.ProviderGoogleAds}, nil)
		if !errors.Is(err, ErrABTestUnsupportedSendType) {
			t.Fatalf("PreflightCreate = %v, want the second platform's refusal", err)
		}
		got := rec.upstreamCalls()
		if len(got) != 1 || got[0].platform != model.ProviderGoogleAds {
			t.Errorf("recorded %+v, want exactly the refusing platform's call", got)
		}
	})
}

// The pre-check runs on the HTTP request goroutine before the 202, against an external API.
// Left unbounded, a portal that stops answering would hold every create open instead of merely
// losing the pre-check, so the ceiling must come from the orchestrator rather than the caller.
func TestOrchestrator_PreflightCreate_BoundsThePlatformCall(t *testing.T) {
	stub := &preflightStub{}
	orch := NewOrchestrator(&fakeCampaignRepo{}, newFakeJobRepo(), map[model.Provider]PlatformDispatcher{
		model.ProviderHubSpot: stub,
	})

	// The caller's context deliberately carries NO deadline, so the bound cannot be inherited.
	beforeCall := time.Now()
	err := orch.PreflightCreate(context.Background(), "proj-1", []model.Provider{model.ProviderHubSpot}, nil)
	afterCall := time.Now()
	if err != nil {
		t.Fatalf("PreflightCreate: %v", err)
	}
	if !stub.hadDeadline {
		t.Fatal("the pre-check received a context with NO deadline; a hung portal would hold the create request open")
	}
	expectedMin := beforeCall.Add(preflightCallTimeout)
	expectedMax := afterCall.Add(preflightCallTimeout)
	if stub.gotDeadline.Before(expectedMin) || stub.gotDeadline.After(expectedMax) {
		t.Errorf("deadline %v not within [%v, %v] (call bracket + preflightCallTimeout=%v)",
			stub.gotDeadline, expectedMin, expectedMax, preflightCallTimeout)
	}
}

// A refusal is HubSpot answering a question, not HubSpot failing, so it is recorded as a
// successful upstream read. Counting it as an error would put a caller picking an unsupported
// template on the same upstream-failure rate that alerts on the platform being down; an
// ordinary failure must still record as one.
func TestOrchestrator_PreflightCreate_RecordsARefusalAsASuccessfulRead(t *testing.T) {
	cases := []struct {
		name        string
		err         error
		wantOutcome string
	}{
		{"refusal", ErrABTestUnsupportedSendType, callOutcomeOK},
		{"wrapped refusal", fmt.Errorf("pre-check: %w", ErrABTestUnsupportedSendType), callOutcomeOK},
		{"ordinary failure", errors.New("hubspot is unreachable"), callOutcomeError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recordingMetrics{}
			orch := NewOrchestrator(&fakeCampaignRepo{}, newFakeJobRepo(), map[model.Provider]PlatformDispatcher{
				model.ProviderHubSpot: &preflightStub{err: tc.err},
			})
			orch.SetMetrics(rec)

			_ = orch.PreflightCreate(context.Background(), "proj-1", []model.Provider{model.ProviderHubSpot}, nil)

			got := rec.upstreamCalls()
			if len(got) != 1 {
				t.Fatalf("recorded %d upstream calls, want exactly 1: %+v", len(got), got)
			}
			if got[0].operation != opPreflightCreate || got[0].outcome != tc.wantOutcome || got[0].platform != model.ProviderHubSpot {
				t.Errorf("recorded (%s, %s, %s), want (%s, %s, %s)",
					got[0].platform, got[0].operation, got[0].outcome,
					model.ProviderHubSpot, opPreflightCreate, tc.wantOutcome)
			}
		})
	}
}

// consultedRefusal is a config refusal a platform read produced (the Reddit lookups, #549).
type consultedRefusal struct{ error }

func (consultedRefusal) UpstreamConsulted() bool { return true }
func (c consultedRefusal) Unwrap() error         { return c.error }

// A config refusal decided on the config alone records no upstream call; one a platform read
// produced (UpstreamConsulted) records the read as successful, and is still returned.
func TestOrchestrator_PreflightCreate_RecordsAnUpstreamConfigRefusal(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want int
	}{
		"config alone":       {fmt.Errorf("%w: redditConfig.bidding: bad", ErrCreateConfigInvalid), 0},
		"upstream consulted": {consultedRefusal{fmt.Errorf("%w: redditConfig.subreddits: entry 1", ErrCreateConfigInvalid)}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			rec := &recordingMetrics{}
			orch := NewOrchestrator(&fakeCampaignRepo{}, newFakeJobRepo(), map[model.Provider]PlatformDispatcher{
				model.ProviderRedditAds: &preflightStub{err: tc.err},
			})
			orch.SetMetrics(rec)
			err := orch.PreflightCreate(context.Background(), "proj-1", []model.Provider{model.ProviderRedditAds}, nil)
			if !errors.Is(err, ErrCreateConfigInvalid) {
				t.Fatalf("PreflightCreate = %v, want the refusal", err)
			}
			got := rec.upstreamCalls()
			if len(got) != tc.want {
				t.Fatalf("recorded %d upstream calls, want %d: %+v", len(got), tc.want, got)
			}
			if tc.want == 1 && (got[0].outcome != callOutcomeOK || got[0].operation != opPreflightCreate) {
				t.Errorf("recorded %+v, want a successful preflight read", got[0])
			}
		})
	}
}

// boundCampaignRepo fails UpsertCampaign as the real repo does when the dispatch resolved to an
// upstream campaign another live brief already binds (000020 / 000042).
type boundCampaignRepo struct{ fakeCampaignRepo }

func (r *boundCampaignRepo) UpsertCampaign(_ context.Context, c *model.Campaign, _ domain.CampaignIndexPayloadFunc) (*model.Campaign, error) {
	return nil, fmt.Errorf("upsert campaign: %w: %s campaign %s is already bound to another brief", domain.ErrPlatformCampaignAlreadyBound, c.Platform, c.PlatformCampaignID)
}

// A dispatch onto an already-bound upstream campaign is a GENUINE duplicate, and the job says
// so — not "created upstream campaign but failed to record it", which would claim a creation
// this dispatch cannot vouch for. The upstream id is kept for reconciliation.
func TestOrchestrator_DispatchOntoABoundCampaignNamesTheConflict(t *testing.T) {
	jobs := newFakeJobRepo()
	orch := NewOrchestrator(&boundCampaignRepo{}, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds: okDispatcher{},
	})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, _ := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
	j := waitForTerminal(t, jobs, id)
	if j.Status != model.JobFailed {
		t.Errorf("status = %s, want failed", j.Status)
	}
	if !strings.Contains(string(j.Result), "already bound to another brief") || strings.Contains(string(j.Result), "failed to record it") {
		t.Errorf("result = %s, want the already-bound conflict named", j.Result)
	}
	if !strings.Contains(string(j.Result), "pc-google-ads") {
		t.Errorf("result = %s, want the upstream id preserved for reconciliation", j.Result)
	}
}

// lostClaimCampaignRepo fails UpsertCampaign as the real repo does when the dispatch's pending
// claim was cleared mid-flight and another row (an adoption, a later job's claim) took the
// slot: the conflict arm's job_id guard declines and nothing is written.
type lostClaimCampaignRepo struct{ fakeCampaignRepo }

func (r *lostClaimCampaignRepo) UpsertCampaign(_ context.Context, c *model.Campaign, _ domain.CampaignIndexPayloadFunc) (*model.Campaign, error) {
	return nil, fmt.Errorf("upsert campaign: %w: %s campaign %s (slot version 1) is no longer held by job %s",
		domain.ErrDispatchClaimLost, c.Platform, c.PlatformCampaignID, *c.JobID)
}

// A lost claim is neither a success nor an ordinary persist failure: the paid campaign exists
// upstream and nothing here tracks it. Both persist paths (the success upsert and the
// retained-partial upsert) must fail the platform, name reconciliation, and keep the upstream
// id in the job result so an operator can find the untracked campaign.
func TestOrchestrator_LostClaimIsReportedForReconciliationWithTheUpstreamID(t *testing.T) {
	for _, tc := range []struct {
		name       string
		dispatcher PlatformDispatcher
		wantID     string
	}{
		{"success persist", okDispatcher{}, "pc-" + string(model.ProviderGoogleAds)},
		{"retained-partial persist", partialResultDispatcher{}, "pc-orphan-" + string(model.ProviderGoogleAds)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jobs := newFakeJobRepo()
			orch := NewOrchestrator(&lostClaimCampaignRepo{}, jobs, map[model.Provider]PlatformDispatcher{
				model.ProviderGoogleAds: tc.dispatcher,
			})
			brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
			id, _ := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
			j := waitForTerminal(t, jobs, id)
			if j.Status != model.JobFailed {
				t.Errorf("status = %s, want failed", j.Status)
			}
			res := string(j.Result)
			if !strings.Contains(res, "reconciliation required") || !strings.Contains(res, "claim was cleared") {
				t.Errorf("result = %s, want the lost claim named as needing reconciliation", res)
			}
			if strings.Contains(res, "failed to record it") || strings.Contains(res, "platform campaign creation failed") {
				t.Errorf("result = %s, want the lost-claim outcome, not a generic persist/creation failure", res)
			}
			if !strings.Contains(res, tc.wantID) {
				t.Errorf("result = %s, want the untracked upstream id %s kept for reconciliation", res, tc.wantID)
			}
		})
	}
}

// idLessPartialDispatcher returns the id-less partial shape (an ambiguous create / LinkedIn
// group-only orphan): no upstream campaign id, its reconcile detail ONLY in Result, alongside an
// error. Steps and the URL stand in for the blob's non-identifying content, which must not leave
// the row it was meant for.
type idLessPartialDispatcher struct{}

const idLessPartialStepText = "platform said: quota exceeded for account 42"

func (idLessPartialDispatcher) Dispatch(_ context.Context, _ *model.CampaignBrief, _ model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	blob, _ := json.Marshal(map[string]any{
		"platform":          "linkedin",
		"campaignGroupName": "grp-name-7",
		"campaignGroupId":   "grp-id-7",
		"campaignName":      "camp-name-7",
		"campaignId":        "",
		"accountId":         "acct-7",
		"linkedInUrl":       "https://example.invalid/should-not-copy",
		"steps":             []string{idLessPartialStepText},
	})
	return &model.Campaign{Status: model.CampaignStatusUnconfirmed, CampaignName: "camp-name-7", Result: blob},
		errors.New(idLessPartialDispatchErr)
}

const idLessPartialDispatchErr = "campaign create outcome unknown"

// An id-less partial whose claim is lost has NO campaign_id, so the identifiers in its Result
// blob are the only way to find what it created — and the row that would have held the blob was
// never written. The job result and the ERROR log must both carry those identifiers (and only
// those: no Steps text, no URL), and the message must say no id was captured.
func TestOrchestrator_IDLessPartialWithALostClaimKeepsItsReconcileDetail(t *testing.T) {
	h := &capturingHandler{}
	prev := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(prev) })

	jobs := newFakeJobRepo()
	orch := NewOrchestrator(&lostClaimCampaignRepo{}, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderLinkedInAds: idLessPartialDispatcher{},
	})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, _ := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderLinkedInAds}, nil)
	j := waitForTerminal(t, jobs, id)
	if j.Status != model.JobFailed {
		t.Errorf("status = %s, want failed", j.Status)
	}

	var stored []platformResult
	if err := json.Unmarshal(j.Result, &stored); err != nil || len(stored) != 1 {
		t.Fatalf("decode job result %s: %v", j.Result, err)
	}
	got := stored[0]
	if got.Error != lostClaimNoIDResultError {
		t.Errorf("error = %q, want the id-less lost-claim message", got.Error)
	}
	if got.CampaignID != "" {
		t.Errorf("campaign_id = %q, want none (no upstream id was captured)", got.CampaignID)
	}
	want := map[string]string{
		"campaignGroupId": "grp-id-7", "campaignGroupName": "grp-name-7",
		"campaignName": "camp-name-7", "accountId": "acct-7",
	}
	for k, v := range want {
		if got.Reconcile[k] != v {
			t.Errorf("reconcile[%s] = %q, want %q (reconcile = %v)", k, got.Reconcile[k], v, got.Reconcile)
		}
	}
	// Status is state, not a lookup handle: it belongs in the log, never in reconcile.
	if _, ok := got.Reconcile["status"]; ok {
		t.Errorf("reconcile carries status (%v); it holds identifiers only", got.Reconcile["status"])
	}
	if strings.Contains(string(j.Result), idLessPartialDispatchErr) {
		t.Errorf("job result %s carries the provider error; the client message must stay generic", j.Result)
	}
	if strings.Contains(string(j.Result), idLessPartialStepText) || strings.Contains(string(j.Result), "should-not-copy") {
		t.Errorf("job result %s carries non-identifying blob content (steps / URL)", j.Result)
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	found := false
	for _, rec := range h.recs {
		if !strings.Contains(rec.Message, "dispatch claim lost") {
			continue
		}
		var gotJob, reconcile, dispatchErr, status string
		rec.Attrs(func(a slog.Attr) bool {
			switch a.Key {
			case "job_id":
				gotJob = a.Value.String()
			case "reconcile":
				reconcile = fmt.Sprint(a.Value.Any())
			case "dispatch_error":
				dispatchErr = fmt.Sprint(a.Value.Any())
			case "status":
				status = a.Value.String()
			}
			return true
		})
		if gotJob != id {
			continue
		}
		found = true
		// The provider's own failure: returning through the lost-claim path skips the
		// retained-partial log line that normally carries it, so this record must.
		if status != model.CampaignStatusUnconfirmed {
			t.Errorf("lost-claim log status = %q, want %q (kept in the log, not in reconcile)", status, model.CampaignStatusUnconfirmed)
		}
		if !strings.Contains(dispatchErr, idLessPartialDispatchErr) {
			t.Errorf("lost-claim log dispatch_error = %q, want the provider error %q", dispatchErr, idLessPartialDispatchErr)
		}
		if !strings.Contains(reconcile, "grp-id-7") || !strings.Contains(reconcile, "camp-name-7") {
			t.Errorf("lost-claim log reconcile = %q, want the group id and campaign name", reconcile)
		}
		if strings.Contains(reconcile, idLessPartialStepText) {
			t.Errorf("lost-claim log reconcile = %q carries Steps text", reconcile)
		}
	}
	if !found {
		t.Fatal("no lost-claim ERROR log for this job")
	}
}

// reconcileRef must never drop a legitimate identifier. LinkedIn (and X, Meta creatives) accept
// names of 255 CHARACTERS; a 255-rune multibyte name is ~765 bytes, which a byte cap of 256
// dropped — leaving nothing to find an id-less orphan by. A value past the rune cap is
// truncated (to valid UTF-8) and flagged, never dropped.
func TestReconcileRefKeepsLongMultibyteNamesAndFlagsTruncation(t *testing.T) {
	name255 := strings.Repeat("日", 255) // 255 runes, 765 bytes
	if utf8.RuneCountInString(name255) != 255 || len(name255) <= 256 {
		t.Fatalf("fixture: %d runes / %d bytes, want 255 runes over 256 bytes", utf8.RuneCountInString(name255), len(name255))
	}
	huge := strings.Repeat("é", reconcileRefMaxRunes+10)
	blob, _ := json.Marshal(map[string]any{
		"campaignGroupName": name255,
		"campaignGroupId":   "grp-1",
		"campaignName":      huge,
	})
	ref, _ := reconcileRef(&model.Campaign{Status: model.CampaignStatusUnconfirmed, Result: blob})

	if ref["campaignGroupName"] != name255 {
		t.Errorf("255-rune multibyte name was not kept verbatim (got %d runes)", utf8.RuneCountInString(fmt.Sprint(ref["campaignGroupName"])))
	}
	if _, flagged := ref["campaignGroupNameTruncated"]; flagged {
		t.Error("a name within the cap was flagged as truncated")
	}
	got, _ := ref["campaignName"].(string)
	if utf8.RuneCountInString(got) != reconcileRefMaxRunes || !utf8.ValidString(got) {
		t.Errorf("over-cap name: %d runes (valid UTF-8: %v), want truncated to %d valid runes",
			utf8.RuneCountInString(got), utf8.ValidString(got), reconcileRefMaxRunes)
	}
	if ref["campaignNameTruncated"] != true {
		t.Errorf("over-cap name was not flagged as truncated: %v", ref["campaignNameTruncated"])
	}
	if ref["campaignGroupId"] != "grp-1" {
		t.Errorf("campaignGroupId = %q, want grp-1", ref["campaignGroupId"])
	}
}

// reconcileRef keeps the identifier COLLECTIONS a partial-result contract records for
// reconciliation, not just scalar ids: Google Ads' creativeAssetIds / extensionAssetIds (the only
// handle on account-level assets a failed create leaves behind) and LinkedIn's imageUrns (stored
// asset id -> urn:li:image). A lost claim never writes the row that holds them, so dropping them
// loses every handle. Steps, URLs and non-string shapes stay out; long elements are capped and
// the field flagged.
func TestReconcileRefKeepsIdentifierCollections(t *testing.T) {
	longID := strings.Repeat("x", reconcileRefMaxRunes+5)
	google, _ := json.Marshal(map[string]any{
		"campaignId":        "",
		"campaignName":      "g-camp",
		"creativeAssetIds":  []string{"asset-1", "asset-2", longID},
		"extensionAssetIds": []string{"ext-1"},
		"steps":             []string{"provider said: internal error"},
		"finalUrl":          "https://example.invalid/landing",
		"budgetIds":         []int{7},
	})
	linkedin, _ := json.Marshal(map[string]any{
		"campaignGroupId": "grp-9",
		"imageUrns":       map[string]string{"stored-asset-1": "urn:li:image:C4D10AQ"},
		"linkedInUrl":     "https://example.invalid/li",
		"steps":           []string{"provider said: bad creative"},
	})

	g, _ := reconcileRef(&model.Campaign{Status: model.CampaignStatusUnconfirmed, Result: google})
	assets, _ := g["creativeAssetIds"].([]string)
	if len(assets) != 3 || assets[0] != "asset-1" || assets[1] != "asset-2" || utf8.RuneCountInString(assets[2]) != reconcileRefMaxRunes {
		t.Errorf("creativeAssetIds = %v, want both asset ids and the long one capped", g["creativeAssetIds"])
	}
	if g["creativeAssetIdsTruncated"] != true {
		t.Errorf("creativeAssetIds with an over-cap element was not flagged: %v", g["creativeAssetIdsTruncated"])
	}
	if ext, _ := g["extensionAssetIds"].([]string); len(ext) != 1 || ext[0] != "ext-1" {
		t.Errorf("extensionAssetIds = %v, want [ext-1]", g["extensionAssetIds"])
	}
	if _, ok := g["extensionAssetIdsTruncated"]; ok {
		t.Error("extensionAssetIds flagged as truncated with nothing over the cap")
	}

	l, _ := reconcileRef(&model.Campaign{Status: model.CampaignStatusGroupCreated, Result: linkedin})
	if urns, _ := l["imageUrns"].(map[string]string); urns["stored-asset-1"] != "urn:li:image:C4D10AQ" {
		t.Errorf("imageUrns = %v, want the stored asset id -> image urn", l["imageUrns"])
	}
	if l["campaignGroupId"] != "grp-9" {
		t.Errorf("campaignGroupId = %v, want grp-9", l["campaignGroupId"])
	}

	for name, ref := range map[string]map[string]any{"google": g, "linkedin": l} {
		dump := fmt.Sprint(ref)
		for _, banned := range []string{"provider said", "example.invalid"} {
			if strings.Contains(dump, banned) {
				t.Errorf("%s reconcile %s carries non-identifier content %q", name, dump, banned)
			}
		}
		if _, ok := ref["budgetIds"]; ok {
			t.Errorf("%s reconcile kept a non-string collection: %v", name, ref["budgetIds"])
		}
	}
}

// Dispatchers keep identifiers in NESTED structures too, and a lost claim never writes the row
// that holds them: HubSpot's abTestVariant (the A/B variant email), Google's adGroups (every ad
// group the cascade attempted, with its ads and criteria), and Meta's Ads (per-ad ad, creative
// and image-hash ids). reconcileRef descends into objects and arrays of objects and keeps their
// identifier-keyed values under a dotted path, while still dropping text (subjects, Steps),
// URLs, numbers and state.
func TestReconcileRefKeepsNestedIdentifiers(t *testing.T) {
	hubspot, _ := json.Marshal(map[string]any{
		"id": "email-1", "name": "Launch email", "subject": "Big news inside", "state": "DRAFT",
		"hubspotUrl":    "https://example.invalid/hs",
		"abTestVariant": map[string]any{"id": "email-2", "name": "Launch email (B)", "subject": "Variant subject"},
	})
	google, _ := json.Marshal(map[string]any{
		"campaignId": "", "campaignName": "LFX | Search Campaign | x",
		"adGroups": []map[string]any{
			{"name": "grp-a", "id": "111", "adIds": []string{"a1", "a2"}, "keywordCriteriaIds": []string{"k1"}},
			{"name": "grp-b", "id": ""},
		},
		"steps": []string{"provider said: partial failure"},
	})
	// A Demand Gen group with several ads (#474) records each ad's assets under adGroups[i].ads[j]
	// — depth 3, the deepest the walk keeps — so a reconciler can tell ad 2's orphaned assets
	// (no id) from ad 1's.
	demandGen, _ := json.Marshal(map[string]any{
		"campaignId": "222", "campaignName": "LFX | Demand Gen Campaign | x",
		"adGroups": []map[string]any{{
			"name": "grp", "id": "333", "adIds": []string{"444"}, "plannedAds": 2,
			"ads": []map[string]any{
				{"name": "Cut A", "id": "444", "creativeAssetIds": []string{"900", "950"}},
				{"name": "Cut B", "creativeAssetIds": []string{"901"}},
			},
		}},
	})
	meta, _ := json.Marshal(map[string]any{
		"CampaignID": "c-1", "AdSetID": "as-1", "AdCount": 2, "MetaURL": "https://example.invalid/meta",
		"Ads": []map[string]any{
			{"Variant": 1, "AdID": "ad-1", "CreativeID": "cr-1", "ImageHash": "h-1"},
			{"Variant": 2, "AdID": "ad-2", "CreativeID": "cr-2"},
		},
		"Steps": []string{"provider said: variant 3 failed"},
	})

	for _, tc := range []struct {
		name string
		blob []byte
		want map[string]any
	}{
		{"hubspot", hubspot, map[string]any{
			"id": "email-1", "name": "Launch email",
			"abTestVariant.id": "email-2", "abTestVariant.name": "Launch email (B)",
		}},
		{"google", google, map[string]any{
			"campaignName":     "LFX | Search Campaign | x",
			"adGroups[0].name": "grp-a", "adGroups[0].id": "111",
			"adGroups[0].adIds": []string{"a1", "a2"}, "adGroups[0].keywordCriteriaIds": []string{"k1"},
			"adGroups[1].name": "grp-b",
		}},
		{"google demand gen ads", demandGen, map[string]any{
			"campaignId": "222", "campaignName": "LFX | Demand Gen Campaign | x",
			"adGroups[0].name": "grp", "adGroups[0].id": "333", "adGroups[0].adIds": []string{"444"},
			"adGroups[0].ads[0].name": "Cut A", "adGroups[0].ads[0].id": "444",
			"adGroups[0].ads[0].creativeAssetIds": []string{"900", "950"},
			"adGroups[0].ads[1].name":             "Cut B",
			"adGroups[0].ads[1].creativeAssetIds": []string{"901"},
		}},
		{"meta", meta, map[string]any{
			"CampaignID": "c-1", "AdSetID": "as-1",
			"Ads[0].AdID": "ad-1", "Ads[0].CreativeID": "cr-1", "Ads[0].ImageHash": "h-1",
			"Ads[1].AdID": "ad-2", "Ads[1].CreativeID": "cr-2",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref, capped := reconcileRef(&model.Campaign{Status: model.CampaignStatusUnconfirmed, Result: tc.blob})
			if capped {
				t.Error("a small blob was reported as capped")
			}
			for k, v := range tc.want {
				if fmt.Sprint(ref[k]) != fmt.Sprint(v) {
					t.Errorf("ref[%s] = %v, want %v (ref = %v)", k, ref[k], v, ref)
				}
			}
			if len(ref) != len(tc.want) {
				t.Errorf("ref has %d keys, want exactly %d: %v", len(ref), len(tc.want), ref)
			}
			dump := fmt.Sprint(ref)
			for _, banned := range []string{"provider said", "example.invalid", "subject", "Big news", "DRAFT", "Unconfirmed", "unconfirmed"} {
				if strings.Contains(dump, banned) {
					t.Errorf("reconcile %s carries non-identifier content %q", dump, banned)
				}
			}
		})
	}
}

// The recursion and the payload are bounded: a blob deeper than reconcileRefMaxDepth is not
// followed past it, and one with more identifiers than reconcileRefMaxStrings stops at the cap
// and says so, in sorted key order so the same blob always keeps the same prefix.
func TestReconcileRefIsBounded(t *testing.T) {
	deep, _ := json.Marshal(map[string]any{
		"a": map[string]any{"id": "d2", "b": map[string]any{"id": "d3", "c": map[string]any{"id": "d4"}}},
	})
	ref, _ := reconcileRef(&model.Campaign{Result: deep})
	if ref["a.id"] != "d2" || ref["a.b.id"] != "d3" {
		t.Errorf("depth 2 and 3 identifiers missing: %v", ref)
	}
	if _, ok := ref["a.b.c.id"]; ok {
		t.Errorf("descended past depth %d: %v", reconcileRefMaxDepth, ref)
	}

	ads := make([]map[string]any, reconcileRefMaxStrings+50)
	for i := range ads {
		ads[i] = map[string]any{"AdID": fmt.Sprintf("ad-%04d", i)}
	}
	huge, _ := json.Marshal(map[string]any{"Ads": ads})
	ref, capped := reconcileRef(&model.Campaign{Result: huge})
	if !capped {
		t.Error("a blob past the string cap was not reported as capped")
	}
	if len(ref) != reconcileRefMaxStrings {
		t.Errorf("kept %d identifiers, want exactly the %d cap", len(ref), reconcileRefMaxStrings)
	}
	if ref["Ads[0].AdID"] != "ad-0000" {
		t.Errorf("the first identifier in key order was not kept: %v", ref["Ads[0].AdID"])
	}
}

// The payload bound must never cost the campaign's own handles. A Google-shaped blob with
// hundreds of ad-group criterion ids used to exhaust the 256-string bound inside adGroups —
// visited before campaignId/budgetId in a depth-first, sorted walk — so the top-level campaign
// and budget ids and names were dropped. Breadth-first, scalars first, they always survive and
// only the nested tail is cut.
func TestReconcileRefKeepsTopLevelHandlesWhenNestedListsExhaustTheBound(t *testing.T) {
	groups := make([]map[string]any, 5)
	for g := range groups {
		ids := make([]string, 120)
		for i := range ids {
			ids[i] = fmt.Sprintf("kw-%d-%03d", g, i)
		}
		groups[g] = map[string]any{"name": fmt.Sprintf("grp-%d", g), "id": fmt.Sprintf("ag-%d", g), "keywordCriteriaIds": ids}
	}
	blob, _ := json.Marshal(map[string]any{
		// "adGroups" sorts BEFORE every one of these keys.
		"adGroups":     groups,
		"budgetId":     "budget-1",
		"budgetName":   "LFX | Budget | x",
		"campaignId":   "camp-1",
		"campaignName": "LFX | Search Campaign | x",
	})
	ref, capped := reconcileRef(&model.Campaign{Result: blob})
	if !capped {
		t.Fatal("600 criterion ids did not hit the bound; the fixture no longer exercises it")
	}
	for k, v := range map[string]string{
		"budgetId": "budget-1", "budgetName": "LFX | Budget | x",
		"campaignId": "camp-1", "campaignName": "LFX | Search Campaign | x",
	} {
		if ref[k] != v {
			t.Errorf("top-level %s = %v, want %q: the bound was spent on nested ids first", k, ref[k], v)
		}
	}
	// Depth-2 scalars come before depth-2 collections, so every group's id and name survive.
	for g := 0; g < 5; g++ {
		if ref[fmt.Sprintf("adGroups[%d].id", g)] != fmt.Sprintf("ag-%d", g) {
			t.Errorf("adGroups[%d].id missing: nested scalars must outrank nested lists", g)
		}
	}
	if _, ok := ref["adGroups[4].keywordCriteriaIds"]; ok {
		t.Error("the LAST group's criterion ids were kept; truncation must cut the latest entries")
	}
}

// X uploads the creative image BEFORE the campaign POST, so its name-only partial carries the
// Media Library mediaKey as the only handle on that upload. The suffix rule cannot see it (no
// id/name/urn/hash ending), so it is an EXACT, case-insensitive allowlist entry — and only that:
// a broad "key" suffix would let credential-shaped fields through, which this pins too.
func TestReconcileRefKeepsXMediaKeyButNoOtherKeyFields(t *testing.T) {
	blob, _ := json.Marshal(map[string]any{
		"Platform":     "twitter-ads",
		"CampaignName": "LFX | Event | x",
		"AccountID":    "18ce54d4x5t",
		"MediaKey":     "3_1234567890123456789",
		"TwitterURL":   "https://example.invalid/x",
		"Steps":        []string{"provider said: campaign create timed out"},
		"apiKey":       "should-never-appear",
		"tokenKey":     "should-never-appear",
	})
	ref, _ := reconcileRef(&model.Campaign{Result: blob})
	if ref["MediaKey"] != "3_1234567890123456789" {
		t.Errorf("MediaKey = %v, want the media library key kept (ref = %v)", ref["MediaKey"], ref)
	}
	if ref["CampaignName"] != "LFX | Event | x" || ref["AccountID"] != "18ce54d4x5t" {
		t.Errorf("X name-only partial lost its name/account: %v", ref)
	}
	lower, _ := reconcileRef(&model.Campaign{Result: json.RawMessage(`{"mediakey":"3_9"}`)})
	if lower["mediakey"] != "3_9" {
		t.Errorf("the mediaKey match must be case-insensitive: %v", lower)
	}
	if dump := fmt.Sprint(ref); strings.Contains(dump, "should-never-appear") || strings.Contains(dump, "example.invalid") {
		t.Errorf("reconcile %s carries a non-identifier key field or URL", dump)
	}
}

// A Google Ads Demand Gen partial (#498) keeps its demographic Audience on a lost claim: the
// resource name when the Audience was created, and the planned name when the create is
// UNCONFIRMED and no budget or campaign exists.
func TestReconcileRefKeepsTheDemandGenDemographicAudience(t *testing.T) {
	created, _ := json.Marshal(map[string]any{
		"campaignName":                     "LFX | DemandGen Campaign | tlf | x",
		"campaignBudgetName":               "LFX | DemandGen Campaign | tlf | x",
		"demandGenDemographicAudience":     "customers/1/audiences/777",
		"demandGenDemographicAudienceName": "LFX | DemandGen Campaign | tlf | x | Demographics f339a2ebe4b8c46f",
		"steps":                            []string{"Demographic Audience created"},
	})
	ref, _ := reconcileRef(&model.Campaign{Result: created})
	if ref["demandGenDemographicAudience"] != "customers/1/audiences/777" ||
		ref["demandGenDemographicAudienceName"] != "LFX | DemandGen Campaign | tlf | x | Demographics f339a2ebe4b8c46f" {
		t.Errorf("created partial lost its Audience: %v", ref)
	}
	unconfirmed, _ := json.Marshal(map[string]any{
		"campaignName":                     "LFX | DemandGen Campaign | tlf | x",
		"demandGenDemographicAudienceName": "LFX | DemandGen Campaign | tlf | x | Demographics f339a2ebe4b8c46f",
		"steps":                            []string{"Demographic Audience UNCONFIRMED"},
	})
	ref, _ = reconcileRef(&model.Campaign{Result: unconfirmed})
	if ref["demandGenDemographicAudienceName"] != "LFX | DemandGen Campaign | tlf | x | Demographics f339a2ebe4b8c46f" {
		t.Errorf("unconfirmed partial lost the planned Audience name: %v", ref)
	}
	if _, ok := ref["steps"]; ok {
		t.Errorf("steps must not be copied: %v", ref)
	}
}

// #518: each Demand Gen ad group's own demographic Audience is kept too, by resource and by
// planned name, including the UNCONFIRMED entry that has only the name.
func TestReconcileRefKeepsEachAdGroupDemographicAudience(t *testing.T) {
	blob, _ := json.Marshal(map[string]any{
		"campaignName": "LFX | DemandGen Campaign | tlf | x",
		"demandGenAdGroupAudiences": []map[string]string{
			{"adGroupName": "x | A", "demographicAudience": "customers/1/audiences/901", "demographicAudienceName": "LFX | x | A | Demographics 1"},
			{"adGroupName": "x | B", "demographicAudienceName": "LFX | x | B | Demographics 2"},
		},
	})
	ref, _ := reconcileRef(&model.Campaign{Result: blob})
	for k, want := range map[string]string{
		"demandGenAdGroupAudiences[0].demographicAudience":     "customers/1/audiences/901",
		"demandGenAdGroupAudiences[0].demographicAudienceName": "LFX | x | A | Demographics 1",
		"demandGenAdGroupAudiences[1].demographicAudienceName": "LFX | x | B | Demographics 2",
	} {
		if ref[k] != want {
			t.Errorf("ref[%q] = %v, want %q (ref %v)", k, ref[k], want, ref)
		}
	}
}

// googleWarningDispatcher returns a fresh Google Ads campaign whose Result is Google's own
// result struct carrying a create warning (#812), as the Google dispatcher writes it.
type googleWarningDispatcher struct{ result []byte }

func (d googleWarningDispatcher) Dispatch(_ context.Context, _ *model.CampaignBrief, p model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	return &model.Campaign{PlatformCampaignID: "pc-" + string(p), Status: "paused", CampaignName: "n", Result: d.result}, nil
}

// Copilot on #823: the no-location and account-goals warnings of a successful Google Ads create
// must reach the caller through job polling (PlatformResult.warnings), not only the Result's
// steps, which GetJob never exposes. Drives a fresh create through Start to the stored job.
func TestOrchestrator_GoogleAdsCreateWarningsReachJobPolling(t *testing.T) {
	const warn = "Warning: no location or proximity targeting was set (synthetic)"
	blob, err := json.Marshal(googleads.CampaignResult{CampaignID: "1", Steps: []string{"created", warn}, Warnings: []string{warn}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	jobs := newFakeJobRepo()
	orch := NewOrchestrator(&fakeCampaignRepo{}, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds: googleWarningDispatcher{result: blob},
	})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, err := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	j := waitForTerminal(t, jobs, id)
	if j.Status != model.JobSucceeded {
		t.Fatalf("status = %s, want succeeded (%s)", j.Status, j.Result)
	}
	var stored []struct {
		Platform string   `json:"platform"`
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal(j.Result, &stored); err != nil {
		t.Fatalf("job result is not a platform-result array: %v (%s)", err, j.Result)
	}
	for _, p := range stored {
		if p.Platform == string(model.ProviderGoogleAds) && slices.Contains(p.Warnings, warn) {
			if slices.Contains(p.Warnings, "created") {
				t.Errorf("job warnings carry a plain step line: %v", p.Warnings)
			}
			return
		}
	}
	t.Errorf("job result %s does not carry the Google Ads create warning", j.Result)
}
