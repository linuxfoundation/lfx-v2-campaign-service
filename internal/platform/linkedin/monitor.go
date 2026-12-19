// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/identityjson"
)

// AccountCampaignRow is one campaign read live from an ad account for the account-monitor
// endpoint, ported from lfx-self-serve's linkedin-ads.service.ts (getLinkedInAnalytics).
// The internal/service/rules layer computes pacing/action items from these raw fields.
//
// The BFF's per-creative metrics breakdown (a pivot=CREATIVE analytics read per campaign) is not
// part of this read. Its one use in the rules, the HIGH "No ad creatives" item, needs only whether
// an ACTIVE campaign holds any creative, which FillCreativeCounts reads into CreativeCount (#693);
// the breakdown itself is read on demand, one campaign at a time, by CampaignCreativePerformance
// (#917).
type AccountCampaignRow struct {
	CampaignID  string
	Name        string
	Status      string
	Impressions int64
	Clicks      int64
	Ctr         float64
	// Spend is Ad Analytics' costInLocalCurrency: the account's own currency, the same one its
	// budgets are in, so the two can be paced against each other on any account.
	Spend       float64
	Conversions *float64
	// Leads and LeadFormOpens are Ad Analytics' oneClickLeads and oneClickLeadFormOpens: lead gen
	// form submissions and form opens over the window (#820). nil when the analytics read did not
	// report the metric for this campaign (including a campaign with no activity in the window,
	// which LinkedIn omits from the pivot): not measured, never zero.
	Leads         *int64
	LeadFormOpens *int64
	// Engagement is the campaign's engagement counts, reach and frequency over the window (#931).
	// nil when the analytics read did not report the campaign, on Leads' terms; within it, reach
	// and frequency are nil when the separate reach read was not made, failed or was refused.
	Engagement  *model.LinkedInEngagement
	DailyBudget float64
	TotalBudget float64
	StartDate   string
	EndDate     string
	// SpendBeforeWindow is the campaign's spend from its start through the day before the
	// analytics window, read only for a lifetime budget with a daily cap and no end date that
	// started before the window (#636): what the pacing rule needs to know how much of the
	// total is left for the window. nil when it was not read or could not be trusted.
	SpendBeforeWindow *float64
	// CreativeCount is how many creatives the campaign holds, any status, set by
	// FillCreativeCounts on an ACTIVE campaign (#693). nil when it was not read or could not be
	// trusted: unknown, never zero.
	CreativeCount *int
	// windowStart and windowEnd are the analytics read's window, kept so FillAccountReach reads
	// reach over exactly the same days.
	windowStart, windowEnd time.Time
	// CreativeReview is whether the campaign's creatives are serving and why not, read from the
	// same finder response by FillCreativeCounts (#874). Set exactly when CreativeCount is set and
	// above zero; nil otherwise.
	CreativeReview *model.LinkedInCreativeReview
	// PacingUnknown is set on a row whose budget names a currency when the campaign list's
	// budgets disagree about the account's currency: which of them is in the spend's currency
	// cannot be told, so none is paced (see budgetCurrencies).
	PacingUnknown bool
	// budgetCurrencyNamed records that this row's dailyBudget or totalBudget carried a
	// currencyCode, so a disagreement elsewhere in the list can withhold its pacing.
	budgetCurrencyNamed bool
	// budgetCurrencyAmbiguous records that this row's budget currency cannot be read: a
	// currencyCode that is null or not a JSON string, or an element identityjson would not trust
	// (a repeated key, exact or case-folded, that encoding/json would silently resolve). Its
	// pacing is withheld whatever the rest of the list says.
	budgetCurrencyAmbiguous bool
	// identityUntrusted records that this row's campaign element failed identityjson (a repeated
	// key, exact or case-folded), so its decoded id and status may be merely the last of two —
	// `"status":"PAUSED","status":"ACTIVE"` reads as ACTIVE. Unlike budgetCurrencyAmbiguous it is
	// set whether or not the element carried a budget: FillCreativeCounts skips such a row, so a
	// campaign that may not be ACTIVE, or may not be this id, never reads a zero count and the
	// rules never raise "No ad creatives" on it (#693). Its other fields are kept as the monitor
	// has always shown them.
	identityUntrusted bool
	// FetchFailed marks a row this service could not read trustworthily: a malformed
	// dailyBudget/totalBudget amount from fetchAccountCampaignList, or an unparseable
	// costInLocalCurrency from the analytics pivot (monitorMetricsRow.FetchFailed, ORed in below). A
	// campaign the analytics pivot omits from a SUCCESSFUL response is NOT a fetch failure —
	// LinkedIn omits campaigns with no activity in the window, and the zero-value fields left
	// in place are the honest "no delivery" reading (see ListAccountCampaigns).
	FetchFailed bool
	// FailureClass is why FetchFailed is set. Every LinkedIn row failure is a value LinkedIn
	// returned that would not parse (a budget amount or costInLocalCurrency) — the analytics read is one
	// account-level call that fails the whole read rather than one row — so it is always decode.
	FailureClass model.MonitorFailureClass
}

// monitorPageSize is the finder page size for the account-scoped campaign list, the
// documented LinkedIn maximum for the adCampaigns search finder.
const monitorPageSize = 100

// monitorMaxPages bounds the campaign-list walk. Exceeding it is an error, matching this
// package's other paginated walks (listCreativeURNs, ListAdAccounts).
const monitorMaxPages = 50

