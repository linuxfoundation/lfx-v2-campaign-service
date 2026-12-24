// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

const addFinalURL = "https://events.example.org/kubecon/?utm_source=google&utm_medium=cpc"

// addGroupAPI is twoGroupSearchAPI with its ads carrying one final URL.
func addGroupAPI() *gAdAPI {
	api := twoGroupSearchAPI()
	api.groups[0].Name, api.groups[1].Name = "Event", "Topics"
	api.finalURLs = []string{addFinalURL, addFinalURL}
	return api
}

func testGroupAdd() model.GoogleSearchAdGroupAdd {
	return model.GoogleSearchAdGroupAdd{
		Name:     "Security",
		Keywords: []model.KeywordAddition{{Text: "kubernetes security", MatchType: "Phrase"}, {Text: "cloud security", MatchType: "Exact"}},
		Ads: []model.GoogleSearchAdSpec{{
			Headlines:    []string{"Kubernetes Security", "Hands-on Labs", "Register Today"},
			Descriptions: []string{"Two days of labs with maintainers.", "Seats are limited."},
		}},
	}
}

func createMutates(api *gAdAPI) []string {
	var out []string
	for _, m := range api.mutates() {
		if strings.Contains(m, `"create"`) {
			out = append(out, m)
		}
	}
	return out
}

func TestAddGoogleSearchAdGroup_CreatesOnePausedGroupWithItsAdsAndKeywords(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsAdGroupAddEnabled, "true")
	api := addGroupAPI()
	res, err := gAdDispatcher(t, api).AddGoogleSearchAdGroup(context.Background(), "p1", model.ProviderGoogleAds, twoGroupCampaign(""), testGroupAdd())
	if err != nil {
		t.Fatalf("AddGoogleSearchAdGroup: %v", err)
	}
	if res.AdGroupID != "900" || res.Name != "Security" || strings.Join(res.AdIDs, ",") != "801" || len(res.KeywordCriteriaIDs) != 2 || res.FinalURL != addFinalURL {
		t.Fatalf("res = %+v", res)
	}
	var group googleads.AdGroupResult
	if json.Unmarshal(res.Group, &group) != nil || group.ID != "900" || len(group.AdIDs) != 1 || len(group.KeywordCriteriaIDs) != 2 {
		t.Fatalf("group record = %s", res.Group)
	}
	m := createMutates(api)
	if len(m) != 3 || !strings.Contains(m[0], "adGroups:mutate") || !strings.Contains(m[0], `"status":"PAUSED"`) ||
		!strings.Contains(m[1], "adGroupAds:mutate") || !strings.Contains(m[1], `"status":"ENABLED"`) || !strings.Contains(m[1], `"finalUrls":["https://events.example.org/kubecon/?utm_source=google\u0026utm_medium=cpc"]`) ||
		!strings.Contains(m[2], "adGroupCriteria:mutate") {
		t.Fatalf("creates = %v", m)
	}
	if len(api.mutates()) != 3 {
		t.Fatalf("mutates = %v, want only the three creates", api.mutates())
	}
}

