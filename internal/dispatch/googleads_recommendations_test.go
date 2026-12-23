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

// recommendationsBody is one row that serves both the campaign read and the recommendation
// search, because the fixture answers every search with one body.
const recommendationsBody = `{"results":[{"campaign":{"id":"777","advertisingChannelType":"DISPLAY","optimizationScore":0.6},` +
	`"customer":{"currencyCode":"USD"},"recommendation":{"resourceName":"customers/1234567890/recommendations/r1","type":"KEYWORD",` +
	`"campaign":"customers/1234567890/campaigns/777","impact":{"baseMetrics":{"clicks":4,"costMicros":"1000"}}}}]}`

// The recommendations read (#1098) reuses ReadPlacements' guards: provenance fails closed and a
// mismatched customer is refused, both before Google is searched.
func TestGoogleAds_ReadRecommendations_RefusesBeforeContact(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result []byte
		want   error
	}{
		{"no recorded customer", nil, domain.ErrCampaignProvenanceUnknown},
		{"another customer", []byte(`{"customerId":"9999999999"}`), domain.ErrCampaignAccountMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, requests := settingsDispatcher(t, `{"results":[]}`)
			camp := &model.Campaign{ID: "camp-1", Platform: model.ProviderGoogleAds, PlatformCampaignID: "777", Result: tc.result}
			_, err := d.ReadRecommendations(context.Background(), "proj", model.ProviderGoogleAds, camp)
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

func TestGoogleAds_ReadRecommendations_ReadsUnderTheRecordedCustomer(t *testing.T) {
	d, _ := settingsDispatcher(t, recommendationsBody)
	camp := &model.Campaign{ID: "camp-1", Platform: model.ProviderGoogleAds, PlatformCampaignID: "777", Result: []byte(`{"customerId":"1234567890"}`)}
	got, err := d.ReadRecommendations(context.Background(), "proj", model.ProviderGoogleAds, camp)
	if err != nil {
		t.Fatalf("ReadRecommendations: %v", err)
	}
	if got.CampaignID != "camp-1" || got.PlatformCampaignID != "777" || got.CampaignType != "DISPLAY" || got.Currency != "USD" ||
		got.OptimizationScore == nil || *got.OptimizationScore != 0.6 || got.OptimizationScoreWeight != nil || got.ReadAt.IsZero() || len(got.Recommendations) != 1 {
		t.Fatalf("read = %+v", got)
	}
	r := got.Recommendations[0]
	if r.Type != "KEYWORD" || r.Impact == nil || r.Impact.Potential != nil || r.Impact.Base == nil ||
		*r.Impact.Base.Clicks != 4 || *r.Impact.Base.CostMicros != 1000 || r.Impact.Base.Impressions != nil {
		t.Errorf("recommendation = %+v", r)
	}
}

func TestGoogleAds_ReadRecommendations_AbsentCampaignIsPlatformCampaignAbsent(t *testing.T) {
	d, _ := settingsDispatcher(t, `{"results":[]}`)
	camp := &model.Campaign{ID: "camp-1", Platform: model.ProviderGoogleAds, PlatformCampaignID: "777", Result: []byte(`{"customerId":"1234567890"}`)}
	if _, err := d.ReadRecommendations(context.Background(), "proj", model.ProviderGoogleAds, camp); !errors.Is(err, domain.ErrPlatformCampaignAbsent) {
		t.Fatalf("err = %v, want ErrPlatformCampaignAbsent", err)
	}
}
