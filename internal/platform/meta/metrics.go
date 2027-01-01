// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
)

// MetricsWindow is one of the campaign-service API's platform-agnostic window
// literals (design/brief.go's get-campaign-metrics Enum). This client maps each
// one to a Meta Graph API Insights "date_preset" value — Meta has no query
// parameters to inject into (unlike GAQL), but the mapping is still a fixed
// allow-list so an unsupported literal fails here rather than reaching Meta as
// an unrecognized date_preset.
type MetricsWindow string

// Supported metrics windows, mirroring googleads.MetricsWindow's literal set
// exactly so a caller can pass the same "window" value regardless of platform.
const (
	WindowToday      MetricsWindow = "TODAY"
	WindowYesterday  MetricsWindow = "YESTERDAY"
	WindowLast7Days  MetricsWindow = "LAST_7_DAYS"
	WindowLast14Days MetricsWindow = "LAST_14_DAYS"
	WindowLast30Days MetricsWindow = "LAST_30_DAYS"
	WindowThisMonth  MetricsWindow = "THIS_MONTH"
	WindowLastMonth  MetricsWindow = "LAST_MONTH"

	// defaultMetricsWindow is used when the caller passes an empty MetricsWindow.
	defaultMetricsWindow = WindowLast30Days
)

// datePresetFor maps the shared window literal to Meta's date_preset value.
// See https://developers.facebook.com/docs/marketing-api/insights/parameters#date_presets.
var datePresetFor = map[MetricsWindow]string{
	WindowToday:      "today",
	WindowYesterday:  "yesterday",
	WindowLast7Days:  "last_7d",
	WindowLast14Days: "last_14d",
	WindowLast30Days: "last_30d",
	WindowThisMonth:  "this_month",
	WindowLastMonth:  "last_month",
}

// CampaignMetrics is the aggregated performance snapshot for one campaign over
// one MetricsWindow. It is a live read-through of Meta — this client never
// persists it.
type CampaignMetrics struct {
	CampaignID  string        `json:"campaignId"`
	Window      MetricsWindow `json:"window"`
	Impressions int64         `json:"impressions"`
	Clicks      int64         `json:"clicks"`
	// CostMicros is the campaign's spend in the window, expressed in micros (1
	// whole currency unit = 1,000,000 micros) of the ad account's currency — the
	// same unit googleads.CampaignMetrics uses, so the platform-agnostic
	// model.CampaignMetrics.CostMicros field means the same thing for every
	// platform rather than silently switching scale per adapter.
	CostMicros int64 `json:"costMicros"`
	// Ctr is Clicks/Impressions, 0 when Impressions is 0 (never divides by zero).
	Ctr float64 `json:"ctr"`
	// Conversions is the count of the requested conversion action over the window (#550 gap 6),
	// set ONLY by a read with MetricsOptions.ConversionActionType; nil otherwise. A non-nil 0 is
	// a measured zero: an entry of 0, or no delivery. Nil after such a read means Meta listed no such
	// action, which it does both for none and for an event it does not receive
	// (lfx-self-serve#1624). Meta's value can be fractional and is kept as is.
	Conversions *float64 `json:"conversions,omitempty"`
	// Reach, Frequency, LandingPageViews and OnFacebookLeads (#987) are set only by a read with
	// MetricsOptions.Extended, and only when the campaign had delivery and Meta's value could be
	// read; nil otherwise. Reach and Frequency are Meta's estimates, never derived here.
	// LandingPageViews is also nil when Meta lists no such action, which it does both for none and
	// for a page without a pixel. OnFacebookLeads is 0 when Meta lists none.
	Reach            *int64   `json:"reach,omitempty"`
	Frequency        *float64 `json:"frequency,omitempty"`
	LandingPageViews *int64   `json:"landingPageViews,omitempty"`
	OnFacebookLeads  *int64   `json:"onFacebookLeads,omitempty"`
	// ThruPlays (#1201) is set on the same terms, and is nil when Meta lists none, which it does both for
	// none and for ads without a video.
	ThruPlays *int64 `json:"thruPlays,omitempty"`
	// Results is what Ads Manager calls the campaign's results (#1204), ResultIndicator what they count
	// ("actions:link_click") and CostPerResultMicros what one cost, in CostMicros' unit. Set on the same
	// terms, and nil and "" when Meta gives no single count, as for a campaign with none (soleResult).
	Results             *int64 `json:"results,omitempty"`
	ResultIndicator     string `json:"resultIndicator,omitempty"`
	CostPerResultMicros *int64 `json:"costPerResultMicros,omitempty"`
}

