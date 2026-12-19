// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package rules

import (
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// Meta brief E4: the ad review and delivery-issue items, as a decision table. Each case reports
// the items raised beyond the base row's (which delivers and paces, so raises none).
func TestMetaActionItems_AdReview(t *testing.T) {
	zero, one, two := 0, 1, 2
	base := func() model.AccountCampaignMetrics {
		return model.AccountCampaignMetrics{PlatformCampaignID: "111", Name: "c", Status: "ACTIVE", Impressions: 100, Clicks: 10, Ctr: 10, Spend: 5}
	}
	type item struct {
		priority model.MonitorPriority
		contains string
	}
	tests := []struct {
		name string
		edit func(*model.AccountCampaignMetrics)
		want []item
	}{
		{"not read", func(*model.AccountCampaignMetrics) {}, nil},
		{"read, all zero", func(m *model.AccountCampaignMetrics) {
			m.AdsRejected, m.AdsPendingReview, m.AdsWithIssues = &zero, &zero, &zero
		}, nil},
		{"disapproved with reasons", func(m *model.AccountCampaignMetrics) {
			m.AdsRejected, m.AdRejectionReasons = &two, []string{"Alcohol", "Misleading claims"}
		}, []item{{model.MonitorPriorityHigh, "2 ad(s) disapproved by Meta's review — Alcohol; Misleading claims"}}},
		{"in review", func(m *model.AccountCampaignMetrics) { m.AdsPendingReview = &one }, []item{{model.MonitorPriorityMed, "1 ad(s) still in Meta's review"}}},
		{"ads with issues", func(m *model.AccountCampaignMetrics) {
			m.AdsWithIssues, m.AdIssueSummaries = &one, []string{"Payment issue"}
		}, []item{{model.MonitorPriorityMed, "1 ad(s) have delivery issues Meta reports — Payment issue"}}},
		{"campaign WITH_ISSUES, no read", func(m *model.AccountCampaignMetrics) { m.EffectiveStatus = "WITH_ISSUES" },
			[]item{{model.MonitorPriorityMed, "Meta reports delivery issues on this campaign"}}},
		{"paused campaign raises none", func(m *model.AccountCampaignMetrics) {
			m.Status, m.AdsRejected, m.AdsPendingReview, m.EffectiveStatus = "PAUSED", &two, &one, "WITH_ISSUES"
		}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := base()
			tc.edit(&m)
			got := metaActionItems(m, 100, model.MonitorPacingNormal, 5)
			if len(got) != len(tc.want) {
				t.Fatalf("items = %+v, want %d", got, len(tc.want))
			}
			for i, w := range tc.want {
				if got[i].Priority != w.priority || !strings.Contains(got[i].Issue, w.contains) || got[i].Action == "" {
					t.Errorf("item %d = %+v, want %s containing %q", i, got[i], w.priority, w.contains)
				}
			}
		})
	}
}

// The review items sit beside the zero-delivery item, never replacing it.
func TestMetaActionItems_AdReviewKeepsZeroDelivery(t *testing.T) {
	one := 1
	m := model.AccountCampaignMetrics{PlatformCampaignID: "111", Status: "ACTIVE", AdsRejected: &one}
	got := metaActionItems(m, 0, model.MonitorPacingNormal, 0)
	if len(got) != 2 || !strings.Contains(got[0].Issue, "disapproved") || !strings.Contains(got[1].Issue, "no delivery") {
		t.Fatalf("items = %+v", got)
	}
}

// The quoted reasons or summaries are bounded: two at most, 300 bytes, and a count of the rest.
func TestMetaIssueList(t *testing.T) {
	if got := metaIssueList([]string{"a", "b", "c", "d"}); got != "a; b and 2 more" {
		t.Errorf("got %q", got)
	}
	long := strings.Repeat("é", 1000)
	got := metaIssueList([]string{long, long, long})
	if !strings.HasSuffix(got, "… and 1 more") || len(got) > 300+len("… and 1 more") {
		t.Errorf("got %d bytes: %q", len(got), got[len(got)-20:])
	}
	if got := metaIssueList([]string{"only"}); got != "only" {
		t.Errorf("got %q", got)
	}
}
