// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
)

// A Google Ads campaign carries EXACTLY ONE bidding strategy, as a oneof: the create
// payload names one of `manualCpc`, `targetSpend`, `maximizeConversions`,
// `maximizeConversionValue` (and others this client does not offer), and naming two is
// rejected. Until this file existed the choice was hard-coded per channel — `manualCpc{}`
// on Search, `targetSpend{}` on Demand Gen — which is why no campaign this service created
// could ever bid toward a conversion.
//
// The names below are the CALLER's vocabulary, not Google's. They are the labels the Google
// Ads UI uses, lower-cased and hyphenated, because the operator picking one is reading that
// UI and not the proto. `target-cpa` and `target-roas` are the two places the two
// vocabularies genuinely disagree: Google folded the standalone TargetCpa and TargetRoas
// strategies into MaximizeConversions and MaximizeConversionValue with a target set, and the
// UI still calls them by the old names. So both spellings are accepted and both resolve to
// the surviving strategy, except on Demand Gen and Display, which send the standalone
// targetCpa (see targetCPA) — the difference being only that the target is REQUIRED when the caller names
// the target-bearing label, and optional when they name the maximize- one.
const (
	biddingManualCPC               = "manual-cpc"
	biddingMaximizeClicks          = "maximize-clicks"
	biddingMaximizeConversions     = "maximize-conversions"
	biddingTargetCPA               = "target-cpa"
	biddingMaximizeConversionValue = "maximize-conversion-value"
	biddingTargetROAS              = "target-roas"
	// biddingTargetImpressionShare is Search's target impression share (C27, #1093), offered at
	// create only while GOOGLE_ADS_TARGET_IMPRESSION_SHARE_ENABLED is on; see
	// targetImpressionShare.
	biddingTargetImpressionShare = "target-impression-share"
	// biddingManualCPM is Display's viewable CPM (C27 part 2, #1104): the caller sets a bid per
	// thousand viewable impressions. Offered at create only while
	// GOOGLE_ADS_DISPLAY_VIEWABLE_CPM_ENABLED is on; see manualCPM.
	biddingManualCPM = "manual-cpm"
)

const (
	// minTargetCPA/maxTargetCPA bound a target cost per acquisition in whole units of
	// the ad ACCOUNT's currency. The floor is the smallest amount that still rounds to a
	// non-zero micros value under the same "0 means unset" convention validateCPCBid
	// uses; the ceiling is this client's sanity bound, not a Google limit — a six-figure
	// target CPA is a typo (a budget pasted into the wrong field) far more often than an
	// intent.
	minTargetCPA = 0.01
	maxTargetCPA = 1_000_000.0

	// minTargetROAS/maxTargetROAS are Google's own documented bounds for
	// target_roas, which is a RATIO and not a percentage: 1.0 means "break even", 4.0
	// means "four units of conversion value per unit spent".
	//
	// They are reproduced rather than widened or narrowed, and narrowing them to catch
	// the percentage spelling would be the wrong trade. 400 meaning 400% is a plausible
	// caller mistake, but 400 is also a value Google accepts, so refusing it would refuse
	// a create upstream would have taken — the over-refusal this package's guards must
	// never commit. The spelling is documented on CampaignInput.TargetROAS and named in
	// the ceiling's own error message instead; only a value above 1000 can be refused on
	// evidence rather than on suspicion.
	minTargetROAS = 0.01
	maxTargetROAS = 1000.0

	// maxConversionActions caps the conversion-goal list. This client's bound, not
	// Google's: the list is sent inline on the custom goal write and an unbounded one turns
	// a caller typo into a multi-megabyte payload. It is set far above any plausible
	// account's conversion-action count so it never refuses a real intent.
	maxConversionActions = 100
)

// conversionActionIDRE and conversionActionResourceRE pin the two spellings a caller may
// use for a conversion action. Both are checked against the string BEFORE it reaches a
// create payload, because a malformed resource name is rejected by Google AFTER the budget
// mutate has committed — the orphan this package's whole preflight exists to avoid. They pin
// the SHAPE; the id must also be canonical (nonCanonicalConversionAction).
var (
	conversionActionIDRE       = regexp.MustCompile(`^\d+$`)
	conversionActionResourceRE = regexp.MustCompile(`^customers/(\d+)/conversionActions/(\d+)$`)
)

// nonCanonicalConversionAction refuses a conversion action whose id is not canonicalCampaignID's
// positive int64 in canonical form. The regexes accept any digit run, so an id past int64, 0,
// or "0555" (a second spelling of 555 that would slip past the de-dupe) would otherwise reach
// the conversion goal write, which runs after the budget and campaign exist.
func nonCanonicalConversionAction(action string) error {
	return fmt.Errorf("google-ads: conversion action %q does not carry a positive canonical id "+
		"(base-10, no leading zero, within int64); write it as Google returns it",
		capForError(action))
}

// manualCPC is `campaign.manual_cpc`. It has fields in the proto (enhanced_cpc_enabled,
// long deprecated) and this client sends none of them, so the type is deliberately empty
// and marshals to `{}` — which is what names the strategy.
type manualCPC struct{}

// manualCPM is `campaign.manual_cpm`, Display's viewable CPM (C27 part 2, #1104). The proto
// message has no fields, so it marshals to `{}`; the bid itself is each ad group's
// cpmBidMicros. NOT PROBED: the probe is listed on #1104.
type manualCPM struct{}

// targetSpend is `campaign.target_spend`, the strategy the Google Ads UI calls Maximize
// Clicks. Empty for the same reason manualCPC is: its only remaining field,
// cpc_bid_ceiling_micros, is marked deprecated in the proto, and sending a deprecated field
// risks a rejection that would land after the budget mutate.
type targetSpend struct{}

// maximizeConversions is `campaign.maximize_conversions`. A zero TargetCpaMicros is OMITTED
// rather than sent as 0, and the two meanings must not collide: omitted means "bid for as
// many conversions as the budget allows", while an explicit 0 would be a target of nothing.
// omitempty is what keeps them apart, and minTargetCPA is what guarantees an accepted target
// never rounds down into the unset zero.
type maximizeConversions struct {
	TargetCpaMicros int64 `json:"targetCpaMicros,omitempty"`
}

