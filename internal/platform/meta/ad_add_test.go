// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func adAddInput(v AdVariant) AdAddInput {
	return AdAddInput{Campaign: CampaignInput{EventName: "KubeCon", RegistrationURL: "https://events.example.org"}, Variant: v, AdSetID: "888", VariantNumber: 1}
}

// The time rules: nothing is sent without room for it, and media that used up the time leaves the
// creative unsent and is named.
func TestAddAd_TimeLeft(t *testing.T) {
	link := AdVariant{PrimaryText: "Join", Headline: "KubeCon"}
	image := link
	image.ImageBytes, image.ImageMIME = []byte("PNG"), "image/png"
	for name, tc := range map[string]struct {
		v        AdVariant
		left     time.Duration
		slow     time.Duration // how long the image upload takes
		requests int
		stage    AdAddStage // "" for ErrAdAddNoTime with nothing sent
	}{
		"link ad, under the ad reserve":     {v: link, left: 10 * time.Second},
		"video, under a full upload's time": {v: videoVariant("Keynote"), left: 45 * time.Second},
		"image upload used up the time":     {v: image, left: 15*time.Second + 300*time.Millisecond, slow: time.Second, requests: 1, stage: AdAddMedia},
	} {
		t.Run(name, func(t *testing.T) {
			requests := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				_, _ = io.ReadAll(r.Body)
				time.Sleep(tc.slow)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"images":{"creative":{"hash":"H"}}}`)
			}))
			ctx, cancel := context.WithTimeout(context.Background(), tc.left)
			defer cancel()
			var sleeps int32
			got, err := videoClient(srv.URL, &sleeps).AddAd(ctx, adAddInput(tc.v))
			srv.Close()
			var ae *AdAddError
			if got != nil || err == nil || requests != tc.requests {
				t.Fatalf("AddAd = %+v, %v after %d requests, want %d", got, err, requests, tc.requests)
			}
			if tc.stage == "" {
				if !errors.Is(err, ErrAdAddNoTime) || errors.As(err, &ae) {
					t.Fatalf("error = %v, want ErrAdAddNoTime alone", err)
				}
				return
			}
			if !errors.As(err, &ae) || ae.Stage != tc.stage {
				t.Fatalf("error = %v, want an AdAddError at %s", err, tc.stage)
			}
		})
	}
}

// A video whose processing fails is named, and no creative or ad is sent.
func TestAddAd_VideoFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		status       string
		uploadStatus int
		uploadBody   string
		videoID      string
		unconfirmed  bool
	}{
		"processing failed":  {status: "error", uploadStatus: 200, videoID: "9100000000001"},
		"not ready in time":  {status: "processing", uploadStatus: 200, videoID: "9100000000001"},
		"upload unconfirmed": {status: "ready", uploadStatus: 500, unconfirmed: true},
		"upload answered a transient 400": {status: "ready", uploadStatus: 400, unconfirmed: true,
			uploadBody: `{"error":{"message":"try again","type":"OAuthException","code":2,"is_transient":true}}`},
		"upload refused": {status: "ready", uploadStatus: 400,
			uploadBody: `{"error":{"message":"bad","type":"OAuthException","code":100}}`},
	} {
		t.Run(name, func(t *testing.T) {
			vs := newVideoServer(t, tc.status)
			vs.uploadStatus = tc.uploadStatus
			if tc.uploadBody != "" {
				vs.uploadBody = tc.uploadBody
			}
			srv := httptest.NewServer(vs.handler())
			defer srv.Close()
			var sleeps int32
			_, err := videoClient(srv.URL, &sleeps).AddAd(context.Background(), adAddInput(videoVariant("Keynote")))
			var ae *AdAddError
			if !errors.As(err, &ae) || ae.Stage != AdAddMedia || ae.VideoID != tc.videoID || ae.Unconfirmed != tc.unconfirmed {
				t.Fatalf("error = %v (%+v)", err, ae)
			}
			vs.mu.Lock()
			defer vs.mu.Unlock()
			ads, uploads := atomic.LoadInt32(&vs.ads), atomic.LoadInt32(&vs.uploads)
			if len(vs.creatives) != 0 || ads != 0 || uploads != 1 {
				t.Errorf("%d creatives, %d ads, %d uploads; want 0, 0, 1", len(vs.creatives), ads, uploads)
			}
		})
	}
}

func TestCampaignObjectiveOf(t *testing.T) {
	for _, tc := range []struct{ objective, form, call, event, custom, want string }{
		{"", "", "", "", "", "OUTCOME_TRAFFIC"}, {" Traffic ", "", "", "", "", "OUTCOME_TRAFFIC"}, {"leads", "", "", " ", " ", "OUTCOME_TRAFFIC"},
		{"leads", "42", "", "", "", "OUTCOME_LEADS"}, {" Leads ", "", "", "LEAD", "", "OUTCOME_LEADS"}, {"conversions", "", "", "LEAD", "", "OUTCOME_SALES"},
		{" Leads ", "", "", "", "77", "OUTCOME_LEADS"}, {"conversions", "", "", "", "77", "OUTCOME_SALES"},
		{"awareness", "", "", "", "", "OUTCOME_AWARENESS"}, {"sales", "", "", "", "", ""}, {"leads", "", "+14155550100", "", "", "OUTCOME_LEADS"},
	} {
		if got, ok := CampaignObjectiveOf(tc.objective, tc.form, tc.call, tc.event, tc.custom); got != tc.want || ok != (tc.want != "") {
			t.Errorf("CampaignObjectiveOf(%q, %q, %q, %q, %q) = %q, %v; want %q", tc.objective, tc.form, tc.call, tc.event, tc.custom, got, ok, tc.want)
		}
	}
}

func TestNormalizeAdAddCampaign_InstagramOnlyForInstagramPlacements(t *testing.T) {
	off := false
	in := adAddInput(AdVariant{}).Campaign
	in.InstagramUserID = " 17840000000000001 "
	if got, err := NormalizeAdAddCampaign(in); err != nil || got.InstagramUserID != "17840000000000001" || got.CallToAction != DefaultCallToAction {
		t.Errorf("default placements = %+v, %v", got, err)
	}
	in.Placements = Placement{InstagramFeed: &off, Stories: &off, Reels: &off}
	if got, err := NormalizeAdAddCampaign(in); err != nil || got.InstagramUserID != "" {
		t.Errorf("facebook only = %+v, %v", got, err)
	}
	in.InstagramUserID = "handle"
	if _, err := NormalizeAdAddCampaign(in); !errors.Is(err, ErrAdAddUnfit) || strings.Contains(err.Error(), "nothing") {
		t.Errorf("a non-numeric identity: %v", err)
	}
}

// A video's own thumbnail is an /adimages upload, classified as the image ad's is.
func TestAddAd_VideoThumbnailUploadOutcome(t *testing.T) {
	for name, tc := range map[string]struct {
		code        string
		unconfirmed bool
	}{"transient": {"2", true}, "refused": {"100", false}} {
		t.Run(name, func(t *testing.T) {
			vs := newVideoServer(t, "ready")
			next := vs.handler()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/adimages") {
					_, _ = io.Copy(io.Discard, r.Body)
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"error":{"message":"no","type":"OAuthException","code":`+tc.code+`}}`)
					return
				}
				next.ServeHTTP(w, r)
			}))
			defer srv.Close()
			v := videoVariant("Keynote")
			v.ImageBytes, v.ImageMIME = []byte("PNG"), "image/png"
			var sleeps int32
			_, err := videoClient(srv.URL, &sleeps).AddAd(context.Background(), adAddInput(v))
			var ae *AdAddError
			if !errors.As(err, &ae) || ae.Stage != AdAddMedia || ae.VideoID == "" || ae.ImageUploaded || ae.Unconfirmed != tc.unconfirmed {
				t.Fatalf("error = %v (%+v)", err, ae)
			}
		})
	}
}

// A caller that leaves while the thumbnail uploads: the video is known, the image is not.
func TestAddAd_CancelledDuringThumbnailUpload(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	next := newVideoServer(t, "ready").handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/adimages") {
			_, _ = io.Copy(io.Discard, r.Body)
			cancel()
			<-r.Context().Done()
			return
		}
		next.ServeHTTP(w, r)
	}))
	defer srv.Close()
	v := videoVariant("Keynote")
	v.ImageBytes, v.ImageMIME = []byte("PNG"), "image/png"
	var sleeps int32
	_, err := videoClient(srv.URL, &sleeps).AddAd(ctx, adAddInput(v))
	var ae *AdAddError
	if !errors.As(err, &ae) || ae.Stage != AdAddMedia || ae.VideoID == "" || ae.ImageUploaded || !ae.Unconfirmed {
		t.Fatalf("error = %v (%+v)", err, ae)
	}
}
