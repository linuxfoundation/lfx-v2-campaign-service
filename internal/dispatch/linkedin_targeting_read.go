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
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// ReadTargeting implements service.TargetingReader for LinkedIn (#851): one account-scoped GET of
// the campaign (linkedin.Client.GetCampaignSettings, the read ReadSettings and the targeting
// update already make), whose targetingCriteria is parsed into update-campaign-targeting's
// request shape so the Optimize editor opens on what LinkedIn serves.
//
// STRICTLY READ-ONLY: nothing is mutated upstream and nothing is written to the row. No deployment
// gate: it sends nothing to LinkedIn but the read.
//
// PROVENANCE is ReadSettings': the stored id is validated verbatim, unknown provenance and a
// different account fail closed (409) before or after the read, and a 404 is absence only once the
// ad account is confirmed readable.
//
// ROUND TRIP. The row's recorded employer exclusions (the staff exclusions every update merges
// back) are removed from exclude.employers and reported on their own, so the editor does not offer
// a removal that cannot take effect. Editable then says whether the update would accept the
// result sent back unchanged: the deployment gate, the same row and campaign checks WriteTargeting
// makes (adopted, exclusions and location facet recorded; account and status reported, not
// terminal), the upstream facet matching the recorded one the update would send under, and
// PrepareTargetingUpdate's rules. A targeting LinkedIn reports in a shape the request
// cannot hold at all is ErrTargetingUnreadable (409).
func (d *LinkedInDispatcher) ReadTargeting(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.CampaignTargetingReadback, error) {
	const op = "read linkedin campaign targeting"
	if err := linkedin.ValidateCampaignID(campaign.PlatformCampaignID); err != nil {
		return nil, fmt.Errorf("%s: the campaign row's platform campaign id is not a canonical LinkedIn campaign id; re-dispatch the campaign: %w: %w",
			op, err, domain.ErrCampaignUpstreamIdentityMismatch)
	}
	created := linkedInCreationAccountID(campaign)
	if created == "" {
		return nil, fmt.Errorf("%s: campaign %s does not record which ad account it was created under, so its id cannot be resolved against any account: %w",
			op, campaign.PlatformCampaignID, errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch))
	}
	res, creds, err := d.resolveLinkedInCredentials(ctx, projectID, platform, d.creds.existingResolver(created))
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

	settings, err := client.GetCampaignSettings(ctx, campaign.PlatformCampaignID)
	if err != nil {
		if linkedinConnectionDefect(err) {
			return nil, res.systemScoped(linkedinExpiry(fmt.Errorf("%s: %w", op, err)))
		}
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	if settings == nil {
		return nil, fmt.Errorf("%w: linkedin campaign %s", domain.ErrPlatformCampaignAbsent, campaign.PlatformCampaignID)
	}
	if settings.AccountID != "" && settings.AccountID != accountID {
		return nil, fmt.Errorf("%s: campaign %s is reported under ad account %s, not the connection's account %s: %w",
			op, campaign.PlatformCampaignID, settings.AccountID, accountID, domain.ErrCampaignUpstreamIdentityMismatch)
	}

	current, err := linkedin.ParseTargetingCriteria(settings.TargetingCriteria)
	if err != nil {
		return nil, fmt.Errorf("%s: campaign %s: %w: %w", op, campaign.PlatformCampaignID, err, domain.ErrTargetingUnreadable)
	}
	return linkedinTargetingReadback(campaign, settings, current), nil
}

// linkedinTargetingReadback builds the readback from the parsed targeting and the row, deciding
// Editable with the checks WriteTargeting would make. Pure: it makes no request.
func linkedinTargetingReadback(campaign *model.Campaign, settings *linkedin.CampaignSettings, current *linkedin.CurrentTargeting) *model.CampaignTargetingReadback {
	rb := &model.CampaignTargetingReadback{
		PlatformCampaignID: settings.CampaignID,
		GeoTargets:         current.GeoURNs,
		LocationFacet:      current.LocationFacet,
		InterfaceLocales:   current.InterfaceLocales,
		CampaignLocale:     settings.Locale,
	}
	targeting := current.Targeting
	exclusions, exclErr := linkedinRecordedEmployerExclusions(campaign)
	if exclErr == nil {
		rb.EmployerExclusions = make([]string, 0, len(exclusions))
		for _, v := range exclusions {
			if v = strings.TrimSpace(v); v != "" {
				rb.EmployerExclusions = append(rb.EmployerExclusions, v)
			}
		}
		targeting = linkedin.WithoutEmployerExclusions(targeting, exclusions)
	}
	rb.Include = targeting.Include
	rb.Exclude = targeting.Exclude
	rb.NotEditableReason = linkedinTargetingNotEditable(campaign, settings, targeting, current, exclusions, exclErr)
	rb.Editable = rb.NotEditableReason == ""
	return rb
}

