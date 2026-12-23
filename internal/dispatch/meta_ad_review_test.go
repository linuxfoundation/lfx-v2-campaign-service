// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

type fakeMetaAdReviewReader struct {
	review map[string]meta.AdReview
	err    error
	calls  int
	block  bool
}

func (f *fakeMetaAdReviewReader) ReadAdReview(ctx context.Context, _ string) (map[string]meta.AdReview, error) {
	f.calls++
	if f.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return f.review, f.err
}

// The Meta ad review read (Meta brief E4) runs only behind META_MONITOR_AD_REVIEW_ENABLED (exact
// "true"), and a failed read is "not read", never zero.
func TestReadMetaAdReview_Gate(t *testing.T) {
	review := map[string]meta.AdReview{"555": {Disapproved: 1}}
	for _, tc := range []struct {
		name, flag string
		err        error
		wantCalls  int
		wantRead   bool
	}{
		{"unset", "", nil, 0, false},
		{"not exactly true", "TRUE", nil, 0, false},
		{"on", "true", nil, 1, true},
		{"on but failed", "true", errors.New("graph said no"), 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvMetaMonitorAdReviewEnabled, tc.flag)
			f := &fakeMetaAdReviewReader{review: review, err: tc.err}
			got := readMetaAdReview(context.Background(), f, "proj-1", "act_777")
			if f.calls != tc.wantCalls || (got != nil) != tc.wantRead {
				t.Fatalf("calls = %d, read = %v; want %d, %v", f.calls, got != nil, tc.wantCalls, tc.wantRead)
			}
		})
	}
}

// The optional read is skipped when too little of the call's deadline is left and cut off at its
// own bound.
func TestReadMetaAdReview_BoundedDeadline(t *testing.T) {
	t.Setenv(constants.EnvMetaMonitorAdReviewEnabled, "true")
	oldTimeout, oldReserve := metaAdReviewTimeout, metaAdReviewReserve
	t.Cleanup(func() { metaAdReviewTimeout, metaAdReviewReserve = oldTimeout, oldReserve })
	metaAdReviewTimeout, metaAdReviewReserve = 50*time.Millisecond, 200*time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	f := &fakeMetaAdReviewReader{review: map[string]meta.AdReview{}}
	if got := readMetaAdReview(ctx, f, "proj-1", "act_777"); got != nil || f.calls != 0 {
		t.Fatalf("calls = %d; want the read skipped", f.calls)
	}

	ctx2, cancel2 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel2()
	slow := &fakeMetaAdReviewReader{block: true}
	start := time.Now()
	if got := readMetaAdReview(ctx2, slow, "proj-1", "act_777"); got != nil {
		t.Fatal("a cut-off read must be not read")
	}
	if time.Since(start) > 2*time.Second || ctx2.Err() != nil {
		t.Fatal("the slow read was not cut off at its own bound")
	}
}

// applyMetaAdReview: a campaign the read did not name is a measured zero; a read that did not run,
// or a fetch-failed row, stays unknown.
func TestApplyMetaAdReview(t *testing.T) {
	review := map[string]meta.AdReview{"555": {Disapproved: 2, PendingReview: 1, WithIssues: 3,
		RejectionReasons: []string{"Alcohol"}, IssueSummaries: []string{"Payment issue"}}}

	row := model.AccountCampaignMetrics{PlatformCampaignID: "555"}
	applyMetaAdReview(&row, review)
	if *row.AdsRejected != 2 || *row.AdsPendingReview != 1 || *row.AdsWithIssues != 3 ||
		!reflect.DeepEqual(row.AdRejectionReasons, []string{"Alcohol"}) || !reflect.DeepEqual(row.AdIssueSummaries, []string{"Payment issue"}) {
		t.Fatalf("row = %+v", row)
	}
	other := model.AccountCampaignMetrics{PlatformCampaignID: "556"}
	applyMetaAdReview(&other, review)
	if other.AdsRejected == nil || *other.AdsRejected != 0 || *other.AdsWithIssues != 0 || other.AdRejectionReasons != nil {
		t.Fatalf("absent campaign = %+v, want measured zeros", other)
	}
	notRead := model.AccountCampaignMetrics{PlatformCampaignID: "555"}
	applyMetaAdReview(&notRead, nil)
	failed := model.AccountCampaignMetrics{PlatformCampaignID: "555", FetchFailed: true}
	applyMetaAdReview(&failed, review)
	if notRead.AdsRejected != nil || failed.AdsRejected != nil || failed.AdsWithIssues != nil {
		t.Fatal("a read that did not run, or a fetch-failed row, must stay unknown")
	}
}

