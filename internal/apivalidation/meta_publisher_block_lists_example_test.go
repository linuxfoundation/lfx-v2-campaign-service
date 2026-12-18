// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package apivalidation

import (
	"encoding/json"
	"os"
	"testing"
)

// TestMetaPublisherBlockListsExampleIsAPossibleResponse (#835): the published
// MetaPublisherBlockLists example must be an answer the read can give — distinct ids (the walk
// refuses a repeated one) and a block_list_count equal to the rows. Goa would otherwise synthesize
// one from the attribute examples, repeating the id with a count of 1.
func TestMetaPublisherBlockListsExampleIsAPossibleResponse(t *testing.T) {
	raw, err := os.ReadFile("../../gen/http/openapi3.json")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Components struct {
			Schemas map[string]struct {
				Example *struct {
					BlockLists []struct {
						ID string `json:"id"`
					} `json:"block_lists"`
					BlockListCount int `json:"block_list_count"`
				} `json:"example"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	ex := spec.Components.Schemas["MetaPublisherBlockLists"].Example
	if ex == nil || len(ex.BlockLists) == 0 {
		t.Fatal("MetaPublisherBlockLists has no example with block lists")
	}
	seen := map[string]bool{}
	for _, l := range ex.BlockLists {
		if l.ID == "" || seen[l.ID] {
			t.Fatalf("example block list id %q is empty or repeated", l.ID)
		}
		seen[l.ID] = true
	}
	if ex.BlockListCount != len(ex.BlockLists) {
		t.Fatalf("example block_list_count %d, want %d", ex.BlockListCount, len(ex.BlockLists))
	}

	assertUniqueListExampleIDs(t, raw, "MetaPublisherBlockLists", "block_lists")
}
