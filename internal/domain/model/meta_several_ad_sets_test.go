// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestMetaSeveralAdSetsPauseRecord(t *testing.T) {
	r := json.RawMessage(`{"AdSetID":"","AdSets":[{"AdSetID":"901"},{"AdSetID":"902"}],"Ads":[{"AdSetID":"901","AdID":"1"}]}`)
	if got := MetaRecordedAdSetIDs(r); !reflect.DeepEqual(got, []string{"901", "902"}) || MetaRecordedAdSetID(r) != "" || !MetaHasSeveralAdSets(r) {
		t.Fatalf("recorded = %v", got)
	}
	set := func(id string, paused bool) {
		t.Helper()
		var err error
		if r, err = WithMetaAdSetPause(r, id, paused); err != nil {
			t.Fatal(err)
		}
	}
	set("901", true)
	set("902", true)
	set("902", true)
	if !MetaAdSetHeldPaused(r, "901") || !MetaAdSetHeldPaused(r, "902") || MetaAdSetHeldPaused(r, "903") || strings.Contains(string(r), `"UserPausedAdSetID"`) {
		t.Errorf("after pausing both: %s", r)
	}
	// Clearing one ad set's record keeps the other's.
	set("901", false)
	if MetaAdSetHeldPaused(r, "901") || !MetaAdSetHeldPaused(r, "902") {
		t.Errorf("after resuming 901: %s", r)
	}
	set("902", false)
	if strings.Contains(string(r), MetaResultUserPausedAdSetsKey) {
		t.Errorf("an empty record was kept: %s", r)
	}
}

// A row with one ad set keeps its own key, set and cleared as before.
func TestMetaOneAdSetPauseRecordIsUnchanged(t *testing.T) {
	r := json.RawMessage(`{"AdSetID":"888"}`)
	got, err := WithMetaAdSetPause(r, "888", true)
	want, _ := WithMetaUserPausedAdSet(r, "888")
	if err != nil || string(got) != string(want) || !MetaAdSetHeldPaused(got, "888") || MetaHasSeveralAdSets(got) {
		t.Errorf("set: %s, %v", got, err)
	}
	if cleared, err := WithMetaAdSetPause(got, "888", false); err != nil || string(cleared) != string(r) {
		t.Errorf("clear: %s, %v", cleared, err)
	}
	if MetaRecordedAdSetIDs(nil) != nil || MetaAdSetRecorded(json.RawMessage(`{}`), "") {
		t.Error("a row without an ad set recorded one")
	}
}
