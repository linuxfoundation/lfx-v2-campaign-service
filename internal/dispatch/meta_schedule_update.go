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
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// metaScheduleUpdateEnabled reports whether this deployment opted in to the Meta end-date lever
// (#979). Read per call so it flips without a rebuild. Off by default: no end_time update has been
// sent to a live Meta ad account.
func metaScheduleUpdateEnabled() bool {
	return os.Getenv(constants.EnvMetaScheduleUpdateEnabled) == "true"
}

// errMetaScheduleUpdateDisabled is the 400 sentence while the gate is off.
var errMetaScheduleUpdateDisabled = fmt.Sprintf("Meta end-date updates are disabled on this deployment (%s is not \"true\"); ask an operator to set it",
	constants.EnvMetaScheduleUpdateEnabled)

// metaScheduleRefused is scheduleRefused for Meta: reason is a service-authored sentence; sentinel
// is domain.ErrScheduleRejected (400) or domain.ErrScheduleUnwritable (409).
func metaScheduleRefused(reason string, cause, sentinel error) error {
	return &scheduleRefusalError{reason: reason, err: fmt.Errorf("write meta campaign schedule: %w: %w", cause, sentinel)}
}

// WriteSchedule implements service.ScheduleWriter for Meta (#979): it moves the end_time of every
// ad set this service created for the campaign (one, or several since #1161) to 23:59:59 UTC of
// change.EndDate, as at create.
//
// WHERE THE FLIGHT LIVES. The create writes start_time and end_time on the AD SET, never on the
// campaign, so the ad set the row recorded (metaAdSetID) is the object written. A row without one
// (an ADOPTED campaign) is refused rather than resolved by listing ad sets, as WriteBudget and
// WriteBid do. An ad set added in Ads Manager is not touched.
//
// GUARDS, all before the write (409 unless noted):
//
//   - the gate (400), the row's creating account, a recorded and addressable ad set, a calendar date (400);
//   - the connection resolves to the creating account, and Meta reports the campaign under it;
//   - the ad set exists and belongs to this campaign;
//   - the campaign's status and the ad set's own reported and not DELETED or ARCHIVED; the ad set's
//     start and end readable, and not already ended;
//   - the new end not past and after the start (400).
//
// An end the ad set already has is recorded without a write and without the state rules, so a
// retry after a confirmed change whose row update failed reconciles.
//
// SEVERAL AD SETS (#1163): all are read and checked before the first write. One that Meta reports DELETED
// or ARCHIVED is left out, because it cannot run again; when all are, 409. One that already has the end is
// not written, and the first failed write stops the change. Unless no ad set has the new end, it is a
// partialScheduleError (503) naming each ad set's state, and the row keeps the old end; sending the same
// end again finishes it, except after Meta's definite refusal, whose cause has to be fixed first.
//
// ONE POST per ad set, end_time only, never retried in-call. Meta's minimum budget for the longer flight
// depends on the account, and the create does not check it either, so Meta decides: its definite
// refusal is a 400 with nothing changed. An unconfirmed outcome is a 503.
func (d *MetaDispatcher) WriteSchedule(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, change model.ScheduleChange) error {
	if !metaScheduleUpdateEnabled() {
		return metaScheduleRefused(errMetaScheduleUpdateDisabled, errors.New("deployment gate off"), domain.ErrScheduleRejected)
	}
	newEnd, err := meta.AdSetEndTime(change.EndDate)
	if err != nil {
		return metaScheduleRefused("end_date must be a calendar date, YYYY-MM-DD", err, domain.ErrScheduleRejected)
	}
	targets, err := d.openMetaAdSets(ctx, projectID, platform, campaign, metaAdSetEdit{
		op: "write meta campaign schedule", what: "end date", every: true,
		refuse: func(reason string, cause error) error {
			return metaScheduleRefused(reason, cause, domain.ErrScheduleUnwritable)
		},
	})
	if err != nil {
		return err
	}
	several := len(targets) > 1
	if several {
		// Refused even when they all have the end already: none of them can run to it.
		if targets = metaOpenAdSets(targets); len(targets) == 0 {
			return metaScheduleRefused("every ad set of this campaign is deleted or archived on Meta, so its end date cannot be changed",
				fmt.Errorf("campaign %s has no open ad set", campaign.PlatformCampaignID), domain.ErrScheduleUnwritable)
		}
	}
	nameAdSet := func(t *metaAdSetTarget, err error) error {
		var refusal *scheduleRefusalError
		if several && errors.As(err, &refusal) {
			return &scheduleRefusalError{reason: "ad set " + t.adSetID + ": " + refusal.reason, err: refusal.err}
		}
		return err
	}
	var done []string
	var due []*metaAdSetTarget
	for _, t := range targets {
		held, err := checkMetaAdSetEnd(t.settings, settingsNow(d.settingsNow), newEnd)
		if err != nil {
			return nameAdSet(t, err)
		}
		if held {
			done = append(done, t.adSetID)
			continue
		}
		due = append(due, t)
	}

	// Nothing due is a reconcile: Meta already holds this end, so it is recorded with no write.
	for i, t := range due {
		err := t.client.UpdateAdSetEndDate(ctx, t.adSetID, change.EndDate)
		if err == nil {
			done = append(done, t.adSetID)
			continue
		}
		werr := fmt.Errorf("write meta campaign schedule for campaign %s (ad set %s): %w", campaign.PlatformCampaignID, t.adSetID, err)
		unconfirmed := meta.ClassifyAdSetWrite(err) == meta.AdSetWriteUnconfirmed
		switch {
		case several && (len(done) > 0 || unconfirmed):
			var left []string
			for _, l := range due[i+1:] {
				left = append(left, l.adSetID)
			}
			return metaPartialSchedule(done, t.adSetID, left, unconfirmed, werr)
		case unconfirmed:
			return &unconfirmedScheduleWriteError{err: werr}
		case errors.Is(err, meta.ErrScheduleRefused):
			return nameAdSet(t, metaScheduleRefused("Meta refused the new end date for this ad set (for example, a lifetime budget too small for the longer flight); nothing was changed", werr, domain.ErrScheduleRejected))
		}
		return werr
	}
	recordMetaEndDate(campaign, change.EndDate)
	return nil
}

