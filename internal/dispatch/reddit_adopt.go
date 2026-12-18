// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
)

// LookupCampaign implements service.CampaignAdopter for Reddit: it confirms that
// platformCampaignID names a live campaign in the PROJECT'S OWN connected ad account. See
// adopt.go for the order every adopter follows and why.
//
// The read is GET /campaigns/{id} (reddit.Client.GetCampaign) — top-level, Reddit's only
// single-campaign path (cs#800) — so the path does not scope it to the connection's account. The
// client refuses a campaign whose ad_account_id is not the connection's account; one reported
// under a different account is refused here with domain.ErrCampaignAccountMismatch, and one
// with no ad_account_id is unverifiable.
func (d *RedditDispatcher) LookupCampaign(ctx context.Context, projectID string, platform model.Provider, platformCampaignID string) (*model.PlatformCampaignRef, error) {
	if err := reddit.ValidateCampaignID(platformCampaignID); err != nil {
		return nil, fmt.Errorf("%w: %w", domain.ErrInvalidPlatformCampaignID, err)
	}
	client, err := d.resolveRedditClient(ctx, projectID, platform, d.creds.resolveOwnedForAdoption)
	if err != nil {
		return nil, err
	}
	ref, err := client.GetCampaign(ctx, platformCampaignID)
	if err != nil {
		switch {
		case errors.Is(err, reddit.ErrInvalidAccountID):
			// The connection's stored account id, not the caller's input: decided before
			// anything was sent.
			return nil, adoptionAccountIDUnusable(platform, projectID)
		case errors.Is(err, reddit.ErrInvalidCampaignID):
			return nil, fmt.Errorf("%w: %w", domain.ErrInvalidPlatformCampaignID, err)
		}
		if mismatch := redditForeignAccount(err); mismatch != nil {
			return nil, adoptionAccountMismatch(platform, mismatch.ID, mismatch.Reported, strings.TrimSpace(client.AccountID()))
		}
		return nil, fmt.Errorf("look up reddit campaign: %w", err)
	}
	if ref == nil {
		return nil, nil
	}
	own := strings.TrimSpace(client.AccountID())
	// Provenance only — no ad group or ad id — so ToggleStatus refuses ACTIVATE (redditChildIDs
	// is empty) and PAUSE addresses the campaign alone. AccountID is what redditCreationAccountID
	// reads back.
	return adoptedRef(ref.ID, ref.Name, &reddit.CampaignResult{
		Platform:     string(model.ProviderRedditAds),
		CampaignName: ref.Name,
		CampaignID:   ref.ID,
		AccountID:    own,
		Steps:        []string{adoptionStep(ref.ID)},
	})
}

// redditForeignAccount reports a Reddit single-entity read refused because Reddit reports the
// entity under ANOTHER ad account (reddit.EntityAccountError with a reported account). An entity
// reported with no ad_account_id is not a mismatch with a named account — it is unverifiable —
// so it returns nil and the caller wraps the error as it wraps any other read failure.
func redditForeignAccount(err error) *reddit.EntityAccountError {
	var ea *reddit.EntityAccountError
	if errors.As(err, &ea) && ea.Reported != "" {
		return ea
	}
	return nil
}
