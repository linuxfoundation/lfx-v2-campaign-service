// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

const (
	storyAssetID = "22222222-2222-4222-8222-222222222222"
	storyFields  = `"imageAssetId":"` + dynamicAssetID + `","storyImageAssetId":"` + storyAssetID + `"`
	storyOn      = `,"placements":{"Stories":true}`
)

func storyConfig(variant, extra string) string {
	return metaBoostConfig(`"variants":[{"primaryText":"P","headline":"H",` + variant + `}]` + extra)
}

// storyAssets is a brief with two stored assets.
type storyAssets map[string]*model.CreativeAsset

func (s storyAssets) GetAsset(_ context.Context, _, _, id string) (*model.CreativeAsset, error) {
	if a := s[id]; a != nil {
		return a, nil
	}
	return nil, domain.ErrNotFound
}

func (s storyAssets) GetAssetSize(_ context.Context, _, _, id string) (int64, error) {
	if a := s[id]; a != nil {
		return int64(len(a.Bytes)), nil
	}
	return 0, domain.ErrNotFound
}

// TestMeta_PreflightCreate_StoryImage: every wrong shape and everything it cannot be sent with is a
// synchronous 400.
func TestMeta_PreflightCreate_StoryImage(t *testing.T) {
	for _, env := range []string{constants.EnvMetaStoryImageEnabled, constants.EnvMetaCarouselEnabled, constants.EnvMetaBoostPostEnabled, constants.EnvMetaLeadFormsEnabled,
		constants.EnvMetaDynamicCreativeEnabled, constants.EnvMetaAdvantageCreativeEnabled, constants.EnvMetaAdvantagePlacementsEnabled, constants.EnvMetaMorePlacementsEnabled,
		constants.EnvMetaVideoEnabled, constants.EnvMetaVideoThumbnailEnabled} {
		t.Setenv(env, "true")
	}
	const field = "metaConfig.variants[0].storyImageAssetId: "
	runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
		{name: "assets", config: storyConfig(storyFields, storyOn)},
		{name: "urls", config: storyConfig(`"imageUrl":"https://x.org/a.png","storyImageUrl":"https://x.org/b.png"`, storyOn)},
		{name: "null and blank", config: storyConfig(`"storyImageAssetId":null,"storyImageUrl":" "`, "")},
		{name: "awareness, more placements", config: storyConfig(storyFields, `,"objective":"awareness","placements":{"Stories":true,"FacebookMarketplace":true,"InstagramExploreHome":true}`)},
		{name: "audience network", config: storyConfig(storyFields, `,"placements":{"Stories":true,"AudienceNetwork":true}`), want: "metaConfig.placements.AudienceNetwork: "},
		{name: "numeric asset", config: storyConfig(`"imageUrl":"https://x.org/a.png","storyImageAssetId":7`, storyOn), want: `variants[0]."storyImageAssetId" must be a string`},
		{name: "numeric url", config: storyConfig(`"imageUrl":"https://x.org/a.png","StoryImageURL":7`, storyOn), want: `variants[0]."StoryImageURL" must be a string`},
		{name: "malformed asset", config: storyConfig(`"imageUrl":"https://x.org/a.png","storyImageAssetId":"7"`, storyOn), want: field + `"7" is not a valid asset id`},
		{name: "both", config: storyConfig(storyFields+`,"storyImageUrl":"https://x.org/b.png"`, storyOn), want: field + "send either"},
		{name: "no own image", config: storyConfig(`"storyImageAssetId":"`+storyAssetID+`"`, storyOn), want: field + "needs the variant's own image"},
		{name: "same asset", config: storyConfig(`"imageAssetId":"`+storyAssetID+`","storyImageAssetId":"`+storyAssetID+`"`, storyOn), want: field + "is the variant's own image"},
		{name: "stories off", config: storyConfig(storyFields, ""), want: field + "needs the Stories placement, which is off by default"},
		{name: "stories alone", config: storyConfig(storyFields, `,"placements":{"Stories":true,"FacebookFeed":false,"InstagramFeed":false}`), want: field + "needs a placement besides Stories"},
		{name: "reels", config: storyConfig(storyFields, `,"placements":{"Stories":true,"Reels":true}`), want: "metaConfig.placements.Reels: "},
		{name: "threads", config: storyConfig(storyFields, `,"placements":{"Stories":true,"ThreadsFeed":true}`), want: "metaConfig.placements.ThreadsFeed: "},
		{name: "messenger", config: storyConfig(storyFields, `,"placements":{"Stories":true,"MessengerInbox":true}`), want: "metaConfig.placements.MessengerInbox: "},
		{name: "advantage placements", config: storyConfig(storyFields, `,"advantagePlacements":true`), want: field + "cannot be combined with advantagePlacements"},
		{name: "engagement", config: storyConfig(storyFields, storyOn+`,"objective":"engagement"`), want: field + "needs one of the objectives"},
		{name: "lead form", config: storyConfig(storyFields, storyOn+`,"objective":"leads","leadFormId":"123"`), want: field + "cannot be combined with leadFormId"},
		{name: "advantage creative", config: storyConfig(storyFields, storyOn+`,"advantageCreative":true`), want: field + "cannot be combined with advantageCreative"},
		{name: "video", config: storyConfig(storyFields+`,"videoAssetId":"`+metaVideoAssetID+`"`, storyOn), want: field + "works on single-image ads only"},
		{name: "carousel", config: metaBoostConfig(`"format":"carousel","variants":[{"primaryText":"P","headline":"H",` + storyFields + `},{"headline":"H","imageUrl":"https://x.org/a.png"}]` + storyOn),
			want: field + "works on single-image ads only"},
		{name: "boost", config: storyConfig(storyFields, storyOn+`,"objective":"awareness",`+metaBoostFields), want: "variants"},
		{name: "dynamic creative", config: storyConfig(storyFields, storyOn+`,`+dynamicConversion+`,`+dynamicBlock), want: "metaConfig.dynamicCreative: cannot be combined with variants"},
	})
}

