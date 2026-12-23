// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	connsvr "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_connections/server"
	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// mockAudienceForecaster is a LinkedIn dispatcher with only the forecast capability.
type mockAudienceForecaster struct {
	res       *model.LinkedInAudienceForecast
	err       error
	notCalled bool
	calls     int
	got       model.LinkedInAudienceForecastQuery
}

func (m *mockAudienceForecaster) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, nil
}

func (m *mockAudienceForecaster) ForecastLinkedInAudience(_ context.Context, _ string, _ model.Provider, q model.LinkedInAudienceForecastQuery) (*model.LinkedInAudienceForecast, bool, error) {
	m.calls++
	m.got = q
	return m.res, !m.notCalled, m.err
}

func forecastPayload() *conn.ForecastLinkedinAdsAudiencePayload {
	facet := "profileLocations"
	return &conn.ForecastLinkedinAdsAudiencePayload{
		ProjectID:          "cncf",
		GeoTargets:         []string{"urn:li:geo:103644278"},
		LocationFacet:      &facet,
		Targeting:          &conn.LinkedinTargetingUpdate{Include: []map[string][]string{{"skills": {"urn:li:skill:17"}}}},
		EmployerExclusions: []string{"urn:li:organization:1337"},
	}
}

func TestForecastLinkedinAdsAudience_CountOnTheWire(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsAudienceForecastEnabled, "true")
	d := &mockAudienceForecaster{res: &model.LinkedInAudienceForecast{AudienceCount: 25312600}}
	res, err := typeaheadService(d).ForecastLinkedinAdsAudience(context.Background(), forecastPayload())
	if err != nil {
		t.Fatalf("ForecastLinkedinAdsAudience: %v", err)
	}
	want := model.LinkedInAudienceForecastQuery{
		GeoURNs: []string{"urn:li:geo:103644278"}, LocationFacet: "profileLocations",
		Include: []map[string][]string{{"skills": {"urn:li:skill:17"}}}, EmployerExclusions: []string{"urn:li:organization:1337"},
	}
	if fmt.Sprint(d.got) != fmt.Sprint(want) {
		t.Errorf("query passed down = %+v, want %+v", d.got, want)
	}
	body, _ := json.Marshal(connsvr.NewForecastLinkedinAdsAudienceResponseBody(res))
	if string(body) != `{"below_minimum":false,"audience_count":25312600,"minimum_audience":300}` {
		t.Errorf("wire body %s", body)
	}
}

// Under 300 members LinkedIn answers 0: the wire carries below_minimum and no audience_count,
// never a plain zero.
func TestForecastLinkedinAdsAudience_UnderMinimumHasNoCount(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsAudienceForecastEnabled, "true")
	d := &mockAudienceForecaster{res: &model.LinkedInAudienceForecast{BelowMinimum: true}}
	res, err := typeaheadService(d).ForecastLinkedinAdsAudience(context.Background(), forecastPayload())
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(connsvr.NewForecastLinkedinAdsAudienceResponseBody(res))
	if string(body) != `{"below_minimum":true,"minimum_audience":300}` {
		t.Errorf("wire body %s, want below_minimum and no audience_count", body)
	}
}

func TestForecastLinkedinAdsAudience_OffByDefault(t *testing.T) {
	for _, v := range []string{"", "false", "TRUE", "1"} {
		t.Setenv(constants.EnvLinkedInAdsAudienceForecastEnabled, v)
		d := &mockAudienceForecaster{res: &model.LinkedInAudienceForecast{AudienceCount: 1000}}
		_, err := typeaheadService(d).ForecastLinkedinAdsAudience(context.Background(), forecastPayload())
		var bad *conn.BadRequestError
		if !errors.As(err, &bad) || !strings.Contains(bad.Message, constants.EnvLinkedInAdsAudienceForecastEnabled) {
			t.Errorf("flag %q: err = %v, want a 400 naming the flag", v, err)
		}
		if d.calls != 0 {
			t.Errorf("flag %q: the dispatcher was called %d times while off", v, d.calls)
		}
	}
}

