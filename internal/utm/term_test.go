// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package utm

import "testing"

func TestCampaignNameTerm(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"pipes become underscores, spaces hyphens", "Events | KubeCon Japan 2026 | APAC | Conversions", "events_kubecon-japan-2026_apac_conversions"},
		{"a plus is dropped, leaving one hyphen", "Events | KubeCon + CloudNativeCon NA 2027 | NA", "events_kubecon-cloudnativecon-na-2027_na"},
		{"an ampersand is dropped, attached or spaced", "Events | Open Source & AI Summit | R&D", "events_open-source-ai-summit_r-d"},
		{"a name of only dropped characters is empty", " + & ", ""},
		{"runs of whitespace fold to one hyphen", "  Open   Source\tSummit  ", "open-source-summit"},
		{"empty stays empty", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := CampaignNameTerm(tc.in); got != tc.want {
				t.Errorf("CampaignNameTerm(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
