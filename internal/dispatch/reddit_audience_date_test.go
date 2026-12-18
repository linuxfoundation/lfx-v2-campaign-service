// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// #878: date is gated by REDDIT_AUDIENCE_DATE_DIMENSION_ENABLED (exact "true"), independently of
// REDDIT_AUDIENCE_EXTRA_DIMENSIONS_ENABLED. Refused, the read is the "not supported" 400 with no
// credential looked up and nothing sent to Reddit.
func TestReddit_ReadRedditAudienceInsights_DateDimensionGate(t *testing.T) {
	for _, tc := range []struct {
		name            string
		dateFlag, extra string
		dimensions      []string
		wantErr         bool
		wantReqs        int
	}{
		{"date flag unset", "", "true", []string{"date"}, true, 0},
		{"date flag TRUE is not true", "TRUE", "true", []string{"gender", "date"}, true, 0},
		{"extra flag on does not enable date", "false", "true", []string{"date"}, true, 0},
		{"date flag on does not enable placement", "true", "false", []string{"date", "placement"}, true, 0},
		{"date flag off, default unaffected", "false", "false", nil, false, 3},
		{"date flag on, date read", "true", "false", []string{"date"}, false, 1},
		{"date flag on, with core dimensions", "true", "false", []string{"gender", "date"}, false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvRedditMetricsEnabled, "true")
			t.Setenv(constants.EnvRedditAudienceDateDimensionEnabled, tc.dateFlag)
			t.Setenv(constants.EnvRedditAudienceExtraDimensionsEnabled, tc.extra)
			s := newRedditAudienceServer(t)
			repo := &countingConnReader{inner: fakeConnReader{conn: activeRedditConn(goodRedditCreds)}}
			d := s.dispatcher(repo)
			gateErr := d.AudienceDimensionsEnabled(tc.dimensions)
			ai, err := d.ReadRedditAudienceInsights(context.Background(), "proj", model.ProviderRedditAds, model.MetricsWindowLast30Days, redditScope("t3_c"), tc.dimensions)
			if tc.wantErr {
				if !errors.Is(gateErr, domain.ErrKeywordInsightsUnsupported) || !errors.Is(err, domain.ErrKeywordInsightsUnsupported) || ai != nil {
					t.Fatalf("gate = %v, read = (%+v, %v), want ErrKeywordInsightsUnsupported", gateErr, ai, err)
				}
				if repo.n.Load() != 0 {
					t.Errorf("credentials looked up %d time(s) before the refusal", repo.n.Load())
				}
			} else if gateErr != nil || err != nil {
				t.Fatalf("gate = %v, read = %v", gateErr, err)
			}
			if n := len(s.requests()); n != tc.wantReqs {
				t.Errorf("reporting requests = %d, want %d", n, tc.wantReqs)
			}
		})
	}
}

// A date read maps its day onto the bucket value, and the guard keys on the ordered dimension
// list: date+gender is never served gender+date's cached result, nor a date read the default one.
func TestReddit_ReadRedditAudienceInsights_DateGuardKeyOrder(t *testing.T) {
	t.Setenv(constants.EnvRedditMetricsEnabled, "true")
	t.Setenv(constants.EnvRedditAudienceDateDimensionEnabled, "true")
	s := newRedditAudienceServer(t)
	d := s.dispatcher(fakeConnReader{conn: activeRedditConn(goodRedditCreds)})
	read := func(dims ...string) *model.RedditAudienceInsights {
		t.Helper()
		ai, err := d.ReadRedditAudienceInsights(context.Background(), "proj", model.ProviderRedditAds, model.MetricsWindowLast30Days, redditScope("t3_c"), dims)
		if err != nil {
			t.Fatalf("read %v: %v", dims, err)
		}
		return ai
	}
	read() // gender, country, community: 3 reports
	ai := read("date")
	wantDay := time.Now().UTC().AddDate(0, 0, -2).Format("2006-01-02")
	if len(ai.Buckets) != 1 || ai.Buckets[0].Dimension != model.RedditAudienceDimensionDate || ai.Buckets[0].Value != wantDay {
		t.Fatalf("date read served %+v, want one date bucket for %s", ai.Buckets, wantDay)
	}
	if ai := read("date", "gender"); ai.Buckets[0].Dimension != "date" {
		t.Fatalf("date,gender served %+v, want date first", ai.Buckets)
	}
	if ai := read("gender", "date"); ai.Buckets[0].Dimension != "gender" {
		t.Fatalf("gender,date served %+v, want gender first", ai.Buckets)
	}
	if n := len(s.requests()); n != 3+1+2+2 {
		t.Errorf("reporting requests = %d, want 8 (no read reused another dimension list)", n)
	}
	read("gender", "date") // reused
	if n := len(s.requests()); n != 8 {
		t.Errorf("reporting requests = %d, want 8 (repeat reused)", n)
	}
	day := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	if redditReportKey("t2_a", model.MetricsWindowLast30Days, day, []string{"t3_a"}, "date,gender") ==
		redditReportKey("t2_a", model.MetricsWindowLast30Days, day, []string{"t3_a"}, "gender,date") {
		t.Error("guard key ignores the dimension order")
	}
}
