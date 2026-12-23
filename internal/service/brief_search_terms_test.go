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

// searchTermsDispatcher stands in for the Google Ads adapter's SearchTermsReader.
type searchTermsDispatcher struct {
	err     error
	read    *model.CampaignSearchTerms
	reached bool
	days    int
}

func (d *searchTermsDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *searchTermsDispatcher) ReadSearchTerms(_ context.Context, _ string, _ model.Provider, _ *model.Campaign, days int) (*model.CampaignSearchTerms, error) {
	d.reached = true
	d.days = days
	if d.err != nil {
		return nil, d.err
	}
	return d.read, nil
}

// searchTermsPayload builds a payload; days 0 leaves Days unset, as a caller naming none does.
func searchTermsPayload(days int) *briefs.GetCampaignSearchTermsPayload {
	p := &briefs.GetCampaignSearchTermsPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1"}
	if days != 0 {
		p.Days = &days
	}
	return p
}

// #935: the wire body names the window, the currency, truncation and every term with its status
// flags; an empty list is `[]` and an unnamed currency is absent.
func TestGetCampaignSearchTerms_RendersTheWireBody(t *testing.T) {
	d := &searchTermsDispatcher{read: &model.CampaignSearchTerms{
		CampaignID: "c1", PlatformCampaignID: "777", Platform: model.ProviderGoogleAds, Days: 30,
		WindowStart: time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC), WindowEnd: time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC),
		Currency: "USD", ReadAt: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC), Truncated: true,
		Source: "search_term_view", MissingFields: []string{},
		Terms: []model.SearchTerm{
			{SearchTerm: "kubecon tickets", AdGroupID: "11", Status: "EXCLUDED", Excluded: true, Impressions: 40, Clicks: 3, CostMicros: 4500000, Conversions: 0.5},
		},
	}}
	res, err := keywordActionService(t, model.ProviderGoogleAds, d).GetCampaignSearchTerms(context.Background(), searchTermsPayload(30))
	if err != nil {
		t.Fatalf("GetCampaignSearchTerms: %v", err)
	}
	body, _ := json.Marshal(briefsserver.NewGetCampaignSearchTermsResponseBody(res))
	want := `{"campaign_id":"c1","platform_campaign_id":"777","platform":"google-ads","days":30,` +
		`"window_start":"2026-11-20","window_end":"2026-12-19","currency":"USD","read_at":"2026-12-19T10:00:00Z",` +
		`"source":"search_term_view","missing_fields":[],"terms":[{"search_term":"kubecon tickets","ad_group_id":"11","status":"EXCLUDED","added":false,"excluded":true,` +
		`"impressions":40,"clicks":3,"cost_micros":4500000,"conversions":0.5}],"truncated":true}`
	if string(body) != want {
		t.Errorf("wire body = %s\nwant        %s", body, want)
	}

	d.read.Terms, d.read.Currency, d.read.Truncated = nil, "", false
	res, err = keywordActionService(t, model.ProviderGoogleAds, d).GetCampaignSearchTerms(context.Background(), searchTermsPayload(30))
	if err != nil {
		t.Fatalf("GetCampaignSearchTerms (empty): %v", err)
	}
	body, _ = json.Marshal(briefsserver.NewGetCampaignSearchTermsResponseBody(res))
	if got := string(body); !contains(got, `"terms":[]`) || contains(got, `"currency"`) {
		t.Errorf("empty body = %s, want terms [] and no currency key", got)
	}
}

// #1022: a Performance Max read names its view and the fields it lacks, and its rows carry no
// ad_group_id, status, added or excluded key at all — never "", UNKNOWN or false.
func TestGetCampaignSearchTerms_PMaxRowsOmitWhatTheViewDoesNotReport(t *testing.T) {
	d := &searchTermsDispatcher{read: &model.CampaignSearchTerms{
		CampaignID: "c1", PlatformCampaignID: "777", Platform: model.ProviderGoogleAds, Days: 30,
		WindowStart: time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC), WindowEnd: time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC),
		Currency: "USD", ReadAt: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC),
		Source: "campaign_search_term_view", MissingFields: []string{"ad_group_id", "status", "added", "excluded"},
		Terms: []model.SearchTerm{{SearchTerm: "kubecon tickets", Impressions: 40, Clicks: 3, CostMicros: 4500000, Conversions: 0.5}},
	}}
	res, err := keywordActionService(t, model.ProviderGoogleAds, d).GetCampaignSearchTerms(context.Background(), searchTermsPayload(30))
	if err != nil {
		t.Fatalf("GetCampaignSearchTerms: %v", err)
	}
	body, _ := json.Marshal(briefsserver.NewGetCampaignSearchTermsResponseBody(res))
	want := `{"campaign_id":"c1","platform_campaign_id":"777","platform":"google-ads","days":30,` +
		`"window_start":"2026-11-20","window_end":"2026-12-19","currency":"USD","read_at":"2026-12-19T10:00:00Z",` +
		`"source":"campaign_search_term_view","missing_fields":["ad_group_id","status","added","excluded"],` +
		`"terms":[{"search_term":"kubecon tickets","impressions":40,"clicks":3,"cost_micros":4500000,"conversions":0.5}],"truncated":false}`
	if string(body) != want {
		t.Errorf("wire body = %s\nwant        %s", body, want)
	}
}

