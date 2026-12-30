// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// pauseLever is one call of a per-entity pause lever (#907): the Meta ad set and ad levers and the Reddit
// ad group and ad lever. runPauseLever holds the contract they share; this holds what differs.
type pauseLever struct {
	noun                           metaLeverNoun
	projectID, briefID, campaignID string
	status                         string // ACTIVE or PAUSED, validated by the caller
	entity                         []any  // log fields naming the entity
	existing                       *model.Campaign
	version                        int64 // existing's, already matched against If-Match
	tracked                        bool  // the entity is one whose pause the row records
	held                           bool  // its pause is on record now
	setRec, clearRec               metaPauseRecord
	toggle                         func(MetaAdSetBeforeWrite) (outcome string, err error)
	classify                       func(error) error // answers a definite failure that changed nothing
}

// loadPauseLeverCampaign loads the campaign of a per-entity pause lever and applies the checks that come
// before its claim: If-Match (412), the platform (400, unsupported) and the campaign toggle's state rule
// (409). A campaign still provisioning or needing reconciliation must not have delivery switched ON
// beneath it; pausing one that definitely exists upstream (created_degraded) stays allowed.
func loadPauseLeverCampaign(ctx context.Context, repo domain.CampaignRepository, n metaLeverNoun, projectID, briefID, campaignID string, version int64, status string, supports func(model.Provider) bool, unsupported string) (*model.Campaign, error) {
	existing, err := repo.GetCampaign(ctx, projectID, briefID, campaignID)
	if err != nil {
		return nil, mapBriefErr(err)
	}
	if existing.Version != version {
		return nil, &briefs.PreconditionFailedError{Code: "412", Message: "the supplied ETag does not match the current version"}
	}
	if !supports(existing.Platform) {
		return nil, &briefs.BadRequestError{Code: "400", Message: unsupported}
	}
	pauseDegraded := existing.Status == model.CampaignStatusCreatedDegraded && status == model.MetaAdSetStatusPaused
	if !model.CampaignStatusToggleable(existing.Status) && !pauseDegraded {
		msg := "campaign is not in a toggleable state (it is still provisioning or needs reconciliation); resolve its status before changing its " + n.many
		if existing.Status == model.CampaignStatusCreatedDegraded {
			msg = "campaign still needs reconciliation, so its " + n.many + " cannot be activated; they can be PAUSED to stop any spend"
		}
		return nil, &briefs.ConflictError{Code: "409", Message: msg}
	}
	if strings.TrimSpace(existing.PlatformCampaignID) == "" {
		return nil, &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet, so it has no " + n.many + " to change"}
	}
	return existing, nil
}

