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

// GoogleAdGroupStatusToggler is an OPTIONAL dispatcher capability (C17, G31, #1111, Google Ads
// only): pause or resume ONE ad group of a campaign. Its contract is GoogleAdStatusToggler's: every
// guard runs BEFORE the write, the write is sent at most once, a nil error carries APPLIED or
// ALREADY_IN_STATE, an unknown outcome is an error implementing Unconfirmed() bool, and beforeWrite
// runs at most once, right before the write, never on ALREADY_IN_STATE.
type GoogleAdGroupStatusToggler interface {
	ToggleGoogleAdGroupStatus(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, adGroupID, status string, beforeWrite MetaAdSetBeforeWrite) (*model.GoogleAdGroupStatusResult, error)
}

// opToggleGoogleAdGroupStatus is the upstream latency label (recordUpstream).
const opToggleGoogleAdGroupStatus = "toggle_google_ad_group_status"

// googleAdGroupLeverNoun is the #1111 lever's: list-google-ads reports the record.
var googleAdGroupLeverNoun = metaLeverNoun{one: "ad group", many: "ads", platform: "Google Ads"}

// The 200's warnings.
const (
	googleAdGroupLeftWithoutActiveWarning = "this campaign now has no active ad group, so it serves nothing — resume an ad group in it if it should keep running"
	googleAdGroupNoEnabledAdWarning       = "this ad group has no enabled ad, so it serves nothing — resume an ad in it"
)

// SupportsGoogleAdGroupToggle reports whether platform's dispatcher implements
// GoogleAdGroupStatusToggler.
func (o *Orchestrator) SupportsGoogleAdGroupToggle(platform model.Provider) bool {
	d, ok := o.dispatchers[platform]
	if !ok {
		return false
	}
	_, ok = d.(GoogleAdGroupStatusToggler)
	return ok
}

// ToggleGoogleAdGroupStatus pauses or resumes one ad group through the dispatcher's
// GoogleAdGroupStatusToggler, under the campaign toggle's total deadline.
func (o *Orchestrator) ToggleGoogleAdGroupStatus(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, adGroupID, status string, beforeWrite MetaAdSetBeforeWrite) (*model.GoogleAdGroupStatusResult, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrGoogleAdStatusUnsupported, platform)
	}
	toggler, ok := d.(GoogleAdGroupStatusToggler)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrGoogleAdStatusUnsupported, platform)
	}
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	callCtx, cancel := context.WithTimeout(ctx, toggleCallTimeout)
	defer cancel()
	start := time.Now()
	res, terr := toggler.ToggleGoogleAdGroupStatus(callCtx, projectID, platform, campaign, adGroupID, status, beforeWrite)
	o.recordUpstream(ctx, platform, opToggleGoogleAdGroupStatus, start, terr)
	if terr != nil {
		return nil, terr
	}
	if res == nil {
		return nil, fmt.Errorf("%s ad group toggler returned a nil result with no error", platform)
	}
	return res, nil
}

// googleAdGroupStatusEnabled reports whether this deployment opted in to the Google Ads
// per-ad-group lever (#1111). Read per call; only the exact value "true" enables it.
func googleAdGroupStatusEnabled() bool {
	return os.Getenv(constants.EnvGoogleAdsAdGroupStatusEnabled) == "true"
}

// googleAdGroupPauseRecord adds the ad group to the deliberate-pause record (paused) or removes it.
func googleAdGroupPauseRecord(adGroupID string, paused bool) metaPauseRecord {
	return metaPauseRecord{
		apply: func(r json.RawMessage) (json.RawMessage, error) {
			return model.WithGoogleUserPausedAdGroup(r, adGroupID, paused)
		},
		holds: func(r json.RawMessage) bool { return model.GoogleAdGroupHeldPaused(r, adGroupID) == paused },
		actor: "toggle google ad group status",
	}
}

