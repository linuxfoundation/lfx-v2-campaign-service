// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// EmailConfigRepo is a pgx-backed implementation of domain.EmailConfigRepository.
type EmailConfigRepo struct {
	db *Pool
}

// NewEmailConfigRepo returns an EmailConfigRepo backed by pool.
func NewEmailConfigRepo(pool *Pool) *EmailConfigRepo { return &EmailConfigRepo{db: pool} }

var _ domain.EmailConfigRepository = (*EmailConfigRepo)(nil)

const emailConfigCols = `id::text, project_id, brief_id::text, status, instruction, config, missing,
	warnings, validation, approved_at, approved_by, approved_version, staged_job_id::text, staged_at,
	version, created_by, updated_by, created_at, updated_at`

const (
	// The parent-brief gate is in the statement, as in createWizardSessionQuery: ArchiveBrief is
	// a soft delete, so the composite FK alone admits a row for a brief the operator deleted.
	createEmailConfigQuery = `INSERT INTO email_configurations
		(project_id, brief_id, status, instruction, config, missing, warnings, validation,
		 approved_at, approved_by, approved_version, staged_job_id, staged_at, created_by, updated_by)
		SELECT $1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$14
		WHERE EXISTS (
			SELECT 1 FROM campaign_briefs
			WHERE id = $2 AND project_id = $1 AND status <> 'archived'
		)
		RETURNING ` + emailConfigCols

	// Identity and provenance (id, project_id, brief_id, created_by, created_at) are absent:
	// a column that cannot change must not appear in an UPDATE.
	updateEmailConfigQuery = `UPDATE email_configurations SET
		status=$1, instruction=$2, config=$3, missing=$4, warnings=$5, validation=$6,
		approved_at=$7, approved_by=$8, approved_version=$9, staged_job_id=$10, staged_at=$11,
		updated_by=$12, version=version+1, updated_at=now()
		WHERE project_id=$13 AND brief_id=$14 AND version=$15
		RETURNING ` + emailConfigCols

	// The scrub clears everything a person wrote or is named in -- the instruction, the whole
	// config (reply-to address, copy) and the actor blobs -- and bumps the version so an
	// in-flight write holding a pre-scrub snapshot is refused as stale instead of restoring
	// the data (the reason scrubWizardSessionsQuery gives). status, the approval timestamp and
	// version, and the staged job stay: they record that a draft was staged.
	scrubEmailConfigQuery = `UPDATE email_configurations
		SET instruction = NULL, config = '{}'::jsonb, missing = '[]'::jsonb, warnings = '[]'::jsonb,
		    validation = NULL, approved_by = NULL, created_by = NULL, updated_by = NULL,
		    version = version + 1, updated_at = now()
		WHERE project_id = $1 AND brief_id = $2
		  AND (instruction IS NOT NULL OR config <> '{}'::jsonb OR missing <> '[]'::jsonb
		       OR warnings <> '[]'::jsonb OR validation IS NOT NULL OR approved_by IS NOT NULL
		       OR created_by IS NOT NULL OR updated_by IS NOT NULL)`
)

