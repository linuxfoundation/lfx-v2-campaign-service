// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

// GoogleSitelink is one sitelink: its link text, optional two description lines and its
// destination (C19 / G32, #1069).
type GoogleSitelink struct {
	AssetID      string
	Text         string
	Description1 string
	Description2 string
	FinalURL     string
	Status       string
}

// GoogleCallout is one callout.
type GoogleCallout struct {
	AssetID string
	Text    string
	Status  string
}

// GoogleStructuredSnippet is one structured snippet: a header and its values.
type GoogleStructuredSnippet struct {
	AssetID string
	Header  string
	Values  []string
	Status  string
}

// GoogleCampaignAssets is a Google Ads campaign's campaign-level sitelinks, callouts and
// structured snippets as Google reports them (C19 / G32, #1069).
type GoogleCampaignAssets struct {
	// ChannelType is Google's advertising_channel_type (SEARCH, DISPLAY, ...).
	ChannelType string
	// The advertiser's links, by type. Never nil.
	Sitelinks          []GoogleSitelink
	Callouts           []GoogleCallout
	StructuredSnippets []GoogleStructuredSnippet
	// AutomaticLinks is how many links of these types Google created itself; never changed here.
	AutomaticLinks int
	// EditableTypes are the types the change accepts on this campaign (sitelinks, callouts,
	// structured_snippets), sorted. Never nil; empty when Editable is false.
	EditableTypes []string
	Editable      bool
	// Added and Removed are, after a change, how many links were created and removed.
	Added   int
	Removed int
}

// GoogleCampaignAssetsChange is a requested change: for each type named in Set, the full new
// list (an empty list removes every link of that type). A type not named is left as it is.
type GoogleCampaignAssetsChange struct {
	Set                map[string]bool
	Sitelinks          []GoogleSitelink
	Callouts           []string
	StructuredSnippets []GoogleStructuredSnippet
}
