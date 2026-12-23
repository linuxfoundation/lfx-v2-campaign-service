// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
)

// #1111: the per-ad-group lever's dispatcher half, and the campaign resume honouring its record.

// twoGroupSearchAPI is an ENABLED Search campaign with two ENABLED ad groups of one ENABLED ad
// each, both holding an ENABLED keyword.
func twoGroupSearchAPI() *gAdAPI {
	return &gAdAPI{channel: "SEARCH", campaignStatus: "ENABLED",
		ads: []googleads.CampaignAd{
			{AdGroupID: "333", AdGroupStatus: "ENABLED", AdID: "21", Status: "ENABLED"},
			{AdGroupID: "334", AdGroupStatus: "ENABLED", AdID: "31", Status: "ENABLED"},
		},
		groups:        []googleads.CampaignAdGroup{{ID: "333", Status: "ENABLED"}, {ID: "334", Status: "ENABLED"}},
		keywordGroups: map[string]bool{"333": true, "334": true},
	}
}

// twoGroupCampaign is the Search row this service created for twoGroupSearchAPI, with extra
// merged into the Result.
func twoGroupCampaign(extra string) *model.Campaign {
	result := `{"customerId":"1234567890","campaignId":"777","campaignBudgetId":"555","adGroups":[` +
		`{"name":"A","id":"333","adIds":["21"],"keywordCriteriaIds":["9"]},` +
		`{"name":"B","id":"334","adIds":["31"],"keywordCriteriaIds":["10"]}]` + extra + `}`
	return &model.Campaign{ID: "camp-1", Platform: model.ProviderGoogleAds, PlatformCampaignID: "777",
		Variant: googleAdsChannelSearch, Result: []byte(result)}
}

func groupMutates(api *gAdAPI) (groups, ads []string) {
	for _, m := range api.mutates() {
		switch {
		case strings.Contains(m, "adGroups:mutate"):
			groups = append(groups, m)
		case strings.Contains(m, "adGroupAds:mutate"):
			ads = append(ads, m)
		}
	}
	return groups, ads
}

func TestToggleGoogleAdGroupStatus_PausesOneGroupWithOneMutateAndReReads(t *testing.T) {
	api := twoGroupSearchAPI()
	d := gAdDispatcher(t, api)
	calls := 0
	before := func(context.Context) error {
		calls++
		if len(api.mutates()) != 0 {
			t.Error("the record must be written before the write")
		}
		return nil
	}
	res, err := d.ToggleGoogleAdGroupStatus(context.Background(), "p1", model.ProviderGoogleAds, twoGroupCampaign(""), "333", model.MetaAdSetStatusPaused, before)
	if err != nil {
		t.Fatalf("ToggleGoogleAdGroupStatus: %v", err)
	}
	if res.Outcome != model.MetaAdSetApplied || res.PreviousStatus != "ENABLED" || res.EnabledAds != 1 ||
		res.OtherEnabledAdGroups != 1 || res.LeftWithoutActiveAdGroup || calls != 1 {
		t.Fatalf("got %+v (beforeWrite %d), want APPLIED with the other group still active", res, calls)
	}
	groups, ads := groupMutates(api)
	if len(groups) != 1 || len(ads) != 0 || !strings.Contains(groups[0], `adGroups/333"`) ||
		!strings.Contains(groups[0], `"status":"PAUSED"`) || !strings.Contains(groups[0], `"updateMask":"status"`) {
		t.Fatalf("group mutates %v, ad mutates %v; want ONE status-only adGroups:mutate of 333 and no ad mutate", groups, ads)
	}
	paths, bodies := api.seen()
	last := bodies[len(bodies)-1]
	if strings.Contains(paths[len(paths)-1], ":mutate") || !strings.Contains(last, "FROM ad_group WHERE") {
		t.Fatalf("the last call must re-read the ad groups after the mutate, got %s %s", paths[len(paths)-1], last)
	}
}

