// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"fmt"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
)

// ---------------------------------------------------------------------------
// Live keyword check on ACTIVATE (#930, the G28 follow-up).
//
// googleAdsActivationGate decides a Search campaign is keyword-provisioned from the keyword
// criterion ids its create RECORDED. The G28 add (AddGoogleKeywords) creates keyword criteria on a
// live ad group and records nothing on the row, by design: it takes no lock and persists nothing.
// So a Search campaign whose create recorded no keyword stayed refused here even after keywords
// were added to it. The reachable row is one created with no keywords (an empty list is valid at
// create) and so `created`. A create whose keyword step FAILED returns an error and is persisted
// `pending`, which the service refuses to toggle before any dispatcher runs; that case is not
// changed here.
//
// When, and only when, the row records no keyword criterion, the toggle reads the live positive
// keywords of the ad groups the row records and lets the activation through if one of them holds
// an ENABLED keyword. A pure read (GAQL), no write and no lock. A failed read refuses the
// activation. A row that records keywords takes exactly the old path, with no read.
//
// Any live ENABLED positive keyword in a recorded ad group counts, whether the G28 add or the
// Google Ads UI put it there: either one serves. The location gate reads the row, except for an
// untargeted Display row behind GOOGLE_ADS_LOCATION_UPDATE_ENABLED (#1075, googleAdsLiveGeoGate).
// Behind GOOGLE_ADS_KEYWORD_ADD_ENABLED, because the add behind that flag is what creates this case through the service; with the flag off the gate is
// the recorded-ids gate it always was, byte for byte.
// ---------------------------------------------------------------------------

// googleAdsActivationNeedsLiveKeywords reports whether an ACTIVATE should read the ad groups' live
// keywords rather than be refused for having none recorded. All of these must hold:
//
//   - the add flag is on;
//   - the campaign takes the Search arm of googleAdsActivationGate (every variant but Performance
//     Max, Demand Gen, Video and Display, matching that switch's default arm), since only Search
//     needs keywords;
//   - the row records at least one toggleable ad group, so an unprovisioned or adopted row keeps
//     the gate's own ad-group refusal;
//   - the row records no keyword criterion.
func googleAdsActivationNeedsLiveKeywords(campaign *model.Campaign, targets []googleads.AdGroupStatusTarget, keywordsProvisioned bool) bool {
	if keywordsProvisioned || len(targets) == 0 || campaign == nil || !googleAdsKeywordAddEnabled() {
		return false
	}
	return googleAdsSearchArm(campaign)
}

// googleAdsSearchArm reports whether the campaign takes the Search arm of googleAdsActivationGate
// (every variant but Performance Max, Demand Gen, Video and Display), the only one needing keywords.
func googleAdsSearchArm(campaign *model.Campaign) bool {
	if campaign == nil {
		return false
	}
	switch model.NormalizeVariant(campaign.Variant) {
	case googleAdsChannelPerformanceMax, googleAdsChannelDemandGen, googleAdsChannelVideo, googleAdsChannelDisplay:
		return false
	default:
		return true
	}
}

// googleAdsLiveKeywordsGate reads the live positive keywords of each ad group in targets (the
// groups this campaign's row records and the activation cascade enables) and returns nil once one
// holds an ENABLED keyword. ListAdGroupKeywords already re-checks each row's campaign, ad group,
// criterion type and negative flag, so a row from anywhere else refuses the read.
//
//   - An ENABLED keyword in one of those groups → nil.
//   - None (no keywords, or only PAUSED ones) → ErrCampaignNotProvisioned, the recorded-ids gate's
//     own 409, naming the live check.
//   - A read fails → an ordinary error (the toggle's 503, "the campaign was not modified"). The
//     cause is folded in with %v, not wrapped, as verifyMetaHeldAdSetPaused does: only reads ran,
//     so a transport error must not reach the caller as an unconfirmed status change.
func googleAdsLiveKeywordsGate(ctx context.Context, client *googleads.Client, campaign *model.Campaign, targets []googleads.AdGroupStatusTarget) error {
	const op = "check the live keywords of a google ads search campaign before activating it"
	campaignID := strings.TrimSpace(campaign.PlatformCampaignID)
	for _, t := range targets {
		kws, err := client.ListAdGroupKeywords(ctx, campaignID, t.AdGroupID)
		if err != nil {
			return fmt.Errorf("%s: campaign %s records no keyword criterion and the live keywords of its ad group %s could not be read, so it was not activated: %v (nothing was changed)",
				op, campaignID, t.AdGroupID, err)
		}
		for _, k := range kws {
			if k.Status == googleads.StatusEnabled {
				return nil
			}
		}
	}
	return fmt.Errorf("%w: google ads campaign %s cannot be activated because keyword targeting is not yet provisioned (it records no keyword criterion, and none of its %d ad group(s) holds an ENABLED keyword on Google Ads)",
		domain.ErrCampaignNotProvisioned, campaignID, len(targets))
}
