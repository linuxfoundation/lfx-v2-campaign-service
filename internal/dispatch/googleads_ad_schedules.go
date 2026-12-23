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
	_ service.GoogleAdSchedulesReader = (*GoogleAdsDispatcher)(nil)
	_ service.GoogleAdSchedulesWriter = (*GoogleAdsDispatcher)(nil)
)

// googleAdsAdScheduleUpdateEnabled reports whether this deployment opted in to the Google Ads ad
// schedule change (C18, #1079). Read per call so it flips without a rebuild. Off by default: no
// ad schedule campaignCriteria:mutate has been sent to a live Google Ads account from this lever.
func googleAdsAdScheduleUpdateEnabled() bool {
	return os.Getenv(constants.EnvGoogleAdsAdScheduleUpdateEnabled) == "true"
}

// adSchedulesRefusalError carries a client-safe, service-authored reason for a refusal.
type adSchedulesRefusalError struct {
	reason string
	err    error
}

func (e *adSchedulesRefusalError) Error() string { return e.err.Error() }
func (e *adSchedulesRefusalError) Unwrap() error { return e.err }

// AdSchedulesRefusalReason returns the client-safe explanation of the refusal.
func (e *adSchedulesRefusalError) AdSchedulesRefusalReason() string { return e.reason }

// googleAdsAdSchedulesRefused builds a refusal: sentinel is domain.ErrGoogleAdSchedulesRejected
// (400) or domain.ErrGoogleAdSchedulesUnwritable (409).
func googleAdsAdSchedulesRefused(reason string, cause, sentinel error) error {
	return &adSchedulesRefusalError{reason: reason, err: fmt.Errorf("google ads campaign ad schedule: %w: %w", cause, sentinel)}
}

// unconfirmedAdSchedulesWriteError marks an ad schedule write that may have been applied.
type unconfirmedAdSchedulesWriteError struct{ err error }

func (e *unconfirmedAdSchedulesWriteError) Error() string {
	return "ad schedule write outcome is unconfirmed (it may have been applied): " + e.err.Error()
}
func (e *unconfirmedAdSchedulesWriteError) Unwrap() error     { return e.err }
func (e *unconfirmedAdSchedulesWriteError) Unconfirmed() bool { return true }

// googleAdsAdSchedulesClient applies googleAdsLocationsClient's guards with this lever's
// sentinels: provenance (fails closed before the connection is resolved), an addressable campaign
// id, then a connection that resolves to the creating customer.
func (d *GoogleAdsDispatcher) googleAdsAdSchedulesClient(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*googleads.Client, string, error) {
	created := googleAdsCreationCustomerID(campaign)
	if created == "" {
		return nil, "", fmt.Errorf("google ads campaign ad schedule: campaign %s does not record which customer it was created under: %w",
			campaign.PlatformCampaignID, errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch))
	}
	campaignID := strings.TrimSpace(campaign.PlatformCampaignID)
	if err := googleads.ValidateCampaignID(campaignID); err != nil {
		return nil, "", googleAdsAdSchedulesRefused("the campaign's recorded Google Ads id cannot address a request",
			err, domain.ErrGoogleAdSchedulesUnwritable)
	}
	client, err := d.resolveGoogleAdsClient(ctx, projectID, platform, campaign)
	if err != nil {
		return nil, "", err
	}
	if created != client.CustomerID() {
		return nil, "", fmt.Errorf("google ads campaign ad schedule: campaign %s was created under customer %s but the project's current connection resolves to customer %s: %w",
			campaignID, created, client.CustomerID(), domain.ErrCampaignAccountMismatch)
	}
	return client, campaignID, nil
}

// googleAdsAdSchedulesModel converts a read to the model.
func googleAdsAdSchedulesModel(channelType string, st *googleads.AdScheduleState, editable bool) *model.GoogleAdSchedules {
	out := &model.GoogleAdSchedules{
		ChannelType:        channelType,
		Schedules:          []model.GoogleAdSchedule{},
		Editable:           editable,
		BidModifierAllowed: googleads.AdScheduleBidModifierAllowed(channelType),
	}
	for _, s := range st.List() {
		out.Schedules = append(out.Schedules, model.GoogleAdSchedule{DayOfWeek: s.DayOfWeek, StartHour: s.StartHour, StartMinute: s.StartMinute,
			EndHour: s.EndHour, EndMinute: s.EndMinute, BidModifier: s.BidModifier})
	}
	return out
}