// MetricsOptions are the optional parts of a campaign metrics read.
type MetricsOptions struct {
	// ConversionActionType, when set, is counted into Conversions (ConversionActionType).
	ConversionActionType string
	// Extended also reads reach, frequency, ThruPlays, the results and their cost, and the landing page view and on-Facebook lead actions.
	Extended bool
}

// The Insights action types the extended read counts (Ads Action Stats reference, read 2026-12-23).
// onsite_conversion.lead_grouped is "All On-Facebook Leads"; the plain `lead` type also counts
// pixel leads, so it is not used.
const (
	actionLandingPageView = "landing_page_view"
	actionOnFacebookLead  = "onsite_conversion.lead_grouped"
)

// insightsResponse is the shape of a Graph API .../insights read. Meta returns
// numeric fields as JSON strings (impressions/clicks/spend), same convention as
// the Google Ads REST client's metrics rows.
type insightsResponse struct {
	// Data is a POINTER slice so an ABSENT/null `data` field is distinguishable from a
	// present-but-empty `{"data":[]}`. Both decode to len 0, and the difference decides
	// what this read is allowed to claim: `{"data":[]}` is Meta authoritatively saying
	// the campaign had no delivery in the window, while `{}` or `null` is a malformed
	// 2xx that proves nothing. Reporting the second as zeros would publish a confident
	// "0 impressions, 0 clicks, $0 spend" for a campaign that may be spending — the most
	// misleading answer available, since a caller cannot tell it from a real zero.
	// Mirrors the ad-discovery path in client.go, which fails closed on the same shape.
	//
	// The metrics are raw, not string, for the same reason: an explicit `null` decoded into a
	// string field reads as "", indistinguishable from an omitted (zero) field, so an
	// unreadable value was reported as a measured zero (PR #316 review). rawCounter keeps
	// absent (0) and null (an error) apart.
	Data *[]struct {
		Impressions json.RawMessage `json:"impressions"`
		Clicks      json.RawMessage `json:"clicks"`
		Spend       json.RawMessage `json:"spend"`
		// Actions is the AdsActionStats list, present only when `actions` was requested and
		// the row had at least one action. Raw, so a malformed list is told apart from an
		// absent one.
		Actions json.RawMessage `json:"actions"`
		// Reach and Frequency are present only when the extended read asked for them.
		Reach     json.RawMessage `json:"reach"`
		Frequency json.RawMessage `json:"frequency"`
		// ThruPlays is an AdsActionStats list like Actions, on the same request.
		ThruPlays json.RawMessage `json:"video_thruplay_watched_actions"`
		// Results and CostPerResult are AdsInsightsResult lists (resultStat), on the same request.
		Results       json.RawMessage `json:"results"`
		CostPerResult json.RawMessage `json:"cost_per_result"`
	} `json:"data"`
}

// conversionActionTypes maps a conversions or website leads campaign's promoted-object
// custom_event_type (the event recorded on the create result, CampaignResult.ConversionEvent) to the Insights
// action_type that counts it, from Meta's Ads Action Stats reference
// (developers.facebook.com/docs/marketing-api/reference/ads-action-stats, read 2026-11-07).
// SUBSCRIBE has no offsite_conversion.fb_pixel_* entry there; the pixel/Conversions API subscribe
// count is subscribe_website.
var conversionActionTypes = map[string]string{
	"PURCHASE":              "offsite_conversion.fb_pixel_purchase",
	"COMPLETE_REGISTRATION": "offsite_conversion.fb_pixel_complete_registration",
	"LEAD":                  "offsite_conversion.fb_pixel_lead",
	"SUBMIT_APPLICATION":    "offsite_conversion.fb_pixel_submit_application",
	"SUBSCRIBE":             "subscribe_website",
}

// ConversionActionType returns the Insights action_type that counts conversions for a recorded
// custom_event_type, or false when the event is unknown (or empty).
func ConversionActionType(event string) (string, bool) {
	t, ok := conversionActionTypes[strings.ToUpper(strings.TrimSpace(event))]
	return t, ok
}

