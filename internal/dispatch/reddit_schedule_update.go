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
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// redditScheduleUpdateEnabled reports whether this deployment opted in to the Reddit end-date
// update lever (#903). Read per call so it flips without a rebuild. Off by default: no end_time
// PATCH has been sent to a live Reddit account.
func redditScheduleUpdateEnabled() bool {
	return os.Getenv(constants.EnvRedditScheduleUpdateEnabled) == "true"
}

// errRedditScheduleUpdateDisabled is the 400 sentence while the gate is off.
var errRedditScheduleUpdateDisabled = fmt.Sprintf("Reddit end-date updates are disabled on this deployment (%s is not \"true\"); ask an operator to set it, or change the end date in Reddit Ads Manager",
	constants.EnvRedditScheduleUpdateEnabled)

// redditScheduleRefused is scheduleRefused for Reddit: reason is a service-authored sentence;
// sentinel is domain.ErrScheduleRejected (400) or domain.ErrScheduleUnwritable (409).
func redditScheduleRefused(reason string, cause, sentinel error) error {
	return &scheduleRefusalError{reason: reason, err: fmt.Errorf("write reddit campaign schedule: %w: %w", cause, sentinel)}
}

// redditScheduleEntity is one entity the end-date lever moves: the campaign, or a recorded ad group.
type redditScheduleEntity struct {
	adGroup bool
	id      string
	// atEnd reports that Reddit already holds the requested end for it, so it is not written.
	atEnd bool
}

