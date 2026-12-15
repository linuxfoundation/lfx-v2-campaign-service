// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// AccountCampaignRow is one campaign read live from an ad account for the account-monitor
// endpoint, ported from lfx-self-serve's campaign-metrics.service.ts (getMonitorData /
// parseCampaignMetrics). Numeric fields carry Google Ads' own raw counters; the
// internal/service/rules layer computes pacing/action items from them.
type AccountCampaignRow struct {
	CampaignID      string
	Name            string
	Status          string
	IsSearchChannel bool
	Impressions     int64
	Clicks          int64
	Ctr             float64
	SpendUSD        float64
	Conversions     *float64
	BudgetDailyUSD  float64
	// CurrencyCode is customer.currency_code as Google returned it on this campaign's row(s): the
	// ad account's currency, which SpendUSD and BudgetDailyUSD are in despite their names (no FX
	// happens anywhere on this path). Unvalidated beyond being a JSON string; "" when any of the
	// campaign's rows sent none or a value that is not a string, and "" when several rows were
	// folded into one campaign and any two disagree — once cleared it stays cleared, so a later
	// row cannot restore a code an earlier row contradicted. The dispatcher decides whether the
	// account has one currency it can vouch for.
	CurrencyCode string
	// FetchFailed marks a row some part of whose upstream data could not be trusted: either its
	// GAQL metrics fields could not be parsed (round-19 review), or its campaign_budget.
	// amount_micros was present but unparseable alongside otherwise-good metrics (round-24/25
	// review) — see microsToUSD and the parse sites in ListAccountCampaigns below. In the budget
	// case, Impressions/Clicks/SpendUSD may be genuinely non-zero while BudgetDailyUSD is the
	// untrusted field.
	FetchFailed bool
}

// monitorGaqlRow mirrors gaqlMetricsRow's string-encoded-integer convention (see that
// type's doc comment) plus the campaign/budget fields the account-monitor query adds.
type monitorGaqlRow struct {
	// Customer.CurrencyCode is RAW and decoded on its own (monitorCurrencyField): it is optional,
	// and a value of the wrong JSON type must cost only the currency — decoded as a typed field it
	// would fail this whole row's decode, and with it the account's metrics read.
	Customer struct {
		CurrencyCode json.RawMessage `json:"currencyCode"`
	} `json:"customer"`
	Campaign struct {
		ID                     string `json:"id"`
		Name                   string `json:"name"`
		Status                 string `json:"status"`
		AdvertisingChannelType string `json:"advertisingChannelType"`
	} `json:"campaign"`
	CampaignBudget struct {
		AmountMicros string `json:"amountMicros"`
	} `json:"campaignBudget"`
	Metrics struct {
		Impressions string   `json:"impressions"`
		Clicks      string   `json:"clicks"`
		CostMicros  string   `json:"costMicros"`
		Conversions *float64 `json:"conversions"`
	} `json:"metrics"`
}

// monitorCurrencyField is customer.currency_code when the raw field is a JSON string, and "" for
// anything else: absent, null, a number, an object, an array or a boolean.
func monitorCurrencyField(raw json.RawMessage) string {
	var code string
	if len(raw) == 0 || json.Unmarshal(raw, &code) != nil {
		return "" // null unmarshals into a string as "", which is dropped too
	}
	return code
}

// ListAccountCampaigns ports getMonitorData: every campaign visible on customerID over an
// inclusive `days`-day window ending today (aggregated per campaign; segments.date is filtered
// by BETWEEN but never selected, so — same UNVERIFIED ASSUMPTION GetCampaignMetrics documents —
// Google Ads returns one row per campaign rather than one per day; enforced below exactly as
// GetCampaignMetrics enforces it for the single-campaign path, but per campaign.id rather than
// for the whole result set, since this query legitimately returns many campaigns).
//
// The window is rendered from the client's injected clock (c.now, not the wall clock) so it
// stays deterministic and testable — mirroring the equivalent Meta/LinkedIn fix (see
// TestListAccountCampaigns_UsesInjectedClockNotWallClock in this package and its siblings in
// internal/platform/meta and internal/platform/linkedin).
//
// customerID must already be digits-only (validated by gaqlSearchForCustomer); this method
// adds no additional validation of its own.
//
// days carries no such check here either: this client trusts days is already within the
// service layer's 7..90 bound (internal/service/connection_monitor.go's validateMonitorDays,
// itself mirroring the design layer's Minimum/Maximum) before it reaches the BETWEEN window
// below. That is a deliberate asymmetry, not an oversight, matching the Meta/LinkedIn
// siblings' equivalent comment — today's only caller is that service layer; a future
// non-HTTP caller of this package directly would need to add its own bound rather than rely
// on one here. An unchecked days <= 0 would silently invert the BETWEEN window rather than
// error.
func (c *Client) ListAccountCampaigns(ctx context.Context, customerID string, days int) ([]AccountCampaignRow, error) {
	return c.ListAccountCampaignsInWindow(ctx, customerID, c.MonitorWindow(days))
}

