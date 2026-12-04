// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"log/slog"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// SetIndexWaiter injects what honours the X-Sync header. Nil, the default, ignores the header.
func (s *BriefService) SetIndexWaiter(w domain.IndexWaiter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.indexWaiter = w
}

func (s *BriefService) snapshotIndexWaiter() domain.IndexWaiter {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.indexWaiter
}

// indexSync is one write's X-Sync wait. A nil *indexSync is a write that did not ask, or whose
// ask cannot be honoured; its finish returns the write's own answer.
type indexSync struct {
	waiter domain.IndexWaiter
	wait   *domain.IndexWait
	op     string
}

// withIndexSync starts an X-Sync wait for one write when xSync is set and the service can
// honour it: the returned ctx collects the outbox rows the write queues. Otherwise ctx is
// returned unchanged, and a request that asked is logged once with the reason.
func (s *BriefService) withIndexSync(ctx context.Context, xSync bool, op string) (context.Context, *indexSync) {
	if !xSync {
		return ctx, nil
	}
	w := s.snapshotIndexWaiter()
	reason := ""
	switch {
	case s.indexingIsDisabled():
		reason = "indexing is disabled (NATS_URL is empty)"
	case w == nil:
		reason = "no index waiter is configured"
	default:
		if ok, why := w.IndexWaitEnabled(); !ok {
			reason = why
		}
	}
	if reason != "" {
		slog.WarnContext(ctx, "X-Sync requested but not honoured; answering without waiting for the search index",
			"operation", op, "reason", reason)
		return ctx, nil
	}
	ctx, wait := domain.WithIndexWait(ctx)
	return ctx, &indexSync{waiter: w, wait: wait, op: op}
}

// finish waits for the write's rows once the write has succeeded, and turns an unconfirmed
// index update into the IndexRejected or IndexPending answer. id and version name the resource
// as the success response would; version is nil for a delete. A write that failed is answered
// with its own error and is not waited for.
func (x *indexSync) finish(ctx context.Context, writeErr error, id string, version *int64) error {
	if x == nil || writeErr != nil {
		return writeErr
	}
	ids := x.wait.IDs()
	res := x.waiter.WaitForIndex(ctx, ids)
	switch res.Outcome {
	case domain.IndexWaitRejected:
		// The settle that moved the row to failed has already logged it, with the reason.
		return &briefs.IndexRejectedError{Code: "502", Message: "saved, but " + res.Reason + "; it will not be retried", ID: id, Version: version}
	case domain.IndexWaitPending:
		slog.WarnContext(ctx, "X-Sync write saved but its search index update is not confirmed; it will be delivered later",
			"operation", x.op, "object_id", id, "outbox_ids", ids, "reason", res.Reason)
		return &briefs.IndexPendingError{Code: "504", Message: "saved, but " + res.Reason + "; it will appear shortly", ID: id, Version: version}
	}
	return nil
}

// finishBrief is finish for a write answered with a brief.
func (x *indexSync) finishBrief(ctx context.Context, b *briefs.Brief, err error) (*briefs.Brief, error) {
	if err != nil || b == nil {
		return b, x.finish(ctx, err, "", nil)
	}
	if ferr := x.finish(ctx, nil, b.ID, &b.Version); ferr != nil {
		return nil, ferr
	}
	return b, nil
}

// finishCampaign is finish for a write answered with a campaign.
func (x *indexSync) finishCampaign(ctx context.Context, c *briefs.Campaign, err error) (*briefs.Campaign, error) {
	if err != nil || c == nil {
		return c, x.finish(ctx, err, "", nil)
	}
	if ferr := x.finish(ctx, nil, c.ID, &c.Version); ferr != nil {
		return nil, ferr
	}
	return c, nil
}
