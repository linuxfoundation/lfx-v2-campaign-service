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
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
)

// metaAdSetTarget is the ad set an edit writes, proven to be the one this service created for the
// campaign, in the ad account the campaign was created under.
type metaAdSetTarget struct {
	client *meta.Client
	// res and creds are the connection client was built from, for a caller that needs a client of its
	// own (AddMetaAd: this one carries no Page).
	res       *resolved
	creds     metaCreds
	accountID string
	adSetID   string
	// settings is the campaign and its ad set as Meta reports them now; settings.AdSet is never nil.
	settings *meta.CampaignSettings
}

// openMetaAdSet makes the identity checks the end-date and targeting edits and the ad add share (#979, #981, #1105), all
// before any write: the row records the account it was created under and an addressable ad set; the
// connection resolves to that account; Meta reports the campaign under it, and the ad set under the
// campaign. A row without an ad set (an ADOPTED campaign) is refused rather than resolved by listing
// ad sets, as WriteBudget and WriteBid do. op names the operation in errors, what the thing being
// changed in sentences, and refuse builds the caller's 409.
func (d *MetaDispatcher) openMetaAdSet(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign,
	op, what string, refuse func(reason string, cause error) error) (*metaAdSetTarget, error) {
	created := metaCreationAccountID(campaign)
	if created == "" {
		return nil, fmt.Errorf("%s: campaign %s does not record which ad account it was created under, so its ad set cannot be resolved against any account: %w",
			op, campaign.PlatformCampaignID, errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch))
	}
	adSetID := strings.TrimSpace(metaAdSetID(campaign))
	if metaSeveralAdSets(campaign) {
		return nil, refuse(metaSeveralAdSetsReason(what), domain.ErrMetaSeveralAdSets)
	}
	if adSetID == "" {
		return nil, refuse("this campaign records no ad set created here (it was adopted or never fully created); change its "+what+" in Meta Ads Manager",
			fmt.Errorf("campaign %s records no ad set", campaign.PlatformCampaignID))
	}
	if err := meta.ValidateAdSetID(adSetID); err != nil {
		return nil, refuse("the ad set id recorded for this campaign cannot be used to address Meta; change its "+what+" in Meta Ads Manager", err)
	}

	res, creds, err := d.resolveMetaCredentials(ctx, projectID, platform, d.creds.existingResolver(created))
	if err != nil {
		return nil, err
	}
	accountID, err := requireMetaAccountID(res, projectID)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	// Shape before any request: verifyMetaAccountMatch reads a malformed current id as "unknown" and
	// proceeds (see WriteBid).
	if verr := meta.ValidateAccountID(accountID); verr != nil {
		return nil, res.systemScoped(fmt.Errorf("%w: %w: %s: the connection's ad account id cannot address a meta request: %w",
			domain.ErrConnectionNotUsable, domain.ErrProviderConfigInvalid, op, verr))
	}
	if err := verifyMetaAccountMatch(op, campaign, accountID); err != nil {
		return nil, err
	}
	client := d.cachedMetaClient(projectID, platform, res, creds)

	settings, err := client.GetCampaignSettings(ctx, campaign.PlatformCampaignID, adSetID)
	if err != nil {
		if errors.Is(err, meta.ErrAdSetNotInCampaign) {
			return nil, refuse("the ad set recorded for this campaign is not reported under it on Meta; change the "+what+" in Meta Ads Manager", err)
		}
		return nil, fmt.Errorf("%s: read campaign: %w", op, err)
	}
	if settings.AccountID != created {
		return nil, fmt.Errorf("%s: campaign %s is reported under ad account %s, not the account %s it was created under: %w",
			op, campaign.PlatformCampaignID, settings.AccountID, created, domain.ErrCampaignAccountMismatch)
	}
	if settings.AdSet == nil {
		return nil, refuse("Meta does not report the ad set recorded for this campaign, so there is no "+what+" to change",
			fmt.Errorf("ad set %s not reported", adSetID))
	}
	return &metaAdSetTarget{client: client, res: res, creds: creds, accountID: accountID, adSetID: adSetID, settings: settings}, nil
}

// metaClosedStatus returns why an edit of what must be refused for the campaign's or the ad set's
// status, or "" when both are reported and neither is DELETED or ARCHIVED. BOTH are checked: an ad
// set can be archived or deleted under a campaign that is neither.
func metaClosedStatus(settings *meta.CampaignSettings, what string) (reason string, cause error) {
	for _, o := range []struct {
		object string
		status *string
	}{{"campaign", settings.Status}, {"ad set", settings.AdSet.Status}} {
		status := ""
		if o.status != nil {
			status = strings.ToUpper(strings.TrimSpace(*o.status))
		}
		switch status {
		case "":
			return "Meta did not report the " + o.object + "'s status, so its " + what + " cannot be changed safely",
				fmt.Errorf("campaign %s: %s reported no status", settings.CampaignID, o.object)
		case "DELETED", "ARCHIVED":
			return "the " + o.object + " is deleted or archived on Meta, so its " + what + " cannot be changed",
				fmt.Errorf("campaign %s: %s is %s", settings.CampaignID, o.object, status)
		}
	}
	return "", nil
}
