// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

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
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

func TestMeta_PreflightCreate_MorePlacements(t *testing.T) {
	const feedsOff = `"FacebookFeed":false,"InstagramFeed":false,`
	cfg := func(placements, extra string) string {
		return `{"metaConfig":{"placements":{` + placements + `}` + extra + `}}`
	}
	t.Setenv(constants.EnvMetaVideoEnabled, "true")
	t.Setenv(constants.EnvMetaCarouselEnabled, "true")
	t.Setenv(constants.EnvMetaCarouselVideoEnabled, "true")
	t.Setenv(constants.EnvMetaDeviceTargetingEnabled, "true")
	t.Setenv(constants.EnvMetaMorePlacementsEnabled, "TRUE")
	const disabled = `is disabled on this deployment (META_MORE_PLACEMENTS_ENABLED is not "true")`
	runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
		{name: "off, true", config: cfg(`"FacebookMarketplace":true`, ``), want: "metaConfig.placements.FacebookMarketplace " + disabled},
		{name: "off, false", config: cfg(`"threadsFeed":false`, ``), want: "metaConfig.placements.ThreadsFeed " + disabled},
		{name: "off, null", config: cfg(`"ThreadsFeed":null`, ``)},
		{name: "off, today's placements", config: cfg(`"Reels":true,"AudienceNetwork":true`, ``)},
		{name: "off, an unknown key", config: cfg(`"Billboard":true`, ``)},
		{name: "off, audience network alone", config: cfg(feedsOff+`"AudienceNetwork":true`, ``), want: "metaConfig.placements.AudienceNetwork: "},
		{name: "off, a string", config: cfg(`"Stories":"true"`, ``), want: `"placements" must be an object of booleans`},
	})
	t.Setenv(constants.EnvMetaMorePlacementsEnabled, "true")
	runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
		{name: "marketplace, feeds by default", config: cfg(`"FacebookMarketplace":true`, ``)},
		{name: "marketplace, no feed", config: cfg(`"FacebookMarketplace":true,"FacebookFeed":false`, ``), want: "turn FacebookFeed on or FacebookMarketplace off"},
		{name: "threads, no Instagram feed", config: cfg(`"ThreadsFeed":true,"InstagramFeed":false`, ``), want: "metaConfig.placements.ThreadsFeed: "},
		{name: "a number", config: cfg(`"InstagramSearch":1`, ``), want: `"placements" must be an object of booleans`},
		{name: "right column, awareness", config: cfg(`"FacebookRightColumn":true`, `,"objective":"awareness"`), want: "metaConfig.placements.FacebookRightColumn: "},
		{name: "in-stream, conversions", config: cfg(`"FacebookInstreamVideo":true`, `,"objective":"conversions","pixelId":"1"`), want: "metaConfig.placements.FacebookInstreamVideo: "},
		{name: "right column alone, video", config: cfg(feedsOff+`"FacebookRightColumn":true`, `,"variants":[{"videoAssetId":"`+metaVideoAssetID+`"}]`), want: "only placement of a video ad"},
		{name: "right column alone, carousel with a video card", config: cfg(feedsOff+`"FacebookRightColumn":true`, `,"format":" Carousel ","variants":[{"primaryText":"P","headline":"A","imageUrl":"https://cdn.example.org/k.png"},{"headline":"B","videoAssetId":"`+metaVideoAssetID+`"}]`)},
		{name: "the removed Explore feed", config: cfg(`"InstagramExplore":true`, ``), want: "metaConfig.placements.InstagramExplore: "},
		{name: "desktop, Instagram explore home only", config: cfg(feedsOff+`"InstagramExploreHome":true`, `,"targeting":{"devicePlatforms":["desktop"]}`), want: "devicePlatforms [desktop] reaches no one"},
		{name: "beside Advantage+", config: cfg(`"ThreadsFeed":false`, `,"advantagePlacements":true`), want: "metaConfig.advantagePlacements"},
	})
}

func TestMeta_DispatchMorePlacements(t *testing.T) {
	t.Setenv(constants.EnvMetaMorePlacementsEnabled, "true")
	got := dispatchMetaAdSetTargeting(t, `"placements":{"FacebookMarketplace":true,"ThreadsFeed":true}`)
	delete(got, "geo_locations")
	want := map[string]any{
		"publisher_platforms": []any{"facebook", "instagram", "threads"},
		"facebook_positions":  []any{"feed", "marketplace"},
		"instagram_positions": []any{"stream"},
		"threads_positions":   []any{"threads_stream"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("targeting = %v, want %v", got, want)
	}

	// A path that skipped PreflightCreate is refused before any request.
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected Meta request %s", r.URL)
	}))
	defer srv.Close()
	d := NewMetaDispatcher(fakeConnReader{conn: activeMetaConn(goodMetaCreds)}, identityEncryptor{}, meta.WithBaseURL(srv.URL))
	for flag, placements := range map[string]string{
		"false": `{"FacebookMarketplace":true}`,
		"true":  `{"FacebookFeed":false,"InstagramFeed":false,"AudienceNetwork":true}`,
	} {
		t.Setenv(constants.EnvMetaMorePlacementsEnabled, flag)
		_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, json.RawMessage(`{"metaConfig":{"placements":`+placements+`}}`))
		var nuc interface{ NoUpstreamCreate() bool }
		if !errors.As(err, &nuc) || !nuc.NoUpstreamCreate() || !strings.Contains(err.Error(), "metaConfig.placements.") {
			t.Errorf("%s: %v, want a NoUpstreamCreate refusal", placements, err)
		}
	}
}

