// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

// ---------------------------------------------------------------------------
// Keyword + audience INSIGHTS (project-scoped reads) and keyword ACTIONS
// (pause/remove on an existing ad-group criterion).
//
// Everything here is scoped to the client's own customer id. These are reads of,
// and mutations to, resources that already exist upstream — nothing in this file
// creates a keyword. Criterion creation is GA-4's createAdGroupTargeting.
// ---------------------------------------------------------------------------

const (
	// maxKeywordRows caps the keyword performance read. The GAQL query orders by
	// impressions descending and asks for one row beyond the cap, so a full page is
	// distinguishable from a truncated one — see GetKeywordPerformance.
	//
	// A cap is necessary because the scoped campaign set's keyword count is unbounded and
	// this is a synchronous read feeding a UI table. It is documented in the API contract via
	// the `truncated` flag rather than hidden: a silently-capped total presented as the
	// project's whole spend is a wrong number, not merely an incomplete one.
	maxKeywordRows = 50

	// minQualityScore and maxQualityScore bound Google's quality rating.
	//
	// These MUST equal the Minimum(1)/Maximum(10) declared on quality_score in the design.
	// The generated client validates the response against that declaration, so a value these
	// constants admit but the design rejects fails the ENTIRE keywords response rather than
	// one field — which is why keywordQualityScore drops an out-of-range score instead of
	// clamping it into range and reporting a rating Google never gave.
	// TestKeywordQualityScoreBoundsMatchTheDesign pins the two together.
	minQualityScore = 1
	maxQualityScore = 10

	// maxKeywordActions bounds one keyword-actions batch. It matches maxKeywords (the
	// create path's cap) deliberately: the two surfaces address the same criteria, and a
	// caller able to create 60 keywords in one dispatch must be able to pause the same 60
	// in one request. The design layer declares the identical bound so an over-long batch
	// is refused by the generated decoder before any handler runs.
	maxKeywordActions = 60

	// maxKeywordIDLen mirrors the MaxLength the design declares on keyword-action-input's
	// ad_group_id and criterion_id, so an over-long id is refused by Goa's decoder before any
	// handler runs. It is 19 because Google Ads ids are positive int64s and math.MaxInt64
	// ("9223372036854775807") has nineteen digits: at 20 the design admitted ids that are
	// guaranteed not to name a criterion.
	//
	// The cap is the DESIGN's bound, not the client's check. A digit count cannot decide
	// whether an id names a criterion — "9999999999999999999" is nineteen digits and still
	// exceeds math.MaxInt64 — so ValidateKeywordActions parses the value through
	// canonicalCampaignID instead, and this constant exists only to keep the design's declared
	// bound honest and in one place.
	//
	// It is therefore referenced only by the test that pins it to len(math.MaxInt64) and to
	// design/brief.go's MaxLength. That is deliberate: the value it names lives in the design,
	// and a constant here is what gives the drift between the two somewhere to be asserted.
	maxKeywordIDLen = 19

	// KeywordStatusUnknown and MatchTypeUnknown are the contract's escape hatches for an
	// upstream value this client does not recognise. They are declared here rather than
	// alongside StatusEnabled/MatchTypeExact because they are NOT Google vocabulary — nothing
	// is ever SENT with these values; they exist only so a read can report an unrecognised
	// upstream value without emitting one the API contract forbids.
	KeywordStatusUnknown = "UNKNOWN"
	MatchTypeUnknown     = "UNKNOWN"

	// KeywordActionPause and KeywordActionRemove are the two supported keyword mutations.
	//
	// There is deliberately no "enable": re-enabling a keyword makes a campaign spend
	// again, and this client's keyword-action surface exists to reduce what serves, never
	// to widen it. Widening goes through the create/dispatch path where budget and flight
	// are validated together.
	KeywordActionPause = "PAUSE"
	// KeywordActionRemove is IRREVERSIBLE upstream: Google cannot re-enable a removed
	// ad-group criterion, only create a new one with a new id.
	KeywordActionRemove = "REMOVE"
)

// KeywordRow is one keyword's performance over a window, as read from Google Ads.
type KeywordRow struct {
	CriterionID string `json:"criterionId"`
	AdGroupID   string `json:"adGroupId"`
	CampaignID  string `json:"campaignId"`
	// AdGroupName and CampaignName are the human-readable names for the two ids above.
	// They are carried alongside rather than instead of the ids: the ids are what
	// keyword-actions addresses a criterion by, and a name is not unique — two ad groups
	// in different campaigns may share one. A caller displaying a name and acting on the
	// id beside it is the intended use.
	AdGroupName  string `json:"adGroupName"`
	CampaignName string `json:"campaignName"`
	Text         string `json:"text"`
	MatchType    string `json:"matchType"`
	Status       string `json:"status"`
	// QualityScore is Google's 1-10 rating, nil when Google reports none. It is a POINTER
	// because absence is a real and common state that is not zero: Google withholds the
	// score until a keyword has accrued enough impressions, and a brand-new keyword
	// legitimately has none. Zero is not a value Google ever assigns on the 1-10 scale, so
	// flattening absence to 0 would invent a "worst possible score" for exactly the
	// keywords that have not been rated yet.
	QualityScore *int64 `json:"qualityScore,omitempty"`
	Impressions  int64  `json:"impressions"`
	Clicks       int64  `json:"clicks"`
	CostMicros   int64  `json:"costMicros"`
	// Ctr is Clicks/Impressions, 0 when Impressions is 0 (never divides by zero).
	Ctr float64 `json:"ctr"`
	// Conversions carries its fraction intact — see gaqlMetricRowMetrics.Conversions.
	// Unlike QualityScore this is not a pointer: Google Ads always measures conversions
	// for a served keyword, so an absent field is a measured zero rather than an unknown.
	Conversions float64 `json:"conversions"`
}

// KeywordPerformance is the keyword read, confined to the caller's own campaigns.
type KeywordPerformance struct {
	Window MetricsWindow `json:"window"`
	Rows   []KeywordRow  `json:"rows"`
	// Truncated reports that the SCOPED CAMPAIGNS hold more PUBLISHABLE keywords than Rows
	// carries — the caller's own campaigns, which is the whole of what this read covers, and
	// never the shared customer. Without it a caller receiving exactly maxKeywordRows rows
	// cannot tell a project with few keywords from a truncated large one, and would total the
	// slice as if it were that project's complete keyword spend.
	//
	// It counts what this endpoint PUBLISHES, not what the response carried. Rows the read
	// discards — a negative criterion keyword_view returns despite the query's polarity
	// predicate — are not keywords the caller can page to, so counting them would report
	// truncation on a complete answer and send the caller looking for data that is not there.
	Truncated bool `json:"truncated"`
}

// AudienceBucket is one demographic slice's counters.
type AudienceBucket struct {
	// Dimension is "age", "gender" or "device" — which breakdown Value belongs to.
	Dimension   string  `json:"dimension"`
	Value       string  `json:"value"`
	Impressions int64   `json:"impressions"`
	Clicks      int64   `json:"clicks"`
	CostMicros  int64   `json:"costMicros"`
	Ctr         float64 `json:"ctr"`
	// Conversions is summed across the rows folded into this bucket, with its fraction
	// intact — see gaqlMetricRowMetrics.Conversions. Summable WITHIN a dimension for the
	// same reason impressions are, and counted once per dimension if summed across them.
	Conversions float64 `json:"conversions"`
}

// AudienceInsights is the demographic read across the breakdowns read, confined to the
// caller's own campaigns.
type AudienceInsights struct {
	Window  MetricsWindow    `json:"window"`
	Buckets []AudienceBucket `json:"buckets"`
}

// Audience breakdown dimension tokens. These are this broker's vocabulary, not Google's
// — each maps to a different GAQL resource below.
const (
	DimensionAge    = "age"
	DimensionGender = "gender"
	DimensionDevice = "device"
	// The location and time breakdowns (#1043, C23), read only when a caller names them.
	DimensionCountry   = "country"
	DimensionHour      = "hour"
	DimensionDayOfWeek = "day_of_week"
)

// DefaultAudienceDimensions is what GetAudienceInsights reads when no dimension is named: the
// three breakdowns it has always read, in that order, so an existing caller's queries and
// response do not change.
func DefaultAudienceDimensions() []string {
	return []string{DimensionAge, DimensionGender, DimensionDevice}
}

// ErrAudienceDimensionUnknown reports a dimension this client does not read. Refused before
// Google is contacted.
var ErrAudienceDimensionUnknown = errors.New("unknown google ads audience dimension")

