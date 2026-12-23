// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"unicode/utf8"
)

// Live ad schedule change (C18 / G30, #1079): read a campaign's AD_SCHEDULE criteria, and set its
// schedule to a new list in ONE campaignCriteria:mutate that removes the intervals no longer
// wanted, updates the bid modifier of those that only changed it, and creates the new ones. The
// list follows the create path's rules (validateAdSchedules, campaign_criteria.go), and Demand Gen
// takes no bid modifier, as at create. Every other criterion is left as it is.

// ErrAdSchedulesRefused marks an ad schedule campaignCriteria:mutate Google DEFINITELY refused:
// the batch is atomic, so nothing was changed. Google's own error codes are not surfaced.
var ErrAdSchedulesRefused = errors.New("google ads refused the campaign ad schedule change")

const criterionTypeAdSchedule = "AD_SCHEDULE"

// adScheduleMinuteValues is adScheduleMinutes inverted: Google's MinuteOfHour enum name to minutes.
var adScheduleMinuteValues = map[string]int{"ZERO": 0, "FIFTEEN": 15, "THIRTY": 30, "FORTY_FIVE": 45}

// adScheduleDayOrder sorts days MONDAY first.
var adScheduleDayOrder = map[string]int{"MONDAY": 0, "TUESDAY": 1, "WEDNESDAY": 2, "THURSDAY": 3, "FRIDAY": 4, "SATURDAY": 5, "SUNDAY": 6}

// AdScheduleCriterion is one ad schedule interval a campaign holds.
type AdScheduleCriterion struct {
	// CriterionID is campaign_criterion.criterion_id.
	CriterionID string
	// Schedule is the interval in the create path's shape. Its BidModifier is nil when Google
	// reports none or 1.0, which are the same thing (no adjustment).
	Schedule AdSchedule
	// Status is campaign_criterion.status (ENABLED, PAUSED); never REMOVED.
	Status string
}

// AdScheduleState is a campaign's ad schedule as Google reports it, sorted by day then start.
type AdScheduleState struct {
	Schedules []AdScheduleCriterion
}

// Disabled returns the intervals that are not ENABLED. A paused interval restricts nothing, so the
// change refuses to plan around one.
func (s *AdScheduleState) Disabled() []AdScheduleCriterion {
	var out []AdScheduleCriterion
	if s == nil {
		return out
	}
	for _, sc := range s.Schedules {
		if sc.Status != StatusEnabled {
			out = append(out, sc)
		}
	}
	return out
}

// List returns the intervals, sorted. Never nil.
func (s *AdScheduleState) List() []AdSchedule {
	out := []AdSchedule{}
	if s == nil {
		return out
	}
	for _, sc := range s.Schedules {
		out = append(out, sc.Schedule)
	}
	return out
}

// AdScheduleEditableChannel reports whether the live ad schedule change handles this
// advertising_channel_type: the channels whose create attaches ad schedules to the campaign.
func AdScheduleEditableChannel(channelType string) bool {
	switch channelType {
	case advertisingChannelSearch, advertisingChannelDisplay, advertisingChannelPerformanceMax, advertisingChannelDemandGen:
		return true
	}
	return false
}

// AdScheduleBidModifierAllowed reports whether this channel's ad schedules may carry a bid
// modifier: every editable channel but Demand Gen, the create path's rule.
func AdScheduleBidModifierAllowed(channelType string) bool {
	return AdScheduleEditableChannel(channelType) && channelType != advertisingChannelDemandGen
}

// gaqlAdScheduleRow is one row of the ad schedule read.
type gaqlAdScheduleRow struct {
	Campaign struct {
		ID string `json:"id"`
	} `json:"campaign"`
	CampaignCriterion struct {
		CriterionID string          `json:"criterionId"`
		Type        string          `json:"type"`
		Status      string          `json:"status"`
		BidModifier *float64        `json:"bidModifier"`
		AdSchedule  *adScheduleInfo `json:"adSchedule"`
	} `json:"campaignCriterion"`
}

