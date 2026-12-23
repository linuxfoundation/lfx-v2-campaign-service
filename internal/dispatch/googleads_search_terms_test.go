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

// The search terms read (#935) reuses ReadAdStrength's guards: provenance fails closed and a
// mismatched customer is refused, both before Google is searched.
func TestGoogleAds_ReadSearchTerms_RefusesBeforeContact(t *testing.T) {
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
			_, err := d.ReadSearchTerms(context.Background(), "proj", model.ProviderGoogleAds, camp, 30)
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

// ReadSearchTerms reads under the recorded customer and derives the added / excluded flags. (The
// fixture answers every search with one body, so its row serves the campaign check too.)
func TestGoogleAds_ReadSearchTerms_ReadsUnderTheRecordedCustomer(t *testing.T) {
	d, _ := settingsDispatcher(t, `{"results":[{"campaign":{"id":"777","advertisingChannelType":"SEARCH"},"adGroup":{"id":"11"},"customer":{"currencyCode":"USD"},`+
		`"searchTermView":{"searchTerm":"kubecon tickets","status":"ADDED_EXCLUDED"},`+
		`"metrics":{"impressions":"40","clicks":"3","costMicros":"4500000","conversions":0.5}}]}`)
	camp := &model.Campaign{ID: "camp-1", Platform: model.ProviderGoogleAds, PlatformCampaignID: "777", Result: []byte(`{"customerId":"1234567890"}`)}
	got, err := d.ReadSearchTerms(context.Background(), "proj", model.ProviderGoogleAds, camp, 14)
	if err != nil {
		t.Fatalf("ReadSearchTerms: %v", err)
	}
	if got.CampaignID != "camp-1" || got.PlatformCampaignID != "777" || got.Days != 14 || got.Currency != "USD" || len(got.Terms) != 1 {
		t.Fatalf("read = %+v", got)
	}
	if days := got.WindowEnd.Sub(got.WindowStart).Hours()/24 + 1; days != 14 {
		t.Errorf("window covers %v days, want 14", days)
	}
	if tm := got.Terms[0]; tm.SearchTerm != "kubecon tickets" || tm.Status != "ADDED_EXCLUDED" || !tm.Added || !tm.Excluded || tm.CostMicros != 4500000 {
		t.Errorf("term = %+v", tm)
	}
	if got.Source != "search_term_view" || got.MissingFields == nil || len(got.MissingFields) != 0 {
		t.Errorf("source = %q missing = %#v", got.Source, got.MissingFields)
	}
}

// #1022: a Performance Max campaign is read from campaign_search_term_view; its terms carry no
// ad group or status, and the read names those fields as missing.
func TestGoogleAds_ReadSearchTerms_PMaxNamesMissingFields(t *testing.T) {
	d, requests := settingsDispatcher(t, `{"results":[{"campaign":{"id":"777","advertisingChannelType":"PERFORMANCE_MAX"},"customer":{"currencyCode":"USD"},`+
		`"campaignSearchTermView":{"searchTerm":"kubecon tickets"},`+
		`"metrics":{"impressions":"40","clicks":"3","costMicros":"4500000","conversions":0.5}}]}`)
	camp := &model.Campaign{ID: "camp-1", Platform: model.ProviderGoogleAds, PlatformCampaignID: "777", Result: []byte(`{"customerId":"1234567890"}`)}
	got, err := d.ReadSearchTerms(context.Background(), "proj", model.ProviderGoogleAds, camp, 30)
	if err != nil {
		t.Fatalf("ReadSearchTerms: %v", err)
	}
	if got.Source != "campaign_search_term_view" || strings.Join(got.MissingFields, ",") != "ad_group_id,status,added,excluded" || len(got.Terms) != 1 {
		t.Fatalf("read = %+v", got)
	}
	if tm := got.Terms[0]; tm.SearchTerm != "kubecon tickets" || tm.AdGroupID != "" || tm.Status != "" || tm.Added || tm.Excluded || tm.CostMicros != 4500000 {
		t.Errorf("term = %+v", tm)
	}
	for _, r := range requests() {
		if strings.Contains(r, ":mutate") {
			t.Errorf("a read issued a mutate: %s", r)
		}
	}
}

func TestGoogleAds_ReadSearchTerms_AbsentCampaignIsPlatformCampaignAbsent(t *testing.T) {
	d, _ := settingsDispatcher(t, `{"results":[]}`)
	camp := &model.Campaign{ID: "camp-1", Platform: model.ProviderGoogleAds, PlatformCampaignID: "777", Result: []byte(`{"customerId":"1234567890"}`)}
	if _, err := d.ReadSearchTerms(context.Background(), "proj", model.ProviderGoogleAds, camp, 30); !errors.Is(err, domain.ErrPlatformCampaignAbsent) {
		t.Fatalf("err = %v, want ErrPlatformCampaignAbsent", err)
	}
}
