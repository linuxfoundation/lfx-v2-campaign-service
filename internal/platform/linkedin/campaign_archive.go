// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
)

// ---------------------------------------------------------------------------
// Archive a campaign (cs#1040, LinkedIn brief item LC4)
//
// THE WRITE is a Rest.li PARTIAL_UPDATE {"patch":{"$set":{"status":"ARCHIVED"}}} on
// adAccounts/{account}/adCampaigns/{id}, the write UpdateCampaignStatus sends for ACTIVE and PAUSED,
// sent ONCE (withSendOnce). "Create and Manage Campaigns" (li-lms-2026-11) lists ARCHIVED among the
// campaign statuses ("Denotes that the campaign is presently inactive, and should mostly be hidden
// in the UI until un-archived") and un-archiving as setting the status back, so archiving loses
// nothing a delete would:
// https://learn.microsoft.com/en-us/linkedin/marketing/integrations/ads/account-structure/create-and-manage-campaigns
//
// WHICH CAMPAIGNS (DecideArchive, from the campaign read): an ACTIVE campaign is refused, since this
// service has no pause-then-archive step and an archive must never be what stops paid delivery
// unannounced; PAUSED, DRAFT and COMPLETED are archived; ARCHIVED sends nothing; a terminal status
// (CANCELED, PENDING_DELETION, REMOVED) or none reported is refused.
//
// NOT PROBED LIVE. The dispatcher offers it only behind LINKEDIN_ADS_CAMPAIGN_ARCHIVE_ENABLED; this
// package does not read the flag.
// ---------------------------------------------------------------------------

// ErrArchiveActive refuses archiving a campaign LinkedIn reports ACTIVE. Nothing was sent.
var ErrArchiveActive = errors.New("linkedin: the campaign is ACTIVE; pause it before archiving it")

// ErrArchiveUnwritable refuses a campaign whose status cannot become ARCHIVED here (terminal, or
// not reported). Nothing was sent.
var ErrArchiveUnwritable = errors.New("linkedin: the campaign cannot be archived")

// ErrArchiveRefused marks LinkedIn's definite refusal (400 or 422) of the ARCHIVED write. Nothing
// was changed.
var ErrArchiveRefused = errors.New("linkedin: LinkedIn refused to archive the campaign")

// DecideArchive reports whether the campaign, as GetCampaignSettings read it, is archived by a
// write (send true), is ARCHIVED already (send false), or is refused (an error wrapping
// ErrArchiveActive or ErrArchiveUnwritable). It makes no request.
func DecideArchive(s *CampaignSettings) (send bool, err error) {
	if s == nil || s.Status == nil {
		return false, fmt.Errorf("%w: LinkedIn reported no status for it", ErrArchiveUnwritable)
	}
	switch *s.Status {
	case StatusArchived:
		return false, nil
	case StatusActive:
		return false, ErrArchiveActive
	case StatusPaused, StatusDraft, StatusCompleted:
		return true, nil
	}
	return false, fmt.Errorf("%w: it is %s", ErrArchiveUnwritable, *s.Status)
}

// ArchiveCampaign sends ONE PARTIAL_UPDATE setting the campaign's status to ARCHIVED, never
// retried. The caller is responsible for having read the campaign and decided (DecideArchive).
// Errors, for the caller to classify in this order: IsOutcomeUnconfirmed (it may have applied),
// ErrArchiveRefused (definite); anything else is a failure before or without a write.
func (c *Client) ArchiveCampaign(ctx context.Context, campaignID string) error {
	if err := c.validateCredentialShape(); err != nil {
		return err
	}
	if err := ValidateCampaignID(campaignID); err != nil {
		return err
	}
	accountID, err := c.resolveAccountID("")
	if err != nil {
		return fmt.Errorf("linkedin: %w", err)
	}
	if !ValidAccountID(accountID) {
		return fmt.Errorf("linkedin: ad account id %q is not a positive 64-bit integer", accountID)
	}
	path := fmt.Sprintf("adAccounts/%s/adCampaigns/%s", accountID, campaignID)
	body := map[string]any{"patch": map[string]any{"$set": map[string]any{"status": StatusArchived}}}
	headers := map[string]string{"X-Restli-Method": "PARTIAL_UPDATE"}
	if _, err := c.doRequest(withSendOnce(ctx), http.MethodPost, path, body, nil, headers, true); err != nil {
		var ae *apiError
		if errors.As(err, &ae) && isMutatingMethod(ae.Method) &&
			(ae.StatusCode == http.StatusBadRequest || ae.StatusCode == http.StatusUnprocessableEntity) {
			return fmt.Errorf("linkedin: archive campaign %s: %w (HTTP %d)", campaignID, ErrArchiveRefused, ae.StatusCode)
		}
		return fmt.Errorf("linkedin: archive campaign %s: %w", campaignID, err)
	}
	return nil
}