// actionStat is one AdsActionStats entry. Both fields are raw: Meta sends numbers as JSON
// strings, and a null, missing or other-typed value or action_type must not read as "" or 0.
type actionStat struct {
	ActionType json.RawMessage `json:"action_type"`
	Value      json.RawMessage `json:"value"`
}

// countAction returns the value of the ONE entry whose action_type is actionType, nil when there is
// none or the list is absent: Meta does not say whether that is a zero. Two entries for the same type, an unreadable list or a value that is
// not a non-negative finite number is an error: summing duplicates could double count, and a
// guessed number is worse than none. Errors never echo a value.
func countAction(raw json.RawMessage, actionType string) (*float64, error) {
	v, found, err := findAction(raw, actionType)
	if err != nil || !found {
		return nil, err
	}
	return &v, nil
}

// findAction is countAction with the value and whether the list carried an entry for actionType.
func findAction(raw json.RawMessage, actionType string) (total float64, found bool, err error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return 0, false, nil
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return 0, false, errors.New("actions is an explicit null")
	}
	// Entries are decoded one by one as raw objects, so a null entry, or one whose action_type is
	// missing, null, not a string or blank, is refused rather than skipped: skipping it would
	// read an entry this client cannot identify as "not the conversion", a measured zero that
	// could be the conversion count itself.
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return 0, false, fmt.Errorf("actions is not a list (%d bytes)", len(raw))
	}
	for i, e := range entries {
		if bytes.Equal(bytes.TrimSpace(e), []byte("null")) {
			return 0, false, fmt.Errorf("actions entry %d is null", i+1)
		}
		var s actionStat
		if err := json.Unmarshal(e, &s); err != nil {
			return 0, false, fmt.Errorf("actions entry %d is not an object (%d bytes)", i+1, len(e))
		}
		var at string
		if len(s.ActionType) == 0 || json.Unmarshal(s.ActionType, &at) != nil || strings.TrimSpace(at) == "" {
			return 0, false, fmt.Errorf("actions entry %d has no readable action_type", i+1)
		}
		if at != actionType {
			continue
		}
		if found {
			return 0, false, errors.New("actions lists the conversion action type twice")
		}
		found = true
		var str string
		if err := json.Unmarshal(s.Value, &str); err != nil {
			return 0, false, fmt.Errorf("conversion action value is not a JSON string (%d bytes)", len(s.Value))
		}
		v, err := strconv.ParseFloat(str, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return 0, false, fmt.Errorf("conversion action value is not a non-negative number (%d bytes)", len(str))
		}
		total = v
	}
	return total, found, nil
}

// extendedMetrics fills m's extended fields from an Insights row. A value that cannot be read
// leaves its field nil: these are additions, and never fail a read whose counters are good. (A
// repeated key anywhere in the body does fail the read, before this: see ReadCampaignMetrics.)
func extendedMetrics(m *CampaignMetrics, reach, frequency, actions, thruPlays json.RawMessage) {
	var s string
	if json.Unmarshal(reach, &s) == nil && s != "" {
		if n, err := parseMetricInt(s); err == nil {
			m.Reach = &n
		}
	}
	s = ""
	if json.Unmarshal(frequency, &s) == nil {
		if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f >= 0 {
			m.Frequency = &f
		}
	}
	if v, found, err := findAction(actions, actionLandingPageView); err == nil && found {
		m.LandingPageViews = wholeCount(v)
	}
	if v, _, err := findAction(actions, actionOnFacebookLead); err == nil {
		m.OnFacebookLeads = wholeCount(v)
	}
	if v, found := soleActionValue(thruPlays); found {
		m.ThruPlays = wholeCount(v)
	}
}

// resultStat is one AdsInsightsResult entry. Meta's reference does not describe the type; the shape is
// from a read of the LF ad account on 2026-12-29 (v25.0, #1204). Values is absent for a campaign with no
// results, and also under resultIndicatorMixed.
type resultStat struct {
	Indicator string `json:"indicator"`
	Values    []struct {
		Value              string   `json:"value"`
		AttributionWindows []string `json:"attribution_windows"`
	} `json:"values"`
}

// resultIndicatorMixed is the indicator of a campaign Meta gives no one result for.
const resultIndicatorMixed = "mixed"

