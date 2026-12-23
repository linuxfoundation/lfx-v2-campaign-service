// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// ─── creative performance (#917) ───

const liCreativeAnalyticsJSON = `{"elements":[` +
	`{"pivotValues":["urn:li:sponsoredCreative:501"],"impressions":400,"clicks":8,"costInLocalCurrency":"9.50","externalWebsiteConversions":1},` +
	`{"pivotValues":["urn:li:sponsoredCreative:502"],"impressions":1200,"clicks":30,"costInLocalCurrency":"31.00","oneClickLeads":4}]}`

// One analytics read and one ad account read (the currency), rows carried onto the model with the
// window the client computed and the row's own ids.
func TestLinkedIn_ReadCreativePerformance_ReadsTheCampaignsCreatives(t *testing.T) {
	d, api := liLeverDispatcher(t, map[string]settingsRoute{
		"/adAnalytics": {status: 200, body: liCreativeAnalyticsJSON},
		liAccountPath:  {status: 200, body: `{"id":123456789,"currency":"EUR"}`},
	})
	perf, err := d.ReadCreativePerformance(context.Background(), "proj", model.ProviderLinkedInAds, liRow(), model.TrailingDays(30))
	if err != nil {
		t.Fatalf("ReadCreativePerformance: %v", err)
	}
	reqs := api.requests()
	if len(reqs) != 2 || reqs[0].Method != http.MethodGet || reqs[0].Path != "/adAnalytics" || reqs[1].Path != liAccountPath {
		t.Fatalf("requests = %+v, want the analytics GET then the account GET", reqs)
	}
	if perf.CampaignID != "camp-1" || perf.PlatformCampaignID != "777" || perf.Days != 30 || perf.Currency != "EUR" {
		t.Errorf("envelope = %+v", perf)
	}
	if perf.ReadAt.IsZero() {
		t.Error("ReadAt was not set")
	}
	if perf.WindowEnd.Sub(perf.WindowStart).Hours() != 29*24 {
		t.Errorf("window %v..%v is not 30 days inclusive", perf.WindowStart, perf.WindowEnd)
	}
	if len(perf.Creatives) != 2 || perf.Creatives[0].CreativeID != "502" || perf.Creatives[1].CreativeID != "501" {
		t.Fatalf("creatives = %+v, want 502 then 501", perf.Creatives)
	}
	c := perf.Creatives[0]
	if !c.SpendMeasured || c.Spend != 31 || c.Leads == nil || *c.Leads != 4 || c.Conversions != nil {
		t.Errorf("creative 502 = %+v", c)
	}
}

// A failed currency read leaves the currency absent and does not fail the creatives.
func TestLinkedIn_ReadCreativePerformance_CurrencyFailureKeepsTheRows(t *testing.T) {
	d, _ := liLeverDispatcher(t, map[string]settingsRoute{
		"/adAnalytics": {status: 200, body: liCreativeAnalyticsJSON},
		liAccountPath:  {status: 500, body: `{}`},
	})
	perf, err := d.ReadCreativePerformance(context.Background(), "proj", model.ProviderLinkedInAds, liRow(), model.TrailingDays(7))
	if err != nil || perf.Currency != "" || len(perf.Creatives) != 2 {
		t.Fatalf("got %+v, %v; want both rows and no currency", perf, err)
	}
}

// Provenance is checked before LinkedIn is contacted: no recorded account, another account than
// the connection's, or a stored id LinkedIn cannot be asked about.
func TestLinkedIn_ReadCreativePerformance_ProvenanceRefusedBeforeAnyRequest(t *testing.T) {
	unrecorded := liRow()
	unrecorded.Result = []byte(`{"campaignId":"777"}`)
	other := liRow()
	other.Result = []byte(`{"accountId":"987654321","campaignId":"777"}`)
	badID := liRow()
	badID.PlatformCampaignID = "urn:li:sponsoredCampaign:777"
	for name, tc := range map[string]struct {
		row  *model.Campaign
		want error
	}{
		"unrecorded account": {unrecorded, domain.ErrCampaignProvenanceUnknown},
		"other account":      {other, domain.ErrCampaignAccountMismatch},
		"non-canonical id":   {badID, domain.ErrCampaignUpstreamIdentityMismatch},
	} {
		t.Run(name, func(t *testing.T) {
			d, api := liLeverDispatcher(t, map[string]settingsRoute{"/adAnalytics": {status: 200, body: liCreativeAnalyticsJSON}})
			_, err := d.ReadCreativePerformance(context.Background(), "proj", model.ProviderLinkedInAds, tc.row, model.TrailingDays(30))
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			for _, r := range api.requests() {
				if r.Path == "/adAnalytics" {
					t.Fatalf("LinkedIn analytics was read: %+v", api.requests())
				}
			}
		})
	}
}

// An upstream failure is an error the service answers 503 (it matches none of the domain arms).
func TestLinkedIn_ReadCreativePerformance_UpstreamFailure(t *testing.T) {
	d, _ := liLeverDispatcher(t, map[string]settingsRoute{"/adAnalytics": {status: 502, body: `{}`}})
	_, err := d.ReadCreativePerformance(context.Background(), "proj", model.ProviderLinkedInAds, liRow(), model.TrailingDays(30))
	if err == nil || errors.Is(err, domain.ErrConnectionNotUsable) || errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("err = %v, want a plain upstream error", err)
	}
}

