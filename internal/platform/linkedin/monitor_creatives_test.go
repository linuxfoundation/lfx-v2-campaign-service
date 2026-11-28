// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// creativesPage is one canned response of creativesServer: a status (0 means 200) and a body.
type creativesPage struct {
	status int
	body   string
}

// creativesServer answers each request with the next page, recording the unescaped request URIs.
// A request past the configured pages fails the test. next, when set, replaces the pages: it is
// called with the request number and must return its page (for unbounded listings).
func creativesServer(t *testing.T, next func(n int) creativesPage, pages ...creativesPage) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var uris []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n := len(uris)
		u, _ := url.QueryUnescape(r.URL.RequestURI())
		uris = append(uris, u)
		mu.Unlock()
		var p creativesPage
		switch {
		case next != nil:
			p = next(n)
		case n < len(pages):
			p = pages[n]
		default:
			t.Errorf("unexpected request %d beyond the %d configured pages: %s", n+1, len(pages), u)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if p.status != 0 {
			w.WriteHeader(p.status)
		}
		_, _ = io.WriteString(w, p.body)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), uris...)
	}
}

func creativeEl(creative, campaign string) string {
	return `{"id":"urn:li:sponsoredCreative:` + creative + `","campaign":"urn:li:sponsoredCampaign:` + campaign + `","intendedStatus":"ACTIVE"}`
}

func creativesBody(next string, els ...string) string {
	meta := `{}`
	if next != "" {
		meta = `{"nextPageToken":"` + next + `"}`
	}
	return `{"elements":[` + strings.Join(els, ",") + `],"metadata":` + meta + `}`
}

// monitorCreativeRows is the row set most cases read: two ACTIVE campaigns, a PAUSED one and an
// ACTIVE one whose own read failed. Only 111 and 222 are asked about.
func monitorCreativeRows() []AccountCampaignRow {
	return []AccountCampaignRow{
		{CampaignID: "111", Status: "ACTIVE"},
		{CampaignID: "222", Status: "ACTIVE"},
		{CampaignID: "333", Status: "PAUSED"},
		{CampaignID: "444", Status: "ACTIVE", FetchFailed: true},
	}
}

func countOf(r AccountCampaignRow) string {
	if r.CreativeCount == nil {
		return "nil"
	}
	return fmt.Sprint(*r.CreativeCount)
}