// ListAccountCampaigns ports getLinkedInAnalytics: every ACTIVE/PAUSED campaign on
// accountID, merged with one account-level Ad Analytics pivot=CAMPAIGN read covering the
// last `days` days (getLinkedInAnalytics's own dateRangeParams(days) window).
//
// days is not re-validated here: this client trusts it is already within the service layer's
// 7..90 bound (internal/service/connection_monitor.go's validateMonitorDays, itself mirroring
// the design layer's Minimum/Maximum) before it reaches fetchAccountCampaignAnalytics' window
// arithmetic. That is a deliberate asymmetry, not an oversight — today's only caller is that
// service layer; a future non-HTTP caller of this package directly would need its own bound.
func (c *Client) ListAccountCampaigns(ctx context.Context, accountID string, days int) ([]AccountCampaignRow, error) {
	rows, _, err := c.ListAccountCampaignsWithCurrency(ctx, accountID, days)
	return rows, err
}

// ListAccountCampaignsWithCurrency is ListAccountCampaigns plus the currency the monitor's amounts
// are in, at no extra call: the currencyCode LinkedIn puts on every campaign's dailyBudget and
// totalBudget in the campaign list this read already walks. Spend is read as
// costInLocalCurrency — the account's currency — so spend and budgets share it on any account.
//
// The answer is that code when every budget the list carried named the same well-formed one. It
// is "" when the list carried no budget, when any budget omitted its code, when the code is not
// three upper-case letters, or when two budgets disagree. A disagreement also sets PacingUnknown
// on every row whose budget named a currency: one account has one currency, so the list cannot be
// trusted to say which budgets are in the spend's. None of these fails the read.
func (c *Client) ListAccountCampaignsWithCurrency(ctx context.Context, accountID string, days int) ([]AccountCampaignRow, string, error) {
	rows, currency, _, err := c.ListAccountCampaignsWithTotals(ctx, accountID, days)
	return rows, currency, err
}

// AccountTotalsSourceAnalyticsPivot names the LinkedIn account-wide totals' source (#784): the
// whole Ad Analytics pivot=CAMPAIGN read.
const AccountTotalsSourceAnalyticsPivot = "linkedin_analytics_pivot"

// ListAccountCampaignsWithTotals is ListAccountCampaignsWithCurrency plus the account's whole
// delivery over the window, at no extra call (#784). The campaign list asks only for ACTIVE and
// PAUSED campaigns, but the Ad Analytics pivot=CAMPAIGN read is filtered by the account alone, so
// it holds every campaign that delivered in the window: a COMPLETED or ARCHIVED one too, whose
// metrics the rows never carry. The totals sum that whole map. An element whose
// costInLocalCurrency would not parse adds its impressions and clicks but no spend, and is
// counted in Unmeasured.
func (c *Client) ListAccountCampaignsWithTotals(ctx context.Context, accountID string, days int) ([]AccountCampaignRow, string, *model.AccountDeliveryTotals, error) {
	// Same guard client.go:654 and targeting.go apply before interpolating an account/campaign
	// id into a URN or path: the Goa design layer's Pattern(`^[0-9]+$`) already rejects a
	// malformed id at the HTTP boundary, but this dispatcher method is also reachable directly
	// (e.g. from tests or a future non-HTTP caller), so it re-checks rather than trusting the
	// caller.
	if err := ValidateAccountID(accountID); err != nil {
		return nil, "", nil, err
	}
	campaigns, budgetCurrency, err := c.fetchAccountCampaignList(ctx, accountID)
	mismatch := budgetCurrency.disagree()
	if err != nil {
		return nil, "", nil, err
	}
	end := c.now().UTC()
	start := end.AddDate(0, 0, -(days - 1))
	metricsByID, err := c.fetchAccountCampaignAnalytics(ctx, accountID, start, end)
	if err != nil {
		return nil, "", nil, err
	}
	totals := &model.AccountDeliveryTotals{Source: AccountTotalsSourceAnalyticsPivot}
	for _, m := range metricsByID {
		totals.Add(m.Spend, m.Impressions, m.Clicks, m.Conversions)
		if m.FetchFailed {
			totals.Unmeasured++
		}
	}

	out := make([]AccountCampaignRow, 0, len(campaigns))
	for _, cm := range campaigns {
		row := cm
		if (mismatch && row.budgetCurrencyNamed) || row.budgetCurrencyAmbiguous {
			row.PacingUnknown = true
		}
		// A campaign absent from a SUCCESSFUL account-wide analytics response is not a fetch
		// failure: fetchAccountCampaignAnalytics is one account-level call that either returns
		// this whole map or a non-nil error above, and LinkedIn omits a campaign with no
		// activity in the window from its pivoted results entirely (round-19 review). Leaving
		// the row at its zero defaults reports the honest "no delivery" reading; only a
		// genuine per-row parse failure (m.FetchFailed, from a malformed costInLocalCurrency) marks the
		// row failed.
		//
		// row.FetchFailed may already be true from fetchAccountCampaignList's own budget parse
		// (a malformed dailyBudget/totalBudget amount) — OR it with m.FetchFailed rather than
		// overwrite, or a bad analytics read here would silently clear that earlier failure.
		if m, ok := metricsByID[cm.CampaignID]; ok {
			row.Impressions = m.Impressions
			row.Clicks = m.Clicks
			row.Spend = m.Spend
			row.Conversions = m.Conversions
			row.Leads = m.Leads
			row.LeadFormOpens = m.LeadFormOpens
			eng := m.Engagement
			row.Engagement = &eng
			row.FetchFailed = row.FetchFailed || m.FetchFailed
			if row.Impressions > 0 {
				row.Ctr = float64(row.Clicks) / float64(row.Impressions) * 100
			}
		}
		if row.FetchFailed {
			row.FailureClass = model.MonitorFailureDecode
		}
		row.windowStart, row.windowEnd = start, end
		out = append(out, row)
	}
	c.fillSpendBeforeWindow(ctx, accountID, out, start)
	return out, budgetCurrency.code(), totals, nil
}

