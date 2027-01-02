// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// dailyPerformancePageSize rows a page; one row is one day.
	dailyPerformancePageSize = 500
	// dailyPerformanceMaxPages covers Meta's 37 months of insights (about 1,130 days) with room.
	dailyPerformanceMaxPages = 5
)

// ErrCampaignAccountMismatch marks a campaign Meta reports under a different ad account than the one
// the caller is scoped to. GET /{campaignID}/insights is NOT account-scoped, so this is the read's
// own provenance proof.
var ErrCampaignAccountMismatch = errors.New("meta: the campaign is reported under a different ad account")

// DailyPerformanceRow is one day's delivery, the day being the ad account's own (its time zone).
type DailyPerformanceRow struct {
	Date        time.Time
	Impressions int64
	Clicks      int64
	CostMicros  int64
	// Conversions is the count of the requested action type that day; nil when none was requested,
	// when Meta listed no such action that day, or when Meta's count is not a whole number (it can credit a fraction of a conversion).
	Conversions *int64
}

// DailyPerformance is a campaign's delivery per day over a window, oldest first. A day Meta reports
// no row for is absent. Currency is the rows' account_currency, "" when there are no rows.
type DailyPerformance struct {
	Currency string
	Days     []DailyPerformanceRow
}

// dailyInsightsPage is one page of a time_increment=1 Insights read. The counters are raw so an
// explicit null is not read as an omitted (zero) one, as in insightsResponse.
type dailyInsightsPage struct {
	Data *[]struct {
		CampaignID      string          `json:"campaign_id"`
		AccountID       string          `json:"account_id"`
		DateStart       string          `json:"date_start"`
		DateStop        string          `json:"date_stop"`
		AccountCurrency string          `json:"account_currency"`
		Impressions     json.RawMessage `json:"impressions"`
		Clicks          json.RawMessage `json:"clicks"`
		Spend           json.RawMessage `json:"spend"`
		Actions         json.RawMessage `json:"actions"`
	} `json:"data"`
	Paging struct {
		Cursors struct {
			After string `json:"after"`
		} `json:"cursors"`
		Next string `json:"next"`
	} `json:"paging"`
}

