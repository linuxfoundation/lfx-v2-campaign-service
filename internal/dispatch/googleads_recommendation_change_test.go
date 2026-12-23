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

const gRecName = "customers/1234567890/recommendations/r1"

// gRecFake is a fake Google Ads API for the recommendation change: campaign 777, one
// recommendation, and ad group 11's keywords. An apply adds the keyword and removes the
// recommendation; a dismiss marks it dismissed; unless applyWrites is false.
type gRecFake struct {
	mu          sync.Mutex
	channel     string
	status      string
	recType     string
	recAdGroup  string
	recCampaign string
	recText     string
	recMatch    string
	dismissed   bool
	gone        bool
	keywords    []string // "TEXT\x00MATCH"
	bidding     string   // campaign.bidding_strategy_type; MAXIMIZE_CONVERSIONS when empty
	calls       []string // apply/dismiss paths and bodies
	callCode    int
	applyWrites bool
	requests    int
}

func newGRecFake(recType string) *gRecFake {
	return &gRecFake{channel: "SEARCH", status: "PAUSED", recType: recType, recAdGroup: "customers/1234567890/adGroups/11",
		recCampaign: "customers/1234567890/campaigns/777", recText: "ebpf tracing", recMatch: "PHRASE", applyWrites: true}
}

func (f *gRecFake) biddingType() string {
	if f.bidding == "" {
		return "MAXIMIZE_CONVERSIONS"
	}
	return f.bidding
}

func (f *gRecFake) serve(t *testing.T) *GoogleAdsDispatcher {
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
		case strings.HasSuffix(r.URL.Path, "recommendations:apply"), strings.HasSuffix(r.URL.Path, "recommendations:dismiss"):
			f.calls = append(f.calls, r.URL.Path[strings.LastIndex(r.URL.Path, ":")+1:]+" "+string(body))
			if f.callCode != 0 {
				w.WriteHeader(f.callCode)
				_, _ = io.WriteString(w, `{"error":{"code":400,"status":"INVALID_ARGUMENT"}}`)
				return
			}
			if f.applyWrites {
				if strings.HasSuffix(r.URL.Path, ":apply") {
					var req struct {
						Operations []struct {
							Keyword struct {
								MatchType string `json:"matchType"`
							} `json:"keyword"`
						} `json:"operations"`
					}
					_ = json.Unmarshal(body, &req)
					f.keywords = append(f.keywords, f.recText+"\x00"+req.Operations[0].Keyword.MatchType)
					f.gone = true
				} else {
					f.dismissed = true
				}
			}
			_, _ = io.WriteString(w, `{"results":[{"resourceName":"`+gRecName+`"}]}`)
		case strings.Contains(string(body), "FROM recommendation"):
			if f.gone {
				_, _ = io.WriteString(w, `{"results":[]}`)
				return
			}
			rec := map[string]any{"resourceName": gRecName, "type": f.recType, "campaign": f.recCampaign, "dismissed": f.dismissed}
			if f.recAdGroup != "" {
				rec["adGroup"] = f.recAdGroup
			}
			// Every type carries a keyword here, so the allowlist alone refuses a non-KEYWORD apply.
			if f.recText != "" {
				rec["keywordRecommendation"] = map[string]any{"keyword": map[string]any{"text": f.recText, "matchType": f.recMatch}, "recommendedCpcBidMicros": "2000000"}
			}
			out, _ := json.Marshal(map[string]any{"recommendation": rec})
			_, _ = io.WriteString(w, `{"results":[`+string(out)+`]}`)
		case strings.Contains(string(body), "FROM ad_group_criterion"):
			rows := []string{}
			for i, k := range f.keywords {
				text, match, _ := strings.Cut(k, "\x00")
				out, _ := json.Marshal(map[string]any{"campaign": map[string]any{"id": "777"}, "adGroup": map[string]any{"id": "11"},
					"adGroupCriterion": map[string]any{"criterionId": 4000 + i, "type": "KEYWORD", "status": "ENABLED",
						"keyword": map[string]any{"text": text, "matchType": match}}})
				rows = append(rows, strings.Replace(string(out), `"criterionId":`+itoa(4000+i), `"criterionId":"`+itoa(4000+i)+`"`, 1))
			}
			_, _ = io.WriteString(w, `{"results":[`+strings.Join(rows, ",")+`]}`)
		default:
			out, _ := json.Marshal(map[string]any{"campaign": map[string]any{"resourceName": "customers/1234567890/campaigns/777", "id": "777",
				"status": f.status, "advertisingChannelType": f.channel, "biddingStrategyType": f.biddingType()}})
			_, _ = io.WriteString(w, `{"results":[`+string(out)+`]}`)
		}
	}))
	t.Cleanup(apiSrv.Close)
	return NewGoogleAdsDispatcher(
		fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{},
		googleads.WithTokenURL(tokenSrv.URL), googleads.WithBaseURL(apiSrv.URL),
	)
}

