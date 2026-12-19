// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import (
	"encoding/json"
	"errors"
	"slices"
)

// A Reddit campaign row's Result blob is the create path's reddit.CampaignResult (camelCase JSON
// tags). Two keys that are NOT CampaignResult fields record DELIBERATE pauses made through the
// per-entity levers (cs#900), exactly as Meta's UserPausedAdSetID / UserPausedAdIDs do:
//
//   - RedditResultUserPausedAdGroupsKey lists the recorded ad groups an operator paused through
//     toggle-reddit-ad-group-status;
//   - RedditResultUserPausedAdsKey lists the recorded ads paused through toggle-reddit-ad-status.
//
// A campaign ACTIVATE (toggle-campaign-status) leaves each of them PAUSED instead of cascading
// ACTIVE onto it, after reading Reddit to prove it is paused. Each is written before a pause is
// sent, withdrawn when that pause definitely changed nothing, and cleared only by a CONFIRMED
// resume through the same lever. A re-dispatch writes a fresh Result, and with it fresh ad groups
// and ads, so a record cannot outlive the entities it names.
const (
	RedditResultUserPausedAdGroupsKey = "userPausedAdGroupIds"
	RedditResultUserPausedAdsKey      = "userPausedAdIds"
)

// Reddit per-entity lever kinds (cs#900).
const (
	RedditEntityAdGroup = "ad_group"
	RedditEntityAd      = "ad"
)

// RedditEntityStatusResult is a toggle-reddit-ad-group-status / toggle-reddit-ad-status outcome
// that is not a definite failure. Outcome is MetaAdSetApplied ("APPLIED") or
// MetaAdSetAlreadyInState ("ALREADY_IN_STATE"); an unknown outcome travels as an error.
type RedditEntityStatusResult struct {
	ID             string
	PreviousStatus string
	Outcome        string
}

type redditPauseView struct {
	UserPausedAdGroupIDs []string `json:"userPausedAdGroupIds"`
	UserPausedAdIDs      []string `json:"userPausedAdIds"`
}

func decodeRedditPauseView(result json.RawMessage) redditPauseView {
	var v redditPauseView
	if len(result) == 0 || json.Unmarshal(result, &v) != nil {
		return redditPauseView{}
	}
	return v
}

// RedditUserPausedAdGroupIDs is the list of ad groups a deliberate pause is on record for, or nil.
func RedditUserPausedAdGroupIDs(result json.RawMessage) []string {
	return decodeRedditPauseView(result).UserPausedAdGroupIDs
}

// RedditUserPausedAdIDs is the list of ads a deliberate pause is on record for, or nil.
func RedditUserPausedAdIDs(result json.RawMessage) []string {
	return decodeRedditPauseView(result).UserPausedAdIDs
}

// RedditEntityHeldPaused reports whether a deliberate pause of the kind's id is on record.
func RedditEntityHeldPaused(result json.RawMessage, kind, id string) bool {
	if id == "" {
		return false
	}
	switch kind {
	case RedditEntityAdGroup:
		return slices.Contains(RedditUserPausedAdGroupIDs(result), id)
	case RedditEntityAd:
		return slices.Contains(RedditUserPausedAdIDs(result), id)
	}
	return false
}

// WithRedditUserPausedEntity returns result with id added to (paused) or removed from (!paused) the
// kind's deliberate-pause record, every other key preserved verbatim. An unknown kind is an error.
func WithRedditUserPausedEntity(result json.RawMessage, kind, id string, paused bool) (json.RawMessage, error) {
	switch kind {
	case RedditEntityAdGroup:
		return withPausedIDList(result, RedditResultUserPausedAdGroupsKey, id, paused)
	case RedditEntityAd:
		return withPausedIDList(result, RedditResultUserPausedAdsKey, id, paused)
	}
	return nil, errUnknownRedditEntityKind
}

var errUnknownRedditEntityKind = errors.New("unknown reddit entity kind")
