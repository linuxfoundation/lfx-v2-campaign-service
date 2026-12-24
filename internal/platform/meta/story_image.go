// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// A separate image for Stories (#1167): a single-image variant carries two images, and two rules in its
// creative's asset_feed_spec give each placement of the ad set one of them. The texts, link and button
// are shared. Meta's pages, read 2026-12-24:
//
//   - Placement Asset Customization
//     (https://developers.facebook.com/documentation/ads-commerce/marketing-api/dynamic-creative/placement-asset-customization):
//     the rules, the positions a rule may name (storyRulePositions), and that a rule naming a platform
//     needs its positions too. Its examples put instagram_user_id inside object_story_spec.
//   - Asset customization rules
//     (https://developers.facebook.com/documentation/ads-commerce/marketing-api/ad-creative/asset-feed-spec/asset-customization-rules):
//     at least two rules, the objectives, and an ad set that is not is_dynamic_creative.
//
// Neither says what happens to a placement no rule matches, so the two rules together name every
// position of the ad set, each once. Not verified against a live ad account.

const (
	positionStory = "story"

	labelDefaultImage = "default_image"
	labelStoryImage   = "story_image"
)

// storyRulePositions are the positions a rule may name, per platform. Left out are Threads, for which Meta
// sets conditions of its own, Messenger, where this service places no ad, and Audience Network: the ad set
// names it without positions, which means all of them, and Meta's customization and targeting pages list
// different ones, so a rule could miss one.
var storyRulePositions = map[string][]string{
	platformFacebook:  {"feed", positionRightColumn, "marketplace", "video_feeds", "search", positionStory, "notification"},
	platformInstagram: {"stream", positionStory, "explore", "explore_home", "profile_feed", "ig_search"},
}

// storyImageObjectives are the objectives whose campaigns match one Meta lists for these rules by its
// older names: traffic, and leads without a conversion, are LINK_CLICKS; awareness is BRAND_AWARENESS or
// REACH; conversions is CONVERSIONS. Website leads are CONVERSIONS or LEAD_GENERATION, both listed.
// Engagement is not listed.
var storyImageObjectives = []string{"traffic", "awareness", "conversions", "leads"}

// StoryImageField is the config field v names its Stories image with, "" without one.
func StoryImageField(v AdVariant) string {
	switch {
	case strings.TrimSpace(v.StoryImageAssetID) != "" || len(v.StoryImageBytes) > 0:
		return "storyImageAssetId"
	case strings.TrimSpace(v.StoryImageURL) != "":
		return "storyImageUrl"
	}
	return ""
}

// CheckStoryImages refuses, before any request, a Stories image that is not valid itself, or that the
// campaign cannot show. A create without one passes. NormalizeDynamicCreative refuses every variant.
func CheckStoryImages(in CampaignInput) error {
	first := ""
	for i, v := range in.Variants {
		name := StoryImageField(v)
		if name == "" {
			continue
		}
		field := fmt.Sprintf("variants[%d].%s", i, name)
		if err := checkStoryImage(field, v); err != nil {
			return err
		}
		if first == "" {
			first = field
		}
	}
	if first == "" {
		return nil
	}
	format := strings.TrimSpace(in.Format)
	objective := defaultObjective(strings.ToLower(strings.TrimSpace(in.Objective)))
	for _, r := range []struct {
		set  bool
		text string
	}{
		{format != "" && !strings.EqualFold(format, FormatSingle), "works on single-image ads only; omit format or the Stories image"},
		{strings.TrimSpace(in.LeadFormID) != "", "cannot be combined with leadFormId; Meta does not document an Instant Form on such an ad"},
		{strings.EqualFold(strings.TrimSpace(in.CreativeEnrollment), EnrollOptIn), "cannot be combined with advantageCreative; omit it"},
		{!slices.Contains(storyImageObjectives, objective), "needs one of the objectives " + strings.Join(storyImageObjectives, ", ")},
		{in.ReconcileByName, "cannot be reconciled by name: a found ad set may have other placements"},
		{in.Placements.Automatic, "cannot be combined with advantagePlacements: the placements must be chosen to give each its image; set advantagePlacements to false and turn on placements.Stories"},
		{!in.Placements.Automatic && !deref(in.Placements.Stories), "needs the Stories placement, which is off by default; set placements.Stories to true"},
	} {
		if r.set {
			return creativeOptionInvalid(first, "%s", r.text)
		}
	}
	return checkStoryPlacements(first, in.Placements)
}

