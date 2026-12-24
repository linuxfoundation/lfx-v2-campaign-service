// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

// Multiple ad groups, multiple responsive search ads (LFXV2-2665).
//
// Until this file, a Search campaign created here had exactly ONE ad group with
// exactly ONE ad, and every keyword the brief produced went into that one group.
// That is the structure Google scores worst: Ad Rank is computed per keyword
// against the ad that would serve for it, so a single group holding "kubernetes
// training" and "cloud native conference" serves one piece of copy to both and
// is judged mediocre for each. The fix is not better copy — it is more groups,
// one per theme, each with copy written for its own query cluster.
//
// The second half is more than one ad per group. Google rotates the responsive
// search ads in a group and learns which combination converts; a group with one
// ad gives it nothing to learn from, and the Google Ads UI flags it as
// "below average ad strength" for exactly that reason.
//
// Both are OPT-IN and additive: a caller that sets no AdGroups gets precisely
// the single-group, single-ad campaign this client built before, from the same
// campaign-level Headlines/Descriptions/Keywords/CPCBid fields. Nothing about
// the existing shape moves.
//
// SEARCH ONLY. Demand Gen builds its own ad group and deliberately creates no
// ad at all (see demandgen.go), so an AdGroups list on that path is refused at
// preflight rather than silently dropped.

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/textfold"
)

const (
	// maxAdGroupsPerCampaign is a SERVICE guard, not Google's limit — Google
	// allows thousands per campaign. A brief that asks for more than this many
	// themes has almost certainly been generated wrong, and each group costs a
	// mutate against a live account. Lift it when a real campaign needs more.
	maxAdGroupsPerCampaign = 20
	// maxAdsPerAdGroup is GOOGLE's limit: three enabled responsive search ads
	// per ad group. A fourth is rejected at the mutate, which on this cascade
	// happens after the campaign is already paid for, so it is refused here.
	maxAdsPerAdGroup = 3
)

// AdSpec is one responsive search ad: its own headlines and descriptions.
//
// Both are optional in the same way the campaign-level Headlines/Descriptions
// are — composeAdCopy pads missing slots with deterministic placeholders up to
// Google's minimum — so an AdSpec may be zero-valued, which produces the same
// generated copy the single-ad path produces today.
//
// Path1/Path2 are the ad's display paths (#473), the segments Google renders after the final
// URL's domain. Unlike the copy, an ad that sets NEITHER inherits the campaign-level
// CampaignInput.Path1/Path2 pair, because a display path usually names the event rather than
// the theme; an ad that sets either one uses its own pair. See validateSearchAdPaths.
//
// HeadlinePins/DescriptionPins pin this ad's own lines (G11, #869), by the rules of
// CampaignInput.HeadlinePins; an ad's pins never inherit the campaign-level ones, because they
// name lines of the copy this ad sends.
type AdSpec struct {
	Headlines       []string
	Descriptions    []string
	Path1           string
	Path2           string
	HeadlinePins    []TextPin
	DescriptionPins []TextPin
}

