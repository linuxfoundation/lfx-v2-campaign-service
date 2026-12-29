// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
)

// Editing one of several ad sets (#1163). The budget, targeting and add-ad edits name the ad set with
// ad_set_id; an end date goes to every recorded ad set.

// metaAdSetForEdit picks the ad set an edit writes: requested when the row records it, else the
// campaign's only one. A non-empty reason refuses. An empty id without a reason is a row that records no
// ad set (adopted), which each edit refuses in its own words.
func metaAdSetForEdit(campaign *model.Campaign, requested, what string) (id, reason string, cause error) {
	only, several := strings.TrimSpace(metaAdSetID(campaign)), metaSeveralAdSets(campaign)
	recorded := model.MetaRecordedAdSetIDs(campaign.Result)
	switch {
	case several && len(recorded) == 0:
		return "", "none of this campaign's ad sets was created, so there is no " + what + " to change", errors.New("no ad set of several was created")
	case only == "" && !several:
		return "", "", nil
	case requested != "" && requested != only && !slices.Contains(recorded, requested):
		return "", "ad_set_id is not an ad set this service created for this campaign; change its " + what + " in Meta Ads Manager", domain.ErrMetaAdSetNotRecorded
	case requested != "":
		return requested, "", nil
	case several:
		return "", metaSeveralAdSetsReason, domain.ErrMetaSeveralAdSets
	}
	return only, "", nil
}

// checkMetaBudgetAgainstBid applies the create's per-ad-set bid rules to a new budget: above a cost cap,
// and a daily one at least BidCapDailyBudgetMultiple times a link-click bid cap. The bid is the one Meta
// reports for this ad set. Only a campaign with several ad sets, or one that holds its budget (#1205), is
// checked; campaignStrategy is the bid strategy of the latter, whose ad sets carry none, and "" otherwise.
func checkMetaBudgetAgainstBid(ctx context.Context, client *meta.Client, adSetID, campaignStrategy string, minor, offset int64, lifetime bool) error {
	bid, err := client.GetAdSetBid(ctx, adSetID)
	if err != nil {
		return fmt.Errorf("write meta campaign budget: %w", err)
	}
	if campaignStrategy != "" {
		// A deleted ad set spends none of the campaign's budget. A named one is Meta's to refuse.
		if metaGone(bid.Status) {
			return nil
		}
		bid.BidStrategy = campaignStrategy
	}
	// A field Meta left out is not proof that no rule applies. The create always sends all three.
	if bid.BidStrategy == "" || (!lifetime && bid.BidStrategy == meta.BidStrategyBidCap && (bid.BillingEvent == "" || bid.OptimizationGoal == "")) {
		return fmt.Errorf("write meta campaign budget: ad set %s reports an incomplete bid (strategy %q, billing event %q, goal %q), so the budget cannot be checked against it",
			adSetID, bid.BidStrategy, bid.BillingEvent, bid.OptimizationGoal)
	}
	costCap := bid.BidStrategy == meta.BidStrategyCostCap
	if !costCap && (lifetime || !bid.CPCBidCap()) {
		return nil
	}
	if bid.BidAmountMinor == nil {
		return fmt.Errorf("write meta campaign budget: ad set %s bids %s without a readable bid_amount, so the budget cannot be checked against it", adSetID, bid.BidStrategy)
	}
	reason, amount := "", *bid.BidAmountMinor
	switch {
	case costCap && amount >= minor:
		reason = fmt.Sprintf("the budget must be above this ad set's cost cap of %s, or it could pay for one result at most", formatMinorUnits(amount, offset))
	case !costCap && amount > minor/meta.BidCapDailyBudgetMultiple:
		reason = fmt.Sprintf("this ad set's link-click bid cap of %s needs a daily budget of at least %d times the bid (Meta's minimum)", formatMinorUnits(amount, offset), meta.BidCapDailyBudgetMultiple)
	default:
		return nil
	}
	return &rejectedBudgetAmountError{reason: reason, err: fmt.Errorf("write meta campaign budget: %s: %w", reason, domain.ErrBudgetAmountRejected)}
}

