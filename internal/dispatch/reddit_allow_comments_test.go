// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

func TestRedditAllowComments_PreflightRefusesWhileTheDeploymentGateIsOff(t *testing.T) {
	d := NewRedditDispatcher(fakeConnReader{}, identityEncryptor{})
	for _, flag := range []string{"", "TRUE"} { // a typo fails closed
		t.Setenv(constants.EnvRedditAllowCommentsEnabled, flag)
		// Spelling the default is still setting the field: the gate never reads the value.
		for _, extra := range []string{`,"allowComments":true`, `,"allowComments":false`} {
			err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, conversionEventCfg(extra))
			requireConversionEventRefusal(t, err, constants.EnvRedditAllowCommentsEnabled)
		}
	}
}

func TestRedditAllowComments_AbsentOrNullIsNeverRefused(t *testing.T) {
	for _, flag := range []string{"", "true"} {
		t.Setenv(constants.EnvRedditAllowCommentsEnabled, flag)
		d := NewRedditDispatcher(fakeConnReader{}, identityEncryptor{})
		for _, extra := range []string{``, `,"allowComments":null`} {
			err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, conversionEventCfg(extra))
			if !errors.Is(err, domain.ErrPreflightNotApplicable) {
				t.Fatalf("flag %q, %s: want admitted, got %v", flag, extra, err)
			}
		}
	}
}

func TestRedditAllowComments_PreflightRules(t *testing.T) {
	t.Setenv(constants.EnvRedditAllowCommentsEnabled, "true")
	d := NewRedditDispatcher(fakeConnReader{}, identityEncryptor{})
	for _, tc := range []struct{ name, extra, want string }{
		{"a string", `,"allowComments":"true"`, "redditConfig.allowComments: must be true or false"},
		{"case-variant key mistyped", `,"AllowComments":1`, "redditConfig.allowComments: must be true or false"},
		{"with an existing post", `,"allowComments":true,"postUrl":"https://www.reddit.com/r/kubernetes/comments/abc123/x/"`, "redditConfig.allowComments: applies only to a post this service authors"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, conversionEventCfg(tc.extra))
			requireConversionEventRefusal(t, err, tc.want)
		})
	}
	for _, extra := range []string{`,"allowComments":true`, `,"allowComments":false`} {
		err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, conversionEventCfg(extra))
		if !errors.Is(err, domain.ErrPreflightNotApplicable) {
			t.Fatalf("%s with the gate on: want admitted, got %v", extra, err)
		}
	}
}

// commentsAPI is a Reddit API stand-in recording the authored post's body.
type commentsAPI struct {
	mu       sync.Mutex
	requests int
	post     map[string]any
	ad       map[string]any
}

func (a *commentsAPI) dispatcher(t *testing.T) *RedditDispatcher {
	t.Helper()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.requests++
		var body struct {
			Data map[string]any `json:"data"`
		}
		if r.Method == http.MethodPost {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
		}
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/posts"):
			a.post = body.Data
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "t3_new"}})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/campaigns"):
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "cmp_1"}})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/ad_groups"):
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "ag_1"}})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/third_party_trackers"):
			_, _ = w.Write([]byte(`{"data":{"click_tracker_domains":["doubleclick.net"],"impression_tracker_domains":["pixel.example"]}}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/ads"):
			a.ad = body.Data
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

const commentsImage = `,"imageUrl":"https://events.example/banner.jpg"`

func TestRedditAllowComments_DispatchSendsTheChoice(t *testing.T) {
	for _, tc := range []struct {
		name, flag, extra string
		want              bool
	}{
		{"omitted keeps comments off", "", commentsImage, false},
		{"false", "true", commentsImage + `,"allowComments":false`, false},
		{"true", "true", commentsImage + `,"allowComments":true`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvRedditAllowCommentsEnabled, tc.flag)
			a := &commentsAPI{}
			if _, err := a.dispatcher(t).Dispatch(context.Background(), testBrief(), model.ProviderRedditAds, conversionEventCfg(tc.extra)); err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			a.mu.Lock()
			defer a.mu.Unlock()
			if got, ok := a.post["allow_comments"].(bool); !ok || got != tc.want {
				t.Fatalf("authored post allow_comments = %v, want %v", a.post["allow_comments"], tc.want)
			}
		})
	}
}

// Dispatch re-checks for any path that skipped PreflightCreate, before any upstream request.
func TestRedditAllowComments_DispatchRefusesBeforeAnyRequest(t *testing.T) {
	for _, tc := range []struct{ name, flag, extra, want string }{
		{"gate off", "", commentsImage + `,"allowComments":true`, constants.EnvRedditAllowCommentsEnabled},
		// A wrong type fails the config decode too; the field-specific refusal must win.
		{"mistyped", "true", commentsImage + `,"allowComments":"yes"`, "must be true or false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvRedditAllowCommentsEnabled, tc.flag)
			a := &commentsAPI{}
			camp, err := a.dispatcher(t).Dispatch(context.Background(), testBrief(), model.ProviderRedditAds, conversionEventCfg(tc.extra))
			if camp != nil {
				t.Fatalf("no campaign may be returned, got %+v", camp)
			}
			requirePreCreate(t, err)
			requireConversionEventRefusal(t, err, tc.want)
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.requests != 0 {
				t.Fatalf("%d Reddit requests were sent before the refusal", a.requests)
			}
		})
	}
}

// A stored config_snapshot replays: an omitted choice stays absent, so the snapshot of a default
// create passes the gate when it is off, and a set one replays to the same value.
func TestRedditAllowComments_ConfigSnapshotReplays(t *testing.T) {
	for _, tc := range []struct{ flag, extra string }{{"", ``}, {"true", `,"allowComments":true`}} {
		t.Setenv(constants.EnvRedditAllowCommentsEnabled, tc.flag)
		var cfg redditConfig
		mustDecode(t, conversionEventCfg(tc.extra), "redditConfig", &cfg)
		snapshot := campaignFromReddit(context.Background(), &reddit.CampaignResult{}, cfg).ConfigSnapshot
		if tc.extra == `` && strings.Contains(string(snapshot), `"allowComments"`) {
			t.Fatalf("snapshot %s records an omitted allowComments", snapshot)
		}
		var again redditConfig
		mustDecode(t, json.RawMessage(`{"redditConfig":`+string(snapshot)+`}`), "redditConfig", &again)
		if err := checkRedditAllowComments(again); err != nil {
			t.Fatalf("snapshot %s does not replay: %v", snapshot, err)
		}
		if !reflect.DeepEqual(again.AllowComments, cfg.AllowComments) {
			t.Fatalf("replayed %v, want %v", again.AllowComments, cfg.AllowComments)
		}
	}
}
