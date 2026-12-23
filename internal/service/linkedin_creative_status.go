// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// LinkedInCreativeStatusToggler is an OPTIONAL dispatcher capability (cs#982, LinkedIn only): pause
// or resume ONE creative of a campaign. Its contract is RedditEntityStatusToggler's: every guard
// (provenance, the creative's campaign and account) runs BEFORE the write, the write is sent at most
// once, a nil error carries APPLIED or ALREADY_IN_STATE, an unknown outcome is an error implementing
// Unconfirmed() bool, and beforeWrite runs at most once, right before the write, never on
// ALREADY_IN_STATE.
type LinkedInCreativeStatusToggler interface {
	ToggleLinkedInCreativeStatus(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, creativeID, status string, beforeWrite MetaAdSetBeforeWrite) (*model.LinkedInCreativeStatusResult, error)
}

// SupportsLinkedInCreativeToggle reports whether platform's dispatcher implements
// LinkedInCreativeStatusToggler.
func (o *Orchestrator) SupportsLinkedInCreativeToggle(platform model.Provider) bool {
	d, ok := o.dispatchers[platform]
	if !ok {
		return false
	}
	_, ok = d.(LinkedInCreativeStatusToggler)
	return ok
}

// ToggleLinkedInCreativeStatus pauses or resumes one creative through the dispatcher's
// LinkedInCreativeStatusToggler, under the campaign toggle's total deadline.
func (o *Orchestrator) ToggleLinkedInCreativeStatus(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, creativeID, status string, beforeWrite MetaAdSetBeforeWrite) (*model.LinkedInCreativeStatusResult, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrLinkedInCreativeStatusUnsupported, platform)
	}
	toggler, ok := d.(LinkedInCreativeStatusToggler)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrLinkedInCreativeStatusUnsupported, platform)
	}
	if campaign == nil || campaign.PlatformCampaignID == "" {
		return nil, ErrCampaignNotProvisioned
	}
	callCtx, cancel := context.WithTimeout(ctx, toggleCallTimeout)
	defer cancel()
	start := time.Now()
	res, terr := toggler.ToggleLinkedInCreativeStatus(callCtx, projectID, platform, campaign, creativeID, status, beforeWrite)
	o.recordUpstream(ctx, platform, opToggleLinkedInCreativeStatus, start, terr)
	if terr != nil {
		return nil, terr
	}
	if res == nil {
		return nil, fmt.Errorf("%s creative toggler returned a nil result with no error", platform)
	}
	return res, nil
}

// linkedInCreativeStatusEnabled reports whether this deployment opted in to the LinkedIn
// per-creative lever (cs#982). Read per call; only the exact value "true" enables it.
func linkedInCreativeStatusEnabled() bool {
	return os.Getenv(constants.EnvLinkedInAdsCreativeStatusEnabled) == "true"
}

// linkedInCreativePauseRecord adds creativeID to the deliberate-pause record (paused) or removes it.
func linkedInCreativePauseRecord(creativeID string, paused bool) metaPauseRecord {
	return metaPauseRecord{
		apply: func(r json.RawMessage) (json.RawMessage, error) {
			return model.WithLinkedInUserPausedCreative(r, creativeID, paused)
		},
		holds: func(r json.RawMessage) bool { return model.LinkedInCreativeHeldPaused(r, creativeID) == paused },
		actor: "toggle linkedin creative status",
	}
}

