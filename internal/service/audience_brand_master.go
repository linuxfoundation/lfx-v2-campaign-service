// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"

	explore "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_audience_builder"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/audience"
)

// ---------------------------------------------------------------------------
// Brand master list handlers
//
// The custom builder's mailability gate when the brand's master was not found:
// the portal's standing masters to pick from, and a plan-then-create of the
// brand's own. Mapping only, like the custom handlers.
// ---------------------------------------------------------------------------

func (s *AudienceExploreService) ListAudienceMasterLists(ctx context.Context, p *explore.ListAudienceMasterListsPayload) (*explore.ListAudienceMasterListsResult, error) {
	explorer, err := s.ready()
	if err != nil {
		return nil, err
	}
	rows, lerr := explorer.MasterLists(ctx, p.ProjectID)
	if lerr != nil {
		return nil, audienceExploreErr(ctx, "list audience master lists", p.ProjectID, lerr)
	}
	res := &explore.ListAudienceMasterListsResult{Lists: make([]*explore.AudienceListSearchResult, 0, len(rows))}
	for i := range rows {
		res.Lists = append(res.Lists, listSearchResult(&rows[i]))
	}
	return res, nil
}

func (s *AudienceExploreService) PlanAudienceBrandMaster(ctx context.Context, p *explore.PlanAudienceBrandMasterPayload) (*explore.AudienceBrandMasterPlan, error) {
	explorer, err := s.ready()
	if err != nil {
		return nil, err
	}
	plan, perr := explorer.PlanBrandMaster(ctx, p.ProjectID, p.Brand)
	if perr != nil {
		return nil, customErr(ctx, "plan audience brand master", p.ProjectID, perr)
	}
	return brandMasterPlanResult(plan), nil
}

func (s *AudienceExploreService) CreateAudienceBrandMaster(ctx context.Context, p *explore.CreateAudienceBrandMasterPayload) (*explore.AudienceBrandMasterResult, error) {
	explorer, err := s.ready()
	if err != nil {
		return nil, err
	}
	out, cerr := explorer.CreateBrandMaster(ctx, p.ProjectID, p.Brand)
	if cerr != nil {
		var partial *audience.ComposePartialError
		if errors.As(cerr, &partial) {
			return nil, composeErr(ctx, p.ProjectID, cerr)
		}
		return nil, customErr(ctx, "create audience brand master", p.ProjectID, cerr)
	}
	return &explore.AudienceBrandMasterResult{
		List:    listSearchResult(&out.List),
		Created: out.Created,
		Plan:    brandMasterPlanResult(&out.Plan),
	}, nil
}

func brandMasterPlanResult(plan *audience.BrandMasterPlan) *explore.AudienceBrandMasterPlan {
	res := &explore.AudienceBrandMasterPlan{
		Brand:      plan.Brand,
		Name:       plan.Name,
		Existing:   listSearchResult(plan.Existing),
		Components: make([]*explore.AudienceBrandMasterComponent, 0, len(plan.Components)),
		Ready:      plan.Ready(),
	}
	for _, c := range plan.Components {
		res.Components = append(res.Components, &explore.AudienceBrandMasterComponent{
			Role: string(c.Role), Required: c.Required, Probe: c.Probe, List: listSearchResult(c.List),
		})
	}
	return res
}
