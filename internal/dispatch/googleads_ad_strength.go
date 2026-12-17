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
)

// ReadAdStrength implements service.AdStrengthReader for Google Ads (#768): Google's Ad Strength
// rating of every live ad and PMax asset group in ONE campaign, read live and never persisted.
//
// The guard order is ReadSettings's, for its reasons. The stored PlatformCampaignID is unique
// only within the customer it was created under, so querying it under another account could
// rate ANOTHER account's ads. A row that records no creating customer therefore fails CLOSED,
// and is refused before the connection is resolved (absence is a local fact, and a broken
// connection must not mask it); a recorded customer that disagrees with the connection is
// refused after the resolve, which it needs.
func (d *GoogleAdsDispatcher) ReadAdStrength(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.CampaignAdStrength, error) {
	created := googleAdsCreationCustomerID(campaign)
	if created == "" {
		return nil, fmt.Errorf("read google ads ad strength: campaign %s does not record which customer it was created under: %w",
			campaign.PlatformCampaignID, errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch))
	}
	client, err := d.resolveGoogleAdsClient(ctx, projectID, platform, campaign)
	if err != nil {
		return nil, err
	}
	if created != client.CustomerID() {
		return nil, fmt.Errorf("read google ads ad strength: campaign %s was created under customer %s but the project's current connection resolves to customer %s: %w",
			campaign.PlatformCampaignID, created, client.CustomerID(), domain.ErrCampaignAccountMismatch)
	}
	as, err := client.GetAdStrength(ctx, campaign.PlatformCampaignID)
	if err != nil {
		return nil, fmt.Errorf("read google ads ad strength: %w", err)
	}
	if as == nil {
		// Google holds no live campaign with this id: deleted, or removed upstream. Reported as an
		// absent campaign, as ReadSettings does, never as an empty rating.
		return nil, fmt.Errorf("%w: google-ads campaign %s", domain.ErrPlatformCampaignAbsent, campaign.PlatformCampaignID)
	}
	out := &model.CampaignAdStrength{
		CampaignID:         campaign.ID,
		PlatformCampaignID: as.CampaignID,
		Platform:           platform,
		ReadAt:             time.Now().UTC(),
		Ads:                make([]model.AdStrengthAd, 0, len(as.Ads)),
		AssetGroups:        make([]model.AdStrengthAssetGroup, 0, len(as.AssetGroups)),
		Truncated:          as.Truncated,
	}
	for _, a := range as.Ads {
		out.Ads = append(out.Ads, model.AdStrengthAd{
			AdGroupID:   a.AdGroupID,
			AdGroupName: a.AdGroupName,
			AdID:        a.AdID,
			AdType:      a.AdType,
			Status:      a.Status,
			AdStrength:  a.AdStrength,
			ActionItems: a.ActionItems,
			// #814: the ad's policy summary, nil when Google returned none.
			ApprovalStatus: a.ApprovalStatus,
			ReviewStatus:   a.ReviewStatus,
		})
	}
	for _, g := range as.AssetGroups {
		out.AssetGroups = append(out.AssetGroups, model.AdStrengthAssetGroup{
			AssetGroupID:   g.AssetGroupID,
			AssetGroupName: g.AssetGroupName,
			Status:         g.Status,
			AdStrength:     g.AdStrength,
		})
	}
	return out, nil
}