// gaqlKeywordRow is one googleAds:search row for the keyword-performance query.
//
// The int64-valued fields are STRINGS: Google Ads REST emits int64 as JSON strings to avoid
// float64 precision loss (same as gaqlMetricsRow). That is not true of every number here —
// `quality_score` is int32 and `metrics.conversions` is DOUBLE upstream, so both arrive as bare
// JSON numbers and are decoded as such. The distinction is a type fact about each field, not an
// inconsistency to normalise: decoding either into a string field fails on every response that
// carries one.
type gaqlKeywordRow struct {
	AdGroupCriterion struct {
		CriterionID string `json:"criterionId"`
		Status      string `json:"status"`
		// Negative is the criterion's POLARITY. `keyword_view` carries both polarities, so
		// this is what separates a keyword from an exclusion — see the filter in
		// GetKeywordPerformance. It is a proto bool: protobuf JSON omits it when false, so an
		// ordinary positive keyword arrives with the key ABSENT and this decodes to false.
		// Absence therefore already means POSITIVE and must not be read as "unknown".
		Negative bool `json:"negative"`
		Keyword  struct {
			Text      string `json:"text"`
			MatchType string `json:"matchType"`
		} `json:"keyword"`
		// QualityInfo is absent entirely for a keyword Google has not rated yet, which is
		// why both it and the score inside it must survive as absence rather than zero.
		// The score is an int32 upstream, so it arrives as a bare JSON number — the
		// string-encoding Google applies to int64 fields does not apply here.
		QualityInfo *struct {
			QualityScore *int64 `json:"qualityScore"`
		} `json:"qualityInfo"`
	} `json:"adGroupCriterion"`
	AdGroup struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"adGroup"`
	Campaign struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"campaign"`
	Metrics gaqlMetricRowMetrics `json:"metrics"`
}

// gaqlMetricRowMetrics is the metrics block shared by the keyword and audience queries.
type gaqlMetricRowMetrics struct {
	Impressions string `json:"impressions"`
	Clicks      string `json:"clicks"`
	CostMicros  string `json:"costMicros"`
	// Conversions is a JSON NUMBER, not a string, for the same reason it is one in
	// gaqlMetricsRow: Google Ads REST string-encodes int64-valued fields to protect them
	// from float64 precision loss, and metrics.conversions is declared DOUBLE upstream, so
	// it is already a float and arrives as a bare number. Google credits fractional
	// conversions under data-driven and position-based attribution, so the fraction is
	// carried through rather than rounded here.
	//
	// Absence means a measured 0.0, not "unmeasured": proto3 JSON omits default values, so
	// a keyword or bucket with no conversions arrives with the key missing. Both readers
	// select metrics.conversions unconditionally, so there is no case where the field is
	// absent because it was not asked for.
	Conversions float64 `json:"conversions"`
}

// parseRowMetrics parses the three string-encoded metric fields and passes through the
// already-decoded conversions figure, naming only the FIELDS that failed
// and never their values — the values come straight from the upstream response body and
// the service renders this error into a log line, so echoing them would let a malformed
// metric inject attacker-influenced text (including newlines) into the log stream. Same
// reasoning as GetCampaignMetrics.
func parseRowMetrics(m gaqlMetricRowMetrics, describe string) (impressions, clicks, costMicros int64, conversions float64, err error) {
	impressions, errImpressions := parseMetricInt(m.Impressions)
	clicks, errClicks := parseMetricInt(m.Clicks)
	costMicros, errCost := parseMetricInt(m.CostMicros)
	if errImpressions != nil || errClicks != nil || errCost != nil {
		var bad []string
		if errImpressions != nil {
			bad = append(bad, "impressions")
		}
		if errClicks != nil {
			bad = append(bad, "clicks")
		}
		if errCost != nil {
			bad = append(bad, "costMicros")
		}
		return 0, 0, 0, 0, fmt.Errorf("%s: unparseable metric field(s): %s", describe, strings.Join(bad, ", "))
	}
	// Conversions needs no PARSING — it decodes as a float64 already — but it does need the
	// same magnitude validation GetCampaignMetrics applies, and for the same reason: NaN and
	// ±Inf survive JSON decoding of a bare number in some encoders, and a negative conversion
	// count is upstream corruption rather than a small number. Unchecked, each becomes a figure
	// the dashboard renders as a measurement — on keyword rows directly, and SUMMED into an
	// audience bucket's running total, where one bad row corrupts every figure in that bucket
	// rather than only its own.
	//
	// isUsableMetricDouble is that validation, shared with the two call sites in metrics.go
	// rather than restated here: this test and theirs are the same test, and the comment that
	// used to sit here explaining the '>=' bound said as much ("same reasoning as
	// GetCampaignMetrics") while leaving a third copy free to drift away from it. The bound's
	// reasoning now lives on the predicate, in one place.
	//
	// This fails the WHOLE response rather than zeroing the field, matching how this file
	// already treats an unparseable counter above: a row whose metrics cannot be trusted is not
	// a row with one missing number.
	if !isUsableMetricDouble(m.Conversions) {
		return 0, 0, 0, 0, fmt.Errorf("%s: conversions is not a usable count", describe)
	}
	return impressions, clicks, costMicros, m.Conversions, nil
}

// keywordQualityScore extracts Google's 1-10 quality score, returning nil when Google
// reported none.
//
// Absence arrives at TWO levels and both mean the same thing: `qualityInfo` is omitted
// entirely for a keyword Google has not rated, and `qualityScore` within it is omitted
// when the block exists but carries no score. Neither is an error and neither is a zero —
// Google withholds the rating until a keyword has accrued enough impressions, so a new
// keyword legitimately has none, and 0 is outside the 1-10 scale it would be mistaken for.
//
// A score OUTSIDE the 1-10 scale is treated as no score, and that guard protects the whole
// response rather than this one field. The design declares quality_score with
// Minimum(1)/Maximum(10), and Goa emits response validation in the generated CLIENT — so
// publishing an out-of-range value would make the client reject the ENTIRE keywords
// response, losing a whole report over one keyword. The row itself is kept: its impressions
// and spend are real and unaffected by an unusable score. This mirrors the reasoning behind
// the match_type/status UNKNOWN members, which exist so one unrecognised value cannot fail
// the response.
//
// The returned pointer is a fresh copy rather than the decoded row's own pointer, so a
// caller holding a KeywordRow cannot reach back into the decode buffer.
func keywordQualityScore(row gaqlKeywordRow) *int64 {
	qi := row.AdGroupCriterion.QualityInfo
	if qi == nil || qi.QualityScore == nil {
		return nil
	}
	score := *qi.QualityScore
	if score < minQualityScore || score > maxQualityScore {
		return nil
	}
	return &score
}

// ctrFor is Clicks/Impressions, 0 when Impressions is 0, so no caller divides by zero.
// Shared by the keyword and audience row builders in this file. GetCampaignMetrics still
// computes the same expression inline (metrics.go) — deliberately left alone here rather
// than refactored in a change that does not otherwise touch that path.
func ctrFor(impressions, clicks int64) float64 {
	if impressions <= 0 {
		return 0
	}
	return float64(clicks) / float64(impressions)
}

// resolveWindow applies the default and the injection allow-list. The window literal is
// concatenated into the GAQL string (GAQL has no query parameters), so an unvalidated
// caller-supplied value is a query-injection vector exactly as an unvalidated id is.
func resolveWindow(window MetricsWindow, describe string) (MetricsWindow, error) {
	w := window
	if w == "" {
		w = defaultMetricsWindow
	}
	if _, ok := validMetricsWindows[w]; !ok {
		return "", fmt.Errorf("%s: unsupported window %q", describe, window)
	}
	return w, nil
}

// normaliseKeywordStatus maps Google's AdGroupCriterionStatus onto the closed vocabulary the
// API contract declares, folding anything unrecognised onto StatusUnknown.
//
// This is required rather than cosmetic. The design declares Enum("ENABLED","PAUSED",
// "REMOVED","UNKNOWN") on the response attribute, and Goa generates a matching validator in
// the CLIENT — the server never validates its own response body, so an out-of-enum value is
// not caught here, it makes the generated client reject the ENTIRE response. Google's enum
// also carries UNSPECIFIED/UNKNOWN, and an omitted proto field decodes to "", none of which
// the contract admits.
//
// Folding onto UNKNOWN rather than dropping the row is deliberate and follows this package's
// established reading (see CampaignRef.AdvertisingChannelType): a caller must be able to tell
// "Google said something we don't handle" from "Google said nothing". The row still carries
// its ids and counters, which are what the caller acts on.
func normaliseKeywordStatus(s string) string {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case StatusEnabled:
		return StatusEnabled
	case StatusPaused:
		return StatusPaused
	case StatusRemoved:
		return StatusRemoved
	default:
		return KeywordStatusUnknown
	}
}

