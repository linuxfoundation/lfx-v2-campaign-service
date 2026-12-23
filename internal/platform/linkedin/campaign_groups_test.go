// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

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

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

func TestNormalizeCampaignGroupID(t *testing.T) {
	for _, tc := range []struct{ in, want, err string }{
		{"635427866", "635427866", ""},
		{" 635427866 ", "635427866", ""},
		{"urn:li:sponsoredCampaignGroup:635427866", "635427866", ""},
		{"urn:li:sponsoredCampaign:635427866", "", "must be a campaign group id"},
		{"0", "", "must be a campaign group id"},
		{"12a", "", "must be a campaign group id"},
		{"-5", "", "must be a campaign group id"},
	} {
		got, err := NormalizeCampaignGroupID(tc.in)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("NormalizeCampaignGroupID(%q) = %q, %v; want error %q", tc.in, got, err, tc.err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("NormalizeCampaignGroupID(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
}

// TestListCampaignGroups pins the picker read: the status-filtered search finder, paged by
// pageToken, sorted by name then id, with every row's schedule; and every page it cannot trust
// fails the whole read.
func TestListCampaignGroups(t *testing.T) {
	const page1 = `{"elements":[{"id":12,"account":"urn:li:sponsoredAccount:123456789","name":"zeta","status":"ACTIVE","runSchedule":{"start":1000,"end":2000}},` +
		`{"id":"urn:li:sponsoredCampaignGroup:11","name":"Alpha","status":"PAUSED","runSchedule":{"start":500}}],"metadata":{"nextPageToken":"p2"}}`
	const page2 = `{"elements":[{"id":13,"account":"urn:li:sponsoredAccount:123456789","name":"alpha","status":"DRAFT"}],"metadata":{}}`
	var mu sync.Mutex
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/adAccounts/123456789/adCampaignGroups") {
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
			return
		}
		queries = append(queries, r.URL.RawQuery)
		if r.URL.Query().Get("pageToken") == "p2" {
			_, _ = io.WriteString(w, page2)
			return
		}
		_, _ = io.WriteString(w, page1)
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(srv.URL))
	got, err := c.ListCampaignGroups(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(queries) != 2 || !strings.Contains(queries[0], "search=(status:(values:List(ACTIVE,PAUSED,DRAFT)))") || !strings.Contains(queries[0], "q=search") || strings.Contains(queries[0], "pageToken") || !strings.Contains(queries[1], "pageToken=p2") {
		t.Fatalf("queries = %q", queries)
	}
	var ids []string
	for _, g := range got {
		ids = append(ids, g.ID)
	}
	if strings.Join(ids, ",") != "11,13,12" {
		t.Fatalf("order = %v, want 11,13,12 (name ignoring case, then id)", ids)
	}
	if got[0].URN() != "urn:li:sponsoredCampaignGroup:11" || got[0].Status != "PAUSED" || *got[0].StartMs != 500 || got[0].EndMs != nil {
		t.Errorf("group 11 = %+v", got[0])
	}
	if *got[2].EndMs != 2000 {
		t.Errorf("group 12 end = %v", got[2].EndMs)
	}

	for _, tc := range []struct{ name, body, want string }{
		{"another account", `{"elements":[{"id":1,"account":"urn:li:sponsoredAccount:9","name":"a","status":"ACTIVE"}]}`, "another ad account"},
		{"an archived group", `{"elements":[{"id":1,"name":"a","status":"ARCHIVED"}]}`, "did not ask for"},
		{"no name", `{"elements":[{"id":1,"name":" ","status":"ACTIVE"}]}`, "has no name"},
		{"no id", `{"elements":[{"name":"a","status":"ACTIVE"}]}`, "unusable id"},
		{"listed twice", `{"elements":[{"id":1,"name":"a","status":"ACTIVE"},{"id":1,"name":"b","status":"ACTIVE"}]}`, "listed twice"},
		{"repeated key", `{"elements":[{"id":1,"name":"a","status":"ACTIVE","status":"ARCHIVED"}]}`, "repeats a key"},
		{"no elements", `{"metadata":{}}`, "not a campaign group page"},
		{"a token that repeats", `{"elements":[],"metadata":{"nextPageToken":"same"}}`, "token repeats"},
		{"no metadata", `{"elements":[{"id":1,"name":"a","status":"ACTIVE"}]}`, "no metadata block"},
		{"null metadata", `{"elements":[{"id":1,"name":"a","status":"ACTIVE"}],"metadata":null}`, "no metadata block"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, tc.body) }))
			defer srv.Close()
			c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(srv.URL))
			if _, err := c.ListCampaignGroups(context.Background()); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// chosenGroupServer fakes LinkedIn for a create that chooses campaign group 555. groupBody is the
