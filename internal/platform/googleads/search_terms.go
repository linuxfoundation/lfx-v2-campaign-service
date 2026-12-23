// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// ---------------------------------------------------------------------------
// Search terms readback (#935, Google row G21): the queries that triggered ONE campaign's ads,
// read live from search_term_view so an operator can spot a wasteful one and add it as a
// negative keyword (add-negative-keywords) without opening Google Ads.
//
// Strictly read-only: two GAQL searches, nothing mutated and nothing persisted.
// ---------------------------------------------------------------------------

// maxSearchTermRows caps the read. The query orders by impressions and asks for one row more
// as the truncation probe, as GetAdStrength does. Google pages search results 10,000 rows at a
// time and documents no lower cap for search_term_view; this bound is ours, sized for a table
// an operator reads, and Truncated says when the campaign had more.
const maxSearchTermRows = 200

// Search term targeting statuses: Google's SearchTermTargetingStatusEnum (v23; unchanged at v26). A value outside
// it, UNSPECIFIED, or an omitted one is reported as UNKNOWN, so the API can declare a closed
// enum without a new upstream value failing the whole response.
const (
	SearchTermStatusAdded         = "ADDED"
	SearchTermStatusExcluded      = "EXCLUDED"
	SearchTermStatusAddedExcluded = "ADDED_EXCLUDED"
	SearchTermStatusNone          = "NONE"
	SearchTermStatusUnknown       = "UNKNOWN"
)

var searchTermStatusValues = map[string]struct{}{
	SearchTermStatusAdded: {}, SearchTermStatusExcluded: {}, SearchTermStatusAddedExcluded: {},
	SearchTermStatusNone: {}, SearchTermStatusUnknown: {},
}

// SearchTermRow is one search term's delivery in one ad group over the window.
type SearchTermRow struct {
	SearchTerm  string
	AdGroupID   string
	Status      string
	Impressions int64
	Clicks      int64
	CostMicros  int64
	Conversions float64
}

// SearchTerms is the whole readback for one campaign. Currency is customer.currency_code, ""
// when Google did not name one consistently. Truncated reports that the campaign had more terms
// than Rows carries.
type SearchTerms struct {
	CampaignID string
	Window     model.MonitorWindow
	Currency   string
	Rows       []SearchTermRow
	Truncated  bool
}

// gaqlSearchTermRow is one googleAds:search row of the search term query.
type gaqlSearchTermRow struct {
	Campaign struct {
		ID string `json:"id"`
	} `json:"campaign"`
	AdGroup struct {
		ID string `json:"id"`
	} `json:"adGroup"`
	Customer struct {
		CurrencyCode json.RawMessage `json:"currencyCode"`
	} `json:"customer"`
	SearchTermView struct {
		SearchTerm string  `json:"searchTerm"`
		Status     *string `json:"status"`
	} `json:"searchTermView"`
	Metrics gaqlMetricRowMetrics `json:"metrics"`
}

// SearchTermAdded reports whether Google already targets the term as a keyword.
func SearchTermAdded(status string) bool {
	return status == SearchTermStatusAdded || status == SearchTermStatusAddedExcluded
}

// SearchTermExcluded reports whether the term already matches a negative keyword.
func SearchTermExcluded(status string) bool {
	return status == SearchTermStatusExcluded || status == SearchTermStatusAddedExcluded
}

