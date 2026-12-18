// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

// The date dimension (#878): Reddit's DATE breakdown, whose rows carry the day in the Metric
// property `date` (["string","null"], format date, example "2021-01-01" in Reddit's published Ads
// API v3 document). Agreement with that schema, not with a live account. fixedRedditClock is
// 2026-07-01, so last_30_days is 2026-06-02 .. 2026-07-01 and last_7_days 2026-06-25 .. 2026-07-01.

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// DATE is requested as [CAMPAIGN_ID, DATE] with DATE echoed in fields; each day is summed across
// campaigns, and the buckets are a trend: oldest day first, whatever the impressions.
func TestGetAudienceInsights_DateDimension(t *testing.T) {
	s := &audienceStub{answer: func(id, breakdown string) (int, string) {
		if breakdown != "DATE" {
			return healthyAudience(id, breakdown)
		}
		return http.StatusOK, audienceReport(
			audienceRow(id, "date", `"2026-07-01"`, 900, 30, 3_000_000),
			audienceRow(id, "date", `"2026-06-02"`, 100, 10, 1_000_000))
	}}
	ai, err := newAudienceClient(t, s).GetAudienceInsights(context.Background(), model.MetricsWindowLast30Days, []string{"t3_a", "t3_b"}, AudienceDimensionDate)
	if err != nil {
		t.Fatalf("GetAudienceInsights: %v", err)
	}
	want := []AudienceBucket{
		{Dimension: "date", Value: "2026-06-02", Impressions: 200, Clicks: 20, CostMicros: 2_000_000, Ctr: 0.1},
		{Dimension: "date", Value: "2026-07-01", Impressions: 1800, Clicks: 60, CostMicros: 6_000_000, Ctr: 60.0 / 1800},
	}
	if len(ai.Buckets) != len(want) {
		t.Fatalf("buckets = %+v, want %+v", ai.Buckets, want)
	}
	for i := range want {
		if ai.Buckets[i] != want[i] {
			t.Errorf("bucket %d = %+v, want %+v", i, ai.Buckets[i], want[i])
		}
	}
	reqs := s.requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2 (one per campaign)", len(reqs))
	}
	for _, r := range reqs {
		if got := strings.Join(r.Data.Breakdowns, ","); got != "CAMPAIGN_ID,DATE" {
			t.Errorf("breakdowns = %s, want CAMPAIGN_ID,DATE", got)
		}
		if got := strings.Join(r.Data.Fields, ","); got != "CAMPAIGN_ID,IMPRESSIONS,CLICKS,SPEND,DATE" {
			t.Errorf("fields = %s", got)
		}
	}
}

