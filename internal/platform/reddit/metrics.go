// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/identityjson"
)

// GetCampaignMetrics reads live campaign performance metrics (impressions, clicks,
// spend, derived CTR) for a single campaign from the Reddit Ads v3 reporting endpoint.
//
// # CONTRACT SOURCE: Reddit's official public OpenAPI spec (verified LFXV2-3282)
//
// The request and response shapes below are taken from Reddit's published OpenAPI
// document at https://ads-api.reddit.com/api/v3/openapi.json (linked as "Download Specs"
// from https://ads-api.reddit.com/docs/v3/), operation POST
// /ad_accounts/{ad_account_id}/reports. Reddit's own introduction states the Ads API "is
// open to all developers and does not require allowlisting or approval" — the docs are
// public and require no portal access.
//
// This supersedes the prior BLOCKED finding on LFXV2-2995, which recorded that Reddit
// published no public documentation for v3 reporting and that the shape here was an
// unverified guess inferred from this client's own conventions. That is no longer true.
// Reading the spec falsified five of the six guesses; see the notes at each site below
// and docs/knowledge/log/2026-08-18-LFXV2-3282-reddit-reporting-contract.md.
//
// VERIFIED LIVE on 23 Nov 2026 (#167): cmd/verify-metrics read campaign 2577406841688564185
// on the LF system account over last_30_days and matched Reddit's own reporting (via
// Fivetran) exactly: 505,751 impressions, 1,365 clicks, $8,190.45 spend. The same run found
// that the spec-only body was missing `breakdowns` (see campaignReportBody), and that a
// campaign with no activity comes back as an empty metrics array. Still unconfirmed:
// whether the account's configured attribution window shifts the numbers, and whether
// ends_at's last hour is inclusive.
func (c *Client) GetCampaignMetrics(ctx context.Context, campaignID string, window model.MetricsWindow) (*model.CampaignMetrics, error) {
	return c.getCampaignMetrics(ctx, campaignID, window, MetricsReadOptions{})
}

// GetCampaignMetricsWithConversions is GetCampaignMetrics that also requests the click-through
// conversions of one pixel event (#857): CONVERSION_<EVENT>_CLICKS, returned on each row as
// conversion_<event>_clicks (components_enums_report_field and components_schema_report_metric
// in Reddit's v3 OpenAPI document). event must be one of ConversionEvents, case-insensitive;
// anything else is refused before any request. The sum is set in Conversions only when EVERY
// row carries the field as a number: a null or missing value on any row leaves Conversions nil,
// because the spec types it ["integer","null"] and documents no omit-on-zero rule, so an absent
// value is not a measurement of zero. Impressions, clicks and spend are read and checked exactly
// as GetCampaignMetrics reads them.
func (c *Client) GetCampaignMetricsWithConversions(ctx context.Context, campaignID string, window model.MetricsWindow, event string) (*model.CampaignMetrics, error) {
	if strings.TrimSpace(event) == "" {
		return nil, errNotAConversionEvent
	}
	return c.ReadCampaignMetrics(ctx, campaignID, window, MetricsReadOptions{ConversionEvent: event})
}

var errNotAConversionEvent = errors.New("get campaign metrics: not a conversion event this read can count")

// MetricsReadOptions selects what ReadCampaignMetrics requests beyond impressions, clicks and
// spend. The zero value is GetCampaignMetrics' read, byte for byte.
type MetricsReadOptions struct {
	// ConversionEvent, when set, also requests that pixel event's click-through conversions; see
	// GetCampaignMetricsWithConversions (#857). It must be one of ConversionEvents.
	ConversionEvent string
	// Extended also requests reach, frequency, engaged clicks and the video counters (#868); see
	// extendedReportFields.
	Extended bool
}

// ReadCampaignMetrics is GetCampaignMetrics with the optional fields opts selects. A
// ConversionEvent outside ConversionEvents is refused before any request.
func (c *Client) ReadCampaignMetrics(ctx context.Context, campaignID string, window model.MetricsWindow, opts MetricsReadOptions) (*model.CampaignMetrics, error) {
	if opts.ConversionEvent != "" {
		canonical := strings.ToUpper(strings.TrimSpace(opts.ConversionEvent))
		if !slices.Contains(conversionEvents, canonical) {
			return nil, errNotAConversionEvent
		}
		opts.ConversionEvent = canonical
	}
	return c.getCampaignMetrics(ctx, campaignID, window, opts)
}

// conversionClicksField is the report field, and conversionClicksKey the row key, of one pixel
// event's click-through conversions (#857).
func conversionClicksField(event string) string { return "CONVERSION_" + event + "_CLICKS" }
func conversionClicksKey(event string) string   { return strings.ToLower(conversionClicksField(event)) }