func itoa(i int) string { b, _ := json.Marshal(i); return string(b) }

func (f *gRecFake) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *gRecFake) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests
}

// gRecCampaign is a campaign this service created, recording ad group 11.
func gRecCampaign() *model.Campaign {
	return &model.Campaign{ID: "camp-1", Platform: model.ProviderGoogleAds, PlatformCampaignID: "777",
		Result: []byte(`{"customerId":"1234567890","campaignId":"777","campaignBudgetId":"555","adGroupId":"11"}`)}
}

func gRecChange(action string) model.GoogleRecommendationChange {
	return model.GoogleRecommendationChange{ResourceName: gRecName, Action: action}
}

func TestWriteGoogleRecommendation_GateOffRefusesBeforeGoogle(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsRecommendationsApplyEnabled, "")
	f := newGRecFake("KEYWORD")
	_, err := f.serve(t).WriteGoogleRecommendation(context.Background(), "p1", model.ProviderGoogleAds, gRecCampaign(), gRecChange("dismiss"))
	if !errors.Is(err, domain.ErrGoogleRecommendationRejected) || f.requestCount() != 0 {
		t.Fatalf("err = %v, requests = %d; want ErrGoogleRecommendationRejected and Google never contacted", err, f.requestCount())
	}
}

// A KEYWORD recommendation is applied to the recorded ad group with its match type and NO bid,
// and confirmed by reading the keyword back.
func TestWriteGoogleRecommendation_AppliesAKeywordWithNoBid(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsRecommendationsApplyEnabled, "true")
	t.Setenv(constants.EnvGoogleAdsKeywordAddEnabled, "true")
	f := newGRecFake("KEYWORD")
	got, err := f.serve(t).WriteGoogleRecommendation(context.Background(), "p1", model.ProviderGoogleAds, gRecCampaign(), gRecChange("apply"))
	if err != nil {
		t.Fatalf("WriteGoogleRecommendation: %v", err)
	}
	if got.Outcome != model.RecommendationOutcomeApplied || got.Type != "KEYWORD" || got.Keyword == nil ||
		got.Keyword.Text != "ebpf tracing" || got.Keyword.MatchType != "Phrase" || got.Keyword.AdGroupID != "11" || got.Keyword.CriterionID != "4000" {
		t.Fatalf("got %+v keyword %+v", got, got.Keyword)
	}
	calls := f.sent()
	want := `apply {"operations":[{"resourceName":"` + gRecName + `","keyword":{"adGroup":"customers/1234567890/adGroups/11","matchType":"PHRASE"}}]}`
	if len(calls) != 1 || calls[0] != want {
		t.Fatalf("calls = %q\nwant %q", calls, want)
	}
	if strings.Contains(calls[0], "cpcBid") {
		t.Errorf("an apply set a bid: %s", calls[0])
	}
}

