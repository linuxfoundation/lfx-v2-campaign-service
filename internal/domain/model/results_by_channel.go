// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import "time"

// CampaignResultsByChannel is one Google Ads Performance Max or Demand Gen campaign's delivery per
// network over the account monitor's trailing-days window (#1026), read live and never persisted.
type CampaignResultsByChannel struct {
	CampaignID         string
	PlatformCampaignID string
	Platform           Provider
	// CampaignType is Google's advertising_channel_type: PERFORMANCE_MAX or DEMAND_GEN.
	CampaignType string
	// Days is the requested window; WindowStart and WindowEnd are its UTC calendar days, inclusive.
	Days        int
	WindowStart time.Time
	WindowEnd   time.Time
	// Currency is the ISO 4217 code CostMicros is in (the customer's own), "" when Google did not
	// name one consistently.
	Currency string
	// ReadAt is when the platform was read, set by the adapter.
	ReadAt   time.Time
	Channels []ChannelResult
}

// ChannelResult is one network's delivery. Network is Google's AdNetworkType as sent (an open
// set: a value this service does not know passes through); Label is its readable name, or the
// value itself when unknown.
type ChannelResult struct {
	Network     string
	Label       string
	Impressions int64
	Clicks      int64
	CostMicros  int64
	Conversions float64
}
