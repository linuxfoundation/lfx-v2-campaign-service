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
)

// GoogleRecommendationWriter is an OPTIONAL dispatcher capability (#1098 part 2, Google Ads only):
// apply or dismiss one recommendation of a live campaign and return what it did. An unconfirmed
// change carries Unconfirmed() true; a refusal carries RecommendationRefusalReason() and wraps
// domain.ErrGoogleRecommendationRejected (400) or domain.ErrGoogleRecommendationUnwritable (409).
type GoogleRecommendationWriter interface {
	WriteGoogleRecommendation(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, change model.GoogleRecommendationChange) (*model.GoogleRecommendationChangeResult, error)
}

// opWriteGoogleRecommendation labels the change's upstream latency (recordUpstream).
const opWriteGoogleRecommendation = "write_google_recommendation"

// googleRecommendationWriteFailed is the client message for every failure an operator cannot act
// on beyond a retry; the specifics go to the log only.
const googleRecommendationWriteFailed = "the recommendation could not be changed; the campaign was not modified"

// WriteCampaignGoogleRecommendation routes a recommendation change to its dispatcher, with the
// toggle timeout (a mutation on a live campaign).
func (o *Orchestrator) WriteCampaignGoogleRecommendation(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, change model.GoogleRecommendationChange) (*model.GoogleRecommendationChangeResult, error) {
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrRecommendationsUnsupported, platform)
	}
	writer, ok := d.(GoogleRecommendationWriter)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrRecommendationsUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, toggleCallTimeout)
	defer cancel()
	start := time.Now()
	res, werr := writer.WriteGoogleRecommendation(callCtx, projectID, platform, campaign, change)
	o.recordUpstream(ctx, platform, opWriteGoogleRecommendation, start, werr)
	if werr != nil {
		return nil, werr
	}
	if res == nil {
		return nil, fmt.Errorf("%s recommendation writer returned a nil result with no error", platform)
	}
	return res, nil
}

// ChangeGoogleRecommendation applies or dismisses one Google recommendation of a live campaign
// (#1098, C30 part 2). Nothing is persisted on the row, so there is no If-Match, ETag or index
// event; Google is the record. The campaign's write claim is held across the reads, the call and
// the re-read, as the ad schedule change holds it, and after an unconfirmed change for
// unconfirmedLockCooldown, so a second change cannot plan against a read taken before the first
// lands; a second change while one runs is a retryable 409. Role gating is the gateway's
// (campaign_manager, under /briefs/**).
func (s *BriefService) ChangeGoogleRecommendation(ctx context.Context, p *briefs.ChangeGoogleRecommendationPayload) (*briefs.GoogleRecommendationChange, error) {
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	change := model.GoogleRecommendationChange{ResourceName: strings.TrimSpace(p.RecommendationResourceName), Action: p.Action}
	existing, gerr := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	if existing.Platform != model.ProviderGoogleAds {
		return nil, &briefs.BadRequestError{Code: "400", Message: recommendationsUnsupportedMessage}
	}
	_, lockToken, cerr := campaignRepo.ClaimCampaignVersion(ctx, p.ProjectID, p.BriefID, p.CampaignID, existing.Version)
	if cerr != nil {
		if errors.Is(cerr, domain.ErrPreconditionFailed) {
			return nil, &briefs.ConflictError{Code: "409", Message: "the campaign changed while this request was being prepared; retry the recommendation change"}
		}
		return nil, mapBriefErr(cerr)
	}
	releaseNow := true
	defer func() {
		if releaseNow {
			_ = campaignRepo.ReleaseCampaignLock(context.WithoutCancel(ctx), lockToken)
		}
	}()
	res, werr := orch.WriteCampaignGoogleRecommendation(ctx, p.ProjectID, existing.Platform, existing, change)
	if werr != nil {
		// UNCONFIRMED: the call may still land. The claim is held for the cooldown, so a following
		// change cannot plan against a read taken before it lands.
		var unconfirmed interface{ Unconfirmed() bool }
		if errors.As(werr, &unconfirmed) && unconfirmed.Unconfirmed() {
			releaseNow = false
			campaignRepo.ReleaseCampaignLockAfterCooldown(lockToken, unconfirmedLockCooldown)
		}
		return nil, classifyGoogleRecommendationChangeError(ctx, p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, werr)
	}
	slog.InfoContext(ctx, "google ads recommendation changed",
		"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
		"platform_campaign_id", existing.PlatformCampaignID, "type", res.Type, "action", res.Action, "outcome", res.Outcome)
	out := &briefs.GoogleRecommendationChange{
		CampaignID:         existing.ID,
		PlatformCampaignID: existing.PlatformCampaignID,
		ResourceName:       res.ResourceName,
		Type:               res.Type,
		Action:             res.Action,
		Outcome:            res.Outcome,
	}
	if k := res.Keyword; k != nil {
		out.Keyword = &briefs.GoogleRecommendationKeyword{Text: k.Text, MatchType: k.MatchType, AdGroupID: k.AdGroupID, CriterionID: k.CriterionID}
	}
	return out, nil
}