// adScheduleQueryFields is the SELECT list of ListCampaignAdSchedules. VERSION-SCOPED to
// googleAdsAPIVersion (v26).
const adScheduleQueryFields = "campaign.id, campaign_criterion.criterion_id, campaign_criterion.type, " +
	"campaign_criterion.status, campaign_criterion.bid_modifier, campaign_criterion.ad_schedule.day_of_week, " +
	"campaign_criterion.ad_schedule.start_hour, campaign_criterion.ad_schedule.start_minute, " +
	"campaign_criterion.ad_schedule.end_hour, campaign_criterion.ad_schedule.end_minute"

// normalisedBidModifier maps Google's "no adjustment" spellings (absent, 1.0) to nil.
func normalisedBidModifier(b *float64) *float64 {
	if b == nil || float32(*b) == 1 {
		return nil
	}
	v := *b
	return &v
}

// adScheduleKey is the interval's identity without its bid modifier.
func adScheduleKey(s AdSchedule) string {
	return fmt.Sprintf("%s|%02d:%02d|%02d:%02d", s.DayOfWeek, s.StartHour, s.StartMinute, s.EndHour, s.EndMinute)
}

// adScheduleLess orders intervals by day (MONDAY first), then start, then end.
func adScheduleLess(x, y AdSchedule) bool {
	if dx, dy := adScheduleDayOrder[x.DayOfWeek], adScheduleDayOrder[y.DayOfWeek]; dx != dy {
		return dx < dy
	}
	if sx, sy := x.StartHour*60+x.StartMinute, y.StartHour*60+y.StartMinute; sx != sy {
		return sx < sy
	}
	return x.EndHour*60+x.EndMinute < y.EndHour*60+y.EndMinute
}

// ListCampaignAdSchedules reads a campaign's AD_SCHEDULE criteria. A pure read. Every filter is
// re-checked on each row, and a row this client cannot vouch for (another campaign, another type,
// a malformed id, day or minute, a repeated interval) fails the whole read: an interval read as
// absent would be created again (and fail the atomic batch as an overlap), and one read as present
// would never be removed.
func (c *Client) ListCampaignAdSchedules(ctx context.Context, campaignID string) (*AdScheduleState, error) {
	if err := c.validateAccountIDs(); err != nil {
		return nil, err
	}
	if err := ValidateCampaignID(campaignID); err != nil {
		return nil, err
	}
	query := "SELECT " + adScheduleQueryFields + " FROM campaign_criterion WHERE campaign.id = " + campaignID +
		" AND campaign_criterion.type = '" + criterionTypeAdSchedule + "'" +
		" AND campaign_criterion.status != '" + StatusRemoved + "'"
	rows, err := c.gaqlSearch(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("google-ads campaign ad schedules: %w", err)
	}
	st := &AdScheduleState{Schedules: []AdScheduleCriterion{}}
	seen := map[string]bool{}
	for i, raw := range rows {
		if !utf8.Valid(raw) || hasUnpairedSurrogateEscape(raw) || hasDuplicateKeys(raw) {
			return nil, fmt.Errorf("google-ads campaign ad schedules: row %d for campaign %s cannot be decoded intact; refusing to trust it", i, campaignID)
		}
		var row gaqlAdScheduleRow
		if uErr := json.Unmarshal(raw, &row); uErr != nil {
			return nil, fmt.Errorf("google-ads campaign ad schedules: decode row %d: %w", i, uErr)
		}
		cr := row.CampaignCriterion
		switch {
		case row.Campaign.ID != campaignID:
			return nil, fmt.Errorf("google-ads campaign ad schedules: row %d reports campaign %q, not %s; refusing to trust this response", i, capForError(row.Campaign.ID), campaignID)
		case cr.Type != criterionTypeAdSchedule:
			return nil, fmt.Errorf("google-ads campaign ad schedules: row %d for campaign %s is a %q criterion; refusing to trust this response", i, campaignID, capForError(cr.Type))
		case canonicalCampaignID(cr.CriterionID) == "":
			return nil, fmt.Errorf("google-ads campaign ad schedules: row %d for campaign %s carries an unusable criterion id; refusing to trust this response", i, campaignID)
		case cr.Status == "" || cr.Status == StatusRemoved:
			return nil, fmt.Errorf("google-ads campaign ad schedules: row %d for campaign %s reports status %q; refusing to trust this response", i, campaignID, capForError(cr.Status))
		case cr.AdSchedule == nil:
			return nil, fmt.Errorf("google-ads campaign ad schedules: row %d for campaign %s carries no interval; refusing to trust this response", i, campaignID)
		}
		a := cr.AdSchedule
		startMin, okS := adScheduleMinuteValues[a.StartMinute]
		endMin, okE := adScheduleMinuteValues[a.EndMinute]
		if _, okD := adScheduleDays[a.DayOfWeek]; !okD || !okS || !okE || a.StartHour < 0 || a.StartHour > 23 || a.EndHour < 1 || a.EndHour > 24 {
			return nil, fmt.Errorf("google-ads campaign ad schedules: row %d for campaign %s reports an interval this client cannot read (%s %d:%s-%d:%s); refusing to trust this response",
				i, campaignID, capForError(a.DayOfWeek), a.StartHour, capForError(a.StartMinute), a.EndHour, capForError(a.EndMinute))
		}
		// The create's window rules too, so a schedule read here can always be sent back.
		if a.EndHour*60+endMin <= a.StartHour*60+startMin || (a.EndHour == 24 && endMin != 0) {
			return nil, fmt.Errorf("google-ads campaign ad schedules: row %d for campaign %s reports an impossible interval (%s %02d:%02d-%02d:%02d); refusing to trust this response",
				i, campaignID, capForError(a.DayOfWeek), a.StartHour, startMin, a.EndHour, endMin)
		}
		s := AdSchedule{DayOfWeek: a.DayOfWeek, StartHour: a.StartHour, StartMinute: startMin, EndHour: a.EndHour, EndMinute: endMin,
			BidModifier: normalisedBidModifier(cr.BidModifier)}
		key := adScheduleKey(s)
		if seen[key] {
			return nil, fmt.Errorf("google-ads campaign ad schedules: campaign %s reports interval %s twice; refusing to trust this response", campaignID, key)
		}
		seen[key] = true
		st.Schedules = append(st.Schedules, AdScheduleCriterion{CriterionID: cr.CriterionID, Schedule: s, Status: cr.Status})
	}
	sort.Slice(st.Schedules, func(a, b int) bool { return adScheduleLess(st.Schedules[a].Schedule, st.Schedules[b].Schedule) })
	return st, nil
}