func (c *Client) getCampaignMetrics(ctx context.Context, campaignID string, window model.MetricsWindow, opts MetricsReadOptions) (*model.CampaignMetrics, error) {
	event := opts.ConversionEvent
	id := strings.TrimSpace(campaignID)
	if id == "" {
		return nil, fmt.Errorf("get campaign metrics: %w", ErrInvalidCampaignID)
	}
	if !accountIDRe.MatchString(id) {
		// Reuses the same letters/digits/underscores guard the create/toggle paths apply to
		// every id interpolated into a Reddit v3 path. Here it does double duty: the id is
		// also interpolated into the `filter` DSL string below, where a comma would split
		// one filter term into two and silently widen the report's scope.
		return nil, fmt.Errorf("get campaign metrics: %w", ErrInvalidCampaignID)
	}

	// Validated BEFORE the account is resolved, matching the ordering LinkedIn's
	// ValidateMetricsWindow documents: an unsupported window is a permanent 400 no matter
	// what state the account/connection is in, so checking it first stops a misconfigured
	// account from masking it as a retryable failure.
	startsAt, endsAt, err := dateRangeForWindow(window, c.now())
	if err != nil {
		return nil, fmt.Errorf("get campaign metrics: %w", err)
	}

	accountID := strings.TrimSpace(c.account.AccountID)
	if accountID == "" {
		return nil, fmt.Errorf("get campaign metrics: reddit account ID is not configured")
	}
	if !accountIDRe.MatchString(accountID) {
		// The account id is configuration, not upstream content, but it is not echoed here:
		// this error reaches the service's logging branch, and no id belongs in a log line.
		return nil, fmt.Errorf("get campaign metrics: reddit account ID is not a valid identifier")
	}

	// The request body is corrected against the spec (LFXV2-3282) and the live API (#167);
	// see campaignReportBody.
	reqBody := campaignReportBody(id, startsAt, endsAt)
	if event != "" || opts.Extended {
		data := reqBody["data"].(map[string]any)
		fields := slices.Clone(data["fields"].([]string))
		if event != "" {
			fields = append(fields, conversionClicksField(event))
		}
		if opts.Extended {
			for _, f := range extendedReportFields {
				fields = append(fields, f.field)
			}
		}
		data["fields"] = fields
	}

	resp, err := c.request(ctx, http.MethodPost, "/ad_accounts/"+accountID+"/reports", reqBody)
	if err != nil {
		// Sanitize the PATH before the error escapes. request() builds apiError/transportError
		// with the real request path, which interpolates the ad account id, and both stringify
		// that path into the service's warning log. reportDecodeError already pins the literal
		// "reports" for the same reason on the 2xx-decode arm; without this, the non-2xx and
		// transport arms — the ones that actually fire on an outage — would still leak it.
		return nil, fmt.Errorf("get campaign metrics: %w", redactReportPath(err, accountID))
	}

	// A conversions or extended read publishes counts read from a decoded map, so a body that
	// repeats a key (exact or case-folded, at any level) is refused before decoding:
	// encoding/json keeps the last value, which could hide a negative or unreadable one behind a
	// readable zero (#857, #868). The same guard as readBreakdownReport. The plain read keeps its
	// existing decode.
	if event != "" || opts.Extended {
		if err := identityjson.Check(resp.raw); err != nil {
			return nil, reportDecodeError(err)
		}
	}
	rows, err := decodeReportRows(resp.Data)
	if err != nil {
		return nil, reportDecodeError(err)
	}
	// This read takes one page. A report Reddit says continues (a next_url, or a pagination
	// object it cannot read) has rows this read never sees, so nothing that claims to cover the
	// window — conversions, the extended counters, reach and frequency — is published from it:
	// they stay nil ("Reddit did not tell us"), never a partial total (#868).
	continued := (event != "" || opts.Extended) && reportContinued(resp.Pagination)
	if len(rows) == 0 && !continued {
		// An empty metrics array is real zero-activity, not an error — mirrors every
		// sibling platform's "campaign exists but had no activity" handling. Reachable
		// only for an explicit array: decodeReportRows rejects a null or missing metrics
		// field, so "no rows" here always means Reddit said so.
		empty := &model.CampaignMetrics{CampaignID: id, Window: window}
		if event != "" {
			// No delivery in the window: zero conversions is a measurement here (#857).
			var zero float64
			empty.Conversions = &zero
			empty.ConversionsStatus = model.ConversionsReported
		}
		if opts.Extended {
			// The additive counters are measured zeros, as conversions are; reach and frequency
			// are not read from fewer or more than one row (see applyExtendedMetrics).
			if err := applyExtendedMetrics(empty, nil); err != nil {
				return nil, reportDecodeError(err)
			}
		}
		return empty, nil
	}

	// The plain read (event == "") never sets metrics.Conversions: nothing in it names a
	// conversion field, so nil says "Reddit did not tell us". The #857 read (event set) sets it
	// only from sumConversionClicks over the one CONVERSION_<EVENT>_CLICKS field it asked for, and
	// leaves it nil when any row lacks that value.
	var metrics model.CampaignMetrics
	impressions, clicks, spendMicros, err := sumReportRows(rows, id)
	if err != nil {
		return nil, reportDecodeError(err)
	}
	metrics.Impressions = impressions
	metrics.Clicks = clicks
	metrics.CostMicros = spendMicros
	// CTR is recomputed from the totals rather than read from the row's own `ctr` field,
	// which the spec also offers. Across multiple rows a per-row rate cannot be summed,
	// and averaging rates weights a quiet day equally with a busy one; deriving it once
	// from the totals is correct for any row count and matches every sibling client.
	if metrics.Impressions > 0 {
		metrics.Ctr = float64(metrics.Clicks) / float64(metrics.Impressions)
	}
	metrics.CampaignID = id
	metrics.Window = window
	if continued {
		return &metrics, nil
	}
	if event != "" {
		conversions, ok, err := sumConversionClicks(resp.Data, conversionClicksKey(event))
		if err != nil {
			return nil, reportDecodeError(err)
		}
		if ok {
			metrics.Conversions = &conversions
			metrics.ConversionsStatus = model.ConversionsReported
		}
	}
	if opts.Extended {
		var env struct {
			Metrics []map[string]json.RawMessage `json:"metrics"`
		}
		if err := json.Unmarshal(resp.Data, &env); err != nil {
			return nil, reportDecodeError(fmt.Errorf("\"data\" is not a report object (%d bytes)", len(resp.Data)))
		}
		if err := applyExtendedMetrics(&metrics, env.Metrics); err != nil {
			return nil, reportDecodeError(err)
		}
	}
	return &metrics, nil
}

