// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package rules

import (
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// metaAndReddit runs one row through both evaluators over the 7 days ending 2026-07-30.
var metaAndReddit = map[string]func(model.AccountCampaignMetrics) ([]model.AccountMonitorRow, []model.AccountMonitorActionItem){
	"meta": func(m model.AccountCampaignMetrics) ([]model.AccountMonitorRow, []model.AccountMonitorActionItem) {
		return evalMeta([]model.AccountCampaignMetrics{m}, 7, pacingNow)
	},
	"reddit": func(m model.AccountCampaignMetrics) ([]model.AccountMonitorRow, []model.AccountMonitorActionItem) {
		return EvaluateRedditMonitor([]model.AccountCampaignMetrics{m}, 7, pacingNow)
	},
}

var pacingNow = time.Date(2026, 7, 30, 15, 0, 0, 0, time.UTC)

// TestMetaRedditMonitor_LifetimeOnPlanRaisesNothing: a 9,000 budget over 90 days, read on day 60
// over 7 days and spending 100 a day, is on plan. Reddit compared those 700 with the plan since
// the flight started, about 6,000, and raised a HIGH "Underspending at 12%" (#1235).
func TestMetaRedditMonitor_LifetimeOnPlanRaisesNothing(t *testing.T) {
	for name, eval := range metaAndReddit {
		t.Run(name, func(t *testing.T) {
			out, items := eval(model.AccountCampaignMetrics{PlatformCampaignID: "1", Name: "c", Status: "ACTIVE",
				Impressions: 10000, Clicks: 100, Ctr: 1, TotalBudget: 9000, StartDate: "2026-06-01", EndDate: "2026-08-29", Spend: 630})
			if out[0].Metrics.PacingUnknown || out[0].PacingPct != 90 || out[0].PacingLabel != model.MonitorPacingNormal {
				t.Errorf("row = %+v, want 90%% normal: 630 of the 700 planned for the window", out[0])
			}
			if len(items) != 0 {
				t.Errorf("items = %+v, want none", items)
			}
		})
	}
}

// TestMetaRedditMonitor_FirstDayIsUnknown: a campaign that started today or yesterday (UTC) may
// have run less than one full day, so it reads unknown and raises no underspending item. It is
// paced from the day after (#1235).
func TestMetaRedditMonitor_FirstDayIsUnknown(t *testing.T) {
	budgets := map[string]model.AccountCampaignMetrics{
		"daily":    {BudgetDay: 100},
		"lifetime": {TotalBudget: 3000, EndDate: "2026-08-29"},
	}
	for name, eval := range metaAndReddit {
		for budget, m := range budgets {
			for start, unknown := range map[string]bool{"2026-07-30": true, "2026-07-29": true, "2026-07-28": false} {
				t.Run(name+"/"+budget+"/"+start, func(t *testing.T) {
					m.PlatformCampaignID, m.Name, m.Status, m.StartDate = "1", "c", "ACTIVE", start
					m.Impressions, m.Clicks, m.Ctr, m.Spend = 500, 5, 1, 4
					out, items := eval(m)
					if out[0].Metrics.PacingUnknown != unknown {
						t.Errorf("PacingUnknown = %v, want %v", out[0].Metrics.PacingUnknown, unknown)
					}
					if (len(items) == 0) != unknown {
						t.Errorf("items = %+v, want some only once the campaign is paced", items)
					}
				})
			}
		}
	}
}

// TestMetaRedditMonitor_PausedIsNotEvaluated: a paused campaign reads unknown and raises nothing,
// whatever it did before the pause (#1235). The same row, active, raises items on both platforms.
func TestMetaRedditMonitor_PausedIsNotEvaluated(t *testing.T) {
	zero := 0.0
	m := model.AccountCampaignMetrics{PlatformCampaignID: "1", Name: "c", BudgetDay: 100, StartDate: "2026-06-01",
		Impressions: 200000, Clicks: 200, Ctr: 0.1, Spend: 10, Conversions: &zero}
	for name, eval := range metaAndReddit {
		t.Run(name, func(t *testing.T) {
			m.Status = "ACTIVE"
			if _, items := eval(m); len(items) != 3 {
				t.Fatalf("active items = %+v, want underspending, low CTR and no conversions", items)
			}
			m.Status = "PAUSED"
			out, items := eval(m)
			if len(items) != 0 {
				t.Errorf("paused items = %+v, want none", items)
			}
			if !out[0].Metrics.PacingUnknown || out[0].Metrics.Spend != 10 {
				t.Errorf("paused row = %+v, want pacing unknown and its metrics kept", out[0])
			}
		})
	}
}

// TestRedditPacingPct_FlightLastDay: LFX ends a Reddit campaign at 00:00 UTC of its end date, so
// nothing is delivered on EndDate itself. FlightLastDay carries the last day that counts, for the
// length of a lifetime flight and for the window's end; without it EndDate is used.
func TestRedditPacingPct_FlightLastDay(t *testing.T) {
	lifetime := model.AccountCampaignMetrics{TotalBudget: 1000, StartDate: "2026-07-20", EndDate: "2026-07-30", FlightLastDay: "2026-07-29", Spend: 600}
	// Ten days at 100, six of them (07-24..07-29) in the window.
	if pct, ok := redditPacingPct(lifetime, 7, pacingNow); !ok || pct != 100 {
		t.Errorf("lifetime = %v (computable %v), want 100", pct, ok)
	}
	daily := model.AccountCampaignMetrics{BudgetDay: 100, StartDate: "2026-07-20", EndDate: "2026-07-30", FlightLastDay: "2026-07-29", Spend: 600}
	if pct, ok := redditPacingPct(daily, 7, pacingNow); !ok || pct != 100 {
		t.Errorf("daily = %v (computable %v), want 100", pct, ok)
	}
	openEnded := model.AccountCampaignMetrics{TotalBudget: 1000, StartDate: "2026-07-01", Spend: 600}
	if pct, ok := redditPacingPct(openEnded, 7, pacingNow); ok {
		t.Errorf("open-ended lifetime budget paced at %v, want not computable", pct)
	}
}
