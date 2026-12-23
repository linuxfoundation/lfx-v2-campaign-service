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
	"strings"
	"sync"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// gAdTextFake is a fake Google Ads API: campaign 777 holding ad 55~66 of one type, whose text an
// ads:mutate update replaces (per the mask) unless applyWrites is false.
type gAdTextFake struct {
	mu          sync.Mutex
	status      string
	adType      string
	adStatus    string
	found       bool
	ad          map[string]any // the ad's type-specific member, as Google returns it
	mutates     []string
	mutateCode  int
	applyWrites bool
	requests    int
	// failReadAfterMutate answers the ad read with a 500 once a mutate was accepted.
	failReadAfterMutate bool
}

func newGAdTextFake(adType string, member map[string]any) *gAdTextFake {
	return &gAdTextFake{status: "PAUSED", adType: adType, adStatus: "ENABLED", found: true, ad: member, applyWrites: true}
}

func searchAdMember() map[string]any {
	return map[string]any{
		"headlines":    []any{map[string]any{"text": "H1"}, map[string]any{"text": "H2"}, map[string]any{"text": "H3"}},
		"descriptions": []any{map[string]any{"text": "D1"}, map[string]any{"text": "D2"}},
		"path1":        "kubecon",
	}
}

var adTextMemberKey = map[string]string{
	googleads.AdTypeResponsiveSearch:    "responsiveSearchAd",
	googleads.AdTypeResponsiveDisplay:   "responsiveDisplayAd",
	googleads.AdTypeDemandGenMultiAsset: "demandGenMultiAssetAd",
}

func (f *gAdTextFake) serve(t *testing.T) *GoogleAdsDispatcher {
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
		case strings.Contains(r.URL.Path, "ads:mutate"):
			f.mutates = append(f.mutates, string(body))
			if f.mutateCode != 0 {
				w.WriteHeader(f.mutateCode)
				_, _ = io.WriteString(w, `{"error":{"code":400,"status":"INVALID_ARGUMENT"}}`)
				return
			}
			var req struct {
				Operations []struct {
					Update     map[string]json.RawMessage `json:"update"`
					UpdateMask string                     `json:"updateMask"`
				} `json:"operations"`
			}
			_ = json.Unmarshal(body, &req)
			op := req.Operations[0]
			var name string
			_ = json.Unmarshal(op.Update["resourceName"], &name)
			if f.applyWrites {
				var sent map[string]any
				_ = json.Unmarshal(op.Update[adTextMemberKey[f.adType]], &sent)
				for _, path := range strings.Split(op.UpdateMask, ",") {
					field := path[strings.Index(path, ".")+1:]
					key := map[string]string{"long_headline": "longHeadline", "business_name": "businessName"}[field]
					if key == "" {
						key = field
					}
					if v, ok := sent[key]; ok {
						f.ad[key] = v
					} else {
						delete(f.ad, key)
					}
				}
			}
			_, _ = io.WriteString(w, `{"results":[{"resourceName":"`+name+`"}]}`)
		case strings.Contains(string(body), "FROM ad_group_ad"):
			if f.failReadAfterMutate && len(f.mutates) > 0 {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, `{"error":{"code":500,"status":"INTERNAL"}}`)
				return
			}
			if !f.found {
				_, _ = io.WriteString(w, `{"results":[]}`)
				return
			}
			out, _ := json.Marshal(map[string]any{"campaign": map[string]any{"id": "777"},
				"adGroup":   map[string]any{"id": "55", "status": "ENABLED"},
				"adGroupAd": map[string]any{"status": f.adStatus, "ad": map[string]any{"id": "66", "type": f.adType, adTextMemberKey[f.adType]: f.ad}}})
			_, _ = io.WriteString(w, `{"results":[`+string(out)+`]}`)
		default:
			out, _ := json.Marshal(map[string]any{"campaign": map[string]any{"id": "777", "status": f.status, "advertisingChannelType": "SEARCH"}})
			_, _ = io.WriteString(w, `{"results":[`+string(out)+`]}`)
		}
	}))
	t.Cleanup(apiSrv.Close)
	return NewGoogleAdsDispatcher(
		fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{},
		googleads.WithTokenURL(tokenSrv.URL), googleads.WithBaseURL(apiSrv.URL),
	)
}

