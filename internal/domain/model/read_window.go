// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import "time"

// ReadWindow is the days a per-campaign performance read covers (#984): either the trailing Days
// ending today (UTC), or, when Start is set, the explicit calendar days Start..End, both
// inclusive, with Days their count. The dates are held as UTC midnights; whose day each one is, UTC's
// or the ad account's time zone's, is the platform's (Meta reads them in the account's). The service builds it already validated.
type ReadWindow struct {
	Days  int
	Start time.Time
	End   time.Time
}

// TrailingDays is the window of the last days UTC days, today included.
func TrailingDays(days int) ReadWindow {
	return ReadWindow{Days: days}
}

// DateRange is the window of the calendar days start..end, both inclusive. Times of day are
// dropped; Days is the number of days in the range.
func DateRange(start, end time.Time) ReadWindow {
	s := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, time.UTC)
	e := time.Date(end.Year(), end.Month(), end.Day(), 0, 0, 0, 0, time.UTC)
	return ReadWindow{Days: int(e.Sub(s).Hours()/24) + 1, Start: s, End: e}
}

// Custom reports whether the window names explicit dates rather than trailing days.
func (w ReadWindow) Custom() bool {
	return !w.Start.IsZero()
}
