// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"encoding/json"
	"testing"

	connserver "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_connections/server"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// #814/#817/#818: what reaches the wire is the generated HTTP response body, snake_case with
// omitempty. A Google row carries primary_status, primary_status_reasons, the Search impression
// shares and conversion_value; a row without them (any other platform) omits every key, never
// sending null; and the totals carry conversion_value only when a row reported one.
func TestMonitorGoogleAdsAccountResponseBody_GoogleStatusFields(t *testing.T) {
	v, is := 150.5, 0.62
	rows := []model.AccountMonitorRow{
		{Metrics: model.AccountCampaignMetrics{
			PlatformCampaignID: "1", Name: "c", Status: "ENABLED", ConversionValue: &v,
			PrimaryStatus: "LIMITED", PrimaryStatusReasons: []string{"BUDGET_CONSTRAINED"},
			SearchImpressionShare: &is,
		}, PacingLabel: model.MonitorPacingNormal},
		{Metrics: model.AccountCampaignMetrics{PlatformCampaignID: "2", Name: "d", Status: "ACTIVE"}, PacingLabel: model.MonitorPacingNormal},
	}
	body := connserver.NewMonitorGoogleAdsAccountResponseBody(buildAccountMonitor("8666746580", 7, rows, nil, "", nil))
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var wire struct {
		Campaigns []map[string]json.RawMessage `json:"campaigns"`
		Totals    map[string]json.RawMessage   `json:"totals"`
	}
	if err := json.Unmarshal(b, &wire); err != nil || len(wire.Campaigns) != 2 {
		t.Fatalf("wire = %s (%v), want two campaigns", b, err)
	}
	google, other := wire.Campaigns[0], wire.Campaigns[1]
	for key, want := range map[string]string{
		"conversion_value": "150.5", "primary_status": `"LIMITED"`,
		"primary_status_reasons": `["BUDGET_CONSTRAINED"]`, "search_impression_share": "0.62",
	} {
		if got := string(google[key]); got != want {
			t.Errorf("google row %s = %s, want %s", key, got, want)
		}
	}
	for _, key := range []string{"conversion_value", "primary_status", "primary_status_reasons",
		"search_impression_share", "search_budget_lost_impression_share", "search_rank_lost_impression_share"} {
		if _, ok := other[key]; ok {
			t.Errorf("non-Google row sends %s = %s, want the key omitted", key, other[key])
		}
	}
	for _, key := range []string{"search_budget_lost_impression_share", "search_rank_lost_impression_share"} {
		if _, ok := google[key]; ok {
			t.Errorf("google row sends unread %s, want it omitted", key)
		}
	}
	if got := string(wire.Totals["conversion_value"]); got != "150.5" {
		t.Errorf("totals conversion_value = %s, want 150.5", got)
	}
}

// #818: totals.conversion_value is the rows' sum when any row reported one, absent when none did,
// and on the account-wide read the account's own figure — absent when the account read has none,
// never the listed rows' partial sum.
func TestBuildAccountMonitor_ConversionValueTotals(t *testing.T) {
	v1, v2 := 10.0, 2.5
	rows := []model.AccountMonitorRow{
		{Metrics: model.AccountCampaignMetrics{PlatformCampaignID: "1", ConversionValue: &v1}},
		{Metrics: model.AccountCampaignMetrics{PlatformCampaignID: "2", ConversionValue: &v2}},
		{Metrics: model.AccountCampaignMetrics{PlatformCampaignID: "3"}},
	}
	if got := buildAccountMonitor("a", 7, rows, nil, "", nil).Totals.ConversionValue; got == nil || *got != 12.5 {
		t.Errorf("scoped conversion_value = %v, want 12.5", got)
	}
	if got := buildAccountMonitor("a", 7, rows[2:], nil, "", nil).Totals.ConversionValue; got != nil {
		t.Errorf("conversion_value with no row reporting one = %v, want absent", *got)
	}
	account := &model.AccountDeliveryTotals{}
	if got := buildAccountMonitor("a", 7, rows, nil, "", account).Totals.ConversionValue; got != nil {
		t.Errorf("account-wide conversion_value with none on the account read = %v, want absent", *got)
	}
	account.AddConversionValue(99)
	if got := buildAccountMonitor("a", 7, rows, nil, "", account).Totals.ConversionValue; got == nil || *got != 99 {
		t.Errorf("account-wide conversion_value = %v, want the account's 99", got)
	}
}

// #814: the ad's approval and review status reach the ad strength wire, absent when not read.
func TestAdStrengthToAPI_PolicySummary(t *testing.T) {
	ap, rv := "DISAPPROVED", "REVIEWED"
	out := adStrengthToAPI(&model.CampaignAdStrength{Ads: []model.AdStrengthAd{
		{AdID: "1", ApprovalStatus: &ap, ReviewStatus: &rv},
		{AdID: "2"},
	}})
	if a := out.Ads[0]; a.ApprovalStatus == nil || *a.ApprovalStatus != ap || a.ReviewStatus == nil || *a.ReviewStatus != rv {
		t.Errorf("ad 1 policy = %v / %v, want %s / %s", a.ApprovalStatus, a.ReviewStatus, ap, rv)
	}
	if b := out.Ads[1]; b.ApprovalStatus != nil || b.ReviewStatus != nil {
		t.Errorf("ad 2 policy = %v / %v, want absent", b.ApprovalStatus, b.ReviewStatus)
	}
}
