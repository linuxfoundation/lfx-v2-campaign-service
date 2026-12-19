// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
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
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// The capability is type-asserted in the orchestrator, so a drifting signature must fail the build.
var _ service.GoogleKeywordAdder = (*GoogleAdsDispatcher)(nil)

type kwAddReply struct {
	status int
	body   string
}

// kwAddDispatcher routes the settings read, the ad-group keyword read and each
// adGroupCriteria:mutate (answered in order from mutates) to separate canned answers.
func kwAddDispatcher(t *testing.T, settings, keywords string, mutates ...kwAddReply) (*GoogleAdsDispatcher, func() []budgetRequest) {
	t.Helper()
	var (
		mu   sync.Mutex
		seen []budgetRequest
		n    int
	)
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"access_token":"tok","expires_in":3600,"token_type":"Bearer"}`)
	}))
	t.Cleanup(tokenSrv.Close)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, budgetRequest{Method: r.Method, Path: r.URL.Path, Body: string(body)})
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "adGroupCriteria:mutate"):
			if n >= len(mutates) {
				t.Errorf("unexpected mutate %d", n+1)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			m := mutates[n]
			n++
			w.WriteHeader(m.status)
			_, _ = io.WriteString(w, m.body)
		case strings.Contains(string(body), "FROM ad_group_criterion"):
			_, _ = io.WriteString(w, keywords)
		default:
			_, _ = io.WriteString(w, settings)
		}
	}))
	t.Cleanup(apiSrv.Close)
	d := NewGoogleAdsDispatcher(
		fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{},
		googleads.WithTokenURL(tokenSrv.URL), googleads.WithBaseURL(apiSrv.URL),
	)
	return d, func() []budgetRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]budgetRequest(nil), seen...)
	}
}

func kwAddSettings(channel, strategy string) string {
	return `{"results":[{"campaign":{"resourceName":"customers/1234567890/campaigns/777","id":"777","name":"n","status":"PAUSED",` +
		`"advertisingChannelType":"` + channel + `","biddingStrategyType":"` + strategy + `"},` +
		`"campaignBudget":{"id":"555","amountMicros":"10000000","period":"DAILY","explicitlyShared":false}}]}`
}

func kwAddRow(id, text, matchType string) string {
	return `{"campaign":{"id":"777"},"adGroup":{"id":"654"},"adGroupCriterion":{"criterionId":"` + id +
		`","type":"KEYWORD","status":"ENABLED","keyword":{"text":"` + text + `","matchType":"` + matchType + `"}}}`
}

func kwAddOK(id string) kwAddReply {
	return kwAddReply{http.StatusOK, `{"results":[{"resourceName":"customers/1234567890/adGroupCriteria/654~` + id + `"}]}`}
}

func kwAddMutates(reqs []budgetRequest) []budgetRequest {
	var out []budgetRequest
	for _, r := range reqs {
		if strings.Contains(r.Path, "adGroupCriteria:mutate") {
			out = append(out, r)
		}
	}
	return out
}

func enableGoogleKeywordAdd(t *testing.T) {
	t.Helper()
	t.Setenv(constants.EnvGoogleAdsKeywordAddEnabled, "true")
}

func addGoogleKeywords(d *GoogleAdsDispatcher, c *model.Campaign, adGroupID string, kws ...model.KeywordAddition) (string, []model.KeywordTargetingOutcome, error) {
	return d.AddGoogleKeywords(context.Background(), "proj", model.ProviderGoogleAds, c, adGroupID, kws)
}

// The flag must be exactly "true"; anything else refuses before any request.
func TestGoogleAds_AddKeywords_GateOffSendsNothing(t *testing.T) {
	for _, v := range []string{"", "false", "TRUE"} {
		t.Setenv(constants.EnvGoogleAdsKeywordAddEnabled, v)
		d, seen := kwAddDispatcher(t, kwAddSettings("SEARCH", "MANUAL_CPC"), `{"results":[]}`)
		_, _, err := addGoogleKeywords(d, bidCampaign(), "", model.KeywordAddition{Text: "ebpf", MatchType: "Exact"})
		if !errors.Is(err, domain.ErrKeywordTargetingUnsupported) || len(seen()) != 0 {
			t.Fatalf("flag %q: want ErrKeywordTargetingUnsupported with no request, got %v after %d", v, err, len(seen()))
		}
	}
}

// The happy path, on the wire: one ENABLED keyword criterion per mutate on the recorded ad group,
// the bid as cpcBidMicros; an existing keyword with the same match type is ALREADY_PRESENT and
// not sent, while the same text under another match type is a new keyword.
func TestGoogleAds_AddKeywords_AppliesEachAndSkipsPresent(t *testing.T) {
	enableGoogleKeywordAdd(t)
	d, seen := kwAddDispatcher(t, kwAddSettings("SEARCH", "MANUAL_CPC"),
		`{"results":[`+kwAddRow("11", "Cloud Native", "PHRASE")+`]}`, kwAddOK("21"), kwAddOK("22"))
	ag, out, err := addGoogleKeywords(d, bidCampaign(), "",
		model.KeywordAddition{Text: "ebpf  security", MatchType: "Exact", CPCBid: 1.5},
		model.KeywordAddition{Text: "cloud native", MatchType: "Phrase"},
		model.KeywordAddition{Text: "cloud native", MatchType: "Broad"},
	)
	if err != nil || ag != "654" {
		t.Fatalf("AddGoogleKeywords = %q, %v", ag, err)
	}
	want := []model.KeywordTargetingOutcome{
		{Keyword: "ebpf security", MatchType: "Exact", Outcome: model.KeywordOutcomeApplied, CriterionID: "21"},
		{Keyword: "cloud native", MatchType: "Phrase", Outcome: model.KeywordOutcomeAlreadyPresent, CriterionID: "11"},
		{Keyword: "cloud native", MatchType: "Broad", Outcome: model.KeywordOutcomeApplied, CriterionID: "22"},
	}
	if len(out) != len(want) {
		t.Fatalf("outcomes = %+v", out)
	}
	for i := range want {
		if out[i] != want[i] {
			t.Errorf("outcome %d = %+v, want %+v", i, out[i], want[i])
		}
	}
	m := kwAddMutates(seen())
	if len(m) != 2 {
		t.Fatalf("want two mutates, got %d", len(m))
	}
	for _, w := range []string{`customers/1234567890/adGroups/654`, `"status":"ENABLED"`, `"cpcBidMicros":1500000`, `"text":"ebpf security"`, `"matchType":"EXACT"`} {
		if !strings.Contains(m[0].Body, w) {
			t.Errorf("first mutate missing %s: %s", w, m[0].Body)
		}
	}
	if strings.Contains(m[1].Body, "cpcBidMicros") || strings.Count(m[1].Body, `"create"`) != 1 {
		t.Errorf("second mutate must be one create with no bid: %s", m[1].Body)
	}
}

// A refusal is that keyword's alone (the next is still sent); an UNCONFIRMED answer stops the
// rest, which are FAILED NOT_SENT.
func TestGoogleAds_AddKeywords_PerKeywordOutcomes(t *testing.T) {
	enableGoogleKeywordAdd(t)
	d, seen := kwAddDispatcher(t, kwAddSettings("SEARCH", "TARGET_CPA"), `{"results":[]}`,
		kwAddReply{http.StatusBadRequest, `{"error":{"code":400,"message":"bad","status":"INVALID_ARGUMENT"}}`},
		kwAddOK("22"),
		kwAddReply{http.StatusInternalServerError, `{}`},
	)
	_, out, err := addGoogleKeywords(d, bidCampaign(), "654",
		model.KeywordAddition{Text: "a", MatchType: "Broad"},
		model.KeywordAddition{Text: "b", MatchType: "Broad"},
		model.KeywordAddition{Text: "c", MatchType: "Broad"},
		model.KeywordAddition{Text: "d", MatchType: "Broad"},
	)
	if err != nil {
		t.Fatalf("AddGoogleKeywords: %v", err)
	}
	got := []string{out[0].Outcome + "/" + out[0].ErrorCode, out[1].Outcome, out[2].Outcome, out[3].Outcome + "/" + out[3].ErrorCode}
	want := []string{"FAILED/REJECTED", "APPLIED", "UNCONFIRMED", "FAILED/NOT_SENT"}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("outcome %d = %s, want %s", i, got[i], want[i])
		}
	}
	if n := len(kwAddMutates(seen())); n != 3 {
		t.Errorf("want 3 mutates (none after the unconfirmed one), got %d", n)
	}
}

