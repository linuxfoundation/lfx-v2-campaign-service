// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// Audience dimension tokens. These are this broker's vocabulary; each names one Reddit Ads API v3
// report `breakdowns` member (audienceBreakdowns below).
const (
	// AudienceDimensionGender is the GENDER breakdown.
	AudienceDimensionGender = "gender"
	// AudienceDimensionCountry is the COUNTRY breakdown.
	AudienceDimensionCountry = "country"
	// AudienceDimensionCommunity is the COMMUNITY breakdown (the subreddit).
	AudienceDimensionCommunity = "community"
	// AudienceDimensionPlacement is the PLACEMENT breakdown (FEED or COMMENTS_PAGE in the spec).
	AudienceDimensionPlacement = "placement"
	// AudienceDimensionRegion is the REGION breakdown (a US state or UK country, e.g. "CA").
	AudienceDimensionRegion = "region"
	// AudienceDimensionDMA is the DMA breakdown (a designated market area code, e.g. "641").
	AudienceDimensionDMA = "dma"
	// AudienceDimensionInterest is the INTEREST breakdown (an interest token, e.g. "gaming_v2").
	AudienceDimensionInterest = "interest"
	// AudienceDimensionDate is the DATE breakdown (#878): one bucket per UTC day of the window that
	// Reddit reported delivery for (days with no rows are absent, not zero), the day read from the row's `date` property (format date, e.g. "2021-01-01" in the spec).
	AudienceDimensionDate = "date"
	// AudienceDimensionAdGroup is the AD_GROUP_ID breakdown (#890): one bucket per ad group the
	// scoped campaigns delivered through, its value the ad group id.
	AudienceDimensionAdGroup = "ad_group"
	// AudienceDimensionAd is the AD_ID breakdown (#890): one bucket per ad, its value the ad id.
	AudienceDimensionAd = "ad"
)

// MaxAudienceDimensions bounds the breakdowns one audience read requests. With MaxReportCampaigns
// it bounds the reports one read plans: 3 × 8 = 24, exactly the insight sub-budget
// (reportBudgetInsights). Raising either breaks that arithmetic; the compile-time check below and
// TestAudienceReportPlan_WithinInsightBudget hold it.
const MaxAudienceDimensions = 3

// The planned report count of the largest audience read must fit the insight sub-budget, or a read
// at the cap could never get all its slots and would always fail (503) after waiting.
var _ = [reportBudgetInsights - MaxAudienceDimensions*MaxReportCampaigns]struct{}{}

// defaultAudienceDimensions is the read's dimension set when the caller names none: gender,
// country, community, in that order — the read's original, and still its default, response.
// Unexported, so no importer can change the default for every later read.
var defaultAudienceDimensions = []string{AudienceDimensionGender, AudienceDimensionCountry, AudienceDimensionCommunity}

// ErrAudienceDimensionsInvalid marks an audience read refused locally because its dimension list
// is empty, too long, repeats a dimension or names one this client does not map. The service
// refuses those with a 400 first; this is the client's own fail-closed check for any other caller.
var ErrAudienceDimensionsInvalid = errors.New("reddit-ads: audience dimensions are empty, repeated, unknown or more than allowed")

// audienceValueRE is the charset every non-gender, non-date breakdown value (country, community, placement,
// region, DMA, interest) must match to be returned verbatim. It admits the values Reddit's spec
// documents for these breakdowns (country "US", community "AskReddit", placement "FEED" /
// "COMMENTS_PAGE", region "CA", DMA "641", interest "gaming_v2") and subreddit names generally
// (letters, digits, underscores), and nothing
// that could carry markup, whitespace or control bytes. A value outside it is not dropped or
// folded: the row is untrustworthy and the read fails.
var audienceValueRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_\-]{0,63}$`)

// genderValueRE is the wider charset for GENDER values. A live read (#167) returned `Men`,
// `Women`, `UNKNOWN` and `Non-binary & custom`. The last has single spaces and an ampersand, which
// audienceValueRE refuses, so a read with any non-binary delivery would have failed. It still
// refuses markup, control bytes, leading, trailing or doubled spaces, and anything over 64 bytes.
// The API's `value` pattern (design/brief.go RedditAdsAudienceBucket) is this one.
var genderValueRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_&\-]*( [A-Za-z0-9_&\-]+)*$`)

const maxAudienceValueLen = 64

func audienceValueErr(v string) error {
	if !audienceValueRE.MatchString(v) {
		return fmt.Errorf("value is outside the accepted charset (%d bytes)", len(v))
	}
	return nil
}

func genderValueErr(v string) error {
	if len(v) > maxAudienceValueLen || !genderValueRE.MatchString(v) {
		return fmt.Errorf("value is outside the accepted charset (%d bytes)", len(v))
	}
	return nil
}

