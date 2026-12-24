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
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/postgres"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/postgres/dbtest"
)

// With ONE pooled connection, which the claim holds, the approval check still answers, because it
// runs on that connection; asking the pool for another would wait until the context ended (#1105).
func TestLiveConfirmBriefApprovedUnderClaimNeedsNoSecondConnection(t *testing.T) {
	shared := dbtest.Pool(t)
	projectID, briefID, id, version := seedRecordedMetaCampaign(context.Background(), t, shared)
	if _, err := shared.Exec(context.Background(), `UPDATE campaign_briefs SET status = 'approved' WHERE id = $1`, briefID); err != nil {
		t.Fatalf("approve the brief: %v", err)
	}
	var briefVersion int64
	if err := shared.QueryRow(context.Background(), `SELECT version FROM campaign_briefs WHERE id = $1`, briefID).Scan(&briefVersion); err != nil {
		t.Fatalf("read the brief's version: %v", err)
	}

	cfg := shared.Config()
	cfg.MaxConns, cfg.MinConns = 1, 0
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	single, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("open a pool of one: %v", err)
	}
	t.Cleanup(single.Close)
	repo := postgres.NewCampaignRepo(&postgres.Pool{Pool: single})

	_, token, err := repo.ClaimCampaignVersion(ctx, projectID, briefID, id, version)
	if err != nil {
		t.Fatalf("ClaimCampaignVersion: %v", err)
	}
	defer func() { _ = repo.ReleaseCampaignLock(context.Background(), token) }()

	if err := repo.ConfirmBriefApprovedUnderClaim(ctx, projectID, briefID, briefVersion, token); err != nil {
		t.Fatalf("an approved brief under the claim: %v", err)
	}
	if err := repo.ConfirmBriefApprovedUnderClaim(ctx, projectID, briefID, briefVersion+1, token); !errors.Is(err, domain.ErrStaleApproval) {
		t.Fatalf("a stale version = %v, want ErrStaleApproval", err)
	}
	// The claim survives the check's transaction.
	if _, err := repo.VerifyClaimedVersion(ctx, projectID, briefID, id, version, token); err != nil {
		t.Fatalf("VerifyClaimedVersion after the check: %v", err)
	}
}
