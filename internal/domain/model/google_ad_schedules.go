// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

// GoogleAdSchedule is one ad schedule interval (C18 / G30, #1079): serve on DayOfWeek from
// StartHour:StartMinute up to EndHour:EndMinute, optionally with a bid modifier.
type GoogleAdSchedule struct {
	DayOfWeek   string
	StartHour   int
	StartMinute int
	EndHour     int
	EndMinute   int
	// BidModifier is nil when the interval carries no adjustment.
	BidModifier *float64
}

// GoogleAdSchedules is a Google Ads campaign's ad schedule as Google reports it.
type GoogleAdSchedules struct {
	// ChannelType is Google's advertising_channel_type.
	ChannelType string
	// Schedules are sorted by day (MONDAY first), then start. Never nil.
	Schedules []GoogleAdSchedule
	// Editable reports whether the ad schedule change accepts this campaign.
	Editable bool
	// BidModifierAllowed is false on Demand Gen, whose intervals take no bid modifier.
	BidModifierAllowed bool
	// Added, Removed and Updated are, after a change, how many intervals were created, removed
	// and had their bid modifier changed.
	Added   int
	Removed int
	Updated int
}

// GoogleAdSchedulesChange is a requested ad schedule change: the full new list (empty serves
// around the clock).
type GoogleAdSchedulesChange struct {
	Schedules []GoogleAdSchedule
}
