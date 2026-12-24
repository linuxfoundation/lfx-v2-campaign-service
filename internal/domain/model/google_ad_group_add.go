// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import (
	"encoding/json"
	"strings"
)

// GoogleResultAdGroupsKey is the campaign Result key listing the ad groups this service created
// (googleads.CampaignResult.AdGroups).
const GoogleResultAdGroupsKey = "adGroups"

// GoogleSearchAdSpec is one responsive search ad of an added ad group (C17 step 3, #1116).
type GoogleSearchAdSpec struct {
	Headlines    []string
	Descriptions []string
	Path1        string
	Path2        string
}

// GoogleSearchAdGroupAdd is a requested ad group for a live Search campaign. Keywords use the
// platform-neutral match types (Exact, Phrase, Broad).
type GoogleSearchAdGroupAdd struct {
	Name     string
	CPCBid   float64
	Keywords []KeywordAddition
	Ads      []GoogleSearchAdSpec
}

// GoogleAdGroupAddResult is an added ad group: Group is its googleads.AdGroupResult as JSON, the
// entry the campaign Result's adGroups list records.
type GoogleAdGroupAddResult struct {
	AdGroupID          string
	Name               string
	AdIDs              []string
	KeywordCriteriaIDs []string
	FinalURL           string
	Steps              []string
	Group              json.RawMessage
}

// GoogleResultRecordsAdGroup reports whether the Result's adGroups list records adGroupID.
func GoogleResultRecordsAdGroup(result json.RawMessage, adGroupID string) bool {
	var v struct {
		AdGroups []struct {
			ID string `json:"id"`
		} `json:"adGroups"`
	}
	if adGroupID == "" || len(result) == 0 || json.Unmarshal(result, &v) != nil {
		return false
	}
	for _, g := range v.AdGroups {
		if strings.TrimSpace(g.ID) == adGroupID {
			return true
		}
	}
	return false
}

// WithGoogleAddedAdGroup returns result with group appended to its adGroups list (unless that
// list already records adGroupID) and adGroupID on the deliberate-pause record, so a campaign
// resume leaves the new group PAUSED until its own resume. Every other key is preserved verbatim.
func WithGoogleAddedAdGroup(result json.RawMessage, adGroupID string, group json.RawMessage) (json.RawMessage, error) {
	fields := map[string]json.RawMessage{}
	if len(result) > 0 {
		if err := json.Unmarshal(result, &fields); err != nil || fields == nil {
			return nil, ErrMetaResultNotObject
		}
	}
	if !GoogleResultRecordsAdGroup(result, adGroupID) {
		var groups []json.RawMessage
		if raw, ok := fields[GoogleResultAdGroupsKey]; ok && json.Unmarshal(raw, &groups) != nil {
			return nil, ErrMetaResultNotObject
		}
		groups = append(groups, group)
		raw, err := json.Marshal(groups)
		if err != nil {
			return nil, err
		}
		fields[GoogleResultAdGroupsKey] = raw
	}
	merged, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	return WithGoogleUserPausedAdGroup(merged, adGroupID, true)
}
