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
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// gThemesFake is a fake Google Ads API: campaign 777 with one asset group 55 whose search themes
// an assetGroupSignals:mutate applies (removes then creates) unless applyWrites is false.
type gThemesFake struct {
	mu          sync.Mutex
	channel     string
	status      string
	groups      bool
	themes      map[string]string // criterion id -> text
	nextCrit    int
	mutates     []string
	mutateCode  int
	applyWrites bool
	// failReadAfterMutate answers the signal read with a 500 once a mutate was accepted.
	failReadAfterMutate bool
	// groupGoneAfterMutate lists no asset group once a mutate was accepted.
	groupGoneAfterMutate bool
}

func newGThemesFake(channel string, themes ...string) *gThemesFake {
	f := &gThemesFake{channel: channel, status: "PAUSED", groups: true, themes: map[string]string{}, nextCrit: 900, applyWrites: true}
	for i, t := range themes {
		f.themes[fmt.Sprint(10+i)] = t
	}
	return f
}

func (f *gThemesFake) serve(t *testing.T) *GoogleAdsDispatcher {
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
		switch {
		case strings.Contains(r.URL.Path, "assetGroupSignals:mutate"):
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
						SearchTheme struct {
							Text string `json:"text"`
						} `json:"searchTheme"`
					} `json:"create"`
				} `json:"operations"`
			}
			_ = json.Unmarshal(body, &req)
			results := make([]string, 0, len(req.Operations))
			for _, op := range req.Operations {
				if op.Remove != "" {
					results = append(results, `{"resourceName":"`+op.Remove+`"}`)
					if f.applyWrites {
						delete(f.themes, op.Remove[strings.LastIndex(op.Remove, "~")+1:])
					}
					continue
				}
				f.nextCrit++
				crit := fmt.Sprint(f.nextCrit)
				results = append(results, `{"resourceName":"customers/1234567890/assetGroupSignals/55~`+crit+`"}`)
				if f.applyWrites {
					f.themes[crit] = op.Create.SearchTheme.Text
				}
			}
			_, _ = io.WriteString(w, `{"results":[`+strings.Join(results, ",")+`]}`)
		case strings.Contains(string(body), "FROM asset_group_signal"):
			if f.failReadAfterMutate && len(f.mutates) > 0 {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, `{"error":{"code":500,"status":"INTERNAL"}}`)
				return
			}
			rows := []string{}
			for crit, text := range f.themes {
				out, _ := json.Marshal(map[string]any{"assetGroupSignal": map[string]any{
					"resourceName": "customers/1234567890/assetGroupSignals/55~" + crit,
					"assetGroup":   "customers/1234567890/assetGroups/55", "searchTheme": map[string]any{"text": text}}})
				rows = append(rows, string(out))
			}
			_, _ = io.WriteString(w, `{"results":[`+strings.Join(rows, ",")+`]}`)
		case strings.Contains(string(body), "FROM asset_group "):
			if !f.groups || (f.groupGoneAfterMutate && len(f.mutates) > 0) {
				_, _ = io.WriteString(w, `{"results":[]}`)
				return
			}
			_, _ = io.WriteString(w, `{"results":[{"campaign":{"id":"777"},"assetGroup":{"id":"55","name":"KubeCon","status":"ENABLED"}}]}`)
		default:
			out, _ := json.Marshal(map[string]any{"campaign": map[string]any{"resourceName": "customers/1234567890/campaigns/777", "id": "777",
				"status": f.status, "advertisingChannelType": f.channel, "biddingStrategyType": "MAXIMIZE_CONVERSIONS"}})
			_, _ = io.WriteString(w, `{"results":[`+string(out)+`]}`)
		}
	}))
	t.Cleanup(apiSrv.Close)
	return NewGoogleAdsDispatcher(
		fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{},
		googleads.WithTokenURL(tokenSrv.URL), googleads.WithBaseURL(apiSrv.URL),
	)
}

func (f *gThemesFake) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.mutates...)
}

