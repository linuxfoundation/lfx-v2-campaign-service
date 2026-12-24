// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"fmt"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
)

var _ service.MetaAdPreviewer = (*MetaDispatcher)(nil)

// ReadMetaAdPreview implements service.MetaAdPreviewer: Meta's preview of ONE ad of the campaign in
// one format (#1132). GETs only; nothing is written upstream or to the row.
//
//  1. ad_set_id, ad_id and format are validated (400), and a non-canonical stored campaign id is
//     ErrStoredPlatformIDInvalid (409), all before any credential work.
//  2. Provenance (metaAdSetScope): unknown provenance or an account mismatch is 409 with zero
//     requests.
//  3. The ad is READ (GetAdState) and must report ad_set_id, this row's platform campaign and the
//     connection's account (ErrMetaAdNotInAdSet, 409).
//  4. meta.Client.GetAdPreview. Any failure of either read is unverifiable (503).
//
// An ADOPTED campaign's ads are previewed too: nothing is activated.
func (d *MetaDispatcher) ReadMetaAdPreview(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, adSetID, adID, format string) (*model.MetaAdPreview, error) {
	const op = "preview meta ad"
	if err := meta.ValidateAdSetID(adSetID); err != nil {
		return nil, fmt.Errorf("%s: %w", op, errors.Join(domain.ErrMetaAdSetInvalid, err))
	}
	if err := meta.ValidateAdID(adID); err != nil {
		return nil, fmt.Errorf("%s: %w", op, errors.Join(domain.ErrMetaAdInvalid, err))
	}
	if !model.IsMetaAdPreviewFormat(format) {
		return nil, fmt.Errorf("%s: %w", op, domain.ErrMetaAdPreviewFormatInvalid)
	}
	if campaign == nil || meta.ValidateCampaignID(campaign.PlatformCampaignID) != nil {
		return nil, fmt.Errorf("%s: the campaign's stored platform id is not a canonical Meta campaign id: %w", op, domain.ErrStoredPlatformIDInvalid)
	}
	client, accountID, err := d.metaAdSetScope(ctx, op, projectID, platform, campaign)
	if err != nil {
		return nil, err
	}
	state, err := client.GetAdState(ctx, adID)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	if state.AdSetID != adSetID || state.CampaignID != campaign.PlatformCampaignID ||
		normalizeMetaAccountID(state.AccountID) != normalizeMetaAccountID(accountID) {
		return nil, fmt.Errorf("%s: ad %s is reported under ad set %s / campaign %s / account %s, not %s / %s / %s: %w", op, adID,
			state.AdSetID, state.CampaignID, state.AccountID, adSetID, campaign.PlatformCampaignID, accountID, domain.ErrMetaAdNotInAdSet)
	}
	preview, err := client.GetAdPreview(ctx, adID, format)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	return &model.MetaAdPreview{
		PlatformCampaignID: campaign.PlatformCampaignID,
		AdSetID:            adSetID,
		AdID:               adID,
		Format:             format,
		URL:                preview.URL,
		Width:              preview.Width,
		Height:             preview.Height,
		ReadAt:             settingsNow(d.settingsNow),
	}, nil
}
