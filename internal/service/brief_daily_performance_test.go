// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	briefsserver "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_briefs/server"
	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// dailyPerfDispatcher stands in for a platform adapter's DailyPerformanceReader.
type dailyPerfDispatcher struct {
	err     error
	read    *model.CampaignDailyPerformance
	reached bool
	days    int
	window  model.ReadWindow
}

func (d *dailyPerfDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *dailyPerfDispatcher) ReadDailyPerformance(_ context.Context, _ string, _ model.Provider, _ *model.Campaign, window model.ReadWindow) (*model.CampaignDailyPerformance, error) {
	d.reached = true
	d.days = window.Days
	d.window = window
	if d.err != nil {
		return nil, d.err
	}
	return d.read, nil
}

// dailyPerfPayload builds a payload; days 0 leaves Days unset, as a caller naming none does.
func dailyPerfPayload(days int) *briefs.GetCampaignDailyPerformancePayload {
	p := &briefs.GetCampaignDailyPerformancePayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1"}
	if days != 0 {
		p.Days = &days
	}
	return p
}

// #984: the wire body names the window, the currency and every day, oldest first; ctr is in percent,
// an unmeasured spend and an unreported metric are ABSENT, never 0, and an empty list is `[]`.
func TestGetCampaignDailyPerformance_RendersTheWireBody(t *testing.T) {
	three := int64(3)
	d := &dailyPerfDispatcher{read: &model.CampaignDailyPerformance{
		CampaignID: "c1", PlatformCampaignID: "777", Platform: model.ProviderLinkedInAds, Days: 2,
		WindowStart: time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC), WindowEnd: time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC),
		Currency: "EUR", ReadAt: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC),
		Daily: []model.DailyPerformance{
			{Date: time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC), Impressions: 1000, Clicks: 25, Spend: 40.5, SpendMeasured: true, Leads: &three},
			{Date: time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC), Impressions: 0, Clicks: 0},
		},
	}}
	res, err := keywordActionService(t, model.ProviderLinkedInAds, d).GetCampaignDailyPerformance(context.Background(), dailyPerfPayload(30))
	if err != nil {
		t.Fatalf("GetCampaignDailyPerformance: %v", err)
	}
	body, _ := json.Marshal(briefsserver.NewGetCampaignDailyPerformanceResponseBody(res))
	want := `{"campaign_id":"c1","platform_campaign_id":"777","platform":"linkedin-ads","days":2,` +
		`"window_start":"2026-11-20","window_end":"2026-11-21","currency":"EUR","read_at":"2026-12-19T10:00:00Z",` +
		`"daily":[{"date":"2026-11-20","impressions":1000,"clicks":25,"ctr":2.5,"spend":40.5,"leads":3},` +
		`{"date":"2026-11-21","impressions":0,"clicks":0,"ctr":0}]}`
	if string(body) != want {
		t.Errorf("wire body = %s\nwant        %s", body, want)
	}

	d.read.Daily, d.read.Currency = nil, ""
	res, err = keywordActionService(t, model.ProviderLinkedInAds, d).GetCampaignDailyPerformance(context.Background(), dailyPerfPayload(30))
	if err != nil {
		t.Fatalf("GetCampaignDailyPerformance (empty): %v", err)
	}
	body, _ = json.Marshal(briefsserver.NewGetCampaignDailyPerformanceResponseBody(res))
	if got := string(body); !contains(got, `"daily":[]`) || contains(got, `"currency"`) {
		t.Errorf("empty body = %s, want daily [] and no currency key", got)
	}
}

