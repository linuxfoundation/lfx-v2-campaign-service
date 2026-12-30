// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/indexer"
)

// MetaAdSetReader is an OPTIONAL dispatcher capability (LFXV2-2665, Meta only): read the ad sets
// under a campaign with their status, budget and delivery counters. Type-asserted, so a dispatcher
// without it yields ErrMetaAdSetsUnsupported → 400. A pure read: no upstream mutation, nothing
// written to the row.
type MetaAdSetReader interface {
	ReadMetaAdSets(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, window model.MetricsWindow) (*model.MetaAdSets, error)
}

// MetaAdSetStatusToggler is an OPTIONAL dispatcher capability (LFXV2-2665, Meta only): pause or
// resume ONE ad set of a campaign. status is model.MetaAdSetStatusActive or
// model.MetaAdSetStatusPaused.
//
// Contract: every guard (provenance, ownership of the ad set, the adopted-ACTIVATE refusal) runs
// BEFORE the write, and the write is sent at most once. A nil error carries APPLIED or
// ALREADY_IN_STATE; a write whose outcome is unknown returns an error implementing
// Unconfirmed() bool; every other error means nothing was changed.
//
// beforeWrite, when non-nil, is called at most once: after every guard and the pre-write read,
// only when the single write is about to be sent, and never on ALREADY_IN_STATE. If it returns an
// error, nothing is sent and that failure is returned (wrapped) as an ordinary error.
type MetaAdSetStatusToggler interface {
	ToggleMetaAdSetStatus(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, adSetID, status string, beforeWrite MetaAdSetBeforeWrite) (*model.MetaAdSetStatusResult, error)
}

// MetaAdSetBeforeWrite is the hook MetaAdSetStatusToggler runs immediately before its one write.
type MetaAdSetBeforeWrite func(ctx context.Context) error

// SupportsMetaAdSetToggle reports whether platform's dispatcher implements
// MetaAdSetStatusToggler, so the service can answer 400 before it takes the campaign's write lock.
func (o *Orchestrator) SupportsMetaAdSetToggle(platform model.Provider) bool {
	d, ok := o.dispatchers[platform]
	if !ok {
		return false
	}
	_, ok = d.(MetaAdSetStatusToggler)
	return ok
}

// ReadMetaAdSets reads a campaign's ad sets through its dispatcher's MetaAdSetReader. The
// capability is checked FIRST, so a non-Meta row is 400 whatever its provisioning state; a row
// with no platform campaign id is then refused without contacting anything.
func (o *Orchestrator) ReadMetaAdSets(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, window model.MetricsWindow) (*model.MetaAdSets, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrMetaAdSetsUnsupported, platform)
	}
	reader, ok := d.(MetaAdSetReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrMetaAdSetsUnsupported, platform)
	}
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	callCtx, cancel := context.WithTimeout(ctx, metricsCallTimeout)
	defer cancel()
	start := time.Now()
	out, rerr := reader.ReadMetaAdSets(callCtx, projectID, platform, campaign, window)
	o.recordUpstream(ctx, platform, opReadMetaAdSets, start, rerr)
	if rerr != nil {
		return nil, rerr
	}
	if out == nil {
		return nil, fmt.Errorf("%s ad-set reader returned a nil result with no error", platform)
	}
	if out.AdSets == nil {
		out.AdSets = []model.MetaAdSet{}
	}
	return out, nil
}

// ToggleMetaAdSetStatus pauses or resumes one ad set through the dispatcher's
// MetaAdSetStatusToggler, under the campaign toggle's total deadline.
func (o *Orchestrator) ToggleMetaAdSetStatus(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, adSetID, status string, beforeWrite MetaAdSetBeforeWrite) (*model.MetaAdSetStatusResult, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrMetaAdSetsUnsupported, platform)
	}
	toggler, ok := d.(MetaAdSetStatusToggler)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrMetaAdSetsUnsupported, platform)
	}
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	callCtx, cancel := context.WithTimeout(ctx, toggleCallTimeout)
	defer cancel()
	start := time.Now()
	res, terr := toggler.ToggleMetaAdSetStatus(callCtx, projectID, platform, campaign, adSetID, status, beforeWrite)
	o.recordUpstream(ctx, platform, opToggleMetaAdSetStatus, start, terr)
	if terr != nil {
		return nil, terr
	}
	if res == nil {
		return nil, fmt.Errorf("%s ad-set toggler returned a nil result with no error", platform)
	}
	return res, nil
}

