// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// googleAdsScheduleUpdateEnabled reports whether this deployment opted in to the Google Ads
// flight-date lever (#925). Read per call so it flips without a rebuild. Off by default: no
// flight-date campaigns:mutate has been sent to a live Google Ads account.
func googleAdsScheduleUpdateEnabled() bool {
	return os.Getenv(constants.EnvGoogleAdsScheduleUpdateEnabled) == "true"
}

// errGoogleAdsScheduleUpdateDisabled is the 400 sentence while the gate is off.
var errGoogleAdsScheduleUpdateDisabled = fmt.Sprintf("Google Ads flight-date updates are disabled on this deployment (%s is not \"true\"); ask an operator to set it",
	constants.EnvGoogleAdsScheduleUpdateEnabled)

// googleAdsScheduleRefused is scheduleRefused for Google Ads: reason is a service-authored
// sentence; sentinel is domain.ErrScheduleRejected (400) or domain.ErrScheduleUnwritable (409).
func googleAdsScheduleRefused(reason string, cause, sentinel error) error {
	return &scheduleRefusalError{reason: reason, err: fmt.Errorf("write google ads campaign schedule: %w: %w", cause, sentinel)}
}

// WriteSchedule implements service.ScheduleWriter for Google Ads (#925, Google brief row G26): it
// moves the campaign's end_date_time to 23:59:59 of change.EndDate and, when change.StartDate is
// set, its start_date_time to 00:00:00 of that day — the boundaries the create path sends
// (validateFlightWindow), in the ad ACCOUNT's time zone, which is read from customer.time_zone.
//
// GUARDS, all before any write (409 unless noted):
//
//   - the gate (400), the row's creating customer, an id that can address a resource, calendar
//     dates and a start not after the end (400);
//   - the connection resolves to the creating customer; the campaign read on it: present (404),
//     its status reported and not REMOVED, its start reported and readable, not already ended;
//   - the account's time zone reported and known (a transport failure reading it stays a 503);
//   - a new start only while the campaign has not started (Google: CANNOT_MODIFY_START_DATE_IF_
//     ALREADY_STARTED), and not in the past (400);
//   - the end not in the past and not before the start, new or current (400).
//
// Dates the campaign already has are recorded without a write and without the state rules, so a
// retry after a confirmed change whose row update failed reconciles.
//
// ONE campaigns:mutate, dates only. Google's definite refusal is a 400; a 429-retried, transport
// or unusable-2xx failure is UNCONFIRMED (503). On success the row's start_date / end_date and
// the snapshot's startDate / endDate record the new dates (the service persists them).
func (d *GoogleAdsDispatcher) WriteSchedule(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, change model.ScheduleChange) error {
	if !googleAdsScheduleUpdateEnabled() {
		return googleAdsScheduleRefused(errGoogleAdsScheduleUpdateDisabled, errors.New("deployment gate off"), domain.ErrScheduleRejected)
	}
	created := googleAdsCreationCustomerID(campaign)
	if created == "" {
		return fmt.Errorf("write google ads campaign schedule: campaign %s does not record which customer it was created under, so its id cannot be resolved against any account: %w",
			campaign.PlatformCampaignID, errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch))
	}
	campaignID := strings.TrimSpace(campaign.PlatformCampaignID)
	if err := googleads.ValidateCampaignID(campaignID); err != nil {
		return fmt.Errorf("write google ads campaign schedule: the campaign row's platform campaign id cannot address a google ads request: %w: %w", err, domain.ErrScheduleUnwritable)
	}
	endDay, err := googleads.ValidateCampaignDate(change.EndDate)
	if err != nil {
		return googleAdsScheduleRefused("end_date must be a calendar date, YYYY-MM-DD", err, domain.ErrScheduleRejected)
	}
	if change.StartDate != "" {
		startDay, serr := googleads.ValidateCampaignDate(change.StartDate)
		if serr != nil {
			return googleAdsScheduleRefused("start_date must be a calendar date, YYYY-MM-DD", serr, domain.ErrScheduleRejected)
		}
		if endDay.Before(startDay) {
			return googleAdsScheduleRefused("the end date must not be before the start date",
				errors.New("end before start"), domain.ErrScheduleRejected)
		}
	}

	res, err := d.creds.resolveExisting(ctx, projectID, platform, created)
	if err != nil {
		return err
	}
	client, err := d.cachedGoogleAdsClient(projectID, platform, res)
	if err != nil {
		return err
	}
	// A stored id that is not digits only is a connection defect, not another account: classified
	// as UpstreamGone classifies it, and scoped to the LF system row when the project fell back.
	if verr := googleads.ValidateCustomerID(client.CustomerID()); verr != nil {
		return res.systemScoped(fmt.Errorf("%w: %w: write google ads campaign schedule: stored google ads account id: %w",
			domain.ErrConnectionNotUsable, domain.ErrProviderConfigInvalid, verr))
	}
	if created != client.CustomerID() {
		return fmt.Errorf("write google ads campaign schedule: campaign %s was created under customer %s but the project's current connection resolves to customer %s: %w",
			campaignID, created, client.CustomerID(), domain.ErrCampaignAccountMismatch)
	}

	settings, err := client.GetCampaignSettings(ctx, campaignID)
	if err != nil {
		return fmt.Errorf("write google ads campaign schedule: read campaign: %w", err)
	}
	if settings == nil {
		return fmt.Errorf("%w: google-ads campaign %s", domain.ErrPlatformCampaignAbsent, campaignID)
	}
	if settings.Status == nil || strings.TrimSpace(*settings.Status) == "" {
		return googleAdsScheduleRefused("Google Ads did not report the campaign's status, so its dates cannot be changed safely",
			fmt.Errorf("campaign %s reported no status", campaignID), domain.ErrScheduleUnwritable)
	}
	if strings.EqualFold(strings.TrimSpace(*settings.Status), googleads.StatusRemoved) {
		return googleAdsScheduleRefused("the campaign is removed in Google Ads, so its dates cannot be changed",
			fmt.Errorf("campaign %s is REMOVED", campaignID), domain.ErrScheduleUnwritable)
	}

	tzName, err := client.GetCustomerTimeZone(ctx)
	if errors.Is(err, googleads.ErrCustomerTimeZoneNotReported) {
		return googleAdsScheduleRefused("Google Ads did not report the ad account's time zone, so which day is today for the campaign cannot be established",
			err, domain.ErrScheduleUnwritable)
	}
	if err != nil {
		return fmt.Errorf("write google ads campaign schedule: read account time zone: %w", err)
	}
	loc, err := time.LoadLocation(tzName)
	if err != nil {
		return googleAdsScheduleRefused("Google Ads reported an ad account time zone this service does not recognize, so which day is today for the campaign cannot be established",
			fmt.Errorf("time zone %q: %w", tzName, err), domain.ErrScheduleUnwritable)
	}
	if settings.StartDateTime == nil {
		return googleAdsScheduleRefused("Google Ads did not report the campaign's start, so its flight cannot be checked",
			fmt.Errorf("campaign %s reported no start_date_time", campaignID), domain.ErrScheduleUnwritable)
	}
	currentStart, ok := googleads.ParseCampaignDateTime(*settings.StartDateTime, loc)
	if !ok {
		return googleAdsScheduleRefused("Google Ads reported the campaign's start in a form this service cannot read",
			fmt.Errorf("campaign %s start_date_time unreadable", campaignID), domain.ErrScheduleUnwritable)
	}
	var currentEnd *time.Time
	if settings.EndDateTime != nil && strings.TrimSpace(*settings.EndDateTime) != "" {
		t, ok := googleads.ParseCampaignDateTime(*settings.EndDateTime, loc)
		if !ok {
			return googleAdsScheduleRefused("Google Ads reported the campaign's end in a form this service cannot read",
				fmt.Errorf("campaign %s end_date_time unreadable", campaignID), domain.ErrScheduleUnwritable)
		}
		currentEnd = &t
	}

	newEnd, _ := googleads.ParseCampaignDateTime(googleads.EndDateTime(change.EndDate), loc)
	startDateTime := ""
	effectiveStart := currentStart
	if change.StartDate != "" {
		newStart, _ := googleads.ParseCampaignDateTime(googleads.StartDateTime(change.StartDate), loc)
		if !newStart.Equal(currentStart) {
			startDateTime = googleads.StartDateTime(change.StartDate)
			effectiveStart = newStart
		}
	}

	if startDateTime == "" && currentEnd != nil && currentEnd.Equal(newEnd) {
		// Reconcile: Google already holds these dates; record them with no write.
		recordGoogleAdsDates(campaign, change)
		return nil
	}

	now := client.Now().In(loc)
	if err := googleAdsScheduleGuards(campaignID, now, currentStart, currentEnd, effectiveStart, newEnd, startDateTime != ""); err != nil {
		return err
	}

	if err := client.UpdateCampaignSchedule(ctx, campaignID, startDateTime, googleads.EndDateTime(change.EndDate)); err != nil {
		werr := fmt.Errorf("write google ads campaign schedule for campaign %s: %w", campaignID, err)
		switch {
		case googleads.IsOutcomeUnconfirmed(err):
			return &unconfirmedScheduleWriteError{err: werr}
		case errors.Is(err, googleads.ErrScheduleRefused):
			return googleAdsScheduleRefused("Google Ads refused the new dates for this campaign; nothing was changed", werr, domain.ErrScheduleRejected)
		}
		return werr
	}
	recordGoogleAdsDates(campaign, change)
	return nil
}

