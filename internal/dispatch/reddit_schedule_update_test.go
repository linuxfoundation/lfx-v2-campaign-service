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

const (
	redditSchedCampaignPath = "/api/v3/campaigns/t3_c"
	redditSchedCommPath     = "/api/v3/ad_groups/t5_comm"
	redditSchedKwPath       = "/api/v3/ad_groups/t5_kw"
	redditSchedNewEndWire   = "2027-03-31T00:00:00+00:00"

	// A CBO-off campaign as CreateCampaign leaves it: no budget and no flight of its own (#1173).
	redditSchedCBOOffAsCreated = "CBO off, as created with ad-group budgets"
)

// redditSchedCampaign is a live campaign as CreateCampaign leaves it: CBO on, LIFETIME_SPEND
// $1000, 2027-01-01 to 2027-02-01. The stub's clock is 2027-01-15.
func redditSchedCampaign(mut func(map[string]any)) string {
	c := map[string]any{
		"id": "t3_c", "ad_account_id": "t2_acct", "configured_status": "ACTIVE",
		"is_campaign_budget_optimization": true, "goal_type": "LIFETIME_SPEND", "goal_value": 1_000_000_000,
		"start_time": "2027-01-01T00:00:00+00:00", "end_time": "2027-02-01T00:00:00+00:00",
	}
	if mut != nil {
		mut(c)
	}
	b, _ := json.Marshal(map[string]any{"data": c})
	return string(b)
}

func redditSchedAdGroup(id, campaignID, end string) string {
	return `{"data":{"id":"` + id + `","ad_account_id":"t2_acct","campaign_id":"` + campaignID + `","start_time":"2027-01-01T00:00:00+00:00","end_time":"` + end + `"}}`
}

// redditScheduleStub answers GETs from gets (by path; absent is a 404) and PATCHes with
// patchStatus (by path; absent is 200 with an empty object), recording every request.
type redditScheduleStub struct {
	d    *RedditDispatcher
	mu   sync.Mutex
	seen []budgetRequest
}

