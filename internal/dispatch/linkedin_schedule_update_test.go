// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// ─── end-date update lever (#873) ───

// liScheduleNow is mid-flight of liCampaignJSON's campaign (1 Aug through 16 Aug 2026).
func liScheduleNow() time.Time { return time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC) }

const (
	liGroupPath = "/adAccounts/123456789/adCampaignGroups/42"
	// liGroupOpen is group 42 with no end: it covers any campaign end, so no widening is needed.
	liGroupOpen = `{"id":42,"name":"Events | KubeCon EU 2026 | cncf | b-1","runSchedule":{"start":1785542400000}}`
	// liScheduleSnapshot is a LinkedIn row's snapshot as the create records it.
	liScheduleSnapshot = `{"budgetUsd":100,"startDate":"2026-08-01","endDate":"2026-08-16","variants":[{"headline":"KubeCon"}]}`
)

func liScheduleRow() *model.Campaign {
	row := liRow()
	row.ConfigSnapshot = json.RawMessage(liScheduleSnapshot)
	return row
}

// liScheduleAPI answers campaign 777 and group 42 by method and path, and records every request.
type liScheduleAPI struct {
	mu            sync.Mutex
	campaign      string
	group         string
	writeStatus   int
	groupWrite    int
	seen          []budgetRequest
	campaignPosts int
}

func (a *liScheduleAPI) start(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		a.mu.Lock()
		defer a.mu.Unlock()
		a.seen = append(a.seen, budgetRequest{Method: r.Method, Path: r.URL.Path, Body: string(body)})
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, liCampaignPath) && r.Method == http.MethodGet:
			_, _ = io.WriteString(w, a.campaign)
		case strings.HasSuffix(r.URL.Path, liCampaignPath):
			a.campaignPosts++
			status := a.writeStatus
			if status == 0 {
				status = http.StatusNoContent
			}
			w.WriteHeader(status)
			if status >= 400 {
				_, _ = io.WriteString(w, `{"message":"upstream text"}`)
			}
		case strings.HasSuffix(r.URL.Path, liGroupPath) && r.Method == http.MethodGet:
			_, _ = io.WriteString(w, a.group)
		case strings.HasSuffix(r.URL.Path, liGroupPath):
			status := a.groupWrite
			if status == 0 {
				status = http.StatusNoContent
				// A widening LinkedIn applied: the group now ends where the write said.
				var p struct {
					Patch struct {
						RunSchedule struct {
							Set struct {
								End int64 `json:"end"`
							} `json:"$set"`
						} `json:"runSchedule"`
					} `json:"patch"`
				}
				if json.Unmarshal(body, &p) == nil && p.Patch.RunSchedule.Set.End > 0 {
					a.group = fmt.Sprintf(`{"id":42,"name":"Events | KubeCon EU 2026 | cncf | b-1","runSchedule":{"start":1785542400000,"end":%d}}`, p.Patch.RunSchedule.Set.End)
				}
			}
			w.WriteHeader(status)
		case strings.HasSuffix(r.URL.Path, "/adAccounts/123456789/adCampaigns"):
			_, _ = io.WriteString(w, `{"elements":[],"metadata":{}}`)
		default:
			w.WriteHeader(http.StatusTeapot)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// posts is the number of campaign writes the fake answered, read under its lock.
func (a *liScheduleAPI) posts() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.campaignPosts
}

func (a *liScheduleAPI) requests() []budgetRequest {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]budgetRequest(nil), a.seen...)
}

func liScheduleDispatcher(t *testing.T, a *liScheduleAPI) *LinkedInDispatcher {
	t.Helper()
	if a.campaign == "" {
		a.campaign = liCampaignJSON()
	}
	if a.group == "" {
		a.group = liGroupOpen
	}
	return NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{},
		linkedin.WithBaseURL(a.start(t)), linkedin.WithClock(liScheduleNow))
}

