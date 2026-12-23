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

// liThumbAssetID is the stored thumbnail image the #1044 tests name beside the msAssetID video.
const liThumbAssetID = "0b9e8d7c-6a5b-4c3d-8e2f-1a0b9c8d7e6f"

// liVideoAndThumbAssets serves the MP4 under msAssetID and a 1280x720 PNG under liThumbAssetID.
func liVideoAndThumbAssets(t *testing.T) *multiCreativeAssets {
	return &multiCreativeAssets{assets: map[string]*model.CreativeAsset{
		msAssetID:      {ID: msAssetID, MimeType: model.MimeTypeMP4, Bytes: liTestMP4(liVideoSize)},
		liThumbAssetID: {ID: liThumbAssetID, MimeType: model.MimeTypePNG, Bytes: msTestPNG(t, 1280, 720)},
	}}
}

func liThumbVariant(thumb string) string {
	return liVariant(`"videoAssetId":"` + msAssetID + `","thumbnailAssetId":"` + thumb + `"`)
}

// TestLinkedInVideoThumbnail_DispatchEndToEnd (#1044): with the flag on, a video variant naming a
// stored PNG asks initializeUpload for a thumbnail, PUTs the PNG to the returned URL once (two
// variants share the video and the thumbnail) before finalizeUpload, and creates the posts; the
// snapshot keeps the canonical thumbnail id, which the asset-deletion guard reads.
func TestLinkedInVideoThumbnail_DispatchEndToEnd(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsVideoEnabled, "true")
	t.Setenv(constants.EnvLinkedInAdsVideoThumbnailEnabled, "true")
	api := newLIVideoAPI(t)
	assets := liVideoAndThumbAssets(t)
	d := newLIVideoDispatcher(api, assets, nil)
	cfg := liImageConfig(liThumbVariant(liThumbAssetID), liThumbVariant(strings.ToUpper(liThumbAssetID)))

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
	if req["uploadThumbnail"] != true || req["uploadCaptions"] != false {
		t.Errorf("initializeUploadRequest = %v, want uploadThumbnail true", req)
	}
	thumbs := api.find("PUT /dms-uploads/THUMB/1")
	if len(thumbs) != 1 || !bytes.Equal(thumbs[0].body, assets.assets[liThumbAssetID].Bytes) {
		t.Fatalf("thumbnail PUTs = %d, want 1 carrying the stored PNG", len(thumbs))
	}
	if ti, fi := api.index("PUT /dms-uploads/THUMB/1"), api.index("POST /videos?action=finalizeUpload"); ti < 0 || ti > fi {
		t.Errorf("thumbnail PUT at %d, finalize at %d; want the thumbnail first", ti, fi)
	}
	if got := len(api.find("POST /posts")); got != 2 {
		t.Errorf("dark posts = %d, want 2", got)
	}
	if !strings.Contains(string(camp.ConfigSnapshot), liThumbAssetID) || strings.Contains(string(camp.ConfigSnapshot), strings.ToUpper(liThumbAssetID)) {
		t.Errorf("snapshot must store the canonical thumbnail id: %s", camp.ConfigSnapshot)
	}
	if strings.Contains(string(camp.Result), "sig=") {
		t.Error("a signed upload URL leaked into the result")
	}
}

// TestLinkedInVideoThumbnail_RefusedBeforeAnythingIsCreated (#1044): the flag, the request shape
// and the stored thumbnail are all decided before any LinkedIn request, the reservation is
// released, and the shape refusals are PreflightCreate's synchronous 400 too.
func TestLinkedInVideoThumbnail_RefusedBeforeAnythingIsCreated(t *testing.T) {
	good := liThumbVariant(liThumbAssetID)
	withAsset := func(mut func(*model.CreativeAsset)) func(*testing.T) *multiCreativeAssets {
		return func(t *testing.T) *multiCreativeAssets {
			a := liVideoAndThumbAssets(t)
			mut(a.assets[liThumbAssetID])
			return a
		}
	}
	cases := []struct {
		name      string
		flag      string
		assets    func(*testing.T) *multiCreativeAssets
		variants  []string
		preflight bool
		// wantErr, when set, is text only the guard under test refuses with, so a later check
		// (the client's, or ValidateVideoThumbnail) cannot keep the case green on its own.
		wantErr string
	}{
		{"feature off", "", liVideoAndThumbAssets, []string{good}, true, ""},
		{"feature misspelled", "TRUE", liVideoAndThumbAssets, []string{good}, true, ""},
		{"malformed id", "true", liVideoAndThumbAssets, []string{liThumbVariant("not-a-uuid")}, true, ""},
		{"numeric id", "true", liVideoAndThumbAssets, []string{liVariant(`"videoAssetId":"` + msAssetID + `","thumbnailAssetId":7`)}, true, ""},
		{"without a video", "true", liVideoAndThumbAssets, []string{liVariant(`"thumbnailAssetId":"` + liThumbAssetID + `"`)}, true, ""},
		{"two thumbnails for one video", "true", liVideoAndThumbAssets, []string{good, liVariant(`"videoAssetId":"` + msAssetID + `"`)}, true, ""},
		{"thumbnail is the video", "true", liVideoAndThumbAssets, []string{liThumbVariant(msAssetID)}, true, "as both its videoAssetId and its thumbnailAssetId"},
		{"thumbnail is an MP4", "true", withAsset(func(a *model.CreativeAsset) { a.MimeType, a.Bytes = model.MimeTypeMP4, liTestMP4(liVideoSize) }), []string{good}, false, "a thumbnail is a PNG or JPEG"},
		{"thumbnail over 2 MB", "true", withAsset(func(a *model.CreativeAsset) { a.Bytes = append(a.Bytes, make([]byte, 2_000_000)...) }), []string{good}, false, "LinkedIn video thumbnails accept at most"},
		{"thumbnail missing", "true", func(t *testing.T) *multiCreativeAssets {
			a := liVideoAndThumbAssets(t)
			delete(a.assets, liThumbAssetID)
			return a
		}, []string{good}, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsVideoEnabled, "true")
			t.Setenv(constants.EnvLinkedInAdsVideoThumbnailEnabled, tc.flag)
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
			if tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("Dispatch refusal = %v, want it to say %q", err, tc.wantErr)
			}
			if n := api.total(); n != 0 {
				t.Errorf("%d request(s) reached LinkedIn; a refused thumbnail must send none", n)
			}
			if rel, ok := reserver.reserve(context.Background(), 10<<20); !ok {
				t.Error("a refused dispatch leaked its asset reservation")
			} else {
				rel()
			}
		})
	}
}