// targetCPA is `campaign.target_cpa`, the standalone strategy the note above says Google
// folded into maximizeConversions. Demand Gen (#474) and Display (#578) are the channels
// this client sends it on. A validateOnly probe on 2026-11-03 at v23 found a Demand Gen
// campaign with a non-shared budget accepts `targetCpa: {targetCpaMicros}` and refuses
// `maximizeConversions: {targetCpaMicros}` (OPERATION_NOT_PERMITTED_FOR_CONTEXT). A
// validateOnly probe on 2026-11-11 at v23 found Display behaves the same way, and that
// SEARCH and PERFORMANCE_MAX are the opposite: they accept the folded form and refuse the
// standalone one with the same error, so the choice is per channel, never global. No
// omitempty: this arm is rendered only when a target exists, and the target is its content.
//
// VERSION-SCOPED: probed at v23 only. Campaign.target_cpa is still in the v26 reference and
// no v24-v26 release note changes it, but a client API version bump must re-probe this
// payload on Demand Gen and Display before trusting it; the v26 probe is listed on #996.
type targetCPA struct {
	TargetCpaMicros int64 `json:"targetCpaMicros"`
}

// targetROAS is `campaign.target_roas`, the standalone strategy the note at the top of this file
// says Google folded into maximizeConversionValue. Demand Gen is the only channel this client
// sends it on, and only while GOOGLE_ADS_DG_TARGET_ROAS_ENABLED is on (C8, #1002): the standalone
// form is the one Demand Gen accepted for target CPA (see targetCPA), so it is the documented
// shape built first. NOT PROBED: the validateOnly probe of this payload, the folded form and a
// control is listed on #1002, and the flag stays off until it passes. No omitempty: this arm is
// rendered only when a target exists.
type targetROAS struct {
	TargetRoas float64 `json:"targetRoas"`
}

// maximizeConversionValue is `campaign.maximize_conversion_value`, with the same
// omitted-versus-zero argument as maximizeConversions: no TargetRoas means "maximize value
// within the budget", and minTargetROAS keeps an accepted target clear of the unset zero.
type maximizeConversionValue struct {
	TargetRoas float64 `json:"targetRoas,omitempty"`
}

// targetImpressionShare is Google's TargetImpressionShare strategy (C27, #1093): bid to show
// in a page location for a fraction of the auctions, under a CPC ceiling. All three are
// REQUIRED here (validateImpressionShare): Google defaults a missing ceiling, and a strategy
// that bids to "show up" with no cap is the one this client must not send by omission.
// NOT PROBED: the probe is listed on #1093.
type targetImpressionShare struct {
	Location               string `json:"location"`
	LocationFractionMicros int64  `json:"locationFractionMicros"`
	CPCBidCeilingMicros    int64  `json:"cpcBidCeilingMicros"`
}

// impressionShareLocations maps the caller's location spelling to Google's enum.
var impressionShareLocations = map[string]string{
	"anywhere-on-page":     "ANYWHERE_ON_PAGE",
	"top-of-page":          "TOP_OF_PAGE",
	"absolute-top-of-page": "ABSOLUTE_TOP_OF_PAGE",
}

// biddingFields is the bidding half of a campaign create payload, embedded ANONYMOUSLY into
// both channel payloads so its JSON keys flatten into the campaign object.
//
// It is one shared type rather than a copy per channel because the oneof invariant — at most
// one of these five is ever non-nil — is a property of the Google Ads campaign resource, not
// of a channel. Two copies would be two places to break it. The channels still disagree
// about WHICH strategies they accept, and that disagreement lives in validateBiddingPlan
// where it can be stated once with its reasons.
type biddingFields struct {
	ManualCPC               *manualCPC               `json:"manualCpc,omitempty"`
	TargetSpend             *targetSpend             `json:"targetSpend,omitempty"`
	MaximizeConversions     *maximizeConversions     `json:"maximizeConversions,omitempty"`
	MaximizeConversionValue *maximizeConversionValue `json:"maximizeConversionValue,omitempty"`
	// TargetCpa is set on Demand Gen and Display only; see targetCPA and
	// biddingPlan.standaloneTargetCPA. Probed at v23 only; the v26 re-probe is listed on #996
	// (see targetCPA).
	TargetCpa *targetCPA `json:"targetCpa,omitempty"`
	// TargetRoas is set on Demand Gen only, behind GOOGLE_ADS_DG_TARGET_ROAS_ENABLED; see
	// targetROAS and biddingPlan.standaloneTargetROAS.
	TargetRoas *targetROAS `json:"targetRoas,omitempty"`
	// TargetImpressionShare is set on Search only, behind
	// GOOGLE_ADS_TARGET_IMPRESSION_SHARE_ENABLED (C27); see targetImpressionShare.
	TargetImpressionShare *targetImpressionShare `json:"targetImpressionShare,omitempty"`
	// ManualCpm is set on Display only, behind GOOGLE_ADS_DISPLAY_VIEWABLE_CPM_ENABLED (C27
	// part 2); see manualCPM.
	ManualCpm *manualCPM `json:"manualCpm,omitempty"`
}

// biddingPlan is the validated, resolved bidding intent: which strategy, its target if it
// takes one, and the conversion actions the campaign optimizes toward. Resolved in the PURE
// preflight with everything else, so an unknown strategy name, an out-of-range target or a
// malformed conversion-action name fails before the budget mutate rather than after a paid
// campaign exists.
type biddingPlan struct {
	// strategy is the normalized caller vocabulary, never empty after validation — the
	// channel default is substituted when the caller names none. It is kept (rather than
	// only the payload) because the cascade reports it in a step line, and
	// `target-cpa` and `maximize-conversions` produce the same payload while meaning
	// different things to the operator reading that line.
	strategy        string
	targetCPAMicros int64
	targetROAS      float64
	// conversionActions are fully-qualified resource names, deduplicated, in the order
	// the caller gave them. They are NOT part of the create payload: they become a
	// campaign-level conversion goal after the campaign exists (conversion_goal.go, #436).
	conversionActions []string
	// standaloneTargetCPA renders a target CPA as the standalone `targetCpa` strategy
	// rather than as maximizeConversions.targetCpaMicros. Set on Demand Gen and Display,
	// the channels whose probes refused the folded form; Search and Performance Max refuse
	// the standalone form instead (see targetCPA).
	standaloneTargetCPA bool
	// standaloneTargetROAS renders a target ROAS as the standalone `targetRoas` strategy rather
	// than as maximizeConversionValue.targetRoas. Set on Demand Gen only (C8), which reaches a
	// target ROAS only with GOOGLE_ADS_DG_TARGET_ROAS_ENABLED on; see targetROAS.
	standaloneTargetROAS bool
	// impressionShare is the resolved target impression share, set only under
	// biddingTargetImpressionShare (C27).
	impressionShare *targetImpressionShare
}