// ToggleGoogleAdGroupStatus pauses or resumes ONE ad group of a Google Ads campaign (#1111), with
// ToggleGoogleAdStatus's If-Match, claim, cooldown and record contract. The claim is held across
// the dispatcher's read, write and re-read. The record is
//   - SET (the group added) before the pause is sent, or after ALREADY_IN_STATE;
//   - WITHDRAWN only when that write definitely changed nothing;
//   - CLEARED (the group removed) only by a CONFIRMED resume here.
func (s *BriefService) ToggleGoogleAdGroupStatus(ctx context.Context, p *briefs.ToggleGoogleAdGroupStatusPayload) (*briefs.GoogleAdGroupStatusChange, error) {
	noun := googleAdGroupLeverNoun
	projectID, briefID, campaignID, status, adGroupID := p.ProjectID, p.BriefID, p.CampaignID, p.Status, p.AdGroupID
	if !googleAdGroupStatusEnabled() {
		return nil, &briefs.BadRequestError{Code: "400", Message: fmt.Sprintf("per-ad-group status changes are disabled on this deployment (%s is not \"true\"); pause the campaign instead, or ask an operator to enable it", constants.EnvGoogleAdsAdGroupStatusEnabled)}
	}
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	version, err := parseBriefIfMatch(p.IfMatch)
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
	if existing.Platform != model.ProviderGoogleAds || !orch.SupportsGoogleAdGroupToggle(existing.Platform) {
		return nil, &briefs.BadRequestError{Code: "400", Message: "ad group status changes here are supported for Google Ads campaigns only"}
	}
	pauseDegraded := existing.Status == model.CampaignStatusCreatedDegraded && status == model.MetaAdSetStatusPaused
	if !model.CampaignStatusToggleable(existing.Status) && !pauseDegraded {
		msg := "campaign is not in a toggleable state (it is still provisioning or needs reconciliation); resolve its status before changing its ad groups"
		if existing.Status == model.CampaignStatusCreatedDegraded {
			msg = "campaign still needs reconciliation, so its ad groups cannot be resumed; they can be PAUSED to stop any spend"
		}
		return nil, &briefs.ConflictError{Code: "409", Message: msg}
	}
	if strings.TrimSpace(existing.PlatformCampaignID) == "" {
		return nil, &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet, so it has no ad groups to change"}
	}

	onRecord := model.GoogleAdGroupHeldPaused(existing.Result, adGroupID)
	setRecord := status == model.MetaAdSetStatusPaused && !onRecord
	clearRecord := status == model.MetaAdSetStatusActive && onRecord
	setRec, clearRec := googleAdGroupPauseRecord(adGroupID, true), googleAdGroupPauseRecord(adGroupID, false)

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
			case errors.Is(perr, errMetaAdSetRecordUnknown):
				// As on the other levers: the record may have landed, so the pause is sent anyway
				// (pausing never spends) and the record is settled after Google answers.
				slog.WarnContext(ctx, "google ad group pause record write is unconfirmed; sending the pause anyway (fail-safe)",
					"project_id", projectID, "campaign_id", campaignID, "ad_group_id", adGroupID, "error", perr)
				recordUnknown = true
				return nil
			default:
				intentErr = perr
				return perr
			}
		}
	}
	logFields := []any{"project_id", projectID, "brief_id", briefID, "campaign_id", campaignID,
		"ad_group_id", adGroupID, "requested_status", status}

	res, terr := orch.ToggleGoogleAdGroupStatus(ctx, projectID, existing.Platform, existing, adGroupID, status, beforeWrite)
	if terr != nil {
		var unconfirmed interface{ Unconfirmed() bool }
		if errors.As(terr, &unconfirmed) && unconfirmed.Unconfirmed() {
			slog.WarnContext(ctx, "google ad group status change is UNCONFIRMED (the platform may or may not reflect it)",
				append(logFields, "pause_on_record", intentRecorded || onRecord, "error", safeErrSummary(terr))...)
			return nil, s.answerUnconfirmedPauseWrite(ctx, noun, campaignRepo, row, setRec, curVersion, &lockToken, recordUnknown, &releaseNow, logFields)
		}
		if errors.Is(intentErr, errMetaAdSetClaimLost) {
			slog.ErrorContext(ctx, "google ad group pause not sent: its record could not be reconciled and the campaign's claim was lost",
				append(logFields, "error", intentErr)...)
			return nil, noun.errClaimLost()
		}
		if intentErr != nil {
			slog.ErrorContext(ctx, "google ad group pause not sent: recording the deliberate pause on the campaign row failed",
				append(logFields, "error", intentErr)...)
			if errors.Is(intentErr, domain.ErrPreconditionFailed) || errors.Is(intentErr, domain.ErrNotFound) {
				return nil, &briefs.ConflictError{Code: "409", Message: "this campaign was modified or deleted by another request, so the ad group's pause was not sent — nothing was changed on Google Ads; read the campaign for a fresh ETag before retrying"}
			}
			return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "the ad group's pause could not be recorded on the campaign, so it was not sent — nothing was changed on Google Ads"}
		}
		if intentRecorded || recordUnknown {
			if werr := s.withdrawMetaAdSetRecord(ctx, campaignRepo, row, curVersion, &lockToken, recordUnknown, setRec, clearRec); werr != nil {
				slog.ErrorContext(ctx, "google ad group pause was not applied, and withdrawing its deliberate-pause record failed; the campaign may report it deliberately paused while it is active",
					append(logFields, "error", werr, "platform_error", safeErrSummary(terr))...)
				return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "the ad group's pause was not applied on Google Ads, but the pause recorded on the campaign could not be withdrawn: it may be held as deliberately paused while it is active — resume it here to clear the record"}
			}
		}
		return nil, s.classifyGoogleAdGroupError(ctx, projectID, briefID, campaignID, existing.Platform, terr)
	}
	switch res.Outcome {
	case model.MetaAdSetApplied, model.MetaAdSetAlreadyInState:
	default:
		slog.ErrorContext(ctx, "google ad group toggle returned an unrecognised outcome; reporting it as UNCONFIRMED", logFields...)
		return nil, s.answerUnconfirmedPauseWrite(ctx, noun, campaignRepo, row, setRec, curVersion, &lockToken, recordUnknown, &releaseNow, logFields)
	}
	applied := res.Outcome == model.MetaAdSetApplied
	switch {
	case recordUnknown:
		updated, perr := s.settleMetaAdSetRecord(ctx, campaignRepo, row, setRec, curVersion, &lockToken)
		if perr != nil {
			slog.ErrorContext(ctx, "google ad group is paused on the platform but its deliberate-pause record could not be settled",
				append(logFields, "outcome", res.Outcome, "error", perr)...)
			return nil, pauseRecordErr(noun, perr, applied, "paused")
		}
		row, curVersion = updated, updated.Version
	case setRecord && !intentRecorded:
		pctx, cancel := persistCtxFor(ctx)
		updated, perr := s.writeMetaAdSetRecord(pctx, campaignRepo, row, setRec, curVersion, &lockToken)
		cancel()
		if perr != nil {
			slog.ErrorContext(ctx, "google ad group is paused on the platform but recording the deliberate pause failed",
				append(logFields, "outcome", res.Outcome, "error", perr)...)
			return nil, pauseRecordErr(noun, perr, applied, "paused")
		}
		row, curVersion = updated, updated.Version
	case clearRecord:
		pctx, cancel := persistCtxFor(ctx)
		updated, perr := s.writeMetaAdSetRecord(pctx, campaignRepo, row, clearRec, curVersion, &lockToken)
		cancel()
		if perr != nil {
			slog.ErrorContext(ctx, "google ad group is active on the platform but clearing its deliberate-pause record failed",
				append(logFields, "outcome", res.Outcome, "error", perr)...)
			return nil, pauseRecordErr(noun, perr, applied, "resumed")
		}
		row, curVersion = updated, updated.Version
	case applied:
		if _, verr := campaignRepo.VerifyClaimedVersion(ctx, projectID, briefID, campaignID, curVersion, lockToken); verr != nil {
			slog.ErrorContext(ctx, "google ad group status changed on the platform but the campaign row could not be verified at the claimed version",
				append(logFields, "error", verr)...)
			if errors.Is(verr, domain.ErrPreconditionFailed) || errors.Is(verr, domain.ErrNotFound) {
				return nil, &briefs.ConflictError{Code: "409", Message: "the ad group's status was changed on Google Ads, but this campaign was modified or deleted by another request meanwhile; re-read list-google-ads for a fresh ETag and ad_group_deliberately_paused, then repeat this call"}
			}
			return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "the ad group's status was changed on Google Ads, but verifying the campaign row failed; re-read list-google-ads for a fresh ETag and ad_group_deliberately_paused, then repeat this call"}
		}
	}
	out := &briefs.GoogleAdGroupStatusChange{
		CampaignID:                       campaignID,
		AdGroupID:                        adGroupID,
		RequestedStatus:                  status,
		PreviousStatus:                   optionalString(res.PreviousStatus),
		Outcome:                          res.Outcome,
		EnabledAdsInAdGroup:              res.EnabledAds,
		OtherEnabledAdGroups:             res.OtherEnabledAdGroups,
		CampaignLeftWithoutActiveAdGroup: res.LeftWithoutActiveAdGroup,
		DeliberatelyPaused:               model.GoogleAdGroupHeldPaused(row.Result, adGroupID),
		Etag:                             optStr(briefETag(curVersion)),
	}
	switch {
	case res.LeftWithoutActiveAdGroup:
		slog.WarnContext(ctx, "google ad group pause leaves its campaign with no active ad group", logFields...)
		out.Warning = optionalString(googleAdGroupLeftWithoutActiveWarning)
	// While the campaign is PAUSED its own pause cascade paused every ad, and the next campaign
	// resume enables the group's ads; the warning is for a group that serves nothing now.
	case status == model.MetaAdSetStatusActive && res.EnabledAds == 0 && res.CampaignStatus != "PAUSED":
		out.Warning = optionalString(googleAdGroupNoEnabledAdWarning)
	}
	return out, nil
}

