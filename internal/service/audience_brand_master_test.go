// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"testing"

	explore "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_audience_builder"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/audience"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// brandMasterExplorer implements only the brand master methods.
type brandMasterExplorer struct {
	AudienceExplorer

	brand   string
	lists   []audience.ListRow
	plan    *audience.BrandMasterPlan
	outcome *audience.BrandMasterOutcome
	err     error
}

func (f *brandMasterExplorer) MasterLists(context.Context, string) ([]audience.ListRow, error) {
	return f.lists, f.err
}

func (f *brandMasterExplorer) PlanBrandMaster(_ context.Context, _ string, brand string) (*audience.BrandMasterPlan, error) {
	f.brand = brand
	return f.plan, f.err
}

func (f *brandMasterExplorer) CreateBrandMaster(_ context.Context, _ string, brand string) (*audience.BrandMasterOutcome, error) {
	f.brand = brand
	return f.outcome, f.err
}

func cncfPlan() *audience.BrandMasterPlan {
	return &audience.BrandMasterPlan{Brand: "CNCF", Name: "26Q4 - CNCF - Master-list", Components: []audience.BrandMasterComponentRow{
		{Role: audience.BrandMasterOptIn, Required: true, Probe: "Opt-In Contacts For LF newsletter or LF Events or CNCF",
			List: &audience.ListRow{ListID: "26728", Name: "26Q1 - Opt-In Contacts For LF newsletter or LF Events or CNCF", HubSpotURL: "https://app.hubspot.com/x/26728"}},
		{Role: audience.BrandMasterEducation, Probe: "All Education Enrolled"},
	}}
}

func TestListAudienceMasterLists_MapsTheRows(t *testing.T) {
	size := int64(2500000)
	f := &brandMasterExplorer{lists: []audience.ListRow{{ListID: "26716", Name: "26Q2 - The Linux Foundation - Master-list", Size: &size, HubSpotURL: "https://app.hubspot.com/x/26716"}}}

	res, err := NewAudienceExploreService(f).ListAudienceMasterLists(context.Background(), &explore.ListAudienceMasterListsPayload{ProjectID: "proj-1"})
	require.NoError(t, err)
	require.Len(t, res.Lists, 1)
	assert.Equal(t, "26716", res.Lists[0].ListID)
	assert.Equal(t, &size, res.Lists[0].Size)
	assert.Equal(t, "https://app.hubspot.com/x/26716", res.Lists[0].HubspotURL)
}

func TestPlanAudienceBrandMaster_MapsThePlanAndItsReadiness(t *testing.T) {
	f := &brandMasterExplorer{plan: cncfPlan()}

	res, err := NewAudienceExploreService(f).PlanAudienceBrandMaster(context.Background(), &explore.PlanAudienceBrandMasterPayload{ProjectID: "proj-1", Brand: "CNCF"})
	require.NoError(t, err)
	assert.Equal(t, "CNCF", f.brand)
	assert.Equal(t, "26Q4 - CNCF - Master-list", res.Name)
	assert.True(t, res.Ready, "the optional education list may be missing")
	assert.Nil(t, res.Existing)
	require.Len(t, res.Components, 2)
	assert.Equal(t, "opt-in", res.Components[0].Role)
	assert.True(t, res.Components[0].Required)
	require.NotNil(t, res.Components[0].List)
	assert.Equal(t, "26728", res.Components[0].List.ListID)
	assert.Equal(t, "education", res.Components[1].Role)
	assert.Nil(t, res.Components[1].List)
	assert.Equal(t, "All Education Enrolled", res.Components[1].Probe)
}

func TestCreateAudienceBrandMaster_MapsTheOutcomeAndTheRefusals(t *testing.T) {
	plan := cncfPlan()
	f := &brandMasterExplorer{outcome: &audience.BrandMasterOutcome{
		List: audience.ListRow{ListID: "7777", Name: plan.Name, HubSpotURL: "https://app.hubspot.com/x/7777"}, Created: true, Plan: *plan,
	}}

	res, err := NewAudienceExploreService(f).CreateAudienceBrandMaster(context.Background(), &explore.CreateAudienceBrandMasterPayload{ProjectID: "proj-1", Brand: "CNCF"})
	require.NoError(t, err)
	assert.True(t, res.Created)
	assert.Equal(t, "7777", res.List.ListID)
	assert.Equal(t, "26Q4 - CNCF - Master-list", res.Plan.Name)
	require.Len(t, res.Plan.Components, 2, "the result says what the master was built from")
	assert.Equal(t, "26728", res.Plan.Components[0].List.ListID)

	// No opt-in list: the explorer's reason reaches the operator as a 400.
	refused := &brandMasterExplorer{err: errors.New(audience.ErrInvalidRequest.Error() + ": gRPC has no master list to build from")}
	refused.err = errors.Join(audience.ErrInvalidRequest, refused.err)
	_, err = NewAudienceExploreService(refused).CreateAudienceBrandMaster(context.Background(), &explore.CreateAudienceBrandMasterPayload{ProjectID: "proj-1", Brand: "gRPC"})
	var bad *explore.BadRequestError
	require.ErrorAs(t, err, &bad)

	// An unconfirmed create is the partial the UI must not retry.
	partial := &brandMasterExplorer{err: &audience.ComposePartialError{MasterName: "26Q4 - CNCF - Master-list", Err: errors.New("unconfirmed")}}
	_, err = NewAudienceExploreService(partial).CreateAudienceBrandMaster(context.Background(), &explore.CreateAudienceBrandMasterPayload{ProjectID: "proj-1", Brand: "CNCF"})
	var out *explore.AudienceComposePartialError
	require.ErrorAs(t, err, &out)
	assert.Equal(t, "26Q4 - CNCF - Master-list", derefStr(out.MasterName))
}
