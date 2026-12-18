// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package rules

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// See monitor_google.go's package-level comment for why this file is a deliberately
// SEPARATE, unshared rule engine.
//
// Ported from lfx-self-serve's linkedin-ads.service.ts (the pacing calc + label logic inside
// getLinkedInAnalytics, and its action-item loop).
//
// The pacing label comes from pacingLabelFor (monitor_shared.go). On the BFF side LinkedIn
// reads the shared CAMPAIGN_PACING_THRESHOLDS — moved off local literals there so the label
// agrees with a shared pacing-bar component — and, like Meta, never compares against that
// constant's fourth member (`overspending: 130`); see monitor_meta.go.
//
// LinkedIn's pacingPct is also NOT rounded, unlike every other platform here — see
// model.AccountMonitorRow.PacingPct's doc comment.
// The low-CTR rule's two numbers are shared with Google and Reddit rather than being a third
// LinkedIn-specific pair: all three platforms call 0.3% low, and 1000 impressions is the volume
// at which a CTR figure means anything. Meta is the one that genuinely differs (0.5 / 500) —
// its CTR baseline is higher and its delivery reaches that volume sooner. The
// clicks-without-conversions floors differ per platform because the click volumes do.
const (
	linkedinLowCtrPct           = 0.3
	linkedinMinImpressions      = 1000
	linkedinClicksNoConversions = 50
)

// EvaluateLinkedInMonitor mirrors getLinkedInAnalytics' campaignMetrics.map pacing calc and its
// action-item loop.
//
// The BFF's action-item loop's FIRST branch, the HIGH "No ad creatives" item for an ACTIVE
// campaign with zero creatives, is ported from the row's CreativeCount (#693), with the BFF's
// else-if: such a campaign gets no Underspending item, which would restate the same cause. The BFF
// counted creatives from a pivot=CREATIVE analytics read, so a campaign whose creatives had not
// delivered in the window read as having none; CreativeCount comes from the creatives finder
// instead (linkedin.Client.FillCreativeCounts). A nil count — not read, the deployment's
// LINKEDIN_ADS_MONITOR_CREATIVES_ENABLED off, or a failed read — raises nothing, as the BFF's
// creativeFetchFailed set did.
//
// The BFF's MED-vs-MEDIUM sort-key mismatch is NOT ported: items are ordered by the shared
// priorityRank (linuxfoundation/lfx-self-serve#3018), as on the other three platforms.
//
// currency is the ad account's ISO 4217 code as the read reported it (the campaign budgets'
// currencyCode, see linkedin.Client.ListAccountCampaignsWithCurrency), or "". It sizes the
// paused-with-real-budget rule in the account's own currency; see monitorUnitsPerUSD (#454).
func EvaluateLinkedInMonitor(rows []model.AccountCampaignMetrics, days int, now time.Time, currency string) ([]model.AccountMonitorRow, []model.AccountMonitorActionItem) {
	out := make([]model.AccountMonitorRow, 0, len(rows))
	items := make([]model.AccountMonitorActionItem, 0)

	for _, m := range rows {
		if m.FetchFailed {
			out = append(out, fetchFailedRow(m))
			continue
		}

		// LinkedIn's guard was the one that worked — a budget-less campaign was already held off
		// the ladder rather than labelled underspending. What it did not do is SAY so: the row
		// went out as MonitorPacingNormal with PacingUnknown unset, which a consumer reads as
		// "on plan". Same treatment as Google and Meta now, for the same reason.
		//
		// A row the dispatcher already marked PacingUnknown — its budget's currency disagrees
		// with another budget on the account, so it cannot be paced against the account's spend
		// (linkedin.Client.ListAccountCampaignsWithCurrency) — takes the same unknown row.
		//
		// So does a capped campaign with no end whose total was already spent before the window
		// (#636): nothing was left for the window to spend, so there is no expectation to pace it
		// against, and measuring it against zero would read as underspending.
		if m.PacingUnknown || (m.TotalBudget <= 0 && m.BudgetDay <= 0) || linkedinTotalSpentBeforeWindow(m) {
			row := unknownPacingRow(m)
			out = append(out, row)
			items = append(items, linkedinActionItems(row.Metrics, 0, row.PacingLabel, currency)...)
			continue
		}

		pacingPct := linkedinPacingPct(m, days, now)
		label := pacingLabelFor(pacingPct)
		row := model.AccountMonitorRow{Metrics: m, PacingPct: pacingPct, PacingLabel: label}
		out = append(out, row)
		items = append(items, linkedinActionItems(m, pacingPct, label, currency)...)
	}

	// Only over the rows the money rule would have looked at — a measured PAUSED campaign with a
	// budget. Unlike Google, Microsoft and X, LinkedIn's currency comes from the budgets
	// themselves, so an account whose campaigns carry none reports no currency for a reason that
	// skipped nothing; the item there would be noise.
	if it, ok := moneyRulesSkippedItem(currency, "paused-with-real-budget check was skipped", linkedinPausedBudgeted(out)); ok {
		items = append(items, it)
	}
	sortByPriority(items)
	return out, items
}

