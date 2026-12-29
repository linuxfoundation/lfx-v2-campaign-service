// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

func messageInput(app string) CampaignInput {
	in := metaFieldInput()
	in.Objective, in.MessageApp = "engagement", app
	in.Variants = slices.Clone(in.Variants)
	if app != MessageAppMessenger {
		in.InstagramUserID, in.Variants[0].ImageURL = "17841400000000000", "https://example.org/a.png"
	}
	return in
}

// What a message campaign sends for each app and goal, and what its result records.
func TestCreateCampaign_MessageAdBodies(t *testing.T) {
	const (
		adSet     = `"destination_type":"%s","end_time":"2026-08-31T23:59:59+0000","name":"KubeCon - Engagement","optimization_goal":"%s","promoted_object":{"page_id":"987654321"},`
		instagram = `{"instagram_user_id":"17841400000000000","name":"KubeCon - Variant 1","object_story_spec":{"link_data":{"call_to_action":{"type":"INSTAGRAM_MESSAGE","value":{"app_destination":"INSTAGRAM_DIRECT"}},"message":"Join us","name":"KubeCon 2026","picture":"https://example.org/a.png"},"page_id":"987654321"}}`
	)
	messenger := strings.Replace(fmt.Sprintf(creativePost, linkValue), `"type":"LEARN_MORE","value":`+linkValue, `"type":"MESSAGE_PAGE","value":{"app_destination":"MESSENGER"}`, 1)
	for _, tc := range []struct{ app, goal, destination, sentGoal, creative, step string }{
		{MessageAppMessenger, "", "MESSENGER", "CONVERSATIONS", messenger, "→ a Messenger chat"},
		{MessageAppMessenger, "link_clicks", "MESSENGER", "LINK_CLICKS", messenger, "→ a Messenger chat"},
		{" Instagram ", "", "INSTAGRAM_DIRECT", "CONVERSATIONS", instagram, "→ an Instagram chat"},
	} {
		t.Run(tc.app+tc.goal, func(t *testing.T) {
			srv, sent := rawPosts(t)
			in := messageInput(tc.app)
			in.OptimizationGoal = tc.goal
			res, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in)
			if err != nil || res.MessageApp != strings.ToLower(strings.TrimSpace(tc.app)) || !strings.Contains(strings.Join(res.Steps, "\n"), tc.step) {
				t.Fatalf("CreateCampaign = %+v, %v; want the app recorded and the step %q", res, err, tc.step)
			}
			got := sent()
			for edge, want := range map[string]string{
				"campaigns":   fmt.Sprintf(campaignPost, "Engagement", "OUTCOME_ENGAGEMENT"),
				"adsets":      fmt.Sprintf(adSetPost, fmt.Sprintf(adSet, tc.destination, tc.sentGoal)),
				"adcreatives": tc.creative,
				"ads":         adPost,
			} {
				if got[edge] != want {
					t.Errorf("%s body = %s\nwant %s", edge, got[edge], want)
				}
			}
		})
	}
}

// Several ad sets run the same message ads, and a video ad's button opens the chat.
func TestCreateCampaign_MessageAdVariations(t *testing.T) {
	srv, sent := rawPosts(t)
	in := messageInput(MessageAppMessenger)
	in.AdSets = []AdSetInput{{Name: "US", Budget: 50, GeoTargets: []string{"US"}}, {Name: "CA", Budget: 50, GeoTargets: []string{"CA"}}}
	in.Budget, in.GeoTargets = 0, nil
	res, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in)
	if err != nil || res.MessageApp != MessageAppMessenger || !strings.Contains(sent()["adsets"], `"destination_type":"MESSENGER"`) {
		t.Errorf("several ad sets = %+v, %v; ad set %s", res, err, sent()["adsets"])
	}

	vs := newVideoServer(t, "ready")
	video := httptest.NewServer(vs.handler())
	defer video.Close()
	var sleeps int32
	in = messageInput(MessageAppInstagram)
	in.Variants = []AdVariant{videoVariant("Keynote")}
	if res, err := videoClient(video.URL, &sleeps).CreateCampaign(context.Background(), in); err != nil || res.AdCount != 1 {
		t.Fatalf("video = %+v, %v", res, err)
	}
	vs.mu.Lock()
	defer vs.mu.Unlock()
	data, _ := vs.creatives[0]["object_story_spec"].(map[string]any)["video_data"].(map[string]any)
	if got := fmt.Sprint(data["call_to_action"]); got != "map[type:INSTAGRAM_MESSAGE value:map[app_destination:INSTAGRAM_DIRECT]]" {
		t.Errorf("call_to_action = %s", got)
	}
}

