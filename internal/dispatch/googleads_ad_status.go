// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
)

var (
	_ service.GoogleAdStatusToggler = (*GoogleAdsDispatcher)(nil)
	_ service.GoogleAdLister        = (*GoogleAdsDispatcher)(nil)
)

// googleAdsAdClient applies the guards the ad list and the ad lever share, in the bid strategy
// lever's order: provenance (fails closed before the connection is resolved), an addressable
// campaign id, then a connection that resolves to the creating customer.
func (d *GoogleAdsDispatcher) googleAdsAdClient(ctx context.Context, op, projectID string, platform model.Provider, campaign *model.Campaign) (*googleads.Client, string, error) {
	if campaign == nil {
		return nil, "", fmt.Errorf("%s: %w", op, domain.ErrStoredPlatformIDInvalid)
	}
	created := googleAdsCreationCustomerID(campaign)
	if created == "" {
		return nil, "", fmt.Errorf("%s: campaign %s does not record which customer it was created under: %w",
			op, campaign.PlatformCampaignID, errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch))
	}
	campaignID := strings.TrimSpace(campaign.PlatformCampaignID)
	if err := googleads.ValidateCampaignID(campaignID); err != nil {
		return nil, "", fmt.Errorf("%s: %w: %w", op, err, domain.ErrStoredPlatformIDInvalid)
	}
	client, err := d.resolveGoogleAdsClient(ctx, projectID, platform, campaign)
	if err != nil {
		return nil, "", err
	}
	if created != client.CustomerID() {
		return nil, "", fmt.Errorf("%s: campaign %s was created under customer %s but the project's current connection resolves to customer %s: %w",
			op, campaignID, created, client.CustomerID(), domain.ErrCampaignAccountMismatch)
	}
	return client, campaignID, nil
}