// A day that is missing, null, not a YYYY-MM-DD calendar date or outside the requested window
// fails the whole read, with no partial buckets and without quoting the value.
func TestGetAudienceInsights_DateDimensionRefusesBadDays(t *testing.T) {
	for _, tc := range []struct {
		name   string
		window model.MetricsWindow
		row    func(id string) string
	}{
		{"missing", model.MetricsWindowLast30Days, func(id string) string { return audienceRow(id, "gender", `"female"`, 1, 1, 1) }},
		{"null", model.MetricsWindowLast30Days, func(id string) string { return audienceRow(id, "date", `null`, 1, 1, 1) }},
		{"not a string", model.MetricsWindowLast30Days, func(id string) string { return audienceRow(id, "date", `20260620`, 1, 1, 1) }},
		{"empty", model.MetricsWindowLast30Days, func(id string) string { return audienceRow(id, "date", `""`, 1, 1, 1) }},
		{"not a calendar day", model.MetricsWindowLast30Days, func(id string) string { return audienceRow(id, "date", `"2026-06-31"`, 1, 1, 1) }},
		{"slashes", model.MetricsWindowLast30Days, func(id string) string { return audienceRow(id, "date", `"2026/06/20"`, 1, 1, 1) }},
		{"no zero pad", model.MetricsWindowLast30Days, func(id string) string { return audienceRow(id, "date", `"2026-6-20"`, 1, 1, 1) }},
		{"timestamp", model.MetricsWindowLast30Days, func(id string) string { return audienceRow(id, "date", `"2026-06-20T00:00:00Z"`, 1, 1, 1) }},
		{"markup", model.MetricsWindowLast30Days, func(id string) string { return audienceRow(id, "date", `"<b>2026-06-20</b>"`, 1, 1, 1) }},
		{"before the window", model.MetricsWindowLast30Days, func(id string) string { return audienceRow(id, "date", `"2026-06-01"`, 1, 1, 1) }},
		{"after the window", model.MetricsWindowLast30Days, func(id string) string { return audienceRow(id, "date", `"2026-07-02"`, 1, 1, 1) }},
		{"before a 7-day window", model.MetricsWindowLast7Days, func(id string) string { return audienceRow(id, "date", `"2026-06-24"`, 1, 1, 1) }},
		{"last month, this month's day", model.MetricsWindowLastMonth, func(id string) string { return audienceRow(id, "date", `"2026-07-01"`, 1, 1, 1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &audienceStub{answer: func(id, _ string) (int, string) { return http.StatusOK, audienceReport(tc.row(id)) }}
			ai, err := newAudienceClient(t, s).GetAudienceInsights(context.Background(), tc.window, []string{"t3_a"}, AudienceDimensionDate)
			if err == nil || ai != nil {
				t.Fatalf("got (%+v, %v), want a refusal", ai, err)
			}
			if te := (*transportError)(nil); !errors.As(err, &te) {
				t.Errorf("error = %v, want the malformed-answer (transport, 503) class", err)
			}
			for _, leak := range []string{"<b>", "2026-06-31", "2026/06/20", "2026-07-02", "2026-06-01", "2026-06-24", "20260620"} {
				if strings.Contains(err.Error(), leak) {
					t.Errorf("error quotes the refused value %q: %v", leak, err)
				}
			}
		})
	}
}

// The window's own first and last days are inside it.
func TestGetAudienceInsights_DateDimensionWindowBoundsInclusive(t *testing.T) {
	s := &audienceStub{answer: func(id, _ string) (int, string) {
		return http.StatusOK, audienceReport(
			audienceRow(id, "date", `"2026-06-01"`, 5, 1, 1),
			audienceRow(id, "date", `"2026-06-30"`, 5, 1, 1))
	}}
	ai, err := newAudienceClient(t, s).GetAudienceInsights(context.Background(), model.MetricsWindowLastMonth, []string{"t3_a"}, AudienceDimensionDate)
	if err != nil {
		t.Fatalf("GetAudienceInsights: %v", err)
	}
	if len(ai.Buckets) != 2 || ai.Buckets[0].Value != "2026-06-01" || ai.Buckets[1].Value != "2026-06-30" {
		t.Errorf("buckets = %+v", ai.Buckets)
	}
}

// Date is never part of the default read.
func TestAudienceDefaultDimensions_NoDate(t *testing.T) {
	for _, d := range defaultAudienceDimensions {
		if d == AudienceDimensionDate {
			t.Fatal("date is in the default dimension set")
		}
	}
}

// Days Reddit reported no row for are absent, not zero-filled: a 30-day window with delivery on
// two non-adjacent days answers exactly those two buckets, and no bucket for the day between or
// any other day of the window. The Self Serve chart fills the window itself.
func TestGetAudienceInsights_DateDimensionKeepsGaps(t *testing.T) {
	s := &audienceStub{answer: func(id, _ string) (int, string) {
		return http.StatusOK, audienceReport(
			audienceRow(id, "date", `"2026-06-04"`, 50, 5, 500_000),
			audienceRow(id, "date", `"2026-06-02"`, 70, 7, 700_000))
	}}
	ai, err := newAudienceClient(t, s).GetAudienceInsights(context.Background(), model.MetricsWindowLast30Days, []string{"t3_a"}, AudienceDimensionDate)
	if err != nil {
		t.Fatalf("GetAudienceInsights: %v", err)
	}
	if len(ai.Buckets) != 2 || ai.Buckets[0].Value != "2026-06-02" || ai.Buckets[1].Value != "2026-06-04" {
		t.Fatalf("buckets = %+v, want only 2026-06-02 and 2026-06-04", ai.Buckets)
	}
	for _, b := range ai.Buckets {
		if b.Impressions == 0 || b.Value == "2026-06-03" {
			t.Errorf("zero-filled or gap bucket returned: %+v", b)
		}
	}
}
