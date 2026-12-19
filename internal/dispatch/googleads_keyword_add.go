// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// googleAdsSearchChannel is Google's AdvertisingChannelType for a Search campaign.
const googleAdsSearchChannel = "SEARCH"

// googleAdsKeywordAddEnabled reports whether this deployment opted in to the positive keyword add
// (G28). Read per call, so it flips without a rebuild.
func googleAdsKeywordAddEnabled() bool {
	return os.Getenv(constants.EnvGoogleAdsKeywordAddEnabled) == "true"
}

// googleAdsKeywordAdditions maps the platform-neutral additions onto the client's keywords and
// applies the add's rules (googleads.ValidateKeywordAdditions), the ones the service applied
// before calling, so both size the answer from the same list. The match type must be the
// platform-neutral Exact, Phrase or Broad. Errors wrap domain.ErrKeywordTargetingInvalid.
func googleAdsKeywordAdditions(in []model.KeywordAddition) ([]googleads.Keyword, error) {
	kws := make([]googleads.Keyword, len(in))
	for i, k := range in {
		gmt, ok := googleAdsNegativeMatchType(k.MatchType)
		if !ok {
			return nil, fmt.Errorf("%w: google: keyword %d has match type %q (want Exact, Phrase or Broad)", domain.ErrKeywordTargetingInvalid, i, k.MatchType)
		}
		kws[i] = googleads.Keyword{Text: k.Text, MatchType: gmt, CPCBid: k.CPCBid}
	}
	out, err := googleads.ValidateKeywordAdditions(kws)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", domain.ErrKeywordTargetingInvalid, err)
	}
	return out, nil
}

// googleAdsMatchTypeLabel is the platform-neutral spelling of a Google match type, as the request
// and the result carry it.
func googleAdsMatchTypeLabel(gmt string) string {
	switch gmt {
	case googleads.MatchTypeExact:
		return negativeMatchExact
	case googleads.MatchTypePhrase:
		return negativeMatchPhrase
	}
	return negativeMatchBroad
}

