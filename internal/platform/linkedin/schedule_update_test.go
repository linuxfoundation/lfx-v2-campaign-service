// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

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
)

// The end-date lever's clock: mid-flight of a campaign running 1 Aug through 16 Aug 2026.
var scheduleNow = time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)

func scheduleClock() time.Time { return scheduleNow }

func ptrTime(t time.Time) *time.Time { return &t }

func ptrStr(s string) *string { return &s }

func ptrI64(v int64) *int64 { return &v }

// eod is the instant LinkedIn is sent for a YYYY-MM-DD end: 23:59:59.999 UTC.
func eod(y int, m time.Month, d int) int64 {
	return time.Date(y, m, d, 23, 59, 59, int(999*time.Millisecond), time.UTC).UnixMilli()
}

// liveCampaign is campaign 777 as GetCampaignSettings reads it: ACTIVE, group 555, a daily budget,
// 1 Aug 00:00 UTC through 16 Aug 23:59:59.999 UTC.
func liveCampaign(mutate ...func(*CampaignSettings)) *CampaignSettings {
	c := &CampaignSettings{
		CampaignID: "777", AccountID: "123456789", CampaignGroupID: "555",
		Status:            ptrStr(StatusActive),
		DailyBudgetMicros: ptrI64(100_000_000),
		RunStart:          ptrTime(time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)),
		RunEnd:            ptrTime(time.UnixMilli(eod(2026, 8, 16)).UTC()),
	}
	for _, m := range mutate {
		m(c)
	}
	return c
}

func lifetime(totalUSD int64) func(*CampaignSettings) {
	return func(c *CampaignSettings) {
		c.DailyBudgetMicros = nil
		c.TotalBudgetMicros = ptrI64(totalUSD * 1_000_000)
		c.BudgetCurrency = "USD"
	}
}

