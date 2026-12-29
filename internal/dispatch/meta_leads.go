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

var _ service.MetaLeadReader = (*MetaDispatcher)(nil)

// ReadMetaLeads implements service.MetaLeadReader (#1210): the leads of this campaign's own ads, under the
// ad set levers' ownership rules (metaAdSetScope). GETs only; nothing is stored or logged.
func (d *MetaDispatcher) ReadMetaLeads(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, r meta.LeadRange) ([]model.MetaLead, error) {
	const op = "read meta leads"
	if campaign == nil || meta.ValidateCampaignID(campaign.PlatformCampaignID) != nil {
		return nil, fmt.Errorf("%s: the campaign's stored platform id is not a canonical Meta campaign id: %w", op, domain.ErrStoredPlatformIDInvalid)
	}
	client, accountID, err := d.metaAdSetScope(ctx, op, projectID, platform, campaign)
	if err != nil {
		return nil, err
	}
	leads, err := client.ListCampaignLeads(ctx, campaign.PlatformCampaignID, accountID, r)
	if errors.Is(err, meta.ErrAdAccountMismatch) {
		err = errors.Join(err, domain.ErrCampaignUpstreamIdentityMismatch)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	out := make([]model.MetaLead, 0, len(leads))
	for _, l := range leads {
		m := model.MetaLead{ID: l.ID, CreatedAt: l.CreatedAt, AdID: l.AdID, FormID: l.FormID}
		for _, a := range l.Answers {
			m.Answers = append(m.Answers, model.MetaLeadAnswer(a))
		}
		for _, b := range l.Consents {
			m.Consents = append(m.Consents, model.MetaLeadConsent(b))
		}
		out = append(out, m)
	}
	return out, nil
}
