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

// GoogleAdStatusToggler is an OPTIONAL dispatcher capability (C17 step 1, G31, #1021, Google Ads
// only): pause or resume ONE ad of a campaign. Its contract is LinkedInCreativeStatusToggler's:
// every guard (provenance, the ad's campaign and ad group) runs BEFORE the write, the write is sent
// at most once, a nil error carries APPLIED or ALREADY_IN_STATE, an unknown outcome is an error
// implementing Unconfirmed() bool, and beforeWrite runs at most once, right before the write,
// never on ALREADY_IN_STATE.
type GoogleAdStatusToggler interface {
	ToggleGoogleAdStatus(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, adGroupID, adID, status string, beforeWrite MetaAdSetBeforeWrite) (*model.GoogleAdStatusResult, error)
}

// GoogleAdLister is an OPTIONAL dispatcher capability (#1021, Google Ads only): list a campaign's
// ads with their status. A pure read.
type GoogleAdLister interface {
	ListGoogleAds(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.GoogleCampaignAds, error)
}

// Upstream latency labels (recordUpstream).
const (
	opToggleGoogleAdStatus = "toggle_google_ad_status"
	opListGoogleAds        = "list_google_ads"
)

// googleAdLeverNoun is the #1021 lever's: list-google-ads reports the record, so it takes the
// list-read advice as Meta's levers do.
var googleAdLeverNoun = metaLeverNoun{one: "ad", many: "ads", platform: "Google Ads"}

// googleAdLeftWithoutActiveWarning is the 200's warning when the ad group serves nothing after the call.
const googleAdLeftWithoutActiveWarning = "this ad group now has no active ad, so it serves nothing — resume an ad in it (or add one) if it should keep running"

// SupportsGoogleAdToggle reports whether platform's dispatcher implements GoogleAdStatusToggler.
func (o *Orchestrator) SupportsGoogleAdToggle(platform model.Provider) bool {
	d, ok := o.dispatchers[platform]
	if !ok {
		return false
	}
	_, ok = d.(GoogleAdStatusToggler)
	return ok
}

// ToggleGoogleAdStatus pauses or resumes one ad through the dispatcher's GoogleAdStatusToggler,
// under the campaign toggle's total deadline.
func (o *Orchestrator) ToggleGoogleAdStatus(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, adGroupID, adID, status string, beforeWrite MetaAdSetBeforeWrite) (*model.GoogleAdStatusResult, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrGoogleAdStatusUnsupported, platform)
	}
	toggler, ok := d.(GoogleAdStatusToggler)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrGoogleAdStatusUnsupported, platform)
	}
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	callCtx, cancel := context.WithTimeout(ctx, toggleCallTimeout)
	defer cancel()
	start := time.Now()
	res, terr := toggler.ToggleGoogleAdStatus(callCtx, projectID, platform, campaign, adGroupID, adID, status, beforeWrite)
	o.recordUpstream(ctx, platform, opToggleGoogleAdStatus, start, terr)
	if terr != nil {
		return nil, terr
	}
	if res == nil {
		return nil, fmt.Errorf("%s ad toggler returned a nil result with no error", platform)
	}
	return res, nil
}

// ListGoogleAds reads one campaign's ads through its dispatcher, with the metrics timeout.
func (o *Orchestrator) ListGoogleAds(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.GoogleCampaignAds, error) {
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrGoogleAdStatusUnsupported, platform)
	}
	lister, ok := d.(GoogleAdLister)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrGoogleAdStatusUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, metricsCallTimeout)
	defer cancel()
	start := time.Now()
	res, lerr := lister.ListGoogleAds(callCtx, projectID, platform, campaign)
	o.recordUpstream(ctx, platform, opListGoogleAds, start, lerr)
	if lerr != nil {
		return nil, lerr
	}
	if res == nil {
		return nil, fmt.Errorf("%s ad lister returned a nil result with no error", platform)
	}
	return res, nil
}

// googleAdStatusEnabled reports whether this deployment opted in to the Google Ads per-ad lever
// (#1021). Read per call; only the exact value "true" enables it.
func googleAdStatusEnabled() bool {
	return os.Getenv(constants.EnvGoogleAdsAdStatusEnabled) == "true"
}

