// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// TestCreatePromotedPost_AllowComments checks that the authored post's allow_comments is the
// caller's choice (#852): false when unset, as before, and true when CampaignInput.AllowComments
// is set, for an image and a video post alike.
func TestCreatePromotedPost_AllowComments(t *testing.T) {
	for _, tc := range []struct {
		name  string
		allow bool
		media promotedPostMedia
	}{
		{"image, default", false, promotedPostMedia{Type: postTypeImage, MediaURL: "https://example.com/a.jpg"}},
		{"image, allowed", true, promotedPostMedia{Type: postTypeImage, MediaURL: "https://example.com/a.jpg"}},
		{"video, allowed", true, promotedPostMedia{Type: postTypeVideo, MediaURL: "https://example.com/v.mp4", ThumbnailURL: "https://example.com/t.jpg"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var post map[string]any
			tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600})
			}))
			defer tokenSrv.Close()
			apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/profiles/t2_test/posts") {
					http.Error(w, "unexpected", http.StatusNotFound)
					return
				}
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

			in := CampaignInput{EventName: "Open Source Summit", RegistrationURL: "https://events.example/oss/", AllowComments: tc.allow}
			if _, err := c.createPromotedPost(context.Background(), "t2_test", in, 0, "Headline", "Learn More", tc.media); err != nil {
				t.Fatalf("createPromotedPost: %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if got, ok := post["allow_comments"].(bool); !ok || got != tc.allow {
				t.Fatalf("allow_comments = %v, want %v", post["allow_comments"], tc.allow)
			}
		})
	}
}
