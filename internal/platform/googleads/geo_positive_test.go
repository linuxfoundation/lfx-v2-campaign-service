// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

// #812: GeoCriterionIDs mixes excluded locations in with the ones that bound where a campaign
// serves, so Display and Demand Gen also record the bounding ones on their own. The activation
// gate reads that record to refuse a campaign carrying exclusions alone.

func TestPositiveGeoIDs(t *testing.T) {
	plan := geoPlan{included: []string{"2840"}, excluded: []string{"2156"}, proximity: make([]proximityInfo, 1)}
	cases := []struct {
		name string
		plan geoPlan
		ids  []string
		want *[]string
	}{
		{"included, excluded and proximity", plan, []string{"1", "2", "3"}, &[]string{"1", "3"}},
		{"exclusions alone", geoPlan{excluded: []string{"2156"}}, []string{"2"}, &[]string{}},
		{"a length that does not match the plan records nothing", plan, []string{"1"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := positiveGeoIDs(tc.plan, tc.ids); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("positiveGeoIDs = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCreateDisplayCampaign_RecordsPositiveGeoCriteriaApart(t *testing.T) {
	for _, tc := range []struct {
		name     string
		included []string
		want     int
	}{{"targeted and excluded", []string{"US"}, 1}, {"exclusions alone", nil, 0}, {"no geo at all", nil, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			criteriaH, _ := criteriaCapture()
			srv := demandGenTLSServer(t, criteriaCascade(t, displayImages(t), criteriaH))
			in := displayInput(srv.URL)
			in.GeoTargets = tc.included
			if tc.name != "no geo at all" {
				in.ExcludedGeoTargets = []string{"CN"}
			}
			res, err := demandGenClient(t, srv).CreateDisplayCampaign(context.Background(), in)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if res.PositiveGeoCriterionIDs == nil {
				t.Fatalf("PositiveGeoCriterionIDs not recorded; GeoCriterionIDs = %v", res.GeoCriterionIDs)
			}
			if got := len(*res.PositiveGeoCriterionIDs); got != tc.want {
				t.Errorf("positive = %v, want %d of GeoCriterionIDs %v", *res.PositiveGeoCriterionIDs, tc.want, res.GeoCriterionIDs)
			}
			// The closing step agrees with the gate: exclusions alone are "no geo targeting set".
			if got := strings.Contains(strings.Join(res.Steps, "\n"), "no geo targeting set"); got != (tc.want == 0) {
				t.Errorf("closing step says no geo = %v, want %v; steps %v", got, tc.want == 0, res.Steps)
			}
			if tc.want == 1 && (*res.PositiveGeoCriterionIDs)[0] != res.GeoCriterionIDs[0] {
				t.Errorf("positive %v is not the targeted criterion of %v", *res.PositiveGeoCriterionIDs, res.GeoCriterionIDs)
			}
		})
	}
}

func TestCreateDemandGenCampaign_RecordsPositiveGeoCriteriaApart(t *testing.T) {
	h, _ := capturedMutate(2, adGroupCriterionName)
	c := newGeoClient(t, failHandler(t, "campaignCriteria:mutate"), h)
	in := sampleInput()
	in.GeoTargets = []string{"DE"}
	in.ExcludedGeoTargets = []string{"BR"}
	res, err := c.CreateDemandGenCampaign(context.Background(), in)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.PositiveGeoCriterionIDs == nil || !reflect.DeepEqual(*res.PositiveGeoCriterionIDs, []string{"900"}) {
		t.Errorf("PositiveGeoCriterionIDs = %v, want [900] (the DE criterion, not the BR exclusion 901)", res.PositiveGeoCriterionIDs)
	}
}

// An untargeted Demand Gen create records that nothing bounds it, so the activation gate decides
// from this record rather than from a config snapshot a caller can rewrite.
func TestCreateDemandGenCampaign_UntargetedRecordsAnEmptyPositiveList(t *testing.T) {
	c := newGeoClient(t, failHandler(t, "campaignCriteria:mutate"), failHandler(t, "adGroupCriteria:mutate"))
	res, err := c.CreateDemandGenCampaign(context.Background(), sampleInput())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.PositiveGeoCriterionIDs == nil || len(*res.PositiveGeoCriterionIDs) != 0 {
		t.Errorf("PositiveGeoCriterionIDs = %v, want a recorded empty list", res.PositiveGeoCriterionIDs)
	}
}
