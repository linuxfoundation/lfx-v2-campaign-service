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

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// gSched is one AD_SCHEDULE criterion of campaign 777 on the fake.
type gSched struct {
	day        string
	start, end int // whole hours
	bid        *float64
	paused     bool
}

// gSchedulesFake is a fake Google Ads API: campaign 777 with channel, and ad schedule criteria
// that a campaignCriteria:mutate applies (removes, updates, creates) unless applyWrites is false.
type gSchedulesFake struct {
	mu          sync.Mutex
	channel     string
	status      string
	scheds      map[string]*gSched // criterion id -> interval
	nextCrit    int
	mutates     []string
	mutateCode  int
	applyWrites bool
	// failReadAfterMutate answers the criteria read with a 500 once a mutate was accepted.
	failReadAfterMutate bool
	// requests counts every request to either server, token included.
	requests int
}

func newGSchedulesFake(channel string, scheds ...gSched) *gSchedulesFake {
	f := &gSchedulesFake{channel: channel, status: "PAUSED", scheds: map[string]*gSched{}, nextCrit: 900, applyWrites: true}
	for i := range scheds {
		s := scheds[i]
		f.scheds[fmt.Sprint(10+i)] = &s
	}
	return f
}

func (f *gSchedulesFake) serve(t *testing.T) *GoogleAdsDispatcher {
	t.Helper()
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		f.requests++
		f.mu.Unlock()
		_, _ = io.WriteString(w, `{"access_token":"tok","expires_in":3600,"token_type":"Bearer"}`)
	}))
	t.Cleanup(tokenSrv.Close)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		f.mu.Lock()
		defer f.mu.Unlock()
		f.requests++
		switch {
		case strings.Contains(r.URL.Path, "campaignCriteria:mutate"):
			f.mutates = append(f.mutates, string(body))
			if f.mutateCode != 0 {
				w.WriteHeader(f.mutateCode)
				_, _ = io.WriteString(w, `{"error":{"code":400,"status":"INVALID_ARGUMENT"}}`)
				return
			}
			var req struct {
				Operations []struct {
					Remove string `json:"remove"`
					Update *struct {
						ResourceName string   `json:"resourceName"`
						BidModifier  *float64 `json:"bidModifier"`
					} `json:"update"`
					Create *struct {
						BidModifier *float64 `json:"bidModifier"`
						AdSchedule  struct {
							DayOfWeek string `json:"dayOfWeek"`
							StartHour int    `json:"startHour"`
							EndHour   int    `json:"endHour"`
						} `json:"adSchedule"`
					} `json:"create"`
				} `json:"operations"`
			}
			_ = json.Unmarshal(body, &req)
			results := make([]string, 0, len(req.Operations))
			for _, op := range req.Operations {
				switch {
				case op.Remove != "":
					results = append(results, `{"resourceName":"`+op.Remove+`"}`)
					if f.applyWrites {
						delete(f.scheds, op.Remove[strings.LastIndex(op.Remove, "~")+1:])
					}
				case op.Update != nil:
					results = append(results, `{"resourceName":"`+op.Update.ResourceName+`"}`)
					if s := f.scheds[op.Update.ResourceName[strings.LastIndex(op.Update.ResourceName, "~")+1:]]; s != nil && f.applyWrites {
						s.bid = op.Update.BidModifier
					}
				default:
					f.nextCrit++
					crit := fmt.Sprint(f.nextCrit)
					results = append(results, `{"resourceName":"customers/1234567890/campaignCriteria/777~`+crit+`"}`)
					if f.applyWrites {
						a := op.Create.AdSchedule
						f.scheds[crit] = &gSched{day: a.DayOfWeek, start: a.StartHour, end: a.EndHour, bid: op.Create.BidModifier}
					}
				}
			}
			_, _ = io.WriteString(w, `{"results":[`+strings.Join(results, ",")+`]}`)
		case strings.Contains(string(body), "FROM campaign_criterion"):
			if f.failReadAfterMutate && len(f.mutates) > 0 {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, `{"error":{"code":500,"status":"INTERNAL"}}`)
				return
			}
			rows := []string{}
			for crit, s := range f.scheds {
				cc := map[string]any{"criterionId": crit, "type": "AD_SCHEDULE", "status": map[bool]string{false: "ENABLED", true: "PAUSED"}[s.paused],
					"adSchedule": map[string]any{"dayOfWeek": s.day, "startHour": s.start, "startMinute": "ZERO", "endHour": s.end, "endMinute": "ZERO"}}
				if s.bid != nil {
					cc["bidModifier"] = *s.bid
				}
				out, _ := json.Marshal(map[string]any{"campaign": map[string]any{"id": "777"}, "campaignCriterion": cc})
				rows = append(rows, string(out))
			}
			_, _ = io.WriteString(w, `{"results":[`+strings.Join(rows, ",")+`]}`)
		default:
			out, _ := json.Marshal(map[string]any{"campaign": map[string]any{"resourceName": "customers/1234567890/campaigns/777", "id": "777",
				"status": f.status, "advertisingChannelType": f.channel, "biddingStrategyType": "MANUAL_CPC"}})
			_, _ = io.WriteString(w, `{"results":[`+string(out)+`]}`)
		}
	}))
	t.Cleanup(apiSrv.Close)
	return NewGoogleAdsDispatcher(
		fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{},
		googleads.WithTokenURL(tokenSrv.URL), googleads.WithBaseURL(apiSrv.URL),
	)
}