func TestReadGoogleSearchThemes_ListsGroupsAndThemes(t *testing.T) {
	f := newGThemesFake("PERFORMANCE_MAX", "kubecon", "cloud native")
	got, err := f.serve(t).ReadGoogleSearchThemes(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign())
	if err != nil {
		t.Fatalf("ReadGoogleSearchThemes: %v", err)
	}
	if !got.Editable || len(got.AssetGroups) != 1 || got.AssetGroups[0].ID != "55" ||
		!reflect.DeepEqual(got.AssetGroups[0].Themes, []string{"cloud native", "kubecon"}) {
		t.Fatalf("got %+v", got)
	}
	// Not Performance Max: no asset groups, so a 409 rather than an empty list.
	f = newGThemesFake("SEARCH")
	if _, err := f.serve(t).ReadGoogleSearchThemes(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign()); !errors.Is(err, domain.ErrGoogleSearchThemesUnwritable) {
		t.Fatalf("search: err = %v, want ErrGoogleSearchThemesUnwritable", err)
	}
	// A removed campaign reads, but is not editable.
	f = newGThemesFake("PERFORMANCE_MAX")
	f.status = "REMOVED"
	if got, err := f.serve(t).ReadGoogleSearchThemes(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign()); err != nil || got.Editable {
		t.Fatalf("removed: got %+v err %v, want not editable", got, err)
	}
}

func TestWriteGoogleSearchThemes_GateOffRefusesBeforeGoogle(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsPMaxSearchThemesUpdateEnabled, "")
	f := newGThemesFake("PERFORMANCE_MAX", "kubecon")
	_, err := f.serve(t).WriteGoogleSearchThemes(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(),
		model.GoogleSearchThemesChange{AssetGroupID: "55", Themes: []string{"k8s"}})
	if !errors.Is(err, domain.ErrGoogleSearchThemesRejected) || len(f.sent()) != 0 {
		t.Fatalf("err = %v, mutates = %d; want ErrGoogleSearchThemesRejected and none sent", err, len(f.sent()))
	}
}

func TestWriteGoogleSearchThemes_AddsAndRemovesInOneMutate(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsPMaxSearchThemesUpdateEnabled, "true")
	f := newGThemesFake("PERFORMANCE_MAX", "kubecon", "k8s")
	got, err := f.serve(t).WriteGoogleSearchThemes(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(),
		model.GoogleSearchThemesChange{AssetGroupID: "55", Themes: []string{"kubecon", "service mesh", "cloud native"}})
	if err != nil {
		t.Fatalf("WriteGoogleSearchThemes: %v", err)
	}
	if !reflect.DeepEqual(got.AssetGroup.Themes, []string{"cloud native", "kubecon", "service mesh"}) || got.Added != 2 || got.Removed != 1 {
		t.Fatalf("got %+v", got)
	}
	if m := f.sent(); len(m) != 1 || !strings.Contains(m[0], `"remove":"customers/1234567890/assetGroupSignals/55~11"`) ||
		!strings.Contains(m[0], `"text":"service mesh"`) || !strings.Contains(m[0], `"text":"cloud native"`) {
		t.Fatalf("mutates = %v, want one carrying the k8s remove and both creates", m)
	}
}

func TestWriteGoogleSearchThemes_UnchangedSendsNothing(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsPMaxSearchThemesUpdateEnabled, "true")
	f := newGThemesFake("PERFORMANCE_MAX", "kubecon")
	got, err := f.serve(t).WriteGoogleSearchThemes(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(),
		model.GoogleSearchThemesChange{AssetGroupID: "55", Themes: []string{" kubecon"}})
	if err != nil || len(f.sent()) != 0 || got.Added+got.Removed != 0 {
		t.Fatalf("got %+v err %v mutates %d", got, err, len(f.sent()))
	}
}

