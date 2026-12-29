// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	exploresvc "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_audience_builder"
	audiencesvc "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_audiences"
	briefsvc "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	connsvc "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	svc "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_svc"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// With REDDIT_AUDIENCE_CREATE_ENABLED off, the REAL mux answers the retargeting audience create
// with the service's typed "not supported" 400 whatever the body holds: an empty body or an
// unknown type would otherwise be refused by the generated decoder's validation first (#947).
// With the flag on, the same bodies reach the decoder, which proves the gate is what answered.
func TestRedditAudienceCreateGatedBeforeDecodeByTheRealMux(t *testing.T) {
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
	do := func(body string) (int, string, string) {
		req := httptest.NewRequest(http.MethodPost, "/projects/cncf/reddit-ads/retargeting-audiences", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-token")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		var resp struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		return rec.Code, resp.Code, resp.Message
	}
	const notSupported = "audience create is not supported for this platform"
	bodies := []string{"", "{}", `{"name":"Visitors","type":"BOGUS","lookback_window_days":30}`}

	for _, flag := range []string{"", "TRUE"} {
		t.Setenv(constants.EnvRedditAudienceCreateEnabled, flag)
		for _, body := range bodies {
			status, code, msg := do(body)
			if status != http.StatusBadRequest || code != "400" || msg != notSupported {
				t.Errorf("flag %q, body %q: %d code=%q message=%q, want the typed 400 %q", flag, body, status, code, msg, notSupported)
			}
		}
	}

	t.Setenv(constants.EnvRedditAudienceCreateEnabled, "true")
	for _, body := range bodies[1:] {
		if status, _, msg := do(body); status != http.StatusBadRequest || msg == notSupported {
			t.Errorf("flag on, body %q: %d %q, want the decoder's validation 400", body, status, msg)
		}
	}
}

// The LinkedIn lead form create (#1067) is gated the same way: off, every body gets the typed 400;
// on, the same bodies reach the decoder.
func TestLinkedInLeadFormCreateGatedBeforeDecodeByTheRealMux(t *testing.T) {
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
	do := func(body string) (int, string) {
		req := httptest.NewRequest(http.MethodPost, "/projects/cncf/linkedin-ads/lead-form-drafts", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-token")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		var resp struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		return rec.Code, resp.Message
	}
	notSupported := connErrMessageOf(service.LinkedInLeadFormCreateDisabledError())
	bodies := []string{"", "{}", `{"name":"n","headline":"h","privacy_policy_url":"https://e.org","questions":[]}`}
	for _, flag := range []string{"", "TRUE"} {
		t.Setenv(constants.EnvLinkedInAdsLeadFormCreateEnabled, flag)
		for _, body := range bodies {
			if status, msg := do(body); status != http.StatusBadRequest || msg != notSupported {
				t.Errorf("flag %q, body %q: %d %q, want the typed 400 %q", flag, body, status, msg, notSupported)
			}
		}
	}
	t.Setenv(constants.EnvLinkedInAdsLeadFormCreateEnabled, "true")
	for _, body := range bodies[1:] {
		if status, msg := do(body); status != http.StatusBadRequest || msg == notSupported {
			t.Errorf("flag on, body %q: %d %q, want the decoder's validation 400", body, status, msg)
		}
	}
}

// The Meta Instant Form create (#1149) is gated the same way.
func TestMetaLeadFormCreateGatedBeforeDecodeByTheRealMux(t *testing.T) {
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
	do := func(body string) (int, string) {
		req := httptest.NewRequest(http.MethodPost, "/projects/cncf/meta-ads/lead-form-creations", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-token")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		var resp struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		return rec.Code, resp.Message
	}
	notSupported := connErrMessageOf(service.MetaLeadFormCreateDisabledError())
	bodies := []string{"", "{}", `{"name":"n","privacy_policy_url":"https://e.org","questions":[]}`}
	for _, flag := range []string{"", "TRUE"} {
		t.Setenv(constants.EnvMetaLeadFormCreateEnabled, flag)
		for _, body := range bodies {
			if status, msg := do(body); status != http.StatusBadRequest || msg != notSupported {
				t.Errorf("flag %q, body %q: %d %q, want the typed 400 %q", flag, body, status, msg, notSupported)
			}
		}
	}
	t.Setenv(constants.EnvMetaLeadFormCreateEnabled, "true")
	for _, body := range bodies[1:] {
		if status, msg := do(body); status != http.StatusBadRequest || msg == notSupported {
			t.Errorf("flag on, body %q: %d %q, want the decoder's validation 400", body, status, msg)
		}
	}
}

// The Meta custom audience create (#1207) is gated the same way.
func TestMetaAudienceCreateGatedBeforeDecodeByTheRealMux(t *testing.T) {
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
	do := func(body string) (int, string) {
		req := httptest.NewRequest(http.MethodPost, "/projects/cncf/meta-ads/custom-audience-creations", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-token")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		var resp struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		return rec.Code, resp.Message
	}
	notSupported := connErrMessageOf(service.MetaAudienceCreateDisabledError())
	bodies := []string{"", "{}", `{"name":"n","kind":"video"}`}
	for _, flag := range []string{"", "TRUE"} {
		t.Setenv(constants.EnvMetaAudienceCreateEnabled, flag)
		for _, body := range bodies {
			if status, msg := do(body); status != http.StatusBadRequest || msg != notSupported {
				t.Errorf("flag %q, body %q: %d %q, want the typed 400 %q", flag, body, status, msg, notSupported)
			}
		}
	}
	t.Setenv(constants.EnvMetaAudienceCreateEnabled, "true")
	for _, body := range bodies[1:] {
		if status, msg := do(body); status != http.StatusBadRequest || msg == notSupported {
			t.Errorf("flag on, body %q: %d %q, want the decoder's validation 400", body, status, msg)
		}
	}
}

// Sending Meta conversion events (#1211) is gated the same way.
func TestMetaConversionEventsGatedBeforeDecodeByTheRealMux(t *testing.T) {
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
	do := func(body string) (int, string) {
		req := httptest.NewRequest(http.MethodPost, "/projects/cncf/meta-ads/conversion-events", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-token")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		var resp struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		return rec.Code, resp.Message
	}
	notSupported := connErrMessageOf(service.MetaConversionEventsDisabledError())
	bodies := []string{"", "{}", `{"pixel_id":"55","consent_confirmed":true,"events":[]}`}
	for _, flag := range []string{"", "TRUE"} {
		t.Setenv(constants.EnvMetaConversionEventsEnabled, flag)
		for _, body := range bodies {
			if status, msg := do(body); status != http.StatusBadRequest || msg != notSupported {
				t.Errorf("flag %q, body %q: %d %q, want the typed 400 %q", flag, body, status, msg, notSupported)
			}
		}
	}
	t.Setenv(constants.EnvMetaConversionEventsEnabled, "true")
	for _, body := range bodies[1:] {
		if status, msg := do(body); status != http.StatusBadRequest || msg == notSupported {
			t.Errorf("flag on, body %q: %d %q, want the decoder's validation 400", body, status, msg)
		}
	}
	// A plain email address, as a value or as a key, is refused without being repeated in the answer.
	for _, extra := range []string{`"hashed_emails":["canary@example.org"]`, `"canary@example.org":1`, `"client_ip_address":"canary@example.org"`} {
		body := `{"pixel_id":"55","consent_confirmed":true,"events":[{"event_name":"Lead","event_id":"1","event_time":"2026-12-29T10:15:00Z",` +
			`"event_source_url":"https://example.org/","client_user_agent":"UA",` + extra + `}]}`
		if status, msg := do(body); status != http.StatusBadRequest || msg == "" || strings.Contains(msg, "canary") {
			t.Errorf("%s: %d %q, want a 400 that does not repeat the address", extra, status, msg)
		}
	}
}

// Sending Reddit conversion events (#1213) is gated the same way.
func TestRedditConversionEventsGatedBeforeDecodeByTheRealMux(t *testing.T) {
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
	do := func(body string) (int, string) {
		req := httptest.NewRequest(http.MethodPost, "/projects/cncf/reddit-ads/conversion-events", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-token")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		var resp struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		return rec.Code, resp.Message
	}
	notSupported := connErrMessageOf(service.RedditConversionEventsDisabledError())
	bodies := []string{"", "{}", `{"pixel_id":"55","consent_confirmed":true,"events":[]}`}
	for _, flag := range []string{"", "TRUE"} {
		t.Setenv(constants.EnvRedditConversionEventsEnabled, flag)
		for _, body := range bodies {
			if status, msg := do(body); status != http.StatusBadRequest || msg != notSupported {
				t.Errorf("flag %q, body %q: %d %q, want the typed 400 %q", flag, body, status, msg, notSupported)
			}
		}
	}
	t.Setenv(constants.EnvRedditConversionEventsEnabled, "true")
	for _, body := range bodies[1:] {
		if status, msg := do(body); status != http.StatusBadRequest || msg == notSupported {
			t.Errorf("flag on, body %q: %d %q, want the decoder's validation 400", body, status, msg)
		}
	}
	// A plain email address, as a value or as a key, is refused without being repeated in the answer.
	for _, extra := range []string{`"hashed_email":"canary@example.org"`, `"canary@example.org":1`, `"client_ip_address":"canary@example.org"`} {
		body := `{"pixel_id":"55","consent_confirmed":true,"events":[{"tracking_type":"LEAD","event_id":"1","event_time":"2026-12-29T10:15:00Z",` +
			`"event_source_url":"https://example.org/","client_user_agent":"UA",` + extra + `}]}`
		if status, msg := do(body); status != http.StatusBadRequest || msg == "" || strings.Contains(msg, "canary") {
			t.Errorf("%s: %d %q, want a 400 that does not repeat the address", extra, status, msg)
		}
	}
}

// Both Reddit customer list routes (#1214) are gated the same way, by one flag.
func TestRedditCustomerListsGatedBeforeDecodeByTheRealMux(t *testing.T) {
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
	do := func(path, body string) (int, string) {
		req := httptest.NewRequest(http.MethodPost, "/projects/cncf/reddit-ads/"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-token")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		var resp struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		return rec.Code, resp.Message
	}
	notSupported := connErrMessageOf(service.RedditCustomerListsDisabledError())
	// Each last body would pass the decoder, so only the gate can refuse it.
	paths := map[string]string{
		"customer-lists":        `{"name":"KubeCon"}`,
		"customer-list-changes": `{"audience_id":"5","action":"REMOVE","hashed_emails":["` + strings.Repeat("ab", 32) + `"]}`,
	}
	for path, valid := range paths {
		for _, flag := range []string{"", "TRUE"} {
			t.Setenv(constants.EnvRedditCustomerListsEnabled, flag)
			for _, body := range []string{"", "{}", valid} {
				if status, msg := do(path, body); status != http.StatusBadRequest || msg != notSupported {
					t.Errorf("%s, flag %q, body %q: %d %q, want the typed 400 %q", path, flag, body, status, msg, notSupported)
				}
			}
		}
		t.Setenv(constants.EnvRedditCustomerListsEnabled, "true")
		if status, msg := do(path, "{}"); status != http.StatusBadRequest || msg == notSupported {
			t.Errorf("%s, flag on: %d %q, want the decoder's validation 400", path, status, msg)
		}
	}
	// A plain email address, as a value or as a key, is refused without being repeated in the answer.
	for _, extra := range []string{`"hashed_emails":["canary@example.org"]`, `"hashed_emails":["` + strings.Repeat("ab", 32) + `"],"canary@example.org":1`} {
		if status, msg := do("customer-list-changes", `{"audience_id":"5","action":"REMOVE",`+extra+`}`); status != http.StatusBadRequest || msg == "" || strings.Contains(msg, "canary") {
			t.Errorf("%s: %d %q, want a 400 that does not repeat the address", extra, status, msg)
		}
	}
}

// TestLinkedInConversionCreateGatedBeforeDecodeByTheRealMux pins the same gate for the
// conversion rule create (#1073).
func TestLinkedInConversionCreateGatedBeforeDecodeByTheRealMux(t *testing.T) {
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
	do := func(body string) (int, string) {
		req := httptest.NewRequest(http.MethodPost, "/projects/cncf/linkedin-ads/conversion-rules", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-token")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		var resp struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		return rec.Code, resp.Message
	}
	notSupported := connErrMessageOf(service.LinkedInConversionCreateDisabledError())
	bodies := []string{"", "{}", `{"name":"n","type":"LEAD","value_type":"NO_VALUE","post_click_window_days":14}`}
	for _, flag := range []string{"", "TRUE"} {
		t.Setenv(constants.EnvLinkedInAdsConversionCreateEnabled, flag)
		for _, body := range bodies {
			if status, msg := do(body); status != http.StatusBadRequest || msg != notSupported {
				t.Errorf("flag %q, body %q: %d %q, want the typed 400 %q", flag, body, status, msg, notSupported)
			}
		}
	}
	t.Setenv(constants.EnvLinkedInAdsConversionCreateEnabled, "true")
	for _, body := range bodies[1:] {
		if status, msg := do(body); status != http.StatusBadRequest || msg == notSupported {
			t.Errorf("flag on, body %q: %d %q, want the decoder's validation 400", body, status, msg)
		}
	}
}

// TestLinkedInCreatesRefuseAnAccountTheDecoderWouldDrop pins that, with each flag on, an
// account_id the decoder would read as omitted (an invalid escape, or an empty value) is the
// route's typed 400 and never reaches the create, so nothing is written on the default account.
func TestLinkedInCreatesRefuseAnAccountTheDecoderWouldDrop(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsLeadFormCreateEnabled, "true")
	t.Setenv(constants.EnvLinkedInAdsConversionCreateEnabled, "true")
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
	bodies := map[string]string{
		"/projects/cncf/linkedin-ads/lead-form-drafts": `{"name":"n","headline":"h","privacy_policy_url":"https://e.org/p","questions":[{"predefined_field":"EMAIL","question":"Email"}]}`,
		"/projects/cncf/linkedin-ads/conversion-rules": `{"name":"n","type":"LEAD","value_type":"NO_VALUE"}`,
	}
	for path, body := range bodies {
		for query, want := range map[string]string{
			"account_id=512345678%zz":    malformedQueryMessage,
			"account_id=":                emptyQueryParamMessage("account_id"),
			"account_id&x=1":             emptyQueryParamMessage("account_id"),
			"x=%zz&account_id=512345678": malformedQueryMessage,
		} {
			req := httptest.NewRequest(http.MethodPost, path+"?"+query, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer test-token")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			var resp struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &resp)
			if rec.Code != http.StatusBadRequest || resp.Code != "400" || resp.Message != want {
				t.Errorf("%s?%s: %d %+v, want the typed 400 %q", path, query, rec.Code, resp, want)
			}
		}
	}
}

// connErrMessageOf is a connections BadRequestError's message.
func connErrMessageOf(err error) string {
	if br, ok := err.(*connsvc.BadRequestError); ok {
		return br.Message
	}
	return ""
}
