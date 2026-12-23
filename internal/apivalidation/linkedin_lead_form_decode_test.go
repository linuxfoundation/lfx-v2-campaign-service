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

// decodeLinkedInLeadForm runs a real create request through the generated HTTP decoder (#1067).
func decodeLinkedInLeadForm(t *testing.T, body map[string]any) (*conn.CreateLinkedinAdsLeadFormPayload, error) {
	t.Helper()
	mux := goahttp.NewMuxer()
	decode := connserver.DecodeCreateLinkedinAdsLeadFormRequest(mux, goahttp.RequestDecoder)
	var routed *http.Request
	connserver.MountCreateLinkedinAdsLeadFormHandler(mux, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { routed = r }))
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/projects/cncf/linkedin-ads/lead-form-drafts", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	mux.ServeHTTP(httptest.NewRecorder(), req)
	if routed == nil {
		t.Fatal("create-linkedin-ads-lead-form was not routed")
	}
	return decode(routed)
}

func leadFormBody(questions []map[string]any, extra map[string]any) map[string]any {
	b := map[string]any{"name": "KubeCon CFP", "headline": "Hear when the CFP opens",
		"privacy_policy_url": "https://www.linuxfoundation.org/legal/privacy-policy", "questions": questions}
	for k, v := range extra {
		b[k] = v
	}
	return b
}

// The design's enums are exactly the values the linkedin package sends: every predefined field and
// thank-you button decodes, and a decoded form reaches the platform's rules intact.
func TestLinkedInLeadFormDecoder_MirrorsThePlatform(t *testing.T) {
	for _, f := range linkedin.LeadFormPredefinedFields {
		if _, err := decodeLinkedInLeadForm(t, leadFormBody([]map[string]any{{"predefined_field": f, "question": "Q"}}, nil)); err != nil {
			t.Errorf("decoder refuses predefined_field %s, which the platform sends: %v", f, err)
		}
	}
	for _, cta := range linkedin.LeadFormThankYouCallToActions {
		p, err := decodeLinkedInLeadForm(t, leadFormBody([]map[string]any{{"type": "multiple_choice", "question": "Coming?", "options": []string{"Yes", "No"}}},
			map[string]any{"thank_you": map[string]any{"message": "Thanks", "landing_page_url": "https://example.org", "call_to_action": cta}}))
		if err != nil {
			t.Fatalf("decoder refuses call_to_action %s: %v", cta, err)
		}
		q := p.Questions[0]
		if _, err := linkedin.NormalizeLeadFormDraft(linkedin.LeadFormDraft{Name: p.Name, Headline: p.Headline, PrivacyPolicyURL: p.PrivacyPolicyURL,
			Questions: []linkedin.LeadFormQuestion{{Type: *q.Type, Question: q.Question, Options: q.Options}},
			ThankYou:  &linkedin.LeadFormThankYou{Message: p.ThankYou.Message, LandingPageURL: p.ThankYou.LandingPageURL, CallToAction: *p.ThankYou.CallToAction}}); err != nil {
			t.Errorf("a decoded form the platform refuses: %v", err)
		}
	}
}

func TestLinkedInLeadFormDecoder_RefusesWhatThePlatformWould(t *testing.T) {
	q := []map[string]any{{"predefined_field": "EMAIL", "question": "Email"}}
	thirteen := make([]map[string]any, 13)
	for i := range thirteen {
		thirteen[i] = map[string]any{"predefined_field": linkedin.LeadFormPredefinedFields[i], "question": "Q"}
	}
	for name, body := range map[string]map[string]any{
		"no questions":         leadFormBody(nil, nil),
		"thirteen questions":   leadFormBody(thirteen, nil),
		"unknown field":        leadFormBody([]map[string]any{{"predefined_field": "SALARY", "question": "Q"}}, nil),
		"unknown type":         leadFormBody([]map[string]any{{"type": "date", "question": "Q"}}, nil),
		"response length 301":  leadFormBody([]map[string]any{{"type": "text", "question": "Q", "max_response_length": 301}}, nil),
		"unknown thank-you":    leadFormBody(q, map[string]any{"thank_you": map[string]any{"message": "m", "landing_page_url": "https://e.org", "call_to_action": "DOWNLOAD_NoW"}}),
		"no privacy link":      {"name": "n", "headline": "h", "questions": q},
		"bad locale":           leadFormBody(q, map[string]any{"locale": "en-US"}),
		"six consents":         leadFormBody(q, map[string]any{"consents": make([]map[string]any, 6)}),
		"21 hidden fields":     leadFormBody(q, map[string]any{"hidden_fields": make([]map[string]any, 21)}),
		"thank-you no message": leadFormBody(q, map[string]any{"thank_you": map[string]any{"landing_page_url": "https://e.org"}}),
	} {
		if _, err := decodeLinkedInLeadForm(t, body); err == nil {
			t.Errorf("%s: the decoder accepted %v", name, body)
		}
	}
}
