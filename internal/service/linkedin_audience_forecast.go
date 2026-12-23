// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"fmt"
	"os"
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

// ForecastLinkedinAdsAudience answers how many LinkedIn members the targeting a create would send
// matches (#985), before anything is created.
//
// Gated on campaign_manager (the project-api gateway rule), like the create whose targeting it
// forecasts: it reveals only a rounded member count for targeting the same caller may already
// send in a create. Off unless LINKEDIN_ADS_AUDIENCE_FORECAST_ENABLED is "true" (400, before any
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
	// Re-applies the design's required targeting for a caller that bypasses the generated decoder.
	if p.Targeting == nil {
		return nil, &conn.BadRequestError{Code: "400", Message: "targeting is required"}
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
	return out, nil
}