// metaAdSetIDOK is the design's ad_set_id rule (Pattern ^[1-9][0-9]*$, MaxLength 32), repeated for
// a direct caller. meta.ValidateAdSetID is the same rule; the service does not import the
// platform package.
func metaAdSetIDOK(id string) bool {
	if id == "" || len(id) > 32 || id[0] == '0' {
		return false
	}
	for _, r := range id {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// ListMetaAdSets reads a Meta campaign's ad sets live. A pure read; nothing is persisted, so there
// is no If-Match and no ETag.
func (s *BriefService) ListMetaAdSets(ctx context.Context, p *briefs.ListMetaAdSetsPayload) (*briefs.MetaAdSets, error) {
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	window := model.MetricsWindowLast30Days
	if p.Window != nil {
		window = model.MetricsWindow(*p.Window)
		if !model.IsValidMetricsWindow(window) {
			return nil, &briefs.BadRequestError{Code: "400", Message: "window must be one of: today, yesterday, last_7_days, last_14_days, last_30_days, this_month, last_month"}
		}
	}
	// The (project, brief, campaign) triple is the ownership guard. This is the ONLY 404 this
	// endpoint answers for a campaign: nothing Meta says is ever reported as absence.
	existing, gerr := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	rb, rerr := orch.ReadMetaAdSets(ctx, p.ProjectID, existing.Platform, existing, window)
	if rerr != nil {
		return nil, s.classifyMetaAdSetError(ctx, "read", p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, rerr)
	}
	out := &briefs.MetaAdSets{
		CampaignID:         p.CampaignID,
		PlatformCampaignID: rb.PlatformCampaignID,
		Window:             string(window),
		Currency:           rb.Currency,
		ReadAt:             rb.ReadAt.UTC().Format(time.RFC3339),
		AdSets:             make([]*briefs.MetaAdSet, 0, len(rb.AdSets)),
	}
	for _, a := range rb.AdSets {
		var budgetType *string
		if a.BudgetType != nil {
			budgetType = optionalString(string(*a.BudgetType))
		}
		var learning *briefs.MetaLearningPhase
		if a.Learning != nil {
			learning = &briefs.MetaLearningPhase{Status: a.Learning.Status, Conversions: a.Learning.Conversions}
		}
		out.AdSets = append(out.AdSets, &briefs.MetaAdSet{
			ID:                 a.ID,
			Listed:             a.Listed,
			Name:               a.Name,
			Status:             a.Status,
			EffectiveStatus:    a.EffectiveStatus,
			BidStrategy:        a.BidStrategy,
			BudgetType:         budgetType,
			BudgetAmount:       a.BudgetAmount,
			Impressions:        a.Impressions,
			Clicks:             a.Clicks,
			CostMicros:         a.CostMicros,
			Ctr:                a.Ctr,
			Recorded:           a.Recorded,
			DeliberatelyPaused: a.DeliberatelyPaused,
			Issues:             toBriefsMetaDeliveryIssues(a.Issues),
			LearningPhase:      learning,
		})
	}
	out.AdSetCount = len(out.AdSets)
	return out, nil
}

// ToggleMetaAdSetStatus pauses or resumes ONE ad set of a Meta campaign, under the per-entity levers'
// If-Match, claim, cooldown and deliberate-pause record contract (runPauseLever). Only the campaign's
// RECORDED ad set is tracked — the campaign ACTIVATE cascade touches no other — so an ADOPTED row (which
// records none) and a hand-added ad set persist nothing.
func (s *BriefService) ToggleMetaAdSetStatus(ctx context.Context, p *briefs.ToggleMetaAdSetStatusPayload) (*briefs.MetaAdSetStatusChange, error) {
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	version, err := parseBriefIfMatch(p.IfMatch)
	if err != nil {
		return nil, err
	}
	// Both repeated for a direct (non-generated) caller; Goa enforces them over HTTP. The ad set id
	// is checked before ANY connection work, so a permanent input fault is always 400.
	if p.Status != model.MetaAdSetStatusActive && p.Status != model.MetaAdSetStatusPaused {
		return nil, &briefs.BadRequestError{Code: "400", Message: "status must be 'ACTIVE' or 'PAUSED'"}
	}
	if !metaAdSetIDOK(p.AdSetID) {
		return nil, &briefs.BadRequestError{Code: "400", Message: "ad_set_id must be a Meta ad set id: 1-32 digits without a leading zero"}
	}
	existing, err := loadPauseLeverCampaign(ctx, campaignRepo, adSetLeverNoun, p.ProjectID, p.BriefID, p.CampaignID, version, p.Status,
		orch.SupportsMetaAdSetToggle, "ad-set status changes are supported for Meta campaigns only")
	if err != nil {
		return nil, err
	}
	var previous string
	row, outcome, err := s.runPauseLever(ctx, campaignRepo, pauseLever{
		noun: adSetLeverNoun, projectID: p.ProjectID, briefID: p.BriefID, campaignID: p.CampaignID, status: p.Status,
		entity: []any{"ad_set_id", p.AdSetID}, existing: existing, version: version,
		tracked: model.MetaAdSetRecorded(existing.Result, p.AdSetID),
		held:    model.MetaAdSetPauseRecorded(existing.Result, p.AdSetID),
		setRec:  adSetPauseRecord(p.AdSetID, true), clearRec: adSetPauseRecord(p.AdSetID, false),
		toggle: func(beforeWrite MetaAdSetBeforeWrite) (string, error) {
			res, terr := orch.ToggleMetaAdSetStatus(ctx, p.ProjectID, existing.Platform, existing, p.AdSetID, p.Status, beforeWrite)
			if terr != nil {
				return "", terr
			}
			previous = res.PreviousStatus
			return res.Outcome, nil
		},
		classify: func(terr error) error {
			return s.classifyMetaAdSetError(ctx, "toggle", p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, terr)
		},
	})
	if err != nil {
		return nil, err
	}
	return &briefs.MetaAdSetStatusChange{
		CampaignID:      p.CampaignID,
		AdSetID:         p.AdSetID,
		RequestedStatus: p.Status,
		Outcome:         outcome,
		PreviousStatus:  optionalString(previous),
		Etag:            optStr(briefETag(row.Version)),
	}, nil
}

// persistCtxFor detaches a post-outcome row write from the request's cancellation, bounded by
// persistResultTimeout — the campaign toggle's rule: once Meta has answered, the row must catch up
// even if the client has gone.
func persistCtxFor(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), persistResultTimeout)
}

