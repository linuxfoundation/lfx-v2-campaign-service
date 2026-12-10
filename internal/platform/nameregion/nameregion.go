// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package nameregion is the ONE country-to-region table behind the Region segment of the campaign
// names the ad-platform clients compose (#726): Meta and Reddit look a country up by its ISO 3166-1
// alpha-2 code, LinkedIn by its LinkedIn location name (#720). The regions are the words lf-dbt
// stores as-is and self-serve's Google convention name (CAMPAIGN_NAME_REGION_BY_COUNTRY, #697)
// writes: NA, EMEA, APAC, India and LATAM, with Global for a campaign whose countries none of them
// name.
package nameregion

import "strings"

// The Region segment's vocabulary.
const (
	NA     = "NA"
	EMEA   = "EMEA"
	APAC   = "APAC"
	India  = "India"
	LATAM  = "LATAM"
	Global = "Global"
)

// country is one row of the table: its ISO code, its region, and its names in lower case (the
// LinkedIn location name first, then other spellings of the same country).
type country struct {
	code   string
	region string
	names  []string
}

// countries covers every country a LinkedIn, Meta or Reddit brief may suggest (self-serve's
// BRIEF_GEO_REGION, lfx-self-serve#6865), its regions folded into the name vocabulary:
// north-america is NA, south-america LATAM, europe, the middle east and africa EMEA,
// east-asia-pacific APAC, and of south-asia India keeps its own region (as Google's names do) while
// the rest are APAC. Japan is APAC, as Meta, Reddit and LinkedIn have always named it; only
// Google's convention writes `Japan`.
var countries = []country{
	// north-america
	{"US", NA, []string{"united states", "united states of america", "usa"}},
	{"CA", NA, []string{"canada"}},
	{"MX", NA, []string{"mexico"}},
	{"CR", NA, []string{"costa rica"}},
	{"PA", NA, []string{"panama"}},
	// south-america
	{"BR", LATAM, []string{"brazil"}},
	{"AR", LATAM, []string{"argentina"}},
	{"CL", LATAM, []string{"chile"}},
	{"CO", LATAM, []string{"colombia"}},
	{"PE", LATAM, []string{"peru"}},
	{"UY", LATAM, []string{"uruguay"}},
	// europe
	{"GB", EMEA, []string{"united kingdom", "uk"}},
	{"DE", EMEA, []string{"germany"}},
	{"FR", EMEA, []string{"france"}},
	{"NL", EMEA, []string{"netherlands", "the netherlands"}},
	{"SE", EMEA, []string{"sweden"}},
	{"CH", EMEA, []string{"switzerland"}},
	{"IE", EMEA, []string{"ireland"}},
	{"ES", EMEA, []string{"spain"}},
	{"IT", EMEA, []string{"italy"}},
	{"AT", EMEA, []string{"austria"}},
	{"FI", EMEA, []string{"finland"}},
	{"NO", EMEA, []string{"norway"}},
	{"DK", EMEA, []string{"denmark"}},
	{"BE", EMEA, []string{"belgium"}},
	{"PL", EMEA, []string{"poland"}},
	{"CZ", EMEA, []string{"czechia", "czech republic"}},
	{"PT", EMEA, []string{"portugal"}},
	{"GR", EMEA, []string{"greece"}},
	{"HU", EMEA, []string{"hungary"}},
	{"RO", EMEA, []string{"romania"}},
	{"BG", EMEA, []string{"bulgaria"}},
	{"HR", EMEA, []string{"croatia"}},
	{"SI", EMEA, []string{"slovenia"}},
	{"SK", EMEA, []string{"slovakia"}},
	{"LT", EMEA, []string{"lithuania"}},
	{"LV", EMEA, []string{"latvia"}},
	{"EE", EMEA, []string{"estonia"}},
	{"LU", EMEA, []string{"luxembourg"}},
	{"IS", EMEA, []string{"iceland"}},
	{"MT", EMEA, []string{"malta"}},
	{"CY", EMEA, []string{"cyprus"}},
	{"RS", EMEA, []string{"serbia"}},
	{"UA", EMEA, []string{"ukraine"}},
	// middle-east
	{"IL", EMEA, []string{"israel"}},
	{"AE", EMEA, []string{"united arab emirates", "uae"}},
	{"SA", EMEA, []string{"saudi arabia"}},
	{"QA", EMEA, []string{"qatar"}},
	{"TR", EMEA, []string{"turkey", "türkiye", "turkiye"}},
	{"JO", EMEA, []string{"jordan"}},
	// africa
	{"ZA", EMEA, []string{"south africa"}},
	{"NG", EMEA, []string{"nigeria"}},
	{"KE", EMEA, []string{"kenya"}},
	{"EG", EMEA, []string{"egypt"}},
	{"MA", EMEA, []string{"morocco"}},
	{"GH", EMEA, []string{"ghana"}},
	// south-asia
	{"IN", India, []string{"india"}},
	{"PK", APAC, []string{"pakistan"}},
	{"BD", APAC, []string{"bangladesh"}},
	{"LK", APAC, []string{"sri lanka"}},
	// east-asia-pacific
	{"JP", APAC, []string{"japan"}},
	{"KR", APAC, []string{"south korea", "korea", "republic of korea"}},
	{"CN", APAC, []string{"china"}},
	{"TW", APAC, []string{"taiwan"}},
	{"HK", APAC, []string{"hong kong", "hong kong sar"}},
	{"SG", APAC, []string{"singapore"}},
	{"AU", APAC, []string{"australia"}},
	{"NZ", APAC, []string{"new zealand"}},
	{"MY", APAC, []string{"malaysia"}},
	{"TH", APAC, []string{"thailand"}},
	{"ID", APAC, []string{"indonesia"}},
	{"PH", APAC, []string{"philippines"}},
	{"VN", APAC, []string{"vietnam", "viet nam"}},
}

// byCode and byName index countries; the table test checks no code or name is listed twice.
var byCode, byName = func() (map[string]string, map[string]string) {
	codes := make(map[string]string, len(countries))
	names := make(map[string]string, 2*len(countries))
	for _, c := range countries {
		codes[c.code] = c.region
		for _, n := range c.names {
			names[n] = c.region
		}
	}
	return codes, names
}()

// All returns the Region segment's vocabulary in a fixed order (a fresh slice each call). Microsoft
// Ads' create checks a campaign's name under every region in this order when its current name finds
// nothing (#731), so a retry whose first country moved to another region still finds its campaign.
func All() []string {
	return []string{NA, EMEA, APAC, India, LATAM, Global}
}

// OfCode is the region of an ISO 3166-1 alpha-2 country code; case and surrounding space are
// ignored. ok is false for a code the table does not list.
func OfCode(code string) (region string, ok bool) {
	region, ok = byCode[strings.ToUpper(strings.TrimSpace(code))]
	return region, ok
}

// OfName is the region of a country's name ("Spain", "the Netherlands"); case and surrounding
// space are ignored. ok is false for a name the table does not list. The name only selects one of
// the fixed words above; it never reaches a campaign name.
func OfName(name string) (region string, ok bool) {
	region, ok = byName[strings.ToLower(strings.TrimSpace(name))]
	return region, ok
}

// OfCodes is the Region segment for a campaign targeting codes, in order: the region of the first
// code the table lists: a code the table does not list is passed over, so the first LISTED country
// decides. Global when no country is targeted or none is listed.
func OfCodes(codes []string) string {
	for _, c := range codes {
		if r, ok := OfCode(c); ok {
			return r
		}
	}
	return Global
}
