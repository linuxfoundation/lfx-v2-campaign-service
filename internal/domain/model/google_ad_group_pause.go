// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import (
	"encoding/json"
	"slices"
)

// GoogleResultUserPausedAdGroupsKey is the key, in a Google Ads campaign row's Result blob, that
// lists the ad groups an operator paused DELIBERATELY through toggle-google-ad-group-status (C17,
// #1111), as GoogleResultUserPausedAdsKey lists ads. It is not a googleads.CampaignResult field. A
// campaign ACTIVATE (toggle-campaign-status) leaves each of them PAUSED instead of cascading
// ENABLED onto it, after reading Google to prove it is not serving. It is written before a pause
// is sent, withdrawn when that pause definitely changed nothing, and cleared only by a CONFIRMED
// resume through the same lever. A re-dispatch writes a fresh Result, and with it fresh ad groups,
// so a record cannot outlive the groups it names. Reddit's rows use the same key for their own ad
// groups (RedditResultUserPausedAdGroupsKey); a row belongs to one platform, so they never meet.
const GoogleResultUserPausedAdGroupsKey = "userPausedAdGroupIds"

// GoogleAdGroupStatusResult is a toggle-google-ad-group-status outcome that is not a definite
// failure. Outcome is MetaAdSetApplied ("APPLIED") or MetaAdSetAlreadyInState
// ("ALREADY_IN_STATE"); an unknown outcome travels as an error.
type GoogleAdGroupStatusResult struct {
	AdGroupID string
	// PreviousStatus is the ad group's status the pre-write read observed (ENABLED or PAUSED).
	PreviousStatus string
	Outcome        string
	// CampaignStatus is the campaign's status the pre-write read observed (ENABLED or PAUSED).
	CampaignStatus string
	// EnabledAds counts the ads of this ad group Google reported ENABLED before the change.
	EnabledAds int
	// OtherEnabledAdGroups counts the OTHER ad groups of the campaign Google reported ENABLED.
	OtherEnabledAdGroups int
	// LeftWithoutActiveAdGroup is true when, after a pause, the campaign has no other ad group
	// that is ENABLED on Google or, while the campaign is PAUSED, that its next resume would
	// enable (a recorded group not held as paused). Always false on a resume.
	LeftWithoutActiveAdGroup bool
}

// GoogleUserPausedAdGroupIDs is the list of ad groups a deliberate pause is on record for, or nil.
// A Result that is not an object, or whose list is not an array of strings, records none.
func GoogleUserPausedAdGroupIDs(result json.RawMessage) []string {
	var v struct {
		IDs []string `json:"userPausedAdGroupIds"`
	}
	if len(result) == 0 || json.Unmarshal(result, &v) != nil {
		return nil
	}
	return v.IDs
}

// GoogleAdGroupHeldPaused reports whether a deliberate pause of the ad group is on record.
func GoogleAdGroupHeldPaused(result json.RawMessage, adGroupID string) bool {
	return adGroupID != "" && slices.Contains(GoogleUserPausedAdGroupIDs(result), adGroupID)
}

// WithGoogleUserPausedAdGroup returns result with the ad group added to (paused) or removed from
// (!paused) the deliberate-pause record, every other key preserved verbatim.
func WithGoogleUserPausedAdGroup(result json.RawMessage, adGroupID string, paused bool) (json.RawMessage, error) {
	return withPausedIDList(result, GoogleResultUserPausedAdGroupsKey, adGroupID, paused)
}