// checkStoryImage is the part of CheckStoryImages about one variant.
func checkStoryImage(field string, v AdVariant) error {
	asset, link := strings.TrimSpace(v.StoryImageAssetID), strings.TrimSpace(v.StoryImageURL)
	ownAsset, ownLink := strings.TrimSpace(v.ImageAssetID), strings.TrimSpace(v.ImageURL)
	if link != "" && (asset != "" || len(v.StoryImageBytes) > 0) {
		return creativeOptionInvalid(field, "send either storyImageAssetId or storyImageUrl, not both")
	}
	if err := validateVariantImageURL(link); err != nil {
		return creativeOptionInvalid(field, "%s", err)
	}
	same := link != "" && link == ownLink
	if asset != "" {
		id, err := uuid.Parse(asset)
		if err != nil {
			return creativeOptionInvalid(field, "%s is not a valid asset id", domain.CallerValue(asset))
		}
		own, err := uuid.Parse(ownAsset)
		same = err == nil && own == id // one asset can be spelled in several ways
	}
	switch {
	case variantHasVideo(v):
		return creativeOptionInvalid(field, "works on single-image ads only; omit it on a video variant")
	case ownAsset == "" && ownLink == "" && len(v.ImageBytes) == 0:
		return creativeOptionInvalid(field, "needs the variant's own image for its other placements; set imageAssetId or imageUrl")
	case same:
		return creativeOptionInvalid(field, "is the variant's own image; send another one or omit it")
	}
	return nil
}

// checkStoryPlacements refuses placements the two rules cannot cover. Stories is on.
func checkStoryPlacements(field string, p Placement) error {
	unsupported, why := "", "Meta does not list it for one"
	switch {
	case deref(p.AudienceNetwork):
		unsupported, why = "AudienceNetwork", "Meta's pages do not agree on its positions, so some could get neither image"
	case deref(p.Reels):
		unsupported = "Reels"
	case deref(p.MessengerInbox):
		unsupported = "MessengerInbox"
	}
	for _, m := range p.list() {
		if unsupported == "" && deref(m.value) && !slices.Contains(storyRulePositions[m.platform], m.position) {
			unsupported = m.field
		}
	}
	if unsupported != "" {
		return creativeOptionInvalid("placements."+unsupported, "cannot be combined with a separate Stories image: %s; turn it off or omit %s", why, field)
	}
	targeting, err := buildPlacementTargeting(p)
	if err != nil {
		return err
	}
	others, _, err := storyPlacementRules(targeting)
	if err != nil {
		return creativeOptionInvalid(field, "%s", err)
	}
	if len(others) == 0 {
		return creativeOptionInvalid(field, "needs a placement besides Stories; turn one on, such as FacebookFeed, or send this image as the variant's own")
	}
	return nil
}

// storyPlacementRules splits the ad set's placement targeting (buildPlacementTargeting) into the
// customization_spec of its Stories positions and that of all the others. A platform without positions is
// an error: Meta reads it as all of them, and a rule has to list them.
func storyPlacementRules(targeting map[string]any) (others, stories map[string]any, err error) {
	others, stories = map[string]any{}, map[string]any{}
	add := func(spec map[string]any, platform, position string) {
		platforms, _ := spec["publisher_platforms"].([]string)
		if !slices.Contains(platforms, platform) {
			spec["publisher_platforms"] = append(platforms, platform)
		}
		positions, _ := spec[platform+"_positions"].([]string)
		spec[platform+"_positions"] = append(positions, position)
	}
	platforms, _ := targeting["publisher_platforms"].([]string)
	for _, platform := range platforms {
		positions, _ := targeting[platform+"_positions"].([]string)
		if len(positions) == 0 {
			return nil, nil, fmt.Errorf("the ad set names no positions for %s, so its placements cannot each be given an image", platform)
		}
		for _, position := range positions {
			if position == positionStory {
				add(stories, platform, position)
			} else {
				add(others, platform, position)
			}
		}
	}
	return others, stories, nil
}

