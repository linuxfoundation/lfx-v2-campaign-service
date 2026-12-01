// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import "testing"

// #697: a convention-named campaign carries the brief id's first twelve hex characters, the channel
// for any channel but Search, and the slot version as before; an unnamed one, or one whose name cleans
// to nothing, keeps the full brief id, so its names do not move.
func TestGoogleAdsNameSuffix(t *testing.T) {
	const briefID = "3F9A1C2B-77de-4c1a-9b2e-0d5c6e7f8a90"
	const name = "Events | KubeCon EU 2027"
	cases := []struct {
		name, campaignName, channel string
		slot                        int
		want                        string
	}{
		{"Search, first slot", name, "search", 1, "3f9a1c2b77de"},
		{"absent channel is Search", name, "", 1, "3f9a1c2b77de"},
		{"Search, second slot", name, "search", 2, "3f9a1c2b77de-2"},
		{"Display carries its channel", name, "display", 1, "3f9a1c2b77de-display"},
		{"Demand Gen, second slot", name, " Demand-Gen ", 2, "3f9a1c2b77de-demand-gen-2"},
		{"no name keeps the brief id", "", "display", 1, briefID},
		{"a blank name keeps the brief id", "   ", "search", 2, briefID + "-2"},
		{"a name of only delimiters keeps the brief id", " | \x00 |", "search", 1, briefID},
	}
	for _, tc := range cases {
		if got := googleAdsNameSuffix(tc.campaignName, briefID, tc.channel, tc.slot); got != tc.want {
			t.Errorf("%s: googleAdsNameSuffix = %q, want %q", tc.name, got, tc.want)
		}
	}
}