// AdGroupSpec is one ad group: a theme, the keywords that express it, and the
// ads written for it.
//
// Every field except Name and NegativeKeywords falls back to the campaign-level equivalent
// when it is empty, so a caller that only wants to split keywords across themes writes just
// Name and Keywords and inherits the rest. That fallback is per field and not
// all-or-nothing: a group may override only its bid.
type AdGroupSpec struct {
	// Name is the theme label. On a convention-named campaign (#697) it is the whole ad group
	// name (#766); otherwise it is appended to the campaign's composed ad group name:
	// "LFX | Ad Group | <project> | <event> | <suffix> | <Name>" (namedAdGroupName).
	// Required and must be distinct within the campaign — Google rejects a
	// duplicate ad group name, and discovering that mid-cascade strands the
	// groups already created.
	Name string
	// CPCBid overrides the campaign-level CPCBid for this group, in whole units
	// of the ad ACCOUNT's currency. 0 means "inherit", which is what a caller
	// that does not care about per-theme bidding wants; it does NOT mean "no
	// bid" — a campaign-level 0 is what means that, and it is inherited as such.
	CPCBid float64
	// Keywords and AudienceSegments replace the campaign-level lists for this
	// group when non-empty. Splitting keywords per theme is the whole point of
	// having more than one group; audiences more often stay shared, so leaving
	// this nil and inheriting is the common case.
	Keywords         []Keyword
	AudienceSegments []string
	// Ads are the responsive search ads for this group, up to maxAdsPerAdGroup.
	// Empty means one ad built from the campaign-level copy, which is what the
	// single-group path does.
	Ads []AdSpec
	// NegativeKeywords are this group's own keyword EXCLUSIONS (#473), attached as negative
	// ad-group criteria beside the campaign-level CampaignInput.NegativeKeywords. Unlike the
	// fields above there is no campaign-level fallback: the campaign list is already in force
	// for every group, so inheriting it would send each exclusion twice. Validated by the
	// campaign list's rules (validateKeywordList) and cap.
	NegativeKeywords []Keyword
}

// adPlan is one validated ad: the copy composeAdCopy produced, padded to
// Google's minimums and ready to send. copyNotes says what composeAdCopy changed
// (a dropped duplicate, an added default line), reported in the result's steps (#441).
//
// headlinePins/descriptionPins are each line's pinned field, parallel to headlines/descriptions
// ("" = unpinned), nil when the ad has no pins (G11; see applyAdPins).
type adPlan struct {
	headlines       []string
	descriptions    []string
	copyNotes       []string
	path1           string
	path2           string
	headlinePins    []string
	descriptionPins []string
}

// adGroupPlan is one validated ad group and everything that hangs off it. Every
// value here is already checked and derived — by the time the cascade reads one,
// the campaign exists and there is nothing left to reject.
//
// negativeKeywords are the group's own exclusions, and demographics the income and parental
// exclusions preflightCampaignKind copies onto every group; both ride in the group's one
// adGroupCriteria:mutate with its keywords and audiences.
type adGroupPlan struct {
	name             string
	cpcBidMicros     int64
	keywords         []Keyword
	audienceSegments []string
	ads              []adPlan
	negativeKeywords []Keyword
	demographics     adGroupDemographicPlan
	// observed is the Search observation-mode plan (#497), copied onto every group like
	// demographics: its dimensions go in the ad group's targetingSetting, its criteria in
	// the group's criteria mutate.
	observed adGroupObservationPlan
	// adsEnabled creates the group's ads ENABLED inside the PAUSED group (#1116): set only by the
	// add to a live campaign, where the group's own resume is what brings it live. The campaign
	// create leaves it false, so its ads are PAUSED and its activation enables groups and ads.
	adsEnabled bool
}

// adStatus is the status the group's ads are created with.
func (p adGroupPlan) adStatus() string {
	if p.adsEnabled {
		return StatusEnabled
	}
	return StatusPaused
}

// criteria is everything this group's adGroupCriteria:mutate carries.
func (p adGroupPlan) criteria() adGroupCriteriaSet {
	return adGroupCriteriaSet{
		keywords:         p.keywords,
		audienceSegments: p.audienceSegments,
		negativeKeywords: p.negativeKeywords,
		demographics:     p.demographics,
		observed:         p.observed,
	}
}

// everyAdGroupBringsAds reports whether the caller asked for ad groups and every one of them
// supplies its own Ads, so no group inherits the campaign-level ad copy.
func everyAdGroupBringsAds(groups []AdGroupSpec) bool {
	if len(groups) == 0 {
		return false
	}
	for _, g := range groups {
		if len(g.Ads) == 0 {
			return false
		}
	}
	return true
}

