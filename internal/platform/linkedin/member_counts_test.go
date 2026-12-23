// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

const memberCountsFields = "fields=memberFollows,memberProfileClicks,pivotValues"

// #1008: FillAccountMemberCounts makes one pivot=CAMPAIGN request over the rows' own window,
// filtered by the account, for both counts. A reported count (0 included) is kept; an absent,
// null, negative or fractional one is nil, never 0; a row the analytics read did not report gets
// nothing.
func TestFillAccountMemberCounts(t *testing.T) {
	srv, rec := adAccountsServer(t,
		`{"elements":[{"id":111,"name":"C111","status":"ACTIVE"},{"id":222,"name":"C222","status":"ACTIVE"},{"id":444,"name":"C444","status":"PAUSED"}],"metadata":{}}`,
		`{"elements":[`+
			`{"pivotValues":["urn:li:sponsoredCampaign:111"],"impressions":1000,"clicks":50,"costInLocalCurrency":"40.00"},`+
			`{"pivotValues":["urn:li:sponsoredCampaign:222"],"impressions":800,"clicks":20,"costInLocalCurrency":"10.00"}]}`,
		`{"elements":[`+
			`{"pivotValues":["urn:li:sponsoredCampaign:111"],"memberFollows":12,"memberProfileClicks":0},`+
			`{"pivotValues":["urn:li:sponsoredCampaign:222"],"memberFollows":null,"memberProfileClicks":-2},`+
			`{"pivotValues":["urn:li:sponsoredCampaign:444"],"memberFollows":9,"memberProfileClicks":9}]}`,
	)
	c := NewClient(Credentials{AccessToken: "tok"}, RuntimeConfig{}, WithBaseURL(srv.URL), WithClock(fixedClock()))
	rows, err := c.ListAccountCampaigns(context.Background(), "512345678", 30)
	if err != nil {
		t.Fatalf("ListAccountCampaigns: %v", err)
	}
	c.FillAccountMemberCounts(context.Background(), "512345678", rows)
	uris := rec.all()
	if len(uris) != 3 {
		t.Fatalf("requests = %v, want list, analytics, member counts", uris)
	}
	start, end := restLiDate(fixedClock()().UTC().AddDate(0, 0, -29)), restLiDate(fixedClock()().UTC())
	for _, want := range []string{"pivot=CAMPAIGN", memberCountsFields, "accounts=List(urn%3Ali%3AsponsoredAccount%3A512345678)",
		"dateRange=(start:" + start + ",end:" + end + ")"} {
		if !strings.Contains(uris[2], want) {
			t.Errorf("member counts request %s lacks %s", uris[2], want)
		}
	}
	if strings.Contains(uris[1], "memberFollows") || strings.Contains(uris[1], "memberProfileClicks") {
		t.Errorf("main analytics request %s asks for the member counts; a rejected field would fail the monitor", uris[1])
	}
	for _, r := range rows {
		e := r.Engagement
		switch r.CampaignID {
		case "111":
			if e == nil || engI64(e.MemberFollows) != int64(12) || engI64(e.MemberProfileClicks) != int64(0) {
				t.Errorf("111 engagement = %+v, want follows 12 and a measured 0 profile clicks", e)
			}
		case "222":
			if e == nil || e.MemberFollows != nil || e.MemberProfileClicks != nil {
				t.Errorf("222 engagement = %+v, want both counts absent (null, negative)", e)
			}
		case "444":
			if e != nil {
				t.Errorf("444 was not in the analytics read but has engagement %+v", e)
			}
		}
	}
}

// A refused member-counts call (LinkedIn rejecting the fields) or an untrusted answer leaves both
// counts absent and keeps everything the main read measured.
func TestFillAccountMemberCounts_FailureLeavesCountsAbsent(t *testing.T) {
	for name, body := range map[string]string{
		"rejected": `{"status":400,"message":"Invalid fields: memberFollows"}`,
		"refused":  `{"elements":[{"pivotValues":["urn:li:sponsoredCampaign:111"],"memberFollows":1},{"pivotValues":["urn:li:sponsoredCampaign:111"],"memberFollows":2}]}`,
		"not_json": `oops`,
	} {
		t.Run(name, func(t *testing.T) {
			srv, _ := adAccountsServer(t,
				`{"elements":[{"id":111,"name":"C111","status":"ACTIVE"}],"metadata":{}}`,
				`{"elements":[{"pivotValues":["urn:li:sponsoredCampaign:111"],"impressions":1000,"clicks":50,"costInLocalCurrency":"40.00","videoViews":3}]}`,
				body,
			)
			c := NewClient(Credentials{AccessToken: "tok"}, RuntimeConfig{}, WithBaseURL(srv.URL), WithClock(fixedClock()))
			rows, err := c.ListAccountCampaigns(context.Background(), "512345678", 30)
			if err != nil {
				t.Fatalf("ListAccountCampaigns: %v", err)
			}
			c.FillAccountMemberCounts(context.Background(), "512345678", rows)
			e := rows[0].Engagement
			if e == nil || e.MemberFollows != nil || e.MemberProfileClicks != nil || engI64(e.VideoViews) != int64(3) || rows[0].Impressions != 1000 {
				t.Errorf("row = %+v / %+v, want counts kept and member counts absent", rows[0], e)
			}
		})
	}
}

// #1008: FillCreativeMemberCounts filters by the campaign and the account over the read's window.
func TestFillCreativeMemberCounts(t *testing.T) {
	srv, urls := creativePerfServer(t, http.StatusOK,
		`{"elements":[{"pivotValues":["urn:li:sponsoredCreative:30"],"memberFollows":4,"memberProfileClicks":11}]}`)
	c := creativePerfClient(srv.URL)
	ws := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	we := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	perf := &CreativePerformance{WindowStart: ws, WindowEnd: we, Creatives: []CreativePerformanceRow{
		{CreativeID: "30", Impressions: 350}, {CreativeID: "31", Impressions: 10},
	}}
	c.FillCreativeMemberCounts(context.Background(), "512345678", "777", perf)
	got := urls()
	if len(got) != 1 {
		t.Fatalf("requests = %v, want one", got)
	}
	for _, want := range []string{"pivot=CREATIVE", "campaigns=List(urn%3Ali%3AsponsoredCampaign%3A777)", "accounts=List(urn%3Ali%3AsponsoredAccount%3A512345678)",
		memberCountsFields, "dateRange=(start:" + restLiDate(ws) + ",end:" + restLiDate(we) + ")"} {
		if !strings.Contains(got[0], want) {
			t.Errorf("member counts request %s lacks %s", got[0], want)
		}
	}
	if e := perf.Creatives[0].Engagement; engI64(e.MemberFollows) != int64(4) || engI64(e.MemberProfileClicks) != int64(11) {
		t.Errorf("creative 30 = %+v, want follows 4, profile clicks 11", e)
	}
	if e := perf.Creatives[1].Engagement; e.MemberFollows != nil || e.MemberProfileClicks != nil {
		t.Errorf("creative 31 had no element but reads %+v", e)
	}
}
