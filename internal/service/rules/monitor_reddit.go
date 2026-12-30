// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package rules

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// See monitor_google.go's package-level comment for why this file is a deliberately
// SEPARATE, unshared rule engine.
//
// Ported from lfx-self-serve's reddit-ads.service.ts (the pacing calc inside getRedditAnalytics,
// and buildRedditActionItems).
//
// The pacing LABEL comes from pacingLabelFor (monitor_shared.go). On the BFF side Reddit's
// 50/90/100 are local literals rather than the shared CAMPAIGN_PACING_THRESHOLDS Meta and
// LinkedIn read — linuxfoundation/lfx-self-serve#3019 — so a change to that constant moves
// those two and leaves Reddit behind. Here there is one ladder and no such gap.
//
// The underspend ACTION ITEM is keyed off the pacing LABEL, as it is on the other three
// platforms. The BFF fired it at a hardcoded pacingPct < 40 — a different number from the
// label's own < 50 boundary — so a campaign pacing at 45% was labelled "underspending" and
// never alerted on: the row and the alert disagreed for the whole 40-49% band, and only the
// row was visible. linuxfoundation/lfx-self-serve#3021. One boundary now decides both.
// 0.3 / 1000 is the low-CTR pair Google and LinkedIn also use; only Meta differs, and for a
// stated reason — see monitor_linkedin.go's const block. The clicks-without-conversions floor
// is genuinely Reddit's own: 100 clicks, against LinkedIn's 50 and Meta's 20, because the click
// volumes these campaigns run at differ by that much.
const (
	redditLowCtrPct           = 0.3
	redditMinImpressions      = 1000
	redditClicksNoConversions = 100
)

// EvaluateRedditMonitor mirrors getRedditAnalytics' per-campaign pacing calc and
// buildRedditActionItems.
func EvaluateRedditMonitor(rows []model.AccountCampaignMetrics, days int, now time.Time) ([]model.AccountMonitorRow, []model.AccountMonitorActionItem) {
	out := make([]model.AccountMonitorRow, 0, len(rows))
	items := make([]model.AccountMonitorActionItem, 0)

	for _, m := range rows {
		if m.FetchFailed {
			out = append(out, fetchFailedRow(m))
			continue
		}

		// A paused campaign is not evaluated (#1235), as on Google, Microsoft and Meta: it is
		// paused on purpose, so its pacing reads unknown and it raises nothing.
		if strings.EqualFold(m.Status, monitorStatusPaused) {
			out = append(out, unknownPacingRow(m))
			continue
		}

		// A Reddit campaign has a pacing percentage only when it has a budget this read can pace:
		// a lifetime (LIFETIME_SPEND) budget with both flight dates, or a daily (DAILY_SPEND)
		// budget, and in both cases a day of the window that dailyActiveDays counts. Anything else
		// (no budget, an unrecognised goal_type, a campaign that started today or yesterday) and
		// there is nothing to pace, so the row says so through unknownPacingRow rather than carrying
		// redditPacingPct's 0 fallback into the ladder, where < 50 reads as "underspending" — a
		// campaign reported as failing to spend a budget it does not have.
		//
		// The empty-StartDate case (Reddit reported no parseable start_time — see
		// internal/platform/reddit/monitor.go) used to be handled here on its own, which left the
		// budget half of the same condition open: a campaign with a real flight and no budget
		// still reached the ladder and was mislabelled. Both are the same fact about the same row.
		//
		// The zero-delivery/CTR/no-conversion action items do not depend on pacing, so they still
		// run; the underspend item is keyed off the label, which here is not underspending.
		pacingPct, computable := redditPacingPct(m, days, now)
		if !computable {
			row := unknownPacingRow(m)
			out = append(out, row)
			items = append(items, redditActionItems(row.Metrics, 0, row.PacingLabel)...)
			continue
		}

		label := pacingLabelFor(pacingPct)
		row := model.AccountMonitorRow{Metrics: m, PacingPct: pacingPct, PacingLabel: label}
		out = append(out, row)
		items = append(items, redditActionItems(m, pacingPct, label)...)
	}

	sortByPriority(items)
	return out, items
}

