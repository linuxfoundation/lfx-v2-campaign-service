// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// ---------------------------------------------------------------------------
// Display resume: finish a stuck create by adding the ad to the existing ad group (#839).
//
// A Display create's last mutate is adGroupAds:mutate, the one Google's editorial policy is
// enforced on (#833). When it is refused, the budget, campaign, ad group(s), targeting and
// image assets all exist and the campaign has no ad. A later create of the same brief meets
// the campaign in refuseIfCampaignExists and is refused as campaign_name_taken, and
// adoptExisting binds it without the ad. Either way the ad had to be finished by hand.
//
// With CampaignInput.DisplayResume (GOOGLE_ADS_DISPLAY_RESUME_ENABLED) the create finishes it
// instead, but only when the account proves this is that state, by read-only GAQL:
//
//   - the campaign refuseIfCampaignExists found is this brief and slot's own (findOwnCampaign:
//     the name, and with clean names the identity label), and a fresh read says it has that
//     name, is PAUSED, is a DISPLAY campaign and still has the budget the check reported, at
//     this brief's daily amount on a non-shared DAILY budget (the resume writes no budget), with
//     this brief's flight dates, under the name this create composed;
//   - when the brief sets a frequency cap (G13), the campaign's frequency_caps are exactly the
//     one CAMPAIGN / IMPRESSION entry this input would send; a brief without a cap reads
//     nothing more;
//   - the campaign's positive location targeting type is this input's (presence, or presence
//     or interest);
//   - its live ad groups are exactly the ones the input names, matched by name one for one,
//     each DISPLAY_STANDARD, with this input's optimized-targeting choice and, where the group
//     has audiences, the targeting setting that makes them restrict delivery;
//   - every ad group with a creative has no ad, or exactly one responsive display ad with this
//     input's landing page and text (a DisplayAdGroups create that stopped at group k left
//     groups 1..k-1 with theirs), a group without a creative has none, and at least one ad is
//     missing;
//   - the campaign's and each ad group's live criteria are all ENABLED and match, by type,
//     sign and VALUE, what this input's targeting plan would create: the location, radius,
//     language, schedule and device (with their bid adjustments), demographic bracket, list,
//     audience, interest or placement each targets. A brief whose targeting changed between
//     the attempts does not match. Under manual CPC (C9) or viewable CPM (C27 part 2) each ad
//     group's bid of that kind must be this brief's. The bidding strategy and conversion goal are not compared:
//     the resume says so in a warning, and a brief that changed those since the first attempt
//     is finished with the first attempt's. The criteria steps all
//     run before the first ad and each is one atomic mutate, so a full match is what shows the
//     earlier attempt reached the ad pass; an ad on a campaign that stopped at, say, its
//     audience exclusions would make a campaign that can serve to the lists it was meant to
//     exclude.
//
// Anything else, a read that fails included, keeps today's refusal unchanged, with one step
// line saying why the resume was not attempted. Nothing is written before every check has
// passed, so the fallback is exactly the refusal that would have been returned without the
// flag.
//
// Then the images, already fetched again by this create's own fetch phase, become assets and
// the responsive display ad is added to each ad group that lacks one, as the create's ad pass
// does (createDisplayAd). From the first write on, the create's partial-result contract
// holds: the result carries the campaign id, so a failure keeps the claim
// (campaign_created_setup_incomplete), and an ambiguous asset or ad mutate is UNCONFIRMED.
//
// The GAQL shapes below are unprobed: no read here has been run against a live account, which
// is one reason the flag is off by default. A shape Google answers differently fails a check
// and falls back to the refusal; it cannot license a write.
// ---------------------------------------------------------------------------

// adTypeResponsiveDisplay is ad_group_ad.ad.type for the ad createDisplayAd makes.
const adTypeResponsiveDisplay = "RESPONSIVE_DISPLAY_AD"

// displayResumeGroup is one existing ad group a resume found for a planned group.
type displayResumeGroup struct {
	resource string
	id       string
	// adID is the responsive display ad already on the group, "" when the resume adds it.
	adID string
	// audienceIDs and excludedAudienceIDs are the group's audience criteria and negative user
	// lists, recorded as the create records them. Its demographic criteria are not recorded:
	// an exclusion and a targeting complement are the same type and sign, so which field each
	// belongs to cannot be told from the read.
	audienceIDs, excludedAudienceIDs []string
	// contentIDs are the group's placement, topic and keyword criteria (C25).
	contentIDs []string
}

func (g *displayResumeGroup) recordCriterion(cr resumeCriterion) {
	switch {
	case cr.Type == "USER_LIST" && cr.Negative:
		g.excludedAudienceIDs = append(g.excludedAudienceIDs, cr.CriterionID)
	case cr.Type == "USER_LIST", cr.Type == "CUSTOM_AUDIENCE", cr.Type == "CUSTOM_AFFINITY", cr.Type == "USER_INTEREST",
		cr.Type == "COMBINED_AUDIENCE":
		g.audienceIDs = append(g.audienceIDs, cr.CriterionID)
	case !cr.Negative && (cr.Type == "PLACEMENT" || cr.Type == "TOPIC" || cr.Type == "KEYWORD"):
		g.contentIDs = append(g.contentIDs, cr.CriterionID)
	}
}

// displayResumePlan is what the read-only checks established.
type displayResumePlan struct {
	campaignID string
	// groups line up with campaignPreflight.displayGroups.
	groups []displayResumeGroup
	// geoIDs are the campaign's location and proximity criteria, and positiveGeoIDs the ones
	// that bound where it serves (never nil), recorded as the create records them (#812).
	geoIDs         []string
	positiveGeoIDs []string
	// targetingIDs, placementIDs and excludedAudienceIDs are the campaign's other criteria, for
	// the result fields the create fills.
	targetingIDs, placementIDs, excludedAudienceIDs []string
	// campaignCriteria and adGroupCriteria are how many live criteria matched the plan.
	campaignCriteria, adGroupCriteria int
}

// recordCampaignCriterion files a campaign criterion's id under the result field the create
// would have put it in.
func (p *displayResumePlan) recordCampaignCriterion(cr resumeCriterion) {
	switch cr.Type {
	case "LOCATION", "PROXIMITY":
		p.geoIDs = append(p.geoIDs, cr.CriterionID)
		if !cr.Negative {
			p.positiveGeoIDs = append(p.positiveGeoIDs, cr.CriterionID)
		}
	case "PLACEMENT":
		p.placementIDs = append(p.placementIDs, cr.CriterionID)
	case "USER_LIST":
		p.excludedAudienceIDs = append(p.excludedAudienceIDs, cr.CriterionID)
	default:
		p.targetingIDs = append(p.targetingIDs, cr.CriterionID)
	}
}

