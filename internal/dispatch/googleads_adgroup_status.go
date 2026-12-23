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
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
)

var _ service.GoogleAdGroupStatusToggler = (*GoogleAdsDispatcher)(nil)

// googleAdGroupRefusal is a resume the campaign resume's activation gates would refuse
// (domain.ErrGoogleAdGroupNotServable). Its reason is this service's own sentence, never Google's
// text, so the service may show it.
type googleAdGroupRefusal struct {
	reason string
	err    error
}

func (e *googleAdGroupRefusal) Error() string                { return e.err.Error() }
func (e *googleAdGroupRefusal) Unwrap() error                { return e.err }
func (e *googleAdGroupRefusal) AdGroupRefusalReason() string { return e.reason }

func googleAdGroupNotServable(reason string, cause error) error {
	return &googleAdGroupRefusal{reason: reason, err: fmt.Errorf("%w: %w", domain.ErrGoogleAdGroupNotServable, cause)}
}

// ToggleGoogleAdGroupStatus implements service.GoogleAdGroupStatusToggler: pause or resume ONE ad
// group of a Google Ads campaign (C17, G31, #1111), the ad group counterpart of
// ToggleGoogleAdStatus, with its guards in its order. Its ads are not touched.
//
// ORDER, every step before the write:
//
//  1. The ad group id and the status are validated (ErrGoogleAdInvalid, 400).
//  2. A campaign this service did not create is refused (ErrGoogleAdNotCreatedHere, 409).
//  3. Provenance, an addressable campaign id and the creating customer (googleAdsAdClient, 409).
//  4. The campaign, its ads and its ad groups are READ. No campaign is 404. A REMOVED campaign, a
//     Performance Max one (no ad groups) or one whose status Google did not report is
//     ErrGoogleAdUnwritable (409). The group must be listed under this campaign
//     (ErrGoogleAdNotInCampaign, 409); a REMOVED group is ErrGoogleAdUnwritable; any other status
//     that is not ENABLED or PAUSED, or a failed read, is an ordinary error (503).
//  5. Already at the requested status: ALREADY_IN_STATE, and NOTHING is sent.
//  6. A RESUME passes the campaign resume's activation gates (googleAdGroupResumeGate), else
//     ErrGoogleAdGroupNotServable (409).
//  7. beforeWrite, when non-nil, runs ONCE, here; if it fails nothing is sent.
//  8. ONE adGroups:mutate of the group's status, then a re-read of the group. A confirmed write
//     whose re-read shows the new status is APPLIED; an outcome that may have applied, or a
//     re-read that fails or shows another status, is an unconfirmedToggleError; Google's definite
//     refusal says nothing was changed.
func (d *GoogleAdsDispatcher) ToggleGoogleAdGroupStatus(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, adGroupID, status string, beforeWrite service.MetaAdSetBeforeWrite) (*model.GoogleAdGroupStatusResult, error) {
	const op = "toggle google ad group status"
	if !googleAdsNumericID(adGroupID) {
		return nil, fmt.Errorf("%s: ad group %q: %w", op, adGroupID, domain.ErrGoogleAdInvalid)
	}
	var want string
	switch status {
	case model.MetaAdSetStatusActive:
		want = googleads.StatusEnabled
	case model.MetaAdSetStatusPaused:
		want = googleads.StatusPaused
	default:
		return nil, fmt.Errorf("%s: unsupported status %q", op, status)
	}
	if !googleAdsCampaignCreatedHere(campaign) {
		return nil, fmt.Errorf("%s: %w", op, domain.ErrGoogleAdNotCreatedHere)
	}
	client, campaignID, err := d.googleAdsAdClient(ctx, op, projectID, platform, campaign)
	if err != nil {
		return nil, err
	}
	ads, err := client.ListCampaignAds(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("%s: read ads: %w (nothing was changed)", op, err)
	}
	if ads == nil {
		return nil, fmt.Errorf("%w: google-ads campaign %s", domain.ErrPlatformCampaignAbsent, campaignID)
	}
	switch {
	case ads.Status == "":
		return nil, fmt.Errorf("%s: campaign %s reported no status: %w", op, campaignID, domain.ErrGoogleAdUnwritable)
	case ads.Status == googleads.StatusRemoved:
		return nil, fmt.Errorf("%s: campaign %s is REMOVED: %w", op, campaignID, domain.ErrGoogleAdUnwritable)
	case ads.ChannelType == "PERFORMANCE_MAX":
		return nil, fmt.Errorf("%s: campaign %s is Performance Max, which has no ad groups: %w", op, campaignID, domain.ErrGoogleAdUnwritable)
	}
	groups, err := client.ListCampaignAdGroups(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("%s: read ad groups: %w (nothing was changed)", op, err)
	}
	target := googleAdsFindAdGroup(groups, adGroupID)
	if target == nil {
		return nil, fmt.Errorf("%s: ad group %s is not reported under campaign %s: %w", op, adGroupID, campaignID, domain.ErrGoogleAdNotInCampaign)
	}
	if target.Status == googleads.StatusRemoved {
		return nil, fmt.Errorf("%s: ad group %s is REMOVED: %w", op, adGroupID, domain.ErrGoogleAdUnwritable)
	}
	if target.Status != googleads.StatusEnabled && target.Status != googleads.StatusPaused {
		return nil, fmt.Errorf("%s: ad group %s reports a status this service does not recognise; nothing was changed", op, adGroupID)
	}
	out := &model.GoogleAdGroupStatusResult{AdGroupID: adGroupID, PreviousStatus: target.Status, CampaignStatus: ads.Status}
	for _, a := range ads.Ads {
		if a.AdGroupID == adGroupID && a.Status == googleads.StatusEnabled {
			out.EnabledAds++
		}
	}
	out.OtherEnabledAdGroups, out.LeftWithoutActiveAdGroup = googleAdsCampaignActiveAfter(campaign, ads.Status, groups, adGroupID, want)
	if target.Status == want {
		out.Outcome = model.MetaAdSetAlreadyInState
		return out, nil
	}
	if want == googleads.StatusEnabled {
		if gerr := googleAdGroupResumeGate(ctx, client, campaign, campaignID, adGroupID); gerr != nil {
			return nil, gerr
		}
	}

	if beforeWrite != nil {
		if herr := beforeWrite(ctx); herr != nil {
			return nil, fmt.Errorf("%s: recording the change before the write failed, so nothing was sent: %w", op, herr)
		}
	}
	werr := client.UpdateAdGroupStatus(ctx, adGroupID, want)
	switch {
	case werr == nil:
	case googleads.IsOutcomeUnconfirmed(werr):
		return nil, &unconfirmedToggleError{err: werr}
	default:
		return nil, fmt.Errorf("%s: Google Ads refused the write, so nothing was changed: %w", op, werr)
	}
	// Google acknowledged the group; the re-read is what confirms it. Either way the write was
	// sent, so a failed or disagreeing re-read is UNCONFIRMED, never a failure.
	after, rerr := client.ListCampaignAdGroups(ctx, campaignID)
	if rerr != nil {
		return nil, &unconfirmedToggleError{err: fmt.Errorf("%s: ad group %s was sent %s but could not be re-read: %w", op, adGroupID, want, rerr)}
	}
	if g := googleAdsFindAdGroup(after, adGroupID); g == nil || g.Status != want {
		got := "not listed"
		if g != nil {
			got = g.Status
		}
		return nil, &unconfirmedToggleError{err: fmt.Errorf("%s: ad group %s was sent %s but reads back %s", op, adGroupID, want, got)}
	}
	out.Outcome = model.MetaAdSetApplied
	return out, nil
}

