// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// pmaxNegativesCascade is pmaxCascade with a campaignCriteria:mutate arm, and an ordered log of
// every mutate path so a test can assert the negatives land before the asset group.
func pmaxNegativesCascade(t *testing.T, criteriaH http.HandlerFunc) (http.HandlerFunc, func() []string) {
	t.Helper()
	var (
		mu    sync.Mutex
		order []string
	)
	assetH, _ := okPMaxAssets()
	groupH, _ := okPMaxGroup()
	inner := pmaxCascade(t, pmaxImages(t), assetH, groupH)
	h := func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ":mutate") {
			mu.Lock()
			order = append(order, r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
			mu.Unlock()
		}
		if strings.HasSuffix(r.URL.Path, "campaignCriteria:mutate") {
			criteriaH(w, r)
			return
		}
		inner(w, r)
	}
	return h, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), order...)
	}
}

// TestCreatePerformanceMaxCampaign_AttachesNegativeKeywords is C7: a PMax create carrying
// NegativeKeywords sends them as campaign-level negative KEYWORD criteria on the new campaign,
// in one atomic campaignCriteria:mutate, BEFORE the asset group, and records the ids and a step.
// Before C7 the preflight refused the list on PMax, so this create returned an error and sent
// nothing.
func TestCreatePerformanceMaxCampaign_AttachesNegativeKeywords(t *testing.T) {
	criteriaH, readCriteria := capturedMutate(2, campaignCriterionName)
	h, order := pmaxNegativesCascade(t, criteriaH)
	srv := demandGenTLSServer(t, h)
	c := demandGenClient(t, srv)

	in := demandGenInput()
	in.PerformanceMaxCreative = pmaxCreativeAt(srv.URL)
	in.NegativeKeywords = []Keyword{{Text: "jobs", MatchType: MatchTypeBroad}, {Text: "free ticket", MatchType: MatchTypePhrase}}

	res, err := c.CreatePerformanceMaxCampaign(context.Background(), in)
	if err != nil {
		t.Fatalf("CreatePerformanceMaxCampaign: %v", err)
	}
	if got := strings.Join(res.NegativeKeywordCriteriaIDs, ","); got != "900,901" {
		t.Errorf("NegativeKeywordCriteriaIDs = %q, want 900,901", got)
	}
	if res.AssetGroupID != "555" {
		t.Errorf("AssetGroupID = %q, want the group created after the negatives", res.AssetGroupID)
	}

	var req struct {
		PartialFailure *bool `json:"partialFailure"`
		Operations     []struct {
			Create struct {
				Campaign string `json:"campaign"`
				Negative bool   `json:"negative"`
				Keyword  struct {
					Text      string `json:"text"`
					MatchType string `json:"matchType"`
				} `json:"keyword"`
			} `json:"create"`
		} `json:"operations"`
	}
	if err := json.Unmarshal([]byte(readCriteria()), &req); err != nil {
		t.Fatalf("campaignCriteria:mutate body: %v\n%s", err, readCriteria())
	}
	if req.PartialFailure != nil {
		t.Errorf("partialFailure was sent; the exclusion list must stay atomic")
	}
	if len(req.Operations) != 2 {
		t.Fatalf("got %d operations, want 2: %s", len(req.Operations), readCriteria())
	}
	for i, want := range []struct{ text, match string }{{"jobs", MatchTypeBroad}, {"free ticket", MatchTypePhrase}} {
		op := req.Operations[i].Create
		if !op.Negative || op.Campaign != "customers/1234567890/campaigns/222" ||
			op.Keyword.Text != want.text || op.Keyword.MatchType != want.match {
			t.Errorf("operation %d = %+v, want a negative %s/%s on campaigns/222", i, op, want.text, want.match)
		}
	}

	seq := strings.Join(order(), " ")
	if ci, gi := strings.Index(seq, "campaignCriteria:mutate"), strings.Index(seq, "googleAds:mutate"); ci < 0 || gi < 0 || ci > gi {
		t.Errorf("mutate order = %q, want the negatives before the asset group", seq)
	}
	var sawStep bool
	for _, s := range res.Steps {
		if s == "Negative keywords applied: 2 campaign-level exclusions" {
			sawStep = true
		}
	}
	if !sawStep {
		t.Errorf("Steps do not record the negatives: %v", res.Steps)
	}
}