// redditPacingPct computes a Reddit campaign's pacing percentage from whichever budget its
// goal_type gave it (internal/platform/reddit's AccountCampaignRow.TotalBudget doc comment).
//
// Spend covers only the report window, so the plan does too (#1235): both budgets count the days
// of the window the campaign ran (dailyActiveDays), the window being the calendar days the report
// covers, today included.
//
//   - LIFETIME_SPEND (TotalBudget): the budget spread evenly over the flight, times those days. It
//     used to be the plan since the flight STARTED, as in the BFF, so a campaign older than the
//     window read as underspending while it was on plan. It needs both ends of the flight.
//   - DAILY_SPEND (BudgetDay): the daily budget times those days. A campaign reporting no dates is
//     paced over the whole window.
//
// The flight's last day is FlightLastDay when the read gave one: LFX ends a Reddit campaign at
// 00:00 UTC of its end date, so EndDate itself is a day on which nothing is delivered.
//
// The second return is whether the percentage means anything. It is false when the campaign has no
// budget this read can pace (absent or unrecognised goal_type included), a lifetime budget without
// both flight dates, or no full day of the window to pace, its first day included. See
// EvaluateRedditMonitor for what the caller does with that.
func redditPacingPct(m model.AccountCampaignMetrics, days int, now time.Time) (float64, bool) {
	if m.FlightLastDay != "" {
		m.EndDate = m.FlightLastDay
	}
	activeDays := float64(dailyActiveDays(m, model.NewMonitorWindow(now, days)))
	plan := m.BudgetDay * activeDays
	if m.TotalBudget > 0 {
		plan = m.TotalBudget / lifetimeFlightDays(m) * activeDays
	}
	expected, ok := positiveOrUnknown(plan)
	if !ok {
		return 0, false
	}
	return math.Round(m.Spend / expected * 100), true
}

func redditActionItems(m model.AccountCampaignMetrics, pacingPct float64, label model.MonitorPacingLabel) []model.AccountMonitorActionItem {
	var items []model.AccountMonitorActionItem
	add := func(priority model.MonitorPriority, issue, action string) {
		items = append(items, model.AccountMonitorActionItem{
			CampaignID: m.PlatformCampaignID, CampaignName: m.Name,
			Priority: priority, Issue: issue, Action: action,
		})
	}

	// Rejected ads (#858), from the ad review read. Only a count that was read fires it; nil is
	// "not read". It does not replace the zero-delivery item below: the read counts rejected ads,
	// not all of them, so it cannot tell a campaign whose every ad was rejected from one with
	// approved ads that are not delivering for another reason (targeting, bid).
	if m.Status == "ACTIVE" && m.AdsRejected != nil && *m.AdsRejected > 0 {
		issue := fmt.Sprintf("%d ad(s) rejected by Reddit's review", *m.AdsRejected)
		if len(m.AdRejectionReasons) > 0 {
			issue += " — " + strings.Join(m.AdRejectionReasons, ", ")
		}
		add(model.MonitorPriorityHigh, issue,
			"Fix the ad to meet Reddit's ad policy for the reason given, or replace it, in Reddit Ads Manager")
	}
	if m.Impressions == 0 && m.Clicks == 0 && m.Status == "ACTIVE" {
		add(model.MonitorPriorityHigh,
			fmt.Sprintf("Campaign %q has zero impressions and zero clicks — ads may not be delivering", m.Name),
			"Check ad group targeting, bid amount, and creative approval status in Reddit Ads Manager")
	}
	// The underspend item stays keyed off the label (#3021), but NOT when the zero-delivery
	// item above has already fired for this row: a campaign that served nothing paces at 0%,
	// and reporting that as a second HIGH item ("Underspending at 0%") says the same thing
	// twice. The BFF avoided the duplicate with `pacingPct > 0`; this guard is narrower on
	// purpose. A CPC campaign can serve impressions, take no clicks and so spend nothing —
	// 0% pacing with delivery — and `pacingPct > 0` would leave that genuinely underspending
	// campaign with no alert at all, since the zero-delivery item does not fire for it either.
	zeroDelivery := m.Impressions == 0 && m.Clicks == 0
	if label == model.MonitorPacingUnderspending && m.Status == "ACTIVE" && !(zeroDelivery && pacingPct == 0) {
		add(model.MonitorPriorityHigh,
			fmt.Sprintf("Underspending at %.0f%% of budget — %s spent", pacingPct, accountMoney(m.Spend)),
			"Broaden targeting (add subreddits/interests), increase bid, or expand geographic targeting")
	}
	if m.Impressions > redditMinImpressions && m.Ctr < redditLowCtrPct && m.Status == "ACTIVE" {
		add(model.MonitorPriorityMed,
			fmt.Sprintf("Low CTR at %.2f%% — %d clicks from %d impressions", m.Ctr, m.Clicks, m.Impressions),
			"Refresh ad creative, test different headlines, or narrow targeting to more relevant subreddits")
	}
	// This rule is dormant on Reddit today, and correctly so. The dispatcher leaves Conversions
	// nil because this read never asks Reddit for conversions, so the nil guard below is what
	// stops the rule claiming "0 conversions" about something nobody measured. It used to
	// receive a hardcoded non-nil 0 on every row and therefore fired for every campaign past
	// the click floor (linuxfoundation/lfx-self-serve#3020). The rule stays rather than being
	// deleted: it is correct as written, and lights up on its own the day a real conversions
	// read lands.
	if m.Clicks > redditClicksNoConversions && m.Conversions != nil && *m.Conversions == 0 {
		add(model.MonitorPriorityMed,
			fmt.Sprintf("%d clicks but 0 conversions — traffic is not converting", m.Clicks),
			"Verify Reddit pixel is firing correctly, check landing page relevance, and review conversion event setup")
	}
	return items
}
