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

// resultsByChannelDispatcher stands in for the Google Ads adapter's ResultsByChannelReader.
type resultsByChannelDispatcher struct {
	err     error
	read    *model.CampaignResultsByChannel
	reached bool
	days    int
}

func (d *resultsByChannelDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *resultsByChannelDispatcher) ReadResultsByChannel(_ context.Context, _ string, _ model.Provider, _ *model.Campaign, days int) (*model.CampaignResultsByChannel, error) {
	d.reached = true
	d.days = days
	if d.err != nil {
		return nil, d.err
	}
	return d.read, nil
}

func resultsByChannelPayload(days int) *briefs.GetCampaignResultsByChannelPayload {
	p := &briefs.GetCampaignResultsByChannelPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1"}
	if days != 0 {
		p.Days = &days
	}
	return p
}

// #1026: the wire body names the campaign type, window and currency and every network with its
// label; an empty list is `[]` and an unnamed currency is absent.
func TestGetCampaignResultsByChannel_RendersTheWireBody(t *testing.T) {
	d := &resultsByChannelDispatcher{read: &model.CampaignResultsByChannel{
		CampaignID: "c1", PlatformCampaignID: "777", Platform: model.ProviderGoogleAds, CampaignType: "DEMAND_GEN", Days: 30,
		WindowStart: time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC), WindowEnd: time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC),
		Currency: "USD", ReadAt: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC),
		Channels: []model.ChannelResult{
			{Network: "DISCOVER", Label: "Discover", Impressions: 40, Clicks: 3, CostMicros: 4500000, Conversions: 0.5},
			{Network: "SOMETHING_NEW", Label: "SOMETHING_NEW", Impressions: 2},
		},
	}}
	res, err := keywordActionService(t, model.ProviderGoogleAds, d).GetCampaignResultsByChannel(context.Background(), resultsByChannelPayload(30))
	if err != nil {
		t.Fatalf("GetCampaignResultsByChannel: %v", err)
	}
	body, _ := json.Marshal(briefsserver.NewGetCampaignResultsByChannelResponseBody(res))
	want := `{"campaign_id":"c1","platform_campaign_id":"777","platform":"google-ads","campaign_type":"DEMAND_GEN","days":30,` +
		`"window_start":"2026-11-20","window_end":"2026-12-19","currency":"USD","read_at":"2026-12-19T10:00:00Z",` +
		`"channels":[{"network":"DISCOVER","label":"Discover","impressions":40,"clicks":3,"cost_micros":4500000,"conversions":0.5},` +
		`{"network":"SOMETHING_NEW","label":"SOMETHING_NEW","impressions":2,"clicks":0,"cost_micros":0,"conversions":0}]}`
	if string(body) != want {
		t.Errorf("wire body = %s\nwant        %s", body, want)
	}

	d.read.Channels, d.read.Currency = nil, ""
	res, err = keywordActionService(t, model.ProviderGoogleAds, d).GetCampaignResultsByChannel(context.Background(), resultsByChannelPayload(30))
	if err != nil {
		t.Fatalf("GetCampaignResultsByChannel (empty): %v", err)
	}
	body, _ = json.Marshal(briefsserver.NewGetCampaignResultsByChannelResponseBody(res))
	if got := string(body); !contains(got, `"channels":[]`) || contains(got, `"currency"`) {
		t.Errorf("empty body = %s, want channels [] and no currency key", got)
	}
}

func TestGetCampaignResultsByChannel_Days(t *testing.T) {
	read := &model.CampaignResultsByChannel{Platform: model.ProviderGoogleAds}
	for in, want := range map[int]int{7: 7, 90: 90, 0: 30} {
		d := &resultsByChannelDispatcher{read: read}
		if _, err := keywordActionService(t, model.ProviderGoogleAds, d).GetCampaignResultsByChannel(context.Background(), resultsByChannelPayload(in)); err != nil {
			t.Fatalf("days %d: %v", in, err)
		}
		if d.days != want {
			t.Errorf("days %d reached the dispatcher as %d, want %d", in, d.days, want)
		}
	}
	for _, in := range []int{6, 91, -1} {
		d := &resultsByChannelDispatcher{read: read}
		_, err := keywordActionService(t, model.ProviderGoogleAds, d).GetCampaignResultsByChannel(context.Background(), resultsByChannelPayload(in))
		if _, ok := err.(*briefs.BadRequestError); !ok || d.reached {
			t.Errorf("days %d: got %T (reached %v), want 400 without the dispatcher", in, err, d.reached)
		}
	}
}

func TestGetCampaignResultsByChannel_OtherPlatformsAre400WithoutContactingTheDispatcher(t *testing.T) {
	for _, p := range []model.Provider{model.ProviderLinkedInAds, model.ProviderMicrosoftAds, model.ProviderMetaAds, model.ProviderRedditAds, model.ProviderTwitterAds} {
		d := &resultsByChannelDispatcher{}
		_, err := keywordActionService(t, p, d).GetCampaignResultsByChannel(context.Background(), resultsByChannelPayload(30))
		if _, ok := err.(*briefs.BadRequestError); !ok || d.reached {
			t.Errorf("%s: got %T (reached %v), want 400 without the dispatcher", p, err, d.reached)
		}
	}
}

func TestGetCampaignResultsByChannel_UnprovisionedIs409WithoutContactingTheDispatcher(t *testing.T) {
	d := &resultsByChannelDispatcher{}
	_, err := keywordActionServiceUnprovisioned(t, model.ProviderGoogleAds, d).GetCampaignResultsByChannel(context.Background(), resultsByChannelPayload(30))
	if _, ok := err.(*briefs.ConflictError); !ok || d.reached {
		t.Fatalf("got %T (reached %v), want 409 without the dispatcher", err, d.reached)
	}
}

func TestGetCampaignResultsByChannel_ClassifiesFailures(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch), "409 re-dispatched"},
		{domain.ErrCampaignAccountMismatch, "409 reconnect"},
		{fmt.Errorf("%w: google-ads campaign 777", domain.ErrPlatformCampaignAbsent), "404"},
		// A Search or Display campaign: refused as unsupported, never read as empty.
		{fmt.Errorf("%w: campaign 777 is SEARCH", domain.ErrResultsByChannelUnsupported), "400"},
		{errors.Join(domain.ErrSystemConnectionNotUsable, domain.ErrConnectionNotUsable), "500"},
		{fmt.Errorf("wrapped: %w", domain.ErrNotFound), "404"},
		{errors.Join(domain.ErrAccountNotSelected, domain.ErrConnectionNotUsable), "409 no ad account"},
		{domain.ErrConnectionNotUsable, "409 not usable"},
		{errors.Join(domain.ErrSystemConnectionMissing, domain.ErrNotFound), "500"},
		{domain.ErrCredentialDecryptionFailed, "500"},
		{errors.New("googleAds:search: 502"), "503"},
	}
	for _, tc := range cases {
		_, err := keywordActionService(t, model.ProviderGoogleAds, &resultsByChannelDispatcher{err: tc.err}).
			GetCampaignResultsByChannel(context.Background(), resultsByChannelPayload(30))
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