// AddGoogleKeywords implements service.GoogleKeywordAdder (G28, #926): it adds POSITIVE keyword
// criteria to one ad group of a live Search campaign this service created.
//
// Guard order — every refusal before the first mutate changes nothing:
//
//  0. GOOGLE_ADS_KEYWORD_ADD_ENABLED must be exactly "true" (ErrKeywordTargetingUnsupported, 400).
//  1. The batch (googleAdsKeywordAdditions: the create path's text, match type, bid and duplicate
//     rules, the character rule of the negative add, 1..20 distinct keywords).
//  2. Provisioning; the ad group: adGroupID must be one the campaign row records creating
//     (ErrKeywordAddAdGroupNotOwned, 400). Omitted, the campaign's one recorded ad group is used;
//     several make it ambiguous (ErrCampaignSeveralAdGroups, 409).
//  3. PROVENANCE FAILS CLOSED; then the account must match the connection.
//  4. The campaign is read: it must exist (ErrPlatformCampaignAbsent), be a SEARCH campaign
//     (ErrKeywordAddNotSearch) and, when any keyword carries a bid, bid Manual CPC
//     (ErrKeywordAddBidNotManualCPC) — under any other strategy Google stores the bid unused.
//  5. The ad group's live positive keywords are read. A keyword already there with the same
//     match type (text compared ignoring case and repeated whitespace, googleAdsNegativeKey) is
//     ALREADY_PRESENT with that criterion's id and is not sent: Google refuses a duplicate. A
//     cpc_bid sent with it is not applied. One there but not ENABLED is FAILED PAUSED: not sent,
//     and not serving, so it must not count as targeted.
//
// It returns the ad group written to with the outcomes.
//
// Then ONE mutate per remaining keyword, in request order, each sent once: APPLIED with the new
// criterion id; FAILED NOT_SENT when it never left this process; FAILED REJECTED when Google
// refused it (the next keyword is still sent — a refusal is about that keyword); UNCONFIRMED when
// the outcome is unknown, after which nothing more is sent (the rest are FAILED NOT_SENT): an
// ambiguous answer is usually a timeout or throttle, and pressing on would only widen what has to
// be checked. The call errors only when no keyword got a definite outcome.
//
// No lock: two concurrent adds of one keyword end with one APPLIED and the other REJECTED by
// Google's duplicate rule, and nothing else is shared between keywords.
func (d *GoogleAdsDispatcher) AddGoogleKeywords(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, adGroupID string, keywords []model.KeywordAddition) (string, []model.KeywordTargetingOutcome, error) {
	const op = "add google ads keywords"
	if !googleAdsKeywordAddEnabled() {
		return "", nil, fmt.Errorf("%w: %s: %s must be \"true\"", domain.ErrKeywordTargetingUnsupported, op, constants.EnvGoogleAdsKeywordAddEnabled)
	}
	kws, err := googleAdsKeywordAdditions(keywords)
	if err != nil {
		return "", nil, err
	}
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return "", nil, fmt.Errorf("%w: google ads campaign has no platform campaign id, so there is no ad group to add keywords to", domain.ErrCampaignNotProvisioned)
	}
	campaignID := strings.TrimSpace(campaign.PlatformCampaignID)
	if err := googleads.ValidateCampaignID(campaignID); err != nil {
		return "", nil, fmt.Errorf("%w: the recorded platform campaign id %q is not a Google Ads campaign id", domain.ErrCampaignNotProvisioned, campaign.PlatformCampaignID)
	}
	adGroupID, err = googleAdsKeywordAddAdGroup(op, campaign, campaignID, adGroupID)
	if err != nil {
		return "", nil, err
	}

	created := googleAdsCreationCustomerID(campaign)
	if created == "" {
		return "", nil, fmt.Errorf("%s: campaign %s does not record which ad account it was created under, so it cannot be resolved against any account: %w",
			op, campaignID, errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch))
	}
	res, err := d.creds.resolveExisting(ctx, projectID, platform, created)
	if err != nil {
		return "", nil, err
	}
	client, err := d.cachedGoogleAdsClient(projectID, platform, res)
	if err != nil {
		return "", nil, err
	}
	// A stored id that is not digits only is a connection defect, not an account mismatch, scoped
	// to the LF system row when the project fell back to it (as UpstreamGone classifies it).
	if verr := googleads.ValidateCustomerID(client.CustomerID()); verr != nil {
		return "", nil, res.systemScoped(fmt.Errorf("%w: %w: stored google ads account id: %w",
			domain.ErrConnectionNotUsable, domain.ErrProviderConfigInvalid, verr))
	}
	if created != client.CustomerID() {
		return "", nil, fmt.Errorf("%s: campaign %s was created under customer %s but the project's current connection resolves to customer %s: %w",
			op, campaignID, created, client.CustomerID(), domain.ErrCampaignAccountMismatch)
	}

	settings, err := client.GetCampaignSettings(ctx, campaignID)
	if err != nil {
		return "", nil, fmt.Errorf("%s: read campaign settings: %w", op, err)
	}
	// GetCampaignSettings reports a REMOVED campaign rather than hiding it; to this add it is gone.
	if settings == nil || (settings.Status != nil && *settings.Status == googleads.StatusRemoved) {
		return "", nil, fmt.Errorf("%w: google-ads campaign %s", domain.ErrPlatformCampaignAbsent, campaignID)
	}
	if settings.AdvertisingChannelType == nil || *settings.AdvertisingChannelType != googleAdsSearchChannel {
		return "", nil, fmt.Errorf("%s: campaign %s is not a Search campaign: %w", op, campaignID, domain.ErrKeywordAddNotSearch)
	}
	for _, k := range kws {
		if k.CPCBid == 0 {
			continue
		}
		if settings.BiddingStrategyType == nil || *settings.BiddingStrategyType != googleAdsManualCPC {
			return "", nil, fmt.Errorf("%s: campaign %s does not bid Manual CPC, so a keyword bid would be stored and never used: %w", op, campaignID, domain.ErrKeywordAddBidNotManualCPC)
		}
		break
	}

	existing, err := client.ListAdGroupKeywords(ctx, campaignID, adGroupID)
	if err != nil {
		// A pure read: definite, and fatal — without it a duplicate would be sent and refused.
		return "", nil, fmt.Errorf("%s: read the ad group's keywords: %w", op, err)
	}
	present := make(map[string]string, len(existing))
	paused := make(map[string]bool, len(existing))
	for _, e := range existing {
		key := googleAdsNegativeKey(e.MatchType, e.Text)
		present[key] = e.CriterionID
		// Only an ENABLED criterion is a keyword the ad group targets. A PAUSED one cannot be sent
		// again (Google refuses the duplicate) and does not serve, so it is reported as such rather
		// than as ALREADY_PRESENT, which applied_count would count as targeted.
		paused[key] = e.Status != googleads.StatusEnabled
	}

	out := make([]model.KeywordTargetingOutcome, len(kws))
	definite := false
	stopped := false
	for i, k := range kws {
		out[i] = model.KeywordTargetingOutcome{Keyword: k.Text, MatchType: googleAdsMatchTypeLabel(k.MatchType)}
		if id, ok := present[googleAdsNegativeKey(k.MatchType, k.Text)]; ok {
			if paused[googleAdsNegativeKey(k.MatchType, k.Text)] {
				out[i].Outcome, out[i].ErrorCode = model.KeywordOutcomeFailed, model.KeywordTargetingErrPaused
				definite = true
				continue
			}
			out[i].Outcome, out[i].CriterionID = model.KeywordOutcomeAlreadyPresent, id
			definite = true
			continue
		}
		if stopped {
			out[i].Outcome, out[i].ErrorCode = model.KeywordOutcomeFailed, model.KeywordTargetingErrNotSent
			definite = true
			continue
		}
		id, aerr := client.AddAdGroupKeyword(ctx, adGroupID, k)
		var na interface{ NotAttempted() bool }
		switch {
		case aerr == nil:
			out[i].Outcome, out[i].CriterionID = model.KeywordOutcomeApplied, id
			// A keyword sent twice in one request is impossible (the batch is deduplicated), but
			// recording it keeps a later spelling of the same key from being sent.
			present[googleAdsNegativeKey(k.MatchType, k.Text)] = id
			definite = true
		case errors.As(aerr, &na) && na.NotAttempted():
			out[i].Outcome, out[i].ErrorCode = model.KeywordOutcomeFailed, model.KeywordTargetingErrNotSent
			definite = true
		case googleads.IsOutcomeUnconfirmed(aerr):
			out[i].Outcome = model.KeywordOutcomeUnconfirmed
			stopped = true
			slog.WarnContext(ctx, "google ads keyword add is UNCONFIRMED; the keywords after it are not sent",
				"project_id", projectID, "campaign_id", campaign.ID, "ad_group_id", adGroupID, "index", i)
		default:
			out[i].Outcome, out[i].ErrorCode = model.KeywordOutcomeFailed, model.KeywordTargetingErrRejected
			definite = true
			slog.WarnContext(ctx, "google ads refused a keyword add",
				"project_id", projectID, "campaign_id", campaign.ID, "ad_group_id", adGroupID, "index", i)
		}
	}
	if !definite {
		return "", nil, &unconfirmedKeywordLeverError{err: fmt.Errorf("%s for ad group %s: no keyword got a definite outcome", op, adGroupID)}
	}
	return adGroupID, out, nil
}

