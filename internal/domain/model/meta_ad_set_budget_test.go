// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import (
	"encoding/json"
	"testing"
)

func TestRecordMetaAdSetBudget(t *testing.T) {
	const two = `{"AdSets":[{"AdSetID":"901","Budget":10.1},{"AdSetID":"902","Budget":20.2}]}`
	for name, tc := range map[string]struct {
		result, id string
		want       string // "" is an error
		sum        float64
	}{
		"recorded":              {two, "902", `{"AdSets":[{"AdSetID":"901","Budget":10.1},{"AdSetID":"902","Budget":5.5}]}`, 15.6},
		"other key case":        {`{"adsets":[{"adsetid":"901","budget":10},{"adsetid":"902","budget":20}],"Kept":1}`, "901", `{"adsets":[{"adsetid":"901","budget":5.5},{"adsetid":"902","budget":20}],"Kept":1}`, 25.5},
		"not recorded":          {two, "903", "", 0},
		"no ad sets":            {`{"AdSetID":"901"}`, "901", "", 0},
		"another has no budget": {`{"AdSets":[{"AdSetID":"901"},{"AdSetID":"902","Budget":20}]}`, "902", "", 0},
		"not an object":         {`[]`, "901", "", 0},
		"null":                  {`null`, "901", "", 0},
	} {
		t.Run(name, func(t *testing.T) {
			before := 30.3
			c := &Campaign{Result: json.RawMessage(tc.result), BudgetAmount: &before}
			err := RecordMetaAdSetBudget(c, tc.id, 5.5)
			if tc.want == "" {
				if err == nil || string(c.Result) != tc.result || *c.BudgetAmount != 30.3 {
					t.Errorf("err %v, result %s, budget %v", err, c.Result, *c.BudgetAmount)
				}
				return
			}
			var got, want any
			_ = json.Unmarshal(c.Result, &got)
			_ = json.Unmarshal([]byte(tc.want), &want)
			g, _ := json.Marshal(got)
			w, _ := json.Marshal(want)
			if err != nil || string(g) != string(w) || *c.BudgetAmount != tc.sum {
				t.Errorf("err %v, result %s, budget %v", err, c.Result, *c.BudgetAmount)
			}
		})
	}
}