// googleAdsScheduleGuards applies the campaign-state and date rules of WriteSchedule, in order.
// now, the starts and the ends are all in the ad account's time zone. moveStart reports that the
// request changes the start, effectiveStart being the new one.
func googleAdsScheduleGuards(campaignID string, now, currentStart time.Time, currentEnd *time.Time, effectiveStart, newEnd time.Time, moveStart bool) error {
	if currentEnd != nil && !currentEnd.After(now) {
		return googleAdsScheduleRefused("the campaign has already ended; create a new campaign instead of extending an ended one",
			fmt.Errorf("campaign %s ended", campaignID), domain.ErrScheduleUnwritable)
	}
	if moveStart {
		if !currentStart.After(now) {
			return googleAdsScheduleRefused("the campaign has already started, so Google Ads does not allow its start date to change; send only the end date",
				fmt.Errorf("campaign %s started", campaignID), domain.ErrScheduleUnwritable)
		}
		today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
		if effectiveStart.Before(today) {
			return googleAdsScheduleRefused("the start date is already past in the ad account's time zone; choose today or a later day",
				errors.New("start in the past"), domain.ErrScheduleRejected)
		}
	}
	if !newEnd.After(now) {
		return googleAdsScheduleRefused("the end date is already past in the ad account's time zone; choose today or a later day",
			errors.New("end in the past"), domain.ErrScheduleRejected)
	}
	if newEnd.Before(effectiveStart) {
		return googleAdsScheduleRefused("the end date must not be before the campaign's start",
			errors.New("end before start"), domain.ErrScheduleRejected)
	}
	return nil
}

// recordGoogleAdsDates records confirmed dates on the row: end_date and the snapshot's endDate,
// and start_date and startDate when the request named a start.
func recordGoogleAdsDates(campaign *model.Campaign, change model.ScheduleChange) {
	campaign.EndDate = parseCampaignDate(change.EndDate)
	if raw, ok := snapshotWithField(campaign.ConfigSnapshot, "endDate", change.EndDate); ok {
		campaign.ConfigSnapshot = raw
	}
	if change.StartDate == "" {
		return
	}
	campaign.StartDate = parseCampaignDate(change.StartDate)
	if raw, ok := snapshotWithField(campaign.ConfigSnapshot, "startDate", change.StartDate); ok {
		campaign.ConfigSnapshot = raw
	}
}
