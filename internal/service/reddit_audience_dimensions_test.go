// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"strings"
	"testing"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

const redditAudienceDimensionsWant = "dimensions must be 1 to 3 distinct values from: community, country, gender (and ad, ad_group, date, dma, interest, placement, region where this deployment enables them)"

// A malformed `dimensions` list is one fixed 400, before the dimension gate, any credential lookup
// or any read.
func TestGetRedditAdsAudience_InvalidDimensionsAre400BeforeAnything(t *testing.T) {
	for _, tc := range []struct {
		name       string
		dimensions []string
	}{
		{"empty list", []string{}},
		{"empty value", []string{""}},
		{"duplicate", []string{"gender", "country", "gender"}},
		{"unknown", []string{"age"}},
		{"os type is not offered", []string{"os_type"}},
		{"wrong case", []string{"Gender"}},
		{"more than three", []string{"gender", "country", "community", "placement"}},
		{"more than three with date", []string{"date", "gender", "country", "community"}},
		{"date repeated", []string{"date", "date"}},
		{"upper-case date", []string{"DATE"}},
		{"breakdown name for ad group", []string{"AD_GROUP_ID"}},
		{"ad id spelling", []string{"ad_id"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &redditAudienceDispatcher{}
			_, err := redditAudienceService(t, d, "t3_c").GetRedditAdsAudience(context.Background(),
				&conn.GetRedditAdsAudiencePayload{ProjectID: "cncf", Dimensions: tc.dimensions})
			br, ok := err.(*conn.BadRequestError)
			if !ok || br.Message != redditAudienceDimensionsWant {
				t.Fatalf("error = %T (%v), want the fixed dimensions 400", err, err)
			}
			if d.calls != 0 || d.gateCalls != 0 {
				t.Errorf("read ran %d time(s), gate asked %d time(s), want neither", d.calls, d.gateCalls)
			}
		})
	}
}

// Omitted is gender, country, community; a valid list reaches the gate and the read in request
// order.
func TestGetRedditAdsAudience_DimensionsReachTheReadInOrder(t *testing.T) {
	for _, tc := range []struct {
		name       string
		dimensions []string
		want       string
	}{
		{"omitted", nil, "gender,country,community"},
		{"one", []string{"placement"}, "placement"},
		{"request order kept", []string{"interest", "gender", "dma"}, "interest,gender,dma"},
		{"date kept in order", []string{"country", "date"}, "country,date"},
		{"ad and ad group kept in order", []string{"ad", "ad_group"}, "ad,ad_group"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &redditAudienceDispatcher{}
			if _, err := redditAudienceService(t, d, "t3_c").GetRedditAdsAudience(context.Background(),
				&conn.GetRedditAdsAudiencePayload{ProjectID: "cncf", Dimensions: tc.dimensions}); err != nil {
				t.Fatalf("GetRedditAdsAudience: %v", err)
			}
			if got := strings.Join(d.gateDims, ","); got != tc.want {
				t.Errorf("gate dimensions = %s, want %s", got, tc.want)
			}
			if got := strings.Join(d.gotDims, ","); got != tc.want {
				t.Errorf("read dimensions = %s, want %s", got, tc.want)
			}
		})
	}
}

// A dimension refused by the gate (REDDIT_AUDIENCE_EXTRA_DIMENSIONS_ENABLED off) is the "not
// supported" 400 BEFORE the scope lookup: a project with no Reddit campaigns gets it too, and the
// read never runs.
func TestGetRedditAdsAudience_DimensionGateIs400EvenWithEmptyScope(t *testing.T) {
	for name, scope := range map[string][]string{"empty scope": nil, "with campaigns": {"t3_c"}} {
		t.Run(name, func(t *testing.T) {
			d := &redditAudienceDispatcher{dimsDisabled: domain.ErrKeywordInsightsUnsupported}
			_, err := redditAudienceService(t, d, scope...).GetRedditAdsAudience(context.Background(),
				&conn.GetRedditAdsAudiencePayload{ProjectID: "cncf", Dimensions: []string{"placement"}})
			br, ok := err.(*conn.BadRequestError)
			if !ok || br.Message != "keyword and audience insights are not supported for this platform" {
				t.Fatalf("error = %T (%v), want the not-supported 400", err, err)
			}
			if d.calls != 0 {
				t.Errorf("the read ran %d time(s) while the dimension was disabled", d.calls)
			}
		})
	}
}

// A date bucket carries its day in `date` as well as `value`; every other bucket has no `date`.
func TestGetRedditAdsAudience_DateBucketCarriesItsDay(t *testing.T) {
	d := &redditAudienceDispatcher{result: &model.RedditAudienceInsights{Window: model.MetricsWindowLast7Days, Buckets: []model.RedditAudienceBucket{
		{Dimension: model.RedditAudienceDimensionDate, Value: "2026-12-12", Impressions: 4, Clicks: 1, CostMicros: 5, Ctr: 0.25},
		{Dimension: model.RedditAudienceDimensionGender, Value: "female", Impressions: 4, Clicks: 1, CostMicros: 5, Ctr: 0.25},
	}}}
	res, err := redditAudienceService(t, d, "t3_c").GetRedditAdsAudience(context.Background(),
		&conn.GetRedditAdsAudiencePayload{ProjectID: "cncf", Dimensions: []string{"date", "gender"}})
	if err != nil {
		t.Fatalf("GetRedditAdsAudience: %v", err)
	}
	if b := res.Buckets[0]; b.Date == nil || *b.Date != "2026-12-12" || b.Value == nil || *b.Value != "2026-12-12" {
		t.Errorf("date bucket = %+v, want date and value 2026-12-12", b)
	}
	if b := res.Buckets[1]; b.Date != nil {
		t.Errorf("gender bucket carries date %q", *b.Date)
	}
}