// fields renders the plan as the payload half of a campaign create. Exactly one strategy
// pointer is set, which is the oneof invariant the Google Ads campaign resource requires.
func (p biddingPlan) fields() biddingFields {
	var f biddingFields
	switch p.strategy {
	case biddingManualCPC:
		f.ManualCPC = &manualCPC{}
	case biddingMaximizeClicks:
		f.TargetSpend = &targetSpend{}
	case biddingMaximizeConversions, biddingTargetCPA:
		if p.standaloneTargetCPA && p.targetCPAMicros != 0 {
			f.TargetCpa = &targetCPA{TargetCpaMicros: p.targetCPAMicros}
			break
		}
		f.MaximizeConversions = &maximizeConversions{TargetCpaMicros: p.targetCPAMicros}
	case biddingMaximizeConversionValue, biddingTargetROAS:
		if p.standaloneTargetROAS && p.targetROAS != 0 {
			f.TargetRoas = &targetROAS{TargetRoas: p.targetROAS}
			break
		}
		f.MaximizeConversionValue = &maximizeConversionValue{TargetRoas: p.targetROAS}
	case biddingTargetImpressionShare:
		f.TargetImpressionShare = p.impressionShare
	case biddingManualCPM:
		f.ManualCpm = &manualCPM{}
	}
	return f
}

// biddingOptimizesConversions reports whether the plan's strategy bids toward conversions.
// Under manual CPC or maximize clicks a campaign-level goal still decides what the campaign
// counts as a conversion, but not what it bids for, and the step line says so.
func (p biddingPlan) biddingOptimizesConversions() bool {
	switch p.strategy {
	case biddingMaximizeConversions, biddingTargetCPA, biddingMaximizeConversionValue, biddingTargetROAS:
		return true
	default:
		return false
	}
}

// describe is the operator-facing phrase for the cascade's step line, e.g.
// "target CPA 25.00". It names what was actually sent, so a plan whose optional target was
// omitted does not claim one.
func (p biddingPlan) describe() string {
	switch {
	case p.impressionShare != nil:
		return fmt.Sprintf("%s, %g%% %s, max CPC %.2f", p.strategy,
			float64(p.impressionShare.LocationFractionMicros)/10_000, p.impressionShare.Location,
			float64(p.impressionShare.CPCBidCeilingMicros)/microsPerUnit)
	case p.targetCPAMicros != 0:
		return fmt.Sprintf("%s, target CPA %.2f", p.strategy, float64(p.targetCPAMicros)/microsPerUnit)
	case p.targetROAS != 0:
		return fmt.Sprintf("%s, target ROAS %g", p.strategy, p.targetROAS)
	default:
		return p.strategy
	}
}

// defaultBiddingStrategy is the strategy a channel gets when the caller names none.
//
// These are not house preferences — they are the strategies this client hard-coded before
// the field existed, kept so that a create that omits BiddingStrategy produces a
// BYTE-IDENTICAL payload to the one it produced before. Every campaign created by this
// service to date was made with one of these two, and a new default would silently change
// how an existing caller's campaigns bid.
// Performance Max is the one channel whose default was never a hard-coded literal to
// preserve — nothing has been created on it — so its default is simply the strategy the
// channel is built around and the one Google's own create flow starts from.
func defaultBiddingStrategy(kind string) string {
	switch kind {
	case campaignKindDemandGen:
		return biddingMaximizeClicks
	case campaignKindPerformanceMax:
		return biddingMaximizeConversions
	case campaignKindVideo:
		// Same situation as Performance Max — nothing has been created on this channel, so
		// there is no prior literal to preserve — and the same answer: a VIDEO_ACTION
		// campaign exists to buy a conversion on the landing page, and maximize-conversions
		// is the strategy Google's own create flow starts it from. See
		// videoBiddingStrategies for why the set around it is deliberately narrow.
		return biddingMaximizeConversions
	case campaignKindDisplay:
		// Nothing has been created on this channel either, so again there is no prior
		// literal to preserve. Maximize conversions rather than maximize clicks because
		// every campaign this service creates carries ONE registration URL and exists to
		// buy a completion on it — and because manual CPC, which Google does accept on
		// Display, is not a strategy this client can default to: see
		// displayBiddingStrategies.
		return biddingMaximizeConversions
	default:
		return biddingManualCPC
	}
}

// demandGenBiddingStrategies is the set this client will send on DEMAND_GEN.
//
// Maximize clicks, maximize conversions, target CPA and maximize conversion value, each
// accepted by a validateOnly campaigns:mutate on 2026-11-03 at v23 with a NON-shared budget —
// the kind every LFX create makes (explicitlyShared false). Target CPA is sent as the
// standalone `targetCpa`, because the same probe refused maximizeConversions.targetCpaMicros
// on this channel; see targetCPA.
//
// The set was maximize clicks alone until #474. A 2026-08-14 probe had returned
// BIDDING_STRATEGY_TYPE_INCOMPATIBLE_WITH_SHARED_BUDGET for DEMAND_GEN + maximizeConversions,
// and that refusal was about a SHARED budget, not the channel; see the note in demandgen.go.
//
// TARGET ROAS is not probed: the accepted maximize-conversion-value payload carried no target,
// and the folded target CPA is refused here, so the folded targetRoas cannot be assumed to pass.
// It is offered only while GOOGLE_ADS_DG_TARGET_ROAS_ENABLED is on (C8, #1002;
// demandGenBiddingStrategiesWithTargetROAS), sent as the standalone `targetRoas` (see
// targetROAS). With the flag off validateBiddingPlan refuses `target-roas` (absent from this
// set) and a TargetROAS under `maximize-conversion-value` on this channel, as before.
var demandGenBiddingStrategies = map[string]bool{
	biddingMaximizeClicks:          true,
	biddingMaximizeConversions:     true,
	biddingTargetCPA:               true,
	biddingMaximizeConversionValue: true,
}

// demandGenBiddingStrategiesWithTargetROAS is demandGenBiddingStrategies plus target ROAS, the
// set while GOOGLE_ADS_DG_TARGET_ROAS_ENABLED is on (C8).
var demandGenBiddingStrategiesWithTargetROAS = unionStrategies(demandGenBiddingStrategies,
	map[string]bool{biddingTargetROAS: true})

// demandGenStrategies is Demand Gen's set for this deployment: targetROAS is
// GOOGLE_ADS_DG_TARGET_ROAS_ENABLED, passed in by the dispatcher.
func demandGenStrategies(targetROAS bool) map[string]bool {
	if targetROAS {
		return demandGenBiddingStrategiesWithTargetROAS
	}
	return demandGenBiddingStrategies
}

// performanceMaxBiddingStrategies is the set this client will send on PERFORMANCE_MAX.
//
// The four CONVERSION-based strategies and nothing else, which is Google's own rule
// rather than a fence this client chose: Performance Max has no manual bidding and no
// maximize-clicks — the campaign exists to buy conversions, and the API rejects the
// other two outright. Refusing them here moves a rejection that would land after the
// budget mutate to before it.
var performanceMaxBiddingStrategies = map[string]bool{
	biddingMaximizeConversions:     true,
	biddingTargetCPA:               true,
	biddingMaximizeConversionValue: true,
	biddingTargetROAS:              true,
}

