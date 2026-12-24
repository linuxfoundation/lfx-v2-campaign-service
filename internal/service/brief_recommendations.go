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

// RecommendationsReader is an OPTIONAL dispatcher capability (#1098, Google Ads only): read one
// campaign's recommendations and optimization score. Type-asserted, so a dispatcher without it
// yields ErrRecommendationsUnsupported → 400. campaign is the persisted row, so the adapter can
// enforce provenance and the account-identity invariant before the platform is contacted.
type RecommendationsReader interface {
	ReadRecommendations(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.CampaignRecommendations, error)
}

// opReadRecommendations labels the read's upstream latency (recordUpstream).
const opReadRecommendations = "read_recommendations"

// recommendationsReadFailed is the one client message for every failure an operator cannot act
// on beyond a retry or a page to the platform team; the specifics go to the log only.
const recommendationsReadFailed = "the campaign's recommendations could not be read"

// recommendationsUnsupportedMessage is the 400 for another platform.
const recommendationsUnsupportedMessage = "recommendations apply to Google Ads campaigns only"

// ReadCampaignRecommendations reads one campaign's recommendations from its ad platform (#1098).
// ReadCampaignPlacements' twin: the same pre-platform guard, call timeout and nil-result guard.
func (o *Orchestrator) ReadCampaignRecommendations(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.CampaignRecommendations, error) {
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrRecommendationsUnsupported, platform)
	}
	reader, ok := d.(RecommendationsReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrRecommendationsUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, metricsCallTimeout)
	defer cancel()
	start := time.Now()
	rec, rerr := reader.ReadRecommendations(callCtx, projectID, platform, campaign)
	o.recordUpstream(ctx, platform, opReadRecommendations, start, rerr)
	if rerr != nil {
		return nil, rerr
	}
	if rec == nil {
		return nil, fmt.Errorf("%s recommendations reader returned a nil result with no error", platform)
	}
	return rec, nil
}

// GetCampaignRecommendations reads a Google Ads campaign's recommendations and optimization
// score (#1098, C30 part 1).
//
// A pure read in both directions, like GetCampaignPlacements: the platform is never written and
// the result is never persisted, so there is no If-Match, ETag or index event, and no feature
// flag.
func (s *BriefService) GetCampaignRecommendations(ctx context.Context, p *briefs.GetCampaignRecommendationsPayload) (*briefs.CampaignRecommendations, error) {
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	// The (project, brief, campaign) triple is the ownership guard, as for every sibling.
	existing, gerr := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	// Refused here, before the orchestrator, so the answer does not depend on which dispatchers
	// this deployment happens to register.
	if existing.Platform != model.ProviderGoogleAds {
		return nil, &briefs.BadRequestError{Code: "400", Message: recommendationsUnsupportedMessage}
	}
	rec, rerr := orch.ReadCampaignRecommendations(ctx, p.ProjectID, existing.Platform, existing)
	if rerr != nil {
		return nil, classifyRecommendationsError(ctx, p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, rerr)
	}
	return recommendationsToAPI(rec), nil
}

// recommendationsToAPI converts the read to the wire shape. recommendations is always non-nil,
// so an empty read serialises as `[]`, never `null`. A figure Google did not give (nil) is
// absent, never zero.
func recommendationsToAPI(rec *model.CampaignRecommendations) *briefs.CampaignRecommendations {
	out := &briefs.CampaignRecommendations{
		CampaignID:              rec.CampaignID,
		PlatformCampaignID:      rec.PlatformCampaignID,
		Platform:                string(rec.Platform),
		CampaignType:            rec.CampaignType,
		OptimizationScore:       rec.OptimizationScore,
		OptimizationScoreWeight: rec.OptimizationScoreWeight,
		Currency:                optionalString(rec.Currency),
		ReadAt:                  rec.ReadAt.UTC().Format(time.RFC3339),
		Recommendations:         make([]*briefs.RecommendationRow, 0, len(rec.Recommendations)),
		Truncated:               rec.Truncated,
	}
	for _, r := range rec.Recommendations {
		row := &briefs.RecommendationRow{ResourceName: r.ResourceName, Type: r.Type, Dismissed: r.Dismissed}
		if r.Impact != nil {
			row.Impact = &briefs.RecommendationImpact{Base: recommendationMetricsToAPI(r.Impact.Base), Potential: recommendationMetricsToAPI(r.Impact.Potential)}
		}
		out.Recommendations = append(out.Recommendations, row)
	}
	return out
}

