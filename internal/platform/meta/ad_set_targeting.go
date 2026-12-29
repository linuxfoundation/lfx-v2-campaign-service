// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"slices"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// The parts of CreateCampaign that decide an ad set's targeting, shared with EstimateAudience (#1128)
// so an estimate describes what a create sends.

// resolveGeoCountries returns the whole countries an ad set targets, the supplied codes left out as
// unknown or ineligible, and those left out as regulated. audience must be
// NormalizeAudienceTargeting's output. It makes no request.
func resolveGeoCountries(geoTargets []string, audience *AudienceTargeting) (geoCountries, droppedGeos, skippedGeos []string, err error) {
	// If the caller supplied geo targets but NONE survive validation (all bogus or
	// sanctioned), fail rather than silently falling back to US and targeting a
	// country they didn't ask for. An empty input legitimately defaults to US.
	allGeo := validateGeoTargets(geoTargets)
	// "Supplied geos" means NON-BLANK entries: a caller passing only whitespace
	// (e.g. []string{"   "}) is semantically the same as passing none, which
	// legitimately defaults to US — so the dropped/fallback checks below must not
	// treat it as an explicit request and error with an empty "(dropped: )" list.
	suppliedGeos := 0
	for _, g := range geoTargets {
		if strings.TrimSpace(g) != "" {
			suppliedGeos++
		}
	}
	// Regions, cities and postal codes (#550, gap 13; #1039) are ADDED to the country targeting. With no country
	// supplied they are the whole targeting: the US default would overlap a US region (Meta refuses
	// overlapping locations) and would target a country the caller did not ask for.
	if suppliedGeos == 0 && audience.subCountryGeo() {
		allGeo = nil
	}
	// Collect the geos that were supplied but dropped by validateGeoTargets (bogus/
	// non-ISO codes, or Meta-ineligible/sanctioned countries like IR/CU/KP/RU).
	// CreateCampaign reports them, and the regulated ones (SG/TW/KR) collected below, as
	// Steps, so a caller who mixed eligible + ineligible codes isn't left believing an
	// excluded country is being targeted. The empty-input US fallback drops nothing.
	if suppliedGeos > 0 {
		kept := make(map[string]struct{}, len(allGeo))
		for _, g := range allGeo {
			kept[g] = struct{}{}
		}
		seenDropped := make(map[string]struct{})
		for _, g := range geoTargets {
			up := strings.ToUpper(strings.TrimSpace(g))
			if up == "" {
				continue
			}
			if _, ok := kept[up]; ok {
				continue
			}
			if _, dup := seenDropped[up]; dup {
				continue
			}
			seenDropped[up] = struct{}{}
			droppedGeos = append(droppedGeos, up)
		}
	}
	if suppliedGeos > 0 && len(allGeo) == 1 && allGeo[0] == "US" {
		// Only a real problem if the caller didn't actually ask for US: this means
		// every supplied geo was invalid or sanctioned and we fell back to US.
		askedUS := false
		for _, g := range geoTargets {
			if strings.EqualFold(strings.TrimSpace(g), "US") {
				askedUS = true
				break
			}
		}
		if !askedUS {
			// NAME the dropped geos in the error (nothing else is returned with it),
			// so the caller learns exactly which codes
			// were invalid/ineligible rather than a generic message. A dropped entry is
			// caller text that failed validation — it can be anything — so each one is
			// rendered through domain.CallerValue.
			return nil, nil, nil, domain.PreflightRefusalf("no usable geo targets: all supplied geos are invalid or ineligible for Meta ads targeting (dropped: %s) — refusing to silently fall back to US", callerValueList(droppedGeos))
		}
	}
	geoCountries = make([]string, 0, len(allGeo))
	skippedGeos = make([]string, 0)
	for _, g := range allGeo {
		if regulatedCountries[g] {
			skippedGeos = append(skippedGeos, g)
		} else {
			geoCountries = append(geoCountries, g)
		}
	}
	if len(geoCountries) == 0 && !audience.subCountryGeo() {
		// skippedGeos holds only codes that passed validateGeoTargets AND are keys of the
		// fixed regulatedCountries table, so the list is service-vetted, not free caller text.
		return nil, nil, nil, domain.PreflightRefusalf("meta campaign skipped: all selected geo targets (%s) are regulated and excluded from API targeting; supply at least one eligible (non-regulated) geo target", strings.Join(skippedGeos, ", "))
	}
	return geoCountries, droppedGeos, skippedGeos, nil
}

