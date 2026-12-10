// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package nameregion

import "testing"

// briefGeoRegion is self-serve's BRIEF_GEO_REGION (lfx-self-serve#6865), the countries a LinkedIn,
// Meta or Reddit brief may suggest, with its region for each.
var briefGeoRegion = map[string]string{
	"US": "north-america", "CA": "north-america", "MX": "north-america", "CR": "north-america", "PA": "north-america",
	"BR": "south-america", "AR": "south-america", "CL": "south-america", "CO": "south-america", "PE": "south-america", "UY": "south-america",
	"GB": "europe", "DE": "europe", "FR": "europe", "NL": "europe", "SE": "europe", "CH": "europe", "IE": "europe",
	"ES": "europe", "IT": "europe", "AT": "europe", "FI": "europe", "NO": "europe", "DK": "europe", "BE": "europe",
	"PL": "europe", "CZ": "europe", "PT": "europe", "GR": "europe", "HU": "europe", "RO": "europe", "BG": "europe",
	"HR": "europe", "SI": "europe", "SK": "europe", "LT": "europe", "LV": "europe", "EE": "europe", "LU": "europe",
	"IS": "europe", "MT": "europe", "CY": "europe", "RS": "europe", "UA": "europe",
	"IL": "middle-east", "AE": "middle-east", "SA": "middle-east", "QA": "middle-east", "TR": "middle-east", "JO": "middle-east",
	"ZA": "africa", "NG": "africa", "KE": "africa", "EG": "africa", "MA": "africa", "GH": "africa",
	"IN": "south-asia", "PK": "south-asia", "BD": "south-asia", "LK": "south-asia",
	"JP": "east-asia-pacific", "KR": "east-asia-pacific", "CN": "east-asia-pacific", "TW": "east-asia-pacific",
	"HK": "east-asia-pacific", "SG": "east-asia-pacific", "AU": "east-asia-pacific", "NZ": "east-asia-pacific",
	"MY": "east-asia-pacific", "TH": "east-asia-pacific", "ID": "east-asia-pacific", "PH": "east-asia-pacific",
	"VN": "east-asia-pacific",
}

// TestTableCoversTheBriefCountries: every country a brief may suggest has the region its brief
// region folds into, so none is named Global by omission, and no code or name is listed twice.
func TestTableCoversTheBriefCountries(t *testing.T) {
	fold := map[string]string{
		"north-america": NA, "south-america": LATAM, "europe": EMEA, "middle-east": EMEA,
		"africa": EMEA, "east-asia-pacific": APAC, "south-asia": APAC,
	}
	for code, brief := range briefGeoRegion {
		want := fold[brief]
		if code == "IN" {
			want = India
		}
		if got, ok := OfCode(code); !ok || got != want {
			t.Errorf("OfCode(%q) = %q, %v; want %q", code, got, ok, want)
		}
	}
	codes, names := map[string]bool{}, map[string]bool{}
	for _, c := range countries {
		if codes[c.code] {
			t.Errorf("code %q is listed twice", c.code)
		}
		codes[c.code] = true
		for _, n := range c.names {
			if names[n] {
				t.Errorf("name %q is listed twice", n)
			}
			names[n] = true
		}
	}
}

func TestOfCodes(t *testing.T) {
	for _, tc := range []struct {
		name  string
		codes []string
		want  string
	}{
		{"no country", nil, Global},
		{"Spain (a Madrid event)", []string{"ES"}, EMEA},
		{"Portugal", []string{"PT"}, EMEA},
		{"Poland", []string{"PL"}, EMEA},
		{"Ireland", []string{"IE"}, EMEA},
		{"the United States", []string{"US"}, NA},
		{"India keeps its own region", []string{"IN"}, India},
		{"Pakistan is APAC", []string{"PK"}, APAC},
		{"Japan is APAC", []string{"JP"}, APAC},
		{"Argentina", []string{"AR"}, LATAM},
		{"the first country decides", []string{"DE", "US"}, EMEA},
		{"case and space are ignored", []string{" es "}, EMEA},
		{"an unlisted country is passed over", []string{"ZZ", "PT"}, EMEA},
		{"only unlisted countries", []string{"ZZ", ""}, Global},
	} {
		if got := OfCodes(tc.codes); got != tc.want {
			t.Errorf("%s: OfCodes(%q) = %q, want %q", tc.name, tc.codes, got, tc.want)
		}
	}
}

func TestOfName(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		ok         bool
	}{
		{"Spain", EMEA, true},
		{"  the NETHERLANDS ", EMEA, true},
		{"Türkiye", EMEA, true},
		{"Viet Nam", APAC, true},
		{"Europe", "", false},
		{"", "", false},
	} {
		if got, ok := OfName(tc.name); got != tc.want || ok != tc.ok {
			t.Errorf("OfName(%q) = %q, %v; want %q, %v", tc.name, got, ok, tc.want, tc.ok)
		}
	}
}
