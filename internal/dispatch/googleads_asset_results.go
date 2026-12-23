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

var _ service.AssetResultsReader = (*GoogleAdsDispatcher)(nil)

// ReadAssetResults implements service.AssetResultsReader for Google Ads (#1034, C22): ONE Search,
// Demand Gen or Performance Max campaign's results per asset over the account monitor's trailing `days`
// window, read live and never persisted.
//
// STRICTLY READ-ONLY, so no deployment gate. The guard order is ReadResultsByChannel's, for its
// reasons: provenance fails CLOSED before the connection is resolved, and a recorded customer
// that disagrees with the connection is refused after the resolve, both before Google is searched.
func (d *GoogleAdsDispatcher) ReadAssetResults(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, days int) (*model.CampaignAssetResults, error) {
	created := googleAdsCreationCustomerID(campaign)
	if created == "" {
		return nil, fmt.Errorf("read google ads results per asset: campaign %s does not record which customer it was created under: %w",
			campaign.PlatformCampaignID, errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch))
	}
	client, err := d.resolveGoogleAdsClient(ctx, projectID, platform, campaign)
	if err != nil {
		return nil, err
	}
	if created != client.CustomerID() {
		return nil, fmt.Errorf("read google ads results per asset: campaign %s was created under customer %s but the project's current connection resolves to customer %s: %w",
			campaign.PlatformCampaignID, created, client.CustomerID(), domain.ErrCampaignAccountMismatch)
	}
	window := client.MonitorWindow(days)
	readAt := time.Now().UTC()
	pl, err := client.GetAssetResults(ctx, campaign.PlatformCampaignID, window)
	if errors.Is(err, googleads.ErrAssetResultsDisplay) {
		return nil, fmt.Errorf("read google ads results per asset: %w: %w", errors.Join(domain.ErrAssetResultsUnsupported, domain.ErrAssetResultsDisplay), err)
	}
	if errors.Is(err, googleads.ErrAssetResultsCampaignType) {
		return nil, fmt.Errorf("read google ads results per asset: %w: %w", domain.ErrAssetResultsUnsupported, err)
	}
	if err != nil {
		return nil, fmt.Errorf("read google ads results per asset: %w", err)
	}
	if pl == nil {
		// Google holds no live campaign with this id: an absent campaign, never one with no
		// assets.
		return nil, fmt.Errorf("%w: google-ads campaign %s", domain.ErrPlatformCampaignAbsent, campaign.PlatformCampaignID)
	}
	out := &model.CampaignAssetResults{
		CampaignID:         campaign.ID,
		PlatformCampaignID: campaign.PlatformCampaignID,
		Platform:           platform,
		CampaignType:       pl.CampaignType,
		Source:             pl.Source,
		MissingFields:      append([]string{}, pl.MissingFields...),
		Days:               days,
		WindowStart:        pl.Window.Start,
		WindowEnd:          pl.Window.End,
		Currency:           pl.Currency,
		ReadAt:             readAt,
		Assets:             make([]model.AssetResult, 0, len(pl.Rows)),
		Truncated:          pl.Truncated,
	}
	for _, r := range pl.Rows {
		out.Assets = append(out.Assets, model.AssetResult(r))
	}
	return out, nil
}
