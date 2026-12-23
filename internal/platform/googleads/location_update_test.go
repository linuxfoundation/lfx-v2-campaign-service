// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func locRow(criterion, geo string, negative bool) string {
	neg := "false"
	if negative {
		neg = "true"
	}
	return `{"campaign":{"id":"777"},"campaignCriterion":{"criterionId":"` + criterion + `","type":"LOCATION","status":"ENABLED","negative":` + neg +
		`,"location":{"geoTargetConstant":"geoTargetConstants/` + geo + `"}}}`
}

func TestListCampaignLocations_ReadsLocationsAndCountsProximity(t *testing.T) {
	c, last := negativeKeywordServers(t, func(string) string {
		return `{"results":[` + locRow("2840", "2840", false) + `,` + locRow("2250", "2250", true) + `,` +
			`{"campaign":{"id":"777"},"campaignCriterion":{"criterionId":"9001","type":"PROXIMITY","status":"ENABLED"}},` +
			`{"campaign":{"id":"777"},"campaignCriterion":{"criterionId":"9002","type":"PROXIMITY","status":"PAUSED"}},` +
			`{"campaign":{"id":"777"},"campaignCriterion":{"criterionId":"9003","type":"PROXIMITY","status":"ENABLED","negative":true}}]}`
	})
	st, err := c.ListCampaignLocations(context.Background(), "777")
	if err != nil {
		t.Fatalf("ListCampaignLocations: %v", err)
	}
	if !reflect.DeepEqual(st.Targeted(), []string{"2840"}) || !reflect.DeepEqual(st.Excluded(), []string{"2250"}) || st.ProximityCount != 1 {
		t.Fatalf("got targeted %v excluded %v proximity %d", st.Targeted(), st.Excluded(), st.ProximityCount)
	}
	_, body := last()
	for _, want := range []string{"FROM campaign_criterion", "campaign.id = 777", "campaign_criterion.type IN ('LOCATION', 'PROXIMITY')", "campaign_criterion.status != 'REMOVED'"} {
		if !strings.Contains(body, want) {
			t.Errorf("query %s lacks %q", body, want)
		}
	}
}

func TestListCampaignLocations_RefusesUntrustworthyRows(t *testing.T) {
	for name, row := range map[string]string{
		"other campaign": `{"campaign":{"id":"778"},"campaignCriterion":{"criterionId":"2840","type":"LOCATION","status":"ENABLED","location":{"geoTargetConstant":"geoTargetConstants/2840"}}}`,
		"language row":   `{"campaign":{"id":"777"},"campaignCriterion":{"criterionId":"1000","type":"LANGUAGE","status":"ENABLED"}}`,
		"no constant":    `{"campaign":{"id":"777"},"campaignCriterion":{"criterionId":"2840","type":"LOCATION","status":"ENABLED"}}`,
		"bad constant":   `{"campaign":{"id":"777"},"campaignCriterion":{"criterionId":"2840","type":"LOCATION","status":"ENABLED","location":{"geoTargetConstant":"languageConstants/1000"}}}`,
		"bad id":         `{"campaign":{"id":"777"},"campaignCriterion":{"criterionId":"x","type":"LOCATION","status":"ENABLED","location":{"geoTargetConstant":"geoTargetConstants/2840"}}}`,
		"removed":        `{"campaign":{"id":"777"},"campaignCriterion":{"criterionId":"2840","type":"LOCATION","status":"REMOVED","location":{"geoTargetConstant":"geoTargetConstants/2840"}}}`,
		"repeat":         locRow("2840", "2840", false) + `,` + locRow("2841", "2840", true),
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := negativeKeywordServers(t, func(string) string { return `{"results":[` + row + `]}` })
			if _, err := c.ListCampaignLocations(context.Background(), "777"); err == nil {
				t.Fatal("want an error for an untrustworthy row")
			}
		})
	}
}

// current builds a state; a criterion with no status is ENABLED.
func current(locs ...LocationCriterion) *LocationState {
	for i := range locs {
		if locs[i].Status == "" {
			locs[i].Status = StatusEnabled
		}
	}
	return &LocationState{Locations: locs}
}

