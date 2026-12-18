// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// ---------------------------------------------------------------------------
// End date update after create (#873, LinkedIn brief row L20)
//
// THE WRITE is a Rest.li PARTIAL_UPDATE of the campaign's runSchedule, sent ONCE (withSendOnce),
// like the bid, budget and targeting writes. Source: LinkedIn Marketing API, "Create and Manage
// Campaigns" (li-lms-2026-11), consulted 2026-12-18:
// https://learn.microsoft.com/en-us/linkedin/marketing/integrations/ads/account-structure/create-and-manage-campaigns
//
//   - runSchedule.start is "the inclusive (greater than or equal to) value in which to start the
//     range" and runSchedule.end "the exclusive (strictly less than) value in which to end the
//     range", both epoch milliseconds.
//   - "Reactivate a Completed Campaign": "You must also pass in `start`, which is an immutable
//     field and therefore must represent the original start time of the campaign", with the body
//     {"patch": {"$set": {"runSchedule": {"end": ..., "start": ...}}}}. So the write sends the
//     campaign's own start, as LinkedIn reported it, beside the new end; the start is never
//     changed here.
//   - "Lifetime Pacing" lists the schedules a budget may run on. A total budget with a daily
//     budget is "Use a Daily Budget and a Total Budget with a Continuous Schedule": dailyBudget,
//     totalBudget and runSchedule.start, no end. A daily-capped lifetime campaign (#584) therefore
//     cannot be given an end, and its flight is bounded by its campaign group's end, which every
//     campaign of the brief shares: it is refused here (change the group in Campaign Manager).
//   - A total budget alone is "Use a Total Budget with a Fixed Schedule". The page names no rule
//     against SHORTENING such a schedule, so a shorter end is accepted. A LONGER flight is held
//     to LinkedIn's $10-a-day floor for a fixed-schedule lifetime budget (#633,
//     ValidateFixedScheduleLifetime), counted over the new flight exactly as the create counts it.
//
// THE END is the request's YYYY-MM-DD at 23:59:59.999 UTC, the instant every create sends (toMs).
//
// THE CAMPAIGN GROUP. LinkedIn refuses a campaign whose run window falls outside its group's, so a
// new end past the group's end widens the group FIRST through ensureCampaignGroupCoversEnd, the
// create path's own widening: it never moves a group's end earlier. Before any write the lever
// refuses to widen a group that holds any other campaign that can still serve with no end of its
// own, whatever its budgets (a daily-only continuous one as well as a daily-capped lifetime one),
// because the group's end is what bounds that campaign's flight. Within this process the widening also holds the event's group lock (eventGroupLocks, by
// the group's name), so it cannot land between a same-event create's group check and its campaign
// POST. Other replicas are not covered: cross-replica serialization is LFXV2-2665's. A shorter end
// leaves the group alone.
//
// NOT PROBED LIVE. The dispatcher offers it only behind LINKEDIN_ADS_SCHEDULE_UPDATE_ENABLED; this
// package does not read the flag.
// ---------------------------------------------------------------------------

// ErrScheduleInvalid marks an end date refused because of the REQUEST (its shape, an end already
// past or not after the start, or a lifetime total the longer flight would put under LinkedIn's
// floor). Nothing was sent. ScheduleUpdateReason returns the sentence a caller may see.
var ErrScheduleInvalid = errors.New("linkedin: the requested schedule is not acceptable")

// ErrScheduleUnwritable marks a campaign whose end date cannot be changed here, whatever the
// request: it has ended or is archived, completed or terminal, it is a daily-capped lifetime
// campaign, LinkedIn omits what the write needs (its start, group or budgets), or its campaign group
// cannot be widened. Nothing was sent to the campaign. ScheduleUpdateReason returns the sentence.
var ErrScheduleUnwritable = errors.New("linkedin: the campaign's schedule cannot be changed here")

// ErrScheduleUpdateRefused marks LinkedIn's definite refusal (400 or 422) of the runSchedule write.
// Nothing was changed on the campaign.
var ErrScheduleUpdateRefused = errors.New("linkedin: LinkedIn refused the schedule update")

// ErrScheduleGroupNotCovered marks a failure to confirm that the campaign group covers the new end
// (a failed read, a failed widening write, or a group another writer keeps shortening). The
// campaign itself was NOT written, whatever happened to the group: a widened group only allows a
// later end and changes no campaign that has its own.
var ErrScheduleGroupNotCovered = errors.New("linkedin: the campaign group could not be confirmed to cover the new end date")

