// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// ---------------------------------------------------------------------------
// Conversions by conversion action (#952, Google row G20): ONE campaign's conversions split by
// the conversion action that recorded them, plus its view-through conversions, so an operator
// can see which goal (registration, page view, sign-up) a campaign is actually driving.
//
// Strictly read-only: three GAQL searches, nothing mutated and nothing persisted.
// ---------------------------------------------------------------------------

// maxConversionsByActionRows caps the read, with one probe row more for truncation, as the search
// terms read does. An account holds a few dozen actions at most; the bound is ours.
const maxConversionsByActionRows = 100

// ConversionActionRow is one conversion action's results over the window.
type ConversionActionRow struct {
	ConversionActionID string
	Name               string
	Conversions        float64
	AllConversions     float64
	ConversionsValue   float64
}

// ConversionsByAction is the whole readback for one campaign. Currency is customer.currency_code,
// "" when Google did not name one consistently. ViewThroughConversions is campaign-level, because
// Google cannot segment metrics.view_through_conversions by conversion action.
type ConversionsByAction struct {
	CampaignID             string
	Window                 model.MonitorWindow
	Currency               string
	ViewThroughConversions int64
	Rows                   []ConversionActionRow
	Truncated              bool
}

// gaqlConversionsByActionRow is one googleAds:search row of the per-action query. The three metrics
// are DOUBLE upstream, so they arrive as bare JSON numbers; an absent one is a measured 0 (proto3
// JSON omits defaults), as gaqlMetricRowMetrics explains.
type gaqlConversionsByActionRow struct {
	Campaign struct {
		ID string `json:"id"`
	} `json:"campaign"`
	Customer struct {
		CurrencyCode json.RawMessage `json:"currencyCode"`
	} `json:"customer"`
	Segments struct {
		ConversionAction     string `json:"conversionAction"`
		ConversionActionName string `json:"conversionActionName"`
	} `json:"segments"`
	Metrics struct {
		Conversions      float64 `json:"conversions"`
		AllConversions   float64 `json:"allConversions"`
		ConversionsValue float64 `json:"conversionsValue"`
	} `json:"metrics"`
}

// gaqlViewThroughRow is one googleAds:search row of the view-through query. The metric is INT64
// upstream, so REST string-encodes it.
type gaqlViewThroughRow struct {
	Campaign struct {
		ID string `json:"id"`
	} `json:"campaign"`
	Metrics struct {
		ViewThroughConversions string `json:"viewThroughConversions"`
	} `json:"metrics"`
}

