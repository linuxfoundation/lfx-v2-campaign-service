// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"math"
	"strings"
	"testing"
)

func TestCountriesWithin(t *testing.T) {
	for _, tc := range []struct {
		name         string
		lat, lon, km float64
		want         string
	}{
		{"Amsterdam", 52.3417, 4.8881, 16, "NL"},
		{"Salt Lake City", 40.7672, -111.8950, 80, "US"},
		{"San Diego reaches Mexico", 32.7066, -117.1619, 30, "MX US"},
		{"San Diego, short of Mexico", 32.8700, -117.2200, 10, "US"},
		{"Basel, where three countries meet", 47.5596, 7.5886, 2, "CH DE FR"},
		{"Rome, around the Vatican", 41.9028, 12.4964, 5, "IT VA"},
		{"inside Lesotho, a hole in South Africa", -29.5, 28.25, 10, "LS"},
		{"Seoul", 37.5665, 126.9780, 10, "KR"},
		{"Seoul reaches the north", 37.5665, 126.9780, 60, "KP KR"},
		{"Johor Bahru reaches Singapore", 1.4927, 103.7414, 5, "MY SG"},
		{"Simferopol", 44.9521, 34.1024, 5, "RU"},
		{"Helsinki", 60.1699, 24.9384, 40, "FI"},
		{"Tallinn reaches Helsinki", 59.4370, 24.7536, 80, "EE FI"},
		{"a long straight border, near", 48.80, -105.0, 20, "CA US"},
		{"a long straight border, far", 48.60, -105.0, 35, "US"},
		{"Taveuni, west of the antimeridian", -16.85, 179.97, 5, "FJ"},
		{"Taveuni, east of it", -16.85, -179.97, 5, "FJ"},
		{"open sea near Fiji", -16.5, -179.5, 60, "FJ"},
		{"Longyearbyen", 78.2232, 15.6267, 80, "NO"},
		{"the middle of the Atlantic", 0, -30, 80, ""},
		{"the North Pole", 90, 0, 80, ""},
		{"the South Pole", -90, 0, 1, "AQ"},
	} {
		if got := strings.Join(countriesWithin(tc.lat, tc.lon, tc.km), " "); got != tc.want {
			t.Errorf("%s: countriesWithin(%g, %g, %g) = %q, want %q", tc.name, tc.lat, tc.lon, tc.km, got, tc.want)
		}
	}
}

// Every line of the outlines decodes to places on Earth, for a country the service knows or one it
// refuses, and every country has one, but for the overseas parts the source draws as their state's.
func TestCountryOutlines(t *testing.T) {
	seen := map[string]bool{}
	for _, r := range countryRings() {
		seen[r.country] = true
		if len(r.vertices) == 0 {
			t.Fatalf("%s: an empty ring", r.country)
		}
		for _, v := range r.vertices {
			if math.Abs(v[0]) > 180 || math.Abs(v[1]) > 90 {
				t.Fatalf("%s: vertex %v is not on Earth", r.country, v)
			}
		}
	}
	for code := range seen {
		if _, iso := iso3166Alpha2[code]; !iso && code != "??" && code != "XK" {
			t.Errorf("outline of an unknown country %s", code)
		}
	}
	partOf := map[string]string{
		"GF": "FR", "GP": "FR", "MQ": "FR", "RE": "FR", "YT": "FR", "BQ": "NL",
		"BV": "NO", "SJ": "NO", "CC": "AU", "CX": "AU", "TK": "NZ",
	}
	for code := range iso3166Alpha2 {
		if seen[code] == (partOf[code] != "") {
			t.Errorf("outline for %s: %v, want %v", code, seen[code], partOf[code] == "")
		}
	}
	if got := strings.Join(countriesWithin(-20.8789, 55.4481, 5), " "); got != "FR" {
		t.Errorf("Saint-Denis, Réunion = %q, want FR", got)
	}
	if d := sphereKm(0, 0, 1); math.Abs(d-111.195) > 0.01 {
		t.Errorf("one degree at the equator = %g km", d)
	}
}
