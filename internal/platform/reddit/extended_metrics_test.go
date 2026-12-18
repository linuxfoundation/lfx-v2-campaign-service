// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"sync"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// extRow is one report row carrying every extended field (#868), with the given reach and
// frequency JSON literals.
func extRow(reach, frequency string) string {
	return `{"campaign_id":"camp_123","impressions":1000,"clicks":50,"spend":100,` +
		`"reach":` + reach + `,"frequency":` + frequency + `,"engaged_click":4,"video_started":40,` +
		`"video_watched_3_seconds":30,"video_watched_25_percent":25,"video_watched_50_percent":20,` +
		`"video_watched_75_percent":15,"video_watched_100_percent":10}`
}

// captureBodies records each report request body.
func captureBodies(mu *sync.Mutex, bodies *[][]byte, resp string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		*bodies = append(*bodies, b)
		mu.Unlock()
		_, _ = w.Write([]byte(resp))
	}
}

// Off (the zero options), the request is byte-identical to GetCampaignMetrics' and the response
// carries none of the extended values, even when Reddit sends them. On, every extended field is
// requested after the base ones.
func TestReadCampaignMetrics_ExtendedRequest(t *testing.T) {
	var mu sync.Mutex
	var bodies [][]byte
	client := newMetricsTestClient(t, captureBodies(&mu, &bodies, `{"data":{"metrics":[`+extRow("400", "2.5")+`]}}`))
	ctx := context.Background()
	plain, err := client.GetCampaignMetrics(ctx, "camp_123", model.MetricsWindowLast7Days)
	if err != nil {
		t.Fatalf("GetCampaignMetrics: %v", err)
	}
	off, err := client.ReadCampaignMetrics(ctx, "camp_123", model.MetricsWindowLast7Days, MetricsReadOptions{})
	if err != nil {
		t.Fatalf("ReadCampaignMetrics off: %v", err)
	}
	if _, err := client.ReadCampaignMetrics(ctx, "camp_123", model.MetricsWindowLast7Days, MetricsReadOptions{Extended: true}); err != nil {
		t.Fatalf("ReadCampaignMetrics on: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !bytes.Equal(bodies[0], bodies[1]) {
		t.Fatalf("off request differs from the plain read:\n%s\n%s", bodies[0], bodies[1])
	}
	for _, m := range []*model.CampaignMetrics{plain, off} {
		if m.Reach != nil || m.Frequency != nil || m.EngagedClicks != nil || m.VideoStarted != nil || m.VideoWatched100Percent != nil {
			t.Fatalf("off read reported extended values: %+v", m)
		}
	}
	var on struct {
		Data struct {
			Fields []string `json:"fields"`
		} `json:"data"`
	}
	if err := json.Unmarshal(bodies[2], &on); err != nil {
		t.Fatal(err)
	}
	want := []string{"CAMPAIGN_ID", "IMPRESSIONS", "CLICKS", "SPEND", "ENGAGED_CLICK", "VIDEO_STARTED",
		"VIDEO_WATCHED_3_SECONDS", "VIDEO_WATCHED_25_PERCENT", "VIDEO_WATCHED_50_PERCENT",
		"VIDEO_WATCHED_75_PERCENT", "VIDEO_WATCHED_100_PERCENT", "REACH", "FREQUENCY"}
	if !slices.Equal(on.Data.Fields, want) {
		t.Fatalf("on fields = %v, want %v", on.Data.Fields, want)
	}
}

// With conversions too, both sets are requested.
func TestReadCampaignMetrics_ExtendedWithConversions(t *testing.T) {
	var mu sync.Mutex
	var bodies [][]byte
	row := `{"campaign_id":"camp_123","impressions":5,"clicks":1,"spend":1,"conversion_purchase_clicks":2,"engaged_click":3}`
	client := newMetricsTestClient(t, captureBodies(&mu, &bodies, `{"data":{"metrics":[`+row+`]}}`))
	m, err := client.ReadCampaignMetrics(context.Background(), "camp_123", model.MetricsWindowToday,
		MetricsReadOptions{ConversionEvent: "purchase", Extended: true})
	if err != nil {
		t.Fatalf("ReadCampaignMetrics: %v", err)
	}
	if m.Conversions == nil || *m.Conversions != 2 || m.EngagedClicks == nil || *m.EngagedClicks != 3 {
		t.Fatalf("conversions %v, engaged clicks %v; want 2 and 3", m.Conversions, m.EngagedClicks)
	}
	mu.Lock()
	defer mu.Unlock()
	if !bytes.Contains(bodies[0], []byte(`"CONVERSION_PURCHASE_CLICKS"`)) || !bytes.Contains(bodies[0], []byte(`"REACH"`)) {
		t.Fatalf("request %s lacks the conversion or extended fields", bodies[0])
	}
}

func i64(v int64) *int64 { return &v }

func TestReadCampaignMetrics_ExtendedValues(t *testing.T) {
	type want struct {
		reach                                      *int64
		frequency                                  *float64
		engaged, started, w3s, w25, w50, w75, w100 *int64
		wantErr                                    bool
	}
	f := func(v float64) *float64 { return &v }
	for _, tc := range []struct {
		name, rows string
		want       want
	}{
		{"one row: everything", extRow("400", "2.5"),
			want{reach: i64(400), frequency: f(2.5), engaged: i64(4), started: i64(40), w3s: i64(30), w25: i64(25), w50: i64(20), w75: i64(15), w100: i64(10)}},
		{"two rows: counters summed, reach and frequency absent", extRow("400", "2.5") + "," + extRow("300", "1.5"),
			want{engaged: i64(8), started: i64(80), w3s: i64(60), w25: i64(50), w50: i64(40), w75: i64(30), w100: i64(20)}},
		{"no rows: counters are measured zeros, reach and frequency absent", "",
			want{engaged: i64(0), started: i64(0), w3s: i64(0), w25: i64(0), w50: i64(0), w75: i64(0), w100: i64(0)}},
		{"a null counter on one row leaves only that counter absent",
			extRow("400", "2.5") + "," + `{"campaign_id":"camp_123","impressions":1,"clicks":0,"spend":1,"reach":1,"frequency":1,"engaged_click":null,"video_started":1,` +
				`"video_watched_3_seconds":1,"video_watched_25_percent":1,"video_watched_50_percent":1,"video_watched_75_percent":1,"video_watched_100_percent":1}`,
			want{started: i64(41), w3s: i64(31), w25: i64(26), w50: i64(21), w75: i64(16), w100: i64(11)}},
		{"missing counters on one row leave them absent",
			extRow("400", "2.5") + "," + `{"campaign_id":"camp_123","impressions":1,"clicks":0,"spend":1,"engaged_click":1}`,
			want{engaged: i64(5)}},
		{"null reach and frequency", extRow("null", "null"),
			want{engaged: i64(4), started: i64(40), w3s: i64(30), w25: i64(25), w50: i64(20), w75: i64(15), w100: i64(10)}},
		{"a negative frequency is absent, not a failure", extRow("400", "-1"),
			want{reach: i64(400), engaged: i64(4), started: i64(40), w3s: i64(30), w25: i64(25), w50: i64(20), w75: i64(15), w100: i64(10)}},
		{"a string frequency is absent, not a failure", extRow("400", `"2.5"`),
			want{reach: i64(400), engaged: i64(4), started: i64(40), w3s: i64(30), w25: i64(25), w50: i64(20), w75: i64(15), w100: i64(10)}},
		{"a frequency beyond float64 range is absent", extRow("400", "1e400"),
			want{reach: i64(400), engaged: i64(4), started: i64(40), w3s: i64(30), w25: i64(25), w50: i64(20), w75: i64(15), w100: i64(10)}},
		{"a negative reach fails the read", extRow("-1", "2.5"), want{wantErr: true}},
		{"a negative counter after a null one still fails the read",
			`{"campaign_id":"camp_123","impressions":1,"clicks":0,"spend":1,"engaged_click":null},{"campaign_id":"camp_123","impressions":1,"clicks":0,"spend":1,"engaged_click":-1}`,
			want{wantErr: true}},
		{"a negative counter before a null one fails the read",
			`{"campaign_id":"camp_123","impressions":1,"clicks":0,"spend":1,"engaged_click":-1},{"campaign_id":"camp_123","impressions":1,"clicks":0,"spend":1,"engaged_click":null}`,
			want{wantErr: true}},
		{"a fractional reach fails the read", extRow("1.5", "2.5"), want{wantErr: true}},
		{"a negative counter fails the read",
			`{"campaign_id":"camp_123","impressions":1,"clicks":0,"spend":1,"video_started":-1}`, want{wantErr: true}},
		{"a string counter fails the read",
			`{"campaign_id":"camp_123","impressions":1,"clicks":0,"spend":1,"engaged_click":"4"}`, want{wantErr: true}},
		{"a counter total that overflows fails the read",
			`{"campaign_id":"camp_123","impressions":1,"clicks":0,"spend":1,"engaged_click":9223372036854775807},` +
				`{"campaign_id":"camp_123","impressions":1,"clicks":0,"spend":1,"engaged_click":1}`, want{wantErr: true}},
		// A repeated key would decode last-wins and hide the first value (#857 review).
		{"a repeated counter fails the read",
			`{"campaign_id":"camp_123","impressions":1,"clicks":0,"spend":1,"engaged_click":7,"engaged_click":0}`, want{wantErr: true}},
		{"a case-folded repeated reach fails the read",
			`{"campaign_id":"camp_123","impressions":1,"clicks":0,"spend":1,"reach":-1,"Reach":5}`, want{wantErr: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newMetricsTestClient(t, metricsHandler(`{"data":{"metrics":[`+tc.rows+`]}}`))
			m, err := client.ReadCampaignMetrics(context.Background(), "camp_123", model.MetricsWindowLast7Days, MetricsReadOptions{Extended: true})
			if tc.want.wantErr {
				if err == nil {
					t.Fatalf("want a decode error, got %+v", m)
				}
				return
			}
			if err != nil {
				t.Fatalf("ReadCampaignMetrics: %v", err)
			}
			eqI := func(name string, got, want *int64) {
				t.Helper()
				if (got == nil) != (want == nil) || (got != nil && *got != *want) {
					t.Errorf("%s = %v, want %v", name, deref(got), deref(want))
				}
			}
			eqI("reach", m.Reach, tc.want.reach)
			eqI("engaged_clicks", m.EngagedClicks, tc.want.engaged)
			eqI("video_started", m.VideoStarted, tc.want.started)
			eqI("video_watched_3_seconds", m.VideoWatched3Seconds, tc.want.w3s)
			eqI("video_watched_25_percent", m.VideoWatched25Percent, tc.want.w25)
			eqI("video_watched_50_percent", m.VideoWatched50Percent, tc.want.w50)
			eqI("video_watched_75_percent", m.VideoWatched75Percent, tc.want.w75)
			eqI("video_watched_100_percent", m.VideoWatched100Percent, tc.want.w100)
			if (m.Frequency == nil) != (tc.want.frequency == nil) || (m.Frequency != nil && *m.Frequency != *tc.want.frequency) {
				t.Errorf("frequency = %v, want %v", m.Frequency, tc.want.frequency)
			}
		})
	}
}

func deref(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

// A report Reddit says continues has rows this one-page read never sees, so nothing that claims to
// cover the window is published from it: conversions and every extended value stay absent, for a
// one-row first page, an empty first page and an unreadable pagination object alike (#868).
func TestReadCampaignMetrics_ContinuedReportPublishesNoWindowTotals(t *testing.T) {
	row := extRow("400", "2.5")
	for _, tc := range []struct{ name, body string }{
		{"one row, next_url set", `{"data":{"metrics":[` + row + `]},"pagination":{"next_url":"https://ads-api.reddit.com/api/v3/ad_accounts/t2_test/reports?page.token=p2"}}`},
		{"no rows, next_url set", `{"data":{"metrics":[]},"pagination":{"next_url":"/api/v3/ad_accounts/t2_test/reports?page.token=p2"}}`},
		{"unreadable pagination", `{"data":{"metrics":[` + row + `]},"pagination":"more"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var bodies [][]byte
			client := newMetricsTestClient(t, captureBodies(&mu, &bodies, tc.body))
			m, err := client.ReadCampaignMetrics(context.Background(), "camp_123", model.MetricsWindowToday,
				MetricsReadOptions{ConversionEvent: "purchase", Extended: true})
			if err != nil {
				t.Fatalf("ReadCampaignMetrics: %v", err)
			}
			if m.Conversions != nil || m.Reach != nil || m.Frequency != nil || m.EngagedClicks != nil ||
				m.VideoStarted != nil || m.VideoWatched100Percent != nil {
				t.Fatalf("a continued report published window totals: %+v", m)
			}
		})
	}
	// A null next_url is the last page: the one row is the whole window.
	var mu sync.Mutex
	var bodies [][]byte
	client := newMetricsTestClient(t, captureBodies(&mu, &bodies, `{"data":{"metrics":[`+row+`]},"pagination":{"next_url":null}}`))
	m, err := client.ReadCampaignMetrics(context.Background(), "camp_123", model.MetricsWindowToday, MetricsReadOptions{Extended: true})
	if err != nil || m.Reach == nil || *m.Reach != 400 {
		t.Fatalf("last page: got (%+v, %v), want reach 400", m, err)
	}
}
