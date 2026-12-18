// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package rules

import (
	"strings"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// TestLinkedinPacingPct_IsUnrounded pins the property called out at length in
// model.AccountMonitorRow.PacingPct's doc comment: LinkedIn, uniquely among the four
// platforms, does NOT round its pacing percentage. A spend/expected ratio chosen to produce a
// non-integral percentage must come back with its fractional part intact.
func TestLinkedinPacingPct_IsUnrounded(t *testing.T) {
	now := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	m := model.AccountCampaignMetrics{
		BudgetDay: 3, // flightDays=1 (days=1, no schedule dates) => expected = 3*1 = 3
		Spend:     1,
	}
	pct := linkedinPacingPct(m, 1, now)
	want := 1.0 / 3.0 * 100 // = 33.333...
	if pct == 33 {
		t.Fatalf("pacingPct = %v looks rounded; LinkedIn's pacing percentage must stay fractional", pct)
	}
	if diff := pct - want; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("pacingPct = %v, want %v (unrounded)", pct, want)
	}
}

// TestLinkedinPacingPct_DaylightSavingDoesNotShiftTheWindow pins the window's day count to the
// calendar, whatever zone the caller's clock carries, in both the daily and the total-budget
// branch. With `now` in a zone with daylight saving, AddDate(0, 0, -29) used to land 29 days and
// one hour back for the 30 days after a fall-back transition (Los Angeles from 2026-11-01, Berlin
// from 2026-10-25, Sydney from 2026-04-05), and math.Ceil turned that hour into a 30th day: 600
// against 100/day read 20% rather than 600/2900 ≈ 20.69%. Every day of 2026, at several local
// hours, in each zone.
func TestLinkedinPacingPct_DaylightSavingDoesNotShiftTheWindow(t *testing.T) {
	// The total-budget row's flight (1095 days, so 100/day) spans all of 2026, which makes the
	// 30-day window the effective one, as in the daily row.
	rows := map[string]model.AccountCampaignMetrics{
		"daily": {BudgetDay: 100, Spend: 600},
		"total": {TotalBudget: 109500, Spend: 600, StartDate: "2025-01-01", EndDate: "2028-01-01"},
	}
	want := 600.0 / 2900 * 100
	for _, name := range []string{"UTC", "America/Los_Angeles", "Europe/Berlin", "Australia/Sydney"} {
		loc, err := time.LoadLocation(name)
		if err != nil {
			t.Fatalf("LoadLocation(%q): %v", name, err)
		}
		for d := time.Date(2026, 1, 1, 0, 0, 0, 0, loc); d.Year() == 2026; d = d.AddDate(0, 0, 1) {
			for _, hour := range []int{0, 9, 16, 23} {
				now := d.Add(time.Duration(hour) * time.Hour)
				for branch, m := range rows {
					if got := linkedinPacingPct(m, 30, now); got < want-1e-9 || got > want+1e-9 {
						t.Errorf("%s %s: pacing = %v%%, want %v%%", branch, now.Format(time.RFC3339), got, want)
					}
				}
			}
		}
	}
}

