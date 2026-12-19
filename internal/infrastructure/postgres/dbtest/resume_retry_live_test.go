// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dbtest_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/postgres"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/postgres/dbtest"
)

// #898: a retry takes over a retained partial only once the job that left it has finished, only
// once, and the row keeps its upstream id, result and version.
func TestLiveReclaimRetainedPartial(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.Pool(t)
	repo := postgres.NewCampaignRepo(&postgres.Pool{Pool: pool})
	jobs := postgres.NewJobRepo(&postgres.Pool{Pool: pool})
	briefID, project := insertApprovedBrief(ctx, t, pool)
	p := model.ProviderGoogleAds
	failed, err := jobs.CreateJob(ctx, briefID)
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	if err := jobs.UpdateJobStatus(ctx, failed.ID, model.JobRunning, nil, ""); err != nil {
		t.Fatalf("run job: %v", err)
	}
	if claimed, _, err := repo.ClaimNewCampaignVersion(ctx, project, briefID, p, "display", 1, failed.ID, nil, model.CampaignLabels{}, nil); err != nil || !claimed {
		t.Fatalf("claim: claimed=%v err=%v", claimed, err)
	}
	upstream := dbtest.UniqueID(t, "display")
	partial, err := repo.UpsertCampaign(ctx, &model.Campaign{
		ProjectID: project, BriefID: briefID, JobID: &failed.ID, Platform: p, Variant: "display", SlotVersion: 1,
		CampaignName: dbtest.UniqueID(t, "campaign"), Status: model.CampaignStatusPending, PlatformCampaignID: upstream,
		Result: []byte(`{"steps":["Display ad refused"]}`),
	}, nil)
	if err != nil {
		t.Fatalf("record the partial: %v", err)
	}

	retry := uuid.NewString()
	if row, err := repo.ReclaimRetainedPartial(ctx, partial, retry, nil); err != nil || row != nil {
		t.Fatalf("reclaim while the failed job runs = %v, %v; want (nil, nil)", row, err)
	}
	if err := jobs.UpdateJobStatus(ctx, failed.ID, model.JobFailed, nil, "ad refused"); err != nil {
		t.Fatalf("fail job: %v", err)
	}
	retrier := &model.Actor{Username: "retrier"}
	row, err := repo.ReclaimRetainedPartial(ctx, partial, retry, retrier)
	if err != nil || row == nil {
		t.Fatalf("reclaim after the job failed = %v, %v; want the row", row, err)
	}
	if row.JobID == nil || *row.JobID != retry || row.PlatformCampaignID != upstream || row.SlotVersion != 1 ||
		row.Version != partial.Version || string(row.Result) != string(partial.Result) || row.Status != model.CampaignStatusPending {
		t.Errorf("reclaimed row = %+v, want only job_id moved to %s", row, retry)
	}
	if row.UpdatedBy == nil || row.UpdatedBy.Username != "retrier" {
		t.Errorf("reclaimed row updated_by = %+v, want the retry's actor", row.UpdatedBy)
	}
	// A second retry that read the same row finds it taken.
	if again, err := repo.ReclaimRetainedPartial(ctx, partial, uuid.NewString(), nil); err != nil || again != nil {
		t.Errorf("second reclaim = %v, %v; want (nil, nil)", again, err)
	}
	// The retry now owns the claim: its upsert lands on the row.
	if _, err := repo.UpsertCampaign(ctx, &model.Campaign{
		ProjectID: project, BriefID: briefID, JobID: &retry, Platform: p, Variant: "display", SlotVersion: 1,
		CampaignName: partial.CampaignName, Status: model.CampaignStatusCreated, PlatformCampaignID: upstream,
	}, nil); err != nil {
		t.Errorf("the retry's upsert: %v", err)
	}
}

// #898: the reservation is adoption's binding rule applied to the dispatch's own pending claim.
func TestLiveReserveDispatchCampaign(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.Pool(t)
	repo := postgres.NewCampaignRepo(&postgres.Pool{Pool: pool})
	p := model.ProviderGoogleAds
	briefID, project := insertApprovedBrief(ctx, t, pool)
	job := uuid.NewString()
	if claimed, _, err := repo.ClaimNewCampaignVersion(ctx, project, briefID, p, "display", 1, job, nil, model.CampaignLabels{}, nil); err != nil || !claimed {
		t.Fatalf("claim: claimed=%v err=%v", claimed, err)
	}
	// Another brief adopted a campaign: the claim may not reserve it.
	otherBrief, otherProject := insertApprovedBrief(ctx, t, pool)
	adopted, err := adoptInto(ctx, t, repo, otherProject, otherBrief, p)
	if err != nil {
		t.Fatalf("adopt: %v", err)
	}
	reserve := func(jobID, id string) error {
		return repo.ReserveDispatchCampaign(ctx, project, briefID, p, "display", 1, jobID, id)
	}
	if err := reserve(job, adopted.PlatformCampaignID); !errors.Is(err, domain.ErrPlatformCampaignAlreadyBound) {
		t.Errorf("reserve an adopted campaign = %v, want ErrPlatformCampaignAlreadyBound", err)
	}
	free := dbtest.UniqueID(t, "found")
	if err := reserve(uuid.NewString(), free); !errors.Is(err, domain.ErrDispatchClaimNotReservable) {
		t.Errorf("reserve on another job's claim = %v, want ErrDispatchClaimNotReservable", err)
	}
	if err := reserve(job, free); err != nil {
		t.Fatalf("reserve a free campaign: %v", err)
	}
	if err := reserve(job, free); err != nil {
		t.Errorf("reserve the held campaign again: %v, want a no-op success", err)
	}
	if err := reserve(job, dbtest.UniqueID(t, "other")); !errors.Is(err, domain.ErrDispatchClaimNotReservable) {
		t.Errorf("reserve a second campaign = %v, want ErrDispatchClaimNotReservable", err)
	}
	var held string
	var bound bool
	if err := pool.QueryRow(ctx, `SELECT platform_campaign_id, platform_bound_at IS NOT NULL FROM campaigns
		WHERE brief_id=$1 AND variant='display' AND slot_version=1 AND status='pending'`, briefID).Scan(&held, &bound); err != nil {
		t.Fatalf("read the claim: %v", err)
	}
	if held != free || !bound {
		t.Errorf("claim holds %q bound=%v, want %q bound", held, bound, free)
	}
	// And now no other brief can adopt it.
	thirdBrief, thirdProject := insertApprovedBrief(ctx, t, pool)
	if _, err := repo.AdoptCampaign(ctx, &model.Campaign{ProjectID: thirdProject, BriefID: thirdBrief, Platform: p, Variant: model.VariantDefault,
		PlatformCampaignID: free, CampaignName: dbtest.UniqueID(t, "campaign"), Status: model.CampaignStatusCreated}, 1, nil); !errors.Is(err, domain.ErrPlatformCampaignAlreadyBound) {
		t.Errorf("adopt the reserved campaign = %v, want ErrPlatformCampaignAlreadyBound", err)
	}
}
