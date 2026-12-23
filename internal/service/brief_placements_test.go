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

// placementsDispatcher stands in for the Google Ads adapter's PlacementsReader.
type placementsDispatcher struct {
	err     error
	read    *model.CampaignPlacements
	reached bool
	days    int
}

func (d *placementsDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *placementsDispatcher) ReadPlacements(_ context.Context, _ string, _ model.Provider, _ *model.Campaign, days int) (*model.CampaignPlacements, error) {
	d.reached = true
	d.days = days
	if d.err != nil {
		return nil, d.err
	}
	return d.read, nil
}

func placementsPayload(days int) *briefs.GetCampaignPlacementsPayload {
	p := &briefs.GetCampaignPlacementsPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1"}
	if days != 0 {
		p.Days = &days
	}
	return p
}

// #1028: a Display row carries every metric and its ad group; a Performance Max row carries
// impressions only, the rest ABSENT (never 0) and named in missing_fields. An empty read is `[]`
// and an unnamed currency is absent.
func TestGetCampaignPlacements_RendersTheWireBody(t *testing.T) {
	clicks, cost, conv := int64(3), int64(4500000), 0.5
	d := &placementsDispatcher{read: &model.CampaignPlacements{
		CampaignID: "c1", PlatformCampaignID: "777", Platform: model.ProviderGoogleAds, CampaignType: "DISPLAY",
		Source: "detail_placement_view", MissingFields: []string{}, Days: 30,
		WindowStart: time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC), WindowEnd: time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC),
		Currency: "USD", ReadAt: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC),
		Placements: []model.Placement{
			{Placement: "a.example", PlacementType: "WEBSITE", DisplayName: "A", TargetURL: "https://a.example", AdGroupID: "11",
				Impressions: 40, Clicks: &clicks, CostMicros: &cost, Conversions: &conv},
		},
	}}
	res, err := keywordActionService(t, model.ProviderGoogleAds, d).GetCampaignPlacements(context.Background(), placementsPayload(30))
	if err != nil {
		t.Fatalf("GetCampaignPlacements: %v", err)
	}
	body, _ := json.Marshal(briefsserver.NewGetCampaignPlacementsResponseBody(res))
	want := `{"campaign_id":"c1","platform_campaign_id":"777","platform":"google-ads","campaign_type":"DISPLAY",` +
		`"source":"detail_placement_view","missing_fields":[],"days":30,"window_start":"2026-11-20","window_end":"2026-12-19",` +
		`"currency":"USD","read_at":"2026-12-19T10:00:00Z","placements":[{"placement":"a.example","placement_type":"WEBSITE",` +
		`"display_name":"A","target_url":"https://a.example","ad_group_id":"11","impressions":40,"clicks":3,"cost_micros":4500000,` +
		`"conversions":0.5}],"truncated":false}`
	if string(body) != want {
		t.Errorf("wire body = %s\nwant        %s", body, want)
	}

	d.read.CampaignType, d.read.Source, d.read.Currency = "PERFORMANCE_MAX", "performance_max_placement_view", ""
	d.read.MissingFields = []string{"ad_group_id", "clicks", "cost_micros", "conversions"}
	d.read.Placements = []model.Placement{{Placement: "dQw4w9WgXcQ", PlacementType: "YOUTUBE_VIDEO", Impressions: 9}}
	res, err = keywordActionService(t, model.ProviderGoogleAds, d).GetCampaignPlacements(context.Background(), placementsPayload(30))
	if err != nil {
		t.Fatalf("GetCampaignPlacements (pmax): %v", err)
	}
	body, _ = json.Marshal(briefsserver.NewGetCampaignPlacementsResponseBody(res))
	if got := string(body); !contains(got, `"placements":[{"placement":"dQw4w9WgXcQ","placement_type":"YOUTUBE_VIDEO","impressions":9}]`) ||
		!contains(got, `"missing_fields":["ad_group_id","clicks","cost_micros","conversions"]`) || contains(got, `"currency"`) {
		t.Errorf("pmax body = %s, want impressions only, the rest named missing and no currency", got)
	}

	d.read.Placements = nil
	res, err = keywordActionService(t, model.ProviderGoogleAds, d).GetCampaignPlacements(context.Background(), placementsPayload(30))
	if err != nil {
		t.Fatalf("GetCampaignPlacements (empty): %v", err)
	}
	body, _ = json.Marshal(briefsserver.NewGetCampaignPlacementsResponseBody(res))
	if got := string(body); !contains(got, `"placements":[]`) {
		t.Errorf("empty body = %s, want placements []", got)
	}
}