// adGroupNameKey is the duplicate key for a named ad group's composed name, shared by the
// Search, Demand Gen and Display lists. It is textfold.Key — simple case folding, so two
// names collide exactly when strings.EqualFold says they are equal — not strings.ToLower,
// which keeps "ſ"/"s" and "ς"/"σ" apart. Google's own folding is not probed: this errs
// toward refusing a pair Google might accept over sending one it refuses after the earlier
// groups exist.
func adGroupNameKey(name string) string { return textfold.Key(name) }

// The caller fields each channel's ad group base name is composed from, for
// namedAdGroupNameTooLong's advice. Search's base is ComposeName("Ad Group", in), which
// carries Project and EventName (its stage, tactic and suffix are service-derived); the
// Demand Gen and Display bases (demandGenAdGroupName, displayAdGroupName) carry
// EventName alone.
const (
	adGroupBaseFieldsSearch    = "Project, EventName"
	adGroupBaseFieldsEventName = "EventName"
)

// namedAdGroupName is a named ad group's name, shared by the Search, Demand Gen and Display
// lists. A convention-named campaign's group (#697) is its theme label alone, such as `Event` or
// `Topics` (#766): Google needs ad group names unique only within their campaign, the labels are
// already distinct, nothing here looks an ad group up by name, and a group is only ever created
// inside the campaign the same request just created (an existing campaign is adopted or refused
// whole), so the long `<base> | <label>` form only made the paid-media reviewer's Google Ads
// screens harder to read. Without a convention name the legacy `<base> | <label>` stays.
func namedAdGroupName(in CampaignInput, base, label string) string {
	if HasNameBase(in.NameBase) {
		return label
	}
	return base + " | " + label
}

// namedAdGroupBaseFields is the baseFields namedAdGroupNameTooLong names for a group of in: none for
// a convention-named campaign, whose group name is the label alone (#766), else legacy.
func namedAdGroupBaseFields(in CampaignInput, legacy string) string {
	if HasNameBase(in.NameBase) {
		return ""
	}
	return legacy
}

// namedAdGroupNameTooLong refuses a named ad group's name (namedAdGroupName) over Google's
// limit, naming the group by its 1-based position. Its own message, not
// validateEntityName's: that one calls the suffix fixed, but here the suffix is the
// caller's own label and the likeliest thing to cut. baseFields names the caller fields
// the channel's base is built from (adGroupBaseFieldsSearch or
// adGroupBaseFieldsEventName), so the advice names only fields that shorten it; empty when the
// name is the label alone, and the advice names the label only. Shared by
// the Search, Demand Gen and Display lists.
func namedAdGroupNameTooLong(position int, name, baseFields string) error {
	if n := utf8.RuneCountInString(name); n > maxAdGroupNameRunes {
		advice := "shorten " + baseFields + " or this group's name"
		if baseFields == "" {
			advice = "shorten this group's name"
		}
		return fmt.Errorf("ad group %d name %q is %d characters, over Google's limit of %d; %s",
			position, name, n, maxAdGroupNameRunes, advice)
	}
	return nil
}

// adGroupShapeHint names the ad-group shape a channel takes, for the refusal of another
// channel's ad-group list on it, so the refusal points at that channel's own field rather
// than at one fixed sibling. Shared by the Demand Gen and Display list refusals.
func adGroupShapeHint(kind string) string {
	switch kind {
	case campaignKindSearch:
		return "a Search campaign takes its own ad-group list, AdGroups"
	case campaignKindDemandGen:
		return "a Demand Gen campaign takes its own ad-group list, DemandGenAdGroups"
	case campaignKindDisplay:
		return "a Display campaign takes its own ad-group list, DisplayAdGroups"
	case campaignKindVideo:
		return "a Video campaign creates one ad group, from VideoCreative"
	case campaignKindPerformanceMax:
		return "a Performance Max campaign has no ad groups; its asset group comes from " +
			"PerformanceMaxCreative"
	default:
		return "no other channel takes it"
	}
}

