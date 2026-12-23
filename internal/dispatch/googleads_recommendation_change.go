// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

var _ service.GoogleRecommendationWriter = (*GoogleAdsDispatcher)(nil)

// googleAdsRecommendationsApplyEnabled reports whether this deployment opted in to applying or
// dismissing Google recommendations (C30 part 2, #1098). Read per call so it flips without a
// rebuild. Off by default: no RecommendationService call has been sent to a live account.
func googleAdsRecommendationsApplyEnabled() bool {
	return os.Getenv(constants.EnvGoogleAdsRecommendationsApplyEnabled) == "true"
}

// googleAdsApplicableRecommendationTypes is the apply allowlist: the RecommendationTypes this
// service applies, each one a change it already makes safely through its own lever. Only
// KEYWORD: adding a keyword to an ad group this service created is the keyword add (G28), and it
// is sent with no bid, so the ad group's bidding applies. Everything else is refused, notably the
// budget types (CAMPAIGN_BUDGET, FORECASTING_CAMPAIGN_BUDGET, MARGINAL_ROI_CAMPAIGN_BUDGET,
// MOVE_UNUSED_BUDGET), the bidding types (TARGET_CPA_OPT_IN, MAXIMIZE_CONVERSIONS_OPT_IN,
// MAXIMIZE_CLICKS_OPT_IN, TARGET_ROAS_OPT_IN, RAISE_TARGET_CPA_BID_TOO_LOW, SET_TARGET_CPA,
// SET_TARGET_ROAS, ...), and the ones that write copy or settings this service checks itself
// (RESPONSIVE_SEARCH_AD, the asset types, SEARCH_PARTNERS_OPT_IN, DISPLAY_EXPANSION_OPT_IN,
// USE_BROAD_MATCH_KEYWORD, KEYWORD_MATCH_TYPE). Dismissing is allowed for any type: it changes
// nothing that serves.
var googleAdsApplicableRecommendationTypes = map[string]bool{googleads.RecommendationTypeKeyword: true}

// recommendationRefusalError carries a client-safe, service-authored reason for a refusal.
type recommendationRefusalError struct {
	reason string
	err    error
}

func (e *recommendationRefusalError) Error() string { return e.err.Error() }
func (e *recommendationRefusalError) Unwrap() error { return e.err }

// RecommendationRefusalReason returns the client-safe explanation of the refusal.
func (e *recommendationRefusalError) RecommendationRefusalReason() string { return e.reason }

// googleAdsRecommendationRefused builds a refusal: sentinel is
// domain.ErrGoogleRecommendationRejected (400) or domain.ErrGoogleRecommendationUnwritable (409).
func googleAdsRecommendationRefused(reason string, cause, sentinel error) error {
	return &recommendationRefusalError{reason: reason, err: fmt.Errorf("google ads recommendation change: %w: %w", cause, sentinel)}
}

// unconfirmedRecommendationChangeError marks a change that may have been applied.
type unconfirmedRecommendationChangeError struct{ err error }

func (e *unconfirmedRecommendationChangeError) Error() string {
	return "recommendation change outcome is unconfirmed (it may have been applied): " + e.err.Error()
}
func (e *unconfirmedRecommendationChangeError) Unwrap() error     { return e.err }
func (e *unconfirmedRecommendationChangeError) Unconfirmed() bool { return true }