func TestPlanLocationChange_DiffsAgainstCurrent(t *testing.T) {
	cur := current(
		LocationCriterion{CriterionID: "2826", GeoTargetConstant: "2826"},                 // GB targeted
		LocationCriterion{CriterionID: "2250", GeoTargetConstant: "2250", Negative: true}, // FR excluded
		LocationCriterion{CriterionID: "2276", GeoTargetConstant: "2276", Negative: true}, // DE excluded
	)
	// Target US and GB, exclude DE only, and move FR from excluded to targeted.
	plan, err := PlanLocationChange("SEARCH", cur, []string{"US", "gb", "FR"}, []string{"DE"}, false)
	if err != nil {
		t.Fatalf("PlanLocationChange: %v", err)
	}
	if !reflect.DeepEqual(plan.remove, []string{"2250"}) {
		t.Errorf("remove = %v, want [2250] (FR changes polarity)", plan.remove)
	}
	if !reflect.DeepEqual(plan.addTargeted, []string{"2840", "2250"}) || len(plan.addExcluded) != 0 {
		t.Errorf("addTargeted = %v addExcluded = %v", plan.addTargeted, plan.addExcluded)
	}
	if !reflect.DeepEqual(plan.WantTargeted(), []string{"2250", "2826", "2840"}) || !reflect.DeepEqual(plan.WantExcluded(), []string{"2276"}) {
		t.Errorf("want targeted %v excluded %v", plan.WantTargeted(), plan.WantExcluded())
	}
}

func TestPlanLocationChange_KeepsExclusionsWhenAbsent(t *testing.T) {
	cur := current(
		LocationCriterion{CriterionID: "2826", GeoTargetConstant: "2826"},
		LocationCriterion{CriterionID: "2250", GeoTargetConstant: "2250", Negative: true},
	)
	plan, err := PlanLocationChange("DISPLAY", cur, []string{"US"}, nil, true)
	if err != nil {
		t.Fatalf("PlanLocationChange: %v", err)
	}
	if !reflect.DeepEqual(plan.remove, []string{"2826"}) || !reflect.DeepEqual(plan.addTargeted, []string{"2840"}) || len(plan.addExcluded) != 0 {
		t.Fatalf("plan = %+v", plan)
	}
	if !reflect.DeepEqual(plan.WantExcluded(), []string{"2250"}) {
		t.Fatalf("exclusions not kept: %v", plan.WantExcluded())
	}
	// An empty list (not absent) clears them.
	plan, err = PlanLocationChange("DISPLAY", cur, []string{"GB"}, []string{}, false)
	if err != nil || !reflect.DeepEqual(plan.remove, []string{"2250"}) || plan.Added() != 0 {
		t.Fatalf("clear: plan = %+v err = %v", plan, err)
	}
}

func TestPlanLocationChange_UnchangedIsEmpty(t *testing.T) {
	cur := current(LocationCriterion{CriterionID: "2840", GeoTargetConstant: "2840"})
	plan, err := PlanLocationChange("PERFORMANCE_MAX", cur, []string{"US", "2840"}, nil, true)
	if err != nil || !plan.Empty() || !plan.Matches(cur) {
		t.Fatalf("plan = %+v err = %v", plan, err)
	}
}

func TestPlanLocationChange_Refusals(t *testing.T) {
	cur := current(LocationCriterion{CriterionID: "2840", GeoTargetConstant: "2840"},
		LocationCriterion{CriterionID: "2250", GeoTargetConstant: "2250", Negative: true})
	cases := []struct {
		name, channel     string
		targeted, exclude []string
		keep              bool
		want              string
	}{
		{"no location left", "SEARCH", nil, nil, true, "no location"},
		{"demand gen", "DEMAND_GEN", []string{"US"}, nil, true, "ad group"},
		{"unknown channel", "SHOPPING", []string{"US"}, nil, true, "does not change"},
		{"unmapped code", "SEARCH", []string{"USA"}, nil, true, "neither a supported country code"},
		{"targeted and excluded", "SEARCH", []string{"US"}, []string{"US"}, false, "both targeted and excluded"},
		{"targeted while kept excluded", "SEARCH", []string{"FR"}, nil, true, "current exclusions were kept"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := PlanLocationChange(tc.channel, cur, tc.targeted, tc.exclude, tc.keep)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one containing %q", err, tc.want)
			}
		})
	}
	// A radius target keeps the campaign bounded, so an empty targeted list is allowed then.
	prox := &LocationState{Locations: []LocationCriterion{{CriterionID: "2840", GeoTargetConstant: "2840", Status: StatusEnabled}}, ProximityCount: 1}
	if plan, err := PlanLocationChange("SEARCH", prox, nil, nil, true); err != nil || plan.Removed() != 1 {
		t.Fatalf("proximity-bounded: plan = %+v err = %v", plan, err)
	}
}

