// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package rules

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// This file and its three siblings monitor_linkedin.go / monitor_meta.go / monitor_reddit.go
// back the ACCOUNT-MONITOR read path — see internal/domain/model/monitor.go — which is distinct
// from the single-campaign metrics path that pacing.go's Thresholds/ComputePacing and actions.go's
// Evaluate serve.
//
// The four were originally ported from the BFF bug-for-bug, each with its own private copy of the
// rules, so that the port could be differentially diffed against the still-live BFF before
// cutover. That diff is no longer the plan of record, which removes the reason to preserve the
// duplication — so what the four genuinely share now lives in monitor_shared.go, and the five
// deliberately-ported defects are being fixed under their own tickets rather than frozen.
//
// What stays separate, and deliberately: these four still do NOT route through
// Thresholds/Evaluate. Both paths place pacing on the same StandardLadder (50/90/100, D2), but
// Evaluate takes a different input shape and raises different action items, so routing the
// monitor through it would change every operator-facing alert's text and gating as a side
// effect. Merging the two read paths is its own decision, on its own ticket, under
// linuxfoundation/lfx-self-serve#2519 — not a side effect of deduplicating the four.
//
// Ported from lfx-self-serve's campaign-metrics.service.ts (resolveDateRange,
// parseCampaignMetrics, generateActionItems).
//
// fetchFailedRow, used below, is a cross-platform helper shared with the other three
// monitor_*.go files — see monitor_shared.go.

// EvaluateGoogleMonitor computes each row's pacing percentage/label and the account's action
// items, mirroring campaign-metrics.service.ts's parseCampaignMetrics + generateActionItems.
//
// days is the caller's requested window (7..90, validated by the service layer), and now the
// clock it ends on: the window is model.NewMonitorWindow(now, days), the days the read covers.
// Expected spend is budgetDay times the days of that window the campaign was running (#789):
// the window clipped to the campaign's StartDate and EndDate when the read reported them, the
// whole window when it did not. A campaign that ran less than one full day inside the window
// (it starts today or yesterday, after the window, or ended before it) has nothing to pace and
// reads unknown (see googleActiveDays). The BFF paced the whole window whatever the flight, so every campaign read as
// underspending for most of its first month.
//
// A PAUSED campaign is not evaluated at all (#789): its pacing reads unknown and it raises no
// action item. It is paused on purpose (LFX creates every campaign paused), and a $0 spend is
// what pausing means, not underspending.
//
// currency is the ad account's ISO 4217 code as the read reported it (customer.currency_code), or
// "". It sizes the two rules whose thresholds are amounts of money — the placeholder budget and
// the high average CPC — in the account's own currency; see monitorUnitsPerUSD.
func EvaluateGoogleMonitor(rows []model.AccountCampaignMetrics, days int, now time.Time, currency string) ([]model.AccountMonitorRow, []model.AccountMonitorActionItem) {
	window := model.NewMonitorWindow(now, days)
	out := make([]model.AccountMonitorRow, 0, len(rows))
	items := make([]model.AccountMonitorActionItem, 0)

	for _, m := range rows {
		// Campaigns named with the operator's "zz" scratch prefix are hidden from this view.
		// See isScratchCampaignName for what counts and why the BFF's own test is not used
		// directly.
		if isScratchCampaignName(m.Name) {
			continue
		}

		// internal/platform/googleads.ListAccountCampaigns sets FetchFailed when a campaign's
		// GAQL metrics fields fail to parse, or when its budget is present but unparseable
		// alongside otherwise-good metrics — see fetchFailedRow's doc comment in
		// monitor_shared.go. Either way this row (metrics possibly real, possibly zero-value)
		// is excluded here rather than risk fabricating a pacing/action-item finding against an
		// untrusted field. This is a deliberately blanket exclusion, unlike monitor_reddit.go's
		// empty-StartDate branch (which still runs the metrics-only action items): budgetOK
		// failing here means BudgetDay specifically is untrusted, but most of googleActionItems'
		// own rules read status/impressions/clicks/spend, not the budget, and could in principle
		// still fire. Left blanket for now — no evidence yet that a real budget-parse failure has
		// ever coincided with an actionable delivery issue on the same row — rather than partially
		// evaluating a row this port has never had to before.
		if m.FetchFailed {
			out = append(out, fetchFailedRow(m))
			continue
		}

		// No daily budget means no plan to pace against, so there is no percentage to report.
		// This port used to fall through to pacingPct = 0 here, which the ladder reads as
		// "underspending" — so every budget-less campaign was reported as failing to spend a
		// budget it does not have, with an action item reading "Only spending 0% of $0.00/day
		// budget — $0.00 spent vs $0.00 expected". Reddit already routes this case through
		// PacingUnknown; Google and Meta did not (Meta's own guard was dead code, never taken).
		//
		// The real signal for this campaign is not lost: the placeholder-budget rule in
		// googleActionItems still fires (a zero budget is a placeholder in every currency), and
		// says the accurate thing — that the budget is a placeholder — at HIGH rather than
		// burying it in a pacing complaint at MED.
		// A campaign total budget (G16) has no daily amount to pace a window against: Google
		// spreads the total over the flight, which this daily formula does not prorate. Its
		// pacing is unknown rather than "underspending a $0 daily budget"; the rules that read
		// BudgetDay skip it (see googleActionItems).
		//
		// A paused campaign, and one that ran no full day of the window (#789), reads unknown too.
		// A paused campaign raises nothing at all (#789): it is paused on purpose, and what it did
		// before the pause is not something to act on now.
		if strings.EqualFold(m.Status, googleStatusPaused) {
			out = append(out, unknownPacingRow(m))
			continue
		}
		activeDays := googleActiveDays(m, window)
		expectedSpend := m.BudgetDay * float64(activeDays)
		if expectedSpend <= 0 || m.TotalBudget > 0 {
			row := unknownPacingRow(m)
			out = append(out, row)
			items = append(items, googleActionItems(row.Metrics, 0, row.PacingLabel, activeDays, currency)...)
			continue
		}

		pacingPct := math.Round(m.Spend / expectedSpend * 100)
		label := pacingLabelFor(pacingPct)

		row := model.AccountMonitorRow{Metrics: m, PacingPct: pacingPct, PacingLabel: label}
		out = append(out, row)

		items = append(items, googleActionItems(m, pacingPct, label, activeDays, currency)...)
	}

	// Over the rows the money rules looked at: a paused campaign is not evaluated (#789), so it
	// must not raise the "checks were skipped" notice either.
	if it, ok := moneyRulesSkippedItem(currency, moneyRulesSkippedGoogleMicrosoft, googleEvaluatedRows(out)); ok {
		items = append(items, it)
	}
	sortByPriority(items)
	return out, items
}

