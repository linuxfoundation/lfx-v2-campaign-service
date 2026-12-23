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

// testSRT is a two-cue SRT caption file with CRLF endings and a BOM, as editors write it.
const testSRT = "\xEF\xBB\xBF1\r\n00:00:01,000 --> 00:00:03,500\r\nWelcome to KubeCon\r\n\r\n2\r\n00:00:04,000 --> 00:00:06,000\r\nSee you there\r\n"

// captionsVariant is a video variant naming the stored captions "capt-a" (#1068).
func captionsVariant() CreativeVariant {
	v := videoVariant()
	v.CaptionsAssetID = "capt-a"
	return v
}

// captionsCampaignInput is videoCampaignInput with the captions "capt-a" supplied.
func captionsCampaignInput(variants ...CreativeVariant) CampaignInput {
	in := videoCampaignInput(variants...)
	in.VideoCaptions = map[string]CaptionsUpload{"capt-a": {Data: []byte(testSRT)}}
	return in
}

func TestValidateCaptionsSRT(t *testing.T) {
	cases := map[string]struct {
		in string
		ok bool
	}{
		"crlf with bom":             {testSRT, true},
		"lf, one cue, no trailing":  {"1\n00:00:00,000 --> 00:00:01,000\nHi", true},
		"multi-line text, position": {"1\n00:00:00,000 --> 00:00:01,000 X1:10\nHi\nthere\n\n\n2\n01:00:00,000 --> 01:00:01,000\nBye\n", true},
		"empty":                     {"", false},
		"blank lines only":          {"\n\n\r\n", false},
		"no index":                  {"00:00:00,000 --> 00:00:01,000\nHi\n", false},
		"zero index":                {"0\n00:00:00,000 --> 00:00:01,000\nHi\n", false},
		"dot millis (WebVTT)":       {"1\n00:00:00.000 --> 00:00:01.000\nHi\n", false},
		"WebVTT header":             {"WEBVTT\n\n1\n00:00:00.000 --> 00:00:01.000\nHi\n", false},
		"end before start":          {"1\n00:00:02,000 --> 00:00:01,000\nHi\n", false},
		"end equals start":          {"1\n00:00:01,000 --> 00:00:01,000\nHi\n", false},
		"minutes out of range":      {"1\n00:60:00,000 --> 00:61:00,000\nHi\n", false},
		"three-digit hours":         {"1\n100:00:00,000 --> 100:00:01,000\nHi\n", true},
		"overflowing hours":         {"1\n99999999999999999999:00:00,000 --> 00:00:01,000\nHi\n", false},
		"no text":                   {"1\n00:00:00,000 --> 00:00:01,000\n", false},
		"second cue broken":         {"1\n00:00:00,000 --> 00:00:01,000\nHi\n\n2\nnot a timing line\nHi\n", false},
		"not UTF-8":                 {"1\n00:00:00,000 --> 00:00:01,000\n\xff\xfe\n", false},
		"NUL byte":                  {"1\n00:00:00,000 --> 00:00:01,000\nH\x00i\n", false},
		"over the byte ceiling":     {"1\n00:00:00,000 --> 00:00:01,000\n" + strings.Repeat("a", MaxVideoCaptionsBytes) + "\n", false},
		"PDF bytes":                 {"%PDF-1.7\n%%EOF\n", false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := ValidateCaptionsSRT([]byte(tc.in))
			if (err == nil) != tc.ok {
				t.Fatalf("ValidateCaptionsSRT = %v, want ok=%v", err, tc.ok)
			}
			if err != nil && !errors.Is(err, ErrVideoCaptionsInvalid) {
				t.Errorf("error %v does not wrap ErrVideoCaptionsInvalid", err)
			}
		})
	}
}