func TestUpdateCampaignLocations_SendsRemovesThenCreatesInOneBatch(t *testing.T) {
	c, last := negativeKeywordServers(t, func(string) string {
		return `{"results":[{"resourceName":"customers/1234567890/campaignCriteria/777~2826"},` +
			`{"resourceName":"customers/1234567890/campaignCriteria/777~2840"},` +
			`{"resourceName":"customers/1234567890/campaignCriteria/777~2276"}]}`
	})
	cur := current(LocationCriterion{CriterionID: "2826", GeoTargetConstant: "2826"})
	plan, err := PlanLocationChange("SEARCH", cur, []string{"US"}, []string{"DE"}, false)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if err := c.UpdateCampaignLocations(context.Background(), "777", plan); err != nil {
		t.Fatalf("UpdateCampaignLocations: %v", err)
	}
	path, body := last()
	if !strings.HasSuffix(path, "campaignCriteria:mutate") {
		t.Errorf("path = %s", path)
	}
	want := `{"operations":[{"remove":"customers/1234567890/campaignCriteria/777~2826"},` +
		`{"create":{"campaign":"customers/1234567890/campaigns/777","location":{"geoTargetConstant":"geoTargetConstants/2840"}}},` +
		`{"create":{"campaign":"customers/1234567890/campaigns/777","negative":true,"location":{"geoTargetConstant":"geoTargetConstants/2276"}}}]}`
	if body != want {
		t.Errorf("body =\n%s\nwant\n%s", body, want)
	}
}

func TestUpdateCampaignLocations_MismatchedAcknowledgementIsUnconfirmed(t *testing.T) {
	for name, resp := range map[string]string{
		"short":          `{"results":[{"resourceName":"customers/1234567890/campaignCriteria/777~2826"}]}`,
		"other campaign": `{"results":[{"resourceName":"customers/1234567890/campaignCriteria/777~2826"},{"resourceName":"customers/1234567890/campaignCriteria/778~2840"}]}`,
		"wrong remove":   `{"results":[{"resourceName":"customers/1234567890/campaignCriteria/777~1"},{"resourceName":"customers/1234567890/campaignCriteria/777~2840"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := negativeKeywordServers(t, func(string) string { return resp })
			plan, _ := PlanLocationChange("SEARCH", current(LocationCriterion{CriterionID: "2826", GeoTargetConstant: "2826"}), []string{"US"}, nil, true)
			err := c.UpdateCampaignLocations(context.Background(), "777", plan)
			if !IsOutcomeUnconfirmed(err) {
				t.Fatalf("err = %v, want unconfirmed", err)
			}
		})
	}
}

func TestUpdateCampaignLocations_DefiniteRefusalIsRefused(t *testing.T) {
	c := newRefusingClient(t)
	plan, _ := PlanLocationChange("SEARCH", current(LocationCriterion{CriterionID: "2826", GeoTargetConstant: "2826"}), []string{"US"}, nil, true)
	err := c.UpdateCampaignLocations(context.Background(), "777", plan)
	if !errors.Is(err, ErrLocationsRefused) || IsOutcomeUnconfirmed(err) {
		t.Fatalf("err = %v, want ErrLocationsRefused", err)
	}
}

// newRefusingClient answers every API call with a definite 400.
func newRefusingClient(t *testing.T) *Client {
	t.Helper()
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"access_token":"tok","expires_in":3600,"token_type":"Bearer"}`)
	}))
	t.Cleanup(tokenSrv.Close)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"code":3,"status":"INVALID_ARGUMENT","message":"boom"}}`)
	}))
	t.Cleanup(apiSrv.Close)
	return NewClient(testCreds(), testAccount(), WithTokenURL(tokenSrv.URL), WithBaseURL(apiSrv.URL), WithClock(fixedClock()))
}

// A paused location bounds nothing: the planner refuses to plan around it, and a re-read that
// still shows one is not a match.
func TestPlanLocationChange_RefusesAPausedLocation(t *testing.T) {
	cur := current(LocationCriterion{CriterionID: "2840", GeoTargetConstant: "2840", Status: StatusEnabled},
		LocationCriterion{CriterionID: "2826", GeoTargetConstant: "2826", Status: StatusPaused})
	if _, err := PlanLocationChange("SEARCH", cur, []string{"GB"}, nil, true); err == nil || !strings.Contains(err.Error(), "not enabled") {
		t.Fatalf("err = %v, want a refusal naming the paused location", err)
	}
	plan, err := PlanLocationChange("SEARCH", current(LocationCriterion{CriterionID: "2840", GeoTargetConstant: "2840", Status: StatusEnabled}), []string{"GB"}, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Matches(current(LocationCriterion{CriterionID: "2826", GeoTargetConstant: "2826", Status: StatusPaused})) {
		t.Fatal("a re-read with a paused location matched the plan")
	}
}
