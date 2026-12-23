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

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/identityjson"
)

// conversionURNPrefix is the URN type a pivot=CONVERSION element names in pivotValues: a conversion
// rule, the urn:lla form campaignConversions associates (ConversionRule.URN).
const conversionURNPrefix = "urn:lla:llaPartnerConversion:"

// conversionAnalyticsFields is the field set the pivot=CONVERSION read projects (#938). Each is a
// documented metric of the li-lms-2026-11 Ads Reporting schema that this client's LinkedIn-Version
// 202611 reads: the three conversion counts are `long`, conversionValueInLocalCurrency is a
// BigDecimal documented for every non-demographic pivot. Nothing undocumented is named: at 202611
// one unknown projected field fails the whole read (#580). pivotValues is projected for the
// reason fetchAccountCampaignAnalytics gives.
const conversionAnalyticsFields = "externalWebsiteConversions,externalWebsitePostClickConversions," +
	"externalWebsitePostViewConversions,conversionValueInLocalCurrency,pivotValues"

// conversionPerformanceMaxElements is LinkedIn's documented Ad Analytics response ceiling, the
// creative read's rule (creativePerformanceMaxElements).
const conversionPerformanceMaxElements = audienceMaxElements

// ErrConversionPerformanceUntrusted marks a pivot=CONVERSION answer this client refuses to report
// from: a repeated key, an offered next page, a response at LinkedIn's element ceiling, an element
// that names no conversion rule or names one twice, or a count that is not a whole non-negative
// number. Each would let a partial, ambiguous or wrong list read as whole.
var ErrConversionPerformanceUntrusted = errors.New("conversion performance analytics could not be trusted")

// ConversionPerformanceRow is one conversion rule's results for the campaign over the window. A nil
// count or value is one LinkedIn did not report (omitted or an explicit null): not measured, never 0.
type ConversionPerformanceRow struct {
	// RuleID is the conversion rule's numeric id, the tail of urn:lla:llaPartnerConversion:<id>.
	RuleID string
	// Conversions is externalWebsiteConversions, post-click and post-view together.
	Conversions          *int64
	PostClickConversions *int64
	PostViewConversions  *int64
	// Value is conversionValueInLocalCurrency in the ad account's currency. Nil also when the value
	// would not parse, the spend rule of the creative read: unmeasured, never 0.
	Value *float64
}

// ConversionPerformance is a campaign's per-rule conversions over [WindowStart, WindowEnd], UTC
// calendar days, both inclusive.
type ConversionPerformance struct {
	WindowStart time.Time
	WindowEnd   time.Time
	// Rules are the conversion rules LinkedIn reported for the campaign in the window. A rule with
	// nothing to report is absent, as an idle creative is from the creative read.
	Rules []ConversionPerformanceRow
}

// CampaignConversionPerformance reads one campaign's conversions per conversion rule over the
// trailing `days` UTC days ending today — the account monitor's window — with one Ad Analytics
// Analytics-finder call: pivot=CONVERSION, timeGranularity=ALL, filtered by the account AND the
// campaign (#938). CampaignCreativePerformance's twin: the same window, scope, ceiling and paging
// rules.
//
// Rows are ordered by conversions (an unreported count last), then value, both descending, then
// rule id. A response this client cannot prove whole and unambiguous is refused with
// ErrConversionPerformanceUntrusted rather than reported in part.
func (c *Client) CampaignConversionPerformance(ctx context.Context, accountID, campaignID string, days int) (*ConversionPerformance, error) {
	if days < 1 {
		return nil, fmt.Errorf("read conversion performance: days must be at least 1, got %d", days)
	}
	end := c.now().UTC()
	return c.CampaignConversionPerformanceRange(ctx, accountID, campaignID, end.AddDate(0, 0, -(days-1)), end)
}

// CampaignConversionPerformanceRange is CampaignConversionPerformance over the explicit UTC
// calendar days start..end, both inclusive (#984), as CampaignCreativePerformanceRange is.
func (c *Client) CampaignConversionPerformanceRange(ctx context.Context, accountID, campaignID string, start, end time.Time) (*ConversionPerformance, error) {
	if err := ValidateAccountID(accountID); err != nil {
		return nil, fmt.Errorf("read conversion performance: %w", err)
	}
	if err := ValidateCampaignID(campaignID); err != nil {
		return nil, fmt.Errorf("read conversion performance: %w", err)
	}
	start, end, err := utcDayRange(start, end)
	if err != nil {
		return nil, fmt.Errorf("read conversion performance: %w", err)
	}
	u, err := url.Parse(c.baseURL + "/adAnalytics")
	if err != nil {
		return nil, fmt.Errorf("parse url: %w", err)
	}
	// Built as CampaignCreativePerformance builds its query: every interpolated value is a
	// constant, a date this client computed, or a query-escaped URN of a validated id.
	u.RawQuery = "q=analytics" +
		"&pivot=CONVERSION" +
		"&timeGranularity=ALL" +
		"&dateRange=(start:" + restLiDate(start) + ",end:" + restLiDate(end) + ")" +
		"&campaigns=List(" + url.QueryEscape(campaignURNPrefix+campaignID) + ")" +
		"&accounts=List(" + url.QueryEscape("urn:li:sponsoredAccount:"+accountID) + ")" +
		"&fields=" + conversionAnalyticsFields

	body, err := c.getAdAnalyticsRaw(ctx, u.String())
	if err != nil {
		return nil, fmt.Errorf("read conversion performance: %w", err)
	}
	rules, err := decodeConversionPerformance(body)
	if err != nil {
		return nil, fmt.Errorf("read conversion performance: %w", err)
	}
	return &ConversionPerformance{WindowStart: start, WindowEnd: end, Rules: rules}, nil
}

