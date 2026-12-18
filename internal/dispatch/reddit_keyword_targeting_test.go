// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// redditTargetingAdGroup is an ad group of campaign t3_c whose targeting carries the dimensions
// the create path sets, plus keywords.
//
// It also carries the shapes the whole-object rewrite must not disturb: an integer beyond float64
// and int64 precision, a decimal with a trailing zero, an explicit null, a nested object and an
// unknown member holding HTML-significant characters.
func redditTargetingBody(keywords string) string {
	return `{"data":{"id":"t5_ag","ad_account_id":"t2_acct","campaign_id":"t3_c","targeting":` + redditTargetingObject(keywords) + `}}`
}

func redditTargetingObject(keywords string) string {
	return `{"geolocations":["US"],"locations":["FEED","COMMENTS_PAGE"],"platforms":["ALL"],"expand_targeting":true,"communities":["kubernetes"],` +
		`"bid_cap":12345678901234567890,"ratio":1.10,"interests":null,"geo":{"include":[{"id":"US-CA","n":1}]},"x_unknown":"a<b&c",` +
		`"keywords":` + keywords + `}`
}

func compactRaw(t *testing.T, raw []byte) string {
	t.Helper()
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		t.Fatalf("compact %s: %v", raw, err)
	}
	return buf.String()
}

type kwtReply struct {
	status int
	body   string
}

// redditKWTStub answers GETs from a queue (the last entry repeats) and every PATCH with patch.
type redditKWTStub struct {
	d     *RedditDispatcher
	mu    sync.Mutex
	gets  []kwtReply
	patch kwtReply
	seen  []budgetRequest
}

func newRedditKWTStub(t *testing.T, patch kwtReply, gets ...kwtReply) *redditKWTStub {
	t.Helper()
	s := &redditKWTStub{gets: gets, patch: patch}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.seen = append(s.seen, budgetRequest{Method: r.Method, Path: r.URL.Path, Body: string(body)})
		reply := s.patch
		if r.Method == http.MethodGet {
			reply = s.gets[0]
			if len(s.gets) > 1 {
				s.gets = s.gets[1:]
			}
		}
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(reply.status)
		_, _ = io.WriteString(w, reply.body)
	}))
	t.Cleanup(api.Close)
	tok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600})
	}))
	t.Cleanup(tok.Close)
	s.d = NewRedditDispatcher(
		fakeConnReader{conn: activeRedditConn(goodRedditCreds)}, identityEncryptor{},
		reddit.WithBaseURL(api.URL+"/api/v3"), reddit.WithTokenURL(tok.URL),
		reddit.WithNowFunc(func() time.Time { return time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC) }),
	)
	return s
}

func (s *redditKWTStub) patches() []budgetRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []budgetRequest
	for _, r := range s.seen {
		if r.Method == http.MethodPatch {
			out = append(out, r)
		}
	}
	return out
}

func (s *redditKWTStub) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.seen)
}

// readRevision reads the targeting once through the dispatcher, for the revision a caller holds.
func readRedditRevision(t *testing.T, keywords string) string {
	t.Helper()
	s := newRedditKWTStub(t, kwtReply{http.StatusOK, `{}`}, kwtReply{http.StatusOK, redditTargetingBody(keywords)})
	kt, err := s.d.ReadKeywordTargeting(context.Background(), "proj", model.ProviderRedditAds, redditBudgetCampaign())
	if err != nil {
		t.Fatalf("ReadKeywordTargeting: %v", err)
	}
	return kt.Revision
}

func removeReddit(s *redditKWTStub, c *model.Campaign, rev string, keywords ...string) ([]model.KeywordTargetingOutcome, error) {
	rm := make([]model.KeywordTargetingRemoval, 0, len(keywords))
	for _, k := range keywords {
		rm = append(rm, model.KeywordTargetingRemoval{Keyword: k})
	}
	return s.d.RemoveKeywordTargeting(context.Background(), "proj", model.ProviderRedditAds, c, rm, rev)
}