// maxResultIndicator bounds an indicator passed on to the caller, in bytes.
const maxResultIndicator = 200

// soleResult is the one value of an AdsInsightsResult list and what it counts. ok is false for anything
// but one entry with one value for at most one attribution window: with more, there is no saying which
// one Ads Manager shows.
func soleResult(raw json.RawMessage) (indicator, value string, ok bool) {
	var entries []resultStat
	if json.Unmarshal(raw, &entries) != nil || len(entries) != 1 || len(entries[0].Values) != 1 {
		return "", "", false
	}
	e := entries[0]
	if e.Indicator == "" || len(e.Indicator) > maxResultIndicator || e.Indicator == resultIndicatorMixed ||
		e.Values[0].Value == "" || len(e.Values[0].AttributionWindows) > 1 {
		return "", "", false
	}
	return e.Indicator, e.Values[0].Value, true
}

// resultMetrics fills m's result fields. The cost is set only beside the count, and only when Meta says it
// is the cost of the same thing.
func resultMetrics(m *CampaignMetrics, results, costPerResult json.RawMessage) {
	indicator, value, ok := soleResult(results)
	if !ok {
		return
	}
	n, err := parseMetricInt(value)
	if err != nil {
		return
	}
	m.Results, m.ResultIndicator = &n, indicator
	if costOf, cost, ok := soleResult(costPerResult); ok && costOf == indicator {
		if micros, err := parseSpendMicros(cost); err == nil {
			m.CostPerResultMicros = &micros
		}
	}
}

// soleActionValue is the value of an AdsActionStats list with exactly one entry. Meta's reference
// types video_thruplay_watched_actions as such a list but names no action_type for it, so the entry
// is not picked by type: with several there is no saying which one is the ThruPlay count, or whether
// they add up, and none is reported.
func soleActionValue(raw json.RawMessage) (float64, bool) {
	var entries []actionStat
	if json.Unmarshal(raw, &entries) != nil || len(entries) != 1 {
		return 0, false
	}
	var at string
	if json.Unmarshal(entries[0].ActionType, &at) != nil || strings.TrimSpace(at) == "" {
		return 0, false
	}
	v, found, err := findAction(raw, at)
	return v, err == nil && found
}

// wholeCount is v as a count, nil when it is not a whole number an int64 holds exactly.
func wholeCount(v float64) *int64 {
	if v != math.Trunc(v) || v > 1<<53 {
		return nil
	}
	n := int64(v)
	return &n
}

// parseMetricInt parses a metric string value, treating empty string as zero.
// Meta omits zero-valued numeric fields from some responses, same as Google
// Ads REST; empty is treated as 0 rather than a parse error.
//
// Negative values are rejected: impressions and clicks are counters, so a negative
// one is malformed upstream data, not a small number. Accepting it would produce a
// negative CTR in the public response and a nonsensical row that reads as authoritative.
// Matches the guards in the LinkedIn and Reddit metrics readers.
func parseMetricInt(s string) (int64, error) {
	if s == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		// strconv's own error interpolates the input ("parsing \"...\": invalid syntax"),
		// so it cannot be returned as-is: this error reaches BriefService's default
		// branch and is LOGGED, which would write unvalidated upstream response bytes
		// into the server log. The length is enough to diagnose the shape.
		return 0, fmt.Errorf("not an integer (%d bytes)", len(s))
	}
	if n < 0 {
		return 0, fmt.Errorf("negative counter (%d bytes)", len(s))
	}
	return n, nil
}

// GetCampaignMetrics reads impressions/clicks/spend for one campaign over window
// (defaulting to WindowLast30Days when empty) via a single Insights GET.
//
// A campaign with no delivery in the window is not an error: Meta returns an
// empty data array, and this method returns a zero-value CampaignMetrics rather
// than surfacing "not found" — mirrors googleads.GetCampaignMetrics.
func (c *Client) GetCampaignMetrics(ctx context.Context, campaignID string, window MetricsWindow) (*CampaignMetrics, error) {
	return c.ReadCampaignMetrics(ctx, campaignID, window, MetricsOptions{})
}

