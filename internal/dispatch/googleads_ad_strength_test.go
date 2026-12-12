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

// The Ad Strength read (#768) reuses ReadSettings's guards: provenance fails closed and a
// mismatched customer is refused, both before Google is searched.
func TestGoogleAds_ReadAdStrength_RefusesBeforeContact(t *testing.T) {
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
			_, err := d.ReadAdStrength(context.Background(), "proj", model.ProviderGoogleAds, camp)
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

// ReadAdStrength reads under the customer the campaign recorded and maps both the ad and the asset
// group rows. (The fixture answers every search with one body, so its row carries both shapes and
// each query decodes the half it selects.)
func TestGoogleAds_ReadAdStrength_ReadsUnderTheRecordedCustomer(t *testing.T) {
	d, _ := settingsDispatcher(t, `{"results":[{"campaign":{"id":"777"},"adGroup":{"id":"11","name":"K8s"},`+
		`"adGroupAd":{"status":"ENABLED","adStrength":"GOOD","ad":{"id":"101","type":"RESPONSIVE_SEARCH_AD"}},`+
		`"assetGroup":{"id":"21","name":"AG","status":"ENABLED","adStrength":"EXCELLENT"}}]}`)
	camp := &model.Campaign{ID: "camp-1", Platform: model.ProviderGoogleAds, PlatformCampaignID: "777", Result: []byte(`{"customerId":"1234567890"}`)}
	got, err := d.ReadAdStrength(context.Background(), "proj", model.ProviderGoogleAds, camp)
	if err != nil {
		t.Fatalf("ReadAdStrength: %v", err)
	}
	if got.CampaignID != "camp-1" || got.PlatformCampaignID != "777" || len(got.Ads) != 1 || *got.Ads[0].AdStrength != "GOOD" ||
		len(got.AssetGroups) != 1 || *got.AssetGroups[0].AdStrength != "EXCELLENT" {
		t.Errorf("read = %+v", got)
	}
}

// The local, deterministic provenance refusal must outrank a broken connection, as ReadSettings's
// does: otherwise the operator is told to retry a read that can never succeed.
func TestGoogleAds_ReadAdStrength_AbsentProvenanceOutranksAnUnusableConnection(t *testing.T) {
	connErr := errors.New("google ads connection is not usable")
	d := NewGoogleAdsDispatcher(fakeConnReader{err: connErr}, identityEncryptor{})
	camp := &model.Campaign{ID: "camp-1", Platform: model.ProviderGoogleAds, PlatformCampaignID: "777"}
	_, err := d.ReadAdStrength(context.Background(), "proj", model.ProviderGoogleAds, camp)
	if !errors.Is(err, domain.ErrCampaignProvenanceUnknown) || errors.Is(err, connErr) {
		t.Fatalf("err = %v, want ErrCampaignProvenanceUnknown and not the connection failure", err)
	}
}

func TestGoogleAds_ReadAdStrength_AbsentCampaignIsPlatformCampaignAbsent(t *testing.T) {
	d, _ := settingsDispatcher(t, `{"results":[]}`)
	camp := &model.Campaign{ID: "camp-1", Platform: model.ProviderGoogleAds, PlatformCampaignID: "777", Result: []byte(`{"customerId":"1234567890"}`)}
	if _, err := d.ReadAdStrength(context.Background(), "proj", model.ProviderGoogleAds, camp); !errors.Is(err, domain.ErrPlatformCampaignAbsent) {
		t.Fatalf("err = %v, want ErrPlatformCampaignAbsent", err)
	}
}
