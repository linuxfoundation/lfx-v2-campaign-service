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

// gAdAPI fakes the Google Ads API for the per-ad lever and the campaign toggle: the campaign row,
// the ad rows, and every :mutate, which answers with the resource names it was sent (or
// adMutateStatus, a fixed error status, for adGroupAds:mutate). Paths and bodies are recorded.
type gAdAPI struct {
	mu             sync.Mutex
	channel        string
	campaignStatus string
	ads            []googleads.CampaignAd
	keywordGroups  map[string]bool // ad groups whose live keyword read returns one ENABLED keyword
	adMutateStatus int
	// groups, when set, answer the ad group read (#1111); an adGroups:mutate applies its status to
	// them unless groupStuck. groupMutateStatus is a fixed error status for adGroups:mutate.
	groups            []googleads.CampaignAdGroup
	groupStuck        bool
	groupMutateStatus int
	// finalURLs answer the final URL read (#1116); createStatus fails a create mutate by path
	// suffix (adGroups:mutate, adGroupAds:mutate, adGroupCriteria:mutate) with that status.
	finalURLs    []string
	createStatus map[string]int
	paths        []string
	bodies       []string
}

func (a *gAdAPI) seen() ([]string, []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.paths...), append([]string(nil), a.bodies...)
}

func (a *gAdAPI) mutates() []string {
	paths, bodies := a.seen()
	var out []string
	for i, p := range paths {
		if strings.Contains(p, ":mutate") {
			out = append(out, p+" "+bodies[i])
		}
	}
	return out
}