// googleEvaluatedRows is rows without the paused campaigns, which EvaluateGoogleMonitor skips.
func googleEvaluatedRows(rows []model.AccountMonitorRow) []model.AccountMonitorRow {
	out := make([]model.AccountMonitorRow, 0, len(rows))
	for _, r := range rows {
		if !strings.EqualFold(r.Metrics.Status, googleStatusPaused) {
			out = append(out, r)
		}
	}
	return out
}

// googleActiveDays is how many days of window (both ends inclusive, as the read's segments.date
// BETWEEN) the campaign was running: the window clipped to m.StartDate and m.EndDate, each only
// when set and parseable. 0 when the clipped span is empty, and 0 when the campaign started on the
// window's last day or the day before it. The window's days are UTC and the campaign's are the
// account's own, so the window's last UTC day can be a day the account has not reached (every
// evening in the Americas): a campaign that started on either of those days may have run less
// than one full day, and reads unknown rather than underspending. It reads paced from its second
// full day on.
func googleActiveDays(m model.AccountCampaignMetrics, window model.MonitorWindow) int {
	from, to := window.Start, window.End
	start := parseMonitorDate(m.StartDate)
	if !start.IsZero() && start.After(from) {
		from = start
	}
	if end := parseMonitorDate(m.EndDate); !end.IsZero() && end.Before(to) {
		to = end
	}
	if from.After(to) || (!start.IsZero() && !start.Before(window.End.AddDate(0, 0, -1))) {
		return 0
	}
	return int(to.Sub(from).Hours()/24) + 1
}

// googleStatusEnabled/Paused/Draft are Google Ads' own run-state literals as
// normalizeCampaignStatus lower-cases them in the BFF (GADS_STATUS_ENUM). This port's
// dispatcher is expected to hand these rules the platform's own status string lower-cased the
// same way, so the comparisons below match campaign-metrics.service.ts's literal comparisons
// against 'enabled'/'paused'/'draft'.
//
// googlePrimaryStatusLimited is campaign.primary_status's LIMITED (#815). The BFF compared
// campaign.status to 'limited', which never matched: campaign.status only holds ENABLED, PAUSED
// or REMOVED, and Google says it is limiting a campaign in primary_status alone.
// googleLowCtrPct/googleMinImpressions were bare literals inline in the rule, the only two of
// the sixteen per-platform thresholds in this package that were not named. Same values as
// LinkedIn and Reddit — see monitor_linkedin.go's const block for why three of the four
// platforms share them.
const (
	googleLowCtrPct      = 0.3
	googleMinImpressions = 1000

	googlePrimaryStatusLimited = "LIMITED"
	googleStatusEnabled        = "enabled"
	googleStatusPaused         = "paused"
	googleStatusDraft          = "draft"
)

