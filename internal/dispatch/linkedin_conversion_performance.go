// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
)

var _ service.ConversionPerformanceReader = (*LinkedInDispatcher)(nil)

// linkedInConversionRuleNamesTimeout bounds the best-effort rule-name read, the currency read's
// bound (linkedInCostCurrencyTimeout). A var only so a test can shorten it.
var linkedInConversionRuleNamesTimeout = 3 * time.Second

// ReadConversionPerformance implements service.ConversionPerformanceReader for LinkedIn (#938): one
// Ad Analytics pivot=CONVERSION read of the campaign over the account monitor's trailing `days` (or the caller's dates, #984)
// window, filtered by the campaign and its ad account (linkedin.Client.CampaignConversionPerformance),
// then two best-effort reads that never fail it: the rules' names from the account's conversion
// rules (the picker's ListConversionRules) and the value's currency.
//
// STRICTLY READ-ONLY, with ReadCreativePerformance's provenance guards, all before LinkedIn is read:
// the stored id is validated verbatim, a row that does not record its creation account is refused,
// and the account the connection resolves to must be the recorded one.
func (d *LinkedInDispatcher) ReadConversionPerformance(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, window model.ReadWindow) (*model.CampaignConversionPerformance, error) {
	const op = "read linkedin conversion performance"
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
	var perf *linkedin.ConversionPerformance
	if window.Custom() {
		perf, err = client.CampaignConversionPerformanceRange(ctx, accountID, campaign.PlatformCampaignID, window.Start, window.End)
	} else {
		perf, err = client.CampaignConversionPerformance(ctx, accountID, campaign.PlatformCampaignID, window.Days)
	}
	if err != nil {
		if linkedinConnectionDefect(err) {
			return nil, res.systemScoped(linkedinExpiry(fmt.Errorf("%s: %w", op, err)))
		}
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	out := &model.CampaignConversionPerformance{
		CampaignID:         campaign.ID,
		PlatformCampaignID: campaign.PlatformCampaignID,
		Platform:           platform,
		Days:               window.Days,
		WindowStart:        perf.WindowStart,
		WindowEnd:          perf.WindowEnd,
		ReadAt:             readAt,
		Rules:              make([]model.ConversionRulePerformance, 0, len(perf.Rules)),
	}
	if len(perf.Rules) == 0 {
		// Nothing to name or price: no further call.
		return out, nil
	}
	names := linkedInConversionRuleNames(ctx, client)
	for _, r := range perf.Rules {
		out.Rules = append(out.Rules, model.ConversionRulePerformance{
			RuleID:               r.RuleID,
			RuleName:             names[r.RuleID],
			Conversions:          r.Conversions,
			PostClickConversions: r.PostClickConversions,
			PostViewConversions:  r.PostViewConversions,
			Value:                r.Value,
		})
	}
	// After the rules answered, and never fails them (#821's rule).
	out.Currency = linkedInCostCurrency(ctx, client, accountID, "conversion performance")
	return out, nil
}

// linkedInConversionRuleNames maps the ad account's conversion rule ids to their names, from the
// account-scoped list the create picker reads (one page for an event team's account). Best-effort:
// a failed or slow read returns nil, and every rule is then published without a name. A rule the
// list does not hold (another account's, or deleted) has no name either. The error is logged by
// class only, never naming the account.
func linkedInConversionRuleNames(ctx context.Context, client *linkedin.Client) map[string]string {
	cctx, cancel := context.WithTimeout(ctx, linkedInConversionRuleNamesTimeout)
	defer cancel()
	rules, err := client.ListConversionRules(cctx)
	if err != nil {
		slog.WarnContext(ctx, "linkedin conversion rules read failed; conversion performance published without rule names",
			"error", err.Error())
		return nil
	}
	names := make(map[string]string, len(rules))
	for _, r := range rules {
		if r.Name != "" {
			names[r.ID] = r.Name
		}
	}
	return names
}
