// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// mockMetaLeadFormCreator answers with res and err, or through client when it is set.
type mockMetaLeadFormCreator struct {
	client *meta.Client
	res    *model.MetaLeadFormCreated
	err    error
	calls  int
	got    meta.LeadFormSpec
}

func (m *mockMetaLeadFormCreator) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, nil
}

func (m *mockMetaLeadFormCreator) CreateMetaLeadForm(ctx context.Context, _ string, _ model.Provider, f meta.LeadFormSpec) (*model.MetaLeadFormCreated, bool, error) {
	m.calls++
	m.got = f
	if m.client != nil {
		c, err := m.client.CreateLeadForm(ctx, f)
		if err != nil {
			return nil, true, err
		}
		return &model.MetaLeadFormCreated{PageID: "987", ID: c.ID, Name: c.Name}, true, nil
	}
	return m.res, true, m.err
}

func metaLeadFormPayload() *conn.CreateMetaAdsLeadFormPayload {
	return &conn.CreateMetaAdsLeadFormPayload{ProjectID: "cncf", Name: "KubeCon CFP",
		PrivacyPolicyURL: "https://www.linuxfoundation.org/legal/privacy-policy",
		Questions:        []*conn.MetaAdsLeadFormQuestion{{PredefinedField: strPtr("EMAIL")}}}
}

func metaLeadFormService(d PlatformDispatcher, ops MarketingOpsChecker) *ConnectionService {
	svc := metaLookupService(d)
	svc.SetPlatformActionRepo(&fakePlatformActions{})
	if ops != nil {
		svc.SetMarketingOpsChecker(ops)
	}
	return svc
}

// Every payload field reaches the platform's form, and the created form is mapped back.
func TestCreateMetaAdsLeadForm_MapsEveryField(t *testing.T) {
	t.Setenv(constants.EnvMetaLeadFormCreateEnabled, "true")
	d := &mockMetaLeadFormCreator{res: &model.MetaLeadFormCreated{PageID: "987", ID: "67", Name: "KubeCon CFP"}}
	p := metaLeadFormPayload()
	p.Locale, p.PrivacyPolicyLinkText, p.FollowUpURL, p.OptimizedForQuality = strPtr("FR_FR"), strPtr("Policy"), strPtr("https://example.org/f"), true
	p.Questions = append(p.Questions, &conn.MetaAdsLeadFormQuestion{Type: strPtr("multiple_choice"), Label: strPtr("Coming?"), Options: []string{"Yes", "No"}})
	p.Intro = &conn.MetaAdsLeadFormIntro{Title: "T", Style: strPtr("LIST_STYLE"), Content: []string{"a"}, ButtonText: strPtr("Go")}
	p.Disclaimer = &conn.MetaAdsLeadFormDisclaimer{Title: "D", Body: "B", Consents: []*conn.MetaAdsLeadFormConsent{{Text: "C", Required: true}}}
	p.ThankYou = &conn.MetaAdsLeadFormThankYou{Title: "Y", Message: strPtr("M"), ButtonType: "VIEW_WEBSITE", ButtonText: strPtr("See"), WebsiteURL: strPtr("https://example.org")}
	res, err := metaLeadFormService(d, &fakeMarketingOps{allow: true}).CreateMetaAdsLeadForm(opsActor, p)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if *res != (conn.MetaAdsLeadFormCreated{PageID: "987", ID: "67", Name: "KubeCon CFP"}) {
		t.Errorf("res = %+v", res)
	}
	got, _ := json.Marshal(d.got)
	const want = `{"Name":"KubeCon CFP","Locale":"FR_FR","PrivacyPolicyURL":"https://www.linuxfoundation.org/legal/privacy-policy","PrivacyPolicyText":"Policy",` +
		`"Questions":[{"PredefinedField":"EMAIL","Type":"","Label":"","Options":null},{"PredefinedField":"","Type":"multiple_choice","Label":"Coming?","Options":["Yes","No"]}],` +
		`"Intro":{"Title":"T","Style":"LIST_STYLE","Content":["a"],"ButtonText":"Go"},` +
		`"Disclaimer":{"Title":"D","Body":"B","Consents":[{"Text":"C","Required":true}]},` +
		`"ThankYou":{"Title":"Y","Message":"M","ButtonType":"VIEW_WEBSITE","ButtonText":"See","WebsiteURL":"https://example.org"},` +
		`"FollowUpURL":"https://example.org/f","OptimizedForQuality":true}`
	if string(got) != want || d.calls != 1 {
		t.Errorf("calls %d, form =\n%s\nwant\n%s", d.calls, got, want)
	}
}

