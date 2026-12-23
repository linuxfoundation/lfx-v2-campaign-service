// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// liCaptionsAssetID is the stored SRT caption file the #1068 tests name beside the msAssetID video.
const liCaptionsAssetID = "5e4d3c2b-1a09-4f8e-9d7c-6b5a4f3e2d1c"

// liTestSRT is a valid one-cue SRT file.
const liTestSRT = "1\r\n00:00:01,000 --> 00:00:03,000\r\nWelcome\r\n"

// liVideoAndCaptionsAssets serves the MP4, the thumbnail PNG and an SRT under liCaptionsAssetID.
func liVideoAndCaptionsAssets(t *testing.T) *multiCreativeAssets {
	a := liVideoAndThumbAssets(t)
	a.assets[liCaptionsAssetID] = &model.CreativeAsset{ID: liCaptionsAssetID, MimeType: model.MimeTypeSRT, Bytes: []byte(liTestSRT)}
	return a
}

func liCaptionsVariant(captions string) string {
	return liVariant(`"videoAssetId":"` + msAssetID + `","captionsAssetId":"` + captions + `"`)
}

// TestLinkedInVideoCaptions_DispatchEndToEnd (#1068): with the flag on, a video variant naming a
// stored SRT asks initializeUpload for captions, PUTs the file to the returned URL once (two
// variants share the video and the captions) before finalizeUpload, and creates the posts; the
// snapshot keeps the canonical captions id, which the asset-deletion guard reads.
func TestLinkedInVideoCaptions_DispatchEndToEnd(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsVideoEnabled, "true")
	t.Setenv(constants.EnvLinkedInAdsVideoCaptionsEnabled, "true")
	api := newLIVideoAPI(t)
	assets := liVideoAndCaptionsAssets(t)
	d := newLIVideoDispatcher(api, assets, nil)
	cfg := liImageConfig(liCaptionsVariant(liCaptionsAssetID), liCaptionsVariant(strings.ToUpper(liCaptionsAssetID)))

	if err := d.PreflightCreate(context.Background(), "cncf", model.ProviderLinkedInAds, cfg); !errors.Is(err, domain.ErrPreflightNotApplicable) {
		t.Fatalf("PreflightCreate = %v, want ErrPreflightNotApplicable", err)
	}
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, cfg)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if camp.Status != campaignStatusCreated {
		t.Errorf("status = %q, want %q", camp.Status, campaignStatusCreated)
	}
	inits := api.find("POST /videos?action=initializeUpload")
	if len(inits) != 1 {
		t.Fatalf("initializeUpload calls = %d, want 1", len(inits))
	}
	req, _ := decodeJSON(t, inits[0].body)["initializeUploadRequest"].(map[string]any)
	if req["uploadCaptions"] != true || req["uploadThumbnail"] != false {
		t.Errorf("initializeUploadRequest = %v, want uploadCaptions true and uploadThumbnail false", req)
	}
	capts := api.find("PUT /dms-uploads/CAPT/1")
	if len(capts) != 1 || !bytes.Equal(capts[0].body, []byte(liTestSRT)) {
		t.Fatalf("captions PUTs = %d, want 1 carrying the stored SRT", len(capts))
	}
	if ci, fi := api.index("PUT /dms-uploads/CAPT/1"), api.index("POST /videos?action=finalizeUpload"); ci < 0 || ci > fi {
		t.Errorf("captions PUT at %d, finalize at %d; want the captions first", ci, fi)
	}
	if got := len(api.find("POST /posts")); got != 2 {
		t.Errorf("dark posts = %d, want 2", got)
	}
	if !strings.Contains(string(camp.ConfigSnapshot), `"CaptionsAssetID":"`+liCaptionsAssetID+`"`) {
		t.Errorf("snapshot must store the canonical captions id: %s", camp.ConfigSnapshot)
	}
}

