// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dbtest_test

import (
	"context"
	"errors"
	"slices"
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

// Only rows past the window are deleted, oldest first and at most limit of them; and the documented erasure statement
// removes the person and keeps the action.
func TestLivePlatformActionLog_RetentionAndErasure(t *testing.T) {
	pool := dbtest.Pool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	repo := postgres.NewPlatformActionRepo(&postgres.Pool{Pool: pool})
	user := dbtest.UniqueID(t, "u")
	ids := map[string]string{}
	// Older than any other row a shared test database may hold, so the limit reaches these first.
	for name, days := range map[string]int{"oldest": 9002, "old": 9001, "kept": 364} {
		id, err := repo.Begin(ctx, model.PlatformAction{ProjectID: "p", Platform: model.ProviderMetaAds, Action: name, ActorUsername: user})
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		if _, err := pool.Exec(ctx, `UPDATE platform_action_log SET created_at = now() - make_interval(days => $2) WHERE id = $1`, id, days); err != nil {
			t.Fatalf("backdate: %v", err)
		}
		ids[name] = id
	}
	left := func() (out []string) {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT action FROM platform_action_log WHERE actor_username = $1 ORDER BY created_at`, user)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		defer rows.Close()
		for rows.Next() {
			var a string
			if err := rows.Scan(&a); err != nil {
				t.Fatalf("scan: %v", err)
			}
			out = append(out, a)
		}
		return out
	}
	if n, err := repo.PrunePlatformActions(ctx, domain.PlatformActionRetention, 1); err != nil || n != 1 || !slices.Equal(left(), []string{"old", "kept"}) {
		t.Fatalf("first pass deleted %d, %v; left %v", n, err, left())
	}
	if _, err := repo.PrunePlatformActions(ctx, domain.PlatformActionRetention, 1000); err != nil || !slices.Equal(left(), []string{"kept"}) {
		t.Fatalf("second pass: %v; left %v", err, left())
	}
	for _, bad := range []struct {
		window time.Duration
		limit  int
	}{{0, 1}, {time.Hour, 0}} {
		if _, err := repo.PrunePlatformActions(ctx, bad.window, bad.limit); err == nil || len(left()) != 1 {
			t.Errorf("%+v: %v; left %v", bad, err, left())
		}
	}
	if _, err := pool.Exec(ctx, `UPDATE platform_action_log SET actor_username = '[erased]' WHERE actor_username = $1`, user); err != nil {
		t.Fatalf("erase: %v", err)
	}
	var actor string
	if err := pool.QueryRow(ctx, `SELECT actor_username FROM platform_action_log WHERE id = $1`, ids["kept"]).Scan(&actor); err != nil || actor != "[erased]" || len(left()) != 0 {
		t.Errorf("after erasure: %q, %v; left %v", actor, err, left())
	}
}
