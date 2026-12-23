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

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// C7 (#999): googleAdsConfig.negativeKeywords on a Performance Max create, behind
// GOOGLE_ADS_PMAX_NEGATIVE_KEYWORDS_ENABLED.

var pmaxNegatives = []map[string]any{{"text": "jobs", "matchType": "Broad"}}

// Anything but exactly "true" refuses negativeKeywords on a performance-max create before any
// request, so a deployment that has not opted in sends nothing new.
func TestGoogleAds_PMaxNegativeKeywordsGate(t *testing.T) {
	for _, env := range []string{unsetEnv, "", "false", "TRUE"} {
		t.Run("env="+env, func(t *testing.T) {
			setGateEnv(t, constants.EnvGoogleAdsPMaxNegativeKeywordsEnabled, env)
			opts, cap := targetingServers(t)
			d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
			camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds,
				pmaxSignalsConfig(t, "performance-max", map[string]any{"negativeKeywords": pmaxNegatives}))
			if err == nil || !strings.Contains(err.Error(), "negativeKeywords on Performance Max is disabled on this deployment") {
				t.Fatalf("err = %v, want the gate refusal", err)
			}
			var pce *preCreateError
			if !errors.As(err, &pce) {
				t.Errorf("error = %v, want a not-created error so the claim is released", err)
			}
			if camp != nil {
				t.Errorf("nothing may be created for a refused input, got %+v", camp)
			}
			cap.mu.Lock()
			defer cap.mu.Unlock()
			if cap.sawBudget || len(cap.campaigns) != 0 {
				t.Error("the refusal must happen before any request, the budget included")
			}
		})
	}
}

// Search attached negatives before the gate and stays outside it: with the flag off a Search
// create still sends them.
func TestGoogleAds_PMaxNegativeKeywordsGateLeavesSearchAlone(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsPMaxNegativeKeywordsEnabled, unsetEnv)
	opts, cap := targetingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds,
		pmaxSignalsConfig(t, "search", map[string]any{"negativeKeywords": pmaxNegatives})); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if body := string(cap.campaignCriteriaWith("keyword")); !strings.Contains(body, `"text":"jobs"`) {
		t.Errorf("campaignCriteria = %q, want the Search negative sent", body)
	}
}

// With the gate on, a PMax create reaches the API with the negatives as campaign-level negative
// keyword criteria on the Performance Max campaign.
func TestGoogleAds_PMaxNegativeKeywordsReachTheAPI(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsPMaxNegativeKeywordsEnabled, "true")
	opts, cap := targetingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds,
		pmaxSignalsConfig(t, "performance-max", map[string]any{"negativeKeywords": pmaxNegatives})); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	cap.mu.Lock()
	var campaignBody string
	if len(cap.campaigns) > 0 {
		campaignBody = string(cap.campaigns[0])
	}
	cap.mu.Unlock()
	if !strings.Contains(campaignBody, `"advertisingChannelType":"PERFORMANCE_MAX"`) {
		t.Fatalf("campaign create = %s, want a Performance Max campaign", campaignBody)
	}
	body := string(cap.campaignCriteriaWith("keyword"))
	for _, want := range []string{`"text":"jobs"`, `"matchType":"BROAD"`, `"campaign":"customers/1234567890/campaigns/222"`} {
		if !strings.Contains(body, want) {
			t.Errorf("campaignCriteria = %q, want it to contain %s", body, want)
		}
	}
}

// AddNegativeKeywords (the post-create lever) has no campaign-type check, so a Performance Max
// row takes the same campaign-level mutate as Search. Pinned here because nothing else exercised
// the lever on a PMax campaign.
func TestGoogleAds_AddNegativeKeywords_PerformanceMaxCampaign(t *testing.T) {
	d, requests := negDispatcher(t, negSearchJSON(), http.StatusOK,
		`{"results":[{"resourceName":"customers/1234567890/campaignCriteria/777~11"}]}`)
	camp := negCampaign()
	camp.Variant = "performance-max"

	out, err := d.AddNegativeKeywords(context.Background(), "proj", model.ProviderGoogleAds, camp,
		[]model.NegativeKeyword{{Text: "jobs", MatchType: "Broad"}}, "")
	if err != nil {
		t.Fatalf("AddNegativeKeywords: %v", err)
	}
	if len(out) != 1 || out[0].Outcome != model.KeywordOutcomeApplied || out[0].NegativeKeywordID != "11" {
		t.Fatalf("outcomes = %+v, want one applied with criterion 11", out)
	}
	calls := criteriaMutateCalls(requests())
	if len(calls) != 1 {
		t.Fatalf("got %d campaignCriteria:mutate calls, want 1", len(calls))
	}
	var req struct {
		Operations []struct {
			Create struct {
				Campaign string `json:"campaign"`
				Negative bool   `json:"negative"`
			} `json:"create"`
		} `json:"operations"`
	}
	if err := json.Unmarshal([]byte(calls[0].Body), &req); err != nil || len(req.Operations) != 1 {
		t.Fatalf("mutate body = %s (%v)", calls[0].Body, err)
	}
	if op := req.Operations[0].Create; !op.Negative || op.Campaign != "customers/1234567890/campaigns/777" {
		t.Errorf("operation = %+v, want a negative criterion on campaigns/777", op)
	}
}
