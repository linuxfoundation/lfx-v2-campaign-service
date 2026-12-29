// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
)

func pauseRule(mut ...func(*RuleSpec)) RuleSpec {
	s := RuleSpec{Name: " Stop at 849 ", Level: "campaign", Window: "lifetime", Schedule: "half_hourly",
		Conditions: []RuleCondition{{Metric: "spend", Operator: RuleGreaterThan, Value: 849}}}
	for _, m := range mut {
		m(&s)
	}
	return s
}

func TestNormalizeRuleSpec(t *testing.T) {
	conds := func(cs ...RuleCondition) func(*RuleSpec) { return func(s *RuleSpec) { s.Conditions = cs } }
	above := func(metric string, v float64) RuleCondition { return RuleCondition{metric, RuleGreaterThan, v} }
	below := func(metric string, v float64) RuleCondition { return RuleCondition{metric, RuleLessThan, v} }
	for name, tc := range map[string]struct {
		mut  func(*RuleSpec)
		want string // "" is accepted
	}{
		"as is":                  {mut: func(*RuleSpec) {}},
		"above and below":        {mut: conds(above("spend", 100.5), below("results", 1))},
		"one metric, both ways":  {mut: conds(above("spend", 100), below("spend", 200))},
		"a fractional frequency": {mut: conds(above("frequency", 3.5))},
		"no name":                {func(s *RuleSpec) { s.Name = " " }, "name must be 1 to 200"},
		"a long name":            {func(s *RuleSpec) { s.Name = strings.Repeat("é", 201) }, "name must be 1 to 200"},
		"a control character":    {func(s *RuleSpec) { s.Name = "a\nb" }, "control characters"},
		"level":                  {func(s *RuleSpec) { s.Level = "CAMPAIGN" }, "level must be one of campaign, ad_set, ad"},
		"window":                 {func(s *RuleSpec) { s.Window = "yesterday" }, "window must be one of"},
		"schedule":               {func(s *RuleSpec) { s.Schedule = "" }, "schedule must be one of"},
		"no conditions":          {conds(), "1 to 5 conditions"},
		"six conditions":         {conds(above("spend", 1), above("clicks", 1), above("reach", 1), above("results", 1), above("impressions", 1), above("frequency", 1)), "1 to 5 conditions"},
		"metric":                 {conds(above("ctr", 1)), "conditions[0].metric must be one of"},
		"operator":               {conds(RuleCondition{"spend", "GREATER_THAN", 1}), "conditions[0].operator must be one of"},
		"repeated":               {conds(above("spend", 1), above("spend", 2)), "conditions[1] repeats"},
		"zero":                   {conds(above("spend", 0)), "conditions[0].value must be above 0"},
		"not a number":           {conds(above("spend", math.NaN())), "conditions[0].value must be above 0"},
		"infinite":               {conds(above("spend", math.Inf(1))), "conditions[0].value must be above 0"},
		"half a click":           {conds(above("clicks", 1.5)), "whole number for clicks"},
		"only below":             {conds(below("results", 1)), "at least one greater_than"},
	} {
		got, err := NormalizeRuleSpec(pauseRule(tc.mut))
		if tc.want == "" && (err != nil || got.Name != "Stop at 849") || tc.want != "" && (!errors.Is(err, ErrRuleInvalid) || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %+v, %v, want %q", name, got, err, tc.want)
		}
	}
}

// The body has the shape Meta stores for a rule made in Ads Manager (read on 29 Dec 2026), and money is in
// minor units.
func TestRuleCreateBody(t *testing.T) {
	s, err := NormalizeRuleSpec(pauseRule(func(s *RuleSpec) {
		s.Conditions = append(s.Conditions, RuleCondition{"results", RuleLessThan, 3}, RuleCondition{"cost_per_click", RuleGreaterThan, 1.25})
	}))
	if err != nil {
		t.Fatal(err)
	}
	body, err := ruleCreateBody(s, "555", 100)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(body)
	const want = `{"evaluation_spec":{"evaluation_type":"SCHEDULE","filters":[` +
		`{"field":"entity_type","operator":"EQUAL","value":"CAMPAIGN"},{"field":"campaign.id","operator":"IN","value":["555"]},` +
		`{"field":"time_preset","operator":"EQUAL","value":"MAXIMUM"},{"field":"spent","operator":"GREATER_THAN","value":84900},` +
		`{"field":"results","operator":"LESS_THAN","value":3},{"field":"cpc","operator":"GREATER_THAN","value":125}]},` +
		`"execution_spec":{"execution_type":"PAUSE"},"name":"Stop at 849","schedule_spec":{"schedule_type":"SEMI_HOURLY"},"status":"ENABLED"}`
	if string(got) != want {
		t.Errorf("body =\n%s\nwant\n%s", got, want)
	}
	s.Conditions[0].Value = 10.005
	if _, err := ruleCreateBody(s, "555", 100); !errors.Is(err, ErrRuleInvalid) || !strings.Contains(err.Error(), "2 decimal places") {
		t.Errorf("a fraction of a cent: %v", err)
	}
	s.Conditions[0].Value = 10.5
	if _, err := ruleCreateBody(s, "555", 1); !errors.Is(err, ErrRuleInvalid) || !strings.Contains(err.Error(), "whole amounts") {
		t.Errorf("a fraction of a yen: %v", err)
	}
}

