// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestWithCostCap pins which automatic plans take a cost cap (#1014) and what each sends.
func TestWithCostCap(t *testing.T) {
	traffic, _ := campaignBidding(0, ObjectiveWebsiteVisit)
	conversions, _ := campaignBidding(0, ObjectiveWebsiteConversion)
	leads, _ := campaignBidding(0, ObjectiveLeadGeneration)
	document, _ := campaignBidding(0, ObjectiveEngagement)
	engagement, _ := campaignBiddingFor(0, ObjectiveEngagement, FormatSingleImage)
	manual, _ := campaignBidding(5, ObjectiveWebsiteVisit)
	targeted, _ := withTargetCost(traffic, 10)
	for name, tc := range map[string]struct {
		plan       campaignBiddingPlan
		wantTarget string
		wantErr    string
	}{
		"traffic":           {plan: traffic, wantTarget: OptimizationTargetCapCostClicks},
		"engagement image":  {plan: engagement, wantTarget: OptimizationTargetCapCostClicks},
		"awareness impress": {plan: brandAwarenessBidding(AwarenessGoalImpressions), wantTarget: OptimizationTargetCapCostImpressions},
		"video views":       {plan: videoViewsBidding(), wantTarget: OptimizationTargetCapCostVideoViews},
		"awareness reach":   {plan: brandAwarenessBidding(AwarenessGoalReach), wantErr: "no cost cap for BRAND_AWARENESS with MAX_REACH"},
		"conversions":       {plan: conversions, wantErr: "no cost cap for WEBSITE_CONVERSION"},
		"lead gen":          {plan: leads, wantErr: "no cost cap for LEAD_GENERATION"},
		"document":          {plan: document, wantErr: "no cost cap for ENGAGEMENT with MAX_REACH"},
		"manual":            {plan: manual, wantErr: "automatic bidding only"},
		"with target cost":  {plan: targeted, wantErr: "send one of them"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := withCostCap(tc.plan, 12.5)
			if tc.wantErr != "" {
				if !errors.Is(err, ErrBidOptionsInvalid) || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			cost, _ := got.fields["unitCost"].(map[string]any)
			if got.optimizationTarget != tc.wantTarget || got.fields["optimizationTargetType"] != tc.wantTarget ||
				got.costType() != "CPM" || cost["amount"] != "12.50" || cost["currencyCode"] != "USD" {
				t.Fatalf("plan = %+v, want %s / CPM / unitCost 12.50 USD", got, tc.wantTarget)
			}
			if err := checkBiddingCombination(got); err != nil {
				t.Fatalf("combination guard refused the cost cap plan: %v", err)
			}
		})
	}
	if got, err := withCostCap(traffic, 0); err != nil || got.optimizationTarget != OptimizationTargetMaxClick || got.fields["unitCost"] != nil {
		t.Fatalf("no cap changed the plan: %+v %v", got, err)
	}
	for _, bad := range []float64{-1, 1.005} {
		if _, err := withCostCap(traffic, bad); !errors.Is(err, ErrBidAmountInvalid) {
			t.Errorf("cap %v: err = %v, want an amount refusal", bad, err)
		}
	}
}