// videoBiddingStrategies is the set this client will send on VIDEO (VIDEO_ACTION).
//
// NOT LIVE-VERIFIED, and that is why it is the narrowest set of the four rather than the
// widest. Every other set here was settled by running a validateOnly campaigns:mutate
// against the live API — demandGenBiddingStrategies records the probes and their dates.
// No such call has been made for VIDEO_ACTION, because the only reachable Google account
// is a production one and a validateOnly mutate is still a POST to it.
//
// So the set is chosen the way an unverified set has to be: the two strategies Google's
// published VIDEO_ACTION documentation names — maximize conversions, and target CPA, the
// same strategy with a target attached — and nothing else. The error for the rest is
// explicit and lands at preflight, before any mutate, which costs a caller one clear
// message. Guessing wider costs them an HTTP 400 AFTER the budget has been created and
// paid for.
//
// Widening this set is a live-API question, not a code-reading one: run a validateOnly
// campaigns:mutate for VIDEO/VIDEO_ACTION with the candidate strategy on a non-production
// account and record the result here, as demandGenBiddingStrategies does for its own.
var videoBiddingStrategies = map[string]bool{
	biddingMaximizeConversions: true,
	biddingTargetCPA:           true,
}

// displayBiddingStrategies is the set this client will send on DISPLAY.
//
// LIVE-VERIFIED for the automated strategies by a validateOnly campaigns:mutate on
// 2026-11-11 at v23 (#578): DISPLAY accepted `targetSpend: {}`, `maximizeConversions: {}`,
// the standalone `targetCpa: {targetCpaMicros}`, `maximizeConversionValue: {}` and
// `maximizeConversionValue: {targetRoas}`, and refused `maximizeConversions:
// {targetCpaMicros}` (OPERATION_NOT_PERMITTED_FOR_CONTEXT). Until that probe this set was
// read off Google's documentation, and a Display create with a target CPA failed in prod
// after its budget existed; a target CPA now renders as the standalone `targetCpa`
// (biddingPlan.standaloneTargetCPA). Widening it is still a live-API question, not a
// code-reading one.
//
// The five AUTOMATED strategies, which is wider than Video's two because Display's
// published support for them is not in doubt — a standard Display campaign takes the
// portfolio strategies the Search channel takes, less the manual one.
//
// MANUAL CPC WAS THE DELIBERATE OMISSION, and it was the one refusal in this package that
// is NOT a restatement of an upstream rule. Google accepts manualCpc on a Display
// campaign. This client refused it because its DISPLAY AD GROUP PAYLOAD CARRIED NO BID:
// displayAdGroupCreate had no cpcBidMicros field, and the preflight refused CPCBid on
// every non-Search channel, so a manual-CPC Display campaign created from here would have
// gone live bidding a number nobody supplied. That is the same shape of reasoning the campaign
// negative-keyword fence uses about Performance Max — Google accepts the thing; this
// client does not create it — and it is stated as a client limitation rather than dressed
// up as an upstream rule, because the two are not interchangeable and a reader widening
// this set later needs to know which one they are arguing with.
//
// C9 (#1006) closed it at create: the ad group now carries cpcBidMicros, and
// displayBiddingStrategiesWithManualCPC admits manualCpc behind
// GOOGLE_ADS_DISPLAY_MANUAL_CPC_ENABLED. This set, without it, is still what the flag-off
// create and the live bid strategy change use.
var displayBiddingStrategies = map[string]bool{
	biddingMaximizeClicks:          true,
	biddingMaximizeConversions:     true,
	biddingTargetCPA:               true,
	biddingMaximizeConversionValue: true,
	biddingTargetROAS:              true,
}

// displayBiddingStrategiesWithManualCPC is displayBiddingStrategies plus manual CPC, the set a
// Display CREATE takes while GOOGLE_ADS_DISPLAY_MANUAL_CPC_ENABLED is on (C9, #1006), now that
// the Display ad group carries cpcBidMicros. NOT PROBED: the probe is listed on #1006. The live
// bid strategy change keeps displayBiddingStrategies, because it would switch a campaign whose
// ad groups may carry no bid.
var displayBiddingStrategiesWithManualCPC = unionStrategies(displayBiddingStrategies,
	map[string]bool{biddingManualCPC: true})

// displayStrategies is the set a Display CREATE takes on this deployment: the automated set,
// plus manual CPC while GOOGLE_ADS_DISPLAY_MANUAL_CPC_ENABLED is on (C9), plus viewable CPM
// while GOOGLE_ADS_DISPLAY_VIEWABLE_CPM_ENABLED is on (C27 part 2, #1104; NOT PROBED). The live
// bid strategy change keeps displayBiddingStrategies, so it never switches a campaign to
// either: its ad groups may carry no bid of that kind.
func displayStrategies(manualCPC, viewableCPM bool) map[string]bool {
	allowed := displayBiddingStrategies
	if manualCPC {
		allowed = displayBiddingStrategiesWithManualCPC
	}
	if viewableCPM {
		allowed = unionStrategies(allowed, map[string]bool{biddingManualCPM: true})
	}
	return allowed
}

// searchBiddingStrategies is the set this client will send on SEARCH without
// GOOGLE_ADS_TARGET_IMPRESSION_SHARE_ENABLED. Search is the channel the manual and the automated
// strategies were both designed for, and `manualCpc` is what this client has always sent there.
//
// The flag-off create and the live bid strategy change use this set; a flag-on create uses
// searchBiddingStrategiesWithImpressionShare (C27).
var searchBiddingStrategies = map[string]bool{
	biddingManualCPC:               true,
	biddingMaximizeClicks:          true,
	biddingMaximizeConversions:     true,
	biddingTargetCPA:               true,
	biddingMaximizeConversionValue: true,
	biddingTargetROAS:              true,
}

// searchBiddingStrategiesWithImpressionShare is searchBiddingStrategies plus target impression
// share, the set a Search CREATE takes while GOOGLE_ADS_TARGET_IMPRESSION_SHARE_ENABLED is on
// (C27, #1093). NOT PROBED: the probe is listed on #1093. The live bid strategy change keeps
// searchBiddingStrategies (biddingStrategiesFor).
var searchBiddingStrategiesWithImpressionShare = unionStrategies(searchBiddingStrategies,
	map[string]bool{biddingTargetImpressionShare: true})

