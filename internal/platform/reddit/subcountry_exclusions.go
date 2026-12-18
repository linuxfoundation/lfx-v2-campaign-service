// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"fmt"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// ---------------------------------------------------------------------------
// Sub-country geolocation exclusions (#865).
//
// The ad group's targeting.excluded_geolocations takes any Reddit geolocation id, not only
// countries (components_schema_targeting in https://ads-api.reddit.com/api/v3/openapi.json).
// redditConfig.excludedSubCountryGeoTargets carries region ("US-CA"), city ("CA:6167865") and DMA
// ("662") ids to exclude INSIDE a country the create targets as a whole; they are sent after the
// country exclusions. The ids take the shapes subCountryGeoTargets takes and are confirmed with
// the same geolocations_validations read (ValidateGeolocations, one call for both lists) before
// anything is created.
//
// VERIFICATION LEVEL: no live create has sent a sub-country exclusion yet, which is why the
// dispatcher keeps the field behind REDDIT_SUBCOUNTRY_EXCLUSIONS_ENABLED.
// ---------------------------------------------------------------------------

const (
	// MaxExcludedSubCountryGeoTargets caps CampaignInput.ExcludedSubCountryGeoTargets, matching
	// MaxSubCountryGeoTargets.
	MaxExcludedSubCountryGeoTargets = 50

	// FieldExcludedSubCountryGeoTargets is the redditConfig key a refusal names.
	FieldExcludedSubCountryGeoTargets = "excludedSubCountryGeoTargets"
)

// NormalizeExcludedSubCountryGeoTargets validates and normalizes the sub-country ids to exclude
// against the targeting they would be sent with. It is the ONE rule set: CreateCampaign applies it
// before any upstream call, and the dispatcher applies it in PreflightCreate so a bad list is a
// synchronous 400.
//
//   - Each entry is trimmed and uppercased and must be a region, city or DMA id, exactly as
//     NormalizeSubCountryGeoTargets requires. A blank entry, a bare country (that belongs in
//     excludedGeoTargets), a postal code or any other shape is refused.
//   - Duplicates are dropped, first kept.
//   - An id also in subCountryGeoTargets is refused: targeting and excluding it is a contradiction.
//   - An id inside a country excludedGeoTargets excludes is refused: it is excluded already.
//   - An id's country must be one the create targets as a whole: geoTargets, or the "US" default
//     when neither geoTargets nor subCountryGeoTargets is given. Excluding inside a country reached
//     only through subCountryGeoTargets is refused.
//
// The list is capped (MaxExcludedSubCountryGeoTargets) on its raw length. A refusal is an
// *ExclusionError naming FieldExcludedSubCountryGeoTargets.
func NormalizeExcludedSubCountryGeoTargets(geoTargets, subCountryGeoTargets, excludedGeoTargets, excludedSubCountry []string) ([]SubCountryGeo, error) {
	if len(excludedSubCountry) == 0 {
		return nil, nil
	}
	refuse := func(format string, args ...any) error {
		return &ExclusionError{Field: FieldExcludedSubCountryGeoTargets, Msg: fmt.Sprintf(format, args...)}
	}
	if n := len(excludedSubCountry); n > MaxExcludedSubCountryGeoTargets {
		return nil, refuse("at most %d geolocation ids, got %d", MaxExcludedSubCountryGeoTargets, n)
	}
	targeted := effectiveGeoSet(geoTargets, len(subCountryGeoTargets) > 0)
	excludedCountries := upperSet(excludedGeoTargets)
	subTargeted := upperSet(subCountryGeoTargets)
	subTargetedCountries := make(map[string]struct{}, len(subTargeted))
	for id := range subTargeted {
		if country := subCountryCountry(id); country != "" {
			subTargetedCountries[country] = struct{}{}
		}
	}
	out := make([]SubCountryGeo, 0, len(excludedSubCountry))
	seen := make(map[string]struct{}, len(excludedSubCountry))
	for i, raw := range excludedSubCountry {
		entry := i + 1
		id := strings.ToUpper(strings.TrimSpace(raw))
		if id == "" {
			return nil, refuse("entry %d is blank", entry)
		}
		if geoCodeRE.MatchString(id) {
			return nil, refuse("entry %d (%s) is a whole country; put it in excludedGeoTargets", entry, domain.CallerValue(id))
		}
		country := subCountryCountry(id)
		if country == "" || !iso3166Alpha2[country] {
			return nil, refuse("entry %d (%s) is not a Reddit region (US-CA), city (CA:6167865) or DMA (662) geolocation id", entry, domain.CallerValue(id))
		}
		if _, dup := seen[id]; dup {
			continue
		}
		if _, both := subTargeted[id]; both {
			return nil, refuse("entry %d (%s) is also in subCountryGeoTargets; a location cannot be both targeted and excluded", entry, domain.CallerValue(id))
		}
		if _, excluded := excludedCountries[country]; excluded {
			return nil, refuse("entry %d (%s) is inside %s, which excludedGeoTargets already excludes as a whole country", entry, domain.CallerValue(id), country)
		}
		if _, ok := targeted[country]; !ok {
			if _, viaSub := subTargetedCountries[country]; viaSub {
				return nil, refuse("entry %d (%s) is inside %s, which this create targets only through subCountryGeoTargets; locations can be excluded only inside a country geoTargets targets as a whole", entry, domain.CallerValue(id), country)
			}
			return nil, refuse("entry %d (%s) is inside %s, which this create does not target (geoTargets, or the US default when geoTargets and subCountryGeoTargets are empty); locations can be excluded only inside a targeted country", entry, domain.CallerValue(id), country)
		}
		seen[id] = struct{}{}
		out = append(out, SubCountryGeo{ID: id, Country: country, Entry: entry})
	}
	return out, nil
}
