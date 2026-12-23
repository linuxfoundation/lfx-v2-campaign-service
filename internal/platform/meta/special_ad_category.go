// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// Special ad categories (metaConfig.specialAdCategories, #1029). Meta requires a housing,
// employment or financial campaign to declare its category on the campaign (`special_ad_categories`,
// with `special_ad_category_country`) and restricts how it may be targeted (Marketing API, Special
// Ad Category guide). Meta judges the targeting at the AD SET create, after the campaign exists, so
// the rules are applied here first.
//
// They are applied whatever the campaign's countries. Meta applies them to advertisers in, or
// reaching, the US, Canada or Europe, so this is stricter elsewhere, never looser.

// specialAdCategories are the categories a create may declare. Meta's ISSUES_ELECTIONS_POLITICS is
// left out: it needs the Page and user authorized per country and an authorization_category on every
// creative, neither of which this service sends.
var specialAdCategories = []string{"EMPLOYMENT", "FINANCIAL_PRODUCTS_SERVICES", "HOUSING"}

// lookalikeSubtype is the custom audience subtype Meta reports for a lookalike.
const lookalikeSubtype = "LOOKALIKE"

// NormalizeSpecialAdCategories returns the categories and countries to send: upper-cased,
// de-duplicated and sorted. Both empty is a campaign in no category; countries without a category
// are refused, since Meta would ignore them. Every refusal is raised before any request.
func NormalizeSpecialAdCategories(categories, countries []string) (cats, ccs []string, err error) {
	for _, raw := range categories {
		cat := strings.ToUpper(strings.TrimSpace(raw))
		switch {
		case cat == "CREDIT":
			return nil, nil, creativeOptionInvalid("specialAdCategories", "Meta replaced CREDIT with FINANCIAL_PRODUCTS_SERVICES; send that instead")
		case cat == "ISSUES_ELECTIONS_POLITICS":
			return nil, nil, creativeOptionInvalid("specialAdCategories", "ISSUES_ELECTIONS_POLITICS is not supported by this service; create such a campaign in Meta Ads Manager")
		case !slices.Contains(specialAdCategories, cat):
			return nil, nil, creativeOptionInvalid("specialAdCategories", "%s is not one of %s", domain.CallerValue(raw), strings.Join(specialAdCategories, ", "))
		}
		cats = append(cats, cat)
	}
	for _, raw := range countries {
		cc := strings.ToUpper(strings.TrimSpace(raw))
		if _, iso := iso3166Alpha2[cc]; !iso {
			return nil, nil, creativeOptionInvalid("specialAdCategoryCountries", "%s is not an ISO 3166-1 alpha-2 country code", domain.CallerValue(raw))
		}
		ccs = append(ccs, cc)
	}
	if len(cats) == 0 && len(ccs) > 0 {
		return nil, nil, creativeOptionInvalid("specialAdCategoryCountries", "needs a specialAdCategories entry")
	}
	slices.Sort(cats)
	slices.Sort(ccs)
	return slices.Compact(cats), slices.Compact(ccs), nil
}

// CheckSpecialAdCategoryTargeting refuses targeting a campaign in a special ad category may not
// use: an age range narrower than 18 to 65+, one gender, interests (Meta allows only its own
// approved list, which this service does not read), behaviors, work positions, and cities, which
// Meta requires with a radius this service does not send. Advantage+ audience is refused as
// untested with a category. Empty lists and Meta's default ages pass. Lookalike audiences need a
// read, so checkCustomAudiences refuses them.
func CheckSpecialAdCategoryTargeting(t *AudienceTargeting) error {
	if t == nil {
		return nil
	}
	genders := map[string]bool{}
	for _, g := range t.Genders {
		genders[strings.ToLower(strings.TrimSpace(g))] = true
	}
	for _, r := range []struct {
		broken bool
		reason string
	}{
		{t.AgeMin != nil && *t.AgeMin != MinTargetAge, fmt.Sprintf("ageMin must be %d or omitted", MinTargetAge)},
		{t.AgeMax != nil && *t.AgeMax != MaxTargetAge, fmt.Sprintf("ageMax must be %d or omitted", MaxTargetAge)},
		{len(genders) == 1, "genders must be omitted"},
		{len(t.Interests) > 0, "interests are not supported"},
		{len(t.Behaviors) > 0, "behaviors are not allowed"},
		{len(t.WorkPositions) > 0, "workPositions are not allowed"},
		{len(t.Cities) > 0, "cities need a radius, which this service does not send; target countries or regions"},
		{t.AdvantageAudience != nil && *t.AdvantageAudience, "advantageAudience true is not supported"},
	} {
		if r.broken {
			return targetingInvalid("for a campaign in a special ad category, %s", r.reason)
		}
	}
	return nil
}