func TestAddGoogleSearchAdGroup_RefusesBeforeAnyCreate(t *testing.T) {
	for _, tc := range []struct {
		name     string
		gateOff  bool
		mutate   func(*gAdAPI, *model.Campaign, *model.GoogleSearchAdGroupAdd)
		sentinel error
	}{
		{name: "gate off", gateOff: true, sentinel: domain.ErrGoogleAdGroupAddRejected},
		{name: "bad match type", sentinel: domain.ErrGoogleAdGroupAddRejected,
			mutate: func(_ *gAdAPI, _ *model.Campaign, a *model.GoogleSearchAdGroupAdd) { a.Keywords[0].MatchType = "Fuzzy" }},
		{name: "too few headlines", sentinel: domain.ErrGoogleAdGroupAddRejected,
			mutate: func(_ *gAdAPI, _ *model.Campaign, a *model.GoogleSearchAdGroupAdd) {
				a.Ads[0].Headlines = a.Ads[0].Headlines[:2]
			}},
		{name: "four ads", sentinel: domain.ErrGoogleAdGroupAddRejected,
			mutate: func(_ *gAdAPI, _ *model.Campaign, a *model.GoogleSearchAdGroupAdd) {
				a.Ads = append(a.Ads, a.Ads[0], a.Ads[0], a.Ads[0])
			}},
		{name: "adopted", sentinel: domain.ErrGoogleAdGroupAddUnwritable,
			mutate: func(_ *gAdAPI, c *model.Campaign, _ *model.GoogleSearchAdGroupAdd) {
				c.Result = []byte(`{"customerId":"1234567890","campaignId":"777","adGroups":[{"id":"333","adIds":["21"]}]}`)
			}},
		{name: "legacy row without an adGroups list", sentinel: domain.ErrGoogleAdGroupAddUnwritable,
			mutate: func(_ *gAdAPI, c *model.Campaign, _ *model.GoogleSearchAdGroupAdd) {
				c.Result = []byte(`{"customerId":"1234567890","campaignId":"777","campaignBudgetId":"555","adGroupId":"333","adId":"21"}`)
			}},
		{name: "groups carry income exclusions", sentinel: domain.ErrGoogleAdGroupAddUnwritable,
			mutate: func(_ *gAdAPI, c *model.Campaign, _ *model.GoogleSearchAdGroupAdd) {
				c.Result = []byte(`{"customerId":"1234567890","campaignId":"777","campaignBudgetId":"555","adGroups":[{"name":"A","id":"333","adIds":["21"],"keywordCriteriaIds":["9"],"demographicCriteriaIds":["31000"]}]}`)
			}},
		{name: "a cpc bid on an automated strategy", sentinel: domain.ErrGoogleAdGroupAddUnwritable,
			mutate: func(_ *gAdAPI, _ *model.Campaign, a *model.GoogleSearchAdGroupAdd) { a.CPCBid = 1.5 }},
		{name: "repeated keyword", sentinel: domain.ErrGoogleAdGroupAddRejected,
			mutate: func(_ *gAdAPI, _ *model.Campaign, a *model.GoogleSearchAdGroupAdd) {
				a.Keywords = append(a.Keywords, a.Keywords[0])
			}},
		{name: "display campaign", sentinel: domain.ErrGoogleAdGroupAddUnwritable,
			mutate: func(a *gAdAPI, _ *model.Campaign, _ *model.GoogleSearchAdGroupAdd) { a.channel = "DISPLAY" }},
		{name: "removed campaign", sentinel: domain.ErrPlatformCampaignAbsent,
			mutate: func(a *gAdAPI, _ *model.Campaign, _ *model.GoogleSearchAdGroupAdd) { a.campaignStatus = "REMOVED" }},
		{name: "duplicate name ignoring case", sentinel: domain.ErrGoogleAdGroupAddUnwritable,
			mutate: func(_ *gAdAPI, _ *model.Campaign, a *model.GoogleSearchAdGroupAdd) { a.Name = "topics" }},
		{name: "two final URLs", sentinel: domain.ErrGoogleAdGroupAddUnwritable,
			mutate: func(a *gAdAPI, _ *model.Campaign, _ *model.GoogleSearchAdGroupAdd) {
				a.finalURLs = []string{addFinalURL, "https://other.example.org/"}
			}},
		{name: "no final URL", sentinel: domain.ErrGoogleAdGroupAddUnwritable,
			mutate: func(a *gAdAPI, _ *model.Campaign, _ *model.GoogleSearchAdGroupAdd) { a.finalURLs = nil }},
		{name: "at the ad group cap", sentinel: domain.ErrGoogleAdGroupAddUnwritable,
			mutate: func(a *gAdAPI, _ *model.Campaign, _ *model.GoogleSearchAdGroupAdd) {
				for i := len(a.groups); i < googleAdsMaxAdGroupsAfterAdd; i++ {
					a.groups = append(a.groups, googleads.CampaignAdGroup{ID: "4" + strings.Repeat("0", i), Name: "x" + strings.Repeat("y", i), Status: "PAUSED"})
				}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.gateOff {
				t.Setenv(constants.EnvGoogleAdsAdGroupAddEnabled, "true")
			}
			api, campaign, add := addGroupAPI(), twoGroupCampaign(""), testGroupAdd()
			if tc.mutate != nil {
				tc.mutate(api, campaign, &add)
			}
			res, err := gAdDispatcher(t, api).AddGoogleSearchAdGroup(context.Background(), "p1", model.ProviderGoogleAds, campaign, add)
			if !errors.Is(err, tc.sentinel) || res != nil {
				t.Fatalf("res %+v, err %v; want %v", res, err, tc.sentinel)
			}
			if m := api.mutates(); len(m) != 0 {
				t.Fatalf("mutates = %v", m)
			}
		})
	}
}

