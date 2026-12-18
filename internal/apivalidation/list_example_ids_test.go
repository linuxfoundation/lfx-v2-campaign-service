// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package apivalidation

import (
	"encoding/json"
	"testing"
)

// assertUniqueListExampleIDs fails unless the property-level example of list on schema typ in the
// OpenAPI 3 spec raw is a non-empty array of rows with distinct non-empty ids. Goa synthesizes a
// property example from the row type's attribute examples, repeating one id, unless the attribute
// sets its own (PR #846 review).
func assertUniqueListExampleIDs(t *testing.T, raw []byte, typ, list string) {
	t.Helper()
	var spec struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]struct {
					Example json.RawMessage `json:"example"`
				} `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	var rows []struct {
		ID string `json:"id"`
	}
	if ex := spec.Components.Schemas[typ].Properties[list].Example; len(ex) > 0 {
		if err := json.Unmarshal(ex, &rows); err != nil {
			t.Fatalf("%s.%s property example is not a list of rows: %v", typ, list, err)
		}
	}
	if len(rows) == 0 {
		t.Fatalf("%s.%s has no property example", typ, list)
	}
	seen := map[string]bool{}
	for _, r := range rows {
		if r.ID == "" || seen[r.ID] {
			t.Fatalf("%s.%s property example id %q is empty or repeated", typ, list, r.ID)
		}
		seen[r.ID] = true
	}
}
