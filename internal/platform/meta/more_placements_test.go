// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

func allMorePlacements() MorePlacements {
	var m MorePlacements
	v := reflect.ValueOf(&m).Elem()
	for i := range v.NumField() {
		v.Field(i).Set(reflect.ValueOf(boolp(true)))
	}
	m.InstagramExplore = nil // removed by Meta, refused when true
	return m
}

// placementJSON decodes a metaConfig.placements object, as the dispatcher does.
func placementJSON(t *testing.T, s string) Placement {
	t.Helper()
	var p Placement
	if err := json.Unmarshal([]byte(s), &p); err != nil {
		t.Fatalf("%s: %v", s, err)
	}
	return p
}

// The exact targeting, positions in order. The first rows pin a request without a new placement.
func TestBuildPlacementTargeting_Exact(t *testing.T) {
	const feeds = `"instagram_positions":["stream"],"publisher_platforms":["facebook","instagram"]}`
	fb := func(pos string) string { return `{"facebook_positions":["feed","` + pos + `"],` + feeds }
	ig := func(pos string) string {
		return `{"facebook_positions":["feed"],"instagram_positions":["stream","` + pos + `"],"publisher_platforms":["facebook","instagram"]}`
	}
	for _, tc := range []struct{ in, want string }{
		{`{}`, `{"facebook_positions":["feed"],` + feeds},
		{`{"Stories":true,"Reels":true,"AudienceNetwork":true}`,
			`{"facebook_positions":["feed","story","facebook_reels"],"instagram_positions":["stream","story","reels"],"publisher_platforms":["facebook","instagram","audience_network"]}`},
		{`{"FacebookFeed":false}`, `{"instagram_positions":["stream"],"publisher_platforms":["instagram"]}`},
		{`{"FacebookMarketplace":false,"ThreadsFeed":false}`, `{"facebook_positions":["feed"],` + feeds},

		{`{"FacebookRightColumn":true}`, fb("right_hand_column")},
		{`{"FacebookMarketplace":true}`, fb("marketplace")},
		{`{"FacebookVideoFeeds":true}`, fb("video_feeds")},
		{`{"FacebookSearch":true}`, fb("search")},
		{`{"FacebookInstreamVideo":true}`, fb("instream_video")},
		{`{"FacebookReelsOverlay":true}`, fb("facebook_reels_overlay")},
		{`{"FacebookProfileFeed":true}`, fb("profile_feed")},
		{`{"FacebookNotification":true}`, fb("notification")},
		{`{"InstagramExploreHome":true}`, ig("explore_home")},
		{`{"InstagramProfileFeed":true}`, ig("profile_feed")},
		{`{"InstagramSearch":true}`, ig("ig_search")},
		{`{"InstagramProfileReels":true}`, ig("profile_reels")},
		{`{"ThreadsFeed":true}`,
			`{"facebook_positions":["feed"],"instagram_positions":["stream"],"publisher_platforms":["facebook","instagram","threads"],"threads_positions":["threads_stream"]}`},
		{`{"FacebookFeed":false,"ThreadsFeed":true}`,
			`{"instagram_positions":["stream"],"publisher_platforms":["instagram","threads"],"threads_positions":["threads_stream"]}`},
		{`{"FacebookFeed":false,"InstagramFeed":false,"InstagramExploreHome":true}`, `{"instagram_positions":["explore_home"],"publisher_platforms":["instagram"]}`},
		{`{"FacebookFeed":false,"InstagramFeed":false,"FacebookRightColumn":true}`, `{"facebook_positions":["right_hand_column"],"publisher_platforms":["facebook"]}`},
	} {
		got, err := buildPlacementTargeting(placementJSON(t, tc.in))
		if err != nil {
			t.Errorf("%s: %v", tc.in, err)
			continue
		}
		if b, _ := json.Marshal(got); string(b) != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", tc.in, b, tc.want)
		}
	}

	all := Placement{Stories: boolp(true), Reels: boolp(true), AudienceNetwork: boolp(true), MorePlacements: allMorePlacements()}
	got, err := buildPlacementTargeting(all)
	want := map[string]any{
		"publisher_platforms": []string{"facebook", "instagram", "audience_network", "threads"},
		"facebook_positions": []string{"feed", "story", "facebook_reels", "right_hand_column", "marketplace", "video_feeds", "search",
			"instream_video", "facebook_reels_overlay", "profile_feed", "notification"},
		"instagram_positions": []string{"stream", "story", "reels", "explore_home", "profile_feed", "ig_search", "profile_reels"},
		"threads_positions":   []string{"threads_stream"},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("all:\n got %v, %v\nwant %v", got, err, want)
	}
	if n := reflect.TypeFor[MorePlacements]().NumField(); len(MorePlacements{}.list()) != n {
		t.Errorf("list has %d placements, want every field (%d)", len(MorePlacements{}.list()), n)
	}
}

