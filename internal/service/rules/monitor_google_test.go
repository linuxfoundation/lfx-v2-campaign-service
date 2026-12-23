// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package rules

import (
	"strings"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// googleTestNow is the clock the Google monitor tests evaluate at: midday UTC on 15 Dec 2026, so
// a 30-day window is 16 Nov through 15 Dec.
var googleTestNow = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

// TestEvaluateGoogleMonitor_FiltersScratchCampaigns pins the operator convention this filter
// exists to serve: a campaign named with a "zz" scratch prefix is hidden from the monitor
// view. Every case here uses the convention and must still be dropped, case-insensitively —
// narrowing the test must not stop it doing its job.
func TestEvaluateGoogleMonitor_FiltersScratchCampaigns(t *testing.T) {
	rows := []model.AccountCampaignMetrics{
		{PlatformCampaignID: "1", Name: "KubeCon NA 2026", Status: "enabled", BudgetDay: 50, Spend: 50},
		{PlatformCampaignID: "2", Name: "zz-test-scratch", Status: "enabled", BudgetDay: 50, Spend: 50},
		{PlatformCampaignID: "3", Name: "ZZ-archive-test", Status: "enabled", BudgetDay: 50, Spend: 50},
		{PlatformCampaignID: "4", Name: "Zz-Mixed-Case", Status: "enabled", BudgetDay: 50, Spend: 50},
		{PlatformCampaignID: "5", Name: "zz_old_draft", Status: "enabled", BudgetDay: 50, Spend: 50},
		{PlatformCampaignID: "6", Name: "zz 2026 planning", Status: "enabled", BudgetDay: 50, Spend: 50},
		{PlatformCampaignID: "7", Name: "zz", Status: "enabled", BudgetDay: 50, Spend: 50},
	}
	out, _ := EvaluateGoogleMonitor(rows, 1, googleTestNow, "USD")
	if len(out) != 1 {
		t.Fatalf("got %d rows, want 1 — every zz-prefixed scratch campaign must be dropped, "+
			"in any case: %+v", len(out), out)
	}
	if out[0].Metrics.PlatformCampaignID != "1" {
		t.Errorf("surviving row = %q, want the one non-scratch campaign", out[0].Metrics.PlatformCampaignID)
	}
}

// TestEvaluateGoogleMonitor_KeepsCampaignsThatMerelyStartWithZZ is the regression test for the
// narrowing. The BFF's `startsWith('zz')` matched two bare letters, so a campaign whose name
// simply began with them was dropped from the row list AND the action-item pass — with no row,
// no item, and nothing anywhere in the response saying a campaign had been filtered. An
// operator whose campaign is quietly absent from the monitor has nothing to go on.
//
// The prefix now has to be followed by a separator, or be the whole name, to count as the
// convention.
func TestEvaluateGoogleMonitor_KeepsCampaignsThatMerelyStartWithZZ(t *testing.T) {
	rows := []model.AccountCampaignMetrics{
		{PlatformCampaignID: "1", Name: "Zzyzx Road Retargeting", Status: "enabled", BudgetDay: 50, Spend: 50},
		{PlatformCampaignID: "2", Name: "ZZTop Sponsorship", Status: "enabled", BudgetDay: 50, Spend: 50},
		{PlatformCampaignID: "3", Name: "zz2026", Status: "enabled", BudgetDay: 50, Spend: 50},
	}
	out, _ := EvaluateGoogleMonitor(rows, 1, googleTestNow, "USD")
	if len(out) != len(rows) {
		t.Fatalf("got %d rows, want %d — a name that merely starts with the letters zz is not "+
			"the scratch convention, and dropping it makes a real campaign invisible: %+v",
			len(out), len(rows), out)
	}
}

// TestGooglePacingBoundaries pins the shared account-monitor ladder (50/90/100) at its exact
// boundaries, exercised through Google's evaluator. Google is one of the four callers of
// monitor_shared.go's pacingLabelFor, and the boundaries are inclusive/exclusive in ways a
// refactor can silently flip; this test is where that would be caught. Since D2 the brief path
// (pacing.go's DefaultThresholds) places on the same StandardLadder.
func TestGooglePacingBoundaries(t *testing.T) {
	// budgetDay=1, days=1 => expectedSpend=1, so spend == pacingPct/100 directly.
	tests := []struct {
		name      string
		spend     float64
		wantPct   float64
		wantLabel model.MonitorPacingLabel
	}{
		{"just below underspending floor (49%)", 0.49, 49, model.MonitorPacingUnderspending},
		{"exactly on underspending floor (50%) is normal, not underspending", 0.50, 50, model.MonitorPacingNormal},
		{"exactly on overspend-from boundary (90%) is still normal", 0.90, 90, model.MonitorPacingNormal},
		{"just above overspend-from boundary (91%) is constrained", 0.91, 91, model.MonitorPacingConstrained},
		{"exactly on constrained ceiling (100%) is still constrained, not overspending", 1.00, 100, model.MonitorPacingConstrained},
		{"just above constrained ceiling (101%) is overspending", 1.01, 101, model.MonitorPacingOverspending},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rows := []model.AccountCampaignMetrics{
				{PlatformCampaignID: "1", Name: "c", Status: "enabled", BudgetDay: 1, Spend: tc.spend},
			}
			out, _ := EvaluateGoogleMonitor(rows, 1, googleTestNow, "USD")
			if len(out) != 1 {
				t.Fatalf("got %d rows, want 1", len(out))
			}
			if out[0].PacingPct != tc.wantPct {
				t.Errorf("pacingPct = %v, want %v", out[0].PacingPct, tc.wantPct)
			}
			if out[0].PacingLabel != tc.wantLabel {
				t.Errorf("label = %q, want %q — boundary comparisons in EvaluateGoogleMonitor are strict "+
					"(< and >, never <= or >=), so the label must not flip until the value is strictly past it",
					out[0].PacingLabel, tc.wantLabel)
			}
		})
	}
}