// GetCampaignMetricsWithConversions is GetCampaignMetrics that also requests the Insights
// `actions` list and reports, in Conversions, the value of the entry whose action_type is
// actionType (ConversionActionType), nil when there is no such entry. Meta's `value` is the default attribution window's count.
// An empty actionType is refused: there is nothing to count.
func (c *Client) GetCampaignMetricsWithConversions(ctx context.Context, campaignID string, window MetricsWindow, actionType string) (*CampaignMetrics, error) {
	if actionType == "" {
		return nil, errors.New("get campaign metrics: no conversion action type to count")
	}
	return c.ReadCampaignMetrics(ctx, campaignID, window, MetricsOptions{ConversionActionType: actionType})
}

// ReadCampaignMetrics is GetCampaignMetrics with opts' additions, all from the same one request.
func (c *Client) ReadCampaignMetrics(ctx context.Context, campaignID string, window MetricsWindow, opts MetricsOptions) (*CampaignMetrics, error) {
	actionType := opts.ConversionActionType
	id := strings.TrimSpace(campaignID)
	if id == "" || !numericIDRE.MatchString(id) {
		return nil, fmt.Errorf("get campaign metrics: campaign id %q must be numeric", campaignID)
	}
	w := window
	if w == "" {
		w = defaultMetricsWindow
	}
	preset, ok := datePresetFor[w]
	if !ok {
		return nil, fmt.Errorf("get campaign metrics: unsupported window %q", window)
	}

	fields := "impressions,clicks,spend"
	if opts.Extended {
		fields += ",reach,frequency"
	}
	if actionType != "" || opts.Extended {
		fields += ",actions"
	}
	if opts.Extended {
		fields += ",video_thruplay_watched_actions,results,cost_per_result"
	}
	path := "/" + id + "/insights?fields=" + fields + "&date_preset=" + preset
	var resp insightsResponse
	if actionType == "" && !opts.Extended {
		if err := c.doRequest(ctx, http.MethodGet, path, nil, &resp); err != nil {
			return nil, fmt.Errorf("get campaign metrics: %w", err)
		}
	} else {
		// A read of `actions` decodes only a body identityjson accepted (getChecked): a
		// duplicated key such as "value":"7","value":"0", or a repeated action_type or actions
		// key (case variants included), is resolved last-wins by encoding/json and could turn a
		// conversion count into a published zero.
		raw, err := c.getChecked(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("get campaign metrics: %w", err)
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			return nil, fmt.Errorf("get campaign metrics: %w", &transportError{Method: http.MethodGet, Path: path, Err: errors.New("the response is not an insights object")})
		}
	}
	if resp.Data == nil {
		// 2xx with no `data` field at all: the body is malformed and cannot establish
		// that the campaign had no delivery. Fail rather than return zeros a caller
		// would read as a measured result. transportError (not a plain error) because
		// the read is genuinely unresolved, not a rejection.
		return nil, &transportError{
			Method: http.MethodGet,
			Path:   path,
			Err:    fmt.Errorf("insights returned a 2xx response with no data field; cannot confirm the campaign had no delivery"),
		}
	}
	if len(*resp.Data) == 0 {
		m := &CampaignMetrics{CampaignID: id, Window: w}
		if actionType != "" {
			// No delivery in the window: a measured zero, like the counters.
			zero := 0.0
			m.Conversions = &zero
		}
		return m, nil
	}

	row := (*resp.Data)[0]
	impressions, errImpressions := rawCounter(row.Impressions, parseMetricInt)
	clicks, errClicks := rawCounter(row.Clicks, parseMetricInt)
	if errImpressions != nil || errClicks != nil {
		return nil, &transportError{
			Method: http.MethodGet,
			Path:   path,
			Err:    fmt.Errorf("decode campaign metrics row: %s", malformedCounterSummary(errImpressions, errClicks)),
		}
	}
	// Spend is decimal (e.g. "12.34"), unlike Google Ads' integer cost_micros —
	// Meta reports it in whole currency units, not minor units. See parseSpendMicros.
	costMicros, err := rawCounter(row.Spend, parseSpendMicros)
	if err != nil {
		return nil, &transportError{
			Method: http.MethodGet,
			Path:   path,
			Err:    fmt.Errorf("decode campaign metrics row: spend: %w", err),
		}
	}

	m := &CampaignMetrics{
		CampaignID:  id,
		Window:      w,
		Impressions: impressions,
		Clicks:      clicks,
		CostMicros:  costMicros,
	}
	if impressions > 0 {
		m.Ctr = float64(clicks) / float64(impressions)
	}
	if actionType != "" {
		conv, cerr := countAction(row.Actions, actionType)
		if cerr != nil {
			return nil, &transportError{
				Method: http.MethodGet,
				Path:   path,
				Err:    fmt.Errorf("decode campaign metrics row: %w", cerr),
			}
		}
		m.Conversions = conv
	}
	// A row without impressions is no delivery, the same as an empty list.
	if opts.Extended && impressions > 0 {
		extendedMetrics(m, row.Reach, row.Frequency, row.Actions, row.ThruPlays)
		resultMetrics(m, row.Results, row.CostPerResult)
	}
	return m, nil
}