func TestGetCampaignPlacements_Days(t *testing.T) {
	read := &model.CampaignPlacements{Platform: model.ProviderGoogleAds}
	for in, want := range map[int]int{7: 7, 90: 90, 0: 30} {
		d := &placementsDispatcher{read: read}
		if _, err := keywordActionService(t, model.ProviderGoogleAds, d).GetCampaignPlacements(context.Background(), placementsPayload(in)); err != nil {
			t.Fatalf("days %d: %v", in, err)
		}
		if d.days != want {
			t.Errorf("days %d reached the dispatcher as %d, want %d", in, d.days, want)
		}
	}
	for _, in := range []int{6, 91, -1} {
		d := &placementsDispatcher{read: read}
		_, err := keywordActionService(t, model.ProviderGoogleAds, d).GetCampaignPlacements(context.Background(), placementsPayload(in))
		if _, ok := err.(*briefs.BadRequestError); !ok || d.reached {
			t.Errorf("days %d: got %T (reached %v), want 400 without the dispatcher", in, err, d.reached)
		}
	}
}

func TestGetCampaignPlacements_OtherPlatformsAre400WithoutContactingTheDispatcher(t *testing.T) {
	for _, p := range []model.Provider{model.ProviderLinkedInAds, model.ProviderMicrosoftAds, model.ProviderMetaAds, model.ProviderRedditAds, model.ProviderTwitterAds} {
		d := &placementsDispatcher{}
		_, err := keywordActionService(t, p, d).GetCampaignPlacements(context.Background(), placementsPayload(30))
		if _, ok := err.(*briefs.BadRequestError); !ok || d.reached {
			t.Errorf("%s: got %T (reached %v), want 400 without the dispatcher", p, err, d.reached)
		}
	}
}

func TestGetCampaignPlacements_UnprovisionedIs409WithoutContactingTheDispatcher(t *testing.T) {
	d := &placementsDispatcher{}
	_, err := keywordActionServiceUnprovisioned(t, model.ProviderGoogleAds, d).GetCampaignPlacements(context.Background(), placementsPayload(30))
	if _, ok := err.(*briefs.ConflictError); !ok || d.reached {
		t.Fatalf("got %T (reached %v), want 409 without the dispatcher", err, d.reached)
	}
}

func TestGetCampaignPlacements_ClassifiesFailures(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch), "409 re-dispatched"},
		{domain.ErrCampaignAccountMismatch, "409 reconnect"},
		{fmt.Errorf("%w: google-ads campaign 777", domain.ErrPlatformCampaignAbsent), "404"},
		// A Search or Video campaign: refused as unsupported, never read as empty.
		{fmt.Errorf("%w: campaign 777 is SEARCH", domain.ErrPlacementsUnsupported), "400"},
		{errors.Join(domain.ErrSystemConnectionNotUsable, domain.ErrConnectionNotUsable), "500"},
		{fmt.Errorf("wrapped: %w", domain.ErrNotFound), "404"},
		{errors.Join(domain.ErrAccountNotSelected, domain.ErrConnectionNotUsable), "409 no ad account"},
		{domain.ErrConnectionNotUsable, "409 not usable"},
		{errors.Join(domain.ErrSystemConnectionMissing, domain.ErrNotFound), "500"},
		{domain.ErrCredentialDecryptionFailed, "500"},
		{errors.New("googleAds:search: 502"), "503"},
	}
	for _, tc := range cases {
		_, err := keywordActionService(t, model.ProviderGoogleAds, &placementsDispatcher{err: tc.err}).
			GetCampaignPlacements(context.Background(), placementsPayload(30))
		got := ""
		switch e := err.(type) {
		case *briefs.ConflictError:
			got = "409 " + e.Message
		case *briefs.NotFoundError:
			got = "404"
		case *briefs.BadRequestError:
			got = "400"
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