// runPauseLever claims the campaign, sends the lever's single write and keeps the deliberate-pause record
// in line with its outcome. It returns the row as last written, whose version is the caller's new ETag, and
// the outcome (APPLIED or ALREADY_IN_STATE).
//
// The concurrency contract is ToggleCampaignStatus's: the campaign's write lock is claimed at the read
// version before the platform is contacted, and an UNCONFIRMED outcome holds that lock for
// unconfirmedLockCooldown. The entity's STATUS is not a column of the campaign row; what the row does carry
// is the deliberate-pause record (LFXV2-2665, product decision 2026-10-13): a pause made here must survive
// a campaign pause/resume, so it is kept in the row's Result blob, which the campaign toggle reads. When the
// record changes, the row is written (version bumped, co-indexed); otherwise nothing is persisted, and
// VerifyClaimedVersion proves that no other writer changed the row meanwhile. The record is
//   - SET before the write is sent (the beforeWrite hook), or after ALREADY_IN_STATE, so a pause whose
//     outcome is UNCONFIRMED is ON RECORD: unknown is treated as paused, and a later campaign ACTIVATE
//     never silently re-activates an entity a user may have paused;
//   - WITHDRAWN only when that write definitely changed nothing;
//   - CLEARED only by a CONFIRMED resume here (APPLIED or ALREADY_IN_STATE). An UNCONFIRMED resume leaves
//     it set — the fail-safe direction: the entity may stay paused, never spend unasked.
//
// An untracked entity (one the campaign ACTIVATE cascade does not touch) records nothing.
//
// Every record write goes through writeMetaAdSetRecord, which RECONCILES a commit whose outcome is unknown
// (domain.ErrWriteOutcomeUnknown) instead of reading it as "not written". The one state this must never
// produce is a pause on record over an entity that was never paused, so once a pause record MAY have
// landed, the pause is always sent.
func (s *BriefService) runPauseLever(ctx context.Context, repo domain.CampaignRepository, l pauseLever) (*model.Campaign, string, error) {
	n := l.noun
	logName := strings.ToLower(n.platform) + " " + n.one
	setRecord := l.tracked && l.status == model.MetaAdSetStatusPaused && !l.held
	clearRecord := l.tracked && l.status == model.MetaAdSetStatusActive && l.held
	logFields := append([]any{"project_id", l.projectID, "brief_id", l.briefID, "campaign_id", l.campaignID, "requested_status", l.status}, l.entity...)
	with := func(more ...any) []any { return append(logFields[:len(logFields):len(logFields)], more...) }

	_, lockToken, err := repo.ClaimCampaignVersion(ctx, l.projectID, l.briefID, l.campaignID, l.version)
	if err != nil {
		return nil, "", mapBriefErr(err)
	}
	releaseNow := true
	defer func() {
		if releaseNow {
			_ = repo.ReleaseCampaignLock(ctx, lockToken)
		}
	}()

	// row/version track the row as this call last wrote it (the claim does not bump it).
	row, version := l.existing, l.version
	var intentErr error
	// intentRecorded: the pause is on record at version. recordUnknown: the pause record's write could not
	// be reconciled, so it may or may not be on record (version unknown).
	intentRecorded, recordUnknown := false, false
	var beforeWrite MetaAdSetBeforeWrite
	if setRecord {
		beforeWrite = func(hctx context.Context) error {
			updated, perr := s.writeMetaAdSetRecord(hctx, repo, row, l.setRec, version, &lockToken)
			switch {
			case perr == nil:
				row, version, intentRecorded = updated, updated.Version, true
				return nil
			case errors.Is(perr, errMetaAdSetRecordUnknown) && !errors.Is(perr, errMetaAdSetClaimLost):
				// The record may have landed. Suppressing the pause now could leave it on record over a
				// live entity, so the pause is SENT — pausing never spends — and the record is settled
				// after the platform answers.
				slog.WarnContext(ctx, logName+" pause record write is unconfirmed; sending the pause anyway (fail-safe)", with("error", perr)...)
				recordUnknown = true
				return nil
			default:
				// A definite rollback (nothing is on record), or an unknown outcome with the claim gone:
				// nothing is sent.
				intentErr = perr
				return perr
			}
		}
	}

	outcome, terr := l.toggle(beforeWrite)
	if terr != nil {
		var unconfirmed interface{ Unconfirmed() bool }
		if errors.As(terr, &unconfirmed) && unconfirmed.Unconfirmed() {
			// The single write was SENT and its outcome is unknown. Answered exactly as every other money
			// lever answers it (toggle-campaign-status, budget, keyword actions): a 503 that says so —
			// never success, never "nothing changed" — with the lock held for the cooldown so a second
			// caller cannot pile another write onto it.
			slog.WarnContext(ctx, logName+" status change is UNCONFIRMED (the platform may or may not reflect it)",
				with("pause_on_record", l.tracked && (intentRecorded || l.held), "error", safeErrSummary(terr))...)
			return nil, "", s.answerUnconfirmedPauseWrite(ctx, n, repo, row, l.setRec, version, &lockToken, recordUnknown, &releaseNow, logFields)
		}
		if errors.Is(intentErr, errMetaAdSetClaimLost) {
			slog.ErrorContext(ctx, logName+" pause not sent: its record could not be reconciled and the campaign's claim was lost", with("error", intentErr)...)
			return nil, "", n.errClaimLost()
		}
		if intentErr != nil {
			// Recording the pause failed, so the write was never sent.
			slog.ErrorContext(ctx, logName+" pause not sent: recording the deliberate pause on the campaign row failed", with("error", intentErr)...)
			if errors.Is(intentErr, domain.ErrPreconditionFailed) || errors.Is(intentErr, domain.ErrNotFound) {
				return nil, "", &briefs.ConflictError{Code: "409", Message: "this campaign was modified or deleted by another request, so the " + n.one + "'s pause was not sent — nothing was changed on " + n.platform + "; " + n.rereadCampaign()}
			}
			return nil, "", &briefs.ConnServiceUnavailableError{Code: "503", Message: "the " + n.one + "'s pause could not be recorded on the campaign, so it was not sent — nothing was changed on " + n.platform}
		}
		if intentRecorded || recordUnknown {
			// The write definitely changed nothing, so the pause it recorded (or may have recorded) is
			// withdrawn. If that cannot be established, the record may now claim a pause over an entity
			// that is still active, and the answer says so instead of "nothing was changed".
			if werr := s.withdrawMetaAdSetRecord(ctx, repo, row, version, &lockToken, recordUnknown, l.setRec, l.clearRec); werr != nil {
				slog.ErrorContext(ctx, logName+" pause was not applied, and withdrawing its deliberate-pause record failed; the campaign may report it deliberately paused while it is active",
					with("error", werr, "platform_error", safeErrSummary(terr))...)
				return nil, "", &briefs.ConnServiceUnavailableError{Code: "503", Message: "the " + n.one + "'s pause was not applied on " + n.platform + ", but the pause recorded on the campaign could not be withdrawn: it may be " + n.reportedVerb() + " as deliberately paused while it is active — resume it here to clear the record"}
			}
		}
		return nil, "", l.classify(terr)
	}
	switch outcome {
	case model.MetaAdSetApplied, model.MetaAdSetAlreadyInState:
	default:
		// An outcome the adapter did not name is not evidence of success.
		slog.ErrorContext(ctx, logName+" toggle returned an unrecognised outcome; reporting it as UNCONFIRMED", logFields...)
		return nil, "", s.answerUnconfirmedPauseWrite(ctx, n, repo, row, l.setRec, version, &lockToken, recordUnknown, &releaseNow, logFields)
	}

	applied := outcome == model.MetaAdSetApplied
	switch {
	case recordUnknown:
		// The pause reached the platform (or was already there) but whether the record landed is unknown:
		// settle it from a fresh read — the entity is paused, so either answer is safe.
		updated, perr := s.settleMetaAdSetRecord(ctx, repo, row, l.setRec, version, &lockToken)
		if perr != nil {
			slog.ErrorContext(ctx, logName+" is paused on the platform but its deliberate-pause record could not be settled", with("outcome", outcome, "error", perr)...)
			return nil, "", pauseRecordErr(n, perr, applied, "paused")
		}
		row = updated
	case setRecord && !intentRecorded, clearRecord:
		// Either ALREADY_IN_STATE for a pause: nothing was sent, and it is recorded now. (APPLIED without
		// the hook having run would be an adapter defect; recording is still the safe answer.) Or a
		// CONFIRMED resume, which clears the record. ReplaceCampaign's compare-and-swap at the claimed
		// version is itself the proof that no other writer changed the row meanwhile.
		rec, verb := l.setRec, "paused"
		if clearRecord {
			rec, verb = l.clearRec, "resumed"
		}
		pctx, cancel := persistCtxFor(ctx)
		updated, perr := s.writeMetaAdSetRecord(pctx, repo, row, rec, version, &lockToken)
		cancel()
		if perr != nil {
			slog.ErrorContext(ctx, logName+" was "+verb+" on the platform but bringing its deliberate-pause record in line failed", with("outcome", outcome, "error", perr)...)
			return nil, "", pauseRecordErr(n, perr, applied, verb)
		}
		row = updated
	case applied:
		// The platform changed and the row was not written after it; prove the row did not change under
		// the claim before handing the caller an ETag, exactly as the degraded-pause path does.
		if _, verr := repo.VerifyClaimedVersion(ctx, l.projectID, l.briefID, l.campaignID, version, lockToken); verr != nil {
			slog.ErrorContext(ctx, logName+" status changed on the platform but the campaign row could not be verified at the claimed version", with("error", verr)...)
			if errors.Is(verr, domain.ErrPreconditionFailed) || errors.Is(verr, domain.ErrNotFound) {
				return nil, "", &briefs.ConflictError{Code: "409", Message: "the " + n.one + "'s status was changed on " + n.platform + ", but this campaign was modified or deleted by another request meanwhile; " + n.checkAdvice()}
			}
			return nil, "", &briefs.ConnServiceUnavailableError{Code: "503", Message: "the " + n.one + "'s status was changed on " + n.platform + ", but verifying the campaign row failed; " + n.checkAdvice()}
		}
	}
	return row, outcome, nil
}

// rereadCampaign is the advice after a pause that was not sent because the campaign changed.
func (n metaLeverNoun) rereadCampaign() string {
	if n.noListRead {
		return "read the campaign for a fresh ETag before retrying"
	}
	return "read the campaign before retrying"
}

// reportedVerb is how a stale record shows: in the lever's list read, or only as a hold on the campaign.
func (n metaLeverNoun) reportedVerb() string {
	if n.noListRead {
		return "held"
	}
	return "shown"
}

// checkAdvice is how the caller finds the entity's state after a change this service could not verify.
func (n metaLeverNoun) checkAdvice() string {
	if n.noListRead {
		return n.repeatAdvice()
	}
	return "read the " + n.many + " before retrying"
}