// TestGoogleActionItems exercises each of googleActionItems' independent rules in isolation,
// with every other field held at a value that does not also trigger a different rule, so a
// single fired item can be attributed to the rule under test.
func TestGoogleActionItems(t *testing.T) {
	tests := []struct {
		name         string
		row          model.AccountCampaignMetrics
		wantIssue    string
		wantPriority model.MonitorPriority
	}{
		{
			// campaign.status is only ever ENABLED, PAUSED or REMOVED; LIMITED is primary_status's
			// (#815). The old fixture's Status "LIMITED" is a value Google never returns.
			// MED, not HIGH (#826): LIMITED is common and the campaign still serves.
			name:         "limited primary status is MED",
			row:          model.AccountCampaignMetrics{Status: "ENABLED", PrimaryStatus: "LIMITED", BudgetDay: 50, Impressions: 10, Clicks: 1},
			wantIssue:    "Campaign limited by Google",
			wantPriority: model.MonitorPriorityMed,
		},
		{
			name:         "budgetDay<=1 and enabled is HIGH placeholder budget",
			row:          model.AccountCampaignMetrics{Status: "ENABLED", BudgetDay: 1},
			wantIssue:    "this is a placeholder",
			wantPriority: model.MonitorPriorityHigh,
		},
		{
			name: "search CTR below 2% with clicks>10 is MED",
			row: model.AccountCampaignMetrics{Status: "ENABLED", BudgetDay: 50, Spend: 50,
				IsSearchChannel: true, Ctr: 1.0, Clicks: 11, Impressions: 1100},
			wantIssue:    "Search CTR is",
			wantPriority: model.MonitorPriorityMed,
		},
		{
			name: "display CTR below 0.3% with impressions>1000 is MED",
			row: model.AccountCampaignMetrics{Status: "ENABLED", BudgetDay: 50, Spend: 50,
				IsSearchChannel: false, Ctr: 0.1, Impressions: 1001},
			wantIssue:    "Display CTR is",
			wantPriority: model.MonitorPriorityMed,
		},
		{
			name: "clicks>20 with 0 conversions is MED",
			row: model.AccountCampaignMetrics{Status: "ENABLED", BudgetDay: 50, Spend: 50,
				Clicks: 21, Conversions: floatPtr(0)},
			wantIssue:    "0 conversions",
			wantPriority: model.MonitorPriorityMed,
		},
		{
			name: "avgCpc>5 with clicks>10 is MED",
			row: model.AccountCampaignMetrics{Status: "ENABLED", BudgetDay: 50, Spend: 60,
				Clicks: 11},
			wantIssue:    "Avg CPC is",
			wantPriority: model.MonitorPriorityMed,
		},
		{
			name: "impressions>0 with 0 clicks is MED",
			row: model.AccountCampaignMetrics{Status: "ENABLED", BudgetDay: 50, Spend: 50,
				Impressions: 500, Clicks: 0},
			wantIssue:    "0 clicks",
			wantPriority: model.MonitorPriorityMed,
		},
		{
			name:         "draft is MED",
			row:          model.AccountCampaignMetrics{Status: "DRAFT", BudgetDay: 50},
			wantIssue:    "still in draft",
			wantPriority: model.MonitorPriorityMed,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.row.PlatformCampaignID = "c1"
			tc.row.Name = "Campaign"
			items := googleActionItems(tc.row, 0, model.MonitorPacingNormal, 1, "USD")
			found := false
			for _, it := range items {
				if strings.Contains(it.Issue, tc.wantIssue) {
					found = true
					if it.Priority != tc.wantPriority {
						t.Errorf("priority = %q, want %q for issue %q", it.Priority, tc.wantPriority, it.Issue)
					}
				}
			}
			if !found {
				t.Errorf("no action item contained %q among %+v", tc.wantIssue, items)
			}
		})
	}
}