// WriteGoogleRecommendation implements service.GoogleRecommendationWriter (C30 part 2, #1098): it
// applies or dismisses ONE recommendation of a live campaign this service created, sends one
// RecommendationService call, and reads the result back.
//
// GUARDS, all before any write, in the ad schedule change's order: the gate (400); the action
// (400); provenance, an addressable id and the creating customer (409); no creation evidence
// (409); the campaign read: present (404), status reported and not REMOVED (409); the
// recommendation read by its resource name: present and this campaign's (404 otherwise:
// another campaign's recommendation is a wrong resource name, not a fault to retry). A dismiss of a recommendation already dismissed is answered without a call.
//
// APPLY, additionally: not dismissed (409); a type on the allowlist (400); the keyword add's gate
// (400); a Search campaign (409); an ad group the campaign row records creating (409); the
// keyword under the keyword add's rules (400); the keyword not already in the ad group (409).
// It is then sent with the ad group and match type and no bid.
//
// After the call the result is re-read: the keyword in the ad group, or the recommendation gone
// or dismissed. A re-read that fails or disagrees is UNCONFIRMED (503). Nothing is persisted.
func (d *GoogleAdsDispatcher) WriteGoogleRecommendation(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, change model.GoogleRecommendationChange) (*model.GoogleRecommendationChangeResult, error) {
	if !googleAdsRecommendationsApplyEnabled() {
		return nil, googleAdsRecommendationRefused(fmt.Sprintf("Google Ads recommendation changes are disabled on this deployment (%s is not \"true\"); ask an operator to set it",
			constants.EnvGoogleAdsRecommendationsApplyEnabled), errors.New("deployment gate off"), domain.ErrGoogleRecommendationRejected)
	}
	if change.Action != model.RecommendationActionApply && change.Action != model.RecommendationActionDismiss {
		return nil, googleAdsRecommendationRefused(`action must be "apply" or "dismiss"`, fmt.Errorf("action %q", change.Action), domain.ErrGoogleRecommendationRejected)
	}
	client, campaignID, err := d.googleAdsRecommendationClient(ctx, projectID, platform, campaign)
	if err != nil {
		return nil, err
	}
	if err := client.ValidateRecommendationResourceName(change.ResourceName); err != nil {
		return nil, googleAdsRecommendationRefused("recommendation_resource_name must be customers/{the campaign's customer}/recommendations/{id}, as the recommendations read returns it",
			err, domain.ErrGoogleRecommendationRejected)
	}
	if !googleAdsCampaignCreatedHere(campaign) {
		return nil, googleAdsRecommendationRefused("this campaign was not created by this service (it was adopted, or its record shows no budget this service made), so its recommendations are handled in Google Ads",
			errors.New("no creation evidence"), domain.ErrGoogleRecommendationUnwritable)
	}
	camp, err := client.GetCampaignBidStrategy(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("change google ads recommendation: read campaign: %w", err)
	}
	if camp == nil {
		return nil, fmt.Errorf("%w: google-ads campaign %s", domain.ErrPlatformCampaignAbsent, campaignID)
	}
	switch {
	case camp.Status == "":
		return nil, googleAdsRecommendationRefused("Google Ads did not report the campaign's status, so its recommendations cannot be changed safely",
			fmt.Errorf("campaign %s reported no status", campaignID), domain.ErrGoogleRecommendationUnwritable)
	case strings.EqualFold(camp.Status, googleads.StatusRemoved):
		return nil, googleAdsRecommendationRefused("the campaign is removed in Google Ads, so its recommendations cannot be changed",
			fmt.Errorf("campaign %s is REMOVED", campaignID), domain.ErrGoogleRecommendationUnwritable)
	}
	rec, err := client.GetRecommendation(ctx, campaignID, change.ResourceName)
	if errors.Is(err, googleads.ErrRecommendationOutOfScope) {
		return nil, fmt.Errorf("%w: %s is not a recommendation of google-ads campaign %s: %w", domain.ErrGoogleRecommendationGone, change.ResourceName, campaignID, err)
	}
	if err != nil {
		return nil, fmt.Errorf("change google ads recommendation: read recommendation: %w", err)
	}
	if rec == nil {
		return nil, fmt.Errorf("%w: %s on google-ads campaign %s", domain.ErrGoogleRecommendationGone, change.ResourceName, campaignID)
	}
	out := &model.GoogleRecommendationChangeResult{ResourceName: rec.ResourceName, Type: rec.Type, Action: change.Action}
	if change.Action == model.RecommendationActionDismiss {
		return d.dismissGoogleRecommendation(ctx, client, campaignID, rec, out)
	}
	return d.applyGoogleRecommendation(ctx, client, campaign, campaignID, camp, rec, out)
}

