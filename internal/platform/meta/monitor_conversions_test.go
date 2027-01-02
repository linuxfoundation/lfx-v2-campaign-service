// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func TestAdSetResultAction(t *testing.T) {
	for _, tc := range []struct {
		name, goal, promoted, want string
		wants                      bool
	}{
		{"clicks", `"LINK_CLICKS"`, `{"pixel_id":"1","custom_event_type":"LEAD"}`, "", false},
		{"pixel event", `"OFFSITE_CONVERSIONS"`, `{"pixel_id":"1","custom_event_type":"LEAD"}`, "offsite_conversion.fb_pixel_lead", true},
		{"purchase value", `"VALUE"`, `{"pixel_id":"1","custom_event_type":"PURCHASE"}`, "offsite_conversion.fb_pixel_purchase", true},
		{"custom conversion wins over the added event", `"OFFSITE_CONVERSIONS"`, `{"custom_conversion_id":"77","pixel_id":"1","custom_event_type":"OTHER"}`, "offsite_conversion.custom.77", true},
		{"malformed custom conversion", `"OFFSITE_CONVERSIONS"`, `{"custom_conversion_id":"x","custom_event_type":"LEAD"}`, "", true},
		{"instant form", `"LEAD_GENERATION"`, `{"page_id":"5"}`, actionOnFacebookLead, true},
		{"custom event", `"OFFSITE_CONVERSIONS"`, `{"custom_event_type":"OTHER","custom_event_str":"x"}`, "", true},
		{"pixel rule", `"OFFSITE_CONVERSIONS"`, `{"custom_event_type":"LEAD","pixel_rule":"{}"}`, "", true},
		{"app event", `"OFFSITE_CONVERSIONS"`, `{"application_id":"9","object_store_url":"https://x","custom_event_type":"PURCHASE"}`, "", true},
		{"offline event", `"OFFSITE_CONVERSIONS"`, `{"offline_conversion_data_set_id":"9","custom_event_type":"PURCHASE"}`, "", true},
		{"installs and conversions", `"APP_INSTALLS_AND_OFFSITE_CONVERSIONS"`, leadPixel, "", true},
		{"installs", `"APP_INSTALLS"`, `{"application_id":"9"}`, "", true},
		{"purchases in a chat", `"MESSAGING_PURCHASE_CONVERSION"`, `{"page_id":"5"}`, "", true},
		{"a goal Meta adds later", `"SOMETHING_NEW"`, ``, "", true},
		{"engagement", `"POST_ENGAGEMENT"`, `{"page_id":"5"}`, "", false},
		{"page views", `"ENGAGED_PAGE_VIEWS"`, ``, "", false},
		{"old clicks goal", `"CLICKS"`, ``, "", false},
		{"no goal set", `"NONE"`, ``, "", false},
		{"unmapped event", `"OFFSITE_CONVERSIONS"`, `{"custom_event_type":"ADD_TO_CART"}`, "", true},
		{"no promoted object", `"OFFSITE_CONVERSIONS"`, ``, "", true},
		{"null goal", `null`, ``, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, wants := adSetResultAction(json.RawMessage(tc.goal), json.RawMessage(tc.promoted))
			if got != tc.want || wants != tc.wants {
				t.Fatalf("got %q, %v; want %q, %v", got, wants, tc.want, tc.wants)
			}
		})
	}
}

