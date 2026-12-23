// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import "time"

// CampaignAssetResults is one Google Ads Search, Demand Gen or Performance Max campaign's results
// per asset over the account monitor's trailing-days window (#1034), read live and never persisted.
type CampaignAssetResults struct {
	CampaignID         string
	PlatformCampaignID string
	Platform           Provider
	// CampaignType is Google's advertising_channel_type: SEARCH, DEMAND_GEN or PERFORMANCE_MAX.
	CampaignType string
	// Source is the Google view read (ad_group_ad_asset_view, or asset_group_asset).
	// MissingFields names, in wire names, the row fields that view does not report; never nil.
	Source        string
	MissingFields []string
	// Days is the requested window; WindowStart and WindowEnd are its UTC calendar days, inclusive.
	Days        int
	WindowStart time.Time
	WindowEnd   time.Time
	// Currency is the ISO 4217 code CostMicros is in, "" when Google did not name one consistently.
	Currency string
	// ReadAt is when the platform was read, set by the adapter.
	ReadAt time.Time
	Assets []AssetResult
	// Truncated reports that the campaign had more rows than Assets carries.
	Truncated bool
}

// AssetResult is one asset's delivery in one slot. Fields the source view does not report are ""
// (strings) or nil (Enabled), and are absent on the wire rather than zero or false.
type AssetResult struct {
	AssetID          string
	AssetType        string
	FieldType        string
	Text             string
	Name             string
	ImageURL         string
	YouTubeVideoID   string
	AdGroupID        string
	AdID             string
	AssetGroupID     string
	PerformanceLabel string
	PinnedField      string
	Enabled          *bool
	Status           string
	Impressions      int64
	Clicks           int64
	CostMicros       int64
	Conversions      float64
}
