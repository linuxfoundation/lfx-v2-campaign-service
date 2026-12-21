// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"fmt"
	"strings"
)

// Demand Gen channel controls (G14). CampaignInput.DemandGenChannels names the channels a
// Demand Gen campaign's ad groups serve on. It is sent on EVERY ad group the cascade creates
// as demandGenAdGroupSettings.channelControls.selectedChannels (AdGroup.DemandGenAdGroupSettings
// .DemandGenChannelControls in the v23 reference), because Google takes channel controls only
// at the ad group level. Absent, nothing is sent and Google applies its default, all channels:
// the ad group create is byte-identical to the one sent before G14.
//
// The six values are the six DemandGenSelectedChannels booleans v23 has. Maps arrived after
// v23 and is not accepted here.

// Demand Gen channel names CampaignInput.DemandGenChannels accepts.
const (
	DemandGenChannelYouTubeInStream = "YOUTUBE_IN_STREAM"
	DemandGenChannelYouTubeInFeed   = "YOUTUBE_IN_FEED"
	DemandGenChannelYouTubeShorts   = "YOUTUBE_SHORTS"
	DemandGenChannelDiscover        = "DISCOVER"
	DemandGenChannelGmail           = "GMAIL"
	DemandGenChannelDisplay         = "DISPLAY"
)

// demandGenChannelOrder is every accepted channel, in the order the refusals list them.
var demandGenChannelOrder = []string{
	DemandGenChannelYouTubeInStream,
	DemandGenChannelYouTubeInFeed,
	DemandGenChannelYouTubeShorts,
	DemandGenChannelDiscover,
	DemandGenChannelGmail,
	DemandGenChannelDisplay,
}

// demandGenAdGroupSettings is AdGroup.demandGenAdGroupSettings on the wire (REST JSON names).
type demandGenAdGroupSettings struct {
	ChannelControls demandGenChannelControls `json:"channelControls"`
}

// demandGenChannelControls sets the selectedChannels arm of Google's channel_configuration
// oneof; the other arm, channelStrategy, is never sent, so the two cannot both be set.
type demandGenChannelControls struct {
	SelectedChannels demandGenSelectedChannels `json:"selectedChannels"`
}

// demandGenSelectedChannels carries all six booleans WITHOUT omitempty: Google reads an
// omitted channel as false, and sending every one keeps the request explicit about the
// channels it turns off.
type demandGenSelectedChannels struct {
	YouTubeInStream bool `json:"youtubeInStream"`
	YouTubeInFeed   bool `json:"youtubeInFeed"`
	YouTubeShorts   bool `json:"youtubeShorts"`
	Discover        bool `json:"discover"`
	Gmail           bool `json:"gmail"`
	Display         bool `json:"display"`
}

// validateDemandGenChannels refuses a channel list the create cannot send, and returns the ad
// group settings to send: nil when the list is nil (all channels, as before G14).
//
// Refused: the field on any channel but Demand Gen; an empty list (Google requires at least
// one true value, and "all channels" is the field left out); an unknown or repeated channel;
// and a list on which one of the campaign's ads could not serve. Demand Gen IMAGE ads (single
// image or carousel) have no YouTube in-stream format, which is a video placement, so a group
// holding an image ad needs a channel other than YOUTUBE_IN_STREAM; video ads serve on all
// six. The check is per ad, so an image ad next to a video ad is refused too, rather than
// created in a group where it can never serve.
func validateDemandGenChannels(kind string, channels []string, groups []demandGenGroupPlan) (*demandGenAdGroupSettings, error) {
	if channels == nil {
		return nil, nil
	}
	if kind != campaignKindDemandGen {
		return nil, fmt.Errorf("google-ads: demandGenChannels is not supported on %s (channel controls are a Demand Gen ad group setting); omit it", kind)
	}
	if len(channels) == 0 {
		return nil, fmt.Errorf("google-ads: demandGenChannels must name at least one channel; omit it to serve on all channels")
	}
	var sel demandGenSelectedChannels
	seen := make(map[string]bool, len(channels))
	for _, ch := range channels {
		var slot *bool
		switch ch {
		case DemandGenChannelYouTubeInStream:
			slot = &sel.YouTubeInStream
		case DemandGenChannelYouTubeInFeed:
			slot = &sel.YouTubeInFeed
		case DemandGenChannelYouTubeShorts:
			slot = &sel.YouTubeShorts
		case DemandGenChannelDiscover:
			slot = &sel.Discover
		case DemandGenChannelGmail:
			slot = &sel.Gmail
		case DemandGenChannelDisplay:
			slot = &sel.Display
		default:
			// The value is not echoed: it is caller text, and the accepted list says enough.
			return nil, fmt.Errorf("google-ads: demandGenChannels has an unknown channel; use %s", strings.Join(demandGenChannelOrder, ", "))
		}
		if seen[ch] {
			return nil, fmt.Errorf("google-ads: demandGenChannels names %s more than once", ch)
		}
		seen[ch] = true
		*slot = true
	}
	imageChannel := sel.YouTubeInFeed || sel.YouTubeShorts || sel.Discover || sel.Gmail || sel.Display
	if !imageChannel {
		for _, g := range groups {
			for _, ad := range g.ads {
				if ad.creative.present {
					return nil, fmt.Errorf("google-ads: demandGenChannels selects only %s, where Demand Gen image ads cannot serve, and Demand Gen ad group %q has an image ad; add another channel or use a video ad", DemandGenChannelYouTubeInStream, g.name)
				}
			}
		}
	}
	return &demandGenAdGroupSettings{ChannelControls: demandGenChannelControls{SelectedChannels: sel}}, nil
}

// demandGenChannelsStep is the step line for a Demand Gen campaign created with channel
// controls, "" without them.
func demandGenChannelsStep(s *demandGenAdGroupSettings) string {
	if s == nil {
		return ""
	}
	c := s.ChannelControls.SelectedChannels
	on := map[string]bool{
		DemandGenChannelYouTubeInStream: c.YouTubeInStream,
		DemandGenChannelYouTubeInFeed:   c.YouTubeInFeed,
		DemandGenChannelYouTubeShorts:   c.YouTubeShorts,
		DemandGenChannelDiscover:        c.Discover,
		DemandGenChannelGmail:           c.Gmail,
		DemandGenChannelDisplay:         c.Display,
	}
	names := make([]string, 0, len(demandGenChannelOrder))
	for _, ch := range demandGenChannelOrder {
		if on[ch] {
			names = append(names, ch)
		}
	}
	return "Demand Gen channels: " + strings.Join(names, ", ")
}
