// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// audienceDimServer answers each audience query by its FROM/segment and records the queries.
func audienceDimServer(t *testing.T, bodies map[string]string) (*Client, func() []string) {
	t.Helper()
	var (
		mu      sync.Mutex
		queries []string
	)
	c := twoServer(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		queries = append(queries, string(b))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		for key, body := range bodies {
			if strings.Contains(string(b), key) {
				_, _ = io.WriteString(w, body)
				return
			}
		}
		_, _ = io.WriteString(w, `{"results":[]}`)
	})
	return c, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), queries...) }
}

// #1043: country, hour and day of week are read only when named, in the order named, each from
// its v26 source, with the campaign scope on every query.
func TestGetAudienceInsights_NamedLocationAndTimeDimensions(t *testing.T) {
	c, queries := audienceDimServer(t, map[string]string{
		"geographic_view": `{"results":[` +
			// Two location types for one country, and a second campaign: summed per country.
			`{"geographicView":{"countryCriterionId":"2840","locationType":"LOCATION_OF_PRESENCE"},"campaign":{"id":"555"},"metrics":{"impressions":"70","clicks":"7","costMicros":"700","conversions":1}},` +
			`{"geographicView":{"countryCriterionId":"2840","locationType":"AREA_OF_INTEREST"},"campaign":{"id":"556"},"metrics":{"impressions":"30","clicks":"3","costMicros":"300"}},` +
			`{"geographicView":{"countryCriterionId":"2276"},"campaign":{"id":"555"},"metrics":{"impressions":"20","clicks":"1","costMicros":"200"}}]}`,
		"segments.hour": `{"results":[` +
			// Hour 0 is omitted by proto3 JSON: it is the bucket "0", not a malformed row.
			`{"segments":{},"campaign":{"id":"555"},"metrics":{"impressions":"5","clicks":"1","costMicros":"50"}},` +
			`{"segments":{"hour":13},"campaign":{"id":"555"},"metrics":{"impressions":"40","clicks":"4","costMicros":"400"}},` +
			`{"segments":{"hour":13},"campaign":{"id":"556"},"metrics":{"impressions":"10","clicks":"1","costMicros":"100"}}]}`,
		"segments.day_of_week": `{"results":[{"segments":{"dayOfWeek":"MONDAY"},"campaign":{"id":"555"},"metrics":{"impressions":"9","clicks":"2","costMicros":"90"}}]}`,
	})
	ai, err := c.GetAudienceInsights(context.Background(), WindowLast7Days, []string{"555", "556"}, DimensionHour, DimensionCountry, DimensionDayOfWeek)
	if err != nil {
		t.Fatalf("GetAudienceInsights: %v", err)
	}
	var got []string
	for _, b := range ai.Buckets {
		got = append(got, b.Dimension+"="+b.Value+"/"+strconv.FormatInt(b.Impressions, 10))
	}
	want := "hour=13/50,hour=0/5,country=2840/100,country=2276/20,day_of_week=MONDAY/9"
	if strings.Join(got, ",") != want {
		t.Errorf("buckets = %s\nwant      %s", strings.Join(got, ","), want)
	}
	q := queries()
	if len(q) != 3 {
		t.Fatalf("queries = %d, want 3 (only the named dimensions)", len(q))
	}
	for i, wantSub := range []string{
		"SELECT segments.hour, campaign.id, metrics.impressions, metrics.clicks, metrics.cost_micros, metrics.conversions FROM campaign WHERE segments.date DURING LAST_7_DAYS AND campaign.id IN (555, 556)",
		"SELECT geographic_view.country_criterion_id, campaign.id, metrics.impressions, metrics.clicks, metrics.cost_micros, metrics.conversions FROM geographic_view WHERE segments.date DURING LAST_7_DAYS AND campaign.id IN (555, 556)",
		"SELECT segments.day_of_week, campaign.id, metrics.impressions, metrics.clicks, metrics.cost_micros, metrics.conversions FROM campaign WHERE segments.date DURING LAST_7_DAYS AND campaign.id IN (555, 556)",
	} {
		if !strings.Contains(q[i], wantSub) {
			t.Errorf("query %d = %s\nwant %s", i, q[i], wantSub)
		}
	}
}

// No dimension named is the three it has always read, so an existing caller is unchanged.
func TestGetAudienceInsights_NoDimensionsReadsTheDefaultThree(t *testing.T) {
	c, queries := audienceDimServer(t, nil)
	if _, err := c.GetAudienceInsights(context.Background(), WindowLast7Days, []string{"555"}); err != nil {
		t.Fatalf("GetAudienceInsights: %v", err)
	}
	q := queries()
	if len(q) != 3 || !strings.Contains(q[0], "FROM age_range_view") || !strings.Contains(q[1], "FROM gender_view") || !strings.Contains(q[2], "segments.device") {
		t.Errorf("queries = %q", q)
	}
	for _, s := range q {
		if strings.Contains(s, "geographic_view") || strings.Contains(s, "segments.hour") || strings.Contains(s, "day_of_week") {
			t.Errorf("default read sent an opt-in query: %s", s)
		}
	}
}

func TestGetAudienceInsights_RefusesUnknownOrRepeatedDimensionBeforeContact(t *testing.T) {
	for _, dims := range [][]string{{"city"}, {DimensionHour, DimensionHour}, {""}} {
		c, queries := audienceDimServer(t, nil)
		_, err := c.GetAudienceInsights(context.Background(), WindowLast7Days, []string{"555"}, dims...)
		if !errors.Is(err, ErrAudienceDimensionUnknown) {
			t.Errorf("%q: err = %v, want ErrAudienceDimensionUnknown", dims, err)
		}
		if n := len(queries()); n != 0 {
			t.Errorf("%q: %d queries sent, want 0", dims, n)
		}
	}
}

func TestGetAudienceInsights_RefusesAnUnusableHour(t *testing.T) {
	for _, hour := range []string{`24`, `-1`, `1.5`, `"x"`} {
		c, _ := audienceDimServer(t, map[string]string{
			"segments.hour": `{"results":[{"segments":{"hour":` + hour + `},"campaign":{"id":"555"},"metrics":{"impressions":"5"}}]}`,
		})
		if _, err := c.GetAudienceInsights(context.Background(), WindowLast7Days, []string{"555"}, DimensionHour); err == nil {
			t.Errorf("hour %s accepted", hour)
		}
	}
}

func TestGetAudienceInsights_NewDimensionsAreScopeChecked(t *testing.T) {
	for dim, body := range map[string]string{
		DimensionCountry:   `{"results":[{"geographicView":{"countryCriterionId":"2840"},"campaign":{"id":"999"},"metrics":{"impressions":"5"}}]}`,
		DimensionHour:      `{"results":[{"segments":{"hour":3},"campaign":{"id":"999"},"metrics":{"impressions":"5"}}]}`,
		DimensionDayOfWeek: `{"results":[{"segments":{"dayOfWeek":"MONDAY"},"campaign":{"id":"999"},"metrics":{"impressions":"5"}}]}`,
	} {
		c, _ := audienceDimServer(t, map[string]string{"FROM": body})
		_, err := c.GetAudienceInsights(context.Background(), WindowLast7Days, []string{"555"}, dim)
		if err == nil || !strings.Contains(err.Error(), "outside the requested campaign scope") {
			t.Errorf("%s: err = %v, want a scope refusal", dim, err)
		}
	}
}
