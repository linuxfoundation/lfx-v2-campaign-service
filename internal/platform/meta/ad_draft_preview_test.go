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
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

const draftLandingSecret = "LANDINGSECRET"

func draftCampaign() CampaignInput {
	return CampaignInput{EventName: "KubeCon EU", EventSlug: "kubecon-eu", RegistrationURL: "https://events.example.org/register?token=" + draftLandingSecret}
}

func draftVariant() AdVariant {
	return AdVariant{PrimaryText: "Join us in Amsterdam", Headline: "KubeCon tickets", Description: "Cloud native"}
}

// draftServer answers the upload with a hash and the preview with status and body.
func draftServer(t *testing.T, status int, body string) (*Client, func() []*http.Request) {
	t.Helper()
	var mu sync.Mutex
	var seen []*http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		seen = append(seen, r)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/act_777/adimages" {
			_, _ = io.WriteString(w, `{"images":{"creative":{"hash":"HASH_OK"}}}`)
			return
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return audienceClient(srv.URL), func() []*http.Request { mu.Lock(); defer mu.Unlock(); return append([]*http.Request(nil), seen...) }
}

// assertNoDraftText fails when err repeats the preview's address, the landing page or the ad's text.
func assertNoDraftText(t *testing.T, err error) {
	t.Helper()
	assertNoPreviewText(t, err)
	for _, text := range []string{draftLandingSecret, "events.example.org", "Amsterdam", "tickets", "object_story_spec", "creative="} {
		if strings.Contains(err.Error(), text) {
			t.Fatalf("the error carries %q: %v", text, err)
		}
	}
}

func TestPreviewDraftAd_SendsTheCreatesCreative(t *testing.T) {
	for name, image := range map[string][]byte{"image": []byte("PNG"), "no image": nil} {
		t.Run(name, func(t *testing.T) {
			c, seen := draftServer(t, 200, previewBody(t, iframe(previewURL)))
			in, v := draftCampaign(), draftVariant()
			in.CallToAction = "sign_up"
			if image != nil {
				v.ImageBytes, v.ImageMIME = image, "image/png"
			}
			got, err := c.PreviewDraftAd(context.Background(), in, v, "instagram_feed")
			if err != nil || got.URL != previewURL || got.Width == nil || *got.Width != 274 {
				t.Fatalf("got %+v, %v", got, err)
			}
			reqs, hash := seen(), ""
			if image != nil {
				if len(reqs) != 2 || reqs[0].Method != http.MethodPost || reqs[0].URL.Path != "/act_777/adimages" {
					t.Fatalf("requests = %v, want the upload first", reqs)
				}
				reqs, hash = reqs[1:], "HASH_OK"
			}
			if len(reqs) != 1 || reqs[0].Method != http.MethodGet || reqs[0].URL.Path != "/act_777/generatepreviews" {
				t.Fatalf("requests = %v, want one generatepreviews read", reqs)
			}
			q := reqs[0].URL.Query()
			if q.Get("ad_format") != "INSTAGRAM_STANDARD" || len(q) != 2 {
				t.Fatalf("query = %v", q)
			}
			// The spec is the one the create sends for its first variant.
			norm, err := NormalizeAdAddCampaign(in)
			if err != nil {
				t.Fatal(err)
			}
			want := mustJSON(map[string]any{"object_story_spec": objectStorySpec("987654321", buildUTMURL(norm, 0), v, hash, "SIGN_UP")})
			if q.Get("creative") != string(want) {
				t.Errorf("creative = %s\nwant       %s", q.Get("creative"), want)
			}
			if !strings.Contains(q.Get("creative"), "utm_content=variant-1") || !json.Valid([]byte(q.Get("creative"))) {
				t.Errorf("creative = %s, want a tracked landing page", q.Get("creative"))
			}
		})
	}
}