func TestReddit_ReadKeywordTargeting_ReportsTheAdGroupsKeywordsAndRevision(t *testing.T) {
	s := newRedditKWTStub(t, kwtReply{http.StatusOK, `{}`}, kwtReply{http.StatusOK, redditTargetingBody(`["kubernetes","cloud native"]`)})
	kt, err := s.d.ReadKeywordTargeting(context.Background(), "proj", model.ProviderRedditAds, redditBudgetCampaign())
	if err != nil {
		t.Fatalf("ReadKeywordTargeting: %v", err)
	}
	if kt.EntityID != "t5_ag" || len(kt.Keywords) != 2 || kt.Keywords[0].Keyword != "kubernetes" || kt.Keywords[1].Keyword != "cloud native" {
		t.Fatalf("unexpected targeting: %+v", kt)
	}
	if kt.Keywords[0].CriterionID != "" || kt.Keywords[0].MatchType != "" {
		t.Errorf("a Reddit keyword has no id or match type: %+v", kt.Keywords[0])
	}
	if !strings.HasPrefix(kt.Revision, "sha256:") {
		t.Errorf("revision = %q", kt.Revision)
	}
	if len(s.patches()) != 0 {
		t.Fatal("a read must not write")
	}
}

func TestReddit_ReadKeywordTargeting_RefusesWhatItCannotProve(t *testing.T) {
	cases := []struct {
		name string
		get  kwtReply
	}{
		{"ad group of another campaign", kwtReply{http.StatusOK, `{"data":{"id":"t5_ag","ad_account_id":"t2_acct","campaign_id":"t3_other","targeting":{"keywords":["a"]}}}`}},
		{"campaign not reported", kwtReply{http.StatusOK, `{"data":{"id":"t5_ag","ad_account_id":"t2_acct","targeting":{"keywords":["a"]}}}`}},
		{"ad group gone", kwtReply{http.StatusNotFound, `{}`}},
		{"no targeting", kwtReply{http.StatusOK, `{"data":{"id":"t5_ag","ad_account_id":"t2_acct","campaign_id":"t3_c"}}`}},
		{"keywords not a string list", kwtReply{http.StatusOK, `{"data":{"id":"t5_ag","ad_account_id":"t2_acct","campaign_id":"t3_c","targeting":{"keywords":[1,2]}}}`}},
		// cs#800: the read is top-level, so an ad group under another account is refused like one
		// of another campaign.
		{"ad group under another account", kwtReply{http.StatusOK, `{"data":{"id":"t5_ag","ad_account_id":"t2_other","campaign_id":"t3_c","targeting":{"keywords":["a"]}}}`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newRedditKWTStub(t, kwtReply{http.StatusOK, `{}`}, tc.get)
			_, err := s.d.ReadKeywordTargeting(context.Background(), "proj", model.ProviderRedditAds, redditBudgetCampaign())
			if !errors.Is(err, domain.ErrKeywordTargetingUnaddressable) {
				t.Fatalf("want ErrKeywordTargetingUnaddressable, got %v", err)
			}
		})
	}
	t.Run("no recorded ad group never reaches Reddit", func(t *testing.T) {
		s := newRedditKWTStub(t, kwtReply{http.StatusOK, `{}`}, kwtReply{http.StatusOK, redditTargetingBody(`["a"]`)})
		c := redditBudgetCampaign()
		c.Result = json.RawMessage(`{"accountId":"t2_acct"}`)
		_, err := s.d.ReadKeywordTargeting(context.Background(), "proj", model.ProviderRedditAds, c)
		if !errors.Is(err, domain.ErrKeywordTargetingUnaddressable) || s.count() != 0 {
			t.Fatalf("want a refusal with zero requests, got %v after %d", err, s.count())
		}
	})
}

func TestReddit_RemoveKeywordTargeting_OffByDefault(t *testing.T) {
	t.Setenv(constants.EnvRedditKeywordTargetingWritesEnabled, "TRUE")
	s := newRedditKWTStub(t, kwtReply{http.StatusOK, `{}`}, kwtReply{http.StatusOK, redditTargetingBody(`["a","b"]`)})
	_, err := removeReddit(s, redditBudgetCampaign(), "sha256:x", "a")
	if !errors.Is(err, domain.ErrKeywordTargetingUnsupported) || s.count() != 0 {
		t.Fatalf("anything but exactly \"true\" must refuse with zero requests, got %v after %d", err, s.count())
	}
}

