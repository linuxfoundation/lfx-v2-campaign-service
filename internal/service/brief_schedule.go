// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"log/slog"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/indexer"
)

// UpdateCampaignSchedule changes a campaign's END DATE ON THE AD PLATFORM, then persists the row's
// end_date and config snapshot as the adapter recorded them (#873, LinkedIn brief row L20; #903,
// Reddit; #925, Google Ads, which may also move a not-yet-started start; #979, Meta). It is
// UpdateCampaignTargeting's twin — the same validation-before-load order, If-Match handling, claim,
// platform-first-then-persist split and error mapping — with the schedule sentinels. Like the
// budget and bid levers it needs no role beyond the route's campaign_manager rule: it names no
// resource of the ad account. Read UpdateCampaignBudget for the reasoning behind each step.
func (s *BriefService) UpdateCampaignSchedule(ctx context.Context, p *briefs.UpdateCampaignSchedulePayload) (*briefs.Campaign, error) {
	ctx, xs := s.withIndexSync(ctx, p != nil && p.XSync, "update-campaign-schedule")
	res, err := s.updateCampaignSchedule(ctx, p)
	return xs.finishCampaign(ctx, res, err)
}

func (s *BriefService) updateCampaignSchedule(ctx context.Context, p *briefs.UpdateCampaignSchedulePayload) (*briefs.Campaign, error) {
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	version, err := parseBriefIfMatch(p.IfMatch)
	if err != nil {
		return nil, err
	}
	if p.EndDate == "" {
		return nil, &briefs.BadRequestError{Code: "400", Message: "end_date is required"}
	}
	startDate := ""
	if p.StartDate != nil {
		startDate = *p.StartDate
	}

	existing, gerr := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	if existing.Version != version {
		return nil, &briefs.PreconditionFailedError{Code: "412", Message: "the supplied ETag does not match the current version"}
	}
	if !model.CampaignStatusToggleable(existing.Status) && existing.Status != model.CampaignStatusCreatedDegraded {
		return nil, &briefs.ConflictError{Code: "409", Message: "campaign is not in a state where its end date can be changed (it is still provisioning or needs reconciliation); resolve its status first"}
	}
	if existing.Platform.Kind() == model.ChannelEmail {
		return nil, &briefs.BadRequestError{Code: "400", Message: "end date changes do not apply to the email channel"}
	}
	if existing.PlatformCampaignID == "" {
		return nil, &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet, so there is no upstream end date to change"}
	}
	// Only Google Ads lets a start move (#925); LinkedIn's runSchedule.start is immutable and the
	// Reddit and Meta levers move end_time only, so a start sent for them would be silently dropped.
	if startDate != "" && existing.Platform != model.ProviderGoogleAds {
		return nil, &briefs.BadRequestError{Code: "400", Message: "start_date changes are supported for Google Ads campaigns only"}
	}

	_, lockToken, cerr := campaignRepo.ClaimCampaignVersion(ctx, p.ProjectID, p.BriefID, p.CampaignID, version)
	if cerr != nil {
		return nil, mapBriefErr(cerr)
	}
	releaseNow := true
	defer func() {
		if releaseNow {
			_ = campaignRepo.ReleaseCampaignLock(ctx, lockToken)
		}
	}()

	change := model.ScheduleChange{StartDate: startDate, EndDate: p.EndDate}
	// The adapter records the new end on the row; work on a copy so a refusal leaves the loaded
	// row untouched.
	row := *existing
	if werr := orch.WriteCampaignSchedule(ctx, p.ProjectID, existing.Platform, &row, change); werr != nil {
		return nil, scheduleWriteError(ctx, p, existing, werr, campaignRepo, lockToken, &releaseNow)
	}

	row.UpdatedBy = attributedActor(ctx, "update campaign schedule")
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), persistResultTimeout)
	defer cancel()
	updated, uerr := campaignRepo.ReplaceCampaign(persistCtx, &row, version, lockToken, s.campaignIndexPayload(indexer.ActionUpdated))
	if uerr != nil {
		slog.ErrorContext(ctx, "campaign end date changed on the platform but the DB row write failed (platform/DB diverged)",
			"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
			"platform", existing.Platform, "platform_campaign_id", existing.PlatformCampaignID, "end_date", p.EndDate, "error", uerr)
		return nil, mapBriefErr(uerr)
	}
	slog.InfoContext(ctx, "campaign end date changed on the ad platform and persisted",
		"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
		"platform", existing.Platform, "platform_campaign_id", existing.PlatformCampaignID, "end_date", p.EndDate, "start_date", startDate)
	return campaignResult(updated), nil
}