func (f *gSchedulesFake) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests
}

func (f *gSchedulesFake) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.mutates...)
}

func bid(v float64) *float64 { return &v }

func monday(start, end int, b *float64) model.GoogleAdSchedule {
	return model.GoogleAdSchedule{DayOfWeek: "MONDAY", StartHour: start, EndHour: end, BidModifier: b}
}

func TestReadGoogleAdSchedules_ReportsTheIntervals(t *testing.T) {
	f := newGSchedulesFake("SEARCH", gSched{day: "TUESDAY", start: 9, end: 17}, gSched{day: "MONDAY", start: 9, end: 12, bid: bid(1.2)})
	got, err := f.serve(t).ReadGoogleAdSchedules(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign())
	if err != nil {
		t.Fatalf("ReadGoogleAdSchedules: %v", err)
	}
	if len(got.Schedules) != 2 || got.Schedules[0].DayOfWeek != "MONDAY" || got.Schedules[0].BidModifier == nil || !got.Editable || !got.BidModifierAllowed {
		t.Fatalf("got %+v", got)
	}
	// Demand Gen reads, takes no modifier; a paused interval makes the campaign not editable.
	f = newGSchedulesFake("DEMAND_GEN", gSched{day: "MONDAY", start: 9, end: 12, paused: true})
	got, err = f.serve(t).ReadGoogleAdSchedules(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign())
	if err != nil || got.BidModifierAllowed || got.Editable {
		t.Fatalf("demand gen paused: got %+v err %v", got, err)
	}
	// A Demand Gen interval adjusted in Google Ads makes it not editable too.
	f = newGSchedulesFake("DEMAND_GEN", gSched{day: "MONDAY", start: 9, end: 12, bid: bid(1.3)})
	got, err = f.serve(t).ReadGoogleAdSchedules(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign())
	if err != nil || got.Editable {
		t.Fatalf("demand gen adjusted: got %+v err %v", got, err)
	}
}

func TestWriteGoogleAdSchedules_GateOffRefusesBeforeGoogle(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsAdScheduleUpdateEnabled, "")
	f := newGSchedulesFake("SEARCH")
	_, err := f.serve(t).WriteGoogleAdSchedules(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(),
		model.GoogleAdSchedulesChange{Schedules: []model.GoogleAdSchedule{monday(9, 17, nil)}})
	if !errors.Is(err, domain.ErrGoogleAdSchedulesRejected) || f.requestCount() != 0 {
		t.Fatalf("err = %v, requests = %d; want ErrGoogleAdSchedulesRejected and Google never contacted", err, f.requestCount())
	}
}

func TestWriteGoogleAdSchedules_ChangesInOneMutate(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsAdScheduleUpdateEnabled, "true")
	f := newGSchedulesFake("SEARCH", gSched{day: "MONDAY", start: 9, end: 12}, gSched{day: "TUESDAY", start: 9, end: 17})
	got, err := f.serve(t).WriteGoogleAdSchedules(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(),
		model.GoogleAdSchedulesChange{Schedules: []model.GoogleAdSchedule{monday(9, 12, bid(1.5)), {DayOfWeek: "FRIDAY", StartHour: 8, EndHour: 10}}})
	if err != nil {
		t.Fatalf("WriteGoogleAdSchedules: %v", err)
	}
	if got.Added != 1 || got.Removed != 1 || got.Updated != 1 || len(got.Schedules) != 2 {
		t.Fatalf("got %+v", got)
	}
	m := f.sent()
	if len(m) != 1 || !strings.Contains(m[0], `"remove":"customers/1234567890/campaignCriteria/777~11"`) ||
		!strings.Contains(m[0], `"updateMask":"bid_modifier"`) || !strings.Contains(m[0], `"dayOfWeek":"FRIDAY"`) {
		t.Fatalf("mutates = %v, want one carrying the Tuesday remove, the Monday update and the Friday create", m)
	}
}

func TestWriteGoogleAdSchedules_UnchangedSendsNothing(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsAdScheduleUpdateEnabled, "true")
	f := newGSchedulesFake("DISPLAY", gSched{day: "MONDAY", start: 9, end: 17})
	got, err := f.serve(t).WriteGoogleAdSchedules(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(),
		model.GoogleAdSchedulesChange{Schedules: []model.GoogleAdSchedule{monday(9, 17, bid(1.0))}})
	if err != nil || len(f.sent()) != 0 || got.Added+got.Removed+got.Updated != 0 {
		t.Fatalf("got %+v err %v mutates %d (a 1.0 modifier is no adjustment)", got, err, len(f.sent()))
	}
}

