// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import "strings"

// DestinationWebsite is the ad set `destination_type` of a website leads campaign: the click goes to
// the ad's link.
const DestinationWebsite = "WEBSITE"

// websiteLeadObjectiveParams are the Meta parameters of the leads objective when the caller names a
// conversion event (#1134) or a custom conversion (#1139, custom_conversion.go). Sources, read 2026-12-24:
//   - https://developers.facebook.com/docs/marketing-api/reference/ad-campaign-group, the objective
//     mapping table: OUTCOME_LEADS with OFFSITE_CONVERSIONS takes a promoted object of pixel_id and
//     custom_event_type.
//   - https://developers.facebook.com/docs/marketing-api/adset/destination_type: WEBSITE is one of
//     OUTCOME_LEADS' destination types.
//   - https://developers.facebook.com/docs/marketing-api/bidding/overview/billing-events:
//     OFFSITE_CONVERSIONS is billed on IMPRESSIONS only.
//
// Not verified against a live ad account.
var websiteLeadObjectiveParams = ObjectiveParams{
	CampaignObjective:  "OUTCOME_LEADS",
	OptimizationGoal:   "OFFSITE_CONVERSIONS",
	PromotedObjectType: PromotedObjectPixelID,
}

// websiteLeadEvents are the events a website leads campaign may optimize for: conversionEvents
// without PURCHASE. Meta's developer pages do not list events per objective; they point to a help
// page (https://www.facebook.com/business/help/2035196646663270) that could not be read, so the list
// is not confirmed from Meta's own text.
var websiteLeadEvents = []string{"LEAD", "COMPLETE_REGISTRATION", "SUBMIT_APPLICATION", "SUBSCRIBE"}

// IsWebsiteLeads reports whether a create with these values (as the config carries them) is a website
// leads campaign: the leads objective with a conversion event or a custom conversion. Leads without
// either keeps its website-traffic mapping, or makes an Instant Form ad with a form.
func IsWebsiteLeads(objective, conversionEvent, customConversionID string) bool {
	return strings.ToLower(strings.TrimSpace(objective)) == "leads" &&
		(strings.TrimSpace(conversionEvent) != "" || strings.TrimSpace(customConversionID) != "")
}

// IsConversions reports whether objective (as the config carries it) is the conversions objective.
func IsConversions(objective string) bool {
	return strings.ToLower(strings.TrimSpace(objective)) == "conversions"
}

// CheckWebsiteLeads refuses a conversion event on the leads objective beside an Instant Form, or
// without a usable pixel. Any other create is not checked: a custom conversion has its own rules
// (NormalizeCustomConversion).
func CheckWebsiteLeads(objective, conversionEvent, pixelID, leadFormID string) error {
	if !IsWebsiteLeads(objective, conversionEvent, "") {
		return nil
	}
	if strings.TrimSpace(leadFormID) != "" {
		return creativeOptionInvalid("conversionEvent", "cannot be combined with leadFormId; a leads campaign collects leads on the website or in an Instant Form, so remove one of the two")
	}
	id := strings.TrimSpace(pixelID)
	if id == "" {
		return creativeOptionInvalid("conversionEvent", "needs pixelId on the leads objective, the numeric string id of the pixel that records the event")
	}
	if !numericIDRE.MatchString(id) || len(id) > maxMetaIDDigits {
		return creativeOptionInvalid("pixelId", "is not a Meta Pixel id (a numeric string of at most %d digits)", maxMetaIDDigits)
	}
	return nil
}

// websiteLeadPromotedObject is the ad set's promoted_object for a pixel CheckWebsiteLeads accepted
// and a normalized event, or for a normalized custom conversion.
func websiteLeadPromotedObject(pixelID, event, customConversionID string) map[string]any {
	if customConversionID != "" {
		return customConversionPromotedObject(customConversionID)
	}
	return map[string]any{"pixel_id": strings.TrimSpace(pixelID), "custom_event_type": event}
}