// biddingSetIsLiveVerified reports whether this channel's strategy set was settled by a
// validateOnly campaigns:mutate against the live API, rather than read off Google's
// published documentation.
//
// It exists so the refusal message can tell a caller WHICH of those two a refusal rests
// on. The distinction is not cosmetic: a documented-only set is the one a reader may
// reasonably widen after running the check, and a verified one is a rejection this client
// has actually observed. The default is the UNVERIFIED side, so a channel added later
// understates its own evidence rather than claiming a check nobody ran.
func biddingSetIsLiveVerified(kind string) bool {
	switch kind {
	case campaignKindVideo:
		return false
	default:
		return true
	}
}

// knownBiddingStrategies is every name this package recognizes, used only to tell an unknown
// name apart from a name that is known but wrong for the channel. The two produce different
// errors because they need different fixes: a typo is corrected in place, while a valid
// strategy on the wrong channel means creating a different campaign.
//
// Built as the UNION of the per-channel sets rather than aliased to the Search one. An alias
// read correctly only while Search happened to be a superset of every other channel: the
// first strategy a channel accepts that Search does not would have been reported as an
// unknown NAME, which is an over-refusal of a create Google would have taken. The union
// cannot under-report, and it cannot drift, because there is no second list to maintain.
var knownBiddingStrategies = unionStrategies(searchBiddingStrategiesWithImpressionShare, demandGenBiddingStrategies, performanceMaxBiddingStrategies, videoBiddingStrategies, displayStrategies(true, true))

// unionStrategies collects every name in the given sets into a new map. A new map, not one of
// the inputs: the result is a distinct concept from any single channel's set, and sharing
// backing storage with one of them would couple the two silently.
func unionStrategies(sets ...map[string]bool) map[string]bool {
	out := make(map[string]bool)
	for _, set := range sets {
		for name := range set {
			out[name] = true
		}
	}
	return out
}