// ToggleLinkedinCreativeStatus pauses or resumes ONE creative of a LinkedIn campaign (cs#982): the
// LinkedIn per-entity lever's If-Match, claim, cooldown and record contract, and the same record
// machinery (writeMetaAdSetRecord and its helpers, driven by linkedInCreativePauseRecord). Every
// creative the lever accepts is one the campaign cascade addresses, so every pause is recorded. The
// record is
//   - SET (the id added) before the pause is sent, or after ALREADY_IN_STATE;
//   - WITHDRAWN only when that write definitely changed nothing;
//   - CLEARED (the id removed) only by a CONFIRMED resume here.
func (s *BriefService) ToggleLinkedinCreativeStatus(ctx context.Context, p *briefs.ToggleLinkedinCreativeStatusPayload) (*briefs.LinkedinCreativeStatusChange, error) {
	noun := linkedInCreativeLeverNoun
	projectID, briefID, campaignID, entityID, status := p.ProjectID, p.BriefID, p.CampaignID, p.CreativeID, p.Status
	ifMatch := p.IfMatch
	if !linkedInCreativeStatusEnabled() {
		return nil, &briefs.BadRequestError{Code: "400", Message: fmt.Sprintf("per-%s status changes are disabled on this deployment (%s is not \"true\"); pause the campaign instead, or ask an operator to enable it", noun.one, constants.EnvLinkedInAdsCreativeStatusEnabled)}
	}
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	version, err := parseBriefIfMatch(ifMatch)
	if err != nil {
		return nil, err
	}
	if status != model.MetaAdSetStatusActive && status != model.MetaAdSetStatusPaused {
		return nil, &briefs.BadRequestError{Code: "400", Message: "status must be 'ACTIVE' or 'PAUSED'"}
	}
	existing, gerr := campaignRepo.GetCampaign(ctx, projectID, briefID, campaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	if existing.Version != version {
		return nil, &briefs.PreconditionFailedError{Code: "412", Message: "the supplied ETag does not match the current version"}
	}
	if !orch.SupportsLinkedInCreativeToggle(existing.Platform) {
		return nil, &briefs.BadRequestError{Code: "400", Message: noun.one + " status changes are supported for LinkedIn campaigns only"}
	}
	pauseDegraded := existing.Status == model.CampaignStatusCreatedDegraded && status == model.MetaAdSetStatusPaused
	if !model.CampaignStatusToggleable(existing.Status) && !pauseDegraded {
		msg := "campaign is not in a toggleable state (it is still provisioning or needs reconciliation); resolve its status before changing its " + noun.many
		if existing.Status == model.CampaignStatusCreatedDegraded {
			msg = "campaign still needs reconciliation, so its " + noun.many + " cannot be activated; they can be PAUSED to stop any spend"
		}
		return nil, &briefs.ConflictError{Code: "409", Message: msg}
	}
	if strings.TrimSpace(existing.PlatformCampaignID) == "" {
		return nil, &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet, so it has no " + noun.many + " to change"}
	}

	onRecord := model.LinkedInCreativeHeldPaused(existing.Result, entityID)
	setRecord := status == model.MetaAdSetStatusPaused && !onRecord
	clearRecord := status == model.MetaAdSetStatusActive && onRecord
	setRec, clearRec := linkedInCreativePauseRecord(entityID, true), linkedInCreativePauseRecord(entityID, false)

	_, lockToken, cerr := campaignRepo.ClaimCampaignVersion(ctx, projectID, briefID, campaignID, version)
	if cerr != nil {
		return nil, mapBriefErr(cerr)
	}
	releaseNow := true
	defer func() {
		if releaseNow {
			_ = campaignRepo.ReleaseCampaignLock(ctx, lockToken)
		}
	}()

	row, curVersion := existing, version
	var intentErr error
	intentRecorded, recordUnknown := false, false
	var beforeWrite MetaAdSetBeforeWrite
	if setRecord {
		beforeWrite = func(hctx context.Context) error {
			updated, perr := s.writeMetaAdSetRecord(hctx, campaignRepo, row, setRec, curVersion, &lockToken)
			switch {
			case perr == nil:
				row, curVersion, intentRecorded = updated, updated.Version, true
				return nil
			case errors.Is(perr, errMetaAdSetClaimLost):
				intentErr = perr
				return perr
			case errors.Is(perr, errMetaAdSetRecordUnknown):
				// As on the Meta levers: the record may have landed, so the pause is sent anyway
				// (pausing never spends) and the record is settled after LinkedIn answers.
				slog.WarnContext(ctx, "linkedin pause record write is unconfirmed; sending the pause anyway (fail-safe)",
					"project_id", projectID, "campaign_id", campaignID, "creative_id", entityID, "error", perr)
				recordUnknown = true
				return nil
			default:
				intentErr = perr
				return perr
			}
		}
	}
	logFields := []any{"project_id", projectID, "brief_id", briefID, "campaign_id", campaignID,
		"creative_id", entityID, "requested_status", status}

	res, terr := orch.ToggleLinkedInCreativeStatus(ctx, projectID, existing.Platform, existing, entityID, status, beforeWrite)
	if terr != nil {
		var unconfirmed interface{ Unconfirmed() bool }
		if errors.As(terr, &unconfirmed) && unconfirmed.Unconfirmed() {
			slog.WarnContext(ctx, "linkedin entity status change is UNCONFIRMED (the platform may or may not reflect it)",
				append(logFields, "pause_on_record", intentRecorded || onRecord, "error", safeErrSummary(terr))...)
			return nil, s.answerUnconfirmedPauseWrite(ctx, noun, campaignRepo, row, setRec, curVersion, &lockToken, recordUnknown, &releaseNow, logFields)
		}
		if errors.Is(intentErr, errMetaAdSetClaimLost) {
			slog.ErrorContext(ctx, "linkedin pause not sent: its record could not be reconciled and the campaign's claim was lost",
				append(logFields, "error", intentErr)...)
			return nil, noun.errClaimLost()
		}
		if intentErr != nil {
			slog.ErrorContext(ctx, "linkedin pause not sent: recording the deliberate pause on the campaign row failed",
				append(logFields, "error", intentErr)...)
			if errors.Is(intentErr, domain.ErrPreconditionFailed) || errors.Is(intentErr, domain.ErrNotFound) {
				return nil, &briefs.ConflictError{Code: "409", Message: "this campaign was modified or deleted by another request, so the " + noun.one + "'s pause was not sent — nothing was changed on LinkedIn; read the campaign for a fresh ETag before retrying"}
			}
			return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "the " + noun.one + "'s pause could not be recorded on the campaign, so it was not sent — nothing was changed on LinkedIn"}
		}
		if intentRecorded || recordUnknown {
			if werr := s.withdrawMetaAdSetRecord(ctx, campaignRepo, row, curVersion, &lockToken, recordUnknown, setRec, clearRec); werr != nil {
				slog.ErrorContext(ctx, "linkedin pause was not applied, and withdrawing its deliberate-pause record failed; the campaign may report it deliberately paused while it is active",
					append(logFields, "error", werr, "platform_error", safeErrSummary(terr))...)
				return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "the " + noun.one + "'s pause was not applied on LinkedIn, but the pause recorded on the campaign could not be withdrawn: it may be held as deliberately paused while it is active — resume it here to clear the record"}
			}
		}
		return nil, s.classifyLinkedInCreativeError(ctx, noun, projectID, briefID, campaignID, existing.Platform, terr)
	}
	switch res.Outcome {
	case model.MetaAdSetApplied, model.MetaAdSetAlreadyInState:
	default:
		slog.ErrorContext(ctx, "linkedin entity toggle returned an unrecognised outcome; reporting it as UNCONFIRMED", logFields...)
		return nil, s.answerUnconfirmedPauseWrite(ctx, noun, campaignRepo, row, setRec, curVersion, &lockToken, recordUnknown, &releaseNow, logFields)
	}
	applied := res.Outcome == model.MetaAdSetApplied
	switch {
	case recordUnknown:
		updated, perr := s.settleMetaAdSetRecord(ctx, campaignRepo, row, setRec, curVersion, &lockToken)
		if perr != nil {
			slog.ErrorContext(ctx, "linkedin entity is paused on the platform but its deliberate-pause record could not be settled",
				append(logFields, "outcome", res.Outcome, "error", perr)...)
			return nil, pauseRecordErr(noun, perr, applied, "paused")
		}
		row, curVersion = updated, updated.Version
	case setRecord && !intentRecorded:
		pctx, cancel := persistCtxFor(ctx)
		updated, perr := s.writeMetaAdSetRecord(pctx, campaignRepo, row, setRec, curVersion, &lockToken)
		cancel()
		if perr != nil {
			slog.ErrorContext(ctx, "linkedin entity is paused on the platform but recording the deliberate pause failed",
				append(logFields, "outcome", res.Outcome, "error", perr)...)
			return nil, pauseRecordErr(noun, perr, applied, "paused")
		}
		row, curVersion = updated, updated.Version
	case clearRecord:
		pctx, cancel := persistCtxFor(ctx)
		updated, perr := s.writeMetaAdSetRecord(pctx, campaignRepo, row, clearRec, curVersion, &lockToken)
		cancel()
		if perr != nil {
			slog.ErrorContext(ctx, "linkedin entity is active on the platform but clearing its deliberate-pause record failed",
				append(logFields, "outcome", res.Outcome, "error", perr)...)
			return nil, pauseRecordErr(noun, perr, applied, "resumed")
		}
		row, curVersion = updated, updated.Version
	case applied:
		if _, verr := campaignRepo.VerifyClaimedVersion(ctx, projectID, briefID, campaignID, curVersion, lockToken); verr != nil {
			slog.ErrorContext(ctx, "linkedin entity status changed on the platform but the campaign row could not be verified at the claimed version",
				append(logFields, "error", verr)...)
			if errors.Is(verr, domain.ErrPreconditionFailed) || errors.Is(verr, domain.ErrNotFound) {
				return nil, &briefs.ConflictError{Code: "409", Message: "the " + noun.one + "'s status was changed on LinkedIn, but this campaign was modified or deleted by another request meanwhile; " + noun.repeatAdvice()}
			}
			return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "the " + noun.one + "'s status was changed on LinkedIn, but verifying the campaign row failed; " + noun.repeatAdvice()}
		}
	}
	return &briefs.LinkedinCreativeStatusChange{
		CampaignID:         campaignID,
		CreativeID:         entityID,
		RequestedStatus:    status,
		Outcome:            res.Outcome,
		PreviousStatus:     optionalString(res.PreviousStatus),
		DeliberatelyPaused: model.LinkedInCreativeHeldPaused(row.Result, entityID),
		Etag:               optStr(briefETag(curVersion)),
	}, nil
}

