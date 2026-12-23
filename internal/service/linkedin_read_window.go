// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"fmt"
	"time"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// linkedInRangeMaxMonthsBack is how far back a custom range may start (#984). LinkedIn keeps daily
// data for 6 months, and with timeGranularity=ALL "if either the start or end date of a request
// range is outside the 6-month daily retention period, the dates are automatically rounded to
// month boundaries, and the entire month's data is included in the response" (Ads Reporting,
// li-lms-2026-11). An older date would be answered for other days, so it is refused instead.
const linkedInRangeMaxMonthsBack = 6

// readRangeRules is what a platform accepts of a custom start_date..end_date range beyond the rules
// every platform shares.
type readRangeRules struct {
	// maxMonthsBack is how far back the range may start: after the same calendar day that many
	// months ago (monthsBefore).
	maxMonthsBack int
	// tooOld is the refusal for an older start; it has one %d, maxMonthsBack.
	tooOld string
	// oneDay allows a range whose start is its end.
	oneDay bool
	// order is the refusal for a start that is not before the end (after it, with oneDay).
	order string
}

// linkedInReadRange is LinkedIn's: its Analytics finder says dateRange.end "Must be after start time
// if it's present", so a one-day range is refused here rather than surfacing as LinkedIn's own 400
// (a 503).
var linkedInReadRange = readRangeRules{
	maxMonthsBack: linkedInRangeMaxMonthsBack,
	tooOld:        "start_date must be within the last %d months: LinkedIn rounds an older date to its month, so it would report other days",
	order:         "start_date must be before end_date: LinkedIn needs the end after the start, so a range covers at least 2 days",
}

// metaReadRange is Meta's (#1009): time_range includes both dates, so one day is a range, and the
// Insights API refuses a start more than 37 months ago.
var metaReadRange = readRangeRules{
	maxMonthsBack: 37,
	tooOld:        "start_date must be within the last %d months: Meta keeps no older results",
	oneDay:        true,
	order:         "start_date must not be after end_date",
}

// resolveLinkedInReadWindow is resolveReadWindow with LinkedIn's range rules.
func resolveLinkedInReadWindow(days *int, startDate, endDate *string, defaultDays int, now time.Time) (model.ReadWindow, error) {
	return resolveReadWindow(days, startDate, endDate, defaultDays, now, linkedInReadRange)
}

// resolveReadWindow turns a per-campaign read's days, start_date and end_date into the window to
// read (#984). With neither date it is the trailing days (defaultDays when days is nil), bounded as
// before. With dates it is that range. Every refusal is a 400 before the platform is read: one date
// without the other, days that is not the number of days in the range, an end after today (UTC), or
// a start the platform's rules refuse.
func resolveReadWindow(days *int, startDate, endDate *string, defaultDays int, now time.Time, rules readRangeRules) (model.ReadWindow, error) {
	if startDate == nil && endDate == nil {
		d := defaultDays
		if days != nil {
			d = *days
		}
		// The design bounds it; re-checked so the window arithmetic never depends on one caller.
		if err := validateMonitorDays(d); err != nil {
			return model.ReadWindow{}, &briefs.BadRequestError{Code: "400", Message: domain.ErrMonitorDaysInvalid.Error()}
		}
		return model.TrailingDays(d), nil
	}
	bad := func(msg string) (model.ReadWindow, error) {
		return model.ReadWindow{}, &briefs.BadRequestError{Code: "400", Message: msg}
	}
	if startDate == nil || endDate == nil {
		return bad("start_date and end_date go together: send both, or neither for the trailing days")
	}
	// Goa's Format(FormatDate) has already checked the shape; parsed again so this never depends
	// on one caller.
	start, err := time.Parse(time.DateOnly, *startDate)
	if err != nil {
		return bad("start_date must be a date, YYYY-MM-DD")
	}
	end, err := time.Parse(time.DateOnly, *endDate)
	if err != nil {
		return bad("end_date must be a date, YYYY-MM-DD")
	}
	now = now.UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	switch {
	case start.After(end), !rules.oneDay && start.Equal(end):
		return bad(rules.order)
	case end.After(today):
		return bad("end_date must not be after today (UTC)")
	case !start.After(monthsBefore(today, rules.maxMonthsBack)):
		return bad(fmt.Sprintf(rules.tooOld, rules.maxMonthsBack))
	}
	window := model.DateRange(start, end)
	// days with dates is accepted only when it says the same thing (a generated client sends both
	// when given both); any other value is refused, never ignored.
	if days != nil && *days != window.Days {
		return bad(fmt.Sprintf("days, sent with start_date and end_date, must be the number of days in that range (%d); or leave it out", window.Days))
	}
	return window, nil
}

// monthsBefore is the same calendar day n months before day, clamped to the last day of that
// month: 6 months before 31 August is 28 February (29 in a leap year), not time.AddDate's 3 March.
func monthsBefore(day time.Time, n int) time.Time {
	first := time.Date(day.Year(), day.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, -n, 0)
	last := first.AddDate(0, 1, -1).Day()
	return first.AddDate(0, 0, min(day.Day(), last)-1)
}