// linkedinPacingPct ports the totalBudget/dailyBudget branches of getLinkedInAnalytics'
// campaignMetrics.map, in day granularity (this port's AccountCampaignMetrics carries
// date-only flight bounds, not the BFF's millisecond runSchedule timestamps — see
// model.AccountCampaignMetrics.StartDate/EndDate). rangeStart is `now - (days-1) days`, the
// same inclusive-of-today convention shared by the Google/Reddit/Meta monitor dispatchers and
// pinned by internal/platform/linkedin/monitor_test.go's
// TestListAccountCampaigns_UsesInjectedClockNotWallClock (a "days=7" window ending on today
// starts 6 days back, not 7) — not `now - days days` as an earlier draft of this comment said.
//
// Deliberately UNROUNDED — see model.AccountMonitorRow.PacingPct.
//
// now is taken in UTC before any arithmetic. AddDate steps calendar days in the instant's own
// location, so a `now` in a zone with daylight saving whose window crosses a transition put
// rangeStart 29 days ± 1 hour back; the fall-back hour then rounded the day count up through
// math.Ceil (29 → 30, so 600 against 100/day read 20% instead of 20.69%). UTC has no
// transitions, and it is the calendar the flight bounds (parseMonitorDate) and the analytics
// window (linkedin.Client.dateRangeForWindow) already use.
func linkedinPacingPct(m model.AccountCampaignMetrics, days int, now time.Time) float64 {
	if expected := linkedinExpectedSpend(m, days, now); expected > 0 {
		return m.Spend / expected * 100
	}
	return 0
}

// linkedinExpectedSpend is what the campaign should have spent in the window, the denominator of
// linkedinPacingPct; 0 when there is nothing to pace against. now is taken in UTC first, for the
// reason given on linkedinPacingPct (#600).
func linkedinExpectedSpend(m model.AccountCampaignMetrics, days int, now time.Time) float64 {
	now = now.UTC()
	rangeStart := now.AddDate(0, 0, -(days - 1))
	schedStart := parseMonitorDate(m.StartDate)
	schedEnd := parseMonitorDate(m.EndDate)

	// A campaign carrying BOTH budgets is a lifetime total with a daily cap (#584), and LinkedIn
	// pairs those with a continuous schedule — no runSchedule.end. Without an end the lifetime
	// branch below takes the flight as ending today, so a week's window of a month-long campaign
	// would be paced against the WHOLE total and read as badly underspending. With no end the
	// daily cap says what the window could have spent, but never more than the total: a $100
	// total under a $20 cap stops once the $100 is gone, so a week's window expects $100, not
	// $140. And never more than what REMAINS of the total when the window opens (#636): a $1,000
	// total under a $20 cap with $960 already spent has $40 left for its last week, so that week
	// expects $40, not $140, and spending it is on plan rather than an underspend. The remainder
	// needs the spend before the window (SpendBeforeWindow); when that was not read, the cap is
	// the whole total. With an end, the campaign can spend no more than the smaller of the two
	// expectations. (Ported from Misha Rautela's #584 branch.)
	var expected float64
	switch {
	case m.TotalBudget > 0 && m.BudgetDay > 0 && schedEnd.IsZero():
		expected = math.Min(linkedinDailyExpected(m, rangeStart, schedStart, schedEnd, now), linkedinRemainingTotal(m))
	case m.TotalBudget > 0 && m.BudgetDay > 0:
		expected = math.Min(linkedinTotalExpected(m, rangeStart, schedStart, schedEnd, now),
			linkedinDailyExpected(m, rangeStart, schedStart, schedEnd, now))
	case m.TotalBudget > 0:
		expected = linkedinTotalExpected(m, rangeStart, schedStart, schedEnd, now)
	case m.BudgetDay > 0:
		expected = linkedinDailyExpected(m, rangeStart, schedStart, schedEnd, now)
	}
	return expected
}

