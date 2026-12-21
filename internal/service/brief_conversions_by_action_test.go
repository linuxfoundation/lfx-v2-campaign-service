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

// conversionsByActionDispatcher stands in for the Google Ads adapter's ConversionsByActionReader.
type conversionsByActionDispatcher struct {
	err     error
	read    *model.CampaignConversionsByAction
	reached bool
	days    int
}

func (d *conversionsByActionDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *conversionsByActionDispatcher) ReadConversionsByAction(_ context.Context, _ string, _ model.Provider, _ *model.Campaign, days int) (*model.CampaignConversionsByAction, error) {
	d.reached = true
	d.days = days
	if d.err != nil {
		return nil, d.err
	}
	return d.read, nil
}

// conversionsByActionPayload builds a payload; days 0 leaves Days unset, as a caller naming none does.
func conversionsByActionPayload(days int) *briefs.GetCampaignConversionsByActionPayload {
	p := &briefs.GetCampaignConversionsByActionPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1"}
	if days != 0 {
		p.Days = &days
	}
	return p
}

// #952: the wire body names the window, the currency, view-through conversions, truncation and
// every action; an empty list is `[]`, and an unnamed currency or action name is absent.
func TestGetCampaignConversionsByAction_RendersTheWireBody(t *testing.T) {
	d := &conversionsByActionDispatcher{read: &model.CampaignConversionsByAction{
		CampaignID: "c1", PlatformCampaignID: "777", Platform: model.ProviderGoogleAds, Days: 30,
		WindowStart: time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC), WindowEnd: time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC),
		Currency: "USD", ReadAt: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC), ViewThroughConversions: 4, Truncated: true,
		Actions: []model.ConversionActionResult{
			{ConversionActionID: "42", Name: "Registration", Conversions: 2.5, AllConversions: 3, ConversionsValue: 250},
			{ConversionActionID: "43", Conversions: 1, AllConversions: 1},
		},
	}}
	res, err := keywordActionService(t, model.ProviderGoogleAds, d).GetCampaignConversionsByAction(context.Background(), conversionsByActionPayload(30))
	if err != nil {
		t.Fatalf("GetCampaignConversionsByAction: %v", err)
	}
	body, _ := json.Marshal(briefsserver.NewGetCampaignConversionsByActionResponseBody(res))
	want := `{"campaign_id":"c1","platform_campaign_id":"777","platform":"google-ads","days":30,` +
		`"window_start":"2026-11-20","window_end":"2026-12-19","currency":"USD","read_at":"2026-12-19T10:00:00Z",` +
		`"view_through_conversions":4,"actions":[{"conversion_action_id":"42","conversion_action_name":"Registration",` +
		`"conversions":2.5,"all_conversions":3,"conversions_value":250},` +
		`{"conversion_action_id":"43","conversions":1,"all_conversions":1,"conversions_value":0}],"truncated":true}`
	if string(body) != want {
		t.Errorf("wire body = %s\nwant        %s", body, want)
	}

	d.read.Actions, d.read.Currency, d.read.Truncated = nil, "", false
	res, err = keywordActionService(t, model.ProviderGoogleAds, d).GetCampaignConversionsByAction(context.Background(), conversionsByActionPayload(30))
	if err != nil {
		t.Fatalf("GetCampaignConversionsByAction (empty): %v", err)
	}
	body, _ = json.Marshal(briefsserver.NewGetCampaignConversionsByActionResponseBody(res))
	if got := string(body); !contains(got, `"actions":[]`) || contains(got, `"currency"`) {
		t.Errorf("empty body = %s, want actions [] and no currency key", got)
	}
}

// days passes through; unset is the default 30; one outside 7..90 is 400 before the dispatcher.
func TestGetCampaignConversionsByAction_Days(t *testing.T) {
	read := &model.CampaignConversionsByAction{Platform: model.ProviderGoogleAds}
	for in, want := range map[int]int{7: 7, 90: 90, 0: 30} {
		d := &conversionsByActionDispatcher{read: read}
		if _, err := keywordActionService(t, model.ProviderGoogleAds, d).GetCampaignConversionsByAction(context.Background(), conversionsByActionPayload(in)); err != nil {
			t.Fatalf("days %d: %v", in, err)
		}
		if d.days != want {
			t.Errorf("days %d reached the dispatcher as %d, want %d", in, d.days, want)
		}
	}
	for _, in := range []int{6, 91, -1} {
		d := &conversionsByActionDispatcher{read: read}
		_, err := keywordActionService(t, model.ProviderGoogleAds, d).GetCampaignConversionsByAction(context.Background(), conversionsByActionPayload(in))
		if _, ok := err.(*briefs.BadRequestError); !ok || d.reached {
			t.Errorf("days %d: got %T (reached %v), want 400 without the dispatcher", in, err, d.reached)
		}
	}
}

func TestGetCampaignConversionsByAction_OtherPlatformsAre400WithoutContactingTheDispatcher(t *testing.T) {
	for _, p := range []model.Provider{model.ProviderLinkedInAds, model.ProviderMicrosoftAds, model.ProviderMetaAds, model.ProviderRedditAds, model.ProviderTwitterAds} {
		d := &conversionsByActionDispatcher{}
		_, err := keywordActionService(t, p, d).GetCampaignConversionsByAction(context.Background(), conversionsByActionPayload(30))
		if _, ok := err.(*briefs.BadRequestError); !ok || d.reached {
			t.Errorf("%s: got %T (reached %v), want 400 without the dispatcher", p, err, d.reached)
		}
	}
}

func TestGetCampaignConversionsByAction_UnprovisionedIs409WithoutContactingTheDispatcher(t *testing.T) {
	d := &conversionsByActionDispatcher{}
	_, err := keywordActionServiceUnprovisioned(t, model.ProviderGoogleAds, d).GetCampaignConversionsByAction(context.Background(), conversionsByActionPayload(30))
	if _, ok := err.(*briefs.ConflictError); !ok || d.reached {
		t.Fatalf("got %T (reached %v), want 409 without the dispatcher", err, d.reached)
	}
}

func TestGetCampaignConversionsByAction_ClassifiesFailures(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch), "409 re-dispatched"},
		{domain.ErrCampaignAccountMismatch, "409 reconnect"},
		{fmt.Errorf("%w: google-ads campaign 777", domain.ErrPlatformCampaignAbsent), "404"},
		{fmt.Errorf("%w: google-ads", domain.ErrConversionsByActionUnsupported), "400"},
		{errors.Join(domain.ErrSystemConnectionNotUsable, domain.ErrConnectionNotUsable), "500"},
		{fmt.Errorf("wrapped: %w", domain.ErrNotFound), "404"},
		{errors.Join(domain.ErrAccountNotSelected, domain.ErrConnectionNotUsable), "409 no ad account"},
		{domain.ErrConnectionNotUsable, "409 not usable"},
		{errors.Join(domain.ErrSystemConnectionMissing, domain.ErrNotFound), "500"},
		{domain.ErrCredentialDecryptionFailed, "500"},
		{errors.New("googleAds:search: 502"), "503"},
	}
	for _, tc := range cases {
		_, err := keywordActionService(t, model.ProviderGoogleAds, &conversionsByActionDispatcher{err: tc.err}).
			GetCampaignConversionsByAction(context.Background(), conversionsByActionPayload(30))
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