func TestMetaReviewAndIssueCopies(t *testing.T) {
	code := int64(7)
	issues := metaDeliveryIssues([]meta.DeliveryIssue{{Code: &code, Summary: "s", Message: "m", Type: "SOFT_ERROR", Level: "AD"}})
	if len(issues) != 1 || *issues[0].Code != 7 || issues[0].Summary != "s" || issues[0].Type != "SOFT_ERROR" || issues[0].Level != "AD" {
		t.Fatalf("issues = %+v", issues)
	}
	code = 8
	if *issues[0].Code != 7 {
		t.Fatal("the issue code aliases the platform value")
	}
	reasons := metaAdReviewReasons([]meta.AdReviewReason{{Scope: "global", Key: "k", Description: "d"}})
	if !reflect.DeepEqual(reasons, []model.MetaAdReviewReason{{Scope: "global", Key: "k", Description: "d"}}) {
		t.Fatalf("reasons = %+v", reasons)
	}
	if metaDeliveryIssues(nil) != nil || metaAdReviewReasons(nil) != nil {
		t.Fatal("none must stay nil")
	}
}

// metaReviewMonitorDispatcher answers the Meta account monitor reads for tlf's campaign 111 on
// act_777, and the ad review read with one disapproved and one with-issues ad of 111.
func metaReviewMonitorDispatcher(t *testing.T) (*MetaDispatcher, *atomic.Int32) {
	t.Helper()
	var adsCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/campaigns"):
			_, _ = w.Write([]byte(`{"data":[{"id":"111","name":"tlf","status":"ACTIVE","effective_status":"WITH_ISSUES","daily_budget":"1000"}],"paging":{}}`))
		case strings.HasSuffix(r.URL.Path, "/insights"):
			_, _ = w.Write([]byte(`{"data":[{"campaign_id":"111","impressions":"10","clicks":"1","spend":"5"}],"paging":{}}`))
		case strings.HasSuffix(r.URL.Path, "/act_777/ads"):
			adsCalls.Add(1)
			_, _ = w.Write([]byte(`{"data":[` +
				`{"id":"901","campaign_id":"111","account_id":"777","effective_status":"DISAPPROVED","ad_review_feedback":{"global":{"Alcohol":"No alcohol"}}},` +
				`{"id":"902","campaign_id":"111","account_id":"777","effective_status":"WITH_ISSUES","issues_info":[{"error_summary":"Payment issue"}]}` +
				`],"paging":{}}`))
		default: // the account currency read
			_, _ = w.Write([]byte(`{"currency":"USD","id":"act_777"}`))
		}
	}))
	t.Cleanup(srv.Close)
	reader := &scopedConnReader{rows: map[string]*model.Connection{model.SystemProjectID: systemMetaConnFor("act_777")}}
	return NewMetaDispatcher(reader, identityEncryptor{}, meta.WithBaseURL(srv.URL)), &adsCalls
}

// End to end through the dispatcher and orchestrator against a fake Graph API: the campaign's
// effective_status always rides the monitor; the ad review fields only with the flag on.
func TestMeta_AccountMonitor_AdReview(t *testing.T) {
	t.Run("flag on", func(t *testing.T) {
		t.Setenv(constants.EnvMetaMonitorAdReviewEnabled, "true")
		d, adsCalls := metaReviewMonitorDispatcher(t)
		read, err := metaMonitorOrchestrator(d, tlfMetaScope).ReadAccountCampaignMetrics(context.Background(), "tlf", model.ProviderMetaAds, "act_777", 30)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if len(read.Rows) != 1 {
			t.Fatalf("rows = %+v", read.Rows)
		}
		m := read.Rows[0]
		if m.Status != "ACTIVE" || m.EffectiveStatus != "WITH_ISSUES" || adsCalls.Load() != 1 ||
			m.AdsRejected == nil || *m.AdsRejected != 1 || *m.AdsPendingReview != 0 || *m.AdsWithIssues != 1 ||
			!reflect.DeepEqual(m.AdRejectionReasons, []string{"Alcohol"}) || !reflect.DeepEqual(m.AdIssueSummaries, []string{"Payment issue"}) {
			t.Fatalf("row = %+v (ads calls %d)", m, adsCalls.Load())
		}
	})
	t.Run("flag off", func(t *testing.T) {
		t.Setenv(constants.EnvMetaMonitorAdReviewEnabled, "")
		d, adsCalls := metaReviewMonitorDispatcher(t)
		read, err := metaMonitorOrchestrator(d, tlfMetaScope).ReadAccountCampaignMetrics(context.Background(), "tlf", model.ProviderMetaAds, "act_777", 30)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		m := read.Rows[0]
		if adsCalls.Load() != 0 || m.AdsRejected != nil || m.AdsWithIssues != nil || m.EffectiveStatus != "WITH_ISSUES" {
			t.Fatalf("row = %+v (ads calls %d)", m, adsCalls.Load())
		}
	})
}

