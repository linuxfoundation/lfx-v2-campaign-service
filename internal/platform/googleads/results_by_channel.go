// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// ---------------------------------------------------------------------------
// Results by channel (#1026, C12b): ONE Performance Max or Demand Gen campaign's delivery split by
// the Google network that served it (segments.ad_network_type: Search, YouTube, Display, Discover,
// Gmail, Maps and so on), so an operator can see where the money went without opening Google Ads.
//
// Strictly read-only: two GAQL searches, nothing mutated and nothing persisted.
// ---------------------------------------------------------------------------

// ErrResultsByChannelCampaignType reports that Google holds the campaign as a type this read
// does not serve (only PERFORMANCE_MAX and DEMAND_GEN). Refused, never answered with an empty list.
var ErrResultsByChannelCampaignType = errors.New("results by channel apply to Performance Max and Demand Gen campaigns only")

// maxResultsByChannelRows bounds the read, sent as LIMIT with one probe row more. AdNetworkTypeEnum
// has a dozen values at v26 and the query has no other segment, so more rows than this means the
// rows are not what they seem, and the read is refused rather than truncated.
const maxResultsByChannelRows = 50

// adNetworkTypeLabels maps Google's AdNetworkTypeEnum (v26) to the label a person reads. A value
// outside it is published as Google sent it, label included, so a network Google adds later is
// shown rather than dropped.
var adNetworkTypeLabels = map[string]string{
	"UNSPECIFIED":     "Not specified",
	"UNKNOWN":         "Unknown",
	"SEARCH":          "Google Search",
	"SEARCH_PARTNERS": "Search partners",
	"CONTENT":         "Display",
	"MIXED":           "Cross-network",
	"YOUTUBE":         "YouTube",
	"GOOGLE_TV":       "Google TV",
	// Historical only: since v20 Demand Gen stats use the granular networks.
	"GOOGLE_OWNED_CHANNELS": "Google owned channels (historical)",
	"GMAIL":                 "Gmail",
	"DISCOVER":              "Discover",
	"MAPS":                  "Maps",
}

// AdNetworkTypeLabel returns the readable label of a network, or the value itself when it is not
// one this service knows.
func AdNetworkTypeLabel(network string) string {
	if l, ok := adNetworkTypeLabels[network]; ok {
		return l
	}
	return network
}

// ChannelResultRow is one network's delivery over the window.
type ChannelResultRow struct {
	Network     string
	Label       string
	Impressions int64
	Clicks      int64
	CostMicros  int64
	Conversions float64
}

// ResultsByChannel is the whole readback for one campaign. CampaignType is Google's
// advertising_channel_type (PERFORMANCE_MAX or DEMAND_GEN). Currency is customer.currency_code,
// "" when Google did not name one consistently.
type ResultsByChannel struct {
	CampaignID   string
	CampaignType string
	Window       model.MonitorWindow
	Currency     string
	Rows         []ChannelResultRow
}

// gaqlResultsByChannelRow is one googleAds:search row of the by-channel query.
type gaqlResultsByChannelRow struct {
	Campaign struct {
		ID string `json:"id"`
	} `json:"campaign"`
	Customer struct {
		CurrencyCode json.RawMessage `json:"currencyCode"`
	} `json:"customer"`
	Segments struct {
		// Absent is UNSPECIFIED: proto3 JSON omits an enum's zero value.
		AdNetworkType string `json:"adNetworkType"`
	} `json:"segments"`
	Metrics gaqlMetricRowMetrics `json:"metrics"`
}