// criterionKey is a criterion's type, sign and value: the unit the criteria checks compare.
// The value is what the criterion targets (resumeCriterion.key), and for an ad schedule or a
// device its bid adjustment too, so a brief whose targeting changed between the two attempts
// does not match the campaign the first one built.
type criterionKey struct {
	typ      string
	negative bool
	value    string
}

// criterionCounts counts criteria by key. Zero counts are never stored, so two counts compare
// equal exactly when they hold the same entries.
type criterionCounts map[criterionKey]int

// addValues counts one criterion of the type and sign per value.
func (m criterionCounts) addValues(typ string, negative bool, values []string) {
	for _, v := range values {
		m[criterionKey{typ: typ, negative: negative, value: v}]++
	}
}

func (m criterionCounts) equal(o criterionCounts) bool {
	if len(m) != len(o) {
		return false
	}
	for k, v := range m {
		if o[k] != v {
			return false
		}
	}
	return true
}

func (m criterionCounts) total() int {
	n := 0
	for _, v := range m {
		n += v
	}
	return n
}

// String renders the counts in a stable order, for a step line: `LOCATION 2, -PLACEMENT 1`.
func (m criterionCounts) String() string {
	if len(m) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(m))
	for k, v := range m {
		sign := ""
		if k.negative {
			sign = "-"
		}
		name := sign + k.typ
		if k.value != "" {
			name += " " + k.value
		}
		parts = append(parts, fmt.Sprintf("%s %d", name, v))
	}
	sort.Strings(parts)
	return strings.Join(parts, ", ")
}

// The value renderings criterionKey compares, one per criterion type the create sends that
// carries more than a resource name. Each is built from the same struct for the plan and for
// the read row, so the two render alike exactly when the fields agree.
func proximityValue(p proximityInfo) string {
	return fmt.Sprintf("%d,%d r%s %s", p.GeoPoint.LatitudeInMicroDegrees, p.GeoPoint.LongitudeInMicroDegrees,
		strconv.FormatFloat(p.Radius, 'g', -1, 64), p.RadiusUnits)
}

func scheduleValue(s adScheduleInfo, bid *float64) string {
	return fmt.Sprintf("%s %d:%s-%d:%s", s.DayOfWeek, s.StartHour, s.StartMinute, s.EndHour, s.EndMinute) + bidValue(bid)
}

func deviceValue(d deviceInfo, bid *float64) string { return d.Type + bidValue(bid) }

// bidValue renders a bid adjustment. None and 1.0 are the same thing to Google (no
// adjustment), so they render alike; 0 is the opt-out and renders as itself. Google stores
// bid_modifier as a protobuf float, so both sides are rendered at float32 precision: a
// requested 1.23456789 reads back as 1.2345679 and is the same adjustment.
func bidValue(bid *float64) string {
	if bid == nil || float32(*bid) == 1 {
		return ""
	}
	return " bid " + strconv.FormatFloat(float64(float32(*bid)), 'g', -1, 32)
}

func typeValues[T any](items []T, typ func(T) string) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = typ(it)
	}
	return out
}

func ageValue(a ageRangeInfo) string              { return a.Type }
func genderValue(g genderInfo) string             { return g.Type }
func incomeValue(r incomeRangeInfo) string        { return r.Type }
func parentalValue(p parentalStatusInfo) string   { return p.Type }
func languageValue(l languageInfo) string         { return l.LanguageConstant }
func contentLabelValue(c contentLabelInfo) string { return c.Type }

// keywordValue renders a keyword criterion as text and match type, so a Display keyword read
// back with another match type does not match the brief's BROAD one (C25).
func keywordValue(k keywordInfo) string { return k.MatchType + " " + k.Text }

// displayResumeCampaignCriteria is what the create's campaign-level criteria steps send for
// this plan: geo, the remaining campaign criteria, the placement exclusions and the
// campaign-level user-list exclusions, in the shapes createCampaignGeoTargeting,
// createCampaignTargetingCriteria, createCampaignPlacementExclusions and
// createCampaignAudienceExclusions build.
func displayResumeCampaignCriteria(pf *campaignPreflight) criterionCounts {
	m := criterionCounts{}
	m.addValues("LOCATION", false, geoResources(pf.geo.included))
	m.addValues("LOCATION", true, geoResources(pf.geo.excluded))
	m.addValues("PROXIMITY", false, typeValues(pf.geo.proximity, proximityValue))
	m.addValues("LANGUAGE", false, typeValues(pf.criteria.languages, languageValue))
	for i, s := range pf.criteria.schedules {
		var bid *float64
		if i < len(pf.criteria.scheduleMod) {
			bid = pf.criteria.scheduleMod[i]
		}
		m.addValues("AD_SCHEDULE", false, []string{scheduleValue(s, bid)})
	}
	for i, d := range pf.criteria.devices {
		var bid *float64
		if i < len(pf.criteria.deviceMod) {
			bid = &pf.criteria.deviceMod[i]
		}
		m.addValues("DEVICE", false, []string{deviceValue(d, bid)})
	}
	m.addValues("AGE_RANGE", true, typeValues(pf.criteria.ageRanges, ageValue))
	m.addValues("GENDER", true, typeValues(pf.criteria.genders, genderValue))
	m.addValues("CONTENT_LABEL", true, typeValues(pf.criteria.contentLabels, contentLabelValue))
	m.addValues("IP_BLOCK", true, typeValues(pf.criteria.ipExclusions, func(b ipBlockInfo) string { return b.IPAddress }))
	m.addValues("MOBILE_APP_CATEGORY", true, typeValues(pf.criteria.appCategories, func(a mobileAppCategoryInfo) string { return a.MobileAppCategoryConstant }))
	m.addValues("PLACEMENT", true, pf.displayTargeting.excludedPlacements)
	m.addValues("USER_LIST", true, pf.displayTargeting.excludedUserLists)
	return m
}

// geoResources are the geo target constant resource names createCampaignGeoTargeting sends.
func geoResources(ids []string) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = geoTargetResource(id)
	}
	return out
}

