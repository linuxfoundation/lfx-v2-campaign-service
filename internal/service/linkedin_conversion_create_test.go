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

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

type mockConversionCreator struct {
	res   *model.LinkedInConversionRuleCreated
	err   error
	calls int
	got   linkedin.ConversionRuleDraft
}

func (m *mockConversionCreator) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, nil
}

func (m *mockConversionCreator) CreateLinkedInConversionRule(_ context.Context, _ string, _ model.Provider, d linkedin.ConversionRuleDraft) (*model.LinkedInConversionRuleCreated, bool, error) {
	m.calls++
	m.got = d
	return m.res, true, m.err
}

func conversionPayload() *conn.CreateLinkedinAdsConversionRulePayload {
	return &conn.CreateLinkedinAdsConversionRulePayload{ProjectID: "cncf", Name: "KubeCon NA registration", Type: "KEY_PAGE_VIEW", ValueType: "NO_VALUE"}
}

func TestCreateLinkedinAdsConversionRule_MapsTheCreatedRule(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsConversionCreateEnabled, "true")
	d := &mockConversionCreator{res: &model.LinkedInConversionRuleCreated{AccountID: "512345678", ID: "104012",
		URN: "urn:lla:llaPartnerConversion:104012", Name: "KubeCon NA registration", Type: "KEY_PAGE_VIEW", Enabled: true}}
	p := conversionPayload()
	seven := 7
	p.PostClickWindowDays = &seven
	p.URLMatchRules = [][]*conn.LinkedinAdsConversionURLRule{{{MatchType: "STARTS_WITH", MatchValue: "events.linuxfoundation.org/kubecon"}}}
	res, err := leadFormService(d, &fakeMarketingOps{allow: true}).CreateLinkedinAdsConversionRule(opsActor, p)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if res.AccountID != "512345678" || res.ID != "104012" || res.Urn != "urn:lla:llaPartnerConversion:104012" || !res.Enabled || res.Type != "KEY_PAGE_VIEW" {
		t.Errorf("res = %+v", res)
	}
	if d.calls != 1 || d.got.PostClickWindowDays != 7 || len(d.got.URLRules) != 1 || d.got.URLRules[0][0].MatchType != "STARTS_WITH" {
		t.Errorf("the dispatcher got %+v (calls %d)", d.got, d.calls)
	}
}

// The flag, the role and the rule are each checked before the dispatcher, and the role before
// the rule, so a caller without it learns nothing about the rules.
func TestCreateLinkedinAdsConversionRule_RefusedBeforeTheDispatcher(t *testing.T) {
	fourteen := 14
	for name, tc := range map[string]struct {
		flag string
		ops  MarketingOpsChecker
		ctx  context.Context
		mut  func(*conn.CreateLinkedinAdsConversionRulePayload)
		want string
	}{
		"flag off":         {flag: "", ops: &fakeMarketingOps{allow: true}, ctx: opsActor, want: "400"},
		"flag typo":        {flag: "TRUE", ops: &fakeMarketingOps{allow: true}, ctx: opsActor, want: "400"},
		"not ops":          {flag: "true", ops: &fakeMarketingOps{}, ctx: opsActor, want: "403"},
		"not ops, invalid": {flag: "true", ops: &fakeMarketingOps{}, ctx: opsActor, mut: func(p *conn.CreateLinkedinAdsConversionRulePayload) { p.Type = "x" }, want: "403"},
		"check failed":     {flag: "true", ops: &fakeMarketingOps{err: errors.New("nats down")}, ctx: opsActor, want: "503"},
		"no checker":       {flag: "true", ctx: opsActor, want: "503"},
		"no actor":         {flag: "true", ops: &fakeMarketingOps{allow: true}, ctx: context.Background(), want: "503"},
		"14-day window": {flag: "true", ops: &fakeMarketingOps{allow: true}, ctx: opsActor,
			mut: func(p *conn.CreateLinkedinAdsConversionRulePayload) { p.PostClickWindowDays = &fourteen }, want: "400"},
		"FIXED without a value": {flag: "true", ops: &fakeMarketingOps{allow: true}, ctx: opsActor,
			mut: func(p *conn.CreateLinkedinAdsConversionRulePayload) { p.ValueType = "FIXED" }, want: "400"},
		"empty url rules": {flag: "true", ops: &fakeMarketingOps{allow: true}, ctx: opsActor,
			mut: func(p *conn.CreateLinkedinAdsConversionRulePayload) {
				p.URLMatchRules = [][]*conn.LinkedinAdsConversionURLRule{}
			}, want: "400"},
		"null url rule": {flag: "true", ops: &fakeMarketingOps{allow: true}, ctx: opsActor,
			mut: func(p *conn.CreateLinkedinAdsConversionRulePayload) {
				p.URLMatchRules = [][]*conn.LinkedinAdsConversionURLRule{{nil}}
			}, want: "400"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsConversionCreateEnabled, tc.flag)
			d := &mockConversionCreator{}
			p := conversionPayload()
			if tc.mut != nil {
				tc.mut(p)
			}
			_, err := leadFormService(d, tc.ops).CreateLinkedinAdsConversionRule(tc.ctx, p)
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
	if _, err := leadFormService(&mockConversionCreator{}, &fakeMarketingOps{allow: true}).CreateLinkedinAdsConversionRule(opsActor,
		&conn.CreateLinkedinAdsConversionRulePayload{ProjectID: model.SystemProjectID}); err == nil {
		t.Error("the reserved LF scope must be refused")
	}
}

// An unconfirmed outcome is a 503 saying the rule may exist; an unreadable currency is a 503 that
// says nothing was created; a currency mismatch and a definite refusal are 400s.
func TestCreateLinkedinAdsConversionRule_ErrorMapping(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsConversionCreateEnabled, "true")
	for _, tc := range []struct {
		name     string
		err      error
		code     string
		contains string
	}{
		{"unconfirmed", leadFormUnconfirmedErr{}, "503", "the rule may have been created"},
		{"currency unknown", fmt.Errorf("%w: %w", linkedin.ErrConversionCurrencyUnknown, leadFormUnconfirmedErr{}), "503", "nothing was created"},
		{"currency mismatch", fmt.Errorf("%w: value.currency_code must be the ad account's currency, EUR", linkedin.ErrConversionRuleInvalid), "400",
			"the conversion rule is not valid: value.currency_code must be the ad account's currency, EUR"},
		{"forbidden", upstreamRefusal{status: 403, reason: "ACCESS_DENIED"}, "400", "needs rw_ads"},
		{"forbidden, wrapped by the dispatcher", fmt.Errorf("create linkedin conversion rule: %w", upstreamRefusal{status: 403}), "400", "other than VIEWER"},
		{"refused", upstreamRefusal{status: 422, reason: "INVALID_VALUE"}, "400", "linkedin refused the conversion rule (HTTP 422): INVALID_VALUE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &mockConversionCreator{err: tc.err}
			_, err := leadFormService(d, &fakeMarketingOps{allow: true}).CreateLinkedinAdsConversionRule(opsActor, conversionPayload())
			if errCode(err) != tc.code || !strings.Contains(connErrMessage(err), tc.contains) {
				t.Fatalf("err = %v (%q), want %s containing %q", err, connErrMessage(err), tc.code, tc.contains)
			}
		})
	}
}