// CampaignDailyPerformance reads one campaign's delivery per day over start..end, both inclusive
// calendar days, with GET /{campaignID}/insights?time_range=…&time_increment=1. Meta reads the dates
// in the ad account's time zone. actionType, when not empty, is the Insights action_type whose count
// is reported as Conversions (ConversionActionType).
//
// Every row must name accountID; one under another account is ErrCampaignAccountMismatch. The path
// stays the campaign's rather than the account's with a campaign filter: there, a campaign of another
// account would answer with no rows, which reads as no delivery.
//
// All or nothing: a row naming another campaign or no account, a row that is not exactly one day inside the
// window, a repeated day, a malformed counter or currency, or paging that does not end fails the
// read. A trend with a silently missing or doubled day is worse than none.
func (c *Client) CampaignDailyPerformance(ctx context.Context, campaignID, accountID string, start, end time.Time, actionType string) (*DailyPerformance, error) {
	const op = "get campaign daily performance"
	if err := ValidateCampaignID(campaignID); err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	if err := ValidateAccountID(accountID); err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	since, until := start.Format(time.DateOnly), end.Format(time.DateOnly)
	if start.IsZero() || since > until {
		return nil, fmt.Errorf("%s: the window must start on or before its end", op)
	}
	fields := "campaign_id,account_id,impressions,clicks,spend,account_currency"
	if actionType != "" {
		fields += ",actions"
	}
	base := "/" + campaignID + "/insights?level=campaign&fields=" + fields +
		"&time_range=" + url.QueryEscape(`{"since":"`+since+`","until":"`+until+`"}`) +
		"&time_increment=1&limit=" + strconv.Itoa(dailyPerformancePageSize)

	out := &DailyPerformance{Days: []DailyPerformanceRow{}}
	seenDays := map[string]struct{}{}
	seenCursors := map[string]struct{}{}
	after := ""
	for page := 0; page < dailyPerformanceMaxPages; page++ {
		path := base
		if after != "" {
			path += "&after=" + url.QueryEscape(after)
		}
		malformed := func(format string, args ...any) error {
			return fmt.Errorf("%s: %w", op, &transportError{Method: http.MethodGet, Path: path, Err: fmt.Errorf(format, args...)})
		}
		// getChecked refuses a body that repeats a key: encoding/json would keep the last one.
		raw, err := c.getChecked(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", op, err)
		}
		var resp dailyInsightsPage
		if err := json.Unmarshal(raw, &resp); err != nil {
			// The decoder's message can quote a value; report the shape only.
			return nil, malformed("page %d is not an insights page of the expected shape", page)
		}
		if resp.Data == nil {
			return nil, malformed("insights returned a 2xx response with no data field")
		}
		for i, row := range *resp.Data {
			if row.CampaignID != campaignID {
				return nil, malformed("page %d row %d does not name this campaign (%d bytes)", page, i, len(row.CampaignID))
			}
			if canonicalAccountID(row.AccountID) == "" {
				return nil, malformed("page %d row %d has no readable account_id", page, i)
			}
			if !sameMetaAccount(row.AccountID, accountID) {
				return nil, fmt.Errorf("%s: page %d row %d: %w", op, page, i, ErrCampaignAccountMismatch)
			}
			day, derr := time.Parse(time.DateOnly, row.DateStart)
			if derr != nil || row.DateStop != row.DateStart {
				return nil, malformed("page %d row %d does not cover exactly one day", page, i)
			}
			if row.DateStart < since || row.DateStart > until {
				return nil, malformed("page %d row %d is outside the window", page, i)
			}
			if _, dup := seenDays[row.DateStart]; dup {
				return nil, malformed("page %d row %d repeats a day", page, i)
			}
			seenDays[row.DateStart] = struct{}{}
			if !currencyRE.MatchString(row.AccountCurrency) {
				return nil, malformed("page %d row %d: account_currency is not an ISO 4217 code (%d bytes)", page, i, len(row.AccountCurrency))
			}
			if out.Currency != "" && out.Currency != row.AccountCurrency {
				return nil, malformed("page %d row %d: rows report different account currencies", page, i)
			}
			out.Currency = row.AccountCurrency
			impressions, errI := rawCounter(row.Impressions, parseMetricInt)
			clicks, errC := rawCounter(row.Clicks, parseMetricInt)
			if errI != nil || errC != nil {
				return nil, malformed("page %d row %d: %s", page, i, malformedCounterSummary(errI, errC))
			}
			cost, errS := rawCounter(row.Spend, parseSpendMicros)
			if errS != nil {
				return nil, malformed("page %d row %d: spend: %w", page, i, errS)
			}
			d := DailyPerformanceRow{Date: day, Impressions: impressions, Clicks: clicks, CostMicros: cost}
			if actionType != "" {
				n, aerr := countAction(row.Actions, actionType)
				if aerr != nil {
					return nil, malformed("page %d row %d: %w", page, i, aerr)
				}
				if n != nil {
					d.Conversions = wholeCount(*n)
				}
			}
			out.Days = append(out.Days, d)
		}
		if resp.Paging.Next == "" {
			sort.Slice(out.Days, func(i, j int) bool { return out.Days[i].Date.Before(out.Days[j].Date) })
			return out, nil
		}
		after = strings.TrimSpace(resp.Paging.Cursors.After)
		if after == "" {
			return nil, fmt.Errorf("%s: %w", op, errors.New("insights has more pages but no cursor; cannot guarantee every day was read"))
		}
		if _, dup := seenCursors[after]; dup {
			return nil, fmt.Errorf("%s: %w", op, errors.New("insights paging did not terminate (repeated cursor)"))
		}
		seenCursors[after] = struct{}{}
	}
	return nil, fmt.Errorf("%s: insights exceeded %d pages; refusing a partial read", op, dailyPerformanceMaxPages)
}
