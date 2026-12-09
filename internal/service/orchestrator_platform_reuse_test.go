// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"testing"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
)

// TestPlatformReuseFromResult pins the read side of the platform-reuse seam (#722) against the
// LinkedIn client's own result type, so a rename of either side's JSON tag breaks it.
func TestPlatformReuseFromResult(t *testing.T) {
	reused, err := json.Marshal(linkedin.CampaignResult{
		CampaignID:     "777",
		CampaignReused: true,
		ReusedCampaign: &linkedin.ReusedCampaign{Status: "paused", BudgetAmount: 500, BudgetType: "lifetime", CreatedAt: "2026-03-02T09:15:00Z"},
	})
	if err != nil {
		t.Fatal(err)
	}
	created, _ := json.Marshal(linkedin.CampaignResult{CampaignID: "778"})
	bare, _ := json.Marshal(linkedin.CampaignResult{CampaignID: "779", CampaignReused: true, ReusedCampaign: &linkedin.ReusedCampaign{}})
	for _, tc := range []struct {
		name       string
		result     json.RawMessage
		wantReused bool
		want       *reusedCampaignFacts
	}{
		{"a LinkedIn campaign found by name", reused, true, &reusedCampaignFacts{Status: "paused", BudgetAmount: 500, BudgetType: "lifetime", CreatedAt: "2026-03-02T09:15:00Z"}},
		{"found with nothing reported about it: still an (empty) object", bare, true, &reusedCampaignFacts{}},
		{"a LinkedIn campaign this run created", created, false, nil},
		{"another platform's blob", json.RawMessage(`{"hubspotUrl":"https://app.hubspot.com/x"}`), false, nil},
		{"malformed json", json.RawMessage(`{not json`), false, nil},
		{"no result", nil, false, nil},
	} {
		gotReused, got := platformReuseFromResult(tc.result)
		if gotReused != tc.wantReused || (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
			t.Errorf("%s: platformReuseFromResult = %v, %+v; want %v, %+v", tc.name, gotReused, got, tc.wantReused, tc.want)
		}
	}
}

// linkedInNameReuseDispatcher is a LinkedIn dispatch that runs and succeeds on a campaign the
// client found by name in the campaign group, the blob campaignFromLinkedIn writes for it.
type linkedInNameReuseDispatcher struct{}

func (linkedInNameReuseDispatcher) Dispatch(_ context.Context, _ *model.CampaignBrief, _ model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	blob, err := json.Marshal(linkedin.CampaignResult{
		Platform: "linkedin-ads", CampaignID: "777", CampaignReused: true,
		ReusedCampaign: &linkedin.ReusedCampaign{Status: "active", BudgetAmount: 1200, BudgetType: "daily"},
	})
	if err != nil {
		return nil, err
	}
	return &model.Campaign{PlatformCampaignID: "777", Status: "created", CampaignName: "n", Result: blob}, nil
}

// TestOrchestrator_PlatformNameReuseIsReportedReused: a fresh dispatch whose platform kept a
// same-name campaign is a reused result, not a created one (#722), and carries the platform's
// facts through GetJob's reused_campaign.
func TestOrchestrator_PlatformNameReuseIsReportedReused(t *testing.T) {
	jobs := newFakeJobRepo()
	orch := NewOrchestrator(&fakeCampaignRepo{}, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderLinkedInAds: linkedInNameReuseDispatcher{},
	})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, err := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderLinkedInAds}, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	j := waitForTerminal(t, jobs, id)
	if j.Status != model.JobSucceeded {
		t.Fatalf("status = %s, want succeeded", j.Status)
	}
	var stored []platformResult
	if err := json.Unmarshal(j.Result, &stored); err != nil || len(stored) != 1 {
		t.Fatalf("job result %s: %v", j.Result, err)
	}
	got := stored[0]
	if !got.OK || !got.Reused || got.CampaignID != "777" {
		t.Fatalf("result = %+v, want ok, reused, campaign 777", got)
	}
	want := reusedCampaignFacts{Status: "active", BudgetAmount: 1200, BudgetType: "daily"}
	if got.ReusedCampaign == nil || *got.ReusedCampaign != want {
		t.Errorf("reused_campaign = %+v, want %+v", got.ReusedCampaign, want)
	}

	s := getJobTestService(j)
	resp, err := s.GetJob(context.Background(), &briefs.GetJobPayload{ProjectID: "cncf", JobID: j.ID})
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	pr := resp.Result[0]
	if pr.Reused == nil || !*pr.Reused || pr.ReusedCampaign == nil {
		t.Fatalf("GetJob result = %+v, want reused with reused_campaign", pr)
	}
	rc := pr.ReusedCampaign
	if rc.Status == nil || *rc.Status != "active" || rc.BudgetAmount == nil || *rc.BudgetAmount != 1200 || rc.BudgetType == nil || *rc.BudgetType != "daily" || rc.CreatedAt != nil {
		t.Errorf("reused_campaign = %+v, want active, 1200 daily, no created_at", rc)
	}
}

