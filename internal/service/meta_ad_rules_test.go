// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

type ruleTestDispatcher struct {
	adToggleDispatcher
	err   error
	calls int
	spec  meta.RuleSpec
}

func (d *ruleTestDispatcher) ReadMetaRules(context.Context, string, model.Provider, *model.Campaign) ([]model.MetaRule, error) {
	d.calls++
	return []model.MetaRule{{ID: "11", Name: "Mine", Status: "ENABLED", Action: "PAUSE",
		Conditions: []model.MetaRuleCondition{{Metric: "spend", Operator: "greater_than", Value: "849.00"}}}}, d.err
}

func (d *ruleTestDispatcher) CreateMetaRule(_ context.Context, _ string, _ model.Provider, _ *model.Campaign, spec meta.RuleSpec) (string, error) {
	d.calls++
	d.spec = spec
	return "15", d.err
}

func (d *ruleTestDispatcher) SetMetaRuleStatus(context.Context, string, model.Provider, *model.Campaign, string, string) (string, error) {
	d.calls++
	return model.MetaRuleApplied, d.err
}

func (d *ruleTestDispatcher) DeleteMetaRule(context.Context, string, model.Provider, *model.Campaign, string) error {
	d.calls++
	return d.err
}

func ruleService(d PlatformDispatcher, row *model.Campaign) *BriefService {
	repo := &adSetRepo{toggleCampaignRepo: &toggleCampaignRepo{got: row}}
	jobs := newFakeJobRepo()
	s := NewBriefService(newFakeBriefRepo(), repo, jobs, NewOrchestrator(repo, jobs, map[model.Provider]PlatformDispatcher{model.ProviderMetaAds: d}))
	s.SetPlatformActionRepo(&fakePlatformActions{})
	return s
}

// ruleCtx carries the caller every rule write is recorded under.
func ruleCtx() context.Context {
	return ctxWithActor(&model.Actor{Username: "alice", Email: "CANARY@example.org"})
}

func rulePayload() *briefs.CreateMetaRulePayload {
	return &briefs.CreateMetaRulePayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", Name: "Stop", Level: "campaign", Window: "lifetime", Schedule: "daily",
		Conditions: []*briefs.MetaRuleConditionInput{{Metric: "spend", Operator: "greater_than", Value: 25}}}
}

