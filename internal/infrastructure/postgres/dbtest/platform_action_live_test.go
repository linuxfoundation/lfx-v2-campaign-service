// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dbtest_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/postgres"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/postgres/dbtest"
)

// TestLivePlatformActionLog drives the real schema: a row starts as 'started', takes one outcome and the created id,
// keeps a target it already had, and is refused without a username.
func TestLivePlatformActionLog(t *testing.T) {
	pool := dbtest.Pool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	repo := postgres.NewPlatformActionRepo(&postgres.Pool{Pool: pool})
	action := model.PlatformAction{ProjectID: dbtest.UniqueID(t, "p"), CampaignID: "c1", Platform: model.ProviderMetaAds, Action: "create_meta_rule", ActorUsername: "alice"}

	row := func(id string) (outcome, target, actor string, finished bool) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT outcome, COALESCE(target_id, ''), actor_username, finished_at IS NOT NULL
			FROM platform_action_log WHERE id = $1`, id).Scan(&outcome, &target, &actor, &finished); err != nil {
			t.Fatalf("read back: %v", err)
		}
		return
	}

	id, err := repo.Begin(ctx, action)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if o, target, actor, done := row(id); o != "started" || target != "" || actor != "alice" || done {
		t.Errorf("new row = %s %q %s %v", o, target, actor, done)
	}
	if err := repo.Finish(ctx, id, model.PlatformActionDone, "15"); err != nil {
		t.Fatalf("finish: %v", err)
	}
	if err := repo.Finish(ctx, id, model.PlatformActionFailed, "16"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("a second outcome: %v, want ErrNotFound", err)
	}
	if o, target, _, done := row(id); o != "done" || target != "15" || !done {
		t.Errorf("finished row = %s %q %v", o, target, done)
	}

	action.Action, action.TargetID = "delete_meta_rule", "11"
	if id, err = repo.Begin(ctx, action); err != nil {
		t.Fatalf("begin: %v", err)
	}
	if err := repo.Finish(ctx, id, model.PlatformActionUnconfirmed, ""); err != nil {
		t.Fatalf("finish: %v", err)
	}
	if o, target, _, _ := row(id); o != "unconfirmed" || target != "11" {
		t.Errorf("row = %s %q, want its own target kept", o, target)
	}

	action.ActorUsername = ""
	if _, err := repo.Begin(ctx, action); err == nil {
		t.Error("a row with no username was stored")
	}
}
