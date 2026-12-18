// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

type fakeAdReviewReader struct {
	review map[string]reddit.AdReview
	err    error
	calls  int
	// block, when set, makes the read wait for its context to end, like a slow Reddit.
	block bool
}

func (f *fakeAdReviewReader) ReadAdReview(ctx context.Context, _ string) (map[string]reddit.AdReview, error) {
	f.calls++
	if f.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return f.review, f.err
}

// The optional ad review read must not eat the deadline the account-wide totals and currency
// reads after it share: it is skipped when too little is left, and a slow one is cut off at its
// own bound, long before the call's deadline.
func TestReadRedditAdReview_BoundedDeadline(t *testing.T) {
	t.Setenv(constants.EnvRedditMonitorAdReviewEnabled, "true")
	oldTimeout, oldReserve := redditAdReviewTimeout, redditAdReviewReserve
	t.Cleanup(func() { redditAdReviewTimeout, redditAdReviewReserve = oldTimeout, oldReserve })
	redditAdReviewTimeout, redditAdReviewReserve = 50*time.Millisecond, 200*time.Millisecond

	t.Run("too little left: not read", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		f := &fakeAdReviewReader{review: map[string]reddit.AdReview{}}
		if got := readRedditAdReview(ctx, f, "proj-1", "t2_acct"); got != nil || f.calls != 0 {
			t.Fatalf("calls = %d, read = %v; want no call and no read", f.calls, got != nil)
		}
	})
	t.Run("a slow read is cut off at its own bound", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		f := &fakeAdReviewReader{block: true}
		start := time.Now()
		if got := readRedditAdReview(ctx, f, "proj-1", "t2_acct"); got != nil {
			t.Fatalf("read = %v, want none", got)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("read took %v, want it cut off near %v", elapsed, redditAdReviewTimeout)
		}
		if ctx.Err() != nil {
			t.Fatal("the call's own deadline was used up")
		}
	})
}

// The ad review read runs only behind REDDIT_MONITOR_AD_REVIEW_ENABLED, and a failed read leaves
// every row's review unknown rather than zero (#858).
func TestReadRedditAdReview_Gate(t *testing.T) {
	for _, tc := range []struct {
		name, flag string
		err        error
		wantCalls  int
		wantRead   bool
	}{
		{"off", "", nil, 0, false},
		{"not exactly true", "TRUE", nil, 0, false},
		{"on", "true", nil, 1, true},
		{"on, the read failed", "true", errors.New("boom"), 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvRedditMonitorAdReviewEnabled, tc.flag)
			f := &fakeAdReviewReader{review: map[string]reddit.AdReview{}, err: tc.err}
			got := readRedditAdReview(context.Background(), f, "proj-1", "t2_acct")
			if f.calls != tc.wantCalls || (got != nil) != tc.wantRead {
				t.Fatalf("calls = %d, read = %v; want %d, %v", f.calls, got != nil, tc.wantCalls, tc.wantRead)
			}
		})
	}
}

func TestApplyRedditAdReview(t *testing.T) {
	review := map[string]reddit.AdReview{"c1": {Rejected: 2, PendingApproval: 1, RejectionReasons: []string{"BROKEN_URL"}}}

	row := model.AccountCampaignMetrics{PlatformCampaignID: "c1"}
	applyRedditAdReview(&row, review)
	if row.AdsRejected == nil || *row.AdsRejected != 2 || row.AdsPendingReview == nil || *row.AdsPendingReview != 1 ||
		len(row.AdRejectionReasons) != 1 || row.AdRejectionReasons[0] != "BROKEN_URL" {
		t.Fatalf("row = %+v, want 2 rejected, 1 pending, BROKEN_URL", row)
	}

	absent := model.AccountCampaignMetrics{PlatformCampaignID: "c2"}
	applyRedditAdReview(&absent, review)
	if absent.AdsRejected == nil || *absent.AdsRejected != 0 || absent.AdsPendingReview == nil || *absent.AdsPendingReview != 0 {
		t.Fatalf("a campaign absent from a completed read = %+v, want measured zeros", absent)
	}

	for name, tc := range map[string]struct {
		row    model.AccountCampaignMetrics
		review map[string]reddit.AdReview
	}{
		"not read":     {model.AccountCampaignMetrics{PlatformCampaignID: "c1"}, nil},
		"fetch failed": {model.AccountCampaignMetrics{PlatformCampaignID: "c1", FetchFailed: true}, review},
	} {
		applyRedditAdReview(&tc.row, tc.review)
		if tc.row.AdsRejected != nil || tc.row.AdsPendingReview != nil {
			t.Fatalf("%s: row = %+v, want the review unknown", name, tc.row)
		}
	}
}