// persistMetaAdSetRecord writes row with rec applied to its deliberate-pause record (an ad set's or,
// since #550 gap 14, an ad's; see metaPauseRecord), gated on expectedVersion, on the claim holder's connection, co-indexed like every other
// campaign write. It returns the row as written (its version bumped).
func (s *BriefService) persistMetaAdSetRecord(ctx context.Context, repo domain.CampaignRepository, row *model.Campaign, rec metaPauseRecord, expectedVersion int64, lockToken domain.CampaignLockToken) (*model.Campaign, error) {
	if lockToken.CampaignID == "" {
		// Never write without holding the campaign's claim: the zero token makes ReplaceCampaign
		// use a pooled connection with no lock, which would bypass another writer's claim.
		return nil, fmt.Errorf("%w: refusing to write the record without holding the claim", errMetaAdSetClaimLost)
	}
	result, err := rec.apply(row.Result)
	if err != nil {
		return nil, err
	}
	cp := *row
	cp.Result = result
	cp.UpdatedBy = attributedActor(ctx, rec.actor)
	return repo.ReplaceCampaign(ctx, &cp, expectedVersion, lockToken, s.campaignIndexPayload(indexer.ActionUpdated))
}

// errMetaAdSetRecordUnknown: a deliberate-pause record write whose commit outcome could not be
// reconciled — it may or may not be on the row.
var errMetaAdSetRecordUnknown = errors.New("whether the ad set's deliberate-pause record was written is unknown")

// writeMetaAdSetRecord is persistMetaAdSetRecord with an ambiguous commit RECONCILED. A commit
// error (domain.ErrWriteOutcomeUnknown) does not prove a rollback, so it is settled under a
// detached deadline (persistResultTimeout per step) — and ON THE CLAIMED CONNECTION, never a
// second pooled one beside it: the claim pins its connection for the whole request, so a fresh
// connection would starve behind it on a saturated pool (certain with pool_max_conns=1), the
// trap ReplaceCampaign's own connection reuse exists to avoid.
//
//  1. The same version-guarded write is repeated on the claimed connection. That attempt is the
//     usability check: it succeeds (the first attempt rolled back; the record is now written),
//     or answers ErrPreconditionFailed — a guarded UPDATE waits on the row lock of a transaction
//     still resolving, so this is the first attempt having LANDED, accepted only when the row
//     read on the claimed connection at exactly expectedVersion+1 carries the intended record.
//  2. Any other failure means the claimed connection is unusable. The claim is then handed back
//     (ReleaseCampaignLock, which destroys a broken connection and frees its pool slot) and
//     exclusive ownership is TAKEN AGAIN the way every writer takes it (ClaimCampaignVersion,
//     a try-lock, so it never waits): at expectedVersion the first attempt rolled back and the
//     write is made on the new claim; at expectedVersion+1 it landed if that row carries the
//     record. *lockToken is replaced by the new claim (or zeroed if none could be taken — and then
//     every record write and settlement read refuses to run, errMetaAdSetClaimLost), so the
//     caller's deferred release, cooldown and later writes follow it.
//
// Anything else is errMetaAdSetRecordUnknown. The repeat is a database write, never the Meta
// mutation, so "send at most once" is untouched. A definite error (without the sentinel) is
// returned unchanged.
func (s *BriefService) writeMetaAdSetRecord(ctx context.Context, repo domain.CampaignRepository, row *model.Campaign, rec metaPauseRecord, expectedVersion int64, lockToken *domain.CampaignLockToken) (*model.Campaign, error) {
	updated, err := s.persistMetaAdSetRecord(ctx, repo, row, rec, expectedVersion, *lockToken)
	if err == nil || !errors.Is(err, domain.ErrWriteOutcomeUnknown) {
		return updated, err
	}
	slog.WarnContext(ctx, "meta ad set deliberate-pause record commit is ambiguous; reconciling on the claimed connection",
		"campaign_id", row.ID, "expected_version", expectedVersion, "error", err)
	rctx, cancel := persistCtxFor(ctx)
	defer cancel()
	again, rerr := s.persistMetaAdSetRecord(rctx, repo, row, rec, expectedVersion, *lockToken)
	switch {
	case rerr == nil:
		return again, nil
	case errors.Is(rerr, domain.ErrPreconditionFailed):
		return landedMetaAdSetRecord(rctx, repo, row, rec, expectedVersion+1, *lockToken)
	case errors.Is(rerr, domain.ErrNotFound):
		return nil, fmt.Errorf("%w: the campaign row is gone", errMetaAdSetRecordUnknown)
	}
	slog.WarnContext(ctx, "meta ad set record reconciliation: the claimed connection is unusable; re-taking the claim",
		"campaign_id", row.ID, "error", rerr)
	cctx, ccancel := persistCtxFor(ctx)
	defer ccancel()
	return s.reclaimAndWriteMetaAdSetRecord(cctx, repo, row, rec, expectedVersion, lockToken)
}

