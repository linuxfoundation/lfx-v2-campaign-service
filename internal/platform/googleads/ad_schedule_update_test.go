// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
)

func schedRow(crit, day string, sh int, sm string, eh int, em string, bid string) string {
	b := ""
	if bid != "" {
		b = `,"bidModifier":` + bid
	}
	return `{"campaign":{"id":"777"},"campaignCriterion":{"criterionId":"` + crit + `","type":"AD_SCHEDULE","status":"ENABLED"` + b +
		`,"adSchedule":{"dayOfWeek":"` + day + `","startHour":` + strconv.Itoa(sh) + `,"startMinute":"` + sm + `","endHour":` + strconv.Itoa(eh) + `,"endMinute":"` + em + `"}}}`
}

func f64(v float64) *float64 { return &v }

func TestListCampaignAdSchedules_ReadsAndNormalises(t *testing.T) {
	c, last := negativeKeywordServers(t, func(string) string {
		return `{"results":[` + schedRow("12", "TUESDAY", 9, "ZERO", 17, "ZERO", "1.0") + `,` +
			schedRow("11", "MONDAY", 9, "THIRTY", 12, "ZERO", "1.2") + `]}`
	})
	st, err := c.ListCampaignAdSchedules(context.Background(), "777")
	if err != nil {
		t.Fatalf("ListCampaignAdSchedules: %v", err)
	}
	got := st.List()
	if len(got) != 2 || got[0].DayOfWeek != "MONDAY" || got[0].StartMinute != 30 || got[0].BidModifier == nil || *got[0].BidModifier != 1.2 ||
		got[1].DayOfWeek != "TUESDAY" || got[1].BidModifier != nil {
		t.Fatalf("got %+v (want MONDAY first, and a 1.0 modifier read as none)", got)
	}
	_, body := last()
	for _, want := range []string{"FROM campaign_criterion", "campaign.id = 777", "campaign_criterion.type = 'AD_SCHEDULE'", "campaign_criterion.status != 'REMOVED'", "campaign_criterion.bid_modifier"} {
		if !strings.Contains(body, want) {
			t.Errorf("query %s lacks %q", body, want)
		}
	}
}

func TestListCampaignAdSchedules_RefusesUntrustworthyRows(t *testing.T) {
	for name, row := range map[string]string{
		"other campaign":   strings.Replace(schedRow("1", "MONDAY", 9, "ZERO", 17, "ZERO", ""), `"id":"777"`, `"id":"778"`, 1),
		"other type":       strings.Replace(schedRow("1", "MONDAY", 9, "ZERO", 17, "ZERO", ""), `"AD_SCHEDULE"`, `"LOCATION"`, 1),
		"bad id":           schedRow("x", "MONDAY", 9, "ZERO", 17, "ZERO", ""),
		"bad day":          schedRow("1", "FUNDAY", 9, "ZERO", 17, "ZERO", ""),
		"bad minute":       schedRow("1", "MONDAY", 9, "TEN", 17, "ZERO", ""),
		"end before start": schedRow("1", "MONDAY", 17, "ZERO", 9, "ZERO", ""),
		"empty window":     schedRow("1", "MONDAY", 9, "ZERO", 9, "ZERO", ""),
		"past midnight":    schedRow("1", "MONDAY", 9, "ZERO", 24, "FIFTEEN", ""),
		"no interval":      `{"campaign":{"id":"777"},"campaignCriterion":{"criterionId":"1","type":"AD_SCHEDULE","status":"ENABLED"}}`,
		"removed":          strings.Replace(schedRow("1", "MONDAY", 9, "ZERO", 17, "ZERO", ""), `"ENABLED"`, `"REMOVED"`, 1),
		"repeat":           schedRow("1", "MONDAY", 9, "ZERO", 17, "ZERO", "") + `,` + schedRow("2", "MONDAY", 9, "ZERO", 17, "ZERO", "1.5"),
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := negativeKeywordServers(t, func(string) string { return `{"results":[` + row + `]}` })
			if _, err := c.ListCampaignAdSchedules(context.Background(), "777"); err == nil {
				t.Fatal("want an error for an untrustworthy row")
			}
		})
	}
}

func schedState(items ...AdScheduleCriterion) *AdScheduleState {
	for i := range items {
		if items[i].Status == "" {
			items[i].Status = StatusEnabled
		}
	}
	return &AdScheduleState{Schedules: items}
}

