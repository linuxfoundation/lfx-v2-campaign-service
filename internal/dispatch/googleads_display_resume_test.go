// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// #839 behind GOOGLE_ADS_DISPLAY_RESUME_ENABLED: the flag reaches the Display create, which reads
// the existing campaign's ad groups only when it is exactly "true". The resume itself, and every
// refusal, is pinned in internal/platform/googleads/display_resume_test.go; a Display ad needs
// real image bytes, which the fetch's dial guard keeps out of this package (see
// googleads_display_wiring_test.go). Here the account holds the brief's campaign with no ad
// group, so the resume, when it runs, refuses, and the create answers campaign_name_taken either
// way: what differs is whether the ad groups were read.
func TestGoogleAds_DisplayResumeFlagReachesTheCreate(t *testing.T) {
	const campaignID = "24433950855"
	for _, tc := range []struct {
		env    string
		resume bool
	}{{"true", true}, {"", false}, {"false", false}, {"TRUE", false}, {"1", false}} {
		t.Run("env="+tc.env, func(t *testing.T) {
			t.Setenv(constants.EnvGoogleAdsDisplayResumeEnabled, tc.env)
			wire := &googleWire{}
			// The name the lookup asked for, which the settings read reports back.
			var name string
			wire.search = func(body string) string {
				var req struct {
					Query string `json:"query"`
				}
				_ = json.Unmarshal([]byte(body), &req)
				q := req.Query
				switch {
				case strings.Contains(q, "FROM campaign WHERE campaign.name = '"):
					name = q[strings.Index(q, "campaign.name = '")+len("campaign.name = '"):]
					name = name[:strings.Index(name, "' AND")]
					row, _ := json.Marshal(map[string]any{"campaign": map[string]any{
						"resourceName": "customers/1234567890/campaigns/" + campaignID,
						"id":           campaignID, "name": name, "status": "PAUSED",
					}})
					return `{"results":[` + string(row) + `]}`
				case strings.Contains(q, "FROM campaign WHERE campaign.id = "+campaignID):
					return `{"results":[{"campaign":{"resourceName":"customers/1234567890/campaigns/` + campaignID + `","id":"` + campaignID +
						`","name":` + jsonString(name) + `,"status":"PAUSED","advertisingChannelType":"DISPLAY"},"campaignBudget":{"id":"16006171193","amountMicros":"50000000","period":"DAILY","deliveryMethod":"STANDARD","explicitlyShared":false}}]}`
				}
				return `{"results":[]}`
			}
			d := wire.dispatcher(t)
			_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds,
				json.RawMessage(`{"googleAdsConfig":{"budget":50,"channel":"display"}}`))
			if outcome, _ := domain.UpstreamCreateOutcome(err); outcome != domain.CreateOutcomeCampaignNameTaken {
				t.Fatalf("Dispatch err = %v (outcome %q), want campaign_name_taken", err, outcome)
			}
			wire.mu.Lock()
			defer wire.mu.Unlock()
			read := false
			for _, s := range wire.searches {
				if strings.Contains(s, "FROM ad_group WHERE") {
					read = true
				}
			}
			if read != tc.resume {
				t.Errorf("ad groups read = %v, want %v with %s=%q", read, tc.resume, constants.EnvGoogleAdsDisplayResumeEnabled, tc.env)
			}
			if len(wire.budgetNames) != 0 || len(wire.campaignNames) != 0 || len(wire.adGroupNames) != 0 {
				t.Errorf("writes: budgets %q campaigns %q ad groups %q, want none", wire.budgetNames, wire.campaignNames, wire.adGroupNames)
			}
		})
	}
}

// #898: only with the flag exactly "true", only for a Display config and only for a pending row
// holding a campaign id may a plain retry take over a retained partial. Anything else keeps
// "reconciliation required".
func TestGoogleAds_ResumesRetainedPartialOnlyForADisplayRowWithTheFlagOn(t *testing.T) {
	display := json.RawMessage(`{"googleAdsConfig":{"budget":50,"channel":"display"}}`)
	row := func() *model.Campaign {
		return &model.Campaign{Status: model.CampaignStatusPending, PlatformCampaignID: "24433950855"}
	}
	d := &GoogleAdsDispatcher{}
	for _, tc := range []struct {
		name   string
		env    string
		config json.RawMessage
		edit   func(*model.Campaign)
		want   bool
	}{
		{name: "on", env: "true", config: display, want: true},
		{name: "unset", env: "", config: display},
		{name: "false", env: "false", config: display},
		{name: "TRUE", env: "TRUE", config: display},
		{name: "search", env: "true", config: json.RawMessage(`{"googleAdsConfig":{"channel":"search"}}`)},
		{name: "demand gen", env: "true", config: json.RawMessage(`{"googleAdsConfig":{"channel":"demand_gen"}}`)},
		{name: "undecodable", env: "true", config: json.RawMessage(`{`)},
		{name: "no campaign id", env: "true", config: display, edit: func(c *model.Campaign) { c.PlatformCampaignID = "" }},
		{name: "unconfirmed", env: "true", config: display, edit: func(c *model.Campaign) { c.Status = model.CampaignStatusUnconfirmed }},
		{name: "created", env: "true", config: display, edit: func(c *model.Campaign) { c.Status = model.CampaignStatusCreated }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvGoogleAdsDisplayResumeEnabled, tc.env)
			c := row()
			if tc.edit != nil {
				tc.edit(c)
			}
			if got := d.ResumesRetainedPartial(tc.config, c); got != tc.want {
				t.Errorf("ResumesRetainedPartial = %v, want %v", got, tc.want)
			}
		})
	}
}

// #898: the claim's reservation reaches the create only with the resume on, so a create with the
// flag off carries exactly what it did before.
func TestGoogleAds_DisplayResumeReservationOnlyWithTheFlag(t *testing.T) {
	called := false
	ctx := model.WithDispatchCampaignReservation(context.Background(), func(context.Context, string) error { called = true; return nil })
	if r := googleAdsDisplayResumeReservation(ctx, false); r != nil {
		t.Error("with the resume off, the create must carry no reservation")
	}
	r := googleAdsDisplayResumeReservation(ctx, true)
	if r == nil {
		t.Fatal("with the resume on, the create must carry the claim's reservation")
	}
	if err := r(ctx, "1"); err != nil || !called {
		t.Errorf("reservation err=%v called=%v, want the claim's own", err, called)
	}
	if googleAdsDisplayResumeReservation(context.Background(), true) != nil {
		t.Error("no reservation on the context must stay nil, so the resume refuses")
	}
}

// #898: the reclaimed retry's limit reaches the create only with the resume on.
func TestGoogleAds_DisplayResumeOnlyWithTheFlag(t *testing.T) {
	ctx := model.WithDispatchResumeCampaign(context.Background(), "24433950855")
	if got := googleAdsDisplayResumeOnly(ctx, false); got != "" {
		t.Errorf("resume off: %q, want none", got)
	}
	if got := googleAdsDisplayResumeOnly(ctx, true); got != "24433950855" {
		t.Errorf("resume on: %q, want the row's campaign", got)
	}
	if got := googleAdsDisplayResumeOnly(context.Background(), true); got != "" {
		t.Errorf("ordinary dispatch: %q, want none", got)
	}
}