// landedMetaAdSetRecord reads the row at version on the claim's connection and accepts it only
// if it carries the intended record.
func landedMetaAdSetRecord(ctx context.Context, repo domain.CampaignRepository, row *model.Campaign, rec metaPauseRecord, version int64, lockToken domain.CampaignLockToken) (*model.Campaign, error) {
	cur, err := repo.VerifyClaimedVersion(ctx, row.ProjectID, row.BriefID, row.ID, version, lockToken)
	if err == nil && rec.holds(cur.Result) {
		return cur, nil
	}
	return nil, fmt.Errorf("%w: the row at version %d does not carry the intended record (read error: %v)", errMetaAdSetRecordUnknown, version, err)
}

// errMetaAdSetClaimLost: the claim was given up to reconcile an unusable connection and could
// not be re-taken (another writer took it in the gap, or the row moved past both versions). The
// record's outcome is unknown AND this request no longer holds the campaign exclusively, so
// nothing more may be written or sent: the request fails closed.
var errMetaAdSetClaimLost = errors.New("the campaign's write claim was lost while reconciling the ad set's pause record")

// reclaimAndWriteMetaAdSetRecord is step 2 of writeMetaAdSetRecord: release the unusable claim,
// take it again, and settle the record on the new claim. Nothing continues without a SUCCESSFUL
// re-claim — another writer may take the claim in the gap (a campaign resume could then act on a
// row without the record), so a failed re-claim is errMetaAdSetClaimLost, never "unknown, carry
// on".
//
// Once re-claimed, the answer is definite wherever it can be:
//   - re-claimed at expectedVersion: the first attempt did NOT land. The write is made on the
//     new claim; only ITS OWN ambiguous commit is "unknown" — any other failure is returned
//     unchanged, a definite "not recorded";
//   - re-claimed at expectedVersion+1: the first attempt landed if that row carries the record;
//     if it does not, another writer moved the row and the first attempt did not land (had it
//     landed, that writer would have moved it to +2) — a definite ErrPreconditionFailed.
func (s *BriefService) reclaimAndWriteMetaAdSetRecord(ctx context.Context, repo domain.CampaignRepository, row *model.Campaign, rec metaPauseRecord, expectedVersion int64, lockToken *domain.CampaignLockToken) (*model.Campaign, error) {
	_ = repo.ReleaseCampaignLock(ctx, *lockToken)
	*lockToken = domain.CampaignLockToken{}
	cur, tok, err := repo.ClaimCampaignVersion(ctx, row.ProjectID, row.BriefID, row.ID, expectedVersion)
	if err == nil {
		*lockToken = tok
		updated, werr := s.persistMetaAdSetRecord(ctx, repo, cur, rec, expectedVersion, tok)
		if werr != nil && errors.Is(werr, domain.ErrWriteOutcomeUnknown) {
			return nil, fmt.Errorf("%w: write on the re-taken claim: %v", errMetaAdSetRecordUnknown, werr)
		}
		return updated, werr
	}
	if errors.Is(err, domain.ErrPreconditionFailed) {
		cur, tok, err = repo.ClaimCampaignVersion(ctx, row.ProjectID, row.BriefID, row.ID, expectedVersion+1)
		if err == nil {
			*lockToken = tok
			if rec.holds(cur.Result) {
				return cur, nil
			}
			return nil, fmt.Errorf("the row moved to version %d without the record, so it was not recorded: %w", expectedVersion+1, domain.ErrPreconditionFailed)
		}
	}
	return nil, fmt.Errorf("%w: %v", errMetaAdSetClaimLost, err)
}

// locateMetaAdSetRow finds the row after a record write whose outcome is unknown: at base (it
// did not land) or base+1 (it did, or another write did), read on the claim's connection.
func locateMetaAdSetRow(ctx context.Context, repo domain.CampaignRepository, row *model.Campaign, base int64, lockToken domain.CampaignLockToken) (*model.Campaign, error) {
	if lockToken.CampaignID == "" {
		// Settlement acts only under this request's claim; without it another writer may own the
		// row, so nothing is read or written on its behalf.
		return nil, fmt.Errorf("%w: refusing to settle the record without holding the claim", errMetaAdSetClaimLost)
	}
	var lastErr error
	for _, v := range []int64{base, base + 1} {
		cur, err := repo.VerifyClaimedVersion(ctx, row.ProjectID, row.BriefID, row.ID, v, lockToken)
		if err == nil {
			return cur, nil
		}
		if !errors.Is(err, domain.ErrPreconditionFailed) {
			return nil, fmt.Errorf("%w: re-read failed: %v", errMetaAdSetRecordUnknown, err)
		}
		lastErr = err
	}
	return nil, fmt.Errorf("%w: the row is at neither version %d nor %d: %v", errMetaAdSetRecordUnknown, base, base+1, lastErr)
}

