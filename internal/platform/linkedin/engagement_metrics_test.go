// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

const engagementFields = "videoViews,videoCompletions,landingPageClicks,totalEngagements,documentFirstQuartileCompletions,documentCompletions"

func engI64(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

// #931: the monitor's analytics read projects the engagement counts and carries them onto the row.
// An omitted, null or negative count is nil; a reported 0 is a measured 0; a campaign LinkedIn left
// out of the pivot has no Engagement at all. No reach call is made by the read itself.
func TestListAccountCampaigns_EngagementCounts(t *testing.T) {
	srv, rec := adAccountsServer(t,
		`{"elements":[`+
			`{"id":111,"name":"C111","status":"ACTIVE"},`+
			`{"id":222,"name":"C222","status":"ACTIVE"},`+
			`{"id":444,"name":"C444","status":"PAUSED"}],"metadata":{}}`,
		`{"elements":[`+
			`{"pivotValues":["urn:li:sponsoredCampaign:111"],"impressions":1000,"clicks":50,"costInLocalCurrency":"40.00",`+
			`"videoViews":600,"videoCompletions":200,"landingPageClicks":45,"totalEngagements":130,"documentFirstQuartileCompletions":0,"documentCompletions":0},`+
			`{"pivotValues":["urn:li:sponsoredCampaign:222"],"impressions":800,"clicks":20,"costInLocalCurrency":"10.00",`+
			`"videoViews":null,"landingPageClicks":-3,"totalEngagements":12}]}`,
	)
	c := NewClient(Credentials{AccessToken: "tok"}, RuntimeConfig{}, WithBaseURL(srv.URL), WithClock(fixedClock()))
	rows, err := c.ListAccountCampaigns(context.Background(), "512345678", 7)
	if err != nil {
		t.Fatalf("ListAccountCampaigns: %v", err)
	}
	byID := map[string]AccountCampaignRow{}
	for _, r := range rows {
		byID[r.CampaignID] = r
	}
	e := byID["111"].Engagement
	if e == nil || engI64(e.VideoViews) != int64(600) || engI64(e.VideoCompletions) != int64(200) || engI64(e.LandingPageClicks) != int64(45) ||
		engI64(e.TotalEngagements) != int64(130) || engI64(e.DocumentFirstQuartileCompletions) != int64(0) || engI64(e.DocumentCompletions) != int64(0) {
		t.Errorf("111 engagement = %+v", e)
	}
	if e != nil && (e.Reach != nil || e.Frequency != nil) {
		t.Errorf("111 reach/frequency = %v/%v, want nil without a reach read", e.Reach, e.Frequency)
	}
	e = byID["222"].Engagement
	if e == nil || e.VideoViews != nil || e.VideoCompletions != nil || e.LandingPageClicks != nil || engI64(e.TotalEngagements) != int64(12) {
		t.Errorf("222 engagement = %+v, want only total_engagements 12 (null, absent and negative are nil)", e)
	}
	if byID["444"].Engagement != nil {
		t.Errorf("444 had no activity but has engagement %+v", byID["444"].Engagement)
	}
	analytics := 0
	for _, u := range rec.all() {
		if strings.Contains(u, "/adAnalytics") {
			analytics++
			if !strings.Contains(u, engagementFields) || strings.Contains(u, "approximateMemberReach") {
				t.Errorf("analytics request = %s, want the engagement counts projected and reach not", u)
			}
		}
	}
	if analytics != 1 {
		t.Errorf("made %d analytics requests, want 1", analytics)
	}
}

// The projection stays within LinkedIn's documented 20-metric limit for the Analytics finder.
func TestMonitorAnalyticsFields_WithinTheFinderLimit(t *testing.T) {
	if n := len(strings.Split(monitorAnalyticsFields, ",")); n > 20 {
		t.Errorf("monitorAnalyticsFields projects %d fields, LinkedIn allows 20", n)
	}
}

// #931: the per-creative read carries the same counts.
func TestCampaignCreativePerformance_EngagementCounts(t *testing.T) {
	srv, urls := creativePerfServer(t, http.StatusOK, `{"elements":[`+
		`{"pivotValues":["urn:li:sponsoredCreative:30"],"impressions":500,"clicks":5,"costInLocalCurrency":"12.50","documentFirstQuartileCompletions":40,"documentCompletions":9,"totalEngagements":-1}]}`)
	perf, err := creativePerfClient(srv.URL).CampaignCreativePerformance(context.Background(), "512345678", "777", 30)
	if err != nil {
		t.Fatalf("CampaignCreativePerformance: %v", err)
	}
	e := perf.Creatives[0].Engagement
	if engI64(e.DocumentFirstQuartileCompletions) != int64(40) || engI64(e.DocumentCompletions) != int64(9) || e.TotalEngagements != nil || e.VideoViews != nil || e.Reach != nil {
		t.Errorf("engagement = %+v", e)
	}
	if got := urls(); len(got) != 1 || !strings.Contains(got[0], engagementFields) {
		t.Errorf("requests = %v, want one read projecting the engagement counts", got)
	}
}

func TestDecodeReach(t *testing.T) {
	const p = campaignURNPrefix
	good := `{"elements":[` +
		`{"pivotValues":["urn:li:sponsoredCampaign:1"],"approximateMemberReach":400},` +
		`{"pivotValues":["urn:li:sponsoredCampaign:2"],"approximateMemberReach":41000.0},` +
		`{"pivotValues":["urn:li:sponsoredCampaign:3"],"approximateMemberReach":null},` +
		`{"pivotValues":["urn:li:sponsoredCampaign:4"],"approximateMemberReach":-5},` +
		`{"pivotValues":["urn:li:sponsoredCampaign:5"],"approximateMemberReach":12.5},` +
		`{"pivotValues":["urn:li:sponsoredCampaign:6"]},` +
		`{"pivotValues":["urn:li:sponsoredCampaign:7"],"approximateMemberReach":0},` +
		`{"pivotValues":["urn:li:sponsoredCampaign:8"],"approximateMemberReach":12.0000000000000001},` +
		`{"pivotValues":["urn:li:sponsoredCampaign:9"],"approximateMemberReach":-1e-400},` +
		`{"pivotValues":["urn:li:sponsoredCampaign:10"],"approximateMemberReach":9007199254740993.0},` +
		`{"pivotValues":["urn:li:sponsoredCampaign:11"],"approximateMemberReach":4e3},` +
		`{"pivotValues":["urn:li:sponsoredCampaign:12"],"approximateMemberReach":99999999999999999999}]}`
	got, err := decodeReach([]byte(good), p)
	if err != nil {
		t.Fatalf("decodeReach: %v", err)
	}
	// 8 (a fraction that rounds to 12), 9 (an underflowing negative), 11 (an exponent) and 12 (past
	// int64) are not counts; 10 is exactly whole and kept to the unit.
	want := map[string]int64{"1": 400, "2": 41000, "7": 0, "10": 9007199254740993}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("reach[%s] = %d, want %d", k, got[k], v)
		}
	}

	for name, body := range map[string]string{
		"repeated_key":   `{"elements":[{"pivotValues":["urn:li:sponsoredCampaign:1"],"approximateMemberReach":1,"approximateMemberReach":9}]}`,
		"next_page":      `{"elements":[],"paging":{"links":[{"rel":"next","href":"x"}]}}`,
		"no_elements":    `{}`,
		"repeated_pivot": `{"elements":[{"pivotValues":["urn:li:sponsoredCampaign:1"],"approximateMemberReach":1},{"pivotValues":["urn:li:sponsoredCampaign:1"],"approximateMemberReach":2}]}`,
		"other_pivot":    `{"elements":[{"pivotValues":["urn:li:sponsoredCreative:1"],"approximateMemberReach":1}]}`,
		"two_values":     `{"elements":[{"pivotValues":["urn:li:sponsoredCampaign:1","urn:li:sponsoredCampaign:2"],"approximateMemberReach":1}]}`,
		"not_json":       `<html>`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeReach([]byte(body), p); !errors.Is(err, errSideReadUntrusted) {
				t.Errorf("err = %v, want errSideReadUntrusted", err)
			}
		})
	}
	t.Run("element_ceiling", func(t *testing.T) {
		var b strings.Builder
		b.WriteString(`{"elements":[`)
		for i := 0; i < audienceMaxElements; i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(`{"pivotValues":["urn:li:sponsoredCampaign:` + strconv.Itoa(i+1) + `"]}`)
		}
		b.WriteString(`]}`)
		if _, err := decodeReach([]byte(b.String()), p); !errors.Is(err, errSideReadUntrusted) {
			t.Errorf("err = %v, want errSideReadUntrusted at the ceiling", err)
		}
	})
}

