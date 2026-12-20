// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestWithRedditVariantAdPost(t *testing.T) {
	row := json.RawMessage(`{"campaignId":"t3_c","variantAds":[{"variant":1,"postId":"t3_a","adId":"ad1","outcome":"ad_created"},{"variant":2,"postId":"t3_b","adId":"ad2"}],"userPausedAdIds":["ad2"]}`)
	if got, ok := RedditVariantAdPostID(row, "ad1"); !ok || got != "t3_a" {
		t.Fatalf("RedditVariantAdPostID = %q, %v", got, ok)
	}
	out, changed, err := WithRedditVariantAdPost(row, "ad1", "t3_new")
	if err != nil || !changed {
		t.Fatalf("changed = %v, err = %v", changed, err)
	}
	if got, _ := RedditVariantAdPostID(out, "ad1"); got != "t3_new" {
		t.Fatalf("ad1 now records %q", got)
	}
	if got, _ := RedditVariantAdPostID(out, "ad2"); got != "t3_b" {
		t.Fatalf("ad2 must keep its post, got %q", got)
	}
	for _, keep := range []string{`"campaignId":"t3_c"`, `"userPausedAdIds":["ad2"]`, `"outcome":"ad_created"`, `"variant":2`} {
		if !strings.Contains(string(out), keep) {
			t.Errorf("lost %s: %s", keep, out)
		}
	}
	for name, tc := range map[string]struct {
		row  string
		adID string
	}{
		"not recorded":     {row: string(row), adID: "ad9"},
		"already recorded": {row: `{"variantAds":[{"adId":"ad1","postId":"t3_new"}]}`, adID: "ad1"},
		"no variantAds":    {row: `{"adId":"ad1"}`, adID: "ad1"},
		"not an object":    {row: `[1]`, adID: "ad1"},
		"malformed list":   {row: `{"variantAds":"x"}`, adID: "ad1"},
		"empty":            {row: ``, adID: "ad1"},
		"blank ad id":      {row: string(row), adID: ""},
	} {
		got, changed, err := WithRedditVariantAdPost(json.RawMessage(tc.row), tc.adID, "t3_new")
		if err != nil || changed || string(got) != tc.row {
			t.Errorf("%s: got %s, changed %v, err %v", name, got, changed, err)
		}
	}
}
