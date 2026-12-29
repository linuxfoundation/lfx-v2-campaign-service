// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"testing"
)

// A lead generation create (#946) is Reddit's LEAD_GENERATION objective optimizing toward the
// pixel's LEAD event with a CPM bid, on the campaign and the ad group alike, and records LEAD as
// the event its metrics count.
func TestCreateCampaign_LeadGeneration(t *testing.T) {
	s := &redditBiddingServer{}
	res, err := s.client(t).CreateCampaign(context.Background(), redditBiddingInput("lead_generation", 0))
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	campaign, adGroup, _ := s.snapshot()
	if campaign["objective"] != "LEAD_GENERATION" || campaign["optimization_goal"] != "LEAD" || campaign["bid_type"] != "CPM" {
		t.Fatalf("campaign objective=%v goal=%v bid_type=%v, want LEAD_GENERATION LEAD CPM", campaign["objective"], campaign["optimization_goal"], campaign["bid_type"])
	}
	// #1174: Reddit refuses the campaign without it. Under CBO the ad group inherits it.
	if campaign["view_through_conversion_type"] != "SEVEN_DAY_CLICKS_ONE_DAY_VIEW" {
		t.Fatalf("view_through_conversion_type = %v, want SEVEN_DAY_CLICKS_ONE_DAY_VIEW", campaign["view_through_conversion_type"])
	}
	if v, has := adGroup["view_through_conversion_type"]; has {
		t.Fatalf("ad group sent view_through_conversion_type = %v under CBO", v)
	}
	if adGroup["optimization_goal"] != "LEAD" {
		t.Fatalf("ad group optimization_goal = %v, want LEAD", adGroup["optimization_goal"])
	}
	if res.ConversionEvent != "LEAD" {
		t.Fatalf("ConversionEvent = %q, want LEAD", res.ConversionEvent)
	}
}

func TestCountedConversionEvent_LeadGeneration(t *testing.T) {
	if got := CountedConversionEvent("lead_generation", ""); got != "LEAD" {
		t.Fatalf("CountedConversionEvent(lead_generation) = %q, want LEAD", got)
	}
}