func TestCreateCampaign_MessageAdRefusalsSendNothing(t *testing.T) {
	off := false
	for name, tc := range map[string]struct {
		app  string
		edit func(*CampaignInput)
		want string
	}{
		"unknown app":            {MessageAppMessenger, func(in *CampaignInput) { in.MessageApp = "whatsapp" }, `metaConfig.messageApp: "whatsapp" is not one of messenger, instagram`},
		"objective":              {MessageAppMessenger, func(in *CampaignInput) { in.Objective = "" }, "applies only to the engagement objective"},
		"carousel":               {MessageAppMessenger, func(in *CampaignInput) { in.Format, in.Variants = FormatCarousel, append(in.Variants, in.Variants[0]) }, ""},
		"button":                 {MessageAppMessenger, func(in *CampaignInput) { in.CallToAction = "SIGN_UP" }, "omit callToAction"},
		"goal":                   {MessageAppMessenger, func(in *CampaignInput) { in.OptimizationGoal = "REACH" }, "is not one of CONVERSATIONS, LINK_CLICKS"},
		"bid cap":                {MessageAppMessenger, func(in *CampaignInput) { in.BidCap = 1 }, ""},
		"right column":           {MessageAppMessenger, func(in *CampaignInput) { in.Placements.FacebookRightColumn = new(true) }, "placements.FacebookRightColumn"},
		"no Instagram account":   {MessageAppInstagram, func(in *CampaignInput) { in.InstagramUserID = " " }, "needs instagramUserId"},
		"no Instagram placement": {MessageAppInstagram, func(in *CampaignInput) { in.Placements.InstagramFeed = &off }, "needs a placement on Instagram"},
		"no media":               {MessageAppInstagram, func(in *CampaignInput) { in.Variants[0].ImageURL = "" }, "metaConfig.variants[0]: needs an image or a video of its own"},
	} {
		t.Run(name, func(t *testing.T) {
			srv, sent := rawPosts(t)
			in := messageInput(tc.app)
			tc.edit(&in)
			res, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in)
			if res != nil || err == nil || !strings.Contains(err.Error(), tc.want) || len(sent()) != 0 {
				t.Errorf("CreateCampaign = %+v, %v after %d writes; want a refusal saying %q", res, err, len(sent()), tc.want)
			}
		})
	}
	// The goals come only with an app.
	in := metaFieldInput()
	in.Objective, in.OptimizationGoal = "engagement", OptimizationConversations
	if _, err := PrepareAudienceEstimate(in, "987654321"); err == nil || !strings.Contains(err.Error(), "engagement with a messageApp") {
		t.Errorf("CONVERSATIONS without an app = %v", err)
	}
}

// Every rule that needs no ads refuses the estimate too, as a refusal reported verbatim.
func TestNormalizeMessageAd_Refusals(t *testing.T) {
	for name, edit := range map[string]func(*CampaignInput){
		"format":           func(in *CampaignInput) { in.Format = FormatBoost },
		"dynamic creative": func(in *CampaignInput) { in.DynamicCreative = &DynamicCreative{} },
	} {
		in := messageInput(MessageAppMessenger)
		edit(&in)
		if _, err := NormalizeMessageAd(in); err == nil {
			t.Errorf("%s was accepted", name)
		} else if _, ok := domain.AsPreflightRefusal(err); !ok {
			t.Errorf("%s: %v is not a PreflightRefusal", name, err)
		}
	}
}

// The estimate asks about the goal and the promoted object the create sends.
func TestEstimateAudience_MessageAd(t *testing.T) {
	q, err := PrepareAudienceEstimate(messageInput(MessageAppInstagram), "987654321")
	if err != nil {
		t.Fatal(err)
	}
	es := newEstimateServer(t, http.StatusOK, readyEstimate)
	if _, err := biddingClient(es.URL, 100).EstimateAudience(context.Background(), q); err != nil {
		t.Fatal(err)
	}
	got := es.sent().estimate[0]
	var promoted map[string]string
	if err := json.Unmarshal([]byte(got.Get("promoted_object")), &promoted); err != nil || promoted["page_id"] != "987654321" || got.Get("optimization_goal") != "CONVERSATIONS" {
		t.Errorf("estimate = %v, %v", got, err)
	}
}
