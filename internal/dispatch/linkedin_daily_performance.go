// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
)

var _ service.DailyPerformanceReader = (*LinkedInDispatcher)(nil)

// ReadDailyPerformance implements service.DailyPerformanceReader for LinkedIn (#984): one Ad
// Analytics pivot=CAMPAIGN, timeGranularity=DAILY read of the campaign over the window (trailing days
// ending today, UTC, or the caller's dates), filtered by the campaign and its ad account
// (linkedin.Client.CampaignDailyPerformance), then the spend currency, best-effort.
//
// STRICTLY READ-ONLY, with ReadCreativePerformance's provenance guards, all before LinkedIn is read:
// the stored id is validated verbatim, a row that does not record its creation account is refused,
// and the account the connection resolves to must be the recorded one.
func (d *LinkedInDispatcher) ReadDailyPerformance(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, window model.ReadWindow) (*model.CampaignDailyPerformance, error) {
	const op = "read linkedin daily performance"
	if err := linkedin.ValidateCampaignID(campaign.PlatformCampaignID); err != nil {
		return nil, fmt.Errorf("%s: the campaign row's platform campaign id is not a canonical LinkedIn campaign id; re-dispatch the campaign: %w: %w",
			op, err, domain.ErrCampaignUpstreamIdentityMismatch)
	}
	created := linkedInCreationAccountID(campaign)
	if created == "" {
		return nil, fmt.Errorf("%s: campaign %s does not record which ad account it was created under, so it cannot be read against any account: %w",
			op, campaign.PlatformCampaignID, errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch))
	}
	res, creds, err := d.resolveLinkedInCredentials(ctx, projectID, platform, d.creds.existingResolver(created))
	if err != nil {
		return nil, err
	}
	accountID := strings.TrimSpace(res.accountID)
	if !linkedin.ValidAccountID(accountID) {
		return nil, linkedinAccountIDUnusable(res, projectID, op)
	}
	if err := verifyLinkedInAccountMatch(op, campaign, accountID); err != nil {
		return nil, err
	}
	client := d.cachedLinkedInClient(projectID, platform, res, creds, accountID)

	readAt := time.Now().UTC()
	start, end := window.Start, window.End
	if !window.Custom() {
		// The trailing days end today (UTC), as the creative and conversion reads' do.
		end = readAt
		start = end.AddDate(0, 0, -(window.Days - 1))
	}
	perf, err := client.CampaignDailyPerformance(ctx, accountID, campaign.PlatformCampaignID, start, end)
	if err != nil {
		if linkedinConnectionDefect(err) {
			return nil, res.systemScoped(linkedinExpiry(fmt.Errorf("%s: %w", op, err)))
		}
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	out := &model.CampaignDailyPerformance{
		CampaignID:         campaign.ID,
		PlatformCampaignID: campaign.PlatformCampaignID,
		Platform:           platform,
		Days:               window.Days,
		WindowStart:        perf.WindowStart,
		WindowEnd:          perf.WindowEnd,
		ReadAt:             readAt,
		Daily:              make([]model.DailyPerformance, 0, len(perf.Days)),
	}
	for _, r := range perf.Days {
		out.Daily = append(out.Daily, model.DailyPerformance{
			Date:          r.Date,
			Impressions:   r.Impressions,
			Clicks:        r.Clicks,
			Spend:         r.Spend,
			SpendMeasured: !r.SpendUnmeasured,
			Conversions:   r.Conversions,
			Leads:         r.Leads,
			LeadFormOpens: r.LeadFormOpens,
		})
	}
	if len(perf.Days) > 0 {
		// After the days answered, and never fails them (#821's rule).
		out.Currency = linkedInCostCurrency(ctx, client, accountID, "daily performance")
	}
	return out, nil
}
