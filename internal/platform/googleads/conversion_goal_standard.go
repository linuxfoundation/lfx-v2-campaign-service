// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

// Standard account goals as a campaign's goal (#763).
//
// An account goal is a category and origin pair, such as PURCHASE / WEBSITE, and it bids toward
// that pair's enabled conversion actions marked primary_for_goal. When the actions an operator
// picks are exactly those of one such goal, the campaign bids toward that goal itself: its
// CampaignConversionGoal for the pair is made biddable and every other one is taken out of
// bidding, in one googleAds:mutate. No custom goal is created, so the shared account does not
// collect an "LFX | conversion goal | <hash>" goal for a choice its own goals already express.
// Google sets the campaign's goal_config_level to CAMPAIGN itself when one of its campaign goals
// is updated.
//
// The campaign then follows the account goal, not a fixed action set: the account is shared by
// every foundation, and when someone marks another action of that pair primary, or a picked one
// not, the campaign's bidding changes with it. That is what picking the account goal means. A
// pick that must stay fixed is any other pick, and gets a custom goal.
//
// Any other pick (actions from two goals, part of a goal, or an action that is not primary) still
// gets a custom goal, as before (see conversion_goal.go).

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// conversionActionGoalQuery reads, for every enabled conversion action, the goal it belongs to and
// whether it counts toward that goal's bidding.
const conversionActionGoalQuery = `SELECT conversion_action.resource_name, conversion_action.category, conversion_action.origin, conversion_action.primary_for_goal FROM conversion_action WHERE conversion_action.status = 'ENABLED'`

// gaqlConversionActionGoalRow is one conversionActionGoalQuery row.
type gaqlConversionActionGoalRow struct {
	ConversionAction struct {
		ResourceName   string `json:"resourceName"`
		Category       string `json:"category"`
		Origin         string `json:"origin"`
		PrimaryForGoal bool   `json:"primaryForGoal"`
	} `json:"conversionAction"`
}

// standardGoal is one account goal: a category and origin pair.
type standardGoal struct {
	category string
	origin   string
}

func (g standardGoal) String() string { return g.category + " / " + g.origin }

// campaignGoalRow is one of a campaign's goals: its resource name, the goal it stands for, and
// whether the campaign bids toward it.
type campaignGoalRow struct {
	resourceName string
	goal         standardGoal
	biddable     bool
}

// standardGoalFor returns the account goal whose enabled primary actions are exactly actions, and
// false when there is none: an action is not enabled or not primary, the actions span two goals,
// or the goal has other primary actions the pick leaves out. A primary row without its category or
// origin could be one of those left-out actions, so any such row also means false, and the pick
// gets a custom goal holding exactly what was picked.
func (c *Client) standardGoalFor(ctx context.Context, actions []string) (standardGoal, bool, error) {
	rows, err := c.gaqlSearch(ctx, conversionActionGoalQuery)
	if err != nil {
		return standardGoal{}, false, fmt.Errorf("look up the account's conversion goals: %w", err)
	}
	members := map[standardGoal][]string{}
	goalOf := map[string]standardGoal{}
	for i, raw := range rows {
		var row gaqlConversionActionGoalRow
		if err := json.Unmarshal(raw, &row); err != nil {
			return standardGoal{}, false, fmt.Errorf("decode conversion action row %d: %w", i, err)
		}
		ca := row.ConversionAction
		if !ca.PrimaryForGoal {
			continue
		}
		if ca.Category == "" || ca.Origin == "" {
			return standardGoal{}, false, nil
		}
		g := standardGoal{category: ca.Category, origin: ca.Origin}
		members[g] = append(members[g], ca.ResourceName)
		goalOf[ca.ResourceName] = g
	}
	first, ok := goalOf[actions[0]]
	if !ok {
		return standardGoal{}, false, nil
	}
	for _, a := range actions[1:] {
		if g, ok := goalOf[a]; !ok || g != first {
			return standardGoal{}, false, nil
		}
	}
	if !sameActionSet(members[first], actions) {
		return standardGoal{}, false, nil
	}
	return first, true, nil
}

