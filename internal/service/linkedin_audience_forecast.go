// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// LinkedInAudienceForecaster is an OPTIONAL dispatcher capability: the audience size of the
// targeting a LinkedIn create would send (#985). Type-asserted like TargetingEntitySearcher.
//
// A successful call MUST return a non-nil result. called reports whether LinkedIn was actually
// contacted: false for every local refusal. A local refusal is a domain.PreflightRefusal whose
// message is the create's own sentence.
type LinkedInAudienceForecaster interface {
	ForecastLinkedInAudience(ctx context.Context, projectID string, platform model.Provider, q model.LinkedInAudienceForecastQuery) (res *model.LinkedInAudienceForecast, called bool, err error)
}

const opForecastLinkedInAudience = "forecast_linkedin_audience"

// linkedInAudienceForecastCallTimeout bounds the forecast: one request the create screen makes
// while the operator edits, like the typeahead's.
const linkedInAudienceForecastCallTimeout = 10 * time.Second

// ReadLinkedInAudienceForecast runs the forecast through the platform's dispatcher. A pure read;
// nothing is persisted.
func (o *Orchestrator) ReadLinkedInAudienceForecast(ctx context.Context, projectID string, platform model.Provider, q model.LinkedInAudienceForecastQuery) (*model.LinkedInAudienceForecast, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", ErrTargetingLookupUnsupported, platform)
	}
	f, ok := d.(LinkedInAudienceForecaster)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrTargetingLookupUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, linkedInAudienceForecastCallTimeout)
	defer cancel()
	start := time.Now()
	res, called, err := f.ForecastLinkedInAudience(callCtx, projectID, platform, q)
	// Recorded only when LinkedIn was reached: a local refusal sent nothing.
	if called {
		o.recordUpstream(ctx, platform, opForecastLinkedInAudience, start, err)
	}
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, fmt.Errorf("%s audience forecaster returned a nil result with no error", platform)
	}
	return res, nil
}

var linkedInAdsAudienceForecastLookup = accountDiscovery{
	provider:    model.ProviderLinkedInAds,
	displayName: "linkedin ads",
	notUsableRemedy: "check that it is active and that the stored credential is valid json " +
		"with access_token set",
	operation: "audience forecast",
}

// SetMarketingOpsChecker injects the global_marketing_ops checker; the container calls it. Nil (no
// NATS configured) leaves the forecast's ad segment targeting refused with 503, never admitted.
func (s *ConnectionService) SetMarketingOpsChecker(c MarketingOpsChecker) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.marketingOps = c
}

// linkedInForecastSegmentFacets are the targeting facets that name an ad segment on the LinkedIn ad
// account: the create gates them on global_marketing_ops (LinkedInMarketingOpsInputs).
var linkedInForecastSegmentFacets = []string{"audienceMatchingSegments", "dynamicSegments"}

// linkedInForecastSegmentInputs names, as LinkedInMarketingOpsInputs does for the create, every
// targeting.include clause and the exclude that set an ad segment facet. Any non-empty list counts.
func linkedInForecastSegmentInputs(t *conn.LinkedinTargetingUpdate) []string {
	var out []string
	for i, clause := range t.Include {
		for _, f := range linkedInForecastSegmentFacets {
			if len(clause[f]) > 0 {
				out = append(out, fmt.Sprintf("targeting.include[%d].%s", i, f))
			}
		}
	}
	for _, f := range linkedInForecastSegmentFacets {
		if len(t.Exclude[f]) > 0 {
			out = append(out, "targeting.exclude."+f)
		}
	}
	return out
}

// requireMarketingOpsForSegments is the create's fail-closed global_marketing_ops check
// (BriefService.requireGlobalMarketingOps) for the forecast's ad segment inputs: nil only on a
// definite grant; 503 with no checker, no authenticated username or a failed check; 403 on a
// definite denial. Ad segments are resources of the ad account, and the LF system account is the
// fallback of every project without its own, so without it one foundation's executive director
// could read the size of another's segment, alone or intersected with other targeting.
func (s *ConnectionService) requireMarketingOpsForSegments(ctx context.Context, projectSlug string, fields []string) error {
	named := strings.Join(fields, ", ")
	return s.requireGlobalMarketingOps(ctx, projectSlug, "forecast segment targeting", named,
		&conn.ConnServiceUnavailableError{Code: "503",
			Message: "could not verify the global_marketing_ops role that " + named + " requires; retry, or omit them"},
		&conn.ForbiddenError{Code: "403", Message: "ad segment targeting (audienceMatchingSegments, dynamicSegments) and a selected ad account (bid_pricing.ad_account_id) name " +
			"resources on the shared LinkedIn ad account and require the global_marketing_ops role on this project: " + named})
}

