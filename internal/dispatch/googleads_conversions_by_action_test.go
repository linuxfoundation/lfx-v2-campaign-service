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

// The conversions by action read (#952) reuses ReadSearchTerms' guards: provenance fails closed and
// a mismatched customer is refused, both before Google is searched.
func TestGoogleAds_ReadConversionsByAction_RefusesBeforeContact(t *testing.T) {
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
			_, err := d.ReadConversionsByAction(context.Background(), "proj", model.ProviderGoogleAds, camp, 30)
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

// ReadConversionsByAction reads under the recorded customer. (The fixture answers every search
// with one body, so its row serves the campaign check and the view-through read too.)
func TestGoogleAds_ReadConversionsByAction_ReadsUnderTheRecordedCustomer(t *testing.T) {
	d, _ := settingsDispatcher(t, `{"results":[{"campaign":{"id":"777"},"customer":{"currencyCode":"USD"},`+
		`"segments":{"conversionAction":"customers/1234567890/conversionActions/42","conversionActionName":"Registration"},`+
		`"metrics":{"conversions":2.5,"allConversions":3,"conversionsValue":250,"viewThroughConversions":"4"}}]}`)
	camp := &model.Campaign{ID: "camp-1", Platform: model.ProviderGoogleAds, PlatformCampaignID: "777", Result: []byte(`{"customerId":"1234567890"}`)}
	got, err := d.ReadConversionsByAction(context.Background(), "proj", model.ProviderGoogleAds, camp, 14)
	if err != nil {
		t.Fatalf("ReadConversionsByAction: %v", err)
	}
	if got.CampaignID != "camp-1" || got.PlatformCampaignID != "777" || got.Days != 14 || got.Currency != "USD" ||
		got.ViewThroughConversions != 4 || len(got.Actions) != 1 {
		t.Fatalf("read = %+v", got)
	}
	if a := got.Actions[0]; a.ConversionActionID != "42" || a.Name != "Registration" || a.Conversions != 2.5 || a.AllConversions != 3 || a.ConversionsValue != 250 {
		t.Errorf("action = %+v", a)
	}
}

func TestGoogleAds_ReadConversionsByAction_AbsentCampaignIsPlatformCampaignAbsent(t *testing.T) {
	d, _ := settingsDispatcher(t, `{"results":[]}`)
	camp := &model.Campaign{ID: "camp-1", Platform: model.ProviderGoogleAds, PlatformCampaignID: "777", Result: []byte(`{"customerId":"1234567890"}`)}
	if _, err := d.ReadConversionsByAction(context.Background(), "proj", model.ProviderGoogleAds, camp, 30); !errors.Is(err, domain.ErrPlatformCampaignAbsent) {
		t.Fatalf("err = %v, want ErrPlatformCampaignAbsent", err)
	}
}
