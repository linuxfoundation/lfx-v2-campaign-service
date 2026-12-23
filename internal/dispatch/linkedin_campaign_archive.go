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
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
)

var _ service.LinkedInCampaignArchiver = (*LinkedInDispatcher)(nil)

// ArchiveLinkedInCampaign implements service.LinkedInCampaignArchiver: set a LinkedIn campaign this
// service created to ARCHIVED (cs#1040, LinkedIn brief item LC4). Like the end-date lever
// (WriteSchedule) it reads first, sends once and reports an unclear result as unconfirmed.
//
// ORDER, every step before the write:
//
//  1. The stored campaign id must be valid (ErrStoredPlatformIDInvalid); an ADOPTED row is
//     ErrLinkedInArchiveUnwritable (409): its lifecycle is Campaign Manager's.
//  2. Credentials and provenance (verifyLinkedInAccountMatch).
//  3. The campaign is READ (GetCampaignSettings) and must be under the connection's account.
//     linkedin.DecideArchive: ACTIVE is ErrLinkedInArchiveActive (409, pause it first), a terminal or
//     unreported status ErrLinkedInArchiveUnwritable (409), ARCHIVED already is ALREADY_IN_STATE with
//     NOTHING sent.
//  4. beforeWrite (the service's record), whose error means nothing is sent.
//  5. ONE PARTIAL_UPDATE {status: ARCHIVED}: nil is APPLIED, an outcome that may have applied an
//     unconfirmedToggleError, LinkedIn's 400/422 ErrLinkedInArchiveRefused.
func (d *LinkedInDispatcher) ArchiveLinkedInCampaign(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, beforeWrite service.MetaAdSetBeforeWrite) (*model.LinkedInCampaignArchiveResult, error) {
	const op = "archive linkedin campaign"
	if campaign == nil || linkedin.ValidateCampaignID(campaign.PlatformCampaignID) != nil {
		return nil, fmt.Errorf("%s: the campaign's stored platform id is not a valid LinkedIn campaign id: %w", op, domain.ErrStoredPlatformIDInvalid)
	}
	if linkedInAdopted(campaign) {
		return nil, fmt.Errorf("%s: campaign %s was ADOPTED: %w", op, campaign.PlatformCampaignID, domain.ErrLinkedInArchiveUnwritable)
	}
	res, creds, err := d.resolveLinkedInCredentials(ctx, projectID, platform, d.creds.existingResolver(linkedInCreationAccountID(campaign)))
	if err != nil {
		return nil, err
	}
	accountID := strings.TrimSpace(res.accountID)
	if !linkedin.ValidAccountID(accountID) {
		return nil, linkedinAccountIDUnusable(res, projectID, op)
	}
	if err := verifyLinkedInAccountMatch(op, campaign, accountID); err != nil {
		return nil, err
	}
	client := d.cachedLinkedInClient(projectID, platform, res, creds, accountID)

	campaignID := campaign.PlatformCampaignID
	current, err := client.GetCampaignSettings(ctx, campaignID)
	if err != nil {
		rerr := fmt.Errorf("%s: read campaign: %w (nothing was changed)", op, err)
		if linkedinConnectionDefect(err) {
			return nil, res.systemScoped(linkedinExpiry(rerr))
		}
		return nil, rerr
	}
	if current == nil {
		return nil, fmt.Errorf("%w: linkedin campaign %s", domain.ErrPlatformCampaignAbsent, campaignID)
	}
	if current.AccountID != "" && current.AccountID != accountID {
		return nil, fmt.Errorf("%s: campaign %s is reported under ad account %s, not the connection's account %s: %w",
			op, campaignID, current.AccountID, accountID, domain.ErrCampaignAccountMismatch)
	}
	previous := ""
	if current.Status != nil {
		previous = *current.Status
	}
	send, derr := linkedin.DecideArchive(current)
	switch {
	case errors.Is(derr, linkedin.ErrArchiveActive):
		return nil, fmt.Errorf("%s: %w: %w", op, derr, domain.ErrLinkedInArchiveActive)
	case derr != nil:
		return nil, fmt.Errorf("%s: %w: %w", op, derr, domain.ErrLinkedInArchiveUnwritable)
	case !send:
		return &model.LinkedInCampaignArchiveResult{PreviousStatus: previous, Outcome: model.MetaAdSetAlreadyInState}, nil
	}
	if beforeWrite != nil {
		if err := beforeWrite(ctx); err != nil {
			return nil, fmt.Errorf("%s: nothing was sent: %w", op, err)
		}
	}
	werr := client.ArchiveCampaign(ctx, campaignID)
	switch {
	case werr == nil:
		return &model.LinkedInCampaignArchiveResult{PreviousStatus: previous, Outcome: model.MetaAdSetApplied}, nil
	case linkedin.IsOutcomeUnconfirmed(werr):
		return nil, &unconfirmedToggleError{err: werr}
	case errors.Is(werr, linkedin.ErrArchiveRefused):
		return nil, fmt.Errorf("%s: %w: %w", op, werr, domain.ErrLinkedInArchiveRefused)
	case linkedinConnectionDefect(werr):
		return nil, res.systemScoped(linkedinExpiry(fmt.Errorf("%s: %w", op, werr)))
	default:
		return nil, fmt.Errorf("%s: nothing was changed: %w", op, werr)
	}
}