// metaOpenAdSets returns the ad sets Meta does not report DELETED or ARCHIVED.
func metaOpenAdSets(targets []*metaAdSetTarget) []*metaAdSetTarget {
	var open []*metaAdSetTarget
	for _, t := range targets {
		if s := t.settings.AdSet.Status; s != nil && metaGone(*s) {
			continue
		}
		open = append(open, t)
	}
	return open
}

// metaGone reports a status Meta gives an object that can no longer run.
func metaGone(status string) bool {
	status = strings.ToUpper(strings.TrimSpace(status))
	return status == "DELETED" || status == "ARCHIVED"
}

// checkMetaAdSetEnd reports whether the ad set already has newEnd, and otherwise applies the guards.
func checkMetaAdSetEnd(settings *meta.CampaignSettings, now, newEnd time.Time) (held bool, err error) {
	currentEnd, err := metaAdSetEnd(settings.AdSet)
	if err != nil {
		return false, err
	}
	if currentEnd != nil && currentEnd.Equal(newEnd) {
		return true, nil
	}
	return false, metaScheduleGuards(settings, now, currentEnd, newEnd)
}

// metaAdSetEnd reads an ad set's reported end. nil means the ad set runs with no end: Graph omits
// end_time, or reports it empty or as the epoch (its create documents end_time 0 as "no end"). A
// value that is present but unreadable is refused: "no end" and "an end we cannot read" are not
// the same fact.
func metaAdSetEnd(as *meta.AdSetSettings) (*time.Time, error) {
	if as.EndTime == nil || strings.TrimSpace(*as.EndTime) == "" {
		return nil, nil
	}
	t := parseSettingsTimestamp(as.EndTime, metaGraphTimeLayout, time.RFC3339)
	if t == nil {
		return nil, metaScheduleRefused("Meta reported the ad set's end in a form this service cannot read",
			fmt.Errorf("ad set %s end_time unreadable", as.ID), domain.ErrScheduleUnwritable)
	}
	if t.Unix() == 0 {
		return nil, nil
	}
	return t, nil
}

// metaScheduleGuards applies the campaign-state and date rules of WriteSchedule, in order.
func metaScheduleGuards(settings *meta.CampaignSettings, now time.Time, currentEnd *time.Time, newEnd time.Time) error {
	if reason, cause := metaClosedStatus(settings, "end date"); reason != "" {
		return metaScheduleRefused(reason, cause, domain.ErrScheduleUnwritable)
	}
	start := parseSettingsTimestamp(settings.AdSet.StartTime, metaGraphTimeLayout, time.RFC3339)
	if start == nil {
		return metaScheduleRefused("Meta did not report the ad set's start in a readable form, so its flight cannot be checked",
			fmt.Errorf("ad set %s start_time absent or unreadable", settings.AdSet.ID), domain.ErrScheduleUnwritable)
	}
	if currentEnd != nil && !currentEnd.After(now) {
		return metaScheduleRefused("the campaign has already ended; create a new campaign instead of extending an ended one",
			fmt.Errorf("campaign %s ended", settings.CampaignID), domain.ErrScheduleUnwritable)
	}
	if !newEnd.After(now) {
		return metaScheduleRefused("the end date is already past (UTC); choose today or a later day",
			errors.New("end in the past"), domain.ErrScheduleRejected)
	}
	if !newEnd.After(*start) {
		return metaScheduleRefused("the end date must not be before the campaign's start",
			errors.New("end not after start"), domain.ErrScheduleRejected)
	}
	return nil
}

// recordMetaEndDate records a confirmed end on the row: end_date and the snapshot's endDate.
func recordMetaEndDate(campaign *model.Campaign, endDate string) {
	campaign.EndDate = parseCampaignDate(endDate)
	if raw, ok := snapshotWithEndDate(campaign.ConfigSnapshot, endDate); ok {
		campaign.ConfigSnapshot = raw
	}
}
