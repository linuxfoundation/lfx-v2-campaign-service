// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

// MetaTargetingQuery is a Meta targeting taxonomy search (#550): the kind (interest, behavior,
// work_position, locale, location, postal_code, geo_market) and the text to match against option names.
type MetaTargetingQuery struct {
	Kind  string
	Query string
}

// MetaTargetingOption is one option a Meta targeting search matched. ID is exactly what the
// matching metaConfig.targeting list (interests, behaviors, workPositions, locales, regions,
// cities, zips or geoMarkets) takes. The size fields are Meta's estimates, nil when Meta reported none.
// LocationType (region or city) is set on location answers only, CountryCode on location, postal
// code and geo market answers, and Region on the first two.
type MetaTargetingOption struct {
	ID            string
	Name          string
	Path          []string
	Description   string
	AudienceLower *int64
	AudienceUpper *int64
	Coverage      *int64
	LocationType  string
	CountryCode   string
	Region        string
}
