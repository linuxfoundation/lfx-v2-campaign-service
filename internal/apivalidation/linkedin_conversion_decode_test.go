// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package apivalidation

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	connserver "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_connections/server"
	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	goahttp "goa.design/goa/v3/http"
)

// decodeLinkedInConversion runs a real create request through the generated HTTP decoder (#1073).
func decodeLinkedInConversion(t *testing.T, body map[string]any) (*conn.CreateLinkedinAdsConversionRulePayload, error) {
	t.Helper()
	mux := goahttp.NewMuxer()
	decode := connserver.DecodeCreateLinkedinAdsConversionRuleRequest(mux, goahttp.RequestDecoder)
	var routed *http.Request
	connserver.MountCreateLinkedinAdsConversionRuleHandler(mux, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { routed = r }))
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/projects/cncf/linkedin-ads/conversion-rules", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	mux.ServeHTTP(httptest.NewRecorder(), req)
	if routed == nil {
		t.Fatal("create-linkedin-ads-conversion-rule was not routed")
	}
	return decode(routed)
}

func conversionBody(extra map[string]any) map[string]any {
	b := map[string]any{"name": "KubeCon NA registration", "type": "KEY_PAGE_VIEW", "value_type": "NO_VALUE"}
	for k, v := range extra {
		b[k] = v
	}
	return b
}

// The design's enums are exactly the values the linkedin package sends: every one decodes, and a
// rule with no url_match_rules (an event-specific rule) decodes too.
func TestLinkedInConversionDecoder_MirrorsThePlatform(t *testing.T) {
	try := func(field string, v any, extra map[string]any) {
		t.Helper()
		b := conversionBody(extra)
		b[field] = v
		if _, err := decodeLinkedInConversion(t, b); err != nil {
			t.Errorf("decoder refuses %s %v, which the platform sends: %v", field, v, err)
		}
	}
	if p, err := decodeLinkedInConversion(t, conversionBody(nil)); err != nil || p.URLMatchRules != nil {
		t.Errorf("a rule without url_match_rules: %+v, %v; want it decoded with none", p, err)
	}
	for _, v := range linkedin.ConversionRuleTypes {
		try("type", v, nil)
	}
	for _, v := range linkedin.ConversionAttributionTypes {
		try("attribution_type", v, nil)
	}
	for _, v := range linkedin.ConversionWindowDays {
		try("post_click_window_days", v, nil)
		try("view_through_window_days", v, nil)
	}
	for _, v := range linkedin.ConversionValueTypes {
		var extra map[string]any
		if v == "FIXED" {
			extra = map[string]any{"value": map[string]any{"amount": "1", "currency_code": "USD"}}
		}
		try("value_type", v, extra)
	}
	for _, v := range linkedin.ConversionMatchTypes {
		try("url_match_rules", [][]map[string]any{{{"match_type": v, "match_value": "example.org"}}}, nil)
	}
}

func TestLinkedInConversionDecoder_RefusesWhatThePlatformWould(t *testing.T) {
	for name, extra := range map[string]map[string]any{
		"unknown type":      {"type": "REGISTRATION"},
		"14-day window":     {"post_click_window_days": 14},
		"no value_type":     {"value_type": nil},
		"empty url group":   {"url_match_rules": [][]map[string]any{{}}},
		"eleven url rules":  {"url_match_rules": [][]map[string]any{elevenRules()}},
		"unknown matchType": {"url_match_rules": [][]map[string]any{{{"match_type": "REGEX", "match_value": "x"}}}},
	} {
		t.Run(name, func(t *testing.T) {
			b := conversionBody(nil)
			for k, v := range extra {
				if v == nil {
					delete(b, k)
				} else {
					b[k] = v
				}
			}
			if _, err := decodeLinkedInConversion(t, b); err == nil {
				t.Fatal("decoded, want a refusal")
			}
		})
	}
}

func elevenRules() []map[string]any {
	out := make([]map[string]any, 11)
	for i := range out {
		out[i] = map[string]any{"match_type": "CONTAINS", "match_value": "x"}
	}
	return out
}
