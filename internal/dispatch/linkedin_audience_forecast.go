// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"fmt"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
)

// ForecastLinkedInAudience implements service.LinkedInAudienceForecaster (#985): how many LinkedIn
// members the targeting a create would send matches, before anything is created.
//
// The targeting is checked by the create's own pre-flight, so the forecast refuses it exactly as
// the create does, with the same sentence: linkedinTargeting (the LINKEDIN_ADS_TARGETING_ENABLED
// gate, the create-only facets gate, then linkedin.ValidateCreateTargeting with the same employer
// exclusions) and linkedin.ValidateLocationFacet. The geo URNs follow the targeting update's rule
// (linkedin.ValidateForecastGeoURNs), at least the create's. Every refusal is a PreflightRefusal returned before credentials
// are resolved, with called false. The criteria are then rendered by the create's builder, with
// the create's en_US interface locale (linkedin.ForecastTargetingCriteria), and sent in one
// audienceCounts call.
//
// Credentials resolve as for the typeahead (resolveLinkedInDiscoveryCredentials): the create's
// resolution, without requiring a selected ad account, which audienceCounts does not take.
//
// With q.BidPricing (#1005) the forecast also asks for the suggested bid of the campaign the
// create would make: linkedin.PrepareBidPricing decides the pricing request with the create's
// bidding rules (its refusals are PreflightRefusals too, before credentials), and the account is
// the create's (linkedInConfig.adAccountId through selectLinkedInAccount, else the connection's,
// which must then be selected). One adBudgetPricing call follows the count, with the same criteria.
func (d *LinkedInDispatcher) ForecastLinkedInAudience(ctx context.Context, projectID string, platform model.Provider, q model.LinkedInAudienceForecastQuery) (_ *model.LinkedInAudienceForecast, called bool, _ error) {
	cfg := linkedinConfig{
		Targeting:          &linkedin.Targeting{Include: q.Include, Exclude: q.Exclude},
		EmployerExclusions: q.EmployerExclusions,
		LocationFacet:      q.LocationFacet,
	}
	if len(q.Include) == 0 && len(q.Exclude) == 0 {
		return nil, false, domain.WrapPreflightRefusal(fmt.Errorf("%w: targeting is required: the forecast covers a create that sends linkedInConfig.targeting", linkedin.ErrAudienceForecastInvalid))
	}
	targeting, err := linkedinTargeting(cfg)
	if err != nil {
		return nil, false, err
	}
	locationFacet, err := linkedin.ValidateLocationFacet(cfg.LocationFacet)
	if err != nil {
		return nil, false, domain.WrapPreflightRefusal(err)
	}
	geoURNs, err := linkedin.ValidateForecastGeoURNs(q.GeoURNs)
	if err != nil {
		return nil, false, domain.WrapPreflightRefusal(err)
	}
	criteria, err := linkedin.ForecastTargetingCriteria(targeting, geoURNs, cfg.EmployerExclusions, locationFacet)
	if err != nil {
		return nil, false, domain.WrapPreflightRefusal(err)
	}
	var pricing *linkedin.BidPricingQuery
	if bp := q.BidPricing; bp != nil {
		objective, oerr := linkedinPricingObjective(bp.Objective)
		if oerr != nil {
			return nil, false, oerr
		}
		pq, perr := linkedin.PrepareBidPricing(linkedin.BidPricingInput{
			Format: bp.Format, Objective: objective, AwarenessGoal: bp.AwarenessGoal, Manual: bp.Manual, DailyBudgetUSD: bp.DailyBudgetUSD,
		})
		if perr != nil {
			return nil, false, perr
		}
		pricing = &pq
	}
	res, creds, err := d.resolveLinkedInDiscoveryCredentials(ctx, projectID, platform)
	if err != nil {
		return nil, false, err
	}
	if pricing != nil {
		// The create's account: adAccountId (a grant, with account selection on) or the connection's.
		if res, err = selectLinkedInAccount(res, q.BidPricing.AdAccountID); err != nil {
			return nil, false, err
		}
		if strings.TrimSpace(res.accountID) == "" {
			return nil, false, res.systemScoped(fmt.Errorf("%w: %w: linkedin connection for project %s has no account id, which the suggested bid is priced on",
				domain.ErrConnectionNotUsable, domain.ErrAccountNotSelected, projectID))
		}
		// A malformed stored account is the connection's defect, refused before the count is sent,
		// as createLookupClient refuses it.
		if !linkedin.ValidAccountID(strings.TrimSpace(res.accountID)) {
			return nil, false, linkedinAccountIDUnusable(res, projectID, "linkedin bid pricing")
		}
	}
	accountID := strings.TrimSpace(res.accountID)
	client := d.cachedLinkedInClient(projectID, platform, res, creds, accountID)
	count, err := client.AudienceCount(ctx, criteria)
	if err != nil {
		return nil, true, linkedInLookupError("forecast linkedin audience", res, err)
	}
	out := &model.LinkedInAudienceForecast{AudienceCount: count.Total, BelowMinimum: count.BelowMinimum}
	if pricing == nil {
		return out, true, nil
	}
	price, err := client.BidPricing(ctx, accountID, criteria, *pricing)
	if err != nil {
		return nil, true, linkedInLookupError("price linkedin bid", res, err)
	}
	out.BidPricing = &model.LinkedInBidPricing{
		AccountID:              accountID,
		CampaignType:           pricing.CampaignType,
		BidType:                pricing.BidType,
		ObjectiveType:          pricing.ObjectiveType,
		OptimizationTargetType: pricing.OptimizationTargetType,
		SuggestedBidDefault:    modelMoney(price.SuggestedBidDefault),
		SuggestedBidMin:        modelMoney(price.SuggestedBidMin),
		SuggestedBidMax:        modelMoney(price.SuggestedBidMax),
		BidLimitMin:            modelMoney(price.BidLimitMin),
		BidLimitMax:            modelMoney(price.BidLimitMax),
		DailyBudgetDefault:     modelMoney(price.DailyBudgetDefault),
		DailyBudgetMin:         modelMoney(price.DailyBudgetMin),
		DailyBudgetMax:         modelMoney(price.DailyBudgetMax),
	}
	return out, true, nil
}

// linkedinPricingObjective maps linkedInConfig.objective to the objectiveType the create's bidding
// decision takes ("" lets the strategy decide). The create's feature gates and its conversions
// requirement are not applied: they guard what a create sends, and pricing sends nothing.
func linkedinPricingObjective(objective string) (string, error) {
	switch objective {
	case "":
		return "", nil
	case linkedinObjectiveTraffic:
		return linkedin.ObjectiveWebsiteVisit, nil
	case linkedinObjectiveConversions:
		return linkedin.ObjectiveWebsiteConversion, nil
	case linkedinObjectiveLeadGeneration:
		return linkedin.ObjectiveLeadGeneration, nil
	case linkedinObjectiveEngagement:
		return linkedin.ObjectiveEngagement, nil
	case linkedinObjectiveBrandAwareness:
		return linkedin.ObjectiveBrandAwareness, nil
	case linkedinObjectiveVideoViews:
		return linkedin.ObjectiveVideoView, nil
	}
	return "", domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.objective must be \"traffic\", \"conversions\", \"lead_generation\", \"engagement\", \"brand_awareness\" or \"video_views\"", domain.ErrCreateConfigInvalid))
}

// modelMoney copies one LinkedIn amount; nil stays nil.
func modelMoney(m *linkedin.Money) *model.Money {
	if m == nil {
		return nil
	}
	return &model.Money{Amount: m.Amount, CurrencyCode: m.CurrencyCode}
}
