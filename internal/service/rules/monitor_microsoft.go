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

// See monitor_google.go's package-level comment for why the per-platform monitor rule engines
// are separate from pacing.go/actions.go's single-campaign path.
//
// Unlike its four siblings, this one is NOT a port: the BFF never had a Microsoft Advertising
// monitor. Its rule set is modelled on Google's (monitor_google.go), the closest sibling — both
// are search-first platforms funded by a DAILY budget — and every threshold below that is the
// same rule as Google's carries Google's value, so an operator reading both monitors side by
// side sees one standard, not two. What genuinely differs is Microsoft's status vocabulary
// (it reports budget exhaustion and policy suspension as statuses of their own) and its shared
// budgets, which have no Google equivalent on this path.
//
// The shared pieces — pacingLabelFor, unknownPacingRow, fetchFailedRow, priorityRank/
// sortByPriority — come from monitor_shared.go. Do not copy them here: four private copies of
// the ladder and the rank is the defect linuxfoundation/lfx-self-serve#3019 records.
//
// Unlike Google, this engine does NOT apply the "zz" scratch-name filter (isScratchCampaignName).
// That filter is a BFF behaviour Google's port inherited; nothing asked for it on a platform
// the BFF never monitored, and a filtered campaign is invisible — no row, no item.

// Microsoft Advertising v13's own campaign Status literals, compared case-insensitively.
// "Deleted" is filtered out by the dispatcher before rows reach here.
const (
	msStatusActive                = "active"
	msStatusPaused                = "paused"
	msStatusBudgetPaused          = "budgetpaused"
	msStatusBudgetAndManualPaused = "budgetandmanualpaused"
	msStatusSuspended             = "suspended"
)

// Thresholds. Every one is the same rule as Google's and carries Google's value (which, for the
// low-CTR pair, LinkedIn and Reddit share too — see monitor_linkedin.go's const block). The two
// that are amounts of money — the placeholder budget and the high average CPC — are not here:
// they are Google's too, shared through isPlaceholderBudget and isHighAvgCpc in
// monitor_shared.go, which size them in the account's currency (#454).
const (
	// msSearchLowCtrPct is the search CTR benchmark; search ads below 2% are mismatched to intent.
	msSearchLowCtrPct = 2.0
	// msSearchMinClicks is the click volume (EXCLUSIVE) below which a search CTR is noise.
	msSearchMinClicks = 10
	// msLowCtrPct is the non-search (Audience network) CTR benchmark.
	msLowCtrPct = 0.3
	// msMinImpressions is the impression volume (EXCLUSIVE) at which a non-search CTR means anything.
	msMinImpressions = 1000
	// msClicksNoConversions is the click volume (EXCLUSIVE) above which zero measured conversions
	// is a broken funnel rather than variance. Google's 20: same daily-budget search click volumes.
	msClicksNoConversions = 20
	// msHighCpcMinClicks is the click volume (EXCLUSIVE) below which an average CPC is noise.
	msHighCpcMinClicks = 10
)

