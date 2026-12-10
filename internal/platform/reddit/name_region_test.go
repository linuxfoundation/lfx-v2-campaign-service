// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"strings"
	"testing"
)

// TestCreateCampaign_RegionFromTheCountryTable: the campaign POST's Region segment is the first
// country nameregion lists (#726), so a Madrid event targeting Spain is EMEA rather than Global.
func TestCreateCampaign_RegionFromTheCountryTable(t *testing.T) {
	for _, tc := range []struct {
		name string
		geo  []string
		want string
	}{
		{"a Madrid event", []string{"ES", "FR"}, "EMEA"},
		{"Portugal", []string{"PT"}, "EMEA"},
		{"Ireland", []string{"IE"}, "EMEA"},
		{"India keeps its own region", []string{"IN"}, "India"},
		{"an unlisted first country is passed over", []string{"PY", "PL"}, "EMEA"},
		{"only unlisted countries", []string{"PY"}, "Global"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, bodies, cleanup := newBodyCaptureServers(t)
			defer cleanup()
			in := validRedditInput()
			in.GeoTargets = tc.geo
			if _, err := c.CreateCampaign(context.Background(), in); err != nil {
				t.Fatalf("CreateCampaign: %v", err)
			}
			campaign, _ := bodies()
			if name, _ := campaign["name"].(string); !strings.Contains(name, " | "+tc.want+" | ") {
				t.Errorf("campaign name %q, want the %s region segment", name, tc.want)
			}
		})
	}
}