// campaignGoalRows lists the campaign's goals. Each is checked to belong to this account and this
// campaign before it is written to, and its goal is read from its resource name,
// customers/<cid>/campaignConversionGoals/<campaignId>~<category>~<origin>.
func (c *Client) campaignGoalRows(ctx context.Context, campaignID string) ([]campaignGoalRow, error) {
	if !numericID(campaignID) {
		return nil, fmt.Errorf("campaign id %q is not numeric", campaignID)
	}
	rows, err := c.gaqlSearch(ctx, "SELECT campaign_conversion_goal.resource_name, campaign_conversion_goal.biddable FROM campaign_conversion_goal WHERE campaign.id = "+campaignID)
	if err != nil {
		return nil, fmt.Errorf("look up campaign %s conversion goals: %w", campaignID, err)
	}
	out := make([]campaignGoalRow, 0, len(rows))
	for _, raw := range rows {
		var row gaqlCampaignConversionGoalRow
		if err := json.Unmarshal(raw, &row); err != nil {
			return nil, fmt.Errorf("decode campaign %s conversion goal: %w", campaignID, err)
		}
		g := row.CampaignConversionGoal
		if err := c.validateResourceKind("campaignConversionGoals", g.ResourceName, false); err != nil {
			return nil, fmt.Errorf("look up campaign %s conversion goals: %w", campaignID, err)
		}
		parts := strings.Split(resourceID(g.ResourceName), "~")
		if parts[0] != campaignID {
			return nil, fmt.Errorf("look up campaign %s conversion goals: %q belongs to another campaign", campaignID, g.ResourceName)
		}
		if len(parts) != 3 {
			return nil, fmt.Errorf("look up campaign %s conversion goals: %q is not <campaign>~<category>~<origin>", campaignID, g.ResourceName)
		}
		out = append(out, campaignGoalRow{resourceName: g.ResourceName, goal: standardGoal{category: parts[1], origin: parts[2]}, biddable: g.Biddable})
	}
	return out, nil
}

// applyStandardCampaignGoal makes the campaign bid toward goal alone: its row for goal biddable,
// every other biddable row not, in one googleAds:mutate. It returns "" and no error, writing
// nothing, when the campaign has no row for goal, so the caller falls back to a custom goal.
func (c *Client) applyStandardCampaignGoal(ctx context.Context, campaignID string, plan biddingPlan, goal standardGoal, rows []campaignGoalRow) (string, error) {
	target := slices.IndexFunc(rows, func(r campaignGoalRow) bool { return r.goal == goal })
	if target < 0 {
		return "", nil
	}
	written := []string{rows[target].resourceName}
	ops := []goalMutateOperation{{CampaignConversionGoalOperation: &mutateOperation{
		Update:     campaignConversionGoalUpdate{ResourceName: rows[target].resourceName, Biddable: true},
		UpdateMask: "biddable",
	}}}
	for i, r := range rows {
		if i == target || !r.biddable {
			continue
		}
		written = append(written, r.resourceName)
		ops = append(ops, goalMutateOperation{CampaignConversionGoalOperation: &mutateOperation{
			Update:     campaignConversionGoalUpdate{ResourceName: r.resourceName, Biddable: false},
			UpdateMask: "biddable",
		}})
	}
	resp, retries, err := c.doRequestCounted(ctx, http.MethodPost, c.customerPath("googleAds:mutate"), goalMutateRequest{MutateOperations: ops}, true)
	if err != nil {
		err = retriedUnconfirmed("campaign conversion goal update", retries, err)
		if IsOutcomeUnconfirmed(err) {
			return "", fmt.Errorf("google-ads conversion goal UNCONFIRMED for campaign %s (the campaign may already bid only toward the account's %s goal; verify its conversion goals in Google Ads before retrying; %s): %w", campaignID, goal, goalStoppedHere, err)
		}
		return "", fmt.Errorf("google-ads conversion goal NOT applied to campaign %s (it bids toward the account's conversion goals until its %s goal is set as its only one in Google Ads; %s): %w", campaignID, goal, goalStoppedHere, err)
	}
	if !campaignGoalsConfirmed(resp, written) {
		return "", &unconfirmedGoalError{err: fmt.Errorf("google-ads conversion goal UNCONFIRMED for campaign %s (the update answered 2xx without naming each of its %d campaign goal(s); verify the campaign's conversion goals in Google Ads; %s)", campaignID, len(written), goalStoppedHere)}
	}
	others := len(written) - 1
	if !plan.biddingOptimizesConversions() {
		return fmt.Sprintf("Conversion goal applied: the account's %s goal (%d conversion action(s)) is this campaign's only goal (no custom goal created; %d other goal(s) set not biddable); its %s bidding does not optimize toward conversions", goal, len(plan.conversionActions), others, plan.describe()), nil
	}
	return fmt.Sprintf("Conversion goal applied: campaign optimizes toward the account's %s goal (%d conversion action(s)) and no other (no custom goal created; %d other goal(s) set not biddable)", goal, len(plan.conversionActions), others), nil
}

// campaignGoalsConfirmed reports whether a googleAds:mutate response names, in order, each campaign
// goal the request updated, and nothing else.
func campaignGoalsConfirmed(raw []byte, written []string) bool {
	var resp goalMutateResponse
	if err := json.Unmarshal(raw, &resp); err != nil || len(resp.MutateOperationResponses) != len(written) {
		return false
	}
	for i, rn := range written {
		got := resp.MutateOperationResponses[i].CampaignConversionGoalResult
		if got == nil || got.ResourceName != rn {
			return false
		}
	}
	return true
}
