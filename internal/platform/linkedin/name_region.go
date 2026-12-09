// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import "strings"

// The Region segment's vocabulary: the words Meta's and Reddit's geoToRegion and self-serve's Google
// convention name (CAMPAIGN_NAME_REGION_BY_COUNTRY) already write, so every platform reports a
// country under one region.
const (
	regionNA     = "NA"
	regionEMEA   = "EMEA"
	regionAPAC   = "APAC"
	regionIndia  = "India"
	regionLATAM  = "LATAM"
	regionGlobal = "Global"
)

// linkedinCountryRegion maps a country's LinkedIn location name, lower-cased, to its region (#720).
// It covers the countries a LinkedIn, Meta or Reddit brief may suggest (self-serve BRIEF_GEO_REGION,
// lfx-self-serve#6865), with the regions folded into the name vocabulary: north-america is NA,
// south-america LATAM, europe, the middle east and africa EMEA, east-asia-pacific APAC, and of
// south-asia India keeps its own region (as on Meta, Reddit and Google) while the rest are APAC.
// A few other spellings of the same countries are listed too. The ten countries in
// linkedinGeoRegion appear here with the same region, so a label never contradicts its URN.
var linkedinCountryRegion = map[string]string{
	// north-america
	"united states":            regionNA,
	"united states of america": regionNA,
	"usa":                      regionNA,
	"canada":                   regionNA,
	"mexico":                   regionNA,
	"costa rica":               regionNA,
	"panama":                   regionNA,
	// south-america
	"brazil":    regionLATAM,
	"argentina": regionLATAM,
	"chile":     regionLATAM,
	"colombia":  regionLATAM,
	"peru":      regionLATAM,
	"uruguay":   regionLATAM,
	// europe
	"united kingdom":  regionEMEA,
	"uk":              regionEMEA,
	"germany":         regionEMEA,
	"france":          regionEMEA,
	"netherlands":     regionEMEA,
	"the netherlands": regionEMEA,
	"sweden":          regionEMEA,
	"switzerland":     regionEMEA,
	"ireland":         regionEMEA,
	"spain":           regionEMEA,
	"italy":           regionEMEA,
	"austria":         regionEMEA,
	"finland":         regionEMEA,
	"norway":          regionEMEA,
	"denmark":         regionEMEA,
	"belgium":         regionEMEA,
	"poland":          regionEMEA,
	"czechia":         regionEMEA,
	"czech republic":  regionEMEA,
	"portugal":        regionEMEA,
	"greece":          regionEMEA,
	"hungary":         regionEMEA,
	"romania":         regionEMEA,
	"bulgaria":        regionEMEA,
	"croatia":         regionEMEA,
	"slovenia":        regionEMEA,
	"slovakia":        regionEMEA,
	"lithuania":       regionEMEA,
	"latvia":          regionEMEA,
	"estonia":         regionEMEA,
	"luxembourg":      regionEMEA,
	"iceland":         regionEMEA,
	"malta":           regionEMEA,
	"cyprus":          regionEMEA,
	"serbia":          regionEMEA,
	"ukraine":         regionEMEA,
	// middle-east
	"israel":               regionEMEA,
	"united arab emirates": regionEMEA,
	"uae":                  regionEMEA,
	"saudi arabia":         regionEMEA,
	"qatar":                regionEMEA,
	"turkey":               regionEMEA,
	"türkiye":              regionEMEA,
	"turkiye":              regionEMEA,
	"jordan":               regionEMEA,
	// africa
	"south africa": regionEMEA,
	"nigeria":      regionEMEA,
	"kenya":        regionEMEA,
	"egypt":        regionEMEA,
	"morocco":      regionEMEA,
	"ghana":        regionEMEA,
	// south-asia
	"india":      regionIndia,
	"pakistan":   regionAPAC,
	"bangladesh": regionAPAC,
	"sri lanka":  regionAPAC,
	// east-asia-pacific
	"japan":             regionAPAC,
	"south korea":       regionAPAC,
	"korea":             regionAPAC,
	"republic of korea": regionAPAC,
	"china":             regionAPAC,
	"taiwan":            regionAPAC,
	"hong kong":         regionAPAC,
	"hong kong sar":     regionAPAC,
	"singapore":         regionAPAC,
	"australia":         regionAPAC,
	"new zealand":       regionAPAC,
	"malaysia":          regionAPAC,
	"thailand":          regionAPAC,
	"indonesia":         regionAPAC,
	"philippines":       regionAPAC,
	"vietnam":           regionAPAC,
	"viet nam":          regionAPAC,
}

// linkedinLabelRegion is the region of a geo target from its LinkedIn location name (#720): the
// whole name when it is a country ("Spain"), else its last comma-separated part, which is the
// country in the names LinkedIn's location search gives a city or state ("Madrid, Community of
// Madrid, Spain"). Case and surrounding space are ignored. "Global" for a name naming no listed
// country, such as a metropolitan area ("Greater Madrid Metropolitan Area") or a region
// ("Europe"): the segment then says what it always said rather than guess.
//
// The label is caller text, but it only selects one of the fixed words above; it never reaches the
// name itself.
func linkedinLabelRegion(label string) string {
	name := strings.ToLower(strings.TrimSpace(label))
	if r, ok := linkedinCountryRegion[name]; ok {
		return r
	}
	if i := strings.LastIndex(name, ","); i >= 0 {
		if r, ok := linkedinCountryRegion[strings.TrimSpace(name[i+1:])]; ok {
			return r
		}
	}
	return regionGlobal
}
