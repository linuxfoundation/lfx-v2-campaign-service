// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	briefsserver "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_briefs/server"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// Meta brief E4: the Meta ad review counts, issue summaries and the campaign's effective_status
// reach the monitor response, present when read (a measured 0 included) and absent when not.
func TestToConnAccountMonitorCampaign_MetaAdReview(t *testing.T) {
	zero, one := 0, 1
	read := toConnAccountMonitorCampaign(model.AccountMonitorRow{Metrics: model.AccountCampaignMetrics{
		PlatformCampaignID: "c1", AdsRejected: &one, AdsPendingReview: &zero, AdsWithIssues: &one,
		AdRejectionReasons: []string{"Alcohol"}, AdIssueSummaries: []string{"Payment issue"}, EffectiveStatus: "WITH_ISSUES",
	}})
	if read.AdsWithIssues == nil || *read.AdsWithIssues != 1 || len(read.AdIssueSummaries) != 1 || read.AdIssueSummaries[0] != "Payment issue" ||
		read.EffectiveStatus == nil || *read.EffectiveStatus != "WITH_ISSUES" || *read.AdsRejected != 1 || *read.AdsPendingReview != 0 {
		t.Errorf("read row = %+v", read)
	}
	notRead := toConnAccountMonitorCampaign(model.AccountMonitorRow{Metrics: model.AccountCampaignMetrics{PlatformCampaignID: "c2"}})
	if notRead.AdsWithIssues != nil || notRead.AdIssueSummaries != nil || notRead.EffectiveStatus != nil {
		t.Errorf("a row not read = %+v, want all absent", notRead)
	}
}

// Meta brief E4/E5: the ads read renders each ad's review reasons, issues and rankings, and leaves
// them absent when Meta reported none.
func TestListMetaAds_RendersReviewIssuesAndRankings(t *testing.T) {
	code := int64(1815869)
	quality, engagement, conversion := "ABOVE_AVERAGE", "AVERAGE", "BELOW_AVERAGE_35"
	d := &adDispatcher{read: &model.MetaAds{
		PlatformCampaignID: "555", AdSetID: "888", Window: model.MetricsWindowLast7Days, Currency: "USD",
		ReadAt: time.Date(2026, 10, 15, 9, 30, 0, 0, time.UTC),
		Ads: []model.MetaAd{{
			ID: "901", Listed: true,
			ReviewReasons:  []model.MetaAdReviewReason{{Scope: "global", Key: "Alcohol"}},
			Issues:         []model.MetaDeliveryIssue{{Code: &code, Summary: "Payment issue", Type: "HARD_ERROR"}},
			QualityRanking: &quality, EngagementRateRanking: &engagement, ConversionRateRanking: &conversion,
		}},
	}}
	s, _ := adSetService(metaCampaignRow(), model.ProviderMetaAds, d)
	res, err := s.ListMetaAds(context.Background(), adsPayload())
	if err != nil {
		t.Fatalf("ListMetaAds: %v", err)
	}
	body, _ := json.Marshal(briefsserver.NewListMetaAdsResponseBody(res))
	for _, want := range []string{
		`"review_reasons":[{"scope":"global","key":"Alcohol"}]`,
		`"issues":[{"error_code":1815869,"error_summary":"Payment issue","error_type":"HARD_ERROR"}]`,
		`"quality_ranking":"ABOVE_AVERAGE"`, `"engagement_rate_ranking":"AVERAGE"`, `"conversion_rate_ranking":"BELOW_AVERAGE_35"`,
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("wire body %s lacks %s", body, want)
		}
	}
}