// googleAdsAdSchedulesEditable reports whether the change would accept this campaign, from what
// the read already holds.
func googleAdsAdSchedulesEditable(campaign *model.Campaign, camp *googleads.BidStrategyState, st *googleads.AdScheduleState) bool {
	return googleAdsCampaignCreatedHere(campaign) && camp.Status != "" && !strings.EqualFold(camp.Status, googleads.StatusRemoved) &&
		googleads.AdScheduleEditableChannel(camp.ChannelType) && len(st.Disabled()) == 0 &&
		len(st.AdjustedOn(camp.ChannelType)) == 0
}

// ReadGoogleAdSchedules implements service.GoogleAdSchedulesReader (C18, #1079): the campaign's
// ad schedule intervals. Two GAQL reads (the campaign's status and channel, then its criteria) on
// the creating customer's connection. A pure read, so no deployment gate.
func (d *GoogleAdsDispatcher) ReadGoogleAdSchedules(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.GoogleAdSchedules, error) {
	client, campaignID, err := d.googleAdsAdSchedulesClient(ctx, projectID, platform, campaign)
	if err != nil {
		return nil, err
	}
	camp, err := client.GetCampaignBidStrategy(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("read google ads campaign ad schedule: read campaign: %w", err)
	}
	if camp == nil {
		return nil, fmt.Errorf("%w: google-ads campaign %s", domain.ErrPlatformCampaignAbsent, campaignID)
	}
	st, err := client.ListCampaignAdSchedules(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("read google ads campaign ad schedule: %w", err)
	}
	return googleAdsAdSchedulesModel(camp.ChannelType, st, googleAdsAdSchedulesEditable(campaign, camp, st)), nil
}