// A custom range reaches the dispatcher as given; one older than LinkedIn's 6 months of daily data
// is 400 before the dispatcher.
func TestGetCampaignDailyPerformance_CustomRange(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	start, end, tooOld := "2026-11-01", "2026-11-30", "2026-06-22"
	d := &dailyPerfDispatcher{read: &model.CampaignDailyPerformance{Platform: model.ProviderLinkedInAds}}
	s := keywordActionService(t, model.ProviderLinkedInAds, d)
	s.SetClock(func() time.Time { return now })
	if _, err := s.GetCampaignDailyPerformance(context.Background(), &briefs.GetCampaignDailyPerformancePayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", StartDate: &start, EndDate: &end}); err != nil {
		t.Fatalf("custom range: %v", err)
	}
	if want := model.DateRange(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)); d.window != want {
		t.Errorf("window = %+v, want %+v", d.window, want)
	}
	d.reached = false
	_, err := s.GetCampaignDailyPerformance(context.Background(), &briefs.GetCampaignDailyPerformancePayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", StartDate: &tooOld, EndDate: &end})
	if _, ok := err.(*briefs.BadRequestError); !ok || d.reached {
		t.Errorf("start on the 6-month floor: got %T (reached %v), want 400 without the dispatcher", err, d.reached)
	}
}

// days passes through; unset is 30; outside 7..90 (or an explicit 0) is 400 before the dispatcher.
func TestGetCampaignDailyPerformance_Days(t *testing.T) {
	read := &model.CampaignDailyPerformance{Platform: model.ProviderLinkedInAds}
	for in, want := range map[int]int{7: 7, 90: 90, 0: 30} {
		d := &dailyPerfDispatcher{read: read}
		if _, err := keywordActionService(t, model.ProviderLinkedInAds, d).GetCampaignDailyPerformance(context.Background(), dailyPerfPayload(in)); err != nil {
			t.Fatalf("days %d: %v", in, err)
		}
		if d.days != want {
			t.Errorf("days %d reached the dispatcher as %d, want %d", in, d.days, want)
		}
	}
	explicitZero := 0
	d := &dailyPerfDispatcher{read: read}
	_, err := keywordActionService(t, model.ProviderLinkedInAds, d).GetCampaignDailyPerformance(context.Background(),
		&briefs.GetCampaignDailyPerformancePayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", Days: &explicitZero})
	if _, ok := err.(*briefs.BadRequestError); !ok || d.reached {
		t.Errorf("explicit days 0: got %T (reached %v), want 400 without the dispatcher", err, d.reached)
	}
	for _, in := range []int{6, 91, -1} {
		d := &dailyPerfDispatcher{read: read}
		_, err := keywordActionService(t, model.ProviderLinkedInAds, d).GetCampaignDailyPerformance(context.Background(), dailyPerfPayload(in))
		if _, ok := err.(*briefs.BadRequestError); !ok || d.reached {
			t.Errorf("days %d: got %T (reached %v), want 400 without the dispatcher", in, err, d.reached)
		}
	}
}

func TestGetCampaignDailyPerformance_OtherPlatformsAre400WithoutContactingTheDispatcher(t *testing.T) {
	for _, p := range []model.Provider{model.ProviderGoogleAds, model.ProviderMicrosoftAds, model.ProviderRedditAds, model.ProviderTwitterAds} {
		d := &dailyPerfDispatcher{}
		_, err := keywordActionService(t, p, d).GetCampaignDailyPerformance(context.Background(), dailyPerfPayload(30))
		if _, ok := err.(*briefs.BadRequestError); !ok {
			t.Errorf("%s: want 400, got %T: %v", p, err, err)
		}
		if d.reached {
			t.Errorf("%s: the dispatcher was reached", p)
		}
	}
}

func TestGetCampaignDailyPerformance_UnprovisionedIs409WithoutContactingTheDispatcher(t *testing.T) {
	d := &dailyPerfDispatcher{}
	_, err := keywordActionServiceUnprovisioned(t, model.ProviderLinkedInAds, d).GetCampaignDailyPerformance(context.Background(), dailyPerfPayload(30))
	if _, ok := err.(*briefs.ConflictError); !ok {
		t.Fatalf("want 409, got %T: %v", err, err)
	}
	if d.reached {
		t.Error("the dispatcher was reached for an unprovisioned campaign")
	}
}

func TestGetCampaignDailyPerformance_ClassifiesFailures(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch), "409 re-dispatched"},
		{domain.ErrCampaignUpstreamIdentityMismatch, "409 recorded LinkedIn id"},
		{domain.ErrCampaignAccountMismatch, "409 reconnect"},
		{fmt.Errorf("%w: linkedin-ads", domain.ErrDailyPerformanceUnsupported), "400"},
		{errors.Join(domain.ErrSystemConnectionNotUsable, domain.ErrConnectionNotUsable), "500"},
		{fmt.Errorf("wrapped: %w", domain.ErrNotFound), "404"},
		{errors.Join(domain.ErrAccountNotSelected, domain.ErrConnectionNotUsable), "409 no ad account"},
		{domain.ErrConnectionNotUsable, "409 not usable"},
		{errors.Join(domain.ErrSystemConnectionMissing, domain.ErrNotFound), "500"},
		{domain.ErrCredentialDecryptionFailed, "500"},
		{errors.New("adAnalytics: 502"), "503"},
	}
	for _, tc := range cases {
		_, err := keywordActionService(t, model.ProviderLinkedInAds, &dailyPerfDispatcher{err: tc.err}).
			GetCampaignDailyPerformance(context.Background(), dailyPerfPayload(30))
		got := ""
		switch e := err.(type) {
		case *briefs.ConflictError:
			got = "409 " + e.Message
		case *briefs.NotFoundError:
			got = "404"
		case *briefs.BadRequestError:
			got = "400"
		case *briefs.InternalServerError:
			got = "500"
		case *briefs.ConnServiceUnavailableError:
			got = "503"
		default:
			got = fmt.Sprintf("%T", err)
		}
		if !matchesClass(got, tc.want) {
			t.Errorf("%v: got %q, want %q", tc.err, got, tc.want)
		}
	}
}

