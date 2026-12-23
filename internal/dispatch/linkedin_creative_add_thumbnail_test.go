// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// A custom thumbnail on a video creative added to a live campaign (#1059).

// liAddSecondMP4 is a second stored video, named as a thumbnail to be refused.
const liAddSecondMP4 = "3c2b1a09-8f7e-4d6c-9b5a-4e3d2c1b0a9f"

const liAddVideoSnapshot = `{"variants":[{"videoAssetId":"` + msAssetID + `"}]}`

func liAddThumbDispatcher(t *testing.T, api *liAddAPI, assets map[string]*model.CreativeAsset) *LinkedInDispatcher {
	t.Helper()
	d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{},
		linkedin.WithBaseURL(api.start(t)), linkedin.WithClock(liScheduleNow),
		linkedin.WithImagePolling(time.Millisecond, time.Second), linkedin.WithVideoPolling(time.Millisecond, time.Second))
	d.SetCreativeAssetRepo(&multiCreativeAssets{assets: assets})
	return d
}

func liAddThumbAssets(t *testing.T) map[string]*model.CreativeAsset {
	return map[string]*model.CreativeAsset{
		msAssetID:      {ID: msAssetID, MimeType: model.MimeTypeMP4, Bytes: liTestMP4(liVideoSize)},
		liThumbAssetID: {ID: liThumbAssetID, MimeType: model.MimeTypePNG, Bytes: msTestPNG(t, 1280, 720)},
		liAddSecondMP4: {ID: liAddSecondMP4, MimeType: model.MimeTypeMP4, Bytes: liTestMP4(liVideoSize)},
	}
}

// With the flag on, the thumbnail is asked for and uploaded with the video; absent, the
// initializeUpload body is what it was before #1059.
func TestAddLinkedInCreative_VideoThumbnail(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsVideoEnabled, "true")
	t.Setenv(constants.EnvLinkedInAdsVideoThumbnailEnabled, "true")
	for _, withThumb := range []bool{true, false} {
		api := &liAddAPI{campaign: liCampaignJSON()}
		d := liAddThumbDispatcher(t, api, liAddThumbAssets(t))
		add := liAdd()
		add.VideoAssetID = msAssetID
		if withThumb {
			add.ThumbnailAssetID = liThumbAssetID
		}
		res, err := d.AddLinkedInCreative(context.Background(), "proj", model.ProviderLinkedInAds, liAddRow(liAddVideoSnapshot), liAddBrief(), add)
		if err != nil || res.CreativeID != "950" {
			t.Fatalf("withThumb=%v: AddLinkedInCreative = %+v, %v", withThumb, res, err)
		}
		api.mu.Lock()
		puts := append([]string(nil), api.thumbPuts...)
		inits := append([]string(nil), api.initBodies...)
		api.mu.Unlock()
		wantInit := `"uploadThumbnail":false`
		if withThumb {
			wantInit = `"uploadThumbnail":true`
		}
		if len(inits) != 1 || !strings.Contains(inits[0], wantInit) {
			t.Errorf("withThumb=%v: initializeUpload bodies = %q, want one carrying %s", withThumb, inits, wantInit)
		}
		if withThumb && (len(puts) != 1 || puts[0] != "STILLIMAGE") {
			t.Errorf("thumbnail PUTs = %q, want one STILLIMAGE upload", puts)
		}
		if !withThumb && len(puts) != 0 {
			t.Errorf("thumbnail PUTs = %q with no thumbnail named", puts)
		}
	}
}

// Every unusable thumbnail is refused before anything is sent to LinkedIn (no read, no media
// upload, no write): never dropped.
func TestAddLinkedInCreative_VideoThumbnailRefused(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsVideoEnabled, "true")
	for name, tc := range map[string]struct {
		flag     string
		snapshot string
		mut      func(*model.LinkedInCreativeAdd)
		want     string
	}{
		"flag off": {"", liAddVideoSnapshot, func(a *model.LinkedInCreativeAdd) { a.VideoAssetID, a.ThumbnailAssetID = msAssetID, liThumbAssetID },
			constants.EnvLinkedInAdsVideoThumbnailEnabled},
		"no video": {"true", liImageSnapshot, func(a *model.LinkedInCreativeAdd) { a.ThumbnailAssetID = liThumbAssetID }, "thumbnailAssetId without a videoAssetId"},
		"the video itself": {"true", liAddVideoSnapshot, func(a *model.LinkedInCreativeAdd) { a.VideoAssetID, a.ThumbnailAssetID = msAssetID, msAssetID },
			"both its videoAssetId and its thumbnailAssetId"},
		"not stored for the brief": {"true", liAddVideoSnapshot, func(a *model.LinkedInCreativeAdd) {
			a.VideoAssetID, a.ThumbnailAssetID = msAssetID, "9d8c7b6a-5f4e-4d3c-8b2a-1f0e9d8c7b6a"
		}, "9d8c7b6a-5f4e-4d3c-8b2a-1f0e9d8c7b6a"},
		"a video named as the thumbnail": {"true", liAddVideoSnapshot, func(a *model.LinkedInCreativeAdd) { a.VideoAssetID, a.ThumbnailAssetID = msAssetID, liAddSecondMP4 },
			"a thumbnail is a PNG or JPEG"},
		"not a uuid": {"true", liAddVideoSnapshot, func(a *model.LinkedInCreativeAdd) { a.VideoAssetID, a.ThumbnailAssetID = msAssetID, "thumb" }, `thumbnailAssetId "thumb" is not a valid asset id`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsVideoThumbnailEnabled, tc.flag)
			api := &liAddAPI{campaign: liCampaignJSON()}
			d := liAddThumbDispatcher(t, api, liAddThumbAssets(t))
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
