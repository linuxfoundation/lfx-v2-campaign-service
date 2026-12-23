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

// C11 part 2 (#1092): the Performance Max page feed behind GOOGLE_ADS_PMAX_PAGE_FEEDS_ENABLED.

func pageFeedExtra() map[string]any {
	return map[string]any{"performanceMaxPageFeed": map[string]any{
		"pages": []map[string]any{{"url": "https://events.example.org/kubecon/", "labels": []string{"events"}}},
	}}
}

// Anything but exactly "true" refuses the feed before any request, in Dispatch and as a 400.
func TestGoogleAds_PMaxPageFeedGate(t *testing.T) {
	for _, env := range []string{unsetEnv, "", "false", "TRUE"} {
		t.Run("env="+env, func(t *testing.T) {
			setGateEnv(t, constants.EnvGoogleAdsPMaxPageFeedsEnabled, env)
			opts, cap := targetingServers(t)
			d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
			cfg := pmaxSignalsConfig(t, "performance-max", pageFeedExtra())
			camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, cfg)
			if err == nil || !strings.Contains(err.Error(), "performanceMaxPageFeed is disabled") ||
				!strings.Contains(err.Error(), constants.EnvGoogleAdsPMaxPageFeedsEnabled) {
				t.Fatalf("err = %v, want the refusal naming the flag", err)
			}
			if camp != nil {
				t.Errorf("nothing may be created for a refused input, got %+v", camp)
			}
			cap.mu.Lock()
			defer cap.mu.Unlock()
			if cap.sawBudget || len(cap.campaigns) != 0 {
				t.Error("the refusal must happen before any request, the budget included")
			}
			if err := d.PreflightCreate(context.Background(), "p", model.ProviderGoogleAds, cfg); !errors.Is(err, domain.ErrCreateConfigInvalid) ||
				!strings.Contains(err.Error(), "performanceMaxPageFeed is disabled") {
				t.Errorf("PreflightCreate = %v, want the gate refusal", err)
			}
		})
	}
}

// Dispatch's decoder matches "Pages" as "pages", so PreflightCreate must too: a mixed-case key
// is gated and shape-checked like the lower-case one, never left to a queued job.
func TestGoogleAds_PMaxPageFeedMixedCaseKeyIsPreflighted(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsPMaxPageFeedsEnabled, unsetEnv)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{})
	for raw, want := range map[string]string{
		`{"googleAdsConfig":{"budget":50,"channel":"performance-max","performanceMaxPageFeed":{"Pages":[{"url":"https://e.example.org/"}]}}}`: "performanceMaxPageFeed is disabled",
		`{"googleAdsConfig":{"budget":50,"channel":"performance-max","performanceMaxPageFeed":{"PAGES":"https://e.example.org/"}}}`:           "pages must be a list of objects",
	} {
		if err := d.PreflightCreate(context.Background(), "p", model.ProviderGoogleAds, json.RawMessage(raw)); !errors.Is(err, domain.ErrCreateConfigInvalid) ||
			!strings.Contains(err.Error(), want) {
			t.Errorf("PreflightCreate(%s) = %v, want %q", raw, err, want)
		}
	}
}

// With the flag on, a duplicate key in another case is refused for its shape too: the raw read
// sees only the last value, while Dispatch's typed decode fails on the earlier wrong-type one.
func TestGoogleAds_PMaxPageFeedDuplicateCaseKeyIsPreflighted(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsPMaxPageFeedsEnabled, "true")
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{})
	for _, raw := range []string{
		`{"googleAdsConfig":{"budget":50,"channel":"performance-max","performanceMaxPageFeed":{"Pages":"x","pages":[{"url":"https://e.example.org/"}]}}}`,
		`{"googleAdsConfig":{"budget":50,"channel":"performance-max","PerformanceMaxPageFeed":"x","performanceMaxPageFeed":{"pages":[]}}}`,
	} {
		if err := d.PreflightCreate(context.Background(), "p", model.ProviderGoogleAds, json.RawMessage(raw)); !errors.Is(err, domain.ErrCreateConfigInvalid) ||
			!strings.Contains(err.Error(), "must be an object with a pages list") {
			t.Errorf("PreflightCreate(%s) = %v, want the shape refusal", raw, err)
		}
	}
}