func TestToggleGoogleAdGroupStatus_SaysWhenTheCampaignIsLeftWithoutAnActiveGroup(t *testing.T) {
	api := twoGroupSearchAPI()
	api.groups[1].Status = "PAUSED"
	res, err := gAdDispatcher(t, api).ToggleGoogleAdGroupStatus(context.Background(), "p1", model.ProviderGoogleAds, twoGroupCampaign(""), "333", model.MetaAdSetStatusPaused, nil)
	if err != nil || !res.LeftWithoutActiveAdGroup || res.OtherEnabledAdGroups != 0 {
		t.Fatalf("got %+v, %v; want the campaign reported as left without an active ad group", res, err)
	}
	// On a PAUSED campaign a recorded, unheld sibling counts: the next campaign resume enables it.
	api = twoGroupSearchAPI()
	api.campaignStatus, api.groups[0].Status, api.groups[1].Status = "PAUSED", "ENABLED", "PAUSED"
	res, err = gAdDispatcher(t, api).ToggleGoogleAdGroupStatus(context.Background(), "p1", model.ProviderGoogleAds, twoGroupCampaign(""), "333", model.MetaAdSetStatusPaused, nil)
	if err != nil || res.LeftWithoutActiveAdGroup {
		t.Fatalf("got %+v, %v; a recorded sibling of a paused campaign is resumed with it", res, err)
	}
	// ...unless it is held as deliberately paused.
	api = twoGroupSearchAPI()
	api.campaignStatus, api.groups[1].Status = "PAUSED", "PAUSED"
	res, err = gAdDispatcher(t, api).ToggleGoogleAdGroupStatus(context.Background(), "p1", model.ProviderGoogleAds,
		twoGroupCampaign(`,"userPausedAdGroupIds":["334"]`), "333", model.MetaAdSetStatusPaused, nil)
	if err != nil || !res.LeftWithoutActiveAdGroup {
		t.Fatalf("got %+v, %v; a held sibling is not resumed with the campaign", res, err)
	}
}

func TestToggleGoogleAdGroupStatus_AlreadyInStateSendsNothing(t *testing.T) {
	api := twoGroupSearchAPI()
	called := false
	res, err := gAdDispatcher(t, api).ToggleGoogleAdGroupStatus(context.Background(), "p1", model.ProviderGoogleAds, twoGroupCampaign(""), "333", model.MetaAdSetStatusActive,
		func(context.Context) error { called = true; return nil })
	if err != nil || res.Outcome != model.MetaAdSetAlreadyInState || called || len(api.mutates()) != 0 {
		t.Fatalf("got %+v, %v (beforeWrite %v, mutates %v); want ALREADY_IN_STATE with nothing sent", res, err, called, api.mutates())
	}
}