func recommendationMetricsToAPI(m *model.RecommendationMetrics) *briefs.RecommendationMetrics {
	if m == nil {
		return nil
	}
	return &briefs.RecommendationMetrics{
		Impressions: m.Impressions, Clicks: m.Clicks, CostMicros: m.CostMicros,
		Conversions: m.Conversions, ConversionsValue: m.ConversionsValue,
	}
}

// classifyRecommendationsError maps a read failure to the declared statuses. The arms and their
// order are classifyPlacementsError's, whose comments give the reasons.
func classifyRecommendationsError(ctx context.Context, projectID, briefID, campaignID string, platform model.Provider, rerr error) error {
	logFields := []any{"project_id", projectID, "brief_id", briefID, "campaign_id", campaignID, "platform", platform}
	switch {
	case errors.Is(rerr, domain.ErrRecommendationsUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: recommendationsUnsupportedMessage}
	case errors.Is(rerr, ErrCampaignNotProvisioned):
		return &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet"}
	case errors.Is(rerr, domain.ErrPlatformCampaignAbsent):
		slog.WarnContext(ctx, "recommendations read: google holds no live campaign with this id", logFields...)
		return &briefs.NotFoundError{Code: "404", Message: "Google holds no live campaign with this id — it may have been removed or deleted upstream"}
	case errors.Is(rerr, domain.ErrCampaignProvenanceUnknown):
		slog.WarnContext(ctx, "recommendations read blocked: campaign does not record which customer it was created under",
			append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign does not record which ad account it was created under, so its recommendations cannot be read safely — it must be re-dispatched first"}
	case errors.Is(rerr, ErrCampaignAccountMismatch), errors.Is(rerr, domain.ErrCampaignAccountMismatch):
		slog.WarnContext(ctx, "recommendations read blocked: campaign belongs to a different customer than the current connection",
			append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign belongs to a different ad account than this project's current connection — reconnect the original account to read its recommendations"}
	case errors.Is(rerr, domain.ErrSystemConnectionNotUsable):
		slog.ErrorContext(ctx, "the LF system connection is not usable; recommendations reads are failing for every project without its own connection",
			append(logFields, "reason", unusableConnectionReason(rerr))...)
		return &briefs.InternalServerError{Code: "500", Message: recommendationsReadFailed}
	case errors.Is(rerr, domain.ErrSystemConnectionMissing):
		slog.ErrorContext(ctx, "the LF system connection is not installed; recommendations reads are failing while force-system mode is on", logFields...)
		return &briefs.InternalServerError{Code: "500", Message: recommendationsReadFailed}
	case errors.Is(rerr, domain.ErrNotFound):
		return &briefs.NotFoundError{Code: "404", Message: "this project has no Google Ads connection; connect it before reading recommendations"}
	case errors.Is(rerr, domain.ErrCredentialDecryptionFailed):
		// No error text: the chain ends in the Encryptor's own error.
		slog.ErrorContext(ctx, "recommendations read blocked: stored credentials could not be decrypted",
			"project_id", credentialOwnerProject(rerr, projectID), "requested_by_project_id", projectID,
			"brief_id", briefID, "campaign_id", campaignID, "platform", platform)
		return &briefs.InternalServerError{Code: "500", Message: recommendationsReadFailed}
	case errors.Is(rerr, domain.ErrAccountNotSelected):
		slog.WarnContext(ctx, "recommendations read blocked: no ad account selected on the connection",
			append(logFields, "reason", unusableConnectionReason(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's Google Ads connection has no ad account selected — save one before reading recommendations"}
	case errors.Is(rerr, domain.ErrConnectionNotUsable):
		slog.WarnContext(ctx, "recommendations read blocked: the connection is not usable",
			append(logFields, "reason", unusableConnectionReason(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's Google Ads connection is not usable — reconnect it before reading recommendations"}
	default:
		slog.WarnContext(ctx, "recommendations read failed upstream", append(logFields, "error", safeErrSummary(rerr))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: recommendationsReadFailed}
	}
}
