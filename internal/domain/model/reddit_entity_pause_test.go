// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestWithRedditUserPausedEntity(t *testing.T) {
	base := json.RawMessage(`{"campaignId":"t3_c","adGroupId":"ag1","adIds":["ad1","ad2"]}`)
	cases := []struct {
		name      string
		start     json.RawMessage
		kind, id  string
		paused    bool
		wantGroup []string
		wantAds   []string
	}{
		{name: "pause an ad group", start: base, kind: RedditEntityAdGroup, id: "ag1", paused: true, wantGroup: []string{"ag1"}},
		{name: "pause an ad", start: base, kind: RedditEntityAd, id: "ad2", paused: true, wantAds: []string{"ad2"}},
		{name: "pause twice keeps one", start: json.RawMessage(`{"userPausedAdIds":["ad2"]}`), kind: RedditEntityAd, id: "ad2", paused: true, wantAds: []string{"ad2"}},
		{name: "resume removes and drops the empty list", start: json.RawMessage(`{"userPausedAdGroupIds":["ag1"]}`), kind: RedditEntityAdGroup, id: "ag1"},
		{name: "resume keeps the others", start: json.RawMessage(`{"userPausedAdIds":["ad1","ad2"]}`), kind: RedditEntityAd, id: "ad1", wantAds: []string{"ad2"}},
		{name: "case variants fold into one list", start: json.RawMessage(`{"UserPausedAdIds":["ad1"],"userpausedadids":["ad3"]}`), kind: RedditEntityAd, id: "ad2", paused: true},
		{name: "empty result starts from an object", kind: RedditEntityAdGroup, id: "ag9", paused: true, wantGroup: []string{"ag9"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := WithRedditUserPausedEntity(tc.start, tc.kind, tc.id, tc.paused)
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "case variants fold into one list" {
				ads := RedditUserPausedAdIDs(got)
				if len(ads) != 3 || !slices.Contains(ads, "ad1") || !slices.Contains(ads, "ad3") || ads[2] != "ad2" {
					t.Fatalf("ads = %v (%s)", ads, got)
				}
				return
			}
			if g := RedditUserPausedAdGroupIDs(got); !slices.Equal(g, tc.wantGroup) {
				t.Errorf("ad groups = %v, want %v (%s)", g, tc.wantGroup, got)
			}
			if a := RedditUserPausedAdIDs(got); !slices.Equal(a, tc.wantAds) {
				t.Errorf("ads = %v, want %v (%s)", a, tc.wantAds, got)
			}
			if len(tc.start) > 0 && string(tc.start) == string(base) {
				var m map[string]json.RawMessage
				_ = json.Unmarshal(got, &m)
				if string(m["adGroupId"]) != `"ag1"` || string(m["adIds"]) != `["ad1","ad2"]` {
					t.Errorf("other keys not preserved: %s", got)
				}
			}
			if RedditEntityHeldPaused(got, tc.kind, tc.id) != tc.paused {
				t.Errorf("held = %v, want %v", !tc.paused, tc.paused)
			}
		})
	}
}

func TestWithRedditUserPausedEntity_Refusals(t *testing.T) {
	if _, err := WithRedditUserPausedEntity(json.RawMessage(`[1]`), RedditEntityAd, "a", true); err == nil {
		t.Error("a non-object result must be refused")
	}
	if _, err := WithRedditUserPausedEntity(nil, "campaign", "a", true); err == nil {
		t.Error("an unknown kind must be refused")
	}
	if RedditEntityHeldPaused(json.RawMessage(`{"userPausedAdIds":["a"]}`), RedditEntityAdGroup, "a") {
		t.Error("an ad's record must not hold an ad group of the same id")
	}
}
