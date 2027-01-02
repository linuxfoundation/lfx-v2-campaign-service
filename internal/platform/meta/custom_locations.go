// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// A radius around a point (#1229): targeting.customLocations, Meta's `geo_locations.custom_locations`.
//
// Meta documents no call that names the country of a point, so it is worked out here from outlines the
// service carries (country_outlines.go), before any request. The whole circle counts, not its center.

// CustomLocation is a point and how far around it the ad set reaches.
type CustomLocation struct {
	Latitude  *float64 `json:"latitude"`
	Longitude *float64 `json:"longitude"`
	Distance  int      `json:"distance"`
	Unit      string   `json:"unit"` // mile or kilometer
}

// customLocationLimits holds, per unit, the most Meta accepts around a point (Basic Targeting
// reference: 0.63 to 50 miles, 1 to 80 kilometers; whole numbers are asked for here, so 1 is the least
// of both) and the unit's length in kilometers.
var customLocationLimits = map[string]struct {
	max int
	km  float64
}{
	"mile":      {50, 1.609344},
	"kilometer": {80, 1},
}

// normalizeCustomLocations validates points and returns the copy the create sends: units lower-cased,
// coordinates rounded to a millionth of a degree (11 cm), repeats dropped. A circle that reaches an
// ineligible or regulated country, a sanctioned or disputed area, or no country at all is refused.
func normalizeCustomLocations(points []CustomLocation) ([]CustomLocation, error) {
	if len(points) > MaxGeoKeys {
		return nil, targetingInvalid("customLocations names %d points; at most %d are allowed", len(points), MaxGeoKeys)
	}
	var out []CustomLocation
	for i, p := range points {
		unit := strings.ToLower(strings.TrimSpace(p.Unit))
		limits, ok := customLocationLimits[unit]
		switch {
		case p.Latitude == nil || p.Longitude == nil:
			return nil, targetingInvalid("customLocations[%d] needs a latitude and a longitude", i)
		case math.Abs(*p.Latitude) > 90 || math.Abs(*p.Longitude) > 180:
			return nil, targetingInvalid("customLocations[%d] is not a place on Earth: latitude runs from -90 to 90 and longitude from -180 to 180", i)
		case !ok:
			return nil, targetingInvalid("customLocations[%d].unit %s is not one of mile, kilometer", i, domain.CallerValue(p.Unit))
		case p.Distance < 1 || p.Distance > limits.max:
			return nil, targetingInvalid("customLocations[%d].distance %d is out of range; use 1 to %d with unit %s", i, p.Distance, limits.max, unit)
		}
		lat, lon := math.Round(*p.Latitude*1e6)/1e6, math.Round(*p.Longitude*1e6)/1e6
		if slices.ContainsFunc(out, func(o CustomLocation) bool {
			return *o.Latitude == lat && *o.Longitude == lon && o.Distance == p.Distance && o.Unit == unit
		}) {
			continue
		}
		point := CustomLocation{Latitude: &lat, Longitude: &lon, Distance: p.Distance, Unit: unit}
		countries := point.countries()
		if len(countries) == 0 {
			return nil, targetingInvalid("customLocations[%d] reaches no country; check that latitude and longitude are not swapped", i)
		}
		for _, cc := range countries {
			if _, iso := iso3166Alpha2[cc]; !iso {
				return nil, targetingInvalid("customLocations[%d] reaches a sanctioned or disputed area, or one without an ISO country code, or is within %d km of one; make the distance smaller or move the point", i, outlineMarginKm)
			}
			if metaIneligibleCountries[cc] || regulatedCountries[cc] {
				return nil, targetingInvalid("customLocations[%d] reaches %s, or is within %d km of it, which this service may not target; make the distance smaller or move the point", i, cc, outlineMarginKm)
			}
		}
		out = append(out, point)
	}
	return out, nil
}

// countries returns the code of every country the circle around p reaches, sorted. p must be
// normalizeCustomLocations' output, or hold values it accepts.
func (p CustomLocation) countries() []string {
	return countriesWithin(*p.Latitude, *p.Longitude, float64(p.Distance)*customLocationLimits[p.Unit].km)
}

// checkCustomLocations applies the rules that need the rest of the campaign: no point may reach a
// country in targeted, which Meta would refuse as an overlap, and one that reaches the EU needs the DSA
// disclosures. It returns every country reached, in first-seen order.
func checkCustomLocations(t *AudienceTargeting, targeted []string, dsaDisclosed bool) ([]string, error) {
	var reached []string
	if t == nil {
		return nil, nil
	}
	for i, p := range t.CustomLocations {
		for _, cc := range p.countries() {
			switch {
			case targetsOutline(targeted, cc):
				return nil, domain.PreflightRefusalf("meta targeting: customLocations[%d] reaches %s, or is within %d km of it, which geoTargets already targets as a whole country, itself or a territory of it; Meta refuses overlapping locations, so remove one; nothing was created", i, cc, outlineMarginKm)
			case dsaTerritories[cc] && !dsaDisclosed:
				return nil, domain.PreflightRefusalf("meta targeting: customLocations[%d] reaches %s, or is within %d km of it, an EU territory, so dsaBeneficiary and dsaPayor are required; nothing was created", i, cc, outlineMarginKm)
			}
			if !slices.Contains(reached, cc) {
				reached = append(reached, cc)
			}
		}
	}
	return reached, nil
}

// targetsOutline reports whether targeted names cc or a territory drawn as part of it. A point in Paris is
// thus refused beside Réunion, as one in Réunion is beside France.
func targetsOutline(targeted []string, cc string) bool {
	return slices.ContainsFunc(targeted, func(t string) bool { return t == cc || outlineOf[t] == cc })
}

// customLocationsWideEnough reports whether every point meets a special ad category's minimum, which is
// the one around a city (cityRadiusLimits).
func customLocationsWideEnough(points []CustomLocation) bool {
	return !slices.ContainsFunc(points, func(p CustomLocation) bool {
		limits, ok := cityRadiusLimits[strings.ToLower(strings.TrimSpace(p.Unit))]
		return !ok || p.Distance < limits.specialMin
	})
}

func customLocationRefs(points []CustomLocation) []map[string]any {
	out := make([]map[string]any, len(points))
	for i, p := range points {
		out[i] = map[string]any{"latitude": *p.Latitude, "longitude": *p.Longitude, "radius": p.Distance, "distance_unit": p.Unit}
	}
	return out
}

// customLocationSummary renders the points for the ad set's Steps line.
func customLocationSummary(points []CustomLocation) string {
	parts := make([]string, len(points))
	for i, p := range points {
		parts[i] = fmt.Sprintf("%d %ss around %g,%g", p.Distance, p.Unit, *p.Latitude, *p.Longitude)
	}
	return strings.Join(parts, ", ")
}
