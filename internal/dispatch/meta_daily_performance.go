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
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
)

var _ service.DailyPerformanceReader = (*MetaDispatcher)(nil)

// ReadDailyPerformance implements service.DailyPerformanceReader for Meta (#1009): one Insights
// time_increment=1 read of the campaign over the window (meta.Client.CampaignDailyPerformance).
//
// STRICTLY READ-ONLY, with the ad-set read's provenance guards (metaAdSetScope), all before Meta is
// read; the insights path is not account-scoped, so each row's account_id is ALSO compared with the
// connection's. Conversions follow the metrics read's rule (metaConversionActionType): counted only for a
// campaign whose conversion event this service recorded, never a guessed action type. Leads and lead
// form opens are not read on Meta.
func (d *MetaDispatcher) ReadDailyPerformance(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, window model.ReadWindow) (*model.CampaignDailyPerformance, error) {
	const op = "read meta daily performance"
	if campaign == nil || meta.ValidateCampaignID(campaign.PlatformCampaignID) != nil {
		return nil, fmt.Errorf("%s: the campaign's stored platform id is not a canonical Meta campaign id; re-dispatch the campaign: %w", op, domain.ErrCampaignUpstreamIdentityMismatch)
	}
	client, accountID, err := d.metaAdSetScope(ctx, op, projectID, platform, campaign)
	if err != nil {
		return nil, err
	}
	readAt := settingsNow(d.settingsNow).UTC()
	if !window.Custom() {
		// The trailing days end today (UTC), as the account monitor's do.
		window = model.DateRange(readAt.AddDate(0, 0, -(window.Days-1)), readAt)
	}
	perf, err := client.CampaignDailyPerformance(ctx, campaign.PlatformCampaignID, accountID, window.Start, window.End, metaConversionActionType(campaign))
	if err != nil {
		if errors.Is(err, meta.ErrCampaignAccountMismatch) {
			// The connection already IS the recorded account, so the remedy is re-dispatch.
			return nil, fmt.Errorf("%s: campaign %s: %w", op, campaign.PlatformCampaignID, errors.Join(err, domain.ErrCampaignUpstreamIdentityMismatch))
		}
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	out := &model.CampaignDailyPerformance{
		CampaignID:         campaign.ID,
		PlatformCampaignID: campaign.PlatformCampaignID,
		Platform:           platform,
		Days:               window.Days,
		WindowStart:        window.Start,
		WindowEnd:          window.End,
		Currency:           perf.Currency,
		ReadAt:             readAt.Truncate(time.Second),
		Daily:              make([]model.DailyPerformance, 0, len(perf.Days)),
	}
	for _, r := range perf.Days {
		out.Daily = append(out.Daily, model.DailyPerformance{
			Date:          r.Date,
			Impressions:   r.Impressions,
			Clicks:        r.Clicks,
			Spend:         float64(r.CostMicros) / 1_000_000,
			SpendMeasured: true,
			Conversions:   r.Conversions,
		})
	}
	return out, nil
}
