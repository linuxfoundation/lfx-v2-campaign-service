// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/identityjson"
)

// dailyPerformanceMaxElements is LinkedIn's documented Ad Analytics response ceiling ("Response is
// limited to 15,000 elements"; no pagination). A response that reaches it may have been cut off, so
// it is refused rather than reported in part. One campaign over at most 6 months of days stays far
// below it; the check is what keeps a cut-off answer from reading as whole if that ever changes.
const dailyPerformanceMaxElements = audienceMaxElements

// dailyPerformanceFields is the monitor's field set plus each element's dateRange, which names the
// day a DAILY element covers.
const dailyPerformanceFields = monitorAnalyticsFields + ",dateRange"

// ErrDailyPerformanceUntrusted marks a timeGranularity=DAILY answer this client refuses to report
// from: a repeated key, an element naming another campaign or none, a day that is missing, not a
// single day, outside the window or repeated, an offered next page, or a response at LinkedIn's
// element ceiling. Each would let a partial or ambiguous trend read as whole.
var ErrDailyPerformanceUntrusted = errors.New("daily performance analytics could not be trusted")

// DailyPerformanceRow is one UTC day's delivery, with the monitor's rules: Spend is
// costInLocalCurrency in the ad account's currency; SpendUnmeasured marks a null or unparseable one
// (Spend is then 0); Conversions, Leads and LeadFormOpens are nil when LinkedIn did not report them.
type DailyPerformanceRow struct {
	Date            time.Time
	Impressions     int64
	Clicks          int64
	Spend           float64
	SpendUnmeasured bool
	Conversions     *int64
	Leads           *int64
	LeadFormOpens   *int64
}

// DailyPerformance is a campaign's delivery per day over [WindowStart, WindowEnd], UTC calendar
// days, both inclusive.
type DailyPerformance struct {
	WindowStart time.Time
	WindowEnd   time.Time
	// Days are the days LinkedIn reported activity on, oldest first. A day with no delivery is
	// absent: LinkedIn omits it.
	Days []DailyPerformanceRow
}

// CampaignDailyPerformance reads one campaign's delivery per UTC day over start..end, both
// inclusive (#984), with one Ad Analytics Analytics-finder call: pivot=CAMPAIGN,
// timeGranularity=DAILY, filtered by the account AND the campaign, projecting the monitor's field
// set and dateRange. LinkedIn keeps daily data for 6 months; the service refuses an older start
// before this is called (resolveLinkedInReadWindow). A range that does not end after it starts is
// refused here too, as LinkedIn would refuse it.
func (c *Client) CampaignDailyPerformance(ctx context.Context, accountID, campaignID string, start, end time.Time) (*DailyPerformance, error) {
	if err := ValidateAccountID(accountID); err != nil {
		return nil, fmt.Errorf("read daily performance: %w", err)
	}
	if err := ValidateCampaignID(campaignID); err != nil {
		return nil, fmt.Errorf("read daily performance: %w", err)
	}
	start, end, err := utcDayRange(start, end)
	if err != nil {
		return nil, fmt.Errorf("read daily performance: %w", err)
	}
	u, err := url.Parse(c.baseURL + "/adAnalytics")
	if err != nil {
		return nil, fmt.Errorf("parse url: %w", err)
	}
	// Built as CampaignCreativePerformanceRange builds its query: every interpolated value is a
	// constant, a date this client computed, or a query-escaped URN of a validated id.
	u.RawQuery = "q=analytics" +
		"&pivot=CAMPAIGN" +
		"&timeGranularity=DAILY" +
		"&dateRange=(start:" + restLiDate(start) + ",end:" + restLiDate(end) + ")" +
		"&campaigns=List(" + url.QueryEscape(campaignURNPrefix+campaignID) + ")" +
		"&accounts=List(" + url.QueryEscape("urn:li:sponsoredAccount:"+accountID) + ")" +
		"&fields=" + dailyPerformanceFields

	body, err := c.getAdAnalyticsRaw(ctx, u.String())
	if err != nil {
		return nil, fmt.Errorf("read daily performance: %w", err)
	}
	days, err := decodeDailyPerformance(body, campaignID, start, end)
	if err != nil {
		return nil, fmt.Errorf("read daily performance: %w", err)
	}
	return &DailyPerformance{WindowStart: start, WindowEnd: end, Days: days}, nil
}