// Only filters that can match one campaign alone make a rule that campaign's.
func TestDecodeAdRule_CampaignOwnership(t *testing.T) {
	for filters, want := range map[string]string{
		`{"field":"campaign.id","value":["555"],"operator":"IN"}`:                                                           "555",
		`{"field":"campaign.id","value":555,"operator":"EQUAL"}`:                                                            "555",
		`{"field":"id","value":["555"],"operator":"IN"},{"field":"entity_type","value":"CAMPAIGN","operator":"EQUAL"}`:      "555",
		`{"field":"id","value":["555"],"operator":"IN"},{"field":"entity_type","value":"ADSET","operator":"EQUAL"}`:         "",
		`{"field":"campaign.id","value":["555","556"],"operator":"IN"}`:                                                     "",
		`{"field":"campaign.id","value":["555"],"operator":"NOT_IN"}`:                                                       "",
		`{"field":"campaign.id","value":[],"operator":"IN"}`:                                                                "",
		`{"field":"adset.id","value":["888"],"operator":"IN"},{"field":"entity_type","value":"ADSET","operator":"EQUAL"}`:   "",
		`{"field":"entity_type","value":"CAMPAIGN","operator":"EQUAL"},{"field":"name","value":"555","operator":"CONTAIN"}`: "",
	} {
		r, err := decodeAdRule([]byte(`{"id":"1","name":"n","status":"ENABLED","account_id":"777","evaluation_spec":{"evaluation_type":"SCHEDULE","filters":[` +
			filters + `]},"execution_spec":{"execution_type":"PAUSE"},"schedule_spec":{"schedule_type":"HOURLY"}}`))
		if err != nil || r.CampaignID != want {
			t.Errorf("%s: campaign %q, %v, want %q", filters, r.CampaignID, err, want)
		}
	}
}

// An id filter the caller cannot see is reported: the rule covers less than its level says.
func TestDecodeAdRule_IDFilterIsNotHidden(t *testing.T) {
	const own = `{"field":"campaign.id","value":["555"],"operator":"IN"},`
	for filters, want := range map[string]bool{
		`{"field":"id","value":["555"],"operator":"IN"},{"field":"entity_type","value":"CAMPAIGN","operator":"EQUAL"}`:          false,
		own + `{"field":"id","value":["555"],"operator":"IN"},{"field":"entity_type","value":"CAMPAIGN","operator":"EQUAL"}`:    false,
		own + `{"field":"id","value":["888"],"operator":"IN"},{"field":"entity_type","value":"ADSET","operator":"EQUAL"}`:       true,
		own + `{"field":"id","value":["888","889"],"operator":"IN"},{"field":"entity_type","value":"ADSET","operator":"EQUAL"}`: true,
		own + `{"field":"adset.id","value":["888"],"operator":"IN"},{"field":"entity_type","value":"ADSET","operator":"EQUAL"}`: true,
	} {
		r, err := decodeAdRule([]byte(`{"id":"1","name":"n","status":"ENABLED","account_id":"777","evaluation_spec":{"evaluation_type":"SCHEDULE","filters":[` +
			filters + `]},"execution_spec":{"execution_type":"PAUSE"},"schedule_spec":{"schedule_type":"HOURLY"}}`))
		if err != nil || r.CampaignID != "555" || r.MoreInMeta != want {
			t.Errorf("%s: %+v, %v, want more_in_meta %v", filters, r, err, want)
		}
	}
}

func TestDecodeAdRule_Refuses(t *testing.T) {
	const specs = `,"evaluation_spec":{"evaluation_type":"SCHEDULE","filters":[]},"execution_spec":{"execution_type":"PAUSE"}`
	for _, raw := range []string{
		`[]`,
		`{"name":"n","status":"ENABLED","account_id":"777"` + specs + `}`,
		`{"id":"1","status":"ENABLED"` + specs + `}`,
		`{"id":"1","status":"on","account_id":"777"` + specs + `}`,
		`{"id":"1","status":"ENABLED","account_id":"777"}`,
		`{"id":"1","status":"ENABLED","account_id":"777","name":"` + strings.Repeat("n", maxRuleTextBytes+1) + `"` + specs + `}`,
	} {
		if r, err := decodeAdRule([]byte(raw)); err == nil {
			t.Errorf("accepted %.80s as %+v", raw, r)
		}
	}
}
