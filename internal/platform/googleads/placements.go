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
// Placements (#1028, C21, gap G22): where ONE Display, Demand Gen or Performance Max campaign's ads
// were shown (sites, apps, YouTube videos and channels), so an operator can spot a placement worth
// excluding without opening Google Ads.
//
// Display and Demand Gen are read from detail_placement_view (v26: attributed to ad group,
// campaign and customer; impressions, clicks, cost and conversions all selectable). Performance
// Max is read from performance_max_placement_view, whose only metric at v26 is
// metrics.impressions and which has no ad group: a PMax row carries impressions only, and the
// readback names the other fields in MissingFields rather than reporting a zero.
//
// Strictly read-only: two GAQL searches, nothing mutated and nothing persisted.
// ---------------------------------------------------------------------------

// ErrPlacementsCampaignType reports that Google holds the campaign as a type this read does not
// serve (only DISPLAY, DEMAND_GEN and PERFORMANCE_MAX). Refused, never answered with an empty list.
var ErrPlacementsCampaignType = errors.New("placements apply to Display, Demand Gen and Performance Max campaigns only")

// maxPlacementRows caps the read. The query orders by impressions and asks for one row more as
// the truncation probe, as GetSearchTerms does; Truncated says when the campaign had more.
const maxPlacementRows = 200

// The Google views a placements readback is read from (Placements.Source).
const (
	PlacementSourceDetailView = "detail_placement_view"
	PlacementSourcePMaxView   = "performance_max_placement_view"
)

// The row fields performance_max_placement_view does not report at v26, in wire names.
var pmaxPlacementMissingFields = []string{"ad_group_id", "clicks", "cost_micros", "conversions"}

// PlacementRow is one placement's delivery over the window: in one ad group on
// detail_placement_view, in the whole campaign on performance_max_placement_view, where AdGroupID
// is "" and Clicks, CostMicros and Conversions are nil because the view does not report them.
type PlacementRow struct {
	Placement     string
	PlacementType string
	DisplayName   string
	TargetURL     string
	AdGroupID     string
	Impressions   int64
	Clicks        *int64
	CostMicros    *int64
	Conversions   *float64
}

// Placements is the whole readback for one campaign. CampaignType is Google's
// advertising_channel_type. Currency is customer.currency_code, "" when Google did not name one
// consistently and always on the PMax view, which has no cost. Source names the view read, and
// MissingFields the row fields it does not report (never nil). Truncated reports that the
// campaign had more placements than Rows carries.
type Placements struct {
	CampaignID    string
	CampaignType  string
	Window        model.MonitorWindow
	Currency      string
	Source        string
	MissingFields []string
	Rows          []PlacementRow
	Truncated     bool
}

// gaqlPlacementViewFields is the attribute block both placement views share at v26.
type gaqlPlacementViewFields struct {
	Placement     string `json:"placement"`
	DisplayName   string `json:"displayName"`
	PlacementType string `json:"placementType"`
	TargetURL     string `json:"targetUrl"`
}

// gaqlPlacementRow is one googleAds:search row of either placement query.
type gaqlPlacementRow struct {
	Campaign struct {
		ID string `json:"id"`
	} `json:"campaign"`
	AdGroup struct {
		ID string `json:"id"`
	} `json:"adGroup"`
	Customer struct {
		CurrencyCode json.RawMessage `json:"currencyCode"`
	} `json:"customer"`
	DetailPlacementView         gaqlPlacementViewFields `json:"detailPlacementView"`
	PerformanceMaxPlacementView gaqlPlacementViewFields `json:"performanceMaxPlacementView"`
	Metrics                     gaqlMetricRowMetrics    `json:"metrics"`
}