func TestWriteGoogleRecommendation_DismissesAnyType(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsRecommendationsApplyEnabled, "true")
	for _, typ := range []string{"CAMPAIGN_BUDGET", "TARGET_CPA_OPT_IN", "KEYWORD"} {
		f := newGRecFake(typ)
		got, err := f.serve(t).WriteGoogleRecommendation(context.Background(), "p1", model.ProviderGoogleAds, gRecCampaign(), gRecChange("dismiss"))
		if err != nil || got.Outcome != model.RecommendationOutcomeDismissed || got.Type != typ {
			t.Fatalf("%s: got %+v, %v", typ, got, err)
		}
		if c := f.sent(); len(c) != 1 || c[0] != `dismiss {"operations":[{"resourceName":"`+gRecName+`"}]}` {
			t.Errorf("%s: calls = %q", typ, c)
		}
	}
	// Already dismissed: nothing is sent.
	f := newGRecFake("KEYWORD")
	f.dismissed = true
	got, err := f.serve(t).WriteGoogleRecommendation(context.Background(), "p1", model.ProviderGoogleAds, gRecCampaign(), gRecChange("dismiss"))
	if err != nil || got.Outcome != model.RecommendationOutcomeAlreadyDismissed || len(f.sent()) != 0 {
		t.Fatalf("already dismissed: got %+v, %v, calls %d", got, err, len(f.sent()))
	}
}

// Every refusal happens before a RecommendationService call.
func TestWriteGoogleRecommendation_Refusals(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsRecommendationsApplyEnabled, "true")
	t.Setenv(constants.EnvGoogleAdsKeywordAddEnabled, "true")
	adopted := gRecCampaign()
	adopted.Result = []byte(`{"customerId":"1234567890","campaignId":"777","adGroupId":"11"}`)
	cases := []struct {
		name     string
		fake     func() *gRecFake
		campaign *model.Campaign
		change   model.GoogleRecommendationChange
		want     error
	}{
		{"budget type", func() *gRecFake { return newGRecFake("CAMPAIGN_BUDGET") }, nil, gRecChange("apply"), domain.ErrGoogleRecommendationRejected},
		{"bidding type", func() *gRecFake { return newGRecFake("MAXIMIZE_CONVERSIONS_OPT_IN") }, nil, gRecChange("apply"), domain.ErrGoogleRecommendationRejected},
		{"ad copy type", func() *gRecFake { return newGRecFake("RESPONSIVE_SEARCH_AD") }, nil, gRecChange("apply"), domain.ErrGoogleRecommendationRejected},
		{"bad action", func() *gRecFake { return newGRecFake("KEYWORD") }, nil, gRecChange("accept"), domain.ErrGoogleRecommendationRejected},
		{"bad resource name", func() *gRecFake { return newGRecFake("KEYWORD") }, nil,
			model.GoogleRecommendationChange{ResourceName: "customers/9999999999/recommendations/r1", Action: "dismiss"}, domain.ErrGoogleRecommendationRejected},
		{"adopted", func() *gRecFake { return newGRecFake("KEYWORD") }, adopted, gRecChange("dismiss"), domain.ErrGoogleRecommendationUnwritable},
		{"removed campaign", func() *gRecFake { f := newGRecFake("KEYWORD"); f.status = "REMOVED"; return f }, nil, gRecChange("dismiss"), domain.ErrGoogleRecommendationUnwritable},
		{"gone", func() *gRecFake { f := newGRecFake("KEYWORD"); f.gone = true; return f }, nil, gRecChange("dismiss"), domain.ErrGoogleRecommendationGone},
		{"dismissed apply", func() *gRecFake { f := newGRecFake("KEYWORD"); f.dismissed = true; return f }, nil, gRecChange("apply"), domain.ErrGoogleRecommendationUnwritable},
		{"not search", func() *gRecFake { f := newGRecFake("KEYWORD"); f.channel = "DISPLAY"; return f }, nil, gRecChange("apply"), domain.ErrGoogleRecommendationUnwritable},
		{"manual cpc", func() *gRecFake { f := newGRecFake("KEYWORD"); f.bidding = "MANUAL_CPC"; return f }, nil, gRecChange("apply"), domain.ErrGoogleRecommendationUnwritable},
		{"unknown bidding", func() *gRecFake { f := newGRecFake("KEYWORD"); f.bidding = "MANUAL_CPM"; return f }, nil, gRecChange("apply"), domain.ErrGoogleRecommendationUnwritable},
		{"foreign ad group", func() *gRecFake {
			f := newGRecFake("KEYWORD")
			f.recAdGroup = "customers/1234567890/adGroups/99"
			return f
		}, nil, gRecChange("apply"), domain.ErrGoogleRecommendationUnwritable},
		{"no ad group", func() *gRecFake { f := newGRecFake("KEYWORD"); f.recAdGroup = ""; return f }, nil, gRecChange("apply"), domain.ErrGoogleRecommendationUnwritable},
		{"bad keyword text", func() *gRecFake { f := newGRecFake("KEYWORD"); f.recText = "ebpf <script>"; return f }, nil, gRecChange("apply"), domain.ErrGoogleRecommendationRejected},
		{"unknown match type", func() *gRecFake { f := newGRecFake("KEYWORD"); f.recMatch = "NEAR"; return f }, nil, gRecChange("apply"), domain.ErrGoogleRecommendationRejected},
		{"keyword already there", func() *gRecFake {
			f := newGRecFake("KEYWORD")
			f.keywords = []string{"EBPF  Tracing\x00PHRASE"}
			return f
		}, nil, gRecChange("apply"), domain.ErrGoogleRecommendationUnwritable},
		{"google refuses", func() *gRecFake { f := newGRecFake("KEYWORD"); f.callCode = http.StatusBadRequest; return f }, nil, gRecChange("dismiss"), domain.ErrGoogleRecommendationRejected},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.fake()
			camp := tc.campaign
			if camp == nil {
				camp = gRecCampaign()
			}
			_, err := f.serve(t).WriteGoogleRecommendation(context.Background(), "p1", model.ProviderGoogleAds, camp, tc.change)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if tc.name != "google refuses" && len(f.sent()) != 0 {
				t.Errorf("a refusal sent %q", f.sent())
			}
		})
	}
}

