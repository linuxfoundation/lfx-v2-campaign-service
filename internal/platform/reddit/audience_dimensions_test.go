// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

// Placement, region, DMA and interest (#863). The values below are the ones Reddit's published
// Ads API v3 document gives for those Metric properties (PLACEMENT's enum FEED / COMMENTS_PAGE,
// region "CA", DMA "641", interest "gaming_v2"); they prove agreement with that schema, not with a
// live account.

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// extraAudience answers the four added breakdowns, and the default three as healthyAudience does.
func extraAudience(campaignID, breakdown string) (int, string) {
	switch breakdown {
	case "PLACEMENT":
		return http.StatusOK, audienceReport(
			audienceRow(campaignID, "placement", `"FEED"`, 800, 40, 4_000_000),
			audienceRow(campaignID, "placement", `"COMMENTS_PAGE"`, 200, 10, 1_000_000))
	case "REGION":
		return http.StatusOK, audienceReport(audienceRow(campaignID, "region", `"CA"`, 1000, 40, 4_000_000))
	case "DMA":
		return http.StatusOK, audienceReport(audienceRow(campaignID, "dma", `"641"`, 1000, 40, 4_000_000))
	case "INTEREST":
		return http.StatusOK, audienceReport(audienceRow(campaignID, "interest", `"gaming_v2"`, 1000, 40, 4_000_000))
	}
	return healthyAudience(campaignID, breakdown)
}

// Each added dimension sends breakdowns [CAMPAIGN_ID, X] with X echoed in fields, and parses the
// row key Reddit's Metric schema names for it.
func TestGetAudienceInsights_ExtraDimensions(t *testing.T) {
	for _, tc := range []struct {
		dimension, breakdown string
		want                 []AudienceBucket
	}{
		{AudienceDimensionPlacement, "PLACEMENT", []AudienceBucket{
			{Dimension: "placement", Value: "FEED", Impressions: 800, Clicks: 40, CostMicros: 4_000_000, Ctr: 0.05},
			{Dimension: "placement", Value: "COMMENTS_PAGE", Impressions: 200, Clicks: 10, CostMicros: 1_000_000, Ctr: 0.05},
		}},
		{AudienceDimensionRegion, "REGION", []AudienceBucket{{Dimension: "region", Value: "CA", Impressions: 1000, Clicks: 40, CostMicros: 4_000_000, Ctr: 0.04}}},
		{AudienceDimensionDMA, "DMA", []AudienceBucket{{Dimension: "dma", Value: "641", Impressions: 1000, Clicks: 40, CostMicros: 4_000_000, Ctr: 0.04}}},
		{AudienceDimensionInterest, "INTEREST", []AudienceBucket{{Dimension: "interest", Value: "gaming_v2", Impressions: 1000, Clicks: 40, CostMicros: 4_000_000, Ctr: 0.04}}},
	} {
		t.Run(tc.dimension, func(t *testing.T) {
			s := &audienceStub{answer: extraAudience}
			ai, err := newAudienceClient(t, s).GetAudienceInsights(context.Background(), model.MetricsWindowLast30Days, []string{"t3_a"}, tc.dimension)
			if err != nil {
				t.Fatalf("GetAudienceInsights: %v", err)
			}
			if len(ai.Buckets) != len(tc.want) {
				t.Fatalf("buckets = %+v, want %+v", ai.Buckets, tc.want)
			}
			for i := range tc.want {
				if ai.Buckets[i] != tc.want[i] {
					t.Errorf("bucket %d = %+v, want %+v", i, ai.Buckets[i], tc.want[i])
				}
			}
			reqs := s.requests()
			if len(reqs) != 1 {
				t.Fatalf("requests = %d, want 1", len(reqs))
			}
			if got := strings.Join(reqs[0].Data.Breakdowns, ","); got != "CAMPAIGN_ID,"+tc.breakdown {
				t.Errorf("breakdowns = %s, want CAMPAIGN_ID,%s", got, tc.breakdown)
			}
			if got, want := strings.Join(reqs[0].Data.Fields, ","), "CAMPAIGN_ID,IMPRESSIONS,CLICKS,SPEND,"+tc.breakdown; got != want {
				t.Errorf("fields = %s, want %s", got, want)
			}
		})
	}
}