// targetingReads is what checkTargetingReads proves with Meta, all normalized.
type targetingReads struct {
	audience     *AudienceTargeting
	leadFormID   string
	brandSafety  map[string]any
	geoCountries []string
	// dsaDisclosed lets a region, city or postal code lie in the EU.
	dsaDisclosed                      bool
	adCategories, adCategoryCountries []string
}

// checkTargetingReads reads from Meta everything r names and refuses what the ad set create would.
// Only GETs. CreateCampaign calls it after its account preflight and before its first write; the
// estimate calls it without an account preflight. It returns the parent countries of the regions, cities and postal codes, and the
// countries to declare for the special ad categories.
func (c *Client) checkTargetingReads(ctx context.Context, accountID string, r targetingReads) (geoParents, adCategoryCountries []string, err error) {
	if err := c.checkAudienceReads(ctx, accountID, r); err != nil {
		return nil, nil, err
	}
	if err := c.checkSharedReads(ctx, accountID, r); err != nil {
		return nil, nil, err
	}
	// Every region, city and postal code is looked up the same way (#550, gap 13; #1039), and its
	// parent country must pass the country rules; an excluded one must lie inside a targeted place.
	geoParents, err = c.checkGeoLocations(ctx, r.audience, r.geoCountries, r.dsaDisclosed)
	if err != nil {
		return nil, nil, err
	}
	if len(r.adCategories) > 0 {
		if r.adCategoryCountries, err = specialAdCategoryCountries(r.adCategoryCountries, slices.Concat(r.geoCountries, geoParents)); err != nil {
			return nil, nil, err
		}
		if err := c.checkAudiencesForSpecialAdCategory(ctx, accountID, r.audience, r.adCategories, r.adCategoryCountries); err != nil {
			return nil, nil, err
		}
	}
	return geoParents, r.adCategoryCountries, nil
}

// checkAudienceReads reads the audiences, interests, behaviors and work positions one ad set names.
func (c *Client) checkAudienceReads(ctx context.Context, accountID string, r targetingReads) error {
	// Every custom audience the targeting names is read here: an id Meta would refuse at the ad set
	// is refused now instead.
	if err := c.checkCustomAudiences(ctx, accountID, r.audience, len(r.adCategories) > 0); err != nil {
		return err
	}
	// Every interest is validated the same way (#550, gap 7).
	if err := c.checkInterests(ctx, r.audience); err != nil {
		return err
	}
	// Every behavior and work position is validated the same way, in one read (#550, gap 7).
	return c.checkDetailedTargeting(ctx, accountID, r.audience)
}

// checkSharedReads reads what every ad set of a campaign has in common.
func (c *Client) checkSharedReads(ctx context.Context, accountID string, r targetingReads) error {
	// The Instant Form is read the same way (#550, gap 8): it must be an ACTIVE form of this Page.
	if err := c.checkLeadForm(ctx, r.leadFormID); err != nil {
		return err
	}
	// Every excluded Publisher Block List is checked the same way (#835): it must be a block list
	// of this ad account, or the ad set create would refuse it after the campaign exists.
	blockListIDs, _ := r.brandSafety["excluded_publisher_list_ids"].([]string)
	return c.checkPublisherBlockLists(ctx, accountID, blockListIDs)
}

// adSetTargeting builds the ad set's `targeting` from normalized parts. holdOS is holdsUserOS's answer.
func adSetTargeting(geoCountries []string, audience *AudienceTargeting, placements, brandSafety map[string]any, holdOS bool) map[string]any {
	targeting := map[string]any{"geo_locations": adSetGeoLocations(geoCountries, audience)}
	if excluded := adSetExcludedGeoLocations(audience); excluded != nil {
		targeting["excluded_geo_locations"] = excluded
	}
	for k, v := range placements {
		targeting[k] = v
	}
	audience.apply(targeting)
	if _, named := targeting["user_os"]; named && holdOS {
		automation, _ := targeting["targeting_automation"].(map[string]any)
		if automation == nil {
			automation = map[string]any{}
			targeting["targeting_automation"] = automation
		}
		automation["individual_setting"] = map[string]any{"device": 0}
	}
	for k, v := range brandSafety {
		targeting[k] = v
	}
	return targeting
}

// holdsUserOS reports whether an ad set that names operating systems must also say it keeps to them. From
// Graph v27.0, and later on every version, Meta delivers a Sales ad set to other mobile devices too unless
// targeting_automation.individual_setting.device is 0 (#1223). Meta does not offer the setting in a special
// ad category, so none is sent there.
func holdsUserOS(objective string, adCategories []string) bool {
	return defaultObjective(strings.ToLower(strings.TrimSpace(objective))) == "conversions" && len(adCategories) == 0
}
