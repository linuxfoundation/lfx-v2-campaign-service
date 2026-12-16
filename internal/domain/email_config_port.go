// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package domain

import (
	"context"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// EmailConfigRepository persists email configurations (migration 000066), one per brief.
//
// A separate port from BriefRepository for the reason WizardSessionRepository is one: the
// email-config routes are an optional capability, and a deployment without this repository
// answers them with 503 while every other brief route keeps working.
//
// There is no Delete. A configuration that reached staged is the only local record of who
// approved which HubSpot draft; a deleted brief's row is scrubbed instead (ScrubForBrief).
type EmailConfigRepository interface {
	// GetByBrief returns the brief's configuration, scoped to its project, or ErrNotFound.
	GetByBrief(ctx context.Context, projectID, briefID string) (*model.EmailConfiguration, error)

	// Create inserts the brief's first configuration. Returns ErrNotFound when the brief is
	// absent, archived or another project's, and ErrStaleEmailConfiguration when the brief
	// already has one (another resolve landed first: re-read and retry).
	Create(ctx context.Context, c *model.EmailConfiguration) (*model.EmailConfiguration, error)

	// Update replaces the mutable fields, gating on expectedVersion. Returns
	// ErrStaleEmailConfiguration when the row exists at another version and ErrNotFound when
	// it is gone. id, project_id, brief_id, created_by and created_at never change.
	Update(ctx context.Context, c *model.EmailConfiguration, expectedVersion int64) (*model.EmailConfiguration, error)

	// ScrubForBrief clears the personal data from a deleted brief's configuration -- the
	// instruction, the config (sender address, copy) and the actor blobs -- keeping the row as
	// the record that a configuration existed. Returns the rows touched.
	ScrubForBrief(ctx context.Context, projectID, briefID string) (int64, error)
}
