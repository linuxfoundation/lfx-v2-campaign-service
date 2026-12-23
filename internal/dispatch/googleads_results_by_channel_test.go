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

// resultsByChannelBody is one row that serves both the campaign check and the by-channel query,
// because the fixture answers every search with one body.
func resultsByChannelBody(channel string) string {
	return `{"results":[{"campaign":{"id":"777","advertisingChannelType":"` + channel + `"},"customer":{"currencyCode":"USD"},` +
		`"segments":{"adNetworkType":"YOUTUBE"},"metrics":{"impressions":"40","clicks":"3","costMicros":"4500000","conversions":0.5}}]}`
}

// The results by channel read (#1026) reuses ReadSearchTerms' guards: provenance fails closed and
// a mismatched customer is refused, both before Google is searched.
func TestGoogleAds_ReadResultsByChannel_RefusesBeforeContact(t *testing.T) {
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
			_, err := d.ReadResultsByChannel(context.Background(), "proj", model.ProviderGoogleAds, camp, 30)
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

func TestGoogleAds_ReadResultsByChannel_ReadsUnderTheRecordedCustomer(t *testing.T) {
	d, _ := settingsDispatcher(t, resultsByChannelBody("PERFORMANCE_MAX"))
	camp := &model.Campaign{ID: "camp-1", Platform: model.ProviderGoogleAds, PlatformCampaignID: "777", Result: []byte(`{"customerId":"1234567890"}`)}
	got, err := d.ReadResultsByChannel(context.Background(), "proj", model.ProviderGoogleAds, camp, 14)
	if err != nil {
		t.Fatalf("ReadResultsByChannel: %v", err)
	}
	if got.CampaignID != "camp-1" || got.PlatformCampaignID != "777" || got.CampaignType != "PERFORMANCE_MAX" ||
		got.Days != 14 || got.Currency != "USD" || len(got.Channels) != 1 {
		t.Fatalf("read = %+v", got)
	}
	if c := got.Channels[0]; c.Network != "YOUTUBE" || c.Label != "YouTube" || c.CostMicros != 4500000 || c.Conversions != 0.5 {
		t.Errorf("channel = %+v", c)
	}
}

// A campaign Google holds as another type is refused as unsupported (400), not read as empty.
func TestGoogleAds_ReadResultsByChannel_OtherCampaignTypeIsUnsupported(t *testing.T) {
	d, _ := settingsDispatcher(t, resultsByChannelBody("SEARCH"))
	camp := &model.Campaign{ID: "camp-1", Platform: model.ProviderGoogleAds, PlatformCampaignID: "777", Result: []byte(`{"customerId":"1234567890"}`)}
	if _, err := d.ReadResultsByChannel(context.Background(), "proj", model.ProviderGoogleAds, camp, 30); !errors.Is(err, domain.ErrResultsByChannelUnsupported) {
		t.Fatalf("err = %v, want ErrResultsByChannelUnsupported", err)
	}
}

func TestGoogleAds_ReadResultsByChannel_AbsentCampaignIsPlatformCampaignAbsent(t *testing.T) {
	d, _ := settingsDispatcher(t, `{"results":[]}`)
	camp := &model.Campaign{ID: "camp-1", Platform: model.ProviderGoogleAds, PlatformCampaignID: "777", Result: []byte(`{"customerId":"1234567890"}`)}
	if _, err := d.ReadResultsByChannel(context.Background(), "proj", model.ProviderGoogleAds, camp, 30); !errors.Is(err, domain.ErrPlatformCampaignAbsent) {
		t.Fatalf("err = %v, want ErrPlatformCampaignAbsent", err)
	}
}
