// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// MaxGeoKeys caps each of targeting.regions and targeting.cities (#550, gap 13). Meta allows far
// more; a regional event names a handful, and the lookup sends every key in one request URL.
const MaxGeoKeys = 25

// MaxZips caps targeting.zips (#1039). Meta allows thousands; the lookup sends every key in one
// request URL, and a venue's surroundings are a few dozen postal codes.
const MaxZips = 100

// zipKeyRE is a Meta postal code key: the ISO country, a colon, and the code as Meta spells it
// ("US:94304", "GB:SW1A 1AA").
var zipKeyRE = regexp.MustCompile(`^[A-Z]{2}:[A-Z0-9](?:[A-Z0-9 -]{0,10}[A-Z0-9])?$`)

// CityRadius is how far around every targeted city the ad set reaches (#1048), sent as each city's
// `radius` and `distance_unit`. Without it Meta applies its own default.
type CityRadius struct {
	Distance int    `json:"distance"`
	Unit     string `json:"unit"` // mile or kilometer
}

// cityRadiusLimits holds, per unit, the range Meta accepts around a city (Targeting Specs: 10 to 50
// miles, 17 to 80 kilometers) and the least a campaign in a special ad category may use: Meta asks
// for 15 miles, 25 kilometers being the first whole number above it.
var cityRadiusLimits = map[string]struct{ min, max, specialMin int }{
	"mile":      {10, 50, 15},
	"kilometer": {17, 80, 25},
}

// normalizeCityRadius validates r and returns the copy the create sends, nil for nil. It applies to
// the listed cities, so without one it is refused rather than dropped.
func normalizeCityRadius(r *CityRadius, cities []string) (*CityRadius, error) {
	if r == nil {
		return nil, nil
	}
	unit := strings.ToLower(strings.TrimSpace(r.Unit))
	limits, ok := cityRadiusLimits[unit]
	switch {
	case !ok:
		return nil, targetingInvalid("cityRadius.unit %s is not one of mile, kilometer", domain.CallerValue(r.Unit))
	case r.Distance < limits.min || r.Distance > limits.max:
		return nil, targetingInvalid("cityRadius.distance %d is out of range; Meta accepts %d to %d with unit %s", r.Distance, limits.min, limits.max, unit)
	case len(cities) == 0:
		return nil, targetingInvalid("cityRadius needs at least one entry in cities")
	}
	return &CityRadius{Distance: r.Distance, Unit: unit}, nil
}

// wideEnoughForSpecialAds reports whether r meets a special ad category's minimum around a city.
func (r *CityRadius) wideEnoughForSpecialAds() bool {
	if r == nil {
		return false
	}
	limits, ok := cityRadiusLimits[strings.ToLower(strings.TrimSpace(r.Unit))]
	return ok && r.Distance >= limits.specialMin
}

// normalizeZips trims, upper-cases and de-duplicates the postal code keys.
func normalizeZips(zips []string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, raw := range zips {
		key := strings.ToUpper(strings.TrimSpace(raw))
		if !zipKeyRE.MatchString(key) {
			return nil, targetingInvalid("zips entry %s is not a Meta postal code key (country code, colon, postal code, like US:94304)", domain.CallerValue(raw))
		}
		if !seen[key] {
			seen[key] = true
			out = append(out, key)
		}
	}
	if len(out) > MaxZips {
		return nil, targetingInvalid("zips names %d postal codes; at most %d are allowed", len(out), MaxZips)
	}
	return out, nil
}

// subCountryGeo reports whether t targets a region, a city, a postal code, a metro area or a point.
func (t *AudienceTargeting) subCountryGeo() bool {
	return t.lookedUpGeo() || (t != nil && (len(t.GeoMarkets) > 0 || len(t.CustomLocations) > 0))
}

// lookedUpGeo reports whether t targets a place the geo-location lookup answers for.
func (t *AudienceTargeting) lookedUpGeo() bool {
	return t != nil && (len(t.Regions) > 0 || len(t.Cities) > 0 || len(t.Zips) > 0)
}

