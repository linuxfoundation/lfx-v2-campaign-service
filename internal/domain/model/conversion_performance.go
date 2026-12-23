// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import "time"

// CampaignConversionPerformance is one campaign's conversions per conversion rule over the account
// monitor's trailing-days window (#938), read live and never persisted.
type CampaignConversionPerformance struct {
	CampaignID         string
	PlatformCampaignID string
	Platform           Provider
	// Days is the requested window; WindowStart and WindowEnd are its UTC calendar days, inclusive.
	Days        int
	WindowStart time.Time
	WindowEnd   time.Time
	// Currency is the ISO 4217 code Value is in (the ad account's own), "" when it could not be read.
	Currency string
	// ReadAt is when the platform was read, set by the adapter.
	ReadAt time.Time
	// Rules are the conversion rules the platform reported for the campaign in the window; one with
	// nothing to report is absent.
	Rules []ConversionRulePerformance
}

// ConversionRulePerformance is one conversion rule's results. Every count and the value are nil
// when the platform did not report them: not measured, never zero.
type ConversionRulePerformance struct {
	RuleID string
	// RuleName is the rule's name on the ad account, "" when it could not be resolved.
	RuleName             string
	Conversions          *int64
	PostClickConversions *int64
	PostViewConversions  *int64
	Value                *float64
}