// The snapshot of a config without a new placement is as before; one that is set is recorded.
func TestMeta_MorePlacementsSnapshot(t *testing.T) {
	for in, want := range map[string]string{
		`{"Reels":true}`: `{"FacebookFeed":null,"InstagramFeed":null,"Stories":null,"Reels":true,"AudienceNetwork":null,"MessengerInbox":null}`,
		`{"ThreadsFeed":true,"FacebookSearch":false}`: `{"FacebookFeed":null,"InstagramFeed":null,"Stories":null,"Reels":null,"AudienceNetwork":null,"MessengerInbox":null,` +
			`"FacebookSearch":false,"ThreadsFeed":true}`,
	} {
		var cfg metaConfig
		if err := json.Unmarshal([]byte(`{"placements":`+in+`}`), &cfg); err != nil {
			t.Fatal(err)
		}
		if got, err := json.Marshal(metaSnapshotConfig(cfg).Placements); err != nil || string(got) != want {
			t.Errorf("%s: snapshot %s, %v; want %s", in, got, err, want)
		}
	}
}

// A video ad is checked against the placements Meta reports, whatever the snapshot says.
func TestMeta_AddMetaAd_VideoReadsTheLivePlacements(t *testing.T) {
	metaAddFlags(t)
	const onlyRight = `{"placements":{"FacebookFeed":false,"InstagramFeed":false,"FacebookRightColumn":true},`
	adSet := func(targeting string) string {
		return `{"id":"888","campaign_id":"555","status":"PAUSED","targeting":` + targeting + `}`
	}
	for name, tc := range map[string]struct {
		snapshot, adSet string
		image           bool
		want            string // "" when the ad is added
	}{
		"right column alone, not in the snapshot": {`{`, adSet(`{"publisher_platforms":["facebook"],"facebook_positions":["right_hand_column"]}`), false, "right column"},
		"right column alone, an image ad":         {onlyRight, adSet(`{"publisher_platforms":["facebook"],"facebook_positions":["right_hand_column"]}`), true, ""},
		"only the snapshot says so":               {onlyRight, adSet(`{"publisher_platforms":["facebook"],"facebook_positions":["feed","right_hand_column"]}`), false, ""},
		"another platform too":                    {onlyRight, adSet(`{"publisher_platforms":["facebook","instagram"],"facebook_positions":["right_hand_column"]}`), false, ""},
		"every Facebook position":                 {onlyRight, adSet(`{"publisher_platforms":["facebook"]}`), false, ""},
		"no targeting reported":                   {`{`, `{"id":"888","campaign_id":"555","status":"PAUSED"}`, false, "targeting"},
	} {
		t.Run(name, func(t *testing.T) {
			row := metaAddRow()
			row.ConfigSnapshot = []byte(strings.Replace(metaAddSnapshotJSON, `{`, tc.snapshot, 1))
			api := &metaAddAPI{answers: map[string]metaAddAnswer{"GET /888": {body: tc.adSet}}}
			asset := &model.CreativeAsset{ID: metaVideoAssetID, Bytes: []byte("MP4"), MimeType: model.MimeTypeMP4}
			edit := func(a *model.MetaAdAdd) { a.VideoAssetID = metaVideoAssetID }
			if tc.image {
				asset, edit = metaAddImage, func(a *model.MetaAdAdd) { a.ImageAssetID = metaVideoAssetID }
			}
			_, err := runMetaAdd(t, api, row, metaAddBrief(), metaAdd(edit), asset)
			if tc.want == "" {
				if err != nil {
					t.Errorf("AddMetaAd = %v, want the ad added", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || len(api.writes()) != 0 {
				t.Errorf("AddMetaAd = %v after %v, want a refusal and no write", err, api.writes())
			}
			if tc.want == "right column" && !errors.Is(err, domain.ErrMetaAdAddInvalid) {
				t.Errorf("AddMetaAd = %v, want ErrMetaAdAddInvalid", err)
			}
		})
	}
}