// sortedKeys renders a strategy set for an error message. Sorted, because map iteration
// order is randomized and an error whose supported-values list reshuffles between two
// identical calls reads as two different errors to anyone diffing logs — and to the golden
// tests that pin these messages.
func sortedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// validateBiddingPlan resolves the caller's bidding intent for a given campaign KIND.
//
// Pure: no network, no clock. The customer id is passed in rather than read from a client so
// this stays a free function alongside every other preflight validator; it is needed only to
// qualify a bare conversion-action id into a resource name.
//
// Every refusal here is a refusal to SEND, not a refusal to validate: nothing in this
// function talks to Google, so a plan that survives it has already decided the whole bidding
// half of the payload before a single micro of budget is committed.
func validateBiddingPlan(kind, customerID string, in CampaignInput) (biddingPlan, error) {
	strategy := strings.ToLower(strings.TrimSpace(in.BiddingStrategy))
	if strategy == "" {
		strategy = defaultBiddingStrategy(kind)
	}
	// A SWITCH, not a Demand Gen test with a Search fallback. The earlier shape gave
	// any channel added later the un-restricted Search set by default — including
	// manual CPC on a channel that has no manual bidding — and the rejection would land
	// after the budget mutate, which is the one outcome this whole preflight exists to
	// prevent. Every kind now names its own set.
	//
	// Resolved BEFORE the unknown-name check so that check can advertise the set that
	// actually applies here. Listing every name the package recognizes answered a typo on
	// Demand Gen with six names of which the next guard then accepted one, so the caller
	// fixed the typo from the list and got a second error for it — one mistake, two round
	// trips.
	var allowed map[string]bool
	switch kind {
	case campaignKindDemandGen:
		allowed = demandGenStrategies(in.DemandGenTargetROAS)
	case campaignKindPerformanceMax:
		allowed = performanceMaxBiddingStrategies
	case campaignKindVideo:
		allowed = videoBiddingStrategies
	case campaignKindDisplay:
		allowed = displayStrategies(in.DisplayManualCPC, in.DisplayViewableCPM)
	default:
		allowed = searchBiddingStrategies
		if in.TargetImpressionShare {
			allowed = searchBiddingStrategiesWithImpressionShare
		}
	}

	if !knownBiddingStrategies[strategy] {
		return biddingPlan{}, fmt.Errorf("google-ads: unknown bidding strategy %q; supported on %s: %s", capForError(in.BiddingStrategy), kind, strings.Join(sortedKeys(allowed), ", "))
	}
	if !allowed[strategy] {
		// The parenthetical differs by channel because the CLAIM behind it does. Some
		// channels' sets were settled by a live validateOnly mutate, and saying so is
		// what tells a caller the refusal is evidence rather than caution. Video's was
		// not, and repeating the verified sentence there would make this client assert a
		// check it never ran. Display's automated set was (#578), and its one refusal,
		// manual CPC, is this client's own limitation, so it says that instead.
		//
		// A helper rather than a second `if`: the predicate is "has this channel's set
		// been live-verified", one fact per channel, and a chain of channel tests here
		// would have to be found and extended again by whoever adds the sixth.
		reason := "which is the only combination verified against the live API; the others were rejected AFTER the budget was created"
		if kind == campaignKindDemandGen {
			// The target ROAS clause follows the same flag value that chose `allowed`, so the
			// message never calls target ROAS off while listing it.
			roasNote := "target ROAS was not probed on this channel and is off on this deployment (GOOGLE_ADS_DG_TARGET_ROAS_ENABLED)"
			if in.DemandGenTargetROAS {
				roasNote = "target ROAS is enabled on this deployment (GOOGLE_ADS_DG_TARGET_ROAS_ENABLED) but not yet probed"
			}
			reason = "the set verified by validateOnly probes; " + roasNote + ", and an unverified strategy fails AFTER the budget is created"
		}
		if kind == campaignKindDisplay {
			reason = "the automated strategies verified by a validateOnly probe; manual CPC is off on this deployment (GOOGLE_ADS_DISPLAY_MANUAL_CPC_ENABLED), not refused by Google"
			if in.DisplayManualCPC {
				reason = "the automated strategies verified by a validateOnly probe, and manual CPC, enabled on this deployment (GOOGLE_ADS_DISPLAY_MANUAL_CPC_ENABLED) but not yet probed"
			}
		}
		if strategy == biddingManualCPM && kind == campaignKindDisplay {
			reason = "viewable CPM is off on this deployment (GOOGLE_ADS_DISPLAY_VIEWABLE_CPM_ENABLED), not refused by Google"
		}
		if strategy == biddingTargetImpressionShare && kind == campaignKindSearch {
			reason = "target impression share is off on this deployment (GOOGLE_ADS_TARGET_IMPRESSION_SHARE_ENABLED), not refused by Google"
		}
		if !biddingSetIsLiveVerified(kind) {
			reason = "a set read off Google's published documentation for this channel; this client has NOT yet verified it against the live API, and sending an unverified strategy fails AFTER the budget is created"
		}
		remedy := "omit BiddingStrategy for the channel default, or create a Search campaign"
		if kind == campaignKindSearch {
			remedy = "omit BiddingStrategy for the channel default, or choose another Search strategy"
		}
		// Viewable CPM off Display (C27 part 2): the channel is the reason on every channel, Video's
		// unverified set included, and Search is not the remedy, since it does not take it either.
		if strategy == biddingManualCPM && kind != campaignKindDisplay {
			reason = "viewable CPM is a Display strategy"
			remedy = "omit BiddingStrategy for the channel default, or create a Display campaign"
		}
		return biddingPlan{}, fmt.Errorf("google-ads: bidding strategy %q is not supported on %s (this client sends only %s there, %s); %s", strategy, kind, strings.Join(sortedKeys(allowed), ", "), reason, remedy)
	}

	// The two targets are validated against the strategy that can carry them, and REFUSED
	// on one that cannot rather than dropped. A target CPA accepted and then discarded is
	// the same defect LFXV2-3283 fixed for geo: the operator reads "campaign created" and
	// believes Google is bidding to their number while it is bidding to nothing of the
	// kind, and the one field whose entire purpose is to CAP what a conversion costs is
	// the worst place in this payload to lose silently.
	//
	// Demand Gen takes maximize-conversion-value with NO target (#474): the probe sent none,
	// and the folded target CPA is refused on this channel, so the folded targetRoas is not
	// assumed to pass. Refused rather than dropped, for the reason given above. Checked
	// BEFORE the strategy-carries-a-target arms: under any strategy, the answer on this
	// channel is "omit it", and the generic arm would send a caller on maximize-clicks to a
	// strategy that refuses the same target, one mistake in two round trips.
	// With GOOGLE_ADS_DG_TARGET_ROAS_ENABLED on (C8) the target is accepted and sent as the
	// standalone targetRoas (standaloneTargetROAS below), so this refusal applies only while off.
	if in.TargetROAS != 0 && kind == campaignKindDemandGen && !in.DemandGenTargetROAS {
		return biddingPlan{}, fmt.Errorf("google-ads: a target ROAS is not supported on %s on this deployment (GOOGLE_ADS_DG_TARGET_ROAS_ENABLED is off; this client has verified %q there only without a target); omit TargetROAS", kind, biddingMaximizeConversionValue)
	}
	takesCPA := strategy == biddingMaximizeConversions || strategy == biddingTargetCPA
	takesROAS := strategy == biddingMaximizeConversionValue || strategy == biddingTargetROAS
	if in.TargetCPA != 0 && !takesCPA {
		return biddingPlan{}, fmt.Errorf("google-ads: a target CPA is not supported by the %q bidding strategy (only %q and %q carry one); omit TargetCPA, or choose one of those strategies", strategy, biddingMaximizeConversions, biddingTargetCPA)
	}
	if in.TargetROAS != 0 && !takesROAS {
		return biddingPlan{}, fmt.Errorf("google-ads: a target ROAS is not supported by the %q bidding strategy (only %q and %q carry one); omit TargetROAS, or choose one of those strategies", strategy, biddingMaximizeConversionValue, biddingTargetROAS)
	}
	// The target-bearing spellings REQUIRE their target. `target-cpa` with no CPA is not
	// the same request as `maximize-conversions` — the caller named the label whose whole
	// content is the number, so an absent number is a mistake, not a default.
	if strategy == biddingTargetCPA && in.TargetCPA == 0 {
		return biddingPlan{}, fmt.Errorf("google-ads: the %q bidding strategy requires a target CPA; supply TargetCPA, or use %q to bid for conversions with no target", biddingTargetCPA, biddingMaximizeConversions)
	}
	if strategy == biddingTargetROAS && in.TargetROAS == 0 {
		return biddingPlan{}, fmt.Errorf("google-ads: the %q bidding strategy requires a target ROAS; supply TargetROAS, or use %q to bid for value with no target", biddingTargetROAS, biddingMaximizeConversionValue)
	}

	impressionShare, err := validateImpressionShare(strategy, in)
	if err != nil {
		return biddingPlan{}, err
	}
	// A CPM bid under any other strategy is REFUSED rather than carried, for the reason the CPC
	// arm below gives: Google stores it on the ad group and never bids it (C27 part 2).
	if strategy != biddingManualCPM && (in.CPMBid != 0 || displayAdGroupsCarryCPMBid(in.DisplayAdGroups)) {
		return biddingPlan{}, fmt.Errorf("google-ads: a CPM bid is used only by the %q bidding strategy, not %q; omit cpmBid and every displayAdGroups cpmBid, or use %q", biddingManualCPM, strategy, biddingManualCPM)
	}
	targetCPAMicros, err := validateTargetCPA(in.TargetCPA)
	if err != nil {
		return biddingPlan{}, err
	}
	targetROAS, err := validateTargetROAS(in.TargetROAS)
	if err != nil {
		return biddingPlan{}, err
	}

	// An ad-group CPC bid under an automated strategy is REFUSED, not carried.
	//
	// Google accepts it — cpc_bid_micros stays on the ad group and is simply never used
	// while the campaign bids automatically — which is exactly why it must be refused
	// here. A silent accept is worse than a loud one precisely because upstream is
	// forgiving: the operator who set a 2.50 ceiling and then switched the campaign to
	// Maximize Conversions gets no signal at all that their ceiling stopped applying, and
	// the readback reports a bid the campaign does not honour. The refusal costs nothing —
	// a caller who wants their bid honoured names manual-cpc, which is also Search's default (on
	// Display it is reachable only behind GOOGLE_ADS_DISPLAY_MANUAL_CPC_ENABLED, whose flag-off
	// refusal of any bid comes earlier in the preflight).
	// Viewable CPM (C27 part 2) is manual too, so its refusal says what it bids instead.
	if strategy == biddingManualCPM && (in.CPCBid != 0 || displayAdGroupsCarryCPCBid(in.DisplayAdGroups)) {
		return biddingPlan{}, fmt.Errorf("google-ads: a CPC bid is not used by the %q bidding strategy, which bids per thousand viewable impressions (cpmBid); omit cpcBid and every displayAdGroups cpcBid", biddingManualCPM)
	}
	if strategy != biddingManualCPC && (in.CPCBid != 0 || adGroupsCarryCPCBid(in.AdGroups) || displayAdGroupsCarryCPCBid(in.DisplayAdGroups)) {
		return biddingPlan{}, fmt.Errorf("google-ads: a CPC bid is ignored by the %q bidding strategy (Google keeps the ad-group bid but never bids it while the campaign bids automatically); omit the CPC bid, or use %q", strategy, biddingManualCPC)
	}
	// A KEYWORD's own bid (G8, #869) is refused for the same reason: Google stores a
	// criterion's cpc_bid_micros under any strategy and bids it only under manual CPC.
	if strategy != biddingManualCPC && (keywordsCarryCPCBid(in.Keywords) || adGroupKeywordsCarryCPCBid(in.AdGroups)) {
		return biddingPlan{}, fmt.Errorf("google-ads: a keyword CPC bid is ignored by the %q bidding strategy (Google keeps the keyword's bid but never bids it while the campaign bids automatically); omit each keyword's cpcBid, or use %q", strategy, biddingManualCPC)
	}

	// A device BID ADJUSTMENT under an automated strategy is refused for the same
	// reason, and keyed on the STRATEGY rather than the channel because that is where
	// the constraint actually lives.
	//
	// campaign_criteria.go refuses a non-zero device bid modifier on Performance Max, and
	// that arm is right for a different reason — Google refuses the operation on that
	// channel (OPERATION_NOT_PERMITTED_FOR_CAMPAIGN_TYPE) and takes only the 0 exclusion
	// (#500). But reading it as "automated bidding is a Performance Max property" is how
	// this got missed: Video and Display BOTH default to
	// maximizeConversions, and a Search campaign can be switched to one. On every one of
	// those, Google stores the adjustment and never bids it, so the operator who asked
	// for "-30% on tablet" reads "campaign created" and gets no adjustment and no signal.
	// That is the forgiving-upstream trap the CPC arm above names, one field over.
	//
	// A modifier of exactly 0 is NOT refused, and the distinction is the whole reason
	// this cannot be a flat "no device modifiers" check: 0 is the -100% opt-out, and a
	// device EXCLUSION is honoured under automated bidding exactly as it is under manual.
	// Refusing it would stop a create Google would have honoured, which is the one
	// failure these guards are not allowed to have. The escape is in the message: zero
	// the modifier to exclude the device, or name manual-cpc to bid by device.
	if strategy != biddingManualCPC {
		for i, d := range in.DeviceBidModifiers {
			// Viewable CPM is manual bidding, and Google may honour a device adjustment under it;
			// it stays refused only because no probe has shown that (C27 part 2, #1104).
			if d.BidModifier != 0 && strategy == biddingManualCPM {
				return biddingPlan{}, fmt.Errorf("google-ads: device bid modifier %d adjusts the bid by %v, which this client does not yet send with the %q bidding strategy (not probed, #1104); set it to 0 to exclude the device instead", i, d.BidModifier, biddingManualCPM)
			}
			if d.BidModifier != 0 {
				return biddingPlan{}, fmt.Errorf("google-ads: device bid modifier %d adjusts the bid by %v, which the %q bidding strategy ignores (Google stores the adjustment and never bids it while the campaign bids automatically); set it to 0 to exclude the device instead, or use %q to bid by device", i, d.BidModifier, strategy, biddingManualCPC)
			}
		}
	}

	conversionActions, err := validateConversionActions(customerID, in.ConversionActions)
	if err != nil {
		return biddingPlan{}, err
	}

	return biddingPlan{
		strategy:            strategy,
		targetCPAMicros:     targetCPAMicros,
		targetROAS:          targetROAS,
		conversionActions:   conversionActions,
		standaloneTargetCPA: kind == campaignKindDemandGen || kind == campaignKindDisplay,
		// Reached with a target only while the Demand Gen flag is on; see the refusal above.
		standaloneTargetROAS: kind == campaignKindDemandGen,
		impressionShare:      impressionShare,
	}, nil
}

