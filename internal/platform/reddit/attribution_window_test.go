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

func TestResolveAttributionWindow(t *testing.T) {
	for _, tc := range []struct{ objective, window, want, err string }{
		{"", "", "", ""},
		{"traffic", "", "", ""}, // absent is never refused
		{"", "seven_day_clicks", "SEVEN_DAY_CLICKS", ""},
		{"conversions", " SEVEN_DAY_CLICKS_ONE_DAY_VIEW ", "SEVEN_DAY_CLICKS_ONE_DAY_VIEW", ""},
		{"conversions", "ONE_DAY_VIEW", "", "is not one of"},
		{"traffic", "SEVEN_DAY_CLICKS", "", "applies only to objective"},
		{"video_views", "SEVEN_DAY_CLICKS", "", "applies only to objective"},
		{"Conversions", "SEVEN_DAY_CLICKS", "", "unsupported Reddit objective"},
	} {
		got, err := ResolveAttributionWindow(tc.objective, tc.window)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("(%q, %q): want error containing %q, got %v", tc.objective, tc.window, tc.err, err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("(%q, %q) = %q, %v; want %q", tc.objective, tc.window, got, err, tc.want)
		}
	}
}

// The objective's default must stay one of the accepted values, so omitting the field and
// spelling the default send the same thing.
func TestAttributionWindows_DefaultIsAccepted(t *testing.T) {
	def := redditObjectiveParams["conversions"].viewThroughConversionType
	if AttributionWindows()[0] != def {
		t.Fatalf("AttributionWindows()[0] = %q, want the conversions default %q", AttributionWindows()[0], def)
	}
}

// CreateCampaign itself refuses a window that is not documented, or one on an objective other than
// conversions, before ANY request (account verification included), so a caller that skips the
// dispatcher's checks still orphans nothing.
func TestCreateCampaign_AttributionWindowRefusedBeforeAnyRequest(t *testing.T) {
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
		{Objective: "traffic", AttributionWindow: "SEVEN_DAY_CLICKS"},
		{Objective: "conversions", AttributionWindow: "ONE_DAY_VIEW"},
	} {
		in.EventName, in.Project, in.BudgetUSD = "KubeCon", "cncf", 50
		in.StartDate, in.EndDate, in.RegistrationURL = "2099-08-01", "2099-08-31", "https://events.example.org/kubecon"
		res, err := c.CreateCampaign(context.Background(), in)
		if res != nil || err == nil {
			t.Fatalf("%+v: want (nil, refusal), got %+v, %v", in, res, err)
		}
		var pr *domain.PreflightRefusal
		if !errors.As(err, &pr) || !strings.Contains(err.Error(), "attributionWindow") {
			t.Fatalf("want a PreflightRefusal naming attributionWindow, got %T: %v", err, err)
		}
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("%d requests sent before the refusal", n)
	}
}