// googleAdsRecommendationClient applies googleAdsAdSchedulesClient's guards with this lever's
// sentinels: provenance (fails closed before the connection is resolved), an addressable campaign
// id, then a connection that resolves to the creating customer.
func (d *GoogleAdsDispatcher) googleAdsRecommendationClient(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*googleads.Client, string, error) {
	created := googleAdsCreationCustomerID(campaign)
	if created == "" {
		return nil, "", fmt.Errorf("google ads recommendation change: campaign %s does not record which customer it was created under: %w",
			campaign.PlatformCampaignID, errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch))
	}
	campaignID := strings.TrimSpace(campaign.PlatformCampaignID)
	if err := googleads.ValidateCampaignID(campaignID); err != nil {
		return nil, "", googleAdsRecommendationRefused("the campaign's recorded Google Ads id cannot address a request",
			err, domain.ErrGoogleRecommendationUnwritable)
	}
	client, err := d.resolveGoogleAdsClient(ctx, projectID, platform, campaign)
	if err != nil {
		return nil, "", err
	}
	if created != client.CustomerID() {
		return nil, "", fmt.Errorf("google ads recommendation change: campaign %s was created under customer %s but the project's current connection resolves to customer %s: %w",
			campaignID, created, client.CustomerID(), domain.ErrCampaignAccountMismatch)
	}
	return client, campaignID, nil
}

// googleAdsRecommendationSendError classifies a failed RecommendationService call.
func googleAdsRecommendationSendError(what, campaignID string, err error) error {
	werr := fmt.Errorf("%s for campaign %s: %w", what, campaignID, err)
	switch {
	case googleads.IsOutcomeUnconfirmed(err):
		return &unconfirmedRecommendationChangeError{err: werr}
	case errors.Is(err, googleads.ErrRecommendationRefused):
		return googleAdsRecommendationRefused("Google Ads refused the change to this recommendation; nothing was changed", werr, domain.ErrGoogleRecommendationRejected)
	}
	return werr
}

func (d *GoogleAdsDispatcher) dismissGoogleRecommendation(ctx context.Context, client *googleads.Client, campaignID string, rec *googleads.RecommendationDetail, out *model.GoogleRecommendationChangeResult) (*model.GoogleRecommendationChangeResult, error) {
	if rec.Dismissed {
		out.Outcome = model.RecommendationOutcomeAlreadyDismissed
		return out, nil
	}
	if err := client.DismissRecommendation(ctx, campaignID, rec.ResourceName); err != nil {
		return nil, googleAdsRecommendationSendError("dismiss google ads recommendation", campaignID, err)
	}
	// Acknowledged: a re-read that fails or still shows it live leaves the outcome UNCONFIRMED.
	after, err := client.GetRecommendation(ctx, campaignID, rec.ResourceName)
	switch {
	case err != nil:
		return nil, &unconfirmedRecommendationChangeError{err: fmt.Errorf("campaign %s: the dismiss was acknowledged but the re-read failed: %w", campaignID, err)}
	case after != nil && !after.Dismissed:
		return nil, &unconfirmedRecommendationChangeError{err: fmt.Errorf("campaign %s: the dismiss was acknowledged but the recommendation reads back not dismissed", campaignID)}
	}
	out.Outcome = model.RecommendationOutcomeDismissed
	return out, nil
}