// #931: with LINKEDIN_ADS_REACH_ENABLED exactly "true" the read makes one more analytics call, for
// reach, and carries reach and frequency onto the creatives; off, it makes none (the request count
// in TestLinkedIn_ReadCreativePerformance_ReadsTheCampaignsCreatives) and leaves them absent.
func TestLinkedIn_ReadCreativePerformance_ReachBehindFlag(t *testing.T) {
	const body = `{"elements":[` +
		`{"pivotValues":["urn:li:sponsoredCreative:501"],"impressions":400,"clicks":8,"costInLocalCurrency":"9.50","videoViews":40,"approximateMemberReach":100}]}`
	for _, tc := range []struct {
		flag string
		on   bool
	}{{"true", true}, {"", false}, {"yes", false}} {
		t.Run("flag="+tc.flag, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsReachEnabled, tc.flag)
			d, api := liLeverDispatcher(t, map[string]settingsRoute{
				"/adAnalytics": {status: 200, body: body},
				liAccountPath:  {status: 200, body: `{"id":123456789,"currency":"EUR"}`},
			})
			perf, err := d.ReadCreativePerformance(context.Background(), "proj", model.ProviderLinkedInAds, liRow(), model.TrailingDays(30))
			if err != nil {
				t.Fatalf("ReadCreativePerformance: %v", err)
			}
			analytics := 0
			for _, r := range api.requests() {
				if r.Path == "/adAnalytics" {
					analytics++
				}
			}
			want := 1
			if tc.on {
				want = 2
			}
			if analytics != want {
				t.Errorf("analytics requests = %d, want %d", analytics, want)
			}
			e := perf.Creatives[0].Engagement
			if e == nil || e.VideoViews == nil || *e.VideoViews != 40 {
				t.Fatalf("engagement = %+v, want video views 40", e)
			}
			if tc.on != (e.Reach != nil && *e.Reach == 100 && e.Frequency != nil && *e.Frequency == 4) {
				t.Errorf("reach/frequency = %v/%v, want 100/4 only when on (on=%v)", e.Reach, e.Frequency, tc.on)
			}
		})
	}
}

// #984: a custom window is read as given, not as trailing days, on both per-campaign reads.
func TestLinkedIn_PerformanceReads_CustomWindow(t *testing.T) {
	window := model.DateRange(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC))
	d, _ := liLeverDispatcher(t, map[string]settingsRoute{
		"/adAnalytics": {status: 200, body: liCreativeAnalyticsJSON},
		liAccountPath:  {status: 200, body: `{"id":123456789,"currency":"EUR"}`},
	})
	perf, err := d.ReadCreativePerformance(context.Background(), "proj", model.ProviderLinkedInAds, liRow(), window)
	if err != nil {
		t.Fatalf("ReadCreativePerformance: %v", err)
	}
	if perf.Days != 14 || !perf.WindowStart.Equal(window.Start) || !perf.WindowEnd.Equal(window.End) {
		t.Errorf("creative window = %d days %v..%v, want 14 days %v..%v", perf.Days, perf.WindowStart, perf.WindowEnd, window.Start, window.End)
	}
	cd, _ := liLeverDispatcher(t, map[string]settingsRoute{"/adAnalytics": {status: 200, body: `{"elements":[]}`}})
	conv, err := cd.ReadConversionPerformance(context.Background(), "proj", model.ProviderLinkedInAds, liRow(), window)
	if err != nil {
		t.Fatalf("ReadConversionPerformance: %v", err)
	}
	if conv.Days != 14 || !conv.WindowStart.Equal(window.Start) || !conv.WindowEnd.Equal(window.End) {
		t.Errorf("conversion window = %d days %v..%v, want 14 days %v..%v", conv.Days, conv.WindowStart, conv.WindowEnd, window.Start, window.End)
	}
}

// #1008: with LINKEDIN_ADS_MEMBER_METRICS_ENABLED exactly "true" the read makes one more analytics
// call, for new follows and profile clicks, and carries them onto the creatives; off, it makes none
// and leaves them absent, even though the main answer here carries the fields.
func TestLinkedIn_ReadCreativePerformance_MemberCountsBehindFlag(t *testing.T) {
	const body = `{"elements":[` +
		`{"pivotValues":["urn:li:sponsoredCreative:501"],"impressions":400,"clicks":8,"costInLocalCurrency":"9.50","videoViews":40,"memberFollows":3,"memberProfileClicks":6}]}`
	for _, tc := range []struct {
		flag string
		on   bool
	}{{"true", true}, {"", false}, {"yes", false}} {
		t.Run("flag="+tc.flag, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsMemberMetricsEnabled, tc.flag)
			d, api := liLeverDispatcher(t, map[string]settingsRoute{
				"/adAnalytics": {status: 200, body: body},
				liAccountPath:  {status: 200, body: `{"id":123456789,"currency":"EUR"}`},
			})
			perf, err := d.ReadCreativePerformance(context.Background(), "proj", model.ProviderLinkedInAds, liRow(), model.TrailingDays(30))
			if err != nil {
				t.Fatalf("ReadCreativePerformance: %v", err)
			}
			analytics := 0
			for _, r := range api.requests() {
				if r.Path == "/adAnalytics" {
					analytics++
				}
			}
			want := 1
			if tc.on {
				want = 2
			}
			if analytics != want {
				t.Errorf("analytics requests = %d, want %d", analytics, want)
			}
			e := perf.Creatives[0].Engagement
			if e == nil || e.VideoViews == nil || *e.VideoViews != 40 {
				t.Fatalf("engagement = %+v, want video views 40", e)
			}
			has := e.MemberFollows != nil && *e.MemberFollows == 3 && e.MemberProfileClicks != nil && *e.MemberProfileClicks == 6
			if has != tc.on || (!tc.on && (e.MemberFollows != nil || e.MemberProfileClicks != nil)) {
				t.Errorf("member follows/profile clicks = %v/%v, want 3/6 only when on (on=%v)", e.MemberFollows, e.MemberProfileClicks, tc.on)
			}
		})
	}
}
