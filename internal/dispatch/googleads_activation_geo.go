// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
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
	// UI since. See googleAdsGeoUnverifiable for a newer row in the same state.
	googleAdsGeoNotRecorded googleAdsGeoRecord = iota
	// googleAdsGeoNone: nothing the row holds bounds where the campaign serves, so it serves
	// wherever the ad account allows. Either the Result's positive-only record is empty, or
	// the snapshot asked for no positive location or proximity target. Exclusions alone never
	// count: they narrow an unbounded campaign without bounding it, the rule the create-time
	// warning uses.
	googleAdsGeoNone
	// googleAdsGeoUnverifiable: a row created since googleAdsGeoRecordedSince, without the
	// positive-only record, whose snapshot no longer records geo, so a caller rewrote it
	// through UpdateCampaign. Its Result's location criteria mix exclusions in and cannot tell
	// a targeted campaign from an exclusion-only one, so the gate fails closed: refused until
	// the config records its geo again (re-saving the locations), which hands the decision
	// back to the snapshot rule.
	googleAdsGeoUnverifiable
	// googleAdsGeoNotCreated: the snapshot asked for a positive target, but the Result records
	// no location criterion at all, so the geo step failed or was unconfirmed and the campaign
	// may be untargeted upstream.
	googleAdsGeoNotCreated
	// googleAdsGeoTargeted: the Result records a positive criterion, or (on a row without the
	// positive-only record) a location criterion where nothing says it is only an exclusion.
	googleAdsGeoTargeted
)

// googleAdsGeoRecordedSince is when every Google Ads row this service writes started to
// record its geo: geo targeting (#139, merged 2026-08-18) first shipped in v1.0.6 on
// 2026-08-24, and this leaves a week for that rollout. googleAdsConfig carries no omitempty,
// so every snapshot written since holds the "geoTargets" key, even as null.
var googleAdsGeoRecordedSince = time.Date(2026, time.September, 1, 0, 0, 0, 0, time.UTC)

// googleAdsRecordedGeo decides googleAdsGeoRecord from three things the row holds, checked in
// this order, the service-owned evidence first:
//
//  1. Result.PositiveGeoCriterionIDs, when recorded (every Display and Demand Gen create since
//     #812 records it, as an empty list when no geo was asked). Non-empty passes; empty, no geo
//     or exclusions alone, refuses as None. It outranks the
//     snapshot because no caller writes it: UpdateCampaign replaces the snapshot wholesale
//     without touching Google Ads, so a targeted campaign whose config was later edited to
//     `"geoTargets": null` still passes, and an untargeted one edited to `["US"]` does not.
//  2. A snapshot that does not record geo (none, undecodable, no "geoTargets" key or a
//     non-array one). Only the row's creation time, which no caller writes, can make that an
//     OLD row: created before googleAdsGeoRecordedSince (or undated), it is NotRecorded and
//     passes. On a newer row a caller rewrote the snapshot, and the Result's criteria include
//     exclusions, so nothing left can show a positive target: it refuses as Unverifiable,
//     whatever criteria are recorded (fail closed, r3-f1).
//  3. A snapshot that records geo, on a row without the positive record (created before #812,
//     or whose geo step failed). No
//     positive target asked refuses as None; one asked passes on any recorded location
//     criterion and otherwise refuses as NotCreated. GeoCriterionIDs mixes in exclusions,
//     so on such a row it is trusted only where the snapshot says a positive target was
//     asked for — the snapshot is the only record of which the ids were.
//
// Criteria count at either level: campaign-level on Display, ad-group level on Demand Gen,
// where every group carries the same geo and the first group's ids are also copied onto the
// campaign-level fields.
func googleAdsRecordedGeo(campaign *model.Campaign) googleAdsGeoRecord {
	if campaign == nil {
		return googleAdsGeoNotRecorded
	}
	positive, anyCriterion := googleAdsResultGeo(campaign.Result)
	if positive != nil {
		if len(*positive) > 0 {
			return googleAdsGeoTargeted
		}
		return googleAdsGeoNone
	}
	geo, proximity, ok := googleAdsSnapshotGeo(campaign.ConfigSnapshot)
	if !ok {
		if campaign.CreatedAt.IsZero() || campaign.CreatedAt.Before(googleAdsGeoRecordedSince) {
			return googleAdsGeoNotRecorded
		}
		return googleAdsGeoUnverifiable
	}
	asked := proximity > 0
	for _, g := range geo {
		if strings.TrimSpace(g) != "" {
			asked = true
			break
		}
	}
	if !asked {
		return googleAdsGeoNone
	}
	if anyCriterion {
		return googleAdsGeoTargeted
	}
	return googleAdsGeoNotCreated
}