// linkedinRemainingTotal is what a capped campaign with no end still had to spend when the window
// opened: its total less SpendBeforeWindow, never below zero, or the whole total when the spend
// before the window was not read (#636).
func linkedinRemainingTotal(m model.AccountCampaignMetrics) float64 {
	if m.SpendBeforeWindow == nil {
		return m.TotalBudget
	}
	return math.Max(0, m.TotalBudget-*m.SpendBeforeWindow)
}

// linkedinSpentRemainderOfCap is the share of the daily cap below which what remains of a capped
// campaign's total counts as spent (#636). LinkedIn delivers in whole auction wins, each a click
// or a block of impressions, and stops a lifetime budget once the next win could overrun it, so
// it routinely leaves a few cents or dollars of the total unspent ($999.70 of $1,000). Pacing the
// window against that stub would read the campaign's $0 as 0% and raise a HIGH "Underspending" on
// a campaign that is simply finished. A tenth of a day's cap is well under what one day delivers,
// and sizing it from the cap keeps it in the account's own currency.
const linkedinSpentRemainderOfCap = 0.1

// linkedinTotalSpentBeforeWindow reports a capped campaign with no end whose total was spent
// before the window opened, so the window had nothing to spend (#636). "Spent" allows the stub
// LinkedIn leaves when it stops just short of the total: a remainder under
// linkedinSpentRemainderOfCap of the daily cap.
func linkedinTotalSpentBeforeWindow(m model.AccountCampaignMetrics) bool {
	return m.TotalBudget > 0 && m.BudgetDay > 0 && parseMonitorDate(m.EndDate).IsZero() &&
		m.SpendBeforeWindow != nil && linkedinRemainingTotal(m) < m.BudgetDay*linkedinSpentRemainderOfCap
}

// linkedinTotalExpected is the lifetime branch: the total spread evenly over the flight, times
// the days of the window that fall inside it.
func linkedinTotalExpected(m model.AccountCampaignMetrics, rangeStart, schedStart, schedEnd, now time.Time) float64 {
	flightStart := schedStart
	if flightStart.IsZero() {
		flightStart = rangeStart
	}
	flightEnd := schedEnd
	if flightEnd.IsZero() {
		flightEnd = now
	}
	totalFlightDays := maxFloat(1, math.Ceil(flightEnd.Sub(flightStart).Hours()/24))
	effectiveStart := flightStart
	if rangeStart.After(effectiveStart) {
		effectiveStart = rangeStart
	}
	effectiveEnd := flightEnd
	if now.Before(effectiveEnd) {
		effectiveEnd = now
	}
	windowDays := maxFloat(1, math.Ceil(effectiveEnd.Sub(effectiveStart).Hours()/24))
	return m.TotalBudget / totalFlightDays * windowDays
}

// linkedinDailyExpected is the daily branch: the daily budget times the days of the window that
// fall inside the flight.
func linkedinDailyExpected(m model.AccountCampaignMetrics, rangeStart, schedStart, schedEnd, now time.Time) float64 {
	effectiveStart := schedStart
	if effectiveStart.IsZero() || rangeStart.After(effectiveStart) {
		effectiveStart = rangeStart
	}
	effectiveEnd := schedEnd
	if effectiveEnd.IsZero() || now.Before(effectiveEnd) {
		effectiveEnd = now
	}
	flightDays := maxFloat(1, math.Ceil(effectiveEnd.Sub(effectiveStart).Hours()/24))
	return m.BudgetDay * flightDays
}

// linkedinPausedBudgeted is the subset of rows the paused-with-real-budget rule would examine
// had the currency been sizable: measured (not FetchFailed), PAUSED, with a budget. It applies
// the measured filter itself rather than leaning on moneyRulesSkippedItem's, so it returns
// exactly the set its callers' comments describe.
func linkedinPausedBudgeted(rows []model.AccountMonitorRow) []model.AccountMonitorRow {
	var out []model.AccountMonitorRow
	for _, r := range rows {
		if !r.Metrics.FetchFailed && r.Metrics.Status == "PAUSED" && (r.Metrics.TotalBudget > 0 || r.Metrics.BudgetDay > 0) {
			out = append(out, r)
		}
	}
	return out
}