func TestReddit_RemoveKeywordTargeting_WritesBackEveryOtherDimensionThenConfirms(t *testing.T) {
	t.Setenv(constants.EnvRedditKeywordTargetingWritesEnabled, "true")
	rev := readRedditRevision(t, `["kubernetes","cloud native","ebpf"]`)
	s := newRedditKWTStub(t, kwtReply{http.StatusOK, `{"data":{"id":"t5_ag"}}`},
		kwtReply{http.StatusOK, redditTargetingBody(`["kubernetes","cloud native","ebpf"]`)},
		kwtReply{http.StatusOK, redditTargetingBody(`["cloud native"]`)},
	)
	out, err := removeReddit(s, redditBudgetCampaign(), rev, "kubernetes", "ebpf")
	if err != nil {
		t.Fatalf("RemoveKeywordTargeting: %v", err)
	}
	if len(out) != 2 || out[0].Keyword != "kubernetes" || out[1].Keyword != "ebpf" ||
		out[0].Outcome != model.KeywordOutcomeApplied || out[1].Outcome != model.KeywordOutcomeApplied {
		t.Fatalf("outcomes = %+v", out)
	}
	p := s.patches()
	if len(p) != 1 || p[0].Path != redditBidAdGroupPath {
		t.Fatalf("want one PATCH of the ad group, got %+v", p)
	}
	var sent struct {
		Data struct {
			Targeting map[string]json.RawMessage `json:"targeting"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(p[0].Body), &sent); err != nil {
		t.Fatalf("PATCH body: %v", err)
	}
	tg := sent.Data.Targeting
	if string(tg["keywords"]) != `["cloud native"]` {
		t.Errorf("keywords sent = %s", tg["keywords"])
	}
	// Every other member goes back exactly as read — the write replaces the whole object.
	// Compared after json.Compact: semantically equal, number spellings and string bytes kept.
	var read map[string]json.RawMessage
	if err := json.Unmarshal([]byte(redditTargetingObject(`["kubernetes","cloud native","ebpf"]`)), &read); err != nil {
		t.Fatal(err)
	}
	for k, v := range read {
		if k == "keywords" {
			continue
		}
		got, ok := tg[k]
		if !ok {
			t.Errorf("member %s was read but not sent", k)
			continue
		}
		if g, w := compactRaw(t, got), compactRaw(t, v); g != w {
			t.Errorf("%s sent = %s, read %s", k, g, w)
		}
	}
	if string(tg["interests"]) != "null" {
		t.Errorf("a null member must stay null, sent %s", tg["interests"])
	}
	if _, ok := tg["excluded_keywords"]; ok {
		t.Error("a member absent when read must stay absent")
	}
	if len(tg) != len(read) {
		t.Errorf("sent %d targeting members, want the %d read", len(tg), len(read))
	}
}

// The keyword is matched and echoed EXACTLY as sent: no trimming, no case folding.
func TestReddit_RemoveKeywordTargeting_MatchesAndEchoesTheRawKeyword(t *testing.T) {
	t.Setenv(constants.EnvRedditKeywordTargetingWritesEnabled, "true")
	rev := readRedditRevision(t, `["Kubernetes"," ebpf","x"]`)
	s := newRedditKWTStub(t, kwtReply{http.StatusOK, `{"data":{"id":"t5_ag"}}`},
		kwtReply{http.StatusOK, redditTargetingBody(`["Kubernetes"," ebpf","x"]`)},
		kwtReply{http.StatusOK, redditTargetingBody(`["Kubernetes","x"]`)},
	)
	out, err := removeReddit(s, redditBudgetCampaign(), rev, " ebpf")
	if err != nil {
		t.Fatalf("RemoveKeywordTargeting: %v", err)
	}
	if len(out) != 1 || out[0].Keyword != " ebpf" || out[0].Outcome != model.KeywordOutcomeApplied {
		t.Fatalf("outcomes = %+v (the keyword must be echoed unchanged)", out)
	}
	for _, inexact := range []string{"ebpf", "kubernetes"} {
		s := newRedditKWTStub(t, kwtReply{http.StatusOK, `{}`}, kwtReply{http.StatusOK, redditTargetingBody(`["Kubernetes"," ebpf","x"]`)})
		if _, err := removeReddit(s, redditBudgetCampaign(), rev, inexact); !errors.Is(err, domain.ErrKeywordTargetingInvalid) || len(s.patches()) != 0 {
			t.Errorf("%q must not match: %v", inexact, err)
		}
	}
}

func TestReddit_RemoveKeywordTargeting_RefusalsWriteNothing(t *testing.T) {
	t.Setenv(constants.EnvRedditKeywordTargetingWritesEnabled, "true")
	rev := readRedditRevision(t, `["a","b"]`)
	cases := []struct {
		name     string
		campaign *model.Campaign
		rev      string
		keywords []string
		want     error
		zeroReqs bool
	}{
		{"revision missing", redditBudgetCampaign(), "", []string{"a"}, domain.ErrKeywordTargetingInvalid, true},
		{"duplicate keyword", redditBudgetCampaign(), rev, []string{"a", "a"}, domain.ErrKeywordTargetingInvalid, true},
		{"all-whitespace keyword", redditBudgetCampaign(), rev, []string{"  "}, domain.ErrKeywordTargetingInvalid, true},
		{"provenance unknown", &model.Campaign{ID: "camp-1", Platform: model.ProviderRedditAds, PlatformCampaignID: "t3_c",
			Result: json.RawMessage(`{"adGroupId":"t5_ag"}`)}, rev, []string{"a"}, domain.ErrCampaignProvenanceUnknown, true},
		{"targeting changed since read", redditBudgetCampaign(), "sha256:stale", []string{"a"}, domain.ErrKeywordTargetingChanged, false},
		{"keyword not targeted", redditBudgetCampaign(), rev, []string{"c"}, domain.ErrKeywordTargetingInvalid, false},
		{"would remove every keyword", redditBudgetCampaign(), rev, []string{"a", "b"}, domain.ErrKeywordTargetingWouldEmpty, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newRedditKWTStub(t, kwtReply{http.StatusOK, `{}`}, kwtReply{http.StatusOK, redditTargetingBody(`["a","b"]`)})
			_, err := removeReddit(s, tc.campaign, tc.rev, tc.keywords...)
			if !errors.Is(err, tc.want) {
				t.Fatalf("want %v, got %v", tc.want, err)
			}
			if len(s.patches()) != 0 {
				t.Fatal("a refusal issued a PATCH")
			}
			if tc.zeroReqs && s.count() != 0 {
				t.Fatalf("a local refusal reached Reddit (%d requests)", s.count())
			}
		})
	}
}

func TestReddit_RemoveKeywordTargeting_AmbiguityIsUnconfirmed(t *testing.T) {
	t.Setenv(constants.EnvRedditKeywordTargetingWritesEnabled, "true")
	rev := readRedditRevision(t, `["a","b"]`)
	read := kwtReply{http.StatusOK, redditTargetingBody(`["a","b"]`)}
	cases := []struct {
		name  string
		patch kwtReply
		after kwtReply
	}{
		{"5xx on the PATCH", kwtReply{http.StatusBadGateway, `{}`}, read},
		{"re-read shows the keyword still there", kwtReply{http.StatusOK, `{}`}, read},
		{"re-read shows another dimension moved", kwtReply{http.StatusOK, `{}`},
			kwtReply{http.StatusOK, `{"data":{"id":"t5_ag","ad_account_id":"t2_acct","campaign_id":"t3_c","targeting":{"geolocations":["GB"],"keywords":["b"]}}}`}},
		{"echo with another keyword list", kwtReply{http.StatusOK, `{"data":{"id":"t5_ag","ad_account_id":"t2_acct","targeting":{"keywords":["a"]}}}`}, read},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newRedditKWTStub(t, tc.patch, read, tc.after)
			_, err := removeReddit(s, redditBudgetCampaign(), rev, "a")
			var u interface{ Unconfirmed() bool }
			if !errors.As(err, &u) || !u.Unconfirmed() {
				t.Fatalf("want UNCONFIRMED, got %T: %v", err, err)
			}
		})
	}
	t.Run("a definite 400 is not unconfirmed", func(t *testing.T) {
		s := newRedditKWTStub(t, kwtReply{http.StatusBadRequest, `{"error":{}}`}, read)
		_, err := removeReddit(s, redditBudgetCampaign(), rev, "a")
		var u interface{ Unconfirmed() bool }
		if err == nil || errors.As(err, &u) {
			t.Fatalf("want a definite failure, got %T: %v", err, err)
		}
	})
}

// A targeting read identityjson refuses is a definite read failure, and the removal issues NO
// PATCH. Each body's last-wins reading is the clean targeting the caller's revision was read
// from, so without the guard ownership and the revision would both pass and the write-back would
// PATCH a targeting the bytes never unambiguously said.
func TestReddit_RemoveKeywordTargeting_UntrustworthyReadWritesNothing(t *testing.T) {
	t.Setenv(constants.EnvRedditKeywordTargetingWritesEnabled, "true")
	rev := readRedditRevision(t, `["a","b"]`)
	clean := redditTargetingBody(`["a","b"]`)
	for name, body := range map[string]string{
		"duplicate keywords inside targeting": strings.Replace(clean, `"keywords":`, `"keywords":["z"],"keywords":`, 1),
		"duplicate data-level campaign_id":    strings.Replace(clean, `"campaign_id":"t3_c"`, `"campaign_id":"t3_other","campaign_id":"t3_c"`, 1),
		"duplicate data-level id":             strings.Replace(clean, `"id":"t5_ag"`, `"id":"t5_other","id":"t5_ag"`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			s := newRedditKWTStub(t, kwtReply{http.StatusOK, `{"data":{"id":"t5_ag","ad_account_id":"t2_acct","targeting":{"keywords":["b"]}}}`}, kwtReply{http.StatusOK, body})
			_, err := removeReddit(s, redditBudgetCampaign(), rev, "a")
			if !errors.Is(err, domain.ErrKeywordTargetingUnaddressable) || !errors.Is(err, reddit.ErrTargetingUnreadable) {
				t.Fatalf("want an unreadable-targeting refusal, got %v", err)
			}
			if reddit.IsOutcomeUnconfirmed(err) {
				t.Errorf("a read refusal must be definite: %v", err)
			}
			if n := len(s.patches()); n != 0 {
				t.Fatalf("an untrustworthy read issued %d PATCH(es)", n)
			}
		})
	}
}

// Keyword edits address the keyword ad group of a create that split subreddits and keywords
// (#804), the one ad group of any other create, and nothing when several are recorded and none is
// the keyword one.
func TestRedditTargetingAdGroup_PicksTheKeywordAdGroup(t *testing.T) {
	cases := []struct {
		name   string
		result string
		want   string
	}{
		{"one ad group, written before adGroups existed", `{"adGroupId":"t5_one"}`, "t5_one"},
		{"one recorded ad group", `{"adGroupId":"t5_one","adGroups":[{"id":"t5_one"}]}`, "t5_one"},
		{"subreddit and keyword ad groups", `{"adGroupId":"t5_c","adGroups":[{"id":"t5_c","ad_account_id":"t2_acct","targeting":"communities"},{"id":"t5_k","ad_account_id":"t2_acct","targeting":"keywords"}]}`, "t5_k"},
		{"several with no keyword ad group", `{"adGroupId":"t5_a","adGroups":[{"id":"t5_a"},{"id":"t5_b","targeting":"communities"}]}`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := redditTargetingAdGroup("read", &model.Campaign{PlatformCampaignID: "t3_c", Result: []byte(tc.result)})
			if tc.want == "" {
				if !errors.Is(err, domain.ErrKeywordTargetingUnaddressable) || !errors.Is(err, domain.ErrCampaignSeveralAdGroups) {
					t.Fatalf("want ErrKeywordTargetingUnaddressable, got %q, %v", got, err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}
