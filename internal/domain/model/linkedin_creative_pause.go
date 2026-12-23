// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import (
	"encoding/json"
	"slices"
)

// LinkedInResultUserPausedCreativesKey is the key, in a LinkedIn campaign row's Result blob, that
// lists the creatives (numeric ids) an operator paused DELIBERATELY through
// toggle-linkedin-creative-status (cs#982), as Reddit's userPausedAdIds does. It is not a
// linkedin.CampaignResult field. A campaign ACTIVATE (toggle-campaign-status) leaves each of them
// PAUSED instead of cascading ACTIVE onto it, after reading LinkedIn to prove it is not serving.
// It is written before a pause is sent, withdrawn when that pause definitely changed nothing, and
// cleared only by a CONFIRMED resume through the same lever. A re-dispatch writes a fresh Result,
// and with it fresh creatives, so a record cannot outlive the creatives it names.
const LinkedInResultUserPausedCreativesKey = "userPausedCreativeIds"

// LinkedInCreativeStatusResult is a toggle-linkedin-creative-status outcome that is not a definite
// failure. Outcome is MetaAdSetApplied ("APPLIED") or MetaAdSetAlreadyInState
// ("ALREADY_IN_STATE"); an unknown outcome travels as an error.
type LinkedInCreativeStatusResult struct {
	CreativeID     string
	PreviousStatus string
	Outcome        string
}

// LinkedInUserPausedCreativeIDs is the list of creatives a deliberate pause is on record for, or
// nil. A Result that is not an object, or whose list is not an array of strings, records none.
func LinkedInUserPausedCreativeIDs(result json.RawMessage) []string {
	var v struct {
		IDs []string `json:"userPausedCreativeIds"`
	}
	if len(result) == 0 || json.Unmarshal(result, &v) != nil {
		return nil
	}
	return v.IDs
}

// LinkedInCreativeHeldPaused reports whether a deliberate pause of creativeID is on record.
func LinkedInCreativeHeldPaused(result json.RawMessage, creativeID string) bool {
	return creativeID != "" && slices.Contains(LinkedInUserPausedCreativeIDs(result), creativeID)
}

// WithLinkedInUserPausedCreative returns result with creativeID added to (paused) or removed from
// (!paused) the deliberate-pause record, every other key preserved verbatim.
func WithLinkedInUserPausedCreative(result json.RawMessage, creativeID string, paused bool) (json.RawMessage, error) {
	return withPausedIDList(result, LinkedInResultUserPausedCreativesKey, creativeID, paused)
}