// validateImpressionShare resolves the target impression share fields (C27, #1093). Each is
// REFUSED under any other strategy rather than dropped, and REQUIRED under
// biddingTargetImpressionShare, which validateBiddingPlan admits only on Search with the flag on.
func validateImpressionShare(strategy string, in CampaignInput) (*targetImpressionShare, error) {
	set := in.ImpressionShareLocation != "" || in.ImpressionSharePercent != 0 || in.MaxCPCBidLimit != 0
	if strategy != biddingTargetImpressionShare {
		if set {
			hint := "omit them, or choose that strategy"
			if !in.TargetImpressionShare {
				hint = "omit them (that strategy is off on this deployment: GOOGLE_ADS_TARGET_IMPRESSION_SHARE_ENABLED)"
			}
			return nil, fmt.Errorf("google-ads: impressionShareLocation, impressionSharePercent and maxCpcBidLimit are used only by the %q bidding strategy, not %q; %s", biddingTargetImpressionShare, strategy, hint)
		}
		return nil, nil
	}
	location, ok := impressionShareLocations[strings.ToLower(strings.TrimSpace(in.ImpressionShareLocation))]
	if !ok {
		return nil, fmt.Errorf("google-ads: the %q bidding strategy requires impressionShareLocation, one of anywhere-on-page, top-of-page, absolute-top-of-page; got %q", biddingTargetImpressionShare, capForError(in.ImpressionShareLocation))
	}
	p := in.ImpressionSharePercent
	if math.IsNaN(p) || math.IsInf(p, 0) || p < 1 || p > 100 {
		return nil, fmt.Errorf("google-ads: the %q bidding strategy requires impressionSharePercent between 1 and 100, got %v", biddingTargetImpressionShare, p)
	}
	if in.MaxCPCBidLimit == 0 {
		return nil, fmt.Errorf("google-ads: the %q bidding strategy requires maxCpcBidLimit, the most it may bid per click in the account currency (Google would otherwise bid with no cap)", biddingTargetImpressionShare)
	}
	ceiling, err := validateCPCBid(in.MaxCPCBidLimit)
	if err != nil {
		return nil, fmt.Errorf("google-ads: maxCpcBidLimit: %w", err)
	}
	// A percent of the auctions as micros of a fraction: 65 is 650,000. Rounded, as every
	// micros conversion here is.
	return &targetImpressionShare{
		Location:               location,
		LocationFractionMicros: int64(math.Round(p * 10_000)),
		CPCBidCeilingMicros:    ceiling,
	}, nil
}

// adGroupsCarryCPCBid reports whether any per-group override names a bid. The campaign-level
// CPCBid is not the only way in: validateAdGroupPlans lets each group set its own, and a
// strategy check that looked only at the campaign field would accept exactly the
// multi-ad-group create whose per-group bids are the ones being silently ignored.
func adGroupsCarryCPCBid(groups []AdGroupSpec) bool {
	for _, g := range groups {
		if g.CPCBid != 0 {
			return true
		}
	}
	return false
}