// WriteSchedule implements service.ScheduleWriter for Reddit (#903): it moves the end_time of the
// campaign AND of every ad group the create path recorded (CreateCampaign sends the same end on
// each; an ad group keeps its own, so moving the campaign alone would not move the flight). The
// end_time sent is 00:00 UTC of end_date, exactly as at create.
//
// GUARDS, all before any write (409 unless noted):
//
//   - the gate (400), the row's creating account, at least one recorded ad group (an ADOPTED row
//     records none), ids that can address a path, a calendar end_date (400);
//   - the campaign read: in the connection's account, configured_status ACTIVE or PAUSED (ARCHIVED,
//     DELETED, blank or unrecognised is refused), start and is_campaign_budget_optimization
//     reported, CBO on, not already ended;
//   - each ad group read: present, in the account, reported under THIS campaign;
//   - the new end in the future and after the campaign's start (400);
//   - a LIFETIME_SPEND budget the LONGER flight would put under Reddit's $5-a-day floor (400,
//     budget_floor.go, measured start_time to end_time as at create); a shorter flight is never
//     held to it. For a LONGER flight, a goal_type that is unreported or neither LIFETIME_SPEND
//     nor DAILY_SPEND, or a lifetime goal_value that is unreported or not positive, is a 409.
//
// An end every entity already has is recorded without a write and without the status, ended and
// date rules, so a retry after a confirmed change whose row update failed reconciles.
//
// ORDER. A later end is written to the campaign first, then each ad group; an earlier end to each
// ad group first, then the campaign — so at every step each ad group's end is within its
// campaign's. Entities already at the requested end are skipped, so a retry after a partial
// write resumes. Each PATCH is end_time only.
//
// OUTCOME. A failure on the FIRST write is classified (unconfirmed 503, Reddit's definite refusal
// 400, otherwise unchanged); any failure after a write has been applied is UNCONFIRMED (503,
// partially applied): the caller must verify before retrying. On success campaign.EndDate and the
// snapshot's endDate record the new end (the service persists them).
func (d *RedditDispatcher) WriteSchedule(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, change model.ScheduleChange) error {
	if !redditScheduleUpdateEnabled() {
		return redditScheduleRefused(errRedditScheduleUpdateDisabled, errors.New("deployment gate off"), domain.ErrScheduleRejected)
	}
	created := redditCreationAccountID(campaign)
	if created == "" {
		return fmt.Errorf("write reddit campaign schedule: campaign %s does not record which ad account it was created under, so its id cannot be resolved against any account: %w",
			campaign.PlatformCampaignID, errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch))
	}
	adGroups := redditAdGroups(campaign)
	if len(adGroups) == 0 {
		return redditScheduleRefused("this campaign records no ad group created by this service (it was adopted, or never fully provisioned), so its ad groups' end dates cannot be moved with it; change the end date in Reddit Ads Manager",
			fmt.Errorf("campaign %s records no ad group", campaign.PlatformCampaignID), domain.ErrScheduleUnwritable)
	}
	campaignID := strings.TrimSpace(campaign.PlatformCampaignID)
	if err := reddit.ValidateCampaignID(campaignID); err != nil {
		return fmt.Errorf("write reddit campaign schedule: the campaign row's platform campaign id cannot address a reddit request: %w: %w", err, domain.ErrScheduleUnwritable)
	}
	for _, g := range adGroups {
		if err := reddit.CheckAdGroupID(g.ID); err != nil {
			return fmt.Errorf("write reddit campaign schedule: the campaign row's recorded ad group id cannot address a reddit request: %w: %w", err, domain.ErrScheduleUnwritable)
		}
	}
	newEnd, _, err := reddit.ScheduleEndTime(change.EndDate)
	if err != nil {
		return redditScheduleRefused("end_date must be a calendar date, YYYY-MM-DD", err, domain.ErrScheduleRejected)
	}

	client, res, err := d.resolveRedditClientWithCreds(ctx, projectID, platform, d.creds.existingResolver(created))
	if err != nil {
		return err
	}
	if err := verifyRedditAccountMatch("write reddit campaign schedule", campaign, client); err != nil {
		return err
	}

	current, err := client.GetCampaignSettings(ctx, campaignID)
	if err != nil {
		if errors.Is(err, reddit.ErrInvalidAccountID) {
			return res.systemScoped(fmt.Errorf("%w: %w: write reddit campaign schedule: the connection's ad account id cannot address a reddit request: %w",
				domain.ErrConnectionNotUsable, domain.ErrProviderConfigInvalid, err))
		}
		if mismatch := redditForeignAccount(err); mismatch != nil {
			return fmt.Errorf("write reddit campaign schedule: campaign %s is reported under ad account %s, not the connection's account %s: %w",
				campaignID, mismatch.Reported, client.AccountID(), domain.ErrCampaignAccountMismatch)
		}
		return fmt.Errorf("write reddit campaign schedule: read campaign: %w", err)
	}
	if current == nil {
		return fmt.Errorf("%w: reddit campaign %s", domain.ErrPlatformCampaignAbsent, campaignID)
	}

	var campaignEnd *time.Time
	if current.EndTime != nil && strings.TrimSpace(*current.EndTime) != "" {
		t, ok := reddit.ParseTimestamp(*current.EndTime)
		if !ok {
			return redditScheduleRefused("Reddit reported the campaign's end time in a form this service cannot read; change the end date in Reddit Ads Manager",
				fmt.Errorf("campaign %s end_time unreadable", campaignID), domain.ErrScheduleUnwritable)
		}
		campaignEnd = &t
	}

	entities := make([]redditScheduleEntity, 0, len(adGroups))
	for _, g := range adGroups {
		id := strings.TrimSpace(g.ID)
		sched, gerr := client.GetAdGroupSchedule(ctx, id)
		if gerr != nil {
			if mismatch := redditForeignAccount(gerr); mismatch != nil {
				return redditScheduleRefused("one of the campaign's ad groups is reported under another ad account; change the end date in Reddit Ads Manager",
					fmt.Errorf("ad group %s is reported under ad account %s: %w", id, mismatch.Reported, gerr), domain.ErrScheduleUnwritable)
			}
			return fmt.Errorf("write reddit campaign schedule: read ad group %s: %w", id, gerr)
		}
		if sched == nil {
			return redditScheduleRefused("Reddit no longer holds one of the ad groups this service created for the campaign (it may have been deleted upstream); change the end date in Reddit Ads Manager",
				fmt.Errorf("ad group %s absent", id), domain.ErrScheduleUnwritable)
		}
		if sched.CampaignID != campaignID {
			return redditScheduleRefused("one of the recorded ad groups is not reported under this campaign, so it cannot be established that it is this campaign's; change the end date in Reddit Ads Manager",
				fmt.Errorf("ad group %s reported under campaign %q, not %s", id, sched.CampaignID, campaignID), domain.ErrScheduleUnwritable)
		}
		atEnd := false
		if sched.EndTime != nil {
			if t, ok := reddit.ParseTimestamp(*sched.EndTime); ok && t.Equal(newEnd) {
				atEnd = true
			}
		}
		entities = append(entities, redditScheduleEntity{adGroup: true, id: id, atEnd: atEnd})
	}
	campaignEntity := redditScheduleEntity{id: campaignID, atEnd: campaignEnd != nil && campaignEnd.Equal(newEnd)}

	allAtEnd := campaignEntity.atEnd
	for _, e := range entities {
		allAtEnd = allAtEnd && e.atEnd
	}
	if allAtEnd {
		// Reconcile: Reddit already holds this end everywhere; record it with no write.
		recordRedditEndDate(campaign, change.EndDate)
		return nil
	}

	if err := redditScheduleGuards(current, campaignID, campaignEnd, newEnd, client.Now()); err != nil {
		return err
	}

	// A later end goes to the campaign first; an earlier one (or a first end) to the ad groups first.
	order := append([]redditScheduleEntity{campaignEntity}, entities...)
	if campaignEnd == nil || !newEnd.After(*campaignEnd) {
		order = append(append(make([]redditScheduleEntity, 0, len(entities)+1), entities...), campaignEntity)
	}
	applied := 0
	for _, e := range order {
		if e.atEnd {
			continue
		}
		var werr error
		if e.adGroup {
			werr = client.UpdateAdGroupEndTime(ctx, e.id, newEnd)
		} else {
			werr = client.UpdateCampaignEndTime(ctx, e.id, newEnd)
		}
		if werr == nil {
			applied++
			continue
		}
		what := "campaign"
		if e.adGroup {
			what = "ad group"
		}
		werr = fmt.Errorf("write reddit campaign schedule for %s %s: %w", what, e.id, werr)
		switch {
		case applied > 0:
			return &unconfirmedScheduleWriteError{err: fmt.Errorf("%d of the campaign's end-date writes were applied before this one failed (partially applied): %w", applied, werr)}
		case reddit.IsOutcomeUnconfirmed(werr):
			return &unconfirmedScheduleWriteError{err: werr}
		case redditForeignAccount(werr) != nil:
			return redditScheduleRefused("one of the campaign's entities is reported under another ad account; change the end date in Reddit Ads Manager", werr, domain.ErrScheduleUnwritable)
		case errors.Is(werr, reddit.ErrScheduleRefused):
			return redditScheduleRefused("Reddit refused the end date for this campaign; nothing was changed", werr, domain.ErrScheduleRejected)
		}
		return werr
	}

	recordRedditEndDate(campaign, change.EndDate)
	return nil
}

