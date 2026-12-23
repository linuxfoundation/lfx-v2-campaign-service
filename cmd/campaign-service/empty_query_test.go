// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	briefclient "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_briefs/client"
	connclient "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_connections/client"
	exploresvc "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_audience_builder"
	audiencesvc "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_audiences"
	briefsvc "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	connsvc "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	svc "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_svc"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
	goahttp "goa.design/goa/v3/http"
)

// An explicitly empty q on the audience list (#496) is refused by the REAL mux with the
// generated decoder's 400, naming q, exactly like a blank q; an omitted q is not a 400. Goa
// alone decodes `?q=` as absent, so without refuseEmptyQueryParam this returns the unfiltered
// list instead.
func TestAudiencesEmptyQIsRefusedByTheRealMux(t *testing.T) {
	mux, err := buildMux(context.Background(), &config.Config{},
		svc.NewEndpoints(service.NewCampaignService(nil)),
		connsvc.NewEndpoints(service.NewConnectionService(nil, nil)),
		briefsvc.NewEndpoints(service.NewBriefService(nil, nil, nil, nil)),
		audiencesvc.NewEndpoints(service.NewAudienceService(nil)),
		exploresvc.NewEndpoints(service.NewAudienceExploreService(nil)),
		nil, nil)
	if err != nil {
		t.Fatalf("buildMux: %v", err)
	}
	do := func(rawQuery string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/projects/cncf/google-ads/audiences?"+rawQuery, nil)
		req.Header.Set("Authorization", "Bearer test-token")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	for _, raw := range []string{"type=audience&q=", "q=&type=audience", "type=audience&q", "type=audience&q=%20", "type=audience&q=&q=kube"} {
		rec := do(raw)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("?%s: status = %d, want 400; body %s", raw, rec.Code, rec.Body.String())
			continue
		}
		var resp struct {
			Message string `json:"message"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || !strings.Contains(resp.Message, "q") {
			t.Errorf("?%s: 400 body %s does not name q (err %v)", raw, rec.Body.String(), err)
		}
	}
	for _, raw := range []string{"type=audience", "type=audience&q=kube"} {
		if rec := do(raw); rec.Code == http.StatusBadRequest {
			t.Errorf("?%s: status 400, want the request past the decoder; body %s", raw, rec.Body.String())
		}
	}
}

// The Meta custom-audience picker (#550) refuses an explicitly empty q the same way: the real mux
// answers 400 naming q, and an omitted or non-blank q gets past the decoder.
func TestMetaCustomAudiencesEmptyQIsRefusedByTheRealMux(t *testing.T) {
	mux, err := buildMux(context.Background(), &config.Config{},
		svc.NewEndpoints(service.NewCampaignService(nil)),
		connsvc.NewEndpoints(service.NewConnectionService(nil, nil)),
		briefsvc.NewEndpoints(service.NewBriefService(nil, nil, nil, nil)),
		audiencesvc.NewEndpoints(service.NewAudienceService(nil)),
		exploresvc.NewEndpoints(service.NewAudienceExploreService(nil)),
		nil, nil)
	if err != nil {
		t.Fatalf("buildMux: %v", err)
	}
	do := func(rawQuery string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/projects/cncf/meta-ads/custom-audiences?"+rawQuery, nil)
		req.Header.Set("Authorization", "Bearer test-token")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	for _, raw := range []string{"q=", "q", "q=%20", "q=&q=kube"} {
		rec := do(raw)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "q") {
			t.Errorf("?%s: status = %d, want a 400 naming q; body %s", raw, rec.Code, rec.Body.String())
		}
	}
	for _, raw := range []string{"", "q=kube"} {
		if rec := do(raw); rec.Code == http.StatusBadRequest {
			t.Errorf("?%s: status 400, want the request past the decoder; body %s", raw, rec.Body.String())
		}
	}
}

// The Reddit targeting search (#870) refuses an explicitly empty query, country or limit: the real
// mux answers the route's typed 400 naming the parameter, while omitting each one still gets past
// the decoder.
func TestRedditTargetingSearchEmptyParamsAreRefusedByTheRealMux(t *testing.T) {
	mux, err := buildMux(context.Background(), &config.Config{},
		svc.NewEndpoints(service.NewCampaignService(nil)),
		connsvc.NewEndpoints(service.NewConnectionService(nil, nil)),
		briefsvc.NewEndpoints(service.NewBriefService(nil, nil, nil, nil)),
		audiencesvc.NewEndpoints(service.NewAudienceService(nil)),
		exploresvc.NewEndpoints(service.NewAudienceExploreService(nil)),
		nil, nil)
	if err != nil {
		t.Fatalf("buildMux: %v", err)
	}
	do := func(rawQuery string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/projects/cncf/reddit-ads/targeting-search?"+rawQuery, nil)
		req.Header.Set("Authorization", "Bearer test-token")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	for raw, name := range map[string]string{
		"type=interest&query=":                "query",
		"type=interest&query":                 "query",
		"type=interest&query=&query=go":       "query",
		"type=location&country=":              "country",
		"type=location&country=&query=boston": "country",
		"type=interest&limit=":                "limit",
		"type=location&country=US&limit=":     "limit",
	} {
		rec := do(raw)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), name) {
			t.Errorf("?%s: status = %d, want a 400 naming %s; body %s", raw, rec.Code, name, rec.Body.String())
		}
		// The generated client reads it as the endpoint's typed BadRequestError, code included,
		// not as Goa's untyped validation body.
		_, err := connclient.DecodeSearchRedditAdsTargetingResponse(goahttp.ResponseDecoder, false)(rec.Result())
		var bad *connsvc.BadRequestError
		if !errors.As(err, &bad) || bad.Code != "400" || bad.Message != emptyQueryParamMessage(name) {
			t.Errorf("?%s: generated client decoded %T %v, want BadRequestError{400, %q}", raw, err, err, emptyQueryParamMessage(name))
		}
	}
	// An invalid escape is a 400 with fixed text, not a parameter silently dropped into an
	// unfiltered or default-limit search; the raw value is never echoed.
	for _, raw := range []string{"type=interest&query=%zz", "type=interest&query=go%zzlang", "type=interest&limit=%zz", "type=location&country=%zzUS"} {
		rec := do(raw)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), malformedQueryMessage) || strings.Contains(rec.Body.String(), "zz") {
			t.Errorf("?%s: status = %d, want a 400 with the fixed malformed-query text and no echo; body %s", raw, rec.Code, rec.Body.String())
		}
		// The generated client reads it as the endpoint's typed BadRequestError, code included.
		_, err := connclient.DecodeSearchRedditAdsTargetingResponse(goahttp.ResponseDecoder, false)(rec.Result())
		var bad *connsvc.BadRequestError
		if !errors.As(err, &bad) || bad.Code != "400" || bad.Message != malformedQueryMessage {
			t.Errorf("?%s: generated client decoded %T %v, want BadRequestError{400, %q}", raw, err, err, malformedQueryMessage)
		}
	}
	for _, raw := range []string{"type=interest", "type=interest&query=go&limit=5", "type=location&country=US", "type=location&country=us&query=boston", "type=interest&query=go%20lang"} {
		if rec := do(raw); rec.Code == http.StatusBadRequest {
			t.Errorf("?%s: status 400, want the request past the decoder; body %s", raw, rec.Body.String())
		}
	}
}

// #1003: the Meta audience read refuses a query string with an invalid escape as the route's typed
// 400, instead of dropping that `dimensions` value and reading other breakdowns than it was asked for;
// a valid query reaches the endpoint with exactly the dimensions it named.
func TestMetaAudienceMalformedQueryIsRefusedByTheRealMux(t *testing.T) {
	var got [][]string
	connEndpoints := connsvc.NewEndpoints(service.NewConnectionService(nil, nil))
	connEndpoints.GetMetaAdsAudience = func(_ context.Context, req any) (any, error) {
		got = append(got, req.(*connsvc.GetMetaAdsAudiencePayload).Dimensions)
		return nil, &connsvc.ConflictError{Code: "409", Message: "stub"}
	}
	mux, err := buildMux(context.Background(), &config.Config{},
		svc.NewEndpoints(service.NewCampaignService(nil)),
		connEndpoints,
		briefsvc.NewEndpoints(service.NewBriefService(nil, nil, nil, nil)),
		audiencesvc.NewEndpoints(service.NewAudienceService(nil)),
		exploresvc.NewEndpoints(service.NewAudienceExploreService(nil)),
		nil, nil)
	if err != nil {
		t.Fatalf("buildMux: %v", err)
	}
	do := func(rawQuery string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/projects/cncf/meta-ads/audience?"+rawQuery, nil)
		req.Header.Set("Authorization", "Bearer test-token")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	for _, raw := range []string{"dimensions=%zz", "dimensions=country&dimensions=%zz"} {
		rec := do(raw)
		_, err := connclient.DecodeGetMetaAdsAudienceResponse(goahttp.ResponseDecoder, false)(rec.Result())
		var bad *connsvc.BadRequestError
		if rec.Code != http.StatusBadRequest || !errors.As(err, &bad) || bad.Code != "400" || bad.Message != malformedQueryMessage {
			t.Errorf("?%s: status %d, decoded %T %v; want BadRequestError{400, %q}", raw, rec.Code, err, err, malformedQueryMessage)
		}
	}
	if len(got) != 0 {
		t.Errorf("a refused query reached the endpoint: %v", got)
	}
	for raw, want := range map[string]string{"": "", "dimensions=country&dimensions=hour": "country,hour"} {
		got = nil
		if rec := do(raw); rec.Code != http.StatusConflict || len(got) != 1 || strings.Join(got[0], ",") != want {
			t.Errorf("?%s: status %d, dimensions %v; want the stub's 409 with %q", raw, rec.Code, got, want)
		}
	}
}

// #984: the LinkedIn creative, conversion and daily reads refuse an explicitly empty start_date or
// end_date, an invalid escape and a date that is not a calendar day, with the route's typed 400,
// instead of reading the trailing days; a valid query reaches the endpoint with exactly the dates
// and days it named.
func TestLinkedInReadRangeBlankDatesAreRefusedByTheRealMux(t *testing.T) {
	type seen struct {
		start, end *string
		days       *int
	}
	var got []seen
	briefEndpoints := briefsvc.NewEndpoints(service.NewBriefService(nil, nil, nil, nil))
	briefEndpoints.GetCampaignCreativePerformance = func(_ context.Context, req any) (any, error) {
		p := req.(*briefsvc.GetCampaignCreativePerformancePayload)
		got = append(got, seen{p.StartDate, p.EndDate, p.Days})
		return nil, &briefsvc.ConflictError{Code: "409", Message: "stub"}
	}
	briefEndpoints.GetCampaignConversionPerformance = func(_ context.Context, req any) (any, error) {
		p := req.(*briefsvc.GetCampaignConversionPerformancePayload)
		got = append(got, seen{p.StartDate, p.EndDate, p.Days})
		return nil, &briefsvc.ConflictError{Code: "409", Message: "stub"}
	}
	briefEndpoints.GetCampaignDailyPerformance = func(_ context.Context, req any) (any, error) {
		p := req.(*briefsvc.GetCampaignDailyPerformancePayload)
		got = append(got, seen{p.StartDate, p.EndDate, p.Days})
		return nil, &briefsvc.ConflictError{Code: "409", Message: "stub"}
	}
	mux, err := buildMux(context.Background(), &config.Config{},
		svc.NewEndpoints(service.NewCampaignService(nil)),
		connsvc.NewEndpoints(service.NewConnectionService(nil, nil)),
		briefEndpoints,
		audiencesvc.NewEndpoints(service.NewAudienceService(nil)),
		exploresvc.NewEndpoints(service.NewAudienceExploreService(nil)),
		nil, nil)
	if err != nil {
		t.Fatalf("buildMux: %v", err)
	}
	str := func(p *string) string {
		if p == nil {
			return "<nil>"
		}
		return *p
	}
	num := func(p *int) string {
		if p == nil {
			return "<nil>"
		}
		return fmt.Sprint(*p)
	}
	for _, tc := range []struct {
		path   string
		decode func(*http.Response) (any, error)
	}{
		{"creative-performance", briefclient.DecodeGetCampaignCreativePerformanceResponse(goahttp.ResponseDecoder, false)},
		{"conversion-performance", briefclient.DecodeGetCampaignConversionPerformanceResponse(goahttp.ResponseDecoder, false)},
		{"daily-performance", briefclient.DecodeGetCampaignDailyPerformanceResponse(goahttp.ResponseDecoder, false)},
	} {
		do := func(rawQuery string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodGet, "/projects/cncf/briefs/6f9619ff-8b86-d011-b42d-00c04fc964ff/campaigns/6f9619ff-8b86-d011-b42d-00c04fc964fe/"+tc.path+"?"+rawQuery, nil)
			req.Header.Set("Authorization", "Bearer test-token")
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			return rec
		}
		got = nil
		for raw, want := range map[string]string{
			"start_date=&end_date=":                                         emptyQueryParamMessage("start_date"),
			"start_date=2026-11-01&end_date=":                               emptyQueryParamMessage("end_date"),
			"end_date":                                                      emptyQueryParamMessage("end_date"),
			"start_date=2026-11-01%zz":                                      malformedQueryMessage,
			"start_date=2026-13-01&end_date=2026-12-01":                     "start_date must be a calendar date, YYYY-MM-DD",
			"start_date=2026-11-01&end_date=2026-11-31":                     "end_date must be a calendar date, YYYY-MM-DD",
			"start_date=not-a-date&end_date=2026-12-01":                     "start_date must be a calendar date, YYYY-MM-DD",
			"start_date=2026-11-01&start_date=&end_date=2026-11-30":         "start_date must be sent once",
			"start_date=2026-11-01&end_date=2026-11-30&end_date=2026-11-20": "end_date must be sent once",
		} {
			rec := do(raw)
			_, err := tc.decode(rec.Result())
			var bad *briefsvc.BadRequestError
			if rec.Code != http.StatusBadRequest || !errors.As(err, &bad) || bad.Code != "400" || bad.Message != want {
				t.Errorf("%s ?%s: status %d, decoded %T %v; want BadRequestError{400, %q}", tc.path, raw, rec.Code, err, err, want)
			}
			if strings.Contains(rec.Body.String(), "not-a-date") {
				t.Errorf("%s ?%s: the 400 echoes the input: %s", tc.path, raw, rec.Body.String())
			}
		}
		if len(got) != 0 {
			t.Errorf("%s: a refused query reached the endpoint: %+v", tc.path, got)
		}
		for raw, want := range map[string]string{
			"":        "<nil> <nil> <nil>",
			"days=30": "<nil> <nil> 30",
			"start_date=2026-11-01&end_date=2026-11-30": "2026-11-01 2026-11-30 <nil>",
		} {
			got = nil
			if rec := do(raw); rec.Code != http.StatusConflict || len(got) != 1 {
				t.Errorf("%s ?%s: status %d, endpoint calls %d; want the stub's 409 once", tc.path, raw, rec.Code, len(got))
				continue
			}
			if g := str(got[0].start) + " " + str(got[0].end) + " " + num(got[0].days); g != want {
				t.Errorf("%s ?%s: decoded %s, want %s", tc.path, raw, g, want)
			}
		}
	}
}