// decodeConversionPerformance decodes and checks a pivot=CONVERSION response. Pure.
func decodeConversionPerformance(body []byte) ([]ConversionPerformanceRow, error) {
	untrusted := func(format string, args ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{ErrConversionPerformanceUntrusted}, args...)...)
	}
	// On the raw bytes first, for decodeCreativePerformance's reason: encoding/json keeps the last
	// of a repeated key without an error.
	if err := identityjson.Check(body); err != nil {
		return nil, untrusted("the response repeats a key")
	}
	if err := refuseNextPage(body); err != nil {
		return nil, untrusted("%v", err)
	}
	var parsed struct {
		// A pointer, so a missing or null elements field is told from an empty answer
		// (decodeAnalyticsPivotRows' rule).
		Elements *[]struct {
			PivotValues []string `json:"pivotValues"`
			// Raw, so an explicit null, an omitted key and a value of the wrong shape can each be
			// told apart.
			Conversions          json.RawMessage `json:"externalWebsiteConversions"`
			PostClickConversions json.RawMessage `json:"externalWebsitePostClickConversions"`
			PostViewConversions  json.RawMessage `json:"externalWebsitePostViewConversions"`
			Value                json.RawMessage `json:"conversionValueInLocalCurrency"`
		} `json:"elements"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, &transportError{Method: "GET", Path: "adAnalytics", Err: fmt.Errorf("decode conversion performance analytics: malformed JSON (%d bytes)", len(body))}
	}
	if parsed.Elements == nil {
		return nil, &transportError{Method: "GET", Path: "adAnalytics", Err: errors.New("decode conversion performance analytics: response has no elements field")}
	}
	els := *parsed.Elements
	if len(els) >= conversionPerformanceMaxElements {
		return nil, untrusted("%d elements reaches LinkedIn's %d-element response ceiling", len(els), conversionPerformanceMaxElements)
	}
	out := make([]ConversionPerformanceRow, 0, len(els))
	seen := make(map[string]struct{}, len(els))
	for i, el := range els {
		if len(el.PivotValues) != 1 {
			// One rule per element on a single-pivot read; counts spread over several values
			// cannot be attributed to any one of them, and none cannot be attributed at all.
			return nil, untrusted("element %d names %d pivot values, want 1", i, len(el.PivotValues))
		}
		id, ok := strings.CutPrefix(el.PivotValues[0], conversionURNPrefix)
		if !ok || !isPositiveLong(id) {
			// The value is not echoed: it is upstream text.
			return nil, untrusted("element %d does not name a conversion rule", i)
		}
		if _, dup := seen[id]; dup {
			// timeGranularity=ALL yields one element per rule; a repeat would double-count.
			return nil, untrusted("element %d repeats a conversion rule", i)
		}
		seen[id] = struct{}{}
		row := ConversionPerformanceRow{RuleID: id}
		for _, f := range []struct {
			name string
			raw  json.RawMessage
			dst  **int64
		}{
			{"externalWebsiteConversions", el.Conversions, &row.Conversions},
			{"externalWebsitePostClickConversions", el.PostClickConversions, &row.PostClickConversions},
			{"externalWebsitePostViewConversions", el.PostViewConversions, &row.PostViewConversions},
		} {
			n, err := conversionCount(f.raw)
			if err != nil {
				// A count is the whole of what this read reports: one LinkedIn sent in a shape
				// that is no count (negative, fractional, a string) is a malformed answer, not an
				// unmeasured one.
				return nil, untrusted("element %d reports a %s that is not a whole non-negative count", i, f.name)
			}
			*f.dst = n
		}
		row.Value = conversionValue(el.Value)
		out = append(out, row)
	}
	sort.SliceStable(out, func(i, j int) bool {
		ci, cj := out[i].Conversions, out[j].Conversions
		if (ci == nil) != (cj == nil) {
			return ci != nil
		}
		if ci != nil && *ci != *cj {
			return *ci > *cj
		}
		vi, vj := out[i].Value, out[j].Value
		if (vi == nil) != (vj == nil) {
			return vi != nil
		}
		if vi != nil && *vi != *vj {
			return *vi > *vj
		}
		return out[i].RuleID < out[j].RuleID
	})
	return out, nil
}

// conversionCount reads one conversion count: nil for an omitted key or an explicit null (not
// measured), the count for a JSON number that is a whole non-negative number (wholeCount's text
// rule), and an error for anything else.
func conversionCount(raw json.RawMessage) (*int64, error) {
	if isAbsentJSON(raw) {
		return nil, nil
	}
	n, ok := wholeCount(raw)
	if !ok {
		return nil, errors.New("not a whole non-negative count")
	}
	return &n, nil
}

// conversionValue reads conversionValueInLocalCurrency: a BigDecimal LinkedIn sends as a JSON
// string, like costInLocalCurrency; a plain JSON number is read the same way. Nil when omitted,
// null or unparseable (decimalCostToMicros refuses a negative too).
func conversionValue(raw json.RawMessage) *float64 {
	if isAbsentJSON(raw) {
		return nil
	}
	text := string(bytes.TrimSpace(raw))
	var s string
	if json.Unmarshal(raw, &s) == nil {
		text = s
	}
	micros, err := decimalCostToMicros(text)
	if err != nil {
		return nil
	}
	v := float64(micros) / 1_000_000
	return &v
}

// isAbsentJSON reports whether raw is an omitted key (empty) or an explicit null.
func isAbsentJSON(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	return len(t) == 0 || bytes.Equal(t, []byte("null"))
}