// validateAdGroupPlans turns the caller's AdGroups into the list the cascade
// creates, or returns the single default group when none were asked for.
//
// base is the group precomputeAdGroupAdInputs already derived from the
// campaign-level fields. It is both the no-AdGroups answer and the source of
// every per-group fallback, which is what keeps "inherit" meaning exactly what
// the single-group path would have done rather than a second set of defaults.
//
// Like every other preflight validator here, this one mutates nothing and sends
// nothing: it runs BEFORE the budget mutate so a duplicate group name or a
// fourth ad in a group cannot strand a paid campaign.
func validateAdGroupPlans(kind string, in CampaignInput, base adGroupPlan) ([]adGroupPlan, error) {
	if len(in.AdGroups) == 0 {
		return []adGroupPlan{base}, nil
	}
	// Demand Gen has its own list (#460), whose groups carry a creative and an Audience
	// rather than keywords and responsive search ads, so the refusal names it.
	if kind == campaignKindDemandGen {
		return nil, fmt.Errorf("google-ads campaign creation aborted before any request (%d ad groups requested, but AdGroups is the SEARCH ad-group list; a Demand Gen campaign takes DemandGenAdGroups, each with its own creative and Audience)", len(in.AdGroups))
	}
	// Display has its own list (#475), whose groups carry a responsive display ad and
	// audiences rather than keywords and responsive search ads, so the refusal names it.
	if kind == campaignKindDisplay {
		return nil, fmt.Errorf("google-ads campaign creation aborted before any request (%d ad groups requested, but AdGroups is the SEARCH ad-group list; a Display campaign takes DisplayAdGroups, each with its own creative and audiences)", len(in.AdGroups))
	}
	if kind != campaignKindSearch {
		return nil, fmt.Errorf("google-ads campaign creation aborted before any request (%d ad groups requested, but multiple ad groups are a SEARCH capability; the %s channel creates its own single ad group and no ad)", len(in.AdGroups), kind)
	}
	if len(in.AdGroups) > maxAdGroupsPerCampaign {
		return nil, fmt.Errorf("google-ads campaign creation aborted before any request (%d ad groups requested, limit %d)", len(in.AdGroups), maxAdGroupsPerCampaign)
	}

	plans := make([]adGroupPlan, 0, len(in.AdGroups))
	seen := make(map[string]struct{}, len(in.AdGroups))
	for i, spec := range in.AdGroups {
		label := sanitizeNamePart(spec.Name)
		if label == "" {
			return nil, fmt.Errorf("google-ads campaign creation aborted before any request (ad group %d has no name; each ad group needs a distinct theme label)", i+1)
		}
		name := namedAdGroupName(in, base.name, label)
		if err := namedAdGroupNameTooLong(i+1, name, namedAdGroupBaseFields(in, adGroupBaseFieldsSearch)); err != nil {
			return nil, fmt.Errorf(
				"google-ads campaign creation aborted before any request (%w)", err)
		}
		// Case-insensitive, because Google's own duplicate check is: two groups
		// differing only in case collide at the mutate, by which point the
		// earlier groups in this list already exist.
		key := adGroupNameKey(name)
		if _, dup := seen[key]; dup {
			return nil, fmt.Errorf("google-ads campaign creation aborted before any request (ad group name %q is used more than once; Google rejects duplicate ad group names)", name)
		}
		seen[key] = struct{}{}

		plan := adGroupPlan{
			name:             name,
			cpcBidMicros:     base.cpcBidMicros,
			keywords:         base.keywords,
			audienceSegments: base.audienceSegments,
			ads:              base.ads,
		}
		if spec.CPCBid != 0 {
			micros, err := validateCPCBid(spec.CPCBid)
			if err != nil {
				return nil, fmt.Errorf("ad group %q: %w", name, err)
			}
			plan.cpcBidMicros = micros
		}
		if len(spec.Keywords) > 0 {
			keywords, err := validateKeywords(spec.Keywords)
			if err != nil {
				return nil, fmt.Errorf("google-ads campaign creation aborted before any request (ad group %q has invalid keyword input): %w", name, err)
			}
			plan.keywords = keywords
		}
		if len(spec.AudienceSegments) > 0 {
			segments, err := validateSearchAudienceSegments(spec.AudienceSegments, in.SearchSegments)
			if err != nil {
				return nil, fmt.Errorf("google-ads campaign creation aborted before any request (ad group %q has invalid audience segment input): %w", name, err)
			}
			plan.audienceSegments = segments
		}
		if len(spec.Ads) > 0 {
			var inherit adPlan
			if len(base.ads) > 0 {
				inherit = base.ads[0]
			}
			ads, err := validateAdSpecs(name, spec.Ads, in, inherit)
			if err != nil {
				return nil, err
			}
			plan.ads = ads
		}
		if len(spec.NegativeKeywords) > 0 {
			negatives, err := validateKeywordList("ad group negative keyword", spec.NegativeKeywords, maxNegativeKeywords, false)
			if err != nil {
				return nil, fmt.Errorf("google-ads campaign creation aborted before any request (ad group %q has invalid negative keyword input): %w", name, err)
			}
			plan.negativeKeywords = negatives
		}
		plans = append(plans, plan)
	}
	return plans, nil
}