// excludesGeo reports whether t leaves a region or a city out.
func (t *AudienceTargeting) excludesGeo() bool {
	return t != nil && (len(t.ExcludedRegions) > 0 || len(t.ExcludedCities) > 0)
}

// geoLocationMeta is one location of Meta's geo-location metadata read (Targeting Search,
// `type=adgeolocationmeta`): the key that was asked about, its type, the ISO country it lies in and,
// for a city or a postal code, the region it lies in (Meta renders region_id as a JSON number); for a
// postal code, also its main city.
type geoLocationMeta struct {
	Key         string  `json:"key"`
	Name        string  `json:"name"`
	Type        string  `json:"type"`
	CountryCode string  `json:"country_code"`
	RegionID    graphID `json:"region_id"`
	CityID      graphID `json:"primary_city_id"`
}

// checkGeoLocations proves every place t names smaller than a country: the ones Meta's lookup answers
// for (lookUpGeoLocations), then the points (checkCustomLocations) and metro areas (checkGeoMarkets),
// neither of which may be combined with other places smaller than a country. It returns their parent countries
// in first-seen order.
func (c *Client) checkGeoLocations(ctx context.Context, t *AudienceTargeting, countries []string, dsaDisclosed bool) ([]string, error) {
	parents, err := c.lookUpGeoLocations(ctx, t, countries, dsaDisclosed)
	if err != nil {
		return nil, err
	}
	reached, err := checkCustomLocations(t, countries, dsaDisclosed)
	if err != nil {
		return nil, err
	}
	parents = append(parents, reached...)
	if t == nil || len(t.GeoMarkets) == 0 {
		return parents, nil
	}
	if err := c.checkGeoMarkets(ctx, t, slices.Concat(countries, parents)); err != nil {
		return nil, err
	}
	return append(parents, geoMarketCountry), nil
}