// TestPrepareScheduleUpdate is the decision table for which campaigns and dates the lever accepts.
func TestPrepareScheduleUpdate(t *testing.T) {
	cases := []struct {
		name      string
		campaign  *CampaignSettings
		endDate   string
		want      error // nil: accepted
		wantText  string
		unchanged bool
	}{
		{"extends a daily campaign", liveCampaign(), "2026-08-31", nil, "", false},
		{"shortens a daily campaign", liveCampaign(), "2026-08-10", nil, "", false},
		{"today is still a future end", liveCampaign(), "2026-08-05", nil, "", false},
		{"same end: nothing to send", liveCampaign(), "2026-08-16", nil, "", true},
		{"a continuous daily campaign may be given an end", liveCampaign(func(c *CampaignSettings) { c.RunEnd = nil }), "2026-09-01", nil, "", false},
		{"a paused campaign may be moved", liveCampaign(func(c *CampaignSettings) { c.Status = ptrStr(StatusPaused) }), "2026-08-31", nil, "", false},
		// LinkedIn documents no rule against shortening a fixed-schedule lifetime budget.
		{"shortens a lifetime campaign", liveCampaign(lifetime(1000)), "2026-08-10", nil, "", false},
		{"extends a lifetime campaign the total still covers", liveCampaign(lifetime(1000)), "2026-09-30", nil, "", false},
		// 1 Aug through 30 Sep is 61 days: $10 x 61 = $610 > $500.
		// The floor is USD-only: a total in another currency, or none reported, is not checked against it.
		{"a lifetime budget in EUR", liveCampaign(lifetime(1000), func(c *CampaignSettings) { c.BudgetCurrency = "EUR" }), "2026-08-31", ErrScheduleUnwritable, "USD only", false},
		{"a lifetime budget with no currency", liveCampaign(lifetime(1000), func(c *CampaignSettings) { c.BudgetCurrency = "" }), "2026-08-31", ErrScheduleUnwritable, "did not report", false},
		// The floor binds only a longer flight: a campaign already under it (created before #633) may
		// still be shortened, or keep its end.
		{"shortens a lifetime campaign already under the floor", liveCampaign(lifetime(100)), "2026-08-12", nil, "", false},
		{"keeps the end of a lifetime campaign already under the floor", liveCampaign(lifetime(100)), "2026-08-16", nil, "", true},
		{"adds an end to a continuous lifetime campaign under the floor", liveCampaign(lifetime(100), func(c *CampaignSettings) { c.RunEnd = nil }), "2026-08-31", ErrScheduleInvalid, "below LinkedIn's minimum", false},
		{"a longer flight under the $10/day floor", liveCampaign(lifetime(500)), "2026-09-30", ErrScheduleInvalid, "below LinkedIn's minimum of $610 for a 61-day flight", false},

		{"not a date", liveCampaign(), "31/08/2026", ErrScheduleInvalid, "is not a YYYY-MM-DD date", false},
		{"not a calendar date", liveCampaign(), "2026-02-30", ErrScheduleInvalid, "is not a calendar date", false},
		{"in the past", liveCampaign(), "2026-08-04", ErrScheduleInvalid, "is in the past", false},
		{"not after the start", liveCampaign(func(c *CampaignSettings) {
			c.RunStart = ptrTime(time.Date(2026, 8, 20, 0, 0, 0, 0, time.UTC))
			c.RunEnd = ptrTime(time.UnixMilli(eod(2026, 8, 30)))
		}), "2026-08-19", ErrScheduleInvalid, "is not after the campaign's start", false},

		{"ended", liveCampaign(func(c *CampaignSettings) { c.RunEnd = ptrTime(time.UnixMilli(eod(2026, 8, 4))) }), "2026-08-31", ErrScheduleUnwritable, "the campaign ended on", false},
		{"archived", liveCampaign(func(c *CampaignSettings) { c.Status = ptrStr(StatusArchived) }), "2026-08-31", ErrScheduleUnwritable, "is ARCHIVED", false},
		{"completed", liveCampaign(func(c *CampaignSettings) { c.Status = ptrStr(StatusCompleted) }), "2026-08-31", ErrScheduleUnwritable, "is COMPLETED", false},
		{"removed", liveCampaign(func(c *CampaignSettings) { c.Status = ptrStr(StatusRemoved) }), "2026-08-31", ErrScheduleUnwritable, "can never serve again", false},
		{"canceled", liveCampaign(func(c *CampaignSettings) { c.Status = ptrStr(StatusCanceled) }), "2026-08-31", ErrScheduleUnwritable, "can never serve again", false},
		{"status unreported", liveCampaign(func(c *CampaignSettings) { c.Status = nil }), "2026-08-31", ErrScheduleUnwritable, "did not report the campaign's status", false},
		{"start unreported", liveCampaign(func(c *CampaignSettings) { c.RunStart = nil }), "2026-08-31", ErrScheduleUnwritable, "did not report the campaign's start", false},
		{"group unreported", liveCampaign(func(c *CampaignSettings) { c.CampaignGroupID = "" }), "2026-08-31", ErrScheduleUnwritable, "did not report the campaign's group", false},
		{"no budget reported", liveCampaign(func(c *CampaignSettings) { c.DailyBudgetMicros = nil }), "2026-08-31", ErrScheduleUnwritable, "reported no budget", false},
		{"budget unreadable", liveCampaign(func(c *CampaignSettings) { c.BudgetUnparseable = true }), "2026-08-31", ErrScheduleUnwritable, "could not read", false},
		// A total plus a daily budget runs only on a continuous schedule (LinkedIn, Lifetime Pacing).
		{"daily-capped lifetime", liveCampaign(lifetime(1000), func(c *CampaignSettings) {
			c.DailyBudgetMicros = ptrI64(20_000_000)
			c.RunEnd = nil
		}), "2026-08-31", ErrScheduleUnwritable, "continuous schedule", false},
		// The campaign's state is reported even for a request that is also wrong.
		{"archived and a past date: the campaign is named", liveCampaign(func(c *CampaignSettings) { c.Status = ptrStr(StatusArchived) }), "2026-08-01", ErrScheduleUnwritable, "ARCHIVED", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u, err := PrepareScheduleUpdate(tc.campaign, tc.endDate, scheduleNow)
			if tc.want == nil {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				if u.Unchanged != tc.unchanged {
					t.Errorf("unchanged = %v, want %v", u.Unchanged, tc.unchanged)
				}
				if u.StartMs != tc.campaign.RunStart.UnixMilli() {
					t.Errorf("start = %d, want the campaign's own %d (it is immutable)", u.StartMs, tc.campaign.RunStart.UnixMilli())
				}
				return
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			reason, ok := ScheduleUpdateReason(err)
			if !ok || !strings.Contains(reason, tc.wantText) {
				t.Errorf("reason = %q (%v), want it to contain %q", reason, ok, tc.wantText)
			}
		})
	}
}