func mon(sh, eh int, bid *float64) AdSchedule {
	return AdSchedule{DayOfWeek: "MONDAY", StartHour: sh, EndHour: eh, BidModifier: bid}
}

func TestPlanAdScheduleChange_DiffsAgainstCurrent(t *testing.T) {
	cur := schedState(
		AdScheduleCriterion{CriterionID: "11", Schedule: mon(9, 12, nil)},
		AdScheduleCriterion{CriterionID: "12", Schedule: mon(13, 17, f64(1.2))},
		AdScheduleCriterion{CriterionID: "13", Schedule: AdSchedule{DayOfWeek: "TUESDAY", StartHour: 9, EndHour: 17}},
	)
	// Keep 9-12 but add a modifier, keep 13-17 but clear its modifier, drop Tuesday, add Friday.
	plan, err := PlanAdScheduleChange("SEARCH", cur, []AdSchedule{
		mon(9, 12, f64(1.5)), {DayOfWeek: "monday", StartHour: 13, EndHour: 17}, {DayOfWeek: "FRIDAY", StartHour: 8, EndHour: 10},
	})
	if err != nil {
		t.Fatalf("PlanAdScheduleChange: %v", err)
	}
	if plan.Removed() != 1 || plan.remove[0] != "13" || plan.Added() != 1 || plan.add[0].DayOfWeek != "FRIDAY" || plan.Updated() != 2 {
		t.Fatalf("plan = %+v", plan)
	}
	if plan.update[0] != (adScheduleUpdate{criterionID: "11", bidModifier: 1.5}) || plan.update[1] != (adScheduleUpdate{criterionID: "12", bidModifier: 1.0}) {
		t.Fatalf("updates = %+v (clearing a modifier sends 1.0)", plan.update)
	}
	// Unchanged is empty and matches the read; an empty list removes everything.
	same, err := PlanAdScheduleChange("SEARCH", cur, cur.List())
	if err != nil || !same.Empty() || !same.Matches(cur) {
		t.Fatalf("unchanged: plan = %+v err = %v", same, err)
	}
	clear, err := PlanAdScheduleChange("DISPLAY", cur, []AdSchedule{})
	if err != nil || clear.Removed() != 3 || clear.Added()+clear.Updated() != 0 {
		t.Fatalf("clear: plan = %+v err = %v", clear, err)
	}
}

func TestPlanAdScheduleChange_Refusals(t *testing.T) {
	cur := schedState(AdScheduleCriterion{CriterionID: "11", Schedule: mon(9, 12, nil)})
	cases := []struct {
		name, channel string
		in            []AdSchedule
		want          string
	}{
		{"overlap", "SEARCH", []AdSchedule{mon(9, 12, nil), mon(11, 14, nil)}, "overlaps"},
		{"inverted", "SEARCH", []AdSchedule{mon(12, 9, nil)}, "not after its start"},
		{"bad minute", "SEARCH", []AdSchedule{{DayOfWeek: "MONDAY", StartHour: 9, StartMinute: 10, EndHour: 12}}, "0, 15, 30 or 45"},
		{"modifier out of range", "SEARCH", []AdSchedule{mon(9, 12, f64(20))}, "ad schedule 0"},
		{"demand gen modifier", "DEMAND_GEN", []AdSchedule{mon(9, 12, f64(1.2))}, "not supported on Demand Gen"},
		{"video", "VIDEO", []AdSchedule{mon(9, 12, nil)}, "does not change"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := PlanAdScheduleChange(tc.channel, cur, tc.in); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one containing %q", err, tc.want)
			}
		})
	}
	paused := schedState(AdScheduleCriterion{CriterionID: "11", Schedule: mon(9, 12, nil), Status: StatusPaused})
	if _, err := PlanAdScheduleChange("SEARCH", paused, []AdSchedule{mon(9, 12, nil)}); err == nil || !strings.Contains(err.Error(), "not enabled") {
		t.Fatalf("paused: err = %v", err)
	}
	// A Demand Gen interval adjusted in Google Ads is refused rather than updated to 1.0.
	adjusted := schedState(AdScheduleCriterion{CriterionID: "11", Schedule: mon(9, 12, f64(1.3))})
	if _, err := PlanAdScheduleChange("DEMAND_GEN", adjusted, []AdSchedule{mon(9, 12, nil)}); err == nil || !strings.Contains(err.Error(), "bid adjustment set in Google Ads") {
		t.Fatalf("demand gen adjusted: err = %v", err)
	}
	if _, err := PlanAdScheduleChange("SEARCH", adjusted, []AdSchedule{mon(9, 12, nil)}); err != nil {
		t.Fatalf("search adjusted: %v", err)
	}
	// Demand Gen takes the interval itself.
	if _, err := PlanAdScheduleChange("DEMAND_GEN", cur, []AdSchedule{mon(10, 14, nil)}); err != nil {
		t.Fatalf("demand gen without a modifier: %v", err)
	}
}

