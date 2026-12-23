// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	briefsserver "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_briefs/server"
	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// assetResultsDispatcher stands in for the Google Ads adapter's AssetResultsReader.
type assetResultsDispatcher struct {
	err     error
	read    *model.CampaignAssetResults
	reached bool
	days    int
}

func (d *assetResultsDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *assetResultsDispatcher) ReadAssetResults(_ context.Context, _ string, _ model.Provider, _ *model.Campaign, days int) (*model.CampaignAssetResults, error) {
	d.reached = true
	d.days = days
	if d.err != nil {
		return nil, d.err
	}
	return d.read, nil
}

func assetResultsPayload(days int) *briefs.GetCampaignAssetResultsPayload {
	p := &briefs.GetCampaignAssetResultsPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1"}
	if days != 0 {
		p.Days = &days
	}
	return p
}

// #1034: a Search row carries its ad, label, pin and enabled flag; a Performance Max row carries
// its asset group and status, the rest ABSENT (never zero or false). An empty read is `[]`.
func TestGetCampaignAssetResults_RendersTheWireBody(t *testing.T) {
	enabled := true
	d := &assetResultsDispatcher{read: &model.CampaignAssetResults{
		CampaignID: "c1", PlatformCampaignID: "777", Platform: model.ProviderGoogleAds, CampaignType: "SEARCH",
		Source: "ad_group_ad_asset_view", MissingFields: []string{"asset_group_id", "status"}, Days: 30,
		WindowStart: time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC), WindowEnd: time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC),
		Currency: "USD", ReadAt: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC),
		Assets: []model.AssetResult{{AssetID: "301", AssetType: "TEXT", FieldType: "HEADLINE", Text: "Hi", AdGroupID: "11", AdID: "21",
			PerformanceLabel: "GOOD", PinnedField: "HEADLINE_1", Enabled: &enabled, Impressions: 40, Clicks: 3, CostMicros: 4500000, Conversions: 0.5}},
	}}
	res, err := keywordActionService(t, model.ProviderGoogleAds, d).GetCampaignAssetResults(context.Background(), assetResultsPayload(30))
	if err != nil {
		t.Fatalf("GetCampaignAssetResults: %v", err)
	}
	body, _ := json.Marshal(briefsserver.NewGetCampaignAssetResultsResponseBody(res))
	want := `{"campaign_id":"c1","platform_campaign_id":"777","platform":"google-ads","campaign_type":"SEARCH",` +
		`"source":"ad_group_ad_asset_view","missing_fields":["asset_group_id","status"],"days":30,"window_start":"2026-11-20",` +
		`"window_end":"2026-12-19","currency":"USD","read_at":"2026-12-19T10:00:00Z","assets":[{"asset_id":"301","asset_type":"TEXT",` +
		`"field_type":"HEADLINE","text":"Hi","ad_group_id":"11","ad_id":"21","performance_label":"GOOD","pinned_field":"HEADLINE_1",` +
		`"enabled":true,"impressions":40,"clicks":3,"cost_micros":4500000,"conversions":0.5}],"truncated":false}`
	if string(body) != want {
		t.Errorf("wire body = %s\nwant        %s", body, want)
	}

	d.read.CampaignType, d.read.Source = "PERFORMANCE_MAX", "asset_group_asset"
	d.read.MissingFields = []string{"ad_group_id", "ad_id", "performance_label", "pinned_field", "enabled"}
	d.read.Assets = []model.AssetResult{{AssetID: "401", AssetType: "IMAGE", FieldType: "LOGO", AssetGroupID: "61", Status: "ENABLED", Impressions: 9}}
	res, err = keywordActionService(t, model.ProviderGoogleAds, d).GetCampaignAssetResults(context.Background(), assetResultsPayload(30))
	if err != nil {
		t.Fatalf("GetCampaignAssetResults (pmax): %v", err)
	}
	body, _ = json.Marshal(briefsserver.NewGetCampaignAssetResultsResponseBody(res))
	if got := string(body); !contains(got, `"assets":[{"asset_id":"401","asset_type":"IMAGE","field_type":"LOGO","asset_group_id":"61","status":"ENABLED","impressions":9,"clicks":0,"cost_micros":0,"conversions":0}]`) {
		t.Errorf("pmax body = %s, want no ad, label, pin or enabled keys", got)
	}

	d.read.Assets = nil
	res, err = keywordActionService(t, model.ProviderGoogleAds, d).GetCampaignAssetResults(context.Background(), assetResultsPayload(30))
	if err != nil {
		t.Fatalf("GetCampaignAssetResults (empty): %v", err)
	}
	body, _ = json.Marshal(briefsserver.NewGetCampaignAssetResultsResponseBody(res))
	if got := string(body); !contains(got, `"assets":[]`) {
		t.Errorf("empty body = %s, want assets []", got)
	}
}