// TestMeta_StoryImageRefusedWhileTheFlagIsOff: only the exact value "true" turns either field on; otherwise
// the 400 names the flag and Dispatch sends nothing.
func TestMeta_StoryImageRefusedWhileTheFlagIsOff(t *testing.T) {
	for _, v := range []string{"", "false", "TRUE", "1", " true"} {
		t.Setenv(constants.EnvMetaStoryImageEnabled, v)
		for name, cfg := range map[string]string{
			"storyImageAssetId": storyConfig(storyFields, storyOn),
			"storyImageUrl":     storyConfig(`"imageUrl":"https://x.org/a.png","storyImageUrl":"https://x.org/b.png"`, storyOn),
		} {
			api := &metaDynamicAPI{}
			d := api.start(t, storedPNG())
			err := d.PreflightCreate(context.Background(), "cncf", model.ProviderMetaAds, json.RawMessage(cfg))
			if !errors.Is(err, domain.ErrCreateConfigInvalid) || !strings.Contains(err.Error(), name+" is disabled on this deployment ("+constants.EnvMetaStoryImageEnabled) {
				t.Errorf("flag %q: PreflightCreate = %v, want a 400 naming the flag", v, err)
			}
			if camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, json.RawMessage(cfg)); camp != nil || !isNoUpstreamCreate(err) {
				t.Errorf("flag %q: Dispatch = %+v, %v; want nothing created", v, camp, err)
			}
			if _, n := api.sent(); n != 0 {
				t.Errorf("flag %q: %d requests, want none", v, n)
			}
		}
	}
}