// TestCreatePerformanceMaxCampaign_NoNegativesSendsNoCriteria: an absent list sends nothing new,
// so every PMax create that predates C7 keeps its payload.
func TestCreatePerformanceMaxCampaign_NoNegativesSendsNoCriteria(t *testing.T) {
	criteriaH := func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("campaignCriteria:mutate sent for a create with no negatives or criteria")
		w.WriteHeader(http.StatusBadRequest)
	}
	h, _ := pmaxNegativesCascade(t, criteriaH)
	srv := demandGenTLSServer(t, h)
	c := demandGenClient(t, srv)

	in := demandGenInput()
	in.PerformanceMaxCreative = pmaxCreativeAt(srv.URL)
	res, err := c.CreatePerformanceMaxCampaign(context.Background(), in)
	if err != nil {
		t.Fatalf("CreatePerformanceMaxCampaign: %v", err)
	}
	if len(res.NegativeKeywordCriteriaIDs) != 0 {
		t.Errorf("NegativeKeywordCriteriaIDs = %v, want none", res.NegativeKeywordCriteriaIDs)
	}
}

// TestCreatePerformanceMaxCampaign_NegativesRefusedStopsBeforeAssetGroup: a definite refusal of
// the negatives returns the PAUSED campaign with the error, says the asset group was not
// attempted, and creates no group.
func TestCreatePerformanceMaxCampaign_NegativesRefusedStopsBeforeAssetGroup(t *testing.T) {
	h, order := pmaxNegativesCascade(t, gaqlError(http.StatusBadRequest, "criterionError", "INVALID_KEYWORD_TEXT"))
	srv := demandGenTLSServer(t, h)
	c := demandGenClient(t, srv)

	in := demandGenInput()
	in.PerformanceMaxCreative = pmaxCreativeAt(srv.URL)
	in.NegativeKeywords = []Keyword{{Text: "jobs", MatchType: MatchTypeBroad}}

	res, err := c.CreatePerformanceMaxCampaign(context.Background(), in)
	if err == nil {
		t.Fatal("a refused negatives mutate must be returned as an error")
	}
	if res == nil || res.CampaignID != "222" {
		t.Fatalf("result = %+v, want the PAUSED campaign returned with the error", res)
	}
	if res.AssetGroupID != "" {
		t.Errorf("AssetGroupID = %q, want none after the negatives failed", res.AssetGroupID)
	}
	for _, want := range []string{"NO negative keywords", "asset group was NOT attempted"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to contain %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "positive keywords") {
		t.Errorf("error = %q names positive keywords, which a PMax campaign does not have", err)
	}
	if strings.Contains(strings.Join(order(), " "), "googleAds:mutate") {
		t.Errorf("the asset group was attempted after the negatives failed: %v", order())
	}
}

// TestPreflight_PerformanceMaxValidatesNegativeKeywords: PMax now runs the Search list rules
// (validateNegativeKeywords), so a bad entry is still refused before anything is created, and
// Demand Gen, Video and Display still refuse the list.
func TestPreflight_PerformanceMaxValidatesNegativeKeywords(t *testing.T) {
	c := &Client{account: AccountConfig{CustomerID: "1234567890"}}
	in := demandGenInput()
	in.PerformanceMaxCreative = fullPMaxCreative()
	in.NegativeKeywords = []Keyword{{Text: "jobs", MatchType: MatchTypeBroad}}

	pf, err := c.preflightCampaignKind(campaignKindPerformanceMax, in)
	if err != nil {
		t.Fatalf("PMax with negative keywords: %v", err)
	}
	if len(pf.negativeKeywords) != 1 || pf.negativeKeywords[0].Text != "jobs" {
		t.Errorf("negativeKeywords = %+v, want the one validated exclusion", pf.negativeKeywords)
	}

	in.NegativeKeywords = []Keyword{{Text: "  ", MatchType: MatchTypeBroad}}
	if _, err := c.preflightCampaignKind(campaignKindPerformanceMax, in); err == nil {
		t.Error("an empty negative keyword must still be refused on PMax")
	}

	in.NegativeKeywords = []Keyword{{Text: "jobs", MatchType: MatchTypeBroad}}
	for _, kind := range []string{campaignKindDemandGen, campaignKindVideo, campaignKindDisplay} {
		in := in
		in.PerformanceMaxCreative = PerformanceMaxCreative{}
		if _, err := c.preflightCampaignKind(kind, in); err == nil || !strings.Contains(err.Error(), "campaign-level negative keywords are not supported") {
			t.Errorf("preflight(%s) = %v, want the negative keywords refusal", kind, err)
		}
	}
}
