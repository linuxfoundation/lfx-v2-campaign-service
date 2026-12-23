// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// C11 part 2 (#1092): Performance Max page feeds.

// pageFeedHandler answers the page feed's googleAds:mutate (told apart by its pageFeedAsset
// arm) with well-formed results, mutating them through tamper, and passes every other request
// to inner. It records the feed request's body.
func pageFeedHandler(inner http.HandlerFunc, tamper func(results []map[string]any)) (http.HandlerFunc, func() string) {
	var (
		mu   sync.Mutex
		body string
	)
	h := func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "googleAds:mutate") {
			inner(w, r)
			return
		}
		b, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(b), "pageFeedAsset") {
			r.Body = io.NopCloser(strings.NewReader(string(b)))
			inner(w, r)
			return
		}
		mu.Lock()
		body = string(b)
		mu.Unlock()
		var req struct {
			MutateOperations []map[string]json.RawMessage `json:"mutateOperations"`
		}
		_ = json.Unmarshal(b, &req)
		var campaign struct {
			Create struct {
				Campaign string `json:"campaign"`
			} `json:"create"`
		}
		ops := req.MutateOperations
		_ = json.Unmarshal(ops[len(ops)-1]["campaignAssetSetOperation"], &campaign)
		campaignID := campaign.Create.Campaign[strings.LastIndex(campaign.Create.Campaign, "/")+1:]
		n := (len(ops) - 2) / 2
		results := make([]map[string]any, 0, len(ops))
		for i := 0; i < n; i++ {
			results = append(results, map[string]any{"assetResult": map[string]string{"resourceName": fmt.Sprintf("customers/1234567890/assets/70%d", i)}})
		}
		results = append(results, map[string]any{"assetSetResult": map[string]string{"resourceName": "customers/1234567890/assetSets/800"}})
		for i := 0; i < n; i++ {
			results = append(results, map[string]any{"assetSetAssetResult": map[string]string{"resourceName": fmt.Sprintf("customers/1234567890/assetSetAssets/800~70%d", i)}})
		}
		results = append(results, map[string]any{"campaignAssetSetResult": map[string]string{"resourceName": "customers/1234567890/campaignAssetSets/" + campaignID + "~800"}})
		if tamper != nil {
			tamper(results)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"mutateOperationResponses": results})
	}
	return h, func() string {
		mu.Lock()
		defer mu.Unlock()
		return body
	}
}

func pageFeedInput(srvURL string) CampaignInput {
	in := demandGenInput()
	in.PerformanceMaxCreative = pmaxCreativeAt(srvURL)
	in.PerformanceMaxPageFeed = []PageFeedPage{
		{URL: " https://events.example.org/kubecon/ ", Labels: []string{"events", "events", "kubecon"}},
		{URL: "https://events.example.org/cfp"},
	}
	return in
}

// The feed is one atomic googleAds:mutate before the asset group: two page assets, the PAGE_FEED
// set, its two links and the campaign link, with the ids and a step recorded.
func TestCreatePerformanceMaxCampaign_CreatesPageFeed(t *testing.T) {
	criteriaH, _ := capturedMutate(1, campaignCriterionName)
	inner, _ := pmaxNegativesCascade(t, criteriaH)
	h, readFeed := pageFeedHandler(inner, nil)
	srv := demandGenTLSServer(t, h)
	c := demandGenClient(t, srv)

	res, err := c.CreatePerformanceMaxCampaign(context.Background(), pageFeedInput(srv.URL))
	if err != nil {
		t.Fatalf("CreatePerformanceMaxCampaign: %v", err)
	}
	body := readFeed()
	for _, want := range []string{
		`"pageFeedAsset":{"pageUrl":"https://events.example.org/kubecon/","labels":["events","kubecon"]}`,
		`"pageFeedAsset":{"pageUrl":"https://events.example.org/cfp"}`,
		`"assetSetOperation":{"create":{"resourceName":"customers/1234567890/assetSets/-3",`,
		`"name":"LFX page feed `,
		`"type":"PAGE_FEED"`,
		`"assetSetAssetOperation":{"create":{"assetSet":"customers/1234567890/assetSets/-3","asset":"customers/1234567890/assets/-2"}}`,
		`"campaignAssetSetOperation":{"create":{"campaign":"customers/1234567890/campaigns/`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page feed body = %s, want %s", body, want)
		}
	}
	if got := strings.Join(res.PageFeedAssetIDs, ","); got != "700,701" || res.PageFeedAssetSetID != "800" {
		t.Errorf("ids = %q / %q, want 700,701 / 800", got, res.PageFeedAssetSetID)
	}
	if res.AssetGroupID == "" {
		t.Error("no asset group recorded after the feed")
	}
	if !strings.Contains(strings.Join(res.Steps, "\n"), "Page feed applied: 2 page(s) in asset set 800") {
		t.Errorf("steps = %q, want the page feed step", res.Steps)
	}
}