// displayResumeAdGroupCriteria is what the create sends on ad group g: the demographic
// exclusions and targeting (createAdGroupTargeting), the audience criteria
// (createDisplayAudienceCriteria) and the group's own user-list exclusions
// (createAdGroupAudienceExclusions).
func displayResumeAdGroupCriteria(pf *campaignPreflight, g displayGroupPlan) criterionCounts {
	m := criterionCounts{}
	ex, tg := pf.adGroupDemographics, pf.displayDemographics
	m.addValues("AGE_RANGE", true, typeValues(append(slices.Clone(ex.ageRanges), tg.negAgeRanges...), ageValue))
	m.addValues("GENDER", true, typeValues(append(slices.Clone(ex.genders), tg.negGenders...), genderValue))
	m.addValues("INCOME_RANGE", true, typeValues(append(slices.Clone(ex.incomeRanges), tg.negIncomeRanges...), incomeValue))
	m.addValues("PARENTAL_STATUS", true, typeValues(append(slices.Clone(ex.parentalStatuses), tg.negParentalStatuses...), parentalValue))
	m.addValues("AGE_RANGE", false, typeValues(tg.ageRanges, ageValue))
	m.addValues("GENDER", false, typeValues(tg.genders, genderValue))
	m.addValues("INCOME_RANGE", false, typeValues(tg.incomeRanges, incomeValue))
	m.addValues("PARENTAL_STATUS", false, typeValues(tg.parentalStatuses, parentalValue))
	m.addValues("USER_LIST", false, g.targeting.userLists)
	m.addValues("CUSTOM_AUDIENCE", false, g.targeting.customAudiences)
	m.addValues("CUSTOM_AFFINITY", false, g.targeting.customAffinities)
	m.addValues("USER_INTEREST", false, g.targeting.userInterests)
	m.addValues("COMBINED_AUDIENCE", false, g.targeting.combinedAudiences)
	m.addValues("USER_LIST", true, g.targeting.excludedUserLists)
	// The content criteria (C25, createDisplayContentCriteria); a keyword keys on its text and
	// match type, always BROAD.
	m.addValues("PLACEMENT", false, g.targeting.placements)
	m.addValues("TOPIC", false, g.targeting.topics)
	for _, text := range g.targeting.contentKeywords {
		m.addValues("KEYWORD", false, []string{keywordValue(keywordInfo{Text: text, MatchType: MatchTypeBroad})})
	}
	return m
}

// The rows the resume reads. Google Ads REST renders int64 ids as strings and omits a false
// bool, so `negative` absent decodes as positive.
type resumeAdGroupRow struct {
	Campaign struct {
		ID                   string               `json:"id"`
		GeoTargetTypeSetting geoTargetTypeSetting `json:"geoTargetTypeSetting"`
	} `json:"campaign"`
	AdGroup struct {
		ID                        string `json:"id"`
		ResourceName              string `json:"resourceName"`
		Name                      string `json:"name"`
		Type                      string `json:"type"`
		OptimizedTargetingEnabled bool   `json:"optimizedTargetingEnabled"`
		// CpcBidMicros is the group's manual CPC bid (C9), an int64 Google renders as a string;
		// empty when the group carries none.
		CpcBidMicros string `json:"cpcBidMicros"`
		// CpmBidMicros is the group's viewable CPM bid (C27 part 2), rendered the same way.
		CpmBidMicros     string `json:"cpmBidMicros"`
		TargetingSetting struct {
			TargetRestrictions []targetRestriction `json:"targetRestrictions"`
		} `json:"targetingSetting"`
	} `json:"adGroup"`
}

type resumeAdRow struct {
	Campaign struct {
		ID string `json:"id"`
	} `json:"campaign"`
	AdGroup struct {
		ID string `json:"id"`
	} `json:"adGroup"`
	AdGroupAd struct {
		Ad struct {
			ID                  string                  `json:"id"`
			Type                string                  `json:"type"`
			FinalUrls           []string                `json:"finalUrls"`
			FinalMobileUrls     []string                `json:"finalMobileUrls"`
			ResponsiveDisplayAd responsiveDisplayAdInfo `json:"responsiveDisplayAd"`
		} `json:"ad"`
	} `json:"adGroupAd"`
}

type resumeCriterion struct {
	CriterionID  string           `json:"criterionId"`
	Type         string           `json:"type"`
	Status       string           `json:"status"`
	Negative     bool             `json:"negative"`
	BidModifier  *float64         `json:"bidModifier"`
	Location     locationInfo     `json:"location"`
	Proximity    proximityInfo    `json:"proximity"`
	Language     languageInfo     `json:"language"`
	AdSchedule   adScheduleInfo   `json:"adSchedule"`
	Device       deviceInfo       `json:"device"`
	AgeRange     ageRangeInfo     `json:"ageRange"`
	Gender       genderInfo       `json:"gender"`
	ContentLabel contentLabelInfo `json:"contentLabel"`
	// IPBlock and MobileAppCategory are read for the C14 exclusions.
	IPBlock           ipBlockInfo           `json:"ipBlock"`
	MobileAppCategory mobileAppCategoryInfo `json:"mobileAppCategory"`
	IncomeRange       incomeRangeInfo       `json:"incomeRange"`
	ParentalStatus    parentalStatusInfo    `json:"parentalStatus"`
	Placement         placementInfo         `json:"placement"`
	UserList          userListInfo          `json:"userList"`
	CustomAudience    customAudienceInfo    `json:"customAudience"`
	CustomAffinity    customAffinityInfo    `json:"customAffinity"`
	UserInterest      userInterestInfo      `json:"userInterest"`
	// CombinedAudience is read for the #972 criteria.
	CombinedAudience combinedAudienceInfo `json:"combinedAudience"`
	// Topic and Keyword are read for the C25 content criteria (Placement above serves both
	// the campaign exclusions and the ad group's positive placements).
	Topic   topicInfo   `json:"topic"`
	Keyword keywordInfo `json:"keyword"`
}

// key is the criterion's comparison key, its value rendered as the expected-criteria builders
// render the plan's. A type the create never sends keys on type and sign alone, and so never
// matches.
func (cr resumeCriterion) key() criterionKey {
	k := criterionKey{typ: cr.Type, negative: cr.Negative}
	switch cr.Type {
	case "LOCATION":
		k.value = cr.Location.GeoTargetConstant
	case "PROXIMITY":
		k.value = proximityValue(cr.Proximity)
	case "LANGUAGE":
		k.value = languageValue(cr.Language)
	case "AD_SCHEDULE":
		k.value = scheduleValue(cr.AdSchedule, cr.BidModifier)
	case "DEVICE":
		k.value = deviceValue(cr.Device, cr.BidModifier)
	case "AGE_RANGE":
		k.value = ageValue(cr.AgeRange)
	case "GENDER":
		k.value = genderValue(cr.Gender)
	case "CONTENT_LABEL":
		k.value = contentLabelValue(cr.ContentLabel)
	case "IP_BLOCK":
		k.value = cr.IPBlock.IPAddress
	case "MOBILE_APP_CATEGORY":
		k.value = cr.MobileAppCategory.MobileAppCategoryConstant
	case "INCOME_RANGE":
		k.value = incomeValue(cr.IncomeRange)
	case "PARENTAL_STATUS":
		k.value = parentalValue(cr.ParentalStatus)
	case "PLACEMENT":
		k.value = cr.Placement.URL
	case "USER_LIST":
		k.value = cr.UserList.UserList
	case "CUSTOM_AUDIENCE":
		k.value = cr.CustomAudience.CustomAudience
	case "CUSTOM_AFFINITY":
		k.value = cr.CustomAffinity.CustomAffinity
	case "USER_INTEREST":
		k.value = cr.UserInterest.UserInterestCategory
	case "COMBINED_AUDIENCE":
		k.value = cr.CombinedAudience.CombinedAudience
	case "TOPIC":
		k.value = cr.Topic.TopicConstant
	case "KEYWORD":
		k.value = keywordValue(cr.Keyword)
	}
	return k
}