// The monitor read itself runs the ad review read and puts it on the row, and makes no ad list
// call while the flag is off (#858).
func TestReddit_ReadAccountMonitor_AdReview(t *testing.T) {
	for _, tc := range []struct {
		flag      string
		wantCalls int64
		wantRead  bool
	}{{"", 0, false}, {"true", 1, true}} {
		t.Run("flag="+tc.flag, func(t *testing.T) {
			t.Setenv(constants.EnvRedditMonitorAdReviewEnabled, tc.flag)
			var adCalls atomic.Int64
			tok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600})
			}))
			defer tok.Close()
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.HasSuffix(r.URL.Path, "/ads"):
					adCalls.Add(1)
					_, _ = w.Write([]byte(`{"data":[{"id":"a1","campaign_id":"t2_c1","effective_status":"REJECTED","rejection_reason":"BROKEN_URL"}]}`))
				case strings.HasSuffix(r.URL.Path, "/reports"):
					_, _ = w.Write([]byte(`{"data":{"metrics":[{"campaign_id":"t2_c1","impressions":0,"clicks":0,"spend":0}]}}`))
				case strings.HasSuffix(r.URL.Path, "/campaigns"):
					_, _ = w.Write([]byte(`{"data":{"campaigns":[{"id":"t2_c1","name":"tlf","configured_status":"ACTIVE"}]}}`))
				default:
					_, _ = w.Write([]byte(`{"data":{"id":"t2_acct","currency":"USD"}}`))
				}
			}))
			defer api.Close()
			d := NewRedditDispatcher(&scopedConnReader{
				rows: map[string]*model.Connection{model.SystemProjectID: systemRedditConnFor("t2_acct")},
			}, identityEncryptor{}, reddit.WithBaseURL(api.URL+"/api/v3"), reddit.WithTokenURL(tok.URL))

			read, err := d.ReadAccountMonitorIn(context.Background(), "tlf", model.ProviderRedditAds, "t2_acct", 30, map[string]bool{"t2_c1": true})
			if err != nil {
				t.Fatalf("ReadAccountMonitorIn: %v", err)
			}
			if n := adCalls.Load(); n != tc.wantCalls {
				t.Fatalf("ad list calls = %d, want %d", n, tc.wantCalls)
			}
			if len(read.Rows) != 1 {
				t.Fatalf("rows = %+v, want t2_c1", read.Rows)
			}
			row := read.Rows[0]
			if !tc.wantRead {
				if row.AdsRejected != nil || row.AdsPendingReview != nil {
					t.Fatalf("row = %+v, want the review absent", row)
				}
				return
			}
			if row.AdsRejected == nil || *row.AdsRejected != 1 || row.AdsPendingReview == nil || *row.AdsPendingReview != 0 ||
				len(row.AdRejectionReasons) != 1 || row.AdRejectionReasons[0] != "BROKEN_URL" {
				t.Fatalf("row = %+v, want 1 rejected (BROKEN_URL), 0 pending", row)
			}
		})
	}
}

// A skipped or failed ad review read logs the project, the triage key on a shared account, and
// never the account id, like the other monitor logs (logging-conventions.md). Not parallel:
// slog.SetDefault is process-global.
func TestReadRedditAdReview_LogsProjectNotAccount(t *testing.T) {
	t.Setenv(constants.EnvRedditMonitorAdReviewEnabled, "true")
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	var buf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	f := &fakeAdReviewReader{err: errors.New("boom")}
	if got := readRedditAdReview(context.Background(), f, "proj-1", "t2_acct"); got != nil {
		t.Fatalf("read = %v, want none", got)
	}
	line := buf.String()
	if !strings.Contains(line, "project_id=proj-1") || strings.Contains(line, "t2_acct") {
		t.Fatalf("log line = %q, want project_id and no account id", line)
	}
}
