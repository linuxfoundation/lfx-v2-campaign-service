// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// thumbVariant is a video variant naming the stored thumbnail "thumb-a" (#1044).
func thumbVariant() CreativeVariant {
	v := videoVariant()
	v.ThumbnailAssetID = "thumb-a"
	return v
}

// thumbCampaignInput is videoCampaignInput with the thumbnail "thumb-a" supplied.
func thumbCampaignInput(t *testing.T, variants ...CreativeVariant) CampaignInput {
	in := videoCampaignInput(variants...)
	in.VideoThumbnails = map[string]ImageUpload{"thumb-a": {Data: testPNG(t, 1280, 720), MimeType: "image/png"}}
	return in
}

func TestValidateVideoThumbnail(t *testing.T) {
	big := append(testPNG(t, 640, 360), make([]byte, MaxVideoThumbnailBytes)...)
	cases := []struct {
		name string
		in   ImageUpload
		ok   bool
	}{
		{"png", ImageUpload{Data: testPNG(t, 1280, 720), MimeType: "image/png"}, true},
		{"jpeg", ImageUpload{Data: testJPEG(t, 1280, 720), MimeType: "image/jpeg"}, true},
		{"empty", ImageUpload{MimeType: "image/png"}, false},
		{"over 2 MB", ImageUpload{Data: big, MimeType: "image/png"}, false},
		{"video mime", ImageUpload{Data: testPNG(t, 1280, 720), MimeType: "video/mp4"}, false},
		{"bytes not the recorded type", ImageUpload{Data: testPNG(t, 1280, 720), MimeType: "image/jpeg"}, false},
		{"not an image", ImageUpload{Data: []byte("not an image at all"), MimeType: "image/png"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateVideoThumbnail(tc.in)
			if (err == nil) != tc.ok {
				t.Fatalf("ValidateVideoThumbnail = %v, want ok=%v", err, tc.ok)
			}
			if err != nil && !errors.Is(err, ErrImageInvalid) {
				t.Errorf("error %v does not wrap ErrImageInvalid", err)
			}
		})
	}
}

// TestCreateCampaign_Video_Thumbnail pins the thumbnail wire shape (#1044): initializeUpload asks
// for one, the image is PUT once to the returned thumbnailUploadUrl as octet-stream with
// media-type-family STILLIMAGE, after the parts and before finalizeUpload, and the campaign's
// posts are created as before. Two variants sharing the video share one upload and one thumbnail.
func TestCreateCampaign_Video_Thumbnail(t *testing.T) {
	api := newVideoAPI(t)
	in := thumbCampaignInput(t, thumbVariant(), thumbVariant())
	res, err := api.client().CreateCampaign(context.Background(), in)
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.initReqs) != 1 || api.initReqs[0]["uploadThumbnail"] != true || api.initReqs[0]["uploadCaptions"] != false {
		t.Fatalf("initializeUploadRequest = %v, want one with uploadThumbnail true and uploadCaptions false", api.initReqs)
	}
	if len(api.thumbPuts) != 1 {
		t.Fatalf("thumbnail PUTs = %d, want 1", len(api.thumbPuts))
	}
	p := api.thumbPuts[0]
	if p.contentType != "application/octet-stream" || p.mediaTypeFamily != "STILLIMAGE" || !bytes.Equal(p.body, in.VideoThumbnails["thumb-a"].Data) {
		t.Errorf("thumbnail PUT: content-type %q, media-type-family %q, %d bytes", p.contentType, p.mediaTypeFamily, len(p.body))
	}
	thumbAt, finAt, lastPart := -1, -1, -1
	for i, c := range api.calls {
		switch {
		case c == "PUT /dms-uploads/T/1?":
			thumbAt = i
		case strings.HasPrefix(c, "PUT /dms-uploads/V/"):
			lastPart = i
		case strings.HasPrefix(c, "POST /videos?action=finalizeUpload"):
			finAt = i
		}
	}
	if lastPart >= thumbAt || thumbAt >= finAt {
		t.Errorf("order: last part %d, thumbnail %d, finalize %d; want parts, then thumbnail, then finalize", lastPart, thumbAt, finAt)
	}
	if len(api.posts) != 2 || res.CreativeCount != 2 {
		t.Errorf("posts = %d, creatives = %d, want 2 and 2", len(api.posts), res.CreativeCount)
	}
	if !strings.Contains(strings.Join(res.Steps, "\n"), "with its thumbnail") {
		t.Errorf("steps do not record the thumbnail: %v", res.Steps)
	}
}

