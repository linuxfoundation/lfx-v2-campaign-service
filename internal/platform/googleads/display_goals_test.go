// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// #813: a Display campaign bidding toward conversions with no conversion action inherits the
// shared ad account's goals. The create still goes ahead (the self-serve event brief seeds
// maximize conversions for everyone), but the step lines say so.

func TestDisplayAccountGoalsStep(t *testing.T) {
	cases := []struct {
		name string
		plan biddingPlan
		want bool
	}{
		{"maximize conversions, no action", biddingPlan{strategy: biddingMaximizeConversions}, true},
		{"target CPA, no action", biddingPlan{strategy: biddingTargetCPA, targetCPAMicros: 40_000_000}, true},
		{"maximize conversion value, no action", biddingPlan{strategy: biddingMaximizeConversionValue}, true},
		{"maximize conversions with an action", biddingPlan{strategy: biddingMaximizeConversions, conversionActions: []string{"customers/1/conversionActions/2"}}, false},
		{"maximize clicks bids for no conversion", biddingPlan{strategy: biddingMaximizeClicks}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := displayAccountGoalsStep(tc.plan)
			if (got != "") != tc.want {
				t.Fatalf("displayAccountGoalsStep = %q, want present=%v", got, tc.want)
			}
			if tc.want && !strings.Contains(got, "ad account's own conversion goals") {
				t.Errorf("the warning must say whose goals it bids toward, got %q", got)
			}
		})
	}
}

func TestCreateDisplayCampaign_DefaultBiddingWarnsAboutAccountGoals(t *testing.T) {
	adGroupH, _ := capturedMutate(1, displayAdGroupResource)
	assetH, _ := displayAssets()
	adH, _ := capturedMutate(1, displayAdResource)
	images := displayImages(t)
	srv := demandGenTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
		displayCascade(t, images, adGroupH, assetH, adH)(w, r)
	})
	c := demandGenClient(t, srv)

	res, err := c.CreateDisplayCampaign(context.Background(), displayInput(srv.URL))
	if err != nil {
		t.Fatalf("the create must still go ahead: %v", err)
	}
	if !strings.Contains(strings.Join(res.Steps, "\n"), "ad account's own conversion goals") {
		t.Errorf("default Display bidding with no conversion action must warn in a step line, got %v", res.Steps)
	}
	// Job polling reads Warnings, not Steps, so the warning must be there too.
	if !strings.Contains(strings.Join(res.Warnings, "\n"), "ad account's own conversion goals") {
		t.Errorf("the account-goals warning must be published in Warnings for job polling, got %v", res.Warnings)
	}
}