// conversionsServer answers the ad sets and Insights reads with the given pages, chained by cursor.
func conversionsServer(t *testing.T, adSets, insights []string) (*Client, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, r.URL.String())
		mu.Unlock()
		pages := adSets
		if strings.HasSuffix(r.URL.Path, "/insights") {
			pages = insights
		}
		i := 0
		if a := r.URL.Query().Get("after"); a != "" {
			_, _ = fmt.Sscanf(a, "c%d", &i)
		}
		paging := `{}`
		if i+1 < len(pages) {
			paging = fmt.Sprintf(`{"cursors":{"after":"c%d"},"next":"https://x"}`, i+1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"data":[%s],"paging":%s}`, pages[i], paging)
	}))
	t.Cleanup(srv.Close)
	return NewClient(Credentials{AccessToken: "t"}, AccountConfig{AccountID: "act_777"}, WithBaseURL(srv.URL)), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), calls...)
	}
}

func resultAdSet(id, campaign, goal, promoted string) string {
	return fmt.Sprintf(`{"id":%q,"campaign_id":%q,"account_id":"777","optimization_goal":%q,"promoted_object":%s}`, id, campaign, goal, promoted)
}

const (
	leadPixel = `{"pixel_id":"1","custom_event_type":"LEAD"}`
	buyPixel  = `{"pixel_id":"1","custom_event_type":"PURCHASE"}`
)

func TestReadAccountConversions_CountsEachCampaignsOwnResult(t *testing.T) {
	c, calls := conversionsServer(t,
		[]string{
			resultAdSet("11", "1", "OFFSITE_CONVERSIONS", leadPixel) + "," + resultAdSet("12", "1", "LINK_CLICKS", `{}`) + "," +
				resultAdSet("21", "2", "OFFSITE_CONVERSIONS", leadPixel) + "," + resultAdSet("41", "4", "LINK_CLICKS", `{}`),
			resultAdSet("22", "2", "OFFSITE_CONVERSIONS", buyPixel) + "," + resultAdSet("31", "3", "LEAD_GENERATION", `{"page_id":"5"}`) + "," +
				resultAdSet("51", "5", "OFFSITE_CONVERSIONS", leadPixel) + "," + resultAdSet("61", "6", "OFFSITE_CONVERSIONS", leadPixel) + "," +
				resultAdSet("71", "7", "OFFSITE_CONVERSIONS", leadPixel) + "," + resultAdSet("72", "7", "APP_INSTALLS", `{"application_id":"9"}`) + "," +
				resultAdSet("81", "8", "OFFSITE_CONVERSIONS", leadPixel),
		},
		[]string{
			`{"campaign_id":"1","actions":[{"action_type":"link_click","value":"40"},{"action_type":"offsite_conversion.fb_pixel_lead","value":"3"}]},` +
				`{"campaign_id":"2","actions":[{"action_type":"offsite_conversion.fb_pixel_lead","value":"9"}]}`,
			`{"campaign_id":"3","actions":[{"action_type":"onsite_conversion.lead_grouped","value":"7"}]},` +
				`{"campaign_id":"4","actions":[{"action_type":"link_click","value":"5"}]},{"campaign_id":"5","actions":null},` +
				`{"campaign_id":"8","actions":[{"action_type":"link_click","value":"5"}]}`,
		})
	got, err := c.ReadAccountConversions(context.Background(), "act_777", "2026-12-01", "2026-12-29")
	if err != nil {
		t.Fatal(err)
	}
	// 2 and 7 want two results, 4 wants none, 5 has unreadable actions, 8 lists no such action; 6 had no delivery.
	if want := map[string]float64{"1": 3, "3": 7, "6": 0}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got := calls(); len(got) != 4 || !strings.Contains(got[2], "level=campaign&fields=campaign_id,actions&time_range=%7B%22since%22%3A%222026-12-01%22%2C%22until%22%3A%222026-12-29%22%7D") {
		t.Fatalf("calls = %q", got)
	}
}

func TestReadAccountConversions_SkipsInsightsWithNothingToCount(t *testing.T) {
	c, calls := conversionsServer(t, []string{resultAdSet("41", "4", "LINK_CLICKS", `{}`)}, nil)
	got, err := c.ReadAccountConversions(context.Background(), "act_777", "2026-12-01", "2026-12-29")
	if err != nil || len(got) != 0 || len(calls()) != 1 {
		t.Fatalf("got %v, %v after %d calls", got, err, len(calls()))
	}
}

func TestReadAccountConversions_FailsClosed(t *testing.T) {
	good := resultAdSet("11", "1", "OFFSITE_CONVERSIONS", leadPixel)
	row := `{"campaign_id":"1","actions":[{"action_type":"offsite_conversion.fb_pixel_lead","value":"3"}]}`
	for _, tc := range []struct{ name, adSets, insights, want string }{
		{"another account", strings.Replace(good, "777", "888", 1), row, "requested ad account"},
		{"repeated ad set", good + "," + good, row, "listed twice"},
		{"null ad set", "null", row, "is null"},
		{"no campaign", `{"id":"11","account_id":"777"}`, row, "canonical campaign_id"},
		{"insights without a campaign", good, `{"actions":[]}`, "canonical campaign_id"},
		{"repeated campaign", good, row + "," + row, "reported twice"},
		{"repeated key", good, `{"campaign_id":"1","campaign_id":"2"}`, "insights"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := conversionsServer(t, []string{tc.adSets}, []string{tc.insights})
			got, err := c.ReadAccountConversions(context.Background(), "act_777", "2026-12-01", "2026-12-29")
			if err == nil || got != nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, %v; want an error with %q", got, err, tc.want)
			}
		})
	}
}
