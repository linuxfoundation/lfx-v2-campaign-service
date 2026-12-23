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

// resolveLinkedInReadWindow turns a per-campaign LinkedIn read's days, start_date and end_date
// into the window to read (#984). With neither date it is the trailing days (defaultDays when
// days is nil), bounded as before. With dates it is that UTC range. Every refusal is a 400
// before anything is read: one date without the other, dates together with days, a start after
// the end, an end after today (UTC), or a start that is not inside the last 6 months.
func resolveLinkedInReadWindow(days *int, startDate, endDate *string, defaultDays int, now time.Time) (model.ReadWindow, error) {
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
	if days != nil {
		return bad("send either days or start_date and end_date, not both")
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
	case start.After(end):
		return bad("start_date must not be after end_date")
	case end.After(today):
		return bad("end_date must not be after today (UTC)")
	case !start.After(today.AddDate(0, -linkedInRangeMaxMonthsBack, 0)):
		return bad(fmt.Sprintf("start_date must be within the last %d months: LinkedIn rounds an older date to its month, so it would report other days", linkedInRangeMaxMonthsBack))
	}
	return model.DateRange(start, end), nil
}
