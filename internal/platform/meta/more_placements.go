// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"encoding/json"
	"strings"
)

// The remaining manual placements (#1145), and the rules of Meta's Placement Targeting reference:
// https://developers.facebook.com/docs/marketing-api/audiences/reference/placement-targeting/
// Only what that page says is invalid is refused. A combination it does not describe is left to Meta.

// MorePlacements are the placements behind META_MORE_PLACEMENTS_ENABLED. All are off by default. The
// JSON keys are the field names, like Placement's; omitempty keeps the snapshot of a config without
// them as it was.
type MorePlacements struct {
	FacebookRightColumn   *bool `json:",omitempty"`
	FacebookMarketplace   *bool `json:",omitempty"`
	FacebookVideoFeeds    *bool `json:",omitempty"`
	FacebookSearch        *bool `json:",omitempty"`
	FacebookInstreamVideo *bool `json:",omitempty"`
	FacebookReelsOverlay  *bool `json:",omitempty"`
	FacebookProfileFeed   *bool `json:",omitempty"`
	FacebookNotification  *bool `json:",omitempty"`
	InstagramExplore      *bool `json:",omitempty"`
	InstagramExploreHome  *bool `json:",omitempty"`
	InstagramProfileFeed  *bool `json:",omitempty"`
	InstagramSearch       *bool `json:",omitempty"`
	InstagramProfileReels *bool `json:",omitempty"`
	ThreadsFeed           *bool `json:",omitempty"`
}

const (
	platformFacebook    = "facebook"
	positionRightColumn = "right_hand_column"
	platformInstagram   = "instagram"
	platformThreads     = "threads"
	positionExplore     = "explore"
)

// morePlacement is one of MorePlacements as Meta names it. needsFeed marks the ones Meta accepts only
// with Facebook feed.
type morePlacement struct {
	field, platform, position string
	needsFeed                 bool
	value                     *bool
}

// list is every placement of m, in the order they are sent.
func (m MorePlacements) list() []morePlacement {
	return []morePlacement{
		{"FacebookRightColumn", platformFacebook, positionRightColumn, false, m.FacebookRightColumn},
		{"FacebookMarketplace", platformFacebook, "marketplace", true, m.FacebookMarketplace},
		{"FacebookVideoFeeds", platformFacebook, "video_feeds", false, m.FacebookVideoFeeds},
		{"FacebookSearch", platformFacebook, "search", true, m.FacebookSearch},
		// Meta also accepts in-stream without feed in eight countries for two of its older objectives.
		// That is not modelled: feed is always asked for.
		{"FacebookInstreamVideo", platformFacebook, "instream_video", true, m.FacebookInstreamVideo},
		{"FacebookReelsOverlay", platformFacebook, "facebook_reels_overlay", false, m.FacebookReelsOverlay},
		{"FacebookProfileFeed", platformFacebook, "profile_feed", true, m.FacebookProfileFeed},
		{"FacebookNotification", platformFacebook, "notification", true, m.FacebookNotification},
		{"InstagramExplore", platformInstagram, positionExplore, false, m.InstagramExplore},
		{"InstagramExploreHome", platformInstagram, "explore_home", false, m.InstagramExploreHome},
		{"InstagramProfileFeed", platformInstagram, "profile_feed", false, m.InstagramProfileFeed},
		{"InstagramSearch", platformInstagram, "ig_search", false, m.InstagramSearch},
		{"InstagramProfileReels", platformInstagram, "profile_reels", false, m.InstagramProfileReels},
		{"ThreadsFeed", platformThreads, "threads_stream", false, m.ThreadsFeed},
	}
}

// Named returns the first placement of m that is set, on or off, or "".
func (m MorePlacements) Named() string {
	for _, p := range m.list() {
		if p.value != nil {
			return p.field
		}
	}
	return ""
}

// on reports whether one of m's placements on platform is on.
func (m MorePlacements) on(platform string) bool {
	for _, p := range m.list() {
		if p.platform == platform && deref(p.value) {
			return true
		}
	}
	return false
}

// usesFacebook reports whether pl, with the defaults applied, has a Facebook position. Stories and
// Reels each include one.
func usesFacebook(pl Placement) bool {
	return deref(pl.FacebookFeed) || deref(pl.Stories) || deref(pl.Reels) || pl.on(platformFacebook)
}