// MonitorWindow is the window ListAccountCampaigns reads for days, from the client's clock. A
// caller that makes a second read of the same window (the account-wide totals, #784) resolves it
// once here and passes it to both.
func (c *Client) MonitorWindow(days int) model.MonitorWindow {
	return model.NewMonitorWindow(c.now(), days)
}

// ListAccountCampaignsInWindow is ListAccountCampaigns over an already-resolved window.
func (c *Client) ListAccountCampaignsInWindow(ctx context.Context, customerID string, window model.MonitorWindow) ([]AccountCampaignRow, error) {
	startDate := window.Start.Format("2006-01-02")
	endDate := window.End.Format("2006-01-02")
	// The WHERE clause began as getMonitorData's GAQL query (campaign-metrics.service.ts):
	// channel type, status IN (ENABLED, PAUSED) and impressions>0. The channel-type and status
	// filters are load-bearing — dropping either widens this read to every campaign the account
	// has ever run (including years of REMOVED history) and defeats CampaignCount/campaigns-array
	// agreement downstream. #751 narrowed the status to ENABLED and dropped impressions>0 (below).
	//
	// The channel-type list is the ONE deliberate divergence from that mirror, and it tracks
	// the create paths rather than the BFF: this service now creates PERFORMANCE_MAX campaigns,
	// and a channel missing from this list is a campaign this service created that monitoring
	// reports as not existing — spend accruing against a campaign the operator is never shown.
	// A differential diff against the BFF is therefore expected to differ by exactly the
	// Performance Max, Video and Display rows, and only for an account that has one serving; that is the fix
	// being visible, not a port defect. Every future create path must add its type here in
	// the same commit.
	//
	// customer.currency_code is selected for the rule engine (#454): the budget and cost read
	// here are in the account's own currency, and the two monitor rules whose thresholds are
	// amounts of money are sized in it. customer is an attributed resource of campaign in
	// Google Ads API v23, so the field rides on every campaign row of this same query; no extra
	// request is made.
	//
	// #751: the account read returns every ENABLED campaign on the customer that has not ended,
	// whether or not it served in the window, and no PAUSED one. It filtered on metrics.impressions > 0 and
	// admitted PAUSED, so an enabled campaign with no delivery had no row and a paused one that
	// served had one. The status filter replaces the impressions filter, and the attribute-only
	// query ListAccountCampaignsIn makes for the scoped read (#744) adds each enabled campaign
	// that has no metrics in the window, with zero metrics. Only this account read changed: the
	// scoped read keeps monitorCampaignFilter, ENABLED and PAUSED alike.
	where := monitorChannelFilter + " AND " + monitorEnabledFilter
	query := fmt.Sprintf(
		monitorMetricsSelect+" FROM campaign WHERE segments.date BETWEEN '%s' AND '%s' AND "+where,
		startDate, endDate,
	)
	rows, err := c.readAccountMonitorRows(ctx, customerID, query)
	if err != nil {
		return nil, err
	}
	return c.appendUnservedMonitorRows(ctx, customerID, where, rows)
}