// TestFillCreativeCounts reads creative counts for ACTIVE campaigns only, attributes each creative
// to the campaign its element names, and counts a campaign absent from a complete listing as zero.
// Every listing it cannot fully trust leaves the whole chunk unknown (nil), never zero, so the
// rules raise no false "No ad creatives".
func TestFillCreativeCounts(t *testing.T) {
	tests := []struct {
		name  string
		pages []creativesPage
		want  map[string]string // campaign id -> count, "nil" for unknown
	}{
		{
			name:  "counts per campaign, zero when absent",
			pages: []creativesPage{{body: creativesBody("", creativeEl("1", "111"), creativeEl("2", "111"))}},
			want:  map[string]string{"111": "2", "222": "0", "333": "nil", "444": "nil"},
		},
		{
			name: "follows the cursor and counts a creative repeated across pages once",
			pages: []creativesPage{
				{body: creativesBody("p2", creativeEl("1", "111"))},
				{body: creativesBody("", creativeEl("1", "111"), creativeEl("2", "222"))},
			},
			want: map[string]string{"111": "1", "222": "1", "333": "nil", "444": "nil"},
		},
		{
			name:  "reads the creative id from the URN field as queryCreativeURNs does",
			pages: []creativesPage{{body: creativesBody("", `{"$URN":"urn:li:sponsoredCreative:7","campaign":"urn:li:sponsoredCampaign:222"}`)}},
			want:  map[string]string{"111": "0", "222": "1"},
		},
		{
			name:  "an empty listing is zero for every campaign asked",
			pages: []creativesPage{{body: creativesBody("")}},
			want:  map[string]string{"111": "0", "222": "0", "333": "nil", "444": "nil"},
		},
		{
			name:  "an HTTP failure is unknown",
			pages: []creativesPage{{status: http.StatusInternalServerError, body: `{}`}},
			want:  map[string]string{"111": "nil", "222": "nil", "333": "nil", "444": "nil"},
		},
		{
			name:  "null elements are unknown",
			pages: []creativesPage{{body: `{"elements":null,"metadata":{}}`}},
			want:  map[string]string{"111": "nil", "222": "nil"},
		},
		{
			name:  "missing metadata is unknown",
			pages: []creativesPage{{body: `{"elements":[` + creativeEl("1", "111") + `]}`}},
			want:  map[string]string{"111": "nil", "222": "nil"},
		},
		{
			name:  "an element without its campaign is unknown",
			pages: []creativesPage{{body: creativesBody("", `{"id":"urn:li:sponsoredCreative:1"}`)}},
			want:  map[string]string{"111": "nil", "222": "nil"},
		},
		{
			name:  "an element naming a campaign not asked for is unknown",
			pages: []creativesPage{{body: creativesBody("", creativeEl("1", "999"))}},
			want:  map[string]string{"111": "nil", "222": "nil"},
		},
		{
			name:  "an element with no usable creative id is unknown",
			pages: []creativesPage{{body: creativesBody("", `{"id":"urn:li:sponsoredCreative:1?x","campaign":"urn:li:sponsoredCampaign:111"}`)}},
			want:  map[string]string{"111": "nil", "222": "nil"},
		},
		{
			name:  "a creative listed under two campaigns is unknown",
			pages: []creativesPage{{body: creativesBody("", creativeEl("1", "111"), creativeEl("1", "222"))}},
			want:  map[string]string{"111": "nil", "222": "nil"},
		},
		{
			name:  "a page repeating a key is unknown",
			pages: []creativesPage{{body: `{"elements":[{"id":"urn:li:sponsoredCreative:1","campaign":"urn:li:sponsoredCampaign:111","campaign":"urn:li:sponsoredCampaign:222"}],"metadata":{}}`}},
			want:  map[string]string{"111": "nil", "222": "nil"},
		},
		{
			name: "a repeated cursor is unknown",
			pages: []creativesPage{
				{body: creativesBody("same", creativeEl("1", "111"))},
				{body: creativesBody("same", creativeEl("2", "111"))},
			},
			want: map[string]string{"111": "nil", "222": "nil"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, uris := creativesServer(t, nil, tc.pages...)
			c := NewClient(Credentials{AccessToken: "tok-secret-abc"}, RuntimeConfig{}, WithBaseURL(srv.URL))
			rows := monitorCreativeRows()
			c.FillCreativeCounts(context.Background(), "512345678", rows)
			for _, r := range rows {
				if want, ok := tc.want[r.CampaignID]; ok && countOf(r) != want {
					t.Errorf("campaign %s CreativeCount = %s, want %s", r.CampaignID, countOf(r), want)
				}
			}
			got := uris()
			if len(got) == 0 {
				t.Fatal("no creatives request was made")
			}
			first := got[0]
			for _, want := range []string{
				"/adAccounts/512345678/creatives?",
				"q=criteria",
				"campaigns=List(urn:li:sponsoredCampaign:111,urn:li:sponsoredCampaign:222)",
				"pageSize=100",
			} {
				if !strings.Contains(first, want) {
					t.Errorf("request %s, want it to contain %s", first, want)
				}
			}
		})
	}
}