// googleAdGroupResumeGate runs, for ONE ad group, the activation gates toggle-campaign-status
// ACTIVE runs for the campaign (ToggleStatus): reads only, before any write.
//
//   - googleAdsActivationGate: the row must record the campaign's serving resources (an adopted
//     or unprovisioned row is refused). Its keyword arm is replaced by the per-group read below.
//   - Display and Demand Gen: googleAdsGeoActivationGate, or googleAdsLiveGeoGate where the
//     campaign resume would read live locations (googleAdsActivationNeedsLiveGeo).
//   - Search: the group itself must hold an ENABLED positive keyword on Google (a live read of
//     that group, whatever the row records), or resuming it serves nothing.
//
// A gate's refusal is ErrGoogleAdGroupNotServable (409); a failed read is an ordinary error (503,
// nothing changed), folded in with %v so it cannot read as an unconfirmed change.
func googleAdGroupResumeGate(ctx context.Context, client *googleads.Client, campaign *model.Campaign, campaignID, adGroupID string) error {
	targets, _, _ := googleAdsToggleTargets(campaign)
	assetGroupID, assetGroupLinks := googleAdsToggleAssetGroup(campaign)
	if gerr := googleAdsActivationGate(campaign, targets, true, assetGroupID, assetGroupLinks); gerr != nil {
		return googleAdGroupNotServable("this service has no record of the campaign's ad groups and ads, so it cannot confirm the campaign can serve; resume the ad group in Google Ads", gerr)
	}
	var geoErr error
	if googleAdsActivationNeedsLiveGeo(campaign) {
		geoErr = googleAdsLiveGeoGate(ctx, client, campaign)
	} else {
		geoErr = googleAdsGeoActivationGate(campaign)
	}
	if geoErr != nil {
		if errors.Is(geoErr, domain.ErrCampaignNoLocationTargeting) {
			return googleAdGroupNotServable("the campaign has no confirmed location targeting, so the ad group would serve wherever the ad account allows; add locations to the campaign first", geoErr)
		}
		return geoErr
	}
	if !googleAdsSearchArm(campaign) {
		return nil
	}
	kws, err := client.ListAdGroupKeywords(ctx, campaignID, adGroupID)
	if err != nil {
		return fmt.Errorf("toggle google ad group status: the live keywords of ad group %s could not be read, so it was not resumed: %v (nothing was changed)", adGroupID, err)
	}
	for _, k := range kws {
		if k.Status == googleads.StatusEnabled {
			return nil
		}
	}
	return googleAdGroupNotServable("the ad group holds no ENABLED keyword on Google Ads, so it cannot serve on Search; add a keyword to it first",
		fmt.Errorf("ad group %s of campaign %s holds no ENABLED keyword", adGroupID, campaignID))
}