// TestGoogleActionItems_UnderspendingAndConstrainedRequireEnabled pins that the
// underspending/constrained MED rules are gated on status=="enabled" in addition to the
// pacing label, matching campaign-metrics.service.ts's own `status === 'enabled'` guard on
// those two branches (unlike paused/draft, which are status-only).
func TestGoogleActionItems_UnderspendingAndConstrainedRequireEnabled(t *testing.T) {
	row := model.AccountCampaignMetrics{PlatformCampaignID: "c1", Name: "c", Status: "PAUSED", BudgetDay: 50, Spend: 10}
	items := googleActionItems(row, 20, model.MonitorPacingUnderspending, 1, "USD")
	for _, it := range items {
		if strings.Contains(it.Issue, "Only spending") {
			t.Fatalf("underspending action item fired for a PAUSED campaign; the BFF gates this rule on status==enabled: %+v", it)
		}
	}
}

// TestGoogleActionItems_UnderspendingTextUsesRequestedDays pins the fix for a bug where the
// underspending action item's "expected" spend text hardcoded a 30-day window regardless of the
// caller's requested `days` — a days=7 request would report an expected spend 4x too high in the
// item text, even though pacingPct itself (computed in EvaluateGoogleMonitor from the same
// `days`) was already correct.
func TestGoogleActionItems_UnderspendingTextUsesRequestedDays(t *testing.T) {
	row := model.AccountCampaignMetrics{PlatformCampaignID: "c1", Name: "c", Status: "ENABLED", BudgetDay: 10, Spend: 20}
	items := googleActionItems(row, 20, model.MonitorPacingUnderspending, 7, "USD")
	found := false
	for _, it := range items {
		if strings.Contains(it.Issue, "Only spending") {
			found = true
			if !strings.Contains(it.Issue, "70.00 in account currency expected") {
				t.Errorf("issue text = %q, want it to reflect days=7 (10/day * 7 = 70.00 expected), not a hardcoded 30-day window", it.Issue)
			}
		}
	}
	if !found {
		t.Fatalf("no underspending action item found among %+v", items)
	}
}