// #1009: a Meta campaign is served with Meta's own range rules (one day, and 37 months back), and its
// refusals name Meta.
func TestGetCampaignDailyPerformance_Meta(t *testing.T) {
	str := func(s string) *string { return &s }
	call := func(d *dailyPerfDispatcher, start, end string) error {
		s := keywordActionService(t, model.ProviderMetaAds, d)
		s.SetClock(func() time.Time { return time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC) })
		_, err := s.GetCampaignDailyPerformance(context.Background(), &briefs.GetCampaignDailyPerformancePayload{
			ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", StartDate: str(start), EndDate: str(end)})
		return err
	}
	read := &model.CampaignDailyPerformance{Platform: model.ProviderMetaAds}
	for _, tc := range []struct {
		start, end string
		days       int
	}{{"2026-12-10", "2026-12-10", 1}, {"2023-11-23", "2023-11-30", 8}} {
		d := &dailyPerfDispatcher{read: read}
		if err := call(d, tc.start, tc.end); err != nil || d.days != tc.days {
			t.Errorf("%s..%s: %v, %d days, want %d", tc.start, tc.end, err, d.days, tc.days)
		}
	}
	for _, tc := range [][2]string{{"2026-12-11", "2026-12-10"}, {"2023-11-22", "2023-11-30"}, {"2026-12-01", "2026-12-23"}} {
		d := &dailyPerfDispatcher{read: read}
		err := call(d, tc[0], tc[1])
		if e, ok := err.(*briefs.BadRequestError); !ok || d.reached || contains(e.Message, "LinkedIn") {
			t.Errorf("%s..%s: got %v (reached %v), want a 400 that does not name LinkedIn", tc[0], tc[1], err, d.reached)
		}
	}
	err := call(&dailyPerfDispatcher{err: domain.ErrConnectionNotUsable}, "2026-12-01", "2026-12-10")
	if e, ok := err.(*briefs.ConflictError); !ok || !contains(e.Message, "Meta Ads connection") {
		t.Errorf("unusable connection: %v, want a 409 naming the Meta Ads connection", err)
	}
}
