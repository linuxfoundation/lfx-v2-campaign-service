// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/textfold"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

var _ service.GoogleAdGroupAdder = (*GoogleAdsDispatcher)(nil)

// googleAdsMaxAdGroupsAfterAdd is the service's cap on a campaign's ad groups that are not
// REMOVED, the create's (20) applied to the add: past it the add is refused.
const googleAdsMaxAdGroupsAfterAdd = 20

// googleAdsAdGroupAddEnabled reports whether this deployment opted in to adding an ad group to a
// live Search campaign (C17 step 3, #1116). Read per call so it flips without a rebuild. Off by
// default: no ad group has been added to a live Google Ads campaign from this lever.
func googleAdsAdGroupAddEnabled() bool {
	return os.Getenv(constants.EnvGoogleAdsAdGroupAddEnabled) == "true"
}

// adGroupAddRefusalError carries a client-safe, service-authored reason for a refusal.
type adGroupAddRefusalError struct {
	reason string
	err    error
}

func (e *adGroupAddRefusalError) Error() string { return e.err.Error() }
func (e *adGroupAddRefusalError) Unwrap() error { return e.err }

// AdGroupAddRefusalReason returns the client-safe explanation of the refusal.
func (e *adGroupAddRefusalError) AdGroupAddRefusalReason() string { return e.reason }

// googleAdsAdGroupAddRefused builds a refusal: sentinel is domain.ErrGoogleAdGroupAddRejected
// (400) or domain.ErrGoogleAdGroupAddUnwritable (409). Nothing was created.
func googleAdsAdGroupAddRefused(reason string, cause, sentinel error) error {
	return &adGroupAddRefusalError{reason: reason, err: fmt.Errorf("google ads ad group add: %w: %w", cause, sentinel)}
}

// unconfirmedAdGroupAddError marks an add whose outcome is not definite: the ad group may exist,
// or it exists without every ad or keyword confirmed. The result the dispatcher returns beside it
// carries what was confirmed.
type unconfirmedAdGroupAddError struct{ err error }

func (e *unconfirmedAdGroupAddError) Error() string {
	return "ad group add outcome is incomplete or unconfirmed: " + e.err.Error()
}
func (e *unconfirmedAdGroupAddError) Unwrap() error     { return e.err }
func (e *unconfirmedAdGroupAddError) Unconfirmed() bool { return true }

// googleAdsAdGroupAddPlan maps the request onto the client's addition and validates it by the
// Search create's rules (googleads.PlanSearchAdGroupAddition).
func googleAdsAdGroupAddPlan(add model.GoogleSearchAdGroupAdd) (googleads.SearchAdGroupPlan, error) {
	kws := make([]googleads.Keyword, len(add.Keywords))
	for i, k := range add.Keywords {
		// The negative lever's mapping is the platform-neutral Exact/Phrase/Broad one every
		// keyword lever shares, positive ones included (googleAdsKeywordAdditions uses it too).
		gmt, ok := googleAdsNegativeMatchType(k.MatchType)
		if !ok {
			return googleads.SearchAdGroupPlan{}, googleAdsAdGroupAddRefused(fmt.Sprintf("keyword %d has match type %q; it must be Exact, Phrase or Broad", i+1, k.MatchType),
				errors.New("bad match type"), domain.ErrGoogleAdGroupAddRejected)
		}
		kws[i] = googleads.Keyword{Text: k.Text, MatchType: gmt, CPCBid: k.CPCBid}
	}
	ads := make([]googleads.AdSpec, len(add.Ads))
	for i, a := range add.Ads {
		ads[i] = googleads.AdSpec{Headlines: a.Headlines, Descriptions: a.Descriptions, Path1: a.Path1, Path2: a.Path2}
	}
	plan, err := googleads.PlanSearchAdGroupAddition(googleads.SearchAdGroupAddition{
		Name: add.Name, CPCBid: add.CPCBid, Keywords: kws, Ads: ads,
	})
	if err != nil {
		// The planner's text is service-authored: it names the field or the rule.
		return googleads.SearchAdGroupPlan{}, googleAdsAdGroupAddRefused(err.Error(), err, domain.ErrGoogleAdGroupAddRejected)
	}
	return plan, nil
}

// googleAdsResultHasAdGroupList reports whether the row's Result records an adGroups list. A row
// written before that list existed carries its one group only in the scalar fields, which every
// reader falls back to only while the list is absent: appending to it would hide that group.
func googleAdsResultHasAdGroupList(campaign *model.Campaign) bool {
	var result googleads.CampaignResult
	return len(campaign.Result) > 0 && json.Unmarshal(campaign.Result, &result) == nil && len(result.AdGroups) > 0
}