// The scope, the flag, the role and the form are each checked before the dispatcher, and the role
// before the form.
func TestCreateMetaAdsLeadForm_RefusedBeforeTheDispatcher(t *testing.T) {
	allow := &fakeMarketingOps{allow: true}
	noPrivacy := func(p *conn.CreateMetaAdsLeadFormPayload) { p.PrivacyPolicyURL = "" }
	for name, tc := range map[string]struct {
		flag string
		ops  MarketingOpsChecker
		ctx  context.Context
		mut  func(*conn.CreateMetaAdsLeadFormPayload)
		want string
	}{
		"flag off":         {flag: "", ops: allow, ctx: opsActor, want: "400"},
		"flag typo":        {flag: "TRUE", ops: allow, ctx: opsActor, want: "400"},
		"not ops":          {flag: "true", ops: &fakeMarketingOps{}, ctx: opsActor, want: "403"},
		"not ops, invalid": {flag: "true", ops: &fakeMarketingOps{}, ctx: opsActor, mut: noPrivacy, want: "403"},
		"check failed":     {flag: "true", ops: &fakeMarketingOps{err: errors.New("nats down")}, ctx: opsActor, want: "503"},
		"no checker":       {flag: "true", ctx: opsActor, want: "503"},
		"no actor":         {flag: "true", ops: allow, ctx: context.Background(), want: "503"},
		"no privacy link":  {flag: "true", ops: allow, ctx: opsActor, mut: noPrivacy, want: "400"},
		"null question": {flag: "true", ops: allow, ctx: opsActor, want: "400",
			mut: func(p *conn.CreateMetaAdsLeadFormPayload) { p.Questions = append(p.Questions, nil) }},
		"null consent": {flag: "true", ops: allow, ctx: opsActor, want: "400", mut: func(p *conn.CreateMetaAdsLeadFormPayload) {
			p.Disclaimer = &conn.MetaAdsLeadFormDisclaimer{Title: "T", Body: "B", Consents: []*conn.MetaAdsLeadFormConsent{nil}}
		}},
		"reserved scope": {flag: "true", ops: allow, ctx: opsActor, want: "404",
			mut: func(p *conn.CreateMetaAdsLeadFormPayload) { p.ProjectID = model.SystemProjectID }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(constants.EnvMetaLeadFormCreateEnabled, tc.flag)
			d := &mockMetaLeadFormCreator{}
			p := metaLeadFormPayload()
			if tc.mut != nil {
				tc.mut(p)
			}
			_, err := metaLeadFormService(d, tc.ops).CreateMetaAdsLeadForm(tc.ctx, p)
			got := errCode(err)
			var forbidden *conn.ForbiddenError
			if errors.As(err, &forbidden) {
				got = forbidden.Code
			}
			if got != tc.want || d.calls != 0 {
				t.Fatalf("err = %T %v (calls %d), want %s and no dispatch", err, err, d.calls, tc.want)
			}
		})
	}
}

