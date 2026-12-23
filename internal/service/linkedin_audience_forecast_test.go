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
