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
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// The text reaches Reddit whole; the stored copy keeps only the scheme and host of a link in it.
func TestRedditTextAds_Dispatch(t *testing.T) {
	t.Setenv(constants.EnvRedditTextAdsEnabled, "true")
	h := &redditAssetHarness{}
	camp, err := h.dispatcher(t).Dispatch(context.Background(), assetBrief(), model.ProviderRedditAds,
		redditAssetCfg(`,"textBody":" Join us: https://events.example.org/reset/SECRET "`))
	if err != nil || camp.Status != campaignStatusCreated {
		t.Fatalf("dispatch: %+v, %v", camp, err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.postType != "TEXT" || h.postBody != "Join us: https://events.example.org/reset/SECRET" || len(h.content) != 1 || h.content[0].MediaURL != "" {
		t.Errorf("post = %q %q %+v", h.postType, h.postBody, h.content)
	}
	if snap := string(camp.ConfigSnapshot); strings.Contains(snap, "SECRET") || !strings.Contains(snap, `"textBody":"`) || !strings.Contains(snap, "Join us") {
		t.Errorf("snapshot = %s", snap)
	}
}

// Each rule is a 400 before a job exists, and the same refusal, before any Reddit call, for a job that skipped it.
func TestRedditTextAds_Refused(t *testing.T) {
	const text = `,"textBody":"SECRET"`
	for name, tc := range map[string]struct {
		flag, perVariant, cfg, want string
	}{
		// Each flag case would also fail the next rule, so the gate is what decides its answer.
		"flag off":           {"", "", `,"textBody":" "`, constants.EnvRedditTextAdsEnabled},
		"flag typo":          {"TRUE", "", `,"textBody":" "`, constants.EnvRedditTextAdsEnabled},
		"not a string":       {"", "", `,"TextBody":5`, "redditConfig.textBody: must be a string"},
		"blank":              {"true", "", `,"textBody":""`, "textBody must not be blank"},
		"too long":           {"true", "", `,"textBody":"` + strings.Repeat("a", 40001) + `"`, "(max 40000)"},
		"a post":             {"true", "", text + `,"postUrl":"t3_abc123"`, "cannot be combined"},
		"an image URL":       {"true", "", text + `,"imageUrl":"https://x.example/a.png"`, "cannot be combined"},
		"a stored image":     {"true", "", text + `,"imageAssetId":"` + raAsset + `"`, "cannot be combined"},
		"several variants":   {"true", "true", text + `,"variants":[{"headline":"A"},{"headline":"B"}]`, "at most one variant"},
		"video views":        {"true", "", text + `,"objective":"video_views","videoGoal":"VIDEO_VIEW_6S"`, "needs a video"},
		"beside a bad field": {"", "", text + `,"keywords":"not-a-list"`, constants.EnvRedditTextAdsEnabled},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(constants.EnvRedditTextAdsEnabled, tc.flag)
			t.Setenv(constants.EnvRedditAdPerVariantEnabled, tc.perVariant)
			h := &redditAssetHarness{}
			d := h.dispatcher(t)
			d.SetCreativeAssetURLs(ownedSizer(), testAssetSigner(t))
			err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, redditAssetCfg(tc.cfg))
			requireConfigInvalid(t, err, tc.want)
			if strings.Contains(err.Error(), "SECRET") {
				t.Errorf("err = %v repeats the text", err)
			}
			if name == "beside a bad field" {
				return // Dispatch's own decode refuses that field first.
			}
			camp, err := d.Dispatch(context.Background(), assetBrief(), model.ProviderRedditAds, redditAssetCfg(tc.cfg))
			requirePreCreate(t, err)
			if camp != nil || !strings.Contains(err.Error(), tc.want) || h.calls.Load() != 0 {
				t.Errorf("dispatch: %+v, %v after %d calls", camp, err, h.calls.Load())
			}
		})
	}
	for _, flag := range []string{"", "true"} {
		t.Setenv(constants.EnvRedditTextAdsEnabled, flag)
		d := NewRedditDispatcher(fakeConnReader{}, identityEncryptor{})
		if err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, redditAssetCfg(`,"textBody":null`)); !errors.Is(err, domain.ErrPreflightNotApplicable) {
			t.Errorf("flag %q: null is refused: %v", flag, err)
		}
	}
}

// The gate also covers a text beside a video or a carousel whose own flags are off.
func TestCheckRedditTextChoice_OneCreative(t *testing.T) {
	t.Setenv(constants.EnvRedditTextAdsEnabled, "true")
	for _, extra := range []string{`"videoAssetId":"v"`, `"thumbnailAssetId":"t"`, `"carouselCards":[]`} {
		var cfg redditConfig
		if err := json.Unmarshal([]byte(`{"textBody":"a",`+extra+`}`), &cfg); err != nil {
			t.Fatal(err)
		}
		if _, err := checkRedditTextChoice(cfg); err == nil || !strings.Contains(err.Error(), "cannot be combined") {
			t.Errorf("%s: err = %v", extra, err)
		}
	}
}