func (f *gAdTextFake) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests
}

func (f *gAdTextFake) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.mutates...)
}

func strp(s string) *string { return &s }

func lines(texts ...string) []model.GoogleAdTextLine {
	out := make([]model.GoogleAdTextLine, len(texts))
	for i, s := range texts {
		out[i] = model.GoogleAdTextLine{Text: s}
	}
	return out
}

func TestReadGoogleAdText_ReportsTheText(t *testing.T) {
	member := searchAdMember()
	member["headlines"] = []any{map[string]any{"text": "H1", "pinnedField": "HEADLINE_1"}, map[string]any{"text": "H2", "pinnedField": "UNSPECIFIED"}, map[string]any{"text": "H3"}}
	f := newGAdTextFake(googleads.AdTypeResponsiveSearch, member)
	got, err := f.serve(t).ReadGoogleAdText(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(), "55", "66")
	if err != nil {
		t.Fatalf("ReadGoogleAdText: %v", err)
	}
	if !got.Editable || len(got.Headlines) != 3 || got.Headlines[0].PinnedField != "HEADLINE_1" || got.Headlines[1].PinnedField != "" ||
		got.Path1 != "kubecon" || strings.Join(got.EditableFields, ",") != "headlines,descriptions,path1,path2" {
		t.Fatalf("got %+v", got)
	}
	// A video ad reads but is not editable.
	f = newGAdTextFake("DEMAND_GEN_VIDEO_RESPONSIVE_AD", map[string]any{})
	got, err = f.serve(t).ReadGoogleAdText(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(), "55", "66")
	if err != nil || got.Editable || len(got.EditableFields) != 0 {
		t.Fatalf("video: got %+v err %v", got, err)
	}
}

func TestWriteGoogleAdText_GateOffRefusesBeforeGoogle(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsAdTextUpdateEnabled, "")
	f := newGAdTextFake(googleads.AdTypeResponsiveSearch, searchAdMember())
	_, err := f.serve(t).WriteGoogleAdText(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(),
		model.GoogleAdTextChange{AdGroupID: "55", AdID: "66", Path1: strp("kc")})
	if n := f.requestCount(); !errors.Is(err, domain.ErrGoogleAdTextRejected) || n != 0 {
		t.Fatalf("err = %v, requests = %d; want ErrGoogleAdTextRejected and Google never contacted", err, n)
	}
}

func TestWriteGoogleAdText_SendsOnlyTheChangedFields(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsAdTextUpdateEnabled, "true")
	f := newGAdTextFake(googleads.AdTypeResponsiveSearch, searchAdMember())
	// descriptions are sent unchanged, so only headlines and path1 reach the mask.
	got, err := f.serve(t).WriteGoogleAdText(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(),
		model.GoogleAdTextChange{AdGroupID: "55", AdID: "66",
			Headlines:    []model.GoogleAdTextLine{{Text: "New 1", PinnedField: "headline_1"}, {Text: "New 2"}, {Text: "New 3"}},
			Descriptions: lines("D1", "D2"), Path1: strp("")})
	if err != nil {
		t.Fatalf("WriteGoogleAdText: %v", err)
	}
	m := f.sent()
	if len(m) != 1 || !strings.Contains(m[0], `"resourceName":"customers/1234567890/ads/66"`) ||
		!strings.Contains(m[0], `"updateMask":"responsive_search_ad.headlines,responsive_search_ad.path1"`) ||
		!strings.Contains(m[0], `{"text":"New 1","pinnedField":"HEADLINE_1"}`) || strings.Contains(m[0], `"descriptions"`) {
		t.Fatalf("mutates = %v", m)
	}
	if strings.Join(got.UpdatedFields, ",") != "headlines,path1" || got.Path1 != "" || got.Headlines[0].Text != "New 1" {
		t.Fatalf("got %+v", got)
	}
}