// adScheduleUpdate is one bid modifier change on an interval the campaign keeps.
type adScheduleUpdate struct {
	criterionID string
	bidModifier float64
}

// AdSchedulePlan is a validated live ad schedule change.
type AdSchedulePlan struct {
	// remove are the criterion ids to remove, sorted.
	remove []string
	// update are the kept intervals whose bid modifier changes, by criterion id.
	update []adScheduleUpdate
	// add are the intervals to create, in caller order.
	add []adScheduleInfo
	// addMod are add's bid modifiers, positionally.
	addMod []*float64
	// want is the full schedule after the change, sorted, with normalised modifiers.
	want []AdSchedule
}

// Removed, Updated and Added count the plan's operations.
func (p AdSchedulePlan) Removed() int { return len(p.remove) }
func (p AdSchedulePlan) Updated() int { return len(p.update) }
func (p AdSchedulePlan) Added() int   { return len(p.add) }

// Empty reports whether the campaign already serves exactly as asked.
func (p AdSchedulePlan) Empty() bool { return p.Removed()+p.Updated()+p.Added() == 0 }

// Want is the schedule after the change, sorted.
func (p AdSchedulePlan) Want() []AdSchedule { return append([]AdSchedule{}, p.want...) }

// Matches reports whether a re-read shows exactly the planned schedule, every interval ENABLED.
func (p AdSchedulePlan) Matches(st *AdScheduleState) bool {
	if st == nil || len(st.Disabled()) != 0 {
		return false
	}
	got := st.List()
	if len(got) != len(p.want) {
		return false
	}
	for i := range got {
		if adScheduleKey(got[i]) != adScheduleKey(p.want[i]) || bidValue(got[i].BidModifier) != bidValue(p.want[i].BidModifier) {
			return false
		}
	}
	return true
}

// AdjustedOn returns the intervals that carry a bid adjustment on a channel that takes none
// (Demand Gen): set in the Google Ads UI, they would need a bid modifier update this client has not
// verified there, so the change refuses them.
func (st *AdScheduleState) AdjustedOn(channelType string) []AdScheduleCriterion {
	if st == nil || AdScheduleBidModifierAllowed(channelType) {
		return nil
	}
	var out []AdScheduleCriterion
	for _, sc := range st.Schedules {
		if sc.Schedule.BidModifier != nil {
			out = append(out, sc)
		}
	}
	return out
}

