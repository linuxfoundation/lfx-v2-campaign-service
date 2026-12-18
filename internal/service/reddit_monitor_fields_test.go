// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// #858: the Reddit ad review counts and reasons reach the monitor response, present when read (a
// measured 0 included) and absent when not.
func TestToConnAccountMonitorCampaign_RedditAdReview(t *testing.T) {
	zero, two := 0, 2
	read := toConnAccountMonitorCampaign(model.AccountMonitorRow{Metrics: model.AccountCampaignMetrics{
		PlatformCampaignID: "c1", AdsRejected: &two, AdsPendingReview: &zero, AdRejectionReasons: []string{"BROKEN_URL"},
	}})
	if read.AdsRejected == nil || *read.AdsRejected != 2 || read.AdsPendingReview == nil || *read.AdsPendingReview != 0 ||
		len(read.AdRejectionReasons) != 1 || read.AdRejectionReasons[0] != "BROKEN_URL" {
		t.Errorf("read row = rejected %v pending %v reasons %v, want 2 / 0 / [BROKEN_URL]", read.AdsRejected, read.AdsPendingReview, read.AdRejectionReasons)
	}
	notRead := toConnAccountMonitorCampaign(model.AccountMonitorRow{Metrics: model.AccountCampaignMetrics{PlatformCampaignID: "c2"}})
	if notRead.AdsRejected != nil || notRead.AdsPendingReview != nil || notRead.AdRejectionReasons != nil {
		t.Errorf("a row not read = %v / %v / %v, want all absent", notRead.AdsRejected, notRead.AdsPendingReview, notRead.AdRejectionReasons)
	}
}
