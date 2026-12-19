// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

// The ad_group and ad dimensions (#890): Reddit's AD_GROUP_ID and AD_ID breakdowns, whose rows carry
// the ids in the Metric properties `ad_group_id` (string) and `ad_id` (string, ^[0-9]+$) in
// Reddit's published Ads API v3 document. Agreement with that schema, not with a live account.

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// Each id dimension is requested as [CAMPAIGN_ID, <DIM>] with the breakdown echoed in fields; a
// shared id is summed across campaigns and the buckets are ordered by impressions, like every
// category dimension.
func TestGetAudienceInsights_AdDimensions(t *testing.T) {
	for _, tc := range []struct {
		dimension, breakdown, rowKey string
	}{
		{AudienceDimensionAdGroup, "AD_GROUP_ID", "ad_group_id"},
		{AudienceDimensionAd, "AD_ID", "ad_id"},
	} {
		t.Run(tc.dimension, func(t *testing.T) {
			s := &audienceStub{answer: func(id, breakdown string) (int, string) {
				if breakdown != tc.breakdown {
					return healthyAudience(id, breakdown)
				}
				return http.StatusOK, audienceReport(
					audienceRow(id, tc.rowKey, `"142154364526"`, 100, 10, 1_000_000),
					audienceRow(id, tc.rowKey, `"1765284275707641803"`, 900, 30, 3_000_000))
			}}
			ai, err := newAudienceClient(t, s).GetAudienceInsights(context.Background(), model.MetricsWindowLast30Days, []string{"t3_a", "t3_b"}, tc.dimension)
			if err != nil {
				t.Fatalf("GetAudienceInsights: %v", err)
			}
			want := []AudienceBucket{
				{Dimension: tc.dimension, Value: "1765284275707641803", Impressions: 1800, Clicks: 60, CostMicros: 6_000_000, Ctr: 60.0 / 1800},
				{Dimension: tc.dimension, Value: "142154364526", Impressions: 200, Clicks: 20, CostMicros: 2_000_000, Ctr: 0.1},
			}
			if len(ai.Buckets) != len(want) {
				t.Fatalf("buckets = %+v, want %+v", ai.Buckets, want)
			}
			for i := range want {
				if ai.Buckets[i] != want[i] {
					t.Errorf("bucket %d = %+v, want %+v", i, ai.Buckets[i], want[i])
				}
			}
			reqs := s.requests()
			if len(reqs) != 2 {
				t.Fatalf("requests = %d, want 2 (one per campaign)", len(reqs))
			}
			for _, r := range reqs {
				if got := strings.Join(r.Data.Breakdowns, ","); got != "CAMPAIGN_ID,"+tc.breakdown {
					t.Errorf("breakdowns = %s", got)
				}
				if got := strings.Join(r.Data.Fields, ","); got != "CAMPAIGN_ID,IMPRESSIONS,CLICKS,SPEND,"+tc.breakdown {
					t.Errorf("fields = %s", got)
				}
			}
		})
	}
}

// An id that is missing, null, empty, not a string, outside the id charset or over 64 bytes fails
// the whole read, with no partial buckets and without quoting the value.
func TestGetAudienceInsights_AdDimensionsRefuseBadIDs(t *testing.T) {
	long := strings.Repeat("9", 65)
	for _, dim := range []string{AudienceDimensionAdGroup, AudienceDimensionAd} {
		key := audienceBreakdowns[dim].rowKey
		for _, tc := range []struct {
			name string
			row  func(id string) string
		}{
			{"missing", func(id string) string { return audienceRow(id, "gender", `"female"`, 1, 1, 1) }},
			{"null", func(id string) string { return audienceRow(id, key, `null`, 1, 1, 1) }},
			{"empty", func(id string) string { return audienceRow(id, key, `""`, 1, 1, 1) }},
			{"not a string", func(id string) string { return audienceRow(id, key, `142154364526`, 1, 1, 1) }},
			{"leading underscore", func(id string) string { return audienceRow(id, key, `"_142154"`, 1, 1, 1) }},
			{"letters", func(id string) string { return audienceRow(id, key, `"abc"`, 1, 1, 1) }},
			{"embedded underscore", func(id string) string { return audienceRow(id, key, `"1_2"`, 1, 1, 1) }},
			{"space", func(id string) string { return audienceRow(id, key, `"1421 54"`, 1, 1, 1) }},
			{"markup", func(id string) string { return audienceRow(id, key, `"<b>1</b>"`, 1, 1, 1) }},
			{"filter syntax", func(id string) string { return audienceRow(id, key, `"1,campaign:id==2"`, 1, 1, 1) }},
			{"too long", func(id string) string { return audienceRow(id, key, `"`+long+`"`, 1, 1, 1) }},
		} {
			t.Run(dim+"/"+tc.name, func(t *testing.T) {
				s := &audienceStub{answer: func(id, _ string) (int, string) { return http.StatusOK, audienceReport(tc.row(id)) }}
				ai, err := newAudienceClient(t, s).GetAudienceInsights(context.Background(), model.MetricsWindowLast30Days, []string{"t3_a"}, dim)
				if err == nil || ai != nil {
					t.Fatalf("got (%+v, %v), want a refusal", ai, err)
				}
				if te := (*transportError)(nil); !errors.As(err, &te) {
					t.Errorf("error = %v, want the malformed-answer (transport, 503) class", err)
				}
				for _, leak := range []string{"<b>", "1421 54", "campaign:id==2", "_142154", long} {
					if strings.Contains(err.Error(), leak) {
						t.Errorf("error quotes the refused value %q: %v", leak, err)
					}
				}
			})
		}
	}
}

// Neither id dimension is part of the default read.
func TestAudienceDefaultDimensions_NoAdDimensions(t *testing.T) {
	for _, d := range defaultAudienceDimensions {
		if d == AudienceDimensionAdGroup || d == AudienceDimensionAd {
			t.Fatalf("%s is in the default dimension set", d)
		}
	}
}