// An optional text sent as "" is refused by name, never dropped as if it had been omitted.
func TestCreateMetaAdsLeadForm_BlankOptionalTextIsRefused(t *testing.T) {
	t.Setenv(constants.EnvMetaLeadFormCreateEnabled, "true")
	blank := strPtr("")
	for field, mut := range map[string]func(*conn.CreateMetaAdsLeadFormPayload){
		"locale":                   func(p *conn.CreateMetaAdsLeadFormPayload) { p.Locale = blank },
		"privacy_policy_link_text": func(p *conn.CreateMetaAdsLeadFormPayload) { p.PrivacyPolicyLinkText = blank },
		"follow_up_url":            func(p *conn.CreateMetaAdsLeadFormPayload) { p.FollowUpURL = blank },
		"questions[0].label":       func(p *conn.CreateMetaAdsLeadFormPayload) { p.Questions[0].Label = blank },
		"intro.button_text": func(p *conn.CreateMetaAdsLeadFormPayload) {
			p.Intro = &conn.MetaAdsLeadFormIntro{Title: "T", Content: []string{"a"}, ButtonText: blank}
		},
		"thank_you.message": func(p *conn.CreateMetaAdsLeadFormPayload) {
			p.ThankYou = &conn.MetaAdsLeadFormThankYou{Title: "Y", ButtonType: "NONE", Message: blank}
		},
		"thank_you.button_text": func(p *conn.CreateMetaAdsLeadFormPayload) {
			p.ThankYou = &conn.MetaAdsLeadFormThankYou{Title: "Y", ButtonType: "NONE", ButtonText: blank}
		},
		"thank_you.website_url": func(p *conn.CreateMetaAdsLeadFormPayload) {
			p.ThankYou = &conn.MetaAdsLeadFormThankYou{Title: "Y", ButtonType: "NONE", WebsiteURL: blank}
		},
	} {
		t.Run(field, func(t *testing.T) {
			d := &mockMetaLeadFormCreator{res: &model.MetaLeadFormCreated{PageID: "987", ID: "67", Name: "KubeCon CFP"}}
			p := metaLeadFormPayload()
			mut(p)
			_, err := metaLeadFormService(d, &fakeMarketingOps{allow: true}).CreateMetaAdsLeadForm(opsActor, p)
			var bad *conn.BadRequestError
			if !errors.As(err, &bad) || !strings.Contains(bad.Message, field+" must not be blank") || d.calls != 0 {
				t.Fatalf("err = %v after %d dispatcher calls, want a 400 naming %s", err, d.calls, field)
			}
		})
	}
}

func TestCreateMetaAdsLeadForm_ErrorMapping(t *testing.T) {
	t.Setenv(constants.EnvMetaLeadFormCreateEnabled, "true")
	for _, tc := range []struct {
		name     string
		err      error
		code     string
		contains string
	}{
		{"unconfirmed", audienceUnconfirmedErr{}, "503", "may have been created; check list-meta-lead-forms"},
		{"refused", &meta.APIError{StatusCode: 400, Code: 100, ErrorSubcode: 33, Message: "secret text"}, "400", "meta refused the lead form (HTTP 400, code 100, subcode 33); no form was created"},
		{"after the page read", domain.PreflightRefusalf("the Page has not accepted the terms"), "400", "the Page has not accepted the terms"},
		{"page read refused", &meta.LeadFormNotCreatedError{Definite: true}, "400", "check the connection's access"},
		{"page read failed", &meta.LeadFormNotCreatedError{}, "503", "retry"},
		{"invalid form", fmt.Errorf("%w: name must be shorter", meta.ErrLeadFormInvalid), "400", "the lead form is not valid: name must be shorter"},
		{"no connection", domain.ErrNotFound, "404", "no meta ads connection"},
		{"no result", nil, "503", "could not be completed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := metaLeadFormService(&mockMetaLeadFormCreator{err: tc.err}, &fakeMarketingOps{allow: true}).CreateMetaAdsLeadForm(opsActor, metaLeadFormPayload())
			msg := connErrMessage(err)
			if errCode(err) != tc.code || !strings.Contains(msg, tc.contains) || strings.Contains(msg, "secret") {
				t.Fatalf("err = %T %q, want %s containing %q", err, msg, tc.code, tc.contains)
			}
		})
	}
}

