// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package nameedition is the ONE rule for the edition year in the Event segment of the campaign
// names the ad-platform clients compose: LinkedIn since #721, Microsoft Ads and X since #731. The
// year joins the event name only when the name carries none, so "KubeCon Europe" becomes "KubeCon
// Europe 2027" and "KubeCon Europe 2027" stays as it is.
package nameedition

import (
	"regexp"
	"strings"
)

// yearInNameRE is a year an event name can carry: 19xx or 20xx, as a whole word.
var yearInNameRE = regexp.MustCompile(`(?:^|[^0-9])(?:19|20)[0-9]{2}(?:[^0-9]|$)`)

// validYearRE is the whole of an edition year EventName accepts.
var validYearRE = regexp.MustCompile(`^(?:19|20)[0-9]{2}$`)

// EventName is the Event segment of a campaign name: eventName with the edition year appended,
// unless eventName already names a year or year is not a 19xx/20xx year (an unknown edition
// leaves the name as it was). year is trimmed here, and being digits only it cannot add a
// segment; eventName arrives already cleaned of the name delimiter by the caller.
func EventName(eventName, year string) string {
	year = strings.TrimSpace(year)
	if !validYearRE.MatchString(year) || yearInNameRE.MatchString(eventName) {
		return eventName
	}
	return eventName + " " + year
}
