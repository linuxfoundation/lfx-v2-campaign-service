// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"log/slog"
	"os"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// redditAdReviewReader is the part of reddit.Client the monitor's ad review read uses.
type redditAdReviewReader interface {
	ReadAdReview(ctx context.Context, accountID string) (map[string]reddit.AdReview, error)
}

// readRedditAdReview runs the account monitor's ad review read (#858) when the deployment opts in
// (REDDIT_MONITOR_AD_REVIEW_ENABLED, exact "true"). nil means not read: the flag is off or the read
// failed. It is best-effort, like LinkedIn's creative counts: the monitor's own reads have already
// succeeded, so a failure is logged, without upstream text, and leaves every row's review unknown.
func readRedditAdReview(ctx context.Context, client redditAdReviewReader, accountID string) map[string]reddit.AdReview {
	if os.Getenv(constants.EnvRedditMonitorAdReviewEnabled) != "true" {
		return nil
	}
	review, err := client.ReadAdReview(ctx, accountID)
	if err != nil {
		slog.WarnContext(ctx, "reddit monitor: ad review was not read; campaigns get no rejected-ads check",
			"account_id", accountID, "reason", redditAdReviewFailureReason(ctx))
		return nil
	}
	return review
}

// redditAdReviewFailureReason names a failed ad review read from a fixed vocabulary, so the log
// line never carries the error, which can quote Reddit's body.
func redditAdReviewFailureReason(ctx context.Context) string {
	if ctx.Err() != nil {
		return "request_canceled"
	}
	return "read_failed"
}

// applyRedditAdReview sets the row's ad review fields from a completed read. A campaign absent
// from the read has no rejected or pending ad, a measured zero. A fetch-failed row, or a read that
// did not run, keeps them nil.
func applyRedditAdReview(row *model.AccountCampaignMetrics, review map[string]reddit.AdReview) {
	if review == nil || row.FetchFailed {
		return
	}
	r := review[row.PlatformCampaignID]
	rejected, pending := r.Rejected, r.PendingApproval
	row.AdsRejected = &rejected
	row.AdsPendingReview = &pending
	if len(r.RejectionReasons) > 0 {
		row.AdRejectionReasons = append([]string(nil), r.RejectionReasons...)
	}
}