func TestLinkedInEngagement_SetReach(t *testing.T) {
	var e model.LinkedInEngagement
	e.SetReach(400, 1000)
	if engI64(e.Reach) != int64(400) || e.Frequency == nil || *e.Frequency != 2.5 {
		t.Errorf("reach 400 / impressions 1000 = %v / %v, want 400 / 2.5", e.Reach, e.Frequency)
	}
	e.SetReach(0, 1000)
	if engI64(e.Reach) != int64(0) || e.Frequency != nil {
		t.Errorf("reach 0 = %v / %v, want a measured 0 and no frequency", e.Reach, e.Frequency)
	}
	e.SetReach(-1, 1000)
	if e.Reach != nil || e.Frequency != nil {
		t.Errorf("negative reach = %v / %v, want nil / nil", e.Reach, e.Frequency)
	}
}

// #931: FillAccountReach makes one pivot=CAMPAIGN reach request over the rows' own window, filtered
// by the account, and sets reach and frequency on the rows the analytics read reported.
func TestFillAccountReach(t *testing.T) {
	srv, rec := adAccountsServer(t,
		`{"elements":[{"id":111,"name":"C111","status":"ACTIVE"},{"id":444,"name":"C444","status":"PAUSED"}],"metadata":{}}`,
		`{"elements":[{"pivotValues":["urn:li:sponsoredCampaign:111"],"impressions":1000,"clicks":50,"costInLocalCurrency":"40.00"}]}`,
		`{"elements":[{"pivotValues":["urn:li:sponsoredCampaign:111"],"approximateMemberReach":250},{"pivotValues":["urn:li:sponsoredCampaign:444"],"approximateMemberReach":9}]}`,
	)
	c := NewClient(Credentials{AccessToken: "tok"}, RuntimeConfig{}, WithBaseURL(srv.URL), WithClock(fixedClock()))
	rows, err := c.ListAccountCampaigns(context.Background(), "512345678", 30)
	if err != nil {
		t.Fatalf("ListAccountCampaigns: %v", err)
	}
	c.FillAccountReach(context.Background(), "512345678", rows)
	uris := rec.all()
	if len(uris) != 3 {
		t.Fatalf("requests = %v, want list, analytics, reach", uris)
	}
	reachURI := uris[2]
	start, end := restLiDate(fixedClock()().UTC().AddDate(0, 0, -29)), restLiDate(fixedClock()().UTC())
	for _, want := range []string{"pivot=CAMPAIGN", "fields=approximateMemberReach,pivotValues", "accounts=List(urn%3Ali%3AsponsoredAccount%3A512345678)",
		"dateRange=(start:" + start + ",end:" + end + ")"} {
		if !strings.Contains(reachURI, want) {
			t.Errorf("reach request %s lacks %s", reachURI, want)
		}
	}
	if strings.Contains(reachURI, "campaigns=") {
		t.Errorf("reach request %s filters by campaign; the account read must not", reachURI)
	}
	for _, r := range rows {
		switch r.CampaignID {
		case "111":
			if r.Engagement == nil || engI64(r.Engagement.Reach) != int64(250) || r.Engagement.Frequency == nil || *r.Engagement.Frequency != 4 {
				t.Errorf("111 engagement = %+v, want reach 250, frequency 4", r.Engagement)
			}
		case "444":
			if r.Engagement != nil {
				t.Errorf("444 was not in the analytics read but has engagement %+v", r.Engagement)
			}
		}
	}
}

