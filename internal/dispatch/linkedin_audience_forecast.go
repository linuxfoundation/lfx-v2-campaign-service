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
	res, creds, err := d.resolveLinkedInDiscoveryCredentials(ctx, projectID, platform)
	if err != nil {
		return nil, false, err
	}
	client := d.cachedLinkedInClient(projectID, platform, res, creds, strings.TrimSpace(res.accountID))
	count, err := client.AudienceCount(ctx, criteria)
	if err != nil {
		return nil, true, linkedInLookupError("forecast linkedin audience", res, err)
	}
	return &model.LinkedInAudienceForecast{AudienceCount: count.Total, BelowMinimum: count.BelowMinimum}, true, nil
}
