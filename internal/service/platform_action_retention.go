// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"log/slog"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

const (
	// platformActionSweepInterval is hourly, as the other retention sweeps are: the window is a year.
	platformActionSweepInterval = time.Hour
	// platformActionPassTimeout bounds one pass, which is one bounded DELETE.
	platformActionPassTimeout = 30 * time.Second
	// platformActionPruneLimit bounds that DELETE. A backlog drains over several passes.
	platformActionPruneLimit = 1000
)

// StartPlatformActionRetentionSweeper launches the background goroutine that deletes platform_action_log rows older
// than domain.PlatformActionRetention (#1209). The rows name a person, so they are not kept for ever.
//
// Its lifetime is StartJobRetentionSweeper's: tracked by wg, owned by sweeperCtx, which Shutdown cancels first. It
// runs on every replica; two passes that overlap only find fewer rows.
func (o *Orchestrator) StartPlatformActionRetentionSweeper(p domain.PlatformActionPruner) {
	o.startPlatformActionRetentionSweeper(p, platformActionSweepInterval)
}

func (o *Orchestrator) startPlatformActionRetentionSweeper(p domain.PlatformActionPruner, interval time.Duration) {
	o.wg.Add(1)
	go func() {
		defer o.wg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-o.sweeperCtx.Done():
				return
			case <-ticker.C:
				o.prunePlatformActions(p)
			}
		}
	}()
}

// prunePlatformActions is one pass. A failure is logged and tried again on the next tick.
func (o *Orchestrator) prunePlatformActions(p domain.PlatformActionPruner) {
	ctx, cancel := context.WithTimeout(o.sweeperCtx, platformActionPassTimeout)
	defer cancel()
	n, err := p.PrunePlatformActions(ctx, domain.PlatformActionRetention, platformActionPruneLimit)
	switch {
	case err != nil && o.sweeperCtx.Err() == nil:
		slog.ErrorContext(o.sweeperCtx, "platform action log retention sweep failed", "error", err)
	case err == nil && n > 0:
		slog.InfoContext(o.sweeperCtx, "platform action log retention sweep deleted rows", "count", n, "retention", domain.PlatformActionRetention.String())
	}
}
