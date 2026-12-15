// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"strings"
	"testing"
)

// The single Demand Gen ad group's name (#781): the caller's DemandGenAdGroupName as a named
// group's label is composed, else the default, which no longer says " - Display".
func TestDemandGenSingleGroupName(t *testing.T) {
	convention := demandGenInput()
	convention.NameBase = "Events | KubeCon EU 2027"
	for _, tc := range []struct {
		name  string
		kind  string
		in    func(CampaignInput) CampaignInput
		want  string
		error string
	}{
		{name: "default", kind: campaignKindDemandGen, in: func(in CampaignInput) CampaignInput { return in }, want: "KubeCon Europe 2026 - Demand Gen"},
		{name: "default sanitized", kind: campaignKindDemandGen, in: func(in CampaignInput) CampaignInput {
			in.EventName = " KubeCon\tEurope  2026 "
			return in
		}, want: "KubeCon Europe 2026 - Demand Gen"},
		{name: "legacy name", kind: campaignKindDemandGen, in: func(in CampaignInput) CampaignInput {
			in.DemandGenAdGroupName = " Prospecting "
			return in
		}, want: "KubeCon Europe 2026 - Demand Gen | Prospecting"},
		{name: "convention name is the label alone", kind: campaignKindDemandGen, in: func(CampaignInput) CampaignInput {
			in := convention
			in.DemandGenAdGroupName = "Retargeting"
			return in
		}, want: "Retargeting"},
		{name: "not demand gen", kind: campaignKindSearch, in: func(in CampaignInput) CampaignInput {
			in.DemandGenAdGroupName = "Prospecting"
			return in
		}, error: "DemandGenAdGroupName is not supported on Search Campaign"},
		{name: "beside a named list", kind: campaignKindDemandGen, in: func(in CampaignInput) CampaignInput {
			in.DemandGenAdGroupName = "Prospecting"
			in.DemandGenAdGroups = []DemandGenAdGroup{{Name: "A"}}
			return in
		}, error: "which DemandGenAdGroups replaces"},
		{name: "blank", kind: campaignKindDemandGen, in: func(in CampaignInput) CampaignInput {
			in.DemandGenAdGroupName = " \t "
			return in
		}, error: "DemandGenAdGroupName must not be blank"},
		{name: "default at the limit", kind: campaignKindDemandGen, in: func(in CampaignInput) CampaignInput {
			in.EventName = strings.Repeat("e", 242)
			return in
		}, want: strings.Repeat("e", 242) + " - Demand Gen"},
		{name: "default over the limit", kind: campaignKindDemandGen, in: func(in CampaignInput) CampaignInput {
			in.EventName = strings.Repeat("e", 243)
			return in
		}, error: "default Demand Gen ad group 1 name"},
		{name: "unused default on another channel", kind: campaignKindSearch, in: func(in CampaignInput) CampaignInput {
			in.EventName = strings.Repeat("e", 243)
			return in
		}, want: strings.Repeat("e", 243) + " - Demand Gen"},
		{name: "unused default beside a named list", kind: campaignKindDemandGen, in: func(in CampaignInput) CampaignInput {
			in.EventName = strings.Repeat("e", 243)
			in.DemandGenAdGroups = []DemandGenAdGroup{{Name: "A"}}
			return in
		}, want: strings.Repeat("e", 243) + " - Demand Gen"},
		{name: "too long", kind: campaignKindDemandGen, in: func(CampaignInput) CampaignInput {
			in := convention
			in.DemandGenAdGroupName = strings.Repeat("p", 256)
			return in
		}, error: "DemandGenAdGroupName: Demand Gen ad group 1 name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := demandGenSingleGroupName(tc.kind, tc.in(demandGenInput()))
			if tc.error != "" {
				if err == nil || !strings.Contains(err.Error(), tc.error) {
					t.Fatalf("err = %v, want it to contain %q", err, tc.error)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Errorf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

// The preflight names the single group, and the ad built on it, by DemandGenAdGroupName.
func TestPreflightNamesTheSingleDemandGenGroup(t *testing.T) {
	c := &Client{account: AccountConfig{CustomerID: "1234567890"}}
	in := demandGenInput()
	in.NameBase = "Events | KubeCon EU 2027"
	in.DemandGenAdGroupName = "Prospecting"
	in.DemandGenVideoCreative = fullVideoCreative("https://cdn.example.org")
	pf, err := c.preflightCampaignKind(campaignKindDemandGen, in)
	if err != nil {
		t.Fatalf("preflight: %v", err)
	}
	if len(pf.demandGenGroups) != 1 || pf.demandGenGroups[0].name != "Prospecting" ||
		len(pf.demandGenGroups[0].ads) != 1 || pf.demandGenGroups[0].ads[0].adName != "Prospecting - Video ad" {
		t.Errorf("groups = %+v, want one named Prospecting with its video ad", pf.demandGenGroups)
	}
}
