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
// Performance Max (#1022, C12a): search_term_view aggregates by ad group and holds no PMax data,
// so a PMax campaign is read from campaign_search_term_view instead (v26: campaign-level, cost
// metrics included, Search and PMax). That view has no ad group and no status attribute, so a
// PMax row carries neither and the readback names them in MissingFields rather than reporting a
// zero, a false or UNKNOWN. It selects no keyword segment: Google documents that any keyword
// segment on this view drops every PMax row.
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

// The Google views a search terms readback is read from (SearchTerms.Source).
const (
	SearchTermSourceView         = "search_term_view"
	SearchTermSourceCampaignView = "campaign_search_term_view"
)

// The row fields campaign_search_term_view does not report, in wire names. Its four metrics are
// all selectable on the view at v26, so none of them is missing.
var campaignViewMissingFields = []string{"ad_group_id", "status", "added", "excluded"}

// SearchTermRow is one search term's delivery over the window: in one ad group for
// search_term_view, in the whole campaign for campaign_search_term_view, where AdGroupID and
// Status are "" because the view does not report them.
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
// than Rows carries. Source names the view read, and MissingFields the row fields that view does
// not report (never nil; empty for search_term_view).
type SearchTerms struct {
	CampaignID    string
	Window        model.MonitorWindow
	Currency      string
	Source        string
	MissingFields []string
	Rows          []SearchTermRow
	Truncated     bool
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
	CampaignSearchTermView struct {
		SearchTerm string `json:"searchTerm"`
	} `json:"campaignSearchTermView"`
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
// window: one row per (ad group, term), or per term for a PMax campaign, whose check reports
// PERFORMANCE_MAX and which is read from campaign_search_term_view. Every row is checked to name
// the requested campaign (assertCampaignInScope), because the customer is shared across
// foundations. A campaign type that has no search terms (Display, Demand Gen) answers an empty
// list.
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
	live, channel, err := c.readLiveCampaign(ctx, scope, inScope, "search terms", true)
	if err != nil || !live {
		return nil, err
	}
	pmax := channel == advertisingChannelPerformanceMax

	// The search_term_view query is byte-for-byte the one #935 shipped, so a Search read is
	// unchanged.
	selectFrom := "SELECT campaign.id, ad_group.id, customer.currency_code, " +
		"search_term_view.search_term, search_term_view.status, " +
		"metrics.impressions, metrics.clicks, metrics.cost_micros, metrics.conversions " +
		"FROM search_term_view "
	if pmax {
		selectFrom = "SELECT campaign.id, customer.currency_code, campaign_search_term_view.search_term, " +
			"metrics.impressions, metrics.clicks, metrics.cost_micros, metrics.conversions " +
			"FROM campaign_search_term_view "
	}
	query := fmt.Sprintf(
		"%s"+
			"WHERE segments.date BETWEEN '%s' AND '%s' AND %s "+
			"ORDER BY metrics.impressions DESC "+
			"LIMIT %d",
		selectFrom, window.Start.Format("2006-01-02"), window.End.Format("2006-01-02"), scope, maxSearchTermRows+1,
	)
	rows, err := c.gaqlSearch(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("google-ads search terms: %w", err)
	}
	out := &SearchTerms{
		CampaignID:    campaignID,
		Window:        window,
		Source:        SearchTermSourceView,
		MissingFields: []string{},
		Rows:          make([]SearchTermRow, 0, min(len(rows), maxSearchTermRows)),
	}
	if pmax {
		out.Source = SearchTermSourceCampaignView
		out.MissingFields = append([]string(nil), campaignViewMissingFields...)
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
		term, adGroupID, where := row.SearchTermView.SearchTerm, row.AdGroup.ID, " in the same ad group"
		if pmax {
			// No ad group on this view: one row per term for the whole campaign.
			term, adGroupID, where = row.CampaignSearchTermView.SearchTerm, "", ""
		}
		if strings.TrimSpace(term) == "" {
			return nil, fmt.Errorf("google-ads search terms: row %d is missing its search term", i)
		}
		// The ad group id is published under the design's ^[1-9][0-9]{0,18}$, and a value outside
		// it would make the generated client reject the whole 200. Checked raw, as campaign ids are.
		if !pmax && canonicalCampaignID(adGroupID) == "" {
			return nil, fmt.Errorf("google-ads search terms: row %d has no canonical ad group id", i)
		}
		// Without a date segment a search term view is one row per ad group and term (per term on
		// campaign_search_term_view), so a repeat means the rows are not what they seem; summing
		// or dropping it would publish a figure Google did not report.
		key := adGroupID + "\x00" + term
		if _, dup := seen[key]; dup {
			return nil, fmt.Errorf("google-ads search terms: row %d repeats a search term%s; refusing to trust this response", i, where)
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
		status := ""
		if !pmax {
			status = SearchTermStatusUnknown
			if s := normaliseClosedEnum(row.SearchTermView.Status, searchTermStatusValues); s != nil {
				status = *s
			}
		}
		out.Rows = append(out.Rows, SearchTermRow{
			SearchTerm:  term,
			AdGroupID:   adGroupID,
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
// nil) rather than as one with nothing to report. op names the read in errors. Used by the
// conversions by action read; the search terms read uses readLiveCampaign for the channel type.
func (c *Client) checkLiveCampaign(ctx context.Context, scope string, inScope map[string]struct{}, op string) (bool, error) {
	live, _, err := c.readLiveCampaign(ctx, scope, inScope, op, false)
	return live, err
}

// gaqlLiveCampaignRow is one row of readLiveCampaign's check.
type gaqlLiveCampaignRow struct {
	Campaign struct {
		ID                     string `json:"id"`
		AdvertisingChannelType string `json:"advertisingChannelType"`
	} `json:"campaign"`
}

// readLiveCampaign is checkLiveCampaign, and with withChannel it also selects and returns
// campaign.advertising_channel_type. A live row without one is refused rather than guessed: the
// caller picks the Google view by it.
func (c *Client) readLiveCampaign(ctx context.Context, scope string, inScope map[string]struct{}, op string, withChannel bool) (bool, string, error) {
	fields := "campaign.id"
	if withChannel {
		fields += ", campaign.advertising_channel_type"
	}
	live := "('" + StatusEnabled + "', '" + StatusPaused + "')"
	campRows, err := c.gaqlSearch(ctx, "SELECT "+fields+" FROM campaign WHERE "+scope+" AND campaign.status IN "+live)
	if err != nil {
		return false, "", fmt.Errorf("google-ads %s: %w", op, err)
	}
	if len(campRows) == 0 {
		return false, "", nil
	}
	if len(campRows) > 1 {
		return false, "", fmt.Errorf("google-ads %s: expected at most 1 campaign row, got %d; refusing to trust this response", op, len(campRows))
	}
	var camp gaqlLiveCampaignRow
	if err := c.decodeGuardedRow(campRows[0], 0, op, "campaign", &camp); err != nil {
		return false, "", err
	}
	if err := assertCampaignInScope(camp.Campaign.ID, inScope, "get "+op+": campaign row"); err != nil {
		return false, "", err
	}
	if withChannel && strings.TrimSpace(camp.Campaign.AdvertisingChannelType) == "" {
		return false, "", fmt.Errorf("google-ads %s: the campaign row has no advertising channel type; refusing to trust this response", op)
	}
	return true, camp.Campaign.AdvertisingChannelType, nil
}
