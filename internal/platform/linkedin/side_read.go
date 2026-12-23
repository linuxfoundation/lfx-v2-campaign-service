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
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/identityjson"
)

// Side reads: optional Ad Analytics counts read in a call of their own after a monitor or
// per-creative read, so that LinkedIn refusing one of them can never cost the main read its spend,
// impressions and clicks. Reach (#931, reach.go) and the member counts (#1008, member_counts.go).

// sideReadTimeout bounds each optional side read (reach, #931; the member counts, #1008) on its
// own, inside whatever is left of the caller's deadline: the read is optional, so a slow answer
// must not hold rows that are already read, or leave the reads that follow it (the creative read's
// currency) an expired context. A var so tests can shorten it.
var sideReadTimeout = 5 * time.Second

// errSideReadUntrusted marks a side-read answer readSideCounts will not report from. It is never
// returned to a caller: a side read is best-effort, so the answer is dropped and logged.
var errSideReadUntrusted = errors.New("optional analytics could not be trusted")

// sideReadQuery is one side read (reach, or the member counts): the pivot, the URN prefix its
// pivotValues carry, the account it is filtered by, optionally one campaign, and the window, both
// ends inclusive UTC days.
type sideReadQuery struct {
	pivot      string
	urnPrefix  string
	accountID  string
	campaignID string
	start, end time.Time
}

// windowDays is the number of UTC calendar days in [start, end], both inclusive.
func (q sideReadQuery) windowDays() int {
	s := time.Date(q.start.Year(), q.start.Month(), q.start.Day(), 0, 0, 0, 0, time.UTC)
	e := time.Date(q.end.Year(), q.end.Month(), q.end.Day(), 0, 0, 0, 0, time.UTC)
	return int(e.Sub(s).Hours()/24) + 1
}

// readSideCounts reads the given Ad Analytics count fields per pivot value over the query's window
// in ONE call of its own, bounded by sideReadTimeout, and returns them keyed by field, then by the
// id after urnPrefix. BEST-EFFORT: nil, logged under what, when the read fails or its answer
// cannot be trusted whole. A value that is not a measured count is left out: not measured, never 0.
func (c *Client) readSideCounts(ctx context.Context, q sideReadQuery, what string, fields ...string) map[string]map[string]int64 {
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
