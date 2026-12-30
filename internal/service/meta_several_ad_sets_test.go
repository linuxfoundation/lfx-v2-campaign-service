// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// The levers keep one record per ad set of a campaign with several, and track an ad in any of them.
func TestToggleMetaAdSetStatus_SeveralAdSets(t *testing.T) {
	t.Setenv(constants.EnvMetaAdPauseEnabled, "true")
	row := recordedMetaRow()
	row.Result = json.RawMessage(`{"AccountID":"act_777","AdSets":[{"AdSetID":"888"},{"AdSetID":"889"}],"UserPausedAdSetIDs":["888"]}`)
	d := &adSetDispatcher{sends: true, toggle: &model.MetaAdSetStatusResult{Outcome: model.MetaAdSetApplied, PreviousStatus: "ACTIVE"}}
	s, repo := adSetService(row, model.ProviderMetaAds, d)
	if _, err := s.ToggleMetaAdSetStatus(context.Background(), togglePayload("3", "889", "PAUSED")); err != nil {
		t.Fatal(err)
	}
	if !held(repo) || !model.MetaAdSetHeldPaused(repo.got.Result, "889") {
		t.Fatalf("after pausing 889: %s", repo.got.Result)
	}
	if _, err := s.ToggleMetaAdSetStatus(context.Background(), togglePayload("4", "888", "ACTIVE")); err != nil {
		t.Fatal(err)
	}
	if held(repo) || !model.MetaAdSetHeldPaused(repo.got.Result, "889") {
		t.Fatalf("after resuming 888: %s", repo.got.Result)
	}

	row = recordedMetaRow()
	row.Result = json.RawMessage(`{"AdSets":[{"AdSetID":"888"},{"AdSetID":"889"}]}`)
	ad := &adToggleDispatcher{sends: true, toggle: &model.MetaAdStatusResult{AdID: "901", PreviousStatus: "ACTIVE", Outcome: model.MetaAdSetApplied}}
	s, repo = adSetService(row, model.ProviderMetaAds, ad)
	if _, err := s.ToggleMetaAdStatus(context.Background(), adPayload("3", "889", "901", "PAUSED")); err != nil || !adHeld(repo, "901") {
		t.Fatalf("ad in the second ad set: %v, %s", err, repo.got.Result)
	}
}

func TestUpdateBudgetAndBid_SeveralAdSetsHaveTheirOwnConflictText(t *testing.T) {
	s, _ := budgetService(t, budgetCampaign(), &budgetWriterDispatcher{err: domain.ErrMetaSeveralAdSets})
	_, budgetErr := s.UpdateCampaignBudget(context.Background(), budgetPayload(100, "daily", "3"))
	s, _ = budgetService(t, bidCampaign(), &bidWriterDispatcher{err: domain.ErrMetaSeveralAdSets})
	_, bidErr := s.UpdateCampaignBid(context.Background(), bidPayload(1, "cpc", "3"))
	for name, err := range map[string]error{"budget": budgetErr, "bid": bidErr} {
		if msg := errMessage(err); !isStatus(err, 409) || !strings.Contains(msg, "several ad sets") || strings.Contains(msg, "adopted") {
			t.Errorf("%s: %T %q", name, err, msg)
		}
	}
}

// Audiences are gated in every adSets entry, however the list is written.
func TestMetaMarketingOpsInputs_AdSets(t *testing.T) {
	for cfg, want := range map[string]string{
		`{"metaConfig":{"adSets":[{"name":"a"},{"targeting":{"customAudiences":["1"],"excludedCustomAudiences":["2"]}}]}}`: "adSets entry 2 targeting.customAudiences,adSets entry 2 targeting.excludedCustomAudiences",
		`{"metaConfig":{"ADSETS":[{"Targeting":{"CustomAudiences":["1"]}}]}}`:                                              "adSets entry 1 targeting.customAudiences",
		`{"metaConfig":{"adSets":[{"budget":"x"},{"targeting":{"customAudiences":["1"]}}]}}`:                               "adSets entry 2 targeting.customAudiences",
		`{"metaConfig":{"adSets":[{"targeting":{"ageMin":30}}]}}`:                                                          "",
		`{"metaConfig":{"adSets":null}}`:                                                                                   "",
		`{"metaConfig":{"adSets":"x"}}`:                                                                                    "",
	} {
		if got := strings.Join(MetaMarketingOpsInputs(json.RawMessage(cfg)), ","); got != want {
			t.Errorf("MetaMarketingOpsInputs(%s) = %q, want %q", cfg, got, want)
		}
	}
}

func isMetaCampaign(c *model.Campaign) *model.Campaign {
	c.Platform = model.ProviderMetaAds
	c.Result = json.RawMessage(`{"AccountID":"act_777","AdSets":[{"AdSetID":"888","Name":"US","Budget":10.1},{"AdSetID":"889","Name":"UK","Budget":20.2}]}`)
	return c
}

