// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
)

// ─── automated rules (#1209) ───

const (
	ruleListKey   = "GET /act_777/adrules_library"
	ruleCreateKey = "POST /act_777/adrules_library"
)

// adRuleJSON is a rule as Meta stores one made in Ads Manager, values as text.
func adRuleJSON(id, name, status, action, campaigns string) string {
	return fmt.Sprintf(`{"id":%q,"name":%q,"status":%q,"account_id":"777","evaluation_spec":{"evaluation_type":"SCHEDULE","filters":[`+
		`{"field":"lifetime_spent","value":"84900","operator":"GREATER_THAN"},{"field":"campaign.id","value":[%s],"operator":"IN"},`+
		`{"field":"entity_type","value":"CAMPAIGN","operator":"EQUAL"},{"field":"time_preset","value":"MAXIMUM","operator":"EQUAL"}]},`+
		`"execution_spec":{"execution_type":%q},"schedule_spec":{"schedule_type":"SEMI_HOURLY"}}`, id, name, status, campaigns, action)
}

func ruleAPI(answers map[string]metaAddAnswer) *metaAddAPI {
	all := map[string]metaAddAnswer{
		"GET /act_777": {body: `{"id":"act_777","currency":"USD"}`},
		ruleListKey: {body: `{"data":[` + adRuleJSON("11", "Mine", "ENABLED", "PAUSE", `"555"`) + `,` + adRuleJSON("12", "Both", "ENABLED", "PAUSE", `"555","556"`) +
			`,` + adRuleJSON("13", "Other", "ENABLED", "PAUSE", `"556"`) + `,` + adRuleJSON("14", "Gone", "DELETED", "PAUSE", `"555"`) + `]}`},
		ruleCreateKey: {body: `{"id":"15"}`},
		"GET /11":     {body: adRuleJSON("11", "Mine", "ENABLED", "PAUSE", `"555"`)},
		"GET /14":     {body: adRuleJSON("14", "Gone", "DELETED", "PAUSE", `"555"`)},
		"GET /13":     {body: adRuleJSON("13", "Other", "ENABLED", "PAUSE", `"556"`)},
		"GET /16":     {body: adRuleJSON("16", "Raise", "DISABLED", "CHANGE_BUDGET", `"555"`)},
		"GET /17":     {body: strings.Replace(adRuleJSON("17", "Foreign", "ENABLED", "PAUSE", `"555"`), `"777"`, `"778"`, 1)},
		"POST /11":    {body: `{"success":true}`},
		"DELETE /11":  {body: `{"success":true}`},
	}
	for k, v := range answers {
		all[k] = v
	}
	return &metaAddAPI{answers: all}
}

func ruleDispatcher(t *testing.T, api *metaAddAPI) *MetaDispatcher {
	return NewMetaDispatcher(fakeConnReader{conn: activeMetaConn(goodMetaCreds)}, identityEncryptor{}, meta.WithBaseURL(api.start(t)))
}

func stopRule() meta.RuleSpec {
	return meta.RuleSpec{Name: "Stop", Level: "ad_set", Window: "today", Schedule: "hourly",
		Conditions: []meta.RuleCondition{{Metric: "spend", Operator: meta.RuleGreaterThan, Value: 25.5}}}
}

// The list holds this campaign's rules alone, in the API's words, with amounts in whole units.
func TestMeta_ReadMetaRules(t *testing.T) {
	want := model.MetaRule{ID: "11", Name: "Mine", Status: "ENABLED", Action: "PAUSE", Level: "campaign", Window: "lifetime", Schedule: "half_hourly",
		Conditions: []model.MetaRuleCondition{{Metric: "lifetime_spent", Operator: "greater_than", Value: "849.00"}}}
	for currency, value := range map[string]model.MetaRuleCondition{
		"USD": want.Conditions[0],
		"XXX": {Metric: "lifetime_spent", Operator: "greater_than", Value: "84900", Minor: true},
	} {
		api := ruleAPI(map[string]metaAddAnswer{"GET /act_777": {body: `{"id":"act_777","currency":"` + currency + `"}`}})
		got, err := ruleDispatcher(t, api).ReadMetaRules(context.Background(), "cncf", model.ProviderMetaAds, metaAddRow())
		want.Conditions = []model.MetaRuleCondition{value}
		if err != nil || len(got) != 1 || !reflect.DeepEqual(got[0], want) {
			t.Errorf("%s: %+v, %v, want only %+v", currency, got, err, want)
		}
	}
	foreign := ruleAPI(map[string]metaAddAnswer{ruleListKey: {body: `{"data":[` + strings.Replace(adRuleJSON("11", "Mine", "ENABLED", "PAUSE", `"555"`), `"777"`, `"778"`, 1) + `]}`}})
	if got, err := ruleDispatcher(t, foreign).ReadMetaRules(context.Background(), "cncf", model.ProviderMetaAds, metaAddRow()); err == nil {
		t.Errorf("a row of another account was listed: %+v", got)
	}
}