// A failed or refused reach read leaves reach and frequency absent and keeps everything else.
func TestFillAccountReach_FailureLeavesReachAbsent(t *testing.T) {
	for name, reachBody := range map[string]string{
		"refused":  `{"elements":[{"pivotValues":["urn:li:sponsoredCampaign:111"],"approximateMemberReach":1},{"pivotValues":["urn:li:sponsoredCampaign:111"],"approximateMemberReach":2}]}`,
		"not_json": `oops`,
	} {
		t.Run(name, func(t *testing.T) {
			srv, _ := adAccountsServer(t,
				`{"elements":[{"id":111,"name":"C111","status":"ACTIVE"}],"metadata":{}}`,
				`{"elements":[{"pivotValues":["urn:li:sponsoredCampaign:111"],"impressions":1000,"clicks":50,"costInLocalCurrency":"40.00","videoViews":3}]}`,
				reachBody,
			)
			c := NewClient(Credentials{AccessToken: "tok"}, RuntimeConfig{}, WithBaseURL(srv.URL), WithClock(fixedClock()))
			rows, err := c.ListAccountCampaigns(context.Background(), "512345678", 30)
			if err != nil {
				t.Fatalf("ListAccountCampaigns: %v", err)
			}
			c.FillAccountReach(context.Background(), "512345678", rows)
			e := rows[0].Engagement
			if e == nil || e.Reach != nil || e.Frequency != nil || engI64(e.VideoViews) != int64(3) || rows[0].Impressions != 1000 {
				t.Errorf("row = %+v / %+v, want counts kept and reach absent", rows[0], e)
			}
		})
	}
}