// specialAdCategoryCountries returns the countries to declare: the caller's when sent, which must
// then cover every targeted country, else the targeted countries themselves. targeted holds the
// country targets and the parent countries of any region.
func specialAdCategoryCountries(declared, targeted []string) ([]string, error) {
	if len(declared) == 0 {
		out := slices.Clone(targeted)
		slices.Sort(out)
		return slices.Compact(out), nil
	}
	for _, cc := range targeted {
		if !slices.Contains(declared, cc) {
			return nil, creativeOptionInvalid("specialAdCategoryCountries", "does not include %s, which the campaign targets; add it or omit the field", cc)
		}
	}
	return declared, nil
}

// checkReusedSpecialAdCategories reads the categories of a campaign a create reuses by name and
// refuses the create unless they, and their countries, are exactly the requested ones: the reuse
// path sends no campaign POST, so the declaration would otherwise be dropped silently. Called
// before the first write; a failed read stops the create too.
func (c *Client) checkReusedSpecialAdCategories(ctx context.Context, campaignID string, categories, countries []string) error {
	raw, err := c.getChecked(ctx, "/"+campaignID+"?fields=special_ad_categories,special_ad_category_country")
	if err != nil {
		return fmt.Errorf("meta special ad category: the existing campaign's categories could not be read, so nothing was created: %w", err)
	}
	var w struct {
		Categories []string `json:"special_ad_categories"`
		Countries  []string `json:"special_ad_category_country"`
	}
	if err := json.Unmarshal(raw, &w); err != nil {
		return fmt.Errorf("meta special ad category: the existing campaign's categories were not lists, so nothing was created: %w", err)
	}
	slices.Sort(w.Categories)
	slices.Sort(w.Countries)
	if !slices.Equal(w.Categories, categories) || !slices.Equal(w.Countries, countries) {
		return domain.PreflightRefusalf("meta special ad category: campaign %s already exists by name with other special ad categories or countries; a reused campaign keeps its own, so change them in Meta Ads Manager or use another name; nothing was created", campaignID)
	}
	return nil
}

// InSpecialAdCategory reports whether Meta lists the campaign in a special ad category whose
// targeting is restricted: any but NONE and ISSUES_ELECTIONS_POLITICS, so one this service does not
// know is restricted too. An absent list is no category. A failed or unusable read is an error.
func (c *Client) InSpecialAdCategory(ctx context.Context, campaignID string) (bool, error) {
	if err := ValidateCampaignID(campaignID); err != nil {
		return false, err
	}
	path := "/" + campaignID + "?fields=id,special_ad_categories"
	raw, err := c.getChecked(ctx, path)
	if err != nil {
		return false, fmt.Errorf("meta special ad category: read campaign %s: %w", campaignID, err)
	}
	var w struct {
		ID         string   `json:"id"`
		Categories []string `json:"special_ad_categories"`
	}
	if err := json.Unmarshal(raw, &w); err != nil {
		return false, fmt.Errorf("meta special ad category: the campaign's categories were not a list: %w", err)
	}
	if w.ID != campaignID {
		return false, fmt.Errorf("meta special ad category: the answer names another campaign than %s", campaignID)
	}
	return slices.ContainsFunc(w.Categories, func(cat string) bool {
		return cat != "NONE" && cat != "ISSUES_ELECTIONS_POLITICS"
	}), nil
}
