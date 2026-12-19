// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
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
//     this brief's daily amount (the resume writes no budget);
//   - its live ad groups are exactly the ones the input names, matched by name one for one,
//     each DISPLAY_STANDARD;
//   - every ad group with a creative has no ad, or exactly one responsive display ad (a
//     DisplayAdGroups create that stopped at group k left groups 1..k-1 with theirs), a group
//     without a creative has none, and at least one ad is missing;
//   - the campaign's and each ad group's live criteria match, by type and sign, what this
//     input's targeting plan would create, and by VALUE for the types that name a resource or
//     URL (locations, languages, user lists, custom audiences and affinities, user interests,
//     placements), so a brief whose targeting changed between the attempts does not match.
//     Proximity, ad schedules, devices and the demographic brackets are compared by count. The
//     bidding strategy, conversion goal, flight dates and the ad group settings are not
//     compared: a brief that changed those since the first attempt is finished with the
//     first attempt's. The criteria steps all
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
}

func (g *displayResumeGroup) recordCriterion(cr resumeCriterion) {
	switch {
	case cr.Type == "USER_LIST" && cr.Negative:
		g.excludedAudienceIDs = append(g.excludedAudienceIDs, cr.CriterionID)
	case cr.Type == "USER_LIST", cr.Type == "CUSTOM_AUDIENCE", cr.Type == "CUSTOM_AFFINITY", cr.Type == "USER_INTEREST":
		g.audienceIDs = append(g.audienceIDs, cr.CriterionID)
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

// criterionKey is a criterion's type, sign and, for the types whose value this check reads
// back (resumeCriterion.value), that value: the unit the criteria checks compare. A type whose
// value is not read (proximity, ad schedule, device and the demographic brackets) is compared
// by type and sign alone.
type criterionKey struct {
	typ      string
	negative bool
	value    string
}

// criterionCounts counts criteria by type and sign. Zero counts are never stored, so two
// counts compare equal exactly when they hold the same entries.
type criterionCounts map[criterionKey]int

func (m criterionCounts) add(typ string, negative bool, n int) {
	if n > 0 {
		m[criterionKey{typ: typ, negative: negative}] += n
	}
}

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

// displayResumeCampaignCriteria is what the create's campaign-level criteria steps send for
// this plan: geo, the remaining campaign criteria, the placement exclusions and the
// campaign-level user-list exclusions, in the shapes createCampaignGeoTargeting,
// createCampaignTargetingCriteria, createCampaignPlacementExclusions and
// createCampaignAudienceExclusions build.
func displayResumeCampaignCriteria(pf *campaignPreflight) criterionCounts {
	m := criterionCounts{}
	m.addValues("LOCATION", false, geoResources(pf.geo.included))
	m.addValues("LOCATION", true, geoResources(pf.geo.excluded))
	m.add("PROXIMITY", false, len(pf.geo.proximity))
	languages := make([]string, len(pf.criteria.languages))
	for i, l := range pf.criteria.languages {
		languages[i] = l.LanguageConstant
	}
	m.addValues("LANGUAGE", false, languages)
	m.add("AD_SCHEDULE", false, len(pf.criteria.schedules))
	m.add("DEVICE", false, len(pf.criteria.devices))
	m.add("AGE_RANGE", true, len(pf.criteria.ageRanges))
	m.add("GENDER", true, len(pf.criteria.genders))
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
	m.add("AGE_RANGE", true, len(ex.ageRanges)+len(tg.negAgeRanges))
	m.add("GENDER", true, len(ex.genders)+len(tg.negGenders))
	m.add("INCOME_RANGE", true, len(ex.incomeRanges)+len(tg.negIncomeRanges))
	m.add("PARENTAL_STATUS", true, len(ex.parentalStatuses)+len(tg.negParentalStatuses))
	m.add("AGE_RANGE", false, len(tg.ageRanges))
	m.add("GENDER", false, len(tg.genders))
	m.add("INCOME_RANGE", false, len(tg.incomeRanges))
	m.add("PARENTAL_STATUS", false, len(tg.parentalStatuses))
	m.addValues("USER_LIST", false, g.targeting.userLists)
	m.addValues("CUSTOM_AUDIENCE", false, g.targeting.customAudiences)
	m.addValues("CUSTOM_AFFINITY", false, g.targeting.customAffinities)
	m.addValues("USER_INTEREST", false, g.targeting.userInterests)
	m.addValues("USER_LIST", true, g.targeting.excludedUserLists)
	return m
}

// The rows the resume reads. Google Ads REST renders int64 ids as strings and omits a false
// bool, so `negative` absent decodes as positive.
type resumeAdGroupRow struct {
	Campaign struct {
		ID string `json:"id"`
	} `json:"campaign"`
	AdGroup struct {
		ID           string `json:"id"`
		ResourceName string `json:"resourceName"`
		Name         string `json:"name"`
		Type         string `json:"type"`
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
			ID   string `json:"id"`
			Type string `json:"type"`
		} `json:"ad"`
	} `json:"adGroupAd"`
}

type resumeCriterion struct {
	CriterionID    string             `json:"criterionId"`
	Type           string             `json:"type"`
	Negative       bool               `json:"negative"`
	Location       locationInfo       `json:"location"`
	Language       languageInfo       `json:"language"`
	Placement      placementInfo      `json:"placement"`
	UserList       userListInfo       `json:"userList"`
	CustomAudience customAudienceInfo `json:"customAudience"`
	CustomAffinity customAffinityInfo `json:"customAffinity"`
	UserInterest   userInterestInfo   `json:"userInterest"`
}

// key is the criterion's comparison key: its value is read for the types the create names a
// resource or URL for, so a brief whose geo, language, lists, interests or placements changed
// between the two attempts does not match the campaign the first one built.
func (cr resumeCriterion) key() criterionKey {
	k := criterionKey{typ: cr.Type, negative: cr.Negative}
	switch cr.Type {
	case "LOCATION":
		k.value = cr.Location.GeoTargetConstant
	case "LANGUAGE":
		k.value = cr.Language.LanguageConstant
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
func (c *Client) resumeDisplayCreate(ctx context.Context, pf *campaignPreflight, multi bool, groupImages [][]fetchedImage, refused *CampaignResult, refusal error) (*CampaignResult, error) {
	var exists *campaignExistsBeforeCreateError
	if refused == nil || !errors.As(refusal, &exists) {
		// Not "this brief's campaign exists": a held name, a failed lookup. Nothing to resume.
		return refused, refusal
	}
	plan, why := c.planDisplayResume(ctx, pf, exists)
	if why != "" {
		refused.Steps = append(refused.Steps, "Resume not attempted: "+why)
		return refused, refusal
	}
	return c.runDisplayResume(ctx, pf, multi, groupImages, refused, refusal, plan)
}

// planDisplayResume runs the read-only checks the section comment lists, in the order that
// stops soonest on the commonest mismatch. It returns the plan, or a reason the resume may not
// run. It never writes.
func (c *Client) planDisplayResume(ctx context.Context, pf *campaignPreflight, exists *campaignExistsBeforeCreateError) (*displayResumePlan, string) {
	campaignID := exists.campaignID
	if canonicalCampaignID(campaignID) == "" {
		return nil, fmt.Sprintf("campaign id %q is not a campaign id", campaignID)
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
	case settings.BudgetAmountMicros == nil || *settings.BudgetAmountMicros != pf.amountMicros:
		// The resume writes no budget, so a brief whose budget changed since the first attempt
		// would finish a campaign spending the old amount.
		return nil, fmt.Sprintf("budget %s's daily amount is not this brief's", exists.budgetID)
	}

	plan := &displayResumePlan{campaignID: campaignID, groups: make([]displayResumeGroup, len(pf.displayGroups))}

	// The ad groups: exactly the ones the input names, one for one by name.
	adGroups, err := resumeSearch[resumeAdGroupRow](ctx, c, "ad groups of campaign "+campaignID,
		"SELECT campaign.id, ad_group.id, ad_group.resource_name, ad_group.name, ad_group.status, ad_group.type "+
			"FROM ad_group WHERE campaign.id = "+campaignID+" AND ad_group.status != '"+StatusRemoved+"'")
	if err != nil {
		return nil, err.Error()
	}
	byName := make(map[string]resumeAdGroupRow, len(adGroups))
	for _, row := range adGroups {
		if row.Campaign.ID != campaignID {
			return nil, fmt.Sprintf("the ad group read for campaign %s returned a row of campaign %q", campaignID, row.Campaign.ID)
		}
		if err := c.validateResourceKind("adGroups", row.AdGroup.ResourceName, true); err != nil || resourceID(row.AdGroup.ResourceName) != row.AdGroup.ID {
			return nil, fmt.Sprintf("ad group %q of campaign %s has a malformed or other-account resource name", row.AdGroup.Name, campaignID)
		}
		if _, dup := byName[row.AdGroup.Name]; dup {
			return nil, fmt.Sprintf("campaign %s has two ad groups named %q", campaignID, row.AdGroup.Name)
		}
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
		plan.groups[k] = displayResumeGroup{resource: row.AdGroup.ResourceName, id: row.AdGroup.ID}
		groupIndex[row.AdGroup.ID] = k
	}

	// The ads: none, or one responsive display ad, on a group with a creative; none on a group
	// without; and at least one missing.
	ads, err := resumeSearch[resumeAdRow](ctx, c, "ads of campaign "+campaignID,
		"SELECT campaign.id, ad_group.id, ad_group_ad.ad.id, ad_group_ad.ad.type, ad_group_ad.status "+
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
			plan.groups[k].adID = ad.ID
		case g.creative.present:
			missing++
		}
	}
	if missing == 0 {
		return nil, fmt.Sprintf("every ad group of campaign %s already has its ad", campaignID)
	}

	// The campaign's criteria, type by type, against what the create sends.
	campRows, err := resumeSearch[resumeCriterionRow](ctx, c, "criteria of campaign "+campaignID,
		"SELECT campaign.id, campaign_criterion.criterion_id, campaign_criterion.type, campaign_criterion.negative, "+
			"campaign_criterion.location.geo_target_constant, campaign_criterion.language.language_constant, "+
			"campaign_criterion.placement.url, campaign_criterion.user_list.user_list "+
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
		gotCampaign[cr.key()]++
		plan.recordCampaignCriterion(cr)
	}
	if want := displayResumeCampaignCriteria(pf); !gotCampaign.equal(want) {
		return nil, fmt.Sprintf("campaign %s's criteria (%s) are not what this brief's targeting creates (%s), so its create did not reach the ad step or the targeting has changed", campaignID, gotCampaign, want)
	}
	plan.campaignCriteria = gotCampaign.total()

	// Each ad group's criteria, the same way.
	agRows, err := resumeSearch[resumeCriterionRow](ctx, c, "ad group criteria of campaign "+campaignID,
		"SELECT campaign.id, ad_group.id, ad_group_criterion.criterion_id, ad_group_criterion.type, ad_group_criterion.negative, "+
			"ad_group_criterion.user_list.user_list, ad_group_criterion.custom_audience.custom_audience, "+
			"ad_group_criterion.custom_affinity.custom_affinity, ad_group_criterion.user_interest.user_interest_category "+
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

	if warn := displayAccountGoalsStep(pf.bidding); warn != "" {
		steps = append(steps, warn)
		res.Warnings = append(res.Warnings, warn)
	}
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
