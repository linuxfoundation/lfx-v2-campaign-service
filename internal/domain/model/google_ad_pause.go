// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import (
	"encoding/json"
	"slices"
)

// GoogleResultUserPausedAdsKey is the key, in a Google Ads campaign row's Result blob, that lists
// the ads an operator paused DELIBERATELY through toggle-google-ad-status (C17, #1021), as
// LinkedIn's userPausedCreativeIds does. Each entry is the COMPOSITE "{adGroupId}~{adId}": a Google
// ad id addresses an ad only together with its ad group (the adGroupAd resource name). It is not a
// googleads.CampaignResult field. A campaign ACTIVATE (toggle-campaign-status) leaves each of them
// PAUSED instead of cascading ENABLED onto it, after reading Google to prove it is not serving. It
// is written before a pause is sent, withdrawn when that pause definitely changed nothing, and
// cleared only by a CONFIRMED resume through the same lever. A re-dispatch writes a fresh Result,
// and with it fresh ads, so a record cannot outlive the ads it names.
const GoogleResultUserPausedAdsKey = "userPausedAdGroupAdIds"

// GoogleAdKey is the composite an ad is recorded under: "{adGroupId}~{adId}".
func GoogleAdKey(adGroupID, adID string) string { return adGroupID + "~" + adID }

// GoogleAdStatusResult is a toggle-google-ad-status outcome that is not a definite failure.
// Outcome is MetaAdSetApplied ("APPLIED") or MetaAdSetAlreadyInState ("ALREADY_IN_STATE"); an
// unknown outcome travels as an error.
type GoogleAdStatusResult struct {
	AdGroupID string
	AdID      string
	// PreviousStatus is the ad's status the pre-write read observed (ENABLED or PAUSED).
	PreviousStatus string
	// AdGroupStatus is the ad group's status as the pre-write read observed it.
	AdGroupStatus string
	Outcome       string
	// OtherEnabledAds counts the OTHER ads of the same ad group Google reported ENABLED.
	OtherEnabledAds int
	// LeftWithoutActiveAd is true when, after the change, the ad group has no ad that is ENABLED
	// on Google or, while the campaign is PAUSED, that its next resume would enable (a recorded ad
	// not held as paused).
	LeftWithoutActiveAd bool
}

// GoogleCampaignAd is one ad of a Google Ads campaign as the list read reports it.
type GoogleCampaignAd struct {
	AdGroupID     string
	AdGroupName   string
	AdGroupStatus string
	AdID          string
	AdType        string
	Status        string
}

// GoogleCampaignAds is the list read's result: the campaign's ads, in ad group then ad order.
type GoogleCampaignAds struct {
	ChannelType string
	Ads         []GoogleCampaignAd
}

// GoogleUserPausedAdKeys is the list of ads ("{adGroupId}~{adId}") a deliberate pause is on record
// for, or nil. A Result that is not an object, or whose list is not an array of strings, records none.
func GoogleUserPausedAdKeys(result json.RawMessage) []string {
	var v struct {
		IDs []string `json:"userPausedAdGroupAdIds"`
	}
	if len(result) == 0 || json.Unmarshal(result, &v) != nil {
		return nil
	}
	return v.IDs
}

// GoogleAdHeldPaused reports whether a deliberate pause of the ad is on record.
func GoogleAdHeldPaused(result json.RawMessage, adGroupID, adID string) bool {
	return adGroupID != "" && adID != "" && slices.Contains(GoogleUserPausedAdKeys(result), GoogleAdKey(adGroupID, adID))
}

// WithGoogleUserPausedAd returns result with the ad added to (paused) or removed from (!paused) the
// deliberate-pause record, every other key preserved verbatim.
func WithGoogleUserPausedAd(result json.RawMessage, adGroupID, adID string, paused bool) (json.RawMessage, error) {
	return withPausedIDList(result, GoogleResultUserPausedAdsKey, GoogleAdKey(adGroupID, adID), paused)
}
