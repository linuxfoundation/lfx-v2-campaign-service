// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import "time"

// CampaignDailyPerformance is one campaign's delivery per day over a window (#984, #1009), read
// live and never persisted: the daily trend. A day is a UTC day on LinkedIn and the ad account's own
// day (its time zone) on Meta; either is held as that date's UTC midnight.
type CampaignDailyPerformance struct {
	CampaignID         string
	PlatformCampaignID string
	Platform           Provider
	// Days is the number of days in the window; WindowStart and WindowEnd are its calendar
	// days, inclusive.
	Days        int
	WindowStart time.Time
	WindowEnd   time.Time
	// Currency is the ISO 4217 code Spend is in (the ad account's own), "" when it could not be read.
	Currency string
	// ReadAt is when the platform was read, set by the adapter.
	ReadAt time.Time
	// Daily are the days the platform reported activity on, oldest first; a day with no delivery
	// is absent.
	Daily []DailyPerformance
}

// DailyPerformance is one day's counters. SpendMeasured is false when the platform's spend value
// would not parse or was null (Spend is then 0 and is not a measurement); Conversions, Leads and
// LeadFormOpens are nil when the platform did not report them, never zero.
type DailyPerformance struct {
	Date          time.Time
	Impressions   int64
	Clicks        int64
	Spend         float64
	SpendMeasured bool
	Conversions   *int64
	Leads         *int64
	LeadFormOpens *int64
}