// scheduleAPI is campaign 777 and its group 555 under account 123456789. The group's end is state
// a PARTIAL_UPDATE moves; campaignStatus answers the campaign write; every request is recorded.
type scheduleAPI struct {
	mu             sync.Mutex
	groupEnd       *int64
	groupStatus    int
	campaignStatus int
	campaigns      string
	noName         bool
	seen           []scheduleRequest
}

type scheduleRequest struct {
	Method, Path, Restli, Body string
}

func (a *scheduleAPI) start(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		a.mu.Lock()
		defer a.mu.Unlock()
		a.seen = append(a.seen, scheduleRequest{r.Method, r.URL.Path, r.Header.Get("X-Restli-Method"), string(raw)})
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/adAccounts/123456789/adCampaigns"):
			body := a.campaigns
			if body == "" {
				body = `{"elements":[],"metadata":{}}`
			}
			_, _ = io.WriteString(w, body)
		case strings.HasSuffix(r.URL.Path, "/adAccounts/123456789/adCampaignGroups/555"):
			if r.Method == http.MethodGet {
				end := ""
				if a.groupEnd != nil {
					end = fmt.Sprintf(`,"end":%d`, *a.groupEnd)
				}
				name := `"name":"Events | KubeCon 2026 | cncf | b-1",`
				if a.noName {
					name = ""
				}
				_, _ = fmt.Fprintf(w, `{"id":555,%s"runSchedule":{"start":1785542400000%s}}`, name, end)
				return
			}
			if a.groupStatus != 0 {
				w.WriteHeader(a.groupStatus)
				return
			}
			var p struct {
				Patch struct {
					RunSchedule struct {
						Set struct {
							End int64 `json:"end"`
						} `json:"$set"`
					} `json:"runSchedule"`
				} `json:"patch"`
			}
			_ = json.Unmarshal(raw, &p)
			a.groupEnd = ptrI64(p.Patch.RunSchedule.Set.End)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/adAccounts/123456789/adCampaigns/777"):
			status := a.campaignStatus
			if status == 0 {
				status = http.StatusNoContent
			}
			w.WriteHeader(status)
			if status >= 400 {
				_, _ = io.WriteString(w, `{"message":"upstream text"}`)
			}
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusTeapot)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func (a *scheduleAPI) client(t *testing.T) *Client {
	return NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(a.start(t)), WithClock(scheduleClock), withRetryBaseDelay(time.Millisecond))
}

func (a *scheduleAPI) requests() []scheduleRequest {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]scheduleRequest(nil), a.seen...)
}

func (a *scheduleAPI) writes(suffix string) []scheduleRequest {
	var out []scheduleRequest
	for _, r := range a.requests() {
		if r.Method == http.MethodPost && strings.HasSuffix(r.Path, suffix) {
			out = append(out, r)
		}
	}
	return out
}

const (
	campaignWrite = "/adCampaigns/777"
	groupWrite    = "/adCampaignGroups/555"
)