// days is the days the campaign was paced over (googleActiveDays), for the expected-spend figure.
// It is never called for a paused campaign (#789): the BFF's MED "Campaign is paused" fired on
// every campaign LFX created paused on purpose.
func googleActionItems(m model.AccountCampaignMetrics, pacingPct float64, label model.MonitorPacingLabel, days int, currency string) []model.AccountMonitorActionItem {
	var items []model.AccountMonitorActionItem
	status := strings.ToLower(m.Status)
	add := func(priority model.MonitorPriority, issue, action string) {
		items = append(items, model.AccountMonitorActionItem{
			CampaignID: m.PlatformCampaignID, CampaignName: m.Name,
			Priority: priority, Issue: issue, Action: action,
		})
	}

	// HIGH (#847): the disapproved ad does not serve at all. When disapproval is Google's only
	// reason for LIMITED, this item replaces the LIMITED one below, whose bid and keyword advice is
	// the wrong fix; with other reasons too, both are raised.
	if googleHasServingDisapprovedAds(m) {
		add(model.MonitorPriorityHigh, googleDisapprovedAdsIssue, googleDisapprovedAdsAction)
	}
	// MED, not HIGH (#826): Google marks campaigns LIMITED often and most still serve; HIGH is
	// kept for items where something does not serve at all — the campaign, or a disapproved ad.
	if m.PrimaryStatus == googlePrimaryStatusLimited && !googleLimitedOnlyByBudgetAndPaced(m, label, status) &&
		!googleLimitedOnlyByDisapprovedAds(m) {
		add(model.MonitorPriorityMed,
			fmt.Sprintf("Campaign limited by Google%s — %d impressions on %s", googleLimitedReasons(m.PrimaryStatusReasons), m.Impressions, googleBudgetPhrase(m)),
			googleLimitedAdvice(m))
	}
	// A campaign total budget has BudgetDay 0 by design, not a placeholder daily budget.
	if status == googleStatusEnabled && m.TotalBudget <= 0 && isPlaceholderBudget(m.BudgetDay, currency) {
		add(model.MonitorPriorityHigh,
			fmt.Sprintf("Daily budget is %s — this is a placeholder and won't generate meaningful traffic", accountMoney(m.BudgetDay)),
			"Set a realistic daily budget for the campaign's goal and audience before expecting results")
	}
	if label == model.MonitorPacingUnderspending && status == googleStatusEnabled {
		add(model.MonitorPriorityMed,
			fmt.Sprintf("Only spending %.0f%% of a daily budget of %s — %s spent vs %s expected", pacingPct, accountMoney(m.BudgetDay), accountMoney(m.Spend), accountMoney(m.BudgetDay*float64(days))),
			googleAdvice(m,
				"Broaden targeting (locations, audiences), add broad match keywords, or increase bids to win more auctions",
				"Broaden targeting (locations, audiences, placements), or increase bids to win more auctions"))
	}
	if label == model.MonitorPacingConstrained && status == googleStatusEnabled {
		add(model.MonitorPriorityMed,
			fmt.Sprintf("Spending %.0f%% of budget — demand exceeds the daily cap of %s, ads stop showing mid-day", pacingPct, accountMoney(m.BudgetDay)),
			"Increase daily budget to capture missed impressions, or narrow targeting to focus spend on highest-value audiences")
	}
	if m.IsSearchChannel && m.Ctr < 2 && m.Clicks > 10 {
		add(model.MonitorPriorityMed,
			fmt.Sprintf("Search CTR is %.2f%% (benchmark: 2%%+) - %d clicks from %d impressions", m.Ctr, m.Clicks, m.Impressions),
			"Improve headline relevance to search intent, add negative keywords to filter irrelevant queries")
	}
	if !m.IsSearchChannel && m.Ctr < googleLowCtrPct && m.Impressions > googleMinImpressions {
		add(model.MonitorPriorityMed,
			fmt.Sprintf("Display CTR is %.2f%% (benchmark: 0.3%%+) - %d clicks from %d impressions", m.Ctr, m.Clicks, m.Impressions),
			"Refresh creative assets, check for audience overlap across campaigns, or narrow placement targeting")
	}
	if m.Clicks > 20 && m.Conversions != nil && *m.Conversions == 0 {
		add(model.MonitorPriorityMed,
			fmt.Sprintf("%d clicks (%s spent) but 0 conversions — traffic is not converting", m.Clicks, accountMoney(m.Spend)),
			"Verify conversion tracking is firing correctly, check landing page load speed, and review if the CTA matches the ad promise")
	}
	avgCpc := 0.0
	if m.Clicks > 0 {
		avgCpc = m.Spend / float64(m.Clicks)
	}
	if m.Clicks > 10 && isHighAvgCpc(avgCpc, currency) {
		add(model.MonitorPriorityMed,
			fmt.Sprintf("Avg CPC is %s — spending %s for only %d clicks", accountMoney(avgCpc), accountMoney(m.Spend), m.Clicks),
			googleAdvice(m,
				"Switch to a Target CPA or Maximize Clicks bid strategy, add long-tail keywords with lower competition",
				"Switch to a Target CPA bid strategy, or narrow audiences and placements to the ones that convert"))
	}
	if m.Impressions > 0 && m.Clicks == 0 {
		add(model.MonitorPriorityMed,
			fmt.Sprintf("%d impressions but 0 clicks — ads are showing but no one is clicking", m.Impressions),
			"Rewrite ad copy to be more compelling, ensure headlines match search intent, test different CTAs")
	}
	if status == googleStatusDraft {
		add(model.MonitorPriorityMed,
			fmt.Sprintf("Campaign is still in draft — %s allocated but not running", googleBudgetPhrase(m)),
			"Upload creative assets, review ad groups, publish the campaign (then pause if not ready to go live)")
	}
	return items
}