// audienceBreakdowns are every breakdown the audience read can request, keyed by its dimension
// token. A read requests the caller's subset (audienceBreakdownsFor), in the caller's order, and
// every one it requests must succeed.
//
// Every member is in BOTH of the spec's GetReportRequestBody enums — `breakdowns` (to group by it)
// and `fields` (so the value is echoed onto each row) — and its value is a documented property of
// the response's Metric schema (`gender`, `country`, `community`, `placement`, `region`, `dma`,
// `interest`). AGE is deliberately absent: the `fields` enum and the Metric schema carry it, but
// the `breakdowns` enum does not, so a report cannot be grouped by it. OS_TYPE is absent for the
// mirror reason: the `breakdowns` enum carries it, but the `fields` enum does not, so its value
// would never be echoed onto a row. Placement, region, DMA and interest values are held to
// audienceValueRE, like country and community: a value outside it fails the read.
var audienceBreakdowns = map[string]reportBreakdown{
	AudienceDimensionGender:    {dimension: AudienceDimensionGender, breakdown: "GENDER", rowKey: "gender", valueErr: genderValueErr},
	AudienceDimensionCountry:   {dimension: AudienceDimensionCountry, breakdown: "COUNTRY", rowKey: "country", valueErr: audienceValueErr},
	AudienceDimensionCommunity: {dimension: AudienceDimensionCommunity, breakdown: "COMMUNITY", rowKey: "community", valueErr: audienceValueErr},
	AudienceDimensionPlacement: {dimension: AudienceDimensionPlacement, breakdown: "PLACEMENT", rowKey: "placement", valueErr: audienceValueErr},
	AudienceDimensionRegion:    {dimension: AudienceDimensionRegion, breakdown: "REGION", rowKey: "region", valueErr: audienceValueErr},
	AudienceDimensionDMA:       {dimension: AudienceDimensionDMA, breakdown: "DMA", rowKey: "dma", valueErr: audienceValueErr},
	AudienceDimensionInterest:  {dimension: AudienceDimensionInterest, breakdown: "INTEREST", rowKey: "interest", valueErr: audienceValueErr},
	// DATE (#878) is in both enums too, and `date` is a Metric property typed ["string","null"],
	// format date. Unlike the others its value is not a category but a day: it must be a real
	// calendar day in YYYY-MM-DD form (dateValueErr) inside the requested window, and an explicit
	// null is refused rather than kept as unattributed traffic (dayInWindow).
	AudienceDimensionDate: {dimension: AudienceDimensionDate, breakdown: "DATE", rowKey: "date", valueErr: dateValueErr, dayInWindow: true},
	// AD_GROUP_ID and AD_ID (#890) are in both enums as well, and the Metric schema carries
	// `ad_group_id` and `ad_id` as plain strings (not nullable; `ad_id` with pattern ^[0-9]+$). Their
	// values are ids, held to entityIDValueErr: 1-64 ASCII digits, the spec's `ad_id` pattern. Every row of a campaign's report belongs to some ad group and ad, so
	// an explicit null is refused rather than kept as unattributed traffic (refuseNull).
	AudienceDimensionAdGroup: {dimension: AudienceDimensionAdGroup, breakdown: "AD_GROUP_ID", rowKey: "ad_group_id", valueErr: entityIDValueErr, refuseNull: true},
	AudienceDimensionAd:      {dimension: AudienceDimensionAd, breakdown: "AD_ID", rowKey: "ad_id", valueErr: entityIDValueErr, refuseNull: true},
}

// entityIDRe is an ad group or ad id: 1-64 ASCII digits. The spec gives `ad_id` the pattern
// ^[0-9]+$ and documents both ids as numeric strings; the 64-byte bound is maxCampaignIDLen's.
var entityIDRe = regexp.MustCompile(`^[0-9]{1,64}$`)

// entityIDValueErr accepts an ad group or ad id (entityIDRe), so anything else, letters or an
// underscore included, fails the read closed. Such a value also fits the API's published bucket
// `value` pattern (design/brief.go RedditAdsAudienceBucket). It never quotes the value.
func entityIDValueErr(v string) error {
	if !entityIDRe.MatchString(v) {
		return fmt.Errorf("value is not a Reddit id (%d bytes)", len(v))
	}
	return nil
}

// reportDayLayout is the form of a DATE breakdown value: the spec's `format: date`, a full-date.
const reportDayLayout = "2006-01-02"

// dateValueErr accepts only a real calendar day written exactly YYYY-MM-DD: time.Parse refuses
// month 13 or 31 February, and the round trip refuses any other spelling of a valid day (a
// timestamp suffix, a missing zero pad), so the value returned is always the canonical form.
func dateValueErr(v string) error {
	d, err := time.Parse(reportDayLayout, v)
	if err != nil || d.Format(reportDayLayout) != v {
		return fmt.Errorf("value is not a YYYY-MM-DD calendar date (%d bytes)", len(v))
	}
	return nil
}