// WriteGoogleAdSchedules implements service.GoogleAdSchedulesWriter (C18, #1079): it sets a live
// campaign's ad schedule in ONE atomic campaignCriteria:mutate of removes, bid modifier updates
// and creates, and returns the schedule read back.
//
// GUARDS, all before any write, in the location change's order: the gate (400); provenance, an
// addressable id and the creating customer (409); no creation evidence (409); the campaign read:
// present (404), status and channel reported, not REMOVED, a channel whose create attaches ad
// schedules to the campaign (409); no interval that is not ENABLED (409); the create path's ad
// schedule rules (400). A campaign already serving exactly as asked is answered without a write.
// After the mutate the schedule is re-read; a re-read that fails or disagrees with the plan is
// UNCONFIRMED (503). Nothing is persisted on the row.
func (d *GoogleAdsDispatcher) WriteGoogleAdSchedules(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, change model.GoogleAdSchedulesChange) (*model.GoogleAdSchedules, error) {
	if !googleAdsAdScheduleUpdateEnabled() {
		return nil, googleAdsAdSchedulesRefused(fmt.Sprintf("Google Ads ad schedule changes are disabled on this deployment (%s is not \"true\"); ask an operator to set it",
			constants.EnvGoogleAdsAdScheduleUpdateEnabled), errors.New("deployment gate off"), domain.ErrGoogleAdSchedulesRejected)
	}
	client, campaignID, err := d.googleAdsAdSchedulesClient(ctx, projectID, platform, campaign)
	if err != nil {
		return nil, err
	}
	if !googleAdsCampaignCreatedHere(campaign) {
		return nil, googleAdsAdSchedulesRefused("this campaign was not created by this service (it was adopted, or its record shows no budget this service made), so its ad schedule is managed in Google Ads",
			errors.New("no creation evidence"), domain.ErrGoogleAdSchedulesUnwritable)
	}
	camp, err := client.GetCampaignBidStrategy(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("write google ads campaign ad schedule: read campaign: %w", err)
	}
	if camp == nil {
		return nil, fmt.Errorf("%w: google-ads campaign %s", domain.ErrPlatformCampaignAbsent, campaignID)
	}
	switch {
	case camp.Status == "":
		return nil, googleAdsAdSchedulesRefused("Google Ads did not report the campaign's status, so its ad schedule cannot be changed safely",
			fmt.Errorf("campaign %s reported no status", campaignID), domain.ErrGoogleAdSchedulesUnwritable)
	case strings.EqualFold(camp.Status, googleads.StatusRemoved):
		return nil, googleAdsAdSchedulesRefused("the campaign is removed in Google Ads, so its ad schedule cannot be changed",
			fmt.Errorf("campaign %s is REMOVED", campaignID), domain.ErrGoogleAdSchedulesUnwritable)
	case camp.ChannelType == "":
		return nil, googleAdsAdSchedulesRefused("Google Ads did not report the campaign's type, so its ad schedule rules cannot be established",
			fmt.Errorf("campaign %s reported no advertising_channel_type", campaignID), domain.ErrGoogleAdSchedulesUnwritable)
	case !googleads.AdScheduleEditableChannel(camp.ChannelType):
		return nil, googleAdsAdSchedulesRefused(fmt.Sprintf("this service does not change the ad schedule of a %s campaign", strings.ToLower(camp.ChannelType)),
			fmt.Errorf("campaign %s is %s", campaignID, camp.ChannelType), domain.ErrGoogleAdSchedulesUnwritable)
	}
	current, err := client.ListCampaignAdSchedules(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("write google ads campaign ad schedule: read ad schedule: %w", err)
	}
	if off := current.Disabled(); len(off) > 0 {
		return nil, googleAdsAdSchedulesRefused(fmt.Sprintf("the campaign has an ad schedule interval (%s) that is %s in Google Ads, so when it serves cannot be planned safely; enable or remove it there first",
			googleads.FormatAdSchedule(off[0].Schedule), strings.ToLower(off[0].Status)), fmt.Errorf("campaign %s has a non-ENABLED ad schedule criterion", campaignID), domain.ErrGoogleAdSchedulesUnwritable)
	}
	if adj := current.AdjustedOn(camp.ChannelType); len(adj) > 0 {
		return nil, googleAdsAdSchedulesRefused(fmt.Sprintf("the campaign has an ad schedule interval (%s) with a bid adjustment set in Google Ads, which this service does not change on Demand Gen; remove the adjustment there first",
			googleads.FormatAdSchedule(adj[0].Schedule)), fmt.Errorf("campaign %s has an adjusted ad schedule criterion on Demand Gen", campaignID), domain.ErrGoogleAdSchedulesUnwritable)
	}
	want := make([]googleads.AdSchedule, 0, len(change.Schedules))
	for _, s := range change.Schedules {
		want = append(want, googleads.AdSchedule{DayOfWeek: s.DayOfWeek, StartHour: s.StartHour, StartMinute: s.StartMinute,
			EndHour: s.EndHour, EndMinute: s.EndMinute, BidModifier: s.BidModifier})
	}
	plan, err := googleads.PlanAdScheduleChange(camp.ChannelType, current, want)
	if err != nil {
		// The planner's text is service-authored: it names the interval or the rule.
		return nil, googleAdsAdSchedulesRefused(strings.TrimPrefix(err.Error(), "google-ads: "), err, domain.ErrGoogleAdSchedulesRejected)
	}
	if plan.Empty() {
		return googleAdsAdSchedulesModel(camp.ChannelType, current, true), nil
	}
	if err := client.UpdateCampaignAdSchedules(ctx, campaignID, plan); err != nil {
		werr := fmt.Errorf("write google ads campaign ad schedule for campaign %s: %w", campaignID, err)
		switch {
		case googleads.IsOutcomeUnconfirmed(err):
			return nil, &unconfirmedAdSchedulesWriteError{err: werr}
		case errors.Is(err, googleads.ErrAdSchedulesRefused):
			return nil, googleAdsAdSchedulesRefused("Google Ads refused the new ad schedule for this campaign; nothing was changed", werr, domain.ErrGoogleAdSchedulesRejected)
		}
		return nil, werr
	}
	// The mutate was acknowledged, so a re-read that fails or disagrees leaves the outcome
	// UNCONFIRMED, not refused.
	after, err := client.ListCampaignAdSchedules(ctx, campaignID)
	switch {
	case err != nil:
		return nil, &unconfirmedAdSchedulesWriteError{err: fmt.Errorf("campaign %s: the change was acknowledged but the re-read failed: %w", campaignID, err)}
	case !plan.Matches(after):
		return nil, &unconfirmedAdSchedulesWriteError{err: fmt.Errorf("campaign %s: the change was acknowledged but the campaign reads back %d interval(s), not the %d planned",
			campaignID, len(after.List()), len(plan.Want()))}
	}
	out := googleAdsAdSchedulesModel(camp.ChannelType, after, true)
	out.Added, out.Removed, out.Updated = plan.Added(), plan.Removed(), plan.Updated()
	return out, nil
}
