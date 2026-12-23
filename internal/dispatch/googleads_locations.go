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

var (
	_ service.GoogleLocationsReader = (*GoogleAdsDispatcher)(nil)
	_ service.GoogleLocationsWriter = (*GoogleAdsDispatcher)(nil)
)

// googleAdsLocationUpdateEnabled reports whether this deployment opted in to the Google Ads
// location change (C18, #1060). Read per call so it flips without a rebuild. Off by default: no
// location campaignCriteria:mutate has been sent to a live Google Ads account from this lever.
func googleAdsLocationUpdateEnabled() bool {
	return os.Getenv(constants.EnvGoogleAdsLocationUpdateEnabled) == "true"
}

// locationsRefusalError carries a client-safe, service-authored reason for a refusal.
type locationsRefusalError struct {
	reason string
	err    error
}

func (e *locationsRefusalError) Error() string { return e.err.Error() }
func (e *locationsRefusalError) Unwrap() error { return e.err }

// LocationsRefusalReason returns the client-safe explanation of the refusal.
func (e *locationsRefusalError) LocationsRefusalReason() string { return e.reason }

// googleAdsLocationsRefused builds a refusal: sentinel is domain.ErrGoogleLocationsRejected (400)
// or domain.ErrGoogleLocationsUnwritable (409).
func googleAdsLocationsRefused(reason string, cause, sentinel error) error {
	return &locationsRefusalError{reason: reason, err: fmt.Errorf("google ads campaign locations: %w: %w", cause, sentinel)}
}

// unconfirmedLocationsWriteError marks a location write that may have been applied.
type unconfirmedLocationsWriteError struct{ err error }

func (e *unconfirmedLocationsWriteError) Error() string {
	return "location write outcome is unconfirmed (it may have been applied): " + e.err.Error()
}
func (e *unconfirmedLocationsWriteError) Unwrap() error     { return e.err }
func (e *unconfirmedLocationsWriteError) Unconfirmed() bool { return true }

// googleAdsLocationsClient applies googleAdsBidStrategyClient's guards with this lever's
// sentinels: provenance (fails closed before the connection is resolved), an addressable campaign
// id, then a connection that resolves to the creating customer.
func (d *GoogleAdsDispatcher) googleAdsLocationsClient(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*googleads.Client, string, error) {
	created := googleAdsCreationCustomerID(campaign)
	if created == "" {
		return nil, "", fmt.Errorf("google ads campaign locations: campaign %s does not record which customer it was created under: %w",
			campaign.PlatformCampaignID, errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch))
	}
	campaignID := strings.TrimSpace(campaign.PlatformCampaignID)
	if err := googleads.ValidateCampaignID(campaignID); err != nil {
		return nil, "", googleAdsLocationsRefused("the campaign's recorded Google Ads id cannot address a request",
			err, domain.ErrGoogleLocationsUnwritable)
	}
	client, err := d.resolveGoogleAdsClient(ctx, projectID, platform, campaign)
	if err != nil {
		return nil, "", err
	}
	if created != client.CustomerID() {
		return nil, "", fmt.Errorf("google ads campaign locations: campaign %s was created under customer %s but the project's current connection resolves to customer %s: %w",
			campaignID, created, client.CustomerID(), domain.ErrCampaignAccountMismatch)
	}
	return client, campaignID, nil
}

// googleAdsLocationsModel converts a read to the model.
func googleAdsLocationsModel(channelType string, st *googleads.LocationState, editable bool) *model.GoogleLocations {
	return &model.GoogleLocations{
		ChannelType:      channelType,
		Targeted:         st.Targeted(),
		Excluded:         st.Excluded(),
		ProximityTargets: st.ProximityCount,
		Editable:         editable,
	}
}

// googleAdsLocationsEditable reports whether the change would accept this campaign, from what
// the read already holds.
func googleAdsLocationsEditable(campaign *model.Campaign, camp *googleads.BidStrategyState) bool {
	return googleAdsCampaignCreatedHere(campaign) && camp.Status != "" &&
		!strings.EqualFold(camp.Status, googleads.StatusRemoved) && googleads.LocationEditableChannel(camp.ChannelType)
}

