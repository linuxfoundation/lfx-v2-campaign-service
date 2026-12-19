// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"log/slog"
	"os"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// redditAdReviewReader is the part of reddit.Client the monitor's ad review read uses.
type redditAdReviewReader interface {
	ReadAdReview(ctx context.Context, accountID string) (map[string]reddit.AdReview, error)
}

// The ad review read shares the monitor call's deadline (the orchestrator's accountsCallTimeout,
// 20 s) with the reads that come after it: the account-wide totals and the currency. So it gets at
// most redditAdReviewTimeout, and is skipped when less than that plus redditAdReviewReserve is left,
// which keeps the essential reads from being starved by an optional one. Vars so tests can shorten
// them.
var (
	redditAdReviewTimeout = 5 * time.Second
	redditAdReviewReserve = 8 * time.Second
)

// readRedditAdReview runs the account monitor's ad review read (#858) when the deployment opts in
// (REDDIT_MONITOR_AD_REVIEW_ENABLED, exact "true"). nil means not read: the flag is off, too little
// of the call's deadline is left, or the read failed. It is best-effort, like LinkedIn's creative
// counts: the monitor's own reads have already succeeded, so a skip or failure is logged, without
// upstream text, and leaves every row's review unknown.
func readRedditAdReview(ctx context.Context, client redditAdReviewReader, projectID, accountID string) map[string]reddit.AdReview {
	if os.Getenv(constants.EnvRedditMonitorAdReviewEnabled) != "true" {
		return nil
	}
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) < redditAdReviewTimeout+redditAdReviewReserve {
		slog.WarnContext(ctx, "reddit monitor: ad review was not read; campaigns get no rejected-ads check",
			"project_id", projectID, "reason", "deadline_reserved")
		return nil
	}
	rctx, cancel := context.WithTimeout(ctx, redditAdReviewTimeout)
	defer cancel()
	review, err := client.ReadAdReview(rctx, accountID)
	if err != nil {
		slog.WarnContext(ctx, "reddit monitor: ad review was not read; campaigns get no rejected-ads check",
			"project_id", projectID, "reason", adReviewFailureReason(ctx, rctx))
		return nil
	}
	return review
}

// adReviewFailureReason names a failed ad review read (Reddit's, and Meta's in
// meta_ad_review.go) from a fixed vocabulary, so the log line never carries the error, which can
// quote the platform's body.
func adReviewFailureReason(ctx, rctx context.Context) string {
	switch {
	case ctx.Err() != nil:
		return "request_canceled"
	case rctx.Err() != nil:
		return "timed_out"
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