// settleMetaAdSetRecord makes the pause of adSetID be on record when an earlier write of it (from
// version base) could not be reconciled: a row that already shows it is accepted; otherwise it is
// written at the row's version (an ambiguous commit is reconciled as above).
func (s *BriefService) settleMetaAdSetRecord(ctx context.Context, repo domain.CampaignRepository, row *model.Campaign, rec metaPauseRecord, base int64, lockToken *domain.CampaignLockToken) (*model.Campaign, error) {
	pctx, cancel := persistCtxFor(ctx)
	defer cancel()
	cur, err := locateMetaAdSetRow(pctx, repo, row, base, *lockToken)
	if err != nil {
		return nil, err
	}
	if rec.holds(cur.Result) {
		return cur, nil
	}
	return s.writeMetaAdSetRecord(pctx, repo, cur, rec, cur.Version, lockToken)
}

// withdrawMetaAdSetRecord removes a pause record before a write that then definitely changed
// nothing. With fromRead (the record's write was never reconciled; version is the one before it)
// the row is located first: no record means nothing to withdraw. A nil error means the record is
// established to be absent.
func (s *BriefService) withdrawMetaAdSetRecord(ctx context.Context, repo domain.CampaignRepository, row *model.Campaign, version int64, lockToken *domain.CampaignLockToken, fromRead bool, set, clear metaPauseRecord) error {
	pctx, cancel := persistCtxFor(ctx)
	defer cancel()
	if fromRead {
		cur, err := locateMetaAdSetRow(pctx, repo, row, version, *lockToken)
		if err != nil {
			return err
		}
		if !set.holds(cur.Result) {
			return nil
		}
		row, version = cur, cur.Version
	}
	_, err := s.writeMetaAdSetRecord(pctx, repo, row, clear, version, lockToken)
	return err
}

// pauseRecordErr answers a failed record write made AFTER the platform's definite outcome. applied says
// whether the platform's status changed in this call; verb is "paused" or "resumed".
func pauseRecordErr(n metaLeverNoun, err error, applied bool, verb string) error {
	what := "the " + n.one + " is already " + verb + " on " + n.platform + " (nothing was sent)"
	if applied {
		what = "the " + n.one + " WAS " + verb + " on " + n.platform
	}
	advice := n.recordAdvice(verb)
	if errors.Is(err, domain.ErrPreconditionFailed) || errors.Is(err, domain.ErrNotFound) {
		return &briefs.ConflictError{Code: "409", Message: what + ", but this campaign was modified or deleted by another request meanwhile, so the change was not recorded: " + advice}
	}
	if errors.Is(err, errMetaAdSetClaimLost) {
		// Meta's outcome is CONFIRMED here (this runs only after APPLIED / ALREADY_IN_STATE); only
		// the record is in doubt. Not the pre-write claim-loss answer, which says the status is
		// unconfirmed and that nothing was sent.
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: what + ", but this request lost the campaign's write lock while recording that, so the deliberate-pause record could not be confirmed: " + advice}
	}
	if errors.Is(err, errMetaAdSetRecordUnknown) {
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: what + ", but whether that was recorded on the campaign could not be confirmed: " + advice}
	}
	return &briefs.ConnServiceUnavailableError{Code: "503", Message: what + ", but recording it on the campaign failed: " + advice}
}

// recordAdvice is what the caller does next when the deliberate-pause record could not be
// brought in line with Meta's confirmed outcome. It is operation-specific, because the same
// flag means opposite things:
//
//   - after a PAUSE the record should be SET: deliberately_paused is always a boolean in the read,
//     so a missing record reads FALSE — and a campaign resume would then re-activate the ad set,
//     so pause it again;
//   - after a RESUME the record should be CLEARED: false means the clear succeeded and nothing is
//     to be done; a flag STILL true is a stale hold over an ad set that is now ACTIVE, and while
//     it stands a campaign resume is refused with 409 — so resume the ad set again to clear it.
//
// Every variant ends by telling the caller to re-read the CAMPAIGN for a fresh ETag: the ad-set
// read returns none, and the row's version may have moved (a record write bumps it), so a retry
// with the old If-Match would be a 412.
//
// A lever with no list read (noListRead, Reddit's) is told to repeat the call instead: a repeated
// pause or resume is ALREADY_IN_STATE, sends nothing, and sets or clears the record.
func (n metaLeverNoun) recordAdvice(verb string) string {
	if n.noListRead {
		if verb == "resumed" {
			return "resume the " + n.one + " here again to clear the record — " + n.repeatAdvice() + "; it is ACTIVE on " + n.platform + ", and until the record is cleared a campaign resume is refused with 409"
		}
		return "pause the " + n.one + " here again to record it — " + n.repeatAdvice() + "; until it is recorded, a campaign resume would re-activate it"
	}
	if verb == "resumed" {
		return "re-read the " + n.many + " — if deliberately_paused is still true, resume the " + n.one + " here again to clear it; it is ACTIVE on " + n.platform + ", and until the record is cleared a campaign resume is refused with 409. Re-read the campaign for a fresh ETag before retrying"
	}
	return "re-read the " + n.many + " — if deliberately_paused is false, pause the " + n.one + " here again; until it is recorded, a campaign resume would re-activate it. Re-read the campaign for a fresh ETag before retrying"
}