func TestToggleGoogleAdGroupStatus_RefusalsSendNothing(t *testing.T) {
	adopted := twoGroupCampaign("")
	adopted.Result = []byte(`{"customerId":"1234567890","campaignId":"777"}`)
	cases := []struct {
		name    string
		mutate  func(*gAdAPI)
		row     *model.Campaign
		group   string
		status  string
		wantErr error
	}{
		{"non-numeric group", nil, twoGroupCampaign(""), "3x", model.MetaAdSetStatusPaused, domain.ErrGoogleAdInvalid},
		{"adopted campaign", nil, adopted, "333", model.MetaAdSetStatusPaused, domain.ErrGoogleAdNotCreatedHere},
		{"group not in campaign", nil, twoGroupCampaign(""), "999", model.MetaAdSetStatusPaused, domain.ErrGoogleAdNotInCampaign},
		{"removed group", func(a *gAdAPI) { a.groups[0].Status = "REMOVED" }, twoGroupCampaign(""), "333", model.MetaAdSetStatusPaused, domain.ErrGoogleAdUnwritable},
		{"removed campaign", func(a *gAdAPI) { a.campaignStatus = "REMOVED" }, twoGroupCampaign(""), "333", model.MetaAdSetStatusPaused, domain.ErrGoogleAdUnwritable},
		{"performance max", func(a *gAdAPI) { a.channel = "PERFORMANCE_MAX" }, twoGroupCampaign(""), "333", model.MetaAdSetStatusPaused, domain.ErrGoogleAdUnwritable},
		{"search resume without an enabled keyword", func(a *gAdAPI) {
			a.groups[0].Status = "PAUSED"
			delete(a.keywordGroups, "333")
		}, twoGroupCampaign(""), "333", model.MetaAdSetStatusActive, domain.ErrGoogleAdGroupNotServable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := twoGroupSearchAPI()
			if tc.mutate != nil {
				tc.mutate(api)
			}
			called := false
			_, err := gAdDispatcher(t, api).ToggleGoogleAdGroupStatus(context.Background(), "p1", model.ProviderGoogleAds, tc.row, tc.group, tc.status,
				func(context.Context) error { called = true; return nil })
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if called || len(api.mutates()) != 0 {
				t.Fatalf("beforeWrite %v, mutates %v; a refusal must send nothing", called, api.mutates())
			}
		})
	}
}

// TestToggleGoogleAdGroupStatus_ResumeGates: a resume passes the campaign resume's gates — a
// Search group with an ENABLED keyword is resumed; a Display campaign with no location is refused.
func TestToggleGoogleAdGroupStatus_ResumeGates(t *testing.T) {
	api := twoGroupSearchAPI()
	api.groups[0].Status = "PAUSED"
	res, err := gAdDispatcher(t, api).ToggleGoogleAdGroupStatus(context.Background(), "p1", model.ProviderGoogleAds, twoGroupCampaign(""), "333", model.MetaAdSetStatusActive, nil)
	if err != nil || res.Outcome != model.MetaAdSetApplied {
		t.Fatalf("got %+v, %v; want a Search group with an enabled keyword resumed", res, err)
	}
	if groups, _ := groupMutates(api); len(groups) != 1 || !strings.Contains(groups[0], `"status":"ENABLED"`) {
		t.Fatalf("group mutates %v, want one ENABLED", groups)
	}

	display := func(positive string) (*gAdAPI, *model.Campaign) {
		a := twoGroupSearchAPI()
		a.channel, a.groups[0].Status = "DISPLAY", "PAUSED"
		c := twoGroupCampaign(`,"positiveGeoCriterionIds":` + positive)
		c.Variant = googleAdsChannelDisplay
		return a, c
	}
	a, c := display(`[]`)
	_, err = gAdDispatcher(t, a).ToggleGoogleAdGroupStatus(context.Background(), "p1", model.ProviderGoogleAds, c, "333", model.MetaAdSetStatusActive, nil)
	var reason interface{ AdGroupRefusalReason() string }
	if !errors.Is(err, domain.ErrGoogleAdGroupNotServable) || !errors.As(err, &reason) || !strings.Contains(reason.AdGroupRefusalReason(), "location") || len(a.mutates()) != 0 {
		t.Fatalf("err = %v, mutates %v; want an untargeted Display resume refused for location, nothing sent", err, a.mutates())
	}
	// Display has no keyword gate: a targeted Display group with no keyword is resumed.
	a, c = display(`["2840"]`)
	a.keywordGroups = nil
	if _, err = gAdDispatcher(t, a).ToggleGoogleAdGroupStatus(context.Background(), "p1", model.ProviderGoogleAds, c, "333", model.MetaAdSetStatusActive, nil); err != nil {
		t.Fatalf("targeted Display resume: %v", err)
	}
	// A pause is never gated: an untargeted Display group can always be paused.
	a, c = display(`[]`)
	a.groups[0].Status = "ENABLED"
	if _, err = gAdDispatcher(t, a).ToggleGoogleAdGroupStatus(context.Background(), "p1", model.ProviderGoogleAds, c, "333", model.MetaAdSetStatusPaused, nil); err != nil {
		t.Fatalf("untargeted Display pause: %v", err)
	}
}