func writeLISchedule(d *LinkedInDispatcher, row *model.Campaign, endDate string) error {
	return d.WriteSchedule(context.Background(), "proj", model.ProviderLinkedInAds, row, model.ScheduleChange{EndDate: endDate})
}

func scheduleReason(err error) string {
	var r interface{ ScheduleRefusalReason() string }
	if errors.As(err, &r) {
		return r.ScheduleRefusalReason()
	}
	return ""
}

func TestLinkedIn_WriteSchedule_WritesTheEndAndRecordsIt(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsScheduleUpdateEnabled, "true")
	api := &liScheduleAPI{}
	d := liScheduleDispatcher(t, api)
	row := liScheduleRow()
	if err := writeLISchedule(d, row, "2026-08-31"); err != nil {
		t.Fatalf("WriteSchedule: %v", err)
	}
	if api.posts() != 1 {
		t.Fatalf("campaign writes = %d, want 1 (%+v)", api.posts(), api.requests())
	}
	if row.EndDate == nil || !row.EndDate.Equal(time.Date(2026, 8, 31, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("row end_date = %v, want 2026-08-31", row.EndDate)
	}
	var snap map[string]json.RawMessage
	if err := json.Unmarshal(row.ConfigSnapshot, &snap); err != nil {
		t.Fatal(err)
	}
	if string(snap["endDate"]) != `"2026-08-31"` {
		t.Errorf("snapshot endDate = %s", snap["endDate"])
	}
	if string(snap["startDate"]) != `"2026-08-01"` || string(snap["budgetUsd"]) != "100" || snap["variants"] == nil {
		t.Errorf("the rest of the snapshot must be kept: %s", row.ConfigSnapshot)
	}
}

// A group ending before the new end is widened to it first, then the campaign is written.
func TestLinkedIn_WriteSchedule_WidensAnEarlierGroupFirst(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsScheduleUpdateEnabled, "true")
	api := &liScheduleAPI{group: `{"id":42,"name":"Events | KubeCon EU 2026 | cncf | b-1","runSchedule":{"start":1785542400000,"end":1786924799999}}`}
	d := liScheduleDispatcher(t, api)
	if err := writeLISchedule(d, liScheduleRow(), "2026-08-31"); err != nil {
		t.Fatalf("WriteSchedule: %v", err)
	}
	var posts []string
	for _, r := range api.requests() {
		if r.Method == http.MethodPost {
			posts = append(posts, r.Path)
		}
	}
	if len(posts) != 2 || !strings.HasSuffix(posts[0], liGroupPath) || !strings.HasSuffix(posts[1], liCampaignPath) {
		t.Fatalf("writes = %v, want the group widened, then the campaign", posts)
	}
}

// A snapshot a caller replaced with a non-object is left alone; the column still records the end.
func TestLinkedIn_WriteSchedule_NonObjectSnapshotKeepsTheColumn(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsScheduleUpdateEnabled, "true")
	d := liScheduleDispatcher(t, &liScheduleAPI{})
	row := liScheduleRow()
	row.ConfigSnapshot = json.RawMessage(`[1]`)
	if err := writeLISchedule(d, row, "2026-08-31"); err != nil {
		t.Fatalf("WriteSchedule: %v", err)
	}
	if string(row.ConfigSnapshot) != `[1]` || row.EndDate == nil || row.EndDate.Format("2006-01-02") != "2026-08-31" {
		t.Fatalf("snapshot = %s, end = %v", row.ConfigSnapshot, row.EndDate)
	}
}