// requireGlobalMarketingOps is the connections service's one fail-closed global_marketing_ops
// check (BriefService.requireGlobalMarketingOps' twin): nil only on a definite grant; unavailable
// with no checker, no authenticated username or a failed check; forbidden on a definite denial.
// what and named are what the log lines say is being gated.
func (s *ConnectionService) requireGlobalMarketingOps(ctx context.Context, projectSlug, what, named string, unavailable, forbidden error) error {
	s.mu.RLock()
	checker := s.marketingOps
	s.mu.RUnlock()
	if checker == nil {
		slog.ErrorContext(ctx, "refusing "+what+": no marketing-ops checker is configured (NATS_URL empty?)",
			"project_id", projectSlug, "fields", named)
		return unavailable
	}
	actor := actorFromCtx(ctx)
	if actor == nil || actor.Username == "" {
		slog.ErrorContext(ctx, "refusing "+what+": the request carries no authenticated username",
			"project_id", projectSlug, "fields", named)
		return unavailable
	}
	ok, err := checker.IsGlobalMarketingOps(ctx, projectSlug, actor.Username)
	if err != nil {
		slog.ErrorContext(ctx, "refusing "+what+": the global_marketing_ops check failed",
			"project_id", projectSlug, "fields", named, "error", err)
		return unavailable
	}
	if !ok {
		slog.WarnContext(ctx, "refused "+what+" from a caller without global_marketing_ops",
			"project_id", projectSlug, "fields", named)
		return forbidden
	}
	return nil
}

