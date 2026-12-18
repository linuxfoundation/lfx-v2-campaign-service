// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// #830: Display optimized targeting is sent explicitly on every Display ad group, and
// Performance Max final-URL expansion can be opted into. Both default to today's behaviour.

// Opted in, every Display ad group carries optimizedTargetingEnabled true and a step says so.
func TestCreateDisplayCampaign_OptimizedTargetingOnEveryGroup(t *testing.T) {
	rig, c, base := newDisplayRig(t, twoDisplayGroupImages(t), nil)
	in := twoDisplayGroupInput(base)
	in.DisplayOptimizedTargeting = true
	res, err := c.CreateDisplayCampaign(context.Background(), in)
	if err != nil {
		t.Fatalf("CreateDisplayCampaign: %v", err)
	}
	groups := rig.sent("adGroups:mutate")
	if len(groups) != 2 {
		t.Fatalf("got %d ad group creates, want 2", len(groups))
	}
	for i, body := range groups {
		if !strings.Contains(body, `"optimizedTargetingEnabled":true`) {
			t.Errorf("ad group %d create = %s, want optimizedTargetingEnabled true", i+1, body)
		}
	}
	n := 0
	for _, s := range res.Steps {
		if strings.HasPrefix(s, displayOptimizedTargetingOnStep) {
			n++
		}
	}
	if n != 2 {
		t.Errorf("steps = %v, want the optimized targeting line once per group", res.Steps)
	}
}

// Left out, the single group sends no optimizedTargetingEnabled at all — the payload every
// Display create sent before #830 — and adds no step.
func TestCreateDisplayCampaign_OptimizedTargetingDefaultsOff(t *testing.T) {
	rig, c, base := newDisplayRig(t, displayImages(t), nil)
	res, err := c.CreateDisplayCampaign(context.Background(), displayInput(base))
	if err != nil {
		t.Fatalf("CreateDisplayCampaign: %v", err)
	}
	if got := rig.sent("adGroups:mutate"); len(got) != 1 || strings.Contains(got[0], "optimizedTargetingEnabled") {
		t.Errorf("ad group create = %v, want no optimizedTargetingEnabled", got)
	}
	if containsStep(res.Steps, displayOptimizedTargetingOnStep) {
		t.Errorf("steps = %v, want no optimized targeting line by default", res.Steps)
	}
}

// True off its channel is refused before anything is sent; false is accepted anywhere.
func TestValidateGoogleChannelSettings(t *testing.T) {
	for _, tc := range []struct {
		name      string
		kind      string
		optimized bool
		expansion bool
		want      string
	}{
		{"display optimized on display", campaignKindDisplay, true, false, ""},
		{"display optimized on search", campaignKindSearch, true, false, "DisplayOptimizedTargeting is not supported on Search Campaign"},
		{"display optimized on pmax", campaignKindPerformanceMax, true, false, "DisplayOptimizedTargeting is not supported"},
		{"expansion on pmax", campaignKindPerformanceMax, false, true, ""},
		{"expansion on display", campaignKindDisplay, false, true, "PerformanceMaxFinalURLExpansion is not supported on Display Campaign"},
		{"expansion on demand gen", campaignKindDemandGen, false, true, "PerformanceMaxFinalURLExpansion is not supported"},
		{"both false on search", campaignKindSearch, false, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateGoogleChannelSettings(tc.kind, CampaignInput{DisplayOptimizedTargeting: tc.optimized, PerformanceMaxFinalURLExpansion: tc.expansion})
			if tc.want == "" && err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
			if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// Opted in, the Performance Max create sends OPTED_IN, records it, and drops the hedge that
// would tell the operator to turn expansion off.
func TestCreatePerformanceMaxCampaign_FinalURLExpansionOptIn(t *testing.T) {
	campaignH, readCampaign := capturedMutate(1, func(int) string { return "customers/1234567890/campaigns/222" })
	assetH, _ := okPMaxAssets()
	groupH, _ := okPMaxGroup()
	cascade := pmaxCascade(t, pmaxImages(t), assetH, groupH)
	srv := demandGenTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "campaigns:mutate") {
			campaignH(w, r)
			return
		}
		cascade(w, r)
	})
	c := demandGenClient(t, srv)
	in := demandGenInput()
	in.PerformanceMaxCreative = pmaxCreativeAt(srv.URL)
	in.PerformanceMaxFinalURLExpansion = true
	res, err := c.CreatePerformanceMaxCampaign(context.Background(), in)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := `"assetAutomationSettings":[{"assetAutomationType":"` + assetAutomationFinalURLExpansion +
		`","assetAutomationStatus":"` + assetAutomationOptedIn + `"}]`
	if body := readCampaign(); !strings.Contains(body, want) {
		t.Errorf("campaign create = %s, want %s", body, want)
	}
	if !containsStep(res.Steps, expansionOptedInStep) || containsStep(res.Steps, expansionOptedOutStep) {
		t.Errorf("steps = %v, want the opted-in line and not the opted-out one", res.Steps)
	}
}

// The default keeps the opt-out and its hedge; opting in sends no hedge.
func TestPerformanceMaxExpansion(t *testing.T) {
	if status, step, hedge := performanceMaxExpansion(false); status != assetAutomationOptedOut || step != expansionOptedOutStep || hedge != expansionActionRequiredIfExists {
		t.Errorf("default = %q, %q, %q, want the opt-out, its step and its hedge", status, step, hedge)
	}
	if status, step, hedge := performanceMaxExpansion(true); status != assetAutomationOptedIn || step != expansionOptedInStep || hedge != "" {
		t.Errorf("opt in = %q, %q, %q, want OPTED_IN, its step and no hedge", status, step, hedge)
	}
}