// googleAdsRecordedGroupsCarryDemographics reports whether any ad group the row records carries
// demographic criteria: the create copies income and parental exclusions, observed demographics
// and demographic targeting onto EVERY group, so a group added without them would reach what its
// siblings exclude.
func googleAdsRecordedGroupsCarryDemographics(campaign *model.Campaign) bool {
	var result googleads.CampaignResult
	if len(campaign.Result) == 0 || json.Unmarshal(campaign.Result, &result) != nil {
		return false
	}
	for _, g := range result.AdGroups {
		if len(g.DemographicCriteriaIDs) > 0 || len(g.ObservedDemographicCriteriaIDs) > 0 || len(g.DemographicTargetingCriteriaIDs) > 0 {
			return true
		}
	}
	return false
}

// AddGoogleSearchAdGroup implements service.GoogleAdGroupAdder (C17 step 3, #1116): it adds ONE
// ad group to a live Search campaign this service created — PAUSED, with its keywords and 1-3
// responsive search ads ENABLED inside it — through the create's own cascade. The group goes live
// through its own resume (toggle-google-ad-group-status, #1111), whose activation gates apply.
//
// GUARDS, all before any write: the gate (400); the create's rules for the name, bid, keywords and
// ads (400); provenance, an addressable id and the creating customer (409); creation evidence and
// a row that records its ad groups as a list and whose groups carry no demographic criteria the new
// group would not inherit (409); the reads — the campaign present and not
// REMOVED (404), a SEARCH campaign, and bidding Manual CPC when a cpc_bid is sent (409); no ad group of that name (case folded) that is not REMOVED, and
// fewer than googleAdsMaxAdGroupsAfterAdd; exactly one final URL across the campaign's responsive
// search ads, which the new ads copy so their attribution matches (409).
//
// The create is sent once. A definite refusal of the ad group itself created nothing (400), nor did
// a group mutate that was never sent (a plain error, no cooldown). Any other failure returns the confirmed part (AdGroupID empty when the group itself is unconfirmed)
// beside an error implementing Unconfirmed(); the caller records what it can.
func (d *GoogleAdsDispatcher) AddGoogleSearchAdGroup(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, add model.GoogleSearchAdGroupAdd) (*model.GoogleAdGroupAddResult, error) {
	if !googleAdsAdGroupAddEnabled() {
		return nil, googleAdsAdGroupAddRefused(fmt.Sprintf("adding ad groups to Google Ads campaigns is disabled on this deployment (%s is not \"true\"); ask an operator to enable it",
			constants.EnvGoogleAdsAdGroupAddEnabled), errors.New("deployment gate off"), domain.ErrGoogleAdGroupAddRejected)
	}
	plan, err := googleAdsAdGroupAddPlan(add)
	if err != nil {
		return nil, err
	}
	created := googleAdsCreationCustomerID(campaign)
	if created == "" {
		return nil, fmt.Errorf("google ads ad group add: campaign %s does not record which customer it was created under: %w",
			campaign.PlatformCampaignID, errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch))
	}
	campaignID := strings.TrimSpace(campaign.PlatformCampaignID)
	if err := googleads.ValidateCampaignID(campaignID); err != nil {
		return nil, googleAdsAdGroupAddRefused("the campaign's recorded Google Ads id cannot address a request",
			err, domain.ErrGoogleAdGroupAddUnwritable)
	}
	if !googleAdsCampaignCreatedHere(campaign) {
		return nil, googleAdsAdGroupAddRefused("this campaign was not created by this service (it was adopted, or its record shows no budget this service made), so ad groups are added to it in Google Ads",
			errors.New("no creation evidence"), domain.ErrGoogleAdGroupAddUnwritable)
	}
	if googleAdsRecordedGroupsCarryDemographics(campaign) {
		return nil, googleAdsAdGroupAddRefused("this campaign's ad groups carry demographic exclusions or targeting (such as excluded income ranges), which live on each ad group and which an added group would not inherit; add the ad group in Google Ads",
			errors.New("recorded groups carry demographic criteria"), domain.ErrGoogleAdGroupAddUnwritable)
	}
	if !googleAdsResultHasAdGroupList(campaign) {
		return nil, googleAdsAdGroupAddRefused("this campaign's record predates per-ad-group records, so a second ad group would hide its first from the campaign's pause and resume; add the ad group in Google Ads",
			errors.New("no adGroups list on the row"), domain.ErrGoogleAdGroupAddUnwritable)
	}
	client, err := d.resolveGoogleAdsClient(ctx, projectID, platform, campaign)
	if err != nil {
		return nil, err
	}
	if created != client.CustomerID() {
		return nil, fmt.Errorf("google ads ad group add: campaign %s was created under customer %s but the project's current connection resolves to customer %s: %w",
			campaignID, created, client.CustomerID(), domain.ErrCampaignAccountMismatch)
	}

	settings, err := client.GetCampaignSettings(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("google ads ad group add: read campaign settings: %w", err)
	}
	if settings == nil || (settings.Status != nil && *settings.Status == googleads.StatusRemoved) {
		return nil, fmt.Errorf("%w: google-ads campaign %s", domain.ErrPlatformCampaignAbsent, campaignID)
	}
	if settings.AdvertisingChannelType == nil || *settings.AdvertisingChannelType != googleAdsSearchChannel {
		return nil, googleAdsAdGroupAddRefused("ad groups are added here to Search campaigns only; Display and Demand Gen ad groups carry creatives and audiences this does not build yet",
			fmt.Errorf("campaign %s is not SEARCH", campaignID), domain.ErrGoogleAdGroupAddUnwritable)
	}
	// A group bid is stored and never used under any strategy but Manual CPC, as the create and
	// the keyword add refuse it.
	if plan.HasCPCBid() && (settings.BiddingStrategyType == nil || *settings.BiddingStrategyType != googleAdsManualCPC) {
		return nil, googleAdsAdGroupAddRefused("the campaign does not bid Manual CPC, so a cpc_bid would be stored and never used; send none",
			fmt.Errorf("campaign %s is not MANUAL_CPC", campaignID), domain.ErrGoogleAdGroupAddUnwritable)
	}
	groups, err := client.ListCampaignAdGroups(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("google ads ad group add: read the campaign's ad groups: %w", err)
	}
	live, key := 0, textfold.Key(plan.Name())
	for _, g := range groups {
		if g.Status == googleads.StatusRemoved {
			continue
		}
		live++
		if textfold.Key(g.Name) == key {
			return nil, googleAdsAdGroupAddRefused(fmt.Sprintf("the campaign already has an ad group named %q; Google refuses a duplicate ad group name", g.Name),
				fmt.Errorf("ad group %s has the name", g.ID), domain.ErrGoogleAdGroupAddUnwritable)
		}
	}
	if live >= googleAdsMaxAdGroupsAfterAdd {
		return nil, googleAdsAdGroupAddRefused(fmt.Sprintf("the campaign already has %d ad groups, this service's limit", live),
			errors.New("ad group cap"), domain.ErrGoogleAdGroupAddUnwritable)
	}
	urls, err := client.ListCampaignSearchAdFinalURLs(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("google ads ad group add: read the campaign's ad final URLs: %w", err)
	}
	if len(urls) != 1 {
		return nil, googleAdsAdGroupAddRefused(fmt.Sprintf("the new ads copy the final URL of the campaign's responsive search ads, and those carry %d distinct final URLs, not one", len(urls)),
			errors.New("no single final URL"), domain.ErrGoogleAdGroupAddUnwritable)
	}

	group, steps, aerr := client.AddSearchAdGroup(ctx, campaignID, urls[0], plan)
	switch {
	case aerr == nil:
	case errors.Is(aerr, googleads.ErrAdGroupAddRefused):
		return nil, googleAdsAdGroupAddRefused("Google Ads refused the ad group; nothing was created",
			aerr, domain.ErrGoogleAdGroupAddRejected)
	case errors.Is(aerr, googleads.ErrAdGroupAddNotSent):
		// Definite: nothing was sent, so nothing to record and no cooldown.
		return nil, fmt.Errorf("google ads ad group add for campaign %s: %w", campaignID, aerr)
	}
	out := &model.GoogleAdGroupAddResult{
		AdGroupID: group.ID, Name: plan.Name(), AdIDs: group.AdIDs, KeywordCriteriaIDs: group.KeywordCriteriaIDs,
		FinalURL: urls[0], Steps: steps,
	}
	if group.ID != "" {
		raw, merr := json.Marshal(group)
		if merr != nil {
			// The group exists: its ids go back for the 503, without a record to write.
			return out, &unconfirmedAdGroupAddError{err: fmt.Errorf("ad group %s: encode its record: %w", group.ID, merr)}
		}
		out.Group = raw
	}
	if aerr != nil {
		return out, &unconfirmedAdGroupAddError{err: fmt.Errorf("campaign %s: %w", campaignID, aerr)}
	}
	return out, nil
}
