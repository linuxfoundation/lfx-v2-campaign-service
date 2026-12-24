// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"strings"
	"sync"
	"testing"
)

// C16 (#1106): optimizedTargetingEnabled on every Demand Gen ad group, when asked.

// demandGenAdGroupCreates returns every ad group create the Demand Gen cascade sent.
func demandGenAdGroupCreates(t *testing.T, in CampaignInput) ([]map[string]any, *CampaignResult) {
	t.Helper()
	var mu sync.Mutex
	var paths []string
	var bodies []map[string]any
	srv := captureServer(t, &bodies, &paths, &mu)
	t.Cleanup(srv.Close)
	res, err := newDemandGenClient(t, srv.URL).CreateDemandGenCampaign(context.Background(), in)
	if err != nil {
		t.Fatalf("CreateDemandGenCampaign: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	var out []map[string]any
	for i, p := range paths {
		if !strings.HasSuffix(p, "adGroups:mutate") {
			continue
		}
		ops, _ := bodies[i]["operations"].([]any)
		for _, op := range ops {
			create, _ := op.(map[string]any)["create"].(map[string]any)
			out = append(out, create)
		}
	}
	if len(out) == 0 {
		t.Fatal("no adGroups:mutate was sent")
	}
	return out, res
}

func TestCreateDemandGenCampaign_OptimizedTargetingReachesTheAdGroup(t *testing.T) {
	in := demandGenInput()
	in.DemandGenOptimizedTargeting = true
	groups, res := demandGenAdGroupCreates(t, in)
	for _, g := range groups {
		if g["optimizedTargetingEnabled"] != true {
			t.Errorf("ad group create = %v, want optimizedTargetingEnabled true", g)
		}
	}
	var found bool
	for _, s := range res.Steps {
		if strings.HasPrefix(s, demandGenOptimizedTargetingOnStep) {
			found = true
		}
	}
	if !found {
		t.Errorf("steps = %v, want the optimized targeting line", res.Steps)
	}
}

// Off, the default, sends no key, so the ad group is the one sent before C16.
func TestCreateDemandGenCampaign_NoOptimizedTargetingSendsNone(t *testing.T) {
	groups, res := demandGenAdGroupCreates(t, demandGenInput())
	for _, g := range groups {
		if _, ok := g["optimizedTargetingEnabled"]; ok {
			t.Errorf("ad group create = %v, want no optimizedTargetingEnabled key by default", g)
		}
	}
	for _, s := range res.Steps {
		if strings.HasPrefix(s, "Optimized targeting") {
			t.Errorf("steps = %v, want no optimized targeting line", res.Steps)
		}
	}
}

func TestValidateGoogleChannelSettings_DemandGenOptimizedTargetingIsDemandGenOnly(t *testing.T) {
	in := CampaignInput{DemandGenOptimizedTargeting: true}
	if err := validateGoogleChannelSettings(campaignKindDemandGen, in); err != nil {
		t.Errorf("Demand Gen: %v", err)
	}
	for _, kind := range []string{campaignKindSearch, campaignKindDisplay, campaignKindPerformanceMax, campaignKindVideo} {
		if err := validateGoogleChannelSettings(kind, in); err == nil || !strings.Contains(err.Error(), "DemandGenOptimizedTargeting is not supported on "+kind) {
			t.Errorf("%s: err = %v, want refused", kind, err)
		}
	}
}

// Every named group gets the setting and its own step line, not only the first.
func TestCreateDemandGenCampaign_OptimizedTargetingReachesEveryAdGroup(t *testing.T) {
	rig, c, base := newDGRig(t, twoGroupImages(t), nil)
	in := twoGroupInput(base)
	in.DemandGenOptimizedTargeting = true
	res, err := c.CreateDemandGenCampaign(context.Background(), in)
	if err != nil {
		t.Fatalf("CreateDemandGenCampaign: %v", err)
	}
	groups := rig.sent("adGroups:mutate")
	if len(groups) != 2 {
		t.Fatalf("adGroups:mutate sent %d times, want 2", len(groups))
	}
	for i, g := range groups {
		if !strings.Contains(string(g), `"optimizedTargetingEnabled":true`) {
			t.Errorf("ad group %d create = %s, want optimizedTargetingEnabled true", i, g)
		}
	}
	var lines int
	for _, s := range res.Steps {
		if strings.HasPrefix(s, demandGenOptimizedTargetingOnStep) {
			lines++
		}
	}
	if lines != 2 {
		t.Errorf("steps = %v, want one optimized targeting line per group (2), got %d", res.Steps, lines)
	}
}
