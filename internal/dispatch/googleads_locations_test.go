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
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// gLoc is one location criterion of campaign 777 on the fake.
type gLoc struct {
	geo      string
	negative bool
}

// gLocationsFake is a fake Google Ads API: campaign 777 with channel, and location criteria that
// a campaignCriteria:mutate applies (removes then creates) unless applyWrites is false.
type gLocationsFake struct {
	mu          sync.Mutex
	channel     string
	status      string
	locs        map[string]bool // geo -> negative
	paused      map[string]bool // geo -> reported PAUSED
	mutates     []string
	mutateCode  int
	applyWrites bool
	// failReadAfterMutate answers the criteria read with a 500 once a mutate was accepted.
	failReadAfterMutate bool
}

func (f *gLocationsFake) serve(t *testing.T) *GoogleAdsDispatcher {
	t.Helper()
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"access_token":"tok","expires_in":3600,"token_type":"Bearer"}`)
	}))
	t.Cleanup(tokenSrv.Close)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		f.mu.Lock()
		defer f.mu.Unlock()
		if strings.Contains(r.URL.Path, "campaignCriteria:mutate") {
			f.mutates = append(f.mutates, string(body))
			if f.mutateCode != 0 {
				w.WriteHeader(f.mutateCode)
				_, _ = io.WriteString(w, `{"error":{"code":400,"status":"INVALID_ARGUMENT"}}`)
				return
			}
			var req struct {
				Operations []struct {
					Remove string `json:"remove"`
					Create *struct {
						Negative bool `json:"negative"`
						Location struct {
							GeoTargetConstant string `json:"geoTargetConstant"`
						} `json:"location"`
					} `json:"create"`
				} `json:"operations"`
			}
			_ = json.Unmarshal(body, &req)
			results := make([]string, 0, len(req.Operations))
			for _, op := range req.Operations {
				if op.Remove != "" {
					results = append(results, `{"resourceName":"`+op.Remove+`"}`)
					if f.applyWrites {
						delete(f.locs, op.Remove[strings.LastIndex(op.Remove, "~")+1:])
					}
					continue
				}
				geo := strings.TrimPrefix(op.Create.Location.GeoTargetConstant, "geoTargetConstants/")
				results = append(results, `{"resourceName":"customers/1234567890/campaignCriteria/777~`+geo+`"}`)
				if f.applyWrites {
					f.locs[geo] = op.Create.Negative
				}
			}
			_, _ = io.WriteString(w, `{"results":[`+strings.Join(results, ",")+`]}`)
			return
		}
		if strings.Contains(string(body), "FROM campaign_criterion") {
			if f.failReadAfterMutate && len(f.mutates) > 0 {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, `{"error":{"code":500,"status":"INTERNAL"}}`)
				return
			}
			rows := []string{}
			for geo, neg := range f.locs {
				out, _ := json.Marshal(map[string]any{"campaign": map[string]any{"id": "777"}, "campaignCriterion": map[string]any{
					"criterionId": geo, "type": "LOCATION", "status": map[bool]string{false: "ENABLED", true: "PAUSED"}[f.paused[geo]], "negative": neg,
					"location": map[string]any{"geoTargetConstant": "geoTargetConstants/" + geo}}})
				rows = append(rows, string(out))
			}
			_, _ = io.WriteString(w, `{"results":[`+strings.Join(rows, ",")+`]}`)
			return
		}
		out, _ := json.Marshal(map[string]any{"campaign": map[string]any{"resourceName": "customers/1234567890/campaigns/777", "id": "777",
			"status": f.status, "advertisingChannelType": f.channel, "biddingStrategyType": "MANUAL_CPC"}})
		_, _ = io.WriteString(w, `{"results":[`+string(out)+`]}`)
	}))
	t.Cleanup(apiSrv.Close)
	return NewGoogleAdsDispatcher(
		fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{},
		googleads.WithTokenURL(tokenSrv.URL), googleads.WithBaseURL(apiSrv.URL),
	)
}

func (f *gLocationsFake) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.mutates...)
}

func newGLocationsFake(channel string, locs ...gLoc) *gLocationsFake {
	f := &gLocationsFake{channel: channel, status: "PAUSED", locs: map[string]bool{}, paused: map[string]bool{}, applyWrites: true}
	for _, l := range locs {
		f.locs[l.geo] = l.negative
	}
	return f
}

func TestReadGoogleLocations_ReportsTargetedAndExcluded(t *testing.T) {
	f := newGLocationsFake("SEARCH", gLoc{"2840", false}, gLoc{"2250", true})
	got, err := f.serve(t).ReadGoogleLocations(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign())
	if err != nil {
		t.Fatalf("ReadGoogleLocations: %v", err)
	}
	if !reflect.DeepEqual(got.Targeted, []string{"2840"}) || !reflect.DeepEqual(got.Excluded, []string{"2250"}) || !got.Editable || got.ChannelType != "SEARCH" {
		t.Fatalf("got %+v", got)
	}
	// A paused location makes the change refuse, so the read says it is not editable.
	f = newGLocationsFake("SEARCH", gLoc{"2840", false}, gLoc{"2826", false})
	f.paused["2826"] = true
	got, err = f.serve(t).ReadGoogleLocations(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign())
	if err != nil || got.Editable {
		t.Fatalf("paused location: got %+v err %v, want not editable", got, err)
	}
	// Demand Gen keeps its locations on the ad groups: refused, not reported as untargeted.
	f = newGLocationsFake("DEMAND_GEN")
	got, err = f.serve(t).ReadGoogleLocations(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign())
	if !errors.Is(err, domain.ErrGoogleLocationsUnwritable) {
		t.Fatalf("demand gen: got %+v err %v, want ErrGoogleLocationsUnwritable", got, err)
	}
}

func TestWriteGoogleLocations_GateOffRefusesBeforeGoogle(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsLocationUpdateEnabled, "")
	f := newGLocationsFake("SEARCH", gLoc{"2826", false})
	_, err := f.serve(t).WriteGoogleLocations(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(),
		model.GoogleLocationsChange{Targeted: []string{"US"}, KeepExcluded: true})
	if !errors.Is(err, domain.ErrGoogleLocationsRejected) || len(f.sent()) != 0 {
		t.Fatalf("err = %v, mutates = %d; want ErrGoogleLocationsRejected and none sent", err, len(f.sent()))
	}
}

func TestWriteGoogleLocations_AddsAndRemovesInOneMutate(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsLocationUpdateEnabled, "true")
	f := newGLocationsFake("SEARCH", gLoc{"2826", false}, gLoc{"2250", true})
	got, err := f.serve(t).WriteGoogleLocations(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(),
		model.GoogleLocationsChange{Targeted: []string{"US", "GB"}, KeepExcluded: true})
	if err != nil {
		t.Fatalf("WriteGoogleLocations: %v", err)
	}
	if !reflect.DeepEqual(got.Targeted, []string{"2826", "2840"}) || !reflect.DeepEqual(got.Excluded, []string{"2250"}) || got.Added != 1 || got.Removed != 0 {
		t.Fatalf("got %+v", got)
	}
	f2 := newGLocationsFake("PERFORMANCE_MAX", gLoc{"2826", false})
	got, err = f2.serve(t).WriteGoogleLocations(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(),
		model.GoogleLocationsChange{Targeted: []string{"US"}, Excluded: []string{"DE"}})
	if err != nil {
		t.Fatalf("WriteGoogleLocations (pmax): %v", err)
	}
	if m := f2.sent(); len(m) != 1 || !strings.Contains(m[0], `"remove":"customers/1234567890/campaignCriteria/777~2826"`) ||
		!strings.Contains(m[0], `geoTargetConstants/2840`) || !strings.Contains(m[0], `geoTargetConstants/2276`) {
		t.Fatalf("mutates = %v, want one carrying the GB remove and the US and DE creates", m)
	}
	if got.Added != 2 || got.Removed != 1 {
		t.Fatalf("got %+v", got)
	}
}

func TestWriteGoogleLocations_UnchangedSendsNothing(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsLocationUpdateEnabled, "true")
	f := newGLocationsFake("DISPLAY", gLoc{"2840", false})
	got, err := f.serve(t).WriteGoogleLocations(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(),
		model.GoogleLocationsChange{Targeted: []string{"US"}, KeepExcluded: true})
	if err != nil || len(f.sent()) != 0 || got.Added+got.Removed != 0 {
		t.Fatalf("got %+v err %v mutates %d", got, err, len(f.sent()))
	}
}

func TestWriteGoogleLocations_Refusals(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsLocationUpdateEnabled, "true")
	adopted := gBidStrategyCampaign()
	adopted.Result = []byte(`{"customerId":"1234567890","campaignId":"777"}`)
	cases := []struct {
		name     string
		fake     *gLocationsFake
		campaign *model.Campaign
		change   model.GoogleLocationsChange
		want     error
	}{
		{"no location left", newGLocationsFake("SEARCH", gLoc{"2840", false}), gBidStrategyCampaign(),
			model.GoogleLocationsChange{Targeted: []string{}, KeepExcluded: true}, domain.ErrGoogleLocationsRejected},
		{"unmapped code", newGLocationsFake("SEARCH", gLoc{"2840", false}), gBidStrategyCampaign(),
			model.GoogleLocationsChange{Targeted: []string{"USA"}, KeepExcluded: true}, domain.ErrGoogleLocationsRejected},
		{"demand gen", newGLocationsFake("DEMAND_GEN"), gBidStrategyCampaign(),
			model.GoogleLocationsChange{Targeted: []string{"US"}, KeepExcluded: true}, domain.ErrGoogleLocationsUnwritable},
		{"removed", func() *gLocationsFake { f := newGLocationsFake("SEARCH"); f.status = "REMOVED"; return f }(), gBidStrategyCampaign(),
			model.GoogleLocationsChange{Targeted: []string{"US"}, KeepExcluded: true}, domain.ErrGoogleLocationsUnwritable},
		{"adopted", newGLocationsFake("SEARCH"), adopted,
			model.GoogleLocationsChange{Targeted: []string{"US"}, KeepExcluded: true}, domain.ErrGoogleLocationsUnwritable},
		{"paused location", func() *gLocationsFake {
			f := newGLocationsFake("SEARCH", gLoc{"2840", false}, gLoc{"2826", false})
			f.paused["2826"] = true
			return f
		}(), gBidStrategyCampaign(),
			model.GoogleLocationsChange{Targeted: []string{"GB"}, KeepExcluded: true}, domain.ErrGoogleLocationsUnwritable},
		{"google refuses", func() *gLocationsFake {
			f := newGLocationsFake("SEARCH")
			f.mutateCode = http.StatusBadRequest
			return f
		}(), gBidStrategyCampaign(),
			model.GoogleLocationsChange{Targeted: []string{"US"}, KeepExcluded: true}, domain.ErrGoogleLocationsRejected},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.fake.serve(t).WriteGoogleLocations(context.Background(), "p1", model.ProviderGoogleAds, tc.campaign, tc.change)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			var refused interface{ LocationsRefusalReason() string }
			if !errors.As(err, &refused) || refused.LocationsRefusalReason() == "" {
				t.Fatalf("err = %v carries no client-safe reason", err)
			}
			if tc.name == "demand gen" && !strings.Contains(refused.LocationsRefusalReason(), "ad group") {
				t.Fatalf("reason = %q, want it to say Demand Gen locations sit on the ad group", refused.LocationsRefusalReason())
			}
			if tc.name != "google refuses" && len(tc.fake.sent()) != 0 {
				t.Fatal("a mutate was sent for a refused change")
			}
		})
	}
}

func TestWriteGoogleLocations_ReReadMismatchIsUnconfirmed(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsLocationUpdateEnabled, "true")
	f := newGLocationsFake("SEARCH", gLoc{"2826", false})
	f.applyWrites = false // Google acknowledges but the re-read shows nothing changed
	_, err := f.serve(t).WriteGoogleLocations(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(),
		model.GoogleLocationsChange{Targeted: []string{"US"}, KeepExcluded: true})
	var u interface{ Unconfirmed() bool }
	if !errors.As(err, &u) || !u.Unconfirmed() {
		t.Fatalf("err = %v, want unconfirmed", err)
	}
}

func TestWriteGoogleLocations_AmbiguousOutcomesAreUnconfirmed(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsLocationUpdateEnabled, "true")
	var u interface{ Unconfirmed() bool }
	// A 5xx on the mutate may have been applied.
	f := newGLocationsFake("SEARCH", gLoc{"2826", false})
	f.mutateCode = http.StatusInternalServerError
	_, err := f.serve(t).WriteGoogleLocations(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(),
		model.GoogleLocationsChange{Targeted: []string{"US"}, KeepExcluded: true})
	if !errors.As(err, &u) || !u.Unconfirmed() || errors.Is(err, domain.ErrGoogleLocationsRejected) {
		t.Fatalf("5xx: err = %v, want unconfirmed", err)
	}
	// An acknowledged mutate whose re-read fails.
	f = newGLocationsFake("SEARCH", gLoc{"2826", false})
	f.failReadAfterMutate = true
	_, err = f.serve(t).WriteGoogleLocations(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(),
		model.GoogleLocationsChange{Targeted: []string{"US"}, KeepExcluded: true})
	if !errors.As(err, &u) || !u.Unconfirmed() {
		t.Fatalf("failed re-read: err = %v, want unconfirmed", err)
	}
}