func TestUpdateCampaignBudget_NamedAdSet(t *testing.T) {
	send := func(c *model.Campaign, d *budgetWriterDispatcher, id string) (*budgetRepo, error) {
		s, camps := budgetService(t, c, d)
		p := budgetPayload(5.5, "daily", "3")
		p.AdSetID = &id
		_, err := s.UpdateCampaignBudget(context.Background(), p)
		return camps, err
	}
	d := &budgetWriterDispatcher{}
	camps, err := send(isMetaCampaign(budgetCampaign()), d, "889")
	if err != nil || d.gotChange.AdSetID != "889" || d.gotChange.Amount != 5.5 {
		t.Fatalf("%v, change %+v", err, d.gotChange)
	}
	if camps.got.BudgetAmount == nil || *camps.got.BudgetAmount != 15.6 || !strings.Contains(string(camps.got.Result), `"Budget":5.5`) || !strings.Contains(string(camps.got.Result), `"Budget":10.1`) {
		t.Errorf("row budget %v, result %s", camps.got.BudgetAmount, camps.got.Result)
	}
	// Meta took the budget but the result cannot record it: a 500, and the row is not saved.
	broken := isMetaCampaign(budgetCampaign())
	broken.Result = json.RawMessage(`{"AdSets":[{"AdSetID":"888"},{"AdSetID":"889","Budget":20.2}]}`)
	d = &budgetWriterDispatcher{}
	if camps, err = send(broken, d, "889"); !isStatus(err, 500) || !strings.Contains(errMessage(err), "Meta has the new budget") || camps.got != nil || d.calls != 1 {
		t.Errorf("unrecordable: %T %q, saved %+v, calls %d", err, errMessage(err), camps.got, d.calls)
	}
	// One ad set: the row's budget is the amount and the result is not touched.
	one := isMetaCampaign(budgetCampaign())
	one.Result = json.RawMessage(`{"AdSetID":"888"}`)
	if camps, err = send(one, &budgetWriterDispatcher{}, "888"); err != nil || *camps.got.BudgetAmount != 5.5 || string(camps.got.Result) != `{"AdSetID":"888"}` {
		t.Errorf("one ad set: %v, %+v", err, camps.got)
	}
	for name, tc := range map[string]struct {
		c    *model.Campaign
		id   string
		err  error
		code int
		want string
	}{
		"another platform":       {budgetCampaign(), "888", nil, 400, "Meta campaigns only"},
		"malformed":              {isMetaCampaign(budgetCampaign()), "8/8", nil, 400, "1-32 digits"},
		"empty":                  {isMetaCampaign(budgetCampaign()), "", nil, 400, "1-32 digits"},
		"not recorded":           {isMetaCampaign(budgetCampaign()), "890", domain.ErrMetaAdSetNotRecorded, 409, "not an ad set this service created"},
		"budget on the campaign": {isMetaCampaign(budgetCampaign()), "888", domain.ErrMetaBudgetOnCampaign, 409, "send the change without ad_set_id"},
	} {
		d := &budgetWriterDispatcher{err: tc.err}
		camps, err := send(tc.c, d, tc.id)
		if !isStatus(err, tc.code) || !strings.Contains(errMessage(err), tc.want) || camps.got != nil || (tc.code == 400 && d.calls != 0) {
			t.Errorf("%s: %T %q, calls %d", name, err, errMessage(err), d.calls)
		}
	}
}

type partialSchedule struct{ unconfirmed bool }

func (partialSchedule) Error() string                 { return "upstream-secret" }
func (e partialSchedule) Unconfirmed() bool           { return e.unconfirmed }
func (partialSchedule) SchedulePartialReason() string { return "set on ad set 888; not on ad set 889" }

// A part-way end date answers 503 with the ad sets' states, saves nothing, and holds the lock only when
// an outcome is unclear.
func TestUpdateCampaignSchedule_PartOfTheAdSets(t *testing.T) {
	for _, unclear := range []bool{false, true} {
		s, camps := budgetService(t, isMetaCampaign(budgetCampaign()), &scheduleWriterDispatcher{err: partialSchedule{unclear}})
		_, err := s.UpdateCampaignSchedule(context.Background(), schedulePayload("2027-03-31"))
		if msg := errMessage(err); !isStatus(err, 503) || !strings.Contains(msg, "set on ad set 888; not on ad set 889") || strings.Contains(msg, "secret") || camps.got != nil {
			t.Errorf("unclear %v: %T %q", unclear, err, msg)
		}
		if held := len(camps.cooldowns) == 1 && camps.releases == 0; held != unclear {
			t.Errorf("unclear %v: %d cooldowns, %d releases", unclear, len(camps.cooldowns), camps.releases)
		}
	}
}

func TestTargetingAndAdAdd_NamedAdSet(t *testing.T) {
	t.Setenv(constants.EnvMetaAdAddEnabled, "true")
	for id, ok := range map[string]bool{"889": true, "0889": false, "": false} {
		td := &targetingWriterDispatcher{}
		s, _ := budgetService(t, isMetaCampaign(budgetCampaign()), td)
		tp := metaTargetingPayload()
		tp.MetaTargeting.AdSetID = &id
		_, terr := s.UpdateCampaignTargeting(context.Background(), tp)
		ad := &metaAddDispatcher{add: metaAdded("PAUSED")}
		as, _ := metaAddService(ad)
		_, aerr := as.AddMetaAd(context.Background(), metaAddPayload(func(p *briefs.AddMetaAdPayload) { p.AdSetID = &id }))
		if ok && (terr != nil || aerr != nil || td.gotChange.Meta.AdSetID != id || ad.gotAdd.AdSetID != id) {
			t.Errorf("%q: %v, %v", id, terr, aerr)
		}
		if !ok && (!isStatus(terr, 400) || !isStatus(aerr, 400) || td.calls != 0 || ad.added != 0) {
			t.Errorf("%q: %v, %v", id, terr, aerr)
		}
	}
}