// scheduleRefusedSentence is the one sentence this package hands back for LinkedIn's refusal.
const scheduleRefusedSentence = "LinkedIn refused the new end date for this campaign; check it in Campaign Manager, then retry"

// scheduleError carries a service-authored sentence and the sentinel it belongs to.
type scheduleError struct {
	sentinel error
	msg      string
}

func (e *scheduleError) Error() string { return e.sentinel.Error() + ": " + e.msg }
func (e *scheduleError) Unwrap() error { return e.sentinel }

func scheduleInvalid(format string, args ...any) error {
	return &scheduleError{sentinel: ErrScheduleInvalid, msg: fmt.Sprintf(format, args...)}
}

func scheduleUnwritable(format string, args ...any) error {
	return &scheduleError{sentinel: ErrScheduleUnwritable, msg: fmt.Sprintf(format, args...)}
}

// ScheduleUpdateReason reports whether err is a schedule refusal from this package and returns the
// client-safe sentence. Caller values in it went through domain.CallerValue; ids and instants are
// LinkedIn-reported integers. Every other error is not one, and its text must not reach a caller.
func ScheduleUpdateReason(err error) (string, bool) {
	var se *scheduleError
	if errors.As(err, &se) {
		return se.msg, true
	}
	if errors.Is(err, ErrScheduleUpdateRefused) {
		return scheduleRefusedSentence, true
	}
	return "", false
}

// ValidateScheduleEndDate checks an end date's shape: a real YYYY-MM-DD calendar date. It makes no
// request and reads no clock, so the dispatcher refuses a malformed date (400) before resolving
// credentials; whether the date is past or after the start needs the campaign and is checked by
// UpdateCampaignEndDate.
func ValidateScheduleEndDate(endDate string) error {
	if _, err := parseScheduleEndDate(endDate); err != nil {
		return err
	}
	return nil
}

// parseScheduleEndDate returns the instant LinkedIn is sent for endDate: 23:59:59.999 UTC of that
// day, as toMs sends a create's end.
func parseScheduleEndDate(endDate string) (int64, error) {
	if !dateRE.MatchString(endDate) {
		return 0, scheduleInvalid("end_date %s is not a YYYY-MM-DD date", domain.CallerValue(endDate))
	}
	t, err := time.ParseInLocation("2006-01-02", endDate, time.UTC)
	if err != nil {
		return 0, scheduleInvalid("end_date %s is not a calendar date", domain.CallerValue(endDate))
	}
	return t.Add(24*time.Hour - time.Millisecond).UnixMilli(), nil
}

// ScheduleUpdate is a checked end-date change: what UpdateCampaignEndDate will send.
type ScheduleUpdate struct {
	// StartMs is the campaign's own runSchedule.start, sent back unchanged (it is immutable).
	StartMs int64
	// EndMs is the new runSchedule.end.
	EndMs int64
	// Unchanged reports that the campaign already ends at EndMs, so nothing needs sending.
	Unchanged bool
}