// appendUnservedMonitorRows runs the attribute-only account-monitor query for where (no date
// segment, so a campaign with no metrics in the window is still returned) and appends each of
// its campaigns that rows does not already hold. The metrics fields are absent from these rows,
// and parseMetricInt reads "" as 0, so each comes back with zero metrics and nil Conversions:
// nothing measured, nothing fabricated.
func (c *Client) appendUnservedMonitorRows(ctx context.Context, customerID, where string, rows []AccountCampaignRow) ([]AccountCampaignRow, error) {
	served := make(map[string]bool, len(rows))
	for _, r := range rows {
		served[r.CampaignID] = true
	}
	unserved, err := c.readAccountMonitorRows(ctx, customerID, monitorAttributeSelect+" FROM campaign WHERE "+where)
	if err != nil {
		return nil, err
	}
	for _, r := range unserved {
		if !served[r.CampaignID] {
			rows = append(rows, r)
		}
	}
	return rows, nil
}

const (
	// monitorAttributeSelect is the campaign and budget half of the account-monitor read: what a
	// campaign is, with no metrics. monitorMetricsSelect adds the window's metrics.
	monitorAttributeSelect = "SELECT customer.currency_code, campaign.id, campaign.name, campaign.status, " +
		"campaign.advertising_channel_type, campaign_budget.amount_micros"
	monitorMetricsSelect = monitorAttributeSelect + ", metrics.impressions, metrics.clicks, metrics.cost_micros, metrics.conversions"
	// monitorCampaignFilter is the scoped read's (ListAccountCampaignsIn) channel-type and status
	// filter: the project's own ENABLED and PAUSED campaigns. The account read keeps the same
	// channels but only ENABLED (monitorEnabledFilter, #751). See ListAccountCampaigns for why
	// each is there.
	monitorCampaignFilter = monitorChannelFilter + " AND campaign.status IN ('ENABLED', 'PAUSED')"
	// monitorChannelFilter is the channel-type half of monitorCampaignFilter. Every create path's
	// channel type must be in it (see ListAccountCampaigns).
	monitorChannelFilter = "campaign.advertising_channel_type IN ('SEARCH', 'DEMAND_GEN', 'PERFORMANCE_MAX', 'VIDEO', 'DISPLAY')"
	// monitorEnabledFilter is the account read's status filter (#751): enabled now, served or not.
	// A campaign past its end date keeps campaign.status ENABLED and only its serving_status turns
	// ENDED; the account read's old impressions > 0 filter kept those out, and without it the
	// attribute-only query would return every ended campaign the customer never removed.
	monitorEnabledFilter = "campaign.status = 'ENABLED' AND campaign.serving_status != 'ENDED'"
)

// ListAccountCampaignsIn is ListAccountCampaigns for the campaigns in campaignIDs only: the read a
// project-scoped monitor makes on a shared customer (#744). It differs from the account read in
// one way that matters: a campaign in campaignIDs that has not served in the window is still
// returned, as a row with zero metrics. Every campaign this service creates starts PAUSED, so
// the account read's impressions > 0 filter hid each one from its own project's monitor until it
// had delivered.
//
// Two queries, because GAQL returns no row at all for a campaign with no metrics on any date
// in a segments.date window: the metrics query (the account read's, with campaign.id IN (...)
// in place of impressions > 0), then an attribute-only query for the same ids with no date
// segment, whose campaigns missing from the first are appended with zero metrics. Both carry
// monitorCampaignFilter, so a REMOVED campaign or an unmonitored channel is not returned.
//
// Only ids in the canonical spelling of a positive int64 are sent (canonicalCampaignID): a
// Google Ads campaign id is one, nothing else belongs in the GAQL string, and a spelling such as
// "0111" would come back from Google as 111 and never match the scope. None left (nil or empty campaignIDs included) answers with no rows
// and no upstream call.
func (c *Client) ListAccountCampaignsIn(ctx context.Context, customerID string, days int, campaignIDs map[string]bool) ([]AccountCampaignRow, error) {
	ids := make([]string, 0, len(campaignIDs))
	for id, ok := range campaignIDs {
		if ok && canonicalCampaignID(id) != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return []AccountCampaignRow{}, nil
	}
	sort.Strings(ids)
	in := "campaign.id IN (" + strings.Join(ids, ", ") + ")"

	end := c.now().UTC()
	start := end.AddDate(0, 0, -(days - 1))
	metricsQuery := fmt.Sprintf(
		monitorMetricsSelect+" FROM campaign WHERE segments.date BETWEEN '%s' AND '%s' AND "+monitorCampaignFilter+" AND "+in,
		start.Format("2006-01-02"), end.Format("2006-01-02"),
	)
	rows, err := c.readAccountMonitorRows(ctx, customerID, metricsQuery)
	if err != nil {
		return nil, err
	}
	if len(rows) == len(ids) {
		return rows, nil
	}
	return c.appendUnservedMonitorRows(ctx, customerID, monitorCampaignFilter+" AND "+in, rows)
}

