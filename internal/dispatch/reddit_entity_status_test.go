// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
)

// cs#900: the Reddit per-entity levers and the campaign resume that honours their record.

// redditEntityStub answers GET /{entity}/{id} from entities (keyed "ad_groups/ag1") and records
// every PATCH as "path status". A missing entity answers as the connection's own, under t3_c,
// PAUSED. patchStatus, when non-zero, answers every PATCH with it; getStatus, every GET. onGet, when set, is called with
// the request's context and the GET's 1-based count before it is answered.
type redditEntityStub struct {
	mu          sync.Mutex
	entities    map[string]map[string]any
	patches     []string
	gets        int
	patchStatus int
	getStatus   int
	onGet       func(ctx context.Context, n int)
}

// snapshot copies the recorded PATCHes and the GET count under the lock the handler writes them
// under.
func (s *redditEntityStub) snapshot() (patches []string, gets int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.patches...), s.gets
}

// resetPatches forgets the recorded PATCHes, under the handler's lock.
func (s *redditEntityStub) resetPatches() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.patches = nil
}

func (s *redditEntityStub) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		key := strings.TrimPrefix(r.URL.Path, "/api/v3/")
		parts := strings.SplitN(key, "/", 2)
		if r.Method == http.MethodGet {
			s.gets++
			if s.onGet != nil {
				s.onGet(r.Context(), s.gets)
			}
			if s.getStatus != 0 {
				w.WriteHeader(s.getStatus)
				return
			}
			e, ok := s.entities[key]
			if !ok {
				e = map[string]any{"campaign_id": "t3_c", "configured_status": "PAUSED"}
			}
			body := map[string]any{"id": parts[1], "ad_account_id": "t2_acct"}
			for k, v := range e {
				body[k] = v
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": body})
			return
		}
		var b struct {
			Data struct {
				ConfiguredStatus string `json:"configured_status"`
			} `json:"data"`
		}
		_ = json.NewDecoder(r.Body).Decode(&b)
		s.patches = append(s.patches, key+" "+b.Data.ConfiguredStatus)
		if s.patchStatus != 0 {
			w.WriteHeader(s.patchStatus)
			return
		}
		_, _ = w.Write([]byte(`{"data":{"id":"` + parts[1] + `"}}`))
	})
}

func redditEntityDispatcher(t *testing.T, stub *redditEntityStub) *RedditDispatcher {
	t.Helper()
	api := httptest.NewServer(stub.handler())
	t.Cleanup(api.Close)
	tok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600})
	}))
	t.Cleanup(tok.Close)
	return NewRedditDispatcher(
		fakeConnReader{conn: activeRedditConn(goodRedditCreds)}, identityEncryptor{},
		reddit.WithBaseURL(api.URL+"/api/v3"), reddit.WithTokenURL(tok.URL),
		reddit.WithNowFunc(func() time.Time { return time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC) }),
	)
}

// splitRedditRow is a split create (#804): two ad groups, each with its own ad.
func splitRedditRow(extra string) *model.Campaign {
	return &model.Campaign{
		PlatformCampaignID: "t3_c",
		Result: []byte(`{"accountId":"t2_acct","campaignId":"t3_c","adGroupId":"ag1","adId":"ad1",` +
			`"adGroups":[{"id":"ag1","adIds":["ad1"]},{"id":"ag2","adIds":["ad2"]}],"adIds":["ad1","ad2"]` + extra + `}`),
	}
}

