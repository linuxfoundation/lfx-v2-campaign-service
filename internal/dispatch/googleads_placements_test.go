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

// placementsBody is one row that serves both the campaign check and the placement query, because
// the fixture answers every search with one body.
func placementsBody(channel string) string {
	return `{"results":[{"campaign":{"id":"777","advertisingChannelType":"` + channel + `"},"adGroup":{"id":"11"},"customer":{"currencyCode":"USD"},` +
		`"detailPlacementView":{"placement":"a.example","placementType":"WEBSITE"},` +
		`"performanceMaxPlacementView":{"placement":"b.example","placementType":"WEBSITE"},` +
		`"metrics":{"impressions":"40","clicks":"3","costMicros":"4500000","conversions":0.5}}]}`
}

// The placements read (#1028) reuses ReadResultsByChannel's guards: provenance fails closed and a
// mismatched customer is refused, both before Google is searched.
func TestGoogleAds_ReadPlacements_RefusesBeforeContact(t *testing.T) {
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
			_, err := d.ReadPlacements(context.Background(), "proj", model.ProviderGoogleAds, camp, 30)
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

func TestGoogleAds_ReadPlacements_ReadsUnderTheRecordedCustomer(t *testing.T) {
	d, _ := settingsDispatcher(t, placementsBody("DISPLAY"))
	camp := &model.Campaign{ID: "camp-1", Platform: model.ProviderGoogleAds, PlatformCampaignID: "777", Result: []byte(`{"customerId":"1234567890"}`)}
	got, err := d.ReadPlacements(context.Background(), "proj", model.ProviderGoogleAds, camp, 14)
	if err != nil {
		t.Fatalf("ReadPlacements: %v", err)
	}
	if got.CampaignID != "camp-1" || got.CampaignType != "DISPLAY" || got.Source != "detail_placement_view" || got.Days != 14 ||
		got.Currency != "USD" || len(got.Placements) != 1 || got.MissingFields == nil {
		t.Fatalf("read = %+v", got)
	}
	if p := got.Placements[0]; p.Placement != "a.example" || p.AdGroupID != "11" || p.CostMicros == nil || *p.CostMicros != 4500000 {
		t.Errorf("placement = %+v", p)
	}
}

func TestGoogleAds_ReadPlacements_PMaxCarriesImpressionsOnly(t *testing.T) {
	d, _ := settingsDispatcher(t, placementsBody("PERFORMANCE_MAX"))
	camp := &model.Campaign{ID: "camp-1", Platform: model.ProviderGoogleAds, PlatformCampaignID: "777", Result: []byte(`{"customerId":"1234567890"}`)}
	got, err := d.ReadPlacements(context.Background(), "proj", model.ProviderGoogleAds, camp, 30)
	if err != nil {
		t.Fatalf("ReadPlacements: %v", err)
	}
	if got.Source != "performance_max_placement_view" || strings.Join(got.MissingFields, ",") != "ad_group_id,clicks,cost_micros,conversions" || got.Currency != "" {
		t.Fatalf("read = %+v", got)
	}
	if p := got.Placements[0]; p.Placement != "b.example" || p.Impressions != 40 || p.Clicks != nil || p.CostMicros != nil || p.Conversions != nil || p.AdGroupID != "" {
		t.Errorf("placement = %+v", p)
	}
}

func TestGoogleAds_ReadPlacements_OtherCampaignTypeIsUnsupported(t *testing.T) {
	d, _ := settingsDispatcher(t, placementsBody("SEARCH"))
	camp := &model.Campaign{ID: "camp-1", Platform: model.ProviderGoogleAds, PlatformCampaignID: "777", Result: []byte(`{"customerId":"1234567890"}`)}
	if _, err := d.ReadPlacements(context.Background(), "proj", model.ProviderGoogleAds, camp, 30); !errors.Is(err, domain.ErrPlacementsUnsupported) {
		t.Fatalf("err = %v, want ErrPlacementsUnsupported", err)
	}
}

func TestGoogleAds_ReadPlacements_AbsentCampaignIsPlatformCampaignAbsent(t *testing.T) {
	d, _ := settingsDispatcher(t, `{"results":[]}`)
	camp := &model.Campaign{ID: "camp-1", Platform: model.ProviderGoogleAds, PlatformCampaignID: "777", Result: []byte(`{"customerId":"1234567890"}`)}
	if _, err := d.ReadPlacements(context.Background(), "proj", model.ProviderGoogleAds, camp, 30); !errors.Is(err, domain.ErrPlatformCampaignAbsent) {
		t.Fatalf("err = %v, want ErrPlatformCampaignAbsent", err)
	}
}