// readAccountMonitorRows runs one account-monitor query and folds its rows into one
// AccountCampaignRow per campaign, in first-seen order: the body ListAccountCampaigns and
// ListAccountCampaignsIn share. Every guard below was written for ListAccountCampaigns and its
// doc comments still name it.
func (c *Client) readAccountMonitorRows(ctx context.Context, customerID, query string) ([]AccountCampaignRow, error) {
	raw, err := c.gaqlSearchForCustomer(ctx, customerID, query)
	if err != nil {
		return nil, fmt.Errorf("list account campaigns: %w", err)
	}

	byID := make(map[string]*AccountCampaignRow)
	budgetTrusted := make(map[string]bool)
	order := make([]string, 0, len(raw))
	for _, r := range raw {
		var row monitorGaqlRow
		if err := json.Unmarshal(r, &row); err != nil {
			return nil, &transportError{
				Method: http.MethodPost,
				Path:   c.customerPath("googleAds:search"),
				Err:    fmt.Errorf("decode account monitor row: %w", err),
			}
		}
		id := row.Campaign.ID
		if id == "" {
			continue
		}
		existing, ok := byID[id]
		budgetUSD, budgetOK := microsToUSD(row.CampaignBudget.AmountMicros)
		currency := monitorCurrencyField(row.Customer.CurrencyCode)
		if !ok {
			existing = &AccountCampaignRow{
				CampaignID:      id,
				Name:            row.Campaign.Name,
				Status:          row.Campaign.Status,
				IsSearchChannel: row.Campaign.AdvertisingChannelType == "SEARCH",
				BudgetDailyUSD:  budgetUSD,
				CurrencyCode:    currency,
			}
			byID[id] = existing
			order = append(order, id)
			budgetTrusted[id] = budgetOK
		}
		if ok && currency != existing.CurrencyCode {
			// A later row that disagrees with the code held so far, or carries none, clears it.
			// Once "" it stays "": every later non-empty code differs from it, and an empty one
			// leaves it as it is.
			existing.CurrencyCode = ""
		}
		if ok && budgetOK && !budgetTrusted[id] {
			// The first-sighting row's budget failed to parse but this later row's parsed
			// fine — recover the real value instead of leaving BudgetDailyUSD stuck at 0
			// forever (round-29 review: the previous code only ever assigned BudgetDailyUSD
			// on first sighting, so a good later value was silently discarded even though it
			// was available; the campaign still reads FetchFailed=true below either way, so
			// no caller is misled about trust, only about the number itself).
			existing.BudgetDailyUSD = budgetUSD
			budgetTrusted[id] = true
		}
		if !budgetOK {
			// A present but unparseable amount_micros is malformed upstream data, not a
			// legitimate "no budget set" (that's the empty-string / -1-sentinel case, which
			// budgetOK still reports true for). Mark FetchFailed so the rule engine treats
			// this row's budget as unknown rather than a real $0 (round-24 review). Checked on
			// EVERY row, not only the first sighting: one row per campaign is an unverified
			// assumption (see the doc comment above), so should Google return several, a
			// malformed amount_micros on an intermediate row must still mark the campaign
			// FetchFailed even though some row's budget parsed fine and was assigned to
			// BudgetDailyUSD.
			existing.FetchFailed = true
		}
		impressions, errI := parseMetricInt(row.Metrics.Impressions)
		clicks, errC := parseMetricInt(row.Metrics.Clicks)
		cost, errCost := parseMetricInt(row.Metrics.CostMicros)
		if errI != nil || errC != nil || errCost != nil {
			// Mark the row FetchFailed rather than fail the whole account read; the campaign
			// still surfaces with its identity fields. Never fabricate a zero in their place
			// — leave the accumulator's numeric fields untouched for this row (round-19
			// review: this used to leave FetchFailed unset too, so the rule engine read the
			// zero-valued accumulator as a real "no delivery" measurement instead of unknown).
			existing.FetchFailed = true
			continue
		}
		existing.Impressions += impressions
		existing.Clicks += clicks
		existing.SpendUSD += float64(cost) / 1_000_000
		if row.Metrics.Conversions != nil {
			c := *row.Metrics.Conversions
			if existing.Conversions == nil {
				existing.Conversions = &c
			} else {
				*existing.Conversions += c
			}
		}
	}

	out := make([]AccountCampaignRow, 0, len(order))
	for _, id := range order {
		r := byID[id]
		if r.Impressions > 0 {
			r.Ctr = float64(r.Clicks) / float64(r.Impressions) * 100
		}
		out = append(out, *r)
	}
	return out, nil
}