type resumeCriterionRow struct {
	Campaign struct {
		ID string `json:"id"`
	} `json:"campaign"`
	AdGroup struct {
		ID string `json:"id"`
	} `json:"adGroup"`
	CampaignCriterion resumeCriterion `json:"campaignCriterion"`
	AdGroupCriterion  resumeCriterion `json:"adGroupCriterion"`
}

// resumeSearch runs one GAQL read and decodes every row into T, with the decode-integrity
// guards every lookup in this package applies: a row that cannot survive decoding intact, or
// that declares a key twice, fails the read rather than being read as something it is not.
func resumeSearch[T any](ctx context.Context, c *Client, what, query string) ([]T, error) {
	raw, err := c.gaqlSearch(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("could not read the %s: %w", what, err)
	}
	out := make([]T, 0, len(raw))
	for i, r := range raw {
		if !utf8.Valid(r) || hasUnpairedSurrogateEscape(r) || hasDuplicateKeys(r) {
			return nil, fmt.Errorf("a row of the %s (row %d) cannot be decoded intact", what, i)
		}
		var v T
		if err := json.Unmarshal(r, &v); err != nil {
			return nil, fmt.Errorf("a row of the %s (row %d) could not be decoded: %w", what, i, err)
		}
		out = append(out, v)
	}
	return out, nil
}

// resumeDisplayCreate is the create's answer when refuseIfCampaignExists found the campaign
// and the caller asked for a resume. It returns the refusal unchanged, plus one step line
// saying why, unless every check in planDisplayResume passes; then it adds the missing ads.
//
// campaignName is the name this create composed, and geoTargetType the positive geo target
// type its campaign create sends (CampaignInput.positiveGeoTargetType). reserve is
// CampaignInput.ReserveCampaignID: once every check has passed, the found campaign's id is
// reserved on the dispatch's claim before the first write (#898), so a campaign another brief has
// adopted, or one other than the campaign a reclaimed row holds, is refused with nothing sent.
//
// only is CampaignInput.DisplayResumeOnly: on a reclaimed retry, the campaign found must be the
// one the row holds.
func (c *Client) resumeDisplayCreate(ctx context.Context, pf *campaignPreflight, campaignName, geoTargetType string, multi bool, groupImages [][]fetchedImage, reserve func(context.Context, string) error, only string, refused *CampaignResult, refusal error) (*CampaignResult, error) {
	var exists *campaignExistsBeforeCreateError
	if refused == nil || !errors.As(refusal, &exists) {
		// Not "this brief's campaign exists": a held name, a failed lookup. Nothing to resume.
		return refused, refusal
	}
	if only != "" && canonicalCampaignID(exists.campaignID) != canonicalCampaignID(only) {
		refused.Steps = append(refused.Steps, fmt.Sprintf("Resume not attempted: found campaign %s, and this retry holds campaign %s", exists.campaignID, only))
		return refused, refusal
	}
	plan, why := c.planDisplayResume(ctx, pf, campaignName, geoTargetType, exists)
	if why == "" {
		why = reserveDisplayResume(ctx, reserve, plan.campaignID)
	}
	if why != "" {
		refused.Steps = append(refused.Steps, "Resume not attempted: "+why)
		return refused, refusal
	}
	return c.runDisplayResume(ctx, pf, multi, groupImages, refused, refusal, plan)
}

// reserveDisplayResume binds campaignID to the dispatch's claim (#898) and returns "" when it is
// now this claim's, or why the resume may not write. It is the last step before the first write:
// every read has passed, so only a campaign this resume would write to is ever reserved.
func reserveDisplayResume(ctx context.Context, reserve func(context.Context, string) error, campaignID string) string {
	if reserve == nil {
		return fmt.Sprintf("no dispatch claim to reserve campaign %s on", campaignID)
	}
	err := reserve(ctx, campaignID)
	switch {
	case err == nil:
		return ""
	case errors.Is(err, domain.ErrPlatformCampaignAlreadyBound):
		return fmt.Sprintf("campaign %s is already bound to another campaign row (of this brief or another)", campaignID)
	case errors.Is(err, domain.ErrDispatchClaimNotReservable):
		return fmt.Sprintf("campaign %s is not the campaign this dispatch's claim holds, or the claim is gone", campaignID)
	default:
		// The cause is a database error: logged, not put in a step the job result carries.
		slog.WarnContext(ctx, "google-ads display resume: could not reserve the campaign on the dispatch claim", "campaign_id", campaignID, "error", err)
		return fmt.Sprintf("campaign %s could not be reserved on this dispatch's claim", campaignID)
	}
}

