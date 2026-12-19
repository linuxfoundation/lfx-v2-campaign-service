// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// #890: ad_group and ad are gated by REDDIT_AUDIENCE_AD_DIMENSIONS_ENABLED (exact "true"),
// independently of the extra and date flags. Refused, the read is the "not supported" 400 with no
// credential looked up and nothing sent to Reddit.
func TestReddit_ReadRedditAudienceInsights_AdDimensionsGate(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		adFlag, extra, dateOn string
		dimensions            []string
		wantErr               bool
		wantReqs              int
	}{
		{"ad flag unset", "", "true", "true", []string{"ad_group"}, true, 0},
		{"ad flag TRUE is not true", "TRUE", "true", "true", []string{"gender", "ad"}, true, 0},
		{"extra and date flags on do not enable ad", "false", "true", "true", []string{"ad"}, true, 0},
		{"ad flag on does not enable date", "true", "false", "false", []string{"ad_group", "date"}, true, 0},
		{"ad flag on does not enable placement", "true", "false", "false", []string{"ad", "placement"}, true, 0},
		{"ad flag off, default unaffected", "false", "false", "false", nil, false, 3},
		{"ad flag on, ad group read", "true", "false", "false", []string{"ad_group"}, false, 1},
		{"ad flag on, both ids", "true", "false", "false", []string{"ad_group", "ad"}, false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvRedditMetricsEnabled, "true")
			t.Setenv(constants.EnvRedditAudienceAdDimensionsEnabled, tc.adFlag)
			t.Setenv(constants.EnvRedditAudienceExtraDimensionsEnabled, tc.extra)
			t.Setenv(constants.EnvRedditAudienceDateDimensionEnabled, tc.dateOn)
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
