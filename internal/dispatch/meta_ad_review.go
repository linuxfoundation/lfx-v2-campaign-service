// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"log/slog"
	"os"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// metaAdReviewReader is the part of meta.Client the monitor's ad review read uses.
type metaAdReviewReader interface {
	ReadAdReview(ctx context.Context, accountID string) (map[string]meta.AdReview, error)
}

// The ad review read shares the monitor call's deadline with every read before and after it, so
// it gets at most metaAdReviewTimeout and is skipped when less than that plus metaAdReviewReserve
// is left, as Reddit's (#858) is. Vars so tests can shorten them.
var (
	metaAdReviewTimeout = 5 * time.Second
	metaAdReviewReserve = 3 * time.Second
)

// readMetaAdReview runs the account monitor's ad review read (Meta brief E4) when the deployment
// opts in (META_MONITOR_AD_REVIEW_ENABLED, exact "true"). nil means not read: the flag is off, too
// little of the call's deadline is left, or the read failed. It is best-effort: the monitor's own
// reads have already succeeded, so a skip or failure is logged, without upstream text, and leaves
// every row's review unknown.
func readMetaAdReview(ctx context.Context, client metaAdReviewReader, projectID, accountID string) map[string]meta.AdReview {
	if os.Getenv(constants.EnvMetaMonitorAdReviewEnabled) != "true" {
		return nil
	}
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) < metaAdReviewTimeout+metaAdReviewReserve {
		slog.WarnContext(ctx, "meta monitor: ad review was not read; campaigns get no disapproved-ads check",
			"project_id", projectID, "reason", "deadline_reserved")
		return nil
	}
	rctx, cancel := context.WithTimeout(ctx, metaAdReviewTimeout)
	defer cancel()
	review, err := client.ReadAdReview(rctx, accountID)
	if err != nil {
		slog.WarnContext(ctx, "meta monitor: ad review was not read; campaigns get no disapproved-ads check",
			"project_id", projectID, "reason", redditAdReviewFailureReason(ctx, rctx))
		return nil
	}
	return review
}

// applyMetaAdReview sets the row's ad review fields from a completed read. A campaign absent from
// the read has no disapproved, in-review or with-issues ad, a measured zero. A fetch-failed row,
// or a read that did not run, keeps them nil.
func applyMetaAdReview(row *model.AccountCampaignMetrics, review map[string]meta.AdReview) {
	if review == nil || row.FetchFailed {
		return
	}
	r := review[row.PlatformCampaignID]
	rejected, pending, issues := r.Disapproved, r.PendingReview, r.WithIssues
	row.AdsRejected = &rejected
	row.AdsPendingReview = &pending
	row.AdsWithIssues = &issues
	if len(r.RejectionReasons) > 0 {
		row.AdRejectionReasons = append([]string(nil), r.RejectionReasons...)
	}
	if len(r.IssueSummaries) > 0 {
		row.AdIssueSummaries = append([]string(nil), r.IssueSummaries...)
	}
}

// metaAdReviewReasons copies the platform's review reasons into the domain model.
func metaAdReviewReasons(in []meta.AdReviewReason) []model.MetaAdReviewReason {
	if len(in) == 0 {
		return nil
	}
	out := make([]model.MetaAdReviewReason, len(in))
	for i, r := range in {
		out[i] = model.MetaAdReviewReason{Scope: r.Scope, Key: r.Key, Description: r.Description}
	}
	return out
}

// metaDeliveryIssues copies the platform's issues_info entries into the domain model.
func metaDeliveryIssues(in []meta.DeliveryIssue) []model.MetaDeliveryIssue {
	if len(in) == 0 {
		return nil
	}
	out := make([]model.MetaDeliveryIssue, len(in))
	for i, is := range in {
		var code *int64
		if is.Code != nil {
			n := *is.Code
			code = &n
		}
		out[i] = model.MetaDeliveryIssue{Code: code, Summary: is.Summary, Message: is.Message, Type: is.Type, Level: is.Level}
	}
	return out
}