// planDisplayResume runs the read-only checks the section comment lists, in the order that
// stops soonest on the commonest mismatch. It returns the plan, or a reason the resume may not
// run. It never writes.
func (c *Client) planDisplayResume(ctx context.Context, pf *campaignPreflight, campaignName, geoTargetType string, exists *campaignExistsBeforeCreateError) (*displayResumePlan, string) {
	campaignID := exists.campaignID
	if canonicalCampaignID(campaignID) == "" {
		return nil, fmt.Sprintf("campaign id %q is not a campaign id", campaignID)
	}
	if exists.campaignName != campaignName {
		// The lookup found this brief's campaign under another name (one composed before clean
		// names, say). The ad's utm_term is this create's name, so it would not be the campaign's.
		return nil, fmt.Sprintf("campaign %s is named %q and this create composes %q", campaignID, exists.campaignName, campaignName)
	}

	// The campaign: name, status, channel and budget, read afresh just before any write.
	settings, err := c.GetCampaignSettings(ctx, campaignID)
	switch {
	case err != nil:
		return nil, fmt.Sprintf("could not re-read campaign %s: %v", campaignID, err)
	case settings == nil:
		return nil, fmt.Sprintf("campaign %s is no longer in the account", campaignID)
	case settings.Name == nil || *settings.Name != exists.campaignName:
		return nil, fmt.Sprintf("campaign %s is no longer named %q", campaignID, exists.campaignName)
	case settings.Status == nil || *settings.Status != StatusPaused:
		return nil, fmt.Sprintf("campaign %s is not PAUSED", campaignID)
	case settings.AdvertisingChannelType == nil || *settings.AdvertisingChannelType != advertisingChannelDisplay:
		return nil, fmt.Sprintf("campaign %s is not a DISPLAY campaign", campaignID)
	case settings.BudgetID == nil || canonicalBudgetID(*settings.BudgetID) != exists.budgetID:
		return nil, fmt.Sprintf("campaign %s is no longer on budget %s", campaignID, exists.budgetID)
	case settings.BudgetExplicitlyShared == nil || *settings.BudgetExplicitlyShared ||
		settings.BudgetPeriod == nil || *settings.BudgetPeriod != budgetPeriodDaily:
		// The create makes a non-shared DAILY budget; a shared one funds other campaigns too.
		// Absent is not read as "not shared", as in the budget-reuse path.
		return nil, fmt.Sprintf("budget %s is not a non-shared DAILY budget", exists.budgetID)
	case settings.BudgetAmountMicros == nil || *settings.BudgetAmountMicros != pf.amountMicros:
		// The resume writes no budget, so a brief whose budget changed since the first attempt
		// would finish a campaign spending the old amount.
		return nil, fmt.Sprintf("budget %s's daily amount is not this brief's", exists.budgetID)
	case pf.startDateTime != "" && (settings.StartDateTime == nil || *settings.StartDateTime != pf.startDateTime),
		pf.endDateTime != "" && (settings.EndDateTime == nil || *settings.EndDateTime != pf.endDateTime),
		pf.endDateTime == "" && settings.EndDateTime != nil:
		// The resume writes no dates, and the brief records the retry's: they must be the
		// campaign's. An omitted start is Google's own (the create day), so it is not compared.
		return nil, fmt.Sprintf("campaign %s's flight dates are not this brief's", campaignID)
	}

	// The frequency cap (G13), read only when this brief asks for one: the resume writes no
	// campaign field, so finishing a campaign created without the brief's cap would serve it
	// uncapped. A campaign that carries a cap this brief no longer asks for serves less, not
	// more, and is left to the settings read like the other campaign fields the brief omits.
	if pf.frequencyCaps != nil {
		if reason := c.displayResumeFrequencyCapDiffers(ctx, campaignID, pf.frequencyCaps); reason != "" {
			return nil, reason
		}
	}
	// Caller tracking (G34) is refused outright: the resume writes no campaign field, and a
	// campaign finished without the brief's template, suffix or custom parameters would serve
	// clicks the brief means to track.
	if pf.tracking.set() {
		return nil, fmt.Sprintf("campaign %s cannot be resumed with campaign tracking set; the resume does not write or compare it", campaignID)
	}

	plan := &displayResumePlan{campaignID: campaignID, groups: make([]displayResumeGroup, len(pf.displayGroups))}

	// The ad groups: exactly the ones the input names, one for one by name. The viewable CPM bid
	// (C27 part 2) is selected only when the brief carries one, so a resume without it sends the
	// same query as before (the field is not probed, #1104).
	cpmColumn := ""
	for _, g := range pf.displayGroups {
		if g.cpmBidMicros != 0 {
			cpmColumn = "ad_group.cpm_bid_micros, "
			break
		}
	}
	adGroups, err := resumeSearch[resumeAdGroupRow](ctx, c, "ad groups of campaign "+campaignID,
		"SELECT campaign.id, campaign.geo_target_type_setting.positive_geo_target_type, ad_group.id, ad_group.resource_name, "+
			"ad_group.name, ad_group.status, ad_group.type, ad_group.optimized_targeting_enabled, ad_group.cpc_bid_micros, "+cpmColumn+"ad_group.targeting_setting.target_restrictions "+
			"FROM ad_group WHERE campaign.id = "+campaignID+" AND ad_group.status != '"+StatusRemoved+"'")
	if err != nil {
		return nil, err.Error()
	}
	byName := make(map[string]resumeAdGroupRow, len(adGroups))
	seenIDs := make(map[string]struct{}, len(adGroups))
	for _, row := range adGroups {
		if row.Campaign.ID != campaignID {
			return nil, fmt.Sprintf("the ad group read for campaign %s returned a row of campaign %q", campaignID, row.Campaign.ID)
		}
		if err := c.validateResourceKind("adGroups", row.AdGroup.ResourceName, true); err != nil || resourceID(row.AdGroup.ResourceName) != row.AdGroup.ID {
			return nil, fmt.Sprintf("ad group %q of campaign %s has a malformed or other-account resource name", row.AdGroup.Name, campaignID)
		}
		if got := row.Campaign.GeoTargetTypeSetting.PositiveGeoTargetType; got != geoTargetType {
			// Presence-or-interest serves outside the locations a presence-only brief names.
			return nil, fmt.Sprintf("campaign %s's location targeting type is %q and this brief's is %q", campaignID, got, geoTargetType)
		}
		if _, dup := byName[row.AdGroup.Name]; dup {
			return nil, fmt.Sprintf("campaign %s has two ad groups named %q", campaignID, row.AdGroup.Name)
		}
		if _, dup := seenIDs[row.AdGroup.ID]; dup {
			// Two planned groups on one resource would put both creatives on it.
			return nil, fmt.Sprintf("the ad group read for campaign %s returned ad group %s twice", campaignID, row.AdGroup.ID)
		}
		seenIDs[row.AdGroup.ID] = struct{}{}
		byName[row.AdGroup.Name] = row
	}
	if len(adGroups) != len(pf.displayGroups) {
		return nil, fmt.Sprintf("campaign %s has %d ad group(s) and this brief names %d", campaignID, len(adGroups), len(pf.displayGroups))
	}
	groupIndex := make(map[string]int, len(pf.displayGroups))
	for k, g := range pf.displayGroups {
		row, ok := byName[g.name]
		if !ok {
			return nil, fmt.Sprintf("campaign %s has no ad group named %q", campaignID, g.name)
		}
		if row.AdGroup.Type != adGroupTypeDisplayStandard {
			return nil, fmt.Sprintf("ad group %q is not %s", g.name, adGroupTypeDisplayStandard)
		}
		if row.AdGroup.OptimizedTargetingEnabled != pf.displayOptimizedTargeting {
			// On, optimized targeting reaches people outside the named audiences.
			return nil, fmt.Sprintf("ad group %q has optimized targeting %s and this brief asks for it %s", g.name, onOff(row.AdGroup.OptimizedTargetingEnabled), onOff(pf.displayOptimizedTargeting))
		}
		if !restrictionsHold(row.AdGroup.TargetingSetting.TargetRestrictions, displayAdGroupTargetingSetting(g.targeting)) {
			// An AUDIENCE restriction left bid-only only observes the audiences, so the ad would
			// serve to everyone the rest of the targeting allows.
			return nil, fmt.Sprintf("ad group %q's targeting setting is not the one this brief's targeting needs", g.name)
		}
		if g.cpcBidMicros != 0 && row.AdGroup.CpcBidMicros != strconv.FormatInt(g.cpcBidMicros, 10) {
			// The resume writes no ad group, so a brief whose manual CPC bid changed since the
			// first attempt (or that moved to manual CPC from an automated strategy) would
			// finish a group bidding the old number, or none (C9).
			return nil, fmt.Sprintf("ad group %q's CPC bid is not this brief's", g.name)
		}
		if g.cpmBidMicros != 0 && row.AdGroup.CpmBidMicros != strconv.FormatInt(g.cpmBidMicros, 10) {
			// The same for a viewable CPM bid (C27 part 2).
			return nil, fmt.Sprintf("ad group %q's CPM bid is not this brief's", g.name)
		}
		plan.groups[k] = displayResumeGroup{resource: row.AdGroup.ResourceName, id: row.AdGroup.ID}
		groupIndex[row.AdGroup.ID] = k
	}

	// The ads: none, or one responsive display ad, on a group with a creative; none on a group
	// without; and at least one missing.
	// The colour and format fields (C13) are read only when a group's creative sets them, so a
	// brief without them sends the read it always has.
	optionFields := ""
	for _, g := range pf.displayGroups {
		if g.creative.options.colorsOrFormatSet() {
			optionFields = "ad_group_ad.ad.responsive_display_ad.main_color, ad_group_ad.ad.responsive_display_ad.accent_color, " +
				"ad_group_ad.ad.responsive_display_ad.allow_flexible_color, ad_group_ad.ad.responsive_display_ad.format_setting, "
			break
		}
	}
	ads, err := resumeSearch[resumeAdRow](ctx, c, "ads of campaign "+campaignID,
		"SELECT campaign.id, ad_group.id, ad_group_ad.ad.id, ad_group_ad.ad.type, ad_group_ad.ad.final_urls, ad_group_ad.ad.final_mobile_urls, "+
			"ad_group_ad.ad.responsive_display_ad.headlines, ad_group_ad.ad.responsive_display_ad.long_headline, "+
			"ad_group_ad.ad.responsive_display_ad.descriptions, ad_group_ad.ad.responsive_display_ad.business_name, "+
			"ad_group_ad.ad.responsive_display_ad.call_to_action_text, "+optionFields+"ad_group_ad.status "+
			"FROM ad_group_ad WHERE campaign.id = "+campaignID+" AND ad_group_ad.status != '"+StatusRemoved+"'")
	if err != nil {
		return nil, err.Error()
	}
	adsPerGroup := make([][]resumeAdRow, len(pf.displayGroups))
	for _, row := range ads {
		k, ok := groupIndex[row.AdGroup.ID]
		if row.Campaign.ID != campaignID || !ok {
			return nil, fmt.Sprintf("the ad read for campaign %s returned an ad outside its ad groups", campaignID)
		}
		adsPerGroup[k] = append(adsPerGroup[k], row)
	}
	missing := 0
	for k, g := range pf.displayGroups {
		found := adsPerGroup[k]
		switch {
		case !g.creative.present && len(found) > 0:
			return nil, fmt.Sprintf("ad group %q has an ad and this brief gives it no creative", g.name)
		case len(found) > 1:
			return nil, fmt.Sprintf("ad group %q already has %d ads", g.name, len(found))
		case len(found) == 1:
			ad := found[0].AdGroupAd.Ad
			if ad.Type != adTypeResponsiveDisplay || canonicalCampaignID(ad.ID) == "" {
				return nil, fmt.Sprintf("ad group %q already has an ad that is not a responsive display ad", g.name)
			}
			if why := displayAdDiffers(ad.FinalUrls, ad.FinalMobileUrls, ad.ResponsiveDisplayAd, pf.finalURL, g.creative); why != "" {
				// The ads of one campaign would point at two landing pages, or carry two copies.
				return nil, fmt.Sprintf("ad group %q's existing ad %s %s", g.name, ad.ID, why)
			}
			plan.groups[k].adID = ad.ID
		case g.creative.present:
			missing++
		}
	}
	if missing == 0 {
		return nil, fmt.Sprintf("every ad group of campaign %s already has its ad", campaignID)
	}

	// The campaign's criteria, type by type, against what the create sends. The C14 value fields
	// are selected only when the brief sends those criteria, so a brief without them sends the read
	// it always has; an IP or app category criterion on the account still keys on its type and so
	// still refuses a brief that does not ask for it.
	c14Fields := ""
	if len(pf.criteria.ipExclusions) > 0 {
		c14Fields += ", campaign_criterion.ip_block.ip_address"
	}
	if len(pf.criteria.appCategories) > 0 {
		c14Fields += ", campaign_criterion.mobile_app_category.mobile_app_category_constant"
	}
	campRows, err := resumeSearch[resumeCriterionRow](ctx, c, "criteria of campaign "+campaignID,
		"SELECT campaign.id, campaign_criterion.criterion_id, campaign_criterion.type, campaign_criterion.status, "+
			"campaign_criterion.negative, campaign_criterion.bid_modifier, "+
			"campaign_criterion.location.geo_target_constant, campaign_criterion.proximity.geo_point.latitude_in_micro_degrees, "+
			"campaign_criterion.proximity.geo_point.longitude_in_micro_degrees, campaign_criterion.proximity.radius, "+
			"campaign_criterion.proximity.radius_units, campaign_criterion.language.language_constant, "+
			"campaign_criterion.ad_schedule.day_of_week, campaign_criterion.ad_schedule.start_hour, "+
			"campaign_criterion.ad_schedule.start_minute, campaign_criterion.ad_schedule.end_hour, "+
			"campaign_criterion.ad_schedule.end_minute, campaign_criterion.device.type, campaign_criterion.age_range.type, "+
			"campaign_criterion.gender.type, campaign_criterion.content_label.type, campaign_criterion.placement.url, "+
			"campaign_criterion.user_list.user_list"+c14Fields+" "+
			"FROM campaign_criterion WHERE campaign.id = "+campaignID+" AND campaign_criterion.status != '"+StatusRemoved+"'")
	if err != nil {
		return nil, err.Error()
	}
	gotCampaign := criterionCounts{}
	plan.positiveGeoIDs = []string{}
	for _, row := range campRows {
		cr := row.CampaignCriterion
		if row.Campaign.ID != campaignID || canonicalCampaignID(cr.CriterionID) == "" || cr.Type == "" {
			return nil, fmt.Sprintf("the criteria read for campaign %s returned a row it cannot vouch for", campaignID)
		}
		if cr.Status != StatusEnabled {
			// A paused location bounds nothing, and a paused exclusion excludes nothing.
			return nil, fmt.Sprintf("campaign %s has a %s criterion (%s) that is not ENABLED", campaignID, cr.Type, cr.CriterionID)
		}
		gotCampaign[cr.key()]++
		plan.recordCampaignCriterion(cr)
	}
	if want := displayResumeCampaignCriteria(pf); !gotCampaign.equal(want) {
		return nil, fmt.Sprintf("campaign %s's criteria (%s) are not what this brief's targeting creates (%s), so its create did not reach the ad step or the targeting has changed", campaignID, gotCampaign, want)
	}
	plan.campaignCriteria = gotCampaign.total()

	// Each ad group's criteria, the same way.
	agRows, err := resumeSearch[resumeCriterionRow](ctx, c, "ad group criteria of campaign "+campaignID,
		"SELECT campaign.id, ad_group.id, ad_group_criterion.criterion_id, ad_group_criterion.type, ad_group_criterion.status, "+
			"ad_group_criterion.negative, ad_group_criterion.age_range.type, ad_group_criterion.gender.type, "+
			"ad_group_criterion.income_range.type, ad_group_criterion.parental_status.type, "+
			"ad_group_criterion.user_list.user_list, ad_group_criterion.custom_audience.custom_audience, "+
			"ad_group_criterion.custom_affinity.custom_affinity, ad_group_criterion.user_interest.user_interest_category, "+
			"ad_group_criterion.combined_audience.combined_audience, ad_group_criterion.placement.url, "+
			"ad_group_criterion.topic.topic_constant, ad_group_criterion.keyword.text, ad_group_criterion.keyword.match_type "+
			"FROM ad_group_criterion WHERE campaign.id = "+campaignID+" AND ad_group_criterion.status != '"+StatusRemoved+"'")
	if err != nil {
		return nil, err.Error()
	}
	gotGroups := make([]criterionCounts, len(pf.displayGroups))
	for k := range gotGroups {
		gotGroups[k] = criterionCounts{}
	}
	for _, row := range agRows {
		cr := row.AdGroupCriterion
		k, ok := groupIndex[row.AdGroup.ID]
		if row.Campaign.ID != campaignID || !ok || canonicalCampaignID(cr.CriterionID) == "" || cr.Type == "" {
			return nil, fmt.Sprintf("the ad group criteria read for campaign %s returned a row it cannot vouch for", campaignID)
		}
		if cr.Status != StatusEnabled {
			return nil, fmt.Sprintf("ad group %q has a %s criterion (%s) that is not ENABLED", pf.displayGroups[k].name, cr.Type, cr.CriterionID)
		}
		gotGroups[k][cr.key()]++
		plan.groups[k].recordCriterion(cr)
	}
	for k, g := range pf.displayGroups {
		if want := displayResumeAdGroupCriteria(pf, g); !gotGroups[k].equal(want) {
			return nil, fmt.Sprintf("ad group %q's criteria (%s) are not what this brief's targeting creates (%s), so its create did not reach the ad step or the targeting has changed", g.name, gotGroups[k], want)
		}
		plan.adGroupCriteria += gotGroups[k].total()
	}

	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Sprintf("the context was done after the checks: %v", ctxErr)
	}
	return plan, ""
}