// CheckPlacements refuses a set of placements Meta does not accept, whatever the ad: the Instagram Explore
// feed, which Meta removed in v26.0 (#1223; Explore home stays), Audience Network alone, a Facebook placement that needs Facebook feed without it, and Threads without Instagram feed.
// The defaults are applied first, so a feed counts as on unless it is turned off.
func CheckPlacements(p Placement) error {
	if p.Automatic {
		return nil
	}
	pl := mergePlacements(p)
	if deref(pl.InstagramExplore) {
		return creativeOptionInvalid("placements.InstagramExplore", "Meta removed the Instagram Explore feed placement; leave it out")
	}
	if deref(pl.AudienceNetwork) && !usesFacebook(pl) && !UsesInstagram(p) && !pl.on(platformThreads) {
		return creativeOptionInvalid("placements.AudienceNetwork", "Meta does not accept Audience Network as the only placement; turn on another one, such as FacebookFeed")
	}
	for _, m := range pl.list() {
		if m.needsFeed && deref(m.value) && !deref(pl.FacebookFeed) {
			return creativeOptionInvalid("placements."+m.field, "Meta accepts it only together with Facebook feed; turn FacebookFeed on or %s off", m.field)
		}
	}
	if deref(pl.ThreadsFeed) && !deref(pl.InstagramFeed) {
		return creativeOptionInvalid("placements.ThreadsFeed", "Meta accepts it only together with Instagram feed; turn InstagramFeed on or ThreadsFeed off")
	}
	return nil
}

// CheckPlacementObjective refuses a placement on an objective Meta does not offer it for. Meta's page
// uses the older objective names. Traffic, and leads without a form or an event, are TRAFFIC;
// conversions is CONVERSIONS. Website leads (#1134) have no clear older name, so they are left to Meta.
func CheckPlacementObjective(p Placement, objective, leadFormID string) error {
	objective = defaultObjective(strings.ToLower(strings.TrimSpace(objective)))
	if deref(p.FacebookRightColumn) &&
		(objective == "awareness" || objective == "engagement" || (objective == "leads" && strings.TrimSpace(leadFormID) != "")) {
		return creativeOptionInvalid("placements.FacebookRightColumn", "Meta offers the right column only for traffic and conversions; turn it off or change the objective")
	}
	if deref(p.FacebookInstreamVideo) && objective == "conversions" {
		return creativeOptionInvalid("placements.FacebookInstreamVideo", "Meta does not offer in-stream video for conversions; turn it off or change the objective")
	}
	return nil
}

// CheckPlacementVideo refuses a video ad whose only placement is Facebook's right column. A carousel is
// left to Meta, whatever its cards hold: the reference speaks of video ads, not of video cards.
func CheckPlacementVideo(p Placement, format string, variants []AdVariant) error {
	if f, err := NormalizeFormat(format); !OnlyRightColumn(p) || (err == nil && f == FormatCarousel) {
		return nil
	}
	for _, v := range variants {
		if variantHasVideo(v) {
			return creativeOptionInvalid("placements.FacebookRightColumn", "Meta does not accept the right column as the only placement of a video ad; turn on another one, such as FacebookFeed")
		}
	}
	return nil
}

// OnlyRightColumn reports whether an ad set, as Meta reports it now, runs only in Facebook's right column. No publisher_platforms is automatic placement, and no facebook_positions is all of them.
func (t *AdSetTargeting) OnlyRightColumn() bool {
	only := func(key, want string) bool {
		var v []string
		return json.Unmarshal(t.members[key], &v) == nil && len(v) == 1 && v[0] == want
	}
	return only("publisher_platforms", platformFacebook) && only("facebook_positions", positionRightColumn)
}

// OnlyRightColumn reports whether Facebook's right column is the only placement that is on.
func OnlyRightColumn(p Placement) bool {
	if p.Automatic || !deref(p.FacebookRightColumn) {
		return false
	}
	pl := mergePlacements(p)
	pl.FacebookRightColumn = nil
	return !usesFacebook(pl) && !UsesInstagram(p) && !pl.on(platformThreads) && !deref(pl.AudienceNetwork)
}
