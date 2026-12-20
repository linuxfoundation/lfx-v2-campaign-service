// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// linkedinScheduleUpdateEnabled reports whether this deployment opted in to the end-date update
// lever (#873). Read per call so it flips without a rebuild. Off by default: no runSchedule
// PARTIAL_UPDATE has been sent to a live LinkedIn account.
func linkedinScheduleUpdateEnabled() bool {
	return os.Getenv(constants.EnvLinkedInAdsScheduleUpdateEnabled) == "true"
}

// scheduleRefusalError marks an end-date update refused with the campaign unchanged. err wraps
// domain.ErrScheduleRejected (the request: 400) or domain.ErrScheduleUnwritable (the campaign:
// 409); reason is a service-authored sentence, never upstream text.
type scheduleRefusalError struct {
	reason string
	err    error
}

func (e *scheduleRefusalError) Error() string { return e.err.Error() }
func (e *scheduleRefusalError) Unwrap() error { return e.err }

// ScheduleRefusalReason returns the client-safe explanation of the refusal.
func (e *scheduleRefusalError) ScheduleRefusalReason() string { return e.reason }

func scheduleRefused(reason string, cause, sentinel error) error {
	return &scheduleRefusalError{reason: reason, err: fmt.Errorf("write linkedin campaign schedule: %w: %w", cause, sentinel)}
}

// unconfirmedScheduleWriteError marks an end-date write whose outcome is unknowable: the
// PARTIAL_UPDATE was sent and may have applied. The service answers 503 "verify before retrying".
type unconfirmedScheduleWriteError struct{ err error }

func (e *unconfirmedScheduleWriteError) Error() string {
	return "schedule write outcome is unconfirmed (it may have been applied): " + e.err.Error()
}
func (e *unconfirmedScheduleWriteError) Unwrap() error     { return e.err }
func (e *unconfirmedScheduleWriteError) Unconfirmed() bool { return true }

// errLinkedInScheduleUpdateDisabled is the 400 sentence while the gate is off.
var errLinkedInScheduleUpdateDisabled = fmt.Sprintf("LinkedIn end-date updates are disabled on this deployment (%s is not \"true\"); ask an operator to set it, or change the end date in LinkedIn Campaign Manager",
	constants.EnvLinkedInAdsScheduleUpdateEnabled)