func TestMeta_CreateMetaRule(t *testing.T) {
	api := ruleAPI(nil)
	id, err := ruleDispatcher(t, api).CreateMetaRule(context.Background(), "cncf", model.ProviderMetaAds, metaAddRow(), stopRule())
	if err != nil || id != "15" {
		t.Fatalf("created %q, %v", id, err)
	}
	if want := []string{"GET /act_777", ruleListKey, ruleCreateKey}; !slices.Equal(api.requests(), want) {
		t.Errorf("requests = %v, want %v", api.requests(), want)
	}
	if sent := fmt.Sprint(api.body(ruleCreateKey)["evaluation_spec"]); !strings.Contains(sent, "field:campaign.id operator:IN value:[555]") || !strings.Contains(sent, "field:spent operator:GREATER_THAN value:2550") {
		t.Errorf("evaluation_spec = %s", sent)
	}

	many := make([]string, meta.RulesPerCampaignMax)
	for i := range many {
		many[i] = adRuleJSON(fmt.Sprint(100+i), fmt.Sprint("r", i), "ENABLED", "PAUSE", `"555"`)
	}
	adopted := metaAddRow()
	adopted.Result = []byte(`{}`)
	for name, tc := range map[string]struct {
		answers map[string]metaAddAnswer
		row     *model.Campaign
		mut     func(*meta.RuleSpec)
		want    error
	}{
		"invalid":              {mut: func(s *meta.RuleSpec) { s.Level = "x" }, want: meta.ErrRuleInvalid},
		"a fraction of a cent": {mut: func(s *meta.RuleSpec) { s.Conditions[0].Value = 1.005 }, want: meta.ErrRuleInvalid},
		"name taken":           {mut: func(s *meta.RuleSpec) { s.Name = " Mine " }, want: domain.ErrMetaRuleNameTaken},
		"ten rules":            {answers: map[string]metaAddAnswer{ruleListKey: {body: `{"data":[` + strings.Join(many, ",") + `]}`}}, want: domain.ErrMetaRuleLimit},
		"unknown currency":     {answers: map[string]metaAddAnswer{"GET /act_777": {body: `{"id":"act_777","currency":"XXX"}`}}, want: meta.ErrAccountCurrencyUnresolvable},
		"unknown provenance":   {row: adopted, want: domain.ErrCampaignProvenanceUnknown},
		"bad campaign id":      {row: &model.Campaign{PlatformCampaignID: "5/5"}, want: domain.ErrStoredPlatformIDInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			api, row, spec := ruleAPI(tc.answers), metaAddRow(), stopRule()
			if tc.row != nil {
				row = tc.row
			}
			if tc.mut != nil {
				tc.mut(&spec)
			}
			_, err := ruleDispatcher(t, api).CreateMetaRule(context.Background(), "cncf", model.ProviderMetaAds, row, spec)
			if !errors.Is(err, tc.want) || len(api.writes()) != 0 {
				t.Errorf("err = %v after %v, want %v and no write", err, api.writes(), tc.want)
			}
		})
	}
}

