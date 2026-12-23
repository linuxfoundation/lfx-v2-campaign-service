// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package apivalidation

import (
	"encoding/json"
	"os"
	"testing"
)

// TestMetaInstagramAccountsExampleIsAPossibleResponse (#1130): the published example must be an
// answer the read can give, with distinct ids and a count equal to the rows.
func TestMetaInstagramAccountsExampleIsAPossibleResponse(t *testing.T) {
	raw, err := os.ReadFile("../../gen/http/openapi3.json")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Components struct {
			Schemas map[string]struct {
				Example *struct {
					Accounts []struct {
						ID string `json:"id"`
					} `json:"instagram_accounts"`
					Count int `json:"instagram_account_count"`
				} `json:"example"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	ex := spec.Components.Schemas["MetaInstagramAccounts"].Example
	if ex == nil || len(ex.Accounts) == 0 {
		t.Fatal("MetaInstagramAccounts has no example with accounts")
	}
	seen := map[string]bool{}
	for _, p := range ex.Accounts {
		if p.ID == "" || seen[p.ID] {
			t.Fatalf("example account id %q is empty or repeated", p.ID)
		}
		seen[p.ID] = true
	}
	if ex.Count != len(ex.Accounts) {
		t.Fatalf("example instagram_account_count %d, want %d", ex.Count, len(ex.Accounts))
	}

	assertUniqueListExampleIDs(t, raw, "MetaInstagramAccounts", "instagram_accounts")
}
