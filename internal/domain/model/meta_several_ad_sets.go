// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import (
	"encoding/json"
	"slices"
)

// A Meta campaign created with several ad sets (#1161) records them in meta.CampaignResult.AdSets and
// leaves AdSetID empty, so a reader of the one ad set refuses such a row instead of using one of them.

// MetaResultUserPausedAdSetsKey lists the ad sets of a campaign with several that an operator
// deliberately paused. A campaign with one ad set keeps MetaResultUserPausedAdSetKey.
const MetaResultUserPausedAdSetsKey = "UserPausedAdSetIDs"

func (v metaPauseView) recordedAdSetIDs() []string {
	if v.AdSetID != "" {
		return []string{v.AdSetID}
	}
	var ids []string
	for _, s := range v.AdSets {
		if s.AdSetID != "" {
			ids = append(ids, s.AdSetID)
		}
	}
	return ids
}

// MetaRecordedAdSetIDs is every ad set the create recorded in result, in create order, or nil.
func MetaRecordedAdSetIDs(result json.RawMessage) []string {
	return decodeMetaPauseView(result).recordedAdSetIDs()
}

// MetaAdSetRecorded reports whether adSetID is one of the campaign's recorded ad sets.
func MetaAdSetRecorded(result json.RawMessage, adSetID string) bool {
	return adSetID != "" && slices.Contains(MetaRecordedAdSetIDs(result), adSetID)
}

// MetaHasSeveralAdSets reports whether the campaign was created with several ad sets, even when a
// failure left only one of them.
func MetaHasSeveralAdSets(result json.RawMessage) bool {
	v := decodeMetaPauseView(result)
	return v.AdSetID == "" && len(v.AdSets) > 0
}

// MetaAdSetPauseRecorded reports whether a deliberate pause of adSetID is on record.
func MetaAdSetPauseRecorded(result json.RawMessage, adSetID string) bool {
	v := decodeMetaPauseView(result)
	return adSetID != "" && (v.UserPausedAdSetID == adSetID || slices.Contains(v.UserPausedAdSetIDs, adSetID))
}

// WithMetaAdSetPause returns result with the deliberate pause of adSetID set or cleared, under the key
// this campaign's result uses.
func WithMetaAdSetPause(result json.RawMessage, adSetID string, paused bool) (json.RawMessage, error) {
	if MetaHasSeveralAdSets(result) {
		return withPausedIDList(result, MetaResultUserPausedAdSetsKey, adSetID, paused)
	}
	if !paused {
		adSetID = ""
	}
	return WithMetaUserPausedAdSet(result, adSetID)
}
