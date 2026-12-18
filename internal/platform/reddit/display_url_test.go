// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

func TestValidateDisplayURL(t *testing.T) {
	dest := []string{"https://events.example/kc?utm_source=reddit"}
	for _, tc := range []struct{ display, err string }{
		{"", ""},
		{"https://events.example/kubecon", ""},
		{"http://WWW.events.example", ""}, // case and a leading www. are ignored
		{"https://other.example/kc", "must be on the destination URL's domain"},
		{"https://sub.events.example/kc", "must be on the destination URL's domain"},
		{"events.example/kc", "must be absolute"},
		{"ftp://events.example/kc", "http or https"},
		{"https://user:pw@events.example/kc", "embedded credentials"},
		{"https://events.example/" + strings.Repeat("a", MaxDisplayURLRunes), "characters (max"},
	} {
		err := ValidateDisplayURL(tc.display, dest)
		if tc.err == "" {
			if err != nil {
				t.Errorf("%q: want accepted, got %v", tc.display, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%q: want error containing %q, got %v", tc.display, tc.err, err)
		}
		if err != nil && strings.Contains(err.Error(), "pw@") {
			t.Errorf("%q: the refusal echoes the URL: %v", tc.display, err)
		}
	}
	// Every carousel destination must match, not only the first.
	cards := []string{"https://events.example/a", "https://other.example/b"}
	if err := ValidateDisplayURL("https://events.example", cards); err == nil {
		t.Fatal("a display URL off one card's domain was accepted")
	}
}

// The display URL goes on every content item of the authored post, next to its destination_url;
// an empty one sends none, as before.
func TestCreatePromotedPost_DisplayURL(t *testing.T) {
	for _, tc := range []struct {
		name, display string
		media         promotedPostMedia
		items         int
	}{
		{"image, none", "", promotedPostMedia{Type: postTypeImage, MediaURL: "https://example.com/a.jpg"}, 1},
		{"image", "https://events.example/oss", promotedPostMedia{Type: postTypeImage, MediaURL: "https://example.com/a.jpg"}, 1},
		{"carousel", "https://events.example", promotedPostMedia{Type: postTypeCarousel, Cards: []carouselContent{
			{MediaURL: "https://example.com/1.jpg", DestinationURL: "https://events.example/1"},
			{MediaURL: "https://example.com/2.jpg", DestinationURL: "https://events.example/2"},
		}}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var post map[string]any
			tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600})
			}))
			defer tokenSrv.Close()
			apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var env struct {
					Data map[string]any `json:"data"`
				}
				_ = json.NewDecoder(r.Body).Decode(&env)
				mu.Lock()
				post = env.Data
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "t3_new"}})
			}))
			defer apiSrv.Close()
			c := NewClient(testCreds, testAccount, WithBaseURL(apiSrv.URL+"/api/v3"), WithTokenURL(tokenSrv.URL), WithNowFunc(fixedRedditClock()))
			in := CampaignInput{EventName: "Open Source Summit", RegistrationURL: "https://events.example/oss/", DisplayURL: tc.display}
			if _, err := c.createPromotedPost(context.Background(), "t2_test", in, 0, "Headline", "Learn More", tc.media); err != nil {
				t.Fatalf("createPromotedPost: %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			content, _ := post["content"].([]any)
			if len(content) != tc.items {
				t.Fatalf("content items = %d, want %d", len(content), tc.items)
			}
			for i, raw := range content {
				item, _ := raw.(map[string]any)
				got, has := item["display_url"]
				if tc.display == "" {
					if has {
						t.Fatalf("item %d sent display_url %v with none chosen", i, got)
					}
					continue
				}
				if got != tc.display {
					t.Fatalf("item %d display_url = %v, want %s", i, got, tc.display)
				}
			}
		})
	}
}

// CreateCampaign refuses a display URL off the destination's domain, or beside a PostURL, before
// ANY request, so a caller that skips the dispatcher's checks still orphans nothing.
func TestCreateCampaign_DisplayURLRefusedBeforeAnyRequest(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	c := NewClient(Credentials{ClientID: "c", ClientSecret: "s", RefreshToken: "r"},
		AccountConfig{AccountID: "t2_acct", ConversionPixelID: "t2_pixel"},
		WithBaseURL(srv.URL), WithTokenURL(srv.URL))
	for _, in := range []CampaignInput{
		{DisplayURL: "https://other.example", ImageURL: "https://example.com/a.jpg"},
		{DisplayURL: "https://events.example.org", PostURL: "https://www.reddit.com/r/kubernetes/comments/abc123/x/"},
	} {
		in.EventName, in.Project, in.BudgetUSD = "KubeCon", "cncf", 50
		in.StartDate, in.EndDate, in.RegistrationURL = "2099-08-01", "2099-08-31", "https://events.example.org/kubecon"
		res, err := c.CreateCampaign(context.Background(), in)
		if res != nil || err == nil {
			t.Fatalf("%+v: want (nil, refusal), got %+v, %v", in, res, err)
		}
		var pr *domain.PreflightRefusal
		if !errors.As(err, &pr) || !strings.Contains(err.Error(), "displayUrl") {
			t.Fatalf("want a PreflightRefusal naming displayUrl, got %T: %v", err, err)
		}
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("%d requests sent before the refusal", n)
	}
}
