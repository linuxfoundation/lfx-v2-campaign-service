// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import (
	"encoding/json"
	"testing"
)

func TestLinkedInUserPausedCreative_SetAndClearKeepOtherKeys(t *testing.T) {
	base := json.RawMessage(`{"accountId":"123456789","campaignId":"777"}`)
	held, err := WithLinkedInUserPausedCreative(base, "901", true)
	if err != nil || !LinkedInCreativeHeldPaused(held, "901") || LinkedInCreativeHeldPaused(held, "900") {
		t.Fatalf("set: %s, %v", held, err)
	}
	again, _ := WithLinkedInUserPausedCreative(held, "901", true)
	if ids := LinkedInUserPausedCreativeIDs(again); len(ids) != 1 {
		t.Fatalf("a repeated pause listed it twice: %v", ids)
	}
	cleared, err := WithLinkedInUserPausedCreative(again, "901", false)
	if err != nil || LinkedInCreativeHeldPaused(cleared, "901") {
		t.Fatalf("clear: %s, %v", cleared, err)
	}
	var m map[string]any
	if json.Unmarshal(cleared, &m) != nil || m["accountId"] != "123456789" || m["campaignId"] != "777" || m[LinkedInResultUserPausedCreativesKey] != nil {
		t.Fatalf("cleared result %s", cleared)
	}
	if LinkedInUserPausedCreativeIDs(json.RawMessage(`not json`)) != nil || LinkedInCreativeHeldPaused(nil, "") {
		t.Fatal("an unreadable result records nothing")
	}
}