func TestToggleRedditEntityStatus(t *testing.T) {
	cases := []struct {
		name        string
		kind, id    string
		status      string
		entities    map[string]map[string]any
		patchStatus int
		wantErr     error
		unconfirmed bool
		wantOutcome string
		wantPatches []string
		wantGets    int
		wantHook    int
	}{
		{name: "pause an ad group", kind: model.RedditEntityAdGroup, id: "ag2", status: "PAUSED",
			entities:    map[string]map[string]any{"ad_groups/ag2": {"campaign_id": "t3_c", "configured_status": "ACTIVE"}},
			wantOutcome: model.MetaAdSetApplied, wantPatches: []string{"ad_groups/ag2 PAUSED"}, wantGets: 1, wantHook: 1},
		{name: "resume an ad", kind: model.RedditEntityAd, id: "ad2", status: "ACTIVE",
			entities:    map[string]map[string]any{"ads/ad2": {"campaign_id": "t3_c", "ad_group_id": "ag2", "configured_status": "PAUSED"}},
			wantOutcome: model.MetaAdSetApplied, wantPatches: []string{"ads/ad2 ACTIVE"}, wantGets: 1, wantHook: 1},
		{name: "already paused sends nothing", kind: model.RedditEntityAdGroup, id: "ag1", status: "PAUSED",
			wantOutcome: model.MetaAdSetAlreadyInState, wantGets: 1},
		{name: "an id not recorded is refused before any request", kind: model.RedditEntityAdGroup, id: "ag9", status: "PAUSED",
			wantErr: domain.ErrRedditEntityNotRecorded},
		{name: "an invalid id", kind: model.RedditEntityAd, id: "ad/1", status: "PAUSED", wantErr: domain.ErrRedditEntityInvalid},
		{name: "another campaign", kind: model.RedditEntityAdGroup, id: "ag1", status: "PAUSED",
			entities: map[string]map[string]any{"ad_groups/ag1": {"campaign_id": "t3_other", "configured_status": "ACTIVE"}},
			wantErr:  domain.ErrRedditEntityNotInCampaign, wantGets: 1},
		{name: "an ad under another ad group", kind: model.RedditEntityAd, id: "ad1", status: "PAUSED",
			entities: map[string]map[string]any{"ads/ad1": {"campaign_id": "t3_c", "ad_group_id": "ag2", "configured_status": "ACTIVE"}},
			wantErr:  domain.ErrRedditEntityNotInCampaign, wantGets: 1},
		{name: "another account", kind: model.RedditEntityAdGroup, id: "ag1", status: "PAUSED",
			entities: map[string]map[string]any{"ad_groups/ag1": {"ad_account_id": "t2_other", "campaign_id": "t3_c", "configured_status": "ACTIVE"}},
			wantErr:  domain.ErrCampaignAccountMismatch, wantGets: 1},
		{name: "archived", kind: model.RedditEntityAdGroup, id: "ag1", status: "ACTIVE",
			entities: map[string]map[string]any{"ad_groups/ag1": {"campaign_id": "t3_c", "configured_status": "ARCHIVED"}},
			wantErr:  domain.ErrRedditEntityUnwritable, wantGets: 1},
		{name: "a 5xx on the write is unconfirmed", kind: model.RedditEntityAd, id: "ad1", status: "PAUSED", patchStatus: http.StatusBadGateway,
			entities:    map[string]map[string]any{"ads/ad1": {"campaign_id": "t3_c", "ad_group_id": "ag1", "configured_status": "ACTIVE"}},
			unconfirmed: true, wantGets: 1, wantHook: 1},
		{name: "a 400 on the write is a definite refusal", kind: model.RedditEntityAd, id: "ad1", status: "PAUSED", patchStatus: http.StatusBadRequest,
			entities:    map[string]map[string]any{"ads/ad1": {"campaign_id": "t3_c", "ad_group_id": "ag1", "configured_status": "ACTIVE"}},
			wantPatches: []string{"ads/ad1 PAUSED"}, wantGets: 1, wantHook: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &redditEntityStub{entities: tc.entities, patchStatus: tc.patchStatus}
			d := redditEntityDispatcher(t, stub)
			hook := 0
			res, err := d.ToggleRedditEntityStatus(context.Background(), "proj", model.ProviderRedditAds, splitRedditRow(""), tc.kind, tc.id, tc.status, "",
				func(context.Context) error { hook++; return nil })
			var unc interface{ Unconfirmed() bool }
			isUnc := errors.As(err, &unc) && unc.Unconfirmed()
			switch {
			case tc.unconfirmed:
				if !isUnc {
					t.Fatalf("want unconfirmed, got %v", err)
				}
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) || isUnc {
					t.Fatalf("want %v, got %v", tc.wantErr, err)
				}
			case tc.wantOutcome != "":
				if err != nil || res.Outcome != tc.wantOutcome || res.ID != tc.id {
					t.Fatalf("got %+v, %v", res, err)
				}
			default:
				if err == nil || isUnc {
					t.Fatalf("want a definite error, got %v", err)
				}
			}
			patches, gets := stub.snapshot()
			if tc.wantPatches != nil && strings.Join(patches, ",") != strings.Join(tc.wantPatches, ",") {
				t.Errorf("patches = %v, want %v", patches, tc.wantPatches)
			}
			if tc.wantPatches == nil && !tc.unconfirmed && len(patches) != 0 {
				t.Errorf("nothing should have been written, got %v", patches)
			}
			if gets != tc.wantGets || hook != tc.wantHook {
				t.Errorf("gets %d hook %d, want %d / %d", gets, hook, tc.wantGets, tc.wantHook)
			}
		})
	}
}

