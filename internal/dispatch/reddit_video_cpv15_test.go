// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// bidTypeAPI records the bid_type of every campaign and ad-group create it answers.
type bidTypeAPI struct {
	mu        sync.Mutex
	campaigns []any
	adGroups  []any
}

func (a *bidTypeAPI) dispatcher(t *testing.T) *RedditDispatcher {
	t.Helper()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		var body struct {
			Data map[string]any `json:"data"`
		}
		if r.Method == http.MethodPost {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
		}
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/posts"):
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "t3_new"}})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/campaigns"):
			a.campaigns = append(a.campaigns, body.Data["bid_type"])
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "cmp_1"}})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/ad_groups"):
			a.adGroups = append(a.adGroups, body.Data["bid_type"])
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "ag_1"}})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/third_party_trackers"):
			_, _ = w.Write([]byte(`{"data":{"click_tracker_domains":[],"impression_tracker_domains":[]}}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/ads"):
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "ad_1"}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{}})
		}
	}))
	t.Cleanup(api.Close)
	tok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600})
	}))
	t.Cleanup(tok.Close)
	return NewRedditDispatcher(
		fakeConnReader{conn: activeRedditConn(goodRedditCreds)}, identityEncryptor{},
		reddit.WithBaseURL(api.URL+"/api/v3"), reddit.WithTokenURL(tok.URL),
		reddit.WithNowFunc(func() time.Time { return time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC) }),
	)
}

// REDDIT_VIDEO_CPV15_ENABLED reaches the payload through Dispatch (#882): on, a VIDEO_VIEW_15S
// create sends bid_type CPV15 on the campaign and every ad group; off (unset or any other value),
// it keeps CPM.
func TestRedditVideoCPV15_DispatchSendsTheBidType(t *testing.T) {
	const video15 = `,"objective":"video_views","videoGoal":"VIDEO_VIEW_15S","imageUrl":"https://events.example/banner.jpg"`
	for _, tc := range []struct{ flag, want string }{
		{"true", reddit.BidTypeCPV15},
		{"", reddit.BidTypeCPM},
		{"TRUE", reddit.BidTypeCPM},
	} {
		t.Run("flag="+tc.flag, func(t *testing.T) {
			t.Setenv(constants.EnvRedditVideoCPV15Enabled, tc.flag)
			a := &bidTypeAPI{}
			if _, err := a.dispatcher(t).Dispatch(context.Background(), testBrief(), model.ProviderRedditAds, conversionEventCfg(video15)); err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			a.mu.Lock()
			defer a.mu.Unlock()
			if len(a.campaigns) != 1 || a.campaigns[0] != tc.want {
				t.Fatalf("campaign bid_type = %v, want [%s]", a.campaigns, tc.want)
			}
			if len(a.adGroups) == 0 {
				t.Fatal("no ad group created")
			}
			for i, got := range a.adGroups {
				if got != tc.want {
					t.Fatalf("ad group %d bid_type = %v, want %s", i, got, tc.want)
				}
			}
		})
	}
}
