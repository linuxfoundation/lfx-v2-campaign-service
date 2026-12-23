// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import "time"

// CampaignSearchTerms is one Google Ads campaign's search terms over the account monitor's
// trailing-days window (#935), read live and never persisted.
type CampaignSearchTerms struct {
	CampaignID         string
	PlatformCampaignID string
	Platform           Provider
	// Days is the requested window; WindowStart and WindowEnd are its UTC calendar days, inclusive.
	Days        int
	WindowStart time.Time
	WindowEnd   time.Time
	// Currency is the ISO 4217 code CostMicros is in (the customer's own), "" when Google did not
	// name one consistently.
	Currency string
	// ReadAt is when the platform was read, set by the adapter.
	ReadAt time.Time
	// Source is the Google view read (search_term_view, or campaign_search_term_view for
	// Performance Max, #1022). MissingFields names, in wire names, the row fields that view does
	// not report; never nil, empty when nothing is missing.
	Source        string
	MissingFields []string
	Terms         []SearchTerm
	// Truncated reports that the campaign had more search terms than Terms carries.
	Truncated bool
}

// SearchTerm is one search term's delivery in one ad group. Status is Google's targeting status
// (ADDED, EXCLUDED, ADDED_EXCLUDED, NONE or UNKNOWN); Added and Excluded are derived from it.
// On a Performance Max row (campaign_search_term_view) AdGroupID and Status are "" because the
// view reports neither; Added and Excluded are then unknown and are not published.
type SearchTerm struct {
	SearchTerm  string
	AdGroupID   string
	Status      string
	Added       bool
	Excluded    bool
	Impressions int64
	Clicks      int64
	CostMicros  int64
	Conversions float64
}