// googleAdsSnapshotGeo decodes the geo a config snapshot asked for: its "geoTargets" and the
// number of "proximityTargets" (a key absent on rows written before proximity existed, which
// asked for none). ok is false when the snapshot does not record geo at all: no snapshot, one
// that is not a JSON object, or no usable "geoTargets" (absent, or not an array of strings).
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
	// A proximityTargets that is not an array asks for no usable radius target; it does not
	// unmake the geoTargets this snapshot does record.
	if rawProx, present := raw["proximityTargets"]; present {
		var prox []json.RawMessage
		if json.Unmarshal(rawProx, &prox) == nil {
			proximity = len(prox)
		}
	}
	return geo, proximity, true
}

// googleAdsResultGeo reads what a Result records about location criteria: the positive-only
// record (nil when not recorded; see CampaignResult.PositiveGeoCriterionIDs) and whether any
// location criterion, exclusions included, is recorded at campaign or ad-group level. An
// absent or undecodable Result records nothing.
func googleAdsResultGeo(blob json.RawMessage) (positive *[]string, anyCriterion bool) {
	var result googleads.CampaignResult
	if len(blob) == 0 || json.Unmarshal(blob, &result) != nil {
		return nil, false
	}
	anyCriterion = len(result.GeoCriterionIDs) > 0
	for _, g := range result.AdGroups {
		if len(g.GeoCriterionIDs) > 0 {
			anyCriterion = true
		}
	}
	return result.PositiveGeoCriterionIDs, anyCriterion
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
// shows it would serve wherever the ad account allows, or cannot show it would not. Only a row
// created before geo was recorded, whose snapshot records none, passes unseen; see
// googleAdsGeoNotRecorded and googleAdsGeoUnverifiable.
func googleAdsGeoActivationGate(campaign *model.Campaign) error {
	if !googleAdsGeoGated(campaign.Variant) {
		return nil
	}
	switch googleAdsRecordedGeo(campaign) {
	case googleAdsGeoNone:
		return googleAdsNoGeoRefusal(campaign)
	case googleAdsGeoUnverifiable:
		return fmt.Errorf("%w: %w: %w: google ads campaign %s cannot be activated because its config no longer records its location targets and this service has no other record of which of its location criteria are targets rather than exclusions, so it cannot confirm the campaign is bounded and it may serve wherever the ad account allows — check its locations, save them (geoTargets) again from LFX and retry, or recreate it with geo targets", domain.ErrCampaignNotProvisioned, domain.ErrCampaignNoLocationTargeting, domain.ErrCampaignLocationTargetingUnconfirmed, campaign.PlatformCampaignID)
	case googleAdsGeoNotCreated:
		return fmt.Errorf("%w: %w: google ads campaign %s cannot be activated because its location targeting was asked for but this service has no record of it being created, so the campaign may serve wherever the ad account allows — check its locations in the Google Ads UI and enable it there, or recreate it", domain.ErrCampaignNotProvisioned, domain.ErrCampaignNoLocationTargeting, campaign.PlatformCampaignID)
	default:
		return nil
	}
}

// googleAdsNoGeoRefusal is the gate's refusal for a campaign with no location or proximity target.
func googleAdsNoGeoRefusal(campaign *model.Campaign) error {
	return fmt.Errorf("%w: %w: google ads campaign %s cannot be activated because it was created with no location or proximity targeting, so it would serve wherever the ad account allows (usually worldwide) — add locations to it in the Google Ads UI and enable it there, or recreate it with geo targets", domain.ErrCampaignNotProvisioned, domain.ErrCampaignNoLocationTargeting, campaign.PlatformCampaignID)
}

// ---------------------------------------------------------------------------
// Live location check on ACTIVATE (#1075, the C18 follow-up).
//
// The location change (WriteGoogleLocations, #1062) adds locations to a live Display campaign
// and records nothing on the row, by design. So a Display campaign created with no location kept
// recording googleAdsGeoNone and stayed refused here after it was targeted. When, and only when,
// a Display row records googleAdsGeoNone and GOOGLE_ADS_LOCATION_UPDATE_ENABLED is on, the
// ACTIVATE reads the campaign's live location criteria and passes on one ENABLED targeted
// location or one ENABLED radius target, whether the change or the Google Ads UI put it there.
// A pure read (GAQL), no write and no lock; a failed read refuses the activation. Every other
// row, and every row with the flag off, takes exactly the recorded-ids gate. Demand Gen keeps
// its locations on the ad groups, which the location change does not edit, so it is left out.
// ---------------------------------------------------------------------------

// googleAdsActivationNeedsLiveGeo reports whether an ACTIVATE should read the campaign's live
// locations rather than be refused for recording none: the location change flag is on, the row
// is Display, and it records googleAdsGeoNone.
func googleAdsActivationNeedsLiveGeo(campaign *model.Campaign) bool {
	if campaign == nil || !googleAdsLocationUpdateEnabled() {
		return false
	}
	return model.NormalizeVariant(campaign.Variant) == googleAdsChannelDisplay && googleAdsRecordedGeo(campaign) == googleAdsGeoNone
}

// googleAdsLiveGeoGate is the deferred no-location arm of googleAdsGeoActivationGate: nil when the
// campaign holds an ENABLED targeted location or an ENABLED radius target on Google Ads, the
// gate's own refusal when it holds neither (paused targets and exclusions bound nothing). A read
// that fails refuses with the cause folded in with %v, not wrapped: only a read ran, so a
// transport error must not reach the caller as an unconfirmed status change.
func googleAdsLiveGeoGate(ctx context.Context, client *googleads.Client, campaign *model.Campaign) error {
	campaignID := strings.TrimSpace(campaign.PlatformCampaignID)
	st, err := client.ListCampaignLocations(ctx, campaignID)
	if err != nil {
		return fmt.Errorf("check the live locations of a google ads display campaign before activating it: campaign %s records no location target and its live locations could not be read, so it was not activated: %v (nothing was changed)",
			campaignID, err)
	}
	if st.ProximityCount > 0 {
		return nil
	}
	for _, l := range st.Locations {
		if !l.Negative && l.Status == googleads.StatusEnabled {
			return nil
		}
	}
	return fmt.Errorf("%w: %w: google ads campaign %s cannot be activated because it was created with no location or proximity targeting and holds no ENABLED targeted location or radius target on Google Ads (exclusions and paused targets bound nothing), so it would serve wherever the ad account allows (usually worldwide) — add an enabled location through LFX's location change or the Google Ads UI and retry, or recreate it with geo targets", domain.ErrCampaignNotProvisioned, domain.ErrCampaignNoLocationTargeting, campaignID)
}

// googleAdsNoGeoStep is the create-time step line for a Display or Demand Gen campaign made
// with no positive location or proximity target, or "" when none is due. It tells the operator
// now what the activation gate will refuse later.
func googleAdsNoGeoStep(channel string, cfg googleAdsConfig) string {
	if !googleAdsGeoGated(channel) || googleAdsHasPositiveGeo(cfg) {
		return ""
	}
	// With the location change on, a Display campaign takes locations from LFX and its ACTIVATE
	// reads them live (#1075); Demand Gen keeps its locations on the ad groups, which it does not edit.
	if model.NormalizeVariant(channel) == googleAdsChannelDisplay && googleAdsLocationUpdateEnabled() {
		return "Warning: no location or proximity targeting was set, so this campaign would serve wherever the ad account allows (usually worldwide); add locations to it (from LFX or in the Google Ads UI) before activating it, or recreate it with geo targets"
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
