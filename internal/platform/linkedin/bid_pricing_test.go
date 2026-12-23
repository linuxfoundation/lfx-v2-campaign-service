// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// bidPricingSample is LinkedIn's documented sample response (Ad Budget Pricing, li-lms-2026-11).
const bidPricingSample = `{"elements":[{"bidLimits":{"max":{"amount":"100.0","currencyCode":"USD"},"min":{"amount":"4.0","currencyCode":"USD"}},"dailyBudgetLimits":{"default":{"amount":"25.00","currencyCode":"USD"},"max":{"amount":"1000000.00","currencyCode":"USD"},"min":{"amount":"10.00","currencyCode":"USD"}},"suggestedBid":{"default":{"amount":"7.10","currencyCode":"USD"},"max":{"amount":"11.14","currencyCode":"USD"},"min":{"amount":"7.10","currencyCode":"USD"}}}],"paging":{"count":10,"links":[],"start":0}}`

func bidPricingServer(t *testing.T, status int, body string, gotQuery *atomic.Value) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodGet {
			t.Errorf("method %s, want GET", r.Method)
		}
		if r.URL.Path != "/adBudgetPricing" {
			t.Errorf("path %s, want /adBudgetPricing", r.URL.Path)
		}
		if v := r.Header.Get("X-Restli-Protocol-Version"); v != "2.0.0" {
			t.Errorf("X-Restli-Protocol-Version %q, want 2.0.0", v)
		}
		if gotQuery != nil {
			gotQuery.Store(r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

// The documented request, for the documented sample's staffCountRanges audience and daily budget,
// priced for the create's default automatic single-image campaign (WEBSITE_VISIT / MAX_CLICK /
// CPM), with every required parameter: account, bidType, campaignType, currency, matchType,
// targetingCriteria.
func TestBidPricing_DocumentedRequestShape(t *testing.T) {
	var gotQuery atomic.Value
	srv, calls := bidPricingServer(t, http.StatusOK, bidPricingSample, &gotQuery)
	c := NewClient(Credentials{AccessToken: "t"}, RuntimeConfig{}, WithBaseURL(srv.URL))

	criteria, err := ForecastTargetingCriteria(&Targeting{Include: []map[string][]string{{"staffCountRanges": {"urn:li:staffCountRange:(501,1000)"}}}},
		[]string{"urn:li:geo:103644278"}, nil, "")
	if err != nil {
		t.Fatalf("ForecastTargetingCriteria: %v", err)
	}
	q, err := PrepareBidPricing(BidPricingInput{DailyBudgetUSD: ptrFloat(300)})
	if err != nil {
		t.Fatalf("PrepareBidPricing: %v", err)
	}
	got, err := c.BidPricing(context.Background(), "1245678", criteria, q)
	if err != nil {
		t.Fatalf("BidPricing: %v", err)
	}
	want := "account=urn%3Ali%3AsponsoredAccount%3A1245678&bidType=CPM&campaignType=SPONSORED_UPDATES&currency=USD" +
		"&dailyBudget=(amount:300.00,currencyCode:USD)&matchType=EXACT&objectiveType=WEBSITE_VISIT&optimizationTargetType=MAX_CLICK&q=criteriaV2" +
		"&targetingCriteria=(include:(and:List((or:(urn%3Ali%3AadTargetingFacet%3Alocations:List(urn%3Ali%3Ageo%3A103644278))),(or:(urn%3Ali%3AadTargetingFacet%3AstaffCountRanges:List(urn%3Ali%3AstaffCountRange%3A%28501%2C1000%29))),(or:(urn%3Ali%3AadTargetingFacet%3AinterfaceLocales:List(urn%3Ali%3Alocale%3Aen_US))))))"
	if raw, _ := gotQuery.Load().(string); raw != want {
		t.Errorf("query string\n got %s\nwant %s", raw, want)
	}
	if calls.Load() != 1 {
		t.Errorf("calls = %d, want 1", calls.Load())
	}
	checks := []struct {
		name string
		m    *Money
		want string
	}{
		{"suggestedBid.default", got.SuggestedBidDefault, "7.10"},
		{"suggestedBid.min", got.SuggestedBidMin, "7.10"},
		{"suggestedBid.max", got.SuggestedBidMax, "11.14"},
		{"bidLimits.min", got.BidLimitMin, "4.0"},
		{"bidLimits.max", got.BidLimitMax, "100.0"},
		{"dailyBudgetLimits.default", got.DailyBudgetDefault, "25.00"},
		{"dailyBudgetLimits.min", got.DailyBudgetMin, "10.00"},
		{"dailyBudgetLimits.max", got.DailyBudgetMax, "1000000.00"},
	}
	for _, ck := range checks {
		if ck.m == nil || ck.m.Amount != ck.want || ck.m.CurrencyCode != "USD" {
			t.Errorf("%s = %+v, want %s USD", ck.name, ck.m, ck.want)
		}
	}
}

// No daily budget: the optional dailyBudget parameter is not sent.
func TestBidPricing_NoDailyBudgetSendsNone(t *testing.T) {
	var gotQuery atomic.Value
	srv, _ := bidPricingServer(t, http.StatusOK, bidPricingSample, &gotQuery)
	c := NewClient(Credentials{AccessToken: "t"}, RuntimeConfig{}, WithBaseURL(srv.URL))
	criteria, err := ForecastTargetingCriteria(&Targeting{Include: []map[string][]string{{"skills": {"urn:li:skill:17"}}}}, []string{"urn:li:geo:1"}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	q, err := PrepareBidPricing(BidPricingInput{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.BidPricing(context.Background(), "5", criteria, q); err != nil {
		t.Fatalf("BidPricing: %v", err)
	}
	if raw, _ := gotQuery.Load().(string); strings.Contains(raw, "dailyBudget") {
		t.Errorf("query %s sends dailyBudget with none asked", raw)
	}
}

// An account id that is not bare digits is refused before any request.
func TestBidPricing_RefusesMalformedAccount(t *testing.T) {
	srv, calls := bidPricingServer(t, http.StatusOK, bidPricingSample, nil)
	c := NewClient(Credentials{AccessToken: "t"}, RuntimeConfig{}, WithBaseURL(srv.URL))
	if _, err := c.BidPricing(context.Background(), "urn:li:sponsoredAccount:5", map[string]any{}, BidPricingQuery{}); err == nil {
		t.Fatal("want an error for a non-numeric account id")
	}
	if calls.Load() != 0 {
		t.Errorf("calls = %d, want 0", calls.Load())
	}
}

// The pricing request is the create's bidding decision, refused with the create's sentences.
func TestPrepareBidPricing_UsesTheCreateBidding(t *testing.T) {
	tests := []struct {
		name string
		in   BidPricingInput
		want BidPricingQuery
	}{
		{"automatic default", BidPricingInput{}, BidPricingQuery{CampaignType: "SPONSORED_UPDATES", BidType: "CPM", ObjectiveType: ObjectiveWebsiteVisit, OptimizationTargetType: OptimizationTargetMaxClick}},
		{"manual default is website conversions", BidPricingInput{Manual: true}, BidPricingQuery{CampaignType: "SPONSORED_UPDATES", BidType: "CPC", ObjectiveType: ObjectiveWebsiteConversion, OptimizationTargetType: OptimizationTargetNone}},
		{"manual traffic", BidPricingInput{Manual: true, Objective: ObjectiveWebsiteVisit}, BidPricingQuery{CampaignType: "SPONSORED_UPDATES", BidType: "CPC", ObjectiveType: ObjectiveWebsiteVisit, OptimizationTargetType: OptimizationTargetNone}},
		{"automatic conversions", BidPricingInput{Objective: ObjectiveWebsiteConversion}, BidPricingQuery{CampaignType: "SPONSORED_UPDATES", BidType: "CPM", ObjectiveType: ObjectiveWebsiteConversion, OptimizationTargetType: OptimizationTargetMaxConversion}},
		{"text is a manual TEXT_AD", BidPricingInput{Format: FormatText, Manual: true}, BidPricingQuery{CampaignType: "TEXT_AD", BidType: "CPC", ObjectiveType: ObjectiveWebsiteConversion, OptimizationTargetType: OptimizationTargetNone}},
		{"document defaults to engagement reach", BidPricingInput{Format: FormatDocument}, BidPricingQuery{CampaignType: "SPONSORED_UPDATES", BidType: "CPM", ObjectiveType: ObjectiveEngagement, OptimizationTargetType: OptimizationTargetMaxReach}},
		{"image engagement is clicks", BidPricingInput{Objective: ObjectiveEngagement}, BidPricingQuery{CampaignType: "SPONSORED_UPDATES", BidType: "CPM", ObjectiveType: ObjectiveEngagement, OptimizationTargetType: OptimizationTargetMaxClick}},
		{"lead generation", BidPricingInput{Objective: ObjectiveLeadGeneration}, BidPricingQuery{CampaignType: "SPONSORED_UPDATES", BidType: "CPM", ObjectiveType: ObjectiveLeadGeneration, OptimizationTargetType: OptimizationTargetMaxLead}},
		{"brand awareness impressions", BidPricingInput{Objective: ObjectiveBrandAwareness, AwarenessGoal: AwarenessGoalImpressions}, BidPricingQuery{CampaignType: "SPONSORED_UPDATES", BidType: "CPM", ObjectiveType: ObjectiveBrandAwareness, OptimizationTargetType: OptimizationTargetMaxImpression}},
		{"video views", BidPricingInput{Objective: ObjectiveVideoView}, BidPricingQuery{CampaignType: "SPONSORED_UPDATES", BidType: videoViewsBidding().fields["costType"].(string), ObjectiveType: ObjectiveVideoView, OptimizationTargetType: videoViewsBidding().optimizationTarget}},
		{"daily budget at whole cents", BidPricingInput{DailyBudgetUSD: ptrFloat(50)}, BidPricingQuery{CampaignType: "SPONSORED_UPDATES", BidType: "CPM", ObjectiveType: ObjectiveWebsiteVisit, OptimizationTargetType: OptimizationTargetMaxClick, DailyBudget: "50.00"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := PrepareBidPricing(tt.in)
			if err != nil {
				t.Fatalf("PrepareBidPricing: %v", err)
			}
			if got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestPrepareBidPricing_RefusesWhatTheCreateRefuses(t *testing.T) {
	tests := []struct {
		name string
		in   BidPricingInput
		want string
	}{
		{"text without a manual bid", BidPricingInput{Format: FormatText}, "a text create requires manual bidding"},
		{"lead generation carousel", BidPricingInput{Format: FormatCarousel, Objective: ObjectiveLeadGeneration}, "is not available with objective LEAD_GENERATION"},
		{"lead generation boost", BidPricingInput{Format: FormatBoost, Objective: ObjectiveLeadGeneration}, "is not available with objective LEAD_GENERATION"},
		{"lead generation text", BidPricingInput{Format: FormatText, Objective: ObjectiveLeadGeneration}, "lead generation"},
		{"lead generation with a manual bid", BidPricingInput{Objective: ObjectiveLeadGeneration, Manual: true}, "automatic bidding"},
		{"document traffic", BidPricingInput{Format: FormatDocument, Objective: ObjectiveWebsiteVisit}, "a document create is"},
		{"awareness goal without brand awareness", BidPricingInput{AwarenessGoal: AwarenessGoalReach}, "is used only with objective BRAND_AWARENESS"},
		{"brand awareness without a goal", BidPricingInput{Objective: ObjectiveBrandAwareness}, "requires"},
		{"unknown format", BidPricingInput{Format: "story"}, "format must be"},
		{"daily budget under the minimum", BidPricingInput{DailyBudgetUSD: ptrFloat(5)}, "budget"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := PrepareBidPricing(tt.in)
			msg, ok := domain.AsPreflightRefusal(err)
			if !ok {
				t.Fatalf("err = %v, want a PreflightRefusal", err)
			}
			if !strings.Contains(msg, tt.want) {
				t.Errorf("refusal %q, want it to contain %q", msg, tt.want)
			}
		})
	}
}

// An answer that is not a usable price is an error, never a zero or a partial guess.
func TestParseBidPricing_RefusesUnusableAnswers(t *testing.T) {
	tests := map[string]string{
		"no elements":        `{"elements":[]}`,
		"elements missing":   `{"paging":{}}`,
		"empty element":      `{"elements":[{}]}`,
		"numeric amount":     `{"elements":[{"suggestedBid":{"default":{"amount":7.1,"currencyCode":"USD"}}}]}`,
		"negative amount":    `{"elements":[{"suggestedBid":{"default":{"amount":"-1.00","currencyCode":"USD"}}}]}`,
		"missing currency":   `{"elements":[{"suggestedBid":{"default":{"amount":"7.10"}}}]}`,
		"repeated key":       `{"elements":[{"suggestedBid":{"default":{"amount":"7.10","amount":"0.01","currencyCode":"USD"}}}]}`,
		"exponent amount":    `{"elements":[{"bidLimits":{"min":{"amount":"1e3","currencyCode":"USD"}}}]}`,
		"not json":           `nope`,
		"lowercase currency": `{"elements":[{"bidLimits":{"min":{"amount":"4.0","currencyCode":"usd"}}}]}`,
		"unknown currency":   `{"elements":[{"bidLimits":{"min":{"amount":"4.0","currencyCode":"ZZZ"}}}]}`,
		"two elements":       `{"elements":[{"suggestedBid":{"default":{"amount":"7.10","currencyCode":"USD"}}},{"suggestedBid":{"default":{"amount":"1.00","currencyCode":"USD"}}}]}`,
	}
	for name, body := range tests {
		t.Run(name, func(t *testing.T) {
			if got, err := parseBidPricing([]byte(body)); err == nil {
				t.Errorf("parseBidPricing = %+v, want an error", got)
			}
		})
	}
}

// A value LinkedIn leaves out stays absent; the rest are read.
func TestParseBidPricing_PartialAnswerKeepsAbsentValuesNil(t *testing.T) {
	got, err := parseBidPricing([]byte(`{"elements":[{"suggestedBid":{"default":{"amount":"7.10","currencyCode":"EUR"}}}]}`))
	if err != nil {
		t.Fatalf("parseBidPricing: %v", err)
	}
	if got.SuggestedBidDefault == nil || *got.SuggestedBidDefault != (Money{Amount: "7.10", CurrencyCode: "EUR"}) {
		t.Errorf("suggestedBid.default = %+v", got.SuggestedBidDefault)
	}
	if got.BidLimitMin != nil || got.DailyBudgetDefault != nil || got.SuggestedBidMax != nil {
		t.Errorf("absent values read as present: %+v", got)
	}
}

// An explicit zero daily budget is refused as the create refuses it, never read as "none".
func TestPrepareBidPricing_RefusesZeroDailyBudget(t *testing.T) {
	if _, err := PrepareBidPricing(BidPricingInput{DailyBudgetUSD: ptrFloat(0)}); err == nil {
		t.Fatal("want a refusal for a zero daily budget")
	}
}