func linkedinActionItems(m model.AccountCampaignMetrics, pacingPct float64, label model.MonitorPacingLabel, currency string) []model.AccountMonitorActionItem {
	var items []model.AccountMonitorActionItem
	add := func(priority model.MonitorPriority, issue, action string) {
		items = append(items, model.AccountMonitorActionItem{
			CampaignID: m.PlatformCampaignID, CampaignName: m.Name,
			Priority: priority, Issue: issue, Action: action,
		})
	}

	// Else-if'd ahead of underspending, as in the BFF: a campaign with no creatives cannot spend,
	// so its underspending is this same finding. Only a count that was read and is zero fires it.
	// The creative review items (#874) take the same place: a campaign none of whose ads LinkedIn
	// will serve cannot spend either.
	reviewItem, notServing := linkedinCreativeReviewItem(m)
	if reviewItem != nil {
		add(reviewItem.Priority, reviewItem.Issue, reviewItem.Action)
	}
	if m.Status == "ACTIVE" && m.CreativeCount != nil && *m.CreativeCount == 0 {
		add(model.MonitorPriorityHigh,
			"No ad creatives — campaign cannot deliver",
			"Upload ad images and copy in LinkedIn Campaign Manager to start delivery")
	} else if label == model.MonitorPacingUnderspending && !notServing {
		add(model.MonitorPriorityHigh,
			fmt.Sprintf("Underspending — pacing below %d%%", monitorPacingUnderspendingBelow),
			"Check targeting breadth, bid strategy, or budget floor")
	}
	if label == model.MonitorPacingConstrained || label == model.MonitorPacingOverspending {
		add(model.MonitorPriorityMed,
			fmt.Sprintf("Budget constrained — pacing above %d%%", monitorPacingHealthyTo),
			"Consider increasing budget if event is in peak registration period")
	}
	// Gated on an impressions floor, like Meta/Google/Reddit, rather than on the BFF's
	// `ctr > 0` — which excluded a 0% CTR, the WORST case, from the rule meant to catch it.
	// LinkedIn has no "impressions but no clicks" rule to catch it instead (Google does), so a
	// campaign with a half-million impressions and zero clicks emitted nothing at all while one
	// at 0.29% got a MED item. The floor has to land in the same change: without it, removing
	// `ctr > 0` would fire "Low CTR: 0.00%" on every campaign that has not been served yet.
	if m.Ctr < linkedinLowCtrPct && m.Impressions > linkedinMinImpressions {
		add(model.MonitorPriorityMed,
			fmt.Sprintf("Low CTR: %.2f%%", m.Ctr),
			"Refresh ad copy or images; review audience targeting")
	}
	if m.Clicks > linkedinClicksNoConversions && m.Conversions != nil && *m.Conversions == 0 {
		add(model.MonitorPriorityMed,
			"Clicks without conversions",
			"Audit LinkedIn Insight Tag on registration landing page")
	}
	// Sized in the account's currency (isRealBudget, #454): 10 lifetime or 1 a day in USD terms.
	// Before, those were compared as dollars, so a ¥2/day JPY campaign counted as real budget
	// and a KWD account's 1/day (about $3) did not.
	// A row the dispatcher marked PacingUnknown has a budget whose own currency could not be
	// trusted (unreadable, or disagreeing with the account's other budgets), so the account's
	// currency does not size it either.
	if m.Status == "PAUSED" && !m.PacingUnknown && isRealBudget(m.TotalBudget, m.BudgetDay, currency) {
		add(model.MonitorPriorityLow,
			"Campaign is PAUSED with real budget",
			"Confirm intentional pause or activate")
	}
	return items
}

// linkedinMaxReasonsInIssue bounds the rejection reasons one action item's issue text names.
const linkedinMaxReasonsInIssue = 5

