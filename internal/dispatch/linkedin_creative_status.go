// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
)

var _ service.LinkedInCreativeStatusToggler = (*LinkedInDispatcher)(nil)

// ToggleLinkedInCreativeStatus implements service.LinkedInCreativeStatusToggler: pause or resume ONE
// creative of a LinkedIn campaign (cs#982, LinkedIn brief item LC1), the LinkedIn counterpart of
// ToggleRedditEntityStatus. Like the end-date lever (WriteSchedule) it reads first, sends once and
// reports an unclear result as unconfirmed.
//
// ORDER, every step before the write:
//
//  1. creativeID and status are validated (ErrLinkedInCreativeInvalid, 400) — no connection work.
//  2. An ADOPTED row is refused (ErrLinkedInCreativeAdopted, 409): the campaign toggle never
//     addresses its creatives, so there is nothing for a record to protect, and they are this
//     service's to change only on a campaign it created.
//  3. Provenance: verifyLinkedInAccountMatch (ErrCampaignAccountMismatch, 409).
//  4. The creative is READ (GET /adAccounts/{account}/creatives/{urn}) and must be reported under
//     THIS campaign (ErrLinkedInCreativeNotInCampaign, 409) and, when LinkedIn names an ad account,
//     the connection's (ErrCampaignAccountMismatch, 409). ARCHIVED, CANCELED, PENDING_DELETION or
//     REMOVED is ErrLinkedInCreativeUnwritable (409); any other status that is not ACTIVE, PAUSED or
//     DRAFT, or a failed read, is an ordinary error (503). Nothing written.
//  5. Already at the requested status: ALREADY_IN_STATE, and NOTHING is sent.
//  6. beforeWrite, when non-nil, runs ONCE, here; if it fails nothing is sent.
//  7. ONE PARTIAL_UPDATE {intendedStatus}: nil is APPLIED, an outcome that may have applied is an
//     unconfirmedToggleError, LinkedIn's in-review 400 is ErrLinkedInCreativeInReview (409), and
//     anything else a definite refusal.
func (d *LinkedInDispatcher) ToggleLinkedInCreativeStatus(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, creativeID, status string, beforeWrite service.MetaAdSetBeforeWrite) (*model.LinkedInCreativeStatusResult, error) {
	const op = "toggle linkedin creative status"
	if err := linkedin.ValidateCreativeID(creativeID); err != nil {
		return nil, fmt.Errorf("%s: %w", op, errors.Join(domain.ErrLinkedInCreativeInvalid, err))
	}
	if status != linkedin.StatusActive && status != linkedin.StatusPaused {
		return nil, fmt.Errorf("%s: unsupported status %q", op, status)
	}
	if campaign == nil || linkedin.ValidateCampaignID(campaign.PlatformCampaignID) != nil {
		return nil, fmt.Errorf("%s: the campaign's stored platform id is not a valid LinkedIn campaign id: %w", op, domain.ErrStoredPlatformIDInvalid)
	}
	if linkedInAdopted(campaign) {
		return nil, fmt.Errorf("%s: campaign %s was ADOPTED: %w", op, campaign.PlatformCampaignID, domain.ErrLinkedInCreativeAdopted)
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

	state, err := client.GetCreativeState(ctx, creativeID)
	if err != nil {
		rerr := fmt.Errorf("%s: read creative: %w (nothing was changed)", op, err)
		if linkedinConnectionDefect(err) {
			return nil, res.systemScoped(linkedinExpiry(rerr))
		}
		return nil, rerr
	}
	if state.AccountID != "" && state.AccountID != accountID {
		return nil, fmt.Errorf("%s: creative %s is reported under ad account %s, not the connection's account %s: %w",
			op, creativeID, state.AccountID, accountID, domain.ErrCampaignAccountMismatch)
	}
	if state.CampaignID != campaign.PlatformCampaignID {
		return nil, fmt.Errorf("%s: creative %s is reported under campaign %q, not %s: %w",
			op, creativeID, state.CampaignID, campaign.PlatformCampaignID, domain.ErrLinkedInCreativeNotInCampaign)
	}
	switch state.IntendedStatus {
	case linkedin.StatusActive, linkedin.StatusPaused, linkedin.StatusDraft:
	case linkedin.StatusArchived, linkedin.StatusCanceled, linkedin.StatusPendingDeletion, linkedin.StatusRemoved:
		return nil, fmt.Errorf("%s: creative %s is %s: %w", op, creativeID, state.IntendedStatus, domain.ErrLinkedInCreativeUnwritable)
	default:
		return nil, fmt.Errorf("%s: creative %s reports an intendedStatus this service does not recognise; nothing was changed", op, creativeID)
	}
	if state.IntendedStatus == status {
		return &model.LinkedInCreativeStatusResult{CreativeID: creativeID, PreviousStatus: state.IntendedStatus, Outcome: model.MetaAdSetAlreadyInState}, nil
	}

	if beforeWrite != nil {
		if herr := beforeWrite(ctx); herr != nil {
			return nil, fmt.Errorf("%s: recording the change before the write failed, so nothing was sent: %w", op, herr)
		}
	}
	werr := client.SetCreativeIntendedStatus(ctx, creativeID, status)
	switch {
	case werr == nil:
		return &model.LinkedInCreativeStatusResult{CreativeID: creativeID, PreviousStatus: state.IntendedStatus, Outcome: model.MetaAdSetApplied}, nil
	case linkedin.IsOutcomeUnconfirmed(werr):
		return nil, &unconfirmedToggleError{err: werr}
	case errors.Is(werr, linkedin.ErrCreativeInReview):
		return nil, fmt.Errorf("%s: %w: %w", op, werr, domain.ErrLinkedInCreativeInReview)
	case linkedinConnectionDefect(werr):
		return nil, res.systemScoped(linkedinExpiry(fmt.Errorf("%s: %w", op, werr)))
	default:
		return nil, fmt.Errorf("%s: LinkedIn refused the write, so nothing was changed: %w", op, werr)
	}
}

// linkedInHeldCreatives returns the creatives the row holds as deliberately paused (cs#982).
func linkedInHeldCreatives(campaign *model.Campaign) []string {
	if campaign == nil {
		return nil
	}
	var held []string
	for _, id := range model.LinkedInUserPausedCreativeIDs(campaign.Result) {
		if linkedin.ValidateCreativeID(id) == nil && !slices.Contains(held, id) {
			held = append(held, id)
		}
	}
	return held
}

// linkedInHeldActivateErr maps a refusal of ActivateCampaignAndCreativesHolding decided before any
// write onto the domain sentinel toggle-campaign-status answers with; nil when err is none of them.
func linkedInHeldActivateErr(err error) error {
	switch {
	case errors.Is(err, linkedin.ErrHeldCreativeActive):
		return fmt.Errorf("%w: %w", domain.ErrLinkedInHeldCreativeActive, err)
	case errors.Is(err, linkedin.ErrHeldCreativeNotInCampaign):
		return fmt.Errorf("%w: %w", domain.ErrLinkedInCreativeNotInCampaign, err)
	case errors.Is(err, linkedin.ErrAllCreativesHeld):
		return fmt.Errorf("%w: %w", domain.ErrLinkedInAllCreativesHeld, err)
	}
	return nil
}
