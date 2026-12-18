// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

type fakeAdReviewReader struct {
	review map[string]reddit.AdReview
	err    error
	calls  int
}

func (f *fakeAdReviewReader) ReadAdReview(context.Context, string) (map[string]reddit.AdReview, error) {
	f.calls++
	return f.review, f.err
}

// The ad review read runs only behind REDDIT_MONITOR_AD_REVIEW_ENABLED, and a failed read leaves
// every row's review unknown rather than zero (#858).
func TestReadRedditAdReview_Gate(t *testing.T) {
	for _, tc := range []struct {
		name, flag string
		err        error
		wantCalls  int
		wantRead   bool
	}{
		{"off", "", nil, 0, false},
		{"not exactly true", "TRUE", nil, 0, false},
		{"on", "true", nil, 1, true},
		{"on, the read failed", "true", errors.New("boom"), 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvRedditMonitorAdReviewEnabled, tc.flag)
			f := &fakeAdReviewReader{review: map[string]reddit.AdReview{}, err: tc.err}
			got := readRedditAdReview(context.Background(), f, "t2_acct")
			if f.calls != tc.wantCalls || (got != nil) != tc.wantRead {
				t.Fatalf("calls = %d, read = %v; want %d, %v", f.calls, got != nil, tc.wantCalls, tc.wantRead)
			}
		})
	}
}

func TestApplyRedditAdReview(t *testing.T) {
	review := map[string]reddit.AdReview{"c1": {Rejected: 2, PendingApproval: 1, RejectionReasons: []string{"BROKEN_URL"}}}

	row := model.AccountCampaignMetrics{PlatformCampaignID: "c1"}
	applyRedditAdReview(&row, review)
	if row.AdsRejected == nil || *row.AdsRejected != 2 || row.AdsPendingReview == nil || *row.AdsPendingReview != 1 ||
		len(row.AdRejectionReasons) != 1 || row.AdRejectionReasons[0] != "BROKEN_URL" {
		t.Fatalf("row = %+v, want 2 rejected, 1 pending, BROKEN_URL", row)
	}

	absent := model.AccountCampaignMetrics{PlatformCampaignID: "c2"}
	applyRedditAdReview(&absent, review)
	if absent.AdsRejected == nil || *absent.AdsRejected != 0 || absent.AdsPendingReview == nil || *absent.AdsPendingReview != 0 {
		t.Fatalf("a campaign absent from a completed read = %+v, want measured zeros", absent)
	}

	for name, tc := range map[string]struct {
		row    model.AccountCampaignMetrics
		review map[string]reddit.AdReview
	}{
		"not read":     {model.AccountCampaignMetrics{PlatformCampaignID: "c1"}, nil},
		"fetch failed": {model.AccountCampaignMetrics{PlatformCampaignID: "c1", FetchFailed: true}, review},
	} {
		applyRedditAdReview(&tc.row, tc.review)
		if tc.row.AdsRejected != nil || tc.row.AdsPendingReview != nil {
			t.Fatalf("%s: row = %+v, want the review unknown", name, tc.row)
		}
	}
}
