// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package apivalidation

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	connserver "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_connections/server"
	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/middleware"
	goahttp "goa.design/goa/v3/http"
)

// decodeLinkedInAudienceForecast runs a real audience-forecast request through the generated HTTP
// decoder with the decoder the server mounts (#985).
func decodeLinkedInAudienceForecast(t *testing.T, body string) (*conn.ForecastLinkedinAdsAudiencePayload, error) {
	t.Helper()
	mux := goahttp.NewMuxer()
	decode := connserver.DecodeForecastLinkedinAdsAudienceRequest(mux, middleware.ConnectionRequestDecoder)
	var routed *http.Request
	connserver.MountForecastLinkedinAdsAudienceHandler(mux, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { routed = r }))
	req := httptest.NewRequest(http.MethodPost, "/projects/cncf/linkedin-ads/audience-forecast", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	mux.ServeHTTP(httptest.NewRecorder(), req)
	if routed == nil {
		t.Fatal("forecast-linkedin-ads-audience was not routed")
	}
	return decode(routed)
}

const forecastTargeting = `"targeting":{"include":[{"skills":["urn:li:skill:17"]}],"exclude":{"employers":["urn:li:organization:9"]}}`

func TestLinkedInAudienceForecastDecoder_AcceptsTheCreateShape(t *testing.T) {
	// Trailing whitespace after the value is fine.
	p, err := decodeLinkedInAudienceForecast(t, `{"geo_targets":["urn:li:geo:103644278"],"location_facet":"profileLocations",`+forecastTargeting+`,"employer_exclusions":["urn:li:organization:1337"]}`+" \n")
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if p.ProjectID != "cncf" || len(p.GeoTargets) != 1 || p.Targeting == nil || len(p.Targeting.Exclude["employers"]) != 1 || len(p.EmployerExclusions) != 1 {
		t.Errorf("payload = %+v", p)
	}
}

// What the create's raw-shape check (dispatch checkTargetingShape) refuses, the forecast's
// decoder refuses too, instead of dropping it and counting a wider audience.
func TestLinkedInAudienceForecastDecoder_RefusesWhatTheCreateRefuses(t *testing.T) {
	for name, body := range map[string]string{
		"misspelled exclude":     `{"geo_targets":["urn:li:geo:1"],"targeting":{"include":[{"skills":["urn:li:skill:17"]}],"excldue":{"employers":["urn:li:organization:9"]}}}`,
		"unknown top-level key":  `{"geo_targets":["urn:li:geo:1"],` + forecastTargeting + `,"employer_exclusion":["urn:li:organization:1"]}`,
		"null employer entry":    `{"geo_targets":["urn:li:geo:1"],` + forecastTargeting + `,"employer_exclusions":[null]}`,
		"empty employer entry":   `{"geo_targets":["urn:li:geo:1"],` + forecastTargeting + `,"employer_exclusions":[""]}`,
		"two JSON values":        `{"geo_targets":["urn:li:geo:1"],` + forecastTargeting + `}{}`,
		"trailing ]":             `{"geo_targets":["urn:li:geo:1"],` + forecastTargeting + `}]`,
		"trailing }":             `{"geo_targets":["urn:li:geo:1"],` + forecastTargeting + `}}`,
		"trailing ] then object": `{"geo_targets":["urn:li:geo:1"],` + forecastTargeting + `}]{"unknown":1}`,
		"no targeting":           `{"geo_targets":["urn:li:geo:1"]}`,
		"geo of another shape":   `{"geo_targets":["urn:li:country:us"],` + forecastTargeting + `}`,
		"location facet unknown": `{"geo_targets":["urn:li:geo:1"],"location_facet":"ip",` + forecastTargeting + `}`,
		// The create refuses a null locationFacet (checkLocationFacetShape); only an omitted one
		// takes the default.
		"location facet null":            `{"geo_targets":["urn:li:geo:1"],"location_facet":null,` + forecastTargeting + `}`,
		"location facet null, any case":  `{"geo_targets":["urn:li:geo:1"],"Location_Facet":null,` + forecastTargeting + `}`,
		"location facet repeated":        `{"geo_targets":["urn:li:geo:1"],"location_facet":"profileLocations","location_facet":null,` + forecastTargeting + `}`,
		"location facet repeated, cased": `{"geo_targets":["urn:li:geo:1"],"location_facet":"profileLocations","LOCATION_FACET":"locations",` + forecastTargeting + `}`,
		"targeting null":                 `{"geo_targets":["urn:li:geo:1"],"targeting":null}`,
	} {
		_, err := decodeLinkedInAudienceForecast(t, body)
		if err == nil {
			t.Errorf("%s: decoded; want a 400", name)
			continue
		}
		// No caller key is echoed back.
		if strings.Contains(err.Error(), "excldue") || strings.Contains(err.Error(), "employer_exclusion\"") {
			t.Errorf("%s: error %q echoes the caller's key", name, err)
		}
	}
}

