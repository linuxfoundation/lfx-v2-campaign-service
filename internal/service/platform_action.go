// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"log/slog"
	"time"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// platformActionFinishTimeout bounds the write of an outcome, which outlives a caller that hung up.
const platformActionFinishTimeout = 5 * time.Second

// errPlatformActionUnrecorded means who is asking could not be recorded, so the platform must not be called.
var errPlatformActionUnrecorded = errors.New("the action could not be recorded")

// beginPlatformAction records who asked for a sensitive platform action, before the platform is called. On an error
// the caller must not go on. The returned finish records how it ended and only logs its own failure: by then the
// platform has answered. The username goes to the database only, never to a log.
func beginPlatformAction(ctx context.Context, repo domain.PlatformActionRepository, a model.PlatformAction) (finish func(outcome model.PlatformActionOutcome, targetID string), err error) {
	actor := actorFromCtx(ctx)
	if repo == nil || actor == nil || actor.Username == "" {
		slog.ErrorContext(ctx, "platform action refused: it could not be recorded", "action", a.Action, "project_id", a.ProjectID,
			"store_bound", repo != nil, "caller_known", actor != nil && actor.Username != "")
		return nil, errPlatformActionUnrecorded
	}
	a.ActorUsername = actor.Username
	id, err := repo.Begin(ctx, a)
	if err != nil {
		slog.ErrorContext(ctx, "platform action refused: it could not be recorded", "action", a.Action, "project_id", a.ProjectID, "error", safeErrSummary(err))
		return nil, errPlatformActionUnrecorded
	}
	return func(outcome model.PlatformActionOutcome, targetID string) {
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), platformActionFinishTimeout)
		defer cancel()
		if ferr := repo.Finish(fctx, id, outcome, targetID); ferr != nil {
			slog.WarnContext(ctx, "the outcome of a platform action was not recorded", "action", a.Action, "action_log_id", id, "outcome", outcome, "error", safeErrSummary(ferr))
		}
	}, nil
}

// SetPlatformActionRepo binds the record of who asked for a sensitive platform action. Unbound, those actions answer 503.
func (s *BriefService) SetPlatformActionRepo(r domain.PlatformActionRepository) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.platformActions = r
}

// PlatformActionRepoIsSet reports whether the repository was bound, for the container test that pins both startup paths.
func (s *BriefService) PlatformActionRepoIsSet() bool { return s.platformActionRepo() != nil }

func (s *BriefService) platformActionRepo() domain.PlatformActionRepository {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.platformActions
}

// SetPlatformActionRepo binds the record of who asked for a sensitive platform action. Unbound, those actions answer 503.
func (s *ConnectionService) SetPlatformActionRepo(r domain.PlatformActionRepository) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.platformActions = r
}

// PlatformActionRepoIsSet reports whether the repository was bound, for the container test that pins both startup paths.
func (s *ConnectionService) PlatformActionRepoIsSet() bool { return s.platformActionRepo() != nil }

func (s *ConnectionService) platformActionRepo() domain.PlatformActionRepository {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.platformActions
}

// beginPlatformAction is the package's beginPlatformAction with this service's typed 503. notDone ends the message:
// what was not done as a result.
func (s *ConnectionService) beginPlatformAction(ctx context.Context, a model.PlatformAction, notDone string) (func(model.PlatformActionOutcome, string), error) {
	finish, err := beginPlatformAction(ctx, s.platformActionRepo(), a)
	if err != nil {
		return nil, &conn.ConnServiceUnavailableError{Code: "503", Message: "who asked for this could not be recorded, so " + notDone + ". Try again"}
	}
	return finish, nil
}
