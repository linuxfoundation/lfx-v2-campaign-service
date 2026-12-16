// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dbtest_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/postgres"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/postgres/dbtest"
)

func newEmailConfigRepo(pool *pgxpool.Pool) *postgres.EmailConfigRepo {
	return postgres.NewEmailConfigRepo(&postgres.Pool{Pool: pool})
}

func sampleEmailConfig(project, briefID string) *model.EmailConfiguration {
	return &model.EmailConfiguration{
		ProjectID:   project,
		BriefID:     briefID,
		Instruction: "From the events team, to all subscribers, standard footer, tomorrow morning",
		Config: model.EmailConfigBody{
			Sender: model.EmailConfigSender{FromName: "Events Team", ReplyTo: "events@example.org", Provenance: model.ProvenanceGiven},
			Audience: model.EmailConfigAudience{
				Kind:                        model.AudienceKindLists,
				IncludeListIDs:              []string{"101"},
				MandatorySuppressionListIDs: []string{"201", "202"},
			},
			Schedule: model.EmailConfigSchedule{SendAt: "2026-12-15T09:00:00-08:00", RecordedOnly: true},
		},
		Missing:   []model.EmailConfigQuestion{{Field: "copy.subject", Question: "What subject line?", Required: true}},
		Warnings:  []string{"a warning"},
		CreatedBy: &model.Actor{Username: "author"},
	}
}