// TestEvaluateGoogleMonitor_SkipsFetchFailedRows pins the fix for a row whose per-campaign
// metrics fetch failed: its zero-value numeric fields must not be run through pacing/action-item
// evaluation (which would fabricate a bogus "underspending" label and HIGH action item), but the
// row itself must still appear in the returned campaigns list with FetchFailed intact.
//
// internal/platform/googleads.ListAccountCampaigns sets FetchFailed=true on a real row when its
// GAQL metrics fields fail to parse (round-19 review; see
// TestListAccountCampaigns_MalformedMetrics_MarksFetchFailed in
// internal/platform/googleads/monitor_test.go) — this test constructs the state directly so the
// rule engine's own handling of it is pinned independently of that platform-layer test.
func TestEvaluateGoogleMonitor_SkipsFetchFailedRows(t *testing.T) {
	rows := []model.AccountCampaignMetrics{
		{PlatformCampaignID: "1", Name: "Failed Fetch", Status: "enabled", BudgetDay: 50, FetchFailed: true},
		{PlatformCampaignID: "2", Name: "Ok", Status: "enabled", BudgetDay: 50, Spend: 50},
	}
	out, items := EvaluateGoogleMonitor(rows, 1, googleTestNow, "USD")
	if len(out) != 2 {
		t.Fatalf("got %d rows, want 2 — a FetchFailed row must still be returned: %+v", len(out), out)
	}
	if !out[0].Metrics.FetchFailed || !out[0].Metrics.PacingUnknown {
		t.Errorf("FetchFailed row = %+v, want FetchFailed=true and PacingUnknown=true — a failed fetch must not report a computed pacing verdict", out[0])
	}
	// PacingLabel keeps its zero-value "normal" placeholder rather than going unset — pacing_label
	// is a required enum with no "unknown" member. PacingUnknown=true is the caller's signal not
	// to trust it, mirroring pacing_pct's "meaningless when pacing_unknown is true" convention.
	if out[0].PacingLabel != model.MonitorPacingNormal {
		t.Errorf("FetchFailed row PacingLabel = %q, want the documented placeholder %q", out[0].PacingLabel, model.MonitorPacingNormal)
	}
	for _, it := range items {
		if it.CampaignID == "1" {
			t.Errorf("FetchFailed row produced an action item, want none: %+v", it)
		}
	}
}

func itemIDs(items []model.AccountMonitorActionItem) []string {
	ids := make([]string, len(items))
	for i, it := range items {
		ids[i] = it.CampaignID
	}
	return ids
}

func floatPtr(f float64) *float64 { return &f }

// No Google action item calls an amount dollars (#435). The figures are the connected account's
// own, unconverted, so a "$" on a EUR or INR account would misstate them. Every amount-bearing arm
// fires on one of these rows; the advice text's "$10-50/day" guidance is an Action, not an amount
// read off the account, and is not checked here.
func TestGoogleActionItems_NoAmountIsCalledDollars(t *testing.T) {
	zero := 0.0
	rows := []struct {
		row    model.AccountCampaignMetrics
		label  model.MonitorPacingLabel
		pacing float64
	}{
		{model.AccountCampaignMetrics{Status: "LIMITED", BudgetDay: 25, Impressions: 3}, model.MonitorPacingNormal, 50},
		{model.AccountCampaignMetrics{Status: "ENABLED", BudgetDay: 1}, model.MonitorPacingNormal, 50},
		{model.AccountCampaignMetrics{Status: "PAUSED", Spend: 12.5}, model.MonitorPacingNormal, 50},
		{model.AccountCampaignMetrics{Status: "ENABLED", BudgetDay: 10, Spend: 20}, model.MonitorPacingUnderspending, 20},
		{model.AccountCampaignMetrics{Status: "ENABLED", BudgetDay: 10, Spend: 95}, model.MonitorPacingConstrained, 95},
		{model.AccountCampaignMetrics{Status: "ENABLED", BudgetDay: 10, Spend: 300, Clicks: 30, Conversions: &zero}, model.MonitorPacingNormal, 50},
		{model.AccountCampaignMetrics{Status: "DRAFT", BudgetDay: 10}, model.MonitorPacingNormal, 50},
	}
	issues := 0
	for _, r := range rows {
		for _, it := range googleActionItems(r.row, r.pacing, r.label, 7, "USD") {
			issues++
			if strings.Contains(it.Issue, "$") {
				t.Errorf("issue %q calls an account-currency amount dollars", it.Issue)
			}
			// The advice beside it is in the account's currency too, so it names no dollar figure.
			if strings.Contains(it.Action, "$") {
				t.Errorf("action %q gives advice in dollars", it.Action)
			}
		}
	}
	if issues < len(rows) {
		t.Fatalf("only %d items fired across %d rows; a row no longer reaches its arm", issues, len(rows))
	}
}

