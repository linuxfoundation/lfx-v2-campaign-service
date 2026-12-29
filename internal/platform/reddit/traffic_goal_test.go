// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

func TestResolveTrafficGoal(t *testing.T) {
	for _, tc := range []struct{ objective, goal, want, err string }{
		{"", "", "", ""},
		{"conversions", "", "", ""}, // absent is never refused
		{"traffic", "landing_page_visit", "LANDING_PAGE_VISIT", ""},
		{"traffic", " CLICKS ", "CLICKS", ""},
		{"traffic", "PAGE_VISIT", "", "is not one of"},
		{"", "LANDING_PAGE_VISIT", "", "takes its own goal"}, // empty objective is conversions
		{"awareness", "CLICKS", "", "takes its own goal"},
		{"Traffic", "CLICKS", "", "unsupported Reddit objective"},
	} {
		got, err := ResolveTrafficGoal(tc.objective, tc.goal)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("(%q, %q): want error containing %q, got %v", tc.objective, tc.goal, tc.err, err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("(%q, %q) = %q, %v; want %q", tc.objective, tc.goal, got, err, tc.want)
		}
	}
}

// The objective's default must stay one of the accepted values, so omitting the field and spelling
// the default send the same thing.
func TestTrafficGoals_DefaultIsAccepted(t *testing.T) {
	if def := redditObjectiveParams["traffic"].optimizationGoal; TrafficGoals()[0] != def {
		t.Fatalf("TrafficGoals()[0] = %q, want the traffic default %q", TrafficGoals()[0], def)
	}
}

// CreateCampaign refuses an undocumented goal, or one on another objective, before ANY request.
func TestCreateCampaign_TrafficGoalRefusedBeforeAnyRequest(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	c := NewClient(Credentials{ClientID: "c", ClientSecret: "s", RefreshToken: "r"},
		AccountConfig{AccountID: "t2_acct", ConversionPixelID: "t2_pixel"},
		WithBaseURL(srv.URL), WithTokenURL(srv.URL))
	for _, in := range []CampaignInput{
		{Objective: "conversions", TrafficGoal: "LANDING_PAGE_VISIT"},
		{Objective: "traffic", TrafficGoal: "PAGE_VISIT"},
		{Objective: "traffic", TrafficGoal: "landing_page_visit", ManualCPCBid: 0.75}, // a CPC bid on a CPM goal
	} {
		in.EventName, in.Project, in.BudgetUSD = "KubeCon", "cncf", 50
		in.StartDate, in.EndDate, in.RegistrationURL = "2099-08-01", "2099-08-31", "https://events.example.org/kubecon"
		res, err := c.CreateCampaign(context.Background(), in)
		if res != nil || err == nil {
			t.Fatalf("%+v: want (nil, refusal), got %+v, %v", in, res, err)
		}
		var pr *domain.PreflightRefusal
		if !errors.As(err, &pr) || !strings.Contains(err.Error(), "trafficGoal") {
			t.Fatalf("want a PreflightRefusal naming trafficGoal, got %T: %v", err, err)
		}
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("%d requests sent before the refusal", n)
	}
}

// The goal is sent on the campaign and the ad group alike: under campaign budget optimization
// they must match.
func TestCreateCampaign_TrafficGoalOnCampaignAndAdGroup(t *testing.T) {
	for _, tc := range []struct{ goal, want, bidType string }{{"", "CLICKS", "CPC"}, {"landing_page_visit", "LANDING_PAGE_VISIT", "CPM"}} {
		t.Run(tc.want, func(t *testing.T) {
			c, bodies, cleanup := newBodyCaptureServers(t)
			defer cleanup()
			in := validRedditInput()
			in.Objective = "traffic"
			in.TrafficGoal = tc.goal
			if _, err := c.CreateCampaign(context.Background(), in); err != nil {
				t.Fatalf("CreateCampaign: %v", err)
			}
			campaign, adGroup := bodies()
			if campaign["optimization_goal"] != tc.want || adGroup["optimization_goal"] != tc.want {
				t.Fatalf("optimization_goal campaign=%v ad group=%v, want %s on both", campaign["optimization_goal"], adGroup["optimization_goal"], tc.want)
			}
			// #1175: Reddit takes the landing-page goal only with CPM.
			if campaign["bid_type"] != tc.bidType || adGroup["bid_type"] != tc.bidType {
				t.Fatalf("bid_type campaign=%v ad group=%v, want %s on both", campaign["bid_type"], adGroup["bid_type"], tc.bidType)
			}
		})
	}
}