// reportContinued reports whether a report response says more rows follow: a non-empty
// pagination.next_url. A pagination value that is present but cannot be read counts as continued,
// so an unreadable envelope never lets a one-page total pass as the whole window.
func reportContinued(pagination json.RawMessage) bool {
	if len(pagination) == 0 || string(pagination) == "null" {
		return false
	}
	var p struct {
		NextURL *string `json:"next_url"`
	}
	if err := json.Unmarshal(pagination, &p); err != nil {
		return true
	}
	return p.NextURL != nil && strings.TrimSpace(*p.NextURL) != ""
}

// extendedReportField is one report field of the extended read (#868): field is the
// components_enums_report_field member sent in `fields`, key the components_schema_report_metric
// property it comes back as, and set where the summed value lands on the model.
type extendedReportField struct {
	field, key string
	set        func(m *model.CampaignMetrics, v *int64)
}

// extendedReportFields are the fields of the extended read (#868), in the order they are
// requested. The ones with a setter are ADDITIVE counters, each typed ["integer","null"] int64 in
// Reddit's v3 OpenAPI document. Reach and frequency come last with no setter: they are not summed
// (see applyExtendedMetrics).
var extendedReportFields = []extendedReportField{
	{"ENGAGED_CLICK", "engaged_click", func(m *model.CampaignMetrics, v *int64) { m.EngagedClicks = v }},
	{"VIDEO_STARTED", "video_started", func(m *model.CampaignMetrics, v *int64) { m.VideoStarted = v }},
	{"VIDEO_WATCHED_3_SECONDS", "video_watched_3_seconds", func(m *model.CampaignMetrics, v *int64) { m.VideoWatched3Seconds = v }},
	{"VIDEO_WATCHED_25_PERCENT", "video_watched_25_percent", func(m *model.CampaignMetrics, v *int64) { m.VideoWatched25Percent = v }},
	{"VIDEO_WATCHED_50_PERCENT", "video_watched_50_percent", func(m *model.CampaignMetrics, v *int64) { m.VideoWatched50Percent = v }},
	{"VIDEO_WATCHED_75_PERCENT", "video_watched_75_percent", func(m *model.CampaignMetrics, v *int64) { m.VideoWatched75Percent = v }},
	{"VIDEO_WATCHED_100_PERCENT", "video_watched_100_percent", func(m *model.CampaignMetrics, v *int64) { m.VideoWatched100Percent = v }},
	{"REACH", "reach", nil},
	{"FREQUENCY", "frequency", nil},
}

