// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"testing"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// #819/#820: the LinkedIn creative count and lead counts reach the monitor response. Each is
// absent when not read (nil) and present when read, a measured 0 included — a 0 is what raises
// "No ad creatives", so it must never be confused with "not read".
func TestToConnAccountMonitorCampaign_CreativeCountAndLeads(t *testing.T) {
	zero, three := 0, 3
	leads, opens := int64(0), int64(12)
	read := toConnAccountMonitorCampaign(model.AccountMonitorRow{Metrics: model.AccountCampaignMetrics{
		PlatformCampaignID: "612345001", CreativeCount: &three, Leads: &leads, LeadFormOpens: &opens,
	}})
	if read.CreativeCount == nil || *read.CreativeCount != 3 || read.Leads == nil || *read.Leads != 0 ||
		read.LeadFormOpens == nil || *read.LeadFormOpens != 12 {
		t.Errorf("read row = creatives %v leads %v opens %v, want 3 / 0 / 12", read.CreativeCount, read.Leads, read.LeadFormOpens)
	}
	measuredZero := toConnAccountMonitorCampaign(model.AccountMonitorRow{Metrics: model.AccountCampaignMetrics{
		PlatformCampaignID: "612345002", CreativeCount: &zero,
	}})
	if measuredZero.CreativeCount == nil || *measuredZero.CreativeCount != 0 {
		t.Errorf("a measured zero creative count = %v, want a present 0", measuredZero.CreativeCount)
	}
	notRead := toConnAccountMonitorCampaign(model.AccountMonitorRow{Metrics: model.AccountCampaignMetrics{
		PlatformCampaignID: "612345003", Status: "PAUSED",
	}})
	if notRead.CreativeCount != nil || notRead.Leads != nil || notRead.LeadFormOpens != nil {
		t.Errorf("a row read for none = creatives %v leads %v opens %v, want all absent", notRead.CreativeCount, notRead.Leads, notRead.LeadFormOpens)
	}
}

// #820/#821: the campaign metrics response carries LinkedIn's lead counts and the currency its
// cost is in, and leaves both absent for a channel that sets neither.
func TestBriefService_GetCampaignMetrics_LeadsAndCurrency(t *testing.T) {
	get := func(t *testing.T, m *model.CampaignMetrics) *briefs.CampaignMetrics {
		t.Helper()
		camp := &model.Campaign{
			ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderLinkedInAds,
			PlatformCampaignID: "555", Status: model.CampaignStatusCreated, Version: 1,
		}
		res, err := newMetricsService(camp, &metricsOnlyDispatcher{metrics: m}).GetCampaignMetrics(context.Background(),
			&briefs.GetCampaignMetricsPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1"})
		if err != nil {
			t.Fatalf("GetCampaignMetrics: %v", err)
		}
		return res
	}
	leads, opens := int64(4), int64(10)
	got := get(t, &model.CampaignMetrics{CampaignID: "555", Impressions: 100, Clicks: 10, CostMicros: 5_000_000,
		Currency: "EUR", Leads: &leads, LeadFormOpens: &opens})
	if got.Currency == nil || *got.Currency != "EUR" || got.Leads == nil || *got.Leads != 4 ||
		got.LeadFormOpens == nil || *got.LeadFormOpens != 10 {
		t.Errorf("result = currency %v leads %v opens %v, want EUR / 4 / 10", got.Currency, got.Leads, got.LeadFormOpens)
	}
	none := get(t, &model.CampaignMetrics{CampaignID: "555", Impressions: 100, Clicks: 10})
	if none.Currency != nil || none.Leads != nil || none.LeadFormOpens != nil {
		t.Errorf("unset fields = currency %v leads %v opens %v, want all absent", none.Currency, none.Leads, none.LeadFormOpens)
	}
}

// #874: the LinkedIn creative review reaches the monitor response with its stable and raw fields,
// empty strings absent, and is absent when it was not read.
func TestToConnAccountMonitorCampaign_CreativeReview(t *testing.T) {
	notServing := false
	read := toConnAccountMonitorCampaign(model.AccountMonitorRow{Metrics: model.AccountCampaignMetrics{
		PlatformCampaignID: "612345001",
		CreativeReview: &model.LinkedInCreativeReview{
			ServingState: model.LinkedInServingStateAllRejected, Rejected: 1, Archived: 1, CreativesTruncated: true,
			Creatives: []model.LinkedInCreativeStatus{{
				CreativeID: "77", State: model.LinkedInCreativeRejected, ReviewStatus: "rejected", ReviewStatusRaw: "REJECTED",
				RejectionReasons: []string{"TEST_ADS"}, IsServing: &notServing,
				ServingHoldReasons: []string{"rejected"}, ServingHoldReasonsRaw: []string{"REJECTED"},
			}},
		},
	}})
	rv := read.CreativeReview
	if rv == nil || rv.ServingState != "all_rejected" || rv.Rejected != 1 || rv.Archived != 1 || !rv.CreativesTruncated || len(rv.Creatives) != 1 {
		t.Fatalf("review = %+v", rv)
	}
	c := rv.Creatives[0]
	if c.CreativeID != "77" || c.State != "rejected" || c.ReviewStatus == nil || *c.ReviewStatus != "rejected" ||
		c.ReviewStatusRaw == nil || *c.ReviewStatusRaw != "REJECTED" || c.IsServing == nil || *c.IsServing ||
		len(c.RejectionReasons) != 1 || c.ServingHoldReasons[0] != "rejected" || c.ServingHoldReasonsRaw[0] != "REJECTED" {
		t.Errorf("creative = %+v", c)
	}
	if c.IntendedStatus != nil {
		t.Errorf("intended status = %q, want absent for an empty value", *c.IntendedStatus)
	}
	notRead := toConnAccountMonitorCampaign(model.AccountMonitorRow{Metrics: model.AccountCampaignMetrics{PlatformCampaignID: "612345003"}})
	if notRead.CreativeReview != nil {
		t.Errorf("not read: review = %+v, want absent", notRead.CreativeReview)
	}
}