// Every refusal decided by the gate, the row or the date's shape sends nothing.
func TestLinkedIn_WriteSchedule_RefusesBeforeAnyRequest(t *testing.T) {
	adopted := liScheduleRow()
	adopted.Result = []byte(`{"accountId":"123456789","adopted":true}`)
	unknown := liScheduleRow()
	unknown.Result = []byte(`{}`)
	padded := liScheduleRow()
	padded.PlatformCampaignID = " 777"
	cases := []struct {
		name    string
		flag    string
		row     *model.Campaign
		endDate string
		check   func(error) bool
	}{
		{"flag off", "", liScheduleRow(), "2026-08-31", func(e error) bool {
			return errors.Is(e, domain.ErrScheduleRejected) && strings.Contains(scheduleReason(e), constants.EnvLinkedInAdsScheduleUpdateEnabled)
		}},
		{"flag not exactly true", "TRUE", liScheduleRow(), "2026-08-31", func(e error) bool { return errors.Is(e, domain.ErrScheduleRejected) }},
		{"adopted", "true", adopted, "2026-08-31", func(e error) bool {
			return errors.Is(e, domain.ErrScheduleUnwritable) && strings.Contains(scheduleReason(e), "adopted")
		}},
		{"unknown provenance", "true", unknown, "2026-08-31", func(e error) bool {
			return errors.Is(e, domain.ErrCampaignProvenanceUnknown) && errors.Is(e, domain.ErrCampaignAccountMismatch)
		}},
		{"padded stored id", "true", padded, "2026-08-31", func(e error) bool { return errors.Is(e, domain.ErrScheduleUnwritable) }},
		{"not a calendar date", "true", liScheduleRow(), "2026-02-30", func(e error) bool {
			return errors.Is(e, domain.ErrScheduleRejected) && strings.Contains(scheduleReason(e), "not a calendar date")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsScheduleUpdateEnabled, tc.flag)
			api := &liScheduleAPI{}
			d := liScheduleDispatcher(t, api)
			before, beforeEnd := string(tc.row.ConfigSnapshot), *tc.row.EndDate
			if err := writeLISchedule(d, tc.row, tc.endDate); !tc.check(err) {
				t.Fatalf("err = %v", err)
			}
			if n := len(api.requests()); n != 0 {
				t.Fatalf("%d request(s) sent for a refusal decided locally", n)
			}
			if string(tc.row.ConfigSnapshot) != before || !tc.row.EndDate.Equal(beforeEnd) {
				t.Error("a refusal rewrote the row")
			}
		})
	}
}

// What LinkedIn reports about the campaign is checked before any write, and each refusal carries
// the sentinel the service maps (409 for the campaign, 400 for the request).
func TestLinkedIn_WriteSchedule_CampaignGuardsRefuseWithoutWriting(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsScheduleUpdateEnabled, "true")
	capped := liCampaignJSON(
		replace(`"dailyBudget":{"amount":"100.00","currencyCode":"USD"}`, `"dailyBudget":{"amount":"20.00","currencyCode":"USD"},"totalBudget":{"amount":"1000.00","currencyCode":"USD"}`),
		replace(`,"end":1786924799999`, ``))
	cases := []struct {
		name     string
		body     string
		endDate  string
		want     error
		wantText string
	}{
		{"another account", liCampaignJSON(replace("sponsoredAccount:123456789", "sponsoredAccount:999")), "2026-08-31", domain.ErrCampaignAccountMismatch, ""},
		{"unreported account", liCampaignJSON(replace(`"account":"urn:li:sponsoredAccount:123456789",`, ``)), "2026-08-31", domain.ErrScheduleUnwritable, "ad account"},
		{"archived", liCampaignJSON(replace(`"status":"ACTIVE"`, `"status":"ARCHIVED"`)), "2026-08-31", domain.ErrScheduleUnwritable, "ARCHIVED"},
		{"ended", liCampaignJSON(replace(`"end":1786924799999`, `"end":1785628799999`)), "2026-08-31", domain.ErrScheduleUnwritable, "ended"},
		{"daily-capped lifetime", capped, "2026-08-31", domain.ErrScheduleUnwritable, "continuous schedule"},
		{"end in the past", liCampaignJSON(), "2026-08-04", domain.ErrScheduleRejected, "in the past"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := &liScheduleAPI{campaign: tc.body}
			d := liScheduleDispatcher(t, api)
			err := writeLISchedule(d, liScheduleRow(), tc.endDate)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if !strings.Contains(scheduleReason(err), tc.wantText) {
				t.Errorf("reason = %q, want %q", scheduleReason(err), tc.wantText)
			}
			for _, r := range api.requests() {
				if r.Method != http.MethodGet {
					t.Fatalf("a refusal wrote: %s %s", r.Method, r.Path)
				}
			}
		})
	}
}

