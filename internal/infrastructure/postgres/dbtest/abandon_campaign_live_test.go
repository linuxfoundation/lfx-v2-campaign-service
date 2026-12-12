// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dbtest_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/postgres"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/postgres/dbtest"
)

// claimOrphan claims a pending row for slot 1 of a fresh brief, the way a create that died
// before completing leaves it, and returns the row's id and version. jobID is recorded on the
// row as-is; whether a campaign_jobs row with that id exists is up to the caller.
func claimOrphan(ctx context.Context, t *testing.T, pool *pgxpool.Pool, repo *postgres.CampaignRepo, jobID string) (project, briefID, id string, version int64) {
	t.Helper()
	briefID, project = insertApprovedBrief(ctx, t, pool)
	claimed, _, err := repo.ClaimCampaignDispatch(ctx, project, briefID, model.ProviderGoogleAds,
		model.VariantDefault, model.FirstSlotVersion, jobID, nil, model.CampaignLabels{})
	if err != nil || !claimed {
		t.Fatalf("claim the orphan's slot: claimed=%v err=%v", claimed, err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT id::text, version FROM campaigns WHERE brief_id=$1 AND status='pending'`, briefID).
		Scan(&id, &version); err != nil {
		t.Fatalf("read the claimed row: %v", err)
	}
	return project, briefID, id, version
}

func campaignStatus(ctx context.Context, t *testing.T, pool *pgxpool.Pool, id string) string {
	t.Helper()
	var s string
	if err := pool.QueryRow(ctx, `SELECT status FROM campaigns WHERE id=$1`, id).Scan(&s); err != nil {
		t.Fatalf("read status of %s: %v", id, err)
	}
	return s
}

// TestLiveAbandonCampaignGuardsOnTheClaimingJob drives the real AbandonCampaign through
// retireCampaign's abandon arm: the LEFT JOIN onto campaign_jobs, the conversion of the job's
// status, and CampaignAbandonable. A refusal must leave the row exactly as it was.
func TestLiveAbandonCampaignGuardsOnTheClaimingJob(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.Pool(t)
	repo := postgres.NewCampaignRepo(&postgres.Pool{Pool: pool})

	refused := func(t *testing.T, project, briefID, id string, version int64, why string) {
		t.Helper()
		err := repo.AbandonCampaign(ctx, project, briefID, id, version, nil, nil)
		if !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("abandon %s: err=%v, want ErrConflict", why, err)
		}
		if got := campaignStatus(ctx, t, pool, id); got != model.CampaignStatusPending {
			t.Fatalf("after the refused abandon (%s) status=%q, want it left pending", why, got)
		}
	}
	abandoned := func(t *testing.T, project, briefID, id string, version int64, why string) {
		t.Helper()
		if err := repo.AbandonCampaign(ctx, project, briefID, id, version, nil, nil); err != nil {
			t.Fatalf("abandon %s: %v", why, err)
		}
		if got := campaignStatus(ctx, t, pool, id); got != model.CampaignStatusDeleted {
			t.Fatalf("after abandoning (%s) status=%q, want deleted", why, got)
		}
	}

	for _, running := range []model.JobStatus{model.JobQueued, model.JobRunning} {
		t.Run("refused while the job is "+string(running)+", allowed once it fails", func(t *testing.T) {
			briefID, _ := insertApprovedBrief(ctx, t, pool)
			jobID := insertJobAged(ctx, t, pool, briefID, running, time.Minute)
			project, orphanBrief, id, version := claimOrphan(ctx, t, pool, repo, jobID)
			refused(t, project, orphanBrief, id, version, "with a "+string(running)+" job")

			if _, err := pool.Exec(ctx, `UPDATE campaign_jobs SET status='failed' WHERE id=$1`, jobID); err != nil {
				t.Fatalf("fail the job: %v", err)
			}
			abandoned(t, project, orphanBrief, id, version, "with a failed job")
		})
	}

	t.Run("allowed when the job row was pruned", func(t *testing.T) {
		project, briefID, id, version := claimOrphan(ctx, t, pool, repo, uuid.NewString())
		abandoned(t, project, briefID, id, version, "with a pruned job")
	})

	t.Run("refused with no job recorded", func(t *testing.T) {
		project, briefID, id, version := claimOrphan(ctx, t, pool, repo, uuid.NewString())
		if _, err := pool.Exec(ctx, `UPDATE campaigns SET job_id=NULL WHERE id=$1`, id); err != nil {
			t.Fatalf("clear job_id: %v", err)
		}
		refused(t, project, briefID, id, version, "with no job")
	})
}