// group's single-entity GET (groupStatus fails it instead). It records the group search and create
// a chosen group must never make, the campaign POST's campaignGroup, group PARTIAL_UPDATEs, and
// every write.
type chosenGroupServer struct {
	mu            sync.Mutex
	groupBody     string
	groupStatus   int
	groupSearches int
	groupCreates  int
	groupWidens   int
	writes        int
	requests      int
	campaignGroup string
	campaignName  string
}

func (s *chosenGroupServer) start(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.requests++
		w.Header().Set("Content-Type", "application/json")
		path := r.URL.Path
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(path, "/adAccounts/123456789/adCampaignGroups/555"):
			if s.groupStatus != 0 {
				w.WriteHeader(s.groupStatus)
				return
			}
			body := s.groupBody
			if s.groupWidens > 0 { // a widening write landed: the group now covers the campaign
				body = strings.Replace(body, `"end":2000`, `"end":99999999999999`, 1)
			}
			_, _ = io.WriteString(w, body)
		case r.Method == http.MethodGet && strings.HasSuffix(path, "adCampaignGroups"):
			s.groupSearches++
			_, _ = io.WriteString(w, `{"elements":[],"metadata":{}}`)
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"elements":[],"metadata":{}}`)
		case strings.HasSuffix(path, "adCampaignGroups/555"):
			s.groupWidens++
			s.writes++
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(path, "adCampaignGroups"):
			s.groupCreates++
			s.writes++
			_, _ = io.WriteString(w, `{"id":"urn:li:sponsoredCampaignGroup:999"}`)
		case strings.HasSuffix(path, "adCampaigns"):
			s.writes++
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			s.campaignGroup, _ = body["campaignGroup"].(string)
			s.campaignName, _ = body["name"].(string)
			_, _ = io.WriteString(w, `{"id":"urn:li:sponsoredCampaign:777"}`)
		case strings.Contains(path, "posts"):
			s.writes++
			_, _ = io.WriteString(w, `{"id":"urn:li:share:300"}`)
		case strings.Contains(path, "creatives"):
			s.writes++
			_, _ = io.WriteString(w, `{"id":"urn:li:sponsoredCreative:400"}`)
		default:
			http.Error(w, "unexpected "+r.Method+" "+path, http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func chosenGroupInput(group string) CampaignInput {
	return CampaignInput{
		EventName: "KubeCon", RegistrationURL: "https://events.example.org/kubecon",
		BudgetUSD: 100, StartDate: "2099-01-01", EndDate: "2099-02-01",
		GeoTargets:       []GeoTarget{{Label: "United States", URN: "urn:li:geo:103644278"}},
		TargetingProfile: "cloud-native",
		Variants:         []CreativeVariant{{IntroText: "Join us", Headline: "KubeCon 2099"}},
		Project:          "CNCF",
		BriefID:          "0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d",
		CampaignGroupID:  group,
	}
}

// TestCreateCampaign_ChosenCampaignGroup: a chosen group is read, never searched for by name or
// created, and the campaign is created in it; a group ending before the campaign is widened through
// ensureCampaignGroupCoversEnd like any reused group.
func TestCreateCampaign_ChosenCampaignGroup(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		wantWiden  bool
	}{
		{"open-ended ACTIVE group", `{"id":555,"account":"urn:li:sponsoredAccount:123456789","name":"Always on","status":"ACTIVE","runSchedule":{"start":1000}}`, false},
		{"PAUSED group ending before the campaign is widened", `{"id":"urn:li:sponsoredCampaignGroup:555","account":"urn:li:sponsoredAccount:123456789","name":"Always on","status":"PAUSED","runSchedule":{"start":1000,"end":2000}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &chosenGroupServer{groupBody: tc.body}
			c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(s.start(t).URL), WithClock(fixedClock()))
			res, err := c.CreateCampaign(context.Background(), chosenGroupInput("urn:li:sponsoredCampaignGroup:555"))
			if err != nil {
				t.Fatal(err)
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.groupSearches != 0 || s.groupCreates != 0 {
				t.Errorf("group searches=%d creates=%d; a chosen group is never found by name or created", s.groupSearches, s.groupCreates)
			}
			if s.campaignGroup != "urn:li:sponsoredCampaignGroup:555" {
				t.Errorf("campaign POST campaignGroup = %q, want group 555", s.campaignGroup)
			}
			// The group carries no brief id, so the campaign name does: another brief's campaign
			// in the same chosen group is never found by name and reused.
			if !strings.HasSuffix(s.campaignName, " | 0a1b2c3d4e5f") || res.CampaignName != s.campaignName {
				t.Errorf("campaign name = %q (result %q), want it to end with the brief's short id", s.campaignName, res.CampaignName)
			}
			if (s.groupWidens > 0) != tc.wantWiden {
				t.Errorf("group widenings = %d, want %v", s.groupWidens, tc.wantWiden)
			}
			if res.CampaignGroupID != "555" || res.CampaignGroupName != "Always on" || res.CampaignID != "777" {
				t.Errorf("result = %+v", res)
			}
		})
	}
}