// linkedinTargetingNotEditable returns why update-campaign-targeting would refuse the readback
// sent back unchanged, or "" when it would accept it. Every sentence is service-authored.
func linkedinTargetingNotEditable(campaign *model.Campaign, settings *linkedin.CampaignSettings, targeting *linkedin.Targeting, current *linkedin.CurrentTargeting, exclusions []string, exclErr error) string {
	if !linkedinTargetingUpdateEnabled() {
		return errLinkedInTargetingUpdateDisabled
	}
	if linkedInAdopted(campaign) {
		return "this campaign was adopted, so its targeting can only be changed in LinkedIn Campaign Manager"
	}
	if exclErr != nil {
		return "this campaign's row does not record the employer exclusions it was created with, so its targeting can only be changed in LinkedIn Campaign Manager"
	}
	// The campaign checks WriteTargeting makes on the same read, after its row checks.
	if settings.AccountID == "" {
		return "LinkedIn did not report this campaign's ad account, so an update would be refused; change its targeting in LinkedIn Campaign Manager"
	}
	if settings.Status == nil {
		return "LinkedIn did not report this campaign's status, so an update would be refused; change its targeting in LinkedIn Campaign Manager"
	}
	if settings.Terminal() {
		return "this campaign is " + *settings.Status + " on LinkedIn and can never serve again, so its targeting cannot be changed"
	}
	recorded, err := linkedinRecordedLocationFacet(campaign)
	if err != nil {
		return "this campaign's row records a location facet this service does not send, so its targeting can only be changed in LinkedIn Campaign Manager"
	}
	if recorded == "" {
		recorded = linkedin.FacetLocations
	}
	if recorded != current.LocationFacet {
		return fmt.Sprintf("LinkedIn targets this campaign's locations by %s, but an update would send them as %s; change its targeting in LinkedIn Campaign Manager", current.LocationFacet, recorded)
	}
	// Age, gender and years of experience (#975) are create-only: the update lever does not carry
	// them, so say that rather than PrepareTargetingUpdate's "unknown facet".
	if used := linkedin.ExtraTargetingFacetsUsed(targeting); len(used) > 0 {
		return "this campaign targets by " + strings.Join(used, ", ") + ", which the targeting update does not carry; change its targeting in LinkedIn Campaign Manager"
	}
	// The search-based facets (#1015) can be updated only where their deployment gate is on.
	if used := linkedin.SearchTargetingFacetsUsed(targeting); len(used) > 0 && !linkedinSearchTargetingFacetsEnabled() {
		return "this campaign targets by " + strings.Join(used, ", ") + ", which this deployment's targeting update does not send (" +
			constants.EnvLinkedInAdsSearchTargetingFacetsEnabled + " is not \"true\"); change its targeting in LinkedIn Campaign Manager"
	}
	// So can the list-based facets (#1047).
	if used := linkedin.ListTargetingFacetsUsed(targeting); len(used) > 0 && !linkedinListTargetingFacetsEnabled() {
		return "this campaign targets by " + strings.Join(used, ", ") + ", which this deployment's targeting update does not send (" +
			constants.EnvLinkedInAdsListTargetingFacetsEnabled + " is not \"true\"); change its targeting in LinkedIn Campaign Manager"
	}
	if _, err := linkedin.PrepareGatedTargetingUpdate(targeting, current.GeoURNs, exclusions, linkedinSearchTargetingFacetsEnabled(), linkedinListTargetingFacetsEnabled()); err != nil {
		reason, ok := linkedin.TargetingUpdateReason(err)
		if !ok {
			reason = "the targeting LinkedIn reports is not one this service can send"
		}
		return "an update would refuse this targeting as read: " + reason
	}
	return ""
}