// googleBudgetPhrase names m's budget for an item's text: "a daily budget of X", or "a campaign
// total budget of X" for a G16 total budget, whose BudgetDay is 0.
func googleBudgetPhrase(m model.AccountCampaignMetrics) string {
	if m.TotalBudget > 0 {
		return "a campaign total budget of " + accountMoney(m.TotalBudget)
	}
	return "a daily budget of " + accountMoney(m.BudgetDay)
}

// googleAdvice picks the action text for m's channel (#816): search for a SEARCH campaign, other
// for every other channel. Keywords are a Search lever only — DISPLAY, DEMAND_GEN, VIDEO and
// PERFORMANCE_MAX campaigns this service creates target audiences and placements and hold no
// keywords — so advice to add or change keywords is for Search alone.
func googleAdvice(m model.AccountCampaignMetrics, search, other string) string {
	if m.IsSearchChannel {
		return search
	}
	return other
}

// googlePrimaryStatusReasonBudgetConstrained is the CampaignPrimaryStatusReason Google gives a
// campaign whose budget (daily, or a G16 total), not its bids or targeting, is what limits it.
const googlePrimaryStatusReasonBudgetConstrained = "BUDGET_CONSTRAINED"

// googleLimitedOnlyByBudgetAndPaced reports whether the LIMITED item would only restate the
// constrained-pacing item: Google's one reason is BUDGET_CONSTRAINED and that item fires for the
// same campaign. The operator is then told once, by the pacing item, which carries the numbers.
func googleLimitedOnlyByBudgetAndPaced(m model.AccountCampaignMetrics, label model.MonitorPacingLabel, status string) bool {
	return googleOnlyReasonIs(m, googlePrimaryStatusReasonBudgetConstrained) &&
		label == model.MonitorPacingConstrained && status == googleStatusEnabled
}

// googleOnlyReasonIs reports whether reason is the one and only primary status reason Google gave m.
func googleOnlyReasonIs(m model.AccountCampaignMetrics, reason string) bool {
	return len(m.PrimaryStatusReasons) == 1 && m.PrimaryStatusReasons[0] == reason
}

// The disapproved-ad item (#847), worded as lfx-self-serve#7406's BFF rule
// (GOOGLE_DISAPPROVED_ADS_ACTION_ITEM) so the two answer alike until that copy is removed.
const (
	googlePrimaryStatusReasonDisapprovedAds = "HAS_ADS_DISAPPROVED"

	googleDisapprovedAdsIssue  = "Google disapproved at least one ad in this campaign, so that ad does not serve"
	googleDisapprovedAdsAction = "Open the campaign's ads in Google Ads, read the policy reason on the disapproved ad, then fix and resubmit it or appeal. Check Ad Strength on Implement lists each ad's approval."
)