// PrepareScheduleUpdate decides whether current, the campaign as GetCampaignSettings read it, may
// be given the end endDate at now, and returns the write. It makes no request. Refusals wrap
// ErrScheduleInvalid (the request) or ErrScheduleUnwritable (the campaign); see the block comment
// above for the rules and their sources.
func PrepareScheduleUpdate(current *CampaignSettings, endDate string, now time.Time) (*ScheduleUpdate, error) {
	endMs, err := parseScheduleEndDate(endDate)
	if err != nil {
		return nil, err
	}
	if current == nil {
		return nil, scheduleUnwritable("the campaign could not be read")
	}
	nowMs := now.UTC().UnixMilli()

	// THE SAME END LinkedIn already holds: nothing is sent, so none of the rules below about what
	// may be CHANGED apply. This is what lets a retry reconcile the row after LinkedIn confirmed a
	// change whose row write failed, even once that end has passed or the campaign has completed.
	// The caller's identity checks (account, provenance) still run before this.
	if current.RunEnd != nil && current.RunEnd.UnixMilli() == endMs {
		u := &ScheduleUpdate{EndMs: endMs, Unchanged: true}
		if current.RunStart != nil {
			u.StartMs = current.RunStart.UnixMilli()
		}
		return u, nil
	}

	// THE CAMPAIGN first: a campaign that can never take a new end is refused whatever the date.
	if current.Status == nil {
		return nil, scheduleUnwritable("LinkedIn did not report the campaign's status, so it cannot be established that it can still serve; change the end date in LinkedIn Campaign Manager")
	}
	switch status := *current.Status; {
	case current.Terminal():
		return nil, scheduleUnwritable("the campaign is %s on LinkedIn and can never serve again", status)
	case status == StatusArchived || status == StatusCompleted:
		return nil, scheduleUnwritable("the campaign is %s on LinkedIn; reactivate it in LinkedIn Campaign Manager to change its end date", status)
	}
	if current.RunStart == nil {
		return nil, scheduleUnwritable("LinkedIn did not report the campaign's start, which the update must send back unchanged; change the end date in LinkedIn Campaign Manager")
	}
	if current.RunEnd != nil && current.RunEnd.UnixMilli() <= nowMs {
		return nil, scheduleUnwritable("the campaign ended on %s (UTC); an ended campaign's end date is not changed here, reactivate it in LinkedIn Campaign Manager", current.RunEnd.UTC().Format(time.RFC3339))
	}
	if current.CampaignGroupID == "" {
		return nil, scheduleUnwritable("LinkedIn did not report the campaign's group, so it cannot be checked that the group covers the new end; change the end date in LinkedIn Campaign Manager")
	}
	if current.BudgetUnparseable {
		return nil, scheduleUnwritable("LinkedIn reported a budget amount this service could not read, so the budget rules for the new end cannot be checked; change the end date in LinkedIn Campaign Manager")
	}
	hasDaily, hasTotal := current.DailyBudgetMicros != nil, current.TotalBudgetMicros != nil
	if !hasDaily && !hasTotal {
		// Neither reported (absent, or null): the pacing model, and so the capped refusal and the
		// lifetime floor, cannot be established. Refused as the budget lever refuses it.
		return nil, scheduleUnwritable("LinkedIn reported no budget for the campaign, so the budget rules for the new end cannot be checked; change the end date in LinkedIn Campaign Manager")
	}
	if hasDaily && hasTotal {
		return nil, scheduleUnwritable("the campaign has a lifetime budget with a daily cap, which LinkedIn runs only on a continuous schedule (no end of its own): its campaign group's end is what stops it, and every campaign of the brief shares that group; change the group's end in LinkedIn Campaign Manager")
	}

	// THE REQUEST.
	if endMs <= nowMs {
		return nil, scheduleInvalid("end_date %s is in the past", domain.CallerValue(endDate))
	}
	startMs := current.RunStart.UnixMilli()
	if endMs <= startMs {
		return nil, scheduleInvalid("end_date %s is not after the campaign's start %s (UTC); the start cannot be changed", domain.CallerValue(endDate), current.RunStart.UTC().Format(time.RFC3339))
	}
	// The floor binds only a LONGER flight: adding an end to a continuous schedule, or moving the
	// end later. Shortening or keeping the end never needs more budget, even on a flight the total
	// was already under (a campaign created before #633).
	extends := current.RunEnd == nil || endMs > current.RunEnd.UnixMilli()
	if hasTotal && extends {
		// The floor is USD-specific, like every minimum in this package; a total in another
		// currency, or in one LinkedIn did not report, cannot be checked against it (#636).
		if !strings.EqualFold(current.BudgetCurrency, "USD") {
			cur := "a currency LinkedIn did not report"
			if current.BudgetCurrency != "" {
				cur = domain.CallerValue(current.BudgetCurrency)
			}
			return nil, scheduleUnwritable("the campaign's lifetime budget is in %s, and LinkedIn's lifetime minimum this service checks for a new end is in USD only; change the end date in LinkedIn Campaign Manager", cur)
		}
		total := float64(*current.TotalBudgetMicros) / 1e6
		if err := ValidateFixedScheduleLifetime(total, startMs, endMs); err != nil {
			reason, _ := BudgetAmountReason(err)
			return nil, scheduleInvalid("%s; raise the lifetime budget first, or choose an earlier end date", reason)
		}
	}
	return &ScheduleUpdate{StartMs: startMs, EndMs: endMs}, nil
}

// ScheduleUpdateResult is what UpdateCampaignEndDate did.
type ScheduleUpdateResult struct {
	// EndMs is the campaign's runSchedule.end after the call.
	EndMs int64
	// GroupExtended reports that the campaign group's end was widened to EndMs first.
	GroupExtended bool
	// Unchanged reports that the campaign already ended at EndMs, so nothing was sent.
	Unchanged bool
}