// One keyword whose one mutate is ambiguous has no definite outcome: an UNCONFIRMED error.
func TestGoogleAds_AddKeywords_OnlyUnconfirmedIsAnError(t *testing.T) {
	enableGoogleKeywordAdd(t)
	d, _ := kwAddDispatcher(t, kwAddSettings("SEARCH", "MANUAL_CPC"), `{"results":[]}`, kwAddReply{http.StatusOK, `{"results":[]}`})
	_, out, err := addGoogleKeywords(d, bidCampaign(), "", model.KeywordAddition{Text: "a", MatchType: "Exact"})
	var u interface{ Unconfirmed() bool }
	if out != nil || !errors.As(err, &u) || !u.Unconfirmed() {
		t.Fatalf("want an UNCONFIRMED error, got %+v, %v", out, err)
	}
}

// Every refusal below is decided before the first mutate.
func TestGoogleAds_AddKeywords_RefusesBeforeAnyMutate(t *testing.T) {
	enableGoogleKeywordAdd(t)
	twoGroups := bidCampaign()
	twoGroups.Result = []byte(`{"customerId":"1234567890","adGroupId":"654","adGroups":[{"name":"g1","id":"654"},{"name":"g2","id":"655"}]}`)
	noProvenance := bidCampaign()
	noProvenance.Result = []byte(`{"adGroupId":"654","adGroups":[{"name":"g1","id":"654"}]}`)
	exact := model.KeywordAddition{Text: "ebpf", MatchType: "Exact"}
	withBid := model.KeywordAddition{Text: "ebpf", MatchType: "Exact", CPCBid: 2}
	for _, tc := range []struct {
		name     string
		settings string
		c        *model.Campaign
		adGroup  string
		kw       model.KeywordAddition
		want     error
	}{
		{"invalid characters", kwAddSettings("SEARCH", "MANUAL_CPC"), bidCampaign(), "", model.KeywordAddition{Text: "ebpf!", MatchType: "Exact"}, domain.ErrKeywordTargetingInvalid},
		{"unknown match type", kwAddSettings("SEARCH", "MANUAL_CPC"), bidCampaign(), "", model.KeywordAddition{Text: "ebpf", MatchType: "Fuzzy"}, domain.ErrKeywordTargetingInvalid},
		{"ad group not recorded", kwAddSettings("SEARCH", "MANUAL_CPC"), bidCampaign(), "999", exact, domain.ErrKeywordAddAdGroupNotOwned},
		{"several ad groups, none named", kwAddSettings("SEARCH", "MANUAL_CPC"), twoGroups, "", exact, domain.ErrCampaignSeveralAdGroups},
		{"provenance unknown", kwAddSettings("SEARCH", "MANUAL_CPC"), noProvenance, "", exact, domain.ErrCampaignProvenanceUnknown},
		{"not a search campaign", kwAddSettings("DISPLAY", "MANUAL_CPC"), bidCampaign(), "", exact, domain.ErrKeywordAddNotSearch},
		{"bid without manual cpc", kwAddSettings("SEARCH", "MAXIMIZE_CONVERSIONS"), bidCampaign(), "", withBid, domain.ErrKeywordAddBidNotManualCPC},
		{"campaign gone", `{"results":[]}`, bidCampaign(), "", exact, domain.ErrPlatformCampaignAbsent},
		{"campaign removed", strings.Replace(kwAddSettings("SEARCH", "MANUAL_CPC"), `"status":"PAUSED"`, `"status":"REMOVED"`, 1), bidCampaign(), "", exact, domain.ErrPlatformCampaignAbsent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, seen := kwAddDispatcher(t, tc.settings, `{"results":[]}`)
			_, _, err := addGoogleKeywords(d, tc.c, tc.adGroup, tc.kw)
			if !errors.Is(err, tc.want) {
				t.Fatalf("want %v, got %v", tc.want, err)
			}
			if m := kwAddMutates(seen()); len(m) != 0 {
				t.Fatalf("a refusal still sent %d mutate(s)", len(m))
			}
		})
	}
	t.Run("the second ad group can be named", func(t *testing.T) {
		d, seen := kwAddDispatcher(t, kwAddSettings("SEARCH", "MANUAL_CPC"), `{"results":[]}`,
			kwAddReply{http.StatusOK, `{"results":[{"resourceName":"customers/1234567890/adGroupCriteria/655~31"}]}`})
		ag, out, err := addGoogleKeywords(d, twoGroups, "655", exact)
		if err != nil || ag != "655" || out[0].Outcome != model.KeywordOutcomeApplied {
			t.Fatalf("AddGoogleKeywords = %q %+v %v", ag, out, err)
		}
		if m := kwAddMutates(seen()); len(m) != 1 || !strings.Contains(m[0].Body, "adGroups/655") {
			t.Fatalf("want one mutate on ad group 655, got %+v", m)
		}
	})
}

