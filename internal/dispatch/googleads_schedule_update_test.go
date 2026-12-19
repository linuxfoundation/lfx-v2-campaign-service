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
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

var _ service.ScheduleWriter = (*GoogleAdsDispatcher)(nil)

// gScheduleNow is the fake clock: 2026-12-19 15:00 UTC, which is 07:00 the same day in
// America/Los_Angeles, the fake account's zone.
var gScheduleNow = time.Date(2026, 12, 19, 15, 0, 0, 0, time.UTC)

type gScheduleFake struct {
	status, start, end string // campaign fields; "" omits the field
	timeZone           string
	mutateStatus       int    // 0 = 200 with the campaign echoed
	mutateBody         string // overrides the 200 body
}

// gScheduleDispatcher wires a GoogleAdsDispatcher to a fake Google Ads API and returns the bodies
// of every campaigns:mutate it received.
func gScheduleDispatcher(t *testing.T, f gScheduleFake) (*GoogleAdsDispatcher, func() []string) {
	t.Helper()
	var (
		mu      sync.Mutex
		mutates []string
	)
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"access_token":"tok","expires_in":3600,"token_type":"Bearer"}`)
	}))
	t.Cleanup(tokenSrv.Close)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "campaigns:mutate"):
			mu.Lock()
			mutates = append(mutates, string(body))
			mu.Unlock()
			if f.mutateStatus != 0 {
				w.WriteHeader(f.mutateStatus)
				_, _ = io.WriteString(w, `{"error":{"code":400,"status":"INVALID_ARGUMENT","details":[{"errors":[{"errorCode":{"campaignError":"CANNOT_SET_DATE_TO_PAST"}}]}]}}`)
				return
			}
			if f.mutateBody != "" {
				_, _ = io.WriteString(w, f.mutateBody)
				return
			}
			_, _ = io.WriteString(w, `{"results":[{"resourceName":"customers/1234567890/campaigns/777"}]}`)
		case strings.Contains(string(body), "customer.time_zone"):
			if f.timeZone == "" {
				_, _ = io.WriteString(w, `{"results":[{"customer":{}}]}`)
				return
			}
			_, _ = io.WriteString(w, `{"results":[{"customer":{"timeZone":"`+f.timeZone+`"}}]}`)
		default:
			c := map[string]string{"resourceName": "customers/1234567890/campaigns/777", "id": "777", "name": "n"}
			if f.status != "" {
				c["status"] = f.status
			}
			if f.start != "" {
				c["startDateTime"] = f.start
			}
			if f.end != "" {
				c["endDateTime"] = f.end
			}
			row, _ := json.Marshal(map[string]any{"campaign": c, "campaignBudget": map[string]any{}})
			_, _ = io.WriteString(w, `{"results":[`+string(row)+`]}`)
		}
	}))
	t.Cleanup(apiSrv.Close)
	d := NewGoogleAdsDispatcher(
		fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{},
		googleads.WithTokenURL(tokenSrv.URL), googleads.WithBaseURL(apiSrv.URL),
		googleads.WithClock(func() time.Time { return gScheduleNow }),
	)
	return d, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), mutates...)
	}
}

func gScheduleCampaign() *model.Campaign {
	return &model.Campaign{
		ID: "camp-1", Platform: model.ProviderGoogleAds, PlatformCampaignID: "777",
		Result:         settingsProvenance(),
		ConfigSnapshot: json.RawMessage(`{"startDate":"2026-12-01","endDate":"2027-01-15","budget":10}`),
	}
}

// liveFake is an ENABLED campaign that started on 1 Dec and ends 15 Jan, in Los Angeles time.
func liveFake() gScheduleFake {
	return gScheduleFake{status: "ENABLED", start: "2026-12-01 00:00:00", end: "2027-01-15 23:59:59", timeZone: "America/Los_Angeles"}
}

type gMutate struct {
	Operations []struct {
		UpdateMask string            `json:"updateMask"`
		Update     map[string]string `json:"update"`
	} `json:"operations"`
}

func decodeGMutate(t *testing.T, body string) gMutate {
	t.Helper()
	var m gMutate
	if err := json.Unmarshal([]byte(body), &m); err != nil || len(m.Operations) != 1 {
		t.Fatalf("mutate body %s: %v", body, err)
	}
	return m
}

func TestGoogleAdsWriteSchedule_EndOnlyMovesEndDateTimeAndRecordsIt(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsScheduleUpdateEnabled, "true")
	d, mutates := gScheduleDispatcher(t, liveFake())
	c := gScheduleCampaign()
	if err := d.WriteSchedule(context.Background(), "proj", model.ProviderGoogleAds, c, model.ScheduleChange{EndDate: "2027-02-28"}); err != nil {
		t.Fatalf("WriteSchedule: %v", err)
	}
	got := mutates()
	if len(got) != 1 {
		t.Fatalf("got %d mutates, want 1", len(got))
	}
	m := decodeGMutate(t, got[0])
	op := m.Operations[0]
	if op.UpdateMask != "end_date_time" || op.Update["endDateTime"] != "2027-02-28 23:59:59" ||
		op.Update["resourceName"] != "customers/1234567890/campaigns/777" {
		t.Fatalf("mutate = %+v", op)
	}
	if _, sent := op.Update["startDateTime"]; sent {
		t.Fatalf("an end-only change must not send startDateTime: %+v", op.Update)
	}
	if c.EndDate == nil || c.EndDate.Format("2006-01-02") != "2027-02-28" ||
		!strings.Contains(string(c.ConfigSnapshot), `"endDate":"2027-02-28"`) || !strings.Contains(string(c.ConfigSnapshot), `"startDate":"2026-12-01"`) {
		t.Fatalf("row not recorded: end=%v snapshot=%s", c.EndDate, c.ConfigSnapshot)
	}
}

func TestGoogleAdsWriteSchedule_StartMovesOnlyBeforeTheCampaignStarts(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsScheduleUpdateEnabled, "true")
	f := liveFake()
	f.start, f.end = "2027-01-05 00:00:00", "2027-01-31 23:59:59"
	d, mutates := gScheduleDispatcher(t, f)
	c := gScheduleCampaign()
	if err := d.WriteSchedule(context.Background(), "proj", model.ProviderGoogleAds, c, model.ScheduleChange{StartDate: "2027-01-10", EndDate: "2027-02-10"}); err != nil {
		t.Fatalf("WriteSchedule: %v", err)
	}
	got := mutates()
	if len(got) != 1 {
		t.Fatalf("got %d mutates, want 1", len(got))
	}
	op := decodeGMutate(t, got[0]).Operations[0]
	if op.UpdateMask != "start_date_time,end_date_time" || op.Update["startDateTime"] != "2027-01-10 00:00:00" || op.Update["endDateTime"] != "2027-02-10 23:59:59" {
		t.Fatalf("mutate = %+v", op)
	}
	if c.StartDate == nil || c.StartDate.Format("2006-01-02") != "2027-01-10" || !strings.Contains(string(c.ConfigSnapshot), `"startDate":"2027-01-10"`) {
		t.Fatalf("start not recorded: %v %s", c.StartDate, c.ConfigSnapshot)
	}
}

func TestGoogleAdsWriteSchedule_AlreadyHeldIsRecordedWithoutAWrite(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsScheduleUpdateEnabled, "true")
	d, mutates := gScheduleDispatcher(t, liveFake())
	c := gScheduleCampaign()
	// The start equals the current one, so it is not a start change even though it is past.
	if err := d.WriteSchedule(context.Background(), "proj", model.ProviderGoogleAds, c, model.ScheduleChange{StartDate: "2026-12-01", EndDate: "2027-01-15"}); err != nil {
		t.Fatalf("WriteSchedule: %v", err)
	}
	if n := len(mutates()); n != 0 {
		t.Fatalf("got %d mutates for dates Google already holds", n)
	}
	if c.EndDate == nil || c.EndDate.Format("2006-01-02") != "2027-01-15" {
		t.Fatalf("end not recorded: %v", c.EndDate)
	}
}

func TestGoogleAdsWriteSchedule_RefusalsWriteNothing(t *testing.T) {
	cases := []struct {
		name     string
		flag     string
		fake     func(*gScheduleFake)
		change   model.ScheduleChange
		sentinel error
		reason   string
	}{
		{name: "gate off", flag: "false", change: model.ScheduleChange{EndDate: "2027-02-28"}, sentinel: domain.ErrScheduleRejected, reason: constants.EnvGoogleAdsScheduleUpdateEnabled},
		{name: "gate not exactly true", flag: "TRUE", change: model.ScheduleChange{EndDate: "2027-02-28"}, sentinel: domain.ErrScheduleRejected, reason: "disabled"},
		{name: "not a date", change: model.ScheduleChange{EndDate: "2027-2-28"}, sentinel: domain.ErrScheduleRejected, reason: "calendar date"},
		{name: "end before requested start", fake: func(f *gScheduleFake) { f.start = "2027-01-05 00:00:00" },
			change: model.ScheduleChange{StartDate: "2027-02-01", EndDate: "2027-01-20"}, sentinel: domain.ErrScheduleRejected, reason: "before the start"},
		{name: "end before current start", fake: func(f *gScheduleFake) { f.start, f.end = "2027-01-05 00:00:00", "2027-01-31 23:59:59" },
			change: model.ScheduleChange{EndDate: "2027-01-02"}, sentinel: domain.ErrScheduleRejected, reason: "before the campaign's start"},
		{name: "past end", change: model.ScheduleChange{EndDate: "2026-12-18"}, sentinel: domain.ErrScheduleRejected, reason: "already past"},
		{name: "removed", fake: func(f *gScheduleFake) { f.status = "REMOVED" }, change: model.ScheduleChange{EndDate: "2027-02-28"}, sentinel: domain.ErrScheduleUnwritable, reason: "removed"},
		{name: "status unreported", fake: func(f *gScheduleFake) { f.status = "" }, change: model.ScheduleChange{EndDate: "2027-02-28"}, sentinel: domain.ErrScheduleUnwritable, reason: "status"},
		{name: "ended", fake: func(f *gScheduleFake) { f.end = "2026-12-10 23:59:59" }, change: model.ScheduleChange{EndDate: "2027-02-28"}, sentinel: domain.ErrScheduleUnwritable, reason: "already ended"},
		{name: "start change after start", change: model.ScheduleChange{StartDate: "2026-12-20", EndDate: "2027-02-28"}, sentinel: domain.ErrScheduleUnwritable, reason: "already started"},
		{name: "new start in the past", fake: func(f *gScheduleFake) { f.start = "2027-01-05 00:00:00" },
			change: model.ScheduleChange{StartDate: "2026-12-18", EndDate: "2027-02-28"}, sentinel: domain.ErrScheduleRejected, reason: "start date is already past"},
		{name: "start unreported", fake: func(f *gScheduleFake) { f.start = "" }, change: model.ScheduleChange{EndDate: "2027-02-28"}, sentinel: domain.ErrScheduleUnwritable, reason: "start"},
		{name: "time zone not reported", fake: func(f *gScheduleFake) { f.timeZone = "" }, change: model.ScheduleChange{EndDate: "2027-02-28"}, sentinel: domain.ErrScheduleUnwritable, reason: "time zone"},
		{name: "unknown time zone", fake: func(f *gScheduleFake) { f.timeZone = "Mars/Olympus_Mons" }, change: model.ScheduleChange{EndDate: "2027-02-28"}, sentinel: domain.ErrScheduleUnwritable, reason: "time zone"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			flag := tc.flag
			if flag == "" {
				flag = "true"
			}
			t.Setenv(constants.EnvGoogleAdsScheduleUpdateEnabled, flag)
			f := liveFake()
			if tc.fake != nil {
				tc.fake(&f)
			}
			d, mutates := gScheduleDispatcher(t, f)
			c := gScheduleCampaign()
			err := d.WriteSchedule(context.Background(), "proj", model.ProviderGoogleAds, c, tc.change)
			if !errors.Is(err, tc.sentinel) {
				t.Fatalf("err = %v, want %v", err, tc.sentinel)
			}
			if r := scheduleReason(err); !strings.Contains(r, tc.reason) {
				t.Fatalf("reason %q does not contain %q", r, tc.reason)
			}
			if n := len(mutates()); n != 0 {
				t.Fatalf("a refusal sent %d mutate(s)", n)
			}
			if c.EndDate != nil {
				t.Fatal("a refusal must not record an end date")
			}
		})
	}
}

func TestGoogleAdsWriteSchedule_TodayInTheAccountZoneIsNotPast(t *testing.T) {
	// 15:00 UTC on 19 Dec is still 19 Dec in Los Angeles but already 20 Dec in Auckland.
	t.Setenv(constants.EnvGoogleAdsScheduleUpdateEnabled, "true")
	d, _ := gScheduleDispatcher(t, liveFake())
	if err := d.WriteSchedule(context.Background(), "proj", model.ProviderGoogleAds, gScheduleCampaign(), model.ScheduleChange{EndDate: "2026-12-19"}); err != nil {
		t.Fatalf("today in the account's zone was refused: %v", err)
	}
	f := liveFake()
	f.timeZone = "Pacific/Auckland"
	d, mutates := gScheduleDispatcher(t, f)
	err := d.WriteSchedule(context.Background(), "proj", model.ProviderGoogleAds, gScheduleCampaign(), model.ScheduleChange{EndDate: "2026-12-19"})
	if !errors.Is(err, domain.ErrScheduleRejected) || len(mutates()) != 0 {
		t.Fatalf("yesterday in Auckland: err = %v, mutates = %d", err, len(mutates()))
	}
}

func TestGoogleAdsWriteSchedule_MutateOutcomes(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsScheduleUpdateEnabled, "true")
	t.Run("definite refusal is a 400 with nothing recorded", func(t *testing.T) {
		f := liveFake()
		f.mutateStatus = http.StatusBadRequest
		d, _ := gScheduleDispatcher(t, f)
		c := gScheduleCampaign()
		err := d.WriteSchedule(context.Background(), "proj", model.ProviderGoogleAds, c, model.ScheduleChange{EndDate: "2027-02-28"})
		if !errors.Is(err, domain.ErrScheduleRejected) || !strings.Contains(scheduleReason(err), "refused") || c.EndDate != nil {
			t.Fatalf("err = %v, end = %v", err, c.EndDate)
		}
	})
	t.Run("a 403 is not a refusal of the dates", func(t *testing.T) {
		f := liveFake()
		f.mutateStatus = http.StatusForbidden
		d, _ := gScheduleDispatcher(t, f)
		c := gScheduleCampaign()
		err := d.WriteSchedule(context.Background(), "proj", model.ProviderGoogleAds, c, model.ScheduleChange{EndDate: "2027-02-28"})
		if err == nil || errors.Is(err, domain.ErrScheduleRejected) || c.EndDate != nil {
			t.Fatalf("err = %v, end = %v; a permission fault must not blame the dates", err, c.EndDate)
		}
	})
	t.Run("a 2xx declaring resourceName twice is unconfirmed", func(t *testing.T) {
		f := liveFake()
		f.mutateBody = `{"results":[{"resourceName":"customers/1234567890/campaigns/778","resourceName":"customers/1234567890/campaigns/777"}]}`
		d, _ := gScheduleDispatcher(t, f)
		c := gScheduleCampaign()
		err := d.WriteSchedule(context.Background(), "proj", model.ProviderGoogleAds, c, model.ScheduleChange{EndDate: "2027-02-28"})
		var u interface{ Unconfirmed() bool }
		if !errors.As(err, &u) || !u.Unconfirmed() || c.EndDate != nil {
			t.Fatalf("err = %v, end = %v", err, c.EndDate)
		}
	})
	t.Run("a 2xx with a second result is unconfirmed", func(t *testing.T) {
		f := liveFake()
		f.mutateBody = `{"results":[{"resourceName":"customers/1234567890/campaigns/777"},{"resourceName":"customers/1234567890/campaigns/778"}]}`
		d, _ := gScheduleDispatcher(t, f)
		c := gScheduleCampaign()
		err := d.WriteSchedule(context.Background(), "proj", model.ProviderGoogleAds, c, model.ScheduleChange{EndDate: "2027-02-28"})
		var u interface{ Unconfirmed() bool }
		if !errors.As(err, &u) || !u.Unconfirmed() || c.EndDate != nil {
			t.Fatalf("err = %v, end = %v", err, c.EndDate)
		}
	})
	t.Run("a 2xx naming another campaign is unconfirmed", func(t *testing.T) {
		f := liveFake()
		f.mutateBody = `{"results":[{"resourceName":"customers/1234567890/campaigns/778"}]}`
		d, _ := gScheduleDispatcher(t, f)
		c := gScheduleCampaign()
		err := d.WriteSchedule(context.Background(), "proj", model.ProviderGoogleAds, c, model.ScheduleChange{EndDate: "2027-02-28"})
		var u interface{ Unconfirmed() bool }
		if !errors.As(err, &u) || !u.Unconfirmed() || c.EndDate != nil {
			t.Fatalf("err = %v, end = %v", err, c.EndDate)
		}
	})
}

func TestGoogleAdsWriteSchedule_ProvenanceRequired(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsScheduleUpdateEnabled, "true")
	d, mutates := gScheduleDispatcher(t, liveFake())
	c := gScheduleCampaign()
	c.Result = nil
	err := d.WriteSchedule(context.Background(), "proj", model.ProviderGoogleAds, c, model.ScheduleChange{EndDate: "2027-02-28"})
	if !errors.Is(err, domain.ErrCampaignProvenanceUnknown) || len(mutates()) != 0 {
		t.Fatalf("err = %v", err)
	}
}

// A malformed stored customer id is a connection defect, not another account, and nothing is read.
func TestGoogleAdsWriteSchedule_MalformedCustomerIDIsAConnectionDefect(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsScheduleUpdateEnabled, "true")
	conn := activeGoogleAdsConn(goodGoogleAdsCreds)
	conn.AccountID = "123-456-7890"
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: conn}, identityEncryptor{})
	c := gScheduleCampaign()
	c.Result = []byte(`{"customerId":"123-456-7890"}`)
	err := d.WriteSchedule(context.Background(), "proj", model.ProviderGoogleAds, c, model.ScheduleChange{EndDate: "2027-02-28"})
	if !errors.Is(err, domain.ErrConnectionNotUsable) || !errors.Is(err, domain.ErrProviderConfigInvalid) || errors.Is(err, domain.ErrCampaignAccountMismatch) {
		t.Fatalf("err = %v, want a connection defect, not an account mismatch", err)
	}
}
