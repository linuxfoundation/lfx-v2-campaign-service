// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// PlatformActionRepo is a pgx-backed implementation of domain.PlatformActionRepository.
type PlatformActionRepo struct {
	db *Pool
}

// NewPlatformActionRepo returns a PlatformActionRepo backed by pool.
func NewPlatformActionRepo(pool *Pool) *PlatformActionRepo { return &PlatformActionRepo{db: pool} }

var (
	_ domain.PlatformActionRepository = (*PlatformActionRepo)(nil)
	_ domain.PlatformActionPruner     = (*PlatformActionRepo)(nil)
)

// Begin implements domain.PlatformActionRepository.
func (r *PlatformActionRepo) Begin(ctx context.Context, a model.PlatformAction) (string, error) {
	var id string
	err := r.db.QueryRow(ctx, `INSERT INTO platform_action_log
		(project_id, campaign_id, platform, action, target_id, actor_username)
		VALUES ($1, NULLIF($2, ''), $3, $4, NULLIF($5, ''), $6) RETURNING id::text`,
		a.ProjectID, a.CampaignID, string(a.Platform), a.Action, a.TargetID, a.ActorUsername).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("record platform action: %w", err)
	}
	return id, nil
}

// Finish implements domain.PlatformActionRepository. Only a row still at 'started' is changed, so an outcome is
// never rewritten.
func (r *PlatformActionRepo) Finish(ctx context.Context, id string, outcome model.PlatformActionOutcome, targetID string) error {
	tag, err := r.db.Exec(ctx, `UPDATE platform_action_log
		SET outcome = $2, target_id = COALESCE(NULLIF($3, ''), target_id), finished_at = now()
		WHERE id = $1 AND outcome = 'started'`, id, string(outcome), targetID)
	if err != nil {
		return fmt.Errorf("record platform action outcome: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("record platform action outcome: %w", domain.ErrNotFound)
	}
	return nil
}

// PrunePlatformActions implements domain.PlatformActionPruner. A row's age is its created_at, so one that never got an
// outcome goes too.
func (r *PlatformActionRepo) PrunePlatformActions(ctx context.Context, olderThan time.Duration, limit int) (int64, error) {
	if olderThan <= 0 || limit <= 0 {
		return 0, fmt.Errorf("prune platform actions: window %s and limit %d must be positive", olderThan, limit)
	}
	tag, err := r.db.Exec(ctx, `DELETE FROM platform_action_log WHERE id IN (
		SELECT id FROM platform_action_log WHERE created_at < now() - $1::interval ORDER BY created_at LIMIT $2)`, olderThan, limit)
	if err != nil {
		return 0, fmt.Errorf("prune platform actions: %w", err)
	}
	return tag.RowsAffected(), nil
}
