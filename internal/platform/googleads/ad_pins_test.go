// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

// G11 (#869): responsive search ad pinning.

// The decision table for resolvePins, including Google's fill rule: every position needs a
// line pinned to it or a distinct unpinned line.
func TestResolvePins(t *testing.T) {
	heads := []string{"A", "B", "C", "D"}
	cases := []struct {
		name    string
		lines   []string
		pins    []TextPin
		fields  []string
		want    []string
		wantErr string
	}{
		{name: "no pins", lines: heads, fields: headlinePinFields, want: nil},
		{name: "one pin", lines: heads, fields: headlinePinFields,
			pins: []TextPin{{Text: " A ", PinnedField: "headline_1"}}, want: []string{"HEADLINE_1", "", "", ""}},
		{name: "two lines rotate in one position", lines: heads, fields: headlinePinFields,
			pins: []TextPin{{Text: "A", PinnedField: "HEADLINE_1"}, {Text: "B", PinnedField: "HEADLINE_1"}},
			want: []string{"HEADLINE_1", "HEADLINE_1", "", ""}},
		{name: "every position pinned", lines: []string{"A", "B", "C"}, fields: headlinePinFields,
			pins: []TextPin{{Text: "A", PinnedField: "HEADLINE_1"}, {Text: "B", PinnedField: "HEADLINE_2"}, {Text: "C", PinnedField: "HEADLINE_3"}},
			want: []string{"HEADLINE_1", "HEADLINE_2", "HEADLINE_3"}},
		{name: "same pin twice is one pin", lines: heads, fields: headlinePinFields,
			pins: []TextPin{{Text: "A", PinnedField: "HEADLINE_2"}, {Text: "A", PinnedField: "HEADLINE_2"}},
			want: []string{"HEADLINE_2", "", "", ""}},
		{name: "Google's example: all pinned to HEADLINE_1", lines: []string{"A", "B", "C"}, fields: headlinePinFields,
			pins:    []TextPin{{Text: "A", PinnedField: "HEADLINE_1"}, {Text: "B", PinnedField: "HEADLINE_1"}, {Text: "C", PinnedField: "HEADLINE_1"}},
			wantErr: "leave 2 position(s) to unpinned headlines but only 0"},
		{name: "one unpinned line cannot fill two positions", lines: []string{"A", "B", "C"}, fields: headlinePinFields,
			pins:    []TextPin{{Text: "A", PinnedField: "HEADLINE_1"}, {Text: "B", PinnedField: "HEADLINE_1"}},
			wantErr: "leave 2 position(s) to unpinned headlines but only 1"},
		{name: "description pin on a headline", lines: heads, fields: headlinePinFields,
			pins: []TextPin{{Text: "A", PinnedField: "DESCRIPTION_1"}}, wantErr: "which a headline cannot take"},
		{name: "headline pin on a description", lines: []string{"D1", "D2"}, fields: descriptionPinFields,
			pins: []TextPin{{Text: "D1", PinnedField: "HEADLINE_1"}}, wantErr: "which a description cannot take"},
		{name: "output-only field", lines: heads, fields: headlinePinFields,
			pins: []TextPin{{Text: "A", PinnedField: "LONG_HEADLINE"}}, wantErr: "cannot take"},
		{name: "oversized field is capped in the error", lines: heads, fields: headlinePinFields,
			pins: []TextPin{{Text: "A", PinnedField: strings.Repeat("X", 500)}}, wantErr: "…\", which a headline cannot take"},
		{name: "pin names no line", lines: heads, fields: headlinePinFields,
			pins: []TextPin{{Text: "Z", PinnedField: "HEADLINE_1"}}, wantErr: "names no headline"},
		{name: "blank pin text", lines: heads, fields: headlinePinFields,
			pins: []TextPin{{Text: " ", PinnedField: "HEADLINE_1"}}, wantErr: "names no text"},
		{name: "one line in two positions", lines: heads, fields: headlinePinFields,
			pins:    []TextPin{{Text: "A", PinnedField: "HEADLINE_1"}, {Text: "A", PinnedField: "HEADLINE_2"}},
			wantErr: "pinned to both HEADLINE_1 and HEADLINE_2"},
		{name: "descriptions: both pinned", lines: []string{"D1", "D2"}, fields: descriptionPinFields,
			pins: []TextPin{{Text: "D1", PinnedField: "DESCRIPTION_1"}, {Text: "D2", PinnedField: "DESCRIPTION_2"}},
			want: []string{"DESCRIPTION_1", "DESCRIPTION_2"}},
		{name: "descriptions: both on one position", lines: []string{"D1", "D2"}, fields: descriptionPinFields,
			pins:    []TextPin{{Text: "D1", PinnedField: "DESCRIPTION_1"}, {Text: "D2", PinnedField: "DESCRIPTION_1"}},
			wantErr: "leave 1 position(s) to unpinned descriptions but only 0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			label := "headline"
			if reflect.DeepEqual(tc.fields, descriptionPinFields) {
				label = "description"
			}
			got, err := resolvePins(label, tc.lines, tc.pins, tc.fields)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("pins = %q, want %q", got, tc.want)
			}
		})
	}
}