// A refusal after the Page read is recorded as an answered call, a failed create as a failure.
func TestCreateMetaLeadForm_RecordsTheOutcome(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"refused after the read": {domain.PreflightRefusalf("the Page has not accepted the terms"), callOutcomeOK},
		"failed":                 {errors.New("boom"), callOutcomeError},
	} {
		t.Run(name, func(t *testing.T) {
			rec := &recordingMetrics{}
			o := &Orchestrator{dispatchers: map[model.Provider]PlatformDispatcher{model.ProviderMetaAds: &mockMetaLeadFormCreator{err: tc.err}}}
			o.SetMetrics(rec)
			if _, err := o.CreateMetaLeadForm(context.Background(), "cncf", model.ProviderMetaAds, meta.LeadFormSpec{}); !errors.Is(err, tc.err) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			calls := rec.upstreamCalls()
			if len(calls) != 1 || calls[0].operation != opCreateMetaLeadForm || calls[0].outcome != tc.want {
				t.Errorf("recorded %+v, want one %s call with outcome %s", calls, opCreateMetaLeadForm, tc.want)
			}
		})
	}
}

// Through the real client, neither token reaches a log line or the answer, on success or on any
// failure that echoes them.
func TestCreateMetaAdsLeadForm_NoTokenInLogsOrAnswers(t *testing.T) {
	t.Setenv(constants.EnvMetaLeadFormCreateEnabled, "true")
	const page = `{"id":"987","access_token":"pageCANARYtoken"}`
	const echo = `{"error":{"message":"pageCANARYtoken userCANARYtoken","type":"pageCANARYtoken","fbtrace_id":"pageCANARYtoken","code":%d}}`
	for _, tc := range []struct {
		name       string
		getStatus  int
		page       string
		postStatus int
		post       string
		want       string
	}{
		{"created", 200, page, 200, `{"id":"5"}`, ""},
		{"refused", 200, page, 400, fmt.Sprintf(echo, 100), "400"},
		{"unconfirmed", 200, page, 500, fmt.Sprintf(echo, 2), "503"},
		{"unusable id", 200, page, 200, `{"id":"pageCANARYtoken"}`, "503"},
		{"page read refused", 400, fmt.Sprintf(echo, 190), 200, "", "400"},
		{"page read undecodable", 200, `{"id":"987","access_token":["pageCANARYtoken"]}`, 200, "", "503"},
		{"another page", 200, `{"id":"1","access_token":"pageCANARYtoken"}`, 200, "", "400"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
			t.Cleanup(func() { slog.SetDefault(prev) })
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				status, body := tc.getStatus, tc.page
				if r.Method == http.MethodPost {
					status, body = tc.postStatus, tc.post
				}
				w.WriteHeader(status)
				_, _ = io.WriteString(w, body)
			}))
			defer srv.Close()
			d := &mockMetaLeadFormCreator{client: meta.NewClient(meta.Credentials{AccessToken: "userCANARYtoken"}, meta.AccountConfig{PageID: "987"}, meta.WithBaseURL(srv.URL))}
			res, err := metaLeadFormService(d, &fakeMarketingOps{allow: true}).CreateMetaAdsLeadForm(opsActor, metaLeadFormPayload())
			if got := errCode(err); err != nil && got != tc.want || (err == nil) != (tc.want == "") {
				t.Fatalf("err = %v (%s), want %q", err, connErrMessage(err), tc.want)
			}
			answer, _ := json.Marshal(res)
			if all := buf.String() + connErrMessage(err) + string(answer); strings.Contains(all, "CANARY") {
				t.Errorf("a token leaked: %s", all)
			}
			if buf.Len() == 0 {
				t.Error("nothing was logged, so the log check proved nothing")
			}
		})
	}
}