// googleAdPauseRecord adds the ad to the deliberate-pause record (paused) or removes it.
func googleAdPauseRecord(adGroupID, adID string, paused bool) metaPauseRecord {
	return metaPauseRecord{
		apply: func(r json.RawMessage) (json.RawMessage, error) {
			return model.WithGoogleUserPausedAd(r, adGroupID, adID, paused)
		},
		holds: func(r json.RawMessage) bool { return model.GoogleAdHeldPaused(r, adGroupID, adID) == paused },
		actor: "toggle google ad status",
	}
}

// ListGoogleAds lists a Google Ads campaign's ads with their status and deliberate-pause record
// (#1021). A pure read: nothing is written to the platform or persisted.
func (s *BriefService) ListGoogleAds(ctx context.Context, p *briefs.ListGoogleAdsPayload) (*briefs.GoogleCampaignAds, error) {
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	existing, gerr := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	if existing.Platform != model.ProviderGoogleAds {
		return nil, &briefs.BadRequestError{Code: "400", Message: "ads are listed here for Google Ads campaigns only"}
	}
	res, lerr := orch.ListGoogleAds(ctx, p.ProjectID, existing.Platform, existing)
	if lerr != nil {
		return nil, s.classifyGoogleAdError(ctx, "list", p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, lerr)
	}
	out := &briefs.GoogleCampaignAds{
		CampaignID:         existing.ID,
		PlatformCampaignID: existing.PlatformCampaignID,
		Ads:                make([]*briefs.GoogleCampaignAd, 0, len(res.Ads)),
		Etag:               optStr(briefETag(existing.Version)),
	}
	for _, a := range res.Ads {
		out.Ads = append(out.Ads, &briefs.GoogleCampaignAd{
			AdGroupID:                 a.AdGroupID,
			AdGroupName:               optionalString(a.AdGroupName),
			AdGroupStatus:             a.AdGroupStatus,
			AdID:                      a.AdID,
			AdType:                    optionalString(a.AdType),
			Status:                    a.Status,
			DeliberatelyPaused:        model.GoogleAdHeldPaused(existing.Result, a.AdGroupID, a.AdID),
			AdGroupDeliberatelyPaused: model.GoogleAdGroupHeldPaused(existing.Result, a.AdGroupID),
		})
	}
	return out, nil
}