// Every write is sent once, and its failure says whether Meta may have applied it.
func TestMeta_MetaRuleWriteOutcomes(t *testing.T) {
	const canary = "CANARY"
	refusal := func(code int) string { return fmt.Sprintf(`{"error":{"message":%q,"code":%d}}`, canary, code) }
	for name, tc := range map[string]struct {
		status int
		body   string
		want   model.MetaRuleWriteError
	}{
		"refused":       {400, refusal(100), model.MetaRuleWriteError{Refused: true, Codes: "HTTP 400, code 100"}},
		"condition":     {400, refusal(2703), model.MetaRuleWriteError{Refused: true, Conditions: true, Codes: "HTTP 400, code 2703"}},
		"throttled":     {400, refusal(80004), model.MetaRuleWriteError{OutcomeUnknown: true}},
		"server error":  {500, `{}`, model.MetaRuleWriteError{OutcomeUnknown: true}},
		"empty success": {200, `{}`, model.MetaRuleWriteError{OutcomeUnknown: true}},
	} {
		for key, call := range map[string]func(*MetaDispatcher) error{
			ruleCreateKey: func(d *MetaDispatcher) error {
				_, err := d.CreateMetaRule(context.Background(), "cncf", model.ProviderMetaAds, metaAddRow(), stopRule())
				return err
			},
			"POST /11": func(d *MetaDispatcher) error {
				_, err := d.SetMetaRuleStatus(context.Background(), "cncf", model.ProviderMetaAds, metaAddRow(), "11", "DISABLED")
				return err
			},
			"DELETE /11": func(d *MetaDispatcher) error {
				return d.DeleteMetaRule(context.Background(), "cncf", model.ProviderMetaAds, metaAddRow(), "11")
			},
		} {
			api := ruleAPI(map[string]metaAddAnswer{key: {tc.status, tc.body}})
			err := call(ruleDispatcher(t, api))
			var we *model.MetaRuleWriteError
			if !errors.As(err, &we) || we.OutcomeUnknown != tc.want.OutcomeUnknown || we.Refused != tc.want.Refused || we.Conditions != tc.want.Conditions || we.Codes != tc.want.Codes {
				t.Errorf("%s, %s: %+v (%v), want %+v", name, key, we, err, tc.want)
				continue
			}
			sent := 0
			for _, r := range api.requests() {
				if r == key {
					sent++
				}
			}
			if sent != 1 || strings.Contains(err.Error(), canary) {
				t.Errorf("%s, %s: sent %d times, err %v", name, key, sent, err)
			}
		}
	}
}

func TestMeta_SetMetaRuleStatusAndDelete(t *testing.T) {
	for name, tc := range map[string]struct {
		id, status string // "" deletes
		outcome    string
		want       error
		last       string
	}{
		"off":                       {id: "11", status: "DISABLED", outcome: model.MetaRuleApplied, last: "POST /11"},
		"already on":                {id: "11", status: "ENABLED", outcome: model.MetaRuleAlreadyInState, last: "GET /11"},
		"delete":                    {id: "11", last: "DELETE /11"},
		"another campaign's":        {id: "13", status: "DISABLED", want: domain.ErrMetaRuleNotOwned, last: "GET /13"},
		"delete another campaign's": {id: "13", want: domain.ErrMetaRuleNotOwned, last: "GET /13"},
		"another account's":         {id: "17", want: domain.ErrMetaRuleNotOwned, last: "GET /17"},
		"on, but raises a budget":   {id: "16", status: "ENABLED", want: domain.ErrMetaRuleNotPausing, last: "GET /16"},
		"on, but deleted":           {id: "14", status: "ENABLED", want: domain.ErrMetaRuleDeleted, last: "GET /14"},
		"delete twice":              {id: "14", want: domain.ErrMetaRuleDeleted, last: "GET /14"},
		"a path":                    {id: "1/2", want: domain.ErrMetaRuleInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			api := ruleAPI(nil)
			d, outcome := ruleDispatcher(t, api), ""
			var err error
			if tc.status == "" {
				err = d.DeleteMetaRule(context.Background(), "cncf", model.ProviderMetaAds, metaAddRow(), tc.id)
			} else {
				outcome, err = d.SetMetaRuleStatus(context.Background(), "cncf", model.ProviderMetaAds, metaAddRow(), tc.id, tc.status)
			}
			last := ""
			if log := api.requests(); len(log) > 0 {
				last = log[len(log)-1]
			}
			if !errors.Is(err, tc.want) || outcome != tc.outcome || last != tc.last {
				t.Errorf("%q, %v after %q; want %q, %v after %q", outcome, err, last, tc.outcome, tc.want, tc.last)
			}
		})
	}
}