// partialScheduleError is an end-date change of several ad sets that stopped part-way, or whose first
// write is unclear. The service answers 503 with the reason, which holds only ad set ids and fixed text.
type partialScheduleError struct {
	reason      string
	unconfirmed bool
	err         error
}

func (e *partialScheduleError) Error() string                 { return e.reason + ": " + e.err.Error() }
func (e *partialScheduleError) Unwrap() error                 { return e.err }
func (e *partialScheduleError) Unconfirmed() bool             { return e.unconfirmed }
func (e *partialScheduleError) SchedulePartialReason() string { return e.reason }

// metaPartialSchedule says which ad sets have the new end (done), and which were not sent it (left),
// when the write to failed did not succeed. Meta's definite refusal repeats on a resend, so it gets its
// own cause and advice.
func metaPartialSchedule(done []string, failed string, left []string, unconfirmed bool, err error) error {
	var parts []string
	advice := "Check Meta Ads Manager, then send the same end date again to finish or the old one to go back"
	if len(done) > 0 {
		parts = append(parts, "the new end date is set on "+metaAdSetList(done))
	}
	switch {
	case unconfirmed:
		parts = append(parts, "whether it reached "+metaAdSetList([]string{failed})+" is UNCONFIRMED")
	case errors.Is(err, meta.ErrScheduleRefused):
		parts = append(parts, "Meta refused it for "+metaAdSetList([]string{failed})+
			" (for example, a lifetime budget too small for the longer flight), which keeps its old end date")
		advice = "Fix that ad set (for example, its budget) and send the same end date again, or send another date or the old one"
	default:
		parts = append(parts, metaAdSetList([]string{failed})+" did not take it and keeps its old end date")
	}
	if len(left) > 0 {
		parts = append(parts, metaAdSetList(left)+" was not changed")
	}
	return &partialScheduleError{unconfirmed: unconfirmed, err: err, reason: strings.Join(parts, "; ") +
		"; the campaign still records the old end date. " + advice}
}

func metaAdSetList(ids []string) string {
	if len(ids) == 1 {
		return "ad set " + ids[0]
	}
	return "each of ad sets " + strings.Join(ids, ", ")
}

// recordMetaAdSetTargeting is recordMetaTargeting for one of several ad sets: it changes that ad set's
// entry of the snapshot's adSets, found by name because update-campaign can replace the snapshot. A
// snapshot without exactly one such entry is left alone.
func recordMetaAdSetTargeting(campaign *model.Campaign, adSetID string, u meta.TargetingUpdate) {
	var result meta.CampaignResult
	fields, ok := snapshotFields(campaign.ConfigSnapshot)
	if !ok || json.Unmarshal(campaign.Result, &result) != nil {
		return
	}
	var entries []map[string]json.RawMessage
	i := slices.IndexFunc(result.AdSets, func(s meta.AdSetResult) bool { return s.AdSetID == adSetID })
	if i < 0 || json.Unmarshal(fields[meta.FieldAdSets], &entries) != nil {
		return
	}
	want, at := strings.TrimSpace(result.AdSets[i].Name), -1
	for j, e := range entries {
		var name string
		if json.Unmarshal(e["name"], &name) != nil || strings.TrimSpace(name) != want {
			continue
		}
		if at >= 0 {
			return
		}
		at = j
	}
	if at < 0 || !setMetaTargetingFields(entries[at], u) {
		return
	}
	raw, err := jsonMarshalNoEscape(entries)
	if err != nil {
		return
	}
	fields[meta.FieldAdSets] = raw
	if raw, err := jsonMarshalNoEscape(fields); err == nil {
		campaign.ConfigSnapshot = raw
	}
}
