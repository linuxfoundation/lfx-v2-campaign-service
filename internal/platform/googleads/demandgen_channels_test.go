// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"encoding/json"
	"strings"
	"testing"
)

// Demand Gen channel controls (G14): the refusals, and the ad group settings sent.
func TestValidateDemandGenChannels(t *testing.T) {
	image := []demandGenGroupPlan{{name: "G", ads: []demandGenAdPlan{{creative: demandGenCreativePlan{present: true}}}}}
	video := []demandGenGroupPlan{{name: "G", ads: []demandGenAdPlan{{video: demandGenVideoPlan{present: true}}}}}
	for _, tc := range []struct {
		name     string
		kind     string
		channels []string
		groups   []demandGenGroupPlan
		want     string
		step     string
		error    string
	}{
		{name: "absent sends nothing", kind: campaignKindDemandGen, channels: nil, groups: image},
		{name: "absent on search", kind: campaignKindSearch, channels: nil},
		{name: "two channels", kind: campaignKindDemandGen, channels: []string{"YOUTUBE_SHORTS", "GMAIL"}, groups: image,
			want: `{"channelControls":{"selectedChannels":{"youtubeInStream":false,"youtubeInFeed":false,"youtubeShorts":true,"discover":false,"gmail":true,"display":false}}}`,
			step: "Demand Gen channels: YOUTUBE_SHORTS, GMAIL"},
		{name: "in-stream only with a video ad", kind: campaignKindDemandGen, channels: []string{"YOUTUBE_IN_STREAM"}, groups: video,
			want: `{"channelControls":{"selectedChannels":{"youtubeInStream":true,"youtubeInFeed":false,"youtubeShorts":false,"discover":false,"gmail":false,"display":false}}}`,
			step: "Demand Gen channels: YOUTUBE_IN_STREAM"},
		{name: "in-stream only with an image ad", kind: campaignKindDemandGen, channels: []string{"YOUTUBE_IN_STREAM"}, groups: append(video, image...),
			error: `Demand Gen ad group "G" has an image ad`},
		{name: "not demand gen", kind: campaignKindDisplay, channels: []string{"GMAIL"}, error: "demandGenChannels is not supported on Display Campaign"},
		{name: "empty", kind: campaignKindDemandGen, channels: []string{}, error: "must name at least one channel"},
		{name: "unknown", kind: campaignKindDemandGen, channels: []string{"MAPS"}, error: "unknown channel"},
		{name: "repeated", kind: campaignKindDemandGen, channels: []string{"GMAIL", "GMAIL"}, error: "names GMAIL more than once"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := validateDemandGenChannels(tc.kind, tc.channels, tc.groups)
			if tc.error != "" {
				if err == nil || !strings.Contains(err.Error(), tc.error) {
					t.Fatalf("err = %v, want it to contain %q", err, tc.error)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if tc.want == "" {
				if got != nil {
					t.Errorf("got %+v, want nil", got)
				}
				return
			}
			b, _ := json.Marshal(got)
			if string(b) != tc.want {
				t.Errorf("got %s, want %s", b, tc.want)
			}
			if line := demandGenChannelsStep(got); line != tc.step {
				t.Errorf("step = %q, want %q", line, tc.step)
			}
		})
	}
}

// Without channels the ad group create is byte-identical to the one sent before G14.
func TestDemandGenAdGroupCreateOmitsSettingsWhenAbsent(t *testing.T) {
	b, _ := json.Marshal(demandGenAdGroupCreate{Name: "n", Campaign: "c", Status: StatusPaused})
	if want := `{"name":"n","campaign":"c","status":"PAUSED"}`; string(b) != want {
		t.Errorf("got %s, want %s", b, want)
	}
}

// The preflight sees the campaign-level image creative, so in-stream only is refused before
// the budget.
func TestPreflightRefusesImageAdOnInStreamOnly(t *testing.T) {
	c := &Client{account: AccountConfig{CustomerID: "1234567890"}}
	in := creativeInput(fullCreative())
	in.DemandGenChannels = []string{DemandGenChannelYouTubeInStream}
	if _, err := c.preflightCampaignKind(campaignKindDemandGen, in); err == nil || !strings.Contains(err.Error(), "has an image ad") {
		t.Fatalf("err = %v, want the image-ad refusal", err)
	}
}