// microsToUSD converts a Google Ads amount_micros string to whole currency units. An empty
// (or whitespace-only) string or Google's exact sentinel -1 (both meaning "no budget amount
// set") yield (0, true) — a legitimate zero budget, not a failure. A present but unparseable
// value, OR any other negative value (Google defines only -1, not "negative" in general, as the
// sentinel), yields (0, false): the caller must treat that as unknown, never as a real $0
// (round-24/27 review — see the FetchFailed comment at the call site in ListAccountCampaigns).
func microsToUSD(s string) (usd float64, ok bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, true
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, false
	}
	if n == -1 {
		return 0, true
	}
	if n < 0 {
		return 0, false
	}
	return float64(n) / 1_000_000, true
}

// AccountTotalsSourceCustomerMetrics names the Google Ads account-wide totals' source (#784): the
// customer-level metrics query ReadAccountDeliveryTotals makes.
const AccountTotalsSourceCustomerMetrics = "google_customer_metrics"

// ReadAccountDeliveryTotals is the account's whole delivery over window, the one the account read
// used (#784): one GAQL query FROM customer, which Google aggregates over
// every campaign on the customer whatever its status or channel, PAUSED, ENDED and REMOVED ones
// included. The account read itself returns only ENABLED campaigns that have not ended (#751), so
// its rows cannot supply this figure; the Google Ads UI's account total is this one.
//
// segments.date is filtered by BETWEEN but not selected, so Google returns one aggregated row, or
// none when nothing served (a zero total, as Google omits zero metrics). Several rows are summed.
// A row whose counters will not parse adds nothing and is counted in Unmeasured, the way
// readAccountMonitorRows marks a campaign row FetchFailed rather than failing the read.
// customer.currency_code rides on the same row, so the totals can name their currency when no
// listed campaign does; it is "" unless every row carries the same well-formed code.
func (c *Client) ReadAccountDeliveryTotals(ctx context.Context, customerID string, window model.MonitorWindow) (*model.AccountDeliveryTotals, error) {
	if window.End.Before(window.Start) {
		return nil, fmt.Errorf("read account delivery totals: the window ends before it starts")
	}
	query := fmt.Sprintf(
		"SELECT customer.currency_code, metrics.impressions, metrics.clicks, metrics.cost_micros, metrics.conversions FROM customer WHERE segments.date BETWEEN '%s' AND '%s'",
		window.Start.Format("2006-01-02"), window.End.Format("2006-01-02"),
	)
	raw, err := c.gaqlSearchForCustomer(ctx, customerID, query)
	if err != nil {
		return nil, fmt.Errorf("read account delivery totals: %w", err)
	}
	totals := &model.AccountDeliveryTotals{Source: AccountTotalsSourceCustomerMetrics}
	currencyOK := true
	for i, r := range raw {
		var row monitorGaqlRow
		if err := json.Unmarshal(r, &row); err != nil {
			totals.Unmeasured++
			currencyOK = false
			continue
		}
		code := model.NormalizeCurrencyCode(monitorCurrencyField(row.Customer.CurrencyCode))
		if code == "" || (i > 0 && code != totals.Currency) {
			currencyOK = false
		}
		totals.Currency = code
		impressions, errI := parseMetricInt(row.Metrics.Impressions)
		clicks, errC := parseMetricInt(row.Metrics.Clicks)
		cost, errCost := parseMetricInt(row.Metrics.CostMicros)
		if errI != nil || errC != nil || errCost != nil {
			totals.Unmeasured++
			continue
		}
		totals.Add(float64(cost)/1_000_000, impressions, clicks, row.Metrics.Conversions)
	}
	if !currencyOK {
		totals.Currency = ""
	}
	return totals, nil
}