// applyExtendedMetrics sets the extended read's values (#868) on m from the report rows, which
// sumReportRows has already attributed to the campaign.
//
// Each additive counter is the sum over the rows, with the guards sumConversionClicks applies:
// a null or missing value on ANY row leaves that counter nil (absent is not a measured zero),
// and a value that is not a non-negative integer, or a total that would overflow, fails the read.
// No rows is a measured zero, as it is for conversions.
//
// Reach (unique users) and frequency (Reddit's average impressions per user) do not add across
// rows, so they are read only when the report is exactly ONE row: the campaign over the whole
// window, which is what the CAMPAIGN_ID breakdown returns. With none or several (a per-day
// split, a second page) both stay nil, and frequency is never derived here. A reach that is not
// a non-negative integer fails the read like any counter; a frequency that is null, missing, not
// a number or negative is left nil instead, since it is a ratio and not a count.
func applyExtendedMetrics(m *model.CampaignMetrics, rows []map[string]json.RawMessage) error {
	for _, f := range extendedReportFields {
		if f.set == nil {
			continue
		}
		total, ok, err := sumRowCounter(rows, f.key)
		if err != nil {
			return err
		}
		if ok {
			f.set(m, &total)
		}
	}
	if len(rows) != 1 {
		return nil
	}
	if raw, has := rows[0]["reach"]; has && !isNullJSON(raw) {
		var n int64
		if err := json.Unmarshal(raw, &n); err != nil || n < 0 {
			return errors.New("row 0: reach is not a non-negative integer")
		}
		m.Reach = &n
	}
	if raw, has := rows[0]["frequency"]; has && !isNullJSON(raw) {
		var f float64
		// encoding/json refuses a number outside float64 range, so f is finite when err is nil.
		if err := json.Unmarshal(raw, &f); err == nil && f >= 0 && !math.IsInf(f, 0) && !math.IsNaN(f) {
			m.Frequency = &f
		}
	}
	return nil
}