// A 2xx whose links don't name what was asked is UNCONFIRMED, keeps the ids it carried, and
// stops before the asset group.
func TestCreatePerformanceMaxCampaign_PageFeedUnconfirmed(t *testing.T) {
	for name, tamper := range map[string]func([]map[string]any){
		"wrong campaign link": func(r []map[string]any) {
			r[len(r)-1] = map[string]any{"campaignAssetSetResult": map[string]string{"resourceName": "customers/1234567890/campaignAssetSets/999~800"}}
		},
		"blank set link": func(r []map[string]any) { r[3] = map[string]any{} },
	} {
		t.Run(name, func(t *testing.T) {
			criteriaH, _ := capturedMutate(1, campaignCriterionName)
			inner, _ := pmaxNegativesCascade(t, criteriaH)
			h, _ := pageFeedHandler(inner, tamper)
			srv := demandGenTLSServer(t, h)
			c := demandGenClient(t, srv)
			res, err := c.CreatePerformanceMaxCampaign(context.Background(), pageFeedInput(srv.URL))
			if err == nil || !strings.Contains(err.Error(), "page feed UNCONFIRMED") || !strings.Contains(err.Error(), "asset group was NOT attempted") {
				t.Fatalf("err = %v, want an UNCONFIRMED page feed before the asset group", err)
			}
			if res == nil || res.AssetGroupID != "" || len(res.PageFeedAssetIDs) != 2 {
				t.Errorf("res = %+v, want the page asset ids and no asset group", res)
			}
		})
	}
}

func TestPreflight_PMaxPageFeedRefusals(t *testing.T) {
	c := &Client{account: AccountConfig{CustomerID: "1234567890"}}
	tooMany := make([]PageFeedPage, maxPageFeedPages+1)
	for i := range tooMany {
		tooMany[i] = PageFeedPage{URL: fmt.Sprintf("https://e.example.org/%d", i)}
	}
	cases := map[string]struct {
		pages []PageFeedPage
		want  string
	}{
		"empty url":      {[]PageFeedPage{{URL: " "}}, "has an empty url"},
		"a path":         {[]PageFeedPage{{URL: "/careers"}}, "must be a full http:// or https:// URL"},
		"hostless":       {[]PageFeedPage{{URL: "https://:8080/x"}}, "must be a full http:// or https:// URL"},
		"credentials":    {[]PageFeedPage{{URL: "https://u:p@e.example.org/x"}}, "carries credentials"},
		"space":          {[]PageFeedPage{{URL: "https://e.example.org/a b"}}, "whitespace or a control character"},
		"repeat":         {[]PageFeedPage{{URL: "https://e.example.org/a"}, {URL: "https://e.example.org/a "}}, "repeats an earlier page"},
		"too many":       {tooMany, "at most 100"},
		"empty label":    {[]PageFeedPage{{URL: "https://e.example.org/a", Labels: []string{" "}}}, "label 0 is empty"},
		"long label":     {[]PageFeedPage{{URL: "https://e.example.org/a", Labels: []string{strings.Repeat("l", 101)}}}, "longer than 100"},
		"too many label": {[]PageFeedPage{{URL: "https://e.example.org/a", Labels: strings.Split("a b c d e f g h i j k", " ")}}, "at most 10"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			in := pageFeedInput("https://img.example.org")
			in.PerformanceMaxPageFeed = tc.pages
			_, err := c.preflightCampaignKind(campaignKindPerformanceMax, in)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "example.org") {
				t.Errorf("err = %v, want no URL echoed", err)
			}
		})
	}
	for _, kind := range []string{campaignKindSearch, campaignKindDisplay, campaignKindDemandGen} {
		in := demandGenInput()
		in.PerformanceMaxPageFeed = []PageFeedPage{{URL: "https://e.example.org/a"}}
		if _, err := c.preflightCampaignKind(kind, in); err == nil || !strings.Contains(err.Error(), "PerformanceMaxPageFeed is not supported on "+kind) {
			t.Errorf("%s: err = %v, want the channel refusal", kind, err)
		}
	}
}

// No feed, no feed request: existing creates keep their payload.
func TestCreatePerformanceMaxCampaign_NoPageFeedSendsNone(t *testing.T) {
	criteriaH, _ := capturedMutate(1, campaignCriterionName)
	inner, _ := pmaxNegativesCascade(t, criteriaH)
	h, readFeed := pageFeedHandler(inner, nil)
	srv := demandGenTLSServer(t, h)
	c := demandGenClient(t, srv)
	in := pageFeedInput(srv.URL)
	in.PerformanceMaxPageFeed = nil
	res, err := c.CreatePerformanceMaxCampaign(context.Background(), in)
	if err != nil {
		t.Fatalf("CreatePerformanceMaxCampaign: %v", err)
	}
	if readFeed() != "" || res.PageFeedAssetSetID != "" {
		t.Error("a create with no feed sent a page feed request")
	}
}
