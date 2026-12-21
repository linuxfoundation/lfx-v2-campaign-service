// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import "time"

// CampaignConversionsByAction is one Google Ads campaign's conversions per conversion action over
// the account monitor's trailing-days window (#952), read live and never persisted.
type CampaignConversionsByAction struct {
	CampaignID         string
	PlatformCampaignID string
	Platform           Provider
	// Days is the requested window; WindowStart and WindowEnd are its UTC calendar days, inclusive.
	Days        int
	WindowStart time.Time
	WindowEnd   time.Time
	// Currency is the ISO 4217 code ConversionsValue is in (the customer's own), "" when Google did
	// not name one consistently.
	Currency string
	// ReadAt is when the platform was read, set by the adapter.
	ReadAt time.Time
	// ViewThroughConversions is campaign-level: Google cannot segment it by conversion action.
	ViewThroughConversions int64
	Actions                []ConversionActionResult
	// Truncated reports that the campaign had more conversion actions than Actions carries.
	Truncated bool
}

// ConversionActionResult is one conversion action's results. Name is "" when Google returned none.
type ConversionActionResult struct {
	ConversionActionID string
	Name               string
	Conversions        float64
	AllConversions     float64
	ConversionsValue   float64
}
