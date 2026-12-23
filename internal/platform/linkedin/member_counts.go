// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import "context"

// memberFollowsField and memberProfileClicksField are the Ad Analytics counts LinkedIn added in
// version 202610 (#1008): follows of the sponsored member's profile, and clicks on the profile of
// the member whose post the ad sponsors. Member profiles, not a company page; LinkedIn reports them
// only for Sponsored Updates such as Thought Leader Ads (memberFollows also for member follower ads).
const (
	memberFollowsField       = "memberFollows"
	memberProfileClicksField = "memberProfileClicks"
)

// FillAccountMemberCounts sets member-profile follows and clicks on the account monitor's rows
// (#1008) with ONE more Ad Analytics call: pivot=CAMPAIGN, filtered by the account, over the window
// the rows were read for. Only rows the analytics read reported (Engagement set) are filled.
//
// Its own call, as reach is (#931), and not a field of the main read: one field LinkedIn rejects
// fails a whole Ad Analytics read, so a rejection here must never cost the monitor its spend,
// impressions and clicks. Best-effort: a failed read or an untrusted answer leaves both counts
// absent on every row, and nothing fails. A campaign LinkedIn reports no value for (the ad type
// has none) keeps them absent: not measured, never 0. The dispatcher calls it only where the
// deployment opts in (LINKEDIN_ADS_MEMBER_METRICS_ENABLED).
func (c *Client) FillAccountMemberCounts(ctx context.Context, accountID string, rows []AccountCampaignRow) {
	if ValidateAccountID(accountID) != nil || len(rows) == 0 {
		return
	}
	start, end, found := reportedRowsWindow(rows)
	if !found {
		return
	}
	counts := c.readMemberCounts(ctx, sideReadQuery{pivot: "CAMPAIGN", urnPrefix: campaignURNPrefix, accountID: accountID, start: start, end: end})
	if counts == nil {
		return
	}
	for i := range rows {
		if rows[i].Engagement == nil {
			continue
		}
		rows[i].Engagement.MemberFollows = countPtr(counts[memberFollowsField], rows[i].CampaignID)
		rows[i].Engagement.MemberProfileClicks = countPtr(counts[memberProfileClicksField], rows[i].CampaignID)
	}
}

// FillCreativeMemberCounts sets member-profile follows and clicks on a per-creative read's rows
// (#1008) with ONE more Ad Analytics call: pivot=CREATIVE, filtered by the campaign and the
// account, over perf's window. Best-effort on FillAccountMemberCounts' terms, and gated by the
// dispatcher the same way.
func (c *Client) FillCreativeMemberCounts(ctx context.Context, accountID, campaignID string, perf *CreativePerformance) {
	if perf == nil || len(perf.Creatives) == 0 || ValidateAccountID(accountID) != nil || ValidateCampaignID(campaignID) != nil {
		return
	}
	counts := c.readMemberCounts(ctx, sideReadQuery{
		pivot: "CREATIVE", urnPrefix: creativeURNPrefix, accountID: accountID, campaignID: campaignID,
		start: perf.WindowStart, end: perf.WindowEnd,
	})
	if counts == nil {
		return
	}
	for i := range perf.Creatives {
		id := perf.Creatives[i].CreativeID
		perf.Creatives[i].Engagement.MemberFollows = countPtr(counts[memberFollowsField], id)
		perf.Creatives[i].Engagement.MemberProfileClicks = countPtr(counts[memberProfileClicksField], id)
	}
}

// readMemberCounts reads both member counts in one side read (readSideCounts' terms).
func (c *Client) readMemberCounts(ctx context.Context, q sideReadQuery) map[string]map[string]int64 {
	return c.readSideCounts(ctx, q, "member counts", memberFollowsField, memberProfileClicksField)
}

// countPtr is byID[id] as a pointer: nil when the id has no measured count.
func countPtr(byID map[string]int64, id string) *int64 {
	n, ok := byID[id]
	if !ok {
		return nil
	}
	return &n
}