// GetConversionsByAction reads ONE campaign's conversions per conversion action over window (the
// account monitor's trailing-days window, resolved by the caller from MonitorWindow).
//
// The campaign is checked live first (checkLiveCampaign), with GetSearchTerms' contract:
//
//   - a live campaign       -> (conversions by action, nil)
//   - absent or removed     -> (nil, nil)   — the caller reports the campaign as gone
//   - anything unverifiable -> (nil, error)
//
// Then two searches on campaign, both filtered on its id and on segments.date BETWEEN without
// selecting the date, so Google aggregates over the window: one segmented by
// segments.conversion_action (one row per action), one unsegmented for view-through conversions
// (at most one row), because view_through_conversions cannot be selected with that segment. Every
// row must name the requested campaign (assertCampaignInScope), and every action must belong to
// this client's customer.
func (c *Client) GetConversionsByAction(ctx context.Context, campaignID string, window model.MonitorWindow) (*ConversionsByAction, error) {
	const op = "conversions by action"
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
	live, err := c.checkLiveCampaign(ctx, scope, inScope, op)
	if err != nil || !live {
		return nil, err
	}
	between := fmt.Sprintf("segments.date BETWEEN '%s' AND '%s'", window.Start.Format("2006-01-02"), window.End.Format("2006-01-02"))

	rows, err := c.gaqlSearch(ctx, fmt.Sprintf(
		"SELECT campaign.id, customer.currency_code, segments.conversion_action, segments.conversion_action_name, "+
			"metrics.conversions, metrics.all_conversions, metrics.conversions_value "+
			"FROM campaign WHERE %s AND %s "+
			"ORDER BY metrics.conversions DESC LIMIT %d",
		between, scope, maxConversionsByActionRows+1))
	if err != nil {
		return nil, fmt.Errorf("google-ads %s: %w", op, err)
	}
	out := &ConversionsByAction{
		CampaignID: campaignID,
		Window:     window,
		Rows:       make([]ConversionActionRow, 0, min(len(rows), maxConversionsByActionRows)),
	}
	seen := make(map[string]struct{}, len(rows))
	currencyOK := true
	// Every row is decoded and checked, the probe row included; only the append is capped.
	for i, raw := range rows {
		var row gaqlConversionsByActionRow
		if err := c.decodeGuardedRow(raw, i, op, "conversion action", &row); err != nil {
			return nil, err
		}
		describe := fmt.Sprintf("get %s: row %d", op, i)
		if err := assertCampaignInScope(row.Campaign.ID, inScope, describe); err != nil {
			return nil, err
		}
		// The id is published under the design's ^[1-9][0-9]{0,18}$, which canonicalCampaignID checks
		// for any positive int64 id, not only a campaign's; an action of another customer would mean
		// the rows are not this campaign's.
		m := conversionActionResourceRE.FindStringSubmatch(row.Segments.ConversionAction)
		if m == nil || m[1] != c.CustomerID() || canonicalCampaignID(m[2]) == "" {
			return nil, fmt.Errorf("%s: no canonical conversion action of this customer", describe)
		}
		id := m[2]
		// Without a date segment there is one row per action, so a repeat means the rows are not
		// what they seem; summing or dropping it would publish a figure Google did not report.
		if _, dup := seen[id]; dup {
			return nil, fmt.Errorf("%s: repeats a conversion action; refusing to trust this response", describe)
		}
		seen[id] = struct{}{}
		if !isUsableMetricDouble(row.Metrics.Conversions) || !isUsableMetricDouble(row.Metrics.AllConversions) ||
			!isUsableMetricDouble(row.Metrics.ConversionsValue) {
			return nil, fmt.Errorf("%s: a conversion metric is not a usable figure", describe)
		}
		code := model.NormalizeCurrencyCode(monitorCurrencyField(row.Customer.CurrencyCode))
		if code == "" || (i > 0 && code != out.Currency) {
			currencyOK = false
		}
		out.Currency = code
		if i >= maxConversionsByActionRows {
			out.Truncated = true
			continue
		}
		out.Rows = append(out.Rows, ConversionActionRow{
			ConversionActionID: id,
			Name:               row.Segments.ConversionActionName,
			Conversions:        row.Metrics.Conversions,
			AllConversions:     row.Metrics.AllConversions,
			ConversionsValue:   row.Metrics.ConversionsValue,
		})
	}
	if !currencyOK {
		out.Currency = ""
	}
	// Google orders by conversions only; ties are broken here so the order is stable.
	slices.SortStableFunc(out.Rows, func(a, b ConversionActionRow) int {
		return cmp.Or(
			cmp.Compare(b.Conversions, a.Conversions),
			cmp.Compare(b.AllConversions, a.AllConversions),
			cmp.Compare(len(a.ConversionActionID), len(b.ConversionActionID)),
			cmp.Compare(a.ConversionActionID, b.ConversionActionID),
		)
	})

	vtRows, err := c.gaqlSearch(ctx, fmt.Sprintf(
		"SELECT campaign.id, metrics.view_through_conversions FROM campaign WHERE %s AND %s", between, scope))
	if err != nil {
		return nil, fmt.Errorf("google-ads %s: %w", op, err)
	}
	if len(vtRows) > 1 {
		return nil, fmt.Errorf("google-ads %s: expected at most 1 view-through row, got %d; refusing to trust this response", op, len(vtRows))
	}
	if len(vtRows) == 1 {
		var vt gaqlViewThroughRow
		if err := c.decodeGuardedRow(vtRows[0], 0, op, "view-through", &vt); err != nil {
			return nil, err
		}
		if err := assertCampaignInScope(vt.Campaign.ID, inScope, "get "+op+": view-through row"); err != nil {
			return nil, err
		}
		n, perr := parseMetricInt(vt.Metrics.ViewThroughConversions)
		if perr != nil || n < 0 {
			return nil, fmt.Errorf("google-ads %s: view-through conversions is not a usable count", op)
		}
		out.ViewThroughConversions = n
	}
	return out, nil
}