// ForecastLinkedinAdsAudience answers how many LinkedIn members the targeting a create would send
// matches (#985), before anything is created.
//
// Gated on campaign_manager (the project-api gateway rule), like the create whose targeting it
// forecasts: it reveals only a rounded member count for targeting the same caller may already
// send in a create. Ad segment facets (audienceMatchingSegments, dynamicSegments) additionally need
// global_marketing_ops, checked before any credential is resolved, exactly as the create checks
// them (LinkedInMarketingOpsInputs). Off unless LINKEDIN_ADS_AUDIENCE_FORECAST_ENABLED is "true" (400, before any
// credential is resolved). A refusal of the targeting is the create's own pre-flight sentence. The
// reserved LF scope stays unaddressable.
func (s *ConnectionService) ForecastLinkedinAdsAudience(ctx context.Context, p *conn.ForecastLinkedinAdsAudiencePayload) (*conn.LinkedinAdsAudienceForecast, error) {
	if err := rejectSystemScope(p.ProjectID); err != nil {
		return nil, err
	}
	if os.Getenv(constants.EnvLinkedInAdsAudienceForecastEnabled) != "true" {
		return nil, &conn.BadRequestError{Code: "400", Message: "the linkedin audience forecast is disabled on this deployment (" +
			constants.EnvLinkedInAdsAudienceForecastEnabled + " is not \"true\"); ask an operator to enable it"}
	}
	// The suggested bid (#1005) has its own gate, checked before any credential is resolved: a
	// bid_pricing the deployment does not serve is refused, never dropped.
	if p.BidPricing != nil && os.Getenv(constants.EnvLinkedInAdsSuggestedBidEnabled) != "true" {
		return nil, &conn.BadRequestError{Code: "400", Message: "the linkedin suggested bid (bid_pricing) is disabled on this deployment (" +
			constants.EnvLinkedInAdsSuggestedBidEnabled + " is not \"true\"); omit bid_pricing, or ask an operator to enable it"}
	}
	// Re-applies the design's required targeting for a caller that bypasses the generated decoder.
	if p.Targeting == nil {
		return nil, &conn.BadRequestError{Code: "400", Message: "targeting is required"}
	}
	fields := linkedInForecastSegmentInputs(p.Targeting)
	// bid_pricing.ad_account_id (#1005) is the create's linkedInConfig.adAccountId: while account
	// selection is on it can name another foundation's granted account on the shared LF token, so
	// any non-empty value is ops-only, as LinkedInMarketingOpsInputs gates it on the create.
	if bp := p.BidPricing; bp != nil && bp.AdAccountID != nil && strings.TrimSpace(*bp.AdAccountID) != "" &&
		os.Getenv(constants.EnvLinkedInAdsAccountSelectionEnabled) == "true" {
		fields = append(fields, "bid_pricing.ad_account_id")
	}
	if len(fields) > 0 {
		if err := s.requireMarketingOpsForSegments(ctx, p.ProjectID, fields); err != nil {
			return nil, err
		}
	}
	q := model.LinkedInAudienceForecastQuery{
		GeoURNs:            p.GeoTargets,
		Include:            p.Targeting.Include,
		Exclude:            p.Targeting.Exclude,
		EmployerExclusions: p.EmployerExclusions,
	}
	if p.LocationFacet != nil {
		q.LocationFacet = *p.LocationFacet
	}
	if bp := p.BidPricing; bp != nil {
		q.BidPricing = linkedInBidPricingQuery(bp)
	}
	_, _, orch, err := s.resolveBackendWithOrch(linkedInAdsAudienceForecastLookup.label())
	if err != nil {
		return nil, err
	}
	res, rerr := orch.ReadLinkedInAudienceForecast(ctx, p.ProjectID, model.ProviderLinkedInAds, q)
	if rerr != nil {
		if msg, ok := domain.AsPreflightRefusal(rerr); ok {
			return nil, &conn.BadRequestError{Code: "400", Message: msg}
		}
		return nil, s.classifyTargetingLookupError(ctx, p.ProjectID, linkedInAdsAudienceForecastLookup, rerr)
	}
	out := &conn.LinkedinAdsAudienceForecast{BelowMinimum: res.BelowMinimum, MinimumAudience: linkedin.MinAudienceSize}
	if !res.BelowMinimum {
		count := res.AudienceCount
		out.AudienceCount = &count
	}
	if bp := res.BidPricing; bp != nil {
		out.BidPricing = &conn.LinkedinAdsBidPricing{
			AdAccountID:            bp.AccountID,
			CampaignType:           bp.CampaignType,
			BidType:                bp.BidType,
			ObjectiveType:          bp.ObjectiveType,
			OptimizationTargetType: bp.OptimizationTargetType,
			SuggestedBid:           linkedInAdsMoney(bp.SuggestedBidDefault),
			SuggestedBidMin:        linkedInAdsMoney(bp.SuggestedBidMin),
			SuggestedBidMax:        linkedInAdsMoney(bp.SuggestedBidMax),
			BidLimitMin:            linkedInAdsMoney(bp.BidLimitMin),
			BidLimitMax:            linkedInAdsMoney(bp.BidLimitMax),
			DailyBudgetDefault:     linkedInAdsMoney(bp.DailyBudgetDefault),
			DailyBudgetMin:         linkedInAdsMoney(bp.DailyBudgetMin),
			DailyBudgetMax:         linkedInAdsMoney(bp.DailyBudgetMax),
		}
	}
	return out, nil
}

// linkedInBidPricingQuery is the forecast's bid_pricing in linkedInConfig's words (#1005).
func linkedInBidPricingQuery(bp *conn.LinkedinAdsBidPricingRequest) *model.LinkedInBidPricingQuery {
	q := &model.LinkedInBidPricingQuery{Manual: bp.BiddingStrategy == "manual"}
	if bp.AdAccountID != nil {
		q.AdAccountID = *bp.AdAccountID
	}
	if bp.Format != nil {
		q.Format = *bp.Format
	}
	if bp.Objective != nil {
		q.Objective = *bp.Objective
	}
	if bp.AwarenessGoal != nil {
		q.AwarenessGoal = *bp.AwarenessGoal
	}
	q.DailyBudgetUSD = bp.DailyBudget
	return q
}

// linkedInAdsMoney copies one LinkedIn amount; nil (LinkedIn left it out) stays absent.
func linkedInAdsMoney(m *model.Money) *conn.LinkedinAdsMoney {
	if m == nil {
		return nil
	}
	return &conn.LinkedinAdsMoney{Amount: m.Amount, CurrencyCode: m.CurrencyCode}
}