// ListGoogleAds implements service.GoogleAdLister (C17, #1021): every ad of the campaign with its
// ad group and status, as Google reports them. A pure read, so no deployment gate (as
// ReadBidStrategy). A Performance Max campaign has no ads and lists none.
func (d *GoogleAdsDispatcher) ListGoogleAds(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.GoogleCampaignAds, error) {
	const op = "list google ads"
	client, campaignID, err := d.googleAdsAdClient(ctx, op, projectID, platform, campaign)
	if err != nil {
		return nil, err
	}
	ads, err := client.ListCampaignAds(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	if ads == nil {
		return nil, fmt.Errorf("%w: google-ads campaign %s", domain.ErrPlatformCampaignAbsent, campaignID)
	}
	out := &model.GoogleCampaignAds{ChannelType: ads.ChannelType, Ads: make([]model.GoogleCampaignAd, 0, len(ads.Ads))}
	for _, a := range ads.Ads {
		out.Ads = append(out.Ads, model.GoogleCampaignAd{
			AdGroupID: a.AdGroupID, AdGroupName: a.AdGroupName, AdGroupStatus: a.AdGroupStatus,
			AdID: a.AdID, AdType: a.AdType, Status: a.Status,
		})
	}
	return out, nil
}

// ToggleGoogleAdStatus implements service.GoogleAdStatusToggler: pause or resume ONE ad of a Google
// Ads campaign (C17 step 1, G31, #1021), the Google counterpart of ToggleLinkedInCreativeStatus.
// Like the bid strategy lever it confirms the campaign is the project's, reads first, sends once and
// reports an unclear result as unconfirmed.
//
// ORDER, every step before the write:
//
//  1. The ad group and ad ids and the status are validated (ErrGoogleAdInvalid, 400).
//  2. A campaign this service did not create (adopted, or no recorded budget) is refused
//     (ErrGoogleAdNotCreatedHere, 409): the campaign toggle's record protects only its own ads.
//  3. Provenance, an addressable campaign id and the creating customer (409).
//  4. The campaign and its ads are READ (ListCampaignAds). No campaign is 404. A REMOVED campaign,
//     a Performance Max one (it has no ads) or one whose status Google did not report is
//     ErrGoogleAdUnwritable (409). The ad must be listed under the named ad group
//     (ErrGoogleAdNotInCampaign, 409); a REMOVED ad or ad group is ErrGoogleAdUnwritable; any
//     other status that is not ENABLED or PAUSED, or a failed read, is an ordinary error (503).
//  5. Already at the requested status: ALREADY_IN_STATE, and NOTHING is sent.
//  6. beforeWrite, when non-nil, runs ONCE, here; if it fails nothing is sent.
//  7. ONE adGroupAds:mutate of the ad's status: nil is APPLIED, an outcome that may have applied
//     is an unconfirmedToggleError, and Google's definite refusal says nothing was changed.
//
// The result also says whether the ad group is left with no active ad (LeftWithoutActiveAd).
func (d *GoogleAdsDispatcher) ToggleGoogleAdStatus(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, adGroupID, adID, status string, beforeWrite service.MetaAdSetBeforeWrite) (*model.GoogleAdStatusResult, error) {
	const op = "toggle google ad status"
	if !googleAdsNumericID(adGroupID) || !googleAdsNumericID(adID) {
		return nil, fmt.Errorf("%s: ad group %q, ad %q: %w", op, adGroupID, adID, domain.ErrGoogleAdInvalid)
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
		return nil, fmt.Errorf("%s: campaign %s is Performance Max, which has no ads: %w", op, campaignID, domain.ErrGoogleAdUnwritable)
	}
	var target *googleads.CampaignAd
	for i := range ads.Ads {
		if ads.Ads[i].AdGroupID == adGroupID && ads.Ads[i].AdID == adID {
			target = &ads.Ads[i]
			break
		}
	}
	if target == nil {
		return nil, fmt.Errorf("%s: ad %s is not reported under ad group %s of campaign %s: %w",
			op, adID, adGroupID, campaignID, domain.ErrGoogleAdNotInCampaign)
	}
	if target.Status == googleads.StatusRemoved || target.AdGroupStatus == googleads.StatusRemoved {
		return nil, fmt.Errorf("%s: ad %s~%s is %s (its ad group is %s): %w", op, adGroupID, adID, target.Status, target.AdGroupStatus, domain.ErrGoogleAdUnwritable)
	}
	if target.Status != googleads.StatusEnabled && target.Status != googleads.StatusPaused {
		return nil, fmt.Errorf("%s: ad %s~%s reports a status this service does not recognise; nothing was changed", op, adGroupID, adID)
	}
	out := &model.GoogleAdStatusResult{AdGroupID: adGroupID, AdID: adID, PreviousStatus: target.Status, AdGroupStatus: target.AdGroupStatus}
	out.OtherEnabledAds, out.LeftWithoutActiveAd = googleAdsGroupActiveAfter(campaign, ads.Status, ads.Ads, adGroupID, adID, want)
	if target.Status == want {
		out.Outcome = model.MetaAdSetAlreadyInState
		return out, nil
	}

	if beforeWrite != nil {
		if herr := beforeWrite(ctx); herr != nil {
			return nil, fmt.Errorf("%s: recording the change before the write failed, so nothing was sent: %w", op, herr)
		}
	}
	werr := client.UpdateAdStatus(ctx, adGroupID, adID, want)
	switch {
	case werr == nil:
		out.Outcome = model.MetaAdSetApplied
		return out, nil
	case googleads.IsOutcomeUnconfirmed(werr):
		return nil, &unconfirmedToggleError{err: werr}
	default:
		return nil, fmt.Errorf("%s: Google Ads refused the write, so nothing was changed: %w", op, werr)
	}
}

// googleAdsGroupActiveAfter counts the OTHER ads of adGroupID that Google reports ENABLED, and says
// whether the group is left with no active ad once this ad is at want. An other ad is active if
// Google reports it ENABLED, or — only while the campaign itself is PAUSED, since its pause
// cascaded to every ad — if it is one of the campaign's recorded ads not held as deliberately
// paused, which the next campaign resume enables. On an ENABLED campaign a PAUSED sibling serves
// nothing and no resume will run, so it does not count.
func googleAdsGroupActiveAfter(campaign *model.Campaign, campaignStatus string, ads []googleads.CampaignAd, adGroupID, adID, want string) (otherEnabled int, leftWithout bool) {
	if want == googleads.StatusEnabled {
		for _, a := range ads {
			if a.AdGroupID == adGroupID && a.AdID != adID && a.Status == googleads.StatusEnabled {
				otherEnabled++
			}
		}
		return otherEnabled, false
	}
	recorded := map[string]bool{}
	targets, _, _ := googleAdsToggleTargets(campaign)
	for _, t := range targets {
		for _, id := range t.AdIDs {
			recorded[model.GoogleAdKey(t.AdGroupID, id)] = true
		}
	}
	active := 0
	for _, a := range ads {
		if a.AdGroupID != adGroupID || a.AdID == adID {
			continue
		}
		switch {
		case a.Status == googleads.StatusEnabled:
			otherEnabled++
			active++
		case a.Status == googleads.StatusPaused && campaignStatus == googleads.StatusPaused &&
			recorded[model.GoogleAdKey(a.AdGroupID, a.AdID)] &&
			!model.GoogleAdHeldPaused(campaign.Result, a.AdGroupID, a.AdID):
			active++
		}
	}
	return otherEnabled, active == 0
}

// googleAdsNumericID reports whether s is a non-empty run of ASCII digits, the shape an ad group
// or ad id must have before it is interpolated into a resource name.
func googleAdsNumericID(s string) bool {
	if s == "" || len(s) > 19 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// googleAdsHeldAds returns the ads ("{adGroupId}~{adId}") the row holds as deliberately paused.
func googleAdsHeldAds(campaign *model.Campaign) map[string]bool {
	if campaign == nil {
		return nil
	}
	held := map[string]bool{}
	for _, k := range model.GoogleUserPausedAdKeys(campaign.Result) {
		g, a, ok := strings.Cut(k, "~")
		if ok && googleAdsNumericID(g) && googleAdsNumericID(a) {
			held[k] = true
		}
	}
	return held
}

// googleAdsHoldTargets is a campaign ACTIVATE's answer to deliberate per-ad pauses (#1021) and
// per-ad-group pauses (#1111), as LinkedIn's ActivateCampaignAndCreativesHolding is: every held ad
// and ad group is READ first, and nothing is written unless Google reports it not serving. A held
// ad ENABLED on Google is ErrGoogleHeldAdActive, a held ad group ENABLED is
// ErrGoogleHeldAdGroupActive; one Google no longer lists, or reports REMOVED, is left alone; an
// unreadable list fails closed. A held ad group Google reports PAUSED stays PAUSED, but its
// unheld ads are enabled beneath it (AdsOnly), so resuming the group later serves them rather than
// finding them still paused by the campaign's own pause cascade; one not listed or REMOVED is
// dropped. Held ads are removed from their group, and a group left with none is toggled alone
// (NoAds). A campaign left with no ad group to enable is ErrGoogleAllAdGroupsHeld, and one left
// with no ad in such a group ErrGoogleAllAdsHeld.
// Reads only.
func googleAdsHoldTargets(ctx context.Context, client *googleads.Client, campaign *model.Campaign, targets []googleads.AdGroupStatusTarget, held, heldGroups map[string]bool) ([]googleads.AdGroupStatusTarget, error) {
	const op = "toggle google ads campaign status"
	ads, err := client.ListCampaignAds(ctx, campaign.PlatformCampaignID)
	if err != nil {
		return nil, fmt.Errorf("%s: read the deliberately paused ads: %w (nothing was changed)", op, err)
	}
	if ads == nil {
		return nil, fmt.Errorf("%s: campaign %s no longer reads back while checking its deliberately paused ads (nothing was changed)", op, campaign.PlatformCampaignID)
	}
	status := make(map[string]string, len(ads.Ads))
	for _, a := range ads.Ads {
		status[model.GoogleAdKey(a.AdGroupID, a.AdID)] = a.Status
	}
	for k := range held {
		st, listed := status[k]
		switch {
		case !listed, st == googleads.StatusPaused, st == googleads.StatusRemoved:
		case st == googleads.StatusEnabled:
			return nil, fmt.Errorf("%s: held ad %s is ENABLED on Google Ads: %w", op, k, domain.ErrGoogleHeldAdActive)
		default:
			return nil, fmt.Errorf("%s: held ad %s reports a status this service does not recognise (nothing was changed)", op, k)
		}
	}
	heldPaused := map[string]bool{}
	if len(heldGroups) > 0 {
		groups, gerr := client.ListCampaignAdGroups(ctx, campaign.PlatformCampaignID)
		if gerr != nil {
			return nil, fmt.Errorf("%s: read the deliberately paused ad groups: %v (nothing was changed)", op, gerr)
		}
		groupStatus := make(map[string]string, len(groups))
		for _, g := range groups {
			groupStatus[g.ID] = g.Status
		}
		for id := range heldGroups {
			st, listed := groupStatus[id]
			switch {
			case st == googleads.StatusPaused && listed:
				heldPaused[id] = true
			case !listed, st == googleads.StatusRemoved:
			case st == googleads.StatusEnabled:
				return nil, fmt.Errorf("%s: held ad group %s is ENABLED on Google Ads: %w", op, id, domain.ErrGoogleHeldAdGroupActive)
			default:
				return nil, fmt.Errorf("%s: held ad group %s reports a status this service does not recognise (nothing was changed)", op, id)
			}
		}
	}
	out := make([]googleads.AdGroupStatusTarget, 0, len(targets))
	remaining, groupsLeft := 0, 0
	for _, t := range targets {
		if heldGroups[t.AdGroupID] {
			kept := make([]string, 0, len(t.AdIDs))
			for _, id := range t.AdIDs {
				if !held[model.GoogleAdKey(t.AdGroupID, id)] {
					kept = append(kept, id)
				}
			}
			if heldPaused[t.AdGroupID] && len(kept) > 0 {
				out = append(out, googleads.AdGroupStatusTarget{AdGroupID: t.AdGroupID, AdIDs: kept, AdsOnly: true})
			}
			continue
		}
		groupsLeft++
		kept := make([]string, 0, len(t.AdIDs))
		for _, id := range t.AdIDs {
			if !held[model.GoogleAdKey(t.AdGroupID, id)] {
				kept = append(kept, id)
			}
		}
		remaining += len(kept)
		out = append(out, googleads.AdGroupStatusTarget{AdGroupID: t.AdGroupID, AdIDs: kept, NoAds: len(kept) == 0})
	}
	if groupsLeft == 0 {
		return nil, fmt.Errorf("%s: every recorded ad group of campaign %s is held: %w", op, campaign.PlatformCampaignID, domain.ErrGoogleAllAdGroupsHeld)
	}
	if remaining == 0 {
		return nil, fmt.Errorf("%s: every recorded ad of campaign %s is held: %w", op, campaign.PlatformCampaignID, domain.ErrGoogleAllAdsHeld)
	}
	return out, nil
}

// googleAdsServableTargets is targets without the ad groups left with no ad to enable (NoAds):
// the groups whose keywords decide whether a resumed Search campaign can serve.
func googleAdsServableTargets(targets []googleads.AdGroupStatusTarget) []googleads.AdGroupStatusTarget {
	out := make([]googleads.AdGroupStatusTarget, 0, len(targets))
	for _, t := range targets {
		if !t.NoAds && !t.AdsOnly && len(t.AdIDs) > 0 {
			out = append(out, t)
		}
	}
	return out
}

// googleAdsServableGroupRecordsKeywords reports whether one of the ad groups left with an ad to
// enable records a keyword criterion on the row. A row written before per-group records holds a
// single group, whose campaign-level keywords count once that group still has an ad.
func googleAdsServableGroupRecordsKeywords(campaign *model.Campaign, targets []googleads.AdGroupStatusTarget) bool {
	servable := googleAdsServableTargets(targets)
	if len(servable) == 0 {
		return false
	}
	var result googleads.CampaignResult
	if err := json.Unmarshal(campaign.Result, &result); err != nil {
		return false
	}
	if len(result.AdGroups) == 0 {
		return len(result.KeywordCriteriaIDs) > 0
	}
	withKeywords := make(map[string]bool, len(result.AdGroups))
	for _, g := range result.AdGroups {
		if len(g.KeywordCriteriaIDs) > 0 {
			withKeywords[strings.TrimSpace(g.ID)] = true
		}
	}
	for _, t := range servable {
		if withKeywords[t.AdGroupID] {
			return true
		}
	}
	return false
}

// googleAdsHeldKeywordsFallback decides a Search resume whose groups with recorded keywords have
// every ad held. With GOOGLE_ADS_KEYWORD_ADD_ENABLED on, a keyword added after create
// (add-keyword-targeting, which records no criterion id) may sit in a group left with an ad, so
// those groups' live keywords are read (googleAdsLiveKeywordsGate): one ENABLED is nil. Otherwise,
// or when the read finds none, it is ErrGoogleHeldAdsLeaveNoKeywords. A failed read stays the
// gate's ordinary error (503, nothing changed).
func googleAdsHeldKeywordsFallback(ctx context.Context, client *googleads.Client, campaign *model.Campaign, targets []googleads.AdGroupStatusTarget) error {
	refused := fmt.Errorf("toggle google ads campaign status: campaign %s: %w", campaign.PlatformCampaignID, domain.ErrGoogleHeldAdsLeaveNoKeywords)
	servable := googleAdsServableTargets(targets)
	if !googleAdsKeywordAddEnabled() || len(servable) == 0 {
		return refused
	}
	err := googleAdsLiveKeywordsGate(ctx, client, campaign, servable)
	if errors.Is(err, domain.ErrCampaignNotProvisioned) {
		return refused
	}
	return err
}
