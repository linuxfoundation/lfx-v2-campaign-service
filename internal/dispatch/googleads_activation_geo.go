// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
)

// googleAdsGeoRecord is what a Google Ads row recorded about WHERE its campaign may serve, as
// the activation gate needs it (#812). Four states, because "no location criterion" on its
// own cannot tell a campaign built untargeted from one written before anything was recorded.
type googleAdsGeoRecord int

const (
	// googleAdsGeoNotRecorded: the row cannot say, and is old enough that it never could. Its
	// config snapshot does not record geo (none, undecodable, no "geoTargets" key or a
	// non-array one) AND the row was created before googleAdsGeoRecordedSince. Not refused:
	// such a row predates geo recording, and its locations may have been set in the Google Ads
	// UI since. See googleAdsRecordedGeo for a newer row in the same state.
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

// googleAdsGeoRecordedSince is when every Google Ads row this service writes started to
// record its geo: geo targeting (#139, merged 2026-08-18) first shipped in v1.0.6 on
// 2026-08-24, and this leaves a week for that rollout. googleAdsConfig carries no omitempty,
// so every snapshot written since holds the "geoTargets" key, even as null.
var googleAdsGeoRecordedSince = time.Date(2026, time.September, 1, 0, 0, 0, 0, time.UTC)

// googleAdsRecordedGeo reads googleAdsGeoRecord off the row's ConfigSnapshot (what was asked
// for) and Result (what was created). Criteria count at either level: campaign-level on
// Display, ad-group level on Demand Gen, where every group carries the same geo and the
// first group's ids are also copied onto the campaign-level field.
//
// A snapshot that does not record geo is NOT proof of an old row: UpdateCampaign replaces the
// snapshot with whatever config the caller sends, so a refused campaign could otherwise clear
// this gate with one config-only update. Only the row's creation time, which no caller
// writes, makes it old. A newer row in that state is judged by its Result, which no caller
// writes either: a recorded positive location or proximity criterion passes, none refuses
// (see googleAdsResultHasGeo for rows that predate the positive-only record).
func googleAdsRecordedGeo(campaign *model.Campaign) googleAdsGeoRecord {
	if campaign == nil {
		return googleAdsGeoNotRecorded
	}
	geo, proximity, ok := googleAdsSnapshotGeo(campaign.ConfigSnapshot)
	if !ok {
		if campaign.CreatedAt.IsZero() || campaign.CreatedAt.Before(googleAdsGeoRecordedSince) {
			return googleAdsGeoNotRecorded
		}
		if googleAdsResultHasGeo(campaign.Result) {
			return googleAdsGeoTargeted
		}
		return googleAdsGeoNone
	}
	asked := false
	for _, g := range geo {
		if strings.TrimSpace(g) != "" {
			asked = true
			break
		}
	}
	if !asked && proximity == 0 {
		return googleAdsGeoNone
	}
	if googleAdsResultHasGeo(campaign.Result) {
		return googleAdsGeoTargeted
	}
	return googleAdsGeoNotCreated
}

// googleAdsSnapshotGeo decodes the geo a config snapshot asked for: its "geoTargets" and the
// number of "proximityTargets" (a key absent on rows written before proximity existed, which
// asked for none). ok is false when the snapshot does not record geo at all.
func googleAdsSnapshotGeo(snapshot json.RawMessage) (geo []string, proximity int, ok bool) {
	if len(snapshot) == 0 {
		return nil, 0, false
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(snapshot, &raw); err != nil {
		return nil, 0, false
	}
	rawGeo, present := raw["geoTargets"]
	if !present || json.Unmarshal(rawGeo, &geo) != nil {
		return nil, 0, false
	}
	if rawProx, present := raw["proximityTargets"]; present {
		var prox []json.RawMessage
		if json.Unmarshal(rawProx, &prox) != nil {
			return nil, 0, false
		}
		proximity = len(prox)
	}
	return geo, proximity, true
}

// googleAdsResultHasGeo reports whether a Result records a criterion that bounds where the
// campaign serves. PositiveGeoCriterionIDs answers that exactly, so exclusions alone do not
// count. A row written before that field was recorded has only GeoCriterionIDs, which mixes
// in the exclusions, and there any recorded location criterion counts, as it did before.
func googleAdsResultHasGeo(blob json.RawMessage) bool {
	var result googleads.CampaignResult
	if len(blob) == 0 || json.Unmarshal(blob, &result) != nil {
		return false
	}
	if result.PositiveGeoCriterionIDs != nil {
		return len(*result.PositiveGeoCriterionIDs) > 0
	}
	if len(result.GeoCriterionIDs) > 0 {
		return true
	}
	for _, g := range result.AdGroups {
		if len(g.GeoCriterionIDs) > 0 {
			return true
		}
	}
	return false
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
