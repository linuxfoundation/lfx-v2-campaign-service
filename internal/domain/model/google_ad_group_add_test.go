// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestWithGoogleAddedAdGroup(t *testing.T) {
	in := json.RawMessage(`{"campaignId":"777","adGroups":[{"name":"Event","id":"333"}],"userPausedAdGroupIds":["334"],"other":{"x":1}}`)
	group := json.RawMessage(`{"name":"Security","id":"900"}`)
	out, err := WithGoogleAddedAdGroup(in, "900", group)
	if err != nil {
		t.Fatal(err)
	}
	if !GoogleResultRecordsAdGroup(out, "333") || !GoogleResultRecordsAdGroup(out, "900") || !GoogleAdGroupHeldPaused(out, "900") ||
		!GoogleAdGroupHeldPaused(out, "334") || !strings.Contains(string(out), `"other":{"x":1}`) || !strings.Contains(string(out), `"campaignId":"777"`) {
		t.Fatalf("out = %s", out)
	}
	again, err := WithGoogleAddedAdGroup(out, "900", group)
	if err != nil || strings.Count(string(again), `"id":"900"`) != 1 {
		t.Fatalf("a repeat must not record the group twice: %s, %v", again, err)
	}
	for _, bad := range []string{`[]`, `"x"`, `{"adGroups":"nope"}`} {
		if _, err := WithGoogleAddedAdGroup(json.RawMessage(bad), "900", group); err == nil {
			t.Errorf("%s: want refused", bad)
		}
	}
}
