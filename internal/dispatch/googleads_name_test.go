// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import "testing"

// #697: a convention-named campaign carries the brief id's first eight hex characters, with the
// slot version folded in as before; an unnamed one keeps the full brief id, so its names do not move.
func TestGoogleAdsNameSuffix(t *testing.T) {
	const briefID = "3F9A1C2B-77de-4c1a-9b2e-0d5c6e7f8a90"
	cases := []struct {
		name, campaignName string
		slot               int
		want               string
	}{
		{"convention name, first slot", "Events | KubeCon EU 2027", 1, "3f9a1c2b"},
		{"convention name, second slot", "Events | KubeCon EU 2027", 2, "3f9a1c2b-2"},
		{"no name keeps the brief id", "", 1, briefID},
		{"a blank name keeps the brief id", "   ", 2, briefID + "-2"},
	}
	for _, tc := range cases {
		if got := googleAdsNameSuffix(tc.campaignName, briefID, tc.slot); got != tc.want {
			t.Errorf("%s: googleAdsNameSuffix = %q, want %q", tc.name, got, tc.want)
		}
	}
}