// A new end past the group's: the group is widened first, then ONE runSchedule $set carrying the
// campaign's own start (immutable) and the new end.
func TestUpdateCampaignEndDate_WidensTheGroupThenWritesTheRunSchedule(t *testing.T) {
	api := &scheduleAPI{groupEnd: ptrI64(eod(2026, 8, 16))}
	out, err := api.client(t).UpdateCampaignEndDate(context.Background(), liveCampaign(), "2026-08-31")
	if err != nil {
		t.Fatalf("UpdateCampaignEndDate: %v", err)
	}
	if !out.GroupExtended || out.Unchanged || out.EndMs != eod(2026, 8, 31) {
		t.Fatalf("result = %+v", out)
	}
	var order []string
	for _, r := range api.requests() {
		if r.Method == http.MethodPost {
			order = append(order, r.Path)
		}
	}
	if len(order) != 2 || !strings.HasSuffix(order[0], groupWrite) || !strings.HasSuffix(order[1], campaignWrite) {
		t.Fatalf("writes = %v, want the group widened, then the campaign", order)
	}
	api.mu.Lock()
	got := *api.groupEnd
	api.mu.Unlock()
	if got != eod(2026, 8, 31) {
		t.Errorf("group end = %d, want the new end", got)
	}
	w := api.writes(campaignWrite)[0]
	if w.Restli != "PARTIAL_UPDATE" {
		t.Errorf("X-Restli-Method = %q", w.Restli)
	}
	want := fmt.Sprintf(`{"patch":{"$set":{"runSchedule":{"end":%d,"start":%d}}}}`, eod(2026, 8, 31), int64(1785542400000))
	if w.Body != want {
		t.Errorf("body = %s\nwant   %s", w.Body, want)
	}
}

// A group already covering the new end, and any shorter end, leaves the group alone.
func TestUpdateCampaignEndDate_LeavesACoveringGroupAlone(t *testing.T) {
	for name, tc := range map[string]struct {
		groupEnd *int64
		endDate  string
	}{
		"shorter end":          {ptrI64(eod(2026, 8, 16)), "2026-08-10"},
		"group ends later":     {ptrI64(eod(2026, 12, 31)), "2026-08-31"},
		"group has no end":     {nil, "2026-08-31"},
		"group ends exactly":   {ptrI64(eod(2026, 8, 31)), "2026-08-31"},
		"shorter, open group":  {nil, "2026-08-06"},
		"group already widest": {ptrI64(eod(2027, 1, 1)), "2026-12-31"},
	} {
		t.Run(name, func(t *testing.T) {
			api := &scheduleAPI{groupEnd: tc.groupEnd}
			out, err := api.client(t).UpdateCampaignEndDate(context.Background(), liveCampaign(), tc.endDate)
			if err != nil || out.GroupExtended {
				t.Fatalf("out = %+v, err = %v", out, err)
			}
			if g := api.writes(groupWrite); len(g) != 0 {
				t.Fatalf("the group was written: %+v", g)
			}
			if c := api.writes(campaignWrite); len(c) != 1 {
				t.Fatalf("campaign writes = %d, want 1", len(c))
			}
		})
	}
}

// The campaign already ends there: nothing is sent at all, so a retry after a failed row write
// reconciles without touching LinkedIn.
func TestUpdateCampaignEndDate_SameEndSendsNothing(t *testing.T) {
	api := &scheduleAPI{groupEnd: ptrI64(eod(2026, 8, 16))}
	out, err := api.client(t).UpdateCampaignEndDate(context.Background(), liveCampaign(), "2026-08-16")
	if err != nil || !out.Unchanged {
		t.Fatalf("out = %+v, err = %v", out, err)
	}
	if n := len(api.requests()); n != 0 {
		t.Fatalf("%d request(s) sent for an unchanged end", n)
	}
}

// Widening a group that holds a daily-capped lifetime campaign would extend that campaign's flight:
// refused before any write, as at create.
func TestUpdateCampaignEndDate_RefusesToWidenAGroupHoldingACappedCampaign(t *testing.T) {
	api := &scheduleAPI{
		groupEnd: ptrI64(eod(2026, 8, 16)),
		campaigns: `{"elements":[{"id":888,"status":"ACTIVE","campaignGroup":"urn:li:sponsoredCampaignGroup:555",` +
			`"dailyBudget":{"amount":"20.00","currencyCode":"USD"},"totalBudget":{"amount":"1000.00","currencyCode":"USD"},` +
			`"runSchedule":{"start":1785542400000}}],"metadata":{}}`,
	}
	_, err := api.client(t).UpdateCampaignEndDate(context.Background(), liveCampaign(), "2026-08-31")
	if !errors.Is(err, ErrScheduleUnwritable) {
		t.Fatalf("err = %v, want ErrScheduleUnwritable", err)
	}
	if reason, _ := ScheduleUpdateReason(err); !strings.Contains(reason, "holds campaign 888, which has no end date of its own") {
		t.Errorf("reason = %q", reason)
	}
	if w := append(api.writes(groupWrite), api.writes(campaignWrite)...); len(w) != 0 {
		t.Fatalf("a refusal wrote: %+v", w)
	}
}

