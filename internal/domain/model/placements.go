// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import "time"

// CampaignPlacements is one Google Ads Display, Demand Gen or Performance Max campaign's
// placements over the account monitor's trailing-days window (#1028), read live and never
// persisted.
type CampaignPlacements struct {
	CampaignID         string
	PlatformCampaignID string
	Platform           Provider
	// CampaignType is Google's advertising_channel_type: DISPLAY, DEMAND_GEN or PERFORMANCE_MAX.
	CampaignType string
	// Source is the Google view read (detail_placement_view, or performance_max_placement_view).
	// MissingFields names, in wire names, the row fields that view does not report; never nil.
	Source        string
	MissingFields []string
	// Days is the requested window; WindowStart and WindowEnd are its UTC calendar days, inclusive.
	Days        int
	WindowStart time.Time
	WindowEnd   time.Time
	// Currency is the ISO 4217 code CostMicros is in, "" when Google did not name one
	// consistently or the view reports no cost.
	Currency string
	// ReadAt is when the platform was read, set by the adapter.
	ReadAt     time.Time
	Placements []Placement
	// Truncated reports that the campaign had more placements than Placements carries.
	Truncated bool
}

// Placement is one placement's delivery. PlacementType is Google's PlacementType as sent (an
// open set). On a Performance Max row AdGroupID is "" and Clicks, CostMicros and Conversions are
// nil: the view does not report them, and they are absent rather than zero.
type Placement struct {
	Placement     string
	PlacementType string
	DisplayName   string
	TargetURL     string
	AdGroupID     string
	Impressions   int64
	Clicks        *int64
	CostMicros    *int64
	Conversions   *float64
}