// EvaluateMicrosoftMonitor computes each row's pacing percentage/label and the account's action
// items for a Microsoft Advertising account.
//
// Pacing follows Google's daily model exactly (EvaluateGoogleMonitor): expected spend is
// BudgetDay times the days of the window the campaign was running, and pacingPct =
// round(spend / expected * 100), placed on the shared ladder. That is the right model rather than
// Meta/LinkedIn/Reddit's flight-prorated one because Microsoft v13 campaigns carry DAILY budgets
// only (TotalBudget is always 0).
//
// days and now give the window, model.NewMonitorWindow(now, days): the caller passes the saved
// report's last day as now, so the rules pace the days the report covered. The window is clipped
// to the row's StartDate and EndDate when the read reported them (#1122, read from the
// campaign's ad groups), and is the whole window when it did not. A campaign that ran less than
// one full day of the window (it started on its last day or the day before, after it, or ended
// before it) reads unknown (dailyActiveDays).
//
// A manually Paused campaign is not evaluated at all (#1122, as Google's #789): its pacing reads
// unknown and it raises no action item. LFX creates campaigns paused on purpose. BudgetPaused and
// BudgetAndManualPaused are not manual pauses alone: Microsoft stopped them for budget, and they
// keep their HIGH finding.
//
// A row is reported with unknown pacing (unknownPacingRow) when:
//   - FetchFailed: the dispatcher had no trustworthy metrics/budget for it. Returned via
//     fetchFailedRow with NO action items, as on every sibling.
//   - PacingUnknown arrives already set: the campaign draws on a SHARED budget, a pool spanning
//     several campaigns, so this campaign's own share is unknowable. BudgetDay is 0 there by
//     construction, not a placeholder, so the placeholder-budget rule must not fire either.
//     The budget-independent rules still run.
//   - expected <= 0: no budget, or no full day of the window, to pace against. The budget-independent rules
//     still run, and so does the placeholder-budget rule — a 0 budget on an active,
//     non-shared campaign IS the placeholder finding, at HIGH.
//
// currency is the ad account's ISO 4217 code as the read reported it, or "". It sizes the
// placeholder-budget and high-CPC rules in the account's own currency; see monitorUnitsPerUSD.
func EvaluateMicrosoftMonitor(rows []model.AccountCampaignMetrics, days int, now time.Time, currency string) ([]model.AccountMonitorRow, []model.AccountMonitorActionItem) {
	window := model.NewMonitorWindow(now, days)
	out := make([]model.AccountMonitorRow, 0, len(rows))
	items := make([]model.AccountMonitorActionItem, 0)

	for _, m := range rows {
		if m.FetchFailed {
			out = append(out, fetchFailedRow(m))
			continue
		}

		if strings.EqualFold(m.Status, msStatusPaused) {
			out = append(out, unknownPacingRow(m))
			continue
		}
		activeDays := dailyActiveDays(m, window)
		expectedSpend := m.BudgetDay * float64(activeDays)
		if m.PacingUnknown || expectedSpend <= 0 {
			row := unknownPacingRow(m)
			out = append(out, row)
			// Pass m, NOT row.Metrics: unknownPacingRow sets PacingUnknown on its copy, which would
			// make a plain zero-budget row indistinguishable from a shared-budget one and silence
			// the placeholder rule exactly where it should fire. m.PacingUnknown is still the
			// dispatcher's own shared-budget signal here.
			items = append(items, microsoftActionItems(m, 0, row.PacingLabel, activeDays, currency)...)
			continue
		}

		pacingPct := math.Round(m.Spend / expectedSpend * 100)
		label := pacingLabelFor(pacingPct)
		row := model.AccountMonitorRow{Metrics: m, PacingPct: pacingPct, PacingLabel: label}
		out = append(out, row)
		items = append(items, microsoftActionItems(m, pacingPct, label, activeDays, currency)...)
	}

	// Over the rows the money rules looked at: a Paused campaign is not evaluated, so it must not
	// raise the "checks were skipped" notice either.
	if it, ok := moneyRulesSkippedItem(currency, moneyRulesSkippedGoogleMicrosoft, microsoftEvaluatedRows(out)); ok {
		items = append(items, it)
	}
	sortByPriority(items)
	return out, items
}

// microsoftEvaluatedRows is rows without the Paused campaigns, which EvaluateMicrosoftMonitor
// skips.
func microsoftEvaluatedRows(rows []model.AccountMonitorRow) []model.AccountMonitorRow {
	out := make([]model.AccountMonitorRow, 0, len(rows))
	for _, r := range rows {
		if !strings.EqualFold(r.Metrics.Status, msStatusPaused) {
			out = append(out, r)
		}
	}
	return out
}