func TestToggleGoogleAdGroupStatus_WriteOutcomes(t *testing.T) {
	unconfirmed := func(err error) bool {
		var u interface{ Unconfirmed() bool }
		return errors.As(err, &u) && u.Unconfirmed()
	}
	t.Run("a re-read that disagrees is unconfirmed", func(t *testing.T) {
		api := twoGroupSearchAPI()
		api.groupStuck = true
		_, err := gAdDispatcher(t, api).ToggleGoogleAdGroupStatus(context.Background(), "p1", model.ProviderGoogleAds, twoGroupCampaign(""), "333", model.MetaAdSetStatusPaused, nil)
		if !unconfirmed(err) {
			t.Fatalf("err = %v, want unconfirmed", err)
		}
	})
	t.Run("a definite 400 is a refusal, not unconfirmed", func(t *testing.T) {
		api := twoGroupSearchAPI()
		api.groupMutateStatus = http.StatusBadRequest
		_, err := gAdDispatcher(t, api).ToggleGoogleAdGroupStatus(context.Background(), "p1", model.ProviderGoogleAds, twoGroupCampaign(""), "333", model.MetaAdSetStatusPaused, nil)
		if err == nil || unconfirmed(err) || !errors.Is(err, googleads.ErrAdGroupStatusRefused) {
			t.Fatalf("err = %v, want a definite refusal", err)
		}
	})
	t.Run("a 5xx is unconfirmed", func(t *testing.T) {
		api := twoGroupSearchAPI()
		api.groupMutateStatus = http.StatusBadGateway
		_, err := gAdDispatcher(t, api).ToggleGoogleAdGroupStatus(context.Background(), "p1", model.ProviderGoogleAds, twoGroupCampaign(""), "333", model.MetaAdSetStatusPaused, nil)
		if !unconfirmed(err) {
			t.Fatalf("err = %v, want unconfirmed", err)
		}
	})
}

// TestToggleStatus_ResumeLeavesAHeldAdGroupPaused: a campaign resume enables every group but the
// held one, after reading Google to prove it is paused, and enables the held group's ads beneath it
// (its own pause cascade paused them), so a later group resume serves them.
func TestToggleStatus_ResumeLeavesAHeldAdGroupPaused(t *testing.T) {
	api := twoGroupSearchAPI()
	api.campaignStatus, api.groups[0].Status, api.groups[1].Status = "PAUSED", "PAUSED", "PAUSED"
	if err := gAdDispatcher(t, api).ToggleStatus(context.Background(), "p1", model.ProviderGoogleAds,
		twoGroupCampaign(`,"userPausedAdGroupIds":["333"]`), model.CampaignRunActive); err != nil {
		t.Fatalf("ToggleStatus: %v", err)
	}
	groups, ads := groupMutates(api)
	if len(groups) != 1 || strings.Contains(groups[0], "adGroups/333") || !strings.Contains(groups[0], "adGroups/334") {
		t.Fatalf("group mutates %v; want only 334 enabled", groups)
	}
	if len(ads) != 1 || !strings.Contains(ads[0], "333~21") || !strings.Contains(ads[0], "334~31") || strings.Contains(ads[0], `"PAUSED"`) {
		t.Fatalf("ad mutates %v; want both groups' ads enabled, the held group itself left PAUSED", ads)
	}
	// A held ad inside the held group stays paused too.
	api = twoGroupSearchAPI()
	api.campaignStatus, api.groups[0].Status, api.groups[1].Status = "PAUSED", "PAUSED", "PAUSED"
	api.ads[0].Status, api.ads[1].Status = "PAUSED", "PAUSED"
	if err := gAdDispatcher(t, api).ToggleStatus(context.Background(), "p1", model.ProviderGoogleAds,
		twoGroupCampaign(`,"userPausedAdGroupIds":["333"],"userPausedAdGroupAdIds":["333~21"]`), model.CampaignRunActive); err != nil {
		t.Fatalf("ToggleStatus: %v", err)
	}
	if _, ads := groupMutates(api); len(ads) != 1 || strings.Contains(ads[0], "333~21") {
		t.Fatalf("ad mutates %v; a held ad in a held group must stay paused", ads)
	}
}