// lookUpGeoLocations proves, before the first mutating call, that every region, city and postal code t targets is
// a location Meta knows, and that its parent country passes the same rules a country target does:
// ISO, not sanctioned or otherwise ineligible (metaIneligibleCountries), not a regulated market
// (regulatedCountries), not already targeted as a whole country (Meta refuses overlapping
// locations; for the same reason a city or postal code inside a region t also names, and a postal code of a city
// t also names, are refused), and, when it is an EU DSA territory, covered by the DSA disclosures. One
// GET /search?type=adgeolocationmeta&regions=[…]&cities=[…]&zips=[…] answers every key, the excluded
// ones included (checkGeoExclusions). A failed read or a
// key left unanswered is an error; a location that breaks a rule is a refusal; either way nothing is
// created. It returns the parent countries in first-seen order (the campaign name's region segment
// uses them when no country is targeted).
func (c *Client) lookUpGeoLocations(ctx context.Context, t *AudienceTargeting, countries []string, dsaDisclosed bool) ([]string, error) {
	if !t.lookedUpGeo() && !t.excludesGeo() {
		return nil, nil
	}
	q := "/search?type=adgeolocationmeta"
	for _, l := range []struct {
		param string
		keys  []string
	}{{"regions", append(slices.Clone(t.Regions), t.ExcludedRegions...)}, {"cities", append(slices.Clone(t.Cities), t.ExcludedCities...)}, {"zips", t.Zips}} {
		if len(l.keys) == 0 {
			continue
		}
		list, err := json.Marshal(l.keys)
		if err != nil {
			return nil, fmt.Errorf("meta targeting: encode the %s list: %w", l.param, err)
		}
		q += "&" + l.param + "=" + url.QueryEscape(string(list))
	}
	raw, err := c.getChecked(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("meta targeting: the locations could not be looked up, so nothing was created: %w", err)
	}
	var page struct {
		Data *struct {
			Regions map[string]geoLocationMeta `json:"regions"`
			Cities  map[string]geoLocationMeta `json:"cities"`
			Zips    map[string]geoLocationMeta `json:"zips"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &page); err != nil || page.Data == nil {
		return nil, fmt.Errorf("meta targeting: the geo-location lookup returned no data, so nothing was created")
	}
	targeted := make(map[string]bool, len(countries))
	for _, cc := range countries {
		targeted[cc] = true
	}
	regions := make(map[string]bool, len(t.Regions))
	for _, key := range t.Regions {
		regions[key] = true
	}
	cities := make(map[string]bool, len(t.Cities))
	for _, key := range t.Cities {
		cities[key] = true
	}
	var parents []string
	seen := map[string]bool{}
	cityCountries := map[string]bool{}   // countries of the listed cities, filled before any postal code is read
	regionCountries := map[string]bool{} // countries of the listed regions, filled before any city or postal code is read
	for _, l := range []struct {
		kind string
		keys []string
		got  map[string]geoLocationMeta
	}{{"region", t.Regions, page.Data.Regions}, {"city", t.Cities, page.Data.Cities}, {"zip", t.Zips, page.Data.Zips}} {
		for _, key := range l.keys {
			loc, cc, err := answeredLocation(l.got, l.kind, key)
			if err != nil {
				return nil, err
			}
			switch {
			case metaIneligibleCountries[cc]:
				return nil, domain.PreflightRefusalf("meta targeting: %s %s is in %s, which is not eligible for Meta ad targeting (sanctioned or excluded); nothing was created", l.kind, domain.CallerValue(key), cc)
			case regulatedCountries[cc]:
				return nil, domain.PreflightRefusalf("meta targeting: %s %s is in %s, a market that requires a regional compliance declaration in Meta Ads Manager and is excluded from API targeting; nothing was created", l.kind, domain.CallerValue(key), cc)
			case targeted[cc]:
				return nil, domain.PreflightRefusalf("meta targeting: %s %s is in %s, which geoTargets already targets as a whole country; Meta refuses overlapping locations, so remove one; nothing was created", l.kind, domain.CallerValue(key), cc)
			case l.kind != "region" && regionCountries[cc] && strings.TrimSpace(string(loc.RegionID)) == "":
				// A listed region shares this place's country, so only the place's own region tells
				// whether they overlap; without it the check cannot be made.
				return nil, fmt.Errorf("meta targeting: the geo-location lookup named no region for %s %s in %s, where targeting.regions lists a region, so their overlap cannot be checked; nothing was created", l.kind, domain.CallerValue(key), cc)
			case l.kind != "region" && regions[strings.TrimSpace(string(loc.RegionID))]:
				return nil, domain.PreflightRefusalf("meta targeting: %s %s is in region %s, which targeting.regions already targets; Meta refuses overlapping locations, so remove one; nothing was created", l.kind, domain.CallerValue(key), domain.CallerValue(string(loc.RegionID)))
			case l.kind == "zip" && !zipInCountry(key, cc):
				return nil, fmt.Errorf("meta targeting: the geo-location lookup placed zip %s in %s, not the country its key names, so nothing was created", domain.CallerValue(key), cc)
			case l.kind == "zip" && cityCountries[cc] && strings.TrimSpace(string(loc.CityID)) == "":
				return nil, fmt.Errorf("meta targeting: the geo-location lookup named no main city for zip %s in %s, where targeting.cities lists a city, so their overlap cannot be checked; nothing was created", domain.CallerValue(key), cc)
			case l.kind == "zip" && cities[strings.TrimSpace(string(loc.CityID))]:
				return nil, domain.PreflightRefusalf("meta targeting: zip %s is in city %s, which targeting.cities already targets; Meta refuses overlapping locations, so remove one; nothing was created", domain.CallerValue(key), domain.CallerValue(string(loc.CityID)))
			case dsaTerritories[cc] && !dsaDisclosed:
				return nil, domain.PreflightRefusalf("meta targeting: %s %s is in %s, an EU territory, so dsaBeneficiary and dsaPayor are required; nothing was created", l.kind, domain.CallerValue(key), cc)
			}
			switch l.kind {
			case "region":
				regionCountries[cc] = true
			case "city":
				cityCountries[cc] = true
			}
			if !seen[cc] {
				seen[cc] = true
				parents = append(parents, cc)
			}
		}
	}
	if err := checkGeoExclusions(t, targeted, page.Data.Regions, page.Data.Cities); err != nil {
		return nil, err
	}
	return parents, nil
}

// zipInCountry reports whether a postal code key ("US:94304") names country cc.
func zipInCountry(key, cc string) bool {
	prefix, _, _ := strings.Cut(key, ":")
	return prefix == cc
}

// answeredLocation returns the lookup's answer for one key and its ISO country. A key Meta did not
// answer for, or answered without a country, is an error; a key of another kind is a refusal.
func answeredLocation(got map[string]geoLocationMeta, kind, key string) (geoLocationMeta, string, error) {
	loc, ok := got[key]
	if !ok || strings.TrimSpace(loc.Key) != key {
		return loc, "", fmt.Errorf("meta targeting: the geo-location lookup did not answer for %s %s, so nothing was created", kind, domain.CallerValue(key))
	}
	if typ := strings.TrimSpace(loc.Type); typ != "" && typ != kind {
		return loc, "", domain.PreflightRefusalf("meta targeting: %s key %s is a Meta %s, not a %s; move it to the matching list; nothing was created", kind, domain.CallerValue(key), domain.CallerValue(typ), kind)
	}
	cc := strings.ToUpper(strings.TrimSpace(loc.CountryCode))
	if _, iso := iso3166Alpha2[cc]; !iso || !geoCodeRE.MatchString(cc) {
		return loc, "", fmt.Errorf("meta targeting: the geo-location lookup named no country for %s %s, so nothing was created", kind, domain.CallerValue(key))
	}
	return loc, cc, nil
}

// checkGeoExclusions proves that each excluded region or city lies inside a place t targets: a
// country in targeted or, for a city, one of t.Regions. Anywhere else the exclusion would do
// nothing, which is a mistake in the request (a wrong key, or a country left out). A city inside an
// excluded region is refused as overlapping, like targeted locations.
func checkGeoExclusions(t *AudienceTargeting, targeted map[string]bool, regions, cities map[string]geoLocationMeta) error {
	regionCountries := map[string]bool{} // countries of the targeted and the excluded regions
	for _, key := range t.Regions {
		_, cc, err := answeredLocation(regions, "region", key)
		if err != nil {
			return err
		}
		regionCountries[cc] = true
	}
	for _, key := range t.ExcludedRegions {
		_, cc, err := answeredLocation(regions, "region", key)
		if err != nil {
			return err
		}
		regionCountries[cc] = true
		if err := excludedBesideGeoMarkets(t, "region", key, cc); err != nil {
			return err
		}
		if !targeted[cc] {
			return domain.PreflightRefusalf("meta targeting: excluded region %s is in %s, which geoTargets does not target, so excluding it would do nothing; nothing was created", domain.CallerValue(key), cc)
		}
	}
	for _, key := range t.ExcludedCities {
		loc, cc, err := answeredLocation(cities, "city", key)
		if err != nil {
			return err
		}
		if err := excludedBesideGeoMarkets(t, "city", key, cc); err != nil {
			return err
		}
		region := strings.TrimSpace(string(loc.RegionID))
		switch {
		case region == "" && regionCountries[cc]:
			// Only a region in the city's own country can hold it.
			return fmt.Errorf("meta targeting: the geo-location lookup named no region for city %s, so it cannot be compared with the listed regions there; nothing was created", domain.CallerValue(key))
		case slices.Contains(t.ExcludedRegions, region):
			return domain.PreflightRefusalf("meta targeting: excluded city %s is in region %s, which excludedRegions already excludes; remove one; nothing was created", domain.CallerValue(key), domain.CallerValue(region))
		case !targeted[cc] && !slices.Contains(t.Regions, region):
			return domain.PreflightRefusalf("meta targeting: excluded city %s is in %s, outside every targeted country and region, so excluding it would do nothing; nothing was created", domain.CallerValue(key), cc)
		}
	}
	return nil
}

// adSetGeoLocations builds the ad set's `geo_locations`: the eligible countries (omitted when there
// are none, which only a create that names smaller places reaches) plus t's regions, cities, postal
// codes and metro areas, each as a list of `{"key": …}`, a city with t's radius when it names one. t must be NormalizeAudienceTargeting's output.
func adSetGeoLocations(countries []string, t *AudienceTargeting) map[string]any {
	geo := map[string]any{}
	if len(countries) > 0 {
		geo["countries"] = countries
	}
	if t == nil {
		return geo
	}
	if len(t.Regions) > 0 {
		geo["regions"] = geoKeyRefs(t.Regions)
	}
	if len(t.Cities) > 0 {
		refs := geoKeyRefs(t.Cities)
		if t.CityRadius != nil {
			for _, ref := range refs {
				ref["radius"], ref["distance_unit"] = t.CityRadius.Distance, t.CityRadius.Unit
			}
		}
		geo["cities"] = refs
	}
	if len(t.Zips) > 0 {
		geo["zips"] = geoKeyRefs(t.Zips)
	}
	if len(t.GeoMarkets) > 0 {
		geo["geo_markets"] = geoKeyRefs(t.GeoMarkets)
	}
	if len(t.CustomLocations) > 0 {
		geo["custom_locations"] = customLocationRefs(t.CustomLocations)
	}
	return geo
}

// adSetExcludedGeoLocations builds the ad set's `excluded_geo_locations`, nil when t excludes none.
func adSetExcludedGeoLocations(t *AudienceTargeting) map[string]any {
	if !t.excludesGeo() {
		return nil
	}
	geo := map[string]any{}
	if len(t.ExcludedRegions) > 0 {
		geo["regions"] = geoKeyRefs(t.ExcludedRegions)
	}
	if len(t.ExcludedCities) > 0 {
		geo["cities"] = geoKeyRefs(t.ExcludedCities)
	}
	return geo
}

func geoKeyRefs(keys []string) []map[string]any {
	out := make([]map[string]any, len(keys))
	for i, k := range keys {
		out[i] = map[string]any{"key": k}
	}
	return out
}

// geoSummary renders the ad set's locations for its Steps line: the countries, then the number of
// each smaller kind of place (their keys are opaque, so a count reads better).
func geoSummary(countries []string, t *AudienceTargeting) string {
	parts := append([]string(nil), countries...)
	if t != nil && len(t.Regions) > 0 {
		parts = append(parts, fmt.Sprintf("%d region(s)", len(t.Regions)))
	}
	if t != nil && len(t.Cities) > 0 {
		cities := fmt.Sprintf("%d city(ies)", len(t.Cities))
		if t.CityRadius != nil {
			cities += fmt.Sprintf(" within %d %ss", t.CityRadius.Distance, t.CityRadius.Unit)
		}
		parts = append(parts, cities)
	}
	if t != nil && len(t.Zips) > 0 {
		parts = append(parts, fmt.Sprintf("%d postal code(s)", len(t.Zips)))
	}
	if t != nil && len(t.GeoMarkets) > 0 {
		parts = append(parts, fmt.Sprintf("%d metro area(s)", len(t.GeoMarkets)))
	}
	if t != nil && len(t.CustomLocations) > 0 {
		parts = append(parts, customLocationSummary(t.CustomLocations))
	}
	if t.excludesGeo() {
		parts = append(parts, fmt.Sprintf("except %d region(s) and %d city(ies)", len(t.ExcludedRegions), len(t.ExcludedCities)))
	}
	return strings.Join(parts, ", ")
}