// audienceBreakdownsFor maps the requested dimension tokens onto their breakdowns, in request
// order. No dimensions means defaultAudienceDimensions. An empty-but-present list cannot be told
// apart from none here, so the service refuses it first; a repeated or unknown token, or more than
// MaxAudienceDimensions, is ErrAudienceDimensionsInvalid.
func audienceBreakdownsFor(dimensions []string) ([]reportBreakdown, error) {
	if len(dimensions) == 0 {
		dimensions = defaultAudienceDimensions
	}
	if len(dimensions) > MaxAudienceDimensions {
		return nil, fmt.Errorf("%d dimensions (at most %d): %w", len(dimensions), MaxAudienceDimensions, ErrAudienceDimensionsInvalid)
	}
	out := make([]reportBreakdown, 0, len(dimensions))
	seen := make(map[string]bool, len(dimensions))
	for _, d := range dimensions {
		b, ok := audienceBreakdowns[d]
		if !ok || seen[d] {
			return nil, ErrAudienceDimensionsInvalid
		}
		seen[d] = true
		out = append(out, b)
	}
	return out, nil
}

// AudienceBucket is one breakdown value's counters, summed across the scoped campaigns.
type AudienceBucket struct {
	Dimension string
	// Value is Reddit's breakdown value verbatim; "" when Reddit reported an explicit null for the
	// dimension (traffic it did not attribute to any value). Never "" otherwise: a present value
	// must match audienceValueRE (genderValueRE for gender, dateValueErr's YYYY-MM-DD for date),
	// and each refuses the empty string. A date bucket is never "": a null day fails the read.
	Value       string
	Impressions int64
	Clicks      int64
	// CostMicros is SPEND, already microcurrency per the spec, in the ad account's own currency.
	CostMicros int64
	// Ctr is Clicks/Impressions computed AFTER aggregation, 0 when Impressions is 0.
	Ctr float64
}

// AudienceInsights is the audience read across the requested breakdowns, confined to the caller's
// campaigns.
type AudienceInsights struct {
	Window  model.MetricsWindow
	Buckets []AudienceBucket
}

// GetAudienceInsights reads the requested report breakdowns over window, across the campaigns
// named by campaignIDs on this client's bound ad account — NOT the whole account. dimensions are
// the breakdowns' tokens (AudienceDimension*), 1 to MaxAudienceDimensions distinct, and the
// buckets come back grouped by dimension in that order; none means defaultAudienceDimensions
// (GENDER, COUNTRY, COMMUNITY).
//
// Every request, refusal and guard is the shared broken-down read's (report_breakdown.go: one
// filtered report per campaign per breakdown, raw-body identityjson check, fail closed on any
// untrustworthy row, at most MaxReportCampaigns campaigns). This read then sums each breakdown
// value across campaigns. All or nothing: a partial audience presented as a whole one is how a
// campaign gets re-targeted on half the data.
func (c *Client) GetAudienceInsights(ctx context.Context, window model.MetricsWindow, campaignIDs []string, dimensions ...string) (*AudienceInsights, error) {
	const op = "get audience insights"
	breakdowns, err := audienceBreakdownsFor(dimensions)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	r, err := c.prepareBreakdownRead(op, window, campaignIDs)
	if err != nil {
		return nil, err
	}
	results, err := c.readBreakdownReports(ctx, r, breakdowns)
	if err != nil {
		return nil, err
	}
	out := &AudienceInsights{Window: window, Buckets: []AudienceBucket{}}
	for bi, b := range breakdowns {
		merged := map[string]*AudienceBucket{}
		for _, perCampaign := range results[bi] {
			for value, part := range perCampaign {
				bucket, ok := merged[value]
				if !ok {
					bucket = &AudienceBucket{Dimension: b.dimension, Value: value}
					merged[value] = bucket
				}
				if err := addAudienceCounters(bucket, part); err != nil {
					return nil, fmt.Errorf("get audience insights (%s): %w", b.dimension, err)
				}
			}
		}
		out.Buckets = append(out.Buckets, finishAudienceBuckets(merged, b.dayInWindow)...)
	}
	return out, nil
}

// addAudienceCounters sums one campaign's part into a bucket, refusing an int64 overflow rather
// than wrapping.
func addAudienceCounters(b *AudienceBucket, part breakdownTotals) error {
	if b.Impressions > math.MaxInt64-part.Impressions || b.Clicks > math.MaxInt64-part.Clicks || b.CostMicros > math.MaxInt64-part.CostMicros {
		return errors.New("counters overflow int64 when summed across campaigns")
	}
	b.Impressions += part.Impressions
	b.Clicks += part.Clicks
	b.CostMicros += part.CostMicros
	return nil
}

// finishAudienceBuckets computes CTR after aggregation (averaging per-campaign CTRs would weight a
// ten-impression campaign like a thousand-impression one) and orders by impressions descending,
// then value, the unattributed bucket last among equals — deterministic for a given upstream
// answer. A day breakdown (chronological) is a trend instead: ordered by day, oldest first, which
// for YYYY-MM-DD values is their string order.
func finishAudienceBuckets(totals map[string]*AudienceBucket, chronological bool) []AudienceBucket {
	out := make([]AudienceBucket, 0, len(totals))
	for _, b := range totals {
		if b.Impressions > 0 {
			b.Ctr = float64(b.Clicks) / float64(b.Impressions)
		}
		out = append(out, *b)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if chronological {
			return a.Value < b.Value
		}
		if a.Impressions != b.Impressions {
			return a.Impressions > b.Impressions
		}
		if (a.Value == "") != (b.Value == "") {
			return b.Value == ""
		}
		return a.Value < b.Value
	})
	return out
}