// A keyword the ad group holds PAUSED is not resent and is not reported as targeted.
func TestGoogleAds_AddKeywords_PausedMatchIsNotTargeted(t *testing.T) {
	enableGoogleKeywordAdd(t)
	row := strings.Replace(kwAddRow("11", "ebpf", "EXACT"), `"ENABLED"`, `"PAUSED"`, 1)
	d, seen := kwAddDispatcher(t, kwAddSettings("SEARCH", "MANUAL_CPC"), `{"results":[`+row+`]}`)
	_, out, err := addGoogleKeywords(d, bidCampaign(), "", model.KeywordAddition{Text: "EBPF", MatchType: "Exact"})
	if err != nil || len(out) != 1 || out[0].Outcome != model.KeywordOutcomeFailed || out[0].ErrorCode != model.KeywordTargetingErrPaused {
		t.Fatalf("AddGoogleKeywords = %+v, %v", out, err)
	}
	if m := kwAddMutates(seen()); len(m) != 0 {
		t.Fatalf("a paused match was resent: %d mutate(s)", len(m))
	}
}

// A different customer than the row records, and a failed keyword read, both stop before any mutate.
func TestGoogleAds_AddKeywords_AccountAndReadFailuresSendNothing(t *testing.T) {
	enableGoogleKeywordAdd(t)
	other := bidCampaign()
	other.Result = []byte(`{"customerId":"9999999999","adGroupId":"654","adGroups":[{"name":"g1","id":"654"}]}`)
	d, seen := kwAddDispatcher(t, kwAddSettings("SEARCH", "MANUAL_CPC"), `{"results":[]}`)
	if _, _, err := addGoogleKeywords(d, other, "", model.KeywordAddition{Text: "ebpf", MatchType: "Exact"}); !errors.Is(err, domain.ErrCampaignAccountMismatch) || len(kwAddMutates(seen())) != 0 {
		t.Fatalf("want ErrCampaignAccountMismatch with no mutate, got %v", err)
	}
	foreign := `{"results":[{"campaign":{"id":"778"},"adGroup":{"id":"654"},"adGroupCriterion":{"criterionId":"11","type":"KEYWORD","status":"ENABLED","keyword":{"text":"x","matchType":"EXACT"}}}]}`
	d, seen = kwAddDispatcher(t, kwAddSettings("SEARCH", "MANUAL_CPC"), foreign)
	if _, _, err := addGoogleKeywords(d, bidCampaign(), "", model.KeywordAddition{Text: "ebpf", MatchType: "Exact"}); err == nil || len(kwAddMutates(seen())) != 0 {
		t.Fatalf("an untrustworthy keyword read must fail with no mutate, got %v", err)
	}
	// A status other than ENABLED or PAUSED is no proof the matching keyword is paused.
	unknown := strings.Replace(kwAddRow("11", "ebpf", "EXACT"), `"ENABLED"`, `"UNKNOWN"`, 1)
	d, seen = kwAddDispatcher(t, kwAddSettings("SEARCH", "MANUAL_CPC"), `{"results":[`+unknown+`]}`)
	if _, out, err := addGoogleKeywords(d, bidCampaign(), "", model.KeywordAddition{Text: "ebpf", MatchType: "Exact"}); err == nil || len(kwAddMutates(seen())) != 0 {
		t.Fatalf("an unknown keyword status must fail the read with no mutate, got %+v, %v", out, err)
	}
}

// A malformed stored customer id is a connection defect, not an account mismatch (as UpstreamGone).
func TestGoogleAds_AddKeywords_MalformedCustomerIDIsAConnectionDefect(t *testing.T) {
	enableGoogleKeywordAdd(t)
	conn := activeGoogleAdsConn(goodGoogleAdsCreds)
	conn.AccountID = "123-456-7890"
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: conn}, identityEncryptor{})
	row := bidCampaign()
	row.Result = []byte(`{"customerId":"123-456-7890","adGroupId":"654","adGroups":[{"name":"g1","id":"654"}]}`)
	_, _, err := addGoogleKeywords(d, row, "", model.KeywordAddition{Text: "ebpf", MatchType: "Exact"})
	if !errors.Is(err, domain.ErrConnectionNotUsable) || !errors.Is(err, domain.ErrProviderConfigInvalid) || errors.Is(err, domain.ErrCampaignAccountMismatch) {
		t.Fatalf("err = %v, want ErrConnectionNotUsable and ErrProviderConfigInvalid, not an account mismatch", err)
	}
}
