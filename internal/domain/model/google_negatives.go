// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

// GoogleNegativeKeyword is one campaign-level negative keyword criterion of a Google Ads campaign
// (G29, #955). MatchType is the platform-neutral spelling: Exact, Phrase or Broad.
type GoogleNegativeKeyword struct {
	CriterionID string
	Text        string
	MatchType   string
}

// GoogleSharedNegativeList is one shared negative keyword list attached to a Google Ads campaign.
type GoogleSharedNegativeList struct {
	ResourceName string
	ID           string
	Name         string
}

// GoogleCampaignNegatives is the live read of a Google Ads campaign's negatives (G29, #955).
type GoogleCampaignNegatives struct {
	CampaignID          string
	PlatformCampaignID  string
	NegativeKeywords    []GoogleNegativeKeyword
	SharedNegativeLists []GoogleSharedNegativeList
}

// Shared negative list change actions (G29, #955).
const (
	SharedNegativeListAttach = "attach"
	SharedNegativeListDetach = "detach"
)

// GoogleNegativeEditOutcome is the outcome of one requested removal, attach or detach. ID is the
// criterion id of a removal or the shared set resource name of an attach or detach; Action is set
// on attach and detach only. Outcome and ErrorCode use the keyword levers' vocabulary
// (KeywordOutcome*, KeywordTargetingErr*).
type GoogleNegativeEditOutcome struct {
	ID        string
	Action    string
	Outcome   string
	ErrorCode string
}