// displayAdGroupsCarryCPMBid reports whether any Display ad group sets its own CPM bid (C27
// part 2).
func displayAdGroupsCarryCPMBid(groups []DisplayAdGroup) bool {
	for _, g := range groups {
		if g.CPMBid != 0 {
			return true
		}
	}
	return false
}

// validateCPMBid converts a viewable CPM bid, per thousand viewable impressions in the account
// currency, to micros (C27 part 2). 0 is UNSET. The CPC bid's bounds apply: both are a bid in
// the account currency, and Google publishes no tighter range for either.
func validateCPMBid(bid float64) (int64, error) {
	micros, err := validateCPCBid(bid)
	if err != nil {
		return 0, fmt.Errorf("google-ads: cpm bid: %w", err)
	}
	return micros, nil
}

// displayAdGroupsCarryCPCBid is adGroupsCarryCPCBid for the Display ad group list (C9).
func displayAdGroupsCarryCPCBid(groups []DisplayAdGroup) bool {
	for _, g := range groups {
		if g.CPCBid != 0 {
			return true
		}
	}
	return false
}

// adGroupKeywordsCarryCPCBid is adGroupsCarryCPCBid for the keyword bids inside each group.
func adGroupKeywordsCarryCPCBid(groups []AdGroupSpec) bool {
	for _, g := range groups {
		if keywordsCarryCPCBid(g.Keywords) {
			return true
		}
	}
	return false
}

// validateTargetCPA converts a target cost per acquisition to micros under the same
// conventions validateCPCBid uses: 0 is UNSET and returns (0, nil) with no default invented,
// NaN/Inf are rejected before any ordered comparison (every comparison against NaN is false,
// so a NaN would slip past both bounds and round to garbage), and the conversion ROUNDS
// rather than truncating so 0.07 does not become one micro less than the caller asked for.
//
// Not routed through ValidateBudgetMicros for the reason validateCPCBid is not: that helper
// treats 0 as an error, and 0 is this field's "the caller named no target".
func validateTargetCPA(cpa float64) (int64, error) {
	if cpa == 0 {
		return 0, nil
	}
	if math.IsNaN(cpa) || math.IsInf(cpa, 0) {
		return 0, fmt.Errorf("google-ads: target CPA must be a finite number, got %v", cpa)
	}
	if cpa < minTargetCPA {
		return 0, fmt.Errorf("google-ads: target CPA must be at least %.2f in the account currency, got %.4f", minTargetCPA, cpa)
	}
	if cpa > maxTargetCPA {
		return 0, fmt.Errorf("google-ads: target CPA %.2f exceeds the maximum %.0f in the account currency", cpa, maxTargetCPA)
	}
	return int64(math.Round(cpa * microsPerUnit)), nil
}

// validateTargetROAS bounds a target return on ad spend against Google's own documented
// range. Unlike every other numeric field here it is NOT converted to micros — target_roas is
// a proto double and Google takes the ratio as written — so the only work is rejecting the
// values Google itself would reject, plus the non-finite ones that would slip past both
// bounds.
func validateTargetROAS(roas float64) (float64, error) {
	if roas == 0 {
		return 0, nil
	}
	if math.IsNaN(roas) || math.IsInf(roas, 0) {
		return 0, fmt.Errorf("google-ads: target ROAS must be a finite number, got %v", roas)
	}
	if roas < minTargetROAS {
		return 0, fmt.Errorf("google-ads: target ROAS must be at least %g, got %g", minTargetROAS, roas)
	}
	if roas > maxTargetROAS {
		return 0, fmt.Errorf("google-ads: target ROAS %g exceeds the maximum %g — note this is a RATIO and not a percentage (4.0 means 400%%)", roas, maxTargetROAS)
	}
	return roas, nil
}

// validateConversionActions normalizes and checks the conversion actions a campaign should
// optimize toward.
//
// Two spellings are accepted — a bare numeric id and a full
// `customers/<cid>/conversionActions/<id>` resource name — because the id is what a human
// reads off the Google Ads UI while the resource name is what a GAQL read returns, and
// refusing either would push string assembly onto every caller. A resource name naming a
// DIFFERENT customer is refused rather than rewritten: a conversion action belongs to the
// account that owns it, and silently re-pointing one at this account would attach a
// conversion that does not exist and fail after the budget mutate.
//
// Admitted on every channel (#436). The actions become a campaign-level conversion goal after
// the campaign exists (conversion_goal.go), which Search, Display, Video, Demand Gen and
// Performance Max all take. The earlier create-time field, campaign.selective_optimization,
// is documented by Google as App-campaign only, which is why it was dropped.
//
// The cap counts DISTINCT actions, after the two spellings are de-duplicated, and is checked
// inside the walk (as validateSharedNegativeKeywordLists checks its own): the walk stops at
// the first distinct action past the cap, and out and seen are sized from the cap.
func validateConversionActions(customerID string, actions []string) ([]string, error) {
	if len(actions) == 0 {
		return nil, nil
	}
	n := min(len(actions), maxConversionActions+1)
	out := make([]string, 0, n)
	seen := make(map[string]struct{}, n)
	for i, raw := range actions {
		action := strings.TrimSpace(raw)
		if action == "" {
			return nil, fmt.Errorf("google-ads: conversion action %d is empty", i+1)
		}
		var resource string
		m := conversionActionResourceRE.FindStringSubmatch(action)
		switch {
		case conversionActionIDRE.MatchString(action):
			if canonicalCampaignID(action) == "" {
				return nil, nonCanonicalConversionAction(action)
			}
			resource = "customers/" + customerID + "/conversionActions/" + action
		case m != nil:
			if canonicalCampaignID(m[2]) == "" {
				return nil, nonCanonicalConversionAction(action)
			}
			owner := m[1]
			if owner != customerID {
				return nil, fmt.Errorf("google-ads: conversion action %q belongs to customer %q, not the campaign's account %q; a conversion action cannot be shared across accounts", capForError(action), owner, customerID)
			}
			resource = action
		default:
			return nil, fmt.Errorf("google-ads: conversion action %q is neither a numeric id nor a customers/<id>/conversionActions/<id> resource name", capForError(action))
		}
		// Deduplicated rather than refused: naming the same conversion twice is a
		// harmless paste, and it would otherwise change the goal's name (conversion_goal.go)
		// without changing the set it stands for.
		if _, dup := seen[resource]; dup {
			continue
		}
		if len(out) == maxConversionActions {
			return nil, fmt.Errorf("google-ads: more than %d distinct conversion actions; the "+
				"maximum is %d", maxConversionActions, maxConversionActions)
		}
		seen[resource] = struct{}{}
		out = append(out, resource)
	}
	return out, nil
}