// googleAdsKeywordAddAdGroup resolves the ad group a keyword add writes to. A named one must be
// recorded on the campaign row (the trust bound, as for apply-keyword-actions); an omitted one is
// the campaign's only recorded ad group.
func googleAdsKeywordAddAdGroup(op string, campaign *model.Campaign, campaignID, adGroupID string) (string, error) {
	owned := googleAdsCampaignAdGroupIDs(campaign)
	if adGroupID != "" {
		if !owned[adGroupID] {
			return "", fmt.Errorf("%s: ad group %s is not one campaign %s records: %w", op, adGroupID, campaignID, domain.ErrKeywordAddAdGroupNotOwned)
		}
		return adGroupID, nil
	}
	ids := sortedKeys(owned)
	switch len(ids) {
	case 0:
		return "", fmt.Errorf("%s: campaign %s records no ad group created by this service: %w", op, campaignID, domain.ErrKeywordTargetingUnaddressable)
	case 1:
		if googleads.ValidateCampaignID(ids[0]) != nil {
			return "", fmt.Errorf("%s: campaign %s records an ad group id that is not a Google Ads id: %w", op, campaignID, domain.ErrKeywordTargetingUnaddressable)
		}
		return ids[0], nil
	}
	return "", fmt.Errorf("%s: campaign %s records %d ad groups; name one: %w: %w", op, campaignID, len(ids), domain.ErrCampaignSeveralAdGroups, domain.ErrKeywordTargetingUnaddressable)
}