// PlanAdScheduleChange validates a live change against the create path's ad schedule rules
// (validateAdSchedules, and no bid modifier on Demand Gen) and diffs it against the current state.
// schedules is the full new list; an empty list removes every interval, so the campaign serves
// around the clock. An interval kept with a different bid modifier is updated in place. The
// returned error's text is service-authored and safe to return to a caller.
func PlanAdScheduleChange(channelType string, current *AdScheduleState, schedules []AdSchedule) (AdSchedulePlan, error) {
	if _, ok := campaignKindForChannel(channelType); !ok || !AdScheduleEditableChannel(channelType) {
		return AdSchedulePlan{}, fmt.Errorf("google-ads: this client does not change the ad schedule of a %q campaign", capForError(channelType))
	}
	if current == nil {
		return AdSchedulePlan{}, errors.New("google-ads: the campaign's current ad schedule was not read")
	}
	if off := current.Disabled(); len(off) > 0 {
		return AdSchedulePlan{}, fmt.Errorf("google-ads: the campaign has an ad schedule interval that is not enabled (%s is %s); enable or remove it in Google Ads first", adScheduleKey(off[0].Schedule), capForError(off[0].Status))
	}
	if !AdScheduleBidModifierAllowed(channelType) {
		for i, s := range schedules {
			if s.BidModifier != nil {
				return AdSchedulePlan{}, fmt.Errorf("google-ads: ad schedule %d carries a bid modifier, which is not supported on Demand Gen (this client has verified a Demand Gen ad schedule only without one); omit its bid modifier", i)
			}
		}
	}
	if adj := current.AdjustedOn(channelType); len(adj) > 0 {
		return AdSchedulePlan{}, fmt.Errorf("google-ads: the campaign has an ad schedule interval (%s) with a bid adjustment set in Google Ads, which this client does not change on Demand Gen; remove the adjustment there first", adScheduleKey(adj[0].Schedule))
	}
	infos, mods, err := validateAdSchedules(schedules)
	if err != nil {
		return AdSchedulePlan{}, err
	}
	held := make(map[string]AdScheduleCriterion, len(current.Schedules))
	for _, sc := range current.Schedules {
		held[adScheduleKey(sc.Schedule)] = sc
	}
	plan := AdSchedulePlan{remove: []string{}, update: []adScheduleUpdate{}, add: []adScheduleInfo{}, addMod: []*float64{}, want: []AdSchedule{}}
	wanted := make(map[string]bool, len(infos))
	for i, info := range infos {
		s := AdSchedule{DayOfWeek: info.DayOfWeek, StartHour: info.StartHour, StartMinute: adScheduleMinuteValues[info.StartMinute],
			EndHour: info.EndHour, EndMinute: adScheduleMinuteValues[info.EndMinute], BidModifier: normalisedBidModifier(mods[i])}
		key := adScheduleKey(s)
		wanted[key] = true
		plan.want = append(plan.want, s)
		prev, ok := held[key]
		switch {
		case !ok:
			plan.add = append(plan.add, info)
			plan.addMod = append(plan.addMod, mods[i])
		case bidValue(prev.Schedule.BidModifier) != bidValue(s.BidModifier):
			// Clearing an adjustment is sending 1.0, which Google reads as none.
			v := 1.0
			if s.BidModifier != nil {
				v = *s.BidModifier
			}
			plan.update = append(plan.update, adScheduleUpdate{criterionID: prev.CriterionID, bidModifier: v})
		}
	}
	for _, sc := range current.Schedules {
		if !wanted[adScheduleKey(sc.Schedule)] {
			plan.remove = append(plan.remove, sc.CriterionID)
		}
	}
	sort.Strings(plan.remove)
	sort.Slice(plan.update, func(a, b int) bool { return plan.update[a].criterionID < plan.update[b].criterionID })
	sort.Slice(plan.want, func(a, b int) bool { return adScheduleLess(plan.want[a], plan.want[b]) })
	return plan, nil
}