// fillSpendBeforeWindow sets SpendBeforeWindow on every row that is a lifetime budget with a
// daily cap and no end date (#584) and started before windowStart, with ONE more account-level
// analytics read covering the earliest such start through the day before the window. A
// campaign cannot spend before it starts, so the account-wide sum since the earliest start is
// each campaign's own spend since its start.
//
// The pacing rule caps a capped, no-end campaign's window at what remains of its total
// (#636). Without this figure it can only cap at the whole total, and the window in which the
// campaign spends its last dollars reads as underspending.
//
// It is best-effort: the window's own read has already succeeded, and losing this figure only
// returns the rule to its whole-total cap, so a failure is logged and the rows are returned
// without it rather than failing the monitor. A campaign absent from a successful response had
// no delivery before the window (LinkedIn omits those, see ListAccountCampaignsWithCurrency); a
// row whose spend would not parse is left nil.
func (c *Client) fillSpendBeforeWindow(ctx context.Context, accountID string, rows []AccountCampaignRow, windowStart time.Time) {
	windowStart = time.Date(windowStart.Year(), windowStart.Month(), windowStart.Day(), 0, 0, 0, 0, time.UTC)
	var earliest time.Time
	var need []int
	for i, r := range rows {
		if r.FetchFailed || r.PacingUnknown || r.DailyBudget <= 0 || r.TotalBudget <= 0 || r.EndDate != "" {
			continue
		}
		started, err := time.Parse("2006-01-02", r.StartDate)
		if err != nil || !started.Before(windowStart) {
			continue
		}
		need = append(need, i)
		if earliest.IsZero() || started.Before(earliest) {
			earliest = started
		}
	}
	if len(need) == 0 {
		return
	}
	before, err := c.fetchAccountCampaignAnalytics(ctx, accountID, earliest, windowStart.AddDate(0, 0, -1))
	if err != nil {
		slog.WarnContext(ctx, "linkedin monitor: spend before the window was not read; capped campaigns with no end are paced against their whole total",
			"account_id", accountID, "error", err)
		return
	}
	for _, i := range need {
		m, ok := before[rows[i].CampaignID]
		if ok && m.FetchFailed {
			continue
		}
		var spent float64
		if ok {
			spent = m.Spend
		}
		rows[i].SpendBeforeWindow = &spent
	}
}

// ListAccountCampaignRefs is the campaign list ListAccountCampaigns walks, without the analytics
// read: every ACTIVE/PAUSED campaign on accountID with its id, name and status (the other fields
// of each row are whatever the list carried). It backs the adoption candidate list (#581), which
// needs to name campaigns, not report on them, so it costs no Ad Analytics call.
//
// The monitor tolerates a page it cannot fully trust (it withholds only the currency); a list of
// campaigns offered for adoption cannot, because each row is a choice a caller acts on. So every
// row must carry a valid campaign id, a non-blank name and a status of ACTIVE or PAUSED (the
// finder's own filter: anything else means the filter was not honoured), no id may appear twice,
// and every page must pass identityjson (a repeated key would make the decoded id, name or status
// merely the last of two). Any violation refuses the whole list with ErrUntrustworthyCampaignList,
// which the service's discovery classifier answers as 503.
func (c *Client) ListAccountCampaignRefs(ctx context.Context, accountID string) ([]AccountCampaignRow, error) {
	if err := ValidateAccountID(accountID); err != nil {
		return nil, err
	}
	rows, read, err := c.fetchAccountCampaignList(ctx, accountID)
	if err != nil {
		return nil, err
	}
	if read.pageUntrusted {
		return nil, fmt.Errorf("%w: a page repeats a key", ErrUntrustworthyCampaignList)
	}
	seen := make(map[string]struct{}, len(rows))
	for i, r := range rows {
		if ValidateCampaignID(r.CampaignID) != nil {
			return nil, fmt.Errorf("%w: campaign %d has no valid id", ErrUntrustworthyCampaignList, i)
		}
		if strings.TrimSpace(r.Name) == "" {
			return nil, fmt.Errorf("%w: campaign %s has no name", ErrUntrustworthyCampaignList, r.CampaignID)
		}
		if r.Status != "ACTIVE" && r.Status != "PAUSED" {
			return nil, fmt.Errorf("%w: campaign %s is not ACTIVE or PAUSED", ErrUntrustworthyCampaignList, r.CampaignID)
		}
		if _, dup := seen[r.CampaignID]; dup {
			return nil, fmt.Errorf("%w: campaign %s is listed twice", ErrUntrustworthyCampaignList, r.CampaignID)
		}
		seen[r.CampaignID] = struct{}{}
	}
	return rows, nil
}