// TestLinkedInVideoCaptions_RefusedBeforeAnythingIsCreated (#1068): the flag, the request shape and
// the stored file are all decided before any LinkedIn request, the reservation is released, and
// the shape refusals are PreflightCreate's synchronous 400 too.
func TestLinkedInVideoCaptions_RefusedBeforeAnythingIsCreated(t *testing.T) {
	good := liCaptionsVariant(liCaptionsAssetID)
	withAsset := func(mut func(*model.CreativeAsset)) func(*testing.T) *multiCreativeAssets {
		return func(t *testing.T) *multiCreativeAssets {
			a := liVideoAndCaptionsAssets(t)
			mut(a.assets[liCaptionsAssetID])
			return a
		}
	}
	cases := []struct {
		name      string
		flag      string
		assets    func(*testing.T) *multiCreativeAssets
		variants  []string
		preflight bool
		wantErr   string // text only the guard under test refuses with
	}{
		{"feature off", "", liVideoAndCaptionsAssets, []string{good}, true, constants.EnvLinkedInAdsVideoCaptionsEnabled},
		{"feature misspelled", "TRUE", liVideoAndCaptionsAssets, []string{good}, true, constants.EnvLinkedInAdsVideoCaptionsEnabled},
		{"numeric id", "true", liVideoAndCaptionsAssets, []string{liVariant(`"videoAssetId":"` + msAssetID + `","captionsAssetId":7`)}, true, "captionsAssetId"},
		{"malformed id", "true", liVideoAndCaptionsAssets, []string{liCaptionsVariant("not-a-uuid")}, true, "captionsAssetId \"not-a-uuid\" is not a valid asset id"},
		{"without a video", "true", liVideoAndCaptionsAssets, []string{liVariant(`"captionsAssetId":"` + liCaptionsAssetID + `"`)}, true, "captionsAssetId without a videoAssetId"},
		{"two caption files for one video", "true", liVideoAndCaptionsAssets, []string{good, liVariant(`"videoAssetId":"` + msAssetID + `"`)}, true, "different captionsAssetId"},
		{"captions are the video", "true", liVideoAndCaptionsAssets, []string{liCaptionsVariant(msAssetID)}, true, "as its captionsAssetId and as its video or thumbnail"},
		{"captions are the thumbnail", "true", liVideoAndCaptionsAssets, []string{liVariant(`"videoAssetId":"` + msAssetID + `","thumbnailAssetId":"` + liThumbAssetID + `","captionsAssetId":"` + liThumbAssetID + `"`)}, true, "as its captionsAssetId and as its video or thumbnail"},
		{"captions are a PNG", "true", withAsset(func(a *model.CreativeAsset) { a.MimeType = model.MimeTypePNG }), []string{good}, false, "captions are an SRT file"},
		{"captions are not a usable SRT", "true", withAsset(func(a *model.CreativeAsset) { a.Bytes = []byte("WEBVTT\n") }), []string{good}, false, "creative asset " + liCaptionsAssetID + ": linkedin-ads: the video captions are not a usable SRT file"},
		{"captions over the ceiling", "true", withAsset(func(a *model.CreativeAsset) { a.Bytes = append(a.Bytes, make([]byte, 1_000_000)...) }), []string{good}, false, "video captions are at most"},
		{"captions missing", "true", func(t *testing.T) *multiCreativeAssets {
			a := liVideoAndCaptionsAssets(t)
			delete(a.assets, liCaptionsAssetID)
			return a
		}, []string{good}, false, "does not exist for this brief"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsVideoEnabled, "true")
			t.Setenv(constants.EnvLinkedInAdsVideoThumbnailEnabled, "true")
			t.Setenv(constants.EnvLinkedInAdsVideoCaptionsEnabled, tc.flag)
			api := newLIVideoAPI(t)
			reserver := NewAssetReserver(10<<20, testAssetReserveWait)
			d := newLIVideoDispatcher(api, tc.assets(t), reserver)
			cfg := liImageConfig(tc.variants...)
			perr := d.PreflightCreate(context.Background(), "cncf", model.ProviderLinkedInAds, cfg)
			if tc.preflight != !errors.Is(perr, domain.ErrPreflightNotApplicable) {
				t.Errorf("PreflightCreate = %v, want refused=%v", perr, tc.preflight)
			}
			if tc.preflight && !errors.Is(perr, domain.ErrCreateConfigInvalid) {
				t.Errorf("PreflightCreate = %v, want ErrCreateConfigInvalid (a 400)", perr)
			}
			camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, cfg)
			if camp != nil || !isNoUpstreamCreate(err) {
				t.Fatalf("want a NoUpstreamCreate refusal, got camp=%v err=%v", camp, err)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("Dispatch refusal = %v, want it to say %q", err, tc.wantErr)
			}
			if n := api.total(); n != 0 {
				t.Errorf("%d request(s) reached LinkedIn; refused captions must send none", n)
			}
			if rel, ok := reserver.reserve(context.Background(), 10<<20); !ok {
				t.Error("a refused dispatch leaked its asset reservation")
			} else {
				rel()
			}
		})
	}
}

