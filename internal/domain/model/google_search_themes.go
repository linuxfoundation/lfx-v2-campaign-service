// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

// GoogleSearchThemeAssetGroup is one Performance Max asset group and its search themes as Google
// reports them (C20 / G33, #1076).
type GoogleSearchThemeAssetGroup struct {
	// ID, Name and Status are the asset group's (Status is ENABLED or PAUSED).
	ID     string
	Name   string
	Status string
	// Themes are the search theme texts, sorted. Never nil.
	Themes []string
	// AudienceSignals is how many audience signals the group holds; never changed here.
	AudienceSignals int
}

// GoogleSearchThemes is a Performance Max campaign's asset groups and their search themes.
type GoogleSearchThemes struct {
	// ChannelType is Google's advertising_channel_type.
	ChannelType string
	// Editable reports whether the search theme change accepts this campaign.
	Editable bool
	// AssetGroups are the campaign's asset groups that are not REMOVED, sorted by id. Never nil.
	AssetGroups []GoogleSearchThemeAssetGroup
}

// GoogleSearchThemesChange is a requested search theme change on one asset group: the full new
// theme list (empty removes every theme).
type GoogleSearchThemesChange struct {
	AssetGroupID string
	Themes       []string
}

// GoogleSearchThemesResult is one asset group after a change, read back, with how many themes
// were created and removed.
type GoogleSearchThemesResult struct {
	AssetGroup GoogleSearchThemeAssetGroup
	Added      int
	Removed    int
}
