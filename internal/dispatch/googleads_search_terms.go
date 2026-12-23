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

var _ service.SearchTermsReader = (*GoogleAdsDispatcher)(nil)

// ReadSearchTerms implements service.SearchTermsReader for Google Ads (#935, row G21): the search
// terms of ONE campaign over the account monitor's trailing `days` window, read live from
// search_term_view (campaign_search_term_view for Performance Max, #1022) and never persisted.
//
// STRICTLY READ-ONLY, so no deployment gate, like ReadAdStrength. The guard order is
// ReadAdStrength's, for its reasons: the stored PlatformCampaignID is unique only within the
// customer it was created under, so a row that records no creating customer fails CLOSED before
// the connection is resolved, and a recorded customer that disagrees with the connection is
// refused after the resolve, which it needs — both before Google is searched.
func (d *GoogleAdsDispatcher) ReadSearchTerms(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, days int) (*model.CampaignSearchTerms, error) {
	created := googleAdsCreationCustomerID(campaign)
	if created == "" {
		return nil, fmt.Errorf("read google ads search terms: campaign %s does not record which customer it was created under: %w",
			campaign.PlatformCampaignID, errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch))
	}
	client, err := d.resolveGoogleAdsClient(ctx, projectID, platform, campaign)
	if err != nil {
		return nil, err
	}
	if created != client.CustomerID() {
		return nil, fmt.Errorf("read google ads search terms: campaign %s was created under customer %s but the project's current connection resolves to customer %s: %w",
			campaign.PlatformCampaignID, created, client.CustomerID(), domain.ErrCampaignAccountMismatch)
	}
	window := client.MonitorWindow(days)
	readAt := time.Now().UTC()
	st, err := client.GetSearchTerms(ctx, campaign.PlatformCampaignID, window)
	if err != nil {
		return nil, fmt.Errorf("read google ads search terms: %w", err)
	}
	if st == nil {
		// Google holds no live campaign with this id: reported as an absent campaign, as
		// ReadAdStrength does, never as a campaign with no search terms.
		return nil, fmt.Errorf("%w: google-ads campaign %s", domain.ErrPlatformCampaignAbsent, campaign.PlatformCampaignID)
	}
	out := &model.CampaignSearchTerms{
		CampaignID:         campaign.ID,
		PlatformCampaignID: campaign.PlatformCampaignID,
		Platform:           platform,
		Days:               days,
		WindowStart:        st.Window.Start,
		WindowEnd:          st.Window.End,
		Currency:           st.Currency,
		ReadAt:             readAt,
		Source:             st.Source,
		MissingFields:      append([]string{}, st.MissingFields...),
		Terms:              make([]model.SearchTerm, 0, len(st.Rows)),
		Truncated:          st.Truncated,
	}
	for _, r := range st.Rows {
		out.Terms = append(out.Terms, model.SearchTerm{
			SearchTerm:  r.SearchTerm,
			AdGroupID:   r.AdGroupID,
			Status:      r.Status,
			Added:       googleads.SearchTermAdded(r.Status),
			Excluded:    googleads.SearchTermExcluded(r.Status),
			Impressions: r.Impressions,
			Clicks:      r.Clicks,
			CostMicros:  r.CostMicros,
			Conversions: r.Conversions,
		})
	}
	return out, nil
}