// normaliseKeywordMatchType maps Google's KeywordMatchType onto the closed vocabulary the API
// contract declares. Same reasoning as normaliseKeywordStatus — and the same hazard, since
// KeywordMatchType carries UNSPECIFIED and UNKNOWN of its own.
func normaliseKeywordMatchType(s string) string {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case MatchTypeExact:
		return MatchTypeExact
	case MatchTypePhrase:
		return MatchTypePhrase
	case MatchTypeBroad:
		return MatchTypeBroad
	default:
		return MatchTypeUnknown
	}
}

// GetKeywordPerformance reads the top keywords by impressions over window, across the
// campaigns named by campaignIDs — NOT the connected account's full keyword set.
//
// The scope is the tenant boundary, not a filter. Google Ads is ONE customer shared across
// every foundation, so this query is confined by `campaignScopePredicate` to the campaigns
// the calling project owns; describing it as the account's keywords obscures the very
// boundary the predicate exists to enforce, and invites a reader to treat the ids as an
// optional narrowing rather than as the thing standing between one project and everyone
// else's spend. The predicate refuses an empty list for that reason.
//
// Only ad-group criteria of type KEYWORD are returned, and the status predicate is an
// ALLOW-LIST (ENABLED, PAUSED) rather than an exclusion of REMOVED. The difference matters:
// AdGroupCriterionStatus also carries UNSPECIFIED and UNKNOWN, and an omitted proto field
// decodes to "" — all three survive `!= 'REMOVED'` and would be offered as actionable rows
// carrying a pause/remove action that cannot meaningfully apply. Enumerate the live states
// and default-deny, matching campaignRowIdentity's positive switch.
//
// Status and MatchType are additionally normalised on the way out: the read is confined to the
// project's campaigns but still returns keywords this service never created (a campaign adopted,
// or edited in the Google UI), so an unrecognised upstream value is reachable regardless of what
// the create path restricts itself to. See normaliseKeywordStatus.
//
// The query asks for maxKeywordRows+1 rows so a full page can be told from a truncated
// one; the extra row is reported as Truncated and dropped from the result — but only AFTER
// it has been decoded and tenant-checked like every other returned row, because a probe
// row is still a row the response carried. Ordering is by impressions descending, which is
// what makes a truncated answer the useful slice rather than an arbitrary one.
//
// Both the cap and Truncated count the rows this read PUBLISHES, never the rows the response
// carried. A discarded negative criterion must not consume a cap slot nor stand in for a
// keyword the caller could page to; see the counter notes in the body.
// campaignScopePredicate renders the GAQL predicate that confines a read to campaignIDs.
//
// It is the security boundary for the two reads in this file that would OTHERWISE be
// account-wide — they are campaign-scoped precisely because this predicate is applied, so
// nothing in this package returns an account-wide result. Google Ads is ONE
// customer shared across every foundation (docs/architecture.md, "Account Tenancy"), so a query
// scoped only by the connection returns every project's keywords, spend and demographics; this
// predicate is what narrows it to the campaigns the calling project actually owns.
//
// It returns an error for an EMPTY list rather than an empty string. An empty string would be
// concatenated into the query and silently restore the account-wide read — the exact defect this
// exists to prevent, reintroduced by the one input most likely to occur (a project that has
// dispatched nothing). Callers must handle "no campaigns" before building a query; making the
// empty case unrepresentable here means a caller cannot forget.
//
// Each id is validated digits-only, matching GetCampaignMetrics: these are concatenated into the
// query string and GAQL has no parameterized queries, so an unvalidated id is an injection vector.
//
// It returns the canonical scope SET alongside the predicate because sending the filter is only
// half of the boundary. The response is what the caller actually receives, and a filter Google
// did not honour — a regression upstream, a malformed rewrite, a row injected on a shared
// customer — hands back another project's rows with a 200. Callers therefore re-check every row
// against this set (assertCampaignInScope) instead of trusting that the WHERE clause was applied,
// which is the same rule campaign_lookup.go states for its own id filter. The set and the
// predicate are built from ONE canonicalisation pass so the filter sent and the membership
// enforced cannot drift apart.
func campaignScopePredicate(campaignIDs []string, op string) (string, map[string]struct{}, error) {
	if len(campaignIDs) == 0 {
		return "", nil, fmt.Errorf("%s: no campaign ids to scope the query to; an unscoped read would "+
			"return every project's data from the shared customer", op)
	}
	// The ids are rendered UNQUOTED, exactly as GetCampaign and GetCampaignMetrics render the
	// same field: campaign.id is an int64 in GAQL, so quoting makes this a string comparison
	// against a numeric column. That is not a cosmetic difference here — a predicate Google
	// rejects or matches nothing would defeat the very scoping this function exists to enforce,
	// which is the security boundary for two otherwise account-wide reads. No escaping question
	// arises: every value has already been proven to be nothing but digits.
	ids := make([]string, 0, len(campaignIDs))
	scope := make(map[string]struct{}, len(campaignIDs))
	for _, raw := range campaignIDs {
		// canonicalCampaignID on the RAW value, deliberately without TrimSpace. Trimming here
		// would normalise a malformed stored id into a DIFFERENT real campaign before the
		// check ran — and this predicate is the tenant boundary for two otherwise
		// account-wide reads, so that substitution decides whose rows come back.
		// canonicalCampaignID is also stricter than the digits-only class in the way that
		// matters: "0", "000123" and a digit string past math.MaxInt64 are all injection-safe
		// and none of them names a campaign. campaign_lookup.go:128 states the same rule for
		// the same reason; reusing it is what keeps the two surfaces from drifting.
		id := canonicalCampaignID(raw)
		if id == "" {
			return "", nil, fmt.Errorf("%s: campaign id %q must be the canonical base-10 spelling of a positive int64", op, raw)
		}
		ids = append(ids, id)
		scope[id] = struct{}{}
	}
	return "campaign.id IN (" + strings.Join(ids, ", ") + ")", scope, nil
}

// assertCampaignInScope rejects a response row whose campaign is not one the caller asked for.
//
// The GAQL predicate is the filter REQUESTED; this is the filter ENFORCED. Google Ads is one
// customer shared across every foundation, so if a response carries a campaign outside the
// requested set the WHERE clause was not honoured and the rows on offer are another project's
// keywords, spend and demographics. That invalidates the WHOLE response, so this errors rather
// than skipping the row: skipping would reduce an unhonoured query to "this project has little
// data", the clean partial answer a caller totals and acts on. Erroring makes a filter
// regression LOUD, which is the rule campaign_lookup.go already applies to its id filter.
//
// The row's id is canonicalised before the comparison for the reason canonicalCampaignID
// documents: the scope set holds canonical spellings, so comparing raw text would let "007"
// read as a foreign campaign — or, worse, a non-canonical spelling of an in-scope one read as
// a match by string equality alone. An id that does not canonicalise is refused outright; it
// names no campaign and cannot be proven in scope.
func assertCampaignInScope(rowCampaignID string, scope map[string]struct{}, describe string) error {
	id := canonicalCampaignID(rowCampaignID)
	if id == "" {
		return fmt.Errorf("%s: campaign id %q is not the canonical base-10 spelling of a positive int64; "+
			"the row cannot be proven to belong to the requested campaigns", describe, rowCampaignID)
	}
	if _, ok := scope[id]; !ok {
		return fmt.Errorf("%s: response carried campaign %s, which is outside the requested campaign scope; "+
			"the campaign filter was not honoured, refusing to trust this response", describe, id)
	}
	return nil
}