// rsaPins returns each asset's pinnedField ("" when the key is absent) and whether any asset
// carried the key at all.
func rsaPins(t *testing.T, rsa map[string]any, key string) (pins []string, anyKey bool) {
	t.Helper()
	assets, _ := rsa[key].([]any)
	for _, a := range assets {
		m, _ := a.(map[string]any)
		p, ok := m["pinnedField"].(string)
		if _, present := m["pinnedField"]; present {
			anyKey = true
		}
		if !ok {
			p = ""
		}
		pins = append(pins, p)
	}
	return pins, anyKey
}

// Pins reach the AdTextAssets of the campaign-level ad; unpinned lines carry no key.
func TestCreateCampaign_SendsPins(t *testing.T) {
	s := &parityServer{}
	in := sampleInput()
	in.Headlines = []string{"KubeCon NA", "Register now", "Cloud native"}
	in.Descriptions = []string{"Join us in Atlanta.", "Talks and labs."}
	in.HeadlinePins = []TextPin{{Text: "KubeCon NA", PinnedField: "HEADLINE_1"}}
	in.DescriptionPins = []TextPin{{Text: "Talks and labs.", PinnedField: "DESCRIPTION_2"}}
	if _, err := newParityClient(t, s).CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	_, ads, _ := s.snapshot()
	rsa := rsaOf(t, createOps(t, ads[0])[0])
	if got, _ := rsaPins(t, rsa, "headlines"); !reflect.DeepEqual(got, []string{"HEADLINE_1", "", ""}) {
		t.Errorf("headline pins = %q", got)
	}
	if got, _ := rsaPins(t, rsa, "descriptions"); !reflect.DeepEqual(got, []string{"", "DESCRIPTION_2"}) {
		t.Errorf("description pins = %q", got)
	}
}

// Without pins no asset carries a pinnedField key: the payload sent before G11.
func TestCreateCampaign_NoPinsSendsNoPinnedField(t *testing.T) {
	s := &parityServer{}
	in := sampleInput()
	in.Headlines = []string{"KubeCon NA", "Register now", "Cloud native"}
	in.Keywords = []Keyword{{Text: "kubecon", MatchType: "EXACT"}}
	if _, err := newParityClient(t, s).CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	_, ads, criteria := s.snapshot()
	if strings.Contains(ads[0], "pinnedField") {
		t.Errorf("ad body carries pinnedField with no pins: %s", ads[0])
	}
	if strings.Contains(criteria[0], "cpcBidMicros") {
		t.Errorf("criteria body carries cpcBidMicros with no keyword bid: %s", criteria[0])
	}
}

// An ad group's own ad takes its own pins.
func TestCreateCampaign_AdSpecPins(t *testing.T) {
	s := &parityServer{}
	in := sampleInput()
	in.AdGroups = []AdGroupSpec{{
		Name: "Training",
		Ads: []AdSpec{{
			Headlines:    []string{"Train with us", "Hands-on labs", "Certify"},
			HeadlinePins: []TextPin{{Text: "Certify", PinnedField: "HEADLINE_3"}},
		}},
	}}
	if _, err := newParityClient(t, s).CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	_, ads, _ := s.snapshot()
	rsa := rsaOf(t, createOps(t, ads[0])[0])
	if got, _ := rsaPins(t, rsa, "headlines"); !reflect.DeepEqual(got, []string{"", "", "HEADLINE_3"}) {
		t.Errorf("headline pins = %q", got)
	}
}

// Pins that break the fill rule refuse the create before any request.
func TestCreateCampaign_UnfillablePinsRefusedBeforeAnyRequest(t *testing.T) {
	s := &parityServer{}
	in := sampleInput()
	in.Headlines = []string{"A1", "B1", "C1"}
	in.HeadlinePins = []TextPin{{Text: "A1", PinnedField: "HEADLINE_1"}, {Text: "B1", PinnedField: "HEADLINE_1"}, {Text: "C1", PinnedField: "HEADLINE_1"}}
	_, err := newParityClient(t, s).CreateCampaign(context.Background(), in)
	if err == nil || !strings.Contains(err.Error(), "invalid pins") {
		t.Fatalf("err = %v, want the pin refusal", err)
	}
	if paths, _, _ := s.snapshot(); len(paths) != 0 {
		t.Errorf("requests sent before the refusal: %v", paths)
	}
}

// Off Search there is no responsive search ad, so pins are refused rather than dropped.
func TestCreateDemandGenCampaign_RefusesPins(t *testing.T) {
	s := &parityServer{}
	in := sampleInput()
	in.HeadlinePins = []TextPin{{Text: "A", PinnedField: "HEADLINE_1"}}
	_, err := newParityClient(t, s).CreateDemandGenCampaign(context.Background(), in)
	if err == nil || !strings.Contains(err.Error(), "responsive search ad pins are not supported") {
		t.Fatalf("err = %v, want the off-Search pin refusal", err)
	}
	if paths, _, _ := s.snapshot(); len(paths) != 0 {
		t.Errorf("requests sent before the refusal: %v", paths)
	}
}