// A value outside audienceValueRE fails the whole read for each added dimension, as it does for
// country and community.
func TestGetAudienceInsights_ExtraDimensionValueOutsideCharsetFails(t *testing.T) {
	for dim, key := range map[string]string{
		AudienceDimensionPlacement: "placement",
		AudienceDimensionRegion:    "region",
		AudienceDimensionDMA:       "dma",
		AudienceDimensionInterest:  "interest",
	} {
		t.Run(dim, func(t *testing.T) {
			s := &audienceStub{answer: func(id, _ string) (int, string) {
				return http.StatusOK, audienceReport(audienceRow(id, key, `"<b>x</b>"`, 1, 1, 1))
			}}
			ai, err := newAudienceClient(t, s).GetAudienceInsights(context.Background(), model.MetricsWindowLast30Days, []string{"t3_a"}, dim)
			if err == nil || ai != nil {
				t.Fatalf("got (%+v, %v), want a refusal", ai, err)
			}
			if strings.Contains(err.Error(), "<b>") {
				t.Errorf("error quotes the refused value: %v", err)
			}
		})
	}
}

// Buckets come back grouped by dimension in REQUEST order, and only the requested breakdowns are
// read; no dimensions is the default gender, country, community.
func TestGetAudienceInsights_DimensionOrderAndDefault(t *testing.T) {
	for _, tc := range []struct {
		name       string
		dimensions []string
		want       []string // dimension of each bucket group, in order
		breakdowns []string
	}{
		{"default", nil, []string{"gender", "country", "community"}, []string{"COMMUNITY", "COUNTRY", "GENDER"}},
		{"request order", []string{"interest", "gender", "region"}, []string{"interest", "gender", "region"}, []string{"GENDER", "INTEREST", "REGION"}},
		{"one core dimension", []string{"country"}, []string{"country"}, []string{"COUNTRY"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &audienceStub{answer: extraAudience}
			ai, err := newAudienceClient(t, s).GetAudienceInsights(context.Background(), model.MetricsWindowLast30Days, []string{"t3_a"}, tc.dimensions...)
			if err != nil {
				t.Fatalf("GetAudienceInsights: %v", err)
			}
			var groups []string
			for _, b := range ai.Buckets {
				if len(groups) == 0 || groups[len(groups)-1] != b.Dimension {
					groups = append(groups, b.Dimension)
				}
			}
			if strings.Join(groups, ",") != strings.Join(tc.want, ",") {
				t.Errorf("dimension order = %v, want %v", groups, tc.want)
			}
			got := map[string]bool{}
			for _, r := range s.requests() {
				got[r.Data.Breakdowns[1]] = true
			}
			if len(got) != len(tc.breakdowns) {
				t.Errorf("breakdowns requested = %v, want %v", got, tc.breakdowns)
			}
			for _, b := range tc.breakdowns {
				if !got[b] {
					t.Errorf("breakdown %s not requested (got %v)", b, got)
				}
			}
		})
	}
}

// An empty-by-content, repeated, unknown or oversized list is refused before Reddit is contacted.
func TestGetAudienceInsights_InvalidDimensionsRefusedBeforeAnyRequest(t *testing.T) {
	for _, tc := range []struct {
		name       string
		dimensions []string
	}{
		{"duplicate", []string{"gender", "gender"}},
		{"unknown", []string{"age"}},
		{"os type is not offered", []string{"os_type"}},
		{"upper-case token", []string{"GENDER"}},
		{"empty token", []string{""}},
		{"more than three", []string{"gender", "country", "community", "placement"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &audienceStub{answer: extraAudience}
			ai, err := newAudienceClient(t, s).GetAudienceInsights(context.Background(), model.MetricsWindowLast30Days, []string{"t3_a"}, tc.dimensions...)
			if !errors.Is(err, ErrAudienceDimensionsInvalid) || ai != nil {
				t.Errorf("got (%+v, %v), want ErrAudienceDimensionsInvalid", ai, err)
			}
			if n := len(s.requests()); n != 0 {
				t.Errorf("Reddit was contacted %d time(s)", n)
			}
		})
	}
}

// The largest read this client plans — MaxAudienceDimensions breakdowns over MaxReportCampaigns
// campaigns — fits the insight sub-budget, and sends exactly that many reports.
func TestAudienceReportPlan_WithinInsightBudget(t *testing.T) {
	if got := MaxAudienceDimensions * MaxReportCampaigns; got > reportBudgetInsights {
		t.Fatalf("planned reports = %d, over the insight allowance %d", got, reportBudgetInsights)
	}
	ids := make([]string, MaxReportCampaigns)
	for i := range ids {
		ids[i] = "t3_" + strings.Repeat("d", i+1)
	}
	s := &audienceStub{answer: extraAudience}
	if _, err := newAudienceClient(t, s).GetAudienceInsights(context.Background(), model.MetricsWindowLast30Days, ids, "placement", "dma", "interest"); err != nil {
		t.Fatalf("GetAudienceInsights: %v", err)
	}
	if n := len(s.requests()); n != MaxAudienceDimensions*MaxReportCampaigns || n > reportBudgetInsights {
		t.Errorf("requests = %d, want %d (allowance %d)", n, MaxAudienceDimensions*MaxReportCampaigns, reportBudgetInsights)
	}
}