func TestWriteGoogleAdSchedules_Refusals(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsAdScheduleUpdateEnabled, "true")
	adopted := gBidStrategyCampaign()
	adopted.Result = []byte(`{"customerId":"1234567890","campaignId":"777"}`)
	one := model.GoogleAdSchedulesChange{Schedules: []model.GoogleAdSchedule{monday(9, 17, nil)}}
	cases := []struct {
		name     string
		fake     *gSchedulesFake
		campaign *model.Campaign
		change   model.GoogleAdSchedulesChange
		want     error
	}{
		{"overlap", newGSchedulesFake("SEARCH"), gBidStrategyCampaign(),
			model.GoogleAdSchedulesChange{Schedules: []model.GoogleAdSchedule{monday(9, 12, nil), monday(11, 14, nil)}}, domain.ErrGoogleAdSchedulesRejected},
		{"demand gen modifier", newGSchedulesFake("DEMAND_GEN"), gBidStrategyCampaign(),
			model.GoogleAdSchedulesChange{Schedules: []model.GoogleAdSchedule{monday(9, 12, bid(1.2))}}, domain.ErrGoogleAdSchedulesRejected},
		{"video", newGSchedulesFake("VIDEO"), gBidStrategyCampaign(), one, domain.ErrGoogleAdSchedulesUnwritable},
		{"removed", func() *gSchedulesFake { f := newGSchedulesFake("SEARCH"); f.status = "REMOVED"; return f }(), gBidStrategyCampaign(), one, domain.ErrGoogleAdSchedulesUnwritable},
		{"adopted", newGSchedulesFake("SEARCH"), adopted, one, domain.ErrGoogleAdSchedulesUnwritable},
		{"demand gen adjusted interval", newGSchedulesFake("DEMAND_GEN", gSched{day: "MONDAY", start: 9, end: 17, bid: bid(1.3)}), gBidStrategyCampaign(), one, domain.ErrGoogleAdSchedulesUnwritable},
		{"paused interval", newGSchedulesFake("SEARCH", gSched{day: "MONDAY", start: 9, end: 17, paused: true}), gBidStrategyCampaign(), one, domain.ErrGoogleAdSchedulesUnwritable},
		{"google refuses", func() *gSchedulesFake {
			f := newGSchedulesFake("SEARCH")
			f.mutateCode = http.StatusBadRequest
			return f
		}(), gBidStrategyCampaign(), one, domain.ErrGoogleAdSchedulesRejected},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.fake.serve(t).WriteGoogleAdSchedules(context.Background(), "p1", model.ProviderGoogleAds, tc.campaign, tc.change)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			var refused interface{ AdSchedulesRefusalReason() string }
			if !errors.As(err, &refused) || refused.AdSchedulesRefusalReason() == "" {
				t.Fatalf("err = %v carries no client-safe reason", err)
			}
			if tc.name != "google refuses" && len(tc.fake.sent()) != 0 {
				t.Fatal("a mutate was sent for a refused change")
			}
		})
	}
}

func TestWriteGoogleAdSchedules_AmbiguousOutcomesAreUnconfirmed(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsAdScheduleUpdateEnabled, "true")
	change := model.GoogleAdSchedulesChange{Schedules: []model.GoogleAdSchedule{monday(13, 17, nil)}}
	var u interface{ Unconfirmed() bool }
	// Google acknowledges but the re-read shows nothing changed.
	f := newGSchedulesFake("SEARCH", gSched{day: "MONDAY", start: 9, end: 12})
	f.applyWrites = false
	if _, err := f.serve(t).WriteGoogleAdSchedules(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(), change); !errors.As(err, &u) || !u.Unconfirmed() {
		t.Fatalf("mismatch: err = %v, want unconfirmed", err)
	}
	// A 5xx on the mutate may have been applied.
	f = newGSchedulesFake("SEARCH", gSched{day: "MONDAY", start: 9, end: 12})
	f.mutateCode = http.StatusInternalServerError
	_, err := f.serve(t).WriteGoogleAdSchedules(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(), change)
	if !errors.As(err, &u) || !u.Unconfirmed() || errors.Is(err, domain.ErrGoogleAdSchedulesRejected) {
		t.Fatalf("5xx: err = %v, want unconfirmed", err)
	}
	// An acknowledged mutate whose re-read fails.
	f = newGSchedulesFake("SEARCH", gSched{day: "MONDAY", start: 9, end: 12})
	f.failReadAfterMutate = true
	if _, err := f.serve(t).WriteGoogleAdSchedules(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(), change); !errors.As(err, &u) || !u.Unconfirmed() {
		t.Fatalf("failed re-read: err = %v, want unconfirmed", err)
	}
}
