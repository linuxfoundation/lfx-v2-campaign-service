// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import (
	"slices"
	"time"
)

// The ad formats get-meta-ad-preview accepts (#1132): this service's names for the placements a Meta
// create can choose. The Meta client maps each to one of Meta's ad_format values.
const (
	MetaAdPreviewFacebookFeed        = "facebook_feed"
	MetaAdPreviewFacebookFeedDesktop = "facebook_feed_desktop"
	MetaAdPreviewFacebookStories     = "facebook_stories"
	MetaAdPreviewFacebookReels       = "facebook_reels"
	MetaAdPreviewInstagramFeed       = "instagram_feed"
	MetaAdPreviewInstagramStories    = "instagram_stories"
	MetaAdPreviewInstagramReels      = "instagram_reels"
)

// MetaAdPreviewFormats lists every accepted format, in the order messages name them.
func MetaAdPreviewFormats() []string {
	return []string{
		MetaAdPreviewFacebookFeed, MetaAdPreviewFacebookFeedDesktop, MetaAdPreviewFacebookStories, MetaAdPreviewFacebookReels,
		MetaAdPreviewInstagramFeed, MetaAdPreviewInstagramStories, MetaAdPreviewInstagramReels,
	}
}

// IsMetaAdPreviewFormat reports whether format is one of MetaAdPreviewFormats.
func IsMetaAdPreviewFormat(format string) bool {
	return slices.Contains(MetaAdPreviewFormats(), format)
}

// MetaAdDraft is an ad to preview before it exists (#1185): one variant of a create, without a video.
type MetaAdDraft struct {
	PrimaryText string
	Headline    string
	Description string
	// ImageAssetID is an image stored for the brief, blank for none.
	ImageAssetID string
	// CallToAction is blank for the create's default button.
	CallToAction string
	Format       string
}

// MetaAdPreview is Meta's preview of one ad in one format, read live. The ids are blank for a
// MetaAdDraft.
type MetaAdPreview struct {
	PlatformCampaignID string
	AdSetID            string
	AdID               string
	Format             string
	// URL is the preview iframe's address. It may grant access to the preview: it is never logged,
	// put in an error or persisted.
	URL string
	// Width and Height are the iframe's size in pixels, nil when Meta gave none that is usable.
	Width  *int
	Height *int
	ReadAt time.Time
}