// scheduleWriteError maps a WriteCampaignSchedule failure to the API error, logging each. An
// UNCONFIRMED outcome keeps the claim for the cooldown, as the bid and targeting levers do.
func scheduleWriteError(ctx context.Context, p *briefs.UpdateCampaignSchedulePayload, existing *model.Campaign, werr error, campaignRepo domain.CampaignRepository, lockToken domain.CampaignLockToken, releaseNow *bool) error {
	const failed = "the campaign dates could not be changed"
	logArgs := []any{
		"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
		"platform", existing.Platform, "platform_campaign_id", existing.PlatformCampaignID,
	}
	var unconfirmed interface{ Unconfirmed() bool }
	var refused interface{ ScheduleRefusalReason() string }
	hasReason := errors.As(werr, &refused)
	var partial interface{ SchedulePartialReason() string }
	switch {
	case errors.As(werr, &partial):
		// Several Meta ad sets (#1163): the reason says which of them have the new end.
		unclear := errors.As(werr, &unconfirmed) && unconfirmed.Unconfirmed()
		slog.WarnContext(ctx, "campaign end date change stopped part-way", append(logArgs, "unconfirmed", unclear, "error", werr)...)
		if unclear {
			*releaseNow = false
			campaignRepo.ReleaseCampaignLockAfterCooldown(lockToken, unconfirmedLockCooldown)
		}
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "the campaign end date change is not complete: " + partial.SchedulePartialReason()}
	case errors.Is(werr, ErrScheduleUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: "date changes are supported for LinkedIn, Reddit, Google Ads and Meta campaigns only"}
	case errors.Is(werr, ErrCampaignNotProvisioned):
		return &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet, so there is no upstream end date to change"}
	case errors.Is(werr, ErrScheduleRejected):
		slog.InfoContext(ctx, "campaign end date change refused: the requested end date is not accepted",
			append(logArgs, "error", safeErrSummary(werr))...)
		if hasReason {
			return &briefs.BadRequestError{Code: "400", Message: "the requested dates are not accepted: " + safeErrSummary(errors.New(refused.ScheduleRefusalReason()))}
		}
		return &briefs.BadRequestError{Code: "400", Message: "the requested dates are not accepted"}
	case errors.Is(werr, domain.ErrCampaignProvenanceUnknown):
		slog.WarnContext(ctx, "campaign end date change blocked: campaign does not record which ad account it was created under",
			append(logArgs, "error", safeErrSummary(werr))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign does not record which ad account it was created under, so its end date cannot be changed safely — it must be re-dispatched first"}
	case errors.Is(werr, ErrCampaignAccountMismatch):
		slog.WarnContext(ctx, "campaign end date change blocked: campaign belongs to a different ad account than the current connection",
			append(logArgs, "error", safeErrSummary(werr))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign belongs to a different ad account than this project's current connection — reconnect the original account to change its end date"}
	case errors.Is(werr, ErrScheduleUnwritable):
		slog.WarnContext(ctx, "campaign end date change refused: the end date cannot be changed here",
			append(logArgs, "error", safeErrSummary(werr))...)
		if hasReason {
			return &briefs.ConflictError{Code: "409", Message: "this campaign's dates cannot be changed here: " + safeErrSummary(errors.New(refused.ScheduleRefusalReason()))}
		}
		return &briefs.ConflictError{Code: "409", Message: "this campaign's dates cannot be changed here — change them in the ad platform's own manager"}
	case errors.Is(werr, domain.ErrPlatformCampaignAbsent):
		slog.WarnContext(ctx, "campaign end date change refused: the platform holds no such campaign", logArgs...)
		return &briefs.NotFoundError{Code: "404", Message: "the platform holds no campaign with this id — it may have been deleted upstream"}
	case errors.Is(werr, domain.ErrSystemConnectionNotUsable):
		slog.ErrorContext(ctx, "the LF system connection is not usable; campaign end date changes are failing for every project without its own connection",
			append(logArgs, "reason", unusableConnectionReason(werr))...)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(werr, domain.ErrSystemConnectionMissing):
		slog.ErrorContext(ctx, "the LF system connection is not installed; campaign end date changes are failing while force-system mode is on", logArgs...)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(werr, domain.ErrCredentialDecryptionFailed):
		// Attributed to the row that FAILED, with the requester beside it. NO error text: the
		// chain ends in the Encryptor's own error.
		slog.ErrorContext(ctx, "campaign end date change blocked: stored credentials could not be decrypted (key mismatch or corrupted row)",
			"project_id", credentialOwnerProject(werr, p.ProjectID), "requested_by_project_id", p.ProjectID,
			"brief_id", p.BriefID, "campaign_id", p.CampaignID, "platform", existing.Platform)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(werr, domain.ErrServiceDefect):
		slog.ErrorContext(ctx, "campaign end date change blocked by a defect in this service, not in the connection",
			append(logArgs, "reason", unusableConnectionReason(werr))...)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(werr, domain.ErrAccountNotSelected):
		return &briefs.ConflictError{Code: "409", Message: "this project's ad-platform connection has no ad account selected — save an ad account id on the connection before changing a campaign's end date"}
	case errors.Is(werr, domain.ErrConnectionNotUsable):
		slog.WarnContext(ctx, "campaign end date change blocked: the project's connection is not usable",
			append(logArgs, "reason", unusableConnectionReason(werr))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's ad-platform connection is not ready — repair the connection before changing a campaign's end date"}
	case errors.Is(werr, domain.ErrNotFound):
		return &briefs.NotFoundError{Code: "404", Message: "this project has no connection for the campaign's channel; connect it before changing a campaign's end date"}
	case errors.As(werr, &unconfirmed) && unconfirmed.Unconfirmed():
		slog.WarnContext(ctx, "campaign end date change outcome is UNCONFIRMED (the platform may or may not reflect the new end date)",
			append(logArgs, "error", werr)...)
		*releaseNow = false
		campaignRepo.ReleaseCampaignLockAfterCooldown(lockToken, unconfirmedLockCooldown)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "the campaign date change is unconfirmed — it may or may not have been applied (on Reddit, possibly to only some of the campaign and its ad groups); verify the end date, and the start date if one was sent, in the ad platform's own manager before retrying"}
	default:
		slog.WarnContext(ctx, "campaign end date change failed on the ad platform", append(logArgs, "error", werr)...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "the campaign end date could not be changed on the ad platform; the campaign was not modified"}
	}
}
