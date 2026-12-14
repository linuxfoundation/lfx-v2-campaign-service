// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// A delivery that fails without a verdict from the indexer leaves its row pending for a retry.
// Before #776 that branch logged nothing, so a row re-sent hourly for days left no trace here.
// The line names the row and its resource, counts this attempt, and marks an ACK timeout.
func TestLogDeliveryFailureNamesTheRowAndTheTimeout(t *testing.T) {
	msg := &model.OutboxMessage{ID: 42, ObjectType: "campaign", ObjectID: "46961aec", Attempts: 6}

	t.Run("ack timeout", func(t *testing.T) {
		buf := captureSlog(t)
		logDeliveryFailure(context.Background(), msg,
			fmt.Errorf("indexer: lfx.index.campaign not acknowledged: %w after 50s: %w", model.ErrIndexAckTimeout, context.DeadlineExceeded))
		out := buf.String()
		for _, want := range []string{
			"level=WARN", `msg="index message delivery failed; it stays pending and retries after a backoff"`,
			"message_id=42", "object_type=campaign", "object_id=46961aec", "attempts=7", "ack_timeout=true",
			"no reply from the indexer within the wait",
		} {
			assert.Contains(t, out, want)
		}
	})
	t.Run("any other failure", func(t *testing.T) {
		buf := captureSlog(t)
		logDeliveryFailure(context.Background(), msg, errors.New("indexer: no NATS connection"))
		out := buf.String()
		assert.Contains(t, out, "ack_timeout=false")
		assert.Contains(t, out, `error="indexer: no NATS connection"`)
	})
}

// The supersede rule's guards, pinned on the SQL: only a STUCK resource (its oldest pending row
// has been tried), at most supersedeBatch of them, the replacement locked with what it replaces
// and sync_requested moved in the same statement, never a row under a live lease, never a failed or published row, rows locked
// in id order with SKIP LOCKED so two pods cannot deadlock, and published_at is never written
// (a superseded row was not delivered). The behaviour is covered against a real database in
// dbtest (index_outbox_supersede_live_test.go, index_outbox_head_of_line_live_test.go).
func TestSupersedeQueryGuards(t *testing.T) {
	for _, want := range []string{
		"h.attempts > 0",
		"LIMIT $1",
		"FOR UPDATE OF n SKIP LOCKED", // the replacement is locked with the rows it replaces
		"JOIN replacement r ON r.id = s.newest_id",
		"inherited AS (", // sync_requested moves in the same statement
		"AND n.superseded_at IS NULL\n\tRETURNING n.id",
		"o.leased_until IS NULL OR o.leased_until < clock_timestamp()",
		"o.failed_at IS NULL",
		"o.published_at IS NULL",
		"ORDER BY o.id",
		"FOR UPDATE OF o SKIP LOCKED",
		"superseded_by = d.newest_id",
	} {
		assert.Contains(t, supersedeQuery, want)
	}
	set := supersedeQuery[strings.Index(supersedeQuery, "SET superseded_at"):]
	assert.NotContains(t, set, "published_at", "a superseded row must not be marked published")
	assert.NotContains(t, set, "failed_at", "a superseded row must not be marked failed")

	for _, q := range []string{drainClaimQuery, stalePendingQuery} {
		assert.Contains(t, q, "superseded_at IS NULL", "a superseded row is settled: not claimable and not stale")
	}
	assert.Contains(t, drainClaimQuery, "p.superseded_at IS NULL", "a superseded row must not block its resource")
	assert.Equal(t, 1, strings.Count(drainClaimQuery, "q.published_at > clock_timestamp() - $5::interval"), "the publish spacing is enforced once, in the shared claim")
}