// A refusal of the targeting is answered 400 with the create's own sentence.
func TestForecastLinkedinAdsAudience_PreflightRefusalIs400(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsAudienceForecastEnabled, "true")
	d := &mockAudienceForecaster{notCalled: true, err: domain.WrapPreflightRefusal(errors.New("linkedin-ads: invalid targeting: include needs at least one clause"))}
	_, err := typeaheadService(d).ForecastLinkedinAdsAudience(context.Background(), forecastPayload())
	var bad *conn.BadRequestError
	if !errors.As(err, &bad) || bad.Message != "linkedin-ads: invalid targeting: include needs at least one clause" {
		t.Errorf("err = %v, want a 400 with the refusal", err)
	}
}

// A LinkedIn failure is the platform's: 503, not 400.
func TestForecastLinkedinAdsAudience_UpstreamFailureIs503(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsAudienceForecastEnabled, "true")
	d := &mockAudienceForecaster{err: errors.New("read linkedin audience count: status 500")}
	_, err := typeaheadService(d).ForecastLinkedinAdsAudience(context.Background(), forecastPayload())
	var unavailable *conn.ConnServiceUnavailableError
	if !errors.As(err, &unavailable) {
		t.Errorf("err = %T %v, want ServiceUnavailable", err, err)
	}
}

func TestForecastLinkedinAdsAudience_TargetingRequired(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsAudienceForecastEnabled, "true")
	p := forecastPayload()
	p.Targeting = nil
	d := &mockAudienceForecaster{}
	_, err := typeaheadService(d).ForecastLinkedinAdsAudience(context.Background(), p)
	var bad *conn.BadRequestError
	if !errors.As(err, &bad) || d.calls != 0 {
		t.Errorf("err = %v (calls %d), want a 400 before the dispatcher", err, d.calls)
	}
}

func segmentForecastPayload() *conn.ForecastLinkedinAdsAudiencePayload {
	p := forecastPayload()
	p.Targeting = &conn.LinkedinTargetingUpdate{
		Include: []map[string][]string{{"skills": {"urn:li:skill:17"}}, {"dynamicSegments": {"urn:li:adSegment:5"}}},
		Exclude: map[string][]string{"audienceMatchingSegments": {"urn:li:adSegment:6"}},
	}
	return p
}

// Ad segments are resources of the ad account: like the create (LinkedInMarketingOpsInputs), the
// forecast admits them only for global_marketing_ops, fail closed, before the dispatcher runs.
func TestForecastLinkedinAdsAudience_SegmentsNeedMarketingOps(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsAudienceForecastEnabled, "true")
	actor := &model.Actor{Username: "ed"}
	cases := []struct {
		name    string
		checker MarketingOpsChecker
		ctx     context.Context
		want    string // "ok", "403" or "503"
	}{
		{name: "granted", checker: &fakeMarketingOps{allow: true}, ctx: ctxWithActor(actor), want: "ok"},
		{name: "denied", checker: &fakeMarketingOps{}, ctx: ctxWithActor(actor), want: "403"},
		{name: "check failed", checker: &fakeMarketingOps{err: errors.New("nats down")}, ctx: ctxWithActor(actor), want: "503"},
		{name: "no checker", ctx: ctxWithActor(actor), want: "503"},
		{name: "no actor", checker: &fakeMarketingOps{allow: true}, ctx: context.Background(), want: "503"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := &mockAudienceForecaster{res: &model.LinkedInAudienceForecast{AudienceCount: 5000}}
			svc := typeaheadService(d)
			if tc.checker != nil {
				svc.SetMarketingOpsChecker(tc.checker)
			}
			_, err := svc.ForecastLinkedinAdsAudience(tc.ctx, segmentForecastPayload())
			var forbidden *conn.ForbiddenError
			var unavailable *conn.ConnServiceUnavailableError
			switch tc.want {
			case "ok":
				if err != nil || d.calls != 1 {
					t.Errorf("err = %v (calls %d), want the forecast", err, d.calls)
				}
			case "403":
				if !errors.As(err, &forbidden) || !strings.Contains(forbidden.Message, "targeting.include[1].dynamicSegments, targeting.exclude.audienceMatchingSegments") {
					t.Errorf("err = %v, want a 403 naming both segment inputs", err)
				}
			case "503":
				if !errors.As(err, &unavailable) {
					t.Errorf("err = %T %v, want a 503", err, err)
				}
			}
			if tc.want != "ok" && d.calls != 0 {
				t.Errorf("the dispatcher ran %d times on a refusal", d.calls)
			}
		})
	}
}