func TestWriteGoogleAdText_DisplayAndDemandGen(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsAdTextUpdateEnabled, "true")
	f := newGAdTextFake(googleads.AdTypeResponsiveDisplay, map[string]any{"headlines": []any{map[string]any{"text": "H"}},
		"longHeadline": map[string]any{"text": "Long"}, "descriptions": []any{map[string]any{"text": "D"}}, "businessName": "LF",
		"marketingImages": []any{map[string]any{"asset": "customers/1234567890/assets/1"}}})
	got, err := f.serve(t).WriteGoogleAdText(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(),
		model.GoogleAdTextChange{AdGroupID: "55", AdID: "66", LongHeadline: strp("A longer headline"), BusinessName: strp("Linux Foundation")})
	if err != nil {
		t.Fatalf("display: %v", err)
	}
	m := f.sent()
	if len(m) != 1 || !strings.Contains(m[0], `"updateMask":"responsive_display_ad.long_headline,responsive_display_ad.business_name"`) ||
		strings.Contains(m[0], "marketingImages") || got.LongHeadline != "A longer headline" {
		t.Fatalf("display mutates = %v got %+v", m, got)
	}
	f = newGAdTextFake(googleads.AdTypeDemandGenMultiAsset, map[string]any{"headlines": []any{map[string]any{"text": "H"}},
		"descriptions": []any{map[string]any{"text": "D"}}, "businessName": "LF"})
	if _, err := f.serve(t).WriteGoogleAdText(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(),
		model.GoogleAdTextChange{AdGroupID: "55", AdID: "66", Descriptions: lines("D", "Another")}); err != nil {
		t.Fatalf("demand gen: %v", err)
	}
	if m := f.sent(); len(m) != 1 || !strings.Contains(m[0], `"updateMask":"demand_gen_multi_asset_ad.descriptions"`) {
		t.Fatalf("demand gen mutates = %v", m)
	}
}

func TestWriteGoogleAdText_UnchangedSendsNothing(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsAdTextUpdateEnabled, "true")
	f := newGAdTextFake(googleads.AdTypeResponsiveSearch, searchAdMember())
	got, err := f.serve(t).WriteGoogleAdText(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(),
		model.GoogleAdTextChange{AdGroupID: "55", AdID: "66", Headlines: lines(" H1", "H2", "H3 "), Path1: strp("kubecon")})
	if err != nil || len(f.sent()) != 0 || len(got.UpdatedFields) != 0 {
		t.Fatalf("got %+v err %v mutates %d", got, err, len(f.sent()))
	}
}

