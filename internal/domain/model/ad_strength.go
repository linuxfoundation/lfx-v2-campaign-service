// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import "time"

// AdStrengthAd is Google's Ad Strength rating of one ad (#768). AdStrength is nil when the
// platform returned no rating: "not rated", which a caller must never show as POOR.
// ApprovalStatus and ReviewStatus are the ad's policy summary (#814), nil when not returned.
type AdStrengthAd struct {
	AdGroupID      string
	AdGroupName    string
	AdID           string
	AdType         string
	Status         string
	AdStrength     *string
	ActionItems    []string
	ApprovalStatus *string
	ReviewStatus   *string
}

// AdStrengthAssetGroup is the rating of one Performance Max asset group, which Google rates in
// place of an ad.
type AdStrengthAssetGroup struct {
	AssetGroupID   string
	AssetGroupName string
	Status         string
	AdStrength     *string
}

// CampaignAdStrength is a live, never-persisted read of one campaign's Ad Strength.
type CampaignAdStrength struct {
	CampaignID         string
	PlatformCampaignID string
	Platform           Provider
	ReadAt             time.Time
	Ads                []AdStrengthAd
	AssetGroups        []AdStrengthAssetGroup
	Truncated          bool
}