// TestToggleStatus_ResumeAHeldGroupRemovedOnGoogleIsDropped: a held group Google no longer reports
// PAUSED is not touched, nor are its ads.
func TestToggleStatus_ResumeAHeldGroupRemovedOnGoogleIsDropped(t *testing.T) {
	api := twoGroupSearchAPI()
	api.campaignStatus, api.groups[0].Status, api.groups[1].Status = "PAUSED", "REMOVED", "PAUSED"
	if err := gAdDispatcher(t, api).ToggleStatus(context.Background(), "p1", model.ProviderGoogleAds,
		twoGroupCampaign(`,"userPausedAdGroupIds":["333"]`), model.CampaignRunActive); err != nil {
		t.Fatalf("ToggleStatus: %v", err)
	}
	if _, ads := groupMutates(api); len(ads) != 1 || strings.Contains(ads[0], "333~") {
		t.Fatalf("ad mutates %v; a held group Google reports REMOVED is left alone with its ads", ads)
	}
}

func TestToggleStatus_ResumeHeldAdGroupRefusals(t *testing.T) {
	t.Run("a held group ENABLED on Google refuses, nothing sent", func(t *testing.T) {
		api := twoGroupSearchAPI()
		api.campaignStatus = "PAUSED"
		err := gAdDispatcher(t, api).ToggleStatus(context.Background(), "p1", model.ProviderGoogleAds,
			twoGroupCampaign(`,"userPausedAdGroupIds":["333"]`), model.CampaignRunActive)
		if !errors.Is(err, domain.ErrGoogleHeldAdGroupActive) || len(api.mutates()) != 0 {
			t.Fatalf("err = %v, mutates %v", err, api.mutates())
		}
	})
	t.Run("every group held refuses, nothing sent", func(t *testing.T) {
		api := twoGroupSearchAPI()
		api.campaignStatus, api.groups[0].Status, api.groups[1].Status = "PAUSED", "PAUSED", "PAUSED"
		err := gAdDispatcher(t, api).ToggleStatus(context.Background(), "p1", model.ProviderGoogleAds,
			twoGroupCampaign(`,"userPausedAdGroupIds":["333","334"]`), model.CampaignRunActive)
		if !errors.Is(err, domain.ErrGoogleAllAdGroupsHeld) || len(api.mutates()) != 0 {
			t.Fatalf("err = %v, mutates %v", err, api.mutates())
		}
	})
	t.Run("the only keyworded group held refuses on Search", func(t *testing.T) {
		api := twoGroupSearchAPI()
		api.campaignStatus, api.groups[0].Status, api.groups[1].Status = "PAUSED", "PAUSED", "PAUSED"
		c := twoGroupCampaign(`,"userPausedAdGroupIds":["333"]`)
		c.Result = []byte(strings.Replace(string(c.Result), `"keywordCriteriaIds":["10"]`, `"keywordCriteriaIds":[]`, 1))
		err := gAdDispatcher(t, api).ToggleStatus(context.Background(), "p1", model.ProviderGoogleAds, c, model.CampaignRunActive)
		if !errors.Is(err, domain.ErrGoogleHeldAdsLeaveNoKeywords) || len(api.mutates()) != 0 {
			t.Fatalf("err = %v, mutates %v", err, api.mutates())
		}
	})
}
