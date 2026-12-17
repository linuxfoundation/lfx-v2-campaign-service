// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"strings"
	"testing"
)

// The single Display ad group's name: the caller's DisplayAdGroupName as a named group's
// label is composed (#810), else the default, which is length-checked when a Display
// campaign will create it (#809). " - Display Network" is 18 characters, so 237 is the
// longest EventName the default fits in.
func TestDisplaySingleGroupName(t *testing.T) {
	convention := demandGenInput()
	convention.NameBase = "Events | KubeCon EU 2027"
	for _, tc := range []struct {
		name  string
		kind  string
		in    func(CampaignInput) CampaignInput
		want  string
		error string
	}{
		{name: "default", kind: campaignKindDisplay, in: func(in CampaignInput) CampaignInput { return in }, want: "KubeCon Europe 2026 - Display Network"},
		{name: "legacy name", kind: campaignKindDisplay, in: func(in CampaignInput) CampaignInput {
			in.DisplayAdGroupName = " Prospecting "
			return in
		}, want: "KubeCon Europe 2026 - Display Network | Prospecting"},
		{name: "convention name is the label alone", kind: campaignKindDisplay, in: func(CampaignInput) CampaignInput {
			in := convention
			in.DisplayAdGroupName = "Retargeting"
			return in
		}, want: "Retargeting"},
		{name: "not display", kind: campaignKindDemandGen, in: func(in CampaignInput) CampaignInput {
			in.DisplayAdGroupName = "Prospecting"
			return in
		}, error: "DisplayAdGroupName is not supported on DemandGen Campaign"},
		{name: "beside a named list", kind: campaignKindDisplay, in: func(in CampaignInput) CampaignInput {
			in.DisplayAdGroupName = "Prospecting"
			in.DisplayAdGroups = []DisplayAdGroup{{Name: "A"}}
			return in
		}, error: "which DisplayAdGroups replaces"},
		{name: "blank", kind: campaignKindDisplay, in: func(in CampaignInput) CampaignInput {
			in.DisplayAdGroupName = " \t| "
			return in
		}, error: "DisplayAdGroupName must not be blank"},
		{name: "default at the limit", kind: campaignKindDisplay, in: func(in CampaignInput) CampaignInput {
			in.EventName = strings.Repeat("e", 237)
			return in
		}, want: strings.Repeat("e", 237) + " - Display Network"},
		{name: "default over the limit", kind: campaignKindDisplay, in: func(in CampaignInput) CampaignInput {
			in.EventName = strings.Repeat("e", 238)
			return in
		}, error: "default Display ad group 1 name"},
		{name: "unused default on another channel", kind: campaignKindSearch, in: func(in CampaignInput) CampaignInput {
			in.EventName = strings.Repeat("e", 238)
			return in
		}, want: strings.Repeat("e", 238) + " - Display Network"},
		{name: "unused default beside a named list", kind: campaignKindDisplay, in: func(in CampaignInput) CampaignInput {
			in.EventName = strings.Repeat("e", 238)
			in.DisplayAdGroups = []DisplayAdGroup{{Name: "A"}}
			return in
		}, want: strings.Repeat("e", 238) + " - Display Network"},
		{name: "too long", kind: campaignKindDisplay, in: func(CampaignInput) CampaignInput {
			in := convention
			in.DisplayAdGroupName = strings.Repeat("p", 256)
			return in
		}, error: "DisplayAdGroupName: Display ad group 1 name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := displaySingleGroupName(tc.kind, tc.in(demandGenInput()))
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

// The preflight names the single Display group by DisplayAdGroupName (#810), and refuses a
// convention-named campaign whose EventName makes the default group name too long (#809):
// the campaign name comes from NameBase, so its own length check never saw EventName.
func TestPreflightNamesTheSingleDisplayGroup(t *testing.T) {
	c := &Client{account: AccountConfig{CustomerID: "1234567890"}}
	in := displayCreativeInput(fullDisplayCreative())
	in.NameBase = "Events | KubeCon EU 2027"
	in.DisplayAdGroupName = "Prospecting"
	pf, err := c.preflightCampaignKind(campaignKindDisplay, in)
	if err != nil {
		t.Fatalf("preflight: %v", err)
	}
	if len(pf.displayGroups) != 1 || pf.displayGroups[0].name != "Prospecting" {
		t.Errorf("groups = %+v, want one named Prospecting", pf.displayGroups)
	}

	long := displayCreativeInput(fullDisplayCreative())
	long.NameBase = "Events | KubeCon EU 2027"
	long.EventName = strings.Repeat("e", 238)
	if _, err := c.preflightCampaignKind(campaignKindDisplay, long); err == nil ||
		!strings.Contains(err.Error(), "default Display ad group 1 name") {
		t.Errorf("err = %v, want the default Display ad group name refused before any mutate", err)
	}
}
