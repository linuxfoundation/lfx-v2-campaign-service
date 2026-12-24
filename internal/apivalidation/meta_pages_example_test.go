// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package apivalidation

import (
	"encoding/json"
	"os"
	"testing"
)

// TestMetaPagesExampleIsAPossibleResponse (#1148): the published example must be an
// answer the read can give: distinct ids, a count equal to the rows, and
// only the page_id row connected.
func TestMetaPagesExampleIsAPossibleResponse(t *testing.T) {
	raw, err := os.ReadFile("../../gen/http/openapi3.json")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Components struct {
			Schemas map[string]struct {
				Example *struct {
					Pages []struct {
						ID        string `json:"id"`
						Connected bool   `json:"connected"`
					} `json:"pages"`
					PageID string `json:"page_id"`
					Count  int    `json:"page_count"`
				} `json:"example"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	ex := spec.Components.Schemas["MetaPages"].Example
	if ex == nil || len(ex.Pages) == 0 {
		t.Fatal("MetaPages has no example with pages")
	}
	seen := map[string]bool{}
	for _, p := range ex.Pages {
		if p.ID == "" || seen[p.ID] {
			t.Fatalf("example Page id %q is empty or repeated", p.ID)
		}
		seen[p.ID] = true
		if p.Connected != (p.ID == ex.PageID) {
			t.Fatalf("example Page %q connected = %v with page_id %q", p.ID, p.Connected, ex.PageID)
		}
	}
	if ex.Count != len(ex.Pages) {
		t.Fatalf("example page_count %d, want %d", ex.Count, len(ex.Pages))
	}

	assertUniqueListExampleIDs(t, raw, "MetaPages", "pages")
}
