// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"strings"
	"testing"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
)

// googleAudienceDimsDispatcher is keywordActionDispatcher plus the named-dimension capability
// (#1043), recording which path a read took.
type googleAudienceDimsDispatcher struct {
	keywordActionDispatcher
	defaultReads int
	named        [][]string
}

func (d *googleAudienceDimsDispatcher) ReadAudienceInsights(ctx context.Context, p string, pl model.Provider, w model.MetricsWindow, s []model.ProjectCampaignScope) (*model.AudienceInsights, error) {
	d.defaultReads++
	return d.keywordActionDispatcher.ReadAudienceInsights(ctx, p, pl, w, s)
}

func (d *googleAudienceDimsDispatcher) ReadGoogleAudienceInsights(_ context.Context, _ string, _ model.Provider, w model.MetricsWindow, _ []model.ProjectCampaignScope, dims []string) (*model.AudienceInsights, error) {
	d.named = append(d.named, append([]string(nil), dims...))
	return &model.AudienceInsights{Window: w, Buckets: []model.AudienceBucket{{Dimension: model.AudienceDimensionHour, Value: "13", Impressions: 4}}}, nil
}

// Omitted dimensions keep the read it has always been: the shared capability, nothing new.
func TestGetGoogleAdsAudience_OmittedDimensionsTakeTheDefaultRead(t *testing.T) {
	d := &googleAudienceDimsDispatcher{}
	if _, err := keywordInsightsService(t, d).GetGoogleAdsAudience(context.Background(), &conn.GetGoogleAdsAudiencePayload{ProjectID: "cncf"}); err != nil {
		t.Fatalf("GetGoogleAdsAudience: %v", err)
	}
	if d.defaultReads != 1 || len(d.named) != 0 {
		t.Errorf("default reads = %d, named reads = %v; want the default read only", d.defaultReads, d.named)
	}
}

func TestGetGoogleAdsAudience_NamedDimensionsReachTheDispatcherInOrder(t *testing.T) {
	d := &googleAudienceDimsDispatcher{}
	res, err := keywordInsightsService(t, d).GetGoogleAdsAudience(context.Background(),
		&conn.GetGoogleAdsAudiencePayload{ProjectID: "cncf", Dimensions: []string{"hour", "country", "age"}})
	if err != nil {
		t.Fatalf("GetGoogleAdsAudience: %v", err)
	}
	if d.defaultReads != 0 || len(d.named) != 1 || len(d.named[0]) != 3 || d.named[0][0] != "hour" || d.named[0][1] != "country" || d.named[0][2] != "age" {
		t.Errorf("named = %v, default reads = %d", d.named, d.defaultReads)
	}
	if res.BucketCount != 1 || res.Buckets[0].Dimension != "hour" || res.Buckets[0].Value != "13" {
		t.Errorf("response = %+v", res.Buckets)
	}
}

func TestGetGoogleAdsAudience_BadDimensionsAre400WithoutContactingTheDispatcher(t *testing.T) {
	for _, dims := range [][]string{{}, {"city"}, {"hour", "hour"}, {"age", "gender", "device", "country", "hour", "day_of_week", "age"}} {
		d := &googleAudienceDimsDispatcher{}
		_, err := keywordInsightsService(t, d).GetGoogleAdsAudience(context.Background(), &conn.GetGoogleAdsAudiencePayload{ProjectID: "cncf", Dimensions: dims})
		if _, ok := err.(*conn.BadRequestError); !ok || d.defaultReads != 0 || len(d.named) != 0 {
			t.Errorf("%q: got %T (default %d, named %v), want 400 without the dispatcher", dims, err, d.defaultReads, d.named)
		}
	}
}

// A dispatcher without the named-dimension capability answers a named read 400 (unsupported),
// never the default three under a request that asked for others.
func TestGetGoogleAdsAudience_NamedDimensionsWithoutTheCapabilityAre400(t *testing.T) {
	d := &keywordActionDispatcher{}
	_, err := keywordInsightsService(t, d).GetGoogleAdsAudience(context.Background(), &conn.GetGoogleAdsAudiencePayload{ProjectID: "cncf", Dimensions: []string{"hour"}})
	if _, ok := err.(*conn.BadRequestError); !ok {
		t.Fatalf("err = %T (%v), want 400", err, err)
	}
}

// The 400 text names the vocabulary by hand; every dimension the client reads must be accepted
// and named in it, so a new one cannot be refused silently or left out of the message.
func TestResolveGoogleAudienceDimensions_MessageMatchesTheClientVocabulary(t *testing.T) {
	for _, d := range []string{googleads.DimensionAge, googleads.DimensionGender, googleads.DimensionDevice,
		googleads.DimensionCountry, googleads.DimensionHour, googleads.DimensionDayOfWeek} {
		if _, err := resolveGoogleAudienceDimensions([]string{d}); err != nil {
			t.Errorf("%s refused: %v", d, err)
		}
		if !strings.Contains(googleAudienceDimensionsMessage, d) {
			t.Errorf("400 message does not name %s", d)
		}
	}
}