// TestCreateCampaign_ChosenCampaignGroupRefused: a chosen group LinkedIn reports missing, of
// another account (or naming none), in a status no campaign is added under, or starting after the
// campaign is refused as a PreflightRefusal with nothing written; a read that fails otherwise is a
// plain error, also with nothing written.
func TestCreateCampaign_ChosenCampaignGroupRefused(t *testing.T) {
	const acct = `"account":"urn:li:sponsoredAccount:123456789",`
	for _, tc := range []struct {
		name, body string
		status     int
		want       string
		refusal    bool
	}{
		{"not found", "", http.StatusNotFound, "was not found in ad account 123456789", true},
		{"another account", `{"id":555,"account":"urn:li:sponsoredAccount:42","name":"x","status":"ACTIVE"}`, 0, "does not belong to ad account", true},
		{"no account", `{"id":555,"name":"x","status":"ACTIVE"}`, 0, "does not belong to ad account", true},
		{"archived", `{"id":555,` + acct + `"name":"x","status":"ARCHIVED"}`, 0, `status "ARCHIVED"`, true},
		{"removed", `{"id":555,` + acct + `"name":"x","status":"REMOVED"}`, 0, `status "REMOVED"`, true},
		{"starts after the campaign", `{"id":555,` + acct + `"name":"x","status":"ACTIVE","runSchedule":{"start":4090000000000}}`, 0, "after this campaign starts", true},
		{"another group", `{"id":556,` + acct + `"name":"x","status":"ACTIVE"}`, 0, "does not describe the requested group", false},
		{"server error", "", http.StatusInternalServerError, "nothing was created", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &chosenGroupServer{groupBody: tc.body, groupStatus: tc.status}
			c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(s.start(t).URL), WithClock(fixedClock()))
			res, err := c.CreateCampaign(context.Background(), chosenGroupInput("555"))
			if err == nil || !strings.Contains(err.Error(), tc.want) || res != nil {
				t.Fatalf("res=%+v err=%v; want nil and %q", res, err, tc.want)
			}
			if _, pre := domain.AsPreflightRefusal(err); pre != tc.refusal || errors.Is(err, ErrCampaignGroupUnusable) != tc.refusal {
				t.Errorf("refusal = %v, want %v: %v", pre, tc.refusal, err)
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.writes != 0 || s.groupSearches != 0 {
				t.Errorf("writes=%d group searches=%d; want none", s.writes, s.groupSearches)
			}
		})
	}
	t.Run("no brief id: refused before any request", func(t *testing.T) {
		s := &chosenGroupServer{}
		c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(s.start(t).URL), WithClock(fixedClock()))
		in := chosenGroupInput("555")
		in.BriefID = ""
		_, err := c.CreateCampaign(context.Background(), in)
		if _, pre := domain.AsPreflightRefusal(err); !pre || !strings.Contains(err.Error(), "needs the brief's id") {
			t.Fatalf("err = %v, want the brief-id pre-flight refusal", err)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.requests != 0 {
			t.Errorf("requests = %d, want none", s.requests)
		}
	})
	t.Run("malformed id: refused before any request", func(t *testing.T) {
		s := &chosenGroupServer{}
		c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(s.start(t).URL), WithClock(fixedClock()))
		_, err := c.CreateCampaign(context.Background(), chosenGroupInput("urn:li:sponsoredCampaign:5"))
		if _, pre := domain.AsPreflightRefusal(err); !pre {
			t.Fatalf("err = %v, want a pre-flight refusal", err)
		}
	})
}

