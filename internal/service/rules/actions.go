// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package rules

import (
	"fmt"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// Priority is how urgently an action item wants attention.
type Priority string

const (
	PriorityHigh   Priority = "HIGH"
	PriorityMedium Priority = "MED"
)

// ActionItem is one thing an operator should look at, and what to do about it.
type ActionItem struct {
	// Rule identifies WHICH rule fired, as a stable token. The Issue text is for humans and
	// may be reworded; a consumer grouping or filtering by rule must not key on prose.
	Rule     string
	Priority Priority
	// CampaignID is the campaign this concerns, so a consumer can link to it without
	// matching on the name.
	CampaignID string
	Platform   string
	Issue      string
	Action     string
}

// Input is one campaign's measured state, as the rules need to see it.
//
// Deliberately NOT the wire type: the rules take plain numbers so they can be tested without
// constructing a metrics response, and so a change to the API shape does not silently change
// what the rules mean.
type Input struct {
	CampaignID string
	Platform   string
	// Status is the campaign's own lifecycle value as this service records it, not the
	// platform's run state — nothing here reads the platform's ENABLED/PAUSED back.
	Status      string
	Impressions int64
	Clicks      int64
	// Spend is the campaign's cost over the measured window, in whole units of the PLATFORM's
	// own currency. Deliberately not named SpendUSD: this service performs no FX conversion, so
	// the unit is whatever the platform bills in. It is only ever compared against that same
	// campaign's budget, and must never be summed or averaged across campaigns.
	Spend float64
	// CTRPct is clicks/impressions as a PERCENTAGE, matching what the UI renders. A ratio
	// would silently make every low-CTR threshold a hundred times too strict.
	CTRPct float64
	Pacing Pacing
	// DeliveryExpected records whether the campaign's flight has actually begun — and, on a
	// platform whose reporting lags, whether enough of it has passed for a zero to mean
	// anything. False before the flight starts and during its first day, mirroring the floor
	// the pacing rules use.
	DeliveryExpected bool
	// Conversions is the campaign's conversion count over the measured window, and is nil
	// unless the read's conversions status is `reported` (#175): the brief service passes
	// model.CampaignMetrics.ReportedConversions, so unavailable, incomplete and no_conversions
	// all arrive as nil. See model.ConversionsStatus.
	//
	// A POINTER, because the clicks-without-conversions rule turns entirely on the
	// difference between the two zeros. A campaign that earned 500 clicks and 0 measured
	// conversions is the finding the rule exists for; a campaign that earned 500 clicks on a
	// platform with no conversions concept — X, HubSpot, and Meta and Reddit outside their
	// #550/#857 recorded-event reads — has no conversion
	// figure at all, and firing on it would report the ABSENCE OF MEASUREMENT as a campaign
	// defect. A plain number cannot hold those apart: both arrive as 0.
	//
	// FLOAT64, not an integer count: Google Ads and Microsoft both type their conversion
	// metric as a double and credit fractional conversions, so rounding to a whole number
	// would report a campaign holding 0.4 conversions as having produced none — and this
	// rule would then fire on it. The fraction has to survive all the way to the comparison.
	//
	// See model.CampaignMetrics.Conversions for which platforms populate this and why.
	Conversions *float64
	// BillsPerDelivery records whether this channel charges for delivery at all.
	//
	// False for the email channel: HubSpot charges nothing per send and its adapter always
	// reports CostMicros=0, so "no spend" carries no information there. It also maps opens onto
	// Impressions, so a delivered email nobody opened looks identical to a campaign that never
	// ran — and zero_delivery would tell an operator to check targeting and approval for an
	// email that was delivered exactly as intended.
	BillsPerDelivery bool
}

// LowCTRThresholdPct is the floor below which click-through is worth flagging.
//
// One value for every platform. The four UI implementations used 0.3, 0.3 and 0.5 with no
// stated reason for the difference, which is drift rather than a platform characteristic — if a
// platform genuinely runs lower, that is an override with a comment, not a silent divergence.
const LowCTRThresholdPct = 0.3

// Evaluate runs every rule against one campaign and returns what fired, in a stable order.
//
// Rules never fire on a campaign whose metrics could not be READ — that is the caller's job to
// filter, because "we could not measure this" and "this measured zero" want opposite responses
// and only the caller knows which it has.
func Evaluate(in Input) []ActionItem {
	var items []ActionItem

	// Zero delivery. An active campaign with no impressions AND no spend is not underspending
	// — it is not running at all, and no budget change will fix it.
	//
	// Both conditions are required: impressions without spend is an unbilled serve, and spend
	// without impressions is a billing artefact. Either alone is noise; together they mean the
	// campaign never started.
	// BillsPerDelivery gates the whole rule: on a channel that charges nothing per delivery,
	// "no spend" is the normal state and says nothing about whether the campaign ran.
	//
	// DeliveryExpected gates it in time. A campaign can be dispatched days before its flight
	// begins, and one scheduled to start next week has delivered nothing for the same reason it
	// has spent nothing — it has not started. Without this the rule tells an operator to check
	// targeting and creative approval for a campaign whose only property is being early. It is
	// the same guard the pacing rules already got, applied to the one rule that was still
	// reasoning about delivery without reference to the flight.
	zeroDelivery := in.BillsPerDelivery && in.DeliveryExpected &&
		isActive(in.Status) && in.Impressions == 0 && in.Spend == 0
	if zeroDelivery {
		items = append(items, ActionItem{
			Rule: "zero_delivery", Priority: PriorityHigh,
			CampaignID: in.CampaignID, Platform: in.Platform,
			Issue:  "Campaign is active but has not delivered — no impressions and no spend",
			Action: "Check the campaign is approved and its targeting is not so narrow that it cannot serve",
		})
	}

	// Pacing. Only when a figure could actually be derived: an incomputable pacing carries
	// Pct=0, and firing "underspending at 0%" on a campaign with no recorded budget would be
	// reporting the absence of data as a finding about spend.
	//
	// Suppressed entirely when zero_delivery fired. A campaign that never started is trivially
	// at 0% of plan, so the pacing item is arithmetically true and actively misleading: the two
	// items carry OPPOSITE remedies — zero_delivery says no budget change will fix this, while
	// underspending says to adjust the budget. Emitting both makes the operator pick.
	// isActive gates these too, not just zero_delivery. Campaign.Status carries TWO kinds of
	// value — a provisioning state stamped at create (pending / created / created_degraded) and
	// a RUN state set by the toggle (active / paused) — and only some of them mean the campaign
	// is meant to be spending:
	//
	//   - `paused` is a deliberate operator decision. Zero spend is the INTENDED outcome, so an
	//     underspending item tells them to fix something they just chose.
	//   - `pending` has not necessarily reached the platform at all, so its spend figure is not
	//     evidence about pacing.
	//
	// Before this, `paused` and `pending` both raised underspending while `active` — the one
	// state where delivery is genuinely expected — raised nothing, because isActive listed only
	// the provisioning states.
	if in.Pacing.Computable && !zeroDelivery && isActive(in.Status) {
		switch in.Pacing.Label {
		case PacingUnderspending:
			items = append(items, ActionItem{
				Rule: "underspending", Priority: PriorityHigh,
				CampaignID: in.CampaignID, Platform: in.Platform,
				Issue:  fmt.Sprintf("Underspending — %.0f%% of expected spend for this point in the flight", in.Pacing.Pct),
				Action: "Broaden targeting, raise the bid, or reduce the budget to match realistic delivery",
			})
		// One rule token for both bands, as before; the ISSUE text differs because on the
		// 50/90/100 ladder (D2) the constrained band runs from just above 90% up to and including
		// exactly on plan, where "ahead of plan" would be false. Only overspending (> 100%) is
		// ahead of plan.
		case PacingConstrained:
			items = append(items, ActionItem{
				Rule: "budget_constrained", Priority: PriorityMedium,
				CampaignID: in.CampaignID, Platform: in.Platform,
				Issue:  fmt.Sprintf("Budget constrained — %.0f%% of expected spend for this point in the flight", in.Pacing.Pct),
				Action: "Raise the budget if the campaign is worth more delivery, or accept it may exhaust early",
			})
		case PacingOverspending:
			items = append(items, ActionItem{
				Rule: "budget_constrained", Priority: PriorityMedium,
				CampaignID: in.CampaignID, Platform: in.Platform,
				Issue:  fmt.Sprintf("Spending ahead of plan — %.0f%% of expected spend for this point in the flight", in.Pacing.Pct),
				Action: "Raise the budget if the campaign is worth more delivery, or accept it will exhaust early",
			})
		}
	}

	// Low CTR. Guarded on impressions rather than on CTR alone: a campaign with three
	// impressions and no clicks has a 0% CTR that means nothing, and flagging it trains
	// operators to ignore the rule.
	//
	// Also gated on the run state, like every other rule here. docs/api-catalog.md states
	// the contract without exception — "Every rule is gated on the campaign's status ... a
	// `paused` campaign raises nothing" — and this rule was the one that did not honour it,
	// so a paused campaign's historical CTR raised an item telling an operator to refresh
	// creative on something they had deliberately stopped.
	if isActive(in.Status) && in.Impressions >= minImpressionsForCTR && in.CTRPct < LowCTRThresholdPct {
		items = append(items, ActionItem{
			Rule: "low_ctr", Priority: PriorityMedium,
			CampaignID: in.CampaignID, Platform: in.Platform,
			Issue:  fmt.Sprintf("Low click-through — %.2f%% across %d impressions", in.CTRPct, in.Impressions),
			Action: "Refresh the ad copy or creative, and check the audience is the one the message is written for",
		})
	}

	// Clicks without conversions. A campaign that is buying real traffic and converting none
	// of it is spending on the wrong audience or sending them to a page that does not deliver
	// what the ad promised — a different defect from low CTR, which is about whether anyone
	// clicks at all.
	//
	// THREE gates, and each one exists because without it the rule fires on missing data
	// rather than on a finding:
	//
	//   - in.Conversions != nil gates the whole rule on the read's conversions status being
	//     `reported` (the caller passes ReportedConversions), which excludes unavailable,
	//     incomplete and no_conversions. The first two are the cases that matter most here. Three of
	//     the seven adapters (X, Reddit, HubSpot), and Meta outside its #550 recorded-event read,
	//     cannot report a campaign-level count at all, for reasons that are properties of those APIs rather than gaps here; on those
	//     platforms every campaign would otherwise present as 0 conversions and every one
	//     would be flagged, forever. But a conversion-CAPABLE channel also reaches nil when
	//     its response was incomplete — LinkedIn when a returned element omitted the metric,
	//     Microsoft on a blank ConversionsQualified cell — and firing there would raise
	//     no_conversions against a campaign that may well have converted. Both are the same
	//     "fires because data is missing" failure that trains operators to ignore an alert.
	//     This is the same shape of gate BillsPerDelivery gives zero_delivery: a rule that
	//     cannot be evaluated on the data in hand does not fire.
	//   - minClicksForConversions is the delivery floor, the direct analogue of
	//     minImpressionsForCTR on the rule above. A campaign with four clicks and no
	//     conversions has not yet earned enough traffic for zero to mean anything.
	//   - isActive keeps it consistent with every other rule per docs/api-catalog.md:
	//     "Every rule is gated on the campaign's status ... a `paused` campaign raises
	//     nothing."
	//
	// Note the rule does NOT require Impressions: clicks are the denominator that matters for
	// conversion, and the CTR rule already owns the impressions-to-clicks step of the funnel.
	// == 0 on the float is exact and deliberate: only an upstream value of EXACTLY zero may
	// fire this rule. A campaign credited 0.4 of a conversion under data-driven attribution
	// has converted, and an earlier revision that rounded the platform value to an int64
	// turned that 0.4 into a 0 and raised no_conversions against a converting campaign —
	// fabricating the finding the rule exists to report. Any threshold above zero here would
	// reintroduce that defect.
	if isActive(in.Status) && in.Conversions != nil &&
		in.Clicks >= minClicksForConversions && *in.Conversions == 0 {
		items = append(items, ActionItem{
			Rule: "no_conversions", Priority: PriorityHigh,
			CampaignID: in.CampaignID, Platform: in.Platform,
			Issue:  fmt.Sprintf("No conversions from %d clicks", in.Clicks),
			Action: "Check the landing page matches what the ad promises and that conversion tracking is firing on it",
		})
	}

	return items
}

// minClicksForConversions is the click volume below which "no conversions" is not yet a
// signal.
//
// The counterpart to minImpressionsForCTR, and set for the same reason: a campaign with a
// handful of clicks and no conversions is describing normal variance, not a broken funnel,
// and flagging it teaches operators to dismiss the rule. It is lower than the CTR floor
// because clicks are one funnel step further down and arrive one to two orders of magnitude
// less often than impressions — reusing 1000 here would mean the rule effectively never
// fired on the mid-sized campaigns this service actually runs.
//
// A judgement, not a platform limit, stated as a named constant so the next person changing
// it knows that.
const minClicksForConversions = 50

// minImpressionsForCTR is the delivery below which a CTR figure is not yet meaningful.
//
// The UI implementations had no such floor, so a campaign with a handful of impressions and no
// clicks produced a "low CTR" item on its first hour. Stated as a named constant rather than an
// inline literal so the next person changing it knows it is a judgement, not a platform limit.
const minImpressionsForCTR = 1000

// isActive reports whether the campaign is in a state where delivery is expected.
//
// An ALLOW-LIST of this service's own lifecycle values, not an exclusion.
//
// `Campaign.Status` carries TWO axes in one column (see model.Campaign.Status): a PROVISIONING
// state stamped at create — `pending`, `created`, `created_degraded`, `group_created`,
// `unconfirmed`, `deleted` — and a RUN state set by the status toggle, `active` / `paused`.
// Delivery is expected on:
//
//   - created — the campaign was created and confirmed.
//   - created_degraded — the campaign was created, but some variants failed. It IS delivering,
//     so a zero-delivery finding on it is real; excluding it would hide a broken campaign
//     precisely because it was already partly broken.
//   - active — the run state a caller sets by resuming. The clearest case of all, and the one an
//     earlier version of this predicate omitted: it listed only the provisioning states, so a
//     campaign someone had explicitly resumed raised no findings at all.
//
// The rest are deliberately excluded. `paused` is a deliberate operator decision, so zero spend
// is the INTENDED outcome and a finding against it argues with the person who chose it;
// `pending` is an in-flight claim that may not have reached the platform; `unconfirmed` and
// `group_created` are partial states where a zero-delivery finding would report a dispatch
// problem as a targeting one; `deleted` is gone.
//
// Written as an allow-list because `status != deleted` would sweep every future status into
// "expected to deliver" the moment one is added, with nothing failing to say so.
func isActive(status string) bool {
	switch status {
	case model.CampaignStatusCreated, model.CampaignStatusCreatedDegraded, model.CampaignRunActive:
		return true
	default:
		return false
	}
}