func (d *GoogleAdsDispatcher) applyGoogleRecommendation(ctx context.Context, client *googleads.Client, campaign *model.Campaign, campaignID string, camp *googleads.BidStrategyState, rec *googleads.RecommendationDetail, out *model.GoogleRecommendationChangeResult) (*model.GoogleRecommendationChangeResult, error) {
	if rec.Dismissed {
		return nil, googleAdsRecommendationRefused("the recommendation is dismissed, so it is not applied",
			fmt.Errorf("recommendation %s is dismissed", rec.ResourceName), domain.ErrGoogleRecommendationUnwritable)
	}
	if !googleAdsApplicableRecommendationTypes[rec.Type] {
		return nil, googleAdsRecommendationRefused(fmt.Sprintf("this service does not apply %s recommendations (only KEYWORD); dismiss it, or apply it in Google Ads", rec.Type),
			fmt.Errorf("recommendation type %s is not on the apply allowlist", rec.Type), domain.ErrGoogleRecommendationRejected)
	}
	if !googleAdsKeywordAddEnabled() {
		return nil, googleAdsRecommendationRefused(fmt.Sprintf("applying a KEYWORD recommendation adds a keyword, and keyword adds are disabled on this deployment (%s is not \"true\")",
			constants.EnvGoogleAdsKeywordAddEnabled), errors.New("keyword add gate off"), domain.ErrGoogleRecommendationRejected)
	}
	if camp.ChannelType != googleAdsSearchChannel {
		return nil, googleAdsRecommendationRefused("this service adds keywords to Search campaigns only",
			fmt.Errorf("campaign %s is %q", campaignID, camp.ChannelType), domain.ErrGoogleRecommendationUnwritable)
	}
	// The apply sends no cpcBidMicros, but Google may then give the keyword the recommendation's
	// bid rather than the ad group's (not probed). That bid is inert only under automated bidding,
	// so a manual-CPC campaign, or one bidding in a way this client does not know, is refused.
	if !googleads.KeywordBidIsInert(camp.GoogleType) {
		return nil, googleAdsRecommendationRefused("this service applies keyword recommendations only to campaigns that bid automatically, since the recommendation may carry its own keyword bid; add the keyword with the keyword add instead",
			fmt.Errorf("campaign %s bids %q", campaignID, camp.GoogleType), domain.ErrGoogleRecommendationUnwritable)
	}
	if rec.AdGroupID == "" || !googleAdsCampaignAdGroupIDs(campaign)[rec.AdGroupID] {
		return nil, googleAdsRecommendationRefused("the recommendation names an ad group this service did not create for the campaign, so it is not applied",
			fmt.Errorf("ad group %q is not one campaign %s records", rec.AdGroupID, campaignID), domain.ErrGoogleRecommendationUnwritable)
	}
	kws, err := googleads.ValidateKeywordAdditions([]googleads.Keyword{{Text: rec.KeywordText, MatchType: rec.KeywordMatchType}})
	if err != nil || (rec.KeywordMatchType != googleads.MatchTypeExact && rec.KeywordMatchType != googleads.MatchTypePhrase && rec.KeywordMatchType != googleads.MatchTypeBroad) {
		cause := err
		if cause == nil {
			cause = fmt.Errorf("match type %q", rec.KeywordMatchType)
		}
		return nil, googleAdsRecommendationRefused("the recommended keyword is not one this service's keyword add accepts (its text, or a match type other than Exact, Phrase or Broad)",
			cause, domain.ErrGoogleRecommendationRejected)
	}
	kw := kws[0]
	key := googleAdsNegativeKey(kw.MatchType, kw.Text)
	existing, err := client.ListAdGroupKeywords(ctx, campaignID, rec.AdGroupID)
	if err != nil {
		return nil, fmt.Errorf("apply google ads recommendation: read the ad group's keywords: %w", err)
	}
	for _, e := range existing {
		if googleAdsNegativeKey(e.MatchType, e.Text) == key {
			return nil, googleAdsRecommendationRefused("the recommended keyword is already in the ad group; dismiss the recommendation instead",
				fmt.Errorf("keyword criterion %s already present", e.CriterionID), domain.ErrGoogleRecommendationUnwritable)
		}
	}
	if err := client.ApplyKeywordRecommendation(ctx, campaignID, rec.ResourceName, rec.AdGroupID, kw.MatchType); err != nil {
		return nil, googleAdsRecommendationSendError("apply google ads recommendation", campaignID, err)
	}
	// Acknowledged: the keyword must read back ENABLED in the ad group, or the outcome is
	// UNCONFIRMED.
	after, err := client.ListAdGroupKeywords(ctx, campaignID, rec.AdGroupID)
	if err != nil {
		return nil, &unconfirmedRecommendationChangeError{err: fmt.Errorf("campaign %s: the apply was acknowledged but the re-read failed: %w", campaignID, err)}
	}
	for _, e := range after {
		if googleAdsNegativeKey(e.MatchType, e.Text) == key && e.Status == googleads.StatusEnabled {
			out.Outcome = model.RecommendationOutcomeApplied
			out.Keyword = &model.RecommendationKeyword{Text: e.Text, MatchType: googleAdsMatchTypeLabel(e.MatchType), AdGroupID: rec.AdGroupID, CriterionID: e.CriterionID}
			return out, nil
		}
	}
	return nil, &unconfirmedRecommendationChangeError{err: fmt.Errorf("campaign %s: the apply was acknowledged but the keyword does not read back enabled in ad group %s", campaignID, rec.AdGroupID)}
}