// A window over LinkedIn's 92-day reach limit is not asked for.
func TestReadReach_WindowOverTheLimitMakesNoRequest(t *testing.T) {
	srv, urls := creativePerfServer(t, http.StatusOK, `{"elements":[]}`)
	c := creativePerfClient(srv.URL)
	end := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	if got := c.readReach(context.Background(), sideReadQuery{pivot: "CAMPAIGN", urnPrefix: campaignURNPrefix, accountID: "512345678",
		start: end.AddDate(0, 0, -92), end: end}); got != nil {
		t.Errorf("93-day window read %v, want nil", got)
	}
	if n := len(urls()); n != 0 {
		t.Errorf("made %d requests for a 93-day window, want 0", n)
	}
	if got := c.readReach(context.Background(), sideReadQuery{pivot: "CAMPAIGN", urnPrefix: campaignURNPrefix, accountID: "512345678",
		start: end.AddDate(0, 0, -91), end: end}); got == nil {
		t.Error("92-day window read nothing, want the (empty) answer")
	}
}

// #931: FillCreativeReach filters by the campaign and the account over the read's window.
func TestFillCreativeReach(t *testing.T) {
	srv, urls := creativePerfServer(t, http.StatusOK,
		`{"elements":[{"pivotValues":["urn:li:sponsoredCreative:30"],"approximateMemberReach":100}]}`)
	c := creativePerfClient(srv.URL)
	ws := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	we := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	perf := &CreativePerformance{WindowStart: ws, WindowEnd: we, Creatives: []CreativePerformanceRow{
		{CreativeID: "30", Impressions: 350}, {CreativeID: "31", Impressions: 10},
	}}
	c.FillCreativeReach(context.Background(), "512345678", "777", perf)
	got := urls()
	if len(got) != 1 {
		t.Fatalf("requests = %v, want one", got)
	}
	for _, want := range []string{"pivot=CREATIVE", "campaigns=List(urn%3Ali%3AsponsoredCampaign%3A777)", "accounts=List(urn%3Ali%3AsponsoredAccount%3A512345678)",
		"fields=approximateMemberReach,pivotValues", "dateRange=(start:" + restLiDate(ws) + ",end:" + restLiDate(we) + ")"} {
		if !strings.Contains(got[0], want) {
			t.Errorf("reach request %s lacks %s", got[0], want)
		}
	}
	if e := perf.Creatives[0].Engagement; engI64(e.Reach) != int64(100) || e.Frequency == nil || *e.Frequency != 3.5 {
		t.Errorf("creative 30 = %+v, want reach 100, frequency 3.5", e)
	}
	if e := perf.Creatives[1].Engagement; e.Reach != nil || e.Frequency != nil {
		t.Errorf("creative 31 had no reach element but reads %+v", e)
	}
}

