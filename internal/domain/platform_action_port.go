// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package domain

import (
	"context"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// PlatformActionRepository records who asked for a sensitive action on an ad platform (migration 000068).
type PlatformActionRepository interface {
	// Begin records the action before the platform is called and returns the row's id.
	Begin(ctx context.Context, a model.PlatformAction) (id string, err error)
	// Finish records how it ended. A targetID of "" keeps the one Begin stored.
	Finish(ctx context.Context, id string, outcome model.PlatformActionOutcome, targetID string) error
}

// PlatformActionRetention is how long a recorded action is kept, counted from when it was asked for. A row names a
// person, so it is not kept for ever; a year covers a full cycle of yearly events and any question about its spend.
const PlatformActionRetention = 365 * 24 * time.Hour

// PlatformActionPruner deletes recorded actions past their retention.
type PlatformActionPruner interface {
	// PrunePlatformActions deletes at most limit rows older than olderThan, oldest first, and returns how many. A
	// window or limit that is not positive is refused.
	PrunePlatformActions(ctx context.Context, olderThan time.Duration, limit int) (int64, error)
}