// validateAdSpecs composes and validates one group's ads. inherit is the campaign-level ad,
// whose display paths an ad that sets neither path takes.
//
// Duplicate copy across two ads in a group is NOT refused. Google accepts it,
// and a guard here that upstream would not apply is the expensive kind of wrong:
// it turns a campaign Google would have created into a failure. It is wasteful,
// not invalid.
func validateAdSpecs(adGroupName string, specs []AdSpec, in CampaignInput, inherit adPlan) ([]adPlan, error) {
	if len(specs) > maxAdsPerAdGroup {
		return nil, fmt.Errorf("google-ads campaign creation aborted before any request (ad group %q has %d ads, limit %d responsive search ads per ad group)", adGroupName, len(specs), maxAdsPerAdGroup)
	}
	ads := make([]adPlan, 0, len(specs))
	for i, spec := range specs {
		ad, err := composeAdCopy(spec.Headlines, spec.Descriptions, in.EventName, in.Project)
		if err != nil {
			return nil, fmt.Errorf("google-ads campaign creation aborted before any request (ad group %q ad %d has invalid ad copy): %w", adGroupName, i+1, err)
		}
		if err := applyAdPins(&ad, spec.HeadlinePins, spec.DescriptionPins); err != nil {
			return nil, fmt.Errorf("google-ads campaign creation aborted before any request (ad group %q ad %d has invalid pins): %w", adGroupName, i+1, err)
		}
		if err := applyHeadlineCountdown(&ad, in.countdownHeadline); err != nil {
			return nil, fmt.Errorf("google-ads campaign creation aborted before any request (ad group %q ad %d): %w", adGroupName, i+1, err)
		}
		ad.path1, ad.path2 = inherit.path1, inherit.path2
		if strings.TrimSpace(spec.Path1) != "" || strings.TrimSpace(spec.Path2) != "" {
			ad.path1, ad.path2, err = validateSearchAdPaths(spec.Path1, spec.Path2)
			if err != nil {
				return nil, fmt.Errorf("google-ads campaign creation aborted before any request (ad group %q ad %d): %w", adGroupName, i+1, err)
			}
		}
		ads = append(ads, ad)
	}
	return ads, nil
}

// adGroupPlanStep renders the one-line summary the result's Steps carry for a
// multi-group campaign. It names the counts an operator would otherwise have to
// open the account to see.
func adGroupPlanStep(plans []adGroupPlan) string {
	ads, keywords := 0, 0
	for _, p := range plans {
		ads += len(p.ads)
		keywords += len(p.keywords)
	}
	return fmt.Sprintf("%d ad groups, %d ads, %d keywords", len(plans), ads, keywords)
}