// TestCreateCampaign_Video_NoThumbnailUnchanged pins that a video without a thumbnail sends
// exactly what it did before #1044: uploadThumbnail false and no thumbnail PUT.
func TestCreateCampaign_Video_NoThumbnailUnchanged(t *testing.T) {
	api := newVideoAPI(t)
	if _, err := api.client().CreateCampaign(context.Background(), videoCampaignInput(videoVariant())); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.initReqs) != 1 || api.initReqs[0]["uploadThumbnail"] != false {
		t.Errorf("initializeUploadRequest = %v, want uploadThumbnail false", api.initReqs)
	}
	if len(api.thumbPuts) != 0 {
		t.Errorf("thumbnail PUTs = %d, want 0", len(api.thumbPuts))
	}
}

// TestCreateCampaign_Video_ThumbnailFailureNeverFinalizes: an initializeUpload with no LinkedIn
// thumbnail URL uploads nothing, and a refused thumbnail PUT leaves the video unfinalized; either
// way no post is created, the minted URN is recorded and no upstream text leaks.
func TestCreateCampaign_Video_ThumbnailFailureNeverFinalizes(t *testing.T) {
	cases := []struct {
		name      string
		setup     func(*videoAPI)
		wantParts int
		wantThumb int
	}{
		{"no thumbnail URL", func(a *videoAPI) { a.thumbURL = "-" }, 0, 0},
		{"thumbnail URL off LinkedIn", func(a *videoAPI) { a.thumbURL = "https://evil.example/t" }, 0, 0},
		{"thumbnail PUT refused", func(a *videoAPI) { a.thumbStatus = http.StatusBadRequest }, 2, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := newVideoAPI(t)
			tc.setup(api)
			res, err := api.client().CreateCampaign(context.Background(), thumbCampaignInput(t, thumbVariant()))
			if err == nil || res == nil {
				t.Fatalf("want a partial result and an error, got res=%v err=%v", res, err)
			}
			if strings.Contains(err.Error(), vidLeakText) || strings.Contains(strings.Join(res.Steps, "\n"), vidLeakText) {
				t.Error("upstream text leaked")
			}
			if n := api.count("PUT /dms-uploads/V/"); n != tc.wantParts {
				t.Errorf("part PUTs = %d, want %d", n, tc.wantParts)
			}
			if n := api.count("PUT /dms-uploads/T/"); n != tc.wantThumb {
				t.Errorf("thumbnail PUTs = %d, want %d", n, tc.wantThumb)
			}
			if n := api.count("POST /videos?action=finalizeUpload") + api.count("POST /posts"); n != 0 {
				t.Errorf("%d finalize/post request(s) sent after a thumbnail failure", n)
			}
			if res.VideoURNs["vid-a"] != "urn:li:video:V1" {
				t.Errorf("video URNs = %v, want the minted URN recorded", res.VideoURNs)
			}
		})
	}
}

// TestCreateCampaign_Video_ThumbnailRefusedBeforeAnyRequest: a thumbnail without a video, one not
// supplied, one LinkedIn would not accept, and two thumbnails for one shared video are all refused
// before any request.
func TestCreateCampaign_Video_ThumbnailRefusedBeforeAnyRequest(t *testing.T) {
	imageWithThumb := CreativeVariant{IntroText: "Intro", Headline: "Headline", ImageURN: "urn:li:image:X", ThumbnailAssetID: "thumb-a"}
	notSupplied := thumbCampaignInput(t, thumbVariant())
	notSupplied.VideoThumbnails = nil
	invalid := thumbCampaignInput(t, thumbVariant())
	invalid.VideoThumbnails["thumb-a"] = ImageUpload{Data: testPNG(t, 640, 360), MimeType: "video/mp4"}
	other := thumbVariant()
	other.ThumbnailAssetID = "thumb-b"
	conflicting := thumbCampaignInput(t, thumbVariant(), other)
	conflicting.VideoThumbnails["thumb-b"] = conflicting.VideoThumbnails["thumb-a"]
	for name, in := range map[string]CampaignInput{
		"thumbnail without a video":            thumbCampaignInput(t, imageWithThumb),
		"thumbnail not supplied":               notSupplied,
		"thumbnail not an image":               invalid,
		"two thumbnails for one video":         conflicting,
		"one variant with, one without, video": thumbCampaignInput(t, thumbVariant(), videoVariant()),
	} {
		t.Run(name, func(t *testing.T) {
			api := newVideoAPI(t)
			res, err := api.client().CreateCampaign(context.Background(), in)
			if _, refused := domain.AsPreflightRefusal(err); res != nil || !refused {
				t.Fatalf("want a preflight refusal, got res=%v err=%v", res, err)
			}
			if n := api.count(""); n != 0 {
				t.Errorf("%d request(s) sent", n)
			}
		})
	}
}