func TestUpdateCampaignAdSchedules_SendsRemovesUpdatesThenCreates(t *testing.T) {
	c, last := negativeKeywordServers(t, func(string) string {
		return `{"results":[{"resourceName":"customers/1234567890/campaignCriteria/777~13"},` +
			`{"resourceName":"customers/1234567890/campaignCriteria/777~11"},` +
			`{"resourceName":"customers/1234567890/campaignCriteria/777~901"}]}`
	})
	cur := schedState(
		AdScheduleCriterion{CriterionID: "11", Schedule: mon(9, 12, nil)},
		AdScheduleCriterion{CriterionID: "13", Schedule: mon(13, 17, nil)},
	)
	plan, err := PlanAdScheduleChange("SEARCH", cur, []AdSchedule{mon(9, 12, f64(1.5)), mon(14, 18, nil)})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if err := c.UpdateCampaignAdSchedules(context.Background(), "777", plan); err != nil {
		t.Fatalf("UpdateCampaignAdSchedules: %v", err)
	}
	path, body := last()
	if !strings.HasSuffix(path, "campaignCriteria:mutate") {
		t.Errorf("path = %s", path)
	}
	want := `{"operations":[{"remove":"customers/1234567890/campaignCriteria/777~13"},` +
		`{"update":{"resourceName":"customers/1234567890/campaignCriteria/777~11","bidModifier":1.5},"updateMask":"bid_modifier"},` +
		`{"create":{"campaign":"customers/1234567890/campaigns/777","adSchedule":{"dayOfWeek":"MONDAY","startHour":14,"startMinute":"ZERO","endHour":18,"endMinute":"ZERO"}}}]}`
	if body != want {
		t.Errorf("body =\n%s\nwant\n%s", body, want)
	}
}

func TestUpdateCampaignAdSchedules_MismatchedAcknowledgementIsUnconfirmed(t *testing.T) {
	cur := schedState(AdScheduleCriterion{CriterionID: "11", Schedule: mon(9, 12, nil)})
	plan, _ := PlanAdScheduleChange("SEARCH", cur, []AdSchedule{mon(13, 15, nil), mon(16, 18, nil)})
	for name, resp := range map[string]string{
		"short":           `{"results":[{"resourceName":"customers/1234567890/campaignCriteria/777~11"}]}`,
		"other campaign":  `{"results":[{"resourceName":"customers/1234567890/campaignCriteria/777~11"},{"resourceName":"customers/1234567890/campaignCriteria/778~901"},{"resourceName":"customers/1234567890/campaignCriteria/777~902"}]}`,
		"wrong remove":    `{"results":[{"resourceName":"customers/1234567890/campaignCriteria/777~1"},{"resourceName":"customers/1234567890/campaignCriteria/777~901"},{"resourceName":"customers/1234567890/campaignCriteria/777~902"}]}`,
		"repeated create": `{"results":[{"resourceName":"customers/1234567890/campaignCriteria/777~11"},{"resourceName":"customers/1234567890/campaignCriteria/777~901"},{"resourceName":"customers/1234567890/campaignCriteria/777~901"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := negativeKeywordServers(t, func(string) string { return resp })
			if err := c.UpdateCampaignAdSchedules(context.Background(), "777", plan); !IsOutcomeUnconfirmed(err) {
				t.Fatalf("err = %v, want unconfirmed", err)
			}
		})
	}
}

func TestUpdateCampaignAdSchedules_DefiniteRefusalIsRefused(t *testing.T) {
	c := newRefusingClient(t)
	plan, _ := PlanAdScheduleChange("SEARCH", schedState(AdScheduleCriterion{CriterionID: "11", Schedule: mon(9, 12, nil)}), []AdSchedule{mon(13, 15, nil)})
	err := c.UpdateCampaignAdSchedules(context.Background(), "777", plan)
	if !errors.Is(err, ErrAdSchedulesRefused) || IsOutcomeUnconfirmed(err) {
		t.Fatalf("err = %v, want ErrAdSchedulesRefused", err)
	}
}