// parseSpendMicros parses an Insights `spend` string (whole currency units, decimal, e.g.
// "12.34") into micros of the same currency. An empty string is a legitimate 0: Meta omits
// spend for a zero-delivery row rather than sending "0".
//
// Shared by the campaign metrics read and the audience read so the two cannot disagree about
// what a malformed spend is. The returned error never echoes the value — only its length —
// because these errors are LOGGED (see malformedCounterSummary).
func parseSpendMicros(s string) (int64, error) {
	if s == "" {
		return 0, nil
	}
	spend, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, fmt.Errorf("spend is not a number (%d bytes)", len(s))
	}
	if math.IsNaN(spend) || math.IsInf(spend, 0) {
		return 0, fmt.Errorf("spend is not finite (%d bytes)", len(s))
	}
	// Finite is not enough: spend is non-negative by definition, so a negative value is
	// malformed upstream data. Passing it through would surface a negative CostMicros, which
	// every consumer — cost-per-click, pacing, roll-ups — would silently absorb as a credit
	// rather than reject. Same guard as the LinkedIn and Reddit readers.
	if spend < 0 {
		return 0, fmt.Errorf("spend is negative (%d bytes)", len(s))
	}
	// Scale and check for overflow: a finite value like 1e307 can become +Inf when multiplied
	// by 1_000_000, and out-of-range values must be rejected before int64 conversion to
	// prevent underflow/corruption.
	//
	// The comparison is '>=', not '>': math.MaxInt64 is not exactly representable as a
	// float64, so float64(math.MaxInt64) is 2^63 — one MORE than MaxInt64. A product of
	// exactly 2^63 therefore passes a '>' guard and then wraps to MinInt64 on int64
	// conversion, corrupting the cost. (Float spacing at this magnitude is 2048, so 2^63 is
	// reachable while 2^63-1 is not; rounding does not create this case and cannot avoid it —
	// only '>=' rejects it.) Round first so sub-boundary spends are rounded rather than
	// truncated, mirroring the budget-scaling guard in client.go's applyBudget.
	scaled := math.Round(spend * 1_000_000)
	if math.IsInf(scaled, 0) || scaled >= float64(math.MaxInt64) || scaled <= float64(math.MinInt64) {
		return 0, fmt.Errorf("spend overflows int64 micros (%d bytes)", len(s))
	}
	return int64(scaled), nil
}

// malformedCounterSummary names which of the two integer counters failed and why,
// reporting BOTH when both did — the single-field form would hide a second
// malformed field behind the first.
//
// Neither this function nor parseMetricInt echoes a value. These errors propagate
// to BriefService.GetCampaignMetrics's default branch, which LOGS them, so
// interpolating the raw strings would write unvalidated upstream response content
// into the server log — a short printable secret sitting in the field would survive
// safeErrSummary's bounding and normalisation untouched, since that helper bounds
// and normalises text without knowing whether the text is ours. The field name, the
// reason, and the byte length are enough to diagnose a malformed response; the bytes
// themselves are neither needed nor safe. Same discipline as the LinkedIn parser's
// decimalCostToMicros.
func malformedCounterSummary(errImpressions, errClicks error) string {
	switch {
	case errImpressions != nil && errClicks != nil:
		return fmt.Sprintf("impressions %v; clicks %v", errImpressions, errClicks)
	case errImpressions != nil:
		return fmt.Sprintf("impressions %v", errImpressions)
	default:
		return fmt.Sprintf("clicks %v", errClicks)
	}
}
