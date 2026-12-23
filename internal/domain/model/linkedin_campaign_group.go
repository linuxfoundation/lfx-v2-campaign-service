// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

// LinkedInCampaignGroup is one campaign group of a LinkedIn ad account, as the
// linkedInConfig.campaignGroupId picker lists it (#1066). Status is LinkedIn's, verbatim (ACTIVE,
// PAUSED or DRAFT; no other is listed). StartMs and EndMs are the group's run schedule in epoch
// milliseconds; EndMs is nil for a group with no end.
type LinkedInCampaignGroup struct {
	ID      string
	URN     string
	Name    string
	Status  string
	StartMs *int64
	EndMs   *int64
}

// LinkedInCampaignGroups is the campaign group read: the ad account read and its groups.
type LinkedInCampaignGroups struct {
	AccountID string
	Groups    []LinkedInCampaignGroup
}