func (c *Client) GetKeywordPerformance(ctx context.Context, window MetricsWindow, campaignIDs []string) (*KeywordPerformance, error) {
	w, err := resolveWindow(window, "get keyword performance")
	if err != nil {
		return nil, err
	}
	scope, inScope, err := campaignScopePredicate(campaignIDs, "get keyword performance")
	if err != nil {
		return nil, err
	}

	// LIMIT is maxKeywordRows+1: one row beyond the cap is the truncation probe. Both
	// values are compile-time constants, never caller input, so neither is an injection
	// vector the way the window and any id would be.
	query := fmt.Sprintf(
		"SELECT ad_group_criterion.criterion_id, ad_group_criterion.status, "+
			"ad_group_criterion.negative, "+
			"ad_group_criterion.keyword.text, ad_group_criterion.keyword.match_type, "+
			"ad_group_criterion.quality_info.quality_score, "+
			"ad_group.id, ad_group.name, campaign.id, campaign.name, "+
			"metrics.impressions, metrics.clicks, metrics.cost_micros, metrics.conversions "+
			"FROM keyword_view "+
			"WHERE segments.date DURING %s AND ad_group_criterion.status IN ('ENABLED', 'PAUSED') "+
			"AND ad_group_criterion.negative = FALSE "+
			"AND %s "+
			"ORDER BY metrics.impressions DESC "+
			"LIMIT %d",
		w, scope, maxKeywordRows+1,
	)

	rows, err := c.gaqlSearch(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("get keyword performance: %w", err)
	}

	// The probe row is DISCARDED, not exempted. Every row the response carried is decoded
	// and tenant-checked below, including the maxKeywordRows+1'th; only the APPEND is capped.
	// Slicing here instead would let the one row that proves the campaign filter was not
	// honoured skip assertCampaignInScope, and the caller would receive a clean capped answer
	// with truncated=true built from a response carrying another project's campaign — exactly
	// the silent partial that fail-whole-response exists to prevent.
	//
	// THREE counts are in play and they are not interchangeable:
	//   len(rows)  — rows the server returned, INCLUDING any the polarity check drops.
	//   matched    — rows that are keywords this endpoint publishes (positive, in scope).
	//   len(out)   — matched rows actually appended, capped at maxKeywordRows.
	//
	// `truncated` answers "are there more MATCHING keywords than we returned", so it is
	// derived from `matched`, not from len(rows). Deriving it from the raw count conflates
	// "the server sent a row we discarded" with "there is another keyword you have not
	// seen", and manufactures an incomplete-looking answer out of a complete one: one
	// negative row ahead of a full page of positives reported maxKeywordRows-1 rows with
	// truncated=true, when the response held exactly a full page and nothing more.
	//
	// The CAP must likewise govern the count of MATCHED rows, not the raw index — an
	// index-based cap lets a dropped row consume a slot, which is the same defect seen
	// from the other side.
	out := make([]KeywordRow, 0, min(len(rows), maxKeywordRows))
	matched := 0
	for i, raw := range rows {
		var row gaqlKeywordRow
		if uErr := json.Unmarshal(raw, &row); uErr != nil {
			return nil, &transportError{
				Method: http.MethodPost,
				Path:   c.customerPath("googleAds:search"),
				Err:    fmt.Errorf("decode keyword row at index %d: %w", i, uErr),
			}
		}
		// A row whose criterion or ad group id is missing cannot be acted on: the
		// keyword-actions endpoint needs BOTH to address a criterion. Returning it would
		// hand the caller a row whose action button cannot work, so fail loudly instead —
		// an absent id here means the SELECT and this struct have drifted apart.
		if strings.TrimSpace(row.AdGroupCriterion.CriterionID) == "" || strings.TrimSpace(row.AdGroup.ID) == "" {
			return nil, fmt.Errorf("get keyword performance: row %d is missing its criterion or ad group id", i)
		}
		// campaign.id is held to a STRICTER standard than presence, because presence is not
		// membership. This read's whole scope is the project's OWN campaigns on a customer
		// shared with every other foundation, so the question a row must answer is not "does
		// it name a campaign" but "does it name one of the campaigns asked for". An empty id
		// fails this too — it does not canonicalise — so the presence check it replaces is
		// subsumed rather than dropped.
		if sErr := assertCampaignInScope(row.Campaign.ID, inScope, fmt.Sprintf("get keyword performance: row %d", i)); sErr != nil {
			return nil, sErr
		}
		// POLARITY is ENFORCED here, not merely requested in the WHERE clause — the same
		// separation assertCampaignInScope draws just above. `keyword_view` carries BOTH
		// polarities (see resolveKeywordCriteria), so without this a negative keyword is
		// indistinguishable from a positive one in this struct and would be returned as an
		// ordinary row.
		//
		// That matters because of what these rows ARE. Every row is published as the
		// criterion_id + ad_group_id handle that `keyword-actions` takes, and that endpoint
		// REFUSES a negative criterion (ErrKeywordCriterionNotPositiveKeyword) precisely
		// because pausing or removing an exclusion WIDENS delivery and spend. Returning one
		// here hands the caller a handle whose only advertised use is guaranteed to fail, and
		// it also consumes one of the maxKeywordRows slots — making `truncated` describe a set
		// that included rows the caller can do nothing with.
		//
		// A negative row is DROPPED, not an error, and that is the one place this read departs
		// from the fail-whole-response rule above. The two cases are different facts: a foreign
		// campaign proves the campaign FILTER WAS NOT HONOURED, which invalidates every row on
		// offer, whereas a negative row is keyword_view answering honestly about a criterion
		// this endpoint simply does not publish. Erroring would let one exclusion in an ad group
		// take down the whole keyword report.
		//
		// Absence of `negative` means FALSE — POSITIVE — and is KEPT. In protobuf JSON a field
		// at its default value is not serialised, so an ordinary positive keyword arrives with
		// no `negative` key at all and decodes to false here; that is the SHAPE OF THE HAPPY
		// PATH. A guard reading absence as "unknown polarity" would drop every ordinary
		// keyword and empty this endpoint. This mirrors resolveKeywordCriteria exactly.
		if row.AdGroupCriterion.Negative {
			continue
		}
		// PARSED ONLY NOW, after the polarity drop. parseRowMetrics fails the WHOLE response on
		// an unusable counter, so validating a row this endpoint does not publish would let one
		// corrupt exclusion take down the entire keyword report — the outcome the paragraph above
		// says dropping exists to avoid.
		//
		// It stays AFTER the id and scope checks, which is load-bearing rather than incidental: a
		// negative row still proves whether the campaign FILTER was honoured, so skipping
		// assertCampaignInScope for it would let an out-of-scope probe row through unexamined.
		// TestGetKeywordPerformance_NegativeProbeRowIsStillScopeChecked pins exactly that.
		impressions, clicks, costMicros, conversions, pErr := parseRowMetrics(row.Metrics, fmt.Sprintf("get keyword performance: row %d", i))
		if pErr != nil {
			return nil, pErr
		}
		// Counted only now: `matched` advances for rows that survived BOTH the scope check
		// and the polarity check, so a dropped negative never consumes a cap slot.
		matched++
		// Validated above, appended only up to the cap: a matched row beyond the cap has
		// cleared the same checks as every other row and its job — proving there is more —
		// is done.
		if matched > maxKeywordRows {
			continue
		}
		out = append(out, KeywordRow{
			CriterionID:  row.AdGroupCriterion.CriterionID,
			AdGroupID:    row.AdGroup.ID,
			CampaignID:   row.Campaign.ID,
			AdGroupName:  row.AdGroup.Name,
			CampaignName: row.Campaign.Name,
			Text:         row.AdGroupCriterion.Keyword.Text,
			MatchType:    normaliseKeywordMatchType(row.AdGroupCriterion.Keyword.MatchType),
			Status:       normaliseKeywordStatus(row.AdGroupCriterion.Status),
			// Two levels of absence, both meaning "Google has not rated this keyword":
			// the qualityInfo block is omitted entirely for an unrated keyword, and the
			// score within it is omitted when the block is present but the score is not.
			// Both collapse to nil rather than to a score of zero.
			QualityScore: keywordQualityScore(row),
			Impressions:  impressions,
			Clicks:       clicks,
			CostMicros:   costMicros,
			Ctr:          ctrFor(impressions, clicks),
			Conversions:  conversions,
		})
	}

	// More MATCHING keywords existed than we returned. Because the GAQL query already asks
	// for positives only (`ad_group_criterion.negative = FALSE`), the LIMIT of
	// maxKeywordRows+1 is a probe over the matching set, so a matched count past the cap is
	// exactly the signal the probe was fetched to produce. The response-side polarity check
	// is enforcement of a filter already requested — not a second, narrower filter applied
	// after the fact — so it cannot make the probe uninformative: a page cannot come back
	// entirely negative unless the server ignored the predicate, and a row that proves that
	// is dropped rather than counted, which keeps `truncated` honest either way.
	return &KeywordPerformance{Window: w, Rows: out, Truncated: matched > maxKeywordRows}, nil
}

// audienceQuery describes one demographic breakdown: which GAQL resource carries it and
// which field names the bucket.
type audienceQuery struct {
	dimension string
	// selectField is the field naming the bucket (e.g. ad_group_criterion.age_range.type).
	selectField string
	// from is the GAQL resource providing the breakdown.
	from string
	// jsonPath walks the decoded row to the bucket's value.
	jsonPath []string
	// numericZero marks an INT32 segment (segments.hour): REST JSON sends it as a bare number and
	// proto3 omits its zero, so an absent value is the bucket "0" rather than a malformed row.
	numericZero bool
}