// redditScheduleGuards applies the campaign-state and date rules of WriteSchedule, in order.
func redditScheduleGuards(current *reddit.CampaignSettings, campaignID string, campaignEnd *time.Time, newEnd, now time.Time) error {
	if current.ConfiguredStatus == nil {
		return redditScheduleRefused("Reddit did not report the campaign's status; change the end date in Reddit Ads Manager",
			fmt.Errorf("campaign %s reported no configured_status", campaignID), domain.ErrScheduleUnwritable)
	}
	// Closed, as the campaign lookup's status switch is (#910): only ACTIVE and PAUSED are
	// writable; ARCHIVED and DELETED are refused with their own sentence, and a blank or
	// unrecognised status is refused too, because whether the campaign is live cannot be
	// established. An end Reddit already holds everywhere reconciled above, before this rule.
	switch *current.ConfiguredStatus {
	case reddit.StatusActive, reddit.StatusPaused:
	case reddit.StatusArchived, reddit.StatusDeleted:
		return redditScheduleRefused("the campaign is archived or deleted on Reddit, so its end date cannot be changed",
			fmt.Errorf("campaign %s is %s", campaignID, *current.ConfiguredStatus), domain.ErrScheduleUnwritable)
	default:
		return redditScheduleRefused("Reddit reported a campaign status this service does not recognise, so whether the campaign is live cannot be established; change the end date in Reddit Ads Manager",
			fmt.Errorf("campaign %s reported configured_status %q", campaignID, *current.ConfiguredStatus), domain.ErrScheduleUnwritable)
	}
	if campaignEnd != nil && !campaignEnd.After(now) {
		return redditScheduleRefused("the campaign has already ended; create a new campaign instead of extending an ended one",
			fmt.Errorf("campaign %s ended", campaignID), domain.ErrScheduleUnwritable)
	}
	if !newEnd.After(now) {
		return redditScheduleRefused("the end date is already past; Reddit ends a campaign at 00:00 UTC of its end date, so choose a later day",
			errors.New("end in the past"), domain.ErrScheduleRejected)
	}
	// Before the start check: a create with ad-group budgets sends the campaign no start_time
	// (#1173), so this is the reason that holds for it.
	if current.CampaignBudgetOptimization == nil || !*current.CampaignBudgetOptimization {
		return redditScheduleRefused("the campaign's budget is not held on the campaign (campaign budget optimization is off or unreported), so the daily minimum for a longer flight cannot be checked; change the end date in Reddit Ads Manager",
			fmt.Errorf("campaign %s CBO not on", campaignID), domain.ErrScheduleUnwritable)
	}
	if current.StartTime == nil {
		return redditScheduleRefused("Reddit did not report the campaign's start; change the end date in Reddit Ads Manager",
			fmt.Errorf("campaign %s reported no start_time", campaignID), domain.ErrScheduleUnwritable)
	}
	start, ok := reddit.ParseTimestamp(*current.StartTime)
	if !ok {
		return redditScheduleRefused("Reddit reported the campaign's start in a form this service cannot read; change the end date in Reddit Ads Manager",
			fmt.Errorf("campaign %s start_time unreadable", campaignID), domain.ErrScheduleUnwritable)
	}
	if !newEnd.After(start) {
		return redditScheduleRefused("the end date must be after the campaign's start; Reddit ends a campaign at 00:00 UTC of its end date",
			errors.New("end not after start"), domain.ErrScheduleRejected)
	}
	// A LONGER flight must clear the $5-a-day floor, so its budget must be legible: an unreported or
	// unknown goal_type, or a lifetime budget that is unreported or not positive, is refused before
	// any write, as WriteBudget refuses a shape it has no mapping for. A shorter flight is never held
	// to the floor, so it is not refused for these.
	longer := campaignEnd != nil && newEnd.After(*campaignEnd)
	if !longer {
		return nil
	}
	goalType := ""
	if current.GoalType != nil {
		goalType = strings.TrimSpace(*current.GoalType)
	}
	switch goalType {
	case reddit.GoalTypeDailySpend:
		return nil
	case reddit.GoalTypeLifetimeSpend:
	default:
		return redditScheduleRefused("Reddit did not report a budget type this service recognizes, so the daily minimum for the longer flight cannot be checked; change the end date in Reddit Ads Manager",
			fmt.Errorf("campaign %s reported goal_type %q", campaignID, goalType), domain.ErrScheduleUnwritable)
	}
	if current.GoalValueMicros == nil {
		return redditScheduleRefused("Reddit did not report the campaign's lifetime budget, so the daily minimum for the longer flight cannot be checked; change the end date in Reddit Ads Manager",
			fmt.Errorf("campaign %s reported no goal_value", campaignID), domain.ErrScheduleUnwritable)
	}
	if *current.GoalValueMicros <= 0 {
		return redditScheduleRefused("Reddit reported a lifetime budget that is not positive, so the daily minimum for the longer flight cannot be checked; change the end date in Reddit Ads Manager",
			fmt.Errorf("campaign %s reported a non-positive goal_value", campaignID), domain.ErrScheduleUnwritable)
	}
	if ferr := reddit.ValidateBudgetFloor(float64(*current.GoalValueMicros)/1_000_000, reddit.GoalTypeLifetimeSpend, start, newEnd); ferr != nil {
		return redditScheduleRefused(ferr.Error(), ferr, domain.ErrScheduleRejected)
	}
	return nil
}

// recordRedditEndDate records a confirmed end on the row: end_date and the snapshot's endDate.
func recordRedditEndDate(campaign *model.Campaign, endDate string) {
	campaign.EndDate = parseCampaignDate(endDate)
	if raw, ok := snapshotWithEndDate(campaign.ConfigSnapshot, endDate); ok {
		campaign.ConfigSnapshot = raw
	}
}