// UpdateCampaignEndDate sets the end date of campaign current (as GetCampaignSettings read it, under
// this client's account) to endDate, widening its campaign group first when the group ends earlier.
// PrepareScheduleUpdate decides, at this client's clock, whether the change is allowed; the caller is
// responsible for having established that the campaign is the connection's.
//
// Errors are returned for the caller to classify, in this order: ErrScheduleGroupNotCovered (the
// campaign was not written), IsOutcomeUnconfirmed for a campaign write that may have applied,
// ErrScheduleUpdateRefused for LinkedIn's definite refusal, and ErrScheduleInvalid or
// ErrScheduleUnwritable for a refusal before any write. A PARTIAL_UPDATE returns no body, so the 2xx
// IS the confirmation.
func (c *Client) UpdateCampaignEndDate(ctx context.Context, current *CampaignSettings, endDate string) (*ScheduleUpdateResult, error) {
	if err := c.validateCredentialShape(); err != nil {
		return nil, err
	}
	if current == nil {
		return nil, scheduleUnwritable("the campaign could not be read")
	}
	if err := ValidateCampaignID(current.CampaignID); err != nil {
		return nil, err
	}
	u, err := PrepareScheduleUpdate(current, endDate, c.now())
	if err != nil {
		return nil, err
	}
	accountID, err := c.resolveAccountID("")
	if err != nil {
		return nil, fmt.Errorf("linkedin: %w", err)
	}
	if !ValidAccountID(accountID) {
		return nil, fmt.Errorf("linkedin: ad account id %q is not a positive 64-bit integer", accountID)
	}
	if current.AccountID != accountID {
		return nil, scheduleUnwritable("the campaign is not reported under this connection's ad account")
	}
	out := &ScheduleUpdateResult{EndMs: u.EndMs, Unchanged: u.Unchanged}
	if u.Unchanged {
		// No group is read or written for the end LinkedIn already holds, so the group id is not
		// needed: a retry reconciles the row even when LinkedIn omits it.
		return out, nil
	}
	if !isPositiveLong(current.CampaignGroupID) {
		return nil, scheduleUnwritable("LinkedIn reported a campaign group id this service cannot address; change the end date in LinkedIn Campaign Manager")
	}

	extended, err := c.widenGroupForEnd(ctx, accountID, current.CampaignGroupID, current.CampaignID, u.EndMs, current.RunEnd)
	if err != nil {
		return nil, err
	}
	out.GroupExtended = extended

	path := fmt.Sprintf("adAccounts/%s/adCampaigns/%s", accountID, current.CampaignID)
	body := map[string]any{"patch": map[string]any{"$set": map[string]any{
		"runSchedule": map[string]any{"start": u.StartMs, "end": u.EndMs},
	}}}
	headers := map[string]string{"X-Restli-Method": "PARTIAL_UPDATE"}
	if _, err := c.doRequest(withSendOnce(ctx), http.MethodPost, path, body, nil, headers, true); err != nil {
		var ae *apiError
		if errors.As(err, &ae) && isMutatingMethod(ae.Method) &&
			(ae.StatusCode == http.StatusBadRequest || ae.StatusCode == http.StatusUnprocessableEntity) {
			return out, fmt.Errorf("linkedin: update campaign %s runSchedule: %w (HTTP %d)", current.CampaignID, ErrScheduleUpdateRefused, ae.StatusCode)
		}
		return out, fmt.Errorf("linkedin: update campaign %s runSchedule: %w", current.CampaignID, err)
	}
	return out, nil
}

