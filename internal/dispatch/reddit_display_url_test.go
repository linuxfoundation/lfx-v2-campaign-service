// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// testBrief's registration URL is https://events.example/kc.
const displayOnDomain = `,"displayUrl":"https://events.example/kubecon"`

func TestRedditDisplayURL_PreflightRefusesWhileTheDeploymentGateIsOff(t *testing.T) {
	d := NewRedditDispatcher(fakeConnReader{}, identityEncryptor{})
	for _, flag := range []string{"", "TRUE"} { // a typo fails closed
		t.Setenv(constants.EnvRedditDisplayURLEnabled, flag)
		err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, conversionEventCfg(displayOnDomain))
		requireConversionEventRefusal(t, err, constants.EnvRedditDisplayURLEnabled)
		// Absent is never refused, whatever the gate.
		err = d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, conversionEventCfg(``))
		if !errors.Is(err, domain.ErrPreflightNotApplicable) {
			t.Fatalf("absent with the gate %q: want admitted, got %v", flag, err)
		}
	}
}

func TestRedditDisplayURL_PreflightRules(t *testing.T) {
	t.Setenv(constants.EnvRedditDisplayURLEnabled, "true")
	d := NewRedditDispatcher(fakeConnReader{}, identityEncryptor{})
	for _, tc := range []struct{ name, extra, want string }{
		{"null", `,"displayUrl":null`, "redditConfig.displayUrl: must be a string"},
		{"not a string", `,"displayUrl":7`, "redditConfig.displayUrl: must be a string"},
		{"empty", `,"displayUrl":" "`, "redditConfig.displayUrl: an empty value is refused"},
		{"case-variant key", `,"DisplayUrl":"https://events.example"`, `use "displayUrl" (exact spelling)`},
		{"not absolute", `,"displayUrl":"events.example/kc"`, "redditConfig.displayUrl: must be absolute"},
		{"credentials", `,"displayUrl":"https://u:p@events.example"`, "redditConfig.displayUrl: must not contain embedded credentials"},
		{"with an existing post", displayOnDomain + `,"postUrl":"https://www.reddit.com/r/kubernetes/comments/abc123/x/"`, "redditConfig.displayUrl: applies only to a post this service authors"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, conversionEventCfg(tc.extra))
			requireConversionEventRefusal(t, err, tc.want)
		})
	}
	err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, conversionEventCfg(displayOnDomain))
	if !errors.Is(err, domain.ErrPreflightNotApplicable) {
		t.Fatalf("a display URL with the gate on: want admitted, got %v", err)
	}
}

func TestRedditDisplayURL_DispatchSendsIt(t *testing.T) {
	for _, tc := range []struct{ name, flag, extra, want string }{
		{"omitted sends none", "", commentsImage, ""},
		{"set", "true", commentsImage + displayOnDomain, "https://events.example/kubecon"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvRedditDisplayURLEnabled, tc.flag)
			a := &commentsAPI{}
			if _, err := a.dispatcher(t).Dispatch(context.Background(), testBrief(), model.ProviderRedditAds, conversionEventCfg(tc.extra)); err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			a.mu.Lock()
			defer a.mu.Unlock()
			content, _ := a.post["content"].([]any)
			if len(content) == 0 {
				t.Fatal("the authored post has no content")
			}
			item, _ := content[0].(map[string]any)
			got, has := item["display_url"]
			if tc.want == "" && has {
				t.Fatalf("display_url %v sent with none chosen", got)
			}
			if tc.want != "" && got != tc.want {
				t.Fatalf("display_url = %v, want %s", got, tc.want)
			}
		})
	}
}

// Dispatch re-checks for any path that skipped PreflightCreate, and matches the domain against
// the brief's registration URL, before any upstream request.
func TestRedditDisplayURL_DispatchRefusesBeforeAnyRequest(t *testing.T) {
	for _, tc := range []struct{ name, flag, extra, want string }{
		{"gate off", "", commentsImage + displayOnDomain, constants.EnvRedditDisplayURLEnabled},
		{"mistyped", "true", commentsImage + `,"displayUrl":7`, "redditConfig.displayUrl: must be a string"},
		{"off the destination's domain", "true", commentsImage + `,"displayUrl":"https://other.example"`, "redditConfig.displayUrl: must be on the destination URL's domain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvRedditDisplayURLEnabled, tc.flag)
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

// A stored config_snapshot replays: an omitted display URL stays absent, so the snapshot of a
// default create passes the gate when it is off, and a set one replays to the same value.
func TestRedditDisplayURL_ConfigSnapshotReplays(t *testing.T) {
	for _, tc := range []struct{ flag, extra string }{{"", ``}, {"true", displayOnDomain}} {
		t.Setenv(constants.EnvRedditDisplayURLEnabled, tc.flag)
		var cfg redditConfig
		mustDecode(t, conversionEventCfg(tc.extra), "redditConfig", &cfg)
		snapshot := campaignFromReddit(context.Background(), &reddit.CampaignResult{}, cfg).ConfigSnapshot
		if tc.extra == `` && strings.Contains(string(snapshot), `"displayUrl"`) {
			t.Fatalf("snapshot %s records an omitted displayUrl", snapshot)
		}
		replay := json.RawMessage(`{"redditConfig":` + string(snapshot) + `}`)
		var again redditConfig
		mustDecode(t, replay, "redditConfig", &again)
		if err := checkRedditDisplayURL(replay, again); err != nil {
			t.Fatalf("snapshot %s does not replay: %v", snapshot, err)
		}
		// The stored copy is the caller URL redacted to scheme and host, and still on the
		// destination's domain.
		want := ""
		if cfg.DisplayURL != "" {
			want = "https://events.example"
		}
		if again.DisplayURL != want {
			t.Fatalf("replayed %q, want %q", again.DisplayURL, want)
		}
		if err := checkRedditDisplayURLDomain(again, "https://events.example/kc"); err != nil {
			t.Fatalf("the stored display URL fails the domain check: %v", err)
		}
	}
}

// The stored config_snapshot redacts the display URL to scheme and host: a path or query may
// carry a token, and the snapshot is persisted unencrypted. The full URL still reaches Reddit.
func TestRedditDisplayURL_ConfigSnapshotRedactsIt(t *testing.T) {
	t.Setenv(constants.EnvRedditDisplayURLEnabled, "true")
	secret := `,"displayUrl":"https://events.example/reset/SECRET_PATH?token=SECRET#f"`
	a := &commentsAPI{}
	camp, err := a.dispatcher(t).Dispatch(context.Background(), testBrief(), model.ProviderRedditAds, conversionEventCfg(commentsImage+secret))
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if s := string(camp.ConfigSnapshot); strings.Contains(s, "SECRET") || !strings.Contains(s, `"displayUrl":"https://events.example"`) {
		t.Fatalf("snapshot must keep only the display URL's scheme and host, got: %s", s)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	item, _ := a.post["content"].([]any)[0].(map[string]any)
	if got, _ := item["display_url"].(string); !strings.Contains(got, "token=SECRET") {
		t.Fatalf("the full display URL must still reach Reddit, got %q", got)
	}
}