func TestReusedCampaignResponse(t *testing.T) {
	if got := reusedCampaignResponse(nil); got != nil {
		t.Errorf("nil facts = %+v, want nil", got)
	}
	// Facts that all fall outside the contract still say the platform found the campaign: an empty object.
	if got := reusedCampaignResponse(&reusedCampaignFacts{BudgetAmount: 10, BudgetType: "weekly", CreatedAt: "yesterday"}); got == nil || got.Status != nil || got.BudgetAmount != nil || got.BudgetType != nil || got.CreatedAt != nil {
		t.Errorf("facts outside the contract = %+v, want an empty object", got)
	}
	got := reusedCampaignResponse(&reusedCampaignFacts{Status: "paused", BudgetAmount: 10, CreatedAt: "2026-03-02T09:15:00Z"})
	if got == nil || got.BudgetAmount != nil || got.BudgetType != nil || got.Status == nil || got.CreatedAt == nil {
		t.Errorf("budget without pacing = %+v, want status and created_at only", got)
	}
}

// TestOrchestrator_RowReuseKeepsThePlatformFacts: once a LinkedIn row's dispatch found its campaign
// by name, every later reuse of that row (the fast path and the claim conflict) returns the facts
// the platform reported then, since the row itself describes this service's record, not that older
// campaign (Copilot on #725).
func TestOrchestrator_RowReuseKeepsThePlatformFacts(t *testing.T) {
	blob, err := json.Marshal(linkedin.CampaignResult{
		Platform: "linkedin-ads", CampaignID: "777", CampaignReused: true,
		ReusedCampaign: &linkedin.ReusedCampaign{Status: "paused", BudgetAmount: 2500, BudgetType: "lifetime"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name          string
		byPlatformErr error
	}{
		{"fast path", nil},
		{"claim conflict", domain.ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jobs := newFakeJobRepo()
			camps := &fakeCampaignRepo{
				byPlatformErr: tc.byPlatformErr,
				existing: map[string]*model.Campaign{
					"b1|" + string(model.ProviderLinkedInAds): {ID: "existing-li", PlatformCampaignID: "777", Result: blob},
				},
			}
			disp := &countingDispatcher{}
			orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderLinkedInAds: disp})
			brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
			id, err := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderLinkedInAds}, nil)
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			j := waitForTerminal(t, jobs, id)
			var stored []platformResult
			if err := json.Unmarshal(j.Result, &stored); err != nil || len(stored) != 1 {
				t.Fatalf("job result %s: %v", j.Result, err)
			}
			want := reusedCampaignFacts{Status: "paused", BudgetAmount: 2500, BudgetType: "lifetime"}
			if got := stored[0]; !got.Reused || got.ReusedCampaign == nil || *got.ReusedCampaign != want {
				t.Errorf("result = %+v, want reused with %+v", got, want)
			}
			disp.mu.Lock()
			defer disp.mu.Unlock()
			if disp.calls != 0 {
				t.Errorf("Dispatch called %d times, want 0 (the row is reused)", disp.calls)
			}
		})
	}
}
