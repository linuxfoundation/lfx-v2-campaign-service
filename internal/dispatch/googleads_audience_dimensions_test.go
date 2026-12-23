// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
)

// #1043: named dimensions reach Google in order, and their tokens are the model's vocabulary,
// which the design's Enum declares.
func TestGoogleAdsReadGoogleAudienceInsights_NamedDimensions(t *testing.T) {
	var (
		mu      sync.Mutex
		queries []string
	)
	opts, _ := keywordActionServers(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		queries = append(queries, string(b))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(string(b), "FROM geographic_view"):
			_, _ = io.WriteString(w, `{"results":[{"geographicView":{"countryCriterionId":"2840"},"campaign":{"id":"555"},"metrics":{"impressions":"10"}}]}`)
		case strings.Contains(string(b), "segments.hour"):
			_, _ = io.WriteString(w, `{"results":[{"segments":{"hour":9},"campaign":{"id":"555"},"metrics":{"impressions":"20"}}]}`)
		case strings.Contains(string(b), "segments.day_of_week"):
			_, _ = io.WriteString(w, `{"results":[{"segments":{"dayOfWeek":"FRIDAY"},"campaign":{"id":"555"},"metrics":{"impressions":"30"}}]}`)
		default:
			_, _ = io.WriteString(w, `{"results":[]}`)
		}
	})
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)

	ai, err := d.ReadGoogleAudienceInsights(context.Background(), "p1", model.ProviderGoogleAds, model.MetricsWindowLast7Days, scopeOf("555"),
		[]string{model.AudienceDimensionDayOfWeek, model.AudienceDimensionCountry, model.AudienceDimensionHour})
	if err != nil {
		t.Fatalf("ReadGoogleAudienceInsights: %v", err)
	}
	var got []string
	for _, b := range ai.Buckets {
		got = append(got, b.Dimension+"="+b.Value)
	}
	if strings.Join(got, ",") != "day_of_week=FRIDAY,country=2840,hour=9" {
		t.Errorf("buckets = %v", got)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, q := range queries {
		if strings.Contains(q, "age_range_view") || strings.Contains(q, "gender_view") || strings.Contains(q, "segments.device") {
			t.Errorf("a breakdown that was not named was read: %s", q)
		}
	}
	// The platform and model vocabularies must agree, as the default three's test pins for those.
	for platform, mdl := range map[string]string{
		googleads.DimensionCountry: model.AudienceDimensionCountry, googleads.DimensionHour: model.AudienceDimensionHour,
		googleads.DimensionDayOfWeek: model.AudienceDimensionDayOfWeek,
	} {
		if platform != mdl {
			t.Errorf("platform token %q != model token %q", platform, mdl)
		}
	}
}

// An unknown or repeated dimension is refused before credentials are resolved or Google is
// contacted.
func TestGoogleAdsReadGoogleAudienceInsights_RefusesBadDimensionsBeforeContact(t *testing.T) {
	for _, dims := range [][]string{{"city"}, {"hour", "hour"}} {
		opts, reached := keywordActionServers(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":[]}`)
		})
		d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
		_, err := d.ReadGoogleAudienceInsights(context.Background(), "p1", model.ProviderGoogleAds, model.MetricsWindowLast7Days, scopeOf("555"), dims)
		if !errors.Is(err, domain.ErrAudienceDimensionInvalid) {
			t.Errorf("%q: err = %v, want ErrAudienceDimensionInvalid", dims, err)
		}
		if reached.Load() {
			t.Errorf("%q: Google was contacted", dims)
		}
	}
}