// GetPlacements reads ONE Display, Demand Gen or Performance Max campaign's placements over
// window (the account monitor's trailing-days window, resolved by the caller from MonitorWindow).
//
// The campaign is checked live first (readLiveCampaign, with its channel type), with
// GetResultsByChannel's contract:
//
//   - a live Display, DG or PMax campaign -> (placements, nil)
//   - absent or removed                   -> (nil, nil)   — the caller reports the campaign as gone
//   - another campaign type               -> (nil, ErrPlacementsCampaignType)
//   - anything unverifiable               -> (nil, error)
//
// segments.date is filtered by BETWEEN but not selected, so Google aggregates each placement over
// the window: one row per (ad group, placement) on detail_placement_view, per placement on
// performance_max_placement_view. Every row must name the requested campaign.
func (c *Client) GetPlacements(ctx context.Context, campaignID string, window model.MonitorWindow) (*Placements, error) {
	const op = "placements"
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
	var pmax bool
	switch channel {
	case advertisingChannelDisplay, advertisingChannelDemandGen:
	case advertisingChannelPerformanceMax:
		pmax = true
	default:
		return nil, fmt.Errorf("google-ads %s: campaign %s is %s: %w", op, campaignID, channel, ErrPlacementsCampaignType)
	}

	selectFrom := "SELECT campaign.id, ad_group.id, customer.currency_code, detail_placement_view.placement, " +
		"detail_placement_view.display_name, detail_placement_view.placement_type, detail_placement_view.target_url, " +
		"metrics.impressions, metrics.clicks, metrics.cost_micros, metrics.conversions FROM detail_placement_view "
	if pmax {
		// impressions is the view's only metric at v26; asking for another is refused by Google.
		selectFrom = "SELECT campaign.id, performance_max_placement_view.placement, " +
			"performance_max_placement_view.display_name, performance_max_placement_view.placement_type, " +
			"performance_max_placement_view.target_url, metrics.impressions FROM performance_max_placement_view "
	}
	rows, err := c.gaqlSearch(ctx, fmt.Sprintf(
		"%sWHERE segments.date BETWEEN '%s' AND '%s' AND %s ORDER BY metrics.impressions DESC LIMIT %d",
		selectFrom, window.Start.Format("2006-01-02"), window.End.Format("2006-01-02"), scope, maxPlacementRows+1))
	if err != nil {
		return nil, fmt.Errorf("google-ads %s: %w", op, err)
	}
	out := &Placements{
		CampaignID:    campaignID,
		CampaignType:  channel,
		Window:        window,
		Source:        PlacementSourceDetailView,
		MissingFields: []string{},
		Rows:          make([]PlacementRow, 0, min(len(rows), maxPlacementRows)),
	}
	if pmax {
		out.Source = PlacementSourcePMaxView
		out.MissingFields = append([]string(nil), pmaxPlacementMissingFields...)
	}
	seen := make(map[string]struct{}, len(rows))
	currencyOK := !pmax
	// Every row is decoded and checked, the probe row included; only the append is capped.
	for i, raw := range rows {
		var row gaqlPlacementRow
		if err := c.decodeGuardedRow(raw, i, op, "placement", &row); err != nil {
			return nil, err
		}
		describe := fmt.Sprintf("get %s: row %d", op, i)
		if err := assertCampaignInScope(row.Campaign.ID, inScope, describe); err != nil {
			return nil, err
		}
		view, adGroupID, where := row.DetailPlacementView, row.AdGroup.ID, " in the same ad group"
		if pmax {
			view, adGroupID, where = row.PerformanceMaxPlacementView, "", ""
		}
		placement := strings.TrimSpace(view.Placement)
		if placement == "" {
			return nil, fmt.Errorf("%s: is missing its placement; refusing to trust this response", describe)
		}
		// Published under the design's ^[1-9][0-9]{0,18}$; checked raw, as campaign ids are.
		if !pmax && canonicalCampaignID(adGroupID) == "" {
			return nil, fmt.Errorf("%s: has no canonical ad group id", describe)
		}
		// Without a date segment there is one row per (ad group, placement), or per placement on
		// the PMax view, so a repeat means the rows are not what they seem; summing or dropping it
		// would publish a figure Google did not report.
		key := adGroupID + "\x00" + placement
		if _, dup := seen[key]; dup {
			return nil, fmt.Errorf("%s: repeats a placement%s; refusing to trust this response", describe, where)
		}
		seen[key] = struct{}{}
		placementType := strings.TrimSpace(view.PlacementType)
		if placementType == "" {
			// proto3 JSON omits an enum's zero value.
			placementType = "UNSPECIFIED"
		}
		pr := PlacementRow{
			Placement:     placement,
			PlacementType: placementType,
			DisplayName:   strings.TrimSpace(view.DisplayName),
			TargetURL:     strings.TrimSpace(view.TargetURL),
			AdGroupID:     adGroupID,
		}
		if pmax {
			impressions, perr := parseMetricInt(row.Metrics.Impressions)
			if perr != nil {
				return nil, fmt.Errorf("%s: unparseable metric field(s): impressions", describe)
			}
			if impressions < 0 {
				return nil, fmt.Errorf("%s: a negative metric; refusing to trust this response", describe)
			}
			pr.Impressions = impressions
		} else {
			impressions, clicks, costMicros, conversions, perr := parseRowMetrics(row.Metrics, describe)
			if perr != nil {
				return nil, perr
			}
			if impressions < 0 || clicks < 0 || costMicros < 0 {
				return nil, fmt.Errorf("%s: a negative metric; refusing to trust this response", describe)
			}
			pr.Impressions, pr.Clicks, pr.CostMicros, pr.Conversions = impressions, &clicks, &costMicros, &conversions
			code := model.NormalizeCurrencyCode(monitorCurrencyField(row.Customer.CurrencyCode))
			if code == "" || (i > 0 && code != out.Currency) {
				currencyOK = false
			}
			out.Currency = code
		}
		if i >= maxPlacementRows {
			out.Truncated = true
			continue
		}
		out.Rows = append(out.Rows, pr)
	}
	if !currencyOK {
		out.Currency = ""
	}
	// Google orders by impressions; ties are broken here by placement then ad group, so the
	// published order does not depend on Google's.
	slices.SortStableFunc(out.Rows, func(a, b PlacementRow) int {
		return cmp.Or(cmp.Compare(b.Impressions, a.Impressions), cmp.Compare(a.Placement, b.Placement), cmp.Compare(a.AdGroupID, b.AdGroupID))
	})
	return out, nil
}