// classifyGoogleAdGroupError maps a toggle failure onto this service's error set: the ad group's
// own refusals here, every connection and provenance failure as classifyGoogleAdError maps it.
func (s *BriefService) classifyGoogleAdGroupError(ctx context.Context, projectID, briefID, campaignID string, platform model.Provider, aerr error) error {
	const nothing = " — nothing was changed"
	logFields := []any{"project_id", projectID, "brief_id", briefID, "campaign_id", campaignID, "platform", platform, "op", "toggle_google_ad_group"}
	var refused interface{ AdGroupRefusalReason() string }
	switch {
	case errors.Is(aerr, domain.ErrGoogleAdStatusUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: "ad group status changes here are supported for Google Ads campaigns only"}
	case errors.Is(aerr, domain.ErrGoogleAdInvalid):
		return &briefs.BadRequestError{Code: "400", Message: "the ad group id must be a Google Ads id: digits only"}
	case errors.Is(aerr, domain.ErrGoogleAdNotCreatedHere):
		return &briefs.ConflictError{Code: "409", Message: "this campaign was not created by this service (it was adopted, or its record shows no budget this service made), so its ad groups are paused or resumed in Google Ads" + nothing}
	case errors.Is(aerr, domain.ErrGoogleAdNotInCampaign):
		slog.WarnContext(ctx, "google ad group refused: Google does not report it under this campaign", append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConflictError{Code: "409", Message: "Google Ads does not report this ad group under this campaign" + nothing}
	case errors.Is(aerr, domain.ErrGoogleAdUnwritable):
		slog.WarnContext(ctx, "google ad group cannot be changed here", append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this ad group's status cannot be changed here: the ad group or the campaign is removed, the campaign is Performance Max (which has no ad groups), or Google did not report its status" + nothing}
	case errors.Is(aerr, domain.ErrGoogleAdGroupNotServable):
		slog.InfoContext(ctx, "google ad group resume refused by the activation gates", append(logFields, "error", safeErrSummary(aerr))...)
		msg := "this ad group cannot be resumed"
		if errors.As(aerr, &refused) {
			msg += ": " + refused.AdGroupRefusalReason()
		}
		return &briefs.ConflictError{Code: "409", Message: msg + nothing}
	default:
		return s.classifyGoogleAdError(ctx, "toggle_ad_group", projectID, briefID, campaignID, platform, aerr)
	}
}
