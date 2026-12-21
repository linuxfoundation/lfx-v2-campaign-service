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
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
)

var _ service.ConversionsByActionReader = (*GoogleAdsDispatcher)(nil)

// ReadConversionsByAction implements service.ConversionsByActionReader for Google Ads (#952, row
// G20): the conversions of ONE campaign per conversion action, plus its campaign-level
// view-through conversions, over the account monitor's trailing `days` window, read live and
// never persisted.
//
// STRICTLY READ-ONLY, so no deployment gate. The guard order is ReadSearchTerms', for its
// reasons: a row that records no creating customer fails CLOSED before the connection is
// resolved, and a recorded customer that disagrees with the connection is refused after the
// resolve, which it needs — both before Google is searched.
func (d *GoogleAdsDispatcher) ReadConversionsByAction(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, days int) (*model.CampaignConversionsByAction, error) {
	created := googleAdsCreationCustomerID(campaign)
	if created == "" {
		return nil, fmt.Errorf("read google ads conversions by action: campaign %s does not record which customer it was created under: %w",
			campaign.PlatformCampaignID, errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch))
	}
	client, err := d.resolveGoogleAdsClient(ctx, projectID, platform, campaign)
	if err != nil {
		return nil, err
	}
	if created != client.CustomerID() {
		return nil, fmt.Errorf("read google ads conversions by action: campaign %s was created under customer %s but the project's current connection resolves to customer %s: %w",
			campaign.PlatformCampaignID, created, client.CustomerID(), domain.ErrCampaignAccountMismatch)
	}
	window := client.MonitorWindow(days)
	readAt := time.Now().UTC()
	cba, err := client.GetConversionsByAction(ctx, campaign.PlatformCampaignID, window)
	if err != nil {
		return nil, fmt.Errorf("read google ads conversions by action: %w", err)
	}
	if cba == nil {
		// Google holds no live campaign with this id: reported as an absent campaign, as
		// ReadSearchTerms does, never as a campaign with no conversions.
		return nil, fmt.Errorf("%w: google-ads campaign %s", domain.ErrPlatformCampaignAbsent, campaign.PlatformCampaignID)
	}
	out := &model.CampaignConversionsByAction{
		CampaignID:             campaign.ID,
		PlatformCampaignID:     campaign.PlatformCampaignID,
		Platform:               platform,
		Days:                   days,
		WindowStart:            cba.Window.Start,
		WindowEnd:              cba.Window.End,
		Currency:               cba.Currency,
		ReadAt:                 readAt,
		ViewThroughConversions: cba.ViewThroughConversions,
		Actions:                make([]model.ConversionActionResult, 0, len(cba.Rows)),
		Truncated:              cba.Truncated,
	}
	for _, r := range cba.Rows {
		out.Actions = append(out.Actions, model.ConversionActionResult{
			ConversionActionID: r.ConversionActionID,
			Name:               r.Name,
			Conversions:        r.Conversions,
			AllConversions:     r.AllConversions,
			ConversionsValue:   r.ConversionsValue,
		})
	}
	return out, nil
}
