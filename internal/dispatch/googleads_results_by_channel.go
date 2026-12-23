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

var _ service.ResultsByChannelReader = (*GoogleAdsDispatcher)(nil)

// ReadResultsByChannel implements service.ResultsByChannelReader for Google Ads (#1026, C12b): ONE
// Performance Max or Demand Gen campaign's delivery per network (segments.ad_network_type) over
// the account monitor's trailing `days` window, read live and never persisted.
//
// STRICTLY READ-ONLY, so no deployment gate. The guard order is ReadSearchTerms', for its
// reasons: a row that records no creating customer fails CLOSED before the connection is
// resolved, and a recorded customer that disagrees with the connection is refused after the
// resolve, which it needs — both before Google is searched.
func (d *GoogleAdsDispatcher) ReadResultsByChannel(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, days int) (*model.CampaignResultsByChannel, error) {
	created := googleAdsCreationCustomerID(campaign)
	if created == "" {
		return nil, fmt.Errorf("read google ads results by channel: campaign %s does not record which customer it was created under: %w",
			campaign.PlatformCampaignID, errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch))
	}
	client, err := d.resolveGoogleAdsClient(ctx, projectID, platform, campaign)
	if err != nil {
		return nil, err
	}
	if created != client.CustomerID() {
		return nil, fmt.Errorf("read google ads results by channel: campaign %s was created under customer %s but the project's current connection resolves to customer %s: %w",
			campaign.PlatformCampaignID, created, client.CustomerID(), domain.ErrCampaignAccountMismatch)
	}
	window := client.MonitorWindow(days)
	readAt := time.Now().UTC()
	rbc, err := client.GetResultsByChannel(ctx, campaign.PlatformCampaignID, window)
	if errors.Is(err, googleads.ErrResultsByChannelCampaignType) {
		return nil, fmt.Errorf("read google ads results by channel: %w: %w", domain.ErrResultsByChannelUnsupported, err)
	}
	if err != nil {
		return nil, fmt.Errorf("read google ads results by channel: %w", err)
	}
	if rbc == nil {
		// Google holds no live campaign with this id: reported as an absent campaign, as
		// ReadSearchTerms does, never as a campaign with no results.
		return nil, fmt.Errorf("%w: google-ads campaign %s", domain.ErrPlatformCampaignAbsent, campaign.PlatformCampaignID)
	}
	out := &model.CampaignResultsByChannel{
		CampaignID:         campaign.ID,
		PlatformCampaignID: campaign.PlatformCampaignID,
		Platform:           platform,
		CampaignType:       rbc.CampaignType,
		Days:               days,
		WindowStart:        rbc.Window.Start,
		WindowEnd:          rbc.Window.End,
		Currency:           rbc.Currency,
		ReadAt:             readAt,
		Channels:           make([]model.ChannelResult, 0, len(rbc.Rows)),
	}
	for _, r := range rbc.Rows {
		out.Channels = append(out.Channels, model.ChannelResult{
			Network:     r.Network,
			Label:       r.Label,
			Impressions: r.Impressions,
			Clicks:      r.Clicks,
			CostMicros:  r.CostMicros,
			Conversions: r.Conversions,
		})
	}
	return out, nil
}