// ToggleGoogleAdStatus pauses or resumes ONE ad of a Google Ads campaign (#1021): the LinkedIn
// creative lever's If-Match, claim, cooldown and record contract, and the same record machinery
// (writeMetaAdSetRecord and its helpers, driven by googleAdPauseRecord). The record is
//   - SET (the ad added) before the pause is sent, or after ALREADY_IN_STATE;
//   - WITHDRAWN only when that write definitely changed nothing;
//   - CLEARED (the ad removed) only by a CONFIRMED resume here.
func (s *BriefService) ToggleGoogleAdStatus(ctx context.Context, p *briefs.ToggleGoogleAdStatusPayload) (*briefs.GoogleAdStatusChange, error) {
	noun := googleAdLeverNoun
	projectID, briefID, campaignID, status := p.ProjectID, p.BriefID, p.CampaignID, p.Status
	adGroupID, adID := p.AdGroupID, p.AdID
	if !googleAdStatusEnabled() {
		return nil, &briefs.BadRequestError{Code: "400", Message: fmt.Sprintf("per-ad status changes are disabled on this deployment (%s is not \"true\"); pause the campaign instead, or ask an operator to enable it", constants.EnvGoogleAdsAdStatusEnabled)}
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
	if existing.Platform != model.ProviderGoogleAds || !orch.SupportsGoogleAdToggle(existing.Platform) {
		return nil, &briefs.BadRequestError{Code: "400", Message: "ad status changes here are supported for Google Ads campaigns only"}
	}
	pauseDegraded := existing.Status == model.CampaignStatusCreatedDegraded && status == model.MetaAdSetStatusPaused
	if !model.CampaignStatusToggleable(existing.Status) && !pauseDegraded {
		msg := "campaign is not in a toggleable state (it is still provisioning or needs reconciliation); resolve its status before changing its ads"
		if existing.Status == model.CampaignStatusCreatedDegraded {
			msg = "campaign still needs reconciliation, so its ads cannot be activated; they can be PAUSED to stop any spend"
		}
		return nil, &briefs.ConflictError{Code: "409", Message: msg}
	}
	if strings.TrimSpace(existing.PlatformCampaignID) == "" {
		return nil, &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet, so it has no ads to change"}
	}

	onRecord := model.GoogleAdHeldPaused(existing.Result, adGroupID, adID)
	setRecord := status == model.MetaAdSetStatusPaused && !onRecord
	clearRecord := status == model.MetaAdSetStatusActive && onRecord
	setRec, clearRec := googleAdPauseRecord(adGroupID, adID, true), googleAdPauseRecord(adGroupID, adID, false)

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
				// As on the other levers: the record may have landed, so the pause is sent anyway
				// (pausing never spends) and the record is settled after Google answers.
				slog.WarnContext(ctx, "google ad pause record write is unconfirmed; sending the pause anyway (fail-safe)",
					"project_id", projectID, "campaign_id", campaignID, "ad_group_id", adGroupID, "ad_id", adID, "error", perr)
				recordUnknown = true
				return nil
			default:
				intentErr = perr
				return perr
			}
		}
	}
	logFields := []any{"project_id", projectID, "brief_id", briefID, "campaign_id", campaignID,
		"ad_group_id", adGroupID, "ad_id", adID, "requested_status", status}

	res, terr := orch.ToggleGoogleAdStatus(ctx, projectID, existing.Platform, existing, adGroupID, adID, status, beforeWrite)
	if terr != nil {
		var unconfirmed interface{ Unconfirmed() bool }
		if errors.As(terr, &unconfirmed) && unconfirmed.Unconfirmed() {
			slog.WarnContext(ctx, "google ad status change is UNCONFIRMED (the platform may or may not reflect it)",
				append(logFields, "pause_on_record", intentRecorded || onRecord, "error", safeErrSummary(terr))...)
			return nil, s.answerUnconfirmedPauseWrite(ctx, noun, campaignRepo, row, setRec, curVersion, &lockToken, recordUnknown, &releaseNow, logFields)
		}
		if errors.Is(intentErr, errMetaAdSetClaimLost) {
			slog.ErrorContext(ctx, "google ad pause not sent: its record could not be reconciled and the campaign's claim was lost",
				append(logFields, "error", intentErr)...)
			return nil, noun.errClaimLost()
		}
		if intentErr != nil {
			slog.ErrorContext(ctx, "google ad pause not sent: recording the deliberate pause on the campaign row failed",
				append(logFields, "error", intentErr)...)
			if errors.Is(intentErr, domain.ErrPreconditionFailed) || errors.Is(intentErr, domain.ErrNotFound) {
				return nil, &briefs.ConflictError{Code: "409", Message: "this campaign was modified or deleted by another request, so the ad's pause was not sent — nothing was changed on Google Ads; read the campaign for a fresh ETag before retrying"}
			}
			return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "the ad's pause could not be recorded on the campaign, so it was not sent — nothing was changed on Google Ads"}
		}
		if intentRecorded || recordUnknown {
			if werr := s.withdrawMetaAdSetRecord(ctx, campaignRepo, row, curVersion, &lockToken, recordUnknown, setRec, clearRec); werr != nil {
				slog.ErrorContext(ctx, "google ad pause was not applied, and withdrawing its deliberate-pause record failed; the campaign may report it deliberately paused while it is active",
					append(logFields, "error", werr, "platform_error", safeErrSummary(terr))...)
				return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "the ad's pause was not applied on Google Ads, but the pause recorded on the campaign could not be withdrawn: it may be held as deliberately paused while it is active — resume it here to clear the record"}
			}
		}
		return nil, s.classifyGoogleAdError(ctx, "toggle", projectID, briefID, campaignID, existing.Platform, terr)
	}
	switch res.Outcome {
	case model.MetaAdSetApplied, model.MetaAdSetAlreadyInState:
	default:
		slog.ErrorContext(ctx, "google ad toggle returned an unrecognised outcome; reporting it as UNCONFIRMED", logFields...)
		return nil, s.answerUnconfirmedPauseWrite(ctx, noun, campaignRepo, row, setRec, curVersion, &lockToken, recordUnknown, &releaseNow, logFields)
	}
	applied := res.Outcome == model.MetaAdSetApplied
	switch {
	case recordUnknown:
		updated, perr := s.settleMetaAdSetRecord(ctx, campaignRepo, row, setRec, curVersion, &lockToken)
		if perr != nil {
			slog.ErrorContext(ctx, "google ad is paused on the platform but its deliberate-pause record could not be settled",
				append(logFields, "outcome", res.Outcome, "error", perr)...)
			return nil, pauseRecordErr(noun, perr, applied, "paused")
		}
		row, curVersion = updated, updated.Version
	case setRecord && !intentRecorded:
		pctx, cancel := persistCtxFor(ctx)
		updated, perr := s.writeMetaAdSetRecord(pctx, campaignRepo, row, setRec, curVersion, &lockToken)
		cancel()
		if perr != nil {
			slog.ErrorContext(ctx, "google ad is paused on the platform but recording the deliberate pause failed",
				append(logFields, "outcome", res.Outcome, "error", perr)...)
			return nil, pauseRecordErr(noun, perr, applied, "paused")
		}
		row, curVersion = updated, updated.Version
	case clearRecord:
		pctx, cancel := persistCtxFor(ctx)
		updated, perr := s.writeMetaAdSetRecord(pctx, campaignRepo, row, clearRec, curVersion, &lockToken)
		cancel()
		if perr != nil {
			slog.ErrorContext(ctx, "google ad is active on the platform but clearing its deliberate-pause record failed",
				append(logFields, "outcome", res.Outcome, "error", perr)...)
			return nil, pauseRecordErr(noun, perr, applied, "resumed")
		}
		row, curVersion = updated, updated.Version
	case applied:
		if _, verr := campaignRepo.VerifyClaimedVersion(ctx, projectID, briefID, campaignID, curVersion, lockToken); verr != nil {
			slog.ErrorContext(ctx, "google ad status changed on the platform but the campaign row could not be verified at the claimed version",
				append(logFields, "error", verr)...)
			if errors.Is(verr, domain.ErrPreconditionFailed) || errors.Is(verr, domain.ErrNotFound) {
				return nil, &briefs.ConflictError{Code: "409", Message: "the ad's status was changed on Google Ads, but this campaign was modified or deleted by another request meanwhile; re-read list-google-ads for a fresh ETag and deliberately_paused, then repeat this call"}
			}
			return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "the ad's status was changed on Google Ads, but verifying the campaign row failed; re-read list-google-ads for a fresh ETag and deliberately_paused, then repeat this call"}
		}
	}
	if res.LeftWithoutActiveAd {
		slog.WarnContext(ctx, "google ad pause leaves its ad group with no active ad", logFields...)
	}
	out := &briefs.GoogleAdStatusChange{
		CampaignID:                 campaignID,
		AdGroupID:                  adGroupID,
		AdID:                       adID,
		RequestedStatus:            status,
		PreviousStatus:             optionalString(res.PreviousStatus),
		AdGroupStatus:              optionalString(res.AdGroupStatus),
		Outcome:                    res.Outcome,
		OtherEnabledAdsInAdGroup:   res.OtherEnabledAds,
		AdGroupLeftWithoutActiveAd: res.LeftWithoutActiveAd,
		DeliberatelyPaused:         model.GoogleAdHeldPaused(row.Result, adGroupID, adID),
		Etag:                       optStr(briefETag(curVersion)),
	}
	if res.LeftWithoutActiveAd {
		out.Warning = optionalString(googleAdLeftWithoutActiveWarning)
	}
	return out, nil
}