// GetByBrief implements domain.EmailConfigRepository.
func (r *EmailConfigRepo) GetByBrief(ctx context.Context, projectID, briefID string) (*model.EmailConfiguration, error) {
	q := `SELECT ` + emailConfigCols + ` FROM email_configurations WHERE project_id = $1 AND brief_id = $2`
	c, err := scanEmailConfig(r.db.QueryRow(ctx, q, projectID, briefID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("get email configuration: %w", err)
	}
	return c, nil
}

// Create implements domain.EmailConfigRepository.
//
// Locks the parent brief FOR UPDATE first, on the same transaction, for the reason
// WizardSessionRepo.CreateSession does: it orders this insert against a concurrent
// ArchiveBrief, so the archive either scrubs this row or makes the insert find no brief.
func (r *EmailConfigRepo) Create(ctx context.Context, c *model.EmailConfiguration) (*model.EmailConfiguration, error) {
	args, err := emailConfigWriteArgs(c)
	if err != nil {
		return nil, fmt.Errorf("create email configuration: %w", err)
	}
	createdBy, err := marshalActor(c.CreatedBy)
	if err != nil {
		return nil, fmt.Errorf("create email configuration: %w", err)
	}

	tx, err := r.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("create email configuration: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var status string
	lockQ := `SELECT status FROM campaign_briefs WHERE id = $1 AND project_id = $2 FOR UPDATE`
	if lerr := tx.QueryRow(ctx, lockQ, c.BriefID, c.ProjectID).Scan(&status); lerr != nil {
		if errors.Is(lerr, pgx.ErrNoRows) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("create email configuration: lock brief: %w", lerr)
	}
	if status == "archived" {
		return nil, domain.ErrNotFound
	}

	row := tx.QueryRow(ctx, createEmailConfigQuery,
		c.ProjectID, c.BriefID, args.status, args.instruction, args.config, args.missing, args.warnings,
		args.validation, args.approvedAt, args.approvedBy, args.approvedVersion, args.stagedJobID,
		args.stagedAt, createdBy)
	out, err := scanEmailConfig(row)
	if err != nil {
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return nil, domain.ErrNotFound
		case isUniqueViolation(err):
			// brief_id is UNIQUE: another resolve created this brief's row first. Stale, not a
			// conflict of identity -- the caller re-reads and updates that row.
			return nil, domain.ErrStaleEmailConfiguration
		}
		return nil, fmt.Errorf("create email configuration: %w", err)
	}
	if cerr := tx.Commit(ctx); cerr != nil {
		return nil, fmt.Errorf("create email configuration: commit: %w", cerr)
	}
	return out, nil
}

// Update implements domain.EmailConfigRepository. The zero-row result is classified on the
// same transaction, so "stale" and "gone" are told apart against one snapshot.
func (r *EmailConfigRepo) Update(ctx context.Context, c *model.EmailConfiguration, expectedVersion int64) (*model.EmailConfiguration, error) {
	args, err := emailConfigWriteArgs(c)
	if err != nil {
		return nil, fmt.Errorf("update email configuration: %w", err)
	}
	updatedBy, err := marshalActor(c.UpdatedBy)
	if err != nil {
		return nil, fmt.Errorf("update email configuration: %w", err)
	}

	tx, err := r.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("update email configuration: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Lock the parent brief, as Create does. The version gate only refuses a write holding a
	// pre-scrub snapshot; a resolve that read the brief while it was active and the row after the
	// archive's scrub holds the NEW version, and would write the personal data back onto a
	// deleted brief's row. FOR UPDATE orders this write against ArchiveBrief.
	var status string
	lockQ := `SELECT status FROM campaign_briefs WHERE id = $1 AND project_id = $2 FOR UPDATE`
	if lerr := tx.QueryRow(ctx, lockQ, c.BriefID, c.ProjectID).Scan(&status); lerr != nil {
		if errors.Is(lerr, pgx.ErrNoRows) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("update email configuration: lock brief: %w", lerr)
	}
	if status == "archived" {
		return nil, domain.ErrNotFound
	}

	row := tx.QueryRow(ctx, updateEmailConfigQuery,
		args.status, args.instruction, args.config, args.missing, args.warnings, args.validation,
		args.approvedAt, args.approvedBy, args.approvedVersion, args.stagedJobID, args.stagedAt,
		updatedBy, c.ProjectID, c.BriefID, expectedVersion)
	out, err := scanEmailConfig(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			var exists bool
			q := `SELECT EXISTS (SELECT 1 FROM email_configurations WHERE project_id = $1 AND brief_id = $2)`
			if qerr := tx.QueryRow(ctx, q, c.ProjectID, c.BriefID).Scan(&exists); qerr != nil {
				return nil, fmt.Errorf("update email configuration: classify: %w", qerr)
			}
			if exists {
				return nil, domain.ErrStaleEmailConfiguration
			}
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("update email configuration: %w", err)
	}
	if cerr := tx.Commit(ctx); cerr != nil {
		return nil, fmt.Errorf("update email configuration: commit: %w", cerr)
	}
	return out, nil
}

// ScrubForBrief implements domain.EmailConfigRepository.
func (r *EmailConfigRepo) ScrubForBrief(ctx context.Context, projectID, briefID string) (int64, error) {
	if projectID == "" || briefID == "" {
		return 0, domain.ErrNotFound
	}
	tag, err := r.db.Exec(ctx, scrubEmailConfigQuery, projectID, briefID)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// emailConfigArgs are the encoded mutable columns, shared by Create and Update so the two
// statements cannot encode a field differently.
type emailConfigArgs struct {
	status, instruction, stagedJobID      any
	config, missing, warnings             []byte
	validation, approvedBy                any
	approvedAt, approvedVersion, stagedAt any
}

func emailConfigWriteArgs(c *model.EmailConfiguration) (emailConfigArgs, error) {
	var a emailConfigArgs
	var err error
	if a.config, err = json.Marshal(c.Config); err != nil {
		return a, fmt.Errorf("encode config: %w", err)
	}
	// nil slices are stored as '[]', matching the column DEFAULT, so a cleared list and a
	// never-written one read back the same.
	missing := c.Missing
	if missing == nil {
		missing = []model.EmailConfigQuestion{}
	}
	if a.missing, err = json.Marshal(missing); err != nil {
		return a, fmt.Errorf("encode missing: %w", err)
	}
	warnings := c.Warnings
	if warnings == nil {
		warnings = []string{}
	}
	if a.warnings, err = json.Marshal(warnings); err != nil {
		return a, fmt.Errorf("encode warnings: %w", err)
	}
	approvedBy, err := marshalActor(c.ApprovedBy)
	if err != nil {
		return a, err
	}
	a.status = string(c.StatusOrDefault())
	a.instruction = nullStr(c.Instruction)
	a.validation = nullJSON(c.Validation)
	a.approvedBy = approvedBy
	a.approvedAt = nullTime(c.ApprovedAt)
	if c.ApprovedVersion != nil {
		a.approvedVersion = *c.ApprovedVersion
	}
	a.stagedJobID = nullStr(c.StagedJobID)
	a.stagedAt = nullTime(c.StagedAt)
	return a, nil
}

func nullTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return *t
}

func scanEmailConfig(row pgx.Row) (*model.EmailConfiguration, error) {
	var (
		c                                     model.EmailConfiguration
		status                                string
		instruction, stagedJobID              *string
		config, missing, warnings, validation []byte
		approvedBy, createdBy, updatedBy      []byte
		approvedAt, stagedAt                  *time.Time
		approvedVersion                       *int64
	)
	if err := row.Scan(
		&c.ID, &c.ProjectID, &c.BriefID, &status, &instruction, &config, &missing,
		&warnings, &validation, &approvedAt, &approvedBy, &approvedVersion, &stagedJobID, &stagedAt,
		&c.Version, &createdBy, &updatedBy, &c.CreatedAt, &c.UpdatedAt,
	); err != nil {
		return nil, err
	}
	c.Status = model.EmailConfigStatus(status)
	c.Instruction = derefStr(instruction)
	c.StagedJobID = derefStr(stagedJobID)
	c.ApprovedAt, c.StagedAt, c.ApprovedVersion = approvedAt, stagedAt, approvedVersion
	c.Validation = rawJSON(validation)
	// Corrupt JSON is an error, not a zero value: a configuration read back with its
	// suppressions silently dropped would be staged without them.
	if len(config) > 0 {
		if err := json.Unmarshal(config, &c.Config); err != nil {
			return nil, fmt.Errorf("scan email configuration: decode config: %w", err)
		}
	}
	if len(missing) > 0 {
		if err := json.Unmarshal(missing, &c.Missing); err != nil {
			return nil, fmt.Errorf("scan email configuration: decode missing: %w", err)
		}
	}
	if len(warnings) > 0 {
		if err := json.Unmarshal(warnings, &c.Warnings); err != nil {
			return nil, fmt.Errorf("scan email configuration: decode warnings: %w", err)
		}
	}
	var err error
	if c.ApprovedBy, err = unmarshalActor(approvedBy); err != nil {
		return nil, fmt.Errorf("scan email configuration: approved_by: %w", err)
	}
	if c.CreatedBy, err = unmarshalActor(createdBy); err != nil {
		return nil, fmt.Errorf("scan email configuration: created_by: %w", err)
	}
	if c.UpdatedBy, err = unmarshalActor(updatedBy); err != nil {
		return nil, fmt.Errorf("scan email configuration: updated_by: %w", err)
	}
	return &c, nil
}
