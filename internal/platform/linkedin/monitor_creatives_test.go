// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"fmt"
	"io"
	"log/slog"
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

// TestFillCreativeCounts_SkipsRowsWithAnUntrustedIdentity: a campaign element identityjson refuses
// has an id and status that may be merely the last of a repeated key, so FillCreativeCounts never
// asks about it and its count stays nil, and the rules can raise no "No ad creatives" on it. The
// budget-less cases are the ones PacingUnknown does not cover: with no budget there is no currency
// to be ambiguous, so before this guard such a row read as a trusted ACTIVE campaign and an empty
// finder result gave it a false zero. The clean campaign beside it is still counted.
func TestFillCreativeCounts_SkipsRowsWithAnUntrustedIdentity(t *testing.T) {
	const good = `{"id":222,"name":"C222","status":"ACTIVE"}`
	for _, tc := range []struct{ name, el string }{
		{"duplicate status, no budget", `{"id":111,"name":"C111","status":"PAUSED","status":"ACTIVE"}`},
		{"case-variant duplicate status, no budget", `{"id":111,"name":"C111","Status":"PAUSED","status":"ACTIVE"}`},
		{"duplicate id, no budget", `{"id":999,"id":111,"name":"C111","status":"ACTIVE"}`},
		{"duplicate status, with a budget", `{"id":111,"name":"C111","status":"PAUSED","status":"ACTIVE","dailyBudget":{"amount":"50.00","currencyCode":"USD"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			list := `{"elements":[` + tc.el + `,` + good + `],"metadata":{}}`
			var mu sync.Mutex
			var creativeURIs []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.Contains(r.URL.Path, "/adCampaigns"):
					_, _ = io.WriteString(w, list)
				case strings.Contains(r.URL.Path, "/adAnalytics"):
					_, _ = io.WriteString(w, `{"elements":[]}`)
				case strings.Contains(r.URL.Path, "/creatives"):
					u, _ := url.QueryUnescape(r.URL.RequestURI())
					mu.Lock()
					creativeURIs = append(creativeURIs, u)
					mu.Unlock()
					_, _ = io.WriteString(w, creativesBody(""))
				default:
					t.Errorf("unexpected request %s", r.URL.RequestURI())
					w.WriteHeader(http.StatusInternalServerError)
				}
			}))
			t.Cleanup(srv.Close)
			c := NewClient(Credentials{AccessToken: "tok-secret-abc"}, RuntimeConfig{}, WithBaseURL(srv.URL))
			rows, _, err := c.ListAccountCampaignsWithCurrency(context.Background(), "512345678", 7)
			if err != nil {
				t.Fatalf("ListAccountCampaignsWithCurrency: %v", err)
			}
			c.FillCreativeCounts(context.Background(), "512345678", rows)
			if len(rows) != 2 {
				t.Fatalf("got %d rows, want 2", len(rows))
			}
			untrusted, clean := rows[0], rows[1]
			if untrusted.Status != "ACTIVE" || untrusted.CampaignID != "111" {
				t.Fatalf("untrusted row decoded as %s/%s, want the last-key reading 111/ACTIVE this guard exists for", untrusted.CampaignID, untrusted.Status)
			}
			if got := countOf(untrusted); got != "nil" {
				t.Errorf("untrusted campaign CreativeCount = %s, want nil (unknown)", got)
			}
			if got := countOf(clean); got != "0" {
				t.Errorf("clean campaign CreativeCount = %s, want 0", got)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(creativeURIs) != 1 {
				t.Fatalf("got %d creatives requests, want 1: %v", len(creativeURIs), creativeURIs)
			}
			if strings.Contains(creativeURIs[0], "sponsoredCampaign:111") || !strings.Contains(creativeURIs[0], "sponsoredCampaign:222") {
				t.Errorf("creatives request %s, want it to name 222 and not 111", creativeURIs[0])
			}
		})
	}
}

// TestFillCreativeCounts_LogsAFixedReasonNotTheError: a failed creatives read is logged with a
// reason from a fixed vocabulary and the HTTP status, never the error's text. The credential tokens
// match the service layer's unusableConnectionReason, so an expired connection greps the same way
// whichever read found it.
func TestFillCreativeCounts_LogsAFixedReasonNotTheError(t *testing.T) {
	for _, tc := range []struct {
		name       string
		page       creativesPage
		wantReason string
		wantStatus int64
	}{
		{"expired credentials", creativesPage{status: http.StatusUnauthorized, body: `{"message":"leaked-upstream-text"}`}, "credentials_expired", 401},
		{"upstream status", creativesPage{status: http.StatusInternalServerError, body: `{"message":"leaked-upstream-text"}`}, "upstream_status", 500},
		{"untrusted listing", creativesPage{body: `{"elements":[],"metadata":{},"metadata":{}}`}, "listing_untrusted", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &warningCapture{}
			prev := slog.Default()
			slog.SetDefault(slog.New(h))
			t.Cleanup(func() { slog.SetDefault(prev) })

			srv, _ := creativesServer(t, nil, tc.page)
			c := NewClient(Credentials{AccessToken: "tok-secret-abc"}, RuntimeConfig{}, WithBaseURL(srv.URL))
			rows := monitorCreativeRows()
			c.FillCreativeCounts(context.Background(), "512345678", rows)

			h.mu.Lock()
			defer h.mu.Unlock()
			var found bool
			for _, rec := range h.recs {
				if !strings.Contains(rec.Message, "creative counts were not read") {
					continue
				}
				found = true
				var reason string
				var status int64 = -1
				rec.Attrs(func(a slog.Attr) bool {
					switch a.Key {
					case "error":
						t.Errorf("log carries the raw error: %v", a.Value)
					case "reason":
						reason = a.Value.String()
					case "status":
						status = a.Value.Int64()
					}
					if strings.Contains(a.Value.String(), "leaked-upstream-text") || strings.Contains(a.Value.String(), "tok-secret") {
						t.Errorf("attr %s leaks upstream or credential text: %v", a.Key, a.Value)
					}
					return true
				})
				if reason != tc.wantReason || status != tc.wantStatus {
					t.Errorf("reason=%q status=%d, want %q %d", reason, status, tc.wantReason, tc.wantStatus)
				}
			}
			if !found {
				t.Fatal("no creative-counts warning was logged")
			}
		})
	}
}

// TestCreativeCountsFailureReason pins the vocabulary, including the order of the credential arms
// (the service layer's): an error carrying more than one reports the first.
func TestCreativeCountsFailureReason(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{fmt.Errorf("x: %w", ErrCredentialsExpired), "credentials_expired"},
		{fmt.Errorf("x: %w", ErrApplicationCredentialsInvalid), "application_credentials_invalid"},
		{fmt.Errorf("x: %w", ErrTokenRequestRejected), "token_request_rejected"},
		{fmt.Errorf("%w: %w", ErrApplicationCredentialsInvalid, ErrCredentialsExpired), "application_credentials_invalid"},
		{untrustedListing("x"), "listing_untrusted"},
		{fmt.Errorf("x: %w", errCreativeCallBudget), "call_budget_exhausted"},
		{fmt.Errorf("x: %w", context.DeadlineExceeded), "request_canceled"},
		{&apiError{StatusCode: 503}, "upstream_status"},
		{&transportError{Err: fmt.Errorf("boom")}, "upstream_unreadable"},
		{fmt.Errorf("something else"), "unclassified"},
	} {
		if got := creativeCountsFailureReason(tc.err); got != tc.want {
			t.Errorf("creativeCountsFailureReason(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}
