// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

const adPreviewURL = "https://www.facebook.com/ads/api/preview_iframe.php?d=PREVIEWSECRET&t=1"

func adPreviewRoutes(state string) map[string]settingsRoute {
	return map[string]settingsRoute{
		"GET /901": {status: 200, body: state},
		"GET /901/previews": {status: 200, body: `{"data":[{"body":"<iframe src=\"` + strings.ReplaceAll(adPreviewURL, "&", "&amp;") +
			`\" width=\"274\" height=\"213\"></iframe>"}]}`},
	}
}

// The ad is read before its preview, on a created and on an adopted campaign, whatever its status.
func TestMeta_ReadMetaAdPreview_ProvesTheAdThenReadsItsPreview(t *testing.T) {
	for name, row := range map[string]*model.Campaign{"created": adSetRow(), "adopted": adoptedAdSetRow(t)} {
		t.Run(name, func(t *testing.T) {
			d, api := adSetDispatcher(t, adPreviewRoutes(adStatePaused))
			got, err := d.ReadMetaAdPreview(context.Background(), "proj", model.ProviderMetaAds, row, "888", "901", model.MetaAdPreviewInstagramFeed)
			if err != nil {
				t.Fatalf("ReadMetaAdPreview: %v", err)
			}
			if got.PlatformCampaignID != "555" || got.AdSetID != "888" || got.AdID != "901" || got.Format != "instagram_feed" ||
				got.URL != adPreviewURL || got.Width == nil || *got.Width != 274 || got.Height == nil || *got.Height != 213 || !got.ReadAt.Equal(settingsClock) {
				t.Fatalf("preview = %+v", got)
			}
			reqs := api.requests()
			assertSettingsReadOnly(t, reqs, "")
			if len(reqs) != 2 || reqs[0].Path != "/901" || reqs[1].Path != "/901/previews" {
				t.Fatalf("requests = %+v, want the ad, then its preview", reqs)
			}
		})
	}
}

func TestMeta_ReadMetaAdPreview_AnotherOwnersAdIsRefusedBeforeItsPreviewIsRead(t *testing.T) {
	for name, state := range map[string]string{
		"another ad set":   `{"id":"901","adset_id":"889","campaign_id":"555","account_id":"777","status":"ACTIVE"}`,
		"another campaign": `{"id":"901","adset_id":"888","campaign_id":"556","account_id":"777","status":"ACTIVE"}`,
		"another account":  `{"id":"901","adset_id":"888","campaign_id":"555","account_id":"778","status":"ACTIVE"}`,
	} {
		t.Run(name, func(t *testing.T) {
			d, api := adSetDispatcher(t, adPreviewRoutes(state))
			got, err := d.ReadMetaAdPreview(context.Background(), "proj", model.ProviderMetaAds, adSetRow(), "888", "901", model.MetaAdPreviewFacebookFeed)
			if got != nil || !errors.Is(err, domain.ErrMetaAdNotInAdSet) {
				t.Fatalf("got %+v, %v; want ErrMetaAdNotInAdSet", got, err)
			}
			if reqs := api.requests(); len(reqs) != 1 || reqs[0].Path != "/901" {
				t.Fatalf("requests = %+v, want only the ad's own read", reqs)
			}
		})
	}
}

func TestMeta_ReadMetaAdPreview_RefusalsSendNoRequest(t *testing.T) {
	badRow, unknown, foreign := adSetRow(), adSetRow(), adSetRow()
	badRow.PlatformCampaignID = "55x"
	unknown.Result = nil
	foreign.Result = []byte(`{"AccountID":"act_778","CampaignID":"555","AdSetID":"888"}`)
	for _, tc := range []struct {
		name              string
		row               *model.Campaign
		adSet, ad, format string
		want              error
	}{
		{"ad set id", adSetRow(), "0888", "901", "facebook_feed", domain.ErrMetaAdSetInvalid},
		{"ad id", adSetRow(), "888", "9/1", "facebook_feed", domain.ErrMetaAdInvalid},
		{"format", adSetRow(), "888", "901", "MOBILE_FEED_STANDARD", domain.ErrMetaAdPreviewFormatInvalid},
		{"stored campaign id", badRow, "888", "901", "facebook_feed", domain.ErrStoredPlatformIDInvalid},
		{"unknown provenance", unknown, "888", "901", "facebook_feed", domain.ErrCampaignProvenanceUnknown},
		{"another account's campaign", foreign, "888", "901", "facebook_feed", domain.ErrCampaignAccountMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, api := adSetDispatcher(t, adPreviewRoutes(adStateActive))
			got, err := d.ReadMetaAdPreview(context.Background(), "proj", model.ProviderMetaAds, tc.row, tc.adSet, tc.ad, tc.format)
			if got != nil || !errors.Is(err, tc.want) {
				t.Fatalf("got %+v, %v; want %v", got, err, tc.want)
			}
			if reqs := api.requests(); len(reqs) != 0 {
				t.Fatalf("requests = %+v, want none", reqs)
			}
		})
	}
}

// Graph 100/33 on either read, and an unusable preview, are 503 and never absence.
func TestMeta_ReadMetaAdPreview_UnverifiableAnswersAre503(t *testing.T) {
	for name, tc := range map[string]struct {
		route, body string
		status      int
		reads       int
	}{
		"ad missing":       {"GET /901", adSetGraphMissing, 400, 1},
		"preview missing":  {"GET /901/previews", adSetGraphMissing, 400, 2},
		"preview unusable": {"GET /901/previews", `{"data":[{"body":"<iframe src=\"https://evil.example/PREVIEWSECRET\"></iframe>"}]}`, 200, 2},
	} {
		t.Run(name, func(t *testing.T) {
			r := adPreviewRoutes(adStateActive)
			r[tc.route] = settingsRoute{status: tc.status, body: tc.body}
			d, api := adSetDispatcher(t, r)
			got, err := d.ReadMetaAdPreview(context.Background(), "proj", model.ProviderMetaAds, adSetRow(), "888", "901", model.MetaAdPreviewFacebookFeed)
			if got != nil {
				t.Fatalf("got %+v, want no preview", got)
			}
			assertSettings503(t, err)
			if strings.Contains(err.Error(), "PREVIEWSECRET") {
				t.Fatalf("the error carries the preview address: %v", err)
			}
			if n := len(api.requests()); n != tc.reads {
				t.Fatalf("%d requests, want %d", n, tc.reads)
			}
		})
	}
}