// Targeting with no segment facet needs no role check at all.
func TestForecastLinkedinAdsAudience_NoSegmentsNoRoleCheck(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsAudienceForecastEnabled, "true")
	ops := &fakeMarketingOps{}
	d := &mockAudienceForecaster{res: &model.LinkedInAudienceForecast{AudienceCount: 5000}}
	svc := typeaheadService(d)
	svc.SetMarketingOpsChecker(ops)
	if _, err := svc.ForecastLinkedinAdsAudience(context.Background(), forecastPayload()); err != nil {
		t.Fatal(err)
	}
	if len(ops.calls) != 0 {
		t.Errorf("role checked %v for targeting with no segments", ops.calls)
	}
}

func bidPricingPayload() *conn.ForecastLinkedinAdsAudiencePayload {
	p := forecastPayload()
	acct, format, objective, budget := "509430019", "text", "conversions", 40.0
	p.BidPricing = &conn.LinkedinAdsBidPricingRequest{AdAccountID: &acct, Format: &format, Objective: &objective, BiddingStrategy: "manual", DailyBudget: &budget}
	return p
}

// bid_pricing (#1005) has its own gate, checked before the dispatcher: a forecast naming it on a
// deployment that does not serve it is refused, never answered with the count alone.
func TestForecastLinkedinAdsAudience_BidPricingOffByDefault(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsAudienceForecastEnabled, "true")
	for _, v := range []string{"", "false", "TRUE"} {
		t.Setenv(constants.EnvLinkedInAdsSuggestedBidEnabled, v)
		d := &mockAudienceForecaster{res: &model.LinkedInAudienceForecast{AudienceCount: 1000}}
		_, err := typeaheadService(d).ForecastLinkedinAdsAudience(context.Background(), bidPricingPayload())
		var bad *conn.BadRequestError
		if !errors.As(err, &bad) || !strings.Contains(bad.Message, constants.EnvLinkedInAdsSuggestedBidEnabled) {
			t.Errorf("flag %q: err = %v, want a 400 naming the flag", v, err)
		}
		if d.calls != 0 {
			t.Errorf("flag %q: the dispatcher was called %d times while off", v, d.calls)
		}
	}
	// The count alone is unaffected by the suggested bid gate.
	t.Setenv(constants.EnvLinkedInAdsSuggestedBidEnabled, "")
	d := &mockAudienceForecaster{res: &model.LinkedInAudienceForecast{AudienceCount: 1000}}
	if _, err := typeaheadService(d).ForecastLinkedinAdsAudience(context.Background(), forecastPayload()); err != nil {
		t.Errorf("count without bid_pricing: %v", err)
	}
}