// TestCreateCampaign_Video_Captions pins the captions wire shape (#1068): initializeUpload asks for
// them, the SRT is PUT once to the returned captionsUploadUrl as octet-stream, after the parts and
// the thumbnail and before finalizeUpload. Two variants sharing the video share one upload.
func TestCreateCampaign_Video_Captions(t *testing.T) {
	api := newVideoAPI(t)
	v := captionsVariant()
	v.ThumbnailAssetID = "thumb-a"
	in := captionsCampaignInput(v, v)
	in.VideoThumbnails = map[string]ImageUpload{"thumb-a": {Data: testPNG(t, 1280, 720), MimeType: "image/png"}}
	res, err := api.client().CreateCampaign(context.Background(), in)
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.initReqs) != 1 || api.initReqs[0]["uploadCaptions"] != true || api.initReqs[0]["uploadThumbnail"] != true {
		t.Fatalf("initializeUploadRequest = %v, want one with uploadCaptions and uploadThumbnail true", api.initReqs)
	}
	if len(api.captionsPuts) != 1 {
		t.Fatalf("captions PUTs = %d, want 1", len(api.captionsPuts))
	}
	if p := api.captionsPuts[0]; p.contentType != "application/octet-stream" || !bytes.Equal(p.body, []byte(testSRT)) {
		t.Errorf("captions PUT: content-type %q, %d bytes", p.contentType, len(p.body))
	}
	captAt, thumbAt, finAt, lastPart := -1, -1, -1, -1
	for i, c := range api.calls {
		switch {
		case c == "PUT /dms-uploads/C/1?":
			captAt = i
		case c == "PUT /dms-uploads/T/1?":
			thumbAt = i
		case strings.HasPrefix(c, "PUT /dms-uploads/V/"):
			lastPart = i
		case strings.HasPrefix(c, "POST /videos?action=finalizeUpload"):
			finAt = i
		}
	}
	if lastPart >= thumbAt || thumbAt >= captAt || captAt >= finAt {
		t.Errorf("order: last part %d, thumbnail %d, captions %d, finalize %d; want parts, thumbnail, captions, finalize", lastPart, thumbAt, captAt, finAt)
	}
	if len(api.posts) != 2 || res.CreativeCount != 2 {
		t.Errorf("posts = %d, creatives = %d, want 2 and 2", len(api.posts), res.CreativeCount)
	}
	if !strings.Contains(strings.Join(res.Steps, "\n"), "with its thumbnail and captions") {
		t.Errorf("steps do not record the captions: %v", res.Steps)
	}
}

// TestCreateCampaign_Video_NoCaptionsUnchanged: a video without captions sends exactly what it did
// before #1068: uploadCaptions false and no captions PUT.
func TestCreateCampaign_Video_NoCaptionsUnchanged(t *testing.T) {
	api := newVideoAPI(t)
	if _, err := api.client().CreateCampaign(context.Background(), videoCampaignInput(videoVariant())); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.initReqs) != 1 || api.initReqs[0]["uploadCaptions"] != false {
		t.Errorf("initializeUploadRequest = %v, want uploadCaptions false", api.initReqs)
	}
	if len(api.captionsPuts) != 0 {
		t.Errorf("captions PUTs = %d, want 0", len(api.captionsPuts))
	}
}

// TestCreateCampaign_Video_CaptionsFailureNeverFinalizes: no LinkedIn captions URL uploads nothing,
// and a refused captions PUT leaves the video unfinalized; no post, the URN recorded, no leak.
func TestCreateCampaign_Video_CaptionsFailureNeverFinalizes(t *testing.T) {
	cases := []struct {
		name      string
		setup     func(*videoAPI)
		wantParts int
		wantCapt  int
	}{
		{"no captions URL", func(a *videoAPI) { a.captionsURL = "-" }, 0, 0},
		{"captions URL off LinkedIn", func(a *videoAPI) { a.captionsURL = "https://evil.example/c" }, 0, 0},
		{"captions PUT refused", func(a *videoAPI) { a.captionsStatus = http.StatusBadRequest }, 2, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := newVideoAPI(t)
			tc.setup(api)
			res, err := api.client().CreateCampaign(context.Background(), captionsCampaignInput(captionsVariant()))
			if err == nil || res == nil {
				t.Fatalf("want a partial result and an error, got res=%v err=%v", res, err)
			}
			if strings.Contains(err.Error(), vidLeakText) || strings.Contains(strings.Join(res.Steps, "\n"), vidLeakText) {
				t.Error("upstream text leaked")
			}
			if n := api.count("PUT /dms-uploads/V/"); n != tc.wantParts {
				t.Errorf("part PUTs = %d, want %d", n, tc.wantParts)
			}
			if n := api.count("PUT /dms-uploads/C/"); n != tc.wantCapt {
				t.Errorf("captions PUTs = %d, want %d", n, tc.wantCapt)
			}
			if n := api.count("POST /videos?action=finalizeUpload") + api.count("POST /posts"); n != 0 {
				t.Errorf("%d finalize/post request(s) sent after a captions failure", n)
			}
			if res.VideoURNs["vid-a"] != "urn:li:video:V1" {
				t.Errorf("video URNs = %v, want the minted URN recorded", res.VideoURNs)
			}
		})
	}
}