// sumConversionClicks sums one conversion counter across the report rows (#857). ok is false when
// any row lacks the key or carries null: the total is then not a measurement and is not reported.
// A value that is not a non-negative integer fails the read, like a bad impressions count. No
// upstream value is quoted in an error.
func sumConversionClicks(data json.RawMessage, key string) (float64, bool, error) {
	var env struct {
		Metrics []map[string]json.RawMessage `json:"metrics"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return 0, false, fmt.Errorf("\"data\" is not a report object (%d bytes)", len(data))
	}
	total, ok, err := sumRowCounter(env.Metrics, key)
	if err != nil {
		// key is this package's own field name, so naming the counter quotes no upstream value.
		return 0, false, fmt.Errorf("conversions: %w", err)
	}
	return float64(total), ok, nil
}

// sumRowCounter sums one integer counter across the report rows. ok is false when any row lacks
// key or carries null: the total is then not a measurement. A value that is not a non-negative
// integer, or a total that would overflow int64, is an error naming the row and key but no
// upstream value. Every row is checked whatever its position, so an absent value never hides a
// malformed one on a later row: the outcome does not depend on row order. No rows is a measured
// zero.
func sumRowCounter(rows []map[string]json.RawMessage, key string) (int64, bool, error) {
	var total int64
	complete := true
	for i, row := range rows {
		raw, has := row[key]
		if !has || isNullJSON(raw) {
			complete = false
			continue
		}
		var n int64
		if err := json.Unmarshal(raw, &n); err != nil || n < 0 {
			return 0, false, fmt.Errorf("row %d: %s is not a non-negative integer", i, key)
		}
		if n > math.MaxInt64-total {
			return 0, false, fmt.Errorf("row %d: %s total would overflow", i, key)
		}
		total += n
	}
	if !complete {
		return 0, false, nil
	}
	return total, true, nil
}

// isNullJSON reports whether raw is the JSON literal null (surrounding space allowed).
func isNullJSON(raw json.RawMessage) bool {
	return strings.TrimSpace(string(raw)) == "null"
}

// campaignReportBody is the one single-campaign report request this repository has verified
// against Reddit, shared by GetCampaignMetrics and the account monitor
// (fetchMonitorCampaignReport) so the two reads cannot drift apart. It follows the spec's
// GetReportRequestBody schema, {"data": {...}} with starts_at, ends_at and fields required:
//   - `fields` and `breakdowns` are UPPERCASE enum members (IMPRESSIONS, CLICKS, SPEND,
//     CAMPAIGN_ID) (LFXV2-3282).
//   - the campaign is scoped by `filter`, a comma-separated STRING DSL of the form
//     "{entity}:{field}{op}{value}". There is no `campaign_ids` array: the schema sets
//     additionalProperties:false and would reject one.
//   - CAMPAIGN_ID is sent as a FIELD and as a BREAKDOWN. A live read on 23 Nov 2026 (#167)
//     showed that with the filter and no breakdown, Reddit aggregates the window into one row
//     WITHOUT campaign_id, even though CAMPAIGN_ID is in fields, so every row failed the
//     provenance check in sumReportRows. With the breakdown, each row carries the id. A
//     campaign with no activity in the window then comes back as an empty metrics array,
//     which sumReportRows reads as zero.
//
// `time_zone_id` is omitted. The spec documents UTC as the default, but the same live read
// matched Fivetran's account-time (America/New_York) daily totals exactly from the start
// day, so Reddit appears to apply the ad account's time zone instead. Windows are therefore
// day-aligned in account time, not UTC.
func campaignReportBody(campaignID, startsAt, endsAt string) map[string]any {
	return map[string]any{
		"data": map[string]any{
			"starts_at":  startsAt,
			"ends_at":    endsAt,
			"fields":     []string{"CAMPAIGN_ID", "IMPRESSIONS", "CLICKS", "SPEND"},
			"breakdowns": []string{"CAMPAIGN_ID"},
			"filter":     "campaign:id==" + campaignID,
		},
	}
}

// reportDecodeError wraps a report-decoding failure as a transportError, the
// classification this client uses for a 2xx whose body could not be believed.
//
// The path is the literal "reports" rather than the real request path: the account id is
// interpolated into that path, and transportError.Err reaches the service's error log.
func reportDecodeError(err error) error {
	return &transportError{
		Method: http.MethodPost,
		Path:   "reports",
		Err:    fmt.Errorf("decode campaign metrics response: %w", err),
	}
}

// sumReportRows validates every report row against wantCampaignID (see reportRow.validate:
// a missing/null field, a row attributed to another campaign, a negative counter or clicks
// without impressions are all refused) and sums impressions, clicks and spend across them.
// Shared by GetCampaignMetrics and the account monitor's per-campaign read, so the two
// readers of the one verified reporting operation cannot disagree about which rows they
// believe or how they total them.
//
// A refused row fails the whole sum rather than being skipped: a row the reader cannot
// attribute or believe might carry this campaign's numbers, so dropping it would publish a
// partial total as a complete one.
//
// Only the running SUMS can overflow — validate() has already rejected a nil field and a
// negative value, so each value is individually in range.
func sumReportRows(rows []reportRow, wantCampaignID string) (impressions, clicks, spendMicros int64, err error) {
	for i, row := range rows {
		if err := row.validate(wantCampaignID); err != nil {
			return 0, 0, 0, fmt.Errorf("row %d: %w", i, err)
		}
		if *row.Impressions > math.MaxInt64-impressions {
			return 0, 0, 0, fmt.Errorf("row %d: impressions total would overflow", i)
		}
		impressions += *row.Impressions

		if *row.Clicks > math.MaxInt64-clicks {
			return 0, 0, 0, fmt.Errorf("row %d: clicks total would overflow", i)
		}
		clicks += *row.Clicks

		// CORRECTED against the spec (LFXV2-3282): spend is an int64 in MICROCURRENCY
		// ("The amount spent during this report period (microcurrency)"), so it needs no
		// conversion at all. The previous code parsed it as a decimal-currency STRING and
		// multiplied by 1e6 — against the real contract that path fails to decode outright
		// (a JSON number into a Go string), which is the loud failure, but had it been
		// written to coerce instead it would have reported every spend figure one million
		// times too large. This is also the one guess the client's own proven conventions
		// already argued against: every monetary value the create path sends is an integer
		// micro-dollar count (goal_value carries toMicrodollars(BudgetUSD)).
		//
		// NOTE the spec says "microcurrency", not micro-dollars: the unit is the ad
		// account's own billing currency, which this client does not read. CostMicros is
		// therefore micros of an unspecified currency, exactly as it is for X — callers
		// must not sum it across platforms. internal/service records the same caveat.
		if *row.Spend > math.MaxInt64-spendMicros {
			return 0, 0, 0, fmt.Errorf("row %d: cost total would overflow", i)
		}
		spendMicros += *row.Spend
	}
	return impressions, clicks, spendMicros, nil
}

// redactReportPath removes the ad account id from any error returned by the report request.
//
// The account id is a tenant identifier interpolated into the request path, and every error
// out of request() carries that path into the service's warning log. reportDecodeError pins
// the literal "reports" for the same reason on the 2xx-decode arm.
//
// This is a SUBSTITUTION over the rendered message, not a type switch, and that is
// deliberate. request() returns the account-bearing path through at least seven distinct
// arms — *apiError, *transportError, and five plain fmt.Errorf values (body encode, request
// build, pre-send dial, rate-limit abort, retries exhausted) — and net/http nests its own
// *url.Error inside some of them, printing the FULL request URL from the inner Error()
// regardless of any outer wrapper. Enumerating types missed the plain arms; peeling one
// *url.Error layer missed the nested ones. Replacing the account segment wherever it appears
// in the final text covers every arm, including ones added later, which is the property that
// matters for a log sink.
//
// The wrapped error chain is preserved so errors.Is/As classification (timeouts, context
// cancellation, createOutcomeAmbiguous) is unaffected — only the rendered message changes.
func redactReportPath(err error, accountID string) error {
	if err == nil {
		return nil
	}
	id := strings.TrimSpace(accountID)
	if id == "" {
		return err
	}
	msg := err.Error()
	// Replace the account-bearing path segment wherever it appears: in a bare path
	// ("/ad_accounts/<id>/reports") and inside a full URL that net/http echoed.
	cleaned := strings.ReplaceAll(msg, "/ad_accounts/"+id+"/reports", "/ad_accounts/<redacted>/reports")
	// Belt-and-braces: catch any remaining bare occurrence of the id (e.g. a path shape this
	// client does not build today).
	cleaned = strings.ReplaceAll(cleaned, id, "<redacted>")
	if cleaned == msg {
		return err
	}
	return &redactedError{msg: cleaned, err: err}
}

// redactedError renders a sanitized message while keeping the original chain reachable for
// errors.Is/As, so classification that depends on the cause is unchanged.
type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }

// reportEnvelope is the response's "data" object, per the spec's Report schema.
//
// CORRECTED against the spec (LFXV2-3282): "data" is an OBJECT carrying a "metrics"
// array, not the bare array the previous code unmarshaled into. Against the real
// contract that decode fails outright rather than misreporting, but it would have made
// every read fail with a JSON type error naming an internal Go type, which says nothing
// about what the endpoint actually returned.
//
// Metrics is a pointer so a missing or null "metrics" field is distinguishable from an
// explicit empty array: the first is a response we cannot interpret, the second is
// genuine zero activity. Reporting the former as zero would publish a failure as a
// measurement.
type reportEnvelope struct {
	Metrics *[]reportRow `json:"metrics"`
}

// decodeReportRows decodes the report envelope's "data" field into metric rows.
//
// A null, missing, or non-object data field, and a null or missing metrics array within
// it, are all errors rather than zero activity. Only an explicit array means the campaign
// genuinely had none.
func decodeReportRows(data json.RawMessage) ([]reportRow, error) {
	if len(data) == 0 {
		return nil, errors.New("response has no \"data\" field")
	}
	var env reportEnvelope
	if err := json.Unmarshal(data, &env); err != nil {
		// The decoder's message can quote fragments of the response body, which is
		// unvalidated upstream content that reaches the server log. Report the shape
		// failure and the byte length instead, matching LinkedIn's metrics decoder.
		return nil, fmt.Errorf("\"data\" is not a report object (%d bytes)", len(data))
	}
	if env.Metrics == nil {
		return nil, errors.New("\"data\" has no \"metrics\" array")
	}
	return *env.Metrics, nil
}

// reportRow is one entry of the report response's "metrics" array, per the spec's
// ReportMetric schema. That schema defines over a thousand optional properties; only the
// four this client requests are decoded.
//
// EVERY FIELD IS A POINTER ON PURPOSE, and this is not defensive habit — the spec types
// impressions, clicks, and spend as ["integer","null"], so Reddit may return an explicit
// JSON null for any of them. A value field would decode null to 0, which is
// indistinguishable from a campaign that genuinely served nothing. A pointer makes
// "absent or null" distinguishable from "zero", and validate() turns it into a refusal.
//
// This is stricter than googleads, deliberately and for a documented reason: Google Ads
// is DOCUMENTED to omit zero-valued metrics, so there an empty value is a real zero.
// Reddit's spec documents no such omit-on-zero behaviour, so there is nothing here to
// justify reading an absent metric as a measurement of zero. If a live account later
// shows Reddit does omit zero metrics, relax these guards deliberately, with that
// evidence in hand — not by observing zeros.
type reportRow struct {
	CampaignID  *string `json:"campaign_id"`
	Impressions *int64  `json:"impressions"`
	Clicks      *int64  `json:"clicks"`
	// Spend is int64 microcurrency per the spec — NOT a decimal string. See the unit note
	// in GetCampaignMetrics.
	Spend *int64 `json:"spend"`
}

// validate rejects a row that cannot be believed: a missing or null field, a mismatched
// campaign id, or a negative counter.
//
// No upstream value is interpolated into any message here. These errors reach the
// service's error log, and the response is unvalidated content.
func (r reportRow) validate(wantCampaignID string) error {
	// A missing field means either that Reddit returned an explicit null (which the spec
	// permits for every metric) or that the requested field was not echoed onto the row.
	// Checked first so an unusable row is reported as "the fields are not there" rather
	// than as some downstream symptom of it.
	var missing []string
	// NOTE this particular arm is NOT revert-binding, and that is recorded rather than
	// claimed as coverage. Making CampaignID a value field and dropping this check leaves
	// every test passing: a nil id decodes to "", which the provenance comparison below
	// then rejects anyway, since "" can never equal a valid campaign id. The arm stays
	// because it reports the accurate CAUSE — "the row carried no campaign_id" rather than
	// "the row is for a different campaign" — and that distinction is what a responder
	// acts on. Mutation-verified as surviving; the metric-field arms below are killed.
	if r.CampaignID == nil {
		missing = append(missing, "campaign_id")
	}
	if r.Impressions == nil {
		missing = append(missing, "impressions")
	}
	if r.Clicks == nil {
		missing = append(missing, "clicks")
	}
	if r.Spend == nil {
		missing = append(missing, "spend")
	}
	if len(missing) > 0 {
		// Naming the absent fields is what makes a failure actionable in one read: the
		// responder learns which requested fields the report did not carry, rather than
		// debugging a zero. These names are this package's own literals, matching the
		// `fields` list sent above, so they are safe to echo.
		return fmt.Errorf("row is missing or null field(s) %s — the report did not carry every requested field; expected campaign_id, impressions, clicks, spend", strings.Join(missing, ", "))
	}

	// Do not trust that the `filter` term actually scoped the report to this campaign: a
	// filter that Reddit parsed differently than intended would otherwise fold another
	// campaign's impressions, clicks, and spend into these totals. The ids are NOT echoed
	// — a mismatched id is upstream content.
	if *r.CampaignID != wantCampaignID {
		return errors.New("row campaign id does not match the requested campaign")
	}
	if *r.Impressions < 0 {
		return errors.New("negative impressions")
	}
	if *r.Clicks < 0 {
		return errors.New("negative clicks")
	}
	if *r.Spend < 0 {
		return errors.New("negative spend")
	}
	// Clicks without impressions is not a low number, it is an impossible one: every click
	// is preceded by the impression that carried it. Reaching here means the row does not
	// describe reality, and reporting it would publish Ctr=0 beside a non-zero click
	// count. LinkedIn's metrics client applies the same guard for the same reason.
	if *r.Clicks > 0 && *r.Impressions == 0 {
		return errors.New("row reports clicks with zero impressions")
	}
	return nil
}

// ErrInvalidCampaignID is returned when a caller-supplied campaign ID is empty or
// contains characters outside the safe charset this client requires for every id
// interpolated into a Reddit v3 API path or report filter expression.
var ErrInvalidCampaignID = errors.New("campaign id must be non-empty and contain only letters, digits, and underscores")

// ErrInvalidAccountID is returned when a caller-supplied account ID is empty or contains
// characters outside the same safe charset ErrInvalidCampaignID enforces for campaign ids —
// kept as a distinct sentinel so errors.Is can tell "bad account id" from "bad campaign id"
// apart, which callers and logs both need (see ValidateAccountID and ListAccountCampaigns'
// account-id guards).
var ErrInvalidAccountID = errors.New("account id must be non-empty and contain only letters, digits, and underscores")

// ErrUnsupportedWindow is returned for a model.MetricsWindow this client does not map to a
// Reddit reporting date range.
var ErrUnsupportedWindow = errors.New("unsupported metrics window")

// supportedMetricsWindows is exactly the set dateRangeForWindow maps to a Reddit reporting
// range. Package-level and clock-free so a caller can answer "Reddit cannot serve this
// window" without a Client, credentials, or a network call — the same reason LinkedIn's
// equivalent exists.
var supportedMetricsWindows = map[model.MetricsWindow]struct{}{
	model.MetricsWindowToday:      {},
	model.MetricsWindowLast7Days:  {},
	model.MetricsWindowLast30Days: {},
	model.MetricsWindowThisMonth:  {},
	model.MetricsWindowLastMonth:  {},
}

// ValidateMetricsWindow reports whether this client can map window to a Reddit reporting
// range, returning ErrUnsupportedWindow if it cannot.
func ValidateMetricsWindow(window model.MetricsWindow) error {
	if _, ok := supportedMetricsWindows[window]; !ok {
		return fmt.Errorf("%w: %q", ErrUnsupportedWindow, window)
	}
	return nil
}

// reportTimestampLayout renders a report bound in the format the spec requires for
// starts_at/ends_at: "Must follow the `YYYY-MM-DDTHH:00:00Z` format. Can only be of
// hourly granularity."
//
// CORRECTED against the spec (LFXV2-3282). Both earlier renderings were wrong: a bare
// "YYYY-MM-DD" omits the required time component, and this client's own
// toRedditTimestamp renders a "+00:00" offset where the reporting endpoint documents a
// literal "Z". A rejected format is the loud failure; the quiet one is a format Reddit
// accepts but reads as a different instant, which returns a well-formed report for the
// wrong period — a number that looks entirely healthy. That is why this layout is pinned
// here rather than reusing the write path's helper.
const reportTimestampLayout = "2006-01-02T15:00:00Z"

// dateRangeForWindow maps the shared model.MetricsWindow literal to the starts_at/ends_at
// pair for a report request.
//
// The window is anchored to the UTC calendar date: now is converted with .UTC() before
// year/month/day are extracted, so every caller gets the same range regardless of the
// process clock's zone, and it matches the UTC default the spec documents for
// time_zone_id. Both month boundaries are derived from the first-of-month anchor rather
// than via AddDate(0, -1, 0) on today's day-of-month, since AddDate normalizes an invalid
// day (subtracting a month from the 31st) into the FOLLOWING month, which would silently
// shift this_month and last_month on 29th/30th/31st days.
//
// The end bound is the 23:00 hour of its day, not midnight. The spec permits only hourly
// granularity, so 23:00 is the last addressable hour of an inclusive final day; rendering
// midnight instead would ask for a range that stops as the final day BEGINS and would
// drop almost all of it, reporting a number that is merely low rather than obviously
// wrong. Whether Reddit treats ends_at as inclusive of that hour is not stated by the
// spec and cannot be settled without a live account: if it is exclusive, this range
// under-reports by the final hour. That is recorded rather than assumed away.
//
// now is injected (via c.now()) rather than read from time.Now() directly.
func dateRangeForWindow(window model.MetricsWindow, now time.Time) (startsAt, endsAt string, err error) {
	// Checked first so this function and ValidateMetricsWindow can never disagree about
	// which windows are supported; TestValidateMetricsWindowMatchesDateRangeForWindow pins
	// that they agree for every model.MetricsWindow.
	if err := ValidateMetricsWindow(window); err != nil {
		return "", "", err
	}
	now = now.UTC()
	year, month, day := now.Date()
	today := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	firstOfThisMonth := time.Date(year, month, 1, 0, 0, 0, 0, time.UTC)

	var start, end time.Time
	switch window {
	case model.MetricsWindowToday:
		start, end = today, today
	case model.MetricsWindowLast7Days:
		start, end = today.AddDate(0, 0, -6), today // 6 days before today = 7 inclusive
	case model.MetricsWindowLast30Days:
		start, end = today.AddDate(0, 0, -29), today // 29 days before today = 30 inclusive
	case model.MetricsWindowThisMonth:
		start, end = firstOfThisMonth, today
	case model.MetricsWindowLastMonth:
		// One day before the first of this month is always the last day of the previous
		// month, regardless of how many days that month has.
		lastDayOfLastMonth := firstOfThisMonth.AddDate(0, 0, -1)
		start = time.Date(lastDayOfLastMonth.Year(), lastDayOfLastMonth.Month(), 1, 0, 0, 0, 0, time.UTC)
		end = lastDayOfLastMonth
	default:
		// Unreachable: ValidateMetricsWindow above rejects anything not in the switch, and
		// a test pins the two in agreement. Kept as a defensive backstop.
		return "", "", fmt.Errorf("%w: %q", ErrUnsupportedWindow, window)
	}
	startsAt, endsAt = reportRange(start, end)
	return startsAt, endsAt, nil
}

// reportRange renders an INCLUSIVE range of UTC calendar days [startDay, endDay] as the
// starts_at/ends_at pair a report request takes: startDay's 00:00 hour and endDay's 23:00
// hour. See dateRangeForWindow for why the end bound is the 23:00 hour rather than midnight
// (midnight stops the range as its final day begins). Both GetCampaignMetrics' windows and
// the account monitor's trailing-days range render through here, so the two readers of the
// one verified reporting operation cannot disagree about where a day ends.
//
// Each bound is truncated to its UTC calendar day first, so a caller passing an instant
// mid-day still gets whole-day bounds.
func reportRange(startDay, endDay time.Time) (startsAt, endsAt string) {
	s := startDay.UTC()
	e := endDay.UTC()
	s = time.Date(s.Year(), s.Month(), s.Day(), 0, 0, 0, 0, time.UTC)
	e = time.Date(e.Year(), e.Month(), e.Day(), 0, 0, 0, 0, time.UTC)
	return s.Format(reportTimestampLayout), e.Add(23 * time.Hour).Format(reportTimestampLayout)
}