// GetResultsByChannel reads ONE Performance Max or Demand Gen campaign's delivery per network over
// window (the account monitor's trailing-days window, resolved by the caller from MonitorWindow).
//
// The campaign is checked live first (readLiveCampaign, with its channel type), with
// GetSearchTerms' contract:
//
//   - a live PMax or DG campaign -> (results by channel, nil)
//   - absent or removed          -> (nil, nil)   — the caller reports the campaign as gone
//   - another campaign type      -> (nil, ErrResultsByChannelCampaignType)
//   - anything unverifiable      -> (nil, error)
//
// Then one search on campaign segmented by segments.ad_network_type and filtered on
// segments.date BETWEEN without selecting the date, so Google aggregates over the window: one row
// per network. Every row must name the requested campaign (assertCampaignInScope).
func (c *Client) GetResultsByChannel(ctx context.Context, campaignID string, window model.MonitorWindow) (*ResultsByChannel, error) {
	const op = "results by channel"
	if err := c.validateAccountIDs(); err != nil {
		return nil, err
	}
	if window.Start.IsZero() || window.End.IsZero() || window.End.Before(window.Start) {
		return nil, fmt.Errorf("google-ads %s: window %s..%s is not a valid date range", op,
			window.Start.Format("2006-01-02"), window.End.Format("2006-01-02"))
	}
	// Validated before interpolation: GAQL has no parameters.
	scope, inScope, err := campaignScopePredicate([]string{campaignID}, "get "+op)
	if err != nil {
		return nil, err
	}
	live, channel, err := c.readLiveCampaign(ctx, scope, inScope, op, true)
	if err != nil || !live {
		return nil, err
	}
	if channel != advertisingChannelPerformanceMax && channel != advertisingChannelDemandGen {
		return nil, fmt.Errorf("google-ads %s: campaign %s is %s: %w", op, campaignID, channel, ErrResultsByChannelCampaignType)
	}

	rows, err := c.gaqlSearch(ctx, fmt.Sprintf(
		"SELECT campaign.id, customer.currency_code, segments.ad_network_type, "+
			"metrics.impressions, metrics.clicks, metrics.cost_micros, metrics.conversions "+
			"FROM campaign WHERE segments.date BETWEEN '%s' AND '%s' AND %s "+
			"ORDER BY metrics.impressions DESC LIMIT %d",
		window.Start.Format("2006-01-02"), window.End.Format("2006-01-02"), scope, maxResultsByChannelRows+1))
	if err != nil {
		return nil, fmt.Errorf("google-ads %s: %w", op, err)
	}
	if len(rows) > maxResultsByChannelRows {
		return nil, fmt.Errorf("google-ads %s: %d rows for one campaign; refusing to trust this response", op, len(rows))
	}
	out := &ResultsByChannel{
		CampaignID:   campaignID,
		CampaignType: channel,
		Window:       window,
		Rows:         make([]ChannelResultRow, 0, len(rows)),
	}
	seen := make(map[string]struct{}, len(rows))
	currencyOK := true
	for i, raw := range rows {
		var row gaqlResultsByChannelRow
		if err := c.decodeGuardedRow(raw, i, op, "network", &row); err != nil {
			return nil, err
		}
		describe := fmt.Sprintf("get %s: row %d", op, i)
		if err := assertCampaignInScope(row.Campaign.ID, inScope, describe); err != nil {
			return nil, err
		}
		network := strings.TrimSpace(row.Segments.AdNetworkType)
		if network == "" {
			network = "UNSPECIFIED"
		}
		// Without a date segment there is one row per network, so a repeat means the rows are not
		// what they seem; summing or dropping it would publish a figure Google did not report.
		if _, dup := seen[network]; dup {
			return nil, fmt.Errorf("%s: repeats a network; refusing to trust this response", describe)
		}
		seen[network] = struct{}{}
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
		out.Rows = append(out.Rows, ChannelResultRow{
			Network:     network,
			Label:       AdNetworkTypeLabel(network),
			Impressions: impressions,
			Clicks:      clicks,
			CostMicros:  costMicros,
			Conversions: conversions,
		})
	}
	if !currencyOK {
		out.Currency = ""
	}
	// Google orders by impressions; ties (several networks with none) are broken here by
	// network, so the published order does not depend on Google's.
	slices.SortStableFunc(out.Rows, func(a, b ChannelResultRow) int {
		return cmp.Or(cmp.Compare(b.Impressions, a.Impressions), cmp.Compare(a.Network, b.Network))
	})
	return out, nil
}