// #910: expected_status is checked against the pre-write read, after its own refusals and BEFORE
// ALREADY_IN_STATE and beforeWrite: a mismatch sends nothing and never runs the record hook; a
// match proceeds as today; an unreadable entity keeps the answer it has without one.
func TestToggleRedditEntityStatus_ExpectedStatus(t *testing.T) {
	agActive := map[string]map[string]any{"ad_groups/ag1": {"campaign_id": "t3_c", "configured_status": "ACTIVE"}}
	agPaused := map[string]map[string]any{"ad_groups/ag1": {"campaign_id": "t3_c", "configured_status": "PAUSED"}}
	adActive := map[string]map[string]any{"ads/ad1": {"campaign_id": "t3_c", "ad_group_id": "ag1", "configured_status": "ACTIVE"}}
	adPaused := map[string]map[string]any{"ads/ad1": {"campaign_id": "t3_c", "ad_group_id": "ag1", "configured_status": "PAUSED"}}
	cases := []struct {
		name             string
		kind, id         string
		status, expected string
		entities         map[string]map[string]any
		getStatus        int
		wantChanged      bool
		sameAsWithout    bool // an unreadable entity: the answer must be the one without expected
		wantOutcome      string
		wantPatches      []string
		wantHook         int
	}{
		{name: "ad group hold paused, still PAUSED", kind: model.RedditEntityAdGroup, id: "ag1", status: "PAUSED", expected: "PAUSED",
			entities: agPaused, wantOutcome: model.MetaAdSetAlreadyInState},
		{name: "ad group hold paused, now ACTIVE", kind: model.RedditEntityAdGroup, id: "ag1", status: "PAUSED", expected: "PAUSED",
			entities: agActive, wantChanged: true},
		{name: "ad group clear pause, now PAUSED", kind: model.RedditEntityAdGroup, id: "ag1", status: "ACTIVE", expected: "ACTIVE",
			entities: agPaused, wantChanged: true},
		{name: "ad group pause that matches is sent", kind: model.RedditEntityAdGroup, id: "ag1", status: "PAUSED", expected: "ACTIVE",
			entities: agActive, wantOutcome: model.MetaAdSetApplied, wantPatches: []string{"ad_groups/ag1 PAUSED"}, wantHook: 1},
		{name: "ad clear pause, still ACTIVE", kind: model.RedditEntityAd, id: "ad1", status: "ACTIVE", expected: "ACTIVE",
			entities: adActive, wantOutcome: model.MetaAdSetAlreadyInState},
		{name: "ad clear pause, now PAUSED", kind: model.RedditEntityAd, id: "ad1", status: "ACTIVE", expected: "ACTIVE",
			entities: adPaused, wantChanged: true},
		{name: "ad hold paused, now ACTIVE", kind: model.RedditEntityAd, id: "ad1", status: "PAUSED", expected: "PAUSED",
			entities: adActive, wantChanged: true},
		{name: "ad resume that matches is sent", kind: model.RedditEntityAd, id: "ad1", status: "ACTIVE", expected: "PAUSED",
			entities: adPaused, wantOutcome: model.MetaAdSetApplied, wantPatches: []string{"ads/ad1 ACTIVE"}, wantHook: 1},
		// The requested status already matches Reddit but expected does not: only a check that runs
		// BEFORE the ALREADY_IN_STATE short-circuit refuses these, so they pin that ordering.
		{name: "ad group pause, expected ACTIVE, already PAUSED", kind: model.RedditEntityAdGroup, id: "ag1", status: "PAUSED", expected: "ACTIVE",
			entities: agPaused, wantChanged: true},
		{name: "ad resume, expected PAUSED, already ACTIVE", kind: model.RedditEntityAd, id: "ad1", status: "ACTIVE", expected: "PAUSED",
			entities: adActive, wantChanged: true},
		{name: "absent: a real write as today", kind: model.RedditEntityAd, id: "ad1", status: "PAUSED",
			entities: adActive, wantOutcome: model.MetaAdSetApplied, wantPatches: []string{"ads/ad1 PAUSED"}, wantHook: 1},
		{name: "unreadable keeps its answer", kind: model.RedditEntityAdGroup, id: "ag1", status: "PAUSED", expected: "PAUSED",
			getStatus: http.StatusNotFound, sameAsWithout: true},
		{name: "unrecognised status keeps its answer", kind: model.RedditEntityAdGroup, id: "ag1", status: "PAUSED", expected: "PAUSED",
			entities: map[string]map[string]any{"ad_groups/ag1": {"campaign_id": "t3_c", "configured_status": "PENDING"}}, sameAsWithout: true},
		{name: "archived keeps its answer", kind: model.RedditEntityAd, id: "ad1", status: "ACTIVE", expected: "ACTIVE",
			entities: map[string]map[string]any{"ads/ad1": {"campaign_id": "t3_c", "ad_group_id": "ag1", "configured_status": "ARCHIVED"}}, sameAsWithout: true},
	}
	call := func(t *testing.T, kind, id, status, expected string, entities map[string]map[string]any, getStatus int) (*model.RedditEntityStatusResult, []string, int, error) {
		t.Helper()
		stub := &redditEntityStub{entities: entities, getStatus: getStatus}
		d := redditEntityDispatcher(t, stub)
		hook := 0
		res, err := d.ToggleRedditEntityStatus(context.Background(), "proj", model.ProviderRedditAds, splitRedditRow(""), kind, id, status, expected,
			func(context.Context) error { hook++; return nil })
		patches, _ := stub.snapshot()
		return res, patches, hook, err
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, patches, hook, err := call(t, tc.kind, tc.id, tc.status, tc.expected, tc.entities, tc.getStatus)
			switch {
			case tc.wantChanged:
				if !errors.Is(err, domain.ErrRedditEntityStatusChanged) {
					t.Fatalf("want ErrRedditEntityStatusChanged, got %v", err)
				}
			case tc.sameAsWithout:
				_, _, _, plain := call(t, tc.kind, tc.id, tc.status, "", tc.entities, tc.getStatus)
				if err == nil || errors.Is(err, domain.ErrRedditEntityStatusChanged) || plain == nil || err.Error() != plain.Error() {
					t.Fatalf("with expected %v, without %v", err, plain)
				}
			default:
				if err != nil || res.Outcome != tc.wantOutcome {
					t.Fatalf("got %+v, %v", res, err)
				}
			}
			if strings.Join(patches, ",") != strings.Join(tc.wantPatches, ",") || hook != tc.wantHook {
				t.Errorf("patches %v hook %d, want %v / %d", patches, hook, tc.wantPatches, tc.wantHook)
			}
		})
	}
}