// days passes through; unset is the default 30; one outside 7..90 is 400 before the dispatcher.
func TestGetCampaignSearchTerms_Days(t *testing.T) {
	read := &model.CampaignSearchTerms{Platform: model.ProviderGoogleAds}
	for in, want := range map[int]int{7: 7, 90: 90, 0: 30} {
		d := &searchTermsDispatcher{read: read}
		if _, err := keywordActionService(t, model.ProviderGoogleAds, d).GetCampaignSearchTerms(context.Background(), searchTermsPayload(in)); err != nil {
			t.Fatalf("days %d: %v", in, err)
		}
		if d.days != want {
			t.Errorf("days %d reached the dispatcher as %d, want %d", in, d.days, want)
		}
	}
	for _, in := range []int{6, 91, -1} {
		d := &searchTermsDispatcher{read: read}
		_, err := keywordActionService(t, model.ProviderGoogleAds, d).GetCampaignSearchTerms(context.Background(), searchTermsPayload(in))
		if _, ok := err.(*briefs.BadRequestError); !ok || d.reached {
			t.Errorf("days %d: got %T (reached %v), want 400 without the dispatcher", in, err, d.reached)
		}
	}
}

func TestGetCampaignSearchTerms_OtherPlatformsAre400WithoutContactingTheDispatcher(t *testing.T) {
	for _, p := range []model.Provider{model.ProviderLinkedInAds, model.ProviderMicrosoftAds, model.ProviderMetaAds, model.ProviderRedditAds, model.ProviderTwitterAds} {
		d := &searchTermsDispatcher{}
		_, err := keywordActionService(t, p, d).GetCampaignSearchTerms(context.Background(), searchTermsPayload(30))
		if _, ok := err.(*briefs.BadRequestError); !ok || d.reached {
			t.Errorf("%s: got %T (reached %v), want 400 without the dispatcher", p, err, d.reached)
		}
	}
}

func TestGetCampaignSearchTerms_UnprovisionedIs409WithoutContactingTheDispatcher(t *testing.T) {
	d := &searchTermsDispatcher{}
	_, err := keywordActionServiceUnprovisioned(t, model.ProviderGoogleAds, d).GetCampaignSearchTerms(context.Background(), searchTermsPayload(30))
	if _, ok := err.(*briefs.ConflictError); !ok || d.reached {
		t.Fatalf("got %T (reached %v), want 409 without the dispatcher", err, d.reached)
	}
}

func TestGetCampaignSearchTerms_ClassifiesFailures(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch), "409 re-dispatched"},
		{domain.ErrCampaignAccountMismatch, "409 reconnect"},
		{fmt.Errorf("%w: google-ads campaign 777", domain.ErrPlatformCampaignAbsent), "404"},
		{fmt.Errorf("%w: google-ads", domain.ErrSearchTermsUnsupported), "400"},
		{errors.Join(domain.ErrSystemConnectionNotUsable, domain.ErrConnectionNotUsable), "500"},
		{fmt.Errorf("wrapped: %w", domain.ErrNotFound), "404"},
		{errors.Join(domain.ErrAccountNotSelected, domain.ErrConnectionNotUsable), "409 no ad account"},
		{domain.ErrConnectionNotUsable, "409 not usable"},
		{errors.Join(domain.ErrSystemConnectionMissing, domain.ErrNotFound), "500"},
		{domain.ErrCredentialDecryptionFailed, "500"},
		{errors.New("googleAds:search: 502"), "503"},
	}
	for _, tc := range cases {
		_, err := keywordActionService(t, model.ProviderGoogleAds, &searchTermsDispatcher{err: tc.err}).
			GetCampaignSearchTerms(context.Background(), searchTermsPayload(30))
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