func TestLinkedIn_WriteSchedule_WriteOutcomeClassification(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsScheduleUpdateEnabled, "true")
	cases := []struct {
		name            string
		status          int
		wantUnconfirmed bool
		wantRejected    bool
	}{
		{"5xx unconfirmed", 503, true, false},
		{"429 unconfirmed", 429, true, false},
		{"400 refused", 400, false, true},
		{"422 refused", 422, false, true},
		{"403 definite", 403, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := &liScheduleAPI{writeStatus: tc.status}
			d := liScheduleDispatcher(t, api)
			row := liScheduleRow()
			err := writeLISchedule(d, row, "2026-08-31")
			if api.posts() != 1 {
				t.Errorf("the write was sent %d times, want exactly once", api.posts())
			}
			if err == nil {
				t.Fatal("a failed write reported success")
			}
			if string(row.ConfigSnapshot) != liScheduleSnapshot || row.EndDate.Format("2006-01-02") != "2026-08-16" {
				t.Error("an unconfirmed or failed write rewrote the row")
			}
			var u interface{ Unconfirmed() bool }
			if got := errors.As(err, &u) && u.Unconfirmed(); got != tc.wantUnconfirmed {
				t.Errorf("unconfirmed = %v (%v)", got, err)
			}
			if got := errors.Is(err, domain.ErrScheduleRejected); got != tc.wantRejected {
				t.Errorf("rejected = %v (%v)", got, err)
			}
			if strings.Contains(scheduleReason(err), "upstream text") {
				t.Errorf("LinkedIn's text reached the reason: %q", scheduleReason(err))
			}
		})
	}
}

// A group widening that fails (even one whose own outcome is unknown) left the campaign unwritten,
// so it is never reported as an unconfirmed campaign write.
func TestLinkedIn_WriteSchedule_GroupFailureIsNotAnUnconfirmedCampaignWrite(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsScheduleUpdateEnabled, "true")
	api := &liScheduleAPI{
		group:      `{"id":42,"name":"Events | KubeCon EU 2026 | cncf | b-1","runSchedule":{"start":1785542400000,"end":1786924799999}}`,
		groupWrite: http.StatusServiceUnavailable,
	}
	d := liScheduleDispatcher(t, api)
	err := writeLISchedule(d, liScheduleRow(), "2026-08-31")
	if !errors.Is(err, linkedin.ErrScheduleGroupNotCovered) {
		t.Fatalf("err = %v, want ErrScheduleGroupNotCovered", err)
	}
	var u interface{ Unconfirmed() bool }
	if errors.As(err, &u) && u.Unconfirmed() {
		t.Fatalf("a group failure was reported as an unconfirmed campaign write: %v", err)
	}
	if api.posts() != 0 {
		t.Fatalf("the campaign was written after the group failed")
	}
}

func TestLinkedIn_ScheduleLeverIsReachableThroughTheOrchestrator(t *testing.T) {
	d := liScheduleDispatcher(t, &liScheduleAPI{})
	o := service.NewOrchestrator(nil, nil, map[model.Provider]service.PlatformDispatcher{model.ProviderLinkedInAds: d})
	err := o.WriteCampaignSchedule(context.Background(), "proj", model.ProviderLinkedInAds, liScheduleRow(), model.ScheduleChange{EndDate: "2026-08-31"})
	if errors.Is(err, service.ErrScheduleUnsupported) {
		t.Fatalf("LinkedIn is schedule-unsupported: %v", err)
	}
}
