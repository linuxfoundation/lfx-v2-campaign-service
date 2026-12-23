// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/identityjson"
)

// creativeURNPrefix is the URN type a pivot=CREATIVE element names in pivotValues.
const creativeURNPrefix = "urn:li:sponsoredCreative:"

// creativePerformanceMaxElements is LinkedIn's documented Ad Analytics response ceiling ("Response
// is limited to 15,000 elements"; the finder has no pagination). A response that reaches it cannot
// be proved whole, the audience read's rule (audienceMaxElements).
const creativePerformanceMaxElements = audienceMaxElements

// ErrCreativePerformanceUntrusted marks a pivot=CREATIVE answer this client refuses to report from:
// a repeated key, an element that names no creative or names one twice, an offered next page, or a
// response at LinkedIn's element ceiling. Each would let a partial or ambiguous list read as whole.
var ErrCreativePerformanceUntrusted = errors.New("creative performance analytics could not be trusted")

// CreativePerformanceRow is one creative's delivery over the window, from the monitor's field set
// (monitorAnalyticsFields), with the monitor's rules: Spend is costInLocalCurrency in the ad
// account's currency; SpendUnmeasured marks a costInLocalCurrency that would not parse (Spend is
// then 0 and must not be read as a measurement); Conversions, Leads and LeadFormOpens are nil when
// LinkedIn did not report them (or reported a negative count), never zero.
type CreativePerformanceRow struct {
	// CreativeID is the creative's numeric id, the tail of urn:li:sponsoredCreative:<id>.
	CreativeID      string
	Impressions     int64
	Clicks          int64
	Spend           float64
	SpendUnmeasured bool
	Conversions     *int64
	Leads           *int64
	LeadFormOpens   *int64
	// Engagement is the creative's engagement counts, reach and frequency (#931), each nil on
	// Leads' terms; reach and frequency are also nil when the separate reach read was not made,
	// failed or was refused.
	Engagement model.LinkedInEngagement
}

// CreativePerformance is a campaign's per-creative delivery over [WindowStart, WindowEnd], UTC
// calendar days, both inclusive.
type CreativePerformance struct {
	WindowStart time.Time
	WindowEnd   time.Time
	// Creatives are the creatives LinkedIn reported activity for in the window. A creative that
	// did not deliver is absent: LinkedIn omits it, as it omits an idle campaign from the
	// account monitor's pivot=CAMPAIGN read.
	Creatives []CreativePerformanceRow
}

// CampaignCreativePerformance reads one campaign's delivery per creative over the trailing `days`
// UTC days ending today — the account monitor's window (ListAccountCampaignsWithTotals) — with one
// Ad Analytics Analytics-finder call: pivot=CREATIVE, timeGranularity=ALL, filtered by the
// account AND the campaign, projecting the monitor's own field set (#917).
//
// Filtering by both facets is what scopes the answer to this one campaign on a shared account; the
// audience read filters its per-campaign requests the same way. days is trusted to be within the
// service layer's 7..90 bound, as ListAccountCampaigns trusts it; a value below 1 is refused here
// because it would build a window that ends before it starts.
//
// Rows are ordered by spend, then impressions, both descending, then creative id. A response this
// client cannot prove whole and unambiguous is refused with ErrCreativePerformanceUntrusted rather
// than reported in part.
func (c *Client) CampaignCreativePerformance(ctx context.Context, accountID, campaignID string, days int) (*CreativePerformance, error) {
	if days < 1 {
		return nil, fmt.Errorf("read creative performance: days must be at least 1, got %d", days)
	}
	end := c.now().UTC()
	return c.CampaignCreativePerformanceRange(ctx, accountID, campaignID, end.AddDate(0, 0, -(days-1)), end)
}