// TestMeta_StoryImageDispatch: each stored image reaches its own slot, and the stored config keeps the
// asset id and no signed URL.
func TestMeta_StoryImageDispatch(t *testing.T) {
	t.Setenv(constants.EnvMetaStoryImageEnabled, "true")
	run := func(assets storyAssets, variant string) (*metaDynamicAPI, *model.Campaign, error) {
		api := &metaDynamicAPI{}
		d := api.start(t, nil)
		d.SetCreativeAssetRepo(assets)
		camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, json.RawMessage(storyConfig(variant, storyOn)))
		return api, camp, err
	}
	png := func(b string) *model.CreativeAsset {
		return &model.CreativeAsset{MimeType: "image/png", Bytes: []byte(b)}
	}

	api, camp, err := run(storyAssets{storyAssetID: png("story-file")}, `"imageUrl":"https://x.org/a.png?sig=s3cret","storyImageAssetId":"`+storyAssetID+`"`)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	sent, _ := api.sent()
	if !strings.Contains(sent["adimages"], "story-file") || !strings.Contains(sent["adcreatives"], `{"adlabels":[{"name":"story_image"}],"hash":"abc"}`) {
		t.Errorf("sent = %v", sent)
	}
	if snap := string(camp.ConfigSnapshot); !strings.Contains(snap, `"StoryImageAssetID":"`+storyAssetID+`"`) || camp.Status != campaignStatusCreated || !strings.Contains(string(camp.Result), `"StoryImageHash":"abc"`) {
		t.Errorf("status = %q, snapshot = %s, result = %s", camp.Status, snap, camp.Result)
	}

	_, camp, err = run(nil, `"imageUrl":"https://x.org/a.png","storyImageUrl":"https://x.org/b.png?sig=s3cret"`)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if snap := string(camp.ConfigSnapshot); strings.Contains(snap, "s3cret") || !strings.Contains(snap, `"StoryImageURL":"https://x.org`) {
		t.Errorf("snapshot = %s", snap)
	}

	for want, story := range map[string]*model.CreativeAsset{
		"references creative asset " + storyAssetID + ", which does not exist for this brief": nil,
		"not an image":                           {MimeType: model.MimeTypeMP4, Bytes: []byte("mp4")},
		"is the same image as the variant's own": png("feed-file"),
	} {
		api, camp, err := run(storyAssets{dynamicAssetID: png("feed-file"), storyAssetID: story}, storyFields)
		if camp != nil || !isNoUpstreamCreate(err) || !strings.Contains(err.Error(), want) {
			t.Errorf("Dispatch = %+v, %v; want %q", camp, err, want)
		}
		if sent, _ := api.sent(); len(sent) != 0 {
			t.Errorf("sent = %v, want nothing", sent)
		}
	}
}

// TestMeta_NoStoryImageChangesNothing: absent, null or blank, with the flag on or off, a create sends the
// same bodies, and one without the fields stores nothing new.
func TestMeta_NoStoryImageChangesNothing(t *testing.T) {
	run := func(flag, variant string) (map[string]string, *model.Campaign) {
		t.Setenv(constants.EnvMetaStoryImageEnabled, flag)
		api := &metaDynamicAPI{}
		camp, err := api.start(t, storedPNG()).Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, json.RawMessage(storyConfig(variant, storyOn)))
		if err != nil {
			t.Fatalf("Dispatch: %v", err)
		}
		sent, _ := api.sent()
		delete(sent, "adimages") // its multipart boundary is random
		return sent, camp
	}
	const own = `"imageAssetId":"` + dynamicAssetID + `"`
	want, plain := run("", own)
	if text := string(plain.Result) + string(plain.ConfigSnapshot); strings.Contains(text, "StoryImage") || strings.Contains(want["adcreatives"], "asset_feed_spec") {
		t.Errorf("recorded %s, sent %s", text, want["adcreatives"])
	}
	for _, flag := range []string{"", "true"} {
		for _, variant := range []string{own, own + `,"storyImageAssetId":null,"storyImageUrl":""`} {
			got, camp := run(flag, variant)
			if !maps.Equal(got, want) || string(camp.ConfigSnapshot) != string(plain.ConfigSnapshot) {
				t.Errorf("flag %q, %s: sent %v\nwant %v\nstored %s", flag, variant, got, want, camp.ConfigSnapshot)
			}
		}
	}
}