// microsoftActionItems evaluates every rule independently for one row. m must be the row as the
// dispatcher sent it, so m.PacingUnknown means "shared budget" and nothing else. label is a real
// pacing verdict only on the paced path; on the unknown path the caller passes the placeholder
// normal label, so the three pacing rules cannot fire. days is the days the campaign was paced
// over (dailyActiveDays), for the expected-spend figures. It is never called for a Paused campaign
// (#1122).
func microsoftActionItems(m model.AccountCampaignMetrics, pacingPct float64, label model.MonitorPacingLabel, days int, currency string) []model.AccountMonitorActionItem {
	var items []model.AccountMonitorActionItem
	status := strings.ToLower(m.Status)
	active := status == msStatusActive
	add := func(priority model.MonitorPriority, issue, action string) {
		items = append(items, model.AccountMonitorActionItem{
			CampaignID: m.PlatformCampaignID, CampaignName: m.Name,
			Priority: priority, Issue: issue, Action: action,
		})
	}

	// HIGH — the campaign is not serving, or cannot meaningfully serve.
	if status == msStatusSuspended {
		add(model.MonitorPriorityHigh,
			"Campaign suspended by Microsoft — ads are not serving",
			"Review policy and billing status in Microsoft Advertising (Tools > Policy center, Billing) and resolve the suspension")
	}
	if status == msStatusBudgetPaused || status == msStatusBudgetAndManualPaused {
		// A shared-budget campaign has no per-campaign amount (BudgetDay is 0 by construction),
		// so naming a zero daily budget would present an unknown allowance as a measured zero. Name the
		// shared budget instead, and point the remedy at the pool rather than the campaign.
		issue := fmt.Sprintf("Campaign paused by Microsoft — budget exhausted (daily budget %s)", accountMoney(m.BudgetDay))
		action := "Raise the daily budget, or check whether an account-level budget or monthly cap has been reached"
		if m.PacingUnknown {
			issue = "Campaign paused by Microsoft — its shared budget is exhausted"
			action = "Raise the shared budget in Microsoft Advertising (Shared library > Budgets), or check whether an account-level budget or monthly cap has been reached"
		}
		if status == msStatusBudgetAndManualPaused {
			issue += ", and also paused manually"
		}
		add(model.MonitorPriorityHigh, issue, action)
	}
	// Shared-budget rows carry BudgetDay 0 by construction; that is not a placeholder.
	if !m.PacingUnknown && active && isPlaceholderBudget(m.BudgetDay, currency) {
		add(model.MonitorPriorityHigh,
			fmt.Sprintf("Daily budget is %s — this is a placeholder and won't generate meaningful traffic", accountMoney(m.BudgetDay)),
			"Set a realistic daily budget for the campaign's goal and audience before expecting results")
	}

	// MED
	if label == model.MonitorPacingUnderspending && active {
		add(model.MonitorPriorityMed,
			fmt.Sprintf("Only spending %.0f%% of a daily budget of %s — %s spent vs %s expected",
				pacingPct, accountMoney(m.BudgetDay), accountMoney(m.Spend), accountMoney(m.BudgetDay*float64(days))),
			"Broaden targeting (locations, audiences), add broad match keywords, or increase bids to win more auctions")
	}
	if label == model.MonitorPacingConstrained && active {
		add(model.MonitorPriorityMed,
			fmt.Sprintf("Spending %.0f%% of budget — demand exceeds the daily cap of %s, ads stop showing mid-day", pacingPct, accountMoney(m.BudgetDay)),
			"Increase daily budget to capture missed impressions, or narrow targeting to focus spend on highest-value audiences")
	}
	if label == model.MonitorPacingOverspending && active {
		add(model.MonitorPriorityMed,
			fmt.Sprintf("Spending %.0f%% of budget — %s spent vs %s expected at a daily budget of %s; Microsoft can deliver up to 2x the daily budget on a single day",
				pacingPct, accountMoney(m.Spend), accountMoney(m.BudgetDay*float64(days)), accountMoney(m.BudgetDay)),
			"Confirm the overdelivery is acceptable; lower the daily budget or bids if the window's total spend must stay on plan")
	}
	if m.IsSearchChannel && m.Ctr < msSearchLowCtrPct && m.Clicks > msSearchMinClicks {
		add(model.MonitorPriorityMed,
			fmt.Sprintf("Search CTR is %.2f%% (benchmark: 2%%+) - %d clicks from %d impressions", m.Ctr, m.Clicks, m.Impressions),
			"Improve headline relevance to search intent, add negative keywords to filter irrelevant queries")
	}
	if !m.IsSearchChannel && m.Ctr < msLowCtrPct && m.Impressions > msMinImpressions {
		add(model.MonitorPriorityMed,
			fmt.Sprintf("Non-search CTR is %.2f%% (benchmark: 0.3%%+) - %d clicks from %d impressions", m.Ctr, m.Clicks, m.Impressions),
			"Refresh creative assets, check for audience overlap across campaigns, or narrow audience targeting")
	}
	if m.Clicks > msClicksNoConversions && m.Conversions != nil && *m.Conversions == 0 {
		add(model.MonitorPriorityMed,
			fmt.Sprintf("%d clicks (%s spent) but 0 conversions — traffic is not converting", m.Clicks, accountMoney(m.Spend)),
			"Verify the UET tag and conversion goals are firing correctly, check landing page load speed, and review if the CTA matches the ad promise")
	}
	if m.Clicks > msHighCpcMinClicks {
		if avgCpc := m.Spend / float64(m.Clicks); isHighAvgCpc(avgCpc, currency) {
			add(model.MonitorPriorityMed,
				fmt.Sprintf("Avg CPC is %s — spending %s for only %d clicks", accountMoney(avgCpc), accountMoney(m.Spend), m.Clicks),
				"Switch to a Target CPA or Maximize Clicks bid strategy, add long-tail keywords with lower competition")
		}
	}
	if m.Impressions > 0 && m.Clicks == 0 {
		add(model.MonitorPriorityMed,
			fmt.Sprintf("%d impressions but 0 clicks — ads are showing but no one is clicking", m.Impressions),
			"Rewrite ad copy to be more compelling, ensure headlines match search intent, test different CTAs")
	}
	return items
}