func TestAddGoogleSearchAdGroup_RemovedGroupNameIsNotADuplicate(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsAdGroupAddEnabled, "true")
	api := addGroupAPI()
	api.groups = append(api.groups, googleads.CampaignAdGroup{ID: "335", Name: "Security", Status: "REMOVED"})
	if _, err := gAdDispatcher(t, api).AddGoogleSearchAdGroup(context.Background(), "p1", model.ProviderGoogleAds, twoGroupCampaign(""), testGroupAdd()); err != nil {
		t.Fatalf("err = %v", err)
	}
}

func TestAddGoogleSearchAdGroup_Outcomes(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsAdGroupAddEnabled, "true")
	t.Run("Google refuses the group: nothing created, a definite 400", func(t *testing.T) {
		api := addGroupAPI()
		api.createStatus = map[string]int{"adGroups:mutate": http.StatusBadRequest}
		res, err := gAdDispatcher(t, api).AddGoogleSearchAdGroup(context.Background(), "p1", model.ProviderGoogleAds, twoGroupCampaign(""), testGroupAdd())
		if !errors.Is(err, domain.ErrGoogleAdGroupAddRejected) || googleads.IsOutcomeUnconfirmed(err) || res != nil {
			t.Fatalf("res %+v, err %v", res, err)
		}
	})
	t.Run("a lost answer on the group: unconfirmed, no group", func(t *testing.T) {
		api := addGroupAPI()
		api.createStatus = map[string]int{"adGroups:mutate": http.StatusBadGateway}
		res, err := gAdDispatcher(t, api).AddGoogleSearchAdGroup(context.Background(), "p1", model.ProviderGoogleAds, twoGroupCampaign(""), testGroupAdd())
		var u interface{ Unconfirmed() bool }
		if !errors.As(err, &u) || res == nil || res.AdGroupID != "" || len(res.Group) != 0 {
			t.Fatalf("res %+v, err %v", res, err)
		}
		if m := createMutates(api); len(m) != 1 {
			t.Fatalf("creates = %v, want the group's alone", m)
		}
	})
	t.Run("keywords refused: the group is returned for the record, unconfirmed", func(t *testing.T) {
		api := addGroupAPI()
		api.createStatus = map[string]int{"adGroupCriteria:mutate": http.StatusBadRequest}
		res, err := gAdDispatcher(t, api).AddGoogleSearchAdGroup(context.Background(), "p1", model.ProviderGoogleAds, twoGroupCampaign(""), testGroupAdd())
		var u interface{ Unconfirmed() bool }
		if !errors.As(err, &u) || res == nil || res.AdGroupID != "900" || len(res.Group) == 0 || errors.Is(err, domain.ErrGoogleAdGroupAddRejected) {
			t.Fatalf("res %+v, err %v", res, err)
		}
	})
}

// TestToggleStatus_AddedGroupStaysPausedThroughACampaignResume: the row an add leaves (the group in
// adGroups and on the deliberate-pause record) makes a campaign resume enable the old groups and
// leave the new one PAUSED, so only its own resume brings it live.
func TestToggleStatus_AddedGroupStaysPausedThroughACampaignResume(t *testing.T) {
	campaign := twoGroupCampaign("")
	result, err := model.WithGoogleAddedAdGroup(campaign.Result, "900", json.RawMessage(`{"name":"Security","id":"900","adIds":["801"],"keywordCriteriaIds":["701"]}`))
	if err != nil {
		t.Fatal(err)
	}
	campaign.Result = result
	api := twoGroupSearchAPI()
	api.campaignStatus, api.groups[0].Status, api.groups[1].Status = "PAUSED", "PAUSED", "PAUSED"
	api.groups = append(api.groups, googleads.CampaignAdGroup{ID: "900", Name: "Security", Status: "PAUSED"})
	api.ads = append(api.ads, googleads.CampaignAd{AdGroupID: "900", AdGroupStatus: "PAUSED", AdID: "801", Status: "ENABLED"})
	if err := gAdDispatcher(t, api).ToggleStatus(context.Background(), "p1", model.ProviderGoogleAds, campaign, model.CampaignRunActive); err != nil {
		t.Fatalf("ToggleStatus: %v", err)
	}
	groups, _ := groupMutates(api)
	if len(groups) != 1 || strings.Contains(groups[0], "adGroups/900") || !strings.Contains(groups[0], "adGroups/333") || !strings.Contains(groups[0], "adGroups/334") {
		t.Fatalf("group mutates %v; want 333 and 334 enabled and the added 900 left PAUSED", groups)
	}
}
