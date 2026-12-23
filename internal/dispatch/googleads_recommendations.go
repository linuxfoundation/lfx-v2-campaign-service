// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
)

var _ service.RecommendationsReader = (*GoogleAdsDispatcher)(nil)

// ReadRecommendations implements service.RecommendationsReader for Google Ads (#1098, C30 part
// 1): ONE campaign's recommendations and optimization score, read live and never persisted.
//
// STRICTLY READ-ONLY, so no deployment gate. The guard order is ReadPlacements', for its reasons:
// provenance fails CLOSED before the connection is resolved, and a recorded customer that
// disagrees with the connection is refused after the resolve, both before Google is searched.
func (d *GoogleAdsDispatcher) ReadRecommendations(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.CampaignRecommendations, error) {
	created := googleAdsCreationCustomerID(campaign)
	if created == "" {
		return nil, fmt.Errorf("read google ads recommendations: campaign %s does not record which customer it was created under: %w",
			campaign.PlatformCampaignID, errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch))
	}
	client, err := d.resolveGoogleAdsClient(ctx, projectID, platform, campaign)
	if err != nil {
		return nil, err
	}
	if created != client.CustomerID() {
		return nil, fmt.Errorf("read google ads recommendations: campaign %s was created under customer %s but the project's current connection resolves to customer %s: %w",
			campaign.PlatformCampaignID, created, client.CustomerID(), domain.ErrCampaignAccountMismatch)
	}
	readAt := time.Now().UTC()
	rec, err := client.GetRecommendations(ctx, campaign.PlatformCampaignID)
	if err != nil {
		return nil, fmt.Errorf("read google ads recommendations: %w", err)
	}
	if rec == nil {
		// Google holds no live campaign with this id: an absent campaign, never one with no
		// recommendations.
		return nil, fmt.Errorf("%w: google-ads campaign %s", domain.ErrPlatformCampaignAbsent, campaign.PlatformCampaignID)
	}
	out := &model.CampaignRecommendations{
		CampaignID:              campaign.ID,
		PlatformCampaignID:      campaign.PlatformCampaignID,
		Platform:                platform,
		CampaignType:            rec.CampaignType,
		OptimizationScore:       rec.OptimizationScore,
		OptimizationScoreWeight: rec.OptimizationScoreWeight,
		Currency:                rec.Currency,
		ReadAt:                  readAt,
		Recommendations:         make([]model.Recommendation, 0, len(rec.Rows)),
		Truncated:               rec.Truncated,
	}
	for _, r := range rec.Rows {
		m := model.Recommendation{ResourceName: r.ResourceName, Type: r.Type, Dismissed: r.Dismissed}
		if r.Impact != nil {
			m.Impact = &model.RecommendationImpact{Base: recommendationMetricsToModel(r.Impact.Base), Potential: recommendationMetricsToModel(r.Impact.Potential)}
		}
		out.Recommendations = append(out.Recommendations, m)
	}
	return out, nil
}

func recommendationMetricsToModel(m *googleads.RecommendationMetrics) *model.RecommendationMetrics {
	if m == nil {
		return nil
	}
	return &model.RecommendationMetrics{
		Impressions: m.Impressions, Clicks: m.Clicks, CostMicros: m.CostMicros,
		Conversions: m.Conversions, ConversionsValue: m.ConversionsValue,
	}
}
