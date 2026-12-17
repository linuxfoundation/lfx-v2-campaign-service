// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"log/slog"
	"time"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// adStrengthReadFailed is the one client message for every failure an operator cannot act on
// beyond a retry or a page to the platform team; the specifics go to the log only.
const adStrengthReadFailed = "the campaign's ad strength could not be read"

// GetCampaignAdStrength reads Google's Ad Strength for one Google Ads campaign (#768).
//
// A pure read in both directions, like GetCampaignSettings: the platform is never written and
// the result is never persisted, so there is no If-Match, ETag or index event.
func (s *BriefService) GetCampaignAdStrength(ctx context.Context, p *briefs.GetCampaignAdStrengthPayload) (*briefs.CampaignAdStrength, error) {
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	// The (project, brief, campaign) triple is the ownership guard, as for every sibling.
	existing, gerr := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	// Refused here, before the orchestrator, so the answer does not depend on which
	// dispatchers this deployment happens to register.
	if existing.Platform != model.ProviderGoogleAds {
		return nil, &briefs.BadRequestError{Code: "400", Message: "ad strength applies to Google Ads campaigns only"}
	}
	as, rerr := orch.ReadCampaignAdStrength(ctx, p.ProjectID, existing.Platform, existing)
	if rerr != nil {
		return nil, classifyAdStrengthError(ctx, p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, rerr)
	}
	return adStrengthToAPI(as), nil
}

// adStrengthToAPI converts the read to the wire shape. Both arrays are always non-nil, so an
// empty campaign serialises as `[]`, never `null`.
func adStrengthToAPI(as *model.CampaignAdStrength) *briefs.CampaignAdStrength {
	out := &briefs.CampaignAdStrength{
		CampaignID:         as.CampaignID,
		PlatformCampaignID: as.PlatformCampaignID,
		Platform:           string(as.Platform),
		ReadAt:             as.ReadAt.UTC().Format(time.RFC3339),
		Ads:                make([]*briefs.AdStrengthAd, 0, len(as.Ads)),
		AssetGroups:        make([]*briefs.AdStrengthAssetGroup, 0, len(as.AssetGroups)),
		Truncated:          as.Truncated,
	}
	for _, a := range as.Ads {
		items := a.ActionItems
		if items == nil {
			items = []string{}
		}
		out.Ads = append(out.Ads, &briefs.AdStrengthAd{
			AdGroupID:   a.AdGroupID,
			AdGroupName: a.AdGroupName,
			AdID:        a.AdID,
			AdType:      a.AdType,
			Status:      a.Status,
			AdStrength:  a.AdStrength,
			ActionItems: items,
			// #814: absent when Google returned no policy summary.
			ApprovalStatus: a.ApprovalStatus,
			ReviewStatus:   a.ReviewStatus,
		})
	}
	for _, g := range as.AssetGroups {
		out.AssetGroups = append(out.AssetGroups, &briefs.AdStrengthAssetGroup{
			AssetGroupID:   g.AssetGroupID,
			AssetGroupName: g.AssetGroupName,
			Status:         g.Status,
			AdStrength:     g.AdStrength,
		})
	}
	return out
}

// classifyAdStrengthError maps a read failure to the declared statuses. The arm order follows
// GetCampaignSettings, whose comments give the reasons: provenance above the account mismatch
// (no tenant to reconnect to), the system-connection arms above the broad ones they are wrapped
// with, and a 503 default that names neither connectivity nor a bad answer, since it covers
// both.
func classifyAdStrengthError(ctx context.Context, projectID, briefID, campaignID string, platform model.Provider, rerr error) error {
	logFields := []any{"project_id", projectID, "brief_id", briefID, "campaign_id", campaignID, "platform", platform}
	switch {
	case errors.Is(rerr, domain.ErrAdStrengthUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: "ad strength is not supported for this campaign's platform"}
	case errors.Is(rerr, ErrCampaignNotProvisioned):
		return &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet"}
	case errors.Is(rerr, domain.ErrPlatformCampaignAbsent):
		// The most actionable outcome here: not a 503 to retry, but the campaign gone upstream.
		slog.WarnContext(ctx, "ad strength read: google holds no live campaign with this id", logFields...)
		return &briefs.NotFoundError{Code: "404", Message: "Google holds no live campaign with this id — it may have been removed or deleted upstream"}
	case errors.Is(rerr, domain.ErrCampaignProvenanceUnknown):
		slog.WarnContext(ctx, "ad strength read blocked: campaign does not record which customer it was created under",
			append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign does not record which ad account it was created under, so its ad strength cannot be read safely — it must be re-dispatched first"}
	case errors.Is(rerr, ErrCampaignAccountMismatch), errors.Is(rerr, domain.ErrCampaignAccountMismatch):
		slog.WarnContext(ctx, "ad strength read blocked: campaign belongs to a different customer than the current connection",
			append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign belongs to a different ad account than this project's current connection — reconnect the original account to read its ad strength"}
	case errors.Is(rerr, domain.ErrSystemConnectionNotUsable):
		slog.ErrorContext(ctx, "the LF system connection is not usable; ad strength reads are failing for every project without its own connection",
			append(logFields, "reason", unusableConnectionReason(rerr))...)
		return &briefs.InternalServerError{Code: "500", Message: adStrengthReadFailed}
	case errors.Is(rerr, domain.ErrSystemConnectionMissing):
		slog.ErrorContext(ctx, "the LF system connection is not installed; ad strength reads are failing while force-system mode is on", logFields...)
		return &briefs.InternalServerError{Code: "500", Message: adStrengthReadFailed}
	case errors.Is(rerr, domain.ErrNotFound):
		return &briefs.NotFoundError{Code: "404", Message: "this project has no Google Ads connection; connect it before reading ad strength"}
	case errors.Is(rerr, domain.ErrCredentialDecryptionFailed):
		// No error text: the chain ends in the Encryptor's own error.
		slog.ErrorContext(ctx, "ad strength read blocked: stored credentials could not be decrypted",
			"project_id", credentialOwnerProject(rerr, projectID), "requested_by_project_id", projectID,
			"brief_id", briefID, "campaign_id", campaignID, "platform", platform)
		return &briefs.InternalServerError{Code: "500", Message: adStrengthReadFailed}
	case errors.Is(rerr, domain.ErrAccountNotSelected):
		slog.WarnContext(ctx, "ad strength read blocked: no ad account selected on the connection",
			append(logFields, "reason", unusableConnectionReason(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's Google Ads connection has no ad account selected — save one before reading ad strength"}
	case errors.Is(rerr, domain.ErrConnectionNotUsable):
		slog.WarnContext(ctx, "ad strength read blocked: the connection is not usable",
			append(logFields, "reason", unusableConnectionReason(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's Google Ads connection is not usable — reconnect it before reading ad strength"}
	default:
		slog.WarnContext(ctx, "ad strength read failed upstream", append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: adStrengthReadFailed}
	}
}