// ruleWrites are the three gated calls.
func ruleWrites(s *BriefService) map[string]func() (*briefs.MetaRuleChange, error) {
	return map[string]func() (*briefs.MetaRuleChange, error){
		"CREATED 15": func() (*briefs.MetaRuleChange, error) { return s.CreateMetaRule(ruleCtx(), rulePayload()) },
		"APPLIED 11": func() (*briefs.MetaRuleChange, error) {
			return s.SetMetaRuleStatus(ruleCtx(), &briefs.SetMetaRuleStatusPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", RuleID: "11", Status: "DISABLED"})
		},
		"DELETED 11": func() (*briefs.MetaRuleChange, error) {
			return s.DeleteMetaRule(ruleCtx(), &briefs.DeleteMetaRulePayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", RuleID: "11"})
		},
	}
}

func TestMetaRules_FlagGatesTheWritesOnly(t *testing.T) {
	for _, flag := range []string{"", "TRUE", "true"} {
		t.Setenv(constants.EnvMetaAdRulesEnabled, flag)
		d := &ruleTestDispatcher{}
		s := ruleService(d, recordedMetaRow())
		for want, call := range ruleWrites(s) {
			got, err := call()
			if flag != "true" {
				if !isStatus(err, 400) || !strings.Contains(errMessage(err), constants.EnvMetaAdRulesEnabled) || d.calls != 0 {
					t.Errorf("%q, %s: %v (%s), %d calls", flag, want, err, errMessage(err), d.calls)
				}
			} else if err != nil || got.Outcome+" "+got.RuleID != want || got.CampaignID != "c1" {
				t.Errorf("%s: %+v, %v", want, got, err)
			}
		}
		out, err := s.ListMetaRules(context.Background(), &briefs.ListMetaRulesPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1"})
		if err != nil || len(out.Rules) != 1 || out.Rules[0].Conditions[0].Value != "849.00" || out.Rules[0].Level != nil {
			t.Errorf("%q: list = %+v, %v", flag, out, err)
		}
	}
}

func TestCreateMetaRule_Refusals(t *testing.T) {
	t.Setenv(constants.EnvMetaAdRulesEnabled, "true")
	pending := recordedMetaRow()
	pending.Status = model.CampaignStatusPending
	for name, tc := range map[string]struct {
		row  *model.Campaign
		mut  func(*briefs.CreateMetaRulePayload)
		code int
		want string
	}{
		"invalid":        {recordedMetaRow(), func(p *briefs.CreateMetaRulePayload) { p.Name = " " }, 400, "the rule is not valid: name must be"},
		"null condition": {recordedMetaRow(), func(p *briefs.CreateMetaRulePayload) { p.Conditions = append(p.Conditions, nil) }, 400, "null"},
		"pending":        {pending, func(*briefs.CreateMetaRulePayload) {}, 409, "provisioning"},
	} {
		d, p := &ruleTestDispatcher{}, rulePayload()
		tc.mut(p)
		_, err := ruleService(d, tc.row).CreateMetaRule(ruleCtx(), p)
		if !isStatus(err, tc.code) || !strings.Contains(errMessage(err), tc.want) || d.calls != 0 {
			t.Errorf("%s: %v (%s), %d calls", name, err, errMessage(err), d.calls)
		}
	}
}

func TestMetaRules_ErrorMapping(t *testing.T) {
	t.Setenv(constants.EnvMetaAdRulesEnabled, "true")
	write := func(e model.MetaRuleWriteError) error { return model.NewMetaRuleWriteError(e, errors.New("CANARY")) }
	for _, tc := range []struct {
		err          error
		create, set  int
		want, absent string
	}{
		{write(model.MetaRuleWriteError{OutcomeUnknown: true}), 503, 503, "UNCONFIRMED", "nothing was changed"},
		{write(model.MetaRuleWriteError{Refused: true, Codes: "HTTP 400, code 100"}), 400, 503, "code 100", "UNCONFIRMED"},
		{write(model.MetaRuleWriteError{Refused: true, Conditions: true, Codes: "HTTP 400, code 2703"}), 400, 400, "conditions", ""},
		{write(model.MetaRuleWriteError{}), 503, 503, "could not be sent", ""},
		{domain.ErrMetaRulesUnsupported, 400, 400, "Meta campaigns only", ""},
		{fmt.Errorf("op: %w", fmt.Errorf("%w: conditions[0].value is too large", meta.ErrRuleInvalid)), 400, 400, "not valid: conditions[0]", "op:"},
		{domain.ErrMetaRuleInvalid, 400, 400, "rule_id", ""},
		{domain.ErrMetaRuleNotOwned, 409, 409, "limited to this campaign", ""},
		{domain.ErrMetaRuleDeleted, 409, 409, "already deleted", ""},
		{domain.ErrMetaRuleNotPausing, 409, 409, "only a rule that pauses", ""},
		{domain.ErrMetaRuleNameTaken, 409, 409, "that name", ""},
		{domain.ErrMetaRuleLimit, 409, 409, "already has 10", ""},
		{meta.ErrAccountCurrencyUnresolvable, 409, 409, "currency", ""},
		{meta.ErrRuleListTooLarge, 409, 409, "more automated rules", ""},
		{domain.ErrConnectionAbsent, 404, 404, "no connection", ""},
		{errors.New("CANARY"), 503, 503, "nothing was changed", ""},
	} {
		for name, call := range ruleWrites(ruleService(&ruleTestDispatcher{err: tc.err}, recordedMetaRow())) {
			code := tc.set
			if name == "CREATED 15" {
				code = tc.create
			}
			_, err := call()
			msg := errMessage(err)
			if !isStatus(err, code) || !strings.Contains(msg, tc.want) || tc.absent != "" && strings.Contains(msg, tc.absent) || strings.Contains(msg, "CANARY") {
				t.Errorf("%v, %s: %T %q, want a %d naming %q", tc.err, name, err, msg, code, tc.want)
			}
		}
	}
}