// GetSearchTerms reads the search terms of ONE campaign over window (the account monitor's
// trailing-days window, resolved by the caller from MonitorWindow).
//
// The campaign itself is read FIRST, as GetAdStrength does and for its reasons: only an ENABLED
// or PAUSED campaign is read, so one deleted or removed upstream is reported as gone rather than
// as a campaign with no search terms. Contract:
//
//   - a live campaign       -> (search terms, nil)
//   - absent or removed     -> (nil, nil)   — the caller reports the campaign as gone
//   - anything unverifiable -> (nil, error)
//
// segments.date is filtered by BETWEEN but not selected, so Google aggregates each term over the
// window: one row per (ad group, term). Every row is checked to name the requested campaign
// (assertCampaignInScope), because the customer is shared across foundations. A campaign type
// that has no search terms (Display, Demand Gen) answers an empty list.
func (c *Client) GetSearchTerms(ctx context.Context, campaignID string, window model.MonitorWindow) (*SearchTerms, error) {
	if err := c.validateAccountIDs(); err != nil {
		return nil, err
	}
	if window.Start.IsZero() || window.End.IsZero() || window.End.Before(window.Start) {
		return nil, fmt.Errorf("google-ads search terms: window %s..%s is not a valid date range",
			window.Start.Format("2006-01-02"), window.End.Format("2006-01-02"))
	}
	// Validated before interpolation: GAQL has no parameters.
	scope, inScope, err := campaignScopePredicate([]string{campaignID}, "get search terms")
	if err != nil {
		return nil, err
	}
	live, err := c.checkLiveCampaign(ctx, scope, inScope, "search terms")
	if err != nil || !live {
		return nil, err
	}

	query := fmt.Sprintf(
		"SELECT campaign.id, ad_group.id, customer.currency_code, "+
			"search_term_view.search_term, search_term_view.status, "+
			"metrics.impressions, metrics.clicks, metrics.cost_micros, metrics.conversions "+
			"FROM search_term_view "+
			"WHERE segments.date BETWEEN '%s' AND '%s' AND %s "+
			"ORDER BY metrics.impressions DESC "+
			"LIMIT %d",
		window.Start.Format("2006-01-02"), window.End.Format("2006-01-02"), scope, maxSearchTermRows+1,
	)
	rows, err := c.gaqlSearch(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("google-ads search terms: %w", err)
	}
	out := &SearchTerms{
		CampaignID: campaignID,
		Window:     window,
		Rows:       make([]SearchTermRow, 0, min(len(rows), maxSearchTermRows)),
	}
	seen := make(map[string]struct{}, len(rows))
	currencyOK := true
	// Every row is decoded and checked, the probe row included; only the append is capped, so
	// the one row that proves the filter was not honoured cannot skip the check.
	for i, raw := range rows {
		var row gaqlSearchTermRow
		if err := c.decodeGuardedRow(raw, i, "search terms", "search term", &row); err != nil {
			return nil, err
		}
		describe := fmt.Sprintf("get search terms: row %d", i)
		if err := assertCampaignInScope(row.Campaign.ID, inScope, describe); err != nil {
			return nil, err
		}
		if strings.TrimSpace(row.SearchTermView.SearchTerm) == "" {
			return nil, fmt.Errorf("google-ads search terms: row %d is missing its search term", i)
		}
		// The ad group id is published under the design's ^[1-9][0-9]{0,18}$, and a value outside
		// it would make the generated client reject the whole 200. Checked raw, as campaign ids are.
		if canonicalCampaignID(row.AdGroup.ID) == "" {
			return nil, fmt.Errorf("google-ads search terms: row %d has no canonical ad group id", i)
		}
		// Without a date segment a search term view is one row per ad group and term, so a
		// repeat means the rows are not what they seem; summing or dropping it would publish a
		// figure Google did not report.
		key := row.AdGroup.ID + "\x00" + row.SearchTermView.SearchTerm
		if _, dup := seen[key]; dup {
			return nil, fmt.Errorf("google-ads search terms: row %d repeats a search term in the same ad group; refusing to trust this response", i)
		}
		seen[key] = struct{}{}
		impressions, clicks, costMicros, conversions, err := parseRowMetrics(row.Metrics, describe)
		if err != nil {
			return nil, err
		}
		if impressions < 0 || clicks < 0 || costMicros < 0 {
			return nil, fmt.Errorf("%s: a negative metric; refusing to trust this response", describe)
		}
		code := model.NormalizeCurrencyCode(monitorCurrencyField(row.Customer.CurrencyCode))
		if code == "" || (i > 0 && code != out.Currency) {
			currencyOK = false
		}
		out.Currency = code
		if i >= maxSearchTermRows {
			out.Truncated = true
			continue
		}
		status := SearchTermStatusUnknown
		if s := normaliseClosedEnum(row.SearchTermView.Status, searchTermStatusValues); s != nil {
			status = *s
		}
		out.Rows = append(out.Rows, SearchTermRow{
			SearchTerm:  row.SearchTermView.SearchTerm,
			AdGroupID:   row.AdGroup.ID,
			Status:      status,
			Impressions: impressions,
			Clicks:      clicks,
			CostMicros:  costMicros,
			Conversions: conversions,
		})
	}
	if !currencyOK {
		out.Currency = ""
	}
	return out, nil
}

// checkLiveCampaign reports whether Google holds the scoped campaign ENABLED or PAUSED, the check
// GetAdStrength runs first: a campaign deleted or removed upstream is reported as gone (false,
// nil) rather than as one with nothing to report. op names the read in errors. Shared by the
// search terms and conversions by action reads.
func (c *Client) checkLiveCampaign(ctx context.Context, scope string, inScope map[string]struct{}, op string) (bool, error) {
	live := "('" + StatusEnabled + "', '" + StatusPaused + "')"
	campRows, err := c.gaqlSearch(ctx, "SELECT campaign.id FROM campaign WHERE "+scope+" AND campaign.status IN "+live)
	if err != nil {
		return false, fmt.Errorf("google-ads %s: %w", op, err)
	}
	if len(campRows) == 0 {
		return false, nil
	}
	if len(campRows) > 1 {
		return false, fmt.Errorf("google-ads %s: expected at most 1 campaign row, got %d; refusing to trust this response", op, len(campRows))
	}
	var camp gaqlAdStrengthCampaignRow
	if err := c.decodeGuardedRow(campRows[0], 0, op, "campaign", &camp); err != nil {
		return false, err
	}
	if err := assertCampaignInScope(camp.Campaign.ID, inScope, "get "+op+": campaign row"); err != nil {
		return false, err
	}
	return true, nil
}