// ReadGoogleLocations implements service.GoogleLocationsReader (C18, #1060): the campaign's
// targeted and excluded locations and its radius target count. Two GAQL reads (the campaign's
// status and channel, then its criteria) on the creating customer's connection. A pure read, so
// no deployment gate.
func (d *GoogleAdsDispatcher) ReadGoogleLocations(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.GoogleLocations, error) {
	client, campaignID, err := d.googleAdsLocationsClient(ctx, projectID, platform, campaign)
	if err != nil {
		return nil, err
	}
	camp, err := client.GetCampaignBidStrategy(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("read google ads campaign locations: read campaign: %w", err)
	}
	if camp == nil {
		return nil, fmt.Errorf("%w: google-ads campaign %s", domain.ErrPlatformCampaignAbsent, campaignID)
	}
	if googleads.LocationsOnAdGroup(camp.ChannelType) {
		// Its locations are on each ad group, so a campaign-level read would report none.
		return nil, googleAdsLocationsRefused("Demand Gen campaigns keep their locations on each ad group, which this read does not cover yet; see them in Google Ads",
			fmt.Errorf("campaign %s is DEMAND_GEN", campaignID), domain.ErrGoogleLocationsUnwritable)
	}
	st, err := client.ListCampaignLocations(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("read google ads campaign locations: %w", err)
	}
	// A location that is not ENABLED makes the change refuse, so it is not editable either.
	return googleAdsLocationsModel(camp.ChannelType, st, googleAdsLocationsEditable(campaign, camp) && len(st.Disabled()) == 0), nil
}

