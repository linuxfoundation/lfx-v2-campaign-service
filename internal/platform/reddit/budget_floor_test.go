// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

func utc(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func TestValidateBudgetFloor(t *testing.T) {
	for _, tc := range []struct {
		name       string
		budget     float64
		goalType   string
		start, end string
		want       string // "" = accepted
	}{
		// Prod, 1 Dec 2026: $150 over 30 Nov -> 30 Dec was accepted, $100 over 283 days refused.
		{"accepted prod create, exactly $5 a day", 150, GoalTypeLifetimeSpend, "2026-11-30T00:00:00Z", "2026-12-30T00:00:00Z", ""},
		{"accepted prod create, start nudged into day one", 150, GoalTypeLifetimeSpend, "2026-11-30T23:33:10Z", "2026-12-30T00:00:00Z", ""},
		{"refused prod create", 100, GoalTypeLifetimeSpend, "2026-11-30T23:33:10Z", "2027-09-09T00:00:00Z", "raise the budget to at least $1410.10 or shorten the flight"},
		{"one cent short", 149.99, GoalTypeLifetimeSpend, "2026-11-30T00:00:00Z", "2026-12-30T00:00:00Z", "below Reddit's minimum of $5 a day; raise the budget to at least $150.00 or shorten the flight"},
		{"daily at the minimum", 5, GoalTypeDailySpend, "2026-11-30T00:00:00Z", "2027-09-09T00:00:00Z", ""},
		{"daily under the minimum", 4.99, GoalTypeDailySpend, "2026-11-30T00:00:00Z", "2027-09-09T00:00:00Z", "daily budget $4.99 is below Reddit's minimum of $5 a day"},
		{"unknown goal type is not checked", 1, "IMPRESSIONS", "2026-11-30T00:00:00Z", "2027-09-09T00:00:00Z", ""},
		{"end not after start is left to the schedule check", 1, GoalTypeLifetimeSpend, "2026-11-30T00:00:00Z", "2026-11-30T00:00:00Z", ""},
		{"non-positive budget is left to the budget check", 0, GoalTypeLifetimeSpend, "2026-11-30T00:00:00Z", "2026-12-30T00:00:00Z", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateBudgetFloor(tc.budget, tc.goalType, utc(tc.start), utc(tc.end))
			if tc.want == "" {
				if err != nil {
					t.Fatalf("want accepted, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestValidateBudgetFloorDates(t *testing.T) {
	now := utc("2026-11-30T23:33:10Z")
	// A start date already past is measured from now+redditPastStartBuffer, as CreateCampaign
	// sends it: 30 Nov 23:33 -> 30 Dec is just over 29 days, so $150 clears $5 a day.
	if err := ValidateBudgetFloorDates(150, "", "2026-11-30", "2026-12-30", now); err != nil {
		t.Fatalf("nudged start: want accepted, got %v", err)
	}
	if err := ValidateBudgetFloorDates(100, "lifetime", "2026-11-30", "2027-09-09", now); err == nil || !strings.Contains(err.Error(), "below Reddit's minimum of $5 a day") {
		t.Fatalf("long flight: err = %v, want the daily-minimum refusal", err)
	}
	if err := ValidateBudgetFloorDates(4, "daily", "2026-12-01", "2027-09-09", now); err == nil || !strings.Contains(err.Error(), "daily budget $4.00") {
		t.Fatalf("daily: err = %v, want the daily refusal", err)
	}
	// The nudged start is truncated to the second, as CreateCampaign sends it. A budget exactly at
	// the floor for the truncated flight passes at 0.999s past the second: measured from the
	// untruncated instant the flight would be shorter and the floor lower, admitting budgets the
	// client's later, truncated start could refuse.
	frac := utc("2099-07-31T00:00:00Z").Add(999 * time.Millisecond)
	start := frac.Add(redditPastStartBuffer).Truncate(time.Second)
	floor := MinDailySpendUSD * utc("2099-08-31T00:00:00Z").Sub(start).Hours() / 24
	if err := ValidateBudgetFloorDates(floor, "", "2099-07-31", "2099-08-31", frac); err != nil {
		t.Fatalf("budget at the truncated floor: want accepted, got %v", err)
	}
	// Between the two floors (the untruncated one is about $0.00006 lower): refused only when the
	// start is truncated, which is the regression this pins.
	if err := ValidateBudgetFloorDates(floor-0.00003, "", "2099-07-31", "2099-08-31", frac); err == nil {
		t.Fatal("a budget under the truncated floor but over the untruncated one: want refused")
	}
	// Inputs other checks own are left to them.
	for _, tc := range [][3]string{{"weekly", "2026-12-01", "2027-09-09"}, {"", "not-a-date", "2027-09-09"}, {"", "2026-12-01", "2027-02-31"}} {
		if err := ValidateBudgetFloorDates(1, tc[0], tc[1], tc[2], now); err != nil {
			t.Errorf("%v: want left to other checks (nil), got %v", tc, err)
		}
	}
}

func TestCreateCampaign_RefusesABudgetUnderTheDailyMinimumBeforeAnyRequest(t *testing.T) {
	c, bodies, cleanup := newBodyCaptureServers(t)
	defer cleanup()
	_, err := c.CreateCampaign(context.Background(), CampaignInput{
		EventName:       "Open Nexus India",
		Project:         "tlf",
		RegistrationURL: "https://example.com/reg",
		BudgetUSD:       100,
		StartDate:       "2099-08-01",
		EndDate:         "2100-05-11", // 283 days: about $0.35 a day
		GeoTargets:      []string{"us"},
		Keywords:        []string{"k8s"},
		Objective:       "traffic",
	})
	msg, ok := domain.AsPreflightRefusal(err)
	if !ok || !strings.Contains(msg, "lifetime budget $100.00 over a 283.0-day flight") || !strings.Contains(msg, "raise the budget to at least $1415.00 or shorten the flight") {
		t.Fatalf("err = %v, want the daily-minimum refusal naming the fix", err)
	}
	if campaignBody, _ := bodies(); campaignBody != nil {
		t.Errorf("campaign POST sent despite the refusal: %v", campaignBody)
	}
}