// classifyLinkedInCreativeError maps an orchestrator failure of a LinkedIn per-entity toggle onto this
// service's error set, as classifyMetaAdSetError does for Meta. Upstream text is logged (bounded),
// never returned: every client message is a fixed sentence.
func (s *BriefService) classifyLinkedInCreativeError(ctx context.Context, n metaLeverNoun, projectID, briefID, campaignID string, platform model.Provider, aerr error) error {
	failed := "the " + n.one + "'s status could not be changed; nothing was changed on LinkedIn"
	const nothing = " — nothing was changed"
	op := n.op
	if op == "" {
		op = opToggleLinkedInCreativeStatus
	}
	logFields := []any{"project_id", projectID, "brief_id", briefID, "campaign_id", campaignID, "platform", platform, "op", op}
	switch {
	case errors.Is(aerr, domain.ErrLinkedInCreativeStatusUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: n.one + " status changes are supported for LinkedIn campaigns only"}
	case errors.Is(aerr, domain.ErrLinkedInCreativeInvalid):
		return &briefs.BadRequestError{Code: "400", Message: "the " + n.one + " id must be a LinkedIn creative id: digits, no leading zero"}
	case errors.Is(aerr, domain.ErrLinkedInCreativeAdopted):
		return &briefs.ConflictError{Code: "409", Message: "this campaign was adopted, so its " + n.many + " are paused or resumed in LinkedIn Campaign Manager" + nothing}
	case errors.Is(aerr, domain.ErrLinkedInCreativeNotInCampaign):
		slog.WarnContext(ctx, "linkedin creative refused: LinkedIn does not report it under this campaign", append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConflictError{Code: "409", Message: "LinkedIn does not report the " + n.one + " under this campaign" + nothing}
	case errors.Is(aerr, domain.ErrLinkedInCreativeUnwritable):
		return &briefs.ConflictError{Code: "409", Message: "the " + n.one + " is archived, cancelled or removed on LinkedIn, so its status cannot be changed" + nothing}
	case errors.Is(aerr, domain.ErrLinkedInCreativeInReview):
		return &briefs.ConflictError{Code: "409", Message: "LinkedIn is still reviewing this ad, and an ad in review cannot be paused" + nothing + "; wait for the review to finish and try again, or pause the whole campaign"}
	case errors.Is(aerr, domain.ErrStoredPlatformIDInvalid):
		slog.WarnContext(ctx, "linkedin creative toggle blocked: the campaign row's stored platform id is not a valid LinkedIn id", append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign's stored LinkedIn id is not valid, so its " + n.many + " cannot be addressed" + nothing}
	case errors.Is(aerr, ErrCampaignNotProvisioned):
		return &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet, so it has no " + n.many + " to change"}
	case errors.Is(aerr, ErrCampaignAccountMismatch):
		slog.WarnContext(ctx, "linkedin creative toggle blocked: the campaign or entity belongs to a different ad account than the current connection", append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign belongs to a different ad account than this project's current connection — reconnect the original account first" + nothing}
	case errors.Is(aerr, domain.ErrSystemConnectionNotUsable):
		slog.ErrorContext(ctx, "the LF system connection is not usable; linkedin creative toggles are failing for every project without its own connection",
			"project_id", projectID, "platform", platform, "reason", unusableConnectionReason(aerr))
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(aerr, domain.ErrSystemConnectionMissing):
		slog.ErrorContext(ctx, "the LF system connection is not installed; linkedin creative toggles are failing while force-system mode is on",
			"project_id", projectID, "platform", platform)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(aerr, domain.ErrServiceDefect):
		slog.ErrorContext(ctx, "linkedin creative toggle blocked by a defect in this service",
			"project_id", projectID, "platform", platform, "reason", unusableConnectionReason(aerr))
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(aerr, domain.ErrCredentialDecryptionFailed):
		slog.ErrorContext(ctx, "stored credentials failed authenticated decryption; linkedin creative toggle cannot proceed",
			"project_id", credentialOwnerProject(aerr, projectID), "requested_by_project_id", projectID, "platform", platform)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(aerr, domain.ErrAccountNotSelected):
		return &briefs.ConflictError{Code: "409", Message: "this project's LinkedIn connection has no ad account selected — save an ad account id on the connection first" + nothing}
	case errors.Is(aerr, domain.ErrConnectionAbsent):
		return &briefs.NotFoundError{Code: "404", Message: "this project has no connection for the campaign's ad platform; connect LinkedIn before changing its " + n.many}
	case errors.Is(aerr, domain.ErrConnectionNotUsable):
		slog.WarnContext(ctx, "connection is not usable for a linkedin creative toggle",
			"project_id", projectID, "platform", platform, "reason", unusableConnectionReason(aerr))
		return &briefs.ConflictError{Code: "409", Message: "this project's LinkedIn connection is not usable — check that it is active, that its stored credential is complete, and that an ad account is selected" + nothing}
	default:
		slog.WarnContext(ctx, "linkedin creative toggle failed upstream", append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: failed}
	}
}
