// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
)

// googleAdsGeoRecord is what a Google Ads row recorded about WHERE its campaign may serve, as
// the activation gate needs it (#812). Four states, because "no location criterion" on its
// own cannot tell a campaign built untargeted from one written before anything was recorded.
type googleAdsGeoRecord int

const (
	// googleAdsGeoNotRecorded: the row cannot say. No config snapshot, one that does not
	// decode, or one with no "geoTargets" key. googleAdsConfig carries no omitempty, so every
	// snapshot this adapter has written since geo targeting existed (#139, 2026-08-18) holds
	// the key, even as null; a snapshot without it is a Demand Gen row from before #139, or a
	// config a caller wrote through UpdateCampaign. Neither is refused: refusing would block a
	// campaign whose locations may well have been set in the Google Ads UI since.
	googleAdsGeoNotRecorded googleAdsGeoRecord = iota
	// googleAdsGeoNone: the create asked for no positive location or proximity target, so the
	// campaign serves wherever the ad account allows. Exclusions alone do not count: they
	// narrow an unbounded campaign without bounding it, the rule the create-time warning uses.
	googleAdsGeoNone
	// googleAdsGeoNotCreated: positive targets were asked for, but the Result records no
	// location criterion at all, so the geo step failed or was unconfirmed and the campaign may
	// be untargeted upstream. Since #139 the same code that records the "geoTargets" key also
	// records the criterion ids, so no older row lands here.
	googleAdsGeoNotCreated
	// googleAdsGeoTargeted: positive targets asked for, and criteria recorded.
	googleAdsGeoTargeted
)

// googleAdsRecordedGeo reads googleAdsGeoRecord off the row's ConfigSnapshot (what was asked
// for) and Result (what was created). Criteria count at either level: campaign-level on
// Display, ad-group level on Demand Gen, where every group carries the same geo and the
// first group's ids are also copied onto the campaign-level field.
func googleAdsRecordedGeo(campaign *model.Campaign) googleAdsGeoRecord {
	if campaign == nil || len(campaign.ConfigSnapshot) == 0 {
		return googleAdsGeoNotRecorded
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(campaign.ConfigSnapshot, &raw); err != nil {
		return googleAdsGeoNotRecorded
	}
	rawGeo, ok := raw["geoTargets"]
	if !ok {
		return googleAdsGeoNotRecorded
	}
	var geo []string
	if err := json.Unmarshal(rawGeo, &geo); err != nil {
		return googleAdsGeoNotRecorded
	}
	asked := false
	for _, g := range geo {
		if strings.TrimSpace(g) != "" {
			asked = true
			break
		}
	}
	if !asked {
		// Absent on rows written before proximity targeting existed, which asked for none.
		var proximity []json.RawMessage
		if rawProx, ok := raw["proximityTargets"]; ok {
			if err := json.Unmarshal(rawProx, &proximity); err != nil {
				return googleAdsGeoNotRecorded
			}
		}
		if len(proximity) == 0 {
			return googleAdsGeoNone
		}
	}
	var result googleads.CampaignResult
	if len(campaign.Result) == 0 || json.Unmarshal(campaign.Result, &result) != nil {
		return googleAdsGeoNotCreated
	}
	if len(result.GeoCriterionIDs) > 0 {
		return googleAdsGeoTargeted
	}
	for _, g := range result.AdGroups {
		if len(g.GeoCriterionIDs) > 0 {
			return googleAdsGeoTargeted
		}
	}
	return googleAdsGeoNotCreated
}

// googleAdsGeoGated reports whether a channel's ACTIVATE is refused without location
// targeting. Display and Demand Gen only (#812): both reach audiences across Google's
// network with no keyword to anchor them, so an untargeted one spends worldwide.
func googleAdsGeoGated(variant string) bool {
	switch model.NormalizeVariant(variant) {
	case googleAdsChannelDisplay, googleAdsChannelDemandGen:
		return true
	default:
		return false
	}
}

// googleAdsGeoActivationGate refuses ACTIVATE on a Display or Demand Gen campaign whose row
// shows it would serve wherever the ad account allows. A row that recorded nothing passes;
// see googleAdsGeoNotRecorded.
func googleAdsGeoActivationGate(campaign *model.Campaign) error {
	if !googleAdsGeoGated(campaign.Variant) {
		return nil
	}
	switch googleAdsRecordedGeo(campaign) {
	case googleAdsGeoNone:
		return fmt.Errorf("%w: %w: google ads campaign %s cannot be activated because it was created with no location or proximity targeting, so it would serve wherever the ad account allows (usually worldwide) — add locations to it in the Google Ads UI and enable it there, or recreate it with geo targets", domain.ErrCampaignNotProvisioned, domain.ErrCampaignNoLocationTargeting, campaign.PlatformCampaignID)
	case googleAdsGeoNotCreated:
		return fmt.Errorf("%w: %w: google ads campaign %s cannot be activated because its location targeting was asked for but this service has no record of it being created, so the campaign may serve wherever the ad account allows — check its locations in the Google Ads UI and enable it there, or recreate it", domain.ErrCampaignNotProvisioned, domain.ErrCampaignNoLocationTargeting, campaign.PlatformCampaignID)
	default:
		return nil
	}
}

// googleAdsNoGeoStep is the create-time step line for a Display or Demand Gen campaign made
// with no positive location or proximity target, or "" when none is due. It tells the operator
// now what the activation gate will refuse later.
func googleAdsNoGeoStep(channel string, cfg googleAdsConfig) string {
	if !googleAdsGeoGated(channel) || googleAdsHasPositiveGeo(cfg) {
		return ""
	}
	return "Warning: no location or proximity targeting was set, so this campaign would serve wherever the ad account allows (usually worldwide); it cannot be activated from LFX — add locations and launch it in the Google Ads UI, or recreate it with geo targets"
}

// googleAdsHasPositiveGeo is the create-side twin of googleAdsRecordedGeo's "asked" test.
func googleAdsHasPositiveGeo(cfg googleAdsConfig) bool {
	for _, g := range cfg.GeoTargets {
		if strings.TrimSpace(g) != "" {
			return true
		}
	}
	return len(cfg.ProximityTargets) > 0
}
