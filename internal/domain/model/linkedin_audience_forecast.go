// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

// LinkedInAudienceForecastQuery is a LinkedIn audience forecast (#985): the targeting a create
// would send, in linkedInConfig's own shapes, so the forecast validates it by the same rules.
type LinkedInAudienceForecastQuery struct {
	// GeoURNs are the urn:li:geo:<id> values of linkedInConfig.geoTargets.
	GeoURNs []string
	// LocationFacet is linkedInConfig.locationFacet: "" or "locations", or "profileLocations".
	LocationFacet string
	// Include and Exclude are linkedInConfig.targeting.
	Include []map[string][]string
	Exclude map[string][]string
	// EmployerExclusions is linkedInConfig.employerExclusions.
	EmployerExclusions []string
}

// LinkedInAudienceForecast is a forecast's answer. AudienceCount is LinkedIn's rounded member
// count, and is 0 exactly when BelowMinimum: LinkedIn reports fewer than 300 members as 0, so a
// zero is never a count.
type LinkedInAudienceForecast struct {
	AudienceCount int64
	BelowMinimum  bool
}
