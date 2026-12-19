// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import "time"

// Read states of one entry of list-reddit-campaign-entities (cs#911).
const (
	// RedditEntityReadOK: Reddit was read and reported the entity under the connection's ad
	// account, this campaign and (for an ad) an ad group the row records it in.
	RedditEntityReadOK = "read"
	// RedditEntityReadUnknown: the entity was not read, or the read failed, named no ad account
	// or reported a configured_status this service does not recognise. Its status is unknown.
	RedditEntityReadUnknown = "unknown"
	// RedditEntityReadConflict: Reddit reported the entity under another ad account, another or
	// no campaign, or (for an ad) another or no ad group: what its lever refuses with a 409.
	// Nothing Reddit reported about it is returned.
	RedditEntityReadConflict = "conflict"
)

// RedditEntityListEntry is one recorded ad group or ad of a Reddit campaign, as
// list-reddit-campaign-entities reports it (cs#911). Never persisted.
//
// ID, Kind, Targeting and DeliberatelyPaused come from the campaign row. Name and
// ConfiguredStatus are Reddit's and set only when ReadState is RedditEntityReadOK (Name also on an
// unknown entry whose only fault was an unrecognised status). ParentAdGroupID is the ad group the
// row records an ad in, else the one Reddit reports once it is proven to be a recorded one. Reason
// is a fixed sentence, set on every entry that is not RedditEntityReadOK. Err is the failed read
// behind an unknown or conflict entry, if any: for the service's log line only, never rendered.
type RedditEntityListEntry struct {
	ID                 string
	Kind               string
	Name               string
	ParentAdGroupID    string
	Targeting          string
	ReadState          string
	ConfiguredStatus   string
	DeliberatelyPaused bool
	Reason             string
	Err                error
}

// RedditCampaignEntities is the read of a Reddit campaign's recorded ad groups and ads (cs#911).
// Entities is empty, with Reason set, when the row records none (an adopted campaign). Truncated
// reports a row recording more entities than one read covers; the excess is not listed.
type RedditCampaignEntities struct {
	PlatformCampaignID string
	ReadAt             time.Time
	Entities           []RedditEntityListEntry
	Truncated          bool
	Reason             string
}