// UpdateCampaignAdSchedules applies plan in ONE atomic campaignCriteria:mutate (partialFailure
// off): every remove first, then every bid modifier update, then every create, so an interval
// replaced by an overlapping one frees its slot before the new one is created. Sent once: a create
// is not idempotent, so a 429 is never retried. The caller has read the campaign's schedule on this
// connection and planned against it.
//
// Errors: a definite refusal wraps ErrAdSchedulesRefused (nothing changed); a failure that may
// have been applied, or a 2xx that does not name each operation's criterion, is UNCONFIRMED
// (IsOutcomeUnconfirmed); nothing sent is NotAttempted.
//
// NOT probed live (#1079): the create is the create path's ad schedule criterion, the remove the
// location change's, the update the Performance Max device update's (bid_modifier mask), and the
// deployment gate stays off until a validateOnly probe on a paused campaign passes. The
// dispatcher re-reads the schedule after this call.
func (c *Client) UpdateCampaignAdSchedules(ctx context.Context, campaignID string, plan AdSchedulePlan) error {
	if err := c.validateAccountIDs(); err != nil {
		return &notAttemptedNegativeKeywordError{err: err}
	}
	if err := ValidateCampaignID(campaignID); err != nil {
		return &notAttemptedNegativeKeywordError{err: err}
	}
	if plan.Empty() {
		return nil
	}
	campaignResource := "customers/" + c.account.CustomerID + "/campaigns/" + campaignID
	criterionPrefix := "customers/" + c.account.CustomerID + "/campaignCriteria/" + campaignID + "~"
	ops := make([]negativeEditOperation, 0, plan.Removed()+plan.Updated()+plan.Added())
	named := make([]string, 0, plan.Removed()+plan.Updated())
	for _, id := range plan.remove {
		if canonicalCampaignID(id) == "" {
			return &notAttemptedNegativeKeywordError{err: fmt.Errorf("google-ads: criterion id %q is not the base-10 spelling of a positive integer", capForError(id))}
		}
		named = append(named, criterionPrefix+id)
		ops = append(ops, negativeEditOperation{Remove: criterionPrefix + id})
	}
	for _, u := range plan.update {
		if canonicalCampaignID(u.criterionID) == "" {
			return &notAttemptedNegativeKeywordError{err: fmt.Errorf("google-ads: criterion id %q is not the base-10 spelling of a positive integer", capForError(u.criterionID))}
		}
		modifier := u.bidModifier
		named = append(named, criterionPrefix+u.criterionID)
		ops = append(ops, negativeEditOperation{
			Update:     campaignCriterionBidModifierUpdate{ResourceName: criterionPrefix + u.criterionID, BidModifier: &modifier},
			UpdateMask: "bid_modifier",
		})
	}
	for i := range plan.add {
		ops = append(ops, negativeEditOperation{Create: campaignCriterionCreate{
			Campaign:    campaignResource,
			AdSchedule:  &plan.add[i],
			BidModifier: plan.addMod[i],
		}})
	}
	created := make(map[string]bool, plan.Added())
	err := c.sendNegativeEdit(ctx, "campaignCriteria:mutate", "ad schedule change", campaignID, ops,
		func(i int, resourceName string) bool {
			if i < len(named) {
				return resourceName == named[i]
			}
			// A created criterion's id is Google's to assign; it must be a criterion of this
			// campaign under this customer, and no two creates may name the same one.
			returnedCampaignID, critID := c.campaignCriterionID(resourceName)
			if returnedCampaignID != campaignID || critID == "" || created[critID] {
				return false
			}
			created[critID] = true
			return true
		})
	if err == nil || IsOutcomeUnconfirmed(err) {
		return err
	}
	var na interface{ NotAttempted() bool }
	if errors.As(err, &na) && na.NotAttempted() {
		return err
	}
	var ae *apiError
	if errors.As(err, &ae) && ae.StatusCode == http.StatusBadRequest && !onlyConcurrentModification(ae.ErrorCodes) {
		return fmt.Errorf("%w: %w", ErrAdSchedulesRefused, err)
	}
	return err
}

// FormatAdSchedule renders an interval for logs and messages.
func FormatAdSchedule(s AdSchedule) string {
	return strings.TrimSpace(fmt.Sprintf("%s %02d:%02d-%02d:%02d%s", s.DayOfWeek, s.StartHour, s.StartMinute, s.EndHour, s.EndMinute, bidValue(s.BidModifier)))
}
