// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"testing"
	"time"
)

type fakePlatformActionPruner struct{ calls chan [2]int64 }

func (f fakePlatformActionPruner) PrunePlatformActions(ctx context.Context, olderThan time.Duration, limit int) (int64, error) {
	select {
	case f.calls <- [2]int64{int64(olderThan), int64(limit)}:
	case <-ctx.Done():
	}
	return 0, errors.New("db down")
}

// The loop asks for the one-year window, goes on after a failed pass, and ends on Shutdown.
func TestPlatformActionRetentionSweeper(t *testing.T) {
	orch := NewOrchestrator(&fakeCampaignRepo{}, newFakeJobRepo(), nil)
	p := fakePlatformActionPruner{calls: make(chan [2]int64)}
	orch.startPlatformActionRetentionSweeper(p, time.Millisecond)
	for range 2 {
		select {
		case got := <-p.calls:
			if got != [2]int64{int64(365 * 24 * time.Hour), 1000} {
				t.Errorf("window and limit = %v", got)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the sweeper stopped pruning")
		}
	}
	done := make(chan error, 1)
	go func() { done <- orch.Shutdown(context.Background(), time.Second) }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown did not return: the sweeper is not bound to sweeperCtx")
	}
}
