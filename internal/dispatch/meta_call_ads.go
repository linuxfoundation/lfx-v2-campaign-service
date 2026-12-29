// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"encoding/json"
	"errors"
	"os"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// checkMetaCallAd refuses a metaConfig.callPhoneNumber (#1226) while META_CALL_ADS_ENABLED is not exactly
// "true" (read per call), and otherwise one meta.NormalizeCallAd or meta.CheckCallTargets refuses.
// targeting and adSets are the blocks decoded on their own. manualBid says the bidding is a bid cap.
func checkMetaCallAd(cfg metaConfig, targeting *meta.AudienceTargeting, adSets []meta.AdSetInput, manualBid bool) error {
	if strings.TrimSpace(cfg.CallPhoneNumber) == "" {
		return nil
	}
	if os.Getenv(constants.EnvMetaCallAdsEnabled) != "true" {
		return metaCreativeOptionDisabled(meta.FieldCallPhoneNumber, constants.EnvMetaCallAdsEnabled)
	}
	in := meta.CampaignInput{
		Objective: cfg.Objective, CallPhoneNumber: cfg.CallPhoneNumber, Format: cfg.Format, Variants: cfg.Variants,
		DynamicCreative: cfg.DynamicCreative, AdSets: adSets, LeadFormID: cfg.LeadFormID,
		ConversionEvent: cfg.ConversionEvent, CustomConversionID: cfg.CustomConversionID,
		OptimizationGoal: cfg.OptimizationGoal, CallToAction: cfg.CallToAction,
		Placements: metaPlacements(cfg), Targeting: targeting,
	}
	if manualBid {
		in.BidCap = 1 // only whether there is one matters here
	}
	number, err := meta.NormalizeCallAd(in)
	if err != nil {
		return err
	}
	return meta.CheckCallTargets(number, cfg.GeoTargets, targeting)
}

// checkMetaCallTargetingUpdate refuses to change a phone call campaign's locations, since the number
// must be from the one country the ad set targets. A number in either the create's result or the config
// snapshot is enough: update-campaign can replace the snapshot, and a create that reused an ad set or
// stopped early records no number in its result.
func checkMetaCallTargetingUpdate(campaign *model.Campaign, change *model.MetaTargetingChange) error {
	var result meta.CampaignResult
	var snap metaConfig
	// Best effort: what does not decode names no number.
	_ = json.Unmarshal(campaign.Result, &result)
	_ = json.Unmarshal(campaign.ConfigSnapshot, &snap)
	if strings.TrimSpace(result.CallPhoneNumber+snap.CallPhoneNumber) == "" {
		return nil
	}
	if change.Countries != nil || change.Regions != nil || change.Cities != nil {
		return metaTargetingRejected("this campaign's ads call a phone number, which must be from the country they are shown in, so its locations cannot be changed here; create a new campaign for another country",
			errors.New("location change on a phone call campaign"))
	}
	return nil
}
