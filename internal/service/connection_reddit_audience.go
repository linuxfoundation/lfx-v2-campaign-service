// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"fmt"
	"sort"
	"strings"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
)

// redditAdsAudienceInsights is the Reddit audience read's descriptor for the shared
// connection-state arms (classifyInsightsErrorFor); remedy text from redditAdsAccountDiscovery,
// plus the account selection the reports operation needs.
var redditAdsAudienceInsights = accountDiscovery{
	provider:    model.ProviderRedditAds,
	displayName: "reddit ads",
	notUsableRemedy: "check that it is active, that the stored credential is valid json " +
		"with client_id, client_secret and refresh_token set, and that an account_id is selected",
	operation: "audience insights",
}

// redditAudienceWindows mirrors design/brief.go's redditAudienceWindowEnum: the windows the Reddit
// report client maps to a date range (reddit.ValidateMetricsWindow). Enforced here as well as by
// the generated decoder, for resolveInsightsWindow's reason (a non-HTTP caller bypasses the
// decoder).
var redditAudienceWindows = map[model.MetricsWindow]bool{
	model.MetricsWindowToday:      true,
	model.MetricsWindowLast7Days:  true,
	model.MetricsWindowLast30Days: true,
	model.MetricsWindowThisMonth:  true,
	model.MetricsWindowLastMonth:  true,
}

// redditAudienceWindowMessage is the fixed 400 text for an unservable window, derived from the map
// so it can never advertise a window the map does not hold.
var redditAudienceWindowMessage = func() string {
	names := make([]string, 0, len(redditAudienceWindows))
	for w := range redditAudienceWindows {
		names = append(names, string(w))
	}
	sort.Strings(names)
	return "window must be one of: " + strings.Join(names, ", ")
}()

// resolveRedditAudienceWindow maps the optional window onto the Reddit subset, defaulting to
// last_30_days. Not resolveInsightsWindow: that helper's 400 lists all seven windows, two of which
// this read refuses.
func resolveRedditAudienceWindow(window *string) (model.MetricsWindow, error) {
	if window == nil {
		return model.MetricsWindowLast30Days, nil
	}
	w := model.MetricsWindow(*window)
	if !redditAudienceWindows[w] {
		return "", &conn.BadRequestError{Code: "400", Message: redditAudienceWindowMessage}
	}
	return w, nil
}

// redditAudienceDimensions is the dimension vocabulary of the Reddit audience read, mirroring the
// `dimensions` enum in design/connection.go. Enforced here as well as by the generated decoder, for
// redditAudienceWindows' reason.
var redditAudienceDimensions = map[string]bool{
	model.RedditAudienceDimensionGender:    true,
	model.RedditAudienceDimensionCountry:   true,
	model.RedditAudienceDimensionCommunity: true,
	model.RedditAudienceDimensionPlacement: true,
	model.RedditAudienceDimensionRegion:    true,
	model.RedditAudienceDimensionDMA:       true,
	model.RedditAudienceDimensionInterest:  true,
	model.RedditAudienceDimensionDate:      true,
	model.RedditAudienceDimensionAdGroup:   true,
	model.RedditAudienceDimensionAd:        true,
}

// maxRedditAudienceDimensions caps the dimensions one read names. It IS the Reddit client's cap,
// which a compile-time check holds to the reporting budget's insight allowance (3 × 8 = 24).
const maxRedditAudienceDimensions = reddit.MaxAudienceDimensions

// redditAudienceDimensionsMessage is the fixed 400 text for any malformed dimension list, derived
// from the map and the cap so it can never advertise a dimension the map does not hold or a count
// the client refuses. The flag-gated dimensions (model.IsRedditAudienceGatedDimension: the four
// extra ones, date, ad_group and ad, the rule the dispatcher's gate applies) are named apart, as
// available only where the deployment enables them, so a caller is never pointed at a value the
// next check refuses by default.
var redditAudienceDimensionsMessage = func() string {
	var core, extra []string
	for d := range redditAudienceDimensions {
		if model.IsRedditAudienceGatedDimension(d) {
			extra = append(extra, d)
		} else {
			core = append(core, d)
		}
	}
	sort.Strings(core)
	sort.Strings(extra)
	return fmt.Sprintf("dimensions must be 1 to %d distinct values from: %s (and %s where this deployment enables them)",
		maxRedditAudienceDimensions, strings.Join(core, ", "), strings.Join(extra, ", "))
}()