// A campaign paused since create, with no delivery in the window (#744), is not failing to spend,
// and no paused campaign raises anything (#789): its pacing reads unknown, with no paused item and no pacing item.
// The 15 Dec prod read raised a MED "Campaign is paused" on every campaign LFX created paused.
func TestEvaluateGoogleMonitor_PausedUnservedCampaign(t *testing.T) {
	for _, status := range []string{"PAUSED", "paused"} {
		rows, items := EvaluateGoogleMonitor([]model.AccountCampaignMetrics{{
			PlatformCampaignID: "24624422089", Name: "Events | KubeCon", Status: status, IsSearchChannel: true, BudgetDay: 59.88,
		}, {
			// Delivered before the pause, badly: still nothing to act on while it is paused.
			PlatformCampaignID: "24590518220", Name: "Events | DG", Status: status, BudgetDay: 40, Spend: 120,
			Impressions: 50000, Clicks: 30, Ctr: 0.06, Conversions: new(float64),
		}}, 30, googleTestNow, "USD")
		if len(rows) != 2 || !rows[0].Metrics.PacingUnknown || rows[0].PacingPct != 0 || !rows[1].Metrics.PacingUnknown {
			t.Fatalf("%s: rows = %+v, want both campaigns with pacing unknown", status, rows)
		}
		if len(items) != 0 {
			t.Errorf("%s: items = %+v, want none", status, items)
		}
	}
}

// A paused-only read in an unsized currency raises no "checks were skipped" notice: nothing was
// checked (#789 review).
func TestEvaluateGoogleMonitor_PausedRaisesNoMoneySkippedNotice(t *testing.T) {
	for _, currency := range []string{"", "XXX"} {
		_, items := EvaluateGoogleMonitor([]model.AccountCampaignMetrics{{
			PlatformCampaignID: "1", Name: "c", Status: "PAUSED", BudgetDay: 40, Spend: 10,
		}}, 30, googleTestNow, currency)
		if len(items) != 0 {
			t.Errorf("currency %q: items = %+v, want none", currency, items)
		}
	}
}

// Expected spend counts only the days of the window the campaign was running (#789): the window
// clipped to its start and end dates. Search 24629770474 started 11 Dec and spent $323.08 at
// $79/day by 15 Dec: on plan, not 14% of a 30-day budget.
func TestEvaluateGoogleMonitor_PacesFromTheCampaignFlight(t *testing.T) {
	row := func(start, end string) model.AccountCampaignMetrics {
		return model.AccountCampaignMetrics{PlatformCampaignID: "24629770474", Name: "Events | Search",
			Status: "ENABLED", IsSearchChannel: true, BudgetDay: 79, Spend: 323.08, StartDate: start, EndDate: end}
	}
	cases := []struct {
		name        string
		row         model.AccountCampaignMetrics
		days        int
		wantPct     float64
		wantUnknown bool
	}{
		// 11..15 Dec is 5 days: 323.08 / (79*5) = 82%.
		{"started inside the window", row("2026-12-11", ""), 30, 82, false},
		{"started inside a 7-day window", row("2026-12-11", ""), 7, 82, false},
		{"started before the window", row("2026-10-01", ""), 7, 58, false},
		{"no start reported paces the whole window", row("", ""), 30, 14, false},
		{"unparseable start paces the whole window", row("11 Dec", ""), 30, 14, false},
		// 11..12 Dec is 2 days: 323.08 / 158 = 204%.
		{"ended inside the window", row("2026-12-11", "2026-12-12"), 30, 204, false},
		{"end after the window does not widen it", row("2026-12-11", "2027-03-01"), 30, 82, false},
		{"starts today", row("2026-12-15", ""), 30, 0, true},
		// The window's last day is UTC; in the Americas the account may still be on the 14th.
		{"starts yesterday", row("2026-12-14", ""), 30, 0, true},
		// 13..15 Dec is 3 days: 323.08 / 237 = 136%.
		{"started two days ago", row("2026-12-13", ""), 30, 136, false},
		{"starts after the window", row("2026-12-20", ""), 30, 0, true},
		{"ended before the window", row("2026-09-01", "2026-10-01"), 30, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows, items := EvaluateGoogleMonitor([]model.AccountCampaignMetrics{tc.row}, tc.days, googleTestNow, "USD")
			if len(rows) != 1 {
				t.Fatalf("rows = %+v, want one", rows)
			}
			if rows[0].Metrics.PacingUnknown != tc.wantUnknown || rows[0].PacingPct != tc.wantPct {
				t.Fatalf("pacing = %v%% (unknown %v), want %v%% (unknown %v)",
					rows[0].PacingPct, rows[0].Metrics.PacingUnknown, tc.wantPct, tc.wantUnknown)
			}
			for _, it := range items {
				if tc.wantPct >= 50 && strings.Contains(it.Issue, "Only spending") {
					t.Errorf("underspending item %q on a campaign pacing at %v%%", it.Issue, tc.wantPct)
				}
			}
		})
	}
}

