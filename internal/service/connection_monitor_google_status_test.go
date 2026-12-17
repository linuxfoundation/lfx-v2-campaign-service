// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// #814/#817/#818: a Google row's primary status, reasons, Search impression shares and conversion
// value reach the wire, and a row without them (any other platform) omits every one of them.
func TestToConnAccountMonitorCampaign_GoogleStatusFields(t *testing.T) {
	v, is := 150.5, 0.62
	google := toConnAccountMonitorCampaign(model.AccountMonitorRow{Metrics: model.AccountCampaignMetrics{
		PlatformCampaignID: "1", Name: "c", Status: "ENABLED", ConversionValue: &v,
		PrimaryStatus: "LIMITED", PrimaryStatusReasons: []string{"BUDGET_CONSTRAINED"},
		SearchImpressionShare: &is,
	}})
	b, _ := json.Marshal(google)
	for _, want := range []string{`"ConversionValue":150.5`, `"PrimaryStatus":"LIMITED"`, `"PrimaryStatusReasons":["BUDGET_CONSTRAINED"]`, `"SearchImpressionShare":0.62`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("google row %s, want %s", b, want)
		}
	}
	if google.SearchBudgetLostImpressionShare != nil || google.SearchRankLostImpressionShare != nil {
		t.Errorf("unread shares set: %+v", google)
	}

	other := toConnAccountMonitorCampaign(model.AccountMonitorRow{Metrics: model.AccountCampaignMetrics{PlatformCampaignID: "2", Name: "c", Status: "ACTIVE"}})
	if other.ConversionValue != nil || other.PrimaryStatus != nil || other.PrimaryStatusReasons != nil || other.SearchImpressionShare != nil {
		t.Errorf("non-Google row carries Google-only fields: %+v", other)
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