// audienceQueries is the fixed set of breakdowns this client reads. Adding one is a
// deliberate edit here, never a caller-supplied resource name — every component of the
// GAQL string below comes from this table, so none of it is caller input.
var audienceQueries = []audienceQuery{
	{
		dimension:   DimensionAge,
		selectField: "ad_group_criterion.age_range.type",
		from:        "age_range_view",
		jsonPath:    []string{"adGroupCriterion", "ageRange", "type"},
	},
	{
		dimension:   DimensionGender,
		selectField: "ad_group_criterion.gender.type",
		from:        "gender_view",
		jsonPath:    []string{"adGroupCriterion", "gender", "type"},
	},
	{
		dimension: DimensionDevice,
		// Device is a SEGMENT, not a criterion: it segments the campaign resource rather
		// than living on its own view. That is why it selects segments.device FROM campaign
		// while the other two select a criterion field from a *_view.
		selectField: "segments.device",
		from:        "campaign",
		jsonPath:    []string{"segments", "device"},
	},
	{
		// geographic_view (v26) is one row per country per location_type per campaign; the rows
		// are summed per country, as device rows are summed per device. segments.hour is not
		// selectable with it, so hour is its own query on campaign.
		dimension:   DimensionCountry,
		selectField: "geographic_view.country_criterion_id",
		from:        "geographic_view",
		// INT64: REST JSON string-encodes it, e.g. "2840" (geoTargetConstants/2840).
		jsonPath: []string{"geographicView", "countryCriterionId"},
	},
	{
		dimension:   DimensionHour,
		selectField: "segments.hour",
		from:        "campaign",
		jsonPath:    []string{"segments", "hour"},
		numericZero: true,
	},
	{
		dimension:   DimensionDayOfWeek,
		selectField: "segments.day_of_week",
		from:        "campaign",
		jsonPath:    []string{"segments", "dayOfWeek"},
	},
}

// ValidateAudienceDimensions refuses a dimension list GetAudienceInsights would refuse: an
// unknown or repeated name. Empty is the default set and passes. Exported so the dispatcher can
// refuse before credentials are resolved.
func ValidateAudienceDimensions(dimensions []string) error {
	named := make(map[string]bool, len(dimensions))
	for _, d := range dimensions {
		if _, ok := audienceQueryFor(d); !ok || named[d] {
			return fmt.Errorf("get audience insights: dimension %q: %w", d, ErrAudienceDimensionUnknown)
		}
		named[d] = true
	}
	return nil
}

// audienceQueryFor returns the breakdown named dimension.
func audienceQueryFor(dimension string) (audienceQuery, bool) {
	for _, aq := range audienceQueries {
		if aq.dimension == dimension {
			return aq, true
		}
	}
	return audienceQuery{}, false
}

// audienceBucketValue reads a row's bucket value for aq. A numericZero segment is read as a
// whole number (absent is 0) and published as its decimal text; every other one through
// extractStringPath.
func audienceBucketValue(row map[string]json.RawMessage, aq audienceQuery) (string, error) {
	if !aq.numericZero {
		return extractStringPath(row, aq.jsonPath)
	}
	field := strings.Join(aq.jsonPath, ".")
	parent, err := extractObjectPath(row, aq.jsonPath[:len(aq.jsonPath)-1])
	if err != nil {
		return "", err
	}
	raw, ok := parent[aq.jsonPath[len(aq.jsonPath)-1]]
	if !ok {
		return "0", nil
	}
	var n json.Number
	if err := json.Unmarshal(raw, &n); err != nil {
		return "", fmt.Errorf("field %q is not a number", field)
	}
	v, err := strconv.ParseInt(n.String(), 10, 32)
	if err != nil || v < 0 || v > 23 {
		return "", fmt.Errorf("field %q is not an hour of the day", field)
	}
	return strconv.FormatInt(v, 10), nil
}

// extractObjectPath walks a decoded row to a nested object; an absent object is empty (proto3
// omits a message whose fields are all zero).
func extractObjectPath(row map[string]json.RawMessage, path []string) (map[string]json.RawMessage, error) {
	cur := row
	for i, key := range path {
		raw, ok := cur[key]
		if !ok {
			return map[string]json.RawMessage{}, nil
		}
		var next map[string]json.RawMessage
		if err := json.Unmarshal(raw, &next); err != nil {
			return nil, fmt.Errorf("field %q is not an object", strings.Join(path[:i+1], "."))
		}
		cur = next
	}
	return cur, nil
}

// GetAudienceInsights reads the age, gender and device breakdowns (or the named dimensions,
// below) over window, across the
// campaigns named by campaignIDs — NOT all demographics for the connected account.
//
// Campaign-scoped through `campaignScopePredicate`, on the same tenant boundary
// GetKeywordPerformance is: the shared Google Ads customer means an account-scoped read
// would return every other foundation's demographics. Each breakdown's GAQL query carries the
// predicate independently, so every one is scoped or the call fails.
//
// Each breakdown is its own GAQL query. A failure in ANY of them fails the
// whole call rather than returning the breakdowns that loaded: each dimension independently
// covers the same traffic, and a caller shown some of them has no way to tell that the
// rest are missing rather than empty — which is how a campaign gets re-targeted on a
// partial demographic picture.
//
// Google's UNDETERMINED/UNKNOWN buckets are returned as-is. They are real unattributed
// traffic, often a large share of it, and dropping them would make the buckets sum to less
// than the campaign's impressions with nothing indicating why.
//
// dimensions names the breakdowns to read, in order (#1043): none means
// DefaultAudienceDimensions, so an existing caller sends the same three queries. Country, hour
// and day of week are read only when named. An unknown or repeated name is refused with
// ErrAudienceDimensionUnknown before Google is contacted.
func (c *Client) GetAudienceInsights(ctx context.Context, window MetricsWindow, campaignIDs []string, dimensions ...string) (*AudienceInsights, error) {
	if err := ValidateAudienceDimensions(dimensions); err != nil {
		return nil, err
	}
	if len(dimensions) == 0 {
		dimensions = DefaultAudienceDimensions()
	}
	queries := make([]audienceQuery, 0, len(dimensions))
	for _, d := range dimensions {
		aq, _ := audienceQueryFor(d)
		queries = append(queries, aq)
	}
	w, err := resolveWindow(window, "get audience insights")
	if err != nil {
		return nil, err
	}
	scope, inScope, err := campaignScopePredicate(campaignIDs, "get audience insights")
	if err != nil {
		return nil, err
	}

	var buckets []AudienceBucket
	for _, aq := range queries {
		// Every interpolated value is either a constant from audienceQueries or the
		// allow-listed window — no caller input reaches the query string.
		// campaign.id is selected even though no bucket reports it: it is what makes the
		// scope predicate CHECKABLE on the way back. Without it the response carries no
		// evidence of which campaign a bucket's impressions and spend came from, so an
		// unhonoured filter would be indistinguishable from a correct answer.
		query := fmt.Sprintf(
			"SELECT %s, campaign.id, metrics.impressions, metrics.clicks, metrics.cost_micros, metrics.conversions "+
				"FROM %s WHERE segments.date DURING %s AND %s",
			aq.selectField, aq.from, w, scope,
		)
		rows, sErr := c.gaqlSearch(ctx, query)
		if sErr != nil {
			return nil, fmt.Errorf("get audience insights (%s): %w", aq.dimension, sErr)
		}

		// One GAQL row per bucket is the shape for age_range_view and gender_view, but the
		// DEVICE query segments the campaign resource, so it returns one row per
		// (campaign, device) pair — several rows per device across an account with multiple
		// campaigns. Aggregate by bucket value rather than assuming one row each; assuming
		// would silently report only the last campaign's numbers for every device.
		totals := map[string]*AudienceBucket{}
		var order []string
		for i, raw := range rows {
			var generic map[string]json.RawMessage
			if uErr := json.Unmarshal(raw, &generic); uErr != nil {
				return nil, &transportError{
					Method: http.MethodPost,
					Path:   c.customerPath("googleAds:search"),
					Err:    fmt.Errorf("decode %s row at index %d: %w", aq.dimension, i, uErr),
				}
			}
			// Checked BEFORE the row's metrics are aggregated. Once a foreign row's
			// impressions are summed into a bucket they are indistinguishable from the
			// project's own, and the totals a caller reads are another project's spend.
			rowCampaign, cErr := extractStringPath(generic, []string{"campaign", "id"})
			if cErr != nil {
				return nil, fmt.Errorf("get audience insights (%s): row %d: %w", aq.dimension, i, cErr)
			}
			if sErr := assertCampaignInScope(rowCampaign, inScope, fmt.Sprintf("get audience insights (%s): row %d", aq.dimension, i)); sErr != nil {
				return nil, sErr
			}
			value, vErr := audienceBucketValue(generic, aq)
			if vErr != nil {
				return nil, fmt.Errorf("get audience insights (%s): row %d: %w", aq.dimension, i, vErr)
			}
			var m struct {
				Metrics gaqlMetricRowMetrics `json:"metrics"`
			}
			if uErr := json.Unmarshal(raw, &m); uErr != nil {
				return nil, &transportError{
					Method: http.MethodPost,
					Path:   c.customerPath("googleAds:search"),
					Err:    fmt.Errorf("decode %s metrics at index %d: %w", aq.dimension, i, uErr),
				}
			}
			impressions, clicks, costMicros, conversions, pErr := parseRowMetrics(m.Metrics, fmt.Sprintf("get audience insights (%s): row %d", aq.dimension, i))
			if pErr != nil {
				return nil, pErr
			}
			b, seen := totals[value]
			if !seen {
				b = &AudienceBucket{Dimension: aq.dimension, Value: value}
				totals[value] = b
				order = append(order, value)
			}
			b.Impressions += impressions
			b.Clicks += clicks
			b.CostMicros += costMicros
			// Summed with the other counters for the same reason: the device query returns
			// one row per (campaign, device) pair, so a bucket's conversions are spread
			// across rows and taking any single row's figure would report one campaign's
			// conversions as the whole device's.
			b.Conversions += conversions
		}

		dimBuckets := make([]AudienceBucket, 0, len(order))
		for _, v := range order {
			b := totals[v]
			// Computed AFTER aggregation: summing per-row CTRs would weight a
			// thousand-impression campaign the same as a ten-impression one.
			b.Ctr = ctrFor(b.Impressions, b.Clicks)
			dimBuckets = append(dimBuckets, *b)
		}
		// Stable, meaningful order within the dimension. sort.SliceStable with an
		// impressions-descending comparator and a value tie-break makes the response
		// deterministic for a given upstream answer, which matters for a UI table and for
		// tests that assert on row order.
		sort.SliceStable(dimBuckets, func(i, j int) bool {
			if dimBuckets[i].Impressions != dimBuckets[j].Impressions {
				return dimBuckets[i].Impressions > dimBuckets[j].Impressions
			}
			return dimBuckets[i].Value < dimBuckets[j].Value
		})
		buckets = append(buckets, dimBuckets...)
	}

	return &AudienceInsights{Window: w, Buckets: buckets}, nil
}