// classifyGoogleRecommendationChangeError maps a change failure to the declared statuses, as
// classifyGoogleAdSchedulesError does for its write.
func classifyGoogleRecommendationChangeError(ctx context.Context, projectID, briefID, campaignID string, platform model.Provider, err error) error {
	logFields := []any{"project_id", projectID, "brief_id", briefID, "campaign_id", campaignID, "platform", platform}
	var refused interface{ RecommendationRefusalReason() string }
	var unconfirmed interface{ Unconfirmed() bool }
	reason := func() string {
		if errors.As(err, &refused) {
			return ": " + safeErrSummary(errors.New(refused.RecommendationRefusalReason()))
		}
		return ""
	}
	switch {
	case errors.Is(err, domain.ErrRecommendationsUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: recommendationsUnsupportedMessage}
	case errors.Is(err, ErrCampaignNotProvisioned):
		return &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet"}
	case errors.Is(err, domain.ErrGoogleRecommendationRejected):
		slog.InfoContext(ctx, "google ads recommendation change refused", append(logFields, "error", safeErrSummary(err))...)
		return &briefs.BadRequestError{Code: "400", Message: "the recommendation change is not accepted" + reason()}
	case errors.Is(err, domain.ErrGoogleRecommendationUnwritable):
		slog.WarnContext(ctx, "google ads recommendation cannot be changed here", append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConflictError{Code: "409", Message: "this recommendation cannot be changed here" + reason()}
	case errors.Is(err, domain.ErrGoogleRecommendationGone):
		return &briefs.NotFoundError{Code: "404", Message: "Google holds no such recommendation for this campaign — it may have been applied, dismissed or expired; read the recommendations again"}
	case errors.Is(err, domain.ErrPlatformCampaignAbsent):
		slog.WarnContext(ctx, "google ads recommendation change: google holds no campaign with this id", logFields...)
		return &briefs.NotFoundError{Code: "404", Message: "Google holds no campaign with this id — it may have been deleted upstream"}
	case errors.Is(err, domain.ErrCampaignProvenanceUnknown):
		slog.WarnContext(ctx, "google ads recommendation change blocked: campaign does not record which customer it was created under",
			append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign does not record which ad account it was created under, so its recommendations cannot be changed safely — it must be re-dispatched first"}
	case errors.Is(err, ErrCampaignAccountMismatch), errors.Is(err, domain.ErrCampaignAccountMismatch):
		slog.WarnContext(ctx, "google ads recommendation change blocked: campaign belongs to a different customer than the current connection",
			append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign belongs to a different ad account than this project's current connection — reconnect the original account"}
	case errors.Is(err, domain.ErrSystemConnectionNotUsable):
		slog.ErrorContext(ctx, "the LF system connection is not usable; google ads recommendation changes are failing for every project without its own connection",
			append(logFields, "reason", unusableConnectionReason(err))...)
		return &briefs.InternalServerError{Code: "500", Message: googleRecommendationWriteFailed}
	case errors.Is(err, domain.ErrSystemConnectionMissing):
		slog.ErrorContext(ctx, "the LF system connection is not installed; google ads recommendation changes are failing while force-system mode is on", logFields...)
		return &briefs.InternalServerError{Code: "500", Message: googleRecommendationWriteFailed}
	case errors.Is(err, domain.ErrNotFound):
		return &briefs.NotFoundError{Code: "404", Message: "this project has no Google Ads connection; connect it first"}
	case errors.Is(err, domain.ErrCredentialDecryptionFailed):
		slog.ErrorContext(ctx, "google ads recommendation change blocked: stored credentials could not be decrypted",
			"project_id", credentialOwnerProject(err, projectID), "requested_by_project_id", projectID,
			"brief_id", briefID, "campaign_id", campaignID, "platform", platform)
		return &briefs.InternalServerError{Code: "500", Message: googleRecommendationWriteFailed}
	case errors.Is(err, domain.ErrAccountNotSelected):
		slog.WarnContext(ctx, "google ads recommendation change blocked: no ad account selected on the connection",
			append(logFields, "reason", unusableConnectionReason(err))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's Google Ads connection has no ad account selected — save one first"}
	case errors.Is(err, domain.ErrConnectionNotUsable):
		slog.WarnContext(ctx, "google ads recommendation change blocked: the connection is not usable",
			append(logFields, "reason", unusableConnectionReason(err))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's Google Ads connection is not usable — reconnect it first"}
	case errors.As(err, &unconfirmed) && unconfirmed.Unconfirmed():
		slog.WarnContext(ctx, "google ads recommendation change is UNCONFIRMED (Google may or may not reflect it)",
			append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "the recommendation change is unconfirmed — it may or may not have been applied on Google Ads; read the recommendations again before retrying"}
	default:
		slog.WarnContext(ctx, "google ads recommendation change failed upstream", append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: googleRecommendationWriteFailed}
	}
}
