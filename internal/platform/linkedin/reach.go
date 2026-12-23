// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"encoding/json"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
)

// reachMaxDays is LinkedIn's documented limit on reach: approximateMemberReach "is only available
// when the number of days in the date range is less than or equal to 92 days" (Ads Reporting
// schema, li-lms-2026-11). A longer window is not asked for.
const reachMaxDays = 92

// readReach reads approximateMemberReach per pivot value over the query's window in its own Ad
// Analytics call (#931), keyed by the id after urnPrefix. It is BEST-EFFORT: it returns nil, and
// logs why, when the window exceeds LinkedIn's 92-day reach limit, when the read fails, or when
// the answer cannot be trusted whole; the caller then leaves reach and frequency absent. A pivot
// value LinkedIn reported without a usable reach (absent, null or negative) is left out of the
// map: not measured, never 0.
//
// Its own call, not a field of the main read, so that LinkedIn refusing reach for a window or a
// pivot can never cost a monitor read its spend, impressions and clicks.
func (c *Client) readReach(ctx context.Context, q sideReadQuery) map[string]int64 {
	if days := q.windowDays(); days < 1 || days > reachMaxDays {
		slog.DebugContext(ctx, "linkedin reach: not read; the window is outside LinkedIn's reach limit",
			"pivot", q.pivot, "days", days, "max_days", reachMaxDays)
		return nil
	}
	counts := c.readSideCounts(ctx, q, "reach", reachField)
	if counts == nil {
		return nil
	}
	return counts[reachField]
}

// reachField is the Ad Analytics reach metric.
const reachField = "approximateMemberReach"

// decodeReach decodes and checks a reach response on decodeSideCounts' terms. Pure.
func decodeReach(body []byte, urnPrefix string) (map[string]int64, error) {
	out, err := decodeSideCounts(body, urnPrefix, reachField)
	if err != nil {
		return nil, err
	}
	return out[reachField], nil
}

// wholeDecimalRE is a JSON number that is exactly a non-negative whole number: digits, optionally
// followed by a fractional part of zeros only. Matched on the TEXT, so no float rounding can turn a
// fraction (1.0000000000000001) or an underflow (-1e-400) into a count; an exponent is refused.
var wholeDecimalRE = regexp.MustCompile(`^([0-9]+)(?:\.0+)?$`)

// wholeCount reads one Ad Analytics count (approximateMemberReach, or an engagement count of
// #931). ok is false when it is absent, null, not a number, negative, not exactly a whole number,
// or past int64: none of those is a measured count. A long serialised as a whole double
// (41000.0) is the same count.
func wholeCount(raw json.RawMessage) (int64, bool) {
	m := wholeDecimalRE.FindStringSubmatch(strings.TrimSpace(string(raw)))
	if m == nil {
		return 0, false
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// FillAccountReach sets reach and frequency on the account monitor's rows (#931) with ONE more Ad
// Analytics call: pivot=CAMPAIGN, filtered by the account, over the window the rows were read for.
// Only rows the analytics read reported (Engagement set) are filled. Best-effort: a window over
// LinkedIn's 92-day reach limit, a failed read or an untrusted answer leaves every row's reach and
// frequency absent, and nothing fails. The dispatcher calls it only where the deployment opts in
// (LINKEDIN_ADS_REACH_ENABLED), as it calls FillCreativeCounts.
func (c *Client) FillAccountReach(ctx context.Context, accountID string, rows []AccountCampaignRow) {
	if ValidateAccountID(accountID) != nil || len(rows) == 0 {
		return
	}
	start, end, found := reportedRowsWindow(rows)
	if !found {
		return
	}
	reachByID := c.readReach(ctx, sideReadQuery{pivot: "CAMPAIGN", urnPrefix: campaignURNPrefix, accountID: accountID, start: start, end: end})
	for i := range rows {
		if rows[i].Engagement == nil {
			continue
		}
		if reach, ok := reachByID[rows[i].CampaignID]; ok {
			rows[i].Engagement.SetReach(reach, rows[i].Impressions)
		}
	}
}

// FillCreativeReach sets reach and frequency on a per-creative read's rows (#931) with ONE more Ad
// Analytics call: pivot=CREATIVE, filtered by the campaign and the account, over perf's window.
// Best-effort on FillAccountReach's terms, and gated by the dispatcher the same way.
func (c *Client) FillCreativeReach(ctx context.Context, accountID, campaignID string, perf *CreativePerformance) {
	if perf == nil || len(perf.Creatives) == 0 || ValidateAccountID(accountID) != nil || ValidateCampaignID(campaignID) != nil {
		return
	}
	reachByID := c.readReach(ctx, sideReadQuery{
		pivot: "CREATIVE", urnPrefix: creativeURNPrefix, accountID: accountID, campaignID: campaignID,
		start: perf.WindowStart, end: perf.WindowEnd,
	})
	for i := range perf.Creatives {
		if reach, ok := reachByID[perf.Creatives[i].CreativeID]; ok {
			perf.Creatives[i].Engagement.SetReach(reach, perf.Creatives[i].Impressions)
		}
	}
}

// wholeCountPtr is wholeCount as a pointer: nil when the value is not a measured count.
func wholeCountPtr(raw json.RawMessage) *int64 {
	n, ok := wholeCount(raw)
	if !ok {
		return nil
	}
	return &n
}