// TestWithManualCostType pins manual CPM (#1014): manual Website visits and conversions only.
func TestWithManualCostType(t *testing.T) {
	manualTraffic, _ := campaignBidding(5, ObjectiveWebsiteVisit)
	manualConv, _ := campaignBidding(5, ObjectiveWebsiteConversion)
	auto, _ := campaignBidding(0, ObjectiveWebsiteVisit)
	for name, plan := range map[string]campaignBiddingPlan{"traffic": manualTraffic, "conversions": manualConv} {
		got, err := withManualCostType(plan, ManualCostTypeCPM, FormatSingleImage)
		if err != nil || got.costType() != "CPM" || got.optimizationTarget != OptimizationTargetNone || got.fields["unitCost"] == nil {
			t.Fatalf("%s: plan %+v err %v, want CPM / NONE / unitCost", name, got, err)
		}
		if plan.costType() != CostTypeCPC {
			t.Fatalf("%s: the input plan was mutated", name)
		}
	}
	for name, tc := range map[string]struct {
		plan             campaignBiddingPlan
		costType, format string
		want             string
	}{
		"automatic": {auto, ManualCostTypeCPM, FormatSingleImage, "manual bidding only"},
		"text":      {manualConv, ManualCostTypeCPM, FormatText, "not offered for a text create"},
		"CPV":       {manualConv, "CPV", FormatSingleImage, `must be "CPM"`},
		"awareness": {campaignBiddingPlan{objectiveType: ObjectiveBrandAwareness, optimizationTarget: OptimizationTargetNone}, ManualCostTypeCPM, FormatSingleImage, "not BRAND_AWARENESS"},
	} {
		if _, err := withManualCostType(tc.plan, tc.costType, tc.format); !errors.Is(err, ErrBidOptionsInvalid) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
	if got, err := withManualCostType(manualConv, "", FormatSingleImage); err != nil || got.costType() != CostTypeCPC {
		t.Fatalf("no manualCostType changed the plan: %+v %v", got, err)
	}
}

// TestCheckBiddingCombination pins the allowable-combination and non-zero unitCost guard.
func TestCheckBiddingCombination(t *testing.T) {
	cost := func(amount string) map[string]any {
		return map[string]any{"unitCost": map[string]any{"amount": amount, "currencyCode": "USD"}}
	}
	for name, tc := range map[string]struct {
		plan campaignBiddingPlan
		want string
	}{
		"cap under conversions":  {campaignBiddingPlan{objectiveType: ObjectiveWebsiteConversion, optimizationTarget: OptimizationTargetCapCostClicks, fields: cost("5.00")}, "does not allow optimizationTargetType CAP_COST_AND_MAXIMIZE_CLICKS under objectiveType WEBSITE_CONVERSION"},
		"impressions cap visits": {campaignBiddingPlan{objectiveType: ObjectiveWebsiteVisit, optimizationTarget: OptimizationTargetCapCostImpressions, fields: cost("5.00")}, "does not allow"},
		"max click under video":  {campaignBiddingPlan{objectiveType: ObjectiveVideoView, optimizationTarget: OptimizationTargetMaxClick}, "does not allow"},
		"manual at zero":         {campaignBiddingPlan{objectiveType: ObjectiveWebsiteVisit, optimizationTarget: OptimizationTargetNone, fields: cost("0.00")}, "needs a unitCost above zero"},
		"cap without unitCost":   {campaignBiddingPlan{objectiveType: ObjectiveWebsiteVisit, optimizationTarget: OptimizationTargetCapCostClicks, fields: map[string]any{}}, "needs a unitCost above zero"},
		"target cost at zero":    {campaignBiddingPlan{objectiveType: ObjectiveWebsiteVisit, optimizationTarget: "TARGET_COST_PER_CLICK", fields: cost("0")}, "needs a unitCost above zero"},
	} {
		if err := checkBiddingCombination(tc.plan); !errors.Is(err, ErrBidOptionsInvalid) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
	// Every plan this service built before #1014 passes.
	for _, objective := range []string{"", ObjectiveWebsiteVisit, ObjectiveWebsiteConversion, ObjectiveLeadGeneration, ObjectiveEngagement} {
		for _, bid := range []float64{0, 5} {
			plan, err := campaignBidding(bid, objective)
			if err != nil {
				continue
			}
			if err := checkBiddingCombination(plan); err != nil {
				t.Errorf("objective %q bid %v: %v", objective, bid, err)
			}
		}
	}
	built := []campaignBiddingPlan{brandAwarenessBidding(AwarenessGoalReach), brandAwarenessBidding(AwarenessGoalImpressions), videoViewsBidding()}
	// Every format CreateCampaign normalises to (a video create is FormatSingleImage with video
	// assets), every objective, automatic and manual, with and without a target cost.
	for _, format := range []string{FormatSingleImage, FormatCarousel, FormatDocument, FormatText, FormatBoost} {
		for _, objective := range []string{"", ObjectiveWebsiteVisit, ObjectiveWebsiteConversion, ObjectiveLeadGeneration, ObjectiveEngagement} {
			for _, bid := range []float64{0, 5} {
				plan, err := campaignBiddingFor(bid, objective, format)
				if err != nil {
					continue
				}
				built = append(built, plan)
				if targeted, terr := withTargetCost(plan, 10); terr == nil {
					built = append(built, targeted)
				}
			}
		}
	}
	if len(built) < 40 {
		t.Fatalf("only %d plans built; the regression loop is not exercising the builders", len(built))
	}
	for _, plan := range built {
		if err := checkBiddingCombination(plan); err != nil {
			t.Errorf("%s/%s: %v", plan.objectiveType, plan.optimizationTarget, err)
		}
	}
}

// TestCreateCampaign_BidOptionsReachTheWire: a cost cap and a manual CPM traffic create send their
// fields; a refused option sends no request that writes.
func TestCreateCampaign_BidOptionsReachTheWire(t *testing.T) {
	t.Run("cost cap", func(t *testing.T) {
		srv, body, _ := biddingCreateServer(t)
		c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(srv.URL), WithClock(fixedClock()))
		in := biddingCreateInput(0)
		in.Objective, in.CostCap = ObjectiveWebsiteVisit, 9.99
		res, err := c.CreateCampaign(context.Background(), in)
		if err != nil {
			t.Fatal(err)
		}
		if res.CostType != "CPM" || res.CostCap != "9.99" || res.TargetCost != "" || res.OptimizationTarget != OptimizationTargetCapCostClicks {
			t.Fatalf("result costType=%q costCap=%q targetCost=%q target=%q, want CPM / 9.99 / none / cap", res.CostType, res.CostCap, res.TargetCost, res.OptimizationTarget)
		}
		b := body()
		cost, _ := b["unitCost"].(map[string]any)
		if b["optimizationTargetType"] != OptimizationTargetCapCostClicks || b["costType"] != "CPM" || cost["amount"] != "9.99" || b["objectiveType"] != ObjectiveWebsiteVisit {
			t.Fatalf("campaign body = %v, want WEBSITE_VISIT / CAP_COST_AND_MAXIMIZE_CLICKS / CPM / 9.99", b)
		}
	})
	t.Run("manual CPM", func(t *testing.T) {
		srv, body, _ := biddingCreateServer(t)
		c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(srv.URL), WithClock(fixedClock()))
		in := biddingCreateInput(4)
		in.Objective, in.ManualCostType = ObjectiveWebsiteVisit, ManualCostTypeCPM
		res, err := c.CreateCampaign(context.Background(), in)
		if err != nil {
			t.Fatal(err)
		}
		if res.CostType != "CPM" || res.CostCap != "" {
			t.Fatalf("result costType=%q costCap=%q, want CPM and no cap", res.CostType, res.CostCap)
		}
		b := body()
		cost, _ := b["unitCost"].(map[string]any)
		if b["optimizationTargetType"] != OptimizationTargetNone || b["costType"] != "CPM" || cost["amount"] != "4.00" {
			t.Fatalf("campaign body = %v, want NONE / CPM / 4.00", b)
		}
	})
	for name, mutate := range map[string]func(*CampaignInput){
		"cap on conversions": func(in *CampaignInput) {
			in.Objective, in.CostCap = ObjectiveWebsiteConversion, 5
			in.Conversions = []string{"123"}
		},
		"cap with manual": func(in *CampaignInput) { in.ManualCPCBid, in.CostCap = 3, 5 },
		"CPM automatic":   func(in *CampaignInput) { in.ManualCostType = ManualCostTypeCPM },
	} {
		t.Run(name, func(t *testing.T) {
			srv, _, posts := biddingCreateServer(t)
			c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(srv.URL), WithClock(fixedClock()))
			in := biddingCreateInput(0)
			mutate(&in)
			res, err := c.CreateCampaign(context.Background(), in)
			if !errors.Is(err, ErrBidOptionsInvalid) || res != nil || posts() != 0 {
				t.Fatalf("res %+v err %v posts %d; want a bidding refusal and no POST", res, err, posts())
			}
		})
	}
}