// The bidding passes down in linkedInConfig's words, and the price goes out on the wire with each
// amount LinkedIn left out absent.
func TestForecastLinkedinAdsAudience_BidPricingOnTheWire(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsAudienceForecastEnabled, "true")
	t.Setenv(constants.EnvLinkedInAdsSuggestedBidEnabled, "true")
	d := &mockAudienceForecaster{res: &model.LinkedInAudienceForecast{AudienceCount: 48000, BidPricing: &model.LinkedInBidPricing{
		AccountID: "509430019", CampaignType: "TEXT_AD", BidType: "CPC", ObjectiveType: "WEBSITE_CONVERSION", OptimizationTargetType: "NONE",
		SuggestedBidDefault: &model.Money{Amount: "7.10", CurrencyCode: "USD"},
		BidLimitMin:         &model.Money{Amount: "4.0", CurrencyCode: "USD"},
	}}}
	res, err := typeaheadService(d).ForecastLinkedinAdsAudience(context.Background(), bidPricingPayload())
	if err != nil {
		t.Fatalf("ForecastLinkedinAdsAudience: %v", err)
	}
	bp := d.got.BidPricing
	if bp == nil || bp.AdAccountID != "509430019" || bp.Format != "text" || bp.Objective != "conversions" || !bp.Manual ||
		bp.DailyBudgetUSD == nil || *bp.DailyBudgetUSD != 40 || bp.AwarenessGoal != "" {
		t.Errorf("bid pricing passed down = %+v", bp)
	}
	body, _ := json.Marshal(connsvr.NewForecastLinkedinAdsAudienceResponseBody(res))
	want := `{"below_minimum":false,"audience_count":48000,"minimum_audience":300,"bid_pricing":{"ad_account_id":"509430019","campaign_type":"TEXT_AD","bid_type":"CPC","objective_type":"WEBSITE_CONVERSION","optimization_target_type":"NONE","suggested_bid":{"amount":"7.10","currency_code":"USD"},"bid_limit_min":{"amount":"4.0","currency_code":"USD"}}}`
	if string(body) != want {
		t.Errorf("wire body\n got %s\nwant %s", body, want)
	}
}

// bid_pricing.ad_account_id is the create's adAccountId: while account selection is on it is
// ops-only, as LinkedInMarketingOpsInputs gates it, fail closed, before the dispatcher runs. Off,
// only the connection's own account is accepted, so nothing is gated.
func TestForecastLinkedinAdsAudience_PricingAccountNeedsMarketingOps(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsAudienceForecastEnabled, "true")
	t.Setenv(constants.EnvLinkedInAdsSuggestedBidEnabled, "true")
	actor := &model.Actor{Username: "ed"}
	for _, tc := range []struct {
		name      string
		selection string
		checker   *fakeMarketingOps
		want      string
	}{
		{name: "denied", selection: "true", checker: &fakeMarketingOps{}, want: "403"},
		{name: "check failed", selection: "true", checker: &fakeMarketingOps{err: errors.New("nats down")}, want: "503"},
		{name: "granted", selection: "true", checker: &fakeMarketingOps{allow: true}, want: "ok"},
		{name: "selection off", selection: "", checker: &fakeMarketingOps{}, want: "ok"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsAccountSelectionEnabled, tc.selection)
			d := &mockAudienceForecaster{res: &model.LinkedInAudienceForecast{AudienceCount: 5000}}
			svc := typeaheadService(d)
			svc.SetMarketingOpsChecker(tc.checker)
			_, err := svc.ForecastLinkedinAdsAudience(ctxWithActor(actor), bidPricingPayload())
			var forbidden *conn.ForbiddenError
			var unavailable *conn.ConnServiceUnavailableError
			switch tc.want {
			case "ok":
				if err != nil || d.calls != 1 {
					t.Errorf("err = %v (calls %d), want the forecast", err, d.calls)
				}
			case "403":
				if !errors.As(err, &forbidden) || !strings.Contains(forbidden.Message, "bid_pricing.ad_account_id") {
					t.Errorf("err = %v, want a 403 naming bid_pricing.ad_account_id", err)
				}
			case "503":
				if !errors.As(err, &unavailable) {
					t.Errorf("err = %T %v, want a 503", err, err)
				}
			}
			if tc.want != "ok" && d.calls != 0 {
				t.Errorf("the dispatcher ran %d times on a refusal", d.calls)
			}
		})
	}
}
