// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package microsoft

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestReadCampaignFlights pins #1122: one AdGroups/QueryByCampaignId read per campaign, folded
// into the campaign's flight (earliest start, latest end, open-ended when any ad group is), and
// fail-soft — a refused or malformed read leaves only that campaign out of the answer.
func TestReadCampaignFlights(t *testing.T) {
	bodies := map[string]string{
		// Two ad groups: earliest start, latest end.
		"11": `{"AdGroups":[
			{"Id":1,"StartDate":{"Day":11,"Month":12,"Year":2026},"EndDate":{"Day":20,"Month":12,"Year":2026}},
			{"Id":2,"StartDate":{"Day":9,"Month":12,"Year":2026},"EndDate":{"Day":31,"Month":12,"Year":2026}}]}`,
		// One ad group runs until stopped, so the campaign does too.
		"12": `{"AdGroups":[
			{"Id":3,"StartDate":{"Day":1,"Month":11,"Year":2026},"EndDate":{"Day":20,"Month":12,"Year":2026}},
			{"Id":4,"StartDate":{"Day":5,"Month":11,"Year":2026},"EndDate":null}]}`,
		// No start, and an impossible end date: both absent, never a guessed day.
		"13": `{"AdGroups":[{"Id":5,"EndDate":{"Day":30,"Month":2,"Year":2026}}]}`,
		// No ad groups: a known, empty flight.
		"14": `{"AdGroups":[]}`,
		// Omitted list: unknown.
		"15": `{"PartialErrors":null}`,
		// Refused: unknown.
		"16": ``,
	}
	m := newMonitorServer(t)
	var mu sync.Mutex
	seen := map[string]int{}
	m.srv.Config.Handler.(*http.ServeMux).HandleFunc("/CampaignManagement/v13/AdGroups/QueryByCampaignId", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			CampaignId json.Number `json:"CampaignId"`
		}
		_ = json.Unmarshal(raw, &req)
		id := req.CampaignId.String()
		mu.Lock()
		seen[id]++
		mu.Unlock()
		body := bodies[id]
		if body == "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"Errors":[{"Code":"1","ErrorCode":"Refused","Message":"no"}]}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	})
	c := newMonitorClient(t, m)

	got := c.ReadCampaignFlights(context.Background(), []string{"11", "12", "13", "14", "15", "16", "not-an-id"})
	want := map[string]CampaignFlight{
		"11": {StartDate: "2026-12-09", EndDate: "2026-12-31"},
		"12": {StartDate: "2026-11-01"},
		"13": {},
		"14": {},
	}
	if len(got) != len(want) {
		t.Errorf("got %d flights %+v, want %d %+v", len(got), got, len(want), want)
	}
	for id, w := range want {
		if g, ok := got[id]; !ok || g != w {
			t.Errorf("campaign %s flight = %+v (present %v), want %+v", id, g, ok, w)
		}
	}
	for _, id := range []string{"15", "16"} {
		if _, ok := got[id]; ok {
			t.Errorf("campaign %s: a failed read must leave the flight unknown, got %+v", id, got[id])
		}
	}
	mu.Lock()
	defer mu.Unlock()
	for _, id := range []string{"11", "12", "13", "14", "15", "16"} {
		if seen[id] < 1 {
			t.Errorf("campaign %s was not read", id)
		}
	}
	if seen["not-an-id"] != 0 {
		t.Errorf("an id that is not a Microsoft id was sent upstream")
	}
}

// TestReadCampaignFlights_NoIDsNoCall: nothing to read makes no upstream call.
func TestReadCampaignFlights_NoIDsNoCall(t *testing.T) {
	m := newMonitorServer(t)
	c := newMonitorClient(t, m)
	if got := c.ReadCampaignFlights(context.Background(), nil); got == nil || len(got) != 0 {
		t.Errorf("got %+v, want a non-nil empty map", got)
	}
}

// TestReadCampaignFlights_Limits pins the two bounds that protect every monitor request: at most
// monitorFlightConcurrency reads are in flight at once, and the whole read gives up at its budget
// (a quarter of the caller's remaining deadline here), answering with what it has.
func TestReadCampaignFlights_Limits(t *testing.T) {
	t.Run("at most four reads at once", func(t *testing.T) {
		m := newMonitorServer(t)
		var inFlight, peak atomic.Int32
		m.srv.Config.Handler.(*http.ServeMux).HandleFunc("/CampaignManagement/v13/AdGroups/QueryByCampaignId", func(w http.ResponseWriter, _ *http.Request) {
			n := inFlight.Add(1)
			for {
				p := peak.Load()
				if n <= p || peak.CompareAndSwap(p, n) {
					break
				}
			}
			time.Sleep(30 * time.Millisecond)
			inFlight.Add(-1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"AdGroups":[]}`)
		})
		c := newMonitorClient(t, m)
		ids := make([]string, 12)
		for i := range ids {
			ids[i] = strconv.Itoa(100 + i)
		}
		got := c.ReadCampaignFlights(context.Background(), ids)
		if len(got) != len(ids) {
			t.Errorf("read %d of %d flights, want all", len(got), len(ids))
		}
		if p := peak.Load(); p > monitorFlightConcurrency || p < 2 {
			t.Errorf("peak concurrent reads = %d, want between 2 and %d", p, monitorFlightConcurrency)
		}
	})
	t.Run("gives up at its budget", func(t *testing.T) {
		m := newMonitorServer(t)
		// Released at cleanup, which runs before the server's own Close (cleanups run last-in
		// first-out), so shutting the server down does not wait on a stalled handler.
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		m.srv.Config.Handler.(*http.ServeMux).HandleFunc("/CampaignManagement/v13/AdGroups/QueryByCampaignId", func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-release:
			}
			_, _ = io.WriteString(w, `{"AdGroups":[]}`)
		})
		c := newMonitorClient(t, m)
		ctx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
		defer cancel()
		start := time.Now()
		got := c.ReadCampaignFlights(ctx, []string{"1", "2"})
		if elapsed := time.Since(start); elapsed > 600*time.Millisecond {
			t.Errorf("flight read took %v, want it bounded by a quarter of the 800ms deadline", elapsed)
		}
		if len(got) != 0 {
			t.Errorf("got %+v, want no flights from reads that ran out of time", got)
		}
		if ctx.Err() != nil {
			t.Errorf("the flight read used the caller's whole deadline")
		}
	})
}