func newRedditScheduleStub(t *testing.T, gets map[string]string, patchStatus map[string]int) *redditScheduleStub {
	t.Helper()
	t.Setenv(constants.EnvRedditScheduleUpdateEnabled, "true")
	s := &redditScheduleStub{}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.seen = append(s.seen, budgetRequest{Method: r.Method, Path: r.URL.Path, Body: string(body)})
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPatch {
			if st, ok := patchStatus[r.URL.Path]; ok {
				w.WriteHeader(st)
			}
			_, _ = io.WriteString(w, `{"data":{}}`)
			return
		}
		b, ok := gets[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{}`)
			return
		}
		_, _ = io.WriteString(w, b)
	}))
	t.Cleanup(api.Close)
	tok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600})
	}))
	t.Cleanup(tok.Close)
	s.d = NewRedditDispatcher(
		fakeConnReader{conn: activeRedditConn(goodRedditCreds)}, identityEncryptor{},
		reddit.WithBaseURL(api.URL+"/api/v3"), reddit.WithTokenURL(tok.URL),
		reddit.WithNowFunc(func() time.Time { return time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC) }),
	)
	return s
}

func (s *redditScheduleStub) patchPaths() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, r := range s.seen {
		if r.Method == http.MethodPatch {
			out = append(out, r.Path)
			if r.Body != `{"data":{"end_time":"`+redditSchedNewEndWire+`"}}` {
				out = append(out, "UNEXPECTED BODY "+r.Body)
			}
		}
	}
	return out
}

// redditSplitScheduleRow is a split create's row (#807): a communities and a keywords ad group.
func redditSplitScheduleRow() *model.Campaign {
	return &model.Campaign{
		ID: "camp-1", Platform: model.ProviderRedditAds, PlatformCampaignID: "t3_c",
		Result:         json.RawMessage(`{"accountId":"t2_acct","adGroups":[{"name":"x | Communities","id":"t5_comm","targeting":"communities"},{"name":"x | Keywords","id":"t5_kw","targeting":"keywords"}]}`),
		ConfigSnapshot: json.RawMessage(`{"endDate":"2027-02-01","budget":1000}`),
	}
}

func redditSchedGets(campaign string) map[string]string {
	return map[string]string{
		redditSchedCampaignPath: campaign,
		redditSchedCommPath:     redditSchedAdGroup("t5_comm", "t3_c", "2027-02-01T00:00:00+00:00"),
		redditSchedKwPath:       redditSchedAdGroup("t5_kw", "t3_c", "2027-02-01T00:00:00+00:00"),
	}
}

func writeRedditSchedule(s *redditScheduleStub, c *model.Campaign, end string) error {
	return s.d.WriteSchedule(context.Background(), "proj", model.ProviderRedditAds, c, model.ScheduleChange{EndDate: end})
}

func TestReddit_WriteSchedule_LaterEndMovesCampaignThenEveryAdGroup(t *testing.T) {
	s := newRedditScheduleStub(t, redditSchedGets(redditSchedCampaign(nil)), nil)
	row := redditSplitScheduleRow()
	if err := writeRedditSchedule(s, row, "2027-03-31"); err != nil {
		t.Fatalf("WriteSchedule: %v", err)
	}
	got := s.patchPaths()
	want := []string{redditSchedCampaignPath, redditSchedCommPath, redditSchedKwPath}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("PATCHes = %v, want %v", got, want)
	}
	if row.EndDate == nil || row.EndDate.Format("2006-01-02") != "2027-03-31" || !strings.Contains(string(row.ConfigSnapshot), `"endDate":"2027-03-31"`) {
		t.Errorf("row not recorded: end=%v snapshot=%s", row.EndDate, row.ConfigSnapshot)
	}
}

func TestReddit_WriteSchedule_EarlierEndMovesAdGroupsFirst(t *testing.T) {
	gets := redditSchedGets(redditSchedCampaign(func(c map[string]any) { c["end_time"] = "2027-06-01T00:00:00+00:00" }))
	s := newRedditScheduleStub(t, gets, nil)
	if err := writeRedditSchedule(s, redditSplitScheduleRow(), "2027-03-31"); err != nil {
		t.Fatalf("WriteSchedule: %v", err)
	}
	want := []string{redditSchedCommPath, redditSchedKwPath, redditSchedCampaignPath}
	if got := s.patchPaths(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("PATCHes = %v, want %v", got, want)
	}
}

func TestReddit_WriteSchedule_SameEndReconcilesWithoutAWrite(t *testing.T) {
	end := redditSchedNewEndWire
	gets := map[string]string{
		// ARCHIVED and past rules are not applied to a no-op: a retry after a confirmed write reconciles.
		redditSchedCampaignPath: redditSchedCampaign(func(c map[string]any) { c["end_time"] = end; c["configured_status"] = "ARCHIVED" }),
		redditSchedCommPath:     redditSchedAdGroup("t5_comm", "t3_c", end),
		redditSchedKwPath:       redditSchedAdGroup("t5_kw", "t3_c", "2027-03-31T00:00:00Z"),
	}
	s := newRedditScheduleStub(t, gets, nil)
	row := redditSplitScheduleRow()
	if err := writeRedditSchedule(s, row, "2027-03-31"); err != nil {
		t.Fatalf("WriteSchedule: %v", err)
	}
	if p := s.patchPaths(); len(p) != 0 {
		t.Fatalf("no-op still wrote: %v", p)
	}
	if row.EndDate == nil {
		t.Error("the end was not recorded")
	}
}

// The status rule is closed (#910): PAUSED is written like ACTIVE, and an unrecognised status
// still reconciles an end Reddit already holds everywhere, because that runs before the rule.
func TestReddit_WriteSchedule_StatusRuleIsClosedButKeepsTheNoOp(t *testing.T) {
	t.Run("paused is written", func(t *testing.T) {
		s := newRedditScheduleStub(t, redditSchedGets(redditSchedCampaign(func(c map[string]any) { c["configured_status"] = "PAUSED" })), nil)
		if err := writeRedditSchedule(s, redditSplitScheduleRow(), "2027-03-31"); err != nil {
			t.Fatalf("WriteSchedule: %v", err)
		}
		if p := s.patchPaths(); len(p) != 3 {
			t.Fatalf("PATCHes = %v, want 3", p)
		}
	})
	t.Run("unrecognised status still reconciles", func(t *testing.T) {
		end := redditSchedNewEndWire
		gets := map[string]string{
			redditSchedCampaignPath: redditSchedCampaign(func(c map[string]any) { c["end_time"] = end; c["configured_status"] = "PENDING_REVIEW" }),
			redditSchedCommPath:     redditSchedAdGroup("t5_comm", "t3_c", end),
			redditSchedKwPath:       redditSchedAdGroup("t5_kw", "t3_c", end),
		}
		s := newRedditScheduleStub(t, gets, nil)
		row := redditSplitScheduleRow()
		if err := writeRedditSchedule(s, row, "2027-03-31"); err != nil {
			t.Fatalf("WriteSchedule: %v", err)
		}
		if p := s.patchPaths(); len(p) != 0 {
			t.Fatalf("no-op still wrote: %v", p)
		}
		if row.EndDate == nil {
			t.Error("the end was not recorded")
		}
	})
}

func TestReddit_WriteSchedule_RetryAfterPartialWriteSkipsEntitiesAlreadyMoved(t *testing.T) {
	gets := redditSchedGets(redditSchedCampaign(func(c map[string]any) { c["end_time"] = redditSchedNewEndWire }))
	s := newRedditScheduleStub(t, gets, nil)
	if err := writeRedditSchedule(s, redditSplitScheduleRow(), "2027-03-31"); err != nil {
		t.Fatalf("WriteSchedule: %v", err)
	}
	want := []string{redditSchedCommPath, redditSchedKwPath}
	if got := s.patchPaths(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("PATCHes = %v, want %v", got, want)
	}
}

func TestReddit_WriteSchedule_RefusalsBeforeAnyWrite(t *testing.T) {
	for _, tc := range []struct {
		name     string
		gets     map[string]string
		row      func() *model.Campaign
		end      string
		sentinel error
	}{
		{"not a date", redditSchedGets(redditSchedCampaign(nil)), redditSplitScheduleRow, "2027-02-30", domain.ErrScheduleRejected},
		{"past", redditSchedGets(redditSchedCampaign(nil)), redditSplitScheduleRow, "2027-01-10", domain.ErrScheduleRejected},
		{"not after the start", redditSchedGets(redditSchedCampaign(func(c map[string]any) { c["start_time"] = "2027-04-01T00:00:00+00:00" })), redditSplitScheduleRow, "2027-03-31", domain.ErrScheduleRejected},
		{"lifetime under $5 a day for the longer flight", redditSchedGets(redditSchedCampaign(func(c map[string]any) { c["goal_value"] = 300_000_000 })), redditSplitScheduleRow, "2027-03-31", domain.ErrScheduleRejected},
		{"goal_type unreported for a longer flight", redditSchedGets(redditSchedCampaign(func(c map[string]any) { c["goal_value"] = 300_000_000; delete(c, "goal_type") })), redditSplitScheduleRow, "2027-03-31", domain.ErrScheduleUnwritable},
		{"unknown goal_type for a longer flight", redditSchedGets(redditSchedCampaign(func(c map[string]any) { c["goal_type"] = "WEEKLY_SPEND" })), redditSplitScheduleRow, "2027-03-31", domain.ErrScheduleUnwritable},
		{"zero lifetime budget for a longer flight", redditSchedGets(redditSchedCampaign(func(c map[string]any) { c["goal_value"] = 0 })), redditSplitScheduleRow, "2027-03-31", domain.ErrScheduleUnwritable},
		{"negative lifetime budget for a longer flight", redditSchedGets(redditSchedCampaign(func(c map[string]any) { c["goal_value"] = -1_000_000 })), redditSplitScheduleRow, "2027-03-31", domain.ErrScheduleUnwritable},
		{"lifetime budget unreported for a longer flight", redditSchedGets(redditSchedCampaign(func(c map[string]any) { delete(c, "goal_value") })), redditSplitScheduleRow, "2027-03-31", domain.ErrScheduleUnwritable},
		{"archived", redditSchedGets(redditSchedCampaign(func(c map[string]any) { c["configured_status"] = "ARCHIVED" })), redditSplitScheduleRow, "2027-03-31", domain.ErrScheduleUnwritable},
		{"deleted", redditSchedGets(redditSchedCampaign(func(c map[string]any) { c["configured_status"] = "DELETED" })), redditSplitScheduleRow, "2027-03-31", domain.ErrScheduleUnwritable},
		{"status blank", redditSchedGets(redditSchedCampaign(func(c map[string]any) { c["configured_status"] = "" })), redditSplitScheduleRow, "2027-03-31", domain.ErrScheduleUnwritable},
		{"status unrecognised", redditSchedGets(redditSchedCampaign(func(c map[string]any) { c["configured_status"] = "PENDING_REVIEW" })), redditSplitScheduleRow, "2027-03-31", domain.ErrScheduleUnwritable},
		{"status unreported", redditSchedGets(redditSchedCampaign(func(c map[string]any) { delete(c, "configured_status") })), redditSplitScheduleRow, "2027-03-31", domain.ErrScheduleUnwritable},
		{"ended", redditSchedGets(redditSchedCampaign(func(c map[string]any) { c["end_time"] = "2027-01-10T00:00:00+00:00" })), redditSplitScheduleRow, "2027-03-31", domain.ErrScheduleUnwritable},
		{"start unreported", redditSchedGets(redditSchedCampaign(func(c map[string]any) { delete(c, "start_time") })), redditSplitScheduleRow, "2027-03-31", domain.ErrScheduleUnwritable},
		{"CBO off", redditSchedGets(redditSchedCampaign(func(c map[string]any) { c["is_campaign_budget_optimization"] = false })), redditSplitScheduleRow, "2027-03-31", domain.ErrScheduleUnwritable},
		{redditSchedCBOOffAsCreated, redditSchedGets(redditSchedCampaign(func(c map[string]any) {
			c["is_campaign_budget_optimization"] = false
			for _, k := range []string{"goal_type", "goal_value", "start_time", "end_time"} {
				delete(c, k)
			}
		})), redditSplitScheduleRow, "2027-03-31", domain.ErrScheduleUnwritable},
		{"ad group gone", map[string]string{redditSchedCampaignPath: redditSchedCampaign(nil), redditSchedCommPath: redditSchedAdGroup("t5_comm", "t3_c", "2027-02-01T00:00:00+00:00")}, redditSplitScheduleRow, "2027-03-31", domain.ErrScheduleUnwritable},
		{"ad group of another campaign", map[string]string{redditSchedCampaignPath: redditSchedCampaign(nil), redditSchedCommPath: redditSchedAdGroup("t5_comm", "t3_other", "2027-02-01T00:00:00+00:00"), redditSchedKwPath: redditSchedAdGroup("t5_kw", "t3_c", "x")}, redditSplitScheduleRow, "2027-03-31", domain.ErrScheduleUnwritable},
		{"adopted row records no ad group", redditSchedGets(redditSchedCampaign(nil)), func() *model.Campaign {
			r := redditSplitScheduleRow()
			r.Result = json.RawMessage(`{"accountId":"t2_acct","adopted":true}`)
			return r
		}, "2027-03-31", domain.ErrScheduleUnwritable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newRedditScheduleStub(t, tc.gets, nil)
			row := tc.row()
			err := writeRedditSchedule(s, row, tc.end)
			if !errors.Is(err, tc.sentinel) {
				t.Fatalf("want %v, got %v", tc.sentinel, err)
			}
			var r interface{ ScheduleRefusalReason() string }
			if !errors.As(err, &r) || r.ScheduleRefusalReason() == "" {
				t.Errorf("no client-safe reason: %v", err)
			} else if tc.name == redditSchedCBOOffAsCreated && !strings.Contains(r.ScheduleRefusalReason(), "campaign budget optimization is off or unreported") {
				t.Errorf("reason = %q, want the CBO-off one", r.ScheduleRefusalReason())
			}
			if p := s.patchPaths(); len(p) != 0 {
				t.Fatalf("refusal still wrote: %v", p)
			}
			if row.EndDate != nil {
				t.Error("a refusal recorded an end")
			}
		})
	}
}

// A shorter flight is never held to the floor, so neither an unreported goal_type nor a
// non-positive budget refuses it: a campaign already under the floor can still be shortened.
func TestReddit_WriteSchedule_ShorterFlightSkipsTheFloor(t *testing.T) {
	gets := redditSchedGets(redditSchedCampaign(func(c map[string]any) {
		c["end_time"] = "2027-06-01T00:00:00+00:00"
		c["goal_value"] = 0
		delete(c, "goal_type")
	}))
	s := newRedditScheduleStub(t, gets, nil)
	if err := writeRedditSchedule(s, redditSplitScheduleRow(), "2027-03-31"); err != nil {
		t.Fatalf("WriteSchedule: %v", err)
	}
}

func TestReddit_WriteSchedule_GateOffAndProvenanceBeforeAnyCall(t *testing.T) {
	s := newRedditScheduleStub(t, redditSchedGets(redditSchedCampaign(nil)), nil)
	t.Setenv(constants.EnvRedditScheduleUpdateEnabled, "TRUE")
	err := writeRedditSchedule(s, redditSplitScheduleRow(), "2027-03-31")
	if !errors.Is(err, domain.ErrScheduleRejected) || !strings.Contains(err.Error(), "gate off") {
		t.Fatalf("gate off: %v", err)
	}
	t.Setenv(constants.EnvRedditScheduleUpdateEnabled, "true")
	row := redditSplitScheduleRow()
	row.Result = json.RawMessage(`{"adGroups":[{"id":"t5_comm"}]}`)
	if err := writeRedditSchedule(s, row, "2027-03-31"); !errors.Is(err, domain.ErrCampaignProvenanceUnknown) {
		t.Fatalf("provenance: %v", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.seen) != 0 {
		t.Fatalf("Reddit was contacted: %+v", s.seen)
	}
}

func TestReddit_WriteSchedule_WriteOutcomes(t *testing.T) {
	t.Run("first write refused definitely is a 400 with nothing changed", func(t *testing.T) {
		s := newRedditScheduleStub(t, redditSchedGets(redditSchedCampaign(nil)), map[string]int{redditSchedCampaignPath: http.StatusBadRequest})
		err := writeRedditSchedule(s, redditSplitScheduleRow(), "2027-03-31")
		if !errors.Is(err, domain.ErrScheduleRejected) || reddit.IsOutcomeUnconfirmed(err) {
			t.Fatalf("want a definite rejection, got %v", err)
		}
	})
	t.Run("first write 5xx is unconfirmed", func(t *testing.T) {
		s := newRedditScheduleStub(t, redditSchedGets(redditSchedCampaign(nil)), map[string]int{redditSchedCampaignPath: http.StatusBadGateway})
		err := writeRedditSchedule(s, redditSplitScheduleRow(), "2027-03-31")
		var u interface{ Unconfirmed() bool }
		if !errors.As(err, &u) || !u.Unconfirmed() {
			t.Fatalf("want unconfirmed, got %v", err)
		}
	})
	t.Run("a definite refusal after an applied write is unconfirmed (partially applied)", func(t *testing.T) {
		s := newRedditScheduleStub(t, redditSchedGets(redditSchedCampaign(nil)), map[string]int{redditSchedKwPath: http.StatusBadRequest})
		row := redditSplitScheduleRow()
		err := writeRedditSchedule(s, row, "2027-03-31")
		var u interface{ Unconfirmed() bool }
		if !errors.As(err, &u) || !u.Unconfirmed() || !strings.Contains(err.Error(), "partially applied") {
			t.Fatalf("want partially-applied unconfirmed, got %v", err)
		}
		if row.EndDate != nil {
			t.Error("an unconfirmed write recorded the end")
		}
	})
}
