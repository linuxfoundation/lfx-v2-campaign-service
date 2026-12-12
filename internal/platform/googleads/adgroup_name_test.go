// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"strings"
	"testing"
)

// On a convention-named campaign (#697) a named ad group on Search, Demand Gen and Display is
// its theme label alone (#766); without a convention name the legacy `<base> | <label>` stays.
func TestNamedAdGroups_ConventionNameUsesTheLabelAlone(t *testing.T) {
	c := &Client{account: AccountConfig{CustomerID: "1234567890"}}
	const convention = "Events | KubeCon EU 2027 | EMEA | Conversions | Prospecting | Search | CNCF | BoFU"
	names := func(t *testing.T, kind string, in CampaignInput) []string {
		t.Helper()
		pf, err := c.preflightCampaignKind(kind, in)
		if err != nil {
			t.Fatalf("preflight: %v", err)
		}
		var out []string
		switch kind {
		case campaignKindDemandGen:
			for _, g := range pf.demandGenGroups {
				out = append(out, g.name)
			}
		case campaignKindDisplay:
			for _, g := range pf.displayGroups {
				out = append(out, g.name)
			}
		default:
			for _, g := range pf.adGroups {
				out = append(out, g.name)
			}
		}
		return out
	}
	cases := []struct {
		kind  string
		in    CampaignInput
		label []string
	}{
		{campaignKindSearch, twoThemeInput(), []string{"Training", "Conference"}},
		{campaignKindDemandGen, twoGroupInput("https://cdn.example.org"), []string{"Retargeting", "Prospecting"}},
		{campaignKindDisplay, twoDisplayGroupInput("https://cdn.example.org"), []string{"Retargeting", "Prospecting"}},
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			legacy := names(t, tc.kind, tc.in)
			for i, name := range legacy {
				if !strings.HasSuffix(name, " | "+tc.label[i]) || name == tc.label[i] {
					t.Errorf("legacy group %d = %q, want `<base> | %s`", i, name, tc.label[i])
				}
			}
			named := tc.in
			named.NameBase = convention
			if got := strings.Join(names(t, tc.kind, named), ","); got != strings.Join(tc.label, ",") {
				t.Errorf("convention-named groups = %q, want %q", got, strings.Join(tc.label, ","))
			}
		})
	}
}

// A label alone over Google's limit is refused on every channel with advice to shorten the label
// only: neither the convention name nor EventName is part of the ad group's name any more.
func TestNamedAdGroups_TooLongLabelAdvisesTheLabelOnly(t *testing.T) {
	c := &Client{account: AccountConfig{CustomerID: "1234567890"}}
	long := strings.Repeat("a", maxAdGroupNameRunes+1)
	search := twoThemeInput()
	search.AdGroups[0].Name = long
	demandGen := twoGroupInput("https://cdn.example.org")
	demandGen.DemandGenAdGroups[0].Name = long
	display := twoDisplayGroupInput("https://cdn.example.org")
	display.DisplayAdGroups[0].Name = long
	cases := []struct {
		kind string
		in   CampaignInput
	}{
		{campaignKindSearch, search},
		{campaignKindDemandGen, demandGen},
		{campaignKindDisplay, display},
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			in := tc.in
			in.NameBase = "Events | KubeCon EU 2027"
			_, err := c.preflightCampaignKind(tc.kind, in)
			if err == nil || !strings.Contains(err.Error(), "shorten this group's name") ||
				strings.Contains(err.Error(), "campaignName") || strings.Contains(err.Error(), "EventName") {
				t.Errorf("err = %v, want advice to shorten the group's name alone", err)
			}
		})
	}
}

// A convention name long enough that the unused `<campaignName> | Ad Group | <suffix>` would exceed
// Google's limit no longer refuses a Search campaign with named groups, whose names are the labels
// alone; the same name with no groups, where that composed name is sent, is still refused.
func TestNamedAdGroups_UnusedSingleGroupNameDoesNotRefuse(t *testing.T) {
	c := &Client{account: AccountConfig{CustomerID: "1234567890"}}
	named := twoThemeInput()
	named.NameSuffix = "e9292fed3858"
	// 231 characters: the campaign (246) and budget (255) names fit, the unused ad group name (257) does not.
	named.NameBase = "Events | " + strings.Repeat("x", 231-len("Events | "))
	if n := len(ComposeName("Ad Group", named)); n <= maxAdGroupNameRunes {
		t.Fatalf("fixture: composed single-group name is %d characters, want over %d", n, maxAdGroupNameRunes)
	}
	if _, err := c.preflightCampaignKind(campaignKindSearch, named); err != nil {
		t.Errorf("named groups: err = %v, want none", err)
	}
	single := named
	single.AdGroups = nil
	if _, err := c.preflightCampaignKind(campaignKindSearch, single); err == nil {
		t.Error("single group: want the composed ad group name refused as too long")
	}
}
