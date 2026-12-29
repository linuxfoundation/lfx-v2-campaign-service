// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// TestCreateCampaign_MoreOptimizationGoals: each #1159 goal changes the ad set's optimization_goal, on
// awareness also its promoted object, and nothing else; the ad set stays billed on impressions.
func TestCreateCampaign_MoreOptimizationGoals(t *testing.T) {
	page := map[string]any{"page_id": "987654321"}
	adSet := func(t *testing.T, objective, form, goal string) map[string]any {
		t.Helper()
		es := newEstimateServer(t, http.StatusOK, readyEstimate)
		in := metaFieldInput()
		in.Objective, in.LeadFormID, in.OptimizationGoal = objective, form, goal
		if _, err := biddingClient(es.URL, 100).CreateCampaign(context.Background(), in); err != nil {
			t.Fatalf("CreateCampaign: %v", err)
		}
		return es.sent().adSet
	}
	for _, tc := range []struct {
		objective, form, goal string
		promoted              any
	}{
		{"traffic", "", "reach", nil},
		{"", "", " Impressions ", nil},
		{"awareness", "", "REACH", nil},
		{"awareness", "", "IMPRESSIONS", page},
		{"awareness", "", "ad_recall_lift", page},
		{"leads", "555", "LEAD_GENERATION", page},
		{"leads", "555", "quality_lead", page},
	} {
		t.Run(tc.objective+"/"+tc.goal, func(t *testing.T) {
			want := adSet(t, tc.objective, tc.form, "")
			got := adSet(t, tc.objective, tc.form, tc.goal)
			want["optimization_goal"] = strings.ToUpper(strings.TrimSpace(tc.goal))
			if tc.promoted != nil {
				want["promoted_object"] = tc.promoted
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("ad set = %v\nwant %v", got, want)
			}
			if p, has := got["promoted_object"]; got["billing_event"] != "IMPRESSIONS" || has != (tc.promoted != nil) {
				t.Fatalf("billing_event %v, promoted_object %v", got["billing_event"], p)
			}
		})
	}
}

// A video campaign on awareness can optimize for ThruPlay, with a frequency cap beside it.
func TestCreateCampaign_ThruPlay(t *testing.T) {
	vs, adSet := newVideoServer(t, "ready"), newBodyCapture()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/adsets") {
			adSet.set(decodeBody(t, r))
			r.Body = http.NoBody
		}
		vs.handler().ServeHTTP(w, r)
	}))
	defer srv.Close()
	var sleeps int32
	in := metaFieldInput()
	in.Objective, in.OptimizationGoal, in.FrequencyCap = "awareness", "thruplay", &FrequencyCap{MaxImpressions: 2, IntervalDays: 7}
	in.Variants = []AdVariant{videoVariant("Keynote"), videoVariant("Keynote 2")}
	res, err := videoClient(srv.URL, &sleeps).CreateCampaign(context.Background(), in)
	if err != nil || res.AdCount != 2 || res.OptimizationGoal != "THRUPLAY" {
		t.Fatalf("CreateCampaign = %+v, %v", res, err)
	}
	body := adSet.get()
	if body["optimization_goal"] != "THRUPLAY" || body["billing_event"] != "IMPRESSIONS" || body["frequency_control_specs"] == nil ||
		!reflect.DeepEqual(body["promoted_object"], map[string]any{"page_id": "987654321"}) {
		t.Fatalf("ad set = %v", body)
	}
}

// TestCreateCampaign_GoalRefusalsSendNothing: what Meta does not take together is a config-invalid
// pre-flight refusal, and no request is sent.
func TestCreateCampaign_GoalRefusalsSendNothing(t *testing.T) {
	image := metaFieldInput().Variants[0]
	freq, cost := &FrequencyCap{MaxImpressions: 2, IntervalDays: 7}, 5.0
	for name, tc := range map[string]struct {
		edit func(*CampaignInput)
		want string
	}{
		"engagement takes none": {func(in *CampaignInput) { in.Objective, in.OptimizationGoal = "engagement", "REACH" }, "applies only to the traffic, awareness and conversions objectives"},
		"leads without a form":  {func(in *CampaignInput) { in.Objective, in.OptimizationGoal = "leads", "QUALITY_LEAD" }, "applies only to the traffic, awareness and conversions objectives"},
		"link clicks on a form": {func(in *CampaignInput) {
			in.Objective, in.LeadFormID, in.OptimizationGoal = "leads", "555", "LINK_CLICKS"
		}, "is not one of LEAD_GENERATION, QUALITY_LEAD"},
		"link clicks, awareness": {func(in *CampaignInput) { in.Objective, in.OptimizationGoal = "awareness", "LINK_CLICKS" }, "is not one of REACH"},
		"frequency, impressions": {func(in *CampaignInput) {
			in.Objective, in.OptimizationGoal, in.FrequencyCap = "awareness", "IMPRESSIONS", freq
		}, "metaConfig.frequencyCap: Meta takes it only with optimizationGoal REACH or THRUPLAY"},
		"frequency, ad recall": {func(in *CampaignInput) {
			in.Objective, in.OptimizationGoal, in.FrequencyCap = "awareness", "AD_RECALL_LIFT", freq
		}, "metaConfig.frequencyCap"},
		"cost cap, reach":       {func(in *CampaignInput) { in.OptimizationGoal, in.CostCap = "REACH", &cost }, "metaConfig.costCap: cannot be combined with optimizationGoal REACH"},
		"cost cap, impressions": {func(in *CampaignInput) { in.OptimizationGoal, in.CostCap = "IMPRESSIONS", &cost }, "metaConfig.costCap"},
		"thruplay, image":       {func(in *CampaignInput) { in.Objective, in.OptimizationGoal = "awareness", "THRUPLAY" }, "every variant needs a videoAssetId"},
		"thruplay, one image": {func(in *CampaignInput) {
			in.Objective, in.OptimizationGoal, in.Variants = "awareness", "THRUPLAY", []AdVariant{videoVariant("Keynote"), image}
		}, "every variant needs a videoAssetId"},
		"thruplay, carousel": {func(in *CampaignInput) {
			in.Objective, in.OptimizationGoal, in.Format, in.Variants = "awareness", "THRUPLAY", FormatCarousel, []AdVariant{videoVariant("Keynote"), videoVariant("Keynote")}
		}, "cannot be used with format carousel"},
		"thruplay, boost": {func(in *CampaignInput) {
			in.Objective, in.OptimizationGoal, in.Format, in.BoostPost, in.Variants = "awareness", "THRUPLAY", FormatBoost, "987654321_5", nil
		}, "cannot be used with format boost"},
		"ad recall, mixed": {func(in *CampaignInput) {
			in.Objective, in.OptimizationGoal, in.Variants = "awareness", "AD_RECALL_LIFT", []AdVariant{image, videoVariant("Keynote")}
		}, "all images or all videos"},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				t.Errorf("no request may be sent, got %s %s", r.Method, r.URL)
			}))
			defer srv.Close()
			in := metaFieldInput()
			tc.edit(&in)
			res, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in)
			var refusal *domain.PreflightRefusal
			if res != nil || !errors.As(err, &refusal) || !errors.Is(err, domain.ErrCreateConfigInvalid) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("CreateCampaign = %+v, %v; want a refusal containing %q", res, err, tc.want)
			}
		})
	}
}