// A count of an unexpected shape costs only that count: the row keeps its other metrics and the
// read does not fail. A whole double is the same count.
func TestListAccountCampaigns_OddEngagementValueCostsOnlyThatCount(t *testing.T) {
	srv, _ := adAccountsServer(t,
		`{"elements":[{"id":111,"name":"C111","status":"ACTIVE"}],"metadata":{}}`,
		`{"elements":[{"pivotValues":["urn:li:sponsoredCampaign:111"],"impressions":1000,"clicks":50,"costInLocalCurrency":"40.00",`+
			`"videoViews":"many","videoCompletions":2.5,"landingPageClicks":45.0,"totalEngagements":{"x":1}}]}`,
	)
	c := NewClient(Credentials{AccessToken: "tok"}, RuntimeConfig{}, WithBaseURL(srv.URL), WithClock(fixedClock()))
	rows, err := c.ListAccountCampaigns(context.Background(), "512345678", 7)
	if err != nil {
		t.Fatalf("ListAccountCampaigns: %v", err)
	}
	r := rows[0]
	if r.Impressions != 1000 || r.Spend != 40 || r.Engagement == nil {
		t.Fatalf("row = %+v, want its metrics kept", r)
	}
	e := r.Engagement
	if e.VideoViews != nil || e.VideoCompletions != nil || e.TotalEngagements != nil || engI64(e.LandingPageClicks) != int64(45) {
		t.Errorf("engagement = %+v, want only landing page clicks 45", e)
	}
}

// A slow reach answer costs only reach: the fill returns at its own timeout, well before the
// caller's deadline, and leaves reach absent.
func TestFillCreativeReach_SlowAnswerIsBounded(t *testing.T) {
	old := sideReadTimeout
	sideReadTimeout = 50 * time.Millisecond
	t.Cleanup(func() { sideReadTimeout = old })
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
		_, _ = w.Write([]byte(`{"elements":[]}`))
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	c := creativePerfClient(srv.URL)
	ws := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	perf := &CreativePerformance{WindowStart: ws, WindowEnd: ws.AddDate(0, 0, 29), Creatives: []CreativePerformanceRow{{CreativeID: "30", Impressions: 10}}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	began := time.Now()
	c.FillCreativeReach(ctx, "512345678", "777", perf)
	if took := time.Since(began); took > 2*time.Second {
		t.Errorf("FillCreativeReach took %v, want it bounded by its own timeout", took)
	}
	if perf.Creatives[0].Engagement.Reach != nil {
		t.Errorf("reach = %v, want absent after a timeout", *perf.Creatives[0].Engagement.Reach)
	}
	if ctx.Err() != nil {
		t.Error("the caller's context expired; the reach call must not use it up")
	}
}
