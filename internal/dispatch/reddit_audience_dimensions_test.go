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
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// #863: placement, region, dma and interest are gated by REDDIT_AUDIENCE_EXTRA_DIMENSIONS_ENABLED
// (exact "true"); the default three are not. Refused, the read is the "not supported" 400 with
// nothing sent to Reddit.
func TestReddit_ReadRedditAudienceInsights_ExtraDimensionsGate(t *testing.T) {
	for _, tc := range []struct {
		name       string
		flag       string
		dimensions []string
		wantErr    bool
		wantReqs   int
	}{
		{"flag unset, placement refused", "", []string{"placement"}, true, 0},
		{"flag TRUE is not true", "TRUE", []string{"gender", "dma"}, true, 0},
		{"flag off, interest refused", "false", []string{"interest"}, true, 0},
		{"flag off, region refused", "false", []string{"region"}, true, 0},
		{"flag off, default works", "false", nil, false, 3},
		{"flag off, core subset works", "false", []string{"community", "gender"}, false, 2},
		{"flag on, extra dimensions read", "true", []string{"placement", "region", "dma"}, false, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvRedditMetricsEnabled, "true")
			t.Setenv(constants.EnvRedditAudienceExtraDimensionsEnabled, tc.flag)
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
			} else {
				if gateErr != nil || err != nil {
					t.Fatalf("gate = %v, read = %v", gateErr, err)
				}
				want := tc.dimensions
				if want == nil {
					want = model.RedditAudienceDefaultDimensions()
				}
				for i, b := range ai.Buckets {
					if b.Dimension != want[i] {
						t.Errorf("bucket %d dimension = %q, want %q (request order)", i, b.Dimension, want[i])
					}
				}
			}
			if n := len(s.requests()); n != tc.wantReqs {
				t.Errorf("reporting requests = %d, want %d", n, tc.wantReqs)
			}
		})
	}
}

// The guard keys on the dimension list: a cached gender/country/community read is never served to
// a placement read, nor one order to another, while a repeat of the same list is reused.
func TestReddit_ReadRedditAudienceInsights_GuardKeyedOnDimensions(t *testing.T) {
	t.Setenv(constants.EnvRedditMetricsEnabled, "true")
	t.Setenv(constants.EnvRedditAudienceExtraDimensionsEnabled, "true")
	s := newRedditAudienceServer(t)
	d := s.dispatcher(fakeConnReader{conn: activeRedditConn(goodRedditCreds)})
	read := func(dims []string) *model.RedditAudienceInsights {
		t.Helper()
		ai, err := d.ReadRedditAudienceInsights(context.Background(), "proj", model.ProviderRedditAds, model.MetricsWindowLast30Days, redditScope("t3_c"), dims)
		if err != nil {
			t.Fatalf("read %v: %v", dims, err)
		}
		return ai
	}
	read(nil) // gender, country, community: 3 reports
	if ai := read([]string{"placement"}); len(ai.Buckets) != 1 || ai.Buckets[0].Dimension != "placement" {
		t.Fatalf("placement read served %+v, want only placement buckets", ai.Buckets)
	}
	if ai := read([]string{"country", "gender"}); ai.Buckets[0].Dimension != "country" {
		t.Fatalf("reordered read served %+v, want country first", ai.Buckets)
	}
	if n := len(s.requests()); n != 3+1+2 {
		t.Errorf("reporting requests = %d, want 6 (no read reused another dimension set)", n)
	}
	read([]string{"gender", "country", "community"}) // the default set spelled out: reused
	read([]string{"placement"})                      // reused
	if n := len(s.requests()); n != 6 {
		t.Errorf("reporting requests = %d, want 6 (repeats reused)", n)
	}
}

func TestRedditReportKey_VariantAndOrderMatter(t *testing.T) {
	day := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	base := redditReportKey("t2_a", model.MetricsWindowLast30Days, day, []string{"t3_a"}, "gender,country,community")
	for name, other := range map[string]string{
		"other set":   redditReportKey("t2_a", model.MetricsWindowLast30Days, day, []string{"t3_a"}, "placement"),
		"other order": redditReportKey("t2_a", model.MetricsWindowLast30Days, day, []string{"t3_a"}, "country,gender,community"),
		"keyword":     redditReportKey("t2_a", model.MetricsWindowLast30Days, day, []string{"t3_a"}, ""),
	} {
		if other == base {
			t.Errorf("%s: key equals the default audience key", name)
		}
	}
}

// The dispatcher hands the model's dimension tokens to the Reddit client unchanged, so the two
// vocabularies must be the same strings, and the model's default must be the client's default
// order (gender, country, community).
func TestRedditAudienceDimensionVocabulariesMatch(t *testing.T) {
	pairs := map[string]string{
		model.RedditAudienceDimensionGender:    reddit.AudienceDimensionGender,
		model.RedditAudienceDimensionCountry:   reddit.AudienceDimensionCountry,
		model.RedditAudienceDimensionCommunity: reddit.AudienceDimensionCommunity,
		model.RedditAudienceDimensionPlacement: reddit.AudienceDimensionPlacement,
		model.RedditAudienceDimensionRegion:    reddit.AudienceDimensionRegion,
		model.RedditAudienceDimensionDMA:       reddit.AudienceDimensionDMA,
		model.RedditAudienceDimensionInterest:  reddit.AudienceDimensionInterest,
		model.RedditAudienceDimensionDate:      reddit.AudienceDimensionDate,
	}
	for m, r := range pairs {
		if m != r {
			t.Errorf("model dimension %q != reddit dimension %q", m, r)
		}
	}
	want := []string{reddit.AudienceDimensionGender, reddit.AudienceDimensionCountry, reddit.AudienceDimensionCommunity}
	got := model.RedditAudienceDefaultDimensions()
	if len(got) != len(want) {
		t.Fatalf("default = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("default = %v, want %v", got, want)
		}
	}
}