// The underspending item's expected figure is the flight-clipped one the percentage used.
func TestEvaluateGoogleMonitor_UnderspendingItemUsesActiveDays(t *testing.T) {
	_, items := EvaluateGoogleMonitor([]model.AccountCampaignMetrics{{PlatformCampaignID: "1", Name: "c",
		Status: "ENABLED", BudgetDay: 100, Spend: 50, StartDate: "2026-12-11"}}, 30, googleTestNow, "USD")
	var found bool
	for _, it := range items {
		if strings.Contains(it.Issue, "Only spending 10%") && strings.Contains(it.Issue, "vs 500.00") {
			found = true
		}
	}
	if !found {
		t.Errorf("items = %+v, want the underspending item at 10%% of 500.00 expected", items)
	}
}

// TestGoogleActionItems_LimitedReadsPrimaryStatus pins #815: "limited by Google" fires from
// campaign.primary_status, names Google's reasons, and never from campaign.status, which Google
// never sets to LIMITED.
func TestGoogleActionItems_LimitedReadsPrimaryStatus(t *testing.T) {
	limited := func(items []model.AccountMonitorActionItem) *model.AccountMonitorActionItem {
		for i := range items {
			if strings.Contains(items[i].Issue, "limited by Google") {
				return &items[i]
			}
		}
		return nil
	}
	row := model.AccountCampaignMetrics{PlatformCampaignID: "c1", Name: "c", Status: "ENABLED",
		PrimaryStatus: "LIMITED", PrimaryStatusReasons: []string{"BUDGET_CONSTRAINED", "SEARCH_VOLUME_LIMITED"},
		BudgetDay: 50, Impressions: 10, Clicks: 1, IsSearchChannel: true}
	it := limited(googleActionItems(row, 0, model.MonitorPacingNormal, 1, "USD"))
	if it == nil || it.Priority != model.MonitorPriorityMed {
		t.Fatalf("limited item = %+v, want a MED item for primary_status LIMITED (#826)", it)
	}
	if !strings.Contains(it.Issue, "(BUDGET_CONSTRAINED, SEARCH_VOLUME_LIMITED)") {
		t.Errorf("issue %q, want Google's reasons listed", it.Issue)
	}

	for _, r := range []model.AccountCampaignMetrics{
		{Status: "ENABLED", PrimaryStatus: "ELIGIBLE", BudgetDay: 50, Impressions: 10, Clicks: 1},
		{Status: "LIMITED", BudgetDay: 50, Impressions: 10, Clicks: 1},
	} {
		if it := limited(googleActionItems(r, 0, model.MonitorPacingNormal, 1, "USD")); it != nil {
			t.Errorf("row %+v raised %+v; only primary_status LIMITED may", r, it)
		}
	}
}

