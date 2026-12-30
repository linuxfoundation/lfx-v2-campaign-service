// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

func (d *countingDispatcher) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls
}

// TestOrchestrator_RequireFreshRefusesAnotherRequestsCampaign: with RequireFresh, a campaign this
// job did not create is a failure on every path that reuses or skips, found by the first read or
// only when the claim loses. The same slots without it keep answering with a success.
func TestOrchestrator_RequireFreshRefusesAnotherRequestsCampaign(t *testing.T) {
	const url = "https://app.hubspot.com/email/1/edit/999"
	done := &model.Campaign{ID: "row-1", PlatformCampaignID: "999", Status: "created", Result: json.RawMessage(`{"hubspotUrl":"` + url + `"}`)}
	inFlight := &model.Campaign{ID: "row-1", Status: model.CampaignStatusPending}
	for _, tc := range []struct {
		name       string
		row        *model.Campaign
		readErr    error
		wantReused bool
		wantError  string
	}{
		{"finished, seen by the read", done, nil, true, "already created this brief's campaign"},
		{"finished, seen by the claim", done, domain.ErrNotFound, true, "already created this brief's campaign"},
		{"in flight, seen by the read", inFlight, nil, false, "is creating this brief's campaign"},
		{"in flight, seen by the claim", inFlight, domain.ErrNotFound, false, "is creating this brief's campaign"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(fresh bool) (*model.CampaignJob, platformResult, int) {
				row := *tc.row
				camps := &fakeCampaignRepo{byPlatformErr: tc.readErr,
					existing: map[string]*model.Campaign{legacySlotKey("b1", model.ProviderHubSpot): &row}}
				jobs, disp := newFakeJobRepo(), &countingDispatcher{}
				orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderHubSpot: disp})
				id, err := orch.StartWithOptions(context.Background(), &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}, 0,
					[]model.Provider{model.ProviderHubSpot}, nil, StartOptions{RequireFresh: fresh})
				require.NoError(t, err)
				j := waitForTerminal(t, jobs, id)
				var stored []platformResult
				require.NoError(t, json.Unmarshal(j.Result, &stored))
				require.Len(t, stored, 1)
				return j, stored[0], disp.count()
			}

			j, res, calls := run(true)
			assert.Equal(t, model.JobFailed, j.Status)
			assert.False(t, res.OK)
			assert.False(t, res.Skipped, "a skip would leave the job succeeded")
			assert.Equal(t, tc.wantReused, res.Reused)
			assert.Contains(t, res.Error, tc.wantError)
			if tc.wantReused {
				assert.Equal(t, "999", res.CampaignID)
				assert.Equal(t, url, res.HubspotURL, "the caller can open the draft that got there first")
			}
			assert.Zero(t, calls, "nothing may be created beside it")

			plain, _, _ := run(false)
			assert.Equal(t, model.JobSucceeded, plain.Status, "an ordinary repeat create is unchanged")
		})
	}
}

// TestOrchestrator_RequireFreshCreatesOnAnEmptySlot: the option refuses other requests' campaigns,
// not its own.
func TestOrchestrator_RequireFreshCreatesOnAnEmptySlot(t *testing.T) {
	jobs, disp := newFakeJobRepo(), &countingDispatcher{}
	orch := NewOrchestrator(&fakeCampaignRepo{}, jobs, map[model.Provider]PlatformDispatcher{model.ProviderHubSpot: disp})
	id, err := orch.StartWithOptions(context.Background(), &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}, 0,
		[]model.Provider{model.ProviderHubSpot}, nil, StartOptions{RequireFresh: true})
	require.NoError(t, err)
	assert.Equal(t, model.JobSucceeded, waitForTerminal(t, jobs, id).Status)
	assert.Equal(t, 1, disp.count())
}

// TestOrchestrator_RequireFreshDoesNotResumeARetainedPartial: the partial was created from the
// earlier request's config, so finishing it would not be this request's campaign.
func TestOrchestrator_RequireFreshDoesNotResumeARetainedPartial(t *testing.T) {
	camps := resumeRetryRepo(retainedDisplayPartial(), resumeRetryPriorJob)
	disp := &resumeRetryDispatcher{resumes: true, found: resumeRetryCampaignID, result: resumedDisplayCampaign}
	jobs := newFakeJobRepo()
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderGoogleAds: disp})
	id, err := orch.StartWithOptions(context.Background(), &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}, 0,
		[]model.Provider{model.ProviderGoogleAds}, resumeRetryConfig, StartOptions{RequireFresh: true})
	require.NoError(t, err)
	j := waitForTerminal(t, jobs, id)
	assert.Equal(t, model.JobFailed, j.Status)
	assert.Contains(t, string(j.Result), "reconciliation required")
	disp.mu.Lock()
	defer disp.mu.Unlock()
	assert.Zero(t, disp.calls)
}

// TestStageEmailConfig_ADraftCreatedMidStageFailsTheJob: an ordinary create that lands after stage's
// existing-draft check must not have its draft reported as this configuration's (#783).
func TestStageEmailConfig_ADraftCreatedMidStageFailsTheJob(t *testing.T) {
	h := newConfigHarness(t, model.DeliveryNewsletter)
	h.readyConfig(t)
	v := h.validate(t)
	require.True(t, v.OK, "blocking: %v", v.Blocking)
	ctx := ctxWithActor(&model.Actor{Username: "approver"})
	approved, err := h.svc.ApproveEmailConfiguration(ctx, &briefs.ApproveEmailConfigurationPayload{ProjectID: cfgProject, BriefID: cfgBrief, ConfigVersion: v.Configuration.Version})
	require.NoError(t, err)

	_, camps, jobs, _, _ := h.svc.ready()
	h.audiences.during = func() {
		fake := camps.(*fakeCampaignRepo)
		fake.mu.Lock()
		defer fake.mu.Unlock()
		fake.existing = map[string]*model.Campaign{legacySlotKey(cfgBrief, model.ProviderHubSpot): {
			ID: "camp-1", ProjectID: cfgProject, BriefID: cfgBrief, Platform: model.ProviderHubSpot, PlatformCampaignID: "999", Status: "created"}}
	}
	staged, err := h.svc.StageEmailConfiguration(ctx, &briefs.StageEmailConfigurationPayload{ProjectID: cfgProject, BriefID: cfgBrief, ConfigVersion: approved.Version})
	require.NoError(t, err)

	j := waitForTerminal(t, jobs.(*fakeJobRepo), staged.JobID)
	assert.Equal(t, model.JobFailed, j.Status)
	assert.Contains(t, string(j.Result), "none of this request's settings were applied")
}