// Review round 2: a sibling with only a daily budget and no end of its own also stops when the
// group ends, so widening the group would lengthen its flight. Refused before any write. A sibling
// with its own end, a canceled continuous sibling, and the target campaign itself do not block.
func TestUpdateCampaignEndDate_RefusesToWidenAGroupHoldingAnUnboundedSibling(t *testing.T) {
	const group = `"campaignGroup":"urn:li:sponsoredCampaignGroup:555",`
	daily := `"dailyBudget":{"amount":"20.00","currencyCode":"USD"},`
	t.Run("daily-only continuous sibling", func(t *testing.T) {
		api := &scheduleAPI{
			groupEnd:  ptrI64(eod(2026, 8, 16)),
			campaigns: `{"elements":[{"id":889,"status":"ACTIVE",` + group + daily + `"runSchedule":{"start":1785542400000}}],"metadata":{}}`,
		}
		_, err := api.client(t).UpdateCampaignEndDate(context.Background(), liveCampaign(), "2026-08-31")
		if !errors.Is(err, ErrScheduleUnwritable) {
			t.Fatalf("err = %v, want ErrScheduleUnwritable", err)
		}
		if reason, _ := ScheduleUpdateReason(err); !strings.Contains(reason, "holds campaign 889") {
			t.Errorf("reason = %q", reason)
		}
		if w := append(api.writes(groupWrite), api.writes(campaignWrite)...); len(w) != 0 {
			t.Fatalf("a refusal wrote: %+v", w)
		}
	})
	t.Run("bounded, canceled and self siblings do not block", func(t *testing.T) {
		api := &scheduleAPI{
			groupEnd: ptrI64(eod(2026, 8, 16)),
			campaigns: `{"elements":[` +
				`{"id":890,"status":"ACTIVE",` + group + daily + `"runSchedule":{"start":1785542400000,"end":1786924799999}},` +
				`{"id":891,"status":"CANCELED",` + group + daily + `"runSchedule":{"start":1785542400000}},` +
				`{"id":777,"status":"ACTIVE",` + group + daily + `"runSchedule":{"start":1785542400000}}` +
				`],"metadata":{}}`,
		}
		if _, err := api.client(t).UpdateCampaignEndDate(context.Background(), liveCampaign(), "2026-08-31"); err != nil {
			t.Fatalf("err = %v", err)
		}
		if len(api.writes(groupWrite)) != 1 || len(api.writes(campaignWrite)) != 1 {
			t.Fatalf("want one group and one campaign write; got group %d, campaign %d", len(api.writes(groupWrite)), len(api.writes(campaignWrite)))
		}
	})
}

