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
	"sync"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

var _ service.ScheduleWriter = (*MetaDispatcher)(nil)

const (
	metaSchedCampaign = `{"id":"555","name":"n","status":"PAUSED","account_id":"777"}`
	metaSchedAdSet    = `{"id":"777","campaign_id":"555","status":"PAUSED","lifetime_budget":"30000","start_time":"2027-01-01T00:00:00+0000","end_time":"2027-01-31T15:59:59-0800"}`
)

// metaScheduleStub answers GET /555 with campaign, GET /777 with adSet and every POST with
// postStatus/postBody, recording each request. The clock reads 2027-01-10 12:00 UTC.
type metaScheduleStub struct {
	d    *MetaDispatcher
	mu   sync.Mutex
	seen []budgetRequest
}

func newMetaScheduleStub(t *testing.T, campaign, adSet string, postStatus int, postBody string) *metaScheduleStub {
	t.Helper()
	t.Setenv(constants.EnvMetaScheduleUpdateEnabled, "true")
	s := &metaScheduleStub{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.seen = append(s.seen, budgetRequest{Method: r.Method, Path: r.URL.Path, Body: string(body)})
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost:
			w.WriteHeader(postStatus)
			_, _ = io.WriteString(w, postBody)
		case r.URL.Path == "/555":
			_, _ = io.WriteString(w, campaign)
		case r.URL.Path == "/777" && adSet != "":
			_, _ = io.WriteString(w, adSet)
		default:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"gone","code":100,"error_subcode":33}}`)
		}
	}))
	t.Cleanup(srv.Close)
	s.d = NewMetaDispatcher(fakeConnReader{conn: activeMetaConn(goodMetaCreds)}, identityEncryptor{}, meta.WithBaseURL(srv.URL))
	s.d.settingsNow = func() time.Time { return time.Date(2027, 1, 10, 12, 0, 0, 0, time.UTC) }
	return s
}

func (s *metaScheduleStub) requests() []budgetRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]budgetRequest(nil), s.seen...)
}

func (s *metaScheduleStub) write(c *model.Campaign, end string) error {
	return s.d.WriteSchedule(context.Background(), "proj", model.ProviderMetaAds, c, model.ScheduleChange{EndDate: end})
}

func metaScheduleCampaign() *model.Campaign {
	c := metaBudgetCampaign()
	c.ConfigSnapshot = json.RawMessage(`{"endDate":"2027-01-31","budget":300}`)
	return c
}

func assertMetaEndRecorded(t *testing.T, c *model.Campaign, end string) {
	t.Helper()
	if c.EndDate == nil || c.EndDate.Format(time.DateOnly) != end {
		t.Errorf("row end = %v, want %s", c.EndDate, end)
	}
	var snap map[string]any
	if err := json.Unmarshal(c.ConfigSnapshot, &snap); err != nil || snap["endDate"] != end || snap["budget"] != float64(300) {
		t.Errorf("snapshot = %s (%v), want endDate %s and every other key kept", c.ConfigSnapshot, err, end)
	}
}

func TestMeta_WriteSchedule_PostsEndTimeOnTheAdSetOnly(t *testing.T) {
	for _, end := range []string{"2027-03-31", "2027-01-15", "2027-01-10"} {
		t.Run(end, func(t *testing.T) {
			s := newMetaScheduleStub(t, metaSchedCampaign, metaSchedAdSet, http.StatusOK, `{"success":true}`)
			c := metaScheduleCampaign()
			if err := s.write(c, end); err != nil {
				t.Fatalf("WriteSchedule: %v", err)
			}
			w := metaWrites(s.requests())
			if len(w) != 1 || w[0].Path != "/777" || w[0].Body != `{"end_time":"`+end+`T23:59:59+0000"}` {
				t.Fatalf("want one end_time POST to /777, got %+v", w)
			}
			assertMetaEndRecorded(t, c, end)
		})
	}
}

// An ad set with no end (Graph omits it, or reports it empty or as the epoch) can be given one.
func TestMeta_WriteSchedule_OpenEndedAdSetTakesAnEnd(t *testing.T) {
	for _, end := range []string{``, `,"end_time":""`, `,"end_time":"1969-12-31T16:00:00-0800"`} {
		s := newMetaScheduleStub(t, metaSchedCampaign,
			`{"id":"777","campaign_id":"555","status":"PAUSED","daily_budget":"5000","start_time":"2027-01-01T00:00:00+0000"`+end+`}`, http.StatusOK, `{"success":true}`)
		if err := s.write(metaScheduleCampaign(), "2027-02-28"); err != nil {
			t.Errorf("end %q: %v", end, err)
		}
		if n := len(metaWrites(s.requests())); n != 1 {
			t.Errorf("end %q: want one write, got %d", end, n)
		}
	}
}

// Meta echoes end_time in the account's time zone; the same instant is the same end. It is recorded
// with no write, and without the state rules, so a retry after a lost row update reconciles.
func TestMeta_WriteSchedule_SameEndIsRecordedWithoutAWrite(t *testing.T) {
	for _, campaign := range []string{metaSchedCampaign, `{"id":"555","status":"ARCHIVED","account_id":"777"}`} {
		s := newMetaScheduleStub(t, campaign, metaSchedAdSet, http.StatusOK, `{"success":true}`)
		c := metaScheduleCampaign()
		if err := s.write(c, "2027-01-31"); err != nil {
			t.Fatalf("WriteSchedule: %v", err)
		}
		assertNoMetaWrite(t, s.requests())
		assertMetaEndRecorded(t, c, "2027-01-31")
	}
}

func TestMeta_WriteSchedule_RefusalsWriteNothing(t *testing.T) {
	adSet := func(start, end string) string {
		return `{"id":"777","campaign_id":"555","status":"ACTIVE","start_time":` + start + `,"end_time":` + end + `}`
	}
	const start, stop = `"2027-01-01T00:00:00+0000"`, `"2027-01-31T23:59:59+0000"`
	for _, tc := range []struct {
		name, campaign, adSet, end string
		want                       error
	}{
		{"archived", `{"id":"555","status":"ARCHIVED","account_id":"777"}`, metaSchedAdSet, "2027-03-31", domain.ErrScheduleUnwritable},
		{"deleted", `{"id":"555","status":"DELETED","account_id":"777"}`, metaSchedAdSet, "2027-03-31", domain.ErrScheduleUnwritable},
		{"status not reported", `{"id":"555","account_id":"777"}`, metaSchedAdSet, "2027-03-31", domain.ErrScheduleUnwritable},
		{"ad set archived under a live campaign", metaSchedCampaign, `{"id":"777","campaign_id":"555","status":"ARCHIVED","start_time":"2027-01-01T00:00:00+0000"}`, "2027-03-31", domain.ErrScheduleUnwritable},
		{"ad set status not reported", metaSchedCampaign, `{"id":"777","campaign_id":"555","start_time":"2027-01-01T00:00:00+0000"}`, "2027-03-31", domain.ErrScheduleUnwritable},
		{"another account upstream", `{"id":"555","status":"PAUSED","account_id":"999"}`, metaSchedAdSet, "2027-03-31", domain.ErrCampaignAccountMismatch},
		{"ad set of another campaign", metaSchedCampaign, `{"id":"777","campaign_id":"999"}`, "2027-03-31", domain.ErrScheduleUnwritable},
		{"ad set gone", metaSchedCampaign, "", "2027-03-31", domain.ErrScheduleUnwritable},
		{"start not reported", metaSchedCampaign, adSet("null", stop), "2027-03-31", domain.ErrScheduleUnwritable},
		{"end unreadable", metaSchedCampaign, adSet(start, `"soon"`), "2027-03-31", domain.ErrScheduleUnwritable},
		{"already ended", metaSchedCampaign, adSet(start, `"2027-01-09T23:59:59+0000"`), "2027-03-31", domain.ErrScheduleUnwritable},
		{"new end past", metaSchedCampaign, metaSchedAdSet, "2027-01-09", domain.ErrScheduleRejected},
		{"new end before a future start", metaSchedCampaign, adSet(`"2027-01-20T00:00:00+0000"`, stop), "2027-01-15", domain.ErrScheduleRejected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newMetaScheduleStub(t, tc.campaign, tc.adSet, http.StatusOK, `{"success":true}`)
			c := metaScheduleCampaign()
			err := s.write(c, tc.end)
			if !errors.Is(err, tc.want) {
				t.Fatalf("want %v, got %v", tc.want, err)
			}
			assertNoMetaWrite(t, s.requests())
			if c.EndDate != nil {
				t.Error("a refusal must not record an end")
			}
		})
	}
}

func TestMeta_WriteSchedule_RowAndRequestRefusalsBeforeAnyCall(t *testing.T) {
	for _, tc := range []struct {
		name, result, end, gate string
		want                    error
	}{
		{"gate off", `{"AccountID":"act_777","AdSetID":"777"}`, "2027-03-31", "TRUE", domain.ErrScheduleRejected},
		{"no provenance", `{"AdSetID":"777"}`, "2027-03-31", "true", domain.ErrCampaignProvenanceUnknown},
		{"foreign account", `{"AccountID":"act_999","AdSetID":"777"}`, "2027-03-31", "true", domain.ErrCampaignAccountMismatch},
		{"no recorded ad set", `{"AccountID":"act_777"}`, "2027-03-31", "true", domain.ErrScheduleUnwritable},
		{"ad set id that cannot address a path", `{"AccountID":"act_777","AdSetID":"7/../x"}`, "2027-03-31", "true", domain.ErrScheduleUnwritable},
		{"not a calendar date", `{"AccountID":"act_777","AdSetID":"777"}`, "2027-02-30", "true", domain.ErrScheduleRejected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newMetaScheduleStub(t, metaSchedCampaign, metaSchedAdSet, http.StatusOK, `{"success":true}`)
			t.Setenv(constants.EnvMetaScheduleUpdateEnabled, tc.gate)
			c := metaScheduleCampaign()
			c.Result = []byte(tc.result)
			if err := s.write(c, tc.end); !errors.Is(err, tc.want) {
				t.Fatalf("want %v, got %v", tc.want, err)
			}
			if n := len(s.requests()); n != 0 {
				t.Errorf("want no request, got %d", n)
			}
		})
	}
}

func TestMeta_WriteSchedule_WriteFailures(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		body        string
		rejected    bool
		unconfirmed bool
	}{
		{"Meta refuses the date", 400, `{"error":{"message":"m","code":100}}`, true, false},
		{"token fault changes nothing and blames no date", 400, `{"error":{"message":"m","code":190}}`, false, false},
		{"5xx may have applied", 500, `{"error":{"message":"m","code":1}}`, false, true},
		{"a 2xx that does not confirm", 200, `{"success":false}`, false, true},
		{"throttle may have applied", 400, `{"error":{"message":"m","code":17}}`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newMetaScheduleStub(t, metaSchedCampaign, metaSchedAdSet, tc.status, tc.body)
			c := metaScheduleCampaign()
			err := s.write(c, "2027-03-31")
			if err == nil {
				t.Fatal("want an error")
			}
			var u interface{ Unconfirmed() bool }
			if got := errors.As(err, &u) && u.Unconfirmed(); got != tc.unconfirmed {
				t.Errorf("unconfirmed = %v, want %v (%v)", got, tc.unconfirmed, err)
			}
			if got := errors.Is(err, domain.ErrScheduleRejected); got != tc.rejected {
				t.Errorf("rejected = %v, want %v (%v)", got, tc.rejected, err)
			}
			if n := len(metaWrites(s.requests())); n != 1 {
				t.Errorf("the write must be sent once, got %d", n)
			}
			if c.EndDate != nil {
				t.Error("an unconfirmed or refused end must not be recorded")
			}
		})
	}
}