// TestGoogleActionItems_KeywordAdviceIsSearchOnly pins #816: the rules whose advice mentions
// keywords (limited, underspending, high average CPC) keep it for a SEARCH campaign and give
// non-keyword advice to every other channel, which holds no keywords.
func TestGoogleActionItems_KeywordAdviceIsSearchOnly(t *testing.T) {
	base := model.AccountCampaignMetrics{PlatformCampaignID: "c1", Name: "c", Status: "ENABLED",
		PrimaryStatus: "LIMITED", BudgetDay: 50, Spend: 60, Clicks: 11, Impressions: 100}
	for _, search := range []bool{true, false} {
		row := base
		row.IsSearchChannel = search
		items := googleActionItems(row, 20, model.MonitorPacingUnderspending, 1, "USD")
		fired := map[string]bool{}
		for _, it := range items {
			for _, rule := range []string{"limited by Google", "Only spending", "Avg CPC is"} {
				if !strings.Contains(it.Issue, rule) {
					continue
				}
				fired[rule] = true
				mentions := strings.Contains(strings.ToLower(it.Action), "keyword")
				if mentions != search {
					t.Errorf("search=%v rule %q action %q: mentions keywords = %v, want %v", search, rule, it.Action, mentions, search)
				}
			}
		}
		if len(fired) != 3 {
			t.Fatalf("search=%v fired %v, want all three keyword-advice rules: %+v", search, fired, items)
		}
	}
}

// A LIMITED campaign Google limits by budget alone is told to raise its budget, and gets no
// LIMITED item at all when the constrained-pacing item already says so (review of #815).
func TestGoogleActionItems_LimitedByBudget(t *testing.T) {
	row := model.AccountCampaignMetrics{PlatformCampaignID: "c1", Name: "c", Status: "ENABLED", IsSearchChannel: true,
		PrimaryStatus: "LIMITED", PrimaryStatusReasons: []string{"BUDGET_CONSTRAINED"},
		BudgetDay: 50, Spend: 55, Impressions: 85000, Clicks: 900}
	limitedItems := func(label model.MonitorPacingLabel) []model.AccountMonitorActionItem {
		var out []model.AccountMonitorActionItem
		for _, it := range googleActionItems(row, 110, label, 1, "USD") {
			if strings.Contains(it.Issue, "limited by Google") {
				out = append(out, it)
			}
		}
		return out
	}
	got := limitedItems(model.MonitorPacingNormal)
	if len(got) != 1 || got[0].Priority != model.MonitorPriorityMed || !strings.Contains(got[0].Action, "Raise the daily budget") || strings.Contains(got[0].Issue, "only") {
		t.Errorf("limited items = %+v, want one MED item advising a budget raise without \"only N impressions\"", got)
	}
	if got := limitedItems(model.MonitorPacingConstrained); len(got) != 0 {
		t.Errorf("limited items with constrained pacing = %+v, want none: the pacing item says it", got)
	}
}

// A total-budget campaign Google limits by budget is told to raise the total or shorten the
// flight, never to raise a daily budget it does not have (#962).
func TestGoogleActionItems_LimitedByTotalBudget(t *testing.T) {
	row := model.AccountCampaignMetrics{PlatformCampaignID: "c1", Name: "c", Status: "ENABLED", IsSearchChannel: true,
		PrimaryStatus: "LIMITED", PrimaryStatusReasons: []string{"BUDGET_CONSTRAINED"},
		TotalBudget: 1500, Spend: 55, Impressions: 85000, Clicks: 900}
	var got []model.AccountMonitorActionItem
	for _, it := range googleActionItems(row, 0, model.MonitorPacingNormal, 1, "USD") {
		if strings.Contains(it.Issue, "limited by Google") {
			got = append(got, it)
		}
	}
	if len(got) != 1 || !strings.Contains(got[0].Action, "total budget") || !strings.Contains(got[0].Action, "shorten its flight") ||
		strings.Contains(got[0].Action, "daily budget") {
		t.Errorf("limited items = %+v, want one advising a larger total or a shorter flight, not a daily budget", got)
	}
}