// googleAdsFindAdGroup is the ad group with id in groups, or nil.
func googleAdsFindAdGroup(groups []googleads.CampaignAdGroup, id string) *googleads.CampaignAdGroup {
	for i := range groups {
		if groups[i].ID == id {
			return &groups[i]
		}
	}
	return nil
}

// googleAdsCampaignActiveAfter counts the OTHER ad groups Google reports ENABLED, and says whether
// the campaign is left with no active ad group once adGroupID is at want, as
// googleAdsGroupActiveAfter does for ads. An other group is active if Google reports it ENABLED,
// or — only while the campaign itself is PAUSED, since its pause cascaded to every group — if it
// is one of the row's recorded groups not held as deliberately paused, which the next campaign
// resume enables.
func googleAdsCampaignActiveAfter(campaign *model.Campaign, campaignStatus string, groups []googleads.CampaignAdGroup, adGroupID, want string) (otherEnabled int, leftWithout bool) {
	recorded := map[string]bool{}
	targets, _, _ := googleAdsToggleTargets(campaign)
	for _, t := range targets {
		recorded[t.AdGroupID] = true
	}
	held := googleAdsHeldAdGroups(campaign)
	active := 0
	for _, g := range groups {
		if g.ID == adGroupID {
			continue
		}
		switch {
		case g.Status == googleads.StatusEnabled:
			otherEnabled++
			active++
		case g.Status == googleads.StatusPaused && campaignStatus == googleads.StatusPaused && recorded[g.ID] && !held[g.ID]:
			active++
		}
	}
	if want == googleads.StatusEnabled {
		return otherEnabled, false
	}
	return otherEnabled, active == 0
}

// googleAdsHeldAdGroups returns the ad groups the row holds as deliberately paused (#1111).
func googleAdsHeldAdGroups(campaign *model.Campaign) map[string]bool {
	if campaign == nil {
		return nil
	}
	held := map[string]bool{}
	for _, id := range model.GoogleUserPausedAdGroupIDs(campaign.Result) {
		if id = strings.TrimSpace(id); googleAdsNumericID(id) {
			held[id] = true
		}
	}
	return held
}