// TestLinkedinPacingPct_LifetimeWithDailyCap pins #584's pacing: a campaign carrying both a
// totalBudget and a dailyBudget is paced against the daily cap when it has no end (LinkedIn's
// continuous schedule for the pair), and against the smaller expectation when it has one. A
// lifetime-only campaign is paced exactly as before.
func TestLinkedinPacingPct_LifetimeWithDailyCap(t *testing.T) {
	now := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	// days=7 → rangeStart 2026-06-09, a 6-day window up to now.
	cases := []struct {
		name string
		m    model.AccountCampaignMetrics
		want float64
	}{
		{
			// Daily expectation 20*6 = 120. Paced against the total with the flight ending
			// "today" it would be 1000/14*6 ≈ 428.6, reading 28% for a campaign at its cap.
			name: "both budgets, no end: paced against the daily cap",
			m:    model.AccountCampaignMetrics{TotalBudget: 1000, BudgetDay: 20, StartDate: "2026-06-01", Spend: 120},
			want: 100,
		},
		{
			// A $100 total under a $50 cap, started on the window's first day, spent its whole
			// total inside the window and stopped. The cap alone expects 50*6 = 300 and would
			// read 33% (underspending); the campaign can never spend more than its total, so the
			// expectation is 100 and it reads 100%. (The total spread over the days elapsed,
			// 100/6*6, is not what binds: with no end the cap and the total are.)
			name: "both budgets, no end, total reached in the window: capped at the total",
			m:    model.AccountCampaignMetrics{TotalBudget: 100, BudgetDay: 50, StartDate: "2026-06-09", Spend: 100},
			want: 100,
		},
		{
			// Total expectation 1000/30*6 = 200, daily 120: the smaller binds.
			name: "both budgets with an end: the smaller expectation",
			m:    model.AccountCampaignMetrics{TotalBudget: 1000, BudgetDay: 20, StartDate: "2026-06-01", EndDate: "2026-07-01", Spend: 120},
			want: 100,
		},
		{
			name: "lifetime only: unchanged",
			m:    model.AccountCampaignMetrics{TotalBudget: 1000, StartDate: "2026-06-01", EndDate: "2026-07-01", Spend: 200},
			want: 100,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := linkedinPacingPct(tc.m, 7, now)
			if diff := got - tc.want; diff > 1e-9 || diff < -1e-9 {
				t.Fatalf("pacingPct = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestLinkedinExpectedSpend_CappedNoEndNeverExceedsTotal pins the expectation itself for a
// campaign that reached its total before the window and stopped: window spend 0, so the
// percentage is 0 whatever the denominator, but what it is measured against must be the $100 total
// it could still have had, not the $20 cap times the window's 6 days ($120), which it can never
// spend. With no SpendBeforeWindow read, the total, not the remainder, is the cap.
func TestLinkedinExpectedSpend_CappedNoEndNeverExceedsTotal(t *testing.T) {
	now := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	m := model.AccountCampaignMetrics{TotalBudget: 100, BudgetDay: 20, StartDate: "2026-06-01", Spend: 0}
	if got := linkedinExpectedSpend(m, 7, now); got != 100 {
		t.Fatalf("expected spend = %v, want the total 100 (not the cap's 20*6 = 120)", got)
	}
	// A total larger than the cap's window still leaves the cap binding.
	m.TotalBudget = 1000
	if got := linkedinExpectedSpend(m, 7, now); got != 120 {
		t.Fatalf("expected spend = %v, want the cap's 120", got)
	}
}

// TestEvaluateLinkedInMonitor_CappedNoEndLastWindowIsNotUnderspending is #636's case: a $1,000
// total under a $20 cap, $960 spent before its last window, which spends the remaining $40. Paced
// against the whole total the window expects the cap's 20*6 = 120 and reads 33%, a HIGH
// "Underspending" item on a campaign that is just finishing its budget. Paced against what
// remains it expects $40 and reads 100%.
func TestEvaluateLinkedInMonitor_CappedNoEndLastWindowIsNotUnderspending(t *testing.T) {
	now := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	before := 960.0
	m := model.AccountCampaignMetrics{PlatformCampaignID: "1", Name: "c", Status: "ACTIVE",
		TotalBudget: 1000, BudgetDay: 20, StartDate: "2026-04-21", Spend: 40,
		Impressions: 10000, Clicks: 100, SpendBeforeWindow: &before}
	rows, items := EvaluateLinkedInMonitor([]model.AccountCampaignMetrics{m}, 7, now, "USD")
	if len(rows) != 1 || rows[0].PacingPct != 100 || rows[0].PacingLabel == model.MonitorPacingUnderspending {
		t.Fatalf("row = %+v, want 100%% pacing against the $40 that remained", rows)
	}
	for _, it := range items {
		if strings.Contains(it.Issue, "Underspending") {
			t.Errorf("underspending item %q raised for a campaign spending the last of its total", it.Issue)
		}
	}
}

// TestEvaluateLinkedInMonitor_CappedNoEndTotalSpentBeforeWindowIsUnknown: a capped campaign with
// no end whose whole total went before the window had nothing to spend in it. There is no
// expectation to pace against, so the row is unknown pacing rather than 0% underspending.
func TestEvaluateLinkedInMonitor_CappedNoEndTotalSpentBeforeWindowIsUnknown(t *testing.T) {
	now := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	before := 1000.0
	m := model.AccountCampaignMetrics{PlatformCampaignID: "1", Name: "c", Status: "ACTIVE",
		TotalBudget: 1000, BudgetDay: 20, StartDate: "2026-04-21", SpendBeforeWindow: &before}
	rows, items := EvaluateLinkedInMonitor([]model.AccountCampaignMetrics{m}, 7, now, "USD")
	if len(rows) != 1 || !rows[0].Metrics.PacingUnknown || rows[0].PacingLabel == model.MonitorPacingUnderspending {
		t.Fatalf("row = %+v, want unknown pacing", rows)
	}
	for _, it := range items {
		if strings.Contains(it.Issue, "Underspending") {
			t.Errorf("underspending item %q raised for a campaign whose total was already spent", it.Issue)
		}
	}
}

// TestEvaluateLinkedInMonitor_CappedNoEndStoppedJustShortOfTotalIsUnknown: LinkedIn stops a
// lifetime budget once the next auction win could overrun it, so a campaign can end $0.30 short of
// its $1,000 total. Paced against that $0.30 its $0 window reads 0%, a HIGH "Underspending" on a
// finished campaign; a remainder under a tenth of the $20 cap counts as spent, so the row is
// unknown pacing. A remainder of a tenth of the cap or more is still paced.
func TestEvaluateLinkedInMonitor_CappedNoEndStoppedJustShortOfTotalIsUnknown(t *testing.T) {
	now := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name        string
		before      float64
		wantUnknown bool
	}{
		{"30 cents left", 999.70, true},
		{"just under a tenth of the cap left", 998.01, true},
		{"a tenth of the cap left", 998, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := tc.before
			m := model.AccountCampaignMetrics{PlatformCampaignID: "1", Name: "c", Status: "ACTIVE",
				TotalBudget: 1000, BudgetDay: 20, StartDate: "2026-04-21", SpendBeforeWindow: &before}
			rows, items := EvaluateLinkedInMonitor([]model.AccountCampaignMetrics{m}, 7, now, "USD")
			if len(rows) != 1 || rows[0].Metrics.PacingUnknown != tc.wantUnknown {
				t.Fatalf("row = %+v, want PacingUnknown=%v", rows, tc.wantUnknown)
			}
			if !tc.wantUnknown {
				return
			}
			for _, it := range items {
				if strings.Contains(it.Issue, "Underspending") {
					t.Errorf("underspending item %q raised for a campaign LinkedIn stopped just short of its total", it.Issue)
				}
			}
		})
	}
}

// TestLinkedinActionItems_UnderspendingAndConstrained exercise the two label-driven rules and
// the CTR/conversions/paused rules in isolation.
func TestLinkedinActionItems_UnderspendingAndConstrained(t *testing.T) {
	base := model.AccountCampaignMetrics{PlatformCampaignID: "c1", Name: "c"}

	t.Run("underspending label is HIGH", func(t *testing.T) {
		items := linkedinActionItems(base, 10, model.MonitorPacingUnderspending, "USD")
		mustContainIssue(t, items, "Underspending", model.MonitorPriorityHigh)
	})
	t.Run("constrained label is MED", func(t *testing.T) {
		items := linkedinActionItems(base, 95, model.MonitorPacingConstrained, "USD")
		mustContainIssue(t, items, "Budget constrained", model.MonitorPriorityMed)
	})
	t.Run("overspending label also fires the constrained MED rule", func(t *testing.T) {
		// linkedinActionItems' constrained rule is `label == constrained || label ==
		// overspending` — both share the same MED item, matching the ported "the 130
		// overspending member is dead" oddity: overspending never gets its own message here.
		items := linkedinActionItems(base, 150, model.MonitorPacingOverspending, "USD")
		mustContainIssue(t, items, "Budget constrained", model.MonitorPriorityMed)
	})
	t.Run("low CTR is MED", func(t *testing.T) {
		row := base
		row.Ctr = 0.1
		row.Impressions = 5000
		items := linkedinActionItems(row, 0, model.MonitorPacingNormal, "USD")
		mustContainIssue(t, items, "Low CTR", model.MonitorPriorityMed)
	})
	t.Run("clicks without conversions is MED", func(t *testing.T) {
		row := base
		row.Clicks = 51
		row.Conversions = floatPtr(0)
		items := linkedinActionItems(row, 0, model.MonitorPacingNormal, "USD")
		mustContainIssue(t, items, "Clicks without conversions", model.MonitorPriorityMed)
	})
	t.Run("paused with real budget is LOW", func(t *testing.T) {
		row := base
		row.Status = "PAUSED"
		row.TotalBudget = 20
		items := linkedinActionItems(row, 0, model.MonitorPacingNormal, "USD")
		mustContainIssue(t, items, "PAUSED with real budget", model.MonitorPriorityLow)
	})
}

func mustContainIssue(t *testing.T, items []model.AccountMonitorActionItem, substr string, wantPriority model.MonitorPriority) {
	t.Helper()
	for _, it := range items {
		if strings.Contains(it.Issue, substr) {
			if it.Priority != wantPriority {
				t.Errorf("priority = %q, want %q for issue %q", it.Priority, wantPriority, it.Issue)
			}
			return
		}
	}
	t.Errorf("no action item contained %q among %+v", substr, items)
}

// TestEvaluateLinkedInMonitor_SkipsFetchFailedRows mirrors
// TestEvaluateGoogleMonitor_SkipsFetchFailedRows: a FetchFailed row's zero-value metrics must
// not be run through pacing/action-item evaluation, but the row itself must still be returned.
func TestEvaluateLinkedInMonitor_SkipsFetchFailedRows(t *testing.T) {
	now := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	rows := []model.AccountCampaignMetrics{
		{PlatformCampaignID: "1", Name: "Failed Fetch", Status: "ACTIVE", BudgetDay: 50, FetchFailed: true},
	}
	out, items := EvaluateLinkedInMonitor(rows, 30, now, "USD")
	if len(out) != 1 {
		t.Fatalf("got %d rows, want 1 — a FetchFailed row must still be returned: %+v", len(out), out)
	}
	if !out[0].Metrics.FetchFailed || !out[0].Metrics.PacingUnknown {
		t.Errorf("FetchFailed row = %+v, want FetchFailed=true and PacingUnknown=true — a failed fetch must not report a computed pacing verdict", out[0])
	}
	// PacingLabel keeps its zero-value "normal" placeholder rather than going unset — pacing_label
	// is a required enum with no "unknown" member; PacingUnknown=true is the signal not to trust it.
	if out[0].PacingLabel != model.MonitorPacingNormal {
		t.Errorf("FetchFailed row PacingLabel = %q, want the documented placeholder %q", out[0].PacingLabel, model.MonitorPacingNormal)
	}
	if len(items) != 0 {
		t.Errorf("FetchFailed row produced action items, want none: %+v", items)
	}
}

// TestLinkedinLowCtr_ZeroCtrIsTheWorstCaseNotAnExemption is the regression test for the guard
// this port carried from linkedin-ads.service.ts: `ctr > 0 && ctr < 0.3`. A 0% CTR is the worst
// possible case of the condition the rule exists to detect, and it was the one case excluded.
//
// LinkedIn is also the only one of the four platforms with no "impressions but no clicks" rule
// (googleActionItems has one), so nothing else caught it either: a campaign with half a million
// impressions and not one click produced no action item at all, while one at 0.29% produced a
// MED. Both halves are asserted here, since the rule is only correct with both.
func TestLinkedinLowCtr_ZeroCtrIsTheWorstCaseNotAnExemption(t *testing.T) {
	served := model.AccountCampaignMetrics{
		PlatformCampaignID: "c1", Name: "c", Impressions: 500000, Clicks: 0, Ctr: 0,
	}
	items := linkedinActionItems(served, 0, model.MonitorPacingNormal, "USD")
	mustContainIssue(t, items, "Low CTR", model.MonitorPriorityMed)
}

// TestLinkedinLowCtr_NeedsVolumeBeforeItMeansAnything pins the other half. Removing the `ctr > 0`
// exclusion without an impressions floor would fire "Low CTR: 0.00%" on every campaign that has
// not been served yet — turning the fix above into a false alert on every new campaign. Meta,
// Reddit and Google all gate this rule on volume; LinkedIn did not, and now does.
func TestLinkedinLowCtr_NeedsVolumeBeforeItMeansAnything(t *testing.T) {
	for _, impressions := range []int64{0, 1, linkedinMinImpressions} {
		row := model.AccountCampaignMetrics{
			PlatformCampaignID: "c1", Name: "c", Impressions: impressions, Ctr: 0,
		}
		for _, it := range linkedinActionItems(row, 0, model.MonitorPacingNormal, "USD") {
			if strings.Contains(it.Issue, "Low CTR") {
				t.Errorf("impressions = %d: emitted %q; the floor is exclusive (> %d), and a "+
					"campaign with no delivery has no CTR to judge",
					impressions, it.Issue, linkedinMinImpressions)
			}
		}
	}
}

// A row the dispatcher marked PacingUnknown (its budget's currency disagrees with another budget
// on the account) is not paced and raises no pacing item, even though it has a budget and spend.
func TestEvaluateLinkedInMonitor_CurrencyMismatchIsUnknownPacing(t *testing.T) {
	now := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	m := model.AccountCampaignMetrics{PlatformCampaignID: "1", Name: "c", Status: "ACTIVE",
		BudgetDay: 100, Spend: 1, Impressions: 10, Clicks: 1, PacingUnknown: true}
	rows, items := EvaluateLinkedInMonitor([]model.AccountCampaignMetrics{m}, 30, now, "USD")
	if len(rows) != 1 || !rows[0].Metrics.PacingUnknown || rows[0].PacingPct != 0 {
		t.Fatalf("row = %+v, want unknown pacing", rows)
	}
	for _, it := range items {
		if strings.Contains(it.Issue, "pacing") {
			t.Errorf("pacing item %q raised for a row whose pacing is unknown", it.Issue)
		}
	}
	m.PacingUnknown = false
	rows, _ = EvaluateLinkedInMonitor([]model.AccountCampaignMetrics{m}, 30, now, "USD")
	if rows[0].Metrics.PacingUnknown || rows[0].PacingPct == 0 {
		t.Errorf("row = %+v, want it paced once the mismatch flag is clear", rows[0])
	}
}

func intPtr(n int) *int { return &n }

// TestLinkedinActionItems_NoCreatives ports the BFF's first action-item branch (#693): an ACTIVE
// campaign whose creative count was read as zero gets the HIGH "No ad creatives" item, and, as in
// the BFF's else-if, no Underspending item restating the same cause. A count that was not read
// (nil) raises nothing, nor does a PAUSED campaign or one holding a creative.
func TestLinkedinActionItems_NoCreatives(t *testing.T) {
	const issue = "No ad creatives — campaign cannot deliver"
	tests := []struct {
		name          string
		status        string
		count         *int
		label         model.MonitorPacingLabel
		wantNoCreativ bool
		wantUnder     bool
	}{
		{"active with zero creatives is HIGH and replaces underspending", "ACTIVE", intPtr(0), model.MonitorPacingUnderspending, true, false},
		{"active with zero creatives on normal pacing", "ACTIVE", intPtr(0), model.MonitorPacingNormal, true, false},
		{"unknown count raises nothing and leaves underspending", "ACTIVE", nil, model.MonitorPacingUnderspending, false, true},
		{"a creative means no item", "ACTIVE", intPtr(1), model.MonitorPacingUnderspending, false, true},
		{"paused with zero creatives raises nothing", "PAUSED", intPtr(0), model.MonitorPacingNormal, false, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := model.AccountCampaignMetrics{PlatformCampaignID: "c1", Name: "c", Status: tc.status, CreativeCount: tc.count}
			items := linkedinActionItems(m, 10, tc.label, "USD")
			var gotNoCreatives, gotUnder bool
			for _, it := range items {
				if it.Issue == issue {
					gotNoCreatives = true
					if it.Priority != model.MonitorPriorityHigh || it.Action != "Upload ad images and copy in LinkedIn Campaign Manager to start delivery" {
						t.Errorf("no-creatives item = %+v, want HIGH with the BFF's action", it)
					}
				}
				if strings.HasPrefix(it.Issue, "Underspending") {
					gotUnder = true
				}
			}
			if gotNoCreatives != tc.wantNoCreativ || gotUnder != tc.wantUnder {
				t.Errorf("no creatives=%v underspending=%v, want %v and %v; items %+v", gotNoCreatives, gotUnder, tc.wantNoCreativ, tc.wantUnder, items)
			}
		})
	}
}

// TestEvaluateLinkedInMonitor_NoCreativesWithoutBudget: a budget-less ACTIVE campaign takes the
// unknown-pacing row, and still gets the "No ad creatives" item, sorted with the HIGH items.
func TestEvaluateLinkedInMonitor_NoCreativesWithoutBudget(t *testing.T) {
	now := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	rows := []model.AccountCampaignMetrics{
		{PlatformCampaignID: "1", Name: "Paused", Status: "PAUSED", TotalBudget: 500},
		{PlatformCampaignID: "2", Name: "Empty", Status: "ACTIVE", CreativeCount: intPtr(0)},
	}
	_, items := EvaluateLinkedInMonitor(rows, 30, now, "USD")
	noCreatives, low := -1, -1
	for i, it := range items {
		if it.CampaignID == "2" && strings.HasPrefix(it.Issue, "No ad creatives") && it.Priority == model.MonitorPriorityHigh {
			noCreatives = i
		}
		if it.Priority == model.MonitorPriorityLow && low < 0 {
			low = i
		}
	}
	if noCreatives < 0 || low < 0 || noCreatives > low {
		t.Errorf("items = %+v, want campaign 2's HIGH \"No ad creatives\" ahead of the LOW paused item", items)
	}
}

// TestLinkedinActionItems_CreativeReview is the decision table for the creative review items
// (#874): which serving state raises which item, and when it stands in for "Underspending".
func TestLinkedinActionItems_CreativeReview(t *testing.T) {
	rejected := func(id string, reasons ...string) model.LinkedInCreativeStatus {
		return model.LinkedInCreativeStatus{CreativeID: id, State: model.LinkedInCreativeRejected, RejectionReasons: reasons}
	}
	tests := []struct {
		name      string
		status    string
		review    *model.LinkedInCreativeReview
		wantIssue string // "" for no review item
		wantPrio  model.MonitorPriority
		wantUnder bool
	}{
		{name: "not read raises nothing", status: "ACTIVE", wantUnder: true},
		{name: "all rejected is HIGH with reasons", status: "ACTIVE",
			review: &model.LinkedInCreativeReview{ServingState: model.LinkedInServingStateAllRejected, Rejected: 2,
				Creatives: []model.LinkedInCreativeStatus{rejected("1", "TEST_ADS", "MISLEADING_CLAIMS"), rejected("2", "TEST_ADS")}},
			wantIssue: "All 2 ad(s) rejected by LinkedIn's review — campaign cannot deliver — MISLEADING_CLAIMS, TEST_ADS", wantPrio: model.MonitorPriorityHigh},
		{name: "held with a rejected ad is HIGH", status: "ACTIVE",
			review:    &model.LinkedInCreativeReview{ServingState: model.LinkedInServingStateAdsHeld, Rejected: 1, InReview: 1},
			wantIssue: "No ad is serving — LinkedIn holds every ad (1 rejected, 0 held, 1 in review)", wantPrio: model.MonitorPriorityHigh},
		{name: "held by LinkedIn is HIGH", status: "ACTIVE",
			review:    &model.LinkedInCreativeReview{ServingState: model.LinkedInServingStateAdsHeld, Held: 1},
			wantIssue: "No ad is serving — LinkedIn holds every ad (0 rejected, 1 held, 0 in review)", wantPrio: model.MonitorPriorityHigh},
		{name: "only in review is MED", status: "ACTIVE",
			review:    &model.LinkedInCreativeReview{ServingState: model.LinkedInServingStateAdsHeld, InReview: 3},
			wantIssue: "No ad is serving yet — 3 ad(s) in LinkedIn's review", wantPrio: model.MonitorPriorityMed},
		{name: "every ad paused is MED", status: "ACTIVE",
			review:    &model.LinkedInCreativeReview{ServingState: model.LinkedInServingStateAdsPaused, Paused: 2},
			wantIssue: "Campaign is ACTIVE but none of its ads is — every ad is paused, a draft or archived", wantPrio: model.MonitorPriorityMed},
		{name: "serving with a rejected ad is MED and keeps Underspending", status: "ACTIVE",
			review:    &model.LinkedInCreativeReview{ServingState: model.LinkedInServingStateServing, Serving: 1, Rejected: 1, Creatives: []model.LinkedInCreativeStatus{rejected("1")}},
			wantIssue: "1 ad(s) rejected by LinkedIn's review", wantPrio: model.MonitorPriorityMed, wantUnder: true},
		{name: "serving cleanly raises nothing", status: "ACTIVE",
			review: &model.LinkedInCreativeReview{ServingState: model.LinkedInServingStateServing, Serving: 2}, wantUnder: true},
		{name: "rejected beside paused names both", status: "ACTIVE",
			review: &model.LinkedInCreativeReview{ServingState: model.LinkedInServingStateAdsPaused, Paused: 1, Rejected: 1,
				Creatives: []model.LinkedInCreativeStatus{rejected("1", "TEST_ADS")}},
			wantIssue: "No ad is serving — 1 paused or draft, 1 rejected, 0 held, 0 in review — TEST_ADS", wantPrio: model.MonitorPriorityMed},
		{name: "campaign hold with a rejected ad is MED", status: "ACTIVE",
			review:    &model.LinkedInCreativeReview{ServingState: model.LinkedInServingStateCampaignHold, CampaignHold: 1, Rejected: 1},
			wantIssue: "1 ad(s) rejected by LinkedIn's review", wantPrio: model.MonitorPriorityMed, wantUnder: true},
		{name: "unknown with a rejected ad is MED", status: "ACTIVE",
			review:    &model.LinkedInCreativeReview{ServingState: model.LinkedInServingStateUnknown, Unknown: 1, Rejected: 1},
			wantIssue: "1 ad(s) rejected by LinkedIn's review", wantPrio: model.MonitorPriorityMed, wantUnder: true},
		{name: "campaign hold raises nothing", status: "ACTIVE",
			review: &model.LinkedInCreativeReview{ServingState: model.LinkedInServingStateCampaignHold, CampaignHold: 1}, wantUnder: true},
		{name: "unknown raises nothing", status: "ACTIVE",
			review: &model.LinkedInCreativeReview{ServingState: model.LinkedInServingStateUnknown, Unknown: 1}, wantUnder: true},
		{name: "a PAUSED campaign raises nothing", status: "PAUSED",
			review: &model.LinkedInCreativeReview{ServingState: model.LinkedInServingStateAllRejected, Rejected: 1}, wantUnder: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := model.AccountCampaignMetrics{PlatformCampaignID: "c1", Name: "c", Status: tc.status, CreativeCount: intPtr(2), CreativeReview: tc.review}
			items := linkedinActionItems(m, 10, model.MonitorPacingUnderspending, "USD")
			var gotIssue string
			var gotUnder bool
			for _, it := range items {
				switch {
				case strings.HasPrefix(it.Issue, "Underspending"):
					gotUnder = true
				case strings.Contains(it.Issue, "LinkedIn") || strings.Contains(it.Issue, "none of its ads") || strings.HasPrefix(it.Issue, "No ad is serving"):
					gotIssue = it.Issue
					if it.Priority != tc.wantPrio || it.CampaignID != "c1" {
						t.Errorf("item = %+v, want priority %s on c1", it, tc.wantPrio)
					}
				}
			}
			if gotIssue != tc.wantIssue || gotUnder != tc.wantUnder {
				t.Errorf("issue %q underspending %v, want %q / %v", gotIssue, gotUnder, tc.wantIssue, tc.wantUnder)
			}
		})
	}
}

// TestLinkedinRejectionReasonsSuffix_Caps names at most linkedinMaxReasonsInIssue distinct reasons.
func TestLinkedinRejectionReasonsSuffix_Caps(t *testing.T) {
	rv := &model.LinkedInCreativeReview{Creatives: []model.LinkedInCreativeStatus{
		{RejectionReasons: []string{"F", "E", "D"}}, {RejectionReasons: []string{"C", "B", "A", "A"}},
	}}
	if got := linkedinRejectionReasonsSuffix(rv); got != " — A, B, C, D, E, …" {
		t.Errorf("suffix = %q", got)
	}
	if got := linkedinRejectionReasonsSuffix(&model.LinkedInCreativeReview{}); got != "" {
		t.Errorf("no reasons: suffix = %q, want empty", got)
	}
}