// Each refusal names its field, and CreateCampaign makes it before any request.
func TestCreateCampaign_PlacementRefusalsSendNothing(t *testing.T) {
	const feedsOff = `"FacebookFeed":false,"InstagramFeed":false,`
	video := func(in *CampaignInput) {
		in.Variants[0].VideoBytes, in.Variants[0].VideoMIME = []byte("v"), "video/mp4"
	}
	objective := func(o, form string) func(*CampaignInput) {
		return func(in *CampaignInput) { in.Objective, in.LeadFormID, in.PixelID = o, form, "4242" }
	}
	for _, tc := range []struct {
		placements string
		edit       func(*CampaignInput)
		want       string
	}{
		{`{` + feedsOff + `"AudienceNetwork":true}`, nil, "placements.AudienceNetwork: "},
		{`{"FacebookFeed":false,"FacebookMarketplace":true}`, nil, "placements.FacebookMarketplace: "},
		{`{"FacebookFeed":false,"FacebookSearch":true}`, nil, "placements.FacebookSearch: "},
		{`{"FacebookFeed":false,"FacebookInstreamVideo":true}`, nil, "placements.FacebookInstreamVideo: "},
		{`{"FacebookFeed":false,"Stories":true,"FacebookProfileFeed":true}`, nil, "placements.FacebookProfileFeed: "},
		{`{"FacebookFeed":false,"FacebookNotification":true}`, nil, "placements.FacebookNotification: "},
		{`{"InstagramFeed":false,"ThreadsFeed":true}`, nil, "placements.ThreadsFeed: "},
		{`{"InstagramExplore":true}`, nil, "placements.InstagramExplore: "},
		{`{"FacebookRightColumn":true}`, objective("Awareness", ""), "placements.FacebookRightColumn: "},
		{`{"FacebookRightColumn":true}`, objective("engagement", ""), "placements.FacebookRightColumn: "},
		{`{"FacebookRightColumn":true}`, objective("leads", "555"), "placements.FacebookRightColumn: "},
		{`{"FacebookInstreamVideo":true}`, objective("conversions", ""), "placements.FacebookInstreamVideo: "},
		{`{` + feedsOff + `"FacebookRightColumn":true}`, video, "only placement of a video ad"},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			t.Errorf("unexpected request %s", r.URL)
		}))
		in := metaFieldInput()
		in.Placements = placementJSON(t, tc.placements)
		if tc.edit != nil {
			tc.edit(&in)
		}
		_, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in)
		var refusal *domain.PreflightRefusal
		if !errors.As(err, &refusal) || !errors.Is(err, domain.ErrCreateConfigInvalid) || !strings.Contains(err.Error(), "metaConfig.") || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want a refusal with %q", tc.placements, err, tc.want)
		}
		srv.Close()
	}
}

