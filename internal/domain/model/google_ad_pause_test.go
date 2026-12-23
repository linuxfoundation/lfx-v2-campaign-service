// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import (
	"encoding/json"
	"testing"
)

func TestGoogleUserPausedAd_SetAndClearKeepOtherKeys(t *testing.T) {
	base := json.RawMessage(`{"campaignId":"777","adGroups":[{"id":"11","adIds":["21","22"]}]}`)
	held, err := WithGoogleUserPausedAd(base, "11", "21", true)
	if err != nil || !GoogleAdHeldPaused(held, "11", "21") || GoogleAdHeldPaused(held, "11", "22") || GoogleAdHeldPaused(held, "12", "21") {
		t.Fatalf("set: %s, %v", held, err)
	}
	again, _ := WithGoogleUserPausedAd(held, "11", "21", true)
	if keys := GoogleUserPausedAdKeys(again); len(keys) != 1 || keys[0] != "11~21" {
		t.Fatalf("a repeated pause must be listed once, as the composite: %v", keys)
	}
	cleared, err := WithGoogleUserPausedAd(again, "11", "21", false)
	if err != nil || GoogleAdHeldPaused(cleared, "11", "21") {
		t.Fatalf("clear: %s, %v", cleared, err)
	}
	var m map[string]any
	if json.Unmarshal(cleared, &m) != nil || m["campaignId"] != "777" || m["adGroups"] == nil || m[GoogleResultUserPausedAdsKey] != nil {
		t.Fatalf("cleared result %s", cleared)
	}
	if GoogleUserPausedAdKeys(json.RawMessage(`not json`)) != nil || GoogleAdHeldPaused(nil, "", "") {
		t.Fatal("an unreadable result records nothing")
	}
}