// runDisplayResume adds the missing ads. Every check has passed and nothing has been written
// yet; from the first write on, the result carries the campaign id, so a failure keeps the
// claim as the create's own ad pass does.
func (c *Client) runDisplayResume(ctx context.Context, pf *campaignPreflight, multi bool, groupImages [][]fetchedImage, refused *CampaignResult, refusal error, plan *displayResumePlan) (*CampaignResult, error) {
	res := *refused
	steps := append([]string(nil), refused.Steps...)
	res.CampaignID = plan.campaignID
	res.GoogleAdsURL = "https://ads.google.com/aw/campaigns?ocid=" + c.account.CustomerID
	res.GeoCriterionIDs = plan.geoIDs
	positive := plan.positiveGeoIDs
	res.PositiveGeoCriterionIDs = &positive
	res.TargetingCriterionIDs = plan.targetingIDs
	res.ExcludedPlacementCriteriaIDs = plan.placementIDs
	res.ExcludedAudienceCriteriaIDs = plan.excludedAudienceIDs
	res.AudienceCriteriaIDs = plan.groups[0].audienceIDs
	res.ContentCriteriaIDs = plan.groups[0].contentIDs
	res.AdGroupName = pf.displayGroups[0].name
	res.AdGroupID = plan.groups[0].id
	res.AdID = plan.groups[0].adID
	if multi {
		res.AdGroups = make([]AdGroupResult, len(pf.displayGroups))
		for k, g := range pf.displayGroups {
			res.AdGroups[k] = AdGroupResult{
				Name: g.name, ID: plan.groups[k].id,
				AudienceCriteriaIDs:         plan.groups[k].audienceIDs,
				ExcludedAudienceCriteriaIDs: plan.groups[k].excludedAudienceIDs,
			}
			if id := plan.groups[k].adID; id != "" {
				res.AdGroups[k].AdIDs = []string{id}
			}
		}
	}
	steps = append(steps, fmt.Sprintf("Resuming the create (#839): campaign %s is this brief's, PAUSED and DISPLAY; its %d ad group(s) match by name and its %d campaign and %d ad group criteria match this brief's targeting",
		plan.campaignID, len(plan.groups), plan.campaignCriteria, plan.adGroupCriteria))
	for k, g := range pf.displayGroups {
		if id := plan.groups[k].adID; id != "" {
			steps = append(steps, fmt.Sprintf("Display ad already in place: %s", id)+displayGroupStep(multi, g.name))
		}
	}
	res.Steps = steps

	// Nothing has been written: a context already done answers with the refusal, as the
	// create would have.
	if ctxErr := ctx.Err(); ctxErr != nil {
		refused.Steps = append(refused.Steps, fmt.Sprintf("Resume not attempted: the context was done before the first write: %v", ctxErr))
		// Nothing was written, so the refusal names no campaign and stays campaign_name_taken.
		// The reservation already made is kept by the orchestrator, which remembers it (#898).
		return refused, refusal
	}

	var added []string
	for k, g := range pf.displayGroups {
		if !g.creative.present || plan.groups[k].adID != "" {
			continue
		}
		if len(added) > 0 {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return &res, fmt.Errorf("google-ads display resume aborted after %d ad(s) were added (campaign %s; context done before the ad of ad group %q): %w", len(added), plan.campaignID, g.name, ctxErr)
			}
		}
		assetIDs, adID, adErr := c.createDisplayAd(ctx, plan.groups[k].resource, plan.groups[k].id, pf.finalURL, g.creative, groupImages[k])
		if k == 0 {
			res.CreativeAssetIDs = assetIDs
		}
		if multi {
			res.AdGroups[k].CreativeAssetIDs = assetIDs
		}
		if adErr != nil {
			// Named by position for the reason the create's ad pass gives (#842 review).
			if multi {
				adErr = &adGroupPolicyError{err: adErr, group: k + 1, groups: len(pf.displayGroups)}
			}
			if later := displayResumeStillMissing(pf, plan, k+1); len(later) > 0 {
				return &res, fmt.Errorf("google-ads display resume stopped at ad group %q of campaign %s; "+
					"the later ad group(s) %s still have NO ad: %w", g.name, plan.campaignID, displayGroupNames(later), adErr)
			}
			return &res, fmt.Errorf("google-ads display resume of campaign %s: %w", plan.campaignID, adErr)
		}
		if k == 0 {
			res.AdID = adID
		}
		if multi {
			res.AdGroups[k].AdIDs = []string{adID}
		}
		added = append(added, adID)
		steps = append(steps, fmt.Sprintf("Display ad created: %s (PAUSED, %s) on the existing ad group %s", adID, displayCreativeStep(g.creative), plan.groups[k].id)+displayGroupStep(multi, g.name))
		res.Steps = steps
	}

	// The resume neither reads nor writes the campaign's bidding: it keeps whatever the first
	// attempt set, which a retry's bidding plan cannot vouch for, so the warning is unconditional.
	goals := fmt.Sprintf("Warning: the resume did not check or change campaign %s's bidding strategy or conversion goals; they are what the first attempt set — check them in Google Ads before enabling it", plan.campaignID)
	steps = append(steps, goals)
	res.Warnings = append(res.Warnings, goals)
	// The job result carries the result's warnings, so this is where the job says the create
	// finished a campaign an earlier attempt left, and which ads it added.
	resumed := fmt.Sprintf("Resumed an earlier create of campaign %s: added responsive display ad(s) %s to its existing ad group(s); no budget, campaign, ad group or targeting was created",
		plan.campaignID, strings.Join(added, ", "))
	res.Warnings = append(res.Warnings, resumed)
	steps = append(steps, resumed, displayClosingStep(resultBoundsGeo(&res), res.AdID != ""))
	res.Steps = steps
	return &res, nil
}