// restLiDay is a Rest.li Date as LinkedIn echoes it in an element's dateRange.
type restLiDay struct {
	Year  int `json:"year"`
	Month int `json:"month"`
	Day   int `json:"day"`
}

// utc is the day as a UTC midnight, ok false when it is not a real calendar day.
func (d *restLiDay) utc() (time.Time, bool) {
	if d == nil || d.Month < 1 || d.Month > 12 || d.Day < 1 {
		return time.Time{}, false
	}
	t := time.Date(d.Year, time.Month(d.Month), d.Day, 0, 0, 0, 0, time.UTC)
	return t, t.Day() == d.Day && int(t.Month()) == d.Month
}

// decodeDailyPerformance decodes and checks a pivot=CAMPAIGN, timeGranularity=DAILY response for
// campaignID over start..end. Pure.
func decodeDailyPerformance(body []byte, campaignID string, start, end time.Time) ([]DailyPerformanceRow, error) {
	untrusted := func(format string, args ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{ErrDailyPerformanceUntrusted}, args...)...)
	}
	// The creative read's checks on the raw bytes, for its reasons (decodeCreativePerformance).
	if err := identityjson.Check(body); err != nil {
		return nil, untrusted("the response repeats a key")
	}
	if err := refuseNextPage(body); err != nil {
		return nil, untrusted("%v", err)
	}
	if err := refuseNullCounts(body, ErrDailyPerformanceUntrusted); err != nil {
		return nil, err
	}
	rows, err := decodeAnalyticsPivotRows(body, "daily performance analytics")
	if err != nil {
		return nil, err
	}
	if len(rows) >= dailyPerformanceMaxElements {
		return nil, untrusted("%d elements reaches LinkedIn's %d-element response ceiling", len(rows), dailyPerformanceMaxElements)
	}
	// The days, in the same element order: decodeAnalyticsPivotRows does not read dateRange.
	var ranges struct {
		Elements []struct {
			DateRange *struct {
				Start *restLiDay `json:"start"`
				End   *restLiDay `json:"end"`
			} `json:"dateRange"`
		} `json:"elements"`
	}
	if err := json.Unmarshal(body, &ranges); err != nil || len(ranges.Elements) != len(rows) {
		return nil, untrusted("the elements' days could not be read")
	}
	out := make([]DailyPerformanceRow, 0, len(rows))
	seen := make(map[time.Time]struct{}, len(rows))
	for i, r := range rows {
		if r.PivotValueCount != 1 {
			return nil, untrusted("element %d names %d pivot values, want 1", i, r.PivotValueCount)
		}
		// The read is filtered to this campaign; an element naming another is not this campaign's
		// delivery. The value is not echoed: it is upstream text.
		if id, ok := strings.CutPrefix(r.PivotValue, campaignURNPrefix); !ok || id != campaignID {
			return nil, untrusted("element %d does not name this campaign", i)
		}
		dr := ranges.Elements[i].DateRange
		if dr == nil {
			return nil, untrusted("element %d names no day", i)
		}
		day, okStart := dr.Start.utc()
		last, okEnd := dr.End.utc()
		if !okStart || !okEnd || !day.Equal(last) {
			return nil, untrusted("element %d does not cover exactly one day", i)
		}
		if day.Before(start) || day.After(end) {
			return nil, untrusted("element %d is outside the window", i)
		}
		if _, dup := seen[day]; dup {
			// One element per day; a repeat would double-count.
			return nil, untrusted("element %d repeats a day", i)
		}
		seen[day] = struct{}{}
		// The creative read's count guards (decodeCreativePerformance).
		if r.Impressions < 0 || r.Clicks < 0 {
			return nil, untrusted("element %d reports negative impressions or clicks", i)
		}
		if r.Clicks > 0 && r.Impressions == 0 {
			return nil, untrusted("element %d reports clicks with zero impressions", i)
		}
		row := DailyPerformanceRow{
			Date:            day,
			Impressions:     r.Impressions,
			Clicks:          r.Clicks,
			Spend:           r.Spend,
			SpendUnmeasured: r.FetchFailed || r.CostNull,
			Leads:           r.Leads,
			LeadFormOpens:   r.LeadFormOpens,
		}
		if r.Conversions != nil && *r.Conversions >= 0 {
			n := int64(*r.Conversions)
			row.Conversions = &n
		}
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Date.Before(out[j].Date) })
	return out, nil
}