// checkStoryImagesResolved is the client's own check, before any request: a stored image has its bytes,
// and the two images of a variant are not the same file.
func checkStoryImagesResolved(variants []AdVariant) error {
	for i, v := range variants {
		name := StoryImageField(v)
		if name == "" {
			continue
		}
		field := fmt.Sprintf("variants[%d].%s", i, name)
		if strings.TrimSpace(v.StoryImageURL) == "" && len(v.StoryImageBytes) == 0 {
			return creativeOptionInvalid(field, "the image was not resolved to stored bytes")
		}
		if strings.TrimSpace(v.ImageURL) == "" && len(v.ImageBytes) == 0 {
			return creativeOptionInvalid(fmt.Sprintf("variants[%d].imageAssetId", i), "the image was not resolved to stored bytes")
		}
		if len(v.StoryImageBytes) > 0 && bytes.Equal(v.StoryImageBytes, v.ImageBytes) {
			return creativeOptionInvalid(field, "is the same image as the variant's own; send another one or omit it")
		}
	}
	return nil
}

// applyStoryImage uploads the variant's stored Stories image and turns body into the creative of both
// images. imageHash is the variant's own image's, "" for one sent by URL. The Instagram account moves
// into object_story_spec, where Meta's examples of these creatives have it.
func (c *Client) applyStoryImage(ctx context.Context, body map[string]any, in CampaignInput, v AdVariant, utmURL, imageHash string, uploads *uploadCache) error {
	targeting, err := buildPlacementTargeting(in.Placements)
	if err != nil {
		return err
	}
	others, stories, err := storyPlacementRules(targeting)
	if err != nil {
		return err
	}
	storyHash := ""
	if len(v.StoryImageBytes) > 0 {
		if storyHash, err = uploads.upload(ctx, c, v.StoryImageBytes, v.StoryImageMIME); err != nil {
			return err
		}
	}
	image := func(hash, url, label string) map[string]any {
		out := map[string]any{"adlabels": []map[string]any{{"name": label}}}
		if hash != "" {
			out["hash"] = hash
		} else {
			out["url"] = strings.TrimSpace(url)
		}
		return out
	}
	rule := func(spec map[string]any, label string) map[string]any {
		return map[string]any{"customization_spec": spec, "image_label": map[string]any{"name": label}}
	}
	feed := map[string]any{
		"images":                    []map[string]any{image(imageHash, v.ImageURL, labelDefaultImage), image(storyHash, v.StoryImageURL, labelStoryImage)},
		"bodies":                    []map[string]any{{"text": v.PrimaryText}},
		"titles":                    []map[string]any{{"text": v.Headline}},
		"link_urls":                 []map[string]any{{"website_url": utmURL}},
		"call_to_action_types":      []string{in.CallToAction},
		"ad_formats":                []string{"SINGLE_IMAGE"},
		"optimization_type":         "PLACEMENT",
		"asset_customization_rules": []map[string]any{rule(others, labelDefaultImage), rule(stories, labelStoryImage)},
	}
	if v.Description != "" {
		feed["descriptions"] = []map[string]any{{"text": v.Description}}
	}
	story := map[string]any{"page_id": c.account.PageID}
	if in.InstagramUserID != "" {
		story["instagram_user_id"] = in.InstagramUserID
	}
	delete(body, "instagram_user_id")
	body["object_story_spec"], body["asset_feed_spec"] = story, feed
	return nil
}

// storyHash is the hash of v's uploaded Stories image, "" when none was uploaded.
func (u *uploadCache) storyHash(v AdVariant) string {
	return u.byContent[sha256.Sum256(v.StoryImageBytes)]
}
