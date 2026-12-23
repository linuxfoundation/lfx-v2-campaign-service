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

// assetResultsBody is one row that serves both the campaign check and the asset query, because the
// fixture answers every search with one body.
func assetResultsBody(channel string) string {
	return `{"results":[{"campaign":{"id":"777","advertisingChannelType":"` + channel + `"},"adGroup":{"id":"11"},` +
		`"adGroupAd":{"ad":{"id":"21"}},"assetGroup":{"id":"61"},"customer":{"currencyCode":"USD"},` +
		`"asset":{"id":"301","type":"TEXT","textAsset":{"text":"Headline"}},` +
		`"adGroupAdAssetView":{"fieldType":"HEADLINE","performanceLabel":"GOOD","enabled":true},` +
		`"assetGroupAsset":{"fieldType":"HEADLINE","status":"ENABLED"},` +
		`"metrics":{"impressions":"40","clicks":"3","costMicros":"4500000","conversions":0.5}}]}`
}

func googleCampaignRow(result string) *model.Campaign {
	var r []byte
	if result != "" {
		r = []byte(result)
	}
	return &model.Campaign{ID: "camp-1", Platform: model.ProviderGoogleAds, PlatformCampaignID: "777", Result: r}
}

// The results per asset read (#1034) reuses ReadResultsByChannel's guards: provenance fails closed
// and a mismatched customer is refused, both before Google is searched.
func TestGoogleAds_ReadAssetResults_RefusesBeforeContact(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result string
		want   error
	}{
		{"no recorded customer", "", domain.ErrCampaignProvenanceUnknown},
		{"another customer", `{"customerId":"9999999999"}`, domain.ErrCampaignAccountMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, requests := settingsDispatcher(t, `{"results":[]}`)
			_, err := d.ReadAssetResults(context.Background(), "proj", model.ProviderGoogleAds, googleCampaignRow(tc.result), 30)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			for _, r := range requests() {
				if strings.Contains(r, "googleAds:search") {
					t.Errorf("searched Google before refusing: %v", requests())
				}
			}
		})
	}
}

func TestGoogleAds_ReadAssetResults_ReadsUnderTheRecordedCustomer(t *testing.T) {
	d, _ := settingsDispatcher(t, assetResultsBody("SEARCH"))
	got, err := d.ReadAssetResults(context.Background(), "proj", model.ProviderGoogleAds, googleCampaignRow(`{"customerId":"1234567890"}`), 14)
	if err != nil {
		t.Fatalf("ReadAssetResults: %v", err)
	}
	if got.CampaignID != "camp-1" || got.CampaignType != "SEARCH" || got.Source != "ad_group_ad_asset_view" || got.Days != 14 ||
		got.Currency != "USD" || len(got.Assets) != 1 {
		t.Fatalf("read = %+v", got)
	}
	if a := got.Assets[0]; a.AssetID != "301" || a.AdID != "21" || a.PerformanceLabel != "GOOD" || a.Enabled == nil || !*a.Enabled || a.AssetGroupID != "" {
		t.Errorf("asset = %+v", a)
	}
}

func TestGoogleAds_ReadAssetResults_PMaxReadsTheAssetGroup(t *testing.T) {
	d, _ := settingsDispatcher(t, assetResultsBody("PERFORMANCE_MAX"))
	got, err := d.ReadAssetResults(context.Background(), "proj", model.ProviderGoogleAds, googleCampaignRow(`{"customerId":"1234567890"}`), 30)
	if err != nil {
		t.Fatalf("ReadAssetResults: %v", err)
	}
	if a := got.Assets[0]; got.Source != "asset_group_asset" || a.AssetGroupID != "61" || a.Status != "ENABLED" || a.AdID != "" || a.PerformanceLabel != "" || a.Enabled != nil {
		t.Errorf("read = %+v / %+v", got, a)
	}
}

func TestGoogleAds_ReadAssetResults_UnsupportedTypes(t *testing.T) {
	for channel, display := range map[string]bool{"DISPLAY": true, "VIDEO": false} {
		d, _ := settingsDispatcher(t, assetResultsBody(channel))
		_, err := d.ReadAssetResults(context.Background(), "proj", model.ProviderGoogleAds, googleCampaignRow(`{"customerId":"1234567890"}`), 30)
		if !errors.Is(err, domain.ErrAssetResultsUnsupported) || errors.Is(err, domain.ErrAssetResultsDisplay) != display {
			t.Errorf("%s: err = %v", channel, err)
		}
	}
}

func TestGoogleAds_ReadAssetResults_AbsentCampaignIsPlatformCampaignAbsent(t *testing.T) {
	d, _ := settingsDispatcher(t, `{"results":[]}`)
	if _, err := d.ReadAssetResults(context.Background(), "proj", model.ProviderGoogleAds, googleCampaignRow(`{"customerId":"1234567890"}`), 30); !errors.Is(err, domain.ErrPlatformCampaignAbsent) {
		t.Fatalf("err = %v, want ErrPlatformCampaignAbsent", err)
	}
}
