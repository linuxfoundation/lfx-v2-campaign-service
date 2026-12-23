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

// conversionPerfDispatcher stands in for the LinkedIn adapter's ConversionPerformanceReader.
type conversionPerfDispatcher struct {
	err     error
	read    *model.CampaignConversionPerformance
	reached bool
	days    int
	window  model.ReadWindow
}

func (d *conversionPerfDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *conversionPerfDispatcher) ReadConversionPerformance(_ context.Context, _ string, _ model.Provider, _ *model.Campaign, window model.ReadWindow) (*model.CampaignConversionPerformance, error) {
	d.reached = true
	d.days = window.Days
	d.window = window
	if d.err != nil {
		return nil, d.err
	}
	return d.read, nil
}

// conversionPerfPayload builds a payload; days 0 leaves Days unset, as a caller naming none does.
func conversionPerfPayload(days int) *briefs.GetCampaignConversionPerformancePayload {
	p := &briefs.GetCampaignConversionPerformancePayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1"}
	if days != 0 {
		p.Days = &days
	}
	return p
}

// #938: the wire body names the window, the currency and every rule; an unresolved name and an
// unreported count or value are ABSENT, never "" or 0, and an empty list is `[]`.
func TestGetCampaignConversionPerformance_RendersTheWireBody(t *testing.T) {
	twelve, ten, two, zero := int64(12), int64(10), int64(2), int64(0)
	value := 300.5
	d := &conversionPerfDispatcher{read: &model.CampaignConversionPerformance{
		CampaignID: "c1", PlatformCampaignID: "777", Platform: model.ProviderLinkedInAds, Days: 30,
		WindowStart: time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC), WindowEnd: time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC),
		Currency: "EUR", ReadAt: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC),
		Rules: []model.ConversionRulePerformance{
			{RuleID: "104012", RuleName: "KubeCon registration", Conversions: &twelve, PostClickConversions: &ten, PostViewConversions: &two, Value: &value},
			{RuleID: "104004", Conversions: &zero},
		},
	}}
	res, err := keywordActionService(t, model.ProviderLinkedInAds, d).GetCampaignConversionPerformance(context.Background(), conversionPerfPayload(30))
	if err != nil {
		t.Fatalf("GetCampaignConversionPerformance: %v", err)
	}
	body, _ := json.Marshal(briefsserver.NewGetCampaignConversionPerformanceResponseBody(res))
	want := `{"campaign_id":"c1","platform_campaign_id":"777","platform":"linkedin-ads","days":30,` +
		`"window_start":"2026-11-20","window_end":"2026-12-19","currency":"EUR","read_at":"2026-12-19T10:00:00Z",` +
		`"conversion_rules":[{"rule_id":"104012","rule_name":"KubeCon registration","conversions":12,"post_click_conversions":10,"post_view_conversions":2,"conversion_value":300.5},` +
		`{"rule_id":"104004","conversions":0}]}`
	if string(body) != want {
		t.Errorf("wire body = %s\nwant        %s", body, want)
	}

	d.read.Rules, d.read.Currency = nil, ""
	res, err = keywordActionService(t, model.ProviderLinkedInAds, d).GetCampaignConversionPerformance(context.Background(), conversionPerfPayload(30))
	if err != nil {
		t.Fatalf("GetCampaignConversionPerformance (empty): %v", err)
	}
	body, _ = json.Marshal(briefsserver.NewGetCampaignConversionPerformanceResponseBody(res))
	if got := string(body); !contains(got, `"conversion_rules":[]`) || contains(got, `"currency"`) {
		t.Errorf("empty body = %s, want conversion_rules [] and no currency key", got)
	}
}

