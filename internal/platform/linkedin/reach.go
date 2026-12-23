// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/identityjson"
)

// reachMaxDays is LinkedIn's documented limit on reach: approximateMemberReach "is only available
// when the number of days in the date range is less than or equal to 92 days" (Ads Reporting
// schema, li-lms-2026-11). A longer window is not asked for.
const reachMaxDays = 92

// sideReadTimeout bounds each optional side read (reach, #931; the member counts, #1008) on its
// own, inside whatever is left of the caller's deadline: the read is optional, so a slow answer
// must not hold rows that are already read, or leave the reads that follow it (the creative read's
// currency) an expired context. A var so tests can shorten it.
var sideReadTimeout = 5 * time.Second

// errSideReadUntrusted marks a side-read answer readSideCounts will not report from. It is never
// returned to a caller: a side read is best-effort, so the answer is dropped and logged.
var errSideReadUntrusted = errors.New("optional analytics could not be trusted")

// reachQuery is one side read (reach, or the member counts): the pivot, the URN prefix its
// pivotValues carry, the account it is filtered by, optionally one campaign, and the window, both
// ends inclusive UTC days.
type reachQuery struct {
	pivot      string
	urnPrefix  string
	accountID  string
	campaignID string
	start, end time.Time
}

// windowDays is the number of UTC calendar days in [start, end], both inclusive.
func (q reachQuery) windowDays() int {
	s := time.Date(q.start.Year(), q.start.Month(), q.start.Day(), 0, 0, 0, 0, time.UTC)
	e := time.Date(q.end.Year(), q.end.Month(), q.end.Day(), 0, 0, 0, 0, time.UTC)
	return int(e.Sub(s).Hours()/24) + 1
}

