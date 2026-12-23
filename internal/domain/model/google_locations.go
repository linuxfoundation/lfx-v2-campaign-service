// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

// GoogleLocations is a Google Ads campaign's location targeting as Google reports it (C18 / G30,
// #1060).
type GoogleLocations struct {
	// ChannelType is Google's advertising_channel_type (SEARCH, DISPLAY, ...).
	ChannelType string
	// Targeted and Excluded are geo target constant ids, sorted. Never nil.
	Targeted []string
	Excluded []string
	// ProximityTargets is how many radius targets the campaign holds; never changed here.
	ProximityTargets int
	// Editable reports whether the location change accepts this campaign.
	Editable bool
	// Added and Removed are, after a change, how many criteria were created and removed.
	Added   int
	Removed int
}

// GoogleLocationsChange is a requested location change: the full targeted list and, unless
// KeepExcluded, the full excluded list. Entries are country codes or geo target constant ids.
type GoogleLocationsChange struct {
	Targeted     []string
	Excluded     []string
	KeepExcluded bool
}
