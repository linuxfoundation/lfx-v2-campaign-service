// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package apivalidation

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	connserver "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_connections/server"
	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/middleware"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	goahttp "goa.design/goa/v3/http"
)

// decodeMetaLeadForm runs a real create request through the generated HTTP decoder (#1149).
func decodeMetaLeadForm(t *testing.T, body map[string]any) (*conn.CreateMetaAdsLeadFormPayload, error) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return decodeRawMetaLeadForm(t, string(raw))
}

func decodeRawMetaLeadForm(t *testing.T, raw string) (*conn.CreateMetaAdsLeadFormPayload, error) {
	t.Helper()
	mux := goahttp.NewMuxer()
	decode := connserver.DecodeCreateMetaAdsLeadFormRequest(mux, middleware.ConnectionRequestDecoder)
	var routed *http.Request
	connserver.MountCreateMetaAdsLeadFormHandler(mux, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { routed = r }))
	req := httptest.NewRequest(http.MethodPost, "/projects/cncf/meta-ads/lead-form-creations", strings.NewReader(raw))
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

// A form can never be edited, so a key the decoder would drop, or a null it would read as omitted,
// is refused instead of publishing a form without it.
func TestMetaLeadFormDecoder_DropsNothing(t *testing.T) {
	const base = `{"name":"N","privacy_policy_url":"https://example.org/p","questions":[{"predefined_field":"EMAIL"}]`
	const consent = `,"disclaimer":{"title":"T","body":"B","consents":[{"text":"C"%s}]}}`
	if p, err := decodeRawMetaLeadForm(t, base+fmt.Sprintf(consent, `,"required":true`)); err != nil || !p.Disclaimer.Consents[0].Required {
		t.Fatalf("a valid form: %+v, %v", p, err)
	}
	for name, body := range map[string]string{
		"misspelled disclaimer": base + `,"disclamer":{"title":"T","body":"B"}}`,
		"misspelled consents":   base + `,"disclaimer":{"title":"T","body":"B","consent":[{"text":"C"}]}}`,
		"misspelled required":   base + fmt.Sprintf(consent, `,"requird":true`),
		"null required":         base + fmt.Sprintf(consent, `,"required":null`),
		"null consents":         base + `,"disclaimer":{"title":"T","body":"B","consents":null}}`,
		"null disclaimer":       base + `,"disclaimer":null}`,
		"repeated disclaimer":   base + `,"disclaimer":{"title":"T","body":"B"},"disclaimer":{"title":"T","body":"X"}}`,
	} {
		if _, err := decodeRawMetaLeadForm(t, body); err == nil {
			t.Errorf("%s: the decoder accepted it", name)
		}
	}
}
