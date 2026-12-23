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

// recommendationsDispatcher stands in for the Google Ads adapter's RecommendationsReader.
type recommendationsDispatcher struct {
	err     error
	read    *model.CampaignRecommendations
	reached bool
}

func (d *recommendationsDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *recommendationsDispatcher) ReadRecommendations(context.Context, string, model.Provider, *model.Campaign) (*model.CampaignRecommendations, error) {
	d.reached = true
	if d.err != nil {
		return nil, d.err
	}
	return d.read, nil
}

func recommendationsPayload() *briefs.GetCampaignRecommendationsPayload {
	return &briefs.GetCampaignRecommendationsPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1"}
}

// #1098: a figure Google did not give is ABSENT on the wire, never 0; an empty read is `[]`.
func TestGetCampaignRecommendations_RendersTheWireBody(t *testing.T) {
	score, clicks, cost := 0.82, 48.0, int64(52000000)
	d := &recommendationsDispatcher{read: &model.CampaignRecommendations{
		CampaignID: "c1", PlatformCampaignID: "777", Platform: model.ProviderGoogleAds, CampaignType: "SEARCH",
		OptimizationScore: &score, Currency: "USD", ReadAt: time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC),
		Recommendations: []model.Recommendation{
			{ResourceName: "customers/1/recommendations/r1", Type: "KEYWORD", Impact: &model.RecommendationImpact{
				Base: &model.RecommendationMetrics{Clicks: &clicks, CostMicros: &cost}}},
			{ResourceName: "customers/1/recommendations/r2", Type: "CAMPAIGN_BUDGET", Dismissed: true},
		},
	}}
	res, err := keywordActionService(t, model.ProviderGoogleAds, d).GetCampaignRecommendations(context.Background(), recommendationsPayload())
	if err != nil {
		t.Fatalf("GetCampaignRecommendations: %v", err)
	}
	body, _ := json.Marshal(briefsserver.NewGetCampaignRecommendationsResponseBody(res))
	want := `{"campaign_id":"c1","platform_campaign_id":"777","platform":"google-ads","campaign_type":"SEARCH",` +
		`"optimization_score":0.82,"currency":"USD","read_at":"2026-12-23T10:00:00Z","recommendations":[` +
		`{"resource_name":"customers/1/recommendations/r1","type":"KEYWORD","dismissed":false,"impact":{"base":{"clicks":48,"cost_micros":52000000}}},` +
		`{"resource_name":"customers/1/recommendations/r2","type":"CAMPAIGN_BUDGET","dismissed":true}],"truncated":false}`
	if string(body) != want {
		t.Errorf("wire body = %s\nwant        %s", body, want)
	}

	d.read.Recommendations, d.read.OptimizationScore, d.read.Currency = nil, nil, ""
	res, err = keywordActionService(t, model.ProviderGoogleAds, d).GetCampaignRecommendations(context.Background(), recommendationsPayload())
	if err != nil {
		t.Fatalf("GetCampaignRecommendations (empty): %v", err)
	}
	body, _ = json.Marshal(briefsserver.NewGetCampaignRecommendationsResponseBody(res))
	if got := string(body); !contains(got, `"recommendations":[]`) || contains(got, `"optimization_score"`) || contains(got, `"currency"`) {
		t.Errorf("empty body = %s, want recommendations [] and no score or currency", got)
	}
}

func TestGetCampaignRecommendations_OtherPlatformsAre400WithoutContactingTheDispatcher(t *testing.T) {
	for _, p := range []model.Provider{model.ProviderLinkedInAds, model.ProviderMicrosoftAds, model.ProviderMetaAds, model.ProviderRedditAds, model.ProviderTwitterAds} {
		d := &recommendationsDispatcher{}
		_, err := keywordActionService(t, p, d).GetCampaignRecommendations(context.Background(), recommendationsPayload())
		if _, ok := err.(*briefs.BadRequestError); !ok || d.reached {
			t.Errorf("%s: got %T (reached %v), want 400 without the dispatcher", p, err, d.reached)
		}
	}
}

func TestGetCampaignRecommendations_UnprovisionedIs409WithoutContactingTheDispatcher(t *testing.T) {
	d := &recommendationsDispatcher{}
	_, err := keywordActionServiceUnprovisioned(t, model.ProviderGoogleAds, d).GetCampaignRecommendations(context.Background(), recommendationsPayload())
	if _, ok := err.(*briefs.ConflictError); !ok || d.reached {
		t.Fatalf("got %T (reached %v), want 409 without the dispatcher", err, d.reached)
	}
}

func TestGetCampaignRecommendations_ClassifiesFailures(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch), "409 re-dispatched"},
		{domain.ErrCampaignAccountMismatch, "409 reconnect"},
		{fmt.Errorf("%w: google-ads campaign 777", domain.ErrPlatformCampaignAbsent), "404"},
		{domain.ErrRecommendationsUnsupported, "400"},
		{errors.Join(domain.ErrSystemConnectionNotUsable, domain.ErrConnectionNotUsable), "500"},
		{fmt.Errorf("wrapped: %w", domain.ErrNotFound), "404"},
		{errors.Join(domain.ErrAccountNotSelected, domain.ErrConnectionNotUsable), "409 no ad account"},
		{domain.ErrConnectionNotUsable, "409 not usable"},
		{errors.Join(domain.ErrSystemConnectionMissing, domain.ErrNotFound), "500"},
		{domain.ErrCredentialDecryptionFailed, "500"},
		{errors.New("googleAds:search: 502"), "503"},
	}
	for _, tc := range cases {
		_, err := keywordActionService(t, model.ProviderGoogleAds, &recommendationsDispatcher{err: tc.err}).
			GetCampaignRecommendations(context.Background(), recommendationsPayload())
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
