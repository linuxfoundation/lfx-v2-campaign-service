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

// metaAdSetTarget is the ad set an edit writes, proven to be one this service created for the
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

// metaAdSetEdit is an edit as openMetaAdSets needs it. op names the operation in errors, what the thing
// being changed in sentences, and refuse builds the caller's 409. adSetID is the ad set the request
// names, "" for none; every asks for all the recorded ad sets instead.
type metaAdSetEdit struct {
	op, what string
	adSetID  string
	every    bool
	refuse   func(reason string, cause error) error
}

// openMetaAdSet is openMetaAdSets for the one ad set metaAdSetForEdit picks.
func (d *MetaDispatcher) openMetaAdSet(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, edit metaAdSetEdit) (*metaAdSetTarget, error) {
	edit.every = false
	targets, err := d.openMetaAdSets(ctx, projectID, platform, campaign, edit)
	if err != nil {
		return nil, err
	}
	return targets[0], nil
}

// openMetaAdSets makes the identity checks the end-date and targeting edits and the ad add share (#979, #981, #1105), all
// before any write: the row records the account it was created under and an addressable ad set; the
// connection resolves to that account; Meta reports the campaign under it, and each ad set under the
// campaign. A row without an ad set (an ADOPTED campaign) is refused rather than resolved by listing
// ad sets, as WriteBudget and WriteBid do. It returns at least one ad set.
func (d *MetaDispatcher) openMetaAdSets(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, edit metaAdSetEdit) ([]*metaAdSetTarget, error) {
	op, what, refuse := edit.op, edit.what, edit.refuse
	created := metaCreationAccountID(campaign)
	if created == "" {
		return nil, fmt.Errorf("%s: campaign %s does not record which ad account it was created under, so its ad set cannot be resolved against any account: %w",
			op, campaign.PlatformCampaignID, errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch))
	}
	var ids []string
	if edit.every && metaSeveralAdSets(campaign) {
		ids = model.MetaRecordedAdSetIDs(campaign.Result)
	}
	if len(ids) == 0 {
		id, reason, cause := metaAdSetForEdit(campaign, edit.adSetID, what)
		if reason != "" {
			return nil, refuse(reason, cause)
		}
		ids = []string{id}
	}
	if ids[0] == "" {
		return nil, refuse("this campaign records no ad set created here (it was adopted or never fully created); change its "+what+" in Meta Ads Manager",
			fmt.Errorf("campaign %s records no ad set", campaign.PlatformCampaignID))
	}
	for _, id := range ids {
		if err := meta.ValidateAdSetID(id); err != nil {
			return nil, refuse("the ad set id recorded for this campaign cannot be used to address Meta; change its "+what+" in Meta Ads Manager", err)
		}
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
	base := metaAdSetTarget{client: d.cachedMetaClient(projectID, platform, res, creds), res: res, creds: creds, accountID: accountID}
	targets := make([]*metaAdSetTarget, 0, len(ids))
	for _, id := range ids {
		t := base
		t.adSetID = id
		one := edit
		if len(ids) > 1 {
			one.refuse = func(reason string, cause error) error { return refuse("ad set "+id+": "+reason, cause) }
		}
		if t.settings, err = readMetaAdSetTarget(ctx, t.client, campaign, created, id, one); err != nil {
			return nil, err
		}
		targets = append(targets, &t)
	}
	return targets, nil
}

// readMetaAdSetTarget reads the campaign and one of its recorded ad sets, and refuses unless Meta reports
// the campaign under the account it was created in and the ad set under the campaign.
func readMetaAdSetTarget(ctx context.Context, client *meta.Client, campaign *model.Campaign, created, adSetID string, edit metaAdSetEdit) (*meta.CampaignSettings, error) {
	op, what, refuse := edit.op, edit.what, edit.refuse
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
	return settings, nil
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