// extractStringPath walks a decoded row to a nested string field. A missing or non-string
// value is an error rather than an empty bucket name: an unnamed demographic bucket is not
// a usable row, and silently emitting "" would collide every such row into one.
func extractStringPath(row map[string]json.RawMessage, path []string) (string, error) {
	if len(path) == 0 {
		return "", fmt.Errorf("empty field path")
	}
	cur := row
	for i, key := range path {
		raw, ok := cur[key]
		if !ok {
			return "", fmt.Errorf("missing field %q", strings.Join(path[:i+1], "."))
		}
		if i == len(path)-1 {
			var s string
			if err := json.Unmarshal(raw, &s); err != nil {
				return "", fmt.Errorf("field %q is not a string", strings.Join(path, "."))
			}
			if strings.TrimSpace(s) == "" {
				return "", fmt.Errorf("field %q is empty", strings.Join(path, "."))
			}
			return s, nil
		}
		var next map[string]json.RawMessage
		if err := json.Unmarshal(raw, &next); err != nil {
			return "", fmt.Errorf("field %q is not an object", strings.Join(path[:i+1], "."))
		}
		cur = next
	}
	return "", fmt.Errorf("missing field %q", strings.Join(path, "."))
}

// KeywordAction is one requested keyword mutation. AdGroupID and CriterionID together
// address the criterion — a criterion id is unique only within its ad group.
type KeywordAction struct {
	AdGroupID   string
	CriterionID string
	Action      string
}

// KeywordActionOutcome is one applied mutation.
type KeywordActionOutcome struct {
	AdGroupID    string `json:"adGroupId"`
	CriterionID  string `json:"criterionId"`
	Action       string `json:"action"`
	ResourceName string `json:"resourceName"`
}

// adGroupCriterionStatusUpdate is the update payload for a PAUSE operation.
type adGroupCriterionStatusUpdate struct {
	ResourceName string `json:"resourceName"`
	Status       string `json:"status"`
}

// keywordMutateOperation is one adGroupCriteria:mutate entry. It carries update+updateMask
// (PAUSE) or remove (REMOVE) — never both.
//
// This is a separate type from mutateOperation because that one has no `remove` field:
// every existing caller creates or updates. Adding `remove` to the shared type would put an
// omitempty field on every create payload in the package for the benefit of this one path.
type keywordMutateOperation struct {
	Update     *adGroupCriterionStatusUpdate `json:"update,omitempty"`
	UpdateMask string                        `json:"updateMask,omitempty"`
	Remove     string                        `json:"remove,omitempty"`
}

// keywordMutateRequest is the POST body for the keyword-actions batch.
//
// partialFailure is deliberately NOT set (Google defaults it false), which makes the batch
// atomic: one rejected operation rolls the whole thing back. That is the behaviour the API
// contract promises. Enabling partial failure would let a caller pausing eight keywords to
// stop a budget leak be told five were paused, leaving them to work out which three still
// spend before they can act again.
type keywordMutateRequest struct {
	Operations []keywordMutateOperation `json:"operations"`
}

// ValidateKeywordActions checks a batch WITHOUT contacting Google.
//
// Split out from ApplyKeywordActions so the service layer can reject a bad batch before it
// resolves credentials or touches the platform at all — the same "validate before any
// mutating upstream call" ordering the create path uses. Every rule here is a permanent
// input fault: no amount of retrying makes a malformed criterion id valid.
func ValidateKeywordActions(actions []KeywordAction) ([]KeywordAction, error) {
	if len(actions) == 0 {
		return nil, fmt.Errorf("google-ads: at least one keyword action is required")
	}
	if len(actions) > maxKeywordActions {
		return nil, fmt.Errorf("google-ads: at most %d keyword actions are supported, got %d", maxKeywordActions, len(actions))
	}
	out := make([]KeywordAction, 0, len(actions))
	seen := map[string]struct{}{}
	for i, a := range actions {
		// The raw values, NOT trimmed: design/brief.go pins Pattern(`^[0-9]+$`) on both ids, so
		// the generated decoder rejects " 333 " for every HTTP caller. Trimming here would
		// silently accept and rewrite exactly those values for non-HTTP callers, letting the
		// dispatcher bypass the published input contract that the transport layer enforces.
		adGroupID := a.AdGroupID
		criterionID := a.CriterionID
		// Digits-only, for the same reason customerIDRE guards the metrics query: both ids
		// are concatenated into a resource name that is sent upstream.
		if !customerIDRE.MatchString(adGroupID) {
			return nil, fmt.Errorf("google-ads: keyword action %d has an ad group id that is not digits only", i)
		}
		if !customerIDRE.MatchString(criterionID) {
			return nil, fmt.Errorf("google-ads: keyword action %d has a criterion id that is not digits only", i)
		}
		// Digits-only bounds the CHARACTER CLASS but not the VALUE, and a length cap does not
		// close the gap either. Google Ads ids are positive int64s — canonicalCampaignID is
		// what this package already enforces that with — and math.MaxInt64 has nineteen
		// digits, so "99999999999999999999" is twenty digits, injection-safe, within any
		// twenty-digit cap, and still cannot name a criterion that exists. So are "0" and the
		// leading-zero spelling "0305729261", both of which a digit/length pair admits.
		//
		// An id that cannot name a criterion is a PERMANENT input fault, but until it is
		// refused here it is interpolated into the type-resolution GAQL query, and Google's
		// permanent rejection of it comes back through the read arm that classifies as a
		// retryable upstream 503 — telling an operator to retry a handle no number of retries
		// can make valid. Parsing the value is the check; the digit count was only a proxy for
		// it. canonicalCampaignID is reused rather than reimplemented so the two surfaces
		// cannot drift, and it collapses every spelling to one, which is also what makes the
		// adGroupID+"~"+criterionID keys below compare criteria rather than text.
		if canonicalCampaignID(adGroupID) == "" {
			return nil, fmt.Errorf("google-ads: keyword action %d has an ad group id that is not the canonical base-10 spelling of a positive int64: %q", i, adGroupID)
		}
		if canonicalCampaignID(criterionID) == "" {
			return nil, fmt.Errorf("google-ads: keyword action %d has a criterion id that is not the canonical base-10 spelling of a positive int64: %q", i, criterionID)
		}
		action := strings.ToUpper(strings.TrimSpace(a.Action))
		switch action {
		case KeywordActionPause, KeywordActionRemove:
		default:
			return nil, fmt.Errorf("google-ads: keyword action %d has unsupported action %q (want %s or %s)",
				i, a.Action, KeywordActionPause, KeywordActionRemove)
		}
		// A batch naming the same criterion twice is refused rather than de-duplicated.
		// Unlike validateKeywords' create-path dedupe, two entries here can carry DIFFERENT
		// actions (pause and remove), and there is no defensible way to pick one — silently
		// dropping either applies a mutation the caller did not ask for.
		key := adGroupID + "~" + criterionID
		if _, dup := seen[key]; dup {
			return nil, fmt.Errorf("google-ads: keyword action %d addresses criterion %s more than once in one batch", i, key)
		}
		seen[key] = struct{}{}
		out = append(out, KeywordAction{AdGroupID: adGroupID, CriterionID: criterionID, Action: action})
	}
	return out, nil
}

