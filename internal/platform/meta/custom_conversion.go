// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// NormalizeCustomConversion returns the custom conversion the ad set optimizes for
// (metaConfig.customConversionId, #1139), "" for a blank one. It refuses, before any request, one on an
// objective other than conversions and leads, a malformed id, and one beside an input that picks
// another goal: a pixel or its event, an Instant Form, or a manual link-click bid. CheckBoost refuses
// it on a boost.
func NormalizeCustomConversion(in CampaignInput) (string, error) {
	const field = "customConversionId"
	id := strings.TrimSpace(in.CustomConversionID)
	if id == "" {
		return "", nil
	}
	obj := defaultObjective(strings.ToLower(strings.TrimSpace(in.Objective)))
	if obj != "conversions" && obj != "leads" {
		return "", creativeOptionInvalid(field, "applies only to the conversions and leads objectives (objective is %s); omit it", domain.CallerValue(obj))
	}
	if !numericIDRE.MatchString(id) || len(id) > maxMetaIDDigits {
		return "", creativeOptionInvalid(field, "%s is not a Meta custom conversion id (a numeric string of at most %d digits)", domain.CallerValue(in.CustomConversionID), maxMetaIDDigits)
	}
	for _, r := range []struct {
		set  bool
		text string
	}{
		{strings.TrimSpace(in.PixelID) != "", "cannot be combined with pixelId; the custom conversion is sent on its own, so remove one of the two"},
		{strings.TrimSpace(in.ConversionEvent) != "", "cannot be combined with conversionEvent; an ad set optimizes for one conversion, so remove one of the two"},
		{strings.TrimSpace(in.LeadFormID) != "", "cannot be combined with leadFormId; a leads campaign collects leads on the website or in an Instant Form, so remove one of the two"},
		{in.BidCap != 0, "cannot be combined with manual bidding, which is a cost-per-link-click bid cap; use automatic bidding"},
	} {
		if r.set {
			return "", creativeOptionInvalid(field, "%s", r.text)
		}
	}
	return id, nil
}

// customConversionPromotedObject is the ad set's promoted_object for an id NormalizeCustomConversion
// accepted: the id alone. Meta's reference
// (https://developers.facebook.com/docs/marketing-api/reference/ad-promoted-object) lists
// custom_conversion_id but does not say what must accompany it. Two third parties report that the id
// alone works for OUTCOME_SALES and OUTCOME_LEADS, and that Meta refuses it beside pixel_id and
// custom_event_type (code 100, subcode 1885014):
//   - https://github.com/dziblo-music/agoraform/pull/166
//   - https://docs.zernio.com/platforms/meta-ads/conversion-campaigns
//
// Meta's docs do not confirm this, and it is not verified against a live ad account. An ad set is also
// reported to read back with pixel_id and custom_event_type OTHER added, so a read-back must not be
// compared with this exact shape.
func customConversionPromotedObject(id string) map[string]any {
	return map[string]any{"custom_conversion_id": id}
}

// CustomConversionActionType returns the Insights action_type that counts the custom conversion a
// create recorded (CampaignResult.CustomConversionID), or false when the id is malformed. Source:
// https://developers.facebook.com/docs/marketing-api/reference/ads-action-stats/
func CustomConversionActionType(id string) (string, bool) {
	if !numericIDRE.MatchString(id) || len(id) > maxMetaIDDigits {
		return "", false
	}
	return "offsite_conversion.custom." + id, true
}
