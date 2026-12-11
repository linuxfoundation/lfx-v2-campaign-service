// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"encoding/json"
	"regexp"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// editionSlugYearRE is a year segment of a brief's event slug ("kubecon-europe-2027"), the edition
// key self-serve appends when it saves a brief (campaignEditionBriefSlug, lfx-self-serve#6657).
var editionSlugYearRE = regexp.MustCompile(`(?:^|-)((?:19|20)[0-9]{2})(?:-|$)`)

// editionTextYearRE is the first 19xx or 20xx year written in the event's dates ("23-26 March 2027").
var editionTextYearRE = regexp.MustCompile(`(?:^|[^0-9])((?:19|20)[0-9]{2})(?:[^0-9]|$)`)

// briefEditionYear is the year of the event edition a brief is about, for the LinkedIn group and
// campaign names (#721, linkedin.CampaignInput.EditionYear) and, since #731, the Microsoft Ads and X
// campaign names (microsoft.CampaignInput.EditionYear, twitter.CampaignInput.EditionYear): the year segment of the stored brief's
// event slug first, which self-serve keys each edition's brief by, else the first year in the
// event details' `dates`. "" when neither names one; the names then carry no year, and the brief id
// in the group name still keeps editions apart. Read from the stored brief only, so a retry of the
// same create composes the same names.
func briefEditionYear(brief *model.CampaignBrief) string {
	if m := editionSlugYearRE.FindStringSubmatch(brief.EventSlug); m != nil {
		return m[1]
	}
	if len(brief.EventDetails) == 0 {
		return ""
	}
	var details struct {
		Dates string `json:"dates"`
	}
	// A blob of another shape names no dates; decodeBriefFields reads the same blob leniently.
	if err := json.Unmarshal(brief.EventDetails, &details); err != nil {
		return ""
	}
	if m := editionTextYearRE.FindStringSubmatch(details.Dates); m != nil {
		return m[1]
	}
	return ""
}
