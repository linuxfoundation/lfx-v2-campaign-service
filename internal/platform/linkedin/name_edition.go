// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"regexp"
	"strings"
)

// briefShortIDLen is how much of the brief id a campaign group name carries (#721): twelve hex
// characters (48 bits), the length #697 chose for Google's names (googleAdsShortIDLen), enough to
// keep two briefs' groups apart in one ad account.
const briefShortIDLen = 12

// editionYearRE is a year an event name or edition can carry: 19xx or 20xx, as a whole word.
var editionYearRE = regexp.MustCompile(`(?:^|[^0-9])(?:19|20)[0-9]{2}(?:[^0-9]|$)`)

// validEditionYearRE is the whole of an EditionYear the names accept.
var validEditionYearRE = regexp.MustCompile(`^(?:19|20)[0-9]{2}$`)

// editionEventName is the Event segment of the group and campaign names (#721): the event name with
// the edition year appended, unless the name already names a year ("KubeCon Europe 2027") or the
// year is unknown or not a 19xx/20xx year. eventName arrives trimmed and pipe-stripped from
// CreateCampaign; year is trimmed here, and being digits only it cannot add a segment.
func editionEventName(eventName, year string) string {
	year = strings.TrimSpace(year)
	if !validEditionYearRE.MatchString(year) || editionYearRE.MatchString(eventName) {
		return eventName
	}
	return eventName + " " + year
}

// briefShortID is the brief id's first briefShortIDLen hex characters, lower-cased without its
// hyphens, as googleAdsNameSuffix shortens it; "" when the id holds anything but hex and hyphens,
// so a malformed id never reaches a name (the dispatcher passes the stored brief's UUID).
func briefShortID(briefID string) string {
	short := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(briefID), "-", ""))
	for _, r := range short {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return ""
		}
	}
	if len(short) > briefShortIDLen {
		short = short[:briefShortIDLen]
	}
	return short
}

// campaignGroupName is the campaign group's name, the key findOrCreateCampaignGroup finds it by:
// "Events | <event> | <project>", and since #721 "Events | <event [year]> | <project> | <brief id>"
// for a create that names its brief. The brief id makes the group one edition's own, so the
// group-scoped campaign lookup (findCampaignByNameInGroup) can never return another edition's
// campaign, and a retry of the same brief composes the same name and finds its own group. Without a
// brief id (a caller predating #721) the name is the earlier one, byte for byte apart from the
// edition year.
func campaignGroupName(eventName, project string, in CampaignInput) string {
	name := "Events | " + editionEventName(eventName, in.EditionYear) + " | " + project
	if short := briefShortID(in.BriefID); short != "" {
		name += " | " + short
	}
	return name
}