// googleNotServingPrimaryStatuses are the primary statuses of a campaign that does not serve
// anyway, so a disapproved ad on it is no action item (#847).
var googleNotServingPrimaryStatuses = map[string]bool{"PAUSED": true, "REMOVED": true, "ENDED": true}

// googleHasServingDisapprovedAds reports whether m would serve but Google disapproved one of its
// ads: HAS_ADS_DISAPPROVED among its primary status reasons and a primary status other than
// PAUSED, REMOVED or ENDED. A FetchFailed row never reaches the rules (EvaluateGoogleMonitor).
func googleHasServingDisapprovedAds(m model.AccountCampaignMetrics) bool {
	return !googleNotServingPrimaryStatuses[m.PrimaryStatus] && slices.Contains(m.PrimaryStatusReasons, googlePrimaryStatusReasonDisapprovedAds)
}

// googleLimitedOnlyByDisapprovedAds reports whether the LIMITED item would give the wrong fix for
// the campaign's one problem: Google's only reason is HAS_ADS_DISAPPROVED, which the
// disapproved-ad item covers (#847).
func googleLimitedOnlyByDisapprovedAds(m model.AccountCampaignMetrics) bool {
	return googleOnlyReasonIs(m, googlePrimaryStatusReasonDisapprovedAds)
}

// googleLimitedAdvice is the LIMITED item's action. A budget-constrained campaign is told to raise
// its budget, whatever its channel; any other limit gets the channel's advice (#816: keywords for
// Search only).
//
// A campaign limited only by a disapproved ad gets the disapproved-ad fix, never the bid or
// match-type one (#847). googleActionItems raises the disapproved-ad item instead of the LIMITED
// one in that case, so this guards the advice itself rather than relying on that skip.
func googleLimitedAdvice(m model.AccountCampaignMetrics) string {
	if googleOnlyReasonIs(m, googlePrimaryStatusReasonDisapprovedAds) {
		return googleDisapprovedAdsAction
	}
	for _, r := range m.PrimaryStatusReasons {
		if r == googlePrimaryStatusReasonBudgetConstrained {
			// A campaign total budget (G16) has no daily amount to raise (#962): Google spreads
			// the total over the flight, so more per day means a larger total or a shorter flight.
			if m.TotalBudget > 0 {
				return "Raise the campaign's total budget, or shorten its flight, so more is spent each day; or narrow targeting to fit the budget"
			}
			return "Raise the daily budget so the campaign can enter every auction it is eligible for, or narrow targeting to fit the budget"
		}
	}
	return googleAdvice(m,
		"Switch bid strategy to Maximize Clicks, or expand keyword match types to increase eligible auctions",
		"Loosen the bid target, or broaden audiences and placements to increase eligible auctions")
}

// googleLimitedReasons is the parenthesised list of Google's primary status reasons for the
// "limited by Google" item, or "" when Google gave none.
func googleLimitedReasons(reasons []string) string {
	if len(reasons) == 0 {
		return ""
	}
	return " (" + strings.Join(reasons, ", ") + ")"
}

// isScratchCampaignName reports whether a campaign name uses the operator convention of
// prefixing throwaway campaigns with "zz" so they sort last and can be ignored.
//
// Ported from getMonitorData's `.filter((c) => !c.name.toLowerCase().startsWith('zz'))`, but
// NOT that test verbatim. Two bare letters is not a convention, it is a coincidence waiting to
// happen: `startsWith('zz')` silently drops any campaign whose name merely begins with them,
// and a dropped campaign is invisible here — no row, no action items, no indication anything
// was filtered. An operator looking for a campaign that is quietly missing from the monitor
// has nothing to go on.
//
// The prefix must therefore be followed by a separator (or be the whole name) to count. That
// keeps every name the convention actually produces — "zz-test", "ZZ_old_scratch", "zz 2026
// draft" — and stops the filter reaching a name that simply starts with the same two letters.
func isScratchCampaignName(name string) bool {
	n := strings.ToLower(name)
	if !strings.HasPrefix(n, "zz") {
		return false
	}
	rest := n[len("zz"):]
	if rest == "" {
		return true
	}
	next, _ := utf8.DecodeRuneInString(rest)
	return !unicode.IsLetter(next) && !unicode.IsDigit(next)
}