func TestToggleRedditEntityStatus_HookFailureSendsNothing(t *testing.T) {
	stub := &redditEntityStub{entities: map[string]map[string]any{"ad_groups/ag1": {"campaign_id": "t3_c", "configured_status": "ACTIVE"}}}
	d := redditEntityDispatcher(t, stub)
	_, err := d.ToggleRedditEntityStatus(context.Background(), "proj", model.ProviderRedditAds, splitRedditRow(""), model.RedditEntityAdGroup, "ag1", "PAUSED", "",
		func(context.Context) error { return errors.New("record failed") })
	patches, _ := stub.snapshot()
	if err == nil || len(patches) != 0 {
		t.Fatalf("err %v, patches %v", err, patches)
	}
}

func TestRedditToggleStatus_ActivateHoldsTheDeliberatelyPausedEntities(t *testing.T) {
	stub := &redditEntityStub{}
	d := redditEntityDispatcher(t, stub)
	row := splitRedditRow(`,"userPausedAdGroupIds":["ag2"],"userPausedAdIds":["ad1","gone"]`)
	if err := d.ToggleStatus(context.Background(), "proj", model.ProviderRedditAds, row, model.CampaignRunActive); err != nil {
		t.Fatalf("ToggleStatus: %v", err)
	}
	want := []string{"ads/ad2 ACTIVE", "ad_groups/ag1 ACTIVE", "campaigns/t3_c ACTIVE"}
	patches, _ := stub.snapshot()
	if strings.Join(patches, ",") != strings.Join(want, ",") {
		t.Fatalf("patches = %v, want %v", patches, want)
	}

	// PAUSE still cascades to everything, held or not.
	stub.resetPatches()
	if err := d.ToggleStatus(context.Background(), "proj", model.ProviderRedditAds, row, model.CampaignRunPaused); err != nil {
		t.Fatal(err)
	}
	patches, _ = stub.snapshot()
	if len(patches) != 5 {
		t.Fatalf("a pause must cascade to every entity, got %v", patches)
	}
}

