// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

// TestDecodeReviewFeedback: global first, then placements by name, each sorted by key; free text is
// stripped of control characters and bounded; a shape other than documented is nil.
func TestDecodeReviewFeedback(t *testing.T) {
	long := strings.Repeat("é", maxReviewTextBytes) // 2 bytes per rune: the cut must land on a rune
	tests := []struct {
		name string
		raw  string
		want []AdReviewReason
	}{
		{"absent", ``, nil},
		{"null", `null`, nil},
		{"not an object", `"x"`, nil},
		{"global and placements", `{"global":{"Zeta":"z text","Alpha":"a\u0007 text\n"},"placement_specific":{"instagram":{"Ig":"ig text"},"Bad Name":{"X":"y"},"facebook":{"Fb":"fb text"}}}`,
			[]AdReviewReason{
				{Scope: "global", Key: "Alpha", Description: "a text"},
				{Scope: "global", Key: "Zeta", Description: "z text"},
				{Scope: "facebook", Key: "Fb", Description: "fb text"},
				{Scope: "instagram", Key: "Ig", Description: "ig text"},
			}},
		{"non-string description kept with no text", `{"global":{"Key":5}}`, []AdReviewReason{{Scope: "global", Key: "Key"}}},
		{"blank key dropped", `{"global":{"  ":"x","K":"v"}}`, []AdReviewReason{{Scope: "global", Key: "K", Description: "v"}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := decodeReviewFeedback(json.RawMessage(tc.raw)); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
	t.Run("bounded", func(t *testing.T) {
		m := map[string]string{}
		for i := 0; i < MaxAdReviewReasons+5; i++ {
			m[string(rune('A'+i))] = long
		}
		raw, _ := json.Marshal(map[string]any{"global": m})
		got := decodeReviewFeedback(raw)
		if len(got) != MaxAdReviewReasons {
			t.Fatalf("len = %d, want %d", len(got), MaxAdReviewReasons)
		}
		if d := got[0].Description; len(d) > maxReviewTextBytes || !strings.HasPrefix(long, d) || d == "" {
			t.Fatalf("description not cut on a rune boundary within the bound: %d bytes", len(d))
		}
	})
}

// TestDecodeIssues: documented fields kept, a wrong type drops that field only, an empty entry is
// dropped, error_type kept only as an enum token.
func TestDecodeIssues(t *testing.T) {
	code := int64(1815869)
	got := decodeIssues(json.RawMessage(`[
		{"error_code":1815869,"error_summary":"Payment issue","error_message":"Pay\u0000 now","error_type":"HARD_ERROR","level":"AD"},
		{"error_code":"x","error_summary":7,"error_message":"only message","error_type":"hard error"},
		{"level":"AD"}
	]`))
	want := []DeliveryIssue{
		{Code: &code, Summary: "Payment issue", Message: "Pay now", Type: "HARD_ERROR", Level: "AD"},
		{Message: "only message"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	for _, raw := range []string{``, `null`, `{}`, `"x"`} {
		if got := decodeIssues(json.RawMessage(raw)); got != nil {
			t.Errorf("%q: got %+v, want nil", raw, got)
		}
	}
}

func TestEnumToken(t *testing.T) {
	for raw, want := range map[string]string{`"ABOVE_AVERAGE"`: "ABOVE_AVERAGE", `"BELOW_AVERAGE_35"`: "BELOW_AVERAGE_35"} {
		if got := enumToken(json.RawMessage(raw)); got == nil || *got != want {
			t.Errorf("%s: got %v", raw, got)
		}
	}
	for _, raw := range []string{``, `null`, `5`, `"above average"`, `""`} {
		if got := enumToken(json.RawMessage(raw)); got != nil {
			t.Errorf("%q: got %q, want nil", raw, *got)
		}
	}
}

const adReviewKey = "GET /act_777/ads"

func reviewRow(id, campaign, account, status, extra string) string {
	return `{"id":"` + id + `","campaign_id":"` + campaign + `","account_id":"` + account + `","effective_status":"` + status + `"` + extra + `}`
}

// TestReadAdReview_CountsPerCampaign: one filtered request per page, counts per campaign, the
// distinct reasons and issue summaries sorted.
func TestReadAdReview_CountsPerCampaign(t *testing.T) {
	s := newAdSetServer(t, map[string][]adSetReply{adReviewKey: {
		{200, page("c1",
			reviewRow("901", "555", "777", "DISAPPROVED", `,"ad_review_feedback":{"global":{"Misleading claims":"x"}}`),
			reviewRow("902", "555", "act_777", "DISAPPROVED", `,"ad_review_feedback":{"global":{"Alcohol":"y","Misleading claims":"x"}}`),
		)},
		{200, page("",
			reviewRow("903", "555", "777", "PENDING_REVIEW", ``),
			reviewRow("904", "556", "777", "WITH_ISSUES", `,"issues_info":[{"error_summary":"Payment issue"},{"error_message":"No summary"}]`),
		)},
	}})
	got, err := s.client().ReadAdReview(context.Background(), "act_777")
	if err != nil {
		t.Fatalf("ReadAdReview: %v", err)
	}
	want := map[string]AdReview{
		"555": {Disapproved: 2, PendingReview: 1, RejectionReasons: []string{"Alcohol", "Misleading claims"}},
		"556": {WithIssues: 1, IssueSummaries: []string{"No summary", "Payment issue"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	calls := s.calls()
	if len(calls) != 2 {
		t.Fatalf("want 2 pages, got %+v", calls)
	}
	first, _ := url.QueryUnescape(calls[0].uri)
	for _, w := range []string{"fields=" + adReviewFields, `effective_status=["DISAPPROVED","PENDING_REVIEW","WITH_ISSUES"]`, "limit=500"} {
		if !strings.Contains(first, w) {
			t.Errorf("request %q lacks %q", first, w)
		}
	}
	if !strings.Contains(calls[1].uri, "after=c1") || strings.Contains(calls[1].uri, "access_token") {
		t.Errorf("second page = %q", calls[1].uri)
	}
	for _, c := range calls {
		if c.method != http.MethodGet {
			t.Fatalf("a read issued %s", c.method)
		}
	}
}

// TestReadAdReview_CaseDistinctReasons: Meta's reason keys are free-text map keys, so two that
// differ only in letter case are two reasons, not a duplicate that fails the read.
func TestReadAdReview_CaseDistinctReasons(t *testing.T) {
	s := newAdSetServer(t, map[string][]adSetReply{adReviewKey: ok(page("",
		reviewRow("901", "555", "777", "DISAPPROVED", `,"ad_review_feedback":{"global":{"Alcohol":"a","alcohol":"b"},"placement_specific":{"facebook":{"X":"1"},"instagram":{"x":"2"}}}`),
	))})
	got, err := s.client().ReadAdReview(context.Background(), "act_777")
	if err != nil {
		t.Fatalf("ReadAdReview: %v", err)
	}
	if want := []string{"Alcohol", "X", "alcohol", "x"}; !reflect.DeepEqual(got["555"].RejectionReasons, want) {
		t.Fatalf("reasons = %v, want %v", got["555"].RejectionReasons, want)
	}
}

// TestReadAdReview_FailsClosed: anything that would make a count untrustworthy fails the read.
func TestReadAdReview_FailsClosed(t *testing.T) {
	tests := map[string]string{
		"another account":                         page("", reviewRow("901", "555", "778", "DISAPPROVED", ``)),
		"outside the filter":                      page("", reviewRow("901", "555", "777", "ACTIVE", ``)),
		"no effective_status":                     page("", `{"id":"901","campaign_id":"555","account_id":"777"}`),
		"no campaign id":                          page("", reviewRow("901", "", "777", "DISAPPROVED", ``)),
		"repeated ad":                             page("", reviewRow("901", "555", "777", "DISAPPROVED", ``), reviewRow("901", "555", "777", "DISAPPROVED", ``)),
		"no data":                                 `{}`,
		"more but no cursor":                      `{"data":[],"paging":{"next":"https://x"}}`,
		"duplicate key (json)":                    `{"data":[],"data":[]}`,
		"repeated reason key":                     page("", reviewRow("901", "555", "777", "DISAPPROVED", `,"ad_review_feedback":{"global":{"Alcohol":"a","Alcohol":"b"}}`)),
		"row field in two cases":                  page("", reviewRow("901", "555", "777", "DISAPPROVED", `,"Campaign_ID":"556"`)),
		"field in two cases beside a huge number": page("", reviewRow("901", "555", "777", "DISAPPROVED", `,"issues_info":1e400,"Campaign_ID":"556"`)),
	}
	for name, body := range tests {
		t.Run(name, func(t *testing.T) {
			s := newAdSetServer(t, map[string][]adSetReply{adReviewKey: ok(body)})
			if got, err := s.client().ReadAdReview(context.Background(), "act_777"); err == nil {
				t.Fatalf("want an error, got %+v", got)
			}
		})
	}
	t.Run("page cap", func(t *testing.T) {
		replies := make([]adSetReply, 0, adReviewMaxPages)
		for i := 0; i < adReviewMaxPages; i++ {
			replies = append(replies, adSetReply{200, page("c" + string(rune('a'+i)))})
		}
		s := newAdSetServer(t, map[string][]adSetReply{adReviewKey: replies})
		if _, err := s.client().ReadAdReview(context.Background(), "act_777"); err == nil {
			t.Fatal("want an error past the page cap")
		}
	})
	t.Run("invalid account makes no request", func(t *testing.T) {
		s := newAdSetServer(t, nil)
		if _, err := s.client().ReadAdReview(context.Background(), "777x"); err == nil || len(s.calls()) != 0 {
			t.Fatalf("err = %v, calls = %d", err, len(s.calls()))
		}
	})
}

// TestListAdSetAds_ReviewIssuesAndRankings: the ads read carries each ad's review reasons (two
// differing only in case are two reasons), issues and rankings; a malformed value is dropped
// without failing the read.
func TestListAdSetAds_ReviewIssuesAndRankings(t *testing.T) {
	s := newAdSetServer(t, map[string][]adSetReply{
		adListKey: ok(page("",
			adRow("901", "888", "555", "777", `,"effective_status":"DISAPPROVED","ad_review_feedback":{"global":{"Alcohol":"No alcohol ads","alcohol":"Case-distinct reason"}},"issues_info":[{"error_summary":"Ad disapproved","error_type":"HARD_ERROR"}]`),
			adRow("902", "888", "555", "777", `,"effective_status":"ACTIVE","ad_review_feedback":"garbage","issues_info":{"x":1}`),
		)),
		adSetAcctKey: ok(`{"currency":"USD","id":"act_777"}`),
		adSetInsKey: ok(page("",
			adInsRow("901", "888", "555", `,"impressions":"10","quality_ranking":"BELOW_AVERAGE_10","engagement_rate_ranking":"AVERAGE","conversion_rate_ranking":"UNKNOWN"`),
			adInsRow("902", "888", "555", `,"impressions":"900","quality_ranking":"above average","engagement_rate_ranking":null`),
			adInsRow("903", "888", "555", `,"impressions":"5","quality_ranking":"ABOVE_AVERAGE"`),
		)),
	})
	got, err := s.client().ListAdSetAds(context.Background(), "888", "555", "act_777", WindowLast7Days)
	if err != nil {
		t.Fatalf("ListAdSetAds: %v", err)
	}
	// The literal field names, not the constants, so dropping one from a constant fails here.
	for key, want := range map[string][]string{
		adListKey:   {"effective_status", "ad_review_feedback", "issues_info"},
		adSetInsKey: {"quality_ranking", "engagement_rate_ranking", "conversion_rate_ranking"},
	} {
		if !requestedFields(t, s.calls(), key, want) {
			t.Errorf("%s request lacks one of %v: %+v", key, want, s.calls())
		}
	}
	a, b, c := got.Ads[0], got.Ads[1], got.Ads[2]
	if !reflect.DeepEqual(a.ReviewReasons, []AdReviewReason{{Scope: "global", Key: "Alcohol", Description: "No alcohol ads"}, {Scope: "global", Key: "alcohol", Description: "Case-distinct reason"}}) ||
		len(a.Issues) != 1 || a.Issues[0].Summary != "Ad disapproved" || a.Issues[0].Type != "HARD_ERROR" {
		t.Errorf("901 review/issues = %+v / %+v", a.ReviewReasons, a.Issues)
	}
	if a.QualityRanking == nil || *a.QualityRanking != "BELOW_AVERAGE_10" || *a.EngagementRateRanking != "AVERAGE" || *a.ConversionRateRanking != "UNKNOWN" {
		t.Errorf("901 rankings = %v %v %v", a.QualityRanking, a.EngagementRateRanking, a.ConversionRateRanking)
	}
	if b.ReviewReasons != nil || b.Issues != nil || b.QualityRanking != nil || b.EngagementRateRanking != nil || b.Impressions != 900 {
		t.Errorf("902 = %+v", b)
	}
	if c.Listed || c.QualityRanking == nil || *c.QualityRanking != "ABOVE_AVERAGE" {
		t.Errorf("unlisted 903 = %+v", c)
	}
}

// TestListCampaignAdSets_Issues: the ad-set read carries issues_info.
func TestListCampaignAdSets_Issues(t *testing.T) {
	if !strings.Contains(adSetListFields, "issues_info") {
		t.Fatalf("adSetListFields = %q", adSetListFields)
	}
	as, err := decodeListedAdSet(json.RawMessage(adSetRow("888", "555", "777", `,"issues_info":[{"error_code":2490468,"error_summary":"Ad set budget too low","error_type":"SOFT_ERROR","level":"AD_SET"}]`)), "555", "act_777")
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(as.Issues) != 1 || as.Issues[0].Summary != "Ad set budget too low" || *as.Issues[0].Code != 2490468 || as.Issues[0].Level != "AD_SET" {
		t.Fatalf("issues = %+v", as.Issues)
	}
	as, err = decodeListedAdSet(json.RawMessage(adSetRow("888", "555", "777", `,"issues_info":"bad"`)), "555", "act_777")
	if err != nil || as.Issues != nil {
		t.Fatalf("a malformed issues_info must be dropped, not fail: %v %+v", err, as.Issues)
	}
}

// The ad-set read carries learning_stage_info (#993); an unreadable value never fails it.
func TestListCampaignAdSets_LearningPhase(t *testing.T) {
	if !strings.Contains(adSetListFields, "learning_stage_info") {
		t.Fatalf("adSetListFields = %q", adSetListFields)
	}
	for raw, want := range map[string]string{
		`{"status":"LEARNING","conversions":12,"last_sig_edit_ts":1790000000}`: "LEARNING 12",
		`{"status":"FAIL","conversions":0}`:                                    "FAIL 0",
		`{"status":"SUCCESS","conversions":0}`:                                 "SUCCESS -",
		`{"status":"LEARNING"}`:                                                "LEARNING -",
		`{"status":"LEARNING","conversions":-1}`:                               "LEARNING -",
		`{"status":"LEARNING","conversions":1.5}`:                              "LEARNING -",
		`{"conversions":12}`:                                                   "none",
		`{"status":"not a token"}`:                                             "none",
		`null`:                                                                 "none",
		`"bad"`:                                                                "none",
	} {
		as, err := decodeListedAdSet(json.RawMessage(adSetRow("888", "555", "777", `,"learning_stage_info":`+raw)), "555", "act_777")
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		got := "none"
		if as.Learning != nil {
			got = as.Learning.Status + " -"
			if as.Learning.Conversions != nil {
				got = fmt.Sprintf("%s %d", as.Learning.Status, *as.Learning.Conversions)
			}
		}
		if got != want {
			t.Errorf("%s = %q, want %q", raw, got, want)
		}
	}
}

func TestCampaignEffectiveStatus(t *testing.T) {
	if got := campaignEffectiveStatus(json.RawMessage(`"WITH_ISSUES"`)); got != "WITH_ISSUES" {
		t.Errorf("got %q", got)
	}
	for _, raw := range []string{``, `null`, `1`, `"with issues"`} {
		if got := campaignEffectiveStatus(json.RawMessage(raw)); got != "" {
			t.Errorf("%q: got %q", raw, got)
		}
	}
}

// TestListAccountCampaigns_ReadsEffectiveStatus: the monitor's campaign list asks for
// effective_status and carries it beside the configured status (Meta brief E4).
func TestListAccountCampaigns_ReadsEffectiveStatus(t *testing.T) {
	list := `{"data":[{"id":"111","name":"Campaign One","status":"ACTIVE","effective_status":"WITH_ISSUES","daily_budget":"1000","lifetime_budget":"","start_time":"2026-01-01T00:00:00-0800","stop_time":""}],"paging":{}}`
	srv, rec := monitorPageResponses(t, []string{list}, []string{insightsPage("111", 1000, 50, false)})
	rows, err := newMonitorClient(srv).ListAccountCampaigns(context.Background(), "act_123", 30)
	if err != nil {
		t.Fatalf("ListAccountCampaigns: %v", err)
	}
	if len(rows) != 1 || rows[0].Status != StatusActive || rows[0].EffectiveStatus != "WITH_ISSUES" {
		t.Fatalf("rows = %+v", rows)
	}
	var asked bool
	for _, u := range rec.all() {
		if strings.Contains(u, "/campaigns") && strings.Contains(u, "effective_status") {
			asked = true
		}
	}
	if !asked {
		t.Fatalf("the campaign list did not ask for effective_status: %v", rec.all())
	}
}

// requestedFields reports whether a recorded request for key ("METHOD /path") asked for every
// field in want, read from its parsed `fields` query value.
func requestedFields(t *testing.T, calls []adSetCall, key string, want []string) bool {
	t.Helper()
	for _, c := range calls {
		u, err := url.Parse(c.uri)
		if err != nil || c.method+" "+u.Path != key {
			continue
		}
		have := map[string]bool{}
		for _, f := range strings.Split(u.Query().Get("fields"), ",") {
			have[f] = true
		}
		all := true
		for _, w := range want {
			all = all && have[w]
		}
		if all {
			return true
		}
	}
	return false
}