// TestCreateCampaign_Video_CaptionsRefusedBeforeAnyRequest: captions without a video, not supplied,
// not an SRT file, and two caption files for one shared video are refused before any request.
func TestCreateCampaign_Video_CaptionsRefusedBeforeAnyRequest(t *testing.T) {
	imageWithCaptions := CreativeVariant{IntroText: "Intro", Headline: "Headline", ImageURN: "urn:li:image:X", CaptionsAssetID: "capt-a"}
	notSupplied := captionsCampaignInput(captionsVariant())
	notSupplied.VideoCaptions = nil
	invalid := captionsCampaignInput(captionsVariant())
	invalid.VideoCaptions["capt-a"] = CaptionsUpload{Data: []byte("WEBVTT\n")}
	other := captionsVariant()
	other.CaptionsAssetID = "capt-b"
	conflicting := captionsCampaignInput(captionsVariant(), other)
	conflicting.VideoCaptions["capt-b"] = conflicting.VideoCaptions["capt-a"]
	for name, in := range map[string]CampaignInput{
		"captions without a video":                 captionsCampaignInput(imageWithCaptions),
		"captions not supplied":                    notSupplied,
		"captions not an SRT file":                 invalid,
		"two caption files for one video":          conflicting,
		"one variant with, one without, one video": captionsCampaignInput(captionsVariant(), videoVariant()),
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

// A named caption file (#1068) on the add-creative path needs a video and the stored SRT itself:
// refused, never dropped.
func TestValidateCreativeAdd_Captions(t *testing.T) {
	base := func() CreativeAddInput {
		in := addInput()
		in.Video = true
		in.Variant.VideoAssetID = "v1"
		in.Variant.ImageAssetID = ""
		in.Videos = map[string]VideoUpload{"v1": {Data: testMP4(80_000), MimeType: "video/mp4"}}
		in.Variant.CaptionsAssetID = "c1"
		return in
	}
	for name, tc := range map[string]struct {
		mut  func(*CreativeAddInput)
		want string // "" = accepted
	}{
		"supplied": {func(in *CreativeAddInput) {
			in.VideoCaptions = map[string]CaptionsUpload{"c1": {Data: []byte(testSRT)}}
		}, ""},
		"not supplied": {func(*CreativeAddInput) {}, `stored captions asset "c1" was not supplied`},
		"not an SRT": {func(in *CreativeAddInput) {
			in.VideoCaptions = map[string]CaptionsUpload{"c1": {Data: []byte("not captions")}}
		}, `captions asset "c1": linkedin-ads: the video captions are not a usable SRT file`},
		"no video": {func(in *CreativeAddInput) {
			in.Video = false
			in.Variant.VideoAssetID = ""
			in.Variant.ImageURN = "urn:li:image:X"
			in.VideoCaptions = map[string]CaptionsUpload{"c1": {Data: []byte(testSRT)}}
		}, "captions_asset_id is only for a video creative"},
	} {
		t.Run(name, func(t *testing.T) {
			in := base()
			tc.mut(&in)
			err := ValidateCreativeAdd(in)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrCreativeAddInvalid) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want a refusal containing %q", err, tc.want)
			}
		})
	}
}

// TestValidateCaptionsSRT_DoesNotAllocatePerLine (#1068 review): the largest valid file of very
// short lines (one cue holding ~500,000 one-character text lines) is parsed in place. An
// implementation that split it into lines would allocate megabytes the upload's admission charge
// does not cover.
func TestValidateCaptionsSRT_DoesNotAllocatePerLine(t *testing.T) {
	head := "1\n00:00:00,000 --> 00:00:01,000\n"
	b := make([]byte, 0, MaxVideoCaptionsBytes)
	b = append(b, head...)
	for len(b)+2 <= MaxVideoCaptionsBytes {
		b = append(b, 'a', '\n')
	}
	if err := ValidateCaptionsSRT(b); err != nil {
		t.Fatalf("a valid %d-byte file was refused: %v", len(b), err)
	}
	if allocs := testing.AllocsPerRun(3, func() { _ = ValidateCaptionsSRT(b) }); allocs > 1 {
		t.Errorf("ValidateCaptionsSRT allocated %.0f times for a valid file; want none per line", allocs)
	}
}