// CampaignCreativePerformanceRange is CampaignCreativePerformance over the explicit UTC calendar
// days start..end, both inclusive (#984): the same single request, rules and refusals. The service
// has already refused a range LinkedIn would answer for other days (see
// service.resolveLinkedInReadWindow); a range that does not end after it starts is refused here too,
// as LinkedIn would refuse it.
func (c *Client) CampaignCreativePerformanceRange(ctx context.Context, accountID, campaignID string, start, end time.Time) (*CreativePerformance, error) {
	if err := ValidateAccountID(accountID); err != nil {
		return nil, fmt.Errorf("read creative performance: %w", err)
	}
	if err := ValidateCampaignID(campaignID); err != nil {
		return nil, fmt.Errorf("read creative performance: %w", err)
	}
	start, end, err := utcDayRange(start, end)
	if err != nil {
		return nil, fmt.Errorf("read creative performance: %w", err)
	}
	u, err := url.Parse(c.baseURL + "/adAnalytics")
	if err != nil {
		return nil, fmt.Errorf("parse url: %w", err)
	}
	// Rest.li 2.0 List()/nested-object literals go into RawQuery verbatim, as in
	// fetchAccountCampaignAnalytics. Every interpolated value is a constant, a date this client
	// computed, or a query-escaped URN of a validated id.
	u.RawQuery = "q=analytics" +
		"&pivot=CREATIVE" +
		"&timeGranularity=ALL" +
		"&dateRange=(start:" + restLiDate(start) + ",end:" + restLiDate(end) + ")" +
		"&campaigns=List(" + url.QueryEscape(campaignURNPrefix+campaignID) + ")" +
		"&accounts=List(" + url.QueryEscape("urn:li:sponsoredAccount:"+accountID) + ")" +
		"&fields=" + monitorAnalyticsFields

	body, err := c.getAdAnalyticsRaw(ctx, u.String())
	if err != nil {
		return nil, fmt.Errorf("read creative performance: %w", err)
	}
	creatives, err := decodeCreativePerformance(body)
	if err != nil {
		return nil, fmt.Errorf("read creative performance: %w", err)
	}
	return &CreativePerformance{WindowStart: start, WindowEnd: end, Creatives: creatives}, nil
}

// utcDayRange truncates start and end to their UTC calendar days and refuses a range whose end is
// not after its start.
func utcDayRange(start, end time.Time) (time.Time, time.Time, error) {
	start, end = start.UTC(), end.UTC()
	start = time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, time.UTC)
	end = time.Date(end.Year(), end.Month(), end.Day(), 0, 0, 0, 0, time.UTC)
	if !start.Before(end) {
		// dateRange.end "Must be after start time if it's present" (Analytics finder, 202611).
		return time.Time{}, time.Time{}, fmt.Errorf("the range %s..%s does not end after it starts", start.Format(time.DateOnly), end.Format(time.DateOnly))
	}
	return start, end, nil
}

// decodeCreativePerformance decodes and checks a pivot=CREATIVE response. Pure.
func decodeCreativePerformance(body []byte) ([]CreativePerformanceRow, error) {
	untrusted := func(format string, args ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{ErrCreativePerformanceUntrusted}, args...)...)
	}
	// Checked on the RAW bytes before decoding: encoding/json resolves a repeated key (exact or
	// case-folded, at any level) in favour of the last value with no error, so
	// `{"elements":[…],"elements":[]}` would decode as an authoritative empty answer.
	if err := identityjson.Check(body); err != nil {
		return nil, untrusted("the response repeats a key")
	}
	if err := refuseNextPage(body); err != nil {
		return nil, untrusted("%v", err)
	}
	if err := refuseNullCounts(body, ErrCreativePerformanceUntrusted); err != nil {
		return nil, err
	}
	rows, err := decodeAnalyticsPivotRows(body, "creative performance analytics")
	if err != nil {
		return nil, err
	}
	if len(rows) >= creativePerformanceMaxElements {
		return nil, untrusted("%d elements reaches LinkedIn's %d-element response ceiling", len(rows), creativePerformanceMaxElements)
	}
	out := make([]CreativePerformanceRow, 0, len(rows))
	seen := make(map[string]struct{}, len(rows))
	for i, r := range rows {
		if r.PivotValueCount != 1 {
			// A single-pivot read names one creative per element; counters spread over several
			// values cannot be attributed to any one of them.
			return nil, untrusted("element %d names %d pivot values, want 1", i, r.PivotValueCount)
		}
		id, ok := strings.CutPrefix(r.PivotValue, creativeURNPrefix)
		if !ok || !isPositiveLong(id) {
			// The value is not echoed: it is upstream text.
			return nil, untrusted("element %d does not name a creative", i)
		}
		if _, dup := seen[id]; dup {
			// timeGranularity=ALL yields one element per creative; a repeat would double-count.
			return nil, untrusted("element %d repeats a creative", i)
		}
		seen[id] = struct{}{}
		// The campaign metrics read's guards (metrics.go): a negative count is not a
		// measurement, and clicks without the impressions that carried them is an incomplete
		// element, which would publish a plausible ctr of 0 beside real clicks.
		if r.Impressions < 0 || r.Clicks < 0 {
			return nil, untrusted("element %d reports negative impressions or clicks", i)
		}
		if r.Clicks > 0 && r.Impressions == 0 {
			return nil, untrusted("element %d reports clicks with zero impressions", i)
		}
		row := CreativePerformanceRow{
			CreativeID:  id,
			Impressions: r.Impressions,
			Clicks:      r.Clicks,
			Spend:       r.Spend,
			// An explicit null is LinkedIn saying nothing about spend: unmeasured, never 0.
			SpendUnmeasured: r.FetchFailed || r.CostNull,
			Leads:           r.Leads,
			LeadFormOpens:   r.LeadFormOpens,
			Engagement:      r.Engagement,
		}
		if r.Conversions != nil && *r.Conversions >= 0 {
			n := int64(*r.Conversions)
			row.Conversions = &n
		}
		out = append(out, row)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Spend != out[j].Spend {
			return out[i].Spend > out[j].Spend
		}
		if out[i].Impressions != out[j].Impressions {
			return out[i].Impressions > out[j].Impressions
		}
		return out[i].CreativeID < out[j].CreativeID
	})
	return out, nil
}