// answerUnconfirmedPauseWrite answers a platform write whose outcome is unknown: the fixed 503, with
// the claim held for the cooldown. When the pause's record could not be confirmed before the
// write (recordUnknown), it is SETTLED first: an unconfirmed pause counts as paused, so the
// record must be on the row — otherwise a later campaign resume, finding none, would re-activate
// an entity the platform may well have paused. The settlement runs before the cooldown starts, so the
// cooldown holds whichever claim it leaves (it may have re-taken it). If the record cannot be
// confirmed either, the 503 says so.
func (s *BriefService) answerUnconfirmedPauseWrite(ctx context.Context, n metaLeverNoun, repo domain.CampaignRepository, row *model.Campaign, rec metaPauseRecord, base int64, lockToken *domain.CampaignLockToken, recordUnknown bool, releaseNow *bool, logFields []any) error {
	var settleErr error
	if recordUnknown {
		if _, settleErr = s.settleMetaAdSetRecord(ctx, repo, row, rec, base, lockToken); settleErr != nil {
			slog.ErrorContext(ctx, strings.ToLower(n.platform)+" "+n.one+" pause is UNCONFIRMED and its deliberate-pause record could not be settled; a campaign resume may re-activate it",
				append(logFields, "error", settleErr)...)
		}
	}
	*releaseNow = false
	repo.ReleaseCampaignLockAfterCooldown(*lockToken, unconfirmedLockCooldown)
	if settleErr != nil && n.noListRead {
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "the " + n.one + " status change is unconfirmed — it may or may not have been applied on " + n.platform + " — and whether its pause was recorded on the campaign could not be confirmed either: pause it here again before resuming the campaign — " + n.repeatAdvice()}
	}
	if settleErr != nil {
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "the " + n.one + " status change is unconfirmed — it may or may not have been applied on " + n.platform + " — and whether its pause was recorded on the campaign could not be confirmed either: read the " + n.many + " before retrying; if it is not shown as deliberately_paused, pause it here again before resuming the campaign"}
	}
	return n.errUnconfirmed()
}

// errClaimLost answers a request that lost the campaign's claim while reconciling the pause record:
// nothing further was sent to the platform by it, but the record may or may not be on the row.
func (n metaLeverNoun) errClaimLost() error {
	if n.noListRead {
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "the campaign's write lock was lost while recording the " + n.one + "'s pause, so nothing further was sent to " + n.platform + "; whether the pause is recorded on the campaign, and the " + n.one + "'s status, are unconfirmed — " + n.repeatAdvice()}
	}
	return &briefs.ConnServiceUnavailableError{Code: "503", Message: "the campaign's write lock was lost while recording the " + n.one + "'s pause, so nothing further was sent to " + n.platform + "; whether the pause is recorded on the campaign, and the " + n.one + "'s status, are unconfirmed — read the " + n.many + " before retrying (one shown deliberately_paused while it is active is cleared by resuming it here)"}
}

// errUnconfirmed is the fixed answer for a write whose outcome is unknown.
func (n metaLeverNoun) errUnconfirmed() error {
	if n.noListRead {
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "the " + n.one + " status change is unconfirmed — it may or may not have been applied on " + n.platform + "; " + n.repeatAdvice()}
	}
	return &briefs.ConnServiceUnavailableError{Code: "503", Message: "the " + n.one + " status change is unconfirmed — it may or may not have been applied on " + n.platform + "; read the " + n.many + " before retrying"}
}