// days passes through; unset is 30; outside 7..90 (or an explicit 0) is 400 before the dispatcher.
func TestGetCampaignConversionPerformance_Days(t *testing.T) {
	read := &model.CampaignConversionPerformance{Platform: model.ProviderLinkedInAds}
	for in, want := range map[int]int{7: 7, 90: 90, 0: 30} {
		d := &conversionPerfDispatcher{read: read}
		if _, err := keywordActionService(t, model.ProviderLinkedInAds, d).GetCampaignConversionPerformance(context.Background(), conversionPerfPayload(in)); err != nil {
			t.Fatalf("days %d: %v", in, err)
		}
		if d.days != want {
			t.Errorf("days %d reached the dispatcher as %d, want %d", in, d.days, want)
		}
	}
	explicitZero := 0
	d := &conversionPerfDispatcher{read: read}
	_, err := keywordActionService(t, model.ProviderLinkedInAds, d).GetCampaignConversionPerformance(context.Background(),
		&briefs.GetCampaignConversionPerformancePayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", Days: &explicitZero})
	if _, ok := err.(*briefs.BadRequestError); !ok || d.reached {
		t.Errorf("explicit days 0: got %T (reached %v), want 400 without the dispatcher", err, d.reached)
	}
	for _, in := range []int{6, 91, -1} {
		d := &conversionPerfDispatcher{read: read}
		_, err := keywordActionService(t, model.ProviderLinkedInAds, d).GetCampaignConversionPerformance(context.Background(), conversionPerfPayload(in))
		if _, ok := err.(*briefs.BadRequestError); !ok || d.reached {
			t.Errorf("days %d: got %T (reached %v), want 400 without the dispatcher", in, err, d.reached)
		}
	}
}

func TestGetCampaignConversionPerformance_OtherPlatformsAre400WithoutContactingTheDispatcher(t *testing.T) {
	for _, p := range []model.Provider{model.ProviderGoogleAds, model.ProviderMicrosoftAds, model.ProviderMetaAds, model.ProviderRedditAds, model.ProviderTwitterAds} {
		d := &conversionPerfDispatcher{}
		_, err := keywordActionService(t, p, d).GetCampaignConversionPerformance(context.Background(), conversionPerfPayload(30))
		if _, ok := err.(*briefs.BadRequestError); !ok {
			t.Errorf("%s: want 400, got %T: %v", p, err, err)
		}
		if d.reached {
			t.Errorf("%s: the dispatcher was reached", p)
		}
	}
}

func TestGetCampaignConversionPerformance_UnprovisionedIs409WithoutContactingTheDispatcher(t *testing.T) {
	d := &conversionPerfDispatcher{}
	_, err := keywordActionServiceUnprovisioned(t, model.ProviderLinkedInAds, d).GetCampaignConversionPerformance(context.Background(), conversionPerfPayload(30))
	if _, ok := err.(*briefs.ConflictError); !ok {
		t.Fatalf("want 409, got %T: %v", err, err)
	}
	if d.reached {
		t.Error("the dispatcher was reached for an unprovisioned campaign")
	}
}

func TestGetCampaignConversionPerformance_ClassifiesFailures(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch), "409 re-dispatched"},
		{domain.ErrCampaignUpstreamIdentityMismatch, "409 recorded LinkedIn id"},
		{domain.ErrCampaignAccountMismatch, "409 reconnect"},
		{fmt.Errorf("%w: linkedin-ads", domain.ErrConversionPerformanceUnsupported), "400"},
		{errors.Join(domain.ErrSystemConnectionNotUsable, domain.ErrConnectionNotUsable), "500"},
		{fmt.Errorf("wrapped: %w", domain.ErrNotFound), "404"},
		{errors.Join(domain.ErrAccountNotSelected, domain.ErrConnectionNotUsable), "409 no ad account"},
		{domain.ErrConnectionNotUsable, "409 not usable"},
		{errors.Join(domain.ErrSystemConnectionMissing, domain.ErrNotFound), "500"},
		{domain.ErrCredentialDecryptionFailed, "500"},
		{errors.New("adAnalytics: 502"), "503"},
	}
	for _, tc := range cases {
		_, err := keywordActionService(t, model.ProviderLinkedInAds, &conversionPerfDispatcher{err: tc.err}).
			GetCampaignConversionPerformance(context.Background(), conversionPerfPayload(30))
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