// TestFindCampaignByNameInGroup_BidOptionsReuse: cost cap and manual CPM campaigns are reused only
// for the same bidding (#1014).
func TestFindCampaignByNameInGroup_BidOptionsReuse(t *testing.T) {
	const name = "Events | KubeCon | NA | Traffic | Prospecting | Static | tlf | MoFU"
	for label, tc := range map[string]struct {
		reported, target, costType string
		objective                  string
		noObjective                bool
		wantErr                    string
	}{
		"cap reuses same cap":                         {reported: `,"optimizationTargetType":"CAP_COST_AND_MAXIMIZE_CLICKS","costType":"CPM"`, target: OptimizationTargetCapCostClicks, costType: "CPM"},
		"cap refuses max click":                       {reported: `,"optimizationTargetType":"MAX_CLICK","costType":"CPM"`, target: OptimizationTargetCapCostClicks, costType: "CPM", wantErr: "with MAX_CLICK, not CAP_COST_AND_MAXIMIZE_CLICKS"},
		"cap refuses unreported":                      {reported: ``, target: OptimizationTargetCapCostClicks, costType: "CPM", wantErr: "with no optimizationTargetType"},
		"max click refuses a cap":                     {reported: `,"optimizationTargetType":"CAP_COST_AND_MAXIMIZE_CLICKS"`, target: OptimizationTargetMaxClick, costType: "CPM", wantErr: "not MAX_CLICK"},
		"CPM reuses CPM":                              {reported: `,"optimizationTargetType":"NONE","costType":"CPM"`, target: OptimizationTargetNone, costType: "CPM"},
		"CPM refuses CPC":                             {reported: `,"optimizationTargetType":"NONE","costType":"CPC"`, target: OptimizationTargetNone, costType: "CPM", wantErr: "with CPC, not costType CPM"},
		"CPM refuses unreported cost":                 {reported: `,"optimizationTargetType":"NONE"`, target: OptimizationTargetNone, costType: "CPM", wantErr: "with no costType"},
		"CPC refuses CPM":                             {reported: `,"optimizationTargetType":"NONE","costType":"CPM"`, target: OptimizationTargetNone, costType: "CPC", wantErr: "with CPM, not costType CPC"},
		"CPC reuses unreported cost":                  {reported: `,"optimizationTargetType":"NONE"`, target: OptimizationTargetNone, costType: "CPC"},
		"CPM refuses unreported target":               {reported: `,"costType":"CPM"`, objective: ObjectiveWebsiteConversion, target: OptimizationTargetNone, costType: "CPM", wantErr: "and no optimizationTargetType"},
		"engagement cap refuses unreported objective": {reported: `,"optimizationTargetType":"CAP_COST_AND_MAXIMIZE_CLICKS","costType":"CPM"`, objective: ObjectiveEngagement, noObjective: true, target: OptimizationTargetCapCostClicks, costType: "CPM", wantErr: "and no objectiveType"},
		"engagement cap reuses engagement":            {reported: `,"optimizationTargetType":"CAP_COST_AND_MAXIMIZE_CLICKS","costType":"CPM"`, objective: ObjectiveEngagement, target: OptimizationTargetCapCostClicks, costType: "CPM"},
	} {
		t.Run(label, func(t *testing.T) {
			objective := tc.objective
			if objective == "" {
				objective = ObjectiveWebsiteVisit
			}
			reportedObjective := `,"objectiveType":"` + objective + `"`
			if tc.noObjective {
				reportedObjective = ""
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"elements":[{"name":"`+name+`","status":"PAUSED","id":"urn:li:sponsoredCampaign:200","campaignGroup":"urn:li:sponsoredCampaignGroup:555"`+reportedObjective+tc.reported+`}],"metadata":{"nextPageToken":""}}`)
			}))
			defer srv.Close()
			c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(srv.URL), WithClock(fixedClock()))
			id, err := c.findCampaignByNameInGroup(context.Background(), "adAccounts/123456789/adCampaigns", name, "555", objective, tc.target, "", "", tc.costType)
			if tc.wantErr != "" {
				if err == nil || id != "" || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("id=%q err=%v, want an abort containing %q", id, err, tc.wantErr)
				}
				return
			}
			if err != nil || id != "200" {
				t.Fatalf("id=%q err=%v, want 200", id, err)
			}
		})
	}
}