// WriteGoogleLocations implements service.GoogleLocationsWriter (C18, #1060): it sets a live
// campaign's targeted locations, and its excluded ones unless change.KeepExcluded, in ONE atomic
// campaignCriteria:mutate of removes and creates, and returns the locations read back.
//
// GUARDS, all before any write, in the bid strategy change's order: the gate (400); provenance,
// an addressable id and the creating customer (409); no creation evidence (409); the campaign
// read: present (404), status and channel reported, not REMOVED, not Demand Gen and a channel
// whose create attaches locations to the campaign (409); the create path's geo rules and the
// no-location rule (400). A campaign already targeting exactly as asked is answered without a
// write. After the mutate the locations are re-read; a re-read that fails or disagrees with the
// plan is UNCONFIRMED (503). Nothing is persisted on the row.
//
// Languages, radius targets and the presence / presence-or-interest setting are left as they
// are. The row's recorded geo criterion ids (the Display activation gate's evidence) are not
// rewritten: an edit only ever leaves a positive location, so a row that recorded one still
// does. On one created untargeted, the ACTIVATE reads the live locations instead (#1075,
// googleAdsLiveGeoGate).
func (d *GoogleAdsDispatcher) WriteGoogleLocations(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, change model.GoogleLocationsChange) (*model.GoogleLocations, error) {
	if !googleAdsLocationUpdateEnabled() {
		return nil, googleAdsLocationsRefused(fmt.Sprintf("Google Ads location changes are disabled on this deployment (%s is not \"true\"); ask an operator to set it",
			constants.EnvGoogleAdsLocationUpdateEnabled), errors.New("deployment gate off"), domain.ErrGoogleLocationsRejected)
	}
	client, campaignID, err := d.googleAdsLocationsClient(ctx, projectID, platform, campaign)
	if err != nil {
		return nil, err
	}
	if !googleAdsCampaignCreatedHere(campaign) {
		return nil, googleAdsLocationsRefused("this campaign was not created by this service (it was adopted, or its record shows no budget this service made), so its locations are managed in Google Ads",
			errors.New("no creation evidence"), domain.ErrGoogleLocationsUnwritable)
	}
	camp, err := client.GetCampaignBidStrategy(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("write google ads campaign locations: read campaign: %w", err)
	}
	if camp == nil {
		return nil, fmt.Errorf("%w: google-ads campaign %s", domain.ErrPlatformCampaignAbsent, campaignID)
	}
	switch {
	case camp.Status == "":
		return nil, googleAdsLocationsRefused("Google Ads did not report the campaign's status, so its locations cannot be changed safely",
			fmt.Errorf("campaign %s reported no status", campaignID), domain.ErrGoogleLocationsUnwritable)
	case strings.EqualFold(camp.Status, googleads.StatusRemoved):
		return nil, googleAdsLocationsRefused("the campaign is removed in Google Ads, so its locations cannot be changed",
			fmt.Errorf("campaign %s is REMOVED", campaignID), domain.ErrGoogleLocationsUnwritable)
	case camp.ChannelType == "":
		return nil, googleAdsLocationsRefused("Google Ads did not report the campaign's type, so where its locations sit cannot be established",
			fmt.Errorf("campaign %s reported no advertising_channel_type", campaignID), domain.ErrGoogleLocationsUnwritable)
	case googleads.LocationsOnAdGroup(camp.ChannelType):
		return nil, googleAdsLocationsRefused("Demand Gen campaigns keep their locations on each ad group, which this change does not edit yet; change them in Google Ads",
			fmt.Errorf("campaign %s is DEMAND_GEN", campaignID), domain.ErrGoogleLocationsUnwritable)
	case !googleads.LocationEditableChannel(camp.ChannelType):
		return nil, googleAdsLocationsRefused(fmt.Sprintf("this service does not change the locations of a %s campaign", strings.ToLower(camp.ChannelType)),
			fmt.Errorf("campaign %s is %s", campaignID, camp.ChannelType), domain.ErrGoogleLocationsUnwritable)
	}
	current, err := client.ListCampaignLocations(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("write google ads campaign locations: read locations: %w", err)
	}
	if off := current.Disabled(); len(off) > 0 {
		return nil, googleAdsLocationsRefused(fmt.Sprintf("the campaign has a location (geo target constant %s) that is %s in Google Ads, so where it serves cannot be planned safely; enable or remove it there first",
			off[0].GeoTargetConstant, strings.ToLower(off[0].Status)), fmt.Errorf("campaign %s has a non-ENABLED location criterion", campaignID), domain.ErrGoogleLocationsUnwritable)
	}
	plan, err := googleads.PlanLocationChange(camp.ChannelType, current, change.Targeted, change.Excluded, change.KeepExcluded)
	if err != nil {
		// The planner's text is service-authored: it names the entry, the list or the rule.
		return nil, googleAdsLocationsRefused(strings.TrimPrefix(err.Error(), "google-ads: "), err, domain.ErrGoogleLocationsRejected)
	}
	if plan.Empty() {
		return googleAdsLocationsModel(camp.ChannelType, current, true), nil
	}
	if err := client.UpdateCampaignLocations(ctx, campaignID, plan); err != nil {
		werr := fmt.Errorf("write google ads campaign locations for campaign %s: %w", campaignID, err)
		switch {
		case googleads.IsOutcomeUnconfirmed(err):
			return nil, &unconfirmedLocationsWriteError{err: werr}
		case errors.Is(err, googleads.ErrLocationsRefused):
			return nil, googleAdsLocationsRefused("Google Ads refused the new locations for this campaign; nothing was changed", werr, domain.ErrGoogleLocationsRejected)
		}
		return nil, werr
	}
	// The mutate was acknowledged, so a re-read that fails or disagrees leaves the outcome
	// UNCONFIRMED, not refused.
	after, err := client.ListCampaignLocations(ctx, campaignID)
	switch {
	case err != nil:
		return nil, &unconfirmedLocationsWriteError{err: fmt.Errorf("campaign %s: the change was acknowledged but the re-read failed: %w", campaignID, err)}
	case !plan.Matches(after):
		return nil, &unconfirmedLocationsWriteError{err: fmt.Errorf("campaign %s: the change was acknowledged but the campaign reads back targeting %v excluding %v, not %v excluding %v",
			campaignID, after.Targeted(), after.Excluded(), plan.WantTargeted(), plan.WantExcluded())}
	}
	out := googleAdsLocationsModel(camp.ChannelType, after, true)
	out.Added, out.Removed = plan.Added(), plan.Removed()
	return out, nil
}