// Review round 5: the group's end also stops a campaign whose own end is later than it, so widening
// would extend that flight. Refused before any write for a sibling (an ACTIVE campaign ending Aug 31
// in a group ending Aug 16, moved to Aug 24) and for the target itself (own end Aug 31, group Aug 16,
// moved to Aug 24). A sibling ending on or before the group's end does not block.
func TestUpdateCampaignEndDate_RefusesToWidenPastALaterOwnEnd(t *testing.T) {
	const group = `"campaignGroup":"urn:li:sponsoredCampaignGroup:555",`
	daily := `"dailyBudget":{"amount":"20.00","currencyCode":"USD"},`
	noWrites := func(t *testing.T, api *scheduleAPI) {
		t.Helper()
		if w := append(api.writes(groupWrite), api.writes(campaignWrite)...); len(w) != 0 {
			t.Fatalf("a refusal wrote: %+v", w)
		}
	}
	t.Run("sibling ending after the group", func(t *testing.T) {
		api := &scheduleAPI{
			groupEnd:  ptrI64(eod(2026, 8, 16)),
			campaigns: fmt.Sprintf(`{"elements":[{"id":892,"status":"ACTIVE",%s%s"runSchedule":{"start":1785542400000,"end":%d}}],"metadata":{}}`, group, daily, eod(2026, 8, 31)),
		}
		_, err := api.client(t).UpdateCampaignEndDate(context.Background(), liveCampaign(), "2026-08-24")
		if !errors.Is(err, ErrScheduleUnwritable) {
			t.Fatalf("err = %v, want ErrScheduleUnwritable", err)
		}
		if reason, _ := ScheduleUpdateReason(err); !strings.Contains(reason, "holds campaign 892") {
			t.Errorf("reason = %q", reason)
		}
		noWrites(t, api)
	})
	t.Run("target ending after the group", func(t *testing.T) {
		api := &scheduleAPI{groupEnd: ptrI64(eod(2026, 8, 16))}
		cur := liveCampaign(func(c *CampaignSettings) { c.RunEnd = ptrTime(time.UnixMilli(eod(2026, 8, 31)).UTC()) })
		_, err := api.client(t).UpdateCampaignEndDate(context.Background(), cur, "2026-08-24")
		if !errors.Is(err, ErrScheduleUnwritable) {
			t.Fatalf("err = %v, want ErrScheduleUnwritable", err)
		}
		if reason, _ := ScheduleUpdateReason(err); !strings.Contains(reason, "later than its campaign group's end") {
			t.Errorf("reason = %q", reason)
		}
		noWrites(t, api)
	})
	t.Run("sibling ending with the group does not block", func(t *testing.T) {
		api := &scheduleAPI{
			groupEnd:  ptrI64(eod(2026, 8, 16)),
			campaigns: fmt.Sprintf(`{"elements":[{"id":893,"status":"ACTIVE",%s%s"runSchedule":{"start":1785542400000,"end":%d}}],"metadata":{}}`, group, daily, eod(2026, 8, 16)),
		}
		if _, err := api.client(t).UpdateCampaignEndDate(context.Background(), liveCampaign(), "2026-08-24"); err != nil {
			t.Fatalf("err = %v", err)
		}
	})
}

// Review round 2: a retry of a change LinkedIn already confirmed (the row write failed) reconciles
// even after that end has passed or the campaign has completed: the same end is a no-op that sends
// nothing, whatever the status.
func TestUpdateCampaignEndDate_SameEndReconcilesAfterTheEnd(t *testing.T) {
	ended := liveCampaign()
	end := time.UnixMilli(eod(2026, 8, 3)).UTC()
	ended.RunEnd = &end
	completed := "COMPLETED"
	ended.Status = &completed
	api := &scheduleAPI{groupEnd: ptrI64(eod(2026, 8, 16))}
	res, err := api.client(t).UpdateCampaignEndDate(context.Background(), ended, "2026-08-03")
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if !res.Unchanged || res.EndMs != eod(2026, 8, 3) {
		t.Fatalf("result = %+v, want unchanged at the held end", res)
	}
	if r := api.requests(); len(r) != 0 {
		t.Fatalf("a no-op sent requests: %+v", r)
	}
	// LinkedIn omitting the group does not block the no-op: no group is read or written.
	nogroup := *ended
	nogroup.CampaignGroupID = ""
	if res, err := api.client(t).UpdateCampaignEndDate(context.Background(), &nogroup, "2026-08-03"); err != nil || !res.Unchanged {
		t.Fatalf("no group: result = %+v, err = %v, want unchanged", res, err)
	}
	if r := api.requests(); len(r) != 0 {
		t.Fatalf("a no-op sent requests: %+v", r)
	}
	// A different end on the same completed campaign is still refused.
	if _, err := api.client(t).UpdateCampaignEndDate(context.Background(), ended, "2026-08-31"); !errors.Is(err, ErrScheduleUnwritable) {
		t.Fatalf("err = %v, want ErrScheduleUnwritable", err)
	}
}