// ErrUntrustworthyCampaignList is ListAccountCampaignRefs' refusal of a campaign list it cannot
// offer as adoption candidates. It is an upstream fault, not the caller's or the connection's.
var ErrUntrustworthyCampaignList = errors.New("list account campaigns: the campaign list cannot be trusted")

// fetchAccountCampaignList walks GET /adAccounts/{id}/adCampaigns?q=search over
// ACTIVE/PAUSED campaigns, decoding the budget/schedule fields the shared responseElement
// type does not carry — this uses its own response shape rather than doRequest's
// linkedInResponse for that reason.
//
// It also returns what the budgets said about the account's currency: every dailyBudget and
// totalBudget object carries a currencyCode, which is the account's (see
// ListAccountCampaignsWithCurrency for what the monitor makes of it).
func (c *Client) fetchAccountCampaignList(ctx context.Context, accountID string) ([]AccountCampaignRow, budgetCurrencies, error) {
	nestedPath := "adAccounts/" + accountID + "/adCampaigns"
	var out []AccountCampaignRow
	var currencies budgetCurrencies
	pageToken := ""
	for page := 0; page < monitorMaxPages; page++ {
		// Rest.li 2.0 nested literal, mirroring findByName's
		// "(name:(values:List(...)))" pattern (client.go:1444) — NOT flat
		// bracket-indexed query keys, which LinkedIn's finder does not parse.
		params := map[string]string{
			"q":        "search",
			"search":   "(status:(values:List(ACTIVE,PAUSED)))",
			"pageSize": strconv.Itoa(monitorPageSize),
		}
		if pageToken != "" {
			params["pageToken"] = pageToken
		}
		var resp struct {
			// Elements stay RAW so each can be checked with identityjson and decoded on its own.
			Elements *[]json.RawMessage `json:"elements"`
			Metadata *linkedInMetadata  `json:"metadata"`
		}
		// The page is fetched RAW and checked with identityjson before it is decoded, as the
		// Meta audience read's pages are: encoding/json resolves a repeated key — exact or
		// case-folded — in favour of the last value with no error, so a budget carrying
		// `"currencyCode":"USD","CurrencyCode":"EUR"` would read as EUR. An untrusted page does
		// not fail the monitor (its rows were read this way before the currency existed); it
		// withholds the account currency, and an untrusted ELEMENT also withholds that
		// campaign's pacing, since its budget's currency is ambiguous.
		var page json.RawMessage
		if err := c.doMonitorGET(ctx, nestedPath, params, &page); err != nil {
			return nil, budgetCurrencies{}, fmt.Errorf("list account campaigns: %w", err)
		}
		pageTrusted := identityjson.Check(page) == nil
		if !pageTrusted {
			currencies.unusable = true
			currencies.pageUntrusted = true
		}
		if err := json.Unmarshal(page, &resp); err != nil {
			return nil, budgetCurrencies{}, fmt.Errorf("list account campaigns: response is not a campaign page of the expected shape")
		}
		if resp.Elements == nil {
			return nil, budgetCurrencies{}, fmt.Errorf("list account campaigns: response has no elements field")
		}
		for _, raw := range *resp.Elements {
			var el monitorCampaignElement
			if err := json.Unmarshal(raw, &el); err != nil {
				return nil, budgetCurrencies{}, fmt.Errorf("list account campaigns: an element is not a campaign of the expected shape")
			}
			row := AccountCampaignRow{CampaignID: el.ID.String(), Name: el.Name, Status: el.Status}
			// An element identityjson refuses has no currency this read can believe — the decoded
			// one is merely the last of a repeated key — so it is not folded into the account's
			// set, which is withheld anyway (pageTrusted is false), and its pacing is withheld.
			elTrusted := pageTrusted || identityjson.Check(raw) == nil
			row.identityUntrusted = !elTrusted
			if !elTrusted && (el.DailyBudget != nil || el.TotalBudget != nil) {
				row.budgetCurrencyAmbiguous = true
			}
			if el.DailyBudget != nil {
				if elTrusted {
					named, usable := currencies.observe(el.DailyBudget.CurrencyCode)
					row.budgetCurrencyNamed = row.budgetCurrencyNamed || named
					row.budgetCurrencyAmbiguous = row.budgetCurrencyAmbiguous || !usable
				}
				if v, ok := parseUSDAmount(el.DailyBudget.Amount); ok {
					row.DailyBudget = v
				} else {
					row.FetchFailed = true
				}
			}
			if el.TotalBudget != nil {
				if elTrusted {
					named, usable := currencies.observe(el.TotalBudget.CurrencyCode)
					row.budgetCurrencyNamed = row.budgetCurrencyNamed || named
					row.budgetCurrencyAmbiguous = row.budgetCurrencyAmbiguous || !usable
				}
				if v, ok := parseUSDAmount(el.TotalBudget.Amount); ok {
					row.TotalBudget = v
				} else {
					row.FetchFailed = true
				}
			}
			if el.RunSchedule != nil {
				if el.RunSchedule.Start > 0 {
					row.StartDate = time.UnixMilli(el.RunSchedule.Start).UTC().Format("2006-01-02")
				}
				if el.RunSchedule.End > 0 {
					row.EndDate = time.UnixMilli(el.RunSchedule.End).UTC().Format("2006-01-02")
				}
			}
			out = append(out, row)
		}
		// An ABSENT metadata block is not an exhausted cursor — mirrors the same false-absence
		// guard in accounts.go's adAccount picker (accounts.go:202-211), though only that half of
		// it: unlike accounts.go, this loop has no seen-cursor dedup, so a server that repeats a
		// pageToken is only bounded by monitorMaxPages below, not caught immediately. Without the
		// metadata check, a malformed or truncated intermediate page reads as "no more pages" and
		// silently returns a partial campaign list as a complete one (round-24 review).
		if resp.Metadata == nil {
			return nil, budgetCurrencies{}, fmt.Errorf("list account campaigns: response has no metadata; cannot confirm all campaigns were enumerated")
		}
		if resp.Metadata.NextPageToken == "" {
			return out, currencies, nil
		}
		pageToken = resp.Metadata.NextPageToken
	}
	return nil, budgetCurrencies{}, fmt.Errorf("list account campaigns: exceeded %d pages", monitorMaxPages)
}

