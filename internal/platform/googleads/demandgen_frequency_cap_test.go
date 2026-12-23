// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
)

// C16 (#1106): a Demand Gen campaign's frequency cap, sent as the same one CAMPAIGN-level
// IMPRESSION entry Display sends, while DemandGenFrequencyCap is set.

// demandGenCampaignCreateBody returns the create the Demand Gen campaigns:mutate carried.
func demandGenCampaignCreateBody(t *testing.T, in CampaignInput) (map[string]any, *CampaignResult) {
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
	for i, p := range paths {
		if !strings.HasSuffix(p, "campaigns:mutate") {
			continue
		}
		ops, _ := bodies[i]["operations"].([]any)
		if len(ops) == 1 {
			create, _ := ops[0].(map[string]any)["create"].(map[string]any)
			return create, res
		}
	}
	t.Fatal("no campaigns:mutate was sent")
	return nil, nil
}

func TestCreateDemandGenCampaign_SendsTheFrequencyCapWhenEnabled(t *testing.T) {
	in := demandGenInput()
	in.FrequencyCap = &FrequencyCap{Impressions: 4, TimeUnit: "week"}
	in.DemandGenFrequencyCap = true
	create, res := demandGenCampaignCreateBody(t, in)
	got, _ := json.Marshal(create["frequencyCaps"])
	const want = `[{"cap":4,"key":{"eventType":"IMPRESSION","level":"CAMPAIGN","timeLength":1,"timeUnit":"WEEK"}}]`
	if string(got) != want {
		t.Errorf("frequencyCaps = %s, want %s", got, want)
	}
	if !hasExactStep(res.Steps, "Frequency cap: at most 4 impressions per user per week") {
		t.Errorf("steps = %v, want the frequency cap line", res.Steps)
	}
}

// No cap, the default, leaves the create byte-identical to the one sent before C16.
func TestCreateDemandGenCampaign_NoFrequencyCapSendsNone(t *testing.T) {
	in := demandGenInput()
	in.DemandGenFrequencyCap = true
	create, res := demandGenCampaignCreateBody(t, in)
	if _, ok := create["frequencyCaps"]; ok {
		t.Errorf("create = %v, want no frequencyCaps key without a cap", create)
	}
	for _, s := range res.Steps {
		if strings.HasPrefix(s, "Frequency cap") {
			t.Errorf("steps = %v, want no frequency cap line", res.Steps)
		}
	}
}

// With the flag off a Demand Gen cap is refused by the shared preflight, naming the flag; the
// flag never widens the cap past Display and Demand Gen, and still validates the cap itself.
func TestValidateFrequencyCap_DemandGenFlag(t *testing.T) {
	cap3 := &FrequencyCap{Impressions: 3, TimeUnit: "day"}
	if _, err := validateFrequencyCap(campaignKindDemandGen, cap3, false); err == nil ||
		!strings.Contains(err.Error(), `GOOGLE_ADS_DEMAND_GEN_FREQUENCY_CAP_ENABLED is not "true"`) {
		t.Errorf("flag off: err = %v, want the refusal naming the flag", err)
	}
	if got, err := validateFrequencyCap(campaignKindDemandGen, cap3, true); err != nil || len(got) != 1 || got[0].Key.TimeUnit != "DAY" {
		t.Errorf("flag on: caps %+v, err %v; want one DAY entry", got, err)
	}
	for _, kind := range []string{campaignKindSearch, campaignKindPerformanceMax, campaignKindVideo} {
		if _, err := validateFrequencyCap(kind, cap3, true); err == nil || !strings.Contains(err.Error(), "not supported on "+kind) {
			t.Errorf("%s with the Demand Gen flag on: err = %v, want still refused", kind, err)
		}
	}
	if _, err := validateFrequencyCap(campaignKindDemandGen, &FrequencyCap{Impressions: 0, TimeUnit: "day"}, true); err == nil {
		t.Error("flag on: a zero cap was accepted on Demand Gen")
	}
}