// A group widening that fails leaves the campaign unwritten, and says so with its own sentinel.
func TestUpdateCampaignEndDate_GroupFailureWritesNoCampaign(t *testing.T) {
	api := &scheduleAPI{groupEnd: ptrI64(eod(2026, 8, 16)), groupStatus: http.StatusForbidden}
	_, err := api.client(t).UpdateCampaignEndDate(context.Background(), liveCampaign(), "2026-08-31")
	if !errors.Is(err, ErrScheduleGroupNotCovered) {
		t.Fatalf("err = %v, want ErrScheduleGroupNotCovered", err)
	}
	if c := api.writes(campaignWrite); len(c) != 0 {
		t.Fatalf("the campaign was written after the group failed: %+v", c)
	}
}

// The widening takes the event's group lock (by the group's name) as a create does, so it waits
// for a same-event create between its group check and its campaign POST.
func TestUpdateCampaignEndDate_WideningWaitsForTheEventGroupLock(t *testing.T) {
	api := &scheduleAPI{groupEnd: ptrI64(eod(2026, 8, 16))}
	c := api.client(t)
	release, err := eventGroupLocks.acquire(context.Background(), c.baseURL+"\x00123456789\x00Events | KubeCon 2026 | cncf | b-1")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := c.UpdateCampaignEndDate(ctx, liveCampaign(), "2026-08-31"); !errors.Is(err, ErrScheduleGroupNotCovered) {
		t.Fatalf("err = %v, want the wait to abort with ErrScheduleGroupNotCovered", err)
	}
	if w := append(api.writes(groupWrite), api.writes(campaignWrite)...); len(w) != 0 {
		t.Fatalf("wrote while a create of the event held the group: %+v", w)
	}
}

// Review round 4: a same-event create that widens the group to cover the end while this call waits
// for the lock (and adds its continuous campaign) leaves nothing to widen. The group is re-read under
// the lock, so the sibling check does not refuse and only the campaign is written.
func TestUpdateCampaignEndDate_GroupWidenedWhileWaitingNeedsNoWidening(t *testing.T) {
	api := &scheduleAPI{groupEnd: ptrI64(eod(2026, 8, 16))}
	c := api.client(t)
	release, err := eventGroupLocks.acquire(context.Background(), c.baseURL+"\x00123456789\x00Events | KubeCon 2026 | cncf | b-1")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := c.UpdateCampaignEndDate(context.Background(), liveCampaign(), "2026-08-31")
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for len(api.requests()) == 0 {
		if time.Now().After(deadline) {
			release()
			t.Fatal("the group was never read")
		}
		time.Sleep(time.Millisecond)
	}
	// The "create" widens the group and adds its continuous capped campaign, then lets go.
	api.mu.Lock()
	api.groupEnd = ptrI64(eod(2026, 9, 30))
	api.campaigns = `{"elements":[{"id":888,"status":"ACTIVE","campaignGroup":"urn:li:sponsoredCampaignGroup:555",` +
		`"dailyBudget":{"amount":"20.00","currencyCode":"USD"},"totalBudget":{"amount":"1000.00","currencyCode":"USD"},` +
		`"runSchedule":{"start":1785542400000}}],"metadata":{}}`
	api.mu.Unlock()
	release()
	if err := <-done; err != nil {
		t.Fatalf("err = %v", err)
	}
	if g := api.writes(groupWrite); len(g) != 0 {
		t.Fatalf("the group was written though it already covered the end: %+v", g)
	}
	if n := len(api.writes(campaignWrite)); n != 1 {
		t.Fatalf("campaign writes = %d, want 1", n)
	}
}