// The ads read carries each ad's review reasons, issues and rankings (Meta brief E4, E5) into the
// domain model.
func TestMeta_ReadMetaAds_ReviewIssuesAndRankings(t *testing.T) {
	routes := adReadRoutes()
	routes["GET /888/ads"] = settingsRoute{status: 200, body: `{"data":[` +
		`{"id":"901","name":"Image A","status":"ACTIVE","effective_status":"DISAPPROVED","ad_review_feedback":{"global":{"Alcohol":"No alcohol"}},"issues_info":[{"error_code":5,"error_summary":"Disapproved","error_type":"HARD_ERROR"}],"adset_id":"888","campaign_id":"555","account_id":"777"}` +
		`],"paging":{}}`}
	routes["GET /act_777/insights"] = settingsRoute{status: 200, body: `{"data":[` +
		`{"ad_id":"901","adset_id":"888","campaign_id":"555","account_currency":"USD","impressions":"1000","quality_ranking":"ABOVE_AVERAGE","engagement_rate_ranking":"AVERAGE","conversion_rate_ranking":"BELOW_AVERAGE_20"}` +
		`],"paging":{}}`}
	d, _ := adSetDispatcher(t, routes)
	got, err := d.ReadMetaAds(context.Background(), "proj", model.ProviderMetaAds, adSetRow(), "888", model.MetricsWindowLast7Days)
	if err != nil {
		t.Fatalf("ReadMetaAds: %v", err)
	}
	a := got.Ads[0]
	if !reflect.DeepEqual(a.ReviewReasons, []model.MetaAdReviewReason{{Scope: "global", Key: "Alcohol", Description: "No alcohol"}}) ||
		len(a.Issues) != 1 || *a.Issues[0].Code != 5 || a.Issues[0].Type != "HARD_ERROR" {
		t.Fatalf("review/issues = %+v / %+v", a.ReviewReasons, a.Issues)
	}
	if derefOr(a.QualityRanking) != "ABOVE_AVERAGE" || derefOr(a.EngagementRateRanking) != "AVERAGE" || derefOr(a.ConversionRateRanking) != "BELOW_AVERAGE_20" {
		t.Fatalf("rankings = %v %v %v", a.QualityRanking, a.EngagementRateRanking, a.ConversionRateRanking)
	}
}

// The ad-set read carries each ad set's issues (Meta brief E4) and learning phase (#993) into the domain model.
func TestMeta_ReadMetaAdSets_Issues(t *testing.T) {
	routes := adSetReadRoutes()
	routes["GET /555/adsets"] = settingsRoute{status: 200, body: `{"data":[` +
		`{"id":"888","name":"Leads US","status":"ACTIVE","effective_status":"WITH_ISSUES","issues_info":[{"error_summary":"Budget too low","error_type":"SOFT_ERROR","level":"AD_SET"}],"learning_stage_info":{"status":"FAIL","conversions":7},"daily_budget":"5000","campaign_id":"555","account_id":"777"}` +
		`],"paging":{}}`}
	d, _ := adSetDispatcher(t, routes)
	got, err := d.ReadMetaAdSets(context.Background(), "proj", model.ProviderMetaAds, adSetRow(), model.MetricsWindowLast7Days)
	if err != nil {
		t.Fatalf("ReadMetaAdSets: %v", err)
	}
	if is := got.AdSets[0].Issues; len(is) != 1 || is[0].Summary != "Budget too low" || is[0].Type != "SOFT_ERROR" || is[0].Level != "AD_SET" {
		t.Fatalf("issues = %+v", is)
	}
	if lp := got.AdSets[0].Learning; lp == nil || lp.Status != "FAIL" || lp.Conversions == nil || *lp.Conversions != 7 {
		t.Fatalf("learning phase = %+v", lp)
	}
}
