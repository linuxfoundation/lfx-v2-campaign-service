// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"regexp"
	"slices"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// Phone call ads (#1226): metaConfig.callPhoneNumber on the leads objective makes ads whose button calls
// that number. Meta's pages, read 2026-12-29:
//
//   - Call Ads (https://developers.facebook.com/documentation/ads-commerce/marketing-api/call-ads): the ad
//     set and creative below, an audience of 18 or older, and a number from the audience's country.
//   - https://www.facebook.com/business/ads/ad-objectives/lead-generation/lead-ads-with-calling: mobile
//     only, on Facebook Feed, Marketplace, Reels and video feeds, and Instagram Feed and Stories.
//
// PHONE_CALL is missing from the destination_type list of Meta's ad set reference, and the Call Ads page
// lists bid_amount as required where that reference does not. Not verified against a live ad account.
const (
	// FieldCallPhoneNumber is the metaConfig field.
	FieldCallPhoneNumber = "callPhoneNumber"
	// DestinationPhoneCall is the ad set `destination_type` of a phone call ad.
	DestinationPhoneCall = "PHONE_CALL"
	// OptimizationQualityCall delivers to people likely to call and stay on the line.
	OptimizationQualityCall = "QUALITY_CALL"

	callToActionCallNow = "CALL_NOW"
	deviceMobile        = "mobile"
)

// callObjectiveParams are the Meta parameters of the leads objective with a phone number.
var callObjectiveParams = ObjectiveParams{
	CampaignObjective:  "OUTCOME_LEADS",
	OptimizationGoal:   OptimizationQualityCall,
	PromotedObjectType: PromotedObjectPageID,
}

// callPhoneNumberRE is a number in E.164 form: a plus sign, the country code and up to 15 digits in all.
var callPhoneNumberRE = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)

// NormalizeCallAd returns the number in.CallPhoneNumber names, "" for a blank value (no phone call ad).
// It refuses, before any request, a number that is not in E.164 form, one on another objective than
// leads or beside an input that makes another kind of ad, and a device or a placement Meta does not
// offer such ads for. The country is CheckCallCountry's.
func NormalizeCallAd(in CampaignInput) (string, error) {
	number := strings.TrimSpace(in.CallPhoneNumber)
	if number == "" {
		return "", nil
	}
	if obj := defaultObjective(strings.ToLower(strings.TrimSpace(in.Objective))); obj != "leads" {
		return "", callAdInvalid("applies only to the leads objective (objective is %s); omit it", domain.CallerValue(obj))
	}
	if !callPhoneNumberRE.MatchString(number) {
		return "", callAdInvalid("must be a phone number with its country code and no spaces or dashes, such as +14155550100")
	}
	format := strings.TrimSpace(in.Format)
	for _, r := range []struct {
		set  bool
		text string
	}{
		{format != "" && !strings.EqualFold(format, FormatSingle), "makes single image or video ads; omit format"},
		{in.DynamicCreative != nil, "cannot be combined with dynamicCreative; omit one of the two"},
		{len(in.AdSets) > 0, "cannot be combined with adSets: a number serves one country, so one ad set is enough"},
		{strings.TrimSpace(in.LeadFormID) != "", "cannot be combined with leadFormId; an ad either opens a form or calls, so remove one of the two"},
		{strings.TrimSpace(in.ConversionEvent) != "", "cannot be combined with conversionEvent; the campaign optimizes for calls, so remove one of the two"},
		{strings.TrimSpace(in.CustomConversionID) != "", "cannot be combined with customConversionId; the campaign optimizes for calls, so remove one of the two"},
		{strings.TrimSpace(in.OptimizationGoal) != "", "cannot be combined with optimizationGoal; the campaign optimizes for calls, so omit the goal"},
		{strings.TrimSpace(in.CallToAction) != "", "sets the ads' button to Call now; omit callToAction"},
		{in.BidCap != 0, "cannot be combined with manual bidding, which is a cost-per-link-click bid cap; use automatic bidding"},
		{slices.ContainsFunc(in.Variants, func(v AdVariant) bool { return StoryImageField(v) != "" }), "cannot be combined with a separate Stories image; omit one of the two"},
	} {
		if r.set {
			return "", callAdInvalid("%s", r.text)
		}
	}
	if err := checkCallPlacements(in.Placements); err != nil {
		return "", err
	}
	return number, checkCallAudience(in.Targeting)
}

func callAdInvalid(format string, args ...any) error {
	return creativeOptionInvalid(FieldCallPhoneNumber, format, args...)
}