// resolveRedditAudienceDimensions validates the optional dimension list. nil (the parameter
// omitted) is the default set, gender, country, community, in that order. A present list must hold
// 1 to 3 distinct known values, kept in request order; an empty one, a repeat, an unknown value or
// more than 3 is a 400 — before any credential is looked up or Reddit is contacted. Whether the
// flag-gated ones (the extra four, date, ad_group and ad) are enabled is the dispatcher's gate
// (AudienceDimensionsEnabled), not checked here.
func resolveRedditAudienceDimensions(dimensions []string) ([]string, error) {
	if dimensions == nil {
		return model.RedditAudienceDefaultDimensions(), nil
	}
	bad := &conn.BadRequestError{Code: "400", Message: redditAudienceDimensionsMessage}
	if len(dimensions) == 0 || len(dimensions) > maxRedditAudienceDimensions {
		return nil, bad
	}
	seen := make(map[string]bool, len(dimensions))
	for _, d := range dimensions {
		if !redditAudienceDimensions[d] || seen[d] {
			return nil, bad
		}
		seen[d] = true
	}
	return append([]string(nil), dimensions...), nil
}

// redditAudienceBucketDate is a date bucket's day (YYYY-MM-DD, its value), nil for every other
// dimension.
func redditAudienceBucketDate(b model.RedditAudienceBucket) *string {
	if b.Dimension != model.RedditAudienceDimensionDate {
		return nil
	}
	return optionalString(b.Value)
}

// GetRedditAdsAudience reads Reddit audience breakdowns (gender, country, community by default;
// the requested `dimensions` otherwise, in request order) across the
// project's OWN campaigns — the Reddit sibling of GetTwitterAdsAudience, with the same guards in the
// same order: the reserved system scope is refused (404), the window is validated locally against
// the Reddit subset, the dimension list is validated locally, and every failure is classified by classifyInsightsErrorFor, whose default arm
// answers an upstream failure with a fixed 503 that carries no upstream text.
func (s *ConnectionService) GetRedditAdsAudience(ctx context.Context, p *conn.GetRedditAdsAudiencePayload) (*conn.RedditAdsAudience, error) {
	if err := rejectSystemScope(p.ProjectID); err != nil {
		return nil, err
	}
	window, err := resolveRedditAudienceWindow(p.Window)
	if err != nil {
		return nil, err
	}
	dimensions, err := resolveRedditAudienceDimensions(p.Dimensions)
	if err != nil {
		return nil, err
	}
	_, _, orch, err := s.resolveBackendWithOrch("audience insights")
	if err != nil {
		return nil, err
	}
	ai, aerr := orch.ReadRedditAudienceInsights(ctx, p.ProjectID, model.ProviderRedditAds, window, dimensions)
	if aerr != nil {
		return nil, s.classifyInsightsErrorFor(ctx, p.ProjectID, redditAdsAudienceInsights, aerr)
	}
	buckets := make([]*conn.RedditAdsAudienceBucket, 0, len(ai.Buckets))
	for _, b := range ai.Buckets {
		buckets = append(buckets, &conn.RedditAdsAudienceBucket{
			Dimension: b.Dimension,
			// "" is Reddit's explicit null — unattributed traffic — published with no `value`.
			Value: optionalString(b.Value),
			// A date bucket's day (#878), also typed as a date; the client refused a null or
			// malformed day, so it is never "" here.
			Date:        redditAudienceBucketDate(b),
			Impressions: b.Impressions,
			Clicks:      b.Clicks,
			CostMicros:  b.CostMicros,
			Ctr:         b.Ctr,
		})
	}
	return &conn.RedditAdsAudience{
		Window:      string(ai.Window),
		Buckets:     buckets,
		BucketCount: len(buckets),
	}, nil
}
