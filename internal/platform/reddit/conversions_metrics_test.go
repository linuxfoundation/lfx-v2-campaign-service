// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// The conversions read asks for the event's click-through counter and sums it across rows (#857).
func TestGetCampaignMetricsWithConversions_RequestsAndSumsTheEventCounter(t *testing.T) {
	var mu sync.Mutex
	var fields []string
	client := newMetricsTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Data struct {
				Fields []string `json:"fields"`
			} `json:"data"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		fields = body.Data.Fields
		mu.Unlock()
		_, _ = w.Write([]byte(`{"data":{"metrics":[` +
			`{"campaign_id":"camp_123","impressions":1000,"clicks":50,"spend":25500000,"conversion_sign_up_clicks":7},` +
			`{"campaign_id":"camp_123","impressions":10,"clicks":1,"spend":100,"conversion_sign_up_clicks":3}]}}`))
	})
	m, err := client.GetCampaignMetricsWithConversions(context.Background(), "camp_123", model.MetricsWindowLast7Days, "sign_up")
	if err != nil {
		t.Fatalf("GetCampaignMetricsWithConversions: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Contains(fields, "CONVERSION_SIGN_UP_CLICKS") || !slices.Contains(fields, "SPEND") {
		t.Fatalf("report fields = %v, want the base fields plus CONVERSION_SIGN_UP_CLICKS", fields)
	}
	if m.Conversions == nil || *m.Conversions != 10 || m.ConversionsStatus != model.ConversionsReported {
		t.Fatalf("conversions = %v (%q), want 10 reported", m.Conversions, m.ConversionsStatus)
	}
	if m.Impressions != 1010 || m.Clicks != 51 {
		t.Fatalf("delivery = %d/%d, want 1010/51", m.Impressions, m.Clicks)
	}
}

// A null or missing counter on any row is not a measured zero: conversions stay unreported, and
// the delivery numbers are still returned. A row that breaks the counter's type fails the read.
func TestGetCampaignMetricsWithConversions_AbsentIsNotZero(t *testing.T) {
	for _, tc := range []struct {
		name, rows string
		wantErr    bool
	}{
		{"null", `{"campaign_id":"camp_123","impressions":5,"clicks":1,"spend":1,"conversion_purchase_clicks":null}`, false},
		{"missing on one row", `{"campaign_id":"camp_123","impressions":5,"clicks":1,"spend":1,"conversion_purchase_clicks":2},{"campaign_id":"camp_123","impressions":5,"clicks":1,"spend":1}`, false},
		{"negative", `{"campaign_id":"camp_123","impressions":5,"clicks":1,"spend":1,"conversion_purchase_clicks":-1}`, true},
		{"a string", `{"campaign_id":"camp_123","impressions":5,"clicks":1,"spend":1,"conversion_purchase_clicks":"2"}`, true},
		// A repeated key would decode last-wins and hide the first value (#857 review).
		{"a repeated counter", `{"campaign_id":"camp_123","impressions":5,"clicks":1,"spend":1,"conversion_purchase_clicks":7,"conversion_purchase_clicks":0}`, true},
		{"a case-folded repeat", `{"campaign_id":"camp_123","impressions":5,"clicks":1,"spend":1,"conversion_purchase_clicks":-1,"Conversion_Purchase_Clicks":0}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newMetricsTestClient(t, metricsHandler(`{"data":{"metrics":[`+tc.rows+`]}}`))
			m, err := client.GetCampaignMetricsWithConversions(context.Background(), "camp_123", model.MetricsWindowLast7Days, "PURCHASE")
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want a decode error, got %+v", m)
				}
				return
			}
			if err != nil {
				t.Fatalf("GetCampaignMetricsWithConversions: %v", err)
			}
			if m.Conversions != nil || m.ConversionsStatus == model.ConversionsReported {
				t.Fatalf("conversions = %v (%q), want none reported", m.Conversions, m.ConversionsStatus)
			}
			if m.Impressions == 0 {
				t.Fatal("the delivery numbers were dropped")
			}
		})
	}
}

// No delivery in the window is a measured zero.
func TestGetCampaignMetricsWithConversions_NoActivityIsAMeasuredZero(t *testing.T) {
	client := newMetricsTestClient(t, metricsHandler(`{"data":{"metrics":[]}}`))
	m, err := client.GetCampaignMetricsWithConversions(context.Background(), "camp_123", model.MetricsWindowLast7Days, "PURCHASE")
	if err != nil {
		t.Fatalf("GetCampaignMetricsWithConversions: %v", err)
	}
	if m.Conversions == nil || *m.Conversions != 0 || m.ConversionsStatus != model.ConversionsReported {
		t.Fatalf("conversions = %v (%q), want 0 reported", m.Conversions, m.ConversionsStatus)
	}
}

// An event that is not a pixel event is refused before any request; the plain read sends no
// conversion field and reports none.
func TestGetCampaignMetricsWithConversions_RefusesAnUnknownEvent(t *testing.T) {
	var requests atomic.Int32
	client := newMetricsTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte(`{"data":{"metrics":[]}}`))
	})
	for _, event := range []string{"", "CLICKS", "PURCHASE,SIGN_UP"} {
		if _, err := client.GetCampaignMetricsWithConversions(context.Background(), "camp_123", model.MetricsWindowLast7Days, event); err == nil {
			t.Fatalf("event %q: want a refusal", event)
		}
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("%d requests sent for an unknown event", n)
	}
	m, err := client.GetCampaignMetrics(context.Background(), "camp_123", model.MetricsWindowLast7Days)
	if err != nil || m.Conversions != nil {
		t.Fatalf("plain read: %+v, %v; want no conversions", m, err)
	}
}

func TestCountedConversionEvent(t *testing.T) {
	for _, tc := range []struct{ objective, event, want string }{
		{"", "", "PURCHASE"},
		{"conversions", "", "PURCHASE"},
		{"conversions", "sign_up", "SIGN_UP"},
		{"traffic", "", ""},
		{"traffic", "SIGN_UP", ""},
		{"conversions", "REGISTER", ""},
		{"Conversions", "", ""},
	} {
		if got := CountedConversionEvent(tc.objective, tc.event); got != tc.want {
			t.Errorf("CountedConversionEvent(%q, %q) = %q, want %q", tc.objective, tc.event, got, tc.want)
		}
	}
}

// CreateCampaign records the event the campaign optimises toward on its result (#857), so the
// metrics read never has to trust a config that can be edited after create.
func TestCreateCampaign_RecordsTheCountedConversionEvent(t *testing.T) {
	for _, tc := range []struct{ objective, event, want string }{
		{"", "", "PURCHASE"},
		{"conversions", "sign_up", "SIGN_UP"},
		{"traffic", "", ""},
	} {
		t.Run(tc.objective+"/"+tc.event, func(t *testing.T) {
			c, _, cleanup := newBodyCaptureServers(t)
			defer cleanup()
			in := validRedditInput()
			in.Objective = tc.objective
			in.ConversionEvent = tc.event
			res, err := c.CreateCampaign(context.Background(), in)
			if err != nil {
				t.Fatalf("CreateCampaign: %v", err)
			}
			if res.ConversionEvent != tc.want {
				t.Fatalf("ConversionEvent = %q, want %q", res.ConversionEvent, tc.want)
			}
		})
	}
}
