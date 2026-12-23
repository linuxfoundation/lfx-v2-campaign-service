// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import "fmt"

// Content suitability at create (G15): CampaignInput.ExcludedContentLabels become negative
// CONTENT_LABEL campaign criteria, one per label, sent in the campaign's targeting-criteria
// batch (createCampaignTargetingCriteria). Google's criteria reference lists a content label
// as a negative-only criterion at the campaign and customer levels.
//
// Display and Demand Gen only. Google's Performance Max criteria guide does not list content
// labels among the criteria a Performance Max campaign takes, Google's help center says new
// Video campaigns take content exclusions at the account level only, and a Search ad does not
// run beside the publisher content these labels describe. Every other channel is refused here,
// before the budget exists, rather than refused by Google after the campaign exists. Brand
// lists and placement lists for brand safety are not part of this (decision #548).

// contentLabelTypes is the vocabulary ExcludedContentLabels accepts: Google's
// ContentLabelTypeEnum (google/ads/googleads/v23/enums/content_label_type.proto; the same
// values at v26) minus
// UNSPECIFIED and UNKNOWN, which name no content, and minus the BRAND_SUITABILITY_* values,
// which Google's brand-suitability controls describe for YouTube content rather than as
// campaign exclusions; they stay out until a validateOnly probe shows a Display or Demand Gen
// campaign takes them. Keys are what a caller writes (the enum names), values what is sent.
var contentLabelTypes = map[string]string{
	"SEXUALLY_SUGGESTIVE":  "SEXUALLY_SUGGESTIVE",
	"BELOW_THE_FOLD":       "BELOW_THE_FOLD",
	"PARKED_DOMAIN":        "PARKED_DOMAIN",
	"JUVENILE":             "JUVENILE",
	"PROFANITY":            "PROFANITY",
	"TRAGEDY":              "TRAGEDY",
	"VIDEO":                "VIDEO",
	"VIDEO_RATING_DV_G":    "VIDEO_RATING_DV_G",
	"VIDEO_RATING_DV_PG":   "VIDEO_RATING_DV_PG",
	"VIDEO_RATING_DV_T":    "VIDEO_RATING_DV_T",
	"VIDEO_RATING_DV_MA":   "VIDEO_RATING_DV_MA",
	"VIDEO_NOT_YET_RATED":  "VIDEO_NOT_YET_RATED",
	"EMBEDDED_VIDEO":       "EMBEDDED_VIDEO",
	"LIVE_STREAMING_VIDEO": "LIVE_STREAMING_VIDEO",
	"SOCIAL_ISSUES":        "SOCIAL_ISSUES",
}

// contentLabelChoices lists contentLabelTypes for the refusal text.
const contentLabelChoices = "SEXUALLY_SUGGESTIVE, BELOW_THE_FOLD, PARKED_DOMAIN, JUVENILE, PROFANITY, TRAGEDY, " +
	"VIDEO, VIDEO_RATING_DV_G, VIDEO_RATING_DV_PG, VIDEO_RATING_DV_T, VIDEO_RATING_DV_MA, VIDEO_NOT_YET_RATED, " +
	"EMBEDDED_VIDEO, LIVE_STREAMING_VIDEO or SOCIAL_ISSUES"

// contentLabelInfo is a CampaignCriterion's contentLabel (ContentLabelInfo).
type contentLabelInfo struct {
	Type string `json:"type"`
}

// validateContentLabelExclusions resolves ExcludedContentLabels for the campaign kind: nil for
// none, so the criteria batch is the one sent before G15; refused on any channel but Display
// and Demand Gen, and for a label outside contentLabelTypes. Entries are trimmed and
// upper-cased, and repeats collapse, as validateEnumExclusions does for every enum list here.
func validateContentLabelExclusions(kind string, labels []string) ([]contentLabelInfo, error) {
	if len(labels) == 0 {
		return nil, nil
	}
	if kind != campaignKindDisplay && kind != campaignKindDemandGen {
		return nil, fmt.Errorf("google-ads: excludedContentLabels are not supported on %s (Google takes campaign-level content label exclusions on Display and Demand Gen campaigns); omit them", kind)
	}
	types, err := validateEnumExclusions("excluded content label", "excluded content labels", labels, contentLabelTypes, contentLabelChoices)
	if err != nil {
		return nil, err
	}
	out := make([]contentLabelInfo, len(types))
	for i, t := range types {
		out[i] = contentLabelInfo{Type: t}
	}
	return out, nil
}