func TestWriteGoogleRecommendation_KeywordApplyNeedsTheKeywordAddGate(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsRecommendationsApplyEnabled, "true")
	t.Setenv(constants.EnvGoogleAdsKeywordAddEnabled, "")
	f := newGRecFake("KEYWORD")
	_, err := f.serve(t).WriteGoogleRecommendation(context.Background(), "p1", model.ProviderGoogleAds, gRecCampaign(), gRecChange("apply"))
	if !errors.Is(err, domain.ErrGoogleRecommendationRejected) || len(f.sent()) != 0 {
		t.Fatalf("err = %v, calls %d", err, len(f.sent()))
	}
}

// An acknowledged call whose result does not read back is UNCONFIRMED, never success.
func TestWriteGoogleRecommendation_UnreadBackIsUnconfirmed(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsRecommendationsApplyEnabled, "true")
	t.Setenv(constants.EnvGoogleAdsKeywordAddEnabled, "true")
	for _, action := range []string{"apply", "dismiss"} {
		f := newGRecFake("KEYWORD")
		f.applyWrites = false
		_, err := f.serve(t).WriteGoogleRecommendation(context.Background(), "p1", model.ProviderGoogleAds, gRecCampaign(), gRecChange(action))
		var u interface{ Unconfirmed() bool }
		if !errors.As(err, &u) || !u.Unconfirmed() || len(f.sent()) != 1 {
			t.Fatalf("%s: err = %v, calls %d; want unconfirmed after one call", action, err, len(f.sent()))
		}
	}
}

func TestWriteGoogleRecommendation_RefusesAnotherCampaignsRecommendation(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsRecommendationsApplyEnabled, "true")
	f := newGRecFake("KEYWORD")
	f.recCampaign = "customers/1234567890/campaigns/888"
	_, err := f.serve(t).WriteGoogleRecommendation(context.Background(), "p1", model.ProviderGoogleAds, gRecCampaign(), gRecChange("dismiss"))
	if !errors.Is(err, domain.ErrGoogleRecommendationGone) || !strings.Contains(err.Error(), "outside the requested campaign scope") || len(f.sent()) != 0 {
		t.Fatalf("err = %v, calls %d", err, len(f.sent()))
	}
}