// What Meta's page does not call invalid is not refused.
func TestPlacementRules_Accept(t *testing.T) {
	video := []AdVariant{{VideoAssetID: "v"}}
	for _, tc := range []struct {
		placements, objective, form string
		variants                    []AdVariant
	}{
		{`{"FacebookRightColumn":true,"FacebookInstreamVideo":true}`, "", "", video},
		{`{"FacebookRightColumn":true}`, "conversions", "", video},
		{`{"FacebookRightColumn":true,"FacebookInstreamVideo":true}`, "leads", "", nil},
		{`{"FacebookInstreamVideo":true}`, "awareness", "", nil},
		{`{"FacebookFeed":false,"InstagramFeed":false,"FacebookRightColumn":true}`, "traffic", "", []AdVariant{{ImageURL: "https://x.example/a.png"}}},
		{`{"FacebookFeed":false,"InstagramFeed":false,"FacebookRightColumn":true,"InstagramExploreHome":true}`, "traffic", "", video},
		{`{"FacebookFeed":false,"InstagramFeed":false,"AudienceNetwork":true,"InstagramSearch":true}`, "traffic", "", nil},
		{`{"FacebookFeed":false,"InstagramFeed":false,"AudienceNetwork":true,"FacebookVideoFeeds":true}`, "traffic", "", nil},
	} {
		p := placementJSON(t, tc.placements)
		if err := errors.Join(CheckPlacements(p), CheckPlacementObjective(p, tc.objective, tc.form), CheckPlacementVideo(p, "", tc.variants)); err != nil {
			t.Errorf("%s on %q: %v", tc.placements, tc.objective, err)
		}
	}
}

func TestMorePlacements_InstagramAndAutomatic(t *testing.T) {
	const feedsOff = `"FacebookFeed":false,"InstagramFeed":false,`
	for in, want := range map[string]bool{
		`{` + feedsOff + `"InstagramExplore":true}`:       true,
		`{` + feedsOff + `"InstagramProfileReels":true}`:  true,
		`{` + feedsOff + `"FacebookVideoFeeds":true}`:     false,
		`{"InstagramFeed":false,"InstagramSearch":false}`: false,
	} {
		if got := UsesInstagram(placementJSON(t, in)); got != want {
			t.Errorf("UsesInstagram(%s) = %v, want %v", in, got, want)
		}
	}
	p := placementJSON(t, `{"ThreadsFeed":false}`)
	p.Automatic = true
	if err := CheckAutomaticPlacements(p); err == nil {
		t.Error("a new placement beside automatic placements was accepted")
	}
}

func TestCheckDevicePlacements_MorePlacements(t *testing.T) {
	const feedsOff = `"FacebookFeed":false,"InstagramFeed":false,`
	for _, tc := range []struct {
		device, placements string
		refused            bool
	}{
		{"desktop", `{` + feedsOff + `"InstagramExplore":true}`, true},
		{"mobile", `{` + feedsOff + `"InstagramExplore":true}`, false},
		{"desktop", `{"FacebookFeed":false,"InstagramExplore":true}`, false},
		{"desktop", `{"FacebookFeed":false,"ThreadsFeed":true}`, false},
		{"desktop", `{` + feedsOff + `"InstagramExplore":true,"FacebookRightColumn":true}`, false},
		{"desktop", `{"FacebookFeed":false}`, false},
		{"mobile", `{` + feedsOff + `"FacebookRightColumn":true}`, false},
	} {
		err := CheckDevicePlacements(&AudienceTargeting{DevicePlatforms: []string{tc.device}}, placementJSON(t, tc.placements))
		if (err != nil) != tc.refused {
			t.Errorf("%s %s: %v, want refused %v", tc.device, tc.placements, err, tc.refused)
		}
	}
}

// A carousel in the right column alone is left to Meta, video cards or not: the ad is created.
func TestCreateCampaign_RightColumnCarouselWithAVideoCard(t *testing.T) {
	s := &carouselVideoServer{}
	var sleeps int32
	in := carouselOf(AdVariant{Headline: "Venue", ImageURL: "https://cdn.example.org/v.png"}, videoCard("A"))
	in.Placements = placementJSON(t, `{"FacebookFeed":false,"InstagramFeed":false,"FacebookRightColumn":true}`)
	res, err := videoClient(s.start(t), &sleeps).CreateCampaign(context.Background(), in)
	if err != nil || res.AdCount != 1 {
		t.Errorf("CreateCampaign = %+v, %v; want one ad", res, err)
	}
}