// displayResumeStillMissing is the groups from index from on that the resume would still add
// an ad to, for the error when it stops early.
func displayResumeStillMissing(pf *campaignPreflight, plan *displayResumePlan, from int) []displayGroupPlan {
	var out []displayGroupPlan
	for k := from; k < len(pf.displayGroups); k++ {
		if pf.displayGroups[k].creative.present && plan.groups[k].adID == "" {
			out = append(out, pf.displayGroups[k])
		}
	}
	return out
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

// restrictionsHold reports whether every restriction the create would set is on the ad group
// with the same bid-only flag. A nil want (no audience or content criteria) holds for any setting.
func restrictionsHold(got []targetRestriction, want *targetingSetting) bool {
	if want == nil {
		return true
	}
	for _, w := range want.TargetRestrictions {
		if !slices.Contains(got, w) {
			return false
		}
	}
	return true
}

// displayAdDiffers says how an existing responsive display ad differs from the one the create
// would make on its group, "" when its landing page and text are the same. Its images are not
// compared: they are asset references the create mints anew, not the URLs the input names.
func displayAdDiffers(finalURLs, mobileURLs []string, got responsiveDisplayAdInfo, finalURL string, want displayCreativePlan) string {
	texts := func(a []adTextAsset) []string {
		out := make([]string, len(a))
		for i, t := range a {
			out[i] = t.Text
		}
		return out
	}
	switch {
	case !slices.Equal(finalURLs, []string{finalURL}), len(mobileURLs) > 0 && !slices.Equal(mobileURLs, []string{finalURL}):
		// The create sets no mobile URL; one added since would send mobile clicks elsewhere.
		return "points at another landing page"
	case !slices.Equal(texts(got.Headlines), want.headlines), got.LongHeadline.Text != want.longHeadline,
		!slices.Equal(texts(got.Descriptions), want.descriptions), got.BusinessName != want.businessName,
		got.CallToActionText != want.callToActionText:
		return "carries other text than this brief's creative"
	}
	return displayOptionsDiffer(got, want.options)
}

// resumeFrequencyCapRow is one row of the resume's campaign frequency-cap read (G13).
type resumeFrequencyCapRow struct {
	Campaign struct {
		ID            string              `json:"id"`
		FrequencyCaps []frequencyCapEntry `json:"frequencyCaps"`
	} `json:"campaign"`
}

// displayResumeFrequencyCapDiffers reads the campaign's frequencyCaps and returns why the resume
// is refused when they are not exactly the ones this brief asks for, "" when they are.
func (c *Client) displayResumeFrequencyCapDiffers(ctx context.Context, campaignID string, want []frequencyCapEntry) string {
	rows, err := resumeSearch[resumeFrequencyCapRow](ctx, c, "frequency caps of campaign "+campaignID,
		"SELECT campaign.id, campaign.frequency_caps FROM campaign WHERE campaign.id = "+campaignID)
	if err != nil {
		return err.Error()
	}
	if len(rows) != 1 || rows[0].Campaign.ID != campaignID {
		return fmt.Sprintf("the frequency cap read for campaign %s did not return exactly that campaign", campaignID)
	}
	got := rows[0].Campaign.FrequencyCaps
	if len(got) != len(want) {
		return fmt.Sprintf("campaign %s's frequency cap is not this brief's", campaignID)
	}
	for i := range want {
		if got[i] != want[i] {
			return fmt.Sprintf("campaign %s's frequency cap is not this brief's", campaignID)
		}
	}
	return ""
}
