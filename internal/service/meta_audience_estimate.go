// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// MetaAudienceEstimator is an OPTIONAL dispatcher capability: the estimated audience size of the ad
// set a Meta create would send (#1128). config is a create's envelope, {"metaConfig": …}. called is
// false when nothing was sent to the platform; a refusal is a domain.PreflightRefusal in the create's
// words.
type MetaAudienceEstimator interface {
	EstimateMetaAudience(ctx context.Context, projectID string, platform model.Provider, config json.RawMessage) (res *model.MetaAudienceEstimate, called bool, err error)
}

const opEstimateMetaAudience = "estimate_meta_audience"

// metaAudienceEstimateCallTimeout bounds the estimate and the create's validation reads before it.
const metaAudienceEstimateCallTimeout = 30 * time.Second

// ReadMetaAudienceEstimate runs the estimate through the platform's dispatcher.
func (o *Orchestrator) ReadMetaAudienceEstimate(ctx context.Context, projectID string, platform model.Provider, config json.RawMessage) (*model.MetaAudienceEstimate, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", ErrTargetingLookupUnsupported, platform)
	}
	e, ok := d.(MetaAudienceEstimator)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrTargetingLookupUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, metaAudienceEstimateCallTimeout)
	defer cancel()
	start := time.Now()
	res, called, err := e.EstimateMetaAudience(callCtx, projectID, platform, config)
	if called {
		// A refusal after a validation read (a retired interest, say) is an answer, not a Meta failure.
		upstreamErr := err
		if _, refused := domain.AsPreflightRefusal(err); refused {
			upstreamErr = nil
		}
		o.recordUpstream(ctx, platform, opEstimateMetaAudience, start, upstreamErr)
	}
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, fmt.Errorf("%s audience estimator returned a nil result with no error", platform)
	}
	return res, nil
}

// metaAdsAudienceEstimateLookup words this read's errors like the other Meta account lookups.
var metaAdsAudienceEstimateLookup = accountDiscovery{
	provider:        model.ProviderMetaAds,
	displayName:     "meta ads",
	notUsableRemedy: metaAdsCustomAudienceLookup.notUsableRemedy,
	operation:       "audience estimate",
}

// EstimateMetaAdsAudience implements estimate-meta-ads-audience (#1128). Gated on campaign_manager at
// the gateway, like the targeting search and the create; inputs that name a resource of the shared
// Meta account also need global_marketing_ops (MetaMarketingOpsInputs, the create's list), checked
// before any credential is resolved, or an executive director could size another foundation's audience.
func (s *ConnectionService) EstimateMetaAdsAudience(ctx context.Context, p *conn.EstimateMetaAdsAudiencePayload) (*conn.MetaAdsAudienceEstimate, error) {
	if err := rejectSystemScope(p.ProjectID); err != nil {
		return nil, err
	}
	if os.Getenv(constants.EnvMetaAudienceEstimateEnabled) != "true" {
		return nil, &conn.BadRequestError{Code: "400", Message: "the meta audience estimate is disabled on this deployment (" +
			constants.EnvMetaAudienceEstimateEnabled + " is not \"true\"); ask an operator to enable it"}
	}
	if _, ok := p.MetaConfig.(map[string]any); !ok {
		return nil, &conn.BadRequestError{Code: "400", Message: "metaConfig must be an object"}
	}
	config, err := json.Marshal(map[string]any{"metaConfig": p.MetaConfig})
	if err != nil {
		return nil, &conn.BadRequestError{Code: "400", Message: "metaConfig could not be read"}
	}
	if fields := MetaMarketingOpsInputs(config); len(fields) > 0 {
		named := strings.Join(fields, ", ")
		if err := s.requireGlobalMarketingOps(ctx, p.ProjectID, "audience estimate inputs", named,
			&conn.ConnServiceUnavailableError{Code: "503",
				Message: "could not verify the global_marketing_ops role that these metaConfig inputs require (" + named + "); retry, or omit them"},
			&conn.ForbiddenError{Code: "403", Message: metaMarketingOpsForbiddenMessage(fields)}); err != nil {
			return nil, err
		}
	}
	_, _, orch, err := s.resolveBackendWithOrch(metaAdsAudienceEstimateLookup.label())
	if err != nil {
		return nil, err
	}
	res, rerr := orch.ReadMetaAudienceEstimate(ctx, p.ProjectID, model.ProviderMetaAds, config)
	if rerr != nil {
		if msg, ok := domain.AsPreflightRefusal(rerr); ok {
			return nil, &conn.BadRequestError{Code: "400", Message: msg}
		}
		return nil, s.classifyTargetingLookupError(ctx, p.ProjectID, metaAdsAudienceEstimateLookup, rerr)
	}
	countries := res.Countries
	if countries == nil {
		countries = []string{}
	}
	return &conn.MetaAdsAudienceEstimate{AccountID: res.AccountID, Status: res.Status, AudienceSizeLowerBound: res.Lower,
		AudienceSizeUpperBound: res.Upper, Countries: countries}, nil
}
