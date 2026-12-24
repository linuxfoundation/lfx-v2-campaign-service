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
		{name: "desktop, Instagram explore only", config: cfg(feedsOff+`"InstagramExplore":true`, `,"targeting":{"devicePlatforms":["desktop"]}`), want: "devicePlatforms [desktop] reaches no one"},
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

func TestMeta_AddMetaAd_VideoOnARightColumnCampaign(t *testing.T) {
	metaAddFlags(t)
	row := metaAddRow()
	row.ConfigSnapshot = []byte(strings.Replace(metaAddSnapshotJSON, `{`, `{"placements":{"FacebookFeed":false,"InstagramFeed":false,"FacebookRightColumn":true},`, 1))
	api := &metaAddAPI{}
	_, err := runMetaAdd(t, api, row, metaAddBrief(), metaAdd(func(a *model.MetaAdAdd) { a.VideoAssetID = metaVideoAssetID }), nil)
	if !errors.Is(err, domain.ErrMetaAdAddInvalid) || !strings.Contains(err.Error(), "right column") || len(api.requests()) != 0 {
		t.Errorf("AddMetaAd = %v after %v, want a refusal and no request", err, api.requests())
	}
}