// widenGroupForEnd makes the campaign group cover endMs (ensureCampaignGroupCoversEnd, never
// capped: a capped campaign was refused by PrepareScheduleUpdate), holding the event's group lock
// by the group's name as a create does, so a same-event create in this process cannot be between
// its group check and its campaign POST while the group moves. A capped sibling in the group is
// ErrScheduleUnwritable; every other failure is ErrScheduleGroupNotCovered.
//
// Four more refusals, before any write (ErrScheduleUnwritable):
//   - ownEnd nil (the campaign runs on a continuous schedule, so the group's end is what stops
//     it): widening would extend its flight before its own end is written, and a campaign write
//     refused or failed after that would leave it serving past the group's old end. The caller
//     chooses an end within the group's, or moves the group in Campaign Manager.
//   - a group LinkedIn reports with no name: the event's lock cannot be taken, and widening
//     unlocked could land between a same-event capped create's group check and its campaign POST.
//   - the campaign's own end later than the group's end (read under the lock): the group's end
//     stops it, so widening would extend it before its new end is written.
//   - another campaign of the group, still able to serve, with no end of its own or one later
//     than the group's (any budgets): the group's end is what stops it, so widening would
//     lengthen its flight.
func (c *Client) widenGroupForEnd(ctx context.Context, accountID, groupID, campaignID string, endMs int64, ownEnd *time.Time) (bool, error) {
	path := fmt.Sprintf("adAccounts/%s/adCampaignGroups/%s", accountID, groupID)
	name, end, err := c.readCampaignGroupSchedule(ctx, path, groupID)
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrScheduleGroupNotCovered, err)
	}
	if end == nil || *end >= endMs {
		return false, nil
	}
	if ownEnd == nil {
		return false, scheduleUnwritable("the campaign has no end date of its own, so its campaign group's end (%s) is what stops it; widening the group first would extend its flight before the new end is set. Choose an end on or before the group's end, or move the group's end in LinkedIn Campaign Manager", time.UnixMilli(*end).UTC().Format(time.RFC3339))
	}
	if name == "" {
		return false, scheduleUnwritable("LinkedIn did not report the campaign group %s's name, so the group cannot be widened safely beside a create of the same event; choose an end on or before the group's end, or change it in LinkedIn Campaign Manager", groupID)
	}
	release, err := eventGroupLocks.acquire(ctx, c.baseURL+"\x00"+accountID+"\x00"+name)
	if err != nil {
		return false, fmt.Errorf("%w: waiting for a create of this event was aborted before any write: %w", ErrScheduleGroupNotCovered, err)
	}
	defer release()
	// A same-event create may have widened the group while this call waited for the lock; re-read
	// it, and when it now covers the end there is nothing to widen, so neither the sibling check
	// nor a group write applies.
	if _, end, err = c.readCampaignGroupSchedule(ctx, path, groupID); err != nil {
		return false, fmt.Errorf("%w: %w", ErrScheduleGroupNotCovered, err)
	}
	if end == nil || *end >= endMs {
		return false, nil
	}
	// Any other campaign of the group with no end of its own (a daily-only continuous one as well
	// as a capped lifetime one) stops only when the group ends, so widening would lengthen its
	// flight and spend though the request names one campaign. Checked under the event lock, before
	// any write; ensureCampaignGroupCoversEnd still makes its own capped check before writing.
	// The campaign's own end later than the group's: the group's end is what stops it now, so
	// widening would extend its flight before its new end is written (and past it if that write
	// then fails).
	if ownEnd.UnixMilli() > *end {
		return false, scheduleUnwritable("the campaign's own end date (%s) is later than its campaign group's end (%s), so the group's end is what stops it; widening the group first would extend its flight before the new end is set. Choose an end on or before the group's end, or move the group's end in LinkedIn Campaign Manager", ownEnd.UTC().Format(time.RFC3339), time.UnixMilli(*end).UTC().Format(time.RFC3339))
	}
	holder, err := c.findUnboundedCampaignInGroup(ctx, accountID, groupID, false, campaignID, *end)
	if err != nil {
		return false, fmt.Errorf("%w: the group's campaigns could not be checked before widening it; nothing was changed: %w", ErrScheduleGroupNotCovered, err)
	}
	if holder != "" {
		return false, scheduleUnwritable("the campaign group %s ends before the new end date and holds campaign %s, which has no end date of its own or one later than the group's, so it stops when the group ends; widening the group would lengthen that campaign's flight too. Choose an end on or before the group's end (%s), or give campaign %s its own end first", groupID, holder, time.UnixMilli(*end).UTC().Format(time.RFC3339), holder)
	}
	extended, err := c.ensureCampaignGroupCoversEnd(ctx, accountID, groupID, endMs, false)
	if err != nil {
		if errors.Is(err, ErrCampaignGroupScheduleConflict) && !extended {
			return false, scheduleUnwritable("the campaign group %s ends before the new end date and holds a daily-capped lifetime campaign, which has no end of its own and stops when the group ends; widening the group would extend that campaign's flight too. Choose an end on or before the group's end, or end or move that campaign in LinkedIn Campaign Manager first", groupID)
		}
		return extended, fmt.Errorf("%w: %w", ErrScheduleGroupNotCovered, err)
	}
	return extended, nil
}
