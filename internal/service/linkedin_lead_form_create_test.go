// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

type mockLeadFormCreator struct {
	res   *model.LinkedInLeadFormCreated
	err   error
	calls int
	got   linkedin.LeadFormDraft
}

func (m *mockLeadFormCreator) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, nil
}

func (m *mockLeadFormCreator) CreateLinkedInLeadForm(_ context.Context, _ string, _ model.Provider, d linkedin.LeadFormDraft) (*model.LinkedInLeadFormCreated, bool, error) {
	m.calls++
	m.got = d
	return m.res, true, m.err
}

func leadFormPayload() *conn.CreateLinkedinAdsLeadFormPayload {
	email := "EMAIL"
	return &conn.CreateLinkedinAdsLeadFormPayload{
		ProjectID: "cncf", Name: "KubeCon CFP", Headline: "Hear when the CFP opens",
		PrivacyPolicyURL: "https://www.linuxfoundation.org/legal/privacy-policy",
		Questions:        []*conn.LinkedinAdsLeadFormQuestion{{PredefinedField: &email, Question: "Email"}},
	}
}

// leadFormService is a connections service whose caller holds global_marketing_ops.
func leadFormService(d PlatformDispatcher, ops MarketingOpsChecker) *ConnectionService {
	svc := typeaheadService(d)
	if ops != nil {
		svc.SetMarketingOpsChecker(ops)
	}
	return svc
}

var opsActor = ctxWithActor(&model.Actor{Username: "ops"})

func TestCreateLinkedinAdsLeadForm_MapsTheCreatedForm(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsLeadFormCreateEnabled, "true")
	d := &mockLeadFormCreator{res: &model.LinkedInLeadFormCreated{AccountID: "512345678",
		Form: model.LinkedInLeadForm{ID: "67", URN: "urn:li:adForm:67", Name: "KubeCon CFP", State: "DRAFT"}}}
	res, err := leadFormService(d, &fakeMarketingOps{allow: true}).CreateLinkedinAdsLeadForm(opsActor, leadFormPayload())
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if res.AccountID != "512345678" || res.ID != "67" || res.Urn != "urn:li:adForm:67" || res.State != "DRAFT" {
		t.Errorf("res = %+v", res)
	}
	if d.calls != 1 || d.got.Questions[0].PredefinedField != "EMAIL" || d.got.PrivacyPolicyURL == "" {
		t.Errorf("the dispatcher got %+v (calls %d)", d.got, d.calls)
	}
}

// The flag, the role and the form are each checked before the dispatcher, and the role before
// the form, so a caller without it learns nothing about the rules.
func TestCreateLinkedinAdsLeadForm_RefusedBeforeTheDispatcher(t *testing.T) {
	for name, tc := range map[string]struct {
		flag string
		ops  MarketingOpsChecker
		ctx  context.Context
		mut  func(*conn.CreateLinkedinAdsLeadFormPayload)
		want string // "400", "403" or "503"
	}{
		"flag off":         {flag: "", ops: &fakeMarketingOps{allow: true}, ctx: opsActor, want: "400"},
		"flag typo":        {flag: "TRUE", ops: &fakeMarketingOps{allow: true}, ctx: opsActor, want: "400"},
		"not ops":          {flag: "true", ops: &fakeMarketingOps{}, ctx: opsActor, want: "403"},
		"not ops, invalid": {flag: "true", ops: &fakeMarketingOps{}, ctx: opsActor, mut: func(p *conn.CreateLinkedinAdsLeadFormPayload) { p.PrivacyPolicyURL = "" }, want: "403"},
		"check failed":     {flag: "true", ops: &fakeMarketingOps{err: errors.New("nats down")}, ctx: opsActor, want: "503"},
		"no checker":       {flag: "true", ctx: opsActor, want: "503"},
		"no actor":         {flag: "true", ops: &fakeMarketingOps{allow: true}, ctx: context.Background(), want: "503"},
		"no privacy link":  {flag: "true", ops: &fakeMarketingOps{allow: true}, ctx: opsActor, mut: func(p *conn.CreateLinkedinAdsLeadFormPayload) { p.PrivacyPolicyURL = "" }, want: "400"},
		"null question":    {flag: "true", ops: &fakeMarketingOps{allow: true}, ctx: opsActor, mut: func(p *conn.CreateLinkedinAdsLeadFormPayload) { p.Questions = append(p.Questions, nil) }, want: "400"},
		"headline too long": {flag: "true", ops: &fakeMarketingOps{allow: true}, ctx: opsActor,
			mut: func(p *conn.CreateLinkedinAdsLeadFormPayload) { p.Headline = strings.Repeat("h", 61) }, want: "400"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsLeadFormCreateEnabled, tc.flag)
			d := &mockLeadFormCreator{}
			p := leadFormPayload()
			if tc.mut != nil {
				tc.mut(p)
			}
			_, err := leadFormService(d, tc.ops).CreateLinkedinAdsLeadForm(tc.ctx, p)
			var forbidden *conn.ForbiddenError
			got := errCode(err)
			if errors.As(err, &forbidden) {
				got = forbidden.Code
			}
			if got != tc.want || d.calls != 0 {
				t.Fatalf("err = %v (calls %d), want %s and no dispatch", err, d.calls, tc.want)
			}
		})
	}
	if _, err := leadFormService(&mockLeadFormCreator{}, &fakeMarketingOps{allow: true}).CreateLinkedinAdsLeadForm(opsActor,
		&conn.CreateLinkedinAdsLeadFormPayload{ProjectID: model.SystemProjectID}); err == nil {
		t.Error("the reserved LF scope must be refused")
	}
}

type leadFormUnconfirmedErr struct{}

func (leadFormUnconfirmedErr) Error() string     { return "may have applied" }
func (leadFormUnconfirmedErr) Unconfirmed() bool { return true }

// An unconfirmed outcome is a 503 saying the form may exist; a definite refusal is a 400 with
// only LinkedIn's status and reason; LinkedIn's 403 is a 400 naming the permission and role (#1084).
func TestCreateLinkedinAdsLeadForm_ErrorMapping(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsLeadFormCreateEnabled, "true")
	for _, tc := range []struct {
		name     string
		err      error
		code     string
		contains string
	}{
		{"unconfirmed", leadFormUnconfirmedErr{}, "503", "may have been created"},
		{"refused", upstreamRefusal{status: 422, reason: "INVALID_VALUE"}, "400", "linkedin refused the lead form (HTTP 422): INVALID_VALUE"},
		{"forbidden", upstreamRefusal{status: 403, reason: "ACCESS_DENIED"}, "400", "needs rw_ads and its member an ad account role other than VIEWER"},
		{"invalid draft", linkedin.ErrLeadFormDraftInvalid, "400", "the lead form is not valid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &mockLeadFormCreator{err: tc.err}
			_, err := leadFormService(d, &fakeMarketingOps{allow: true}).CreateLinkedinAdsLeadForm(opsActor, leadFormPayload())
			if errCode(err) != tc.code || !strings.Contains(connErrMessage(err), tc.contains) {
				t.Fatalf("err = %v (%q), want %s containing %q", err, connErrMessage(err), tc.code, tc.contains)
			}
		})
	}
}