func TestRedditToggleStatus_ActivateRefusesAHeldEntityThatIsActive(t *testing.T) {
	cases := []struct {
		name     string
		extra    string
		key      string
		status   string
		want     error
		campaign string
	}{
		{name: "held ad group active", extra: `,"userPausedAdGroupIds":["ag2"]`, key: "ad_groups/ag2", status: "ACTIVE", want: domain.ErrRedditHeldAdGroupActive},
		{name: "held ad active", extra: `,"userPausedAdIds":["ad2"]`, key: "ads/ad2", status: "ACTIVE", want: domain.ErrRedditHeldAdActive},
		{name: "held ad unrecognised status", extra: `,"userPausedAdIds":["ad2"]`, key: "ads/ad2", status: "PENDING"},
		// A held entity Reddit reports under another campaign fails closed, whatever its status.
		{name: "held ad group under another campaign", extra: `,"userPausedAdGroupIds":["ag2"]`, key: "ad_groups/ag2", status: "PAUSED", campaign: "t3_other", want: domain.ErrRedditEntityNotInCampaign},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			campaign := tc.campaign
			if campaign == "" {
				campaign = "t3_c"
			}
			stub := &redditEntityStub{entities: map[string]map[string]any{tc.key: {"campaign_id": campaign, "configured_status": tc.status}}}
			d := redditEntityDispatcher(t, stub)
			err := d.ToggleStatus(context.Background(), "proj", model.ProviderRedditAds, splitRedditRow(tc.extra), model.CampaignRunActive)
			if err == nil || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Fatalf("want %v, got %v", tc.want, err)
			}
			patches, _ := stub.snapshot()
			if len(patches) != 0 {
				t.Fatalf("nothing may be written, got %v", patches)
			}
		})
	}
}

// #910: a connection account id that cannot address a request is the connection's fault, so the
// per-entity lever, the held read before a campaign resume and the entity list each refuse with
// ErrConnectionNotUsable before any request, and nothing is written.
func TestRedditEntityReads_UnaddressableAccountIsTheConnections(t *testing.T) {
	stub := &redditEntityStub{}
	api := httptest.NewServer(stub.handler())
	t.Cleanup(api.Close)
	conn := activeRedditConn(goodRedditCreds)
	conn.AccountID = "t2/acct"
	d := NewRedditDispatcher(fakeConnReader{conn: conn}, identityEncryptor{},
		reddit.WithBaseURL(api.URL+"/api/v3"), reddit.WithTokenURL("http://127.0.0.1:0/token"))
	row := func(extra string) *model.Campaign {
		r := splitRedditRow(extra)
		r.Result = []byte(strings.Replace(string(r.Result), `"accountId":"t2_acct"`, `"accountId":"t2/acct"`, 1))
		return r
	}
	ctx := context.Background()
	_, toggleErr := d.ToggleRedditEntityStatus(ctx, "proj", model.ProviderRedditAds, row(""), model.RedditEntityAdGroup, "ag1", "PAUSED", "", nil)
	heldErr := d.ToggleStatus(ctx, "proj", model.ProviderRedditAds, row(`,"userPausedAdGroupIds":["ag2"]`), model.CampaignRunActive)
	_, listErr := d.ListRedditCampaignEntities(ctx, "proj", model.ProviderRedditAds, row(""))
	for name, err := range map[string]error{"entity toggle": toggleErr, "held read": heldErr, "entity list": listErr} {
		if !errors.Is(err, domain.ErrConnectionNotUsable) || !errors.Is(err, reddit.ErrInvalidAccountID) {
			t.Errorf("%s: want ErrConnectionNotUsable wrapping ErrInvalidAccountID, got %v", name, err)
		}
	}
	if patches, gets := stub.snapshot(); len(patches) != 0 || gets != 0 {
		t.Fatalf("an unaddressable account still reached Reddit: patches %v, gets %d", patches, gets)
	}
}