func TestGetCampaignAssetResults_Days(t *testing.T) {
	read := &model.CampaignAssetResults{Platform: model.ProviderGoogleAds}
	for in, want := range map[int]int{7: 7, 90: 90, 0: 30} {
		d := &assetResultsDispatcher{read: read}
		if _, err := keywordActionService(t, model.ProviderGoogleAds, d).GetCampaignAssetResults(context.Background(), assetResultsPayload(in)); err != nil {
			t.Fatalf("days %d: %v", in, err)
		}
		if d.days != want {
			t.Errorf("days %d reached the dispatcher as %d, want %d", in, d.days, want)
		}
	}
	for _, in := range []int{6, 91, -1} {
		d := &assetResultsDispatcher{read: read}
		_, err := keywordActionService(t, model.ProviderGoogleAds, d).GetCampaignAssetResults(context.Background(), assetResultsPayload(in))
		if _, ok := err.(*briefs.BadRequestError); !ok || d.reached {
			t.Errorf("days %d: got %T (reached %v), want 400 without the dispatcher", in, err, d.reached)
		}
	}
}

func TestGetCampaignAssetResults_OtherPlatformsAre400WithoutContactingTheDispatcher(t *testing.T) {
	for _, p := range []model.Provider{model.ProviderLinkedInAds, model.ProviderMicrosoftAds, model.ProviderMetaAds, model.ProviderRedditAds, model.ProviderTwitterAds} {
		d := &assetResultsDispatcher{}
		_, err := keywordActionService(t, p, d).GetCampaignAssetResults(context.Background(), assetResultsPayload(30))
		if _, ok := err.(*briefs.BadRequestError); !ok || d.reached {
			t.Errorf("%s: got %T (reached %v), want 400 without the dispatcher", p, err, d.reached)
		}
	}
}

func TestGetCampaignAssetResults_UnprovisionedIs409WithoutContactingTheDispatcher(t *testing.T) {
	d := &assetResultsDispatcher{}
	_, err := keywordActionServiceUnprovisioned(t, model.ProviderGoogleAds, d).GetCampaignAssetResults(context.Background(), assetResultsPayload(30))
	if _, ok := err.(*briefs.ConflictError); !ok || d.reached {
		t.Fatalf("got %T (reached %v), want 409 without the dispatcher", err, d.reached)
	}
}

func TestGetCampaignAssetResults_ClassifiesFailures(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch), "409 re-dispatched"},
		{domain.ErrCampaignAccountMismatch, "409 reconnect"},
		{fmt.Errorf("%w: google-ads campaign 777", domain.ErrPlatformCampaignAbsent), "404"},
		// A Video campaign: refused as unsupported, never read as empty.
		{fmt.Errorf("%w: campaign 777 is VIDEO", domain.ErrAssetResultsUnsupported), "400 results per asset apply to Google Ads Search"},
		{fmt.Errorf("%w: campaign 777 is DISPLAY", errors.Join(domain.ErrAssetResultsUnsupported, domain.ErrAssetResultsDisplay)), "400 Google does not report results per asset for responsive display ads"},
		{errors.Join(domain.ErrSystemConnectionNotUsable, domain.ErrConnectionNotUsable), "500"},
		{fmt.Errorf("wrapped: %w", domain.ErrNotFound), "404"},
		{errors.Join(domain.ErrAccountNotSelected, domain.ErrConnectionNotUsable), "409 no ad account"},
		{domain.ErrConnectionNotUsable, "409 not usable"},
		{errors.Join(domain.ErrSystemConnectionMissing, domain.ErrNotFound), "500"},
		{domain.ErrCredentialDecryptionFailed, "500"},
		{errors.New("googleAds:search: 502"), "503"},
	}
	for _, tc := range cases {
		_, err := keywordActionService(t, model.ProviderGoogleAds, &assetResultsDispatcher{err: tc.err}).
			GetCampaignAssetResults(context.Background(), assetResultsPayload(30))
		got := ""
		switch e := err.(type) {
		case *briefs.ConflictError:
			got = "409 " + e.Message
		case *briefs.NotFoundError:
			got = "404"
		case *briefs.BadRequestError:
			got = "400 " + e.Message
		case *briefs.InternalServerError:
			got = "500"
		case *briefs.ConnServiceUnavailableError:
			got = "503"
		default:
			got = fmt.Sprintf("%T", err)
		}
		if !matchesClass(got, tc.want) {
			t.Errorf("%v: got %q, want %q", tc.err, got, tc.want)
		}
	}
}
