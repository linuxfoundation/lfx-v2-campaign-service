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

// WriteSchedule implements service.ScheduleWriter for Meta (#979): it moves the end_time of the ONE
// ad set this service created for the campaign to 23:59:59 UTC of change.EndDate, as at create.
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
// ONE POST, end_time only, never retried in-call. Meta's minimum budget for the longer flight
// depends on the account, and the create does not check it either, so Meta decides: its definite
// refusal is a 400 with nothing changed. An unconfirmed outcome is a 503.
func (d *MetaDispatcher) WriteSchedule(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, change model.ScheduleChange) error {
	if !metaScheduleUpdateEnabled() {
		return metaScheduleRefused(errMetaScheduleUpdateDisabled, errors.New("deployment gate off"), domain.ErrScheduleRejected)
	}
	created := metaCreationAccountID(campaign)
	if created == "" {
		return fmt.Errorf("write meta campaign schedule: campaign %s does not record which ad account it was created under, so its ad set cannot be resolved against any account: %w",
			campaign.PlatformCampaignID, errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch))
	}
	adSetID := strings.TrimSpace(metaAdSetID(campaign))
	if adSetID == "" {
		return metaScheduleRefused("this campaign records no ad set created here (it was adopted or never fully created); change its end date in Meta Ads Manager",
			fmt.Errorf("campaign %s records no ad set", campaign.PlatformCampaignID), domain.ErrScheduleUnwritable)
	}
	if err := meta.ValidateAdSetID(adSetID); err != nil {
		return metaScheduleRefused("the ad set id recorded for this campaign cannot be used to address Meta; change its end date in Meta Ads Manager",
			err, domain.ErrScheduleUnwritable)
	}
	newEnd, err := meta.AdSetEndTime(change.EndDate)
	if err != nil {
		return metaScheduleRefused("end_date must be a calendar date, YYYY-MM-DD", err, domain.ErrScheduleRejected)
	}

	res, creds, err := d.resolveMetaCredentials(ctx, projectID, platform, d.creds.existingResolver(created))
	if err != nil {
		return err
	}
	accountID, err := requireMetaAccountID(res, projectID)
	if err != nil {
		return fmt.Errorf("write meta campaign schedule: %w", err)
	}
	// Shape before any request: verifyMetaAccountMatch reads a malformed current id as "unknown" and
	// proceeds (see WriteBid).
	if verr := meta.ValidateAccountID(accountID); verr != nil {
		return res.systemScoped(fmt.Errorf("%w: %w: write meta campaign schedule: the connection's ad account id cannot address a meta request: %w",
			domain.ErrConnectionNotUsable, domain.ErrProviderConfigInvalid, verr))
	}
	if err := verifyMetaAccountMatch("write meta campaign schedule", campaign, accountID); err != nil {
		return err
	}
	client := d.cachedMetaClient(projectID, platform, res, creds)

	settings, err := client.GetCampaignSettings(ctx, campaign.PlatformCampaignID, adSetID)
	if err != nil {
		if errors.Is(err, meta.ErrAdSetNotInCampaign) {
			return metaScheduleRefused("the ad set recorded for this campaign is not reported under it on Meta; change the end date in Meta Ads Manager",
				err, domain.ErrScheduleUnwritable)
		}
		return fmt.Errorf("write meta campaign schedule: read campaign: %w", err)
	}
	if settings.AccountID != created {
		return fmt.Errorf("write meta campaign schedule: campaign %s is reported under ad account %s, not the account %s it was created under: %w",
			campaign.PlatformCampaignID, settings.AccountID, created, domain.ErrCampaignAccountMismatch)
	}
	if settings.AdSet == nil {
		return metaScheduleRefused("Meta does not report the ad set recorded for this campaign, so there is no end date to change",
			fmt.Errorf("ad set %s not reported", adSetID), domain.ErrScheduleUnwritable)
	}
	currentEnd, err := metaAdSetEnd(settings.AdSet)
	if err != nil {
		return err
	}
	if currentEnd != nil && currentEnd.Equal(newEnd) {
		// Reconcile: Meta already holds this end; record it with no write.
		recordMetaEndDate(campaign, change.EndDate)
		return nil
	}
	if err := metaScheduleGuards(settings, settingsNow(d.settingsNow), currentEnd, newEnd); err != nil {
		return err
	}

	if err := client.UpdateAdSetEndDate(ctx, adSetID, change.EndDate); err != nil {
		werr := fmt.Errorf("write meta campaign schedule for campaign %s: %w", campaign.PlatformCampaignID, err)
		switch {
		case meta.ClassifyAdSetWrite(err) == meta.AdSetWriteUnconfirmed:
			return &unconfirmedScheduleWriteError{err: werr}
		case errors.Is(err, meta.ErrScheduleRefused):
			return metaScheduleRefused("Meta refused the new end date for this ad set (for example, a lifetime budget too small for the longer flight); nothing was changed", werr, domain.ErrScheduleRejected)
		}
		return werr
	}
	recordMetaEndDate(campaign, change.EndDate)
	return nil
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
	// BOTH statuses: an ad set can be archived or deleted under a campaign that is neither.
	for _, o := range []struct {
		what   string
		status *string
	}{{"campaign", settings.Status}, {"ad set", settings.AdSet.Status}} {
		status := ""
		if o.status != nil {
			status = strings.ToUpper(strings.TrimSpace(*o.status))
		}
		switch status {
		case "":
			return metaScheduleRefused("Meta did not report the "+o.what+"'s status, so its end date cannot be changed safely",
				fmt.Errorf("campaign %s: %s reported no status", settings.CampaignID, o.what), domain.ErrScheduleUnwritable)
		case "DELETED", "ARCHIVED":
			return metaScheduleRefused("the "+o.what+" is deleted or archived on Meta, so its end date cannot be changed",
				fmt.Errorf("campaign %s: %s is %s", settings.CampaignID, o.what, status), domain.ErrScheduleUnwritable)
		}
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
