// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import "time"

// CampaignCreativePerformance is one campaign's delivery per creative over the account monitor's
// trailing-days window (#917), read live and never persisted.
type CampaignCreativePerformance struct {
	CampaignID         string
	PlatformCampaignID string
	Platform           Provider
	// Days is the requested window; WindowStart and WindowEnd are its UTC calendar days, inclusive.
	Days        int
	WindowStart time.Time
	WindowEnd   time.Time
	// Currency is the ISO 4217 code Spend is in (the ad account's own), "" when it could not be read.
	Currency string
	// ReadAt is when the platform was read, set by the adapter.
	ReadAt time.Time
	// Creatives are the creatives the platform reported activity for in the window; one that did
	// not deliver is absent.
	Creatives []CreativePerformance
}

// CreativePerformance is one creative's counters. SpendMeasured is false when the platform's spend
// value would not parse (Spend is then 0 and is not a measurement); Conversions, Leads and
// LeadFormOpens are nil when the platform did not report them, never zero.
type CreativePerformance struct {
	CreativeID    string
	Impressions   int64
	Clicks        int64
	Spend         float64
	SpendMeasured bool
	Conversions   *int64
	Leads         *int64
	LeadFormOpens *int64
	// Engagement is the creative's engagement counts, reach and frequency (#931); nil when none
	// was measured.
	Engagement *LinkedInEngagement
}