// The campaign write is sent once and classified: LinkedIn's definite refusal is its own sentinel
// with this package's sentence; a throttle or 5xx may have applied.
func TestUpdateCampaignEndDate_WriteClassification(t *testing.T) {
	cases := []struct {
		status          int
		wantRefused     bool
		wantUnconfirmed bool
	}{
		{http.StatusBadRequest, true, false},
		{http.StatusUnprocessableEntity, true, false},
		{http.StatusTooManyRequests, false, true},
		{http.StatusServiceUnavailable, false, true},
	}
	for _, tc := range cases {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			api := &scheduleAPI{groupEnd: nil, campaignStatus: tc.status}
			_, err := api.client(t).UpdateCampaignEndDate(context.Background(), liveCampaign(), "2026-08-31")
			if n := len(api.writes(campaignWrite)); n != 1 {
				t.Fatalf("campaign write sent %d times, want exactly once", n)
			}
			if got := errors.Is(err, ErrScheduleUpdateRefused); got != tc.wantRefused {
				t.Errorf("refused = %v (%v)", got, err)
			}
			if got := IsOutcomeUnconfirmed(err); got != tc.wantUnconfirmed {
				t.Errorf("unconfirmed = %v (%v)", got, err)
			}
			if reason, ok := ScheduleUpdateReason(err); tc.wantRefused && (!ok || strings.Contains(reason, "upstream text")) {
				t.Errorf("reason = %q, want this package's sentence", reason)
			}
		})
	}
}

// Refusals decided from the campaign or the request send nothing.
func TestUpdateCampaignEndDate_RefusesBeforeAnyRequest(t *testing.T) {
	for name, tc := range map[string]struct {
		c       *CampaignSettings
		endDate string
	}{
		"past date":       {liveCampaign(), "2026-08-01"},
		"archived":        {liveCampaign(func(c *CampaignSettings) { c.Status = ptrStr(StatusArchived) }), "2026-08-31"},
		"another account": {liveCampaign(func(c *CampaignSettings) { c.AccountID = "999" }), "2026-08-31"},
		"bad group id":    {liveCampaign(func(c *CampaignSettings) { c.CampaignGroupID = "0555" }), "2026-08-31"},
		"bad campaign id": {liveCampaign(func(c *CampaignSettings) { c.CampaignID = " 777" }), "2026-08-31"},
	} {
		t.Run(name, func(t *testing.T) {
			api := &scheduleAPI{}
			if _, err := api.client(t).UpdateCampaignEndDate(context.Background(), tc.c, tc.endDate); err == nil {
				t.Fatal("accepted")
			}
			if n := len(api.requests()); n != 0 {
				t.Fatalf("%d request(s) sent", n)
			}
		})
	}
}

// Group widening is refused, before any write, for a campaign with no end of its own (its group's
// end is what stops it, so widening first would extend its flight before its end is set) and for a
// group LinkedIn reports without a name (the event's lock cannot be taken).
func TestUpdateCampaignEndDate_RefusesUnsafeWidening(t *testing.T) {
	continuous := liveCampaign(func(c *CampaignSettings) { c.RunEnd = nil })
	for name, tc := range map[string]struct {
		api      *scheduleAPI
		c        *CampaignSettings
		wantText string
	}{
		"continuous campaign, group ends earlier": {&scheduleAPI{groupEnd: ptrI64(eod(2026, 8, 16))}, continuous, "no end date of its own"},
		"group reported without a name":           {&scheduleAPI{groupEnd: ptrI64(eod(2026, 8, 16)), noName: true}, liveCampaign(), "did not report the campaign group 555's name"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := tc.api.client(t).UpdateCampaignEndDate(context.Background(), tc.c, "2026-08-31")
			if !errors.Is(err, ErrScheduleUnwritable) {
				t.Fatalf("err = %v, want ErrScheduleUnwritable", err)
			}
			if reason, _ := ScheduleUpdateReason(err); !strings.Contains(reason, tc.wantText) {
				t.Errorf("reason = %q, want %q", reason, tc.wantText)
			}
			if w := append(tc.api.writes(groupWrite), tc.api.writes(campaignWrite)...); len(w) != 0 {
				t.Fatalf("a refusal wrote: %+v", w)
			}
		})
	}
	// Within the group's end, a continuous campaign may be given one: nothing is widened.
	api := &scheduleAPI{groupEnd: ptrI64(eod(2026, 8, 31))}
	if _, err := api.client(t).UpdateCampaignEndDate(context.Background(), continuous, "2026-08-20"); err != nil {
		t.Fatalf("an end within the group was refused: %v", err)
	}
	if len(api.writes(groupWrite)) != 0 || len(api.writes(campaignWrite)) != 1 {
		t.Fatalf("writes = %+v", api.requests())
	}
}