// monitorCampaignElement is one element of the campaign list, decoded only after the element
// has been checked. Each budget's currencyCode is RAW and decoded on its own
// (budgetCurrencies.observe), so a value of the wrong JSON type costs only the currency and that
// campaign's pacing — never the element, the page or the read.
type monitorCampaignElement struct {
	ID          flexibleID      `json:"id"`
	Name        string          `json:"name"`
	Status      string          `json:"status"`
	DailyBudget *monitorBudget  `json:"dailyBudget"`
	TotalBudget *monitorBudget  `json:"totalBudget"`
	RunSchedule *monitorRunTime `json:"runSchedule"`
}

type monitorBudget struct {
	Amount       string          `json:"amount"`
	CurrencyCode json.RawMessage `json:"currencyCode"`
}

type monitorRunTime struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
}

// budgetCurrencies folds the currencyCode of every budget object the campaign list carried. One
// account has one currency, so the set yields a code only when every budget named the same
// well-formed one; a budget with no code leaves it unconfirmed, two different codes (a malformed
// one included) are a disagreement, and a code that is null or not a JSON string — or a page
// identityjson would not trust — makes the set unusable.
type budgetCurrencies struct {
	codes    map[string]struct{}
	missing  bool
	unusable bool
	// pageUntrusted records that some page failed identityjson. The monitor needs only the
	// currency consequence (unusable); ListAccountCampaignRefs refuses the whole list on it.
	pageUntrusted bool
}

// observe folds one budget's raw currencyCode. named reports that the budget carried the field at
// all; usable is false when it was null or not a JSON string, which leaves that budget's currency
// unknown.
func (b *budgetCurrencies) observe(raw json.RawMessage) (named, usable bool) {
	if len(raw) == 0 {
		b.missing = true
		return false, true
	}
	var code string
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &code) != nil {
		b.unusable = true
		return true, false
	}
	if b.codes == nil {
		b.codes = map[string]struct{}{}
	}
	b.codes[code] = struct{}{}
	return true, true
}

// disagree reports whether two budgets named different currencies.
func (b budgetCurrencies) disagree() bool { return len(b.codes) > 1 }

// code is the one well-formed currency every budget named, or "".
func (b budgetCurrencies) code() string {
	if b.missing || b.unusable || len(b.codes) != 1 {
		return ""
	}
	for c := range b.codes {
		return model.NormalizeCurrencyCode(c)
	}
	return ""
}

type monitorMetricsRow struct {
	Impressions int64
	Clicks      int64
	Spend       float64
	Conversions *float64
	// Leads and LeadFormOpens are oneClickLeads and oneClickLeadFormOpens (#820); nil when the
	// element did not carry the metric or carried a negative count.
	Leads         *int64
	LeadFormOpens *int64
	// Engagement is the element's engagement counts (#931), each nil on Leads' terms. Reach and
	// Frequency are never set here: reach is read in its own call.
	Engagement model.LinkedInEngagement
	// FetchFailed marks a row whose costInLocalCurrency could not be converted — see the round-19-review
	// comment at the parse site in fetchAccountCampaignAnalyticsRaw below.
	FetchFailed bool
}

// fetchAccountCampaignAnalytics ports getLinkedInAnalytics' account-level adAnalyticsV2
// pivot=CAMPAIGN read: one Ad Analytics finder call scoped to the whole account (no
// `campaigns` filter, unlike GetCampaignMetrics), returning one element per campaign.
//
// Unlike makeAdAnalyticsRequest (GetCampaignMetrics' single-campaign read), this is a
// single, non-retried attempt: a 429 here surfaces directly as an error rather than
// being retried with backoff. This monitor view is a best-effort account-wide read, not
// a request in a multi-step write flow, so the added complexity of the retry loop is
// deliberately not carried over — same scope decision as doMonitorGET.
func (c *Client) fetchAccountCampaignAnalytics(ctx context.Context, accountID string, start, end time.Time) (map[string]monitorMetricsRow, error) {
	accountURN := "urn:li:sponsoredAccount:" + accountID
	u, err := url.Parse(c.baseURL + "/adAnalytics")
	if err != nil {
		return nil, fmt.Errorf("parse url: %w", err)
	}
	// `pivotValues` (PLURAL) MUST be projected. At LinkedIn-Version 202611 the finder returns
	// only the fields a request names, so without it every element arrives with no pivotValues
	// and the whole read fails to decode ("element has no pivotValues"; prod v1.0.38, 18 Nov
	// 2026, #580). It is a documented projectable field (ads-reporting, "Requesting specific
	// metrics in the Analytics Finder"), and the audience read projects it the same way. The
	// legacy SINGULAR `pivotValue` is NOT projectable on this schema (LinkedIn rejects it with a
	// 400 "Projected field \"pivotValue\" not present in schema ...AdAnalyticsV8").
	u.RawQuery = "q=analytics" +
		"&pivot=CAMPAIGN" +
		"&timeGranularity=ALL" +
		"&dateRange=(start:" + restLiDate(start) + ",end:" + restLiDate(end) + ")" +
		"&accounts=List(" + url.QueryEscape(accountURN) + ")" +
		"&fields=" + monitorAnalyticsFields

	// AdAnalyticsElement/AdAnalyticsResponse (decoded by doAdAnalyticsAttempt) carry no
	// pivotValue field — they were built for the single-campaign path, which filters by a
	// single campaign URN and never needs to know which campaign a row belongs to. The
	// account-wide pivot response here DOES need pivotValue (it's the only way to attribute
	// each row to a campaign), so this reads and decodes the response itself rather than
	// calling doAdAnalyticsAttempt.
	return c.fetchAccountCampaignAnalyticsRaw(ctx, u.String())
}

