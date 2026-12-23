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

// creativePerfDispatcher stands in for the LinkedIn adapter's CreativePerformanceReader.
type creativePerfDispatcher struct {
	err     error
	read    *model.CampaignCreativePerformance
	reached bool
	days    int
	window  model.ReadWindow
}

func (d *creativePerfDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *creativePerfDispatcher) ReadCreativePerformance(_ context.Context, _ string, _ model.Provider, _ *model.Campaign, window model.ReadWindow) (*model.CampaignCreativePerformance, error) {
	d.reached = true
	d.days = window.Days
	d.window = window
	if d.err != nil {
		return nil, d.err
	}
	return d.read, nil
}

// creativePerfPayload builds a payload; days 0 leaves Days unset, as a caller naming none does.
func creativePerfPayload(days int) *briefs.GetCampaignCreativePerformancePayload {
	p := &briefs.GetCampaignCreativePerformancePayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1"}
	if days != 0 {
		p.Days = &days
	}
	return p
}

// #917: the wire body names the window, the currency and every creative; ctr is in percent, an
// unmeasured spend and an unreported metric are ABSENT, never 0, and an empty list is `[]`.
func TestGetCampaignCreativePerformance_RendersTheWireBody(t *testing.T) {
	three, nine := int64(3), int64(9)
	d := &creativePerfDispatcher{read: &model.CampaignCreativePerformance{
		CampaignID: "c1", PlatformCampaignID: "777", Platform: model.ProviderLinkedInAds, Days: 30,
		WindowStart: time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC), WindowEnd: time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC),
		Currency: "EUR", ReadAt: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC),
		Creatives: []model.CreativePerformance{
			{CreativeID: "10", Impressions: 1000, Clicks: 25, Spend: 40.5, SpendMeasured: true, Leads: &three, LeadFormOpens: &nine},
			{CreativeID: "20", Impressions: 0, Clicks: 0},
		},
	}}
	res, err := keywordActionService(t, model.ProviderLinkedInAds, d).GetCampaignCreativePerformance(context.Background(), creativePerfPayload(30))
	if err != nil {
		t.Fatalf("GetCampaignCreativePerformance: %v", err)
	}
	body, _ := json.Marshal(briefsserver.NewGetCampaignCreativePerformanceResponseBody(res))
	want := `{"campaign_id":"c1","platform_campaign_id":"777","platform":"linkedin-ads","days":30,` +
		`"window_start":"2026-11-20","window_end":"2026-12-19","currency":"EUR","read_at":"2026-12-19T10:00:00Z",` +
		`"creatives":[{"creative_id":"10","impressions":1000,"clicks":25,"ctr":2.5,"spend":40.5,"leads":3,"lead_form_opens":9},` +
		`{"creative_id":"20","impressions":0,"clicks":0,"ctr":0}]}`
	if string(body) != want {
		t.Errorf("wire body = %s\nwant        %s", body, want)
	}

	d.read.Creatives, d.read.Currency = nil, ""
	res, err = keywordActionService(t, model.ProviderLinkedInAds, d).GetCampaignCreativePerformance(context.Background(), creativePerfPayload(30))
	if err != nil {
		t.Fatalf("GetCampaignCreativePerformance (empty): %v", err)
	}
	body, _ = json.Marshal(briefsserver.NewGetCampaignCreativePerformanceResponseBody(res))
	if got := string(body); !contains(got, `"creatives":[]`) || contains(got, `"currency"`) {
		t.Errorf("empty body = %s, want creatives [] and no currency key", got)
	}
}

