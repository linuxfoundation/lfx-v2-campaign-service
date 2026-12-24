// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package apivalidation

import (
	"encoding/json"
	"os"
	"testing"
)

// TestMetaCustomConversionsExampleIsAPossibleResponse (#1138): the published example must be an
// answer the read can give, with distinct ids and a count equal to the rows.
func TestMetaCustomConversionsExampleIsAPossibleResponse(t *testing.T) {
	raw, err := os.ReadFile("../../gen/http/openapi3.json")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Components struct {
			Schemas map[string]struct {
				Example *struct {
					Conversions []struct {
						ID string `json:"id"`
					} `json:"custom_conversions"`
					Count int `json:"custom_conversion_count"`
				} `json:"example"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	ex := spec.Components.Schemas["MetaCustomConversions"].Example
	if ex == nil || len(ex.Conversions) == 0 {
		t.Fatal("MetaCustomConversions has no example with custom conversions")
	}
	seen := map[string]bool{}
	for _, p := range ex.Conversions {
		if p.ID == "" || seen[p.ID] {
			t.Fatalf("example custom conversion id %q is empty or repeated", p.ID)
		}
		seen[p.ID] = true
	}
	if ex.Count != len(ex.Conversions) {
		t.Fatalf("example custom_conversion_count %d, want %d", ex.Count, len(ex.Conversions))
	}

	assertUniqueListExampleIDs(t, raw, "MetaCustomConversions", "custom_conversions")
}
