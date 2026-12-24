// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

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