func gAdDispatcher(t *testing.T, api *gAdAPI) *GoogleAdsDispatcher {
	t.Helper()
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"access_token":"tok","expires_in":3600,"token_type":"Bearer"}`)
	}))
	t.Cleanup(tokenSrv.Close)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		api.mu.Lock()
		api.paths = append(api.paths, r.URL.Path)
		api.bodies = append(api.bodies, string(raw))
		api.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, ":mutate") {
			if strings.Contains(r.URL.Path, "adGroupAds:mutate") && api.adMutateStatus != 0 {
				w.WriteHeader(api.adMutateStatus)
				_, _ = io.WriteString(w, `{"error":{"code":400,"status":"INVALID_ARGUMENT"}}`)
				return
			}
			if strings.Contains(r.URL.Path, "adGroups:mutate") && api.groupMutateStatus != 0 {
				w.WriteHeader(api.groupMutateStatus)
				_, _ = fmt.Fprintf(w, `{"error":{"code":%d}}`, api.groupMutateStatus)
				return
			}
			if strings.Contains(string(raw), `"create"`) {
				gAdAnswerCreate(w, r.URL.Path, raw, api.createStatus)
				return
			}
			var req struct {
				Operations []struct {
					Update struct {
						ResourceName string `json:"resourceName"`
						Status       string `json:"status"`
					} `json:"update"`
				} `json:"operations"`
			}
			_ = json.Unmarshal(raw, &req)
			results := make([]map[string]string, 0, len(req.Operations))
			for _, op := range req.Operations {
				results = append(results, map[string]string{"resourceName": op.Update.ResourceName})
				if strings.Contains(r.URL.Path, "adGroups:mutate") && !api.groupStuck {
					api.mu.Lock()
					for i := range api.groups {
						if strings.HasSuffix(op.Update.ResourceName, "/adGroups/"+api.groups[i].ID) {
							api.groups[i].Status = op.Update.Status
						}
					}
					api.mu.Unlock()
				}
			}
			out, _ := json.Marshal(map[string]any{"results": results})
			_, _ = w.Write(out)
			return
		}
		var q struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(raw, &q)
		var rows []any
		switch {
		case strings.Contains(q.Query, "FROM ad_group_criterion"):
			for g := range api.keywordGroups {
				if strings.Contains(q.Query, "ad_group.id = "+g+" ") {
					rows = append(rows, map[string]any{
						"campaign": map[string]any{"id": "777"}, "adGroup": map[string]any{"id": g},
						"adGroupCriterion": map[string]any{"criterionId": "9", "negative": false, "type": "KEYWORD", "status": "ENABLED",
							"keyword": map[string]any{"text": "kubecon", "matchType": "PHRASE"}},
					})
				}
			}
		case strings.Contains(q.Query, "ad_group_ad.ad.final_urls"):
			for _, u := range api.finalURLs {
				rows = append(rows, map[string]any{"campaign": map[string]any{"id": "777"},
					"adGroupAd": map[string]any{"ad": map[string]any{"finalUrls": []string{u}}}})
			}
		case strings.Contains(q.Query, "FROM ad_group_ad"):
			for _, ad := range api.ads {
				rows = append(rows, map[string]any{
					"campaign":  map[string]any{"id": "777"},
					"adGroup":   map[string]any{"id": ad.AdGroupID, "name": "G" + ad.AdGroupID, "status": ad.AdGroupStatus},
					"adGroupAd": map[string]any{"status": ad.Status, "ad": map[string]any{"id": ad.AdID, "type": "RESPONSIVE_SEARCH_AD"}},
				})
			}
		case strings.Contains(q.Query, "FROM ad_group WHERE"):
			api.mu.Lock()
			for _, g := range api.groups {
				rows = append(rows, map[string]any{"campaign": map[string]any{"id": "777"},
					"adGroup": map[string]any{"id": g.ID, "name": g.Name, "status": g.Status}})
			}
			api.mu.Unlock()
		case strings.Contains(q.Query, "FROM campaign"):
			rows = append(rows, map[string]any{"campaign": map[string]any{"id": "777", "status": api.campaignStatus, "advertisingChannelType": api.channel}})
		}
		if rows == nil {
			rows = []any{}
		}
		out, _ := json.Marshal(map[string]any{"results": rows})
		_, _ = w.Write(out)
	}))
	t.Cleanup(apiSrv.Close)
	return NewGoogleAdsDispatcher(
		fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{},
		googleads.WithTokenURL(tokenSrv.URL), googleads.WithBaseURL(apiSrv.URL),
	)
}

// gAdAnswerCreate answers a create mutate (#1116): the new ad group is 900, its ads 900~801.., its
// criteria 900~701.., unless status names a failure for the path.
func gAdAnswerCreate(w http.ResponseWriter, path string, raw []byte, status map[string]int) {
	for suffix, code := range status {
		if strings.HasSuffix(path, suffix) {
			w.WriteHeader(code)
			_, _ = fmt.Fprintf(w, `{"error":{"code":%d}}`, code)
			return
		}
	}
	var req struct {
		Operations []json.RawMessage `json:"operations"`
	}
	_ = json.Unmarshal(raw, &req)
	results := make([]map[string]string, 0, len(req.Operations))
	for i := range req.Operations {
		name := "customers/1234567890/adGroups/900"
		switch {
		case strings.HasSuffix(path, "adGroupAds:mutate"):
			name = fmt.Sprintf("customers/1234567890/adGroupAds/900~%d", 801+i)
		case strings.HasSuffix(path, "adGroupCriteria:mutate"):
			name = fmt.Sprintf("customers/1234567890/adGroupCriteria/900~%d", 701+i)
		}
		results = append(results, map[string]string{"resourceName": name})
	}
	out, _ := json.Marshal(map[string]any{"results": results})
	_, _ = w.Write(out)
}

// twoAdSearchAPI is an ENABLED Search campaign with one ad group of two ads, both ENABLED.
func twoAdSearchAPI() *gAdAPI {
	return &gAdAPI{channel: "SEARCH", campaignStatus: "ENABLED", ads: []googleads.CampaignAd{
		{AdGroupID: "333", AdGroupStatus: "ENABLED", AdID: "21", Status: "ENABLED"},
		{AdGroupID: "333", AdGroupStatus: "ENABLED", AdID: "22", Status: "ENABLED"},
	}}
}

// gAdCampaign is a Search row this service created: customer, budget, one ad group of two ads with
// a keyword, and extra merged into the Result.
func gAdCampaign(extra string) *model.Campaign {
	result := `{"customerId":"1234567890","campaignId":"777","campaignBudgetId":"555",` +
		`"adGroups":[{"name":"G","id":"333","adIds":["21","22"],"keywordCriteriaIds":["9"]}]` + extra + `}`
	return &model.Campaign{ID: "camp-1", Platform: model.ProviderGoogleAds, PlatformCampaignID: "777",
		Variant: googleAdsChannelSearch, Result: []byte(result)}
}

func TestToggleGoogleAdStatus_PausesOneAdWithOneMutate(t *testing.T) {
	api := twoAdSearchAPI()
	d := gAdDispatcher(t, api)
	calls := 0
	before := func(context.Context) error {
		calls++
		if len(api.mutates()) != 0 {
			t.Error("the record must be written before the write")
		}
		return nil
	}
	res, err := d.ToggleGoogleAdStatus(context.Background(), "p1", model.ProviderGoogleAds, gAdCampaign(""), "333", "21", model.MetaAdSetStatusPaused, before)
	if err != nil {
		t.Fatalf("ToggleGoogleAdStatus: %v", err)
	}
	if res.Outcome != model.MetaAdSetApplied || res.PreviousStatus != "ENABLED" || res.OtherEnabledAds != 1 || res.LeftWithoutActiveAd || calls != 1 {
		t.Fatalf("got %+v (beforeWrite %d), want APPLIED with the sibling still active", res, calls)
	}
	m := api.mutates()
	if len(m) != 1 || !strings.Contains(m[0], "adGroupAds:mutate") || !strings.Contains(m[0], `adGroupAds/333~21`) ||
		!strings.Contains(m[0], `"status":"PAUSED"`) || !strings.Contains(m[0], `"updateMask":"status"`) {
		t.Fatalf("mutates = %v, want ONE status-only adGroupAds:mutate of 333~21", m)
	}
}

// TestToggleGoogleAdStatus_SaysWhenTheGroupIsLeftWithoutAnActiveAd: pausing the last active ad is
// allowed, and reported.
func TestToggleGoogleAdStatus_SaysWhenTheGroupIsLeftWithoutAnActiveAd(t *testing.T) {
	api := twoAdSearchAPI()
	api.ads[1].Status = "PAUSED"
	d := gAdDispatcher(t, api)
	// 22 is held as deliberately paused, so a campaign resume would not enable it either.
	res, err := d.ToggleGoogleAdStatus(context.Background(), "p1", model.ProviderGoogleAds,
		gAdCampaign(`,"userPausedAdGroupAdIds":["333~22"]`), "333", "21", model.MetaAdSetStatusPaused, nil)
	if err != nil {
		t.Fatalf("ToggleGoogleAdStatus: %v", err)
	}
	if !res.LeftWithoutActiveAd || res.OtherEnabledAds != 0 {
		t.Fatalf("got %+v, want the ad group reported as left without an active ad", res)
	}
	// On an ENABLED campaign a PAUSED sibling serves nothing and no resume will run, so the
	// group is left without an active ad even though the sibling is recorded and not held.
	res, err = gAdDispatcher(t, func() *gAdAPI { a := twoAdSearchAPI(); a.ads[1].Status = "PAUSED"; return a }()).
		ToggleGoogleAdStatus(context.Background(), "p1", model.ProviderGoogleAds, gAdCampaign(""), "333", "21", model.MetaAdSetStatusPaused, nil)
	if err != nil || !res.LeftWithoutActiveAd {
		t.Fatalf("got %+v, %v; a paused sibling on an enabled campaign is not active", res, err)
	}
	// On a PAUSED campaign (every ad paused by its cascade) a recorded, unheld sibling counts:
	// the next campaign resume enables it.
	res, err = gAdDispatcher(t, func() *gAdAPI {
		a := twoAdSearchAPI()
		a.campaignStatus, a.ads[0].Status, a.ads[1].Status = "PAUSED", "PAUSED", "PAUSED"
		return a
	}()).ToggleGoogleAdStatus(context.Background(), "p1", model.ProviderGoogleAds, gAdCampaign(""), "333", "21", model.MetaAdSetStatusPaused, nil)
	if err != nil || res.LeftWithoutActiveAd {
		t.Fatalf("got %+v, %v; a recorded, unheld sibling on a paused campaign is enabled by its resume", res, err)
	}
}

func TestToggleGoogleAdStatus_AlreadyInStateSendsNothing(t *testing.T) {
	api := twoAdSearchAPI()
	d := gAdDispatcher(t, api)
	called := false
	res, err := d.ToggleGoogleAdStatus(context.Background(), "p1", model.ProviderGoogleAds, gAdCampaign(""), "333", "21", model.MetaAdSetStatusActive,
		func(context.Context) error { called = true; return nil })
	if err != nil || res.Outcome != model.MetaAdSetAlreadyInState || called || len(api.mutates()) != 0 {
		t.Fatalf("got %+v, %v (beforeWrite %v, mutates %v); want ALREADY_IN_STATE and nothing sent", res, err, called, api.mutates())
	}
}

// TestToggleGoogleAdStatus_RefusalsSendNothing pins every guard that runs before the write.
func TestToggleGoogleAdStatus_RefusalsSendNothing(t *testing.T) {
	adopted := gAdCampaign("")
	adopted.Result = []byte(`{"customerId":"1234567890","campaignId":"777"}`)
	otherCustomer := gAdCampaign("")
	otherCustomer.Result = []byte(strings.Replace(string(otherCustomer.Result), "1234567890", "999", 1))
	cases := []struct {
		name      string
		api       func(*gAdAPI)
		campaign  *model.Campaign
		group, ad string
		want      error
	}{
		{"non-numeric ad", nil, gAdCampaign(""), "333", "2x", domain.ErrGoogleAdInvalid},
		{"not created here", nil, adopted, "333", "21", domain.ErrGoogleAdNotCreatedHere},
		{"another customer", nil, otherCustomer, "333", "21", domain.ErrCampaignAccountMismatch},
		{"ad not in campaign", nil, gAdCampaign(""), "333", "99", domain.ErrGoogleAdNotInCampaign},
		{"ad under another group", nil, gAdCampaign(""), "334", "21", domain.ErrGoogleAdNotInCampaign},
		{"removed ad", func(a *gAdAPI) { a.ads[0].Status = "REMOVED" }, gAdCampaign(""), "333", "21", domain.ErrGoogleAdUnwritable},
		{"removed campaign", func(a *gAdAPI) { a.campaignStatus = "REMOVED" }, gAdCampaign(""), "333", "21", domain.ErrGoogleAdUnwritable},
		{"performance max", func(a *gAdAPI) { a.channel = "PERFORMANCE_MAX" }, gAdCampaign(""), "333", "21", domain.ErrGoogleAdUnwritable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := twoAdSearchAPI()
			if tc.api != nil {
				tc.api(api)
			}
			d := gAdDispatcher(t, api)
			_, err := d.ToggleGoogleAdStatus(context.Background(), "p1", model.ProviderGoogleAds, tc.campaign, tc.group, tc.ad, model.MetaAdSetStatusPaused,
				func(context.Context) error { t.Error("beforeWrite ran on a refusal"); return nil })
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if m := api.mutates(); len(m) != 0 {
				t.Fatalf("a mutate was sent: %v", m)
			}
		})
	}
}

func TestToggleGoogleAdStatus_WriteOutcomes(t *testing.T) {
	t.Run("definite refusal is not unconfirmed", func(t *testing.T) {
		api := twoAdSearchAPI()
		api.adMutateStatus = http.StatusBadRequest
		_, err := gAdDispatcher(t, api).ToggleGoogleAdStatus(context.Background(), "p1", model.ProviderGoogleAds, gAdCampaign(""), "333", "21", model.MetaAdSetStatusPaused, nil)
		var u interface{ Unconfirmed() bool }
		if err == nil || (errors.As(err, &u) && u.Unconfirmed()) {
			t.Fatalf("err = %v, want a definite failure", err)
		}
	})
	t.Run("5xx is unconfirmed", func(t *testing.T) {
		api := twoAdSearchAPI()
		api.adMutateStatus = http.StatusInternalServerError
		_, err := gAdDispatcher(t, api).ToggleGoogleAdStatus(context.Background(), "p1", model.ProviderGoogleAds, gAdCampaign(""), "333", "21", model.MetaAdSetStatusPaused, nil)
		var u interface{ Unconfirmed() bool }
		if !errors.As(err, &u) || !u.Unconfirmed() {
			t.Fatalf("err = %v, want unconfirmed", err)
		}
	})
	t.Run("a failed record sends nothing", func(t *testing.T) {
		api := twoAdSearchAPI()
		_, err := gAdDispatcher(t, api).ToggleGoogleAdStatus(context.Background(), "p1", model.ProviderGoogleAds, gAdCampaign(""), "333", "21", model.MetaAdSetStatusPaused,
			func(context.Context) error { return errors.New("db down") })
		if err == nil || len(api.mutates()) != 0 {
			t.Fatalf("err = %v, mutates %v; want refused with nothing sent", err, api.mutates())
		}
	})
}

func TestListGoogleAds_ReportsEveryAd(t *testing.T) {
	got, err := gAdDispatcher(t, twoAdSearchAPI()).ListGoogleAds(context.Background(), "p1", model.ProviderGoogleAds, gAdCampaign(""))
	if err != nil || len(got.Ads) != 2 || got.Ads[0].AdGroupID != "333" || got.Ads[1].AdID != "22" || got.Ads[0].Status != "ENABLED" {
		t.Fatalf("got %+v, %v", got, err)
	}
}

// TestToggleStatus_ResumeLeavesAHeldAdPaused is the reason the record exists: before #1021 a
// campaign resume set every recorded ad ENABLED, undoing a deliberate per-ad pause.
func TestToggleStatus_ResumeLeavesAHeldAdPaused(t *testing.T) {
	api := twoAdSearchAPI()
	api.ads[0].Status = "PAUSED"
	api.ads[1].Status = "PAUSED"
	d := gAdDispatcher(t, api)
	if err := d.ToggleStatus(context.Background(), "p1", model.ProviderGoogleAds, gAdCampaign(`,"userPausedAdGroupAdIds":["333~21"]`), model.CampaignRunActive); err != nil {
		t.Fatalf("ToggleStatus: %v", err)
	}
	var adMutate string
	for _, m := range api.mutates() {
		if strings.Contains(m, "adGroupAds:mutate") {
			adMutate = m
		}
	}
	if !strings.Contains(adMutate, "333~22") || strings.Contains(adMutate, "333~21") {
		t.Fatalf("ad mutate = %q, want 333~22 enabled and the held 333~21 left alone", adMutate)
	}
}

// TestToggleStatus_ResumeEnablesAnAllHeldGroupAlone: with every ad of group 333 held and group 444
// holding one unheld ad, a resume enables both ad groups but sends only 444's ad, leaving 333's
// held ads PAUSED.
func TestToggleStatus_ResumeEnablesAnAllHeldGroupAlone(t *testing.T) {
	api := &gAdAPI{channel: "SEARCH", campaignStatus: "PAUSED", ads: []googleads.CampaignAd{
		{AdGroupID: "333", AdGroupStatus: "PAUSED", AdID: "21", Status: "PAUSED"},
		{AdGroupID: "333", AdGroupStatus: "PAUSED", AdID: "22", Status: "PAUSED"},
		{AdGroupID: "444", AdGroupStatus: "PAUSED", AdID: "31", Status: "PAUSED"},
	}}
	campaign := gAdCampaign("")
	campaign.Result = []byte(`{"customerId":"1234567890","campaignId":"777","campaignBudgetId":"555",` +
		`"adGroups":[{"name":"G","id":"333","adIds":["21","22"],"keywordCriteriaIds":["9"]},` +
		`{"name":"H","id":"444","adIds":["31"],"keywordCriteriaIds":["8"]}],` +
		`"userPausedAdGroupAdIds":["333~21","333~22"]}`)
	if err := gAdDispatcher(t, api).ToggleStatus(context.Background(), "p1", model.ProviderGoogleAds, campaign, model.CampaignRunActive); err != nil {
		t.Fatalf("ToggleStatus: %v", err)
	}
	var groupMutate, adMutate string
	for _, m := range api.mutates() {
		switch {
		case strings.Contains(m, "adGroupAds:mutate"):
			adMutate = m
		case strings.Contains(m, "adGroups:mutate"):
			groupMutate = m
		}
	}
	if !strings.Contains(groupMutate, "adGroups/333") || !strings.Contains(groupMutate, "adGroups/444") {
		t.Fatalf("ad group mutate = %q, want both 333 and 444 enabled", groupMutate)
	}
	if !strings.Contains(adMutate, "444~31") || strings.Contains(adMutate, "333~") {
		t.Fatalf("ad mutate = %q, want only 444~31 and neither held 333 ad", adMutate)
	}
}

// TestToggleStatus_ResumeRefusesWhenHeldAdsLeaveNoKeywordedGroup: on Search, group 333 is the only
// group with keywords and every ad in it is held, while group 444 has an unheld ad but no keyword.
// Enabling the campaign would serve nothing, so the resume is refused before any write, whether
// the keywords are recorded on the row or found by the live read (#930).
func TestToggleStatus_ResumeRefusesWhenHeldAdsLeaveNoKeywordedGroup(t *testing.T) {
	api := func() *gAdAPI {
		return &gAdAPI{channel: "SEARCH", campaignStatus: "PAUSED", ads: []googleads.CampaignAd{
			{AdGroupID: "333", AdGroupStatus: "PAUSED", AdID: "21", Status: "PAUSED"},
			{AdGroupID: "333", AdGroupStatus: "PAUSED", AdID: "22", Status: "PAUSED"},
			{AdGroupID: "444", AdGroupStatus: "PAUSED", AdID: "31", Status: "PAUSED"},
		}}
	}
	row := func(kw333 string) *model.Campaign {
		c := gAdCampaign("")
		c.Result = []byte(`{"customerId":"1234567890","campaignId":"777","campaignBudgetId":"555",` +
			`"adGroups":[{"name":"G","id":"333","adIds":["21","22"]` + kw333 + `},` +
			`{"name":"H","id":"444","adIds":["31"]}],"userPausedAdGroupAdIds":["333~21","333~22"]}`)
		return c
	}
	t.Run("recorded keywords", func(t *testing.T) {
		a := api()
		err := gAdDispatcher(t, a).ToggleStatus(context.Background(), "p1", model.ProviderGoogleAds, row(`,"keywordCriteriaIds":["9"]`), model.CampaignRunActive)
		if !errors.Is(err, domain.ErrGoogleHeldAdsLeaveNoKeywords) || len(a.mutates()) != 0 {
			t.Fatalf("err = %v, mutates %v; want ErrGoogleHeldAdsLeaveNoKeywords and nothing written", err, a.mutates())
		}
	})
	t.Run("recorded keywords, flag on, no live keyword on the unheld group", func(t *testing.T) {
		t.Setenv(constants.EnvGoogleAdsKeywordAddEnabled, "true")
		a := api()
		err := gAdDispatcher(t, a).ToggleStatus(context.Background(), "p1", model.ProviderGoogleAds, row(`,"keywordCriteriaIds":["9"]`), model.CampaignRunActive)
		if !errors.Is(err, domain.ErrGoogleHeldAdsLeaveNoKeywords) || len(a.mutates()) != 0 {
			t.Fatalf("err = %v, mutates %v; want ErrGoogleHeldAdsLeaveNoKeywords and nothing written", err, a.mutates())
		}
	})
	t.Run("live keywords", func(t *testing.T) {
		t.Setenv(constants.EnvGoogleAdsKeywordAddEnabled, "true")
		a := api()
		a.keywordGroups = map[string]bool{"333": true}
		err := gAdDispatcher(t, a).ToggleStatus(context.Background(), "p1", model.ProviderGoogleAds, row(""), model.CampaignRunActive)
		if !errors.Is(err, domain.ErrCampaignNotProvisioned) || len(a.mutates()) != 0 {
			t.Fatalf("err = %v, mutates %v; want ErrCampaignNotProvisioned and nothing written", err, a.mutates())
		}
	})
}

// TestToggleStatus_ResumeReadsAddedKeywordsOfTheUnheldGroup: group 333 records the only keyword
// ids and every ad in it is held, but group 444 holds an ENABLED keyword added after create
// (add-keyword-targeting records no id). With GOOGLE_ADS_KEYWORD_ADD_ENABLED on, the resume reads
// 444's live keywords and goes ahead, enabling only 444's ad.
func TestToggleStatus_ResumeReadsAddedKeywordsOfTheUnheldGroup(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsKeywordAddEnabled, "true")
	api := &gAdAPI{channel: "SEARCH", campaignStatus: "PAUSED", keywordGroups: map[string]bool{"444": true}, ads: []googleads.CampaignAd{
		{AdGroupID: "333", AdGroupStatus: "PAUSED", AdID: "21", Status: "PAUSED"},
		{AdGroupID: "333", AdGroupStatus: "PAUSED", AdID: "22", Status: "PAUSED"},
		{AdGroupID: "444", AdGroupStatus: "PAUSED", AdID: "31", Status: "PAUSED"},
	}}
	campaign := gAdCampaign("")
	campaign.Result = []byte(`{"customerId":"1234567890","campaignId":"777","campaignBudgetId":"555",` +
		`"adGroups":[{"name":"G","id":"333","adIds":["21","22"],"keywordCriteriaIds":["9"]},` +
		`{"name":"H","id":"444","adIds":["31"]}],"userPausedAdGroupAdIds":["333~21","333~22"]}`)
	if err := gAdDispatcher(t, api).ToggleStatus(context.Background(), "p1", model.ProviderGoogleAds, campaign, model.CampaignRunActive); err != nil {
		t.Fatalf("ToggleStatus: %v", err)
	}
	var adMutate string
	for _, m := range api.mutates() {
		if strings.Contains(m, "adGroupAds:mutate") {
			adMutate = m
		}
	}
	if !strings.Contains(adMutate, "444~31") || strings.Contains(adMutate, "333~") {
		t.Fatalf("ad mutate = %q, want only 444~31", adMutate)
	}
}

func TestToggleStatus_ResumeHeldAdRefusals(t *testing.T) {
	t.Run("held ad ENABLED on Google", func(t *testing.T) {
		api := twoAdSearchAPI()
		d := gAdDispatcher(t, api)
		err := d.ToggleStatus(context.Background(), "p1", model.ProviderGoogleAds, gAdCampaign(`,"userPausedAdGroupAdIds":["333~21"]`), model.CampaignRunActive)
		if !errors.Is(err, domain.ErrGoogleHeldAdActive) || len(api.mutates()) != 0 {
			t.Fatalf("err = %v, mutates %v; want ErrGoogleHeldAdActive and nothing written", err, api.mutates())
		}
	})
	t.Run("every ad held", func(t *testing.T) {
		api := twoAdSearchAPI()
		api.ads[0].Status, api.ads[1].Status = "PAUSED", "PAUSED"
		d := gAdDispatcher(t, api)
		err := d.ToggleStatus(context.Background(), "p1", model.ProviderGoogleAds, gAdCampaign(`,"userPausedAdGroupAdIds":["333~21","333~22"]`), model.CampaignRunActive)
		if !errors.Is(err, domain.ErrGoogleAllAdsHeld) || len(api.mutates()) != 0 {
			t.Fatalf("err = %v, mutates %v; want ErrGoogleAllAdsHeld and nothing written", err, api.mutates())
		}
	})
	t.Run("pause still cascades to the held ad", func(t *testing.T) {
		api := twoAdSearchAPI()
		d := gAdDispatcher(t, api)
		if err := d.ToggleStatus(context.Background(), "p1", model.ProviderGoogleAds, gAdCampaign(`,"userPausedAdGroupAdIds":["333~21"]`), model.CampaignRunPaused); err != nil {
			t.Fatalf("ToggleStatus pause: %v", err)
		}
		joined := strings.Join(api.mutates(), "\n")
		if !strings.Contains(joined, "333~21") || !strings.Contains(joined, "333~22") {
			t.Fatalf("mutates = %v, want both ads paused", api.mutates())
		}
	})
}