// readReach reads approximateMemberReach per pivot value over the query's window in its own Ad
// Analytics call (#931), keyed by the id after urnPrefix. It is BEST-EFFORT: it returns nil, and
// logs why, when the window exceeds LinkedIn's 92-day reach limit, when the read fails, or when
// the answer cannot be trusted whole; the caller then leaves reach and frequency absent. A pivot
// value LinkedIn reported without a usable reach (absent, null or negative) is left out of the
// map: not measured, never 0.
//
// Its own call, not a field of the main read, so that LinkedIn refusing reach for a window or a
// pivot can never cost a monitor read its spend, impressions and clicks.
func (c *Client) readReach(ctx context.Context, q reachQuery) map[string]int64 {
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

// readSideCounts reads the given Ad Analytics count fields per pivot value over the query's window
// in ONE call of its own, bounded by sideReadTimeout, and returns them keyed by field, then by the
// id after urnPrefix. BEST-EFFORT: nil, logged under what, when the read fails or its answer
// cannot be trusted whole. A value that is not a measured count is left out: not measured, never 0.
func (c *Client) readSideCounts(ctx context.Context, q reachQuery, what string, fields ...string) map[string]map[string]int64 {
	u, err := url.Parse(c.baseURL + "/adAnalytics")
	if err != nil {
		slog.WarnContext(ctx, "linkedin "+what+": not read", "pivot", q.pivot, "error", err)
		return nil
	}
	// Every interpolated value is a constant, a date this client computed, or a query-escaped URN
	// of an id the caller validated.
	raw := "q=analytics" +
		"&pivot=" + q.pivot +
		"&timeGranularity=ALL" +
		"&dateRange=(start:" + restLiDate(q.start) + ",end:" + restLiDate(q.end) + ")"
	if q.campaignID != "" {
		raw += "&campaigns=List(" + url.QueryEscape(campaignURNPrefix+q.campaignID) + ")"
	}
	raw += "&accounts=List(" + url.QueryEscape("urn:li:sponsoredAccount:"+q.accountID) + ")" +
		"&fields=" + strings.Join(fields, ",") + ",pivotValues"
	u.RawQuery = raw

	sideCtx, cancel := context.WithTimeout(ctx, sideReadTimeout)
	defer cancel()
	body, err := c.getAdAnalyticsRaw(sideCtx, u.String())
	if err != nil {
		slog.WarnContext(ctx, "linkedin "+what+": not read; left absent", "pivot", q.pivot, "error", err)
		return nil
	}
	out, err := decodeSideCounts(body, q.urnPrefix, fields...)
	if err != nil {
		slog.WarnContext(ctx, "linkedin "+what+": answer refused; left absent", "pivot", q.pivot, "error", err)
		return nil
	}
	return out
}

// decodeReach decodes and checks a reach response on decodeSideCounts' terms. Pure.
func decodeReach(body []byte, urnPrefix string) (map[string]int64, error) {
	out, err := decodeSideCounts(body, urnPrefix, reachField)
	if err != nil {
		return nil, err
	}
	return out[reachField], nil
}

// decodeSideCounts decodes and checks a side-read response, keyed by field, then by id; every
// field has a map, empty when nothing measured it. Pure. The whole answer is refused (an error)
// when it repeats a key, offers a next page, reaches LinkedIn's element ceiling, or has an element
// that names no single id of the expected type or repeats one: any of those could attribute a
// count to the wrong row or read a partial answer as whole.
func decodeSideCounts(body []byte, urnPrefix string, fields ...string) (map[string]map[string]int64, error) {
	untrusted := func(format string, args ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{errSideReadUntrusted}, args...)...)
	}
	if err := identityjson.Check(body); err != nil {
		return nil, untrusted("the response repeats a key")
	}
	if err := refuseNextPage(body); err != nil {
		return nil, untrusted("%v", err)
	}
	var parsed struct {
		// Raw values, so an absent value, a null and a number can each be read on their own terms.
		Elements *[]map[string]json.RawMessage `json:"elements"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, untrusted("malformed JSON (%d bytes)", len(body))
	}
	if parsed.Elements == nil {
		return nil, untrusted("the response has no elements field")
	}
	if n := len(*parsed.Elements); n >= audienceMaxElements {
		return nil, untrusted("%d elements reaches LinkedIn's %d-element response ceiling", n, audienceMaxElements)
	}
	out := make(map[string]map[string]int64, len(fields))
	for _, f := range fields {
		out[f] = make(map[string]int64, len(*parsed.Elements))
	}
	seen := make(map[string]struct{}, len(*parsed.Elements))
	for i, el := range *parsed.Elements {
		var pivotValues []string
		if err := json.Unmarshal(el["pivotValues"], &pivotValues); err != nil || len(pivotValues) != 1 {
			return nil, untrusted("element %d does not name exactly 1 pivot value", i)
		}
		id, ok := strings.CutPrefix(pivotValues[0], urnPrefix)
		if !ok || !isPositiveLong(id) {
			// The value is not echoed: it is upstream text.
			return nil, untrusted("element %d does not name a row of the read's pivot", i)
		}
		if _, dup := seen[id]; dup {
			return nil, untrusted("element %d repeats a pivot value", i)
		}
		seen[id] = struct{}{}
		for _, f := range fields {
			if n, ok := wholeCount(el[f]); ok {
				out[f][id] = n
			}
		}
	}
	return out, nil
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
	reachByID := c.readReach(ctx, reachQuery{pivot: "CAMPAIGN", urnPrefix: campaignURNPrefix, accountID: accountID, start: start, end: end})
	for i := range rows {
		if rows[i].Engagement == nil {
			continue
		}
		if reach, ok := reachByID[rows[i].CampaignID]; ok {
			rows[i].Engagement.SetReach(reach, rows[i].Impressions)
		}
	}
}

// reportedRowsWindow is the window the monitor's analytics read covered, from the first row it
// reported (Engagement set); found is false when it reported none, so a side read has nothing to fill.
func reportedRowsWindow(rows []AccountCampaignRow) (start, end time.Time, found bool) {
	for _, r := range rows {
		if r.Engagement != nil && !r.windowStart.IsZero() {
			return r.windowStart, r.windowEnd, true
		}
	}
	return time.Time{}, time.Time{}, false
}

// FillCreativeReach sets reach and frequency on a per-creative read's rows (#931) with ONE more Ad
// Analytics call: pivot=CREATIVE, filtered by the campaign and the account, over perf's window.
// Best-effort on FillAccountReach's terms, and gated by the dispatcher the same way.
func (c *Client) FillCreativeReach(ctx context.Context, accountID, campaignID string, perf *CreativePerformance) {
	if perf == nil || len(perf.Creatives) == 0 || ValidateAccountID(accountID) != nil || ValidateCampaignID(campaignID) != nil {
		return
	}
	reachByID := c.readReach(ctx, reachQuery{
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