// TestAddLinkedInCreative_VideoCaptions (#1068): with the flag on, captions are asked for and
// uploaded with the new creative's video; absent, the initializeUpload body is what it was before.
func TestAddLinkedInCreative_VideoCaptions(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsVideoEnabled, "true")
	t.Setenv(constants.EnvLinkedInAdsVideoCaptionsEnabled, "true")
	for _, withCaptions := range []bool{true, false} {
		api := &liAddAPI{campaign: liCampaignJSON()}
		assets := liAddThumbAssets(t)
		assets[liCaptionsAssetID] = &model.CreativeAsset{ID: liCaptionsAssetID, MimeType: model.MimeTypeSRT, Bytes: []byte(liTestSRT)}
		d := liAddThumbDispatcher(t, api, assets)
		add := liAdd()
		add.VideoAssetID = msAssetID
		if withCaptions {
			add.CaptionsAssetID = liCaptionsAssetID
		}
		res, err := d.AddLinkedInCreative(context.Background(), "proj", model.ProviderLinkedInAds, liAddRow(liAddVideoSnapshot), liAddBrief(), add)
		if err != nil || res.CreativeID != "950" {
			t.Fatalf("withCaptions=%v: AddLinkedInCreative = %+v, %v", withCaptions, res, err)
		}
		api.mu.Lock()
		puts := append([][]byte(nil), api.captionsPuts...)
		inits := append([]string(nil), api.initBodies...)
		api.mu.Unlock()
		wantInit := `"uploadCaptions":false`
		if withCaptions {
			wantInit = `"uploadCaptions":true`
		}
		if len(inits) != 1 || !strings.Contains(inits[0], wantInit) {
			t.Errorf("withCaptions=%v: initializeUpload bodies = %q, want one carrying %s", withCaptions, inits, wantInit)
		}
		if withCaptions && (len(puts) != 1 || string(puts[0]) != liTestSRT) {
			t.Errorf("captions PUTs = %q, want one carrying the stored SRT", puts)
		}
		if !withCaptions && len(puts) != 0 {
			t.Errorf("captions PUTs = %q with no captions named", puts)
		}
	}
}

// TestAddLinkedInCreative_VideoCaptionsRefused (#1068): unusable captions are refused before
// anything is sent to LinkedIn, never dropped.
func TestAddLinkedInCreative_VideoCaptionsRefused(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsVideoEnabled, "true")
	for name, tc := range map[string]struct {
		flag     string
		snapshot string
		mut      func(*model.LinkedInCreativeAdd)
		want     string
	}{
		"flag off": {"", liAddVideoSnapshot, func(a *model.LinkedInCreativeAdd) { a.VideoAssetID, a.CaptionsAssetID = msAssetID, liCaptionsAssetID },
			constants.EnvLinkedInAdsVideoCaptionsEnabled},
		"no video": {"true", liImageSnapshot, func(a *model.LinkedInCreativeAdd) { a.CaptionsAssetID = liCaptionsAssetID }, "captionsAssetId without a videoAssetId"},
		"a video named as the captions": {"true", liAddVideoSnapshot, func(a *model.LinkedInCreativeAdd) { a.VideoAssetID, a.CaptionsAssetID = msAssetID, liAddSecondMP4 },
			"captions are an SRT file"},
		"not a uuid": {"true", liAddVideoSnapshot, func(a *model.LinkedInCreativeAdd) { a.VideoAssetID, a.CaptionsAssetID = msAssetID, "capt" }, `captionsAssetId "capt" is not a valid asset id`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsVideoCaptionsEnabled, tc.flag)
			api := &liAddAPI{campaign: liCampaignJSON()}
			assets := liAddThumbAssets(t)
			assets[liCaptionsAssetID] = &model.CreativeAsset{ID: liCaptionsAssetID, MimeType: model.MimeTypeSRT, Bytes: []byte(liTestSRT)}
			d := liAddThumbDispatcher(t, api, assets)
			add := liAdd()
			tc.mut(&add)
			_, err := d.AddLinkedInCreative(context.Background(), "proj", model.ProviderLinkedInAds, liAddRow(tc.snapshot), liAddBrief(), add)
			msg, pre := domain.AsPreflightRefusal(err)
			if !errors.Is(err, domain.ErrLinkedInCreativeAddInvalid) || !pre || !strings.Contains(msg, tc.want) {
				t.Fatalf("err = %v (refusal %q), want an add refusal containing %q", err, msg, tc.want)
			}
			api.mu.Lock()
			n := api.requests
			api.mu.Unlock()
			if n != 0 {
				t.Errorf("%d LinkedIn request(s), uploads included, for a refused add", n)
			}
		})
	}
}
