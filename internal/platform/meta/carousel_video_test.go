// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// carouselVideoServer stubs the create flow with videos. It logs each write by its edge, in order, and
// gives every video its own id (9100000000001 on), readiness and thumbnail.
type carouselVideoServer struct {
	mu             sync.Mutex
	log            []string
	creative       string            // the raw /adcreatives body
	status         map[string]string // video id -> video_status, "ready" by default
	uploadBody     string            // answers /advideos with a 500 when set
	thumbs         string
	images         int
	videos         int
	imageStatus    int
	creativeStatus int
	creativeBody   string
}

func (s *carouselVideoServer) start(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		s.mu.Lock()
		defer s.mu.Unlock()
		edge := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		body, _ := io.ReadAll(r.Body)
		if r.Method == http.MethodPost {
			s.log = append(s.log, edge)
		}
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/act_777"):
			_, _ = io.WriteString(w, `{"name":"LF Core","account_status":1}`)
		case r.Method == http.MethodGet && edge == "thumbnails":
			s.log = append(s.log, edge)
			thumbs := s.thumbs
			if thumbs == "" {
				thumbs = `{"data":[{"uri":"https://scontent.example/` + strings.Split(r.URL.Path, "/")[1] + `.jpg?sig=SIGNED","is_preferred":true}]}`
			}
			_, _ = io.WriteString(w, thumbs)
		case r.Method == http.MethodGet && r.URL.Query().Get("fields") == "status":
			status := s.status[edge]
			if status == "" {
				status = "ready"
			}
			_, _ = io.WriteString(w, `{"status":{"video_status":"`+status+`"}}`)
		case edge == "adimages":
			s.images++
			if s.imageStatus != 0 {
				w.WriteHeader(s.imageStatus)
				_, _ = io.WriteString(w, `{"error":{"message":"bad image","code":100}}`)
				return
			}
			_, _ = io.WriteString(w, `{"images":{"creative":{"hash":"HASH_`+strconv.Itoa(s.images)+`"}}}`)
		case edge == "advideos":
			s.videos++
			if s.uploadBody != "" {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, s.uploadBody)
				return
			}
			_, _ = io.WriteString(w, `{"id":"910000000000`+strconv.Itoa(s.videos)+`"}`)
		case edge == "campaigns":
			_, _ = io.WriteString(w, `{"id":"120100000000123"}`)
		case edge == "adsets":
			_, _ = io.WriteString(w, `{"id":"120200000000456"}`)
		case edge == "adcreatives":
			s.creative = string(body)
			if s.creativeStatus != 0 {
				w.WriteHeader(s.creativeStatus)
				_, _ = io.WriteString(w, s.creativeBody)
				return
			}
			_, _ = io.WriteString(w, `{"id":"creative_1"}`)
		case edge == "ads":
			_, _ = io.WriteString(w, `{"id":"ad_1"}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// videoCard is a carousel card playing its own video.
func videoCard(headline string) AdVariant {
	return AdVariant{Headline: headline, VideoAssetID: "asset-" + headline, VideoBytes: []byte("ftyp" + headline), VideoMIME: MimeTypeVideoMP4}
}

func withThumbnail(v AdVariant) AdVariant {
	v.ImageAssetID, v.ImageBytes, v.ImageMIME = "thumb-"+v.Headline, []byte("PNG"+v.Headline), "image/png"
	return v
}

func carouselOf(cards ...AdVariant) CampaignInput {
	in := metaFieldInput()
	in.Format = FormatCarousel
	in.CallToAction = "SIGN_UP"
	in.Variants = cards
	in.Variants[0].PrimaryText = "Meet the speakers"
	return in
}

// wantCarouselCreative is the exact /adcreatives body of a carousel whose cards carry the given media fields.
func wantCarouselCreative(in CampaignInput, media ...string) string {
	quote := func(s string) string { b, _ := json.Marshal(s); return string(b) }
	cards := make([]string, len(media))
	for i, m := range media {
		link := quote(buildUTMURL(in, i))
		cards[i] = `{"call_to_action":{"type":"SIGN_UP","value":{"link":` + link + `}},"link":` + link + `,"name":` + quote(in.Variants[i].Headline) + `,` + m + `}`
	}
	return `{"name":"KubeCon - Carousel","object_story_spec":{"link_data":{"child_attachments":[` + strings.Join(cards, ",") +
		`],"link":` + quote(buildUTMURL(in, 0)) + `,"message":"Meet the speakers"},"page_id":"987654321"}}`
}

func sameJSONText(t *testing.T, got, want string) bool {
	t.Helper()
	var g, w any
	if err := json.Unmarshal([]byte(got), &g); err != nil {
		t.Fatalf("body %q: %v", got, err)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("wanted body %q: %v", want, err)
	}
	return reflect.DeepEqual(g, w)
}

// TestCreateCampaign_CarouselVideoCards pins the whole creative of an all-video and a mixed carousel, that
// every video is ready before the creative, one upload per distinct video, and the ids on the result.
func TestCreateCampaign_CarouselVideoCards(t *testing.T) {
	image := AdVariant{Headline: "Venue", ImageURL: "https://cdn.example.org/v.png"}
	stored := AdVariant{Headline: "Map", ImageAssetID: "map", ImageBytes: []byte("PNGmap"), ImageMIME: "image/png"}
	const generated1 = `"picture":"https://scontent.example/9100000000001.jpg?sig=SIGNED","video_id":"9100000000001"`
	for _, tc := range []struct {
		name       string
		cards      []AdVariant
		media      []string
		wantLog    string
		wantHashes []string
		wantVideos []string
	}{
		{"all video", []AdVariant{videoCard("A"), withThumbnail(videoCard("B"))},
			[]string{generated1, `"image_hash":"HASH_1","video_id":"9100000000002"`},
			"adimages advideos advideos thumbnails adcreatives ads", []string{"", "HASH_1"}, []string{"9100000000001", "9100000000002"}},
		{"mixed", []AdVariant{image, videoCard("A"), stored},
			[]string{`"picture":"https://cdn.example.org/v.png"`, generated1, `"image_hash":"HASH_1"`},
			"adimages advideos thumbnails adcreatives ads", []string{"", "", "HASH_1"}, []string{"", "9100000000001", ""}},
		{"one video on two cards", []AdVariant{videoCard("A"), videoCard("A")},
			[]string{generated1, generated1},
			"advideos thumbnails adcreatives ads", []string{"", ""}, []string{"9100000000001", "9100000000001"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &carouselVideoServer{}
			var sleeps int32
			in := carouselOf(tc.cards...)
			res, err := videoClient(s.start(t), &sleeps).CreateCampaign(context.Background(), in)
			if err != nil {
				t.Fatalf("CreateCampaign: %v", err)
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if want := wantCarouselCreative(in, tc.media...); !sameJSONText(t, s.creative, want) {
				t.Errorf("creative = %s\nwant %s", s.creative, want)
			}
			if got := strings.Join(s.log, " "); got != "campaigns adsets "+tc.wantLog {
				t.Errorf("requests = %q, want %q after the ad set", got, tc.wantLog)
			}
			if res.AdCount != 1 || len(res.Ads) != 1 {
				t.Fatalf("AdCount = %d, Ads = %+v; steps %v", res.AdCount, res.Ads, res.Steps)
			}
			if ad := res.Ads[0]; !slices.Equal(ad.CardImageHashes, tc.wantHashes) || !slices.Equal(ad.CardVideoIDs, tc.wantVideos) || res.VideoIDs["asset-A"] != "9100000000001" {
				t.Errorf("hashes %v, videos %v, VideoIDs %v", ad.CardImageHashes, ad.CardVideoIDs, res.VideoIDs)
			}
		})
	}
}

// TestCreateCampaign_CarouselVideoFailures: a card without a usable image or video sends no creative and
// is a degraded success that names the card; a video id already minted stays on the result.
func TestCreateCampaign_CarouselVideoFailures(t *testing.T) {
	const verify = "re-dispatching will NOT recreate this ad"
	for _, tc := range []struct {
		name       string
		server     *carouselVideoServer
		wait       time.Duration // the caller's deadline, 0 for none
		want       []string
		wantVideos int
		wantID     bool
		unsure     bool
	}{
		{name: "upload unconfirmed", server: &carouselVideoServer{uploadBody: `{}`}, wantVideos: 2, unsure: true,
			want: []string{"card 2: video upload outcome UNCONFIRMED", "card 3: video upload outcome UNCONFIRMED"}},
		{name: "processing error", server: &carouselVideoServer{status: map[string]string{"9100000000001": "error"}}, wantVideos: 2, wantID: true,
			want: []string{"card 2: video 9100000000001 failed Meta's processing"}},
		{name: "never ready", server: &carouselVideoServer{status: map[string]string{"9100000000002": "processing"}}, wantVideos: 2, wantID: true,
			want: []string{"card 3: video 9100000000002 was not ready within"}},
		{name: "no generated thumbnail", server: &carouselVideoServer{thumbs: `{"data":[]}`}, wantVideos: 2, wantID: true,
			want: []string{"card 2: video 9100000000001 has no usable auto-generated thumbnail"}},
		{name: "too little time to upload", server: &carouselVideoServer{}, wait: videoDeadlineReserve,
			want: []string{"card 2: video NOT uploaded: too little", "card 3: video NOT uploaded: too little"}},
		{name: "a refused image uploads no video", server: &carouselVideoServer{imageStatus: http.StatusBadRequest},
			want: []string{"card 1 image upload did not complete"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image := AdVariant{Headline: "Map", ImageAssetID: "map", ImageBytes: []byte("PNGmap"), ImageMIME: "image/png"}
			ctx := context.Background()
			if tc.wait > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tc.wait)
				defer cancel()
			}
			var sleeps int32
			res, err := videoClient(tc.server.start(t), &sleeps).CreateCampaign(ctx, carouselOf(image, videoCard("A"), videoCard("B")))
			if err != nil {
				t.Fatalf("CreateCampaign: %v, want a degraded success", err)
			}
			tc.server.mu.Lock()
			defer tc.server.mu.Unlock()
			if tc.server.creative != "" || slices.Contains(tc.server.log, "ads") || res.AdCount != 0 || res.AdSetID == "" {
				t.Fatalf("requests %v, AdCount %d; want no creative or ad", tc.server.log, res.AdCount)
			}
			if tc.server.videos != tc.wantVideos {
				t.Errorf("%d video uploads, want %d", tc.server.videos, tc.wantVideos)
			}
			steps := strings.Join(res.Steps, "\n")
			for _, want := range append(tc.want, "no creative or ad was created", "create them manually") {
				if !strings.Contains(steps, want) {
					t.Errorf("steps %q do not contain %q", steps, want)
				}
			}
			if got := strings.Contains(steps, verify); got != tc.unsure {
				t.Errorf("steps %q: reconcile note present=%v, want %v", steps, got, tc.unsure)
			}
			if got := res.VideoIDs["asset-A"] != ""; got != tc.wantID {
				t.Errorf("VideoIDs = %v, want the minted id kept: %v", res.VideoIDs, tc.wantID)
			}
		})
	}
}

// TestCreateCampaign_CarouselVideoCancelReturnsThePartial: a caller that goes away during the wait gets
// the partial with the uploaded video, so the claim is retained and the video is not uploaded again.
func TestCreateCampaign_CarouselVideoCancelReturnsThePartial(t *testing.T) {
	s := &carouselVideoServer{status: map[string]string{"9100000000001": "processing"}}
	var sleeps int32
	c := videoClient(s.start(t), &sleeps)
	c.sleepFn = func(context.Context, time.Duration) error { return context.Canceled }
	res, err := c.CreateCampaign(context.Background(), carouselOf(videoCard("A"), videoCard("B")))
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "aborted while preparing videos") {
		t.Fatalf("err = %v, want the videos cut short", err)
	}
	if res == nil || res.AdSetID == "" || res.VideoIDs["asset-A"] == "" || res.Format != FormatCarousel {
		t.Fatalf("result = %+v, want the partial with the ad set and the video", res)
	}
}

// TestCreateCampaign_CarouselVideoStepHidesTheThumbnailURL: Meta signs the thumbnail it generates, and an
// error may echo it.
func TestCreateCampaign_CarouselVideoStepHidesTheThumbnailURL(t *testing.T) {
	s := &carouselVideoServer{creativeStatus: http.StatusBadRequest,
		creativeBody: `{"error":{"message":"bad picture https://scontent.example/9100000000001.jpg?sig=SIGNED","code":100}}`}
	var sleeps int32
	res, err := videoClient(s.start(t), &sleeps).CreateCampaign(context.Background(), carouselOf(videoCard("A"), videoCard("B")))
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	if steps := strings.Join(res.Steps, "\n"); strings.Contains(steps, "SIGNED") || !strings.Contains(steps, "a card thumbnail URL carries credentials") {
		t.Errorf("steps = %q", steps)
	}
}

// TestCreateCampaign_CarouselVideoRefusalsSendNothing: a video card obeys a video variant's rules.
func TestCreateCampaign_CarouselVideoRefusalsSendNothing(t *testing.T) {
	withURL := videoCard("A")
	withURL.ImageURL = "https://cdn.example.org/a.png"
	noBytes := videoCard("A")
	noBytes.VideoBytes = nil
	noThumb := withThumbnail(videoCard("A"))
	noThumb.ImageBytes = nil
	notMP4 := videoCard("A")
	notMP4.VideoMIME = "image/png"
	for _, tc := range []struct {
		name     string
		card     AdVariant
		leadForm string
		want     string
	}{
		{"image url alongside", withURL, "", "metaConfig.variants[1].videoAssetId: a video variant carries no imageUrl"},
		{"unresolved video", noBytes, "", "metaConfig.variants[1].videoAssetId: the video asset was not resolved"},
		{"unresolved thumbnail", noThumb, "", "metaConfig.variants[1].videoAssetId: its thumbnail asset (imageAssetId) was not resolved"},
		{"not an mp4", notMP4, "", "only video/mp4 videos are supported"},
		{"lead form", videoCard("A"), "1234567890", "metaConfig.variants[0].videoAssetId: a carousel with leadFormId takes only image cards"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &carouselVideoServer{}
			in := carouselOf(videoCard("B"), tc.card)
			if tc.leadForm != "" {
				in.Objective, in.LeadFormID = "leads", tc.leadForm
			}
			var sleeps int32
			res, err := videoClient(s.start(t), &sleeps).CreateCampaign(context.Background(), in)
			var refusal *domain.PreflightRefusal
			if res != nil || !errors.As(err, &refusal) || !errors.Is(err, domain.ErrCreateConfigInvalid) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("CreateCampaign = %+v, %v; want a refusal containing %q", res, err, tc.want)
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if len(s.log) != 0 {
				t.Errorf("requests sent: %v", s.log)
			}
		})
	}
}

// TestCreateCampaign_CarouselCreativeFeatures: the Advantage+ features sent are those of the media the
// cards carry, both kinds in a mixed carousel, so none is left to the account's default.
func TestCreateCampaign_CarouselCreativeFeatures(t *testing.T) {
	image := AdVariant{Headline: "Venue", ImageURL: "https://cdn.example.org/v.png"}
	for _, tc := range []struct {
		name         string
		cards        []AdVariant
		image, video bool
	}{
		{"images", []AdVariant{image, image}, true, false},
		{"videos", []AdVariant{videoCard("A"), withThumbnail(videoCard("B"))}, false, true},
		{"mixed", []AdVariant{image, videoCard("A")}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &carouselVideoServer{}
			in := carouselOf(tc.cards...)
			in.CreativeEnrollment = EnrollOptOut
			var sleeps int32
			if _, err := videoClient(s.start(t), &sleeps).CreateCampaign(context.Background(), in); err != nil {
				t.Fatalf("CreateCampaign: %v", err)
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			for feature, want := range map[string]bool{"text_optimizations": true, "image_touchups": tc.image, "image_animation": tc.image, "video_auto_crop": tc.video, "video_filtering": tc.video} {
				if got := strings.Contains(s.creative, `"`+feature+`":{"enroll_status":"OPT_OUT"}`); got != want {
					t.Errorf("%s sent = %v, want %v", feature, got, want)
				}
			}
		})
	}
}

// TestCreateCampaign_AllImageCarouselBytes pins the bytes an all-image carousel sends after its ad set, as
// they were before video cards (#1144).
func TestCreateCampaign_AllImageCarouselBytes(t *testing.T) {
	var mu sync.Mutex
	var sent []string
	inner := (&carouselServer{t: t}).handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if edge := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]; r.Method == http.MethodPost && edge != "campaigns" && edge != "adsets" {
			b, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(strings.NewReader(string(b)))
			line := edge
			if edge != "adimages" { // a multipart body has a random boundary
				line += " " + strings.TrimSpace(string(b))
			}
			mu.Lock()
			sent = append(sent, line)
			mu.Unlock()
		}
		inner.ServeHTTP(w, r)
	}))
	defer srv.Close()
	in := carouselInput()
	in.CreativeEnrollment = EnrollOptOut
	if _, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{
		"adimages",
		`adcreatives {"contextual_multi_ads":{"enroll_status":"OPT_OUT"},"degrees_of_freedom_spec":{"creative_features_spec":{"adapt_to_placement":{"enroll_status":"OPT_OUT"},"enhance_cta":{"enroll_status":"OPT_OUT"},"image_animation":{"enroll_status":"OPT_OUT"},"image_touchups":{"enroll_status":"OPT_OUT"},"text_optimizations":{"enroll_status":"OPT_OUT"}}},"name":"KubeCon - Carousel","object_story_spec":{"link_data":{"child_attachments":[{"call_to_action":{"type":"SIGN_UP","value":{"link":"https://events.example.org/kubecon?utm_campaign=kubecon\u0026utm_content=variant-1\u0026utm_medium=paid-social\u0026utm_source=meta\u0026utm_term=kubecon"}},"description":"Day 1","link":"https://events.example.org/kubecon?utm_campaign=kubecon\u0026utm_content=variant-1\u0026utm_medium=paid-social\u0026utm_source=meta\u0026utm_term=kubecon","name":"Keynotes","picture":"https://cdn.example.org/keynote.png"},{"call_to_action":{"type":"SIGN_UP","value":{"link":"https://events.example.org/kubecon?utm_campaign=kubecon\u0026utm_content=variant-2\u0026utm_medium=paid-social\u0026utm_source=meta\u0026utm_term=kubecon"}},"image_hash":"HASH_1","link":"https://events.example.org/kubecon?utm_campaign=kubecon\u0026utm_content=variant-2\u0026utm_medium=paid-social\u0026utm_source=meta\u0026utm_term=kubecon","name":"Security track"},{"call_to_action":{"type":"SIGN_UP","value":{"link":"https://events.example.org/kubecon?utm_campaign=kubecon\u0026utm_content=variant-3\u0026utm_medium=paid-social\u0026utm_source=meta\u0026utm_term=kubecon"}},"image_hash":"HASH_1","link":"https://events.example.org/kubecon?utm_campaign=kubecon\u0026utm_content=variant-3\u0026utm_medium=paid-social\u0026utm_source=meta\u0026utm_term=kubecon","name":"AI track"}],"link":"https://events.example.org/kubecon?utm_campaign=kubecon\u0026utm_content=variant-1\u0026utm_medium=paid-social\u0026utm_source=meta\u0026utm_term=kubecon","message":"Meet the speakers"},"page_id":"987654321"}}`,
		`ads {"adset_id":"120200000000456","creative":{"creative_id":"creative_1"},"name":"KubeCon - Carousel Ad","status":"PAUSED"}`,
	}
	if !slices.Equal(sent, want) {
		t.Errorf("sent %s\nwant %s", strings.Join(sent, "\n"), strings.Join(want, "\n"))
	}
}