// refuseNextPage reports an error when an Ad Analytics response offers a next page. The finder
// documents no pagination, so a `next` link says the answer is not whole (the audience read's
// rule, readAudienceCampaignPivot).
func refuseNextPage(body []byte) error {
	var parsed struct {
		Paging *struct {
			// Raw, so a null link or a link without a string rel can be refused rather than read
			// as "not next".
			Links []json.RawMessage `json:"links"`
		} `json:"paging"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		// Fail closed: a paging block of an unexpected shape (or a body that is not JSON) cannot
		// be shown to offer no next page, and the elements decode that follows ignores paging.
		return errors.New("the response's paging block is not of the expected shape")
	}
	if parsed.Paging == nil {
		return nil
	}
	for _, raw := range parsed.Paging.Links {
		var l struct {
			Rel *string `json:"rel"`
		}
		if err := json.Unmarshal(raw, &l); err != nil || l.Rel == nil || strings.TrimSpace(*l.Rel) == "" {
			// json.Unmarshal of null into a struct succeeds and leaves Rel nil, so a null link
			// lands here too.
			return errors.New("the response's paging block names a link without a relation")
		}
		if strings.EqualFold(strings.TrimSpace(*l.Rel), "next") {
			return errors.New("the response offers a next page")
		}
	}
	return nil
}

// refuseNullCounts refuses an element whose impressions or clicks is an explicit null. The shared
// decoder reads null like an omitted key, as 0; an omitted count is LinkedIn's zero, but an explicit
// null is no measurement, and publishing it as 0 would show a ctr LinkedIn never supplied
// (audienceCount's distinction, audience.go). The account monitor's reading is left as it is.
// The refusal wraps untrusted, the calling read's own sentinel.
func refuseNullCounts(body []byte, untrusted error) error {
	var parsed struct {
		Elements []map[string]json.RawMessage `json:"elements"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		// Not this check's to judge: decodeAnalyticsPivotRows reports a malformed body.
		return nil
	}
	for i, el := range parsed.Elements {
		// Keys are matched with strings.EqualFold (Unicode case folding, so "clickſ" is clicks too),
		// as encoding/json matches the decoder's struct fields.
		// The canonical name is reported, never the upstream key.
		for key, v := range el {
			for _, name := range []string{"impressions", "clicks"} {
				if strings.EqualFold(key, name) && bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
					return fmt.Errorf("%w: element %d reports a null %s", untrusted, i, name)
				}
			}
		}
	}
	return nil
}