func TestWriteGoogleAdText_Refusals(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsAdTextUpdateEnabled, "true")
	adopted := gBidStrategyCampaign()
	adopted.Result = []byte(`{"customerId":"1234567890","campaignId":"777"}`)
	path := model.GoogleAdTextChange{AdGroupID: "55", AdID: "66", Path1: strp("kc")}
	search := func(mod func(*gAdTextFake)) *gAdTextFake {
		f := newGAdTextFake(googleads.AdTypeResponsiveSearch, searchAdMember())
		if mod != nil {
			mod(f)
		}
		return f
	}
	cases := []struct {
		name     string
		fake     *gAdTextFake
		campaign *model.Campaign
		change   model.GoogleAdTextChange
		want     error
	}{
		{"too few headlines", search(nil), gBidStrategyCampaign(), model.GoogleAdTextChange{AdGroupID: "55", AdID: "66", Headlines: lines("A", "B")}, domain.ErrGoogleAdTextRejected},
		{"pins leave a position empty", search(nil), gBidStrategyCampaign(), model.GoogleAdTextChange{AdGroupID: "55", AdID: "66",
			Headlines: []model.GoogleAdTextLine{{Text: "A", PinnedField: "HEADLINE_1"}, {Text: "B", PinnedField: "HEADLINE_1"}, {Text: "C", PinnedField: "HEADLINE_1"}}}, domain.ErrGoogleAdTextRejected},
		{"path2 without path1", search(nil), gBidStrategyCampaign(), model.GoogleAdTextChange{AdGroupID: "55", AdID: "66", Path1: strp(""), Path2: strp("na")}, domain.ErrGoogleAdTextRejected},
		{"field the type lacks", search(nil), gBidStrategyCampaign(), model.GoogleAdTextChange{AdGroupID: "55", AdID: "66", BusinessName: strp("LF")}, domain.ErrGoogleAdTextRejected},
		{"bad id", search(nil), gBidStrategyCampaign(), model.GoogleAdTextChange{AdGroupID: "5x", AdID: "66", Path1: strp("kc")}, domain.ErrGoogleAdTextRejected},
		{"video ad", newGAdTextFake("DEMAND_GEN_VIDEO_RESPONSIVE_AD", map[string]any{}), gBidStrategyCampaign(), path, domain.ErrGoogleAdTextUnwritable},
		{"ad not in campaign", search(func(f *gAdTextFake) { f.found = false }), gBidStrategyCampaign(), path, domain.ErrGoogleAdTextUnwritable},
		{"removed ad", search(func(f *gAdTextFake) { f.adStatus = "REMOVED" }), gBidStrategyCampaign(), path, domain.ErrGoogleAdTextUnwritable},
		{"removed campaign", search(func(f *gAdTextFake) { f.status = "REMOVED" }), gBidStrategyCampaign(), path, domain.ErrGoogleAdTextUnwritable},
		{"adopted", search(nil), adopted, path, domain.ErrGoogleAdTextUnwritable},
		{"google refuses", search(func(f *gAdTextFake) { f.mutateCode = http.StatusBadRequest }), gBidStrategyCampaign(), path, domain.ErrGoogleAdTextRejected},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.fake.serve(t).WriteGoogleAdText(context.Background(), "p1", model.ProviderGoogleAds, tc.campaign, tc.change)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			var refused interface{ AdTextRefusalReason() string }
			if !errors.As(err, &refused) || refused.AdTextRefusalReason() == "" {
				t.Fatalf("err = %v carries no client-safe reason", err)
			}
			if tc.name != "google refuses" && len(tc.fake.sent()) != 0 {
				t.Fatal("a mutate was sent for a refused change")
			}
		})
	}
}

func TestWriteGoogleAdText_AmbiguousOutcomesAreUnconfirmed(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsAdTextUpdateEnabled, "true")
	change := model.GoogleAdTextChange{AdGroupID: "55", AdID: "66", Path1: strp("kc")}
	var u interface{ Unconfirmed() bool }
	// Google acknowledges but the re-read shows nothing changed.
	f := newGAdTextFake(googleads.AdTypeResponsiveSearch, searchAdMember())
	f.applyWrites = false
	if _, err := f.serve(t).WriteGoogleAdText(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(), change); !errors.As(err, &u) || !u.Unconfirmed() {
		t.Fatalf("mismatch: err = %v, want unconfirmed", err)
	}
	// A 5xx on the mutate may have been applied.
	f = newGAdTextFake(googleads.AdTypeResponsiveSearch, searchAdMember())
	f.mutateCode = http.StatusInternalServerError
	_, err := f.serve(t).WriteGoogleAdText(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(), change)
	if !errors.As(err, &u) || !u.Unconfirmed() || errors.Is(err, domain.ErrGoogleAdTextRejected) {
		t.Fatalf("5xx: err = %v, want unconfirmed", err)
	}
	// An acknowledged mutate whose re-read fails.
	f = newGAdTextFake(googleads.AdTypeResponsiveSearch, searchAdMember())
	f.failReadAfterMutate = true
	_, err = f.serve(t).WriteGoogleAdText(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(), change)
	if !errors.As(err, &u) || !u.Unconfirmed() || errors.Is(err, domain.ErrGoogleAdTextRejected) {
		t.Fatalf("failed re-read: err = %v, want unconfirmed", err)
	}
}