// An omitted location_facet is the default, as on the create.
func TestLinkedInAudienceForecastDecoder_OmittedLocationFacetIsTheDefault(t *testing.T) {
	p, err := decodeLinkedInAudienceForecast(t, `{"geo_targets":["urn:li:geo:1"],`+forecastTargeting+`}`)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if p.LocationFacet != nil {
		t.Errorf("location_facet = %q, want unset", *p.LocationFacet)
	}
}

// Other connection routes keep Goa's default decoder.
func TestConnectionRequestDecoder_OnlyTheForecastIsStrict(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/projects/cncf/connection-linkedin-ads", strings.NewReader(`{"unknown":1}`))
	req.Header.Set("Content-Type", "application/json")
	// A struct, not a map: DisallowUnknownFields accepts any key into a map, so only a struct
	// without the key shows whether this route is decoded strictly.
	var v struct{}
	if err := middleware.ConnectionRequestDecoder(req).Decode(&v); err != nil {
		t.Errorf("a non-forecast route decoded strictly: %v", err)
	}
}

// bid_pricing (#1005) decodes in linkedInConfig's words; a null, an unknown key or a value outside
// the create's enums is refused rather than priced as a default.
func TestLinkedInAudienceForecastDecoder_BidPricing(t *testing.T) {
	p, err := decodeLinkedInAudienceForecast(t, `{"geo_targets":["urn:li:geo:1"],`+forecastTargeting+
		`,"bid_pricing":{"ad_account_id":"509430019","format":"text","objective":"conversions","bidding_strategy":"manual","daily_budget":40}}`)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	bp := p.BidPricing
	if bp == nil || *bp.AdAccountID != "509430019" || *bp.Format != "text" || *bp.Objective != "conversions" ||
		bp.BiddingStrategy != "manual" || *bp.DailyBudget != 40 {
		t.Errorf("bid_pricing = %+v", bp)
	}
	for name, pricing := range map[string]string{
		"null bid_pricing":       `null`,
		"null objective":         `{"bidding_strategy":"automatic","objective":null}`,
		"null objective, cased":  `{"bidding_strategy":"automatic","Objective":null}`,
		"null format":            `{"bidding_strategy":"automatic","format":null}`,
		"null daily budget":      `{"bidding_strategy":"automatic","daily_budget":null}`,
		"null ad account":        `{"bidding_strategy":"automatic","ad_account_id":null}`,
		"null awareness goal":    `{"bidding_strategy":"automatic","awareness_goal":null}`,
		"no bidding strategy":    `{"objective":"traffic"}`,
		"null bidding strategy":  `{"bidding_strategy":null}`,
		"unknown strategy":       `{"bidding_strategy":"target_cost"}`,
		"unknown objective":      `{"bidding_strategy":"automatic","objective":"awareness"}`,
		"unknown key":            `{"bidding_strategy":"automatic","bid_amount":5}`,
		"ad account urn":         `{"bidding_strategy":"automatic","ad_account_id":"urn:li:sponsoredAccount:1"}`,
		"daily budget as string": `{"bidding_strategy":"automatic","daily_budget":"40"}`,
	} {
		if _, err := decodeLinkedInAudienceForecast(t, `{"geo_targets":["urn:li:geo:1"],`+forecastTargeting+`,"bid_pricing":`+pricing+`}`); err == nil {
			t.Errorf("%s: decoded; want a 400", name)
		}
	}
}
