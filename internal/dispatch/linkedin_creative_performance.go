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

var _ service.CreativePerformanceReader = (*LinkedInDispatcher)(nil)

// ReadCreativePerformance implements service.CreativePerformanceReader for LinkedIn (#917): one Ad
// Analytics pivot=CREATIVE read of the campaign over the account monitor's trailing `days` window (or the caller's dates, #984),
// filtered by the campaign and its ad account (linkedin.Client.CampaignCreativePerformance), with
// the cost currency read the way the campaign metrics and audience reads name theirs.
//
// STRICTLY READ-ONLY: nothing is sent to LinkedIn but the read, nothing is written to the row. No
// deployment gate on the read itself, like the account monitor and metrics reads it sits beside;
// only the extra side reads wait for their flags, as on the monitor: reach (#931) for
// LINKEDIN_ADS_REACH_ENABLED and the member counts (#1008) for LINKEDIN_ADS_MEMBER_METRICS_ENABLED.
//
// PROVENANCE is ReadTargeting's: the stored id is validated verbatim, a row that does not record
// its creation account is refused (it could name another foundation's campaign on the shared LF
// credential), and the account the connection resolves to must be the recorded one — all before
// LinkedIn is read.
func (d *LinkedInDispatcher) ReadCreativePerformance(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, window model.ReadWindow) (*model.CampaignCreativePerformance, error) {
	const op = "read linkedin creative performance"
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
	var perf *linkedin.CreativePerformance
	if window.Custom() {
		perf, err = client.CampaignCreativePerformanceRange(ctx, accountID, campaign.PlatformCampaignID, window.Start, window.End)
	} else {
		perf, err = client.CampaignCreativePerformance(ctx, accountID, campaign.PlatformCampaignID, window.Days)
	}
	if err != nil {
		if linkedinConnectionDefect(err) {
			return nil, res.systemScoped(linkedinExpiry(fmt.Errorf("%s: %w", op, err)))
		}
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	out := &model.CampaignCreativePerformance{
		CampaignID:         campaign.ID,
		PlatformCampaignID: campaign.PlatformCampaignID,
		Platform:           platform,
		Days:               window.Days,
		WindowStart:        perf.WindowStart,
		WindowEnd:          perf.WindowEnd,
		ReadAt:             readAt,
		Creatives:          make([]model.CreativePerformance, 0, len(perf.Creatives)),
	}
	for _, c := range perf.Creatives {
		out.Creatives = append(out.Creatives, model.CreativePerformance{
			CreativeID:    c.CreativeID,
			Impressions:   c.Impressions,
			Clicks:        c.Clicks,
			Spend:         c.Spend,
			SpendMeasured: !c.SpendUnmeasured,
			Conversions:   c.Conversions,
			Leads:         c.Leads,
			LeadFormOpens: c.LeadFormOpens,
			Engagement:    engagementOrNil(c.Engagement),
		})
	}
	// Read only after the creatives answered, and never fails them: a failed read leaves the
	// currency absent, as on the metrics and audience reads (#821).
	out.Currency = linkedInCostCurrency(ctx, client, accountID, "creative performance")
	// The side reads are best-effort and last, after the currency, so each one's bounded wait
	// (#931) can delay only itself: they never fail the read and never leave the currency an
	// expired context.
	reach, members := linkedinReachEnabled(), linkedinMemberMetricsEnabled()
	if reach {
		client.FillCreativeReach(ctx, accountID, campaign.PlatformCampaignID, perf)
	}
	if members {
		client.FillCreativeMemberCounts(ctx, accountID, campaign.PlatformCampaignID, perf)
	}
	if reach || members {
		for i := range perf.Creatives {
			out.Creatives[i].Engagement = engagementOrNil(perf.Creatives[i].Engagement)
		}
	}
	return out, nil
}

// engagementOrNil returns a copy of e, or nil when nothing in it was measured (#931).
func engagementOrNil(e model.LinkedInEngagement) *model.LinkedInEngagement {
	if e.IsZero() {
		return nil
	}
	return &e
}
