// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"testing"
	"time"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// #984: no dates keeps the trailing days; a valid range is read as given; every unusable
// combination is a 400.
func TestResolveLinkedInReadWindow(t *testing.T) {
	now := time.Date(2026, 12, 22, 23, 30, 0, 0, time.UTC)
	str := func(s string) *string { return &s }
	num := func(n int) *int { return &n }
	day := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

	ok := []struct {
		name       string
		days       *int
		start, end *string
		want       model.ReadWindow
	}{
		{"default days", nil, nil, nil, model.TrailingDays(30)},
		{"given days", num(7), nil, nil, model.TrailingDays(7)},
		{"two days", nil, str("2026-12-21"), str("2026-12-22"), model.ReadWindow{Days: 2, Start: day(2026, 12, 21), End: day(2026, 12, 22)}},
		{"a past month", nil, str("2026-11-01"), str("2026-11-30"), model.ReadWindow{Days: 30, Start: day(2026, 11, 1), End: day(2026, 11, 30)}},
		{"the day after the floor", nil, str("2026-06-23"), str("2026-07-01"), model.ReadWindow{Days: 9, Start: day(2026, 6, 23), End: day(2026, 7, 1)}},
		{"days that agree with the dates", num(30), str("2026-11-01"), str("2026-11-30"), model.ReadWindow{Days: 30, Start: day(2026, 11, 1), End: day(2026, 11, 30)}},
	}
	for _, tc := range ok {
		got, err := resolveLinkedInReadWindow(tc.days, tc.start, tc.end, 30, now)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if got != tc.want {
			t.Errorf("%s: window = %+v, want %+v", tc.name, got, tc.want)
		}
	}

	bad := []struct {
		name       string
		days       *int
		start, end *string
	}{
		{"days out of bounds", num(91), nil, nil},
		{"start only", nil, str("2026-12-01"), nil},
		{"end only", nil, nil, str("2026-12-01")},
		{"days that disagree with the dates", num(30), str("2026-12-01"), str("2026-12-10")},
		{"start after end", nil, str("2026-12-10"), str("2026-12-01")},
		{"one day (LinkedIn needs end after start)", nil, str("2026-12-10"), str("2026-12-10")},
		{"end in the future", nil, str("2026-12-01"), str("2026-12-23")},
		{"start on the 6-month floor", nil, str("2026-06-22"), str("2026-07-01")},
		{"start older than 6 months", nil, str("2026-01-01"), str("2026-12-01")},
		{"not a date", nil, str("2026-13-01"), str("2026-12-01")},
	}
	for _, tc := range bad {
		_, err := resolveLinkedInReadWindow(tc.days, tc.start, tc.end, 30, now)
		if _, isBad := err.(*briefs.BadRequestError); !isBad {
			t.Errorf("%s: got %T %v, want a 400", tc.name, err, err)
		}
	}
}

// #984: the floor is the same day 6 months back, clamped to the end of a shorter month, so a
// month-end today does not refuse days that are inside the 6 months.
func TestResolveLinkedInReadWindow_MonthEndFloor(t *testing.T) {
	str := func(s string) *string { return &s }
	for _, tc := range []struct {
		now, accepted, refused string
	}{
		{"2026-08-31", "2026-03-01", "2026-02-28"},
		{"2028-08-31", "2028-03-01", "2028-02-29"},
		{"2026-12-31", "2026-07-01", "2026-06-30"},
	} {
		now, _ := time.Parse(time.DateOnly, tc.now)
		if _, err := resolveLinkedInReadWindow(nil, str(tc.accepted), str(tc.now), 30, now); err != nil {
			t.Errorf("today %s: start %s refused: %v", tc.now, tc.accepted, err)
		}
		if _, err := resolveLinkedInReadWindow(nil, str(tc.refused), str(tc.now), 30, now); err == nil {
			t.Errorf("today %s: start %s (the floor) accepted", tc.now, tc.refused)
		}
	}
}

// #984: both per-campaign reads hand the dispatcher the caller's range, and refuse an unusable one
// before the dispatcher is reached.
func TestLinkedInPerformanceReads_CustomRange(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	start, end := "2026-11-01", "2026-11-30"
	want := model.DateRange(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC))
	tooOld := "2026-05-01"

	creative := &creativePerfDispatcher{read: &model.CampaignCreativePerformance{Platform: model.ProviderLinkedInAds}}
	cs := keywordActionService(t, model.ProviderLinkedInAds, creative)
	cs.SetClock(func() time.Time { return now })
	if _, err := cs.GetCampaignCreativePerformance(context.Background(), &briefs.GetCampaignCreativePerformancePayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", StartDate: &start, EndDate: &end}); err != nil {
		t.Fatalf("creative: %v", err)
	}
	if creative.window != want {
		t.Errorf("creative window = %+v, want %+v", creative.window, want)
	}
	creative.reached = false
	_, err := cs.GetCampaignCreativePerformance(context.Background(), &briefs.GetCampaignCreativePerformancePayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", StartDate: &tooOld, EndDate: &end})
	if _, isBad := err.(*briefs.BadRequestError); !isBad || creative.reached {
		t.Errorf("creative, start too old: got %T (reached %v), want 400 without the dispatcher", err, creative.reached)
	}

	conversion := &conversionPerfDispatcher{read: &model.CampaignConversionPerformance{Platform: model.ProviderLinkedInAds}}
	vs := keywordActionService(t, model.ProviderLinkedInAds, conversion)
	vs.SetClock(func() time.Time { return now })
	if _, err := vs.GetCampaignConversionPerformance(context.Background(), &briefs.GetCampaignConversionPerformancePayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", StartDate: &start, EndDate: &end}); err != nil {
		t.Fatalf("conversion: %v", err)
	}
	if conversion.window != want {
		t.Errorf("conversion window = %+v, want %+v", conversion.window, want)
	}
	conversion.reached = false
	_, err = vs.GetCampaignConversionPerformance(context.Background(), &briefs.GetCampaignConversionPerformancePayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", StartDate: &start})
	if _, isBad := err.(*briefs.BadRequestError); !isBad || conversion.reached {
		t.Errorf("conversion, start only: got %T (reached %v), want 400 without the dispatcher", err, conversion.reached)
	}
}