// WriteSchedule implements service.ScheduleWriter for LinkedIn (#873, brief row L20): it moves the
// campaign's end date, widening its campaign group first when the group ends earlier, after the
// same identity guards as the bid and targeting levers. The rules for which campaigns and dates are
// accepted, and their LinkedIn sources, are linkedin.PrepareScheduleUpdate's.
//
// ADOPTED ROWS ARE REFUSED, as by the bid and targeting levers: adoption verified identity, and the
// campaign group of a campaign this service did not create is not one it should widen.
//
// NOTHING IS MUTATED UNTIL EVERY GUARD HAS PASSED. The campaign write is sent ONCE; a group widening
// before it only ever makes the group end later. On success campaign.EndDate and the snapshot's
// endDate record the new end (the service persists them).
func (d *LinkedInDispatcher) WriteSchedule(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, change model.ScheduleChange) error {
	if !linkedinScheduleUpdateEnabled() {
		return scheduleRefused(errLinkedInScheduleUpdateDisabled, errors.New("deployment gate off"), domain.ErrScheduleRejected)
	}
	created := linkedInCreationAccountID(campaign)
	if created == "" {
		return fmt.Errorf("write linkedin campaign schedule: campaign %s does not record which ad account it was created under, so its id cannot be resolved against any account: %w",
			campaign.PlatformCampaignID, errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch))
	}
	if linkedInAdopted(campaign) {
		return scheduleRefused("this campaign was adopted; its end date and campaign group are changed in LinkedIn Campaign Manager",
			fmt.Errorf("campaign %s was ADOPTED", campaign.PlatformCampaignID), domain.ErrScheduleUnwritable)
	}
	// VERBATIM, never trimmed (see WriteBid).
	campaignID := campaign.PlatformCampaignID
	if err := linkedin.ValidateCampaignID(campaignID); err != nil {
		return fmt.Errorf("write linkedin campaign schedule: the campaign row's platform campaign id cannot address a linkedin request: %w: %w", err, domain.ErrScheduleUnwritable)
	}
	// THE REQUEST's shape, refused before any call (400). Past and start are checked against the
	// campaign below.
	if err := linkedin.ValidateScheduleEndDate(change.EndDate); err != nil {
		reason, _ := linkedin.ScheduleUpdateReason(err)
		return scheduleRefused(reason, err, domain.ErrScheduleRejected)
	}

	res, creds, err := d.resolveLinkedInCredentials(ctx, projectID, platform, d.creds.existingResolver(created))
	if err != nil {
		return err
	}
	accountID := strings.TrimSpace(res.accountID)
	if !linkedin.ValidAccountID(accountID) {
		return linkedinAccountIDUnusable(res, projectID, "write linkedin campaign schedule")
	}
	if err := verifyLinkedInAccountMatch("write linkedin campaign schedule", campaign, accountID); err != nil {
		return err
	}
	client := d.cachedLinkedInClient(projectID, platform, res, creds, accountID)

	current, err := client.GetCampaignSettings(ctx, campaignID)
	if err != nil {
		rerr := fmt.Errorf("write linkedin campaign schedule: read campaign: %w", err)
		if linkedinConnectionDefect(err) {
			return res.systemScoped(linkedinExpiry(rerr))
		}
		return rerr
	}
	if current == nil {
		return fmt.Errorf("%w: linkedin campaign %s", domain.ErrPlatformCampaignAbsent, campaignID)
	}
	if current.AccountID == "" {
		return scheduleRefused("LinkedIn did not report the campaign's ad account, so it cannot be established that it is this connection's; change the end date in LinkedIn Campaign Manager",
			fmt.Errorf("campaign %s reported no account", campaignID), domain.ErrScheduleUnwritable)
	}
	if current.AccountID != accountID {
		return fmt.Errorf("write linkedin campaign schedule: campaign %s is reported under ad account %s, not the connection's account %s: %w",
			campaignID, current.AccountID, accountID, domain.ErrCampaignAccountMismatch)
	}

	if _, err := client.UpdateCampaignEndDate(ctx, current, change.EndDate); err != nil {
		werr := fmt.Errorf("write linkedin campaign schedule for campaign %s: %w", campaignID, err)
		switch {
		case errors.Is(err, linkedin.ErrScheduleGroupNotCovered):
			// The campaign was not written; a widened group changes no campaign that has its own
			// end. Never unconfirmed, so the generic 503 "the campaign was not modified" is true.
			if linkedinConnectionDefect(err) {
				return res.systemScoped(linkedinExpiry(werr))
			}
			return werr
		case linkedin.IsOutcomeUnconfirmed(err):
			return &unconfirmedScheduleWriteError{err: werr}
		case errors.Is(err, linkedin.ErrScheduleUnwritable):
			reason, _ := linkedin.ScheduleUpdateReason(err)
			return scheduleRefused(reason, werr, domain.ErrScheduleUnwritable)
		case errors.Is(err, linkedin.ErrScheduleInvalid), errors.Is(err, linkedin.ErrScheduleUpdateRefused):
			reason, _ := linkedin.ScheduleUpdateReason(err)
			return scheduleRefused(reason, werr, domain.ErrScheduleRejected)
		case linkedinConnectionDefect(err):
			return res.systemScoped(linkedinExpiry(werr))
		}
		return werr
	}

	// Confirmed (or already so on LinkedIn): record the new end on the row.
	campaign.EndDate = parseCampaignDate(change.EndDate)
	if raw, ok := snapshotWithEndDate(campaign.ConfigSnapshot, change.EndDate); ok {
		campaign.ConfigSnapshot = raw
	}
	return nil
}

// snapshotWithEndDate returns the row's config_snapshot with endDate replaced, every other
// key kept. A snapshot that is missing or not an object (a caller may have replaced it) is left
// alone: the end_date column records the change either way.
func snapshotWithEndDate(raw json.RawMessage, endDate string) (json.RawMessage, bool) {
	return snapshotWithField(raw, "endDate", endDate)
}

// snapshotWithField is snapshotWithEndDate for any one string key (Google Ads also moves startDate).
func snapshotWithField(raw json.RawMessage, key, value string) (json.RawMessage, bool) {
	var fields map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &fields) != nil || fields == nil {
		return nil, false
	}
	v, err := json.Marshal(value)
	if err != nil {
		return nil, false
	}
	fields[key] = v
	out, err := json.Marshal(fields)
	if err != nil {
		return nil, false
	}
	return out, true
}
