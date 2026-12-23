// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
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

const rtuCampaignActive = `{"data":{"id":"t3_c","ad_account_id":"t2_acct","configured_status":"ACTIVE"}}`

// rtuAdGroup is a GET /ad_groups/{id} answer for ad group id under campaign, with targeting obj.
func rtuAdGroup(id, campaign, obj string) string {
	return `{"data":{"id":"` + id + `","ad_account_id":"t2_acct","campaign_id":"` + campaign + `","targeting":` + obj + `}}`
}

// rtuTargeting is an ad group targeting object with the given members, plus members the update
// never touches, which every write must send back byte for byte.
func rtuTargeting(members string) string {
	if members != "" {
		members += ","
	}
	return `{` + members + `"keywords":["ebpf"],"locations":["FEED"],"devices":["DESKTOP"],"x_unknown":"a<b&c"}`
}

// rtuStub is a fake Reddit Ads API routing by path: each GET path answers from its own queue (the
// last entry repeats), each PATCH path with its own reply (default 200 {}).
type rtuStub struct {
	d       *RedditDispatcher
	mu      sync.Mutex
	gets    map[string][]kwtReply
	patchOK map[string]kwtReply
	seen    []budgetRequest
}

func newRTUStub(t *testing.T, gets map[string][]kwtReply, patches map[string]kwtReply) *rtuStub {
	t.Helper()
	s := &rtuStub{gets: gets, patchOK: patches}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.seen = append(s.seen, budgetRequest{Method: r.Method, Path: r.URL.Path, Body: string(body)})
		reply := kwtReply{http.StatusOK, `{}`}
		if r.Method == http.MethodGet {
			q := s.gets[r.URL.Path]
			if len(q) == 0 {
				reply = kwtReply{http.StatusNotFound, `{}`}
			} else {
				reply = q[0]
				if len(q) > 1 {
					s.gets[r.URL.Path] = q[1:]
				}
			}
		} else if p, ok := s.patchOK[r.URL.Path]; ok {
			reply = p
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

func (s *rtuStub) patches() []budgetRequest {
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

func (s *rtuStub) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.seen)
}

const (
	rtuSinglePath = "/api/v3/ad_groups/t5_ag"
	rtuCommPath   = "/api/v3/ad_groups/t5_c"
	rtuKwPath     = "/api/v3/ad_groups/t5_k"
	rtuCampPath   = "/api/v3/campaigns/t3_c"
)

func rtuSplitCampaign() *model.Campaign {
	c := redditBudgetCampaign()
	c.Result = []byte(`{"accountId":"t2_acct","adGroupId":"t5_c","adGroups":[{"id":"t5_c","targeting":"communities"},{"id":"t5_k","targeting":"keywords"}]}`)
	return c
}

func enableRedditTargetingUpdate(t *testing.T) {
	t.Helper()
	t.Setenv(constants.EnvRedditTargetingUpdateEnabled, "true")
}

func writeRedditTargetingChange(s *rtuStub, c *model.Campaign, r *model.RedditTargetingChange) error {
	return s.d.WriteTargeting(context.Background(), "proj", model.ProviderRedditAds, c, model.TargetingChange{Reddit: r})
}

// sentMembers decodes a PATCH body's targeting members.
func sentMembers(t *testing.T, body string) map[string]json.RawMessage {
	t.Helper()
	var b struct {
		Data struct {
			Targeting map[string]json.RawMessage `json:"targeting"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &b); err != nil {
		t.Fatalf("decode PATCH body %s: %v", body, err)
	}
	return b.Data.Targeting
}

// Every refusal decided on the request or the row is made before any request: the gate, a
// LinkedIn-shaped change, the request rules and the gates create puts sub-country input behind
// (400), and a campaign whose recorded ad groups cannot take the change (409).
func TestReddit_WriteTargeting_RefusesBeforeAnyRequest(t *testing.T) {
	adopted := redditBudgetCampaign()
	adopted.Result = []byte(`{"accountId":"t2_acct"}`)
	badCampaignID := redditBudgetCampaign()
	badCampaignID.PlatformCampaignID = "t3/../c"
	badAdGroupID := redditBudgetCampaign()
	badAdGroupID.Result = []byte(`{"accountId":"t2_acct","adGroups":[{"id":"t5/../x"}]}`)
	keywordOnly := redditBudgetCampaign()
	keywordOnly.Result = []byte(`{"accountId":"t2_acct","adGroups":[{"id":"t5_k","targeting":"keywords"}]}`)
	cases := []struct {
		name   string
		gate   string
		c      *model.Campaign
		change *model.RedditTargetingChange
		want   error
	}{
		{"gate off", "", redditBudgetCampaign(), &model.RedditTargetingChange{Geolocations: []string{"US"}}, domain.ErrTargetingRejected},
		{"gate not exactly true", "TRUE", redditBudgetCampaign(), &model.RedditTargetingChange{Geolocations: []string{"US"}}, domain.ErrTargetingRejected},
		{"linkedin shape", "true", redditBudgetCampaign(), nil, domain.ErrTargetingRejected},
		{"nothing named", "true", redditBudgetCampaign(), &model.RedditTargetingChange{}, domain.ErrTargetingRejected},
		{"communities emptied", "true", redditBudgetCampaign(), &model.RedditTargetingChange{Communities: []string{" r/ "}}, domain.ErrTargetingRejected},
		{"not a subreddit name", "true", redditBudgetCampaign(), &model.RedditTargetingChange{Communities: []string{"no spaces"}}, domain.ErrTargetingRejected},
		{"geolocations emptied", "true", redditBudgetCampaign(), &model.RedditTargetingChange{Geolocations: []string{}}, domain.ErrTargetingRejected},
		{"not a country", "true", redditBudgetCampaign(), &model.RedditTargetingChange{Geolocations: []string{"USA"}}, domain.ErrTargetingRejected},
		{"targeted and excluded", "true", redditBudgetCampaign(), &model.RedditTargetingChange{Geolocations: []string{"US"}, ExcludedGeolocations: []string{"us"}}, domain.ErrTargetingRejected},
		{"sub-country gate off", "true", redditBudgetCampaign(), &model.RedditTargetingChange{Geolocations: []string{"US-CA"}}, domain.ErrTargetingRejected},
		{"exclusions gate off", "true", redditBudgetCampaign(), &model.RedditTargetingChange{ExcludedGeolocations: []string{"FR"}}, domain.ErrTargetingRejected},
		{"adopted", "true", adopted, &model.RedditTargetingChange{Geolocations: []string{"US"}}, domain.ErrTargetingUnwritable},
		{"unaddressable campaign id", "true", badCampaignID, &model.RedditTargetingChange{Geolocations: []string{"US"}}, domain.ErrTargetingUnwritable},
		{"unaddressable ad group id", "true", badAdGroupID, &model.RedditTargetingChange{Geolocations: []string{"US"}}, domain.ErrTargetingUnwritable},
		{"keyword ad group only", "true", keywordOnly, &model.RedditTargetingChange{Interests: []string{"technology_v3"}}, domain.ErrTargetingUnwritable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvRedditTargetingUpdateEnabled, tc.gate)
			s := newRTUStub(t, map[string][]kwtReply{rtuCampPath: {{http.StatusOK, rtuCampaignActive}}}, nil)
			err := writeRedditTargetingChange(s, tc.c, tc.change)
			if !errors.Is(err, tc.want) || s.count() != 0 {
				t.Fatalf("want %v with zero requests, got %v after %d", tc.want, err, s.count())
			}
			var reason interface{ TargetingRejectedReason() string }
			var unwritable interface{ TargetingUnwritableReason() string }
			switch {
			case errors.As(err, &unwritable):
				if r := unwritable.TargetingUnwritableReason(); !strings.Contains(r, "Reddit") || strings.Contains(r, "LinkedIn") {
					t.Errorf("409 reason is not Reddit's: %q", r)
				}
			case !errors.As(err, &reason):
				t.Errorf("refusal carries no service-authored reason: %v", err)
			}
		})
	}
}

// The single ad group gets the named members replaced in ONE PATCH of its whole targeting, every
// other member sent back byte for byte; the re-read confirms and the snapshot records the change.
func TestReddit_WriteTargeting_SingleAdGroupReplacesOnlyTheNamedMembers(t *testing.T) {
	enableRedditTargetingUpdate(t)
	before := rtuTargeting(`"communities":["kubernetes"],"interests":["technology_v3"],"geolocations":["US"]`)
	after := rtuTargeting(`"communities":["golang","kubernetes"],"geolocations":["US","CA"]`)
	s := newRTUStub(t, map[string][]kwtReply{
		rtuCampPath:   {{http.StatusOK, rtuCampaignActive}},
		rtuSinglePath: {{http.StatusOK, rtuAdGroup("t5_ag", "t3_c", before)}, {http.StatusOK, rtuAdGroup("t5_ag", "t3_c", after)}},
	}, nil)
	c := redditBudgetCampaign()
	c.ConfigSnapshot = json.RawMessage(`{"subreddits":["kubernetes"],"geoTargets":["US"],"budgetUsd":100}`)
	err := writeRedditTargetingChange(s, c, &model.RedditTargetingChange{
		Communities: []string{"r/golang", "kubernetes", "Golang"}, Interests: []string{}, Geolocations: []string{"us", "ca"},
	})
	if err != nil {
		t.Fatalf("WriteTargeting: %v", err)
	}
	p := s.patches()
	if len(p) != 1 || p[0].Path != rtuSinglePath {
		t.Fatalf("want one PATCH of the ad group, got %+v", p)
	}
	m := sentMembers(t, p[0].Body)
	if string(m["communities"]) != `["golang","kubernetes"]` || string(m["geolocations"]) != `["US","CA"]` {
		t.Errorf("members sent: communities %s, geolocations %s", m["communities"], m["geolocations"])
	}
	if _, kept := m["interests"]; kept {
		t.Error("cleared interests were sent; want the member left out")
	}
	if string(m["keywords"]) != `["ebpf"]` || string(m["devices"]) != `["DESKTOP"]` || !strings.Contains(p[0].Body, `"x_unknown":"a<b&c"`) {
		t.Errorf("an unchanged member was not sent back as read: %s", p[0].Body)
	}
	var snap map[string]any
	if err := json.Unmarshal(c.ConfigSnapshot, &snap); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if got, _ := json.Marshal(snap["subreddits"]); string(got) != `["golang","kubernetes"]` {
		t.Errorf("snapshot subreddits = %s", got)
	}
	if got, _ := json.Marshal(snap["geoTargets"]); string(got) != `["US","CA"]` || snap["budgetUsd"] != float64(100) {
		t.Errorf("snapshot = %s", c.ConfigSnapshot)
	}
	if got, _ := json.Marshal(snap["interests"]); string(got) != `[]` {
		t.Errorf("snapshot interests = %s", got)
	}
}

// A split create (#804): communities go to the subreddit ad group only, geolocations to both.
func TestReddit_WriteTargeting_SplitCreateRoutesEachMember(t *testing.T) {
	enableRedditTargetingUpdate(t)
	commBefore := rtuTargeting(`"communities":["kubernetes"],"geolocations":["US"]`)
	commAfter := rtuTargeting(`"communities":["golang"],"geolocations":["CA"]`)
	kwBefore := rtuTargeting(`"geolocations":["US"]`)
	kwAfter := rtuTargeting(`"geolocations":["CA"]`)
	s := newRTUStub(t, map[string][]kwtReply{
		rtuCampPath: {{http.StatusOK, rtuCampaignActive}},
		rtuCommPath: {{http.StatusOK, rtuAdGroup("t5_c", "t3_c", commBefore)}, {http.StatusOK, rtuAdGroup("t5_c", "t3_c", commAfter)}},
		rtuKwPath:   {{http.StatusOK, rtuAdGroup("t5_k", "t3_c", kwBefore)}, {http.StatusOK, rtuAdGroup("t5_k", "t3_c", kwAfter)}},
	}, nil)
	err := writeRedditTargetingChange(s, rtuSplitCampaign(), &model.RedditTargetingChange{Communities: []string{"golang"}, Geolocations: []string{"CA"}})
	if err != nil {
		t.Fatalf("WriteTargeting: %v", err)
	}
	p := s.patches()
	if len(p) != 2 || p[0].Path != rtuCommPath || p[1].Path != rtuKwPath {
		t.Fatalf("want PATCHes of the subreddit then the keyword ad group, got %+v", p)
	}
	if m := sentMembers(t, p[0].Body); string(m["communities"]) != `["golang"]` || string(m["geolocations"]) != `["CA"]` {
		t.Errorf("subreddit ad group sent %s", p[0].Body)
	}
	if m := sentMembers(t, p[1].Body); m["communities"] != nil || string(m["geolocations"]) != `["CA"]` {
		t.Errorf("keyword ad group sent %s", p[1].Body)
	}
}

// Values every ad group already holds are recorded without a write.
func TestReddit_WriteTargeting_UnchangedIsRecordedWithoutAWrite(t *testing.T) {
	enableRedditTargetingUpdate(t)
	obj := rtuTargeting(`"communities":["Kubernetes"],"geolocations":["US","CA"]`)
	s := newRTUStub(t, map[string][]kwtReply{
		rtuCampPath:   {{http.StatusOK, rtuCampaignActive}},
		rtuSinglePath: {{http.StatusOK, rtuAdGroup("t5_ag", "t3_c", obj)}},
	}, nil)
	c := redditBudgetCampaign()
	c.ConfigSnapshot = json.RawMessage(`{"subreddits":["kubernetes"]}`)
	if err := writeRedditTargetingChange(s, c, &model.RedditTargetingChange{Communities: []string{"kubernetes"}, Geolocations: []string{"CA", "US"}}); err != nil {
		t.Fatalf("WriteTargeting: %v", err)
	}
	if len(s.patches()) != 0 {
		t.Fatal("nothing changed, but a PATCH was sent")
	}
	if !strings.Contains(string(c.ConfigSnapshot), `"geoTargets":["CA","US"]`) {
		t.Errorf("snapshot = %s", c.ConfigSnapshot)
	}
}

// #910: a confirmed update is recorded even when the row's config snapshot is missing or not an
// object (a caller may have replaced it): it starts from an empty object, as LinkedIn's does.
func TestReddit_WriteTargeting_RecordsOnAMissingOrNonObjectSnapshot(t *testing.T) {
	enableRedditTargetingUpdate(t)
	before := rtuTargeting(`"communities":["kubernetes"],"geolocations":["US"]`)
	after := rtuTargeting(`"communities":["kubernetes"],"geolocations":["CA"]`)
	for name, snapshot := range map[string]json.RawMessage{"missing": nil, "null": json.RawMessage(`null`), "an array": json.RawMessage(`["x"]`), "a string": json.RawMessage(`"x"`)} {
		t.Run(name, func(t *testing.T) {
			s := newRTUStub(t, map[string][]kwtReply{
				rtuCampPath:   {{http.StatusOK, rtuCampaignActive}},
				rtuSinglePath: {{http.StatusOK, rtuAdGroup("t5_ag", "t3_c", before)}, {http.StatusOK, rtuAdGroup("t5_ag", "t3_c", after)}},
			}, nil)
			c := redditBudgetCampaign()
			c.ConfigSnapshot = snapshot
			if err := writeRedditTargetingChange(s, c, &model.RedditTargetingChange{Geolocations: []string{"CA"}}); err != nil {
				t.Fatalf("WriteTargeting: %v", err)
			}
			if len(s.patches()) != 1 {
				t.Fatalf("want one PATCH, got %d", len(s.patches()))
			}
			if string(c.ConfigSnapshot) != `{"geoTargets":["CA"]}` {
				t.Errorf("snapshot = %s, want only the confirmed member", c.ConfigSnapshot)
			}
		})
	}
}

// What Reddit reports is checked before any write (409, or 400 for a request contradicting the ad
// group), and nothing is PATCHed.
func TestReddit_WriteTargeting_RefusesOnWhatRedditReports(t *testing.T) {
	enableRedditTargetingUpdate(t)
	withComm := rtuTargeting(`"communities":["kubernetes"],"geolocations":["US"],"excluded_communities":["golang"]`)
	cases := []struct {
		name     string
		campaign string
		adGroup  kwtReply
		change   *model.RedditTargetingChange
		want     error
	}{
		{"archived", `{"data":{"id":"t3_c","ad_account_id":"t2_acct","configured_status":"ARCHIVED"}}`, kwtReply{http.StatusOK, rtuAdGroup("t5_ag", "t3_c", withComm)}, &model.RedditTargetingChange{Geolocations: []string{"CA"}}, domain.ErrTargetingUnwritable},
		{"status unreported", `{"data":{"id":"t3_c","ad_account_id":"t2_acct"}}`, kwtReply{http.StatusOK, rtuAdGroup("t5_ag", "t3_c", withComm)}, &model.RedditTargetingChange{Geolocations: []string{"CA"}}, domain.ErrTargetingUnwritable},
		{"status blank", `{"data":{"id":"t3_c","ad_account_id":"t2_acct","configured_status":""}}`, kwtReply{http.StatusOK, rtuAdGroup("t5_ag", "t3_c", withComm)}, &model.RedditTargetingChange{Geolocations: []string{"CA"}}, domain.ErrTargetingUnwritable},
		{"status unrecognised", `{"data":{"id":"t3_c","ad_account_id":"t2_acct","configured_status":"active"}}`, kwtReply{http.StatusOK, rtuAdGroup("t5_ag", "t3_c", withComm)}, &model.RedditTargetingChange{Geolocations: []string{"CA"}}, domain.ErrTargetingUnwritable},
		{"ad group gone", rtuCampaignActive, kwtReply{http.StatusNotFound, `{}`}, &model.RedditTargetingChange{Geolocations: []string{"CA"}}, domain.ErrTargetingUnwritable},
		{"ad group under another campaign", rtuCampaignActive, kwtReply{http.StatusOK, rtuAdGroup("t5_ag", "t3_other", withComm)}, &model.RedditTargetingChange{Geolocations: []string{"CA"}}, domain.ErrTargetingUnwritable},
		{"communities on an ad group with none", rtuCampaignActive, kwtReply{http.StatusOK, rtuAdGroup("t5_ag", "t3_c", rtuTargeting(`"geolocations":["US"]`))}, &model.RedditTargetingChange{Communities: []string{"golang"}}, domain.ErrTargetingUnwritable},
		{"community also excluded", rtuCampaignActive, kwtReply{http.StatusOK, rtuAdGroup("t5_ag", "t3_c", withComm)}, &model.RedditTargetingChange{Communities: []string{"Golang"}}, domain.ErrTargetingRejected},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newRTUStub(t, map[string][]kwtReply{rtuCampPath: {{http.StatusOK, tc.campaign}}, rtuSinglePath: {tc.adGroup}}, nil)
			err := writeRedditTargetingChange(s, redditBudgetCampaign(), tc.change)
			if !errors.Is(err, tc.want) || len(s.patches()) != 0 {
				t.Fatalf("want %v with no PATCH, got %v after %d PATCH(es)", tc.want, err, len(s.patches()))
			}
		})
	}
	t.Run("campaign gone", func(t *testing.T) {
		s := newRTUStub(t, map[string][]kwtReply{rtuCampPath: {{http.StatusNotFound, `{}`}}}, nil)
		err := writeRedditTargetingChange(s, redditBudgetCampaign(), &model.RedditTargetingChange{Geolocations: []string{"CA"}})
		if !errors.Is(err, domain.ErrPlatformCampaignAbsent) || len(s.patches()) != 0 {
			t.Fatalf("want ErrPlatformCampaignAbsent with no PATCH, got %v", err)
		}
	})
}

// #910: Reddit refusing a sub-country id is a 400 naming the PATCH body's field, never the
// create-path redditConfig field the shared validation names. Nothing is written.
func TestReddit_WriteTargeting_SubCountryRefusalNamesTheRequestField(t *testing.T) {
	enableRedditTargetingUpdate(t)
	t.Setenv(constants.EnvRedditSubCountryGeoEnabled, "true")
	t.Setenv(constants.EnvRedditSubCountryExclusionsEnabled, "true")
	const refused = `{"data":[{"geolocation":{"id":"US-CA","country":"US"},"error_message":"not targetable"}]}`
	for _, tc := range []struct {
		name   string
		change *model.RedditTargetingChange
		field  string
	}{
		{"targeted", &model.RedditTargetingChange{Geolocations: []string{"US-CA"}}, "reddit_targeting.geolocations"},
		{"excluded", &model.RedditTargetingChange{Geolocations: []string{"US"}, ExcludedGeolocations: []string{"US-CA"}}, "reddit_targeting.excluded_geolocations"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newRTUStub(t, map[string][]kwtReply{
				rtuCampPath:   {{http.StatusOK, rtuCampaignActive}},
				rtuSinglePath: {{http.StatusOK, rtuAdGroup("t5_ag", "t3_c", rtuTargeting(`"geolocations":["US"]`))}},
			}, map[string]kwtReply{"/api/v3/targeting/geolocations_validations": {http.StatusOK, refused}})
			err := writeRedditTargetingChange(s, redditBudgetCampaign(), tc.change)
			var r interface{ TargetingRejectedReason() string }
			if !errors.Is(err, domain.ErrTargetingRejected) || !errors.As(err, &r) {
				t.Fatalf("want a 400 refusal, got %v", err)
			}
			if msg := r.TargetingRejectedReason(); !strings.Contains(msg, tc.field) || strings.Contains(msg, "redditConfig") {
				t.Errorf("reason %q must name %s and no redditConfig field", msg, tc.field)
			}
			if p := s.patches(); len(p) != 0 {
				t.Fatalf("a refusal still wrote: %v", p)
			}
		})
	}
}

// The outcome of the writes: Reddit's definite refusal of the first is a 400; a first write the
// re-read cannot confirm is unconfirmed; a failure after one applied is unconfirmed and says it
// was partially applied.
func TestReddit_WriteTargeting_WriteOutcomes(t *testing.T) {
	enableRedditTargetingUpdate(t)
	commBefore := rtuAdGroup("t5_c", "t3_c", rtuTargeting(`"communities":["kubernetes"],"geolocations":["US"]`))
	commAfter := rtuAdGroup("t5_c", "t3_c", rtuTargeting(`"communities":["kubernetes"],"geolocations":["CA"]`))
	kwBefore := rtuAdGroup("t5_k", "t3_c", rtuTargeting(`"geolocations":["US"]`))
	unconfirmed := func(err error) bool {
		var u interface{ Unconfirmed() bool }
		return errors.As(err, &u) && u.Unconfirmed()
	}
	t.Run("first write refused", func(t *testing.T) {
		s := newRTUStub(t, map[string][]kwtReply{rtuCampPath: {{http.StatusOK, rtuCampaignActive}}, rtuCommPath: {{http.StatusOK, commBefore}}, rtuKwPath: {{http.StatusOK, kwBefore}}},
			map[string]kwtReply{rtuCommPath: {http.StatusBadRequest, `{"error":{"message":"bad geolocations"}}`}})
		err := writeRedditTargetingChange(s, rtuSplitCampaign(), &model.RedditTargetingChange{Geolocations: []string{"CA"}})
		if !errors.Is(err, domain.ErrTargetingRejected) || unconfirmed(err) || len(s.patches()) != 1 {
			t.Fatalf("want a 400 refusal after one PATCH, got %v after %d", err, len(s.patches()))
		}
	})
	t.Run("re-read disagrees", func(t *testing.T) {
		s := newRTUStub(t, map[string][]kwtReply{rtuCampPath: {{http.StatusOK, rtuCampaignActive}}, rtuCommPath: {{http.StatusOK, commBefore}}, rtuKwPath: {{http.StatusOK, kwBefore}}}, nil)
		err := writeRedditTargetingChange(s, rtuSplitCampaign(), &model.RedditTargetingChange{Geolocations: []string{"CA"}})
		if !unconfirmed(err) || len(s.patches()) != 1 {
			t.Fatalf("want unconfirmed after one PATCH, got %v after %d", err, len(s.patches()))
		}
	})
	t.Run("re-read reports another or no campaign", func(t *testing.T) {
		for name, after := range map[string]string{
			"another campaign": rtuAdGroup("t5_ag", "t3_other", rtuTargeting(`"geolocations":["CA"]`)),
			"no campaign":      `{"data":{"id":"t5_ag","ad_account_id":"t2_acct","targeting":` + rtuTargeting(`"geolocations":["CA"]`) + `}}`,
		} {
			s := newRTUStub(t, map[string][]kwtReply{rtuCampPath: {{http.StatusOK, rtuCampaignActive}},
				rtuSinglePath: {{http.StatusOK, rtuAdGroup("t5_ag", "t3_c", rtuTargeting(`"geolocations":["US"]`))}, {http.StatusOK, after}}}, nil)
			err := writeRedditTargetingChange(s, redditBudgetCampaign(), &model.RedditTargetingChange{Geolocations: []string{"CA"}})
			if !unconfirmed(err) || len(s.patches()) != 1 {
				t.Fatalf("%s: want unconfirmed after one PATCH, got %v after %d", name, err, len(s.patches()))
			}
		}
	})
	t.Run("second write fails after the first applied", func(t *testing.T) {
		s := newRTUStub(t, map[string][]kwtReply{rtuCampPath: {{http.StatusOK, rtuCampaignActive}}, rtuCommPath: {{http.StatusOK, commBefore}, {http.StatusOK, commAfter}}, rtuKwPath: {{http.StatusOK, kwBefore}}},
			map[string]kwtReply{rtuKwPath: {http.StatusBadRequest, `{}`}})
		c := rtuSplitCampaign()
		c.ConfigSnapshot = json.RawMessage(`{"geoTargets":["US"]}`)
		err := writeRedditTargetingChange(s, c, &model.RedditTargetingChange{Geolocations: []string{"CA"}})
		if !unconfirmed(err) || !strings.Contains(err.Error(), "partially applied") || len(s.patches()) != 2 {
			t.Fatalf("want unconfirmed partially applied after two PATCHes, got %v after %d", err, len(s.patches()))
		}
		if string(c.ConfigSnapshot) != `{"geoTargets":["US"]}` {
			t.Errorf("snapshot changed on a failed write: %s", c.ConfigSnapshot)
		}
	})
}

// #910: a split update takes BOTH ad groups' locks as one set (one LockAll, no per-ad-group Lock),
// so the Postgres lock holds them on one pooled connection, and releases it once.
func TestReddit_WriteTargeting_LocksTheAdGroupsAsOneSet(t *testing.T) {
	enableRedditTargetingUpdate(t)
	before := rtuTargeting(`"geolocations":["US"]`)
	after := rtuTargeting(`"geolocations":["CA"]`)
	s := newRTUStub(t, map[string][]kwtReply{
		rtuCampPath: {{http.StatusOK, rtuCampaignActive}},
		rtuCommPath: {{http.StatusOK, rtuAdGroup("t5_c", "t3_c", before)}, {http.StatusOK, rtuAdGroup("t5_c", "t3_c", after)}},
		rtuKwPath:   {{http.StatusOK, rtuAdGroup("t5_k", "t3_c", before)}, {http.StatusOK, rtuAdGroup("t5_k", "t3_c", after)}},
	}, nil)
	lock := &recordingTargetingLock{}
	s.d.SetKeywordTargetingWriteLock(lock)
	if err := writeRedditTargetingChange(s, rtuSplitCampaign(), &model.RedditTargetingChange{Geolocations: []string{"CA"}}); err != nil {
		t.Fatalf("WriteTargeting: %v", err)
	}
	want := []string{"reddit/t2_acct/ad_groups/t5_c", "reddit/t2_acct/ad_groups/t5_k"}
	if len(lock.scopes) != 0 || len(lock.sets) != 1 || strings.Join(lock.sets[0], " ") != strings.Join(want, " ") || lock.released != 1 {
		t.Fatalf("single locks = %v, sets = %v, released = %d; want one set %v released once", lock.scopes, lock.sets, lock.released, want)
	}
}

// #910: an ad group held by another writer refuses the whole update at the bound with the
// retryable in-progress error, sends nothing, and leaves the other ad group's lock free.
func TestReddit_WriteTargeting_OneHeldAdGroupRefusesTheSet(t *testing.T) {
	enableRedditTargetingUpdate(t)
	obj := rtuTargeting(`"geolocations":["US"]`)
	s := newRTUStub(t, map[string][]kwtReply{
		rtuCampPath: {{http.StatusOK, rtuCampaignActive}},
		rtuCommPath: {{http.StatusOK, rtuAdGroup("t5_c", "t3_c", obj)}},
		rtuKwPath:   {{http.StatusOK, rtuAdGroup("t5_k", "t3_c", obj)}},
	}, nil)
	lock := newLocalTargetingLock(50 * time.Millisecond)
	s.d.SetKeywordTargetingWriteLock(lock)
	held, err := lock.Lock(context.Background(), redditTargetingLockScope("t2_acct", "t5_k"))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	err = writeRedditTargetingChange(s, rtuSplitCampaign(), &model.RedditTargetingChange{Geolocations: []string{"CA"}})
	if !errors.Is(err, domain.ErrKeywordTargetingWriteInProgress) || !errors.Is(err, domain.ErrTargetingUnwritable) || len(s.patches()) != 0 {
		t.Fatalf("err = %v, patches = %d; want the in-progress refusal and nothing sent", err, len(s.patches()))
	}
	other, err := lock.Lock(context.Background(), redditTargetingLockScope("t2_acct", "t5_c"))
	if err != nil {
		t.Fatalf("t5_c after the refused set: %v — the set kept part of itself", err)
	}
	other.Release()
}
