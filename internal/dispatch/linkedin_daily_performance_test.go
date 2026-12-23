// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// #984: a custom window is read as given, days carried onto the model oldest first, with the
// currency; a trailing window covers its days ending today.
func TestLinkedIn_ReadDailyPerformance_ReadsTheCampaignsDays(t *testing.T) {
	body := `{"elements":[` +
		`{"pivotValues":["urn:li:sponsoredCampaign:777"],"dateRange":{"start":{"year":2026,"month":9,"day":3},"end":{"year":2026,"month":9,"day":3}},"impressions":400,"clicks":8,"costInLocalCurrency":"9.50"},` +
		`{"pivotValues":["urn:li:sponsoredCampaign:777"],"dateRange":{"start":{"year":2026,"month":9,"day":1},"end":{"year":2026,"month":9,"day":1}},"impressions":100,"clicks":1,"costInLocalCurrency":"2.00"}]}`
	d, api := liLeverDispatcher(t, map[string]settingsRoute{
		"/adAnalytics": {status: 200, body: body},
		liAccountPath:  {status: 200, body: `{"id":123456789,"currency":"EUR"}`},
	})
	window := model.DateRange(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC))
	perf, err := d.ReadDailyPerformance(context.Background(), "proj", model.ProviderLinkedInAds, liRow(), window)
	if err != nil {
		t.Fatalf("ReadDailyPerformance: %v", err)
	}
	if reqs := api.requests(); len(reqs) != 2 || reqs[0].Path != "/adAnalytics" || reqs[1].Path != liAccountPath {
		t.Fatalf("requests = %+v, want the analytics GET then the account GET", reqs)
	}
	if perf.Days != 14 || !perf.WindowStart.Equal(window.Start) || !perf.WindowEnd.Equal(window.End) || perf.Currency != "EUR" || perf.CampaignID != "camp-1" {
		t.Errorf("envelope = %+v", perf)
	}
	if len(perf.Daily) != 2 || perf.Daily[0].Date.Day() != 1 || perf.Daily[1].Date.Day() != 3 || !perf.Daily[1].SpendMeasured || perf.Daily[1].Spend != 9.5 {
		t.Errorf("daily = %+v, want 1 Sep then 3 Sep", perf.Daily)
	}

	d2, _ := liLeverDispatcher(t, map[string]settingsRoute{"/adAnalytics": {status: 200, body: `{"elements":[]}`}})
	now := time.Now().UTC()
	trailing, err := d2.ReadDailyPerformance(context.Background(), "proj", model.ProviderLinkedInAds, liRow(), model.TrailingDays(30))
	if err != nil {
		t.Fatalf("trailing: %v", err)
	}
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	// Compared with the day on either side of the call, so a run across UTC midnight cannot flake.
	after := time.Now().UTC()
	endsToday := trailing.WindowEnd.Equal(today) || trailing.WindowEnd.Equal(time.Date(after.Year(), after.Month(), after.Day(), 0, 0, 0, 0, time.UTC))
	if trailing.Days != 30 || !endsToday || trailing.WindowEnd.Sub(trailing.WindowStart).Hours() != 29*24 || trailing.Daily == nil || len(trailing.Daily) != 0 {
		t.Errorf("trailing = %+v, want 30 days inclusive ending today (%s) and an empty non-nil list", trailing, today.Format(time.DateOnly))
	}
}

// Provenance is checked before LinkedIn is contacted.
func TestLinkedIn_ReadDailyPerformance_ProvenanceRefusedBeforeAnyRequest(t *testing.T) {
	unrecorded := liRow()
	unrecorded.Result = []byte(`{"campaignId":"777"}`)
	d, api := liLeverDispatcher(t, map[string]settingsRoute{"/adAnalytics": {status: 200, body: `{"elements":[]}`}})
	_, err := d.ReadDailyPerformance(context.Background(), "proj", model.ProviderLinkedInAds, unrecorded, model.TrailingDays(30))
	if !errors.Is(err, domain.ErrCampaignProvenanceUnknown) {
		t.Errorf("err = %v, want ErrCampaignProvenanceUnknown", err)
	}
	for _, r := range api.requests() {
		if r.Path == "/adAnalytics" {
			t.Fatalf("LinkedIn analytics was read: %+v", api.requests())
		}
	}
}
