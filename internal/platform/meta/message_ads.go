// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"fmt"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// Ads that open a chat (#1228): metaConfig.messageApp on the engagement objective makes ads whose button
// starts a Messenger chat with the connection's Page, or an Instagram one with metaConfig.instagramUserId.
// Meta's pages, read 2026-12-29:
//
//   - https://developers.facebook.com/documentation/ads-commerce/marketing-api/ad-creative/messaging-ads/click-to-messenger
//   - https://developers.facebook.com/documentation/ads-commerce/marketing-api/ad-creative/messaging-ads/click-to-instagram
//
// Those guides, Meta's objective mapping table and its ad set reference disagree on the goals of the other
// objectives; every one that covers an app allows CONVERSATIONS and LINK_CLICKS on engagement. No greeting
// is sent, so Meta shows its default one. Meta has limited the CONVERSATIONS goal in Europe and Japan, and
// no page read says whether it still does; LINK_CLICKS is the alternative it names. The Instagram guide
// names the account instagram_actor_id; this service sends instagram_user_id, as on every other creative.
// Not verified against a live ad account.
const (
	// FieldMessageApp is the metaConfig field.
	FieldMessageApp = "messageApp"
	// MessageAppMessenger and MessageAppInstagram are its values.
	MessageAppMessenger = "messenger"
	MessageAppInstagram = "instagram"
	// OptimizationConversations delivers to people likely to start a chat.
	OptimizationConversations = "CONVERSATIONS"
)

// messageObjectiveParams are the Meta parameters of the engagement objective with a message app.
var messageObjectiveParams = ObjectiveParams{
	CampaignObjective:  "OUTCOME_ENGAGEMENT",
	OptimizationGoal:   OptimizationConversations,
	PromotedObjectType: PromotedObjectPageID,
}

// messageApps are the ad set destination_type, the button and what the button opens, per app.
var messageApps = map[string]struct{ destination, button, appDestination, label string }{
	MessageAppMessenger: {"MESSENGER", "MESSAGE_PAGE", "MESSENGER", "a Messenger chat"},
	MessageAppInstagram: {"INSTAGRAM_DIRECT", "INSTAGRAM_MESSAGE", "INSTAGRAM_DIRECT", "an Instagram chat"},
}

// NormalizeMessageAd returns the app in.MessageApp names, "" for a blank value (no message ad). It refuses,
// before any request, an unknown app, one on another objective than engagement or beside an input that makes
// another kind of ad, and Instagram without a placement on Instagram. The ads are CheckMessageCreatives's.
func NormalizeMessageAd(in CampaignInput) (string, error) {
	app := strings.ToLower(strings.TrimSpace(in.MessageApp))
	if app == "" {
		return "", nil
	}
	if _, ok := messageApps[app]; !ok {
		return "", messageAdInvalid("%s is not one of %s, %s", domain.CallerValue(in.MessageApp), MessageAppMessenger, MessageAppInstagram)
	}
	if obj := defaultObjective(strings.ToLower(strings.TrimSpace(in.Objective))); obj != "engagement" {
		return "", messageAdInvalid("applies only to the engagement objective (objective is %s); omit it", domain.CallerValue(obj))
	}
	format := strings.TrimSpace(in.Format)
	for _, r := range []struct {
		set  bool
		text string
	}{
		{format != "" && !strings.EqualFold(format, FormatSingle), "makes single image or video ads; omit format"},
		{in.DynamicCreative != nil, "cannot be combined with dynamicCreative; omit one of the two"},
		{strings.TrimSpace(in.CallToAction) != "", "sets the ads' button to send a message; omit callToAction"},
		{app == MessageAppInstagram && !UsesInstagram(in.Placements), "instagram needs a placement on Instagram; turn on placements.InstagramFeed"},
	} {
		if r.set {
			return "", messageAdInvalid("%s", r.text)
		}
	}
	return app, nil
}

func messageAdInvalid(format string, args ...any) error {
	return creativeOptionInvalid(FieldMessageApp, format, args...)
}

// CheckMessageCreatives refuses what an Instagram chat ad cannot run without: the account the chat is with,
// and an image or a video in every variant, since such an ad carries no link to take one from. app is
// NormalizeMessageAd's. A Messenger ad needs neither.
func CheckMessageCreatives(app, instagramUserID string, variants []AdVariant) error {
	if app != MessageAppInstagram {
		return nil
	}
	if strings.TrimSpace(instagramUserID) == "" {
		return messageAdInvalid("instagram needs instagramUserId, the account the chat is with")
	}
	for i, v := range variants {
		if !variantHasMedia(v) {
			return creativeOptionInvalid(fmt.Sprintf("variants[%d]", i), "needs an image or a video of its own with messageApp instagram, whose ads have no link to take one from")
		}
	}
	return nil
}

// variantHasMedia reports whether v names an image or a video, resolved or not.
func variantHasMedia(v AdVariant) bool {
	return variantHasVideo(v) || len(v.ImageBytes) > 0 || strings.TrimSpace(v.ImageAssetID) != "" || strings.TrimSpace(v.ImageURL) != ""
}

// withMessageButton makes an object_story_spec's button open a chat in app. A Messenger image ad's own link
// stays the tracked registration URL; Meta's Instagram guide shows an image ad without one, and a video ad
// carries none.
func withMessageButton(spec map[string]any, app string) {
	a := messageApps[app]
	for _, key := range []string{"link_data", "video_data"} {
		if data, ok := spec[key].(map[string]any); ok {
			data["call_to_action"] = map[string]any{"type": a.button, "value": map[string]any{"app_destination": a.appDestination}}
			if app == MessageAppInstagram {
				delete(data, "link")
			}
		}
	}
}