func TestPreviewDraftAd_RefusesBadInputBeforeAnyRequest(t *testing.T) {
	for name, tc := range map[string]struct {
		set    func(*CampaignInput, *AdVariant, *string)
		refuse bool
	}{
		"format":          {func(_ *CampaignInput, _ *AdVariant, f *string) { *f = "INSTAGRAM_STORY" }, false},
		"no event name":   {func(in *CampaignInput, _ *AdVariant, _ *string) { in.EventName = " " }, true},
		"no landing page": {func(in *CampaignInput, _ *AdVariant, _ *string) { in.RegistrationURL = "" }, true},
		"button":          {func(in *CampaignInput, _ *AdVariant, _ *string) { in.CallToAction = "NOPE" }, true},
		"long headline":   {func(_ *CampaignInput, v *AdVariant, _ *string) { v.Headline = strings.Repeat("a", 41) }, true},
		"no text":         {func(_ *CampaignInput, v *AdVariant, _ *string) { v.PrimaryText = "" }, true},
	} {
		t.Run(name, func(t *testing.T) {
			c, seen := draftServer(t, 200, previewBody(t, iframe(previewURL)))
			in, v, format := draftCampaign(), draftVariant(), "facebook_feed"
			v.ImageBytes, v.ImageMIME = []byte("PNG"), "image/png"
			tc.set(&in, &v, &format)
			got, err := c.PreviewDraftAd(context.Background(), in, v, format)
			if _, refused := domain.AsPreflightRefusal(err); got != nil || err == nil || refused != tc.refuse || len(seen()) != 0 {
				t.Fatalf("got %+v, %v after %d requests; want refusal %t and none", got, err, len(seen()), tc.refuse)
			}
		})
	}
}

// Every kind of failure names the edge, never the address that holds the ad.
func TestPreviewDraftAd_NoErrorRepeatsTheDraft(t *testing.T) {
	graph := func(msg string) string {
		return string(mustJSON(map[string]any{"error": map[string]any{"message": msg, "type": "OAuthException", "code": 100}}))
	}
	for name, tc := range map[string]struct {
		status     int
		body, want string
	}{
		"graph message":         {400, graph("Invalid parameter"), "Invalid parameter"},
		"message has the text":  {400, graph("bad ad: Join us in Amsterdam"), "code: 100"},
		"message has the page":  {400, graph("bad link https://events.example.org/register"), "code: 100"},
		"message, escaped page": {400, graph("bad link https%3A%2f%2Fevents.example.org"), "code: 100"},
		"not a Graph error":     {502, "events.example.org/" + draftLandingSecret, "failed (502)"},
		"malformed":             {200, `{"data":[`, "decode response"},
		"repeated key":          {200, `{"data":[{"body":"x","body":"y"}]}`, "same key twice"},
		"no data":               {200, `{}`, "no data field"},
		"not an iframe":         {200, previewBody(t, "<b>"+previewSecret+"</b>"), "not a single iframe"},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := draftServer(t, tc.status, tc.body)
			got, err := c.PreviewDraftAd(context.Background(), draftCampaign(), draftVariant(), "facebook_feed")
			if got != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %+v, %v; want an error saying %q", got, err, tc.want)
			}
			assertNoDraftText(t, err)
		})
	}

	t.Run("connection refused", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		srv.Close()
		_, err := audienceClient(srv.URL).PreviewDraftAd(context.Background(), draftCampaign(), draftVariant(), "facebook_feed")
		if err == nil || !ProbeNotSent(err) || !strings.Contains(err.Error(), "/act_777/generatepreviews") {
			t.Fatalf("err = %v, want a call that was not sent, naming the edge", err)
		}
		assertNoDraftText(t, err)
	})
	t.Run("timeout", func(t *testing.T) {
		done := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-done }))
		defer srv.Close()
		defer close(done)
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_, err := audienceClient(srv.URL).PreviewDraftAd(ctx, draftCampaign(), draftVariant(), "facebook_feed")
		var ue *url.Error
		if !errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ue) {
			t.Fatalf("err = %v, want the deadline without net/http's address", err)
		}
		assertNoDraftText(t, err)
	})
}