// A config that is not an object, or a googleAdsConfig that is not one, fails the typed decode
// too, but is not the page feed's fault: PreflightCreate must not name the page feed for it.
func TestGoogleAds_PMaxPageFeedPreflightBlamesOnlyItsOwnField(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsPMaxPageFeedsEnabled, "true")
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{})
	for _, raw := range []string{`"not an object"`, `{"googleAdsConfig":"not an object"}`, `{"googleAdsConfig":["x"]}`} {
		if err := d.PreflightCreate(context.Background(), "p", model.ProviderGoogleAds, json.RawMessage(raw)); err != nil &&
			strings.Contains(err.Error(), "performanceMaxPageFeed") {
			t.Errorf("PreflightCreate(%s) = %v, want no page feed refusal", raw, err)
		}
	}
}

// With the flag on the pages reach the client (no creative here, so the create stops nowhere
// near the asset group, but the feed's own refusal for a bad page proves the mapping), and
// PreflightCreate refuses a wrong shape before any job.
func TestGoogleAds_PMaxPageFeedMappingAndShape(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsPMaxPageFeedsEnabled, "true")
	opts, _ := targetingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	bad := pmaxSignalsConfig(t, "performance-max", map[string]any{"performanceMaxPageFeed": map[string]any{
		"pages": []map[string]any{{"url": "/careers"}},
	}})
	if err := d.PreflightCreate(context.Background(), "p", model.ProviderGoogleAds, bad); !errors.Is(err, domain.ErrPreflightNotApplicable) {
		t.Fatalf("PreflightCreate = %v, want ErrPreflightNotApplicable", err)
	}
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, bad); err == nil ||
		!strings.Contains(err.Error(), "page feed page 0 must be a full http:// or https:// URL") {
		t.Fatalf("Dispatch = %v, want the client's page refusal", err)
	}
	for raw, want := range map[string]string{
		`{"googleAdsConfig":{"budget":50,"channel":"performance-max","performanceMaxPageFeed":["https://e.example.org/"]}}`:           "must be an object with a pages list",
		`{"googleAdsConfig":{"budget":50,"channel":"performance-max","performanceMaxPageFeed":{"pages":"https://e.example.org/"}}}`:   "pages must be a list of objects",
		`{"googleAdsConfig":{"budget":50,"channel":"performance-max","performanceMaxPageFeed":{"pages":["https://e.example.org/"]}}}`: "pages must be a list of objects",
	} {
		if err := d.PreflightCreate(context.Background(), "p", model.ProviderGoogleAds, json.RawMessage(raw)); !errors.Is(err, domain.ErrCreateConfigInvalid) ||
			!strings.Contains(err.Error(), want) {
			t.Errorf("PreflightCreate(%s) = %v, want %q", raw, err, want)
		}
	}
}

// The snapshot keeps each page and its labels but no url; the config sent to Google is unchanged.
func TestGoogleAds_PMaxPageFeedSnapshot(t *testing.T) {
	cfg := googleAdsConfig{PerformanceMaxPageFeed: &googleAdsPageFeedConfig{Pages: []googleAdsPageFeedPageConfig{
		{URL: "https://events.example.org/reset/s3cret", Labels: []string{"events"}},
	}}}
	raw, err := json.Marshal(googleAdsSnapshotConfig(cfg))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(raw), "s3cret") || strings.Contains(string(raw), "example.org") || !strings.Contains(string(raw), `"events"`) {
		t.Errorf("snapshot = %s, want labels kept and no url", raw)
	}
	if cfg.PerformanceMaxPageFeed.Pages[0].URL != "https://events.example.org/reset/s3cret" {
		t.Error("the config sent to Google was changed")
	}
}