// classifyGoogleAdError maps a list or toggle failure onto this service's error set. Upstream text
// is logged (bounded), never returned: every client message is a fixed sentence.
func (s *BriefService) classifyGoogleAdError(ctx context.Context, verb, projectID, briefID, campaignID string, platform model.Provider, aerr error) error {
	failed := "the ad's status could not be changed; nothing was changed on Google Ads"
	switch verb {
	case "list":
		failed = "the campaign's ads could not be read"
	case "toggle_ad_group":
		failed = "the ad group's status could not be changed; nothing was changed on Google Ads"
	case "add_ad_group":
		failed = "the ad group could not be added; nothing was created on Google Ads"
	}
	const nothing = " — nothing was changed"
	logFields := []any{"project_id", projectID, "brief_id", briefID, "campaign_id", campaignID, "platform", platform, "op", verb + "_google_ad"}
	switch {
	case errors.Is(aerr, domain.ErrGoogleAdStatusUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: "ad status changes here are supported for Google Ads campaigns only"}
	case errors.Is(aerr, domain.ErrGoogleAdInvalid):
		return &briefs.BadRequestError{Code: "400", Message: "the ad group id and ad id must be Google Ads ids: digits only"}
	case errors.Is(aerr, domain.ErrGoogleAdNotCreatedHere):
		return &briefs.ConflictError{Code: "409", Message: "this campaign was not created by this service (it was adopted, or its record shows no budget this service made), so its ads are paused or resumed in Google Ads" + nothing}
	case errors.Is(aerr, domain.ErrGoogleAdNotInCampaign):
		slog.WarnContext(ctx, "google ad refused: Google does not report it under this campaign and ad group", append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConflictError{Code: "409", Message: "Google Ads does not report this ad under the named ad group of this campaign" + nothing}
	case errors.Is(aerr, domain.ErrGoogleAdUnwritable):
		slog.WarnContext(ctx, "google ad cannot be changed here", append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this ad's status cannot be changed here: the ad, its ad group or the campaign is removed, the campaign is Performance Max (which has no ads), or Google did not report its status" + nothing}
	case errors.Is(aerr, domain.ErrStoredPlatformIDInvalid):
		return &briefs.ConflictError{Code: "409", Message: "the campaign's stored Google Ads id is not valid, so its ads cannot be addressed" + nothing}
	case errors.Is(aerr, ErrCampaignNotProvisioned):
		return &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet, so it has no ads"}
	case errors.Is(aerr, domain.ErrPlatformCampaignAbsent):
		return &briefs.NotFoundError{Code: "404", Message: "Google holds no campaign with this id — it may have been deleted upstream"}
	case errors.Is(aerr, domain.ErrCampaignProvenanceUnknown):
		return &briefs.ConflictError{Code: "409", Message: "this campaign does not record which ad account it was created under, so its ads cannot be used safely — it must be re-dispatched first"}
	case errors.Is(aerr, ErrCampaignAccountMismatch), errors.Is(aerr, domain.ErrCampaignAccountMismatch):
		slog.WarnContext(ctx, "google ad call blocked: campaign belongs to a different customer than the current connection", append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign belongs to a different ad account than this project's current connection — reconnect the original account first"}
	case errors.Is(aerr, domain.ErrSystemConnectionNotUsable):
		slog.ErrorContext(ctx, "the LF system connection is not usable; google ad calls are failing for every project without its own connection",
			append(logFields, "reason", unusableConnectionReason(aerr))...)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(aerr, domain.ErrSystemConnectionMissing):
		slog.ErrorContext(ctx, "the LF system connection is not installed; google ad calls are failing while force-system mode is on", logFields...)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(aerr, domain.ErrCredentialDecryptionFailed):
		slog.ErrorContext(ctx, "google ad call blocked: stored credentials could not be decrypted",
			"project_id", credentialOwnerProject(aerr, projectID), "requested_by_project_id", projectID,
			"brief_id", briefID, "campaign_id", campaignID, "platform", platform)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(aerr, domain.ErrAccountNotSelected):
		return &briefs.ConflictError{Code: "409", Message: "this project's Google Ads connection has no ad account selected — save one first"}
	case errors.Is(aerr, domain.ErrNotFound):
		return &briefs.NotFoundError{Code: "404", Message: "this project has no Google Ads connection; connect it first"}
	case errors.Is(aerr, domain.ErrConnectionNotUsable):
		slog.WarnContext(ctx, "google ad call blocked: the connection is not usable", append(logFields, "reason", unusableConnectionReason(aerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's Google Ads connection is not usable — reconnect it first"}
	default:
		slog.WarnContext(ctx, "google ad call failed upstream", append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: failed}
	}
}