// TestLiveEmailConfigRoundTripAndVersionGate drives the real schema: the JSONB round trip
// keeps every nested field, the version gate tells stale from gone, the brief's UNIQUE makes a
// second create stale, and an archived brief refuses a create.
func TestLiveEmailConfigRoundTripAndVersionGate(t *testing.T) {
	pool := dbtest.Pool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	repo := newEmailConfigRepo(pool)
	project := dbtest.UniqueID(t, "p")
	briefID := insertBriefIn(ctx, t, pool, project, dbtest.UniqueID(t, "slug"))

	created, err := repo.Create(ctx, sampleEmailConfig(project, briefID))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if created.Version != 1 || created.Status != model.EmailConfigDraft {
		t.Fatalf("new row: version %d status %q, want 1 draft", created.Version, created.Status)
	}

	got, err := repo.GetByBrief(ctx, project, briefID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Config.Sender.ReplyTo != "events@example.org" ||
		len(got.Config.Audience.MandatorySuppressionListIDs) != 2 ||
		!got.Config.Schedule.RecordedOnly ||
		len(got.Missing) != 1 || got.Missing[0].Field != "copy.subject" ||
		len(got.Warnings) != 1 || got.CreatedBy == nil || got.CreatedBy.Username != "author" {
		t.Fatalf("round trip lost a field: %+v", got)
	}

	if _, err := repo.Create(ctx, sampleEmailConfig(project, briefID)); !errors.Is(err, domain.ErrStaleEmailConfiguration) {
		t.Fatalf("second create for one brief: got %v, want ErrStaleEmailConfiguration", err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	v := got.Version
	got.Status = model.EmailConfigApproved
	got.ApprovedAt, got.ApprovedVersion = &now, &v
	got.ApprovedBy = &model.Actor{Username: "approver"}
	got.Missing = nil
	updated, err := repo.Update(ctx, got, got.Version)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if updated.Version != 2 || updated.ApprovedBy == nil || updated.ApprovedVersion == nil || *updated.ApprovedVersion != 1 ||
		len(updated.Missing) != 0 || updated.CreatedBy == nil {
		t.Fatalf("update result wrong: %+v", updated)
	}

	if _, err := repo.Update(ctx, got, 1); !errors.Is(err, domain.ErrStaleEmailConfiguration) {
		t.Fatalf("stale update: got %v, want ErrStaleEmailConfiguration", err)
	}
	if _, err := repo.Update(ctx, &model.EmailConfiguration{ProjectID: project, BriefID: insertBriefIn(ctx, t, pool, project, dbtest.UniqueID(t, "other"))}, 1); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("update with no row: got %v, want ErrNotFound", err)
	}
	if _, err := repo.GetByBrief(ctx, "another-project", briefID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("cross-project read: got %v, want ErrNotFound", err)
	}

	archived := insertBriefIn(ctx, t, pool, project, dbtest.UniqueID(t, "archived"))
	if _, err := pool.Exec(ctx, `UPDATE campaign_briefs SET status = 'archived' WHERE id = $1`, archived); err != nil {
		t.Fatalf("archive: %v", err)
	}
	if _, err := repo.Create(ctx, sampleEmailConfig(project, archived)); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("create on an archived brief: got %v, want ErrNotFound", err)
	}
}

// TestLiveEmailConfigScrubClearsOnlyThatBrief proves the scrub's WHERE is the tenancy boundary
// and that it bumps the version, so a write holding the pre-scrub version is refused.
func TestLiveEmailConfigScrubClearsOnlyThatBrief(t *testing.T) {
	pool := dbtest.Pool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	repo := newEmailConfigRepo(pool)
	project := dbtest.UniqueID(t, "p")
	target := insertBriefIn(ctx, t, pool, project, dbtest.UniqueID(t, "target"))
	survivor := insertBriefIn(ctx, t, pool, project, dbtest.UniqueID(t, "survivor"))
	before, err := repo.Create(ctx, sampleEmailConfig(project, target))
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	if _, err := repo.Create(ctx, sampleEmailConfig(project, survivor)); err != nil {
		t.Fatalf("create survivor: %v", err)
	}

	n, err := repo.ScrubForBrief(ctx, project, target)
	if err != nil || n != 1 {
		t.Fatalf("scrub: n=%d err=%v, want 1 row", n, err)
	}
	if n, _ := repo.ScrubForBrief(ctx, project, target); n != 0 {
		t.Fatalf("second scrub touched %d rows, want 0 (idempotent)", n)
	}
	got, err := repo.GetByBrief(ctx, project, target)
	if err != nil {
		t.Fatalf("get scrubbed: %v", err)
	}
	if got.Instruction != "" || got.Config.Sender.ReplyTo != "" || len(got.Config.Audience.IncludeListIDs) != 0 ||
		got.CreatedBy != nil || len(got.Missing) != 0 || len(got.Warnings) != 0 {
		t.Fatalf("scrub left personal data: %+v", got)
	}
	if _, err := repo.Update(ctx, before, before.Version); !errors.Is(err, domain.ErrStaleEmailConfiguration) {
		t.Fatalf("pre-scrub write: got %v, want ErrStaleEmailConfiguration", err)
	}
	other, err := repo.GetByBrief(ctx, project, survivor)
	if err != nil || other.Config.Sender.ReplyTo == "" || other.Instruction == "" {
		t.Fatalf("scrub reached another brief: %+v, %v", other, err)
	}
}

// TestLiveEmailConfigUpdateRefusesADeletedBrief: a resolve that read the brief while it was
// active and the row after the archive's scrub holds the NEW version; the version gate alone
// would let it write the personal data back. Update locks the brief and refuses an archived one.
func TestLiveEmailConfigUpdateRefusesADeletedBrief(t *testing.T) {
	pool := dbtest.Pool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	repo := newEmailConfigRepo(pool)
	project := dbtest.UniqueID(t, "p")
	briefID := insertBriefIn(ctx, t, pool, project, dbtest.UniqueID(t, "slug"))
	if _, err := repo.Create(ctx, sampleEmailConfig(project, briefID)); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE campaign_briefs SET status = 'archived' WHERE id = $1`, briefID); err != nil {
		t.Fatalf("archive: %v", err)
	}
	if _, err := repo.ScrubForBrief(ctx, project, briefID); err != nil {
		t.Fatalf("scrub: %v", err)
	}
	scrubbed, err := repo.GetByBrief(ctx, project, briefID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	scrubbed.Instruction = "personal data written back"
	if _, err := repo.Update(ctx, scrubbed, scrubbed.Version); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("update on a deleted brief with the post-scrub version: got %v, want ErrNotFound", err)
	}
}