// TestFillCreativeCounts_NoActiveCampaignMakesNoCall: with nothing ACTIVE and trustworthy to ask
// about, the monitor costs no creatives call. The server fails the test on any request.
func TestFillCreativeCounts_NoActiveCampaignMakesNoCall(t *testing.T) {
	srv, _ := creativesServer(t, nil)
	c := NewClient(Credentials{AccessToken: "tok-secret-abc"}, RuntimeConfig{}, WithBaseURL(srv.URL))
	rows := []AccountCampaignRow{
		{CampaignID: "333", Status: "PAUSED"},
		{CampaignID: "444", Status: "ACTIVE", FetchFailed: true},
		{CampaignID: "not-an-id", Status: "ACTIVE"},
	}
	c.FillCreativeCounts(context.Background(), "512345678", rows)
	for _, r := range rows {
		if r.CreativeCount != nil {
			t.Errorf("campaign %s CreativeCount = %d, want nil", r.CampaignID, *r.CreativeCount)
		}
	}
}

// TestFillCreativeCounts_ChunksCampaignsAndKeepsGoodChunks: 51 ACTIVE campaigns take two calls of
// at most monitorCreativeChunk campaigns. A failed second chunk leaves only its own campaign
// unknown; the first chunk's counts stand.
func TestFillCreativeCounts_ChunksCampaignsAndKeepsGoodChunks(t *testing.T) {
	srv, uris := creativesServer(t, nil,
		creativesPage{body: creativesBody("", creativeEl("1", "1001"))},
		creativesPage{status: http.StatusTooManyRequests, body: `{}`},
	)
	c := NewClient(Credentials{AccessToken: "tok-secret-abc"}, RuntimeConfig{}, WithBaseURL(srv.URL))
	rows := make([]AccountCampaignRow, 0, monitorCreativeChunk+1)
	for i := range monitorCreativeChunk + 1 {
		rows = append(rows, AccountCampaignRow{CampaignID: fmt.Sprint(1001 + i), Status: "ACTIVE"})
	}
	c.FillCreativeCounts(context.Background(), "512345678", rows)

	if got := countOf(rows[0]); got != "1" {
		t.Errorf("campaign 1001 CreativeCount = %s, want 1", got)
	}
	if got := countOf(rows[1]); got != "0" {
		t.Errorf("campaign 1002 CreativeCount = %s, want 0", got)
	}
	if got := countOf(rows[monitorCreativeChunk]); got != "nil" {
		t.Errorf("campaign in the failed chunk CreativeCount = %s, want nil", got)
	}
	got := uris()
	if len(got) != 2 {
		t.Fatalf("got %d requests, want 2 chunks: %v", len(got), got)
	}
	if n := strings.Count(got[0], "urn:li:sponsoredCampaign:"); n != monitorCreativeChunk {
		t.Errorf("first chunk named %d campaigns, want %d", n, monitorCreativeChunk)
	}
	if n := strings.Count(got[1], "urn:li:sponsoredCampaign:"); n != 1 {
		t.Errorf("second chunk named %d campaigns, want 1", n)
	}
}

// TestFillCreativeCounts_BoundsTheCalls: a listing whose cursor never ends stops at
// monitorCreativeMaxCalls and leaves its campaigns unknown, and no later chunk is read.
func TestFillCreativeCounts_BoundsTheCalls(t *testing.T) {
	srv, uris := creativesServer(t, func(n int) creativesPage {
		return creativesPage{body: creativesBody(fmt.Sprint("p", n+1), creativeEl(fmt.Sprint(n+1), "1001"))}
	})
	c := NewClient(Credentials{AccessToken: "tok-secret-abc"}, RuntimeConfig{}, WithBaseURL(srv.URL))
	rows := make([]AccountCampaignRow, 0, monitorCreativeChunk+1)
	for i := range monitorCreativeChunk + 1 {
		rows = append(rows, AccountCampaignRow{CampaignID: fmt.Sprint(1001 + i), Status: "ACTIVE"})
	}
	c.FillCreativeCounts(context.Background(), "512345678", rows)
	for _, r := range rows {
		if r.CreativeCount != nil {
			t.Errorf("campaign %s CreativeCount = %d, want nil after the call bound", r.CampaignID, *r.CreativeCount)
		}
	}
	if got := len(uris()); got != monitorCreativeMaxCalls {
		t.Errorf("made %d calls, want the bound %d", got, monitorCreativeMaxCalls)
	}
}
