// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package apivalidation

import (
	"encoding/json"
	"os"
	"testing"
)

// TestMetaPixelsExampleIsAPossibleResponse (#834, PR #846 review): the published MetaPixels example
// must be an answer the read can give — distinct pixel ids (the walk refuses a repeated one) and a
// pixel_count equal to the rows — so a client author copying it is not misled. Goa would otherwise
// synthesize one from the attribute examples, repeating the id with a count of 1.
func TestMetaPixelsExampleIsAPossibleResponse(t *testing.T) {
	raw, err := os.ReadFile("../../gen/http/openapi3.json")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Components struct {
			Schemas map[string]struct {
				Example *struct {
					Pixels []struct {
						ID string `json:"id"`
					} `json:"pixels"`
					PixelCount int `json:"pixel_count"`
				} `json:"example"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	ex := spec.Components.Schemas["MetaPixels"].Example
	if ex == nil || len(ex.Pixels) == 0 {
		t.Fatal("MetaPixels has no example with pixels")
	}
	seen := map[string]bool{}
	for _, p := range ex.Pixels {
		if p.ID == "" || seen[p.ID] {
			t.Fatalf("example pixel id %q is empty or repeated", p.ID)
		}
		seen[p.ID] = true
	}
	if ex.PixelCount != len(ex.Pixels) {
		t.Fatalf("example pixel_count %d, want %d", ex.PixelCount, len(ex.Pixels))
	}

	assertUniqueListExampleIDs(t, raw, "MetaPixels", "pixels")
}