// monitorAnalyticsFields is the Ad Analytics field set the monitor's reads project: the
// account-wide pivot=CAMPAIGN read and the per-campaign pivot=CREATIVE read (#917) ask for the
// same metrics, so a creative's row and its campaign's row measure the same things.
//
// The engagement counts (#931) are documented `long` metrics of the li-lms-2026-11 Ads Reporting
// schema, which this client's LinkedIn-Version 202611 reads. Thirteen fields, within the finder's
// documented 20-metric limit. Reach (approximateMemberReach) is not here: it is read in its own
// call (readReach), so a refusal of it can never cost the read its other metrics.
const monitorAnalyticsFields = "impressions,clicks,costInLocalCurrency,externalWebsiteConversions,oneClickLeads,oneClickLeadFormOpens," +
	"videoViews,videoCompletions,landingPageClicks,totalEngagements,documentFirstQuartileCompletions,documentCompletions,pivotValues"

// fetchAccountCampaignAnalyticsRaw performs the actual GET + decode, keeping
// fetchAccountCampaignAnalytics's doc comment describing the query in one place while this
// function owns the pivotValue-aware response shape doAdAnalyticsAttempt cannot decode.
//
// The GET is getAdAnalyticsRaw, the single-attempt read the audience read shares: redacted
// transport errors, the +1 size sentinel (a body at exactly maxResponseBytes+1 is rejected, not
// decoded from its truncated prefix), 401 classification through expiredCredentialsError, and
// no upstream body kept on a non-2xx apiError.
func (c *Client) fetchAccountCampaignAnalyticsRaw(ctx context.Context, rawURL string) (map[string]monitorMetricsRow, error) {
	body, err := c.getAdAnalyticsRaw(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	rows, err := decodeAnalyticsPivotRows(body, "account monitor analytics")
	if err != nil {
		return nil, err
	}
	out := make(map[string]monitorMetricsRow, len(rows))
	for _, r := range rows {
		id := trailingID(r.PivotValue)
		if id == "" {
			return nil, &transportError{Method: "GET", Path: "adAnalytics", Err: fmt.Errorf("decode account monitor analytics: pivotValues did not resolve to a campaign id")}
		}
		out[id] = r.monitorMetricsRow
	}
	return out, nil
}

// analyticsPivotRow is one decoded element of a monitor analytics read: its first pivot value,
// verbatim, and its metrics.
type analyticsPivotRow struct {
	PivotValue string
	// PivotValueCount is how many values the element's pivotValues held; a single-pivot read
	// expects exactly one.
	PivotValueCount int
	// CostNull records an explicit `"costInLocalCurrency":null`, which the monitor reads as no
	// spend like an omitted one, and a caller that must tell them apart can refuse.
	CostNull bool
	monitorMetricsRow
}

// decodeAnalyticsPivotRows decodes a monitor analytics response projected with
// monitorAnalyticsFields, in LinkedIn's order. label names the read in its errors.
func decodeAnalyticsPivotRows(body []byte, label string) ([]analyticsPivotRow, error) {
	var parsed struct {
		// Elements is a pointer so `{}`, `"elements":null`, and a missing field are all
		// distinguishable from a genuine empty array — a value-typed slice decodes all three
		// as the same nil/zero-length slice with no error, which this endpoint's caller
		// (ListAccountCampaigns) would then read as "every listed campaign had zero activity"
		// instead of "the analytics read failed" (round-24 review).
		Elements *[]struct {
			// PivotValues is projected by name in this read's `fields`: at 202611 LinkedIn returns
			// only projected fields (see fetchAccountCampaignAnalytics). Only the legacy SINGULAR
			// `pivotValue` is unprojectable.
			PivotValues []string `json:"pivotValues"`
			Impressions int64    `json:"impressions"`
			Clicks      int64    `json:"clicks"`
			// CostInLocalCurrency is spend in the ad account's own currency — the currency its
			// budgets are in — not costInUsd, which would compare USD spend with a non-USD
			// account's budgets.
			// Raw, so an explicit null can be told from an omitted field (analyticsPivotRow.CostNull).
			CostInLocalCurrency json.RawMessage `json:"costInLocalCurrency"`
			Conversions         *int64          `json:"externalWebsiteConversions"`
			// Leads / LeadFormOpens are lead gen form submissions and opens (#820), both typed
			// `long` in the Ads Reporting schema and projected by name above.
			Leads         *int64 `json:"oneClickLeads"`
			LeadFormOpens *int64 `json:"oneClickLeadFormOpens"`
			// The engagement counts (#931), all `long` in the schema. Raw and read by wholeCount, so
			// a value of an unexpected shape (a string, a fraction) costs only that count, never the
			// read and its spend, impressions and clicks.
			VideoViews                       json.RawMessage `json:"videoViews"`
			VideoCompletions                 json.RawMessage `json:"videoCompletions"`
			LandingPageClicks                json.RawMessage `json:"landingPageClicks"`
			TotalEngagements                 json.RawMessage `json:"totalEngagements"`
			DocumentFirstQuartileCompletions json.RawMessage `json:"documentFirstQuartileCompletions"`
			DocumentCompletions              json.RawMessage `json:"documentCompletions"`
		} `json:"elements"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, &transportError{Method: "GET", Path: "adAnalytics", Err: fmt.Errorf("decode %s: malformed JSON (%d bytes)", label, len(body))}
	}
	if parsed.Elements == nil {
		return nil, &transportError{Method: "GET", Path: "adAnalytics", Err: fmt.Errorf("decode %s: response has no elements field", label)}
	}
	out := make([]analyticsPivotRow, 0, len(*parsed.Elements))
	for _, el := range *parsed.Elements {
		// A row with no pivot value cannot be attributed to any campaign or creative — there is
		// no id to key `FetchFailed` on, unlike the costInLocalCurrency case below. Silently
		// dropping it would let the caller read the row's real owner as a legitimate
		// zero-activity omission (round-31 review), so the whole read is rejected instead.
		if len(el.PivotValues) == 0 {
			return nil, &transportError{Method: "GET", Path: "adAnalytics", Err: fmt.Errorf("decode %s: element has no pivotValues", label)}
		}
		row := monitorMetricsRow{Impressions: el.Impressions, Clicks: el.Clicks}
		costNull := bytes.Equal(bytes.TrimSpace(el.CostInLocalCurrency), []byte("null"))
		if len(el.CostInLocalCurrency) > 0 && !costNull {
			// A value that is not a JSON string fails the whole read as malformed, as the typed
			// *string field this replaced did.
			var cost string
			if err := json.Unmarshal(el.CostInLocalCurrency, &cost); err != nil {
				return nil, &transportError{Method: "GET", Path: "adAnalytics", Err: fmt.Errorf("decode %s: malformed JSON (%d bytes)", label, len(body))}
			}
			if micros, err := decimalCostToMicros(cost); err == nil {
				row.Spend = float64(micros) / 1_000_000
			} else {
				// A non-empty, unparseable costInLocalCurrency is an upstream-data failure, not a
				// legitimate zero: reporting Spend=0 here would read to the rule engine
				// as a real "no delivery" measurement instead of unknown (round-19 review,
				// same class as the sibling Google Ads/Meta fixes in this range).
				row.FetchFailed = true
			}
		}
		if el.Conversions != nil {
			conv := float64(*el.Conversions)
			row.Conversions = &conv
		}
		row.Leads = nonNegativeCount(el.Leads)
		row.LeadFormOpens = nonNegativeCount(el.LeadFormOpens)
		row.Engagement = model.LinkedInEngagement{
			VideoViews:                       wholeCountPtr(el.VideoViews),
			VideoCompletions:                 wholeCountPtr(el.VideoCompletions),
			LandingPageClicks:                wholeCountPtr(el.LandingPageClicks),
			TotalEngagements:                 wholeCountPtr(el.TotalEngagements),
			DocumentFirstQuartileCompletions: wholeCountPtr(el.DocumentFirstQuartileCompletions),
			DocumentCompletions:              wholeCountPtr(el.DocumentCompletions),
		}
		out = append(out, analyticsPivotRow{PivotValue: el.PivotValues[0], PivotValueCount: len(el.PivotValues), CostNull: costNull, monitorMetricsRow: row})
	}
	return out, nil
}

// nonNegativeCount returns a copy of n, or nil when n is absent or negative: a negative count is
// malformed upstream data, not a measurement, so it is left unknown rather than published.
func nonNegativeCount(n *int64) *int64 {
	if n == nil || *n < 0 {
		return nil
	}
	v := *n
	return &v
}

// AccountCurrency is the ad account's ISO 4217 currency from GET /adAccounts/{id} (its
// documented `currency` field), for the account-wide monitor's totals when no listed campaign's
// budget names one (#784): the analytics read carries amounts but no currency code. One single,
// non-retried read. "" with a nil error when the answer names no well-formed code; an answer
// that identityjson refuses, or that names another account, is an error, since its currency
// cannot be believed.
//
// No error it returns names the account (#788 review): the service logs a failed currency read
// verbatim, and the monitor's logs leave account ids out. The request path is reported as the
// literal "adAccounts/{id}", the way the analytics read reports "adAnalytics" rather than its
// URN-bearing query, and a malformed id is refused without quoting it.
func (c *Client) AccountCurrency(ctx context.Context, accountID string) (string, error) {
	if !accountIDRE.MatchString(accountID) {
		return "", fmt.Errorf("read ad account currency: %w", ErrInvalidAccountID)
	}
	var raw json.RawMessage
	if err := c.doMonitorRead(ctx, "adAccounts/"+accountID, "adAccounts/{id}", nil, "", &raw); err != nil {
		return "", fmt.Errorf("read ad account currency: %w", err)
	}
	if identityjson.Check(raw) != nil {
		return "", fmt.Errorf("read ad account currency: the response repeats a key")
	}
	var el struct {
		ID       flexibleID      `json:"id"`
		Currency json.RawMessage `json:"currency"`
	}
	if err := json.Unmarshal(raw, &el); err != nil {
		return "", fmt.Errorf("read ad account currency: response is not an ad account of the expected shape")
	}
	if el.ID.String() != accountID {
		return "", fmt.Errorf("read ad account currency: the response names another account")
	}
	var code string
	if len(el.Currency) == 0 || json.Unmarshal(el.Currency, &code) != nil {
		return "", nil
	}
	return model.NormalizeCurrencyCode(code), nil
}

// CachedAccountCurrency is AccountCurrency memoized on this client per account (#821): the
// per-campaign metrics and audience reads name the currency their cost is in, and the dispatcher
// caches this client per connection, so the ad account is read once rather than on every metrics
// read. LinkedIn fixes an ad account's currency when the account is created, so a code once read
// cannot go stale. Only a well-formed code is remembered: an error or "" is returned as is and
// the next call reads again.
func (c *Client) CachedAccountCurrency(ctx context.Context, accountID string) (string, error) {
	c.currencyMu.Lock()
	code, ok := c.accountCurrencies[accountID]
	c.currencyMu.Unlock()
	if ok {
		return code, nil
	}
	code, err := c.AccountCurrency(ctx, accountID)
	if err != nil || code == "" {
		return code, err
	}
	c.currencyMu.Lock()
	if c.accountCurrencies == nil {
		c.accountCurrencies = make(map[string]string)
	}
	c.accountCurrencies[accountID] = code
	c.currencyMu.Unlock()
	return code, nil
}

// parseUSDAmount parses a LinkedIn budget "amount" decimal string (e.g. "150.00") to a
// float64. ok=false means s was non-empty but failed to parse — an upstream-data failure,
// not a legitimate zero, mirroring the costInLocalCurrency fix above (round-19 review) and the
// Google Ads/Meta budget-parsing siblings. An empty string is a legitimate zero (LinkedIn
// omits the field rather than sending "0.00" for an unbudgeted campaign) and returns
// (0, true).
func parseUSDAmount(s string) (amount float64, ok bool) {
	if s == "" {
		return 0, true
	}
	n, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// doMonitorGET performs a single, non-retried finder GET and decodes the response body into
// out. It exists because the campaign-list finder's response shape (budget/schedule fields)
// is not the shared linkedInResponse doRequest decodes into; unlike doRequest it does not
// retry on 429, matching this port's general "single read, no special-cased backoff for a
// monitor view" scope (the write paths keep doRequest's full retry discipline).
func (c *Client) doMonitorGET(ctx context.Context, path string, query map[string]string, out any) error {
	return c.doMonitorRead(ctx, path, path, query, "FINDER", out)
}

// doMonitorRead is doMonitorGET with the Rest.li method header the caller names: FINDER for the
// finders above, "" (no header) for a plain GET of one entity by key.
func (c *Client) doMonitorRead(ctx context.Context, path, errPath string, query map[string]string, restliMethod string, out any) error {
	u, err := url.Parse(c.baseURL + "/" + path)
	if err != nil {
		return fmt.Errorf("linkedin GET %s: the request URL would not parse", errPath) // url.Error quotes the URL
	}
	// buildRawQuery (client.go) leaves preEncodedParams (e.g. "search") unescaped so a
	// Rest.li nested literal's structural characters reach LinkedIn verbatim — see its
	// doc comment for why url.Values.Encode() would corrupt that literal.
	u.RawQuery = buildRawQuery(query)

	attemptCtx, cancel, token, err := c.authorizedAttempt(ctx)
	if err != nil {
		cancel()
		return err
	}
	defer cancel()

	req, err := http.NewRequestWithContext(attemptCtx, http.MethodGet, u.String(), nil)
	if err != nil {
		return fmt.Errorf("linkedin GET %s: the request could not be built", errPath) // its error can quote the URL
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("LinkedIn-Version", c.apiVersion)
	req.Header.Set("X-RestLi-Protocol-Version", "2.0.0")
	if restliMethod != "" {
		req.Header.Set("X-Restli-Method", restliMethod)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return &transportError{Method: "GET", Path: errPath, Err: redactHTTPDoError(err)}
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return &transportError{Method: "GET", Path: errPath, Err: redactBodyReadError(err)}
	}
	// See fetchAccountCampaignAnalyticsRaw's identical check above for why the +1 sentinel
	// must be rejected here rather than silently decoded from its truncated prefix.
	if int64(len(body)) > maxResponseBytes {
		return &transportError{Method: "GET", Path: errPath, Err: fmt.Errorf("response exceeds %d bytes", maxResponseBytes)}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if ce := c.expiredCredentialsError(resp.StatusCode, string(body), http.MethodGet); ce != nil {
			return ce
		}
		return &apiError{StatusCode: resp.StatusCode, Method: "GET", Path: errPath}
	}
	if err := json.Unmarshal(body, out); err != nil {
		return &transportError{Method: "GET", Path: errPath, Err: fmt.Errorf("decode response: malformed JSON (%d bytes)", len(body))}
	}
	return nil
}