// linkedinCreativeReviewItem is the action item an ACTIVE campaign's CreativeReview raises (#874),
// or nil, and whether the review says none of its ads is serving for a reason of the ads' own
// (every one rejected, held or paused), which the caller lets stand in for "Underspending":
//   - all_rejected: HIGH, every ad was rejected by LinkedIn's review, with the reasons.
//   - ads_held with any rejected or held ad: HIGH, LinkedIn holds every ad.
//   - ads_held with every ad in review: MED, nothing to fix yet but the campaign is not serving.
//   - ads_paused: MED, the campaign is ACTIVE but none of its ads is; it names any rejected, held
//     or in-review ads beside the paused ones, so a rejected ad is not hidden behind the pause.
//   - any other state with some ads rejected (serving, campaign_hold, unknown): MED, the rejected
//     ones, with the reasons.
//
// Otherwise campaign_hold and unknown raise nothing: a campaign-level hold (budget, dates) is the
// pacing rules' to report, and an unknown read is not evidence of anything.
func linkedinCreativeReviewItem(m model.AccountCampaignMetrics) (*model.AccountMonitorActionItem, bool) {
	rv := m.CreativeReview
	if m.Status != "ACTIVE" || rv == nil {
		return nil, false
	}
	item := func(p model.MonitorPriority, issue, action string) *model.AccountMonitorActionItem {
		return &model.AccountMonitorActionItem{Priority: p, Issue: issue, Action: action}
	}
	const fixRejected = "Fix each rejected ad for the reason LinkedIn gives, or replace it, in LinkedIn Campaign Manager"
	switch rv.ServingState {
	case model.LinkedInServingStateAllRejected:
		return item(model.MonitorPriorityHigh,
			fmt.Sprintf("All %d ad(s) rejected by LinkedIn's review — campaign cannot deliver", rv.Rejected)+linkedinRejectionReasonsSuffix(rv),
			fixRejected), true
	case model.LinkedInServingStateAdsHeld:
		if rv.Rejected == 0 && rv.Held == 0 {
			return item(model.MonitorPriorityMed,
				fmt.Sprintf("No ad is serving yet — %d ad(s) in LinkedIn's review", rv.InReview),
				"Wait for LinkedIn's review to finish; check back if it does not clear"), true
		}
		return item(model.MonitorPriorityHigh,
			fmt.Sprintf("No ad is serving — LinkedIn holds every ad (%d rejected, %d held, %d in review)", rv.Rejected, rv.Held, rv.InReview)+linkedinRejectionReasonsSuffix(rv),
			fixRejected+"; for a held ad, fix its lead form, post or media"), true
	case model.LinkedInServingStateAdsPaused:
		if rv.Rejected+rv.Held+rv.InReview == 0 {
			return item(model.MonitorPriorityMed,
				"Campaign is ACTIVE but none of its ads is — every ad is paused, a draft or archived",
				"Activate an ad in LinkedIn Campaign Manager, or pause the campaign"), true
		}
		return item(model.MonitorPriorityMed,
			fmt.Sprintf("No ad is serving — %d paused or draft, %d rejected, %d held, %d in review", rv.Paused, rv.Rejected, rv.Held, rv.InReview)+linkedinRejectionReasonsSuffix(rv),
			"Activate a paused ad in LinkedIn Campaign Manager, or pause the campaign; "+fixRejected), true
	}
	// Serving, a campaign-level hold or an unknown read: rejected ads are still worth fixing.
	if rv.Rejected > 0 {
		return item(model.MonitorPriorityMed,
			fmt.Sprintf("%d ad(s) rejected by LinkedIn's review", rv.Rejected)+linkedinRejectionReasonsSuffix(rv),
			fixRejected), false
	}
	return nil, false
}

// linkedinRejectionReasonsSuffix is " — " and the distinct rejection reasons of the review's
// listed creatives, sorted, at most linkedinMaxReasonsInIssue, or "" when none were given.
func linkedinRejectionReasonsSuffix(rv *model.LinkedInCreativeReview) string {
	seen := map[string]bool{}
	var reasons []string
	for _, c := range rv.Creatives {
		for _, r := range c.RejectionReasons {
			if !seen[r] {
				seen[r] = true
				reasons = append(reasons, r)
			}
		}
	}
	if len(reasons) == 0 {
		return ""
	}
	sort.Strings(reasons)
	if len(reasons) > linkedinMaxReasonsInIssue {
		reasons = append(reasons[:linkedinMaxReasonsInIssue], "…")
	}
	return " — " + strings.Join(reasons, ", ")
}
