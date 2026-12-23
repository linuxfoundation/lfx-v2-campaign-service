// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func valueRow(campaign, key, value string, impressions, clicks int) string {
	return fmt.Sprintf(`{"campaign_id":%q,%q:%q,"impressions":"%d","clicks":"%d","spend":"1","account_currency":"EUR"}`,
		campaign, key, value, impressions, clicks)
}

// Named dimensions replace the default pair, in the caller's order, each summed across campaigns.
func TestGetAudienceInsights_NamedDimensions(t *testing.T) {
	srv, rec := audienceServer(t, map[string][]string{
		"region":  {audiencePage("", valueRow("111", "region", "Baden-Württemberg", 10, 1), valueRow("222", "region", "Baden-Württemberg", 30, 1))},
		"country": {audiencePage("", valueRow("111", "country", "US", 5, 0), valueRow("111", "country", "DE", 9, 0))},
	})
	ai, err := newAudienceClient(srv).GetAudienceInsights(context.Background(), "act_777", WindowLast7Days, []string{"111", "222"}, AudienceDimensionRegion, AudienceDimensionCountry)
	if err != nil {
		t.Fatalf("GetAudienceInsights: %v", err)
	}
	var got []string
	for _, b := range ai.Buckets {
		got = append(got, fmt.Sprintf("%s=%s:%d/%d", b.Dimension, b.Value, b.Impressions, b.CostMicros))
	}
	if s := strings.Join(got, " "); s != "region=Baden-Württemberg:40/2000000 country=DE:9/1000000 country=US:5/1000000" {
		t.Errorf("buckets = %s", s)
	}
	if n := len(rec.all()); n != 2 {
		t.Errorf("requests = %d, want one per named dimension", n)
	}
}

func TestGetAudienceInsights_DimensionRefusals(t *testing.T) {
	srv, rec := audienceServer(t, nil)
	for _, dims := range [][]string{{"dma"}, {""}, {AudienceDimensionHour, AudienceDimensionHour}} {
		if _, err := newAudienceClient(srv).GetAudienceInsights(context.Background(), "act_777", WindowLast7Days, []string{"111"}, dims...); !errors.Is(err, ErrAudienceDimensionInvalid) {
			t.Errorf("%v: err = %v, want ErrAudienceDimensionInvalid", dims, err)
		}
	}
	if n := len(rec.all()); n != 0 {
		t.Errorf("requests = %d, want none", n)
	}
}

// A region is any printable place name and an hour exactly one clock hour; anything else fails the
// read without echoing the value.
func TestGetAudienceInsights_SingleValueTrust(t *testing.T) {
	const hourKey = "hourly_stats_aggregated_by_advertiser_time_zone"
	for _, tc := range []struct {
		dim, key, value string
		ok              bool
	}{
		{AudienceDimensionRegion, "region", "Côte d'Ivoire (North)", true},
		{AudienceDimensionRegion, "region", "東京都", true},
		{AudienceDimensionRegion, "region", "<b>x</b>", false},
		{AudienceDimensionRegion, "region", " padded", false},
		{AudienceDimensionRegion, "region", `a\u0007b`, false},
		{AudienceDimensionRegion, "region", strings.Repeat("a", maxAudienceNameBytes+1), false},
		{AudienceDimensionHour, hourKey, "23:00:00 - 23:59:59", true},
		{AudienceDimensionHour, hourKey, "24:00:00 - 24:59:59", false},
		{AudienceDimensionHour, hourKey, "9 AM", false},
		{AudienceDimensionHour, hourKey, "09:00:00 - 10:59:59", false},
		{AudienceDimensionDevice, "device_platform", "mobile web", false},
		{AudienceDimensionCountry, "country", "unknown", true},
	} {
		row := valueRow("111", tc.key, "PLACEHOLDER", 10, 1)
		row = strings.Replace(row, "PLACEHOLDER", tc.value, 1)
		srv, _ := audienceServer(t, map[string][]string{tc.key: {audiencePage("", row)}})
		ai, err := newAudienceClient(srv).GetAudienceInsights(context.Background(), "act_777", WindowLast7Days, []string{"111"}, tc.dim)
		if (err == nil) != tc.ok {
			t.Errorf("%s %q: err = %v, want ok %v", tc.dim, tc.value, err, tc.ok)
		}
		if err != nil && (ai != nil || strings.Contains(err.Error(), tc.value)) {
			t.Errorf("%s %q: a refused read returned rows or echoed the value: %v", tc.dim, tc.value, err)
		}
	}
}