func TestWriteGoogleSearchThemes_Refusals(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsPMaxSearchThemesUpdateEnabled, "true")
	adopted := gBidStrategyCampaign()
	adopted.Result = []byte(`{"customerId":"1234567890","campaignId":"777"}`)
	over := make([]string, 51)
	for i := range over {
		over[i] = fmt.Sprintf("theme %d", i)
	}
	cases := []struct {
		name     string
		fake     *gThemesFake
		campaign *model.Campaign
		change   model.GoogleSearchThemesChange
		want     error
	}{
		{"over the cap", newGThemesFake("PERFORMANCE_MAX"), gBidStrategyCampaign(),
			model.GoogleSearchThemesChange{AssetGroupID: "55", Themes: over}, domain.ErrGoogleSearchThemesRejected},
		{"repeat", newGThemesFake("PERFORMANCE_MAX"), gBidStrategyCampaign(),
			model.GoogleSearchThemesChange{AssetGroupID: "55", Themes: []string{"KubeCon", "kubecon"}}, domain.ErrGoogleSearchThemesRejected},
		{"bad group id", newGThemesFake("PERFORMANCE_MAX"), gBidStrategyCampaign(),
			model.GoogleSearchThemesChange{AssetGroupID: "x", Themes: []string{"k"}}, domain.ErrGoogleSearchThemesRejected},
		{"other group", newGThemesFake("PERFORMANCE_MAX"), gBidStrategyCampaign(),
			model.GoogleSearchThemesChange{AssetGroupID: "56", Themes: []string{"k"}}, domain.ErrGoogleAssetGroupAbsent},
		{"not pmax", newGThemesFake("SEARCH"), gBidStrategyCampaign(),
			model.GoogleSearchThemesChange{AssetGroupID: "55", Themes: []string{"k"}}, domain.ErrGoogleSearchThemesUnwritable},
		{"removed", func() *gThemesFake { f := newGThemesFake("PERFORMANCE_MAX"); f.status = "REMOVED"; return f }(), gBidStrategyCampaign(),
			model.GoogleSearchThemesChange{AssetGroupID: "55", Themes: []string{"k"}}, domain.ErrGoogleSearchThemesUnwritable},
		{"adopted", newGThemesFake("PERFORMANCE_MAX"), adopted,
			model.GoogleSearchThemesChange{AssetGroupID: "55", Themes: []string{"k"}}, domain.ErrGoogleSearchThemesUnwritable},
		{"google refuses", func() *gThemesFake {
			f := newGThemesFake("PERFORMANCE_MAX")
			f.mutateCode = http.StatusBadRequest
			return f
		}(), gBidStrategyCampaign(),
			model.GoogleSearchThemesChange{AssetGroupID: "55", Themes: []string{"k"}}, domain.ErrGoogleSearchThemesRejected},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.fake.serve(t).WriteGoogleSearchThemes(context.Background(), "p1", model.ProviderGoogleAds, tc.campaign, tc.change)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			var refused interface{ SearchThemesRefusalReason() string }
			if !errors.As(err, &refused) || refused.SearchThemesRefusalReason() == "" {
				t.Fatalf("err = %v carries no client-safe reason", err)
			}
			if tc.name != "google refuses" && len(tc.fake.sent()) != 0 {
				t.Fatal("a mutate was sent for a refused change")
			}
		})
	}
}

func TestWriteGoogleSearchThemes_AmbiguousOutcomesAreUnconfirmed(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsPMaxSearchThemesUpdateEnabled, "true")
	change := model.GoogleSearchThemesChange{AssetGroupID: "55", Themes: []string{"service mesh"}}
	var u interface{ Unconfirmed() bool }
	// Google acknowledges but the re-read shows nothing changed.
	f := newGThemesFake("PERFORMANCE_MAX", "kubecon")
	f.applyWrites = false
	if _, err := f.serve(t).WriteGoogleSearchThemes(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(), change); !errors.As(err, &u) || !u.Unconfirmed() {
		t.Fatalf("mismatch: err = %v, want unconfirmed", err)
	}
	// A 5xx on the mutate may have been applied.
	f = newGThemesFake("PERFORMANCE_MAX", "kubecon")
	f.mutateCode = http.StatusInternalServerError
	_, err := f.serve(t).WriteGoogleSearchThemes(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(), change)
	if !errors.As(err, &u) || !u.Unconfirmed() || errors.Is(err, domain.ErrGoogleSearchThemesRejected) {
		t.Fatalf("5xx: err = %v, want unconfirmed", err)
	}
	// An acknowledged mutate whose re-read fails.
	f = newGThemesFake("PERFORMANCE_MAX", "kubecon")
	f.failReadAfterMutate = true
	if _, err := f.serve(t).WriteGoogleSearchThemes(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(), change); !errors.As(err, &u) || !u.Unconfirmed() {
		t.Fatalf("failed re-read: err = %v, want unconfirmed", err)
	}
	// The asset group gone on the re-read (removed meanwhile): unconfirmed, never a panic.
	f = newGThemesFake("PERFORMANCE_MAX", "kubecon")
	f.groupGoneAfterMutate = true
	if _, err := f.serve(t).WriteGoogleSearchThemes(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(), change); !errors.As(err, &u) || !u.Unconfirmed() {
		t.Fatalf("group gone: err = %v, want unconfirmed", err)
	}
}