// checkCallPlacements refuses a placement Meta does not list for phone call ads. Stories and Reels are
// accepted and narrowed by callPlacementTargeting.
func checkCallPlacements(p Placement) error {
	if p.Automatic {
		return callAdInvalid("cannot be combined with advantagePlacements: Meta shows such ads only in some placements, so choose them in placements")
	}
	field := ""
	if deref(p.AudienceNetwork) {
		field = "AudienceNetwork"
	}
	for _, m := range p.list() {
		if deref(m.value) && m.field != "FacebookMarketplace" && m.field != "FacebookVideoFeeds" {
			field = m.field
		}
	}
	if field != "" {
		return callAdInvalid("cannot be combined with placements.%s: Meta shows such ads only in Facebook Feed, Marketplace, Reels and video feeds, and in Instagram Feed and Stories", field)
	}
	return nil
}

// checkCallAudience refuses a desktop device. The age Meta requires, 18, is already the lowest any
// targeting takes (MinTargetAge). t is as the caller sent it: naming
// both devices is dropped by NormalizeAudienceTargeting, but it asks for desktop too.
func checkCallAudience(t *AudienceTargeting) error {
	if t == nil {
		return nil
	}
	for _, d := range t.DevicePlatforms {
		if !strings.EqualFold(strings.TrimSpace(d), deviceMobile) {
			return callAdInvalid("works on phones only; omit targeting.devicePlatforms or set it to [%q]", deviceMobile)
		}
	}
	return nil
}

// CheckCallTargets is the part of the country rule that needs no request: the whole countries the ad set
// targets. A target smaller than a country is checked once Meta has named its country.
func CheckCallTargets(number string, geoTargets []string, targeting *AudienceTargeting) error {
	if number == "" {
		return nil
	}
	countries, _, _, err := resolveGeoCountries(geoTargets, targeting)
	if err != nil {
		return err
	}
	if len(countries) == 0 {
		return nil
	}
	return checkCallCountry(number, countries)
}

// checkCallCountry refuses a number that is not from the one country the ad set targets. countries may
// name one more than once. "" passes.
func checkCallCountry(number string, countries []string) error {
	if number == "" {
		return nil
	}
	countries = slices.Compact(slices.Sorted(slices.Values(countries)))
	if len(countries) != 1 {
		return callAdInvalid("needs exactly one target country, the one the number is from; this campaign targets %d", len(countries))
	}
	if !slices.Contains(callCountries(number), countries[0]) {
		return callAdInvalid("is not a phone number of the target country %s; Meta needs both to be the same country", countries[0])
	}
	return nil
}

// callTargeting is the ad set's audience with the device Meta requires. audience must be
// NormalizeAudienceTargeting's output for a targeting checkCallAudience accepted; it is not changed.
func callTargeting(audience *AudienceTargeting) *AudienceTargeting {
	out := AudienceTargeting{}
	if audience != nil {
		out = *audience
	}
	out.DevicePlatforms = []string{deviceMobile}
	return &out
}

// callPlacementTargeting removes from placements (buildPlacementTargeting's output) the positions Meta
// does not list for phone call ads: Facebook Stories, which the Stories placement adds beside Instagram
// Stories, and Instagram Reels, which the Reels placement adds beside Facebook Reels.
func callPlacementTargeting(placements map[string]any) {
	platforms, _ := placements["publisher_platforms"].([]string)
	for _, r := range []struct{ platform, key, position string }{
		{platformFacebook, "facebook_positions", "story"},
		{platformInstagram, "instagram_positions", "reels"},
	} {
		positions, ok := placements[r.key].([]string)
		if !ok {
			continue
		}
		kept := slices.DeleteFunc(slices.Clone(positions), func(p string) bool { return p == r.position })
		if len(kept) > 0 {
			placements[r.key] = kept
			continue
		}
		delete(placements, r.key)
		platforms = slices.DeleteFunc(slices.Clone(platforms), func(p string) bool { return p == r.platform })
	}
	placements["publisher_platforms"] = platforms
}

// withCallButton makes an object_story_spec's button call number. An image ad's link stays the tracked
// registration URL; a video ad has no other link, so it carries none.
func withCallButton(spec map[string]any, number string) {
	for _, key := range []string{"link_data", "video_data"} {
		if data, ok := spec[key].(map[string]any); ok {
			data["call_to_action"] = map[string]any{"type": callToActionCallNow, "value": map[string]any{"link": "tel:" + number}}
		}
	}
}