// TestCreateCampaign_ChosenCampaignGroupKeepsTheCappedGuard: a daily-capped lifetime campaign has
// no end of its own, so a chosen group with no end would let it serve forever. group_capped.go's
// guard refuses it, before anything is written, exactly as for a reused event group.
func TestCreateCampaign_ChosenCampaignGroupKeepsTheCappedGuard(t *testing.T) {
	s := &chosenGroupServer{groupBody: `{"id":555,"account":"urn:li:sponsoredAccount:123456789","name":"Always on","status":"ACTIVE","runSchedule":{"start":1000}}`}
	c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(s.start(t).URL), WithClock(fixedClock()))
	in := chosenGroupInput("555")
	in.BudgetUSD, in.LifetimeBudget, in.DailyCapUSD = 1000, true, 50
	_, err := c.CreateCampaign(context.Background(), in)
	if !errors.Is(err, ErrCampaignGroupScheduleConflict) {
		t.Fatalf("err = %v, want ErrCampaignGroupScheduleConflict", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writes != 0 {
		t.Errorf("writes = %d, want none", s.writes)
	}
}

// TestCheckChosenCampaignGroup_NameIsTheScheduleLockKey: the name a chosen group's create locks on
// is the one the end-date update (#873) locks on, readCampaignGroupSchedule's untrimmed name, so a
// hand-named group with outer spaces still serializes the two.
func TestCheckChosenCampaignGroup_NameIsTheScheduleLockKey(t *testing.T) {
	s := &chosenGroupServer{groupBody: `{"id":555,"account":"urn:li:sponsoredAccount:123456789","name":"  Always on ","status":"ACTIVE","runSchedule":{"start":1000}}`}
	c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(s.start(t).URL), WithClock(fixedClock()))
	got, err := c.checkChosenCampaignGroup(context.Background(), "123456789", "555", 2000)
	if err != nil {
		t.Fatal(err)
	}
	want, _, err := c.readCampaignGroupSchedule(context.Background(), "adAccounts/123456789/adCampaignGroups/555", "555")
	if err != nil || got != want || got != "  Always on " {
		t.Fatalf("create key %q, schedule key %q (%v); want both the untrimmed name", got, want, err)
	}
}