// notAttemptedError marks a failure that happened BEFORE the mutate request was built or
// sent, so the outcome is not ambiguous at all: nothing can have been applied upstream.
//
// It exists because ambiguity is otherwise INFERRED from the error's shape.
// createOutcomeAmbiguous reads any transportError, 5xx or exhausted 429 as "the mutation may
// have committed", which is the correct default for an error returned by a MUTATE — but
// resolveKeywordCriteria's GAQL read fails with exactly those shapes too, and it runs before
// any mutate exists. Without a marker a timeout while merely resolving criterion TYPES is
// reported as "the changes may have been applied", telling the caller to go and verify a batch
// Google was never asked to run, and discouraging the retry that is in fact perfectly safe.
//
// The marker is STRUCTURAL for the same reason unconfirmedKeywordError is: the classification
// is stated at the point that KNOWS it — the call site that has not yet sent anything — rather
// than re-derived downstream from an error shape that cannot distinguish the two cases.
// IsOutcomeUnconfirmed checks this first, so an explicit "not attempted" beats the inference.
//
// It deliberately does NOT change the retryability of the error it wraps: a failed read is
// still a retryable upstream failure (a 503), and it stays one. What it changes is only the
// CONFIRMED/UNCONFIRMED axis — whether the caller is told a mutation may already have landed.
type notAttemptedError struct {
	err error
}

func (e *notAttemptedError) Error() string { return e.err.Error() }

func (e *notAttemptedError) Unwrap() error { return e.err }

// NotAttempted marks the outcome as definitively-not-applied for IsOutcomeUnconfirmed.
func (e *notAttemptedError) NotAttempted() bool { return true }

// unconfirmedKeywordError marks a keyword mutate whose outcome is AMBIGUOUS — Google returned
// 2xx but a response this client cannot reconcile with what it sent, so the batch may already
// have been applied.
//
// It exists because labelling the outcome in the error TEXT is not detection. The service's
// classifyKeywordActionError matches ambiguity STRUCTURALLY (`var unconfirmed interface{
// Unconfirmed() bool }` + errors.As), by behaviour rather than by sentinel or by message — so
// an arm that only says "UNCONFIRMED" in its prose falls through to the DEFINITE-failure 503
// ("could not be applied"), telling the caller to retry a batch Google may already have run.
// For an irreversible REMOVE that is the one answer that must never be given by mistake.
//
// Mirrors partialCascadeError (adgroup_ad.go) and dispatch's unconfirmedToggleError: same
// behavioural interface, so IsOutcomeUnconfirmed picks it up with no new sentinel to share
// across the package boundary.
type unconfirmedKeywordError struct {
	msg string
	err error
}

func (e *unconfirmedKeywordError) Error() string {
	if e.err == nil {
		return e.msg
	}
	return e.msg + ": " + e.err.Error()
}

// Unwrap keeps any underlying transport/API error reachable by errors.Is/As, so a caller can
// still inspect the cause behind the ambiguity.
func (e *unconfirmedKeywordError) Unwrap() error { return e.err }

// Unconfirmed marks the outcome as ambiguous-applied for IsOutcomeUnconfirmed.
func (e *unconfirmedKeywordError) Unconfirmed() bool { return true }

// ErrKeywordCriterionNotPositiveKeyword marks a batch entry that does not address a positive
// keyword — a NEGATIVE keyword, a userList/audience criterion, or a criterion whose type this
// client could not resolve at all.
//
// It is a PERMANENT input fault, which is why the dispatcher folds it onto
// domain.ErrKeywordActionInvalid (a 400) rather than the retryable arm: no amount of retrying
// turns a userList criterion into a keyword.
var ErrKeywordCriterionNotPositiveKeyword = errors.New("google-ads: keyword action does not address a positive keyword")

// resolveKeywordCriteria proves every entry in validated addresses a POSITIVE KEYWORD before
// the atomic mutate is built. It is what makes this endpoint's spend-reduction promise true.
//
// The dispatcher's ad-group check is necessary but NOT sufficient. An ad group holds more than
// its positive keywords: this client itself creates userList criteria in the same ad group
// (targeting.go, adGroupCriterionCreate.UserList), and NEGATIVE keywords live in the same
// adGroupCriteria resource family, addressed by the same adGroupId~criterionId handle. Matching
// only the ad group therefore lets a caller PAUSE or REMOVE an EXCLUSION through an endpoint
// whose entire purpose is to REDUCE delivery — dropping a negative keyword or an audience
// exclusion WIDENS what serves and what is spent, the opposite of what the caller asked for,
// and REMOVE cannot be undone.
//
// The type is established the way the READ path already establishes it rather than by a second
// mechanism invented here: GetKeywordPerformance selects FROM keyword_view, Google's own
// type-scoped resource — it contains ad-group criteria of type KEYWORD and nothing else, which
// is why that read needs no type predicate ("Only ad-group criteria of type KEYWORD are
// returned"). Querying the same view is what makes "if the keywords endpoint would hand it
// back, this endpoint accepts it" true by construction. ad_group_criterion.negative is selected
// on top of that, because keyword_view carries BOTH polarities and only the positive ones are
// the keywords this endpoint may act on.
//
// An ABSENT ROW and an ABSENT FIELD are NOT the same fact. `negative` is a proto bool, so
// protobuf JSON omits it whenever it is false: the omission IS the positive answer, and every
// ordinary positive keyword arrives that way. Only an explicit `negative: true` marks an
// exclusion. Reading a missing field as "unknown" would refuse the entire happy path.
//
// UNRESOLVABLE ids FAIL CLOSED — an id the view does not return is refused, never passed
// through. That is deliberate, and it is the same asymmetry the dispatcher's provenance guard
// already rests on: the two errors do not cost the same. Wrongly refusing a legitimate keyword
// is recoverable — the caller re-reads the keywords endpoint and retries. Wrongly ADMITTING an
// unresolved criterion risks an irreversible REMOVE of an exclusion, which silently widens
// spend and cannot be undone. An absent row is also the exact shape of every case this guard
// exists to catch (a userList criterion, a negative keyword, a criterion in another account),
// so treating absence as permission would defeat the guard with the very input that triggers it.
//
// The status predicate is the same ALLOW-LIST GetKeywordPerformance uses (ENABLED, PAUSED),
// and for the same reason plus one more that is specific to mutating. `keyword_view` DOES
// return REMOVED criteria, and Google rejects a pause or removal of an already-removed
// criterion as permanently unmutable. Admitting such a row would send the mutate anyway and
// let that permanent rejection be classified as a retryable upstream failure — a 503 telling
// the caller to try again on a handle that can never succeed, however many times it is
// retried. Excluding it here makes the row absent, so it takes the `!ok` arm below and fails
// LOCALLY as an invalid action (a 400) before anything is mutated, which is the honest
// verdict for a stale handle. Enumerating the live states rather than excluding REMOVED also
// default-denies UNSPECIFIED, UNKNOWN and the "" an omitted proto field decodes to, none of
// which name a criterion this endpoint can act on.
func (c *Client) resolveKeywordCriteria(ctx context.Context, validated []KeywordAction) error {
	adGroupIDs := make([]string, 0, len(validated))
	criterionIDs := make([]string, 0, len(validated))
	seenAdGroup := map[string]struct{}{}
	seenCriterion := map[string]struct{}{}
	for _, a := range validated {
		if _, dup := seenAdGroup[a.AdGroupID]; !dup {
			seenAdGroup[a.AdGroupID] = struct{}{}
			adGroupIDs = append(adGroupIDs, a.AdGroupID)
		}
		if _, dup := seenCriterion[a.CriterionID]; !dup {
			seenCriterion[a.CriterionID] = struct{}{}
			criterionIDs = append(criterionIDs, a.CriterionID)
		}
	}
	// Every id here was proven digits-only by ValidateKeywordActions, which is what makes this
	// interpolation safe — GAQL has no bind parameters, exactly as campaignScopePredicate
	// documents for the campaign ids it renders. The pair is re-checked below rather than
	// trusted from the cross product this IN/IN query returns.
	query := fmt.Sprintf(
		"SELECT ad_group_criterion.criterion_id, ad_group.id, ad_group_criterion.negative "+
			"FROM keyword_view "+
			"WHERE ad_group.id IN (%s) AND ad_group_criterion.criterion_id IN (%s) "+
			"AND ad_group_criterion.status IN ('%s', '%s')",
		strings.Join(adGroupIDs, ", "), strings.Join(criterionIDs, ", "),
		StatusEnabled, StatusPaused,
	)
	rows, err := c.gaqlSearch(ctx, query)
	if err != nil {
		// A read failure is NOT folded onto the permanent sentinel: nothing was mutated and
		// the caller's batch may be perfectly valid, so this stays the transport/API error it
		// already is and classifies as a retryable upstream failure rather than a 400.
		return fmt.Errorf("google-ads keyword actions: could not resolve criterion types before mutating (no keyword was changed): %w", err)
	}

	positive := map[string]bool{}
	for i, raw := range rows {
		var row struct {
			AdGroupCriterion struct {
				CriterionID string `json:"criterionId"`
				Negative    bool   `json:"negative"`
			} `json:"adGroupCriterion"`
			AdGroup struct {
				ID string `json:"id"`
			} `json:"adGroup"`
		}
		if uErr := json.Unmarshal(raw, &row); uErr != nil {
			return fmt.Errorf("google-ads keyword actions: decode criterion row %d while resolving types (no keyword was changed): %w", i, uErr)
		}
		adGroupID := strings.TrimSpace(row.AdGroup.ID)
		criterionID := strings.TrimSpace(row.AdGroupCriterion.CriterionID)
		if adGroupID == "" || criterionID == "" {
			continue
		}
		// An OMITTED `negative` means false — POSITIVE — and is admitted. In protobuf JSON a
		// field at its default value is not serialised, so an ordinary positive keyword arrives
		// with no `negative` key at all; that is the SHAPE OF THE HAPPY PATH, not a missing
		// answer. Absence already carries the meaning "false" in this wire format, so a guard
		// that reads it as "unknown polarity" gives absence a second meaning it cannot carry,
		// and refuses every positive keyword the read path just handed the caller — re-reading
		// produces the identical omission and cannot repair it.
		//
		// A MISSING FIELD and a MISSING ROW are different facts and are kept apart. Only an
		// explicit `negative: true` is refused here; an id `keyword_view` returns NO row for is
		// refused by the `!ok` arm below, which is the guard's whole purpose (a userList
		// criterion returns no row) and still FAILS CLOSED.
		positive[adGroupID+"~"+criterionID] = !row.AdGroupCriterion.Negative
	}

	for i, a := range validated {
		isPositive, ok := positive[a.AdGroupID+"~"+a.CriterionID]
		if !ok {
			return fmt.Errorf("keyword action %d addresses criterion %s~%s, which is not a keyword in this account — it may be an audience or another criterion type, or it may not exist; no keyword was changed: %w",
				i, a.AdGroupID, a.CriterionID, ErrKeywordCriterionNotPositiveKeyword)
		}
		if !isPositive {
			return fmt.Errorf("keyword action %d addresses criterion %s~%s, which is a NEGATIVE keyword — pausing or removing an exclusion WIDENS delivery and spend, which this endpoint must never do; no keyword was changed: %w",
				i, a.AdGroupID, a.CriterionID, ErrKeywordCriterionNotPositiveKeyword)
		}
	}
	return nil
}