// classifyMetaAdSetError maps an orchestrator failure onto this service's error set. verb is
// "read" or "toggle". Upstream text is logged (bounded), never returned: every client message is a
// fixed sentence.
//
// Two arms answer 404, as on every sibling per-campaign lever: a missing campaign ROW (decided
// before the orchestrator is called) and a project with no Meta connection at all — matched on
// domain.ErrConnectionAbsent, the sentinel only the connection lookup's absence carries, never on a
// bare ErrNotFound some other layer might wrap. Nothing Meta says (Graph 100/33 included) is ever
// a 404.
func (s *BriefService) classifyMetaAdSetError(ctx context.Context, verb, projectID, briefID, campaignID string, platform model.Provider, aerr error) error {
	opName := verb + "_meta_ad_sets"
	failed := "the campaign's ad sets could not be read from Meta"
	nothing := ""
	switch verb {
	case "toggle":
		failed = "the ad set's status could not be changed; nothing was changed on Meta"
		nothing = " — nothing was changed"
	case "read_ads":
		// list-meta-ads (decision D7 first step) shares this mapping; only its wording differs.
		opName = "read_meta_ads"
		failed = "the ad set's ads could not be read from Meta"
	case "preview_ad":
		// get-meta-ad-preview (#1132) shares this mapping, with the ad sentinels first.
		opName = opReadMetaAdPreview
		failed = "the ad's preview could not be read from Meta"
	case "preview_draft":
		// preview-meta-ad-draft (#1185) shares this mapping after its own cases (classifyMetaAdDraftPreviewError).
		opName = opPreviewMetaAdDraft
		failed = "Meta did not return a preview of the ad; no ad was created"
	case "toggle_ad":
		// toggle-meta-ad-status (#550, gap 14) shares this mapping, with its own ad sentinels first.
		opName = "toggle_meta_ad_status"
		failed = "the ad's status could not be changed; nothing was changed on Meta"
		nothing = " — nothing was changed"
	case "read_rules":
		// list-meta-rules (#1209) shares this mapping after its own cases (classifyMetaRuleError).
		opName = opReadMetaRules
		failed = "the campaign's automated rules could not be read from Meta"
	case "change_rule":
		opName = "change_meta_rule"
		failed = "the automated rule could not be changed; nothing was changed on Meta"
		nothing = " — nothing was changed"
	case "read_leads":
		// list-meta-leads (#1210) shares this mapping after its own cases (classifyMetaLeadsError).
		opName = opReadMetaLeads
		failed = "the campaign's leads could not be read from Meta; the Meta connection may lack the leads_retrieval permission"
	case "add_ad":
		// add-meta-ad (#1105) shares this mapping after its own sentinels (classifyMetaAdAddError).
		opName = opAddMetaAd
		failed = "the ad could not be added; nothing was created on Meta"
		nothing = " — nothing was added"
	}
	logFields := []any{"project_id", projectID, "brief_id", briefID, "campaign_id", campaignID, "platform", platform, "op", opName}
	if verb == "preview_ad" {
		switch {
		case errors.Is(aerr, domain.ErrMetaAdPreviewFormatInvalid):
			return errMetaAdPreviewFormat()
		case errors.Is(aerr, ErrCampaignNotProvisioned):
			return &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet, so it has no ad to preview"}
		}
	}
	if verb == "toggle_ad" || verb == "preview_ad" {
		switch {
		case errors.Is(aerr, domain.ErrMetaAdInvalid):
			return &briefs.BadRequestError{Code: "400", Message: "ad_id must be a Meta ad id: 1-32 digits without a leading zero"}
		case errors.Is(aerr, domain.ErrMetaAdNotInAdSet):
			slog.WarnContext(ctx, "meta ad refused: it is not this ad set's under this campaign and the connected ad account",
				append(logFields, "error", safeErrSummary(aerr))...)
			return &briefs.ConflictError{Code: "409", Message: "the ad does not belong to this ad set of this campaign under the connected ad account" + nothing}
		case errors.Is(aerr, domain.ErrMetaAdNotRecorded):
			return &briefs.ConflictError{Code: "409", Message: "only an ad of an ad set this service created for the campaign can be activated here — resuming the campaign never activates any other ad; activate it in Meta Ads Manager. Pausing any of the campaign's ads is allowed" + nothing}
		case errors.Is(aerr, domain.ErrMetaAdUnwritable):
			return &briefs.ConflictError{Code: "409", Message: "the ad is deleted or archived on Meta, so its status cannot be changed" + nothing}
		case errors.Is(aerr, ErrCampaignNotProvisioned):
			slog.WarnContext(ctx, "meta ad activation refused: the campaign records no ad set of its own",
				append(logFields, "error", safeErrSummary(aerr))...)
			return &briefs.ConflictError{Code: "409", Message: "this campaign's ads cannot be activated here: the campaign records no ad set of its own — it was ADOPTED (adoption does not verify targeting) or never fully provisioned; activate it in Meta Ads Manager. Pausing is always allowed" + nothing}
		case errors.Is(aerr, domain.ErrMetaAdSetsUnsupported):
			return &briefs.BadRequestError{Code: "400", Message: "ad operations are supported for Meta campaigns only"}
		}
	}
	switch {
	case errors.Is(aerr, domain.ErrMetaAdSetsUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: "ad-set operations are supported for Meta campaigns only"}
	case errors.Is(aerr, domain.ErrMetaAdSetInvalid):
		return &briefs.BadRequestError{Code: "400", Message: "ad_set_id must be a Meta ad set id: 1-32 digits without a leading zero"}
	case errors.Is(aerr, domain.ErrMetricsWindowUnsupported):
		if verb == "read_ads" {
			return &briefs.BadRequestError{Code: "400", Message: "this window is not supported for Meta ads"}
		}
		return &briefs.BadRequestError{Code: "400", Message: "this window is not supported for Meta ad sets"}
	case errors.Is(aerr, ErrCampaignNotProvisioned):
		if verb == "toggle" {
			slog.WarnContext(ctx, "meta ad set activation refused: the campaign records no ad set of its own",
				append(logFields, "error", safeErrSummary(aerr))...)
			return &briefs.ConflictError{Code: "409", Message: "this campaign's ad sets cannot be activated here: the campaign records no ad set of its own — it was ADOPTED (adoption does not verify targeting) or never fully provisioned; activate it in Meta Ads Manager. Pausing is always allowed" + nothing}
		}
		if verb == "read_ads" {
			return &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet, so it has no ads to read"}
		}
		return &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet, so it has no ad sets to read"}
	case errors.Is(aerr, domain.ErrMetaAdSetNotInCampaign):
		slog.WarnContext(ctx, "meta ad set refused: it is not this campaign's under the connected ad account",
			append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConflictError{Code: "409", Message: "the ad set does not belong to this campaign under the connected ad account" + nothing}
	case errors.Is(aerr, domain.ErrMetaAdSetNotRecorded):
		return &briefs.ConflictError{Code: "409", Message: "only an ad set this service created for the campaign can be activated here — this one's targeting was never verified by this service; activate it in Meta Ads Manager. Pausing any of the campaign's ad sets is allowed" + nothing}
	case errors.Is(aerr, domain.ErrStoredPlatformIDInvalid):
		slog.WarnContext(ctx, "meta ad sets blocked: the campaign row's stored platform id is not a valid Meta id",
			append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign's stored Meta id is not valid, so its ad sets cannot be addressed" + nothing}
	case errors.Is(aerr, domain.ErrMetaAdSetUnwritable):
		return &briefs.ConflictError{Code: "409", Message: "the ad set is deleted or archived on Meta, so its status cannot be changed" + nothing}
	case errors.Is(aerr, domain.ErrCampaignProvenanceUnknown):
		slog.WarnContext(ctx, "meta ad sets blocked: campaign does not record which ad account it was created under",
			append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign does not record which ad account it was created under, so its ad sets cannot be addressed safely — it must be re-dispatched first" + nothing}
	case errors.Is(aerr, domain.ErrCampaignUpstreamIdentityMismatch):
		slog.WarnContext(ctx, "meta ad sets blocked: Meta's record of the campaign no longer matches the recorded identity",
			append(logFields, "error", safeErrSummary(aerr))...)
		if verb == "read_ads" {
			return &briefs.ConflictError{Code: "409", Message: "Meta reports an ad of this ad set under a different ad account than the one this service recorded, so its ads cannot be read safely"}
		}
		return &briefs.ConflictError{Code: "409", Message: "Meta reports this campaign's ad sets under a different ad account than the one this service recorded, so they cannot be addressed safely — re-dispatch the campaign" + nothing}
	case errors.Is(aerr, ErrCampaignAccountMismatch):
		slog.WarnContext(ctx, "meta ad sets blocked: campaign belongs to a different ad account than the current connection",
			append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign belongs to a different ad account than this project's current connection — reconnect the original account first" + nothing}
	case errors.Is(aerr, domain.ErrSystemConnectionNotUsable):
		slog.ErrorContext(ctx, "the LF system connection is not usable; meta ad-set operations are failing for every project without its own connection",
			"project_id", projectID, "platform", platform, "reason", unusableConnectionReason(aerr))
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(aerr, domain.ErrSystemConnectionMissing):
		slog.ErrorContext(ctx, "the LF system connection is not installed; meta ad-set operations are failing while force-system mode is on",
			"project_id", projectID, "platform", platform)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(aerr, domain.ErrServiceDefect):
		slog.ErrorContext(ctx, "meta ad-set operation blocked by a defect in this service",
			"project_id", projectID, "platform", platform, "reason", unusableConnectionReason(aerr))
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(aerr, domain.ErrCredentialDecryptionFailed):
		slog.ErrorContext(ctx, "stored credentials failed authenticated decryption; meta ad-set operation cannot proceed",
			"project_id", credentialOwnerProject(aerr, projectID), "requested_by_project_id", projectID, "platform", platform)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(aerr, domain.ErrAccountNotSelected):
		slog.WarnContext(ctx, "meta ad sets blocked: no ad account selected on the project's connection",
			"project_id", projectID, "platform", platform, "reason", unusableConnectionReason(aerr))
		return &briefs.ConflictError{Code: "409", Message: "this project's Meta connection has no ad account selected — save an ad account id on the connection first" + nothing}
	case errors.Is(aerr, domain.ErrConnectionAbsent):
		slog.WarnContext(ctx, "meta ad sets blocked: no connection configured for this project and provider",
			"project_id", projectID, "platform", platform)
		return &briefs.NotFoundError{Code: "404", Message: "this project has no connection for the campaign's ad platform; connect Meta before reading or changing its ad sets"}
	case errors.Is(aerr, domain.ErrConnectionNotUsable):
		slog.WarnContext(ctx, "connection is not usable for meta ad sets",
			"project_id", projectID, "platform", platform, "reason", unusableConnectionReason(aerr))
		return &briefs.ConflictError{Code: "409", Message: "this project's Meta connection is not usable — check that it is active, that its stored credential is complete, and that an ad account is selected" + nothing}
	default:
		slog.WarnContext(ctx, "meta ad-set operation failed upstream", append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: failed}
	}
}

// metaAdSetIDShape is the 400 sentence of an edit's malformed ad_set_id (#1163).
const metaAdSetIDShape = "ad_set_id must be a Meta ad set id: 1-32 digits without a leading zero"
