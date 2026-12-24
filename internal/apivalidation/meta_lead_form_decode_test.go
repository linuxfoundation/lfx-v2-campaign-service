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
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	goahttp "goa.design/goa/v3/http"
)

// decodeMetaLeadForm runs a real create request through the generated HTTP decoder (#1149).
func decodeMetaLeadForm(t *testing.T, body map[string]any) (*conn.CreateMetaAdsLeadFormPayload, error) {
	t.Helper()
	mux := goahttp.NewMuxer()
	decode := connserver.DecodeCreateMetaAdsLeadFormRequest(mux, goahttp.RequestDecoder)
	var routed *http.Request
	connserver.MountCreateMetaAdsLeadFormHandler(mux, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { routed = r }))
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/projects/cncf/meta-ads/lead-form-creations", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	mux.ServeHTTP(httptest.NewRecorder(), req)
	if routed == nil {
		t.Fatal("create-meta-ads-lead-form was not routed")
	}
	return decode(routed)
}

func metaLeadFormBody(extra map[string]any) map[string]any {
	b := map[string]any{"name": "KubeCon CFP", "privacy_policy_url": "https://www.linuxfoundation.org/legal/privacy-policy",
		"questions": []map[string]any{{"predefined_field": "EMAIL"}}}
	for k, v := range extra {
		b[k] = v
	}
	return b
}

// The design's enums are exactly the values the meta package accepts.
func TestMetaLeadFormDecoder_MirrorsThePlatform(t *testing.T) {
	var bodies []map[string]any
	for _, f := range meta.LeadFormPredefinedFields {
		bodies = append(bodies, metaLeadFormBody(map[string]any{"questions": []map[string]any{{"predefined_field": f}}}))
	}
	for _, l := range meta.LeadFormLocales {
		bodies = append(bodies, metaLeadFormBody(map[string]any{"locale": l}))
	}
	for _, s := range meta.LeadFormIntroStyles {
		bodies = append(bodies, metaLeadFormBody(map[string]any{"intro": map[string]any{"title": "T", "style": s, "content": []string{"a"}}}))
	}
	for _, b := range meta.LeadFormThankYouButtons {
		bodies = append(bodies, metaLeadFormBody(map[string]any{"thank_you": map[string]any{"title": "T", "button_type": b}}))
	}
	for _, body := range bodies {
		if _, err := decodeMetaLeadForm(t, body); err != nil {
			t.Errorf("the decoder refuses %v, which the platform accepts: %v", body, err)
		}
	}
	// An omitted consent requirement is false.
	p, err := decodeMetaLeadForm(t, metaLeadFormBody(map[string]any{"disclaimer": map[string]any{"title": "T", "body": "B", "consents": []map[string]any{{"text": "C"}}}}))
	if err != nil || p.Disclaimer.Consents[0].Required {
		t.Errorf("consent = %+v, %v; want not required", p, err)
	}
}

func TestMetaLeadFormDecoder_RefusesWhatThePlatformWould(t *testing.T) {
	for name, extra := range map[string]map[string]any{
		"no questions":       {"questions": []map[string]any{}},
		"thirteen questions": {"questions": make([]map[string]any, meta.LeadFormQuestionsMax+1)},
		"unknown field":      {"questions": []map[string]any{{"predefined_field": "GENDER"}}},
		"unknown type":       {"questions": []map[string]any{{"type": "date", "label": "Q"}}},
		"sixteen options":    {"questions": []map[string]any{{"type": "multiple_choice", "label": "Q", "options": make([]string, meta.LeadFormOptionsMax+1)}}},
		"no privacy link":    {"privacy_policy_url": nil},
		"bad locale":         {"locale": "en_US"},
		"bad intro style":    {"intro": map[string]any{"title": "T", "style": "GRID", "content": []string{"a"}}},
		"six intro lines":    {"intro": map[string]any{"title": "T", "content": make([]string, meta.LeadFormIntroContentMax+1)}},
		"six consents":       {"disclaimer": map[string]any{"title": "T", "body": "B", "consents": make([]map[string]any, meta.LeadFormConsentsMax+1)}},
		"unknown button":     {"thank_you": map[string]any{"title": "T", "button_type": "CALL_BUSINESS"}},
		"no button type":     {"thank_you": map[string]any{"title": "T"}},
	} {
		if _, err := decodeMetaLeadForm(t, metaLeadFormBody(extra)); err == nil {
			t.Errorf("%s: the decoder accepted it", name)
		}
	}
}