// days passes through; 0 (a caller without the generated decoder) is the design's default 30; one
// outside the monitor's 7..90 is 400 before the dispatcher.
func TestGetCampaignCreativePerformance_Days(t *testing.T) {
	read := &model.CampaignCreativePerformance{Platform: model.ProviderLinkedInAds}
	for in, want := range map[int]int{7: 7, 90: 90, 0: 30} {
		d := &creativePerfDispatcher{read: read}
		if _, err := keywordActionService(t, model.ProviderLinkedInAds, d).GetCampaignCreativePerformance(context.Background(), creativePerfPayload(in)); err != nil {
			t.Fatalf("days %d: %v", in, err)
		}
		if d.days != want {
			t.Errorf("days %d reached the dispatcher as %d, want %d", in, d.days, want)
		}
	}
	explicitZero := 0
	d := &creativePerfDispatcher{read: read}
	_, err := keywordActionService(t, model.ProviderLinkedInAds, d).GetCampaignCreativePerformance(context.Background(),
		&briefs.GetCampaignCreativePerformancePayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", Days: &explicitZero})
	if _, ok := err.(*briefs.BadRequestError); !ok || d.reached {
		t.Errorf("explicit days 0: got %T (reached %v), want 400 without the dispatcher", err, d.reached)
	}
	for _, in := range []int{6, 91, -1} {
		d := &creativePerfDispatcher{read: read}
		_, err := keywordActionService(t, model.ProviderLinkedInAds, d).GetCampaignCreativePerformance(context.Background(), creativePerfPayload(in))
		if _, ok := err.(*briefs.BadRequestError); !ok || d.reached {
			t.Errorf("days %d: got %T (reached %v), want 400 without the dispatcher", in, err, d.reached)
		}
	}
}

func TestGetCampaignCreativePerformance_OtherPlatformsAre400WithoutContactingTheDispatcher(t *testing.T) {
	for _, p := range []model.Provider{model.ProviderGoogleAds, model.ProviderMicrosoftAds, model.ProviderMetaAds, model.ProviderRedditAds, model.ProviderTwitterAds} {
		d := &creativePerfDispatcher{}
		_, err := keywordActionService(t, p, d).GetCampaignCreativePerformance(context.Background(), creativePerfPayload(30))
		if _, ok := err.(*briefs.BadRequestError); !ok {
			t.Errorf("%s: want 400, got %T: %v", p, err, err)
		}
		if d.reached {
			t.Errorf("%s: the dispatcher was reached", p)
		}
	}
}

func TestGetCampaignCreativePerformance_UnprovisionedIs409WithoutContactingTheDispatcher(t *testing.T) {
	d := &creativePerfDispatcher{}
	_, err := keywordActionServiceUnprovisioned(t, model.ProviderLinkedInAds, d).GetCampaignCreativePerformance(context.Background(), creativePerfPayload(30))
	if _, ok := err.(*briefs.ConflictError); !ok {
		t.Fatalf("want 409, got %T: %v", err, err)
	}
	if d.reached {
		t.Error("the dispatcher was reached for an unprovisioned campaign")
	}
}

func TestGetCampaignCreativePerformance_ClassifiesFailures(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch), "409 re-dispatched"},
		{domain.ErrCampaignUpstreamIdentityMismatch, "409 recorded LinkedIn id"},
		{domain.ErrCampaignAccountMismatch, "409 reconnect"},
		{fmt.Errorf("%w: linkedin-ads", domain.ErrCreativePerformanceUnsupported), "400"},
		{errors.Join(domain.ErrSystemConnectionNotUsable, domain.ErrConnectionNotUsable), "500"},
		{fmt.Errorf("wrapped: %w", domain.ErrNotFound), "404"},
		{errors.Join(domain.ErrAccountNotSelected, domain.ErrConnectionNotUsable), "409 no ad account"},
		{domain.ErrConnectionNotUsable, "409 not usable"},
		{errors.Join(domain.ErrSystemConnectionMissing, domain.ErrNotFound), "500"},
		{domain.ErrCredentialDecryptionFailed, "500"},
		{errors.New("adAnalytics: 502"), "503"},
	}
	for _, tc := range cases {
		_, err := keywordActionService(t, model.ProviderLinkedInAds, &creativePerfDispatcher{err: tc.err}).
			GetCampaignCreativePerformance(context.Background(), creativePerfPayload(30))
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