// TestGoogleActionItems_DisapprovedAds pins #847, matching lfx-self-serve#7406's BFF rule: one HIGH
// item per serving campaign whose primary status reasons include HAS_ADS_DISAPPROVED; none on a
// PAUSED, REMOVED or ENDED campaign; and it replaces the LIMITED item when it is the only reason.
func TestGoogleActionItems_DisapprovedAds(t *testing.T) {
	find := func(items []model.AccountMonitorActionItem, sub string) []model.AccountMonitorActionItem {
		var out []model.AccountMonitorActionItem
		for _, it := range items {
			if strings.Contains(it.Issue, sub) {
				out = append(out, it)
			}
		}
		return out
	}
	const disapproved = "Google disapproved at least one ad"
	cases := []struct {
		name            string
		primary         string
		reasons         []string
		wantDisapproved bool
		wantLimited     bool
	}{
		{"limited, only reason", "LIMITED", []string{"HAS_ADS_DISAPPROVED"}, true, false},
		{"limited, with another reason", "LIMITED", []string{"HAS_ADS_DISAPPROVED", "SEARCH_VOLUME_LIMITED"}, true, true},
		{"eligible", "ELIGIBLE", []string{"HAS_ADS_DISAPPROVED"}, true, false},
		{"no primary status", "", []string{"HAS_ADS_DISAPPROVED"}, true, false},
		{"paused", "PAUSED", []string{"HAS_ADS_DISAPPROVED"}, false, false},
		{"removed", "REMOVED", []string{"HAS_ADS_DISAPPROVED"}, false, false},
		{"ended", "ENDED", []string{"HAS_ADS_DISAPPROVED"}, false, false},
		{"limited, other reason", "LIMITED", []string{"SEARCH_VOLUME_LIMITED"}, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			row := model.AccountCampaignMetrics{PlatformCampaignID: "c1", Name: "c", Status: "ENABLED", IsSearchChannel: true,
				PrimaryStatus: tc.primary, PrimaryStatusReasons: tc.reasons, BudgetDay: 50, Impressions: 10, Clicks: 1}
			items := googleActionItems(row, 0, model.MonitorPacingNormal, 1, "USD")
			got := find(items, disapproved)
			if !tc.wantDisapproved {
				if len(got) != 0 {
					t.Errorf("disapproved items = %+v, want none", got)
				}
			} else if len(got) != 1 || got[0].Priority != model.MonitorPriorityHigh || got[0].CampaignID != "c1" ||
				got[0].Action != googleDisapprovedAdsAction {
				t.Errorf("disapproved items = %+v, want one HIGH item for c1 with the fix-and-resubmit action", got)
			}
			wantLimited := 0
			if tc.wantLimited {
				wantLimited = 1
			}
			if limited := find(items, "limited by Google"); len(limited) != wantLimited {
				t.Errorf("limited items = %+v, want %d", limited, wantLimited)
			}
		})
	}
}

// The LIMITED advice never offers the bid or match-type fix when a disapproved ad is the only
// reason (#847).
func TestGoogleLimitedAdvice_DisapprovedOnly(t *testing.T) {
	for _, search := range []bool{true, false} {
		m := model.AccountCampaignMetrics{IsSearchChannel: search, PrimaryStatus: "LIMITED", PrimaryStatusReasons: []string{"HAS_ADS_DISAPPROVED"}}
		got := googleLimitedAdvice(m)
		if got != googleDisapprovedAdsAction {
			t.Errorf("search=%v advice = %q, want the disapproved-ad action", search, got)
		}
		for _, w := range []string{"bid", "match type", "keyword"} {
			if strings.Contains(strings.ToLower(got), w) {
				t.Errorf("search=%v advice %q mentions %q", search, got, w)
			}
		}
	}
}

// A campaign total budget (G16) reads BudgetDay 0 because Google sends only the total. It is
// not a placeholder daily budget, and with no daily amount its pacing is unknown, not
// underspending.
func TestEvaluateGoogleMonitor_TotalBudgetIsNotAPlaceholder(t *testing.T) {
	rows := []model.AccountCampaignMetrics{
		{PlatformCampaignID: "1", Name: "KubeCon NA 2026", Status: "enabled", TotalBudget: 500, Spend: 40, Impressions: 2000, Clicks: 40, Ctr: 2},
	}
	out, items := EvaluateGoogleMonitor(rows, 7, googleTestNow, "USD")
	if len(out) != 1 || !out[0].Metrics.PacingUnknown {
		t.Fatalf("rows = %+v, want one row with PacingUnknown", out)
	}
	for _, it := range items {
		if strings.Contains(it.Issue, "placeholder") || strings.Contains(it.Issue, "daily budget") {
			t.Errorf("item %q, want no daily-budget item on a total budget", it.Issue)
		}
	}
}
