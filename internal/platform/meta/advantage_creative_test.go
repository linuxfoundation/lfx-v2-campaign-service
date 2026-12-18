// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// enrollmentOf returns the creative body's feature -> enroll_status map and its
// contextual_multi_ads enroll_status ("" when absent).
func enrollmentOf(t *testing.T, body map[string]any) (map[string]string, string) {
	t.Helper()
	features := map[string]string{}
	if dof, ok := body["degrees_of_freedom_spec"].(map[string]any); ok {
		spec, _ := dof["creative_features_spec"].(map[string]any)
		for f, v := range spec {
			m, _ := v.(map[string]any)
			s, _ := m["enroll_status"].(string)
			features[f] = s
		}
	}
	multi := ""
	if m, ok := body["contextual_multi_ads"].(map[string]any); ok {
		multi, _ = m["enroll_status"].(string)
	}
	return features, multi
}

func featureNames(features map[string]string) string {
	names := make([]string, 0, len(features))
	for f := range features {
		names = append(names, f)
	}
	sort.Strings(names)
	return strings.Join(names, ",")
}

// TestCreateCampaign_CreativeEnrollmentOnImageCreatives pins #831 on single-image creatives: empty
// sends neither field (the payload before #831); OPT_OUT or OPT_IN, any case, sets every image
// feature to it and multi-advertiser ads to OPT_OUT, on every variant.
func TestCreateCampaign_CreativeEnrollmentOnImageCreatives(t *testing.T) {
	const imageFeatures = "adapt_to_placement,enhance_cta,image_animation,image_touchups,text_optimizations"
	for _, tc := range []struct{ in, want, wantMulti, wantFeatures string }{
		{"", "", "", ""},
		{"OPT_OUT", "OPT_OUT", "OPT_OUT", imageFeatures},
		{" opt_in ", "OPT_IN", "OPT_OUT", imageFeatures},
	} {
		t.Run(tc.in, func(t *testing.T) {
			creativeCap := newBodyCapture()
			srv := metaFieldServer(t, newBodyCapture(), creativeCap)
			defer srv.Close()
			in := metaFieldInput()
			in.CreativeEnrollment = tc.in
			in.Variants = []AdVariant{{PrimaryText: "Join us", Headline: "KubeCon"}, {PrimaryText: "Come", Headline: "KubeCon 2"}}
			if _, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in); err != nil {
				t.Fatalf("CreateCampaign: %v", err)
			}
			var bodies []map[string]any
			for len(creativeCap.ch) > 0 {
				bodies = append(bodies, <-creativeCap.ch)
			}
			if len(bodies) != 2 {
				t.Fatalf("%d creatives sent, want 2", len(bodies))
			}
			for v, body := range bodies {
				features, multi := enrollmentOf(t, body)
				if got := featureNames(features); got != tc.wantFeatures || multi != tc.wantMulti {
					t.Fatalf("creative %d features = %q, contextual_multi_ads = %q; want %q and %q", v+1, got, multi, tc.wantFeatures, tc.wantMulti)
				}
				for f, s := range features {
					if s != tc.want {
						t.Fatalf("creative %d %s enroll_status = %q, want %q", v+1, f, s, tc.want)
					}
				}
				if _, has := body["degrees_of_freedom_spec"]; has != (tc.want != "") {
					t.Fatalf("creative %d degrees_of_freedom_spec present = %v, want %v", v+1, has, tc.want != "")
				}
			}
		})
	}
}

// TestCreateCampaign_CreativeEnrollmentOnVideoAndCarousel: a video creative gets the video features
// instead of the image-only ones, and the carousel creative the image features, each with
// multi-advertiser ads OPT_OUT.
func TestCreateCampaign_CreativeEnrollmentOnVideoAndCarousel(t *testing.T) {
	t.Run("video", func(t *testing.T) {
		vs := newVideoServer(t, "ready")
		srv := httptest.NewServer(vs.handler())
		defer srv.Close()
		var sleeps int32
		in := metaFieldInput()
		in.CreativeEnrollment = EnrollOptOut
		in.Variants = []AdVariant{videoVariant("Keynote")}
		if _, err := videoClient(srv.URL, &sleeps).CreateCampaign(context.Background(), in); err != nil {
			t.Fatalf("CreateCampaign: %v", err)
		}
		vs.mu.Lock()
		defer vs.mu.Unlock()
		if len(vs.creatives) != 1 {
			t.Fatalf("%d creatives, want 1", len(vs.creatives))
		}
		features, multi := enrollmentOf(t, vs.creatives[0])
		if got := featureNames(features); got != "adapt_to_placement,enhance_cta,text_optimizations,video_auto_crop,video_filtering" || multi != EnrollOptOut {
			t.Fatalf("video creative features = %q, contextual_multi_ads = %q", got, multi)
		}
	})
	t.Run("carousel", func(t *testing.T) {
		cs := &carouselServer{t: t}
		srv := httptest.NewServer(cs.handler())
		defer srv.Close()
		in := carouselInput()
		in.CreativeEnrollment = EnrollOptIn
		if _, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in); err != nil {
			t.Fatalf("CreateCampaign: %v", err)
		}
		cs.mu.Lock()
		defer cs.mu.Unlock()
		if len(cs.creatives) != 1 {
			t.Fatalf("%d creatives, want 1", len(cs.creatives))
		}
		features, multi := enrollmentOf(t, cs.creatives[0])
		if got := featureNames(features); got != "adapt_to_placement,enhance_cta,image_animation,image_touchups,text_optimizations" || multi != EnrollOptOut {
			t.Fatalf("carousel creative features = %q, contextual_multi_ads = %q", got, multi)
		}
		for f, s := range features {
			if s != EnrollOptIn {
				t.Fatalf("carousel %s enroll_status = %q, want OPT_IN", f, s)
			}
		}
	})
}

// TestCreateCampaign_CreativeEnrollmentRefusalSendsNothing: an enroll status other than OPT_IN or
// OPT_OUT is a config-invalid pre-flight refusal before any request.
func TestCreateCampaign_CreativeEnrollmentRefusalSendsNothing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("no request may be sent, got %s %s", r.Method, r.URL.String())
	}))
	defer srv.Close()
	in := metaFieldInput()
	in.CreativeEnrollment = "STANDARD_ENHANCEMENTS"
	res, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in)
	var refusal *domain.PreflightRefusal
	if res != nil || !errors.As(err, &refusal) || !errors.Is(err, domain.ErrCreateConfigInvalid) ||
		!strings.Contains(err.Error(), `metaConfig.advantageCreative: enroll status "STANDARD_ENHANCEMENTS" is not OPT_IN or OPT_OUT`) {
		t.Fatalf("CreateCampaign = %+v, %v; want a config-invalid pre-flight refusal", res, err)
	}
}