// ApplyKeywordActions pauses or removes existing ad-group criteria in ONE atomic mutate.
//
// The batch either wholly applies or wholly fails — see keywordMutateRequest. Every action
// is validated before the request is built, so a malformed batch never reaches Google.
//
// A 2xx whose result count does not match the operation count is reported as UNCONFIRMED
// rather than success: the mutations may have been applied, and this path MUTATES SPEND, so
// a caller must verify in Google Ads before retrying rather than assume nothing happened.
func (c *Client) ApplyKeywordActions(ctx context.Context, actions []KeywordAction) ([]KeywordActionOutcome, error) {
	validated, err := ValidateKeywordActions(actions)
	if err != nil {
		return nil, err
	}

	// Refuse before the request exists when the context is already done, matching
	// createAdGroupTargeting: a cancelled context that still issues the mutate would leave
	// the caller unable to tell whether their keywords were paused.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("google-ads keyword actions aborted before any request (context already done; no keyword was changed): %w", ctxErr)
	}

	// Prove every criterion is a POSITIVE KEYWORD before the mutate exists. This is a read, so
	// it changes nothing when it refuses — and refusing here is the difference between an
	// endpoint that only reduces spend and one that can silently remove an exclusion and widen
	// it. See resolveKeywordCriteria for why an unresolvable id fails closed.
	// Marked NOT ATTEMPTED, not merely returned. Everything above this line runs BEFORE the
	// mutate exists, so however the read failed — timeout, 5xx, exhausted 429 — no criterion
	// was changed. Returning the bare error would leave the CONFIRMED/UNCONFIRMED verdict to
	// be inferred from its shape by createOutcomeAmbiguous, which reads those very shapes as
	// "the mutation may have committed" and would tell the caller to verify a batch that was
	// never sent. The wrapper preserves the error (and its retryability) and adds only the one
	// fact the inference cannot recover.
	if rErr := c.resolveKeywordCriteria(ctx, validated); rErr != nil {
		return nil, &notAttemptedError{err: rErr}
	}

	ops := make([]keywordMutateOperation, 0, len(validated))
	for _, a := range validated {
		resourceName := fmt.Sprintf("customers/%s/adGroupCriteria/%s~%s", c.account.CustomerID, a.AdGroupID, a.CriterionID)
		switch a.Action {
		case KeywordActionPause:
			ops = append(ops, keywordMutateOperation{
				Update:     &adGroupCriterionStatusUpdate{ResourceName: resourceName, Status: StatusPaused},
				UpdateMask: "status",
			})
		case KeywordActionRemove:
			ops = append(ops, keywordMutateOperation{Remove: resourceName})
		}
	}

	resp, mErr := c.doRequest(ctx, http.MethodPost, c.customerPath("adGroupCriteria:mutate"), keywordMutateRequest{Operations: ops}, false)
	if mErr != nil {
		if createOutcomeAmbiguous(mErr) {
			// Wrapped structurally as well as labelled in prose. createOutcomeAmbiguous(mErr)
			// would already make IsOutcomeUnconfirmed true through the unwrap chain here, but
			// the wrapper states the classification at the point that decides it rather than
			// leaving it to be re-derived, matching the two 2xx arms below.
			return nil, &unconfirmedKeywordError{
				msg: fmt.Sprintf("google-ads keyword actions UNCONFIRMED (%d operation(s); the changes may have been applied — verify in Google Ads before retrying)", len(ops)),
				err: mErr,
			}
		}
		return nil, fmt.Errorf("google-ads keyword actions failed (%d operation(s); no change confirmed): %w", len(ops), mErr)
	}

	var mr mutateResponse
	if uErr := json.Unmarshal(resp, &mr); uErr != nil || len(mr.Results) != len(ops) {
		// A 2xx carries NO underlying error, so there is nothing for createOutcomeAmbiguous to
		// classify — the structural wrapper is the ONLY thing that makes this reach the
		// verify-before-retry arm instead of the definite-failure 503.
		return nil, &unconfirmedKeywordError{
			msg: fmt.Sprintf("google-ads keyword actions UNCONFIRMED (%d operation(s); 2xx with a malformed/short mutate response — the changes may have been applied — verify in Google Ads before retrying)", len(ops)),
		}
	}

	outcomes := make([]KeywordActionOutcome, 0, len(validated))
	for i, r := range mr.Results {
		// Verify the returned resource name addresses the criterion this operation named.
		// adGroupCriterionID rejects a name whose customer id is not this client's, so a
		// substituted or cross-account response cannot be reported as a successful mutation.
		returnedAdGroupID, returnedCriterionID := c.adGroupCriterionID(r.ResourceName)
		if returnedAdGroupID != validated[i].AdGroupID || returnedCriterionID != validated[i].CriterionID {
			// Same 2xx-with-no-underlying-error shape as the malformed/short arm above: without
			// the structural wrapper this ambiguous outcome is reported as a clean failure.
			return nil, &unconfirmedKeywordError{
				msg: fmt.Sprintf("google-ads keyword actions UNCONFIRMED (result %d names criterion %q, which is not the %s~%s this operation addressed — verify in Google Ads before retrying)",
					i, r.ResourceName, validated[i].AdGroupID, validated[i].CriterionID),
			}
		}
		outcomes = append(outcomes, KeywordActionOutcome{
			AdGroupID:    validated[i].AdGroupID,
			CriterionID:  validated[i].CriterionID,
			Action:       validated[i].Action,
			ResourceName: r.ResourceName,
		})
	}
	return outcomes, nil
}
