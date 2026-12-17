// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

// splitInput has subreddits and keywords, so the create makes one ad group per targeting type (#804).
func splitInput() CampaignInput {
	in := variantInput(0)
	in.ImageURL = ""
	in.AdPerVariant = false
	in.PostURL = "https://www.reddit.com/r/opensource/comments/abc123/great_post/"
	in.Subreddits = []string{"r/opensource", "linux"}
	in.Keywords = []string{"kubernetes"}
	in.Interests = []string{"technology"}
	in.ExcludedSubreddits = []string{"spam"}
	in.CustomAudienceIDs = []string{"aud_1"}
	in.ExcludedCustomAudienceIDs = []string{"aud_2"}
	return in
}

func targetingOf(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	targeting, ok := body["targeting"].(map[string]any)
	if !ok {
		t.Fatalf("ad group body has no targeting: %v", body)
	}
	return targeting
}

// Subreddits and keywords go to their own ad groups, subreddit first, named by targeting type,
// with the same ad in each.
func TestCreateCampaign_SplitsSubredditAndKeywordAdGroups(t *testing.T) {
	a := &variantAPI{}
	res, err := a.client(t).CreateCampaign(context.Background(), splitInput())
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	a.lock(t)
	if len(a.adGroups) != 2 {
		t.Fatalf("ad group POSTs = %d, want 2", len(a.adGroups))
	}
	community, keyword := targetingOf(t, a.adGroups[0]), targetingOf(t, a.adGroups[1])
	if community["communities"] == nil || community["interests"] == nil || community["keywords"] != nil {
		t.Errorf("subreddit ad group targeting = %v, want communities and interests, no keywords", community)
	}
	if keyword["keywords"] == nil || keyword["communities"] != nil || keyword["interests"] != nil {
		t.Errorf("keyword ad group targeting = %v, want keywords, no communities or interests", keyword)
	}
	for _, key := range []string{"geolocations", "excluded_communities", "custom_audience_ids", "excluded_custom_audience_ids"} {
		if keyword[key] == nil || community[key] == nil {
			t.Errorf("both ad groups must keep %s: subreddit %v, keyword %v", key, community[key], keyword[key])
		}
	}
	for i, suffix := range []string{"| Intent | Communities", "| Intent | Keywords"} {
		if name, _ := a.adGroups[i]["name"].(string); !strings.HasSuffix(name, suffix) {
			t.Errorf("ad group %d name = %q, want suffix %q", i+1, name, suffix)
		}
	}
	if len(a.ads) != 2 || a.ads[0]["ad_group_id"] != "ag_1" || a.ads[1]["ad_group_id"] != "ag_2" || a.ads[0]["post_id"] != a.ads[1]["post_id"] {
		t.Fatalf("ads = %v, want the same post in ag_1 and ag_2", a.ads)
	}
	want := []AdGroupResult{
		{Name: a.adGroups[0]["name"].(string), ID: "ag_1", Targeting: AdGroupTargetingCommunities, AdIDs: []string{"ad_1"}},
		{Name: a.adGroups[1]["name"].(string), ID: "ag_2", Targeting: AdGroupTargetingKeywords, AdIDs: []string{"ad_2"}},
	}
	if !reflect.DeepEqual(res.AdGroups, want) {
		t.Errorf("AdGroups = %+v, want %+v", res.AdGroups, want)
	}
	if res.AdGroupID != "ag_1" || res.AdID != "ad_1" || res.AdCount != 2 || !reflect.DeepEqual(res.AdIDs, []string{"ad_1", "ad_2"}) || res.AdWarning != "" {
		t.Errorf("result = ad group %q, ad %q, count %d, ids %v, warning %q", res.AdGroupID, res.AdID, res.AdCount, res.AdIDs, res.AdWarning)
	}
}

// Every authored variant post gets an ad in each ad group; VariantAds report the first.
func TestCreateCampaign_SplitAdsEveryVariantInEachAdGroup(t *testing.T) {
	a := &variantAPI{}
	in := variantInput(2)
	in.Subreddits = []string{"linux"}
	in.Keywords = []string{"kubernetes"}
	res, err := a.client(t).CreateCampaign(context.Background(), in)
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	a.lock(t)
	if len(a.posts) != 2 {
		t.Fatalf("posts authored = %d, want 2 (once, not per ad group)", len(a.posts))
	}
	if len(res.AdGroups) != 2 || !reflect.DeepEqual(res.AdGroups[0].AdIDs, []string{"ad_1", "ad_2"}) || !reflect.DeepEqual(res.AdGroups[1].AdIDs, []string{"ad_3", "ad_4"}) {
		t.Fatalf("AdGroups = %+v", res.AdGroups)
	}
	if !reflect.DeepEqual(res.AdIDs, []string{"ad_1", "ad_2", "ad_3", "ad_4"}) || res.AdCount != 4 {
		t.Errorf("AdIDs = %v, AdCount = %d", res.AdIDs, res.AdCount)
	}
	if len(res.VariantAds) != 2 || res.VariantAds[0].AdID != "ad_1" || res.VariantAds[1].AdID != "ad_2" {
		t.Errorf("VariantAds = %+v, want the first ad group's", res.VariantAds)
	}
}

// Rejected subreddits are not retried without them, which would target by geography alone: the
// subreddit ad group is left out and the keyword ad group still serves.
func TestCreateCampaign_SplitSkipsARejectedSubredditAdGroup(t *testing.T) {
	a := &variantAPI{failAdGroup: 1, failAdGroupBody: `{"error":"invalid communities: opensource"}`}
	res, err := a.client(t).CreateCampaign(context.Background(), splitInput())
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	a.lock(t)
	if len(a.adGroups) != 2 || targetingOf(t, a.adGroups[1])["keywords"] == nil {
		t.Fatalf("ad group POSTs = %v, want the refused subreddit one then the keyword one, no retry", a.adGroups)
	}
	if len(res.AdGroups) != 1 || res.AdGroups[0].Targeting != AdGroupTargetingKeywords || res.AdGroupID != "ag_2" {
		t.Fatalf("AdGroups = %+v, AdGroupID = %q, want only the keyword ad group", res.AdGroups, res.AdGroupID)
	}
	if res.AdWarning != "" || res.AdID != "ad_1" {
		t.Errorf("the keyword ad group serves, so the create is not degraded: warning %q, ad %q", res.AdWarning, res.AdID)
	}
	found := false
	for _, s := range res.Steps {
		found = found || strings.Contains(s, "subreddit ad group was not created")
	}
	if !found {
		t.Errorf("steps must say the subreddit ad group was left out: %v", res.Steps)
	}
}

// Refused interests alone leave the communities valid: the subreddit ad group is retried once with
// them and without the interests, which stays community-narrow.
func TestCreateCampaign_SplitRetriesRejectedInterestsWithTheCommunities(t *testing.T) {
	a := &variantAPI{failAdGroup: 1, failAdGroupBody: `{"error":"invalid interests: technology"}`}
	res, err := a.client(t).CreateCampaign(context.Background(), splitInput())
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	a.lock(t)
	if len(a.adGroups) != 3 {
		t.Fatalf("ad group POSTs = %d, want refused, retried subreddit, keyword", len(a.adGroups))
	}
	retry := targetingOf(t, a.adGroups[1])
	if retry["communities"] == nil || retry["interests"] != nil || retry["keywords"] != nil {
		t.Errorf("retried subreddit ad group targeting = %v, want communities, no interests or keywords", retry)
	}
	if len(res.AdGroups) != 2 || res.AdGroups[0].ID != "ag_2" || res.AdGroups[0].Targeting != AdGroupTargetingCommunities || res.AdGroups[1].ID != "ag_3" {
		t.Fatalf("AdGroups = %+v, want the retried subreddit ad group then the keyword one", res.AdGroups)
	}
	steps := strings.Join(res.Steps, "\n")
	if !strings.Contains(steps, "interests rejected by Reddit") || strings.Contains(steps, "subreddit ad group was not created") {
		t.Errorf("steps must report the refused interests and keep the subreddit ad group: %v", res.Steps)
	}
}

// Communities refused on the interests-free retry are skipped like a first refusal: the keyword
// ad group is still created, and the subreddit one is not posted a third time.
func TestCreateCampaign_SplitSkipsCommunitiesRefusedOnTheInterestsRetry(t *testing.T) {
	a := &variantAPI{
		failAdGroup:     1,
		failAdGroupBody: `{"error":"invalid interests: technology"}`,
		failAdGroupAlso: map[int]string{2: `{"error":"invalid communities: opensource"}`},
	}
	res, err := a.client(t).CreateCampaign(context.Background(), splitInput())
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	a.lock(t)
	if len(a.adGroups) != 3 || targetingOf(t, a.adGroups[2])["keywords"] == nil {
		t.Fatalf("ad group POSTs = %d, want refused, refused retry, keyword", len(a.adGroups))
	}
	if len(res.AdGroups) != 1 || res.AdGroups[0].Targeting != AdGroupTargetingKeywords || res.AdGroupID != "ag_3" {
		t.Fatalf("AdGroups = %+v, AdGroupID = %q, want only the keyword ad group", res.AdGroups, res.AdGroupID)
	}
}

// A cancellation in the second ad group keeps the ads it confirmed tied to it in the partial.
func TestCreateCampaign_SplitCancelKeepsEachAdGroupsAds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := &variantAPI{cancelOn: "/ads", cancelAt: 4, cancel: cancel}
	in := variantInput(2)
	in.Subreddits = []string{"linux"}
	in.Keywords = []string{"kubernetes"}
	res, err := a.client(t).CreateCampaign(ctx, in)
	a.lock(t)
	if err == nil || res == nil {
		t.Fatalf("res=%v err=%v, want a partial and an error", res, err)
	}
	if len(res.AdGroups) != 2 || !reflect.DeepEqual(res.AdGroups[0].AdIDs, []string{"ad_1", "ad_2"}) || !reflect.DeepEqual(res.AdGroups[1].AdIDs, []string{"ad_3"}) {
		t.Fatalf("AdGroups = %+v, want ad_1, ad_2 then ad_3", res.AdGroups)
	}
	if !reflect.DeepEqual(res.AdIDs, []string{"ad_1", "ad_2", "ad_3"}) {
		t.Errorf("AdIDs = %v", res.AdIDs)
	}
}

// A refused post leaves both ad groups without an ad, and the runbook step names both.
func TestCreateCampaign_SplitAuthoringFailureNamesEveryAdGroup(t *testing.T) {
	a := &variantAPI{failPost: 1}
	in := splitInput()
	in.PostURL = ""
	in.ImageURL = variantInput(0).ImageURL
	res, err := a.client(t).CreateCampaign(context.Background(), in)
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	found := false
	for _, s := range res.Steps {
		found = found || (strings.Contains(s, "ad groups ag_1, ag_2 were created") && strings.Contains(s, "EACH"))
	}
	if !found {
		t.Errorf("steps must name both ad groups: %v", res.Steps)
	}
	if !strings.Contains(res.AdWarning, "its ad groups were created") {
		t.Errorf("AdWarning = %q", res.AdWarning)
	}
}

// A refused keyword ad group returns the subreddit one in the partial result, so both are
// reconcilable.
func TestCreateCampaign_SplitKeywordAdGroupFailureKeepsTheFirst(t *testing.T) {
	a := &variantAPI{failAdGroup: 2, failAdGroupBody: `{"error":"bad keywords"}`}
	res, err := a.client(t).CreateCampaign(context.Background(), splitInput())
	if err == nil || !strings.Contains(err.Error(), "keyword ad group creation failed") {
		t.Fatalf("err = %v, want the keyword ad group failure", err)
	}
	if res == nil || len(res.AdGroups) != 2 || res.AdGroups[0].ID != "ag_1" || res.AdGroups[1].ID != "" || res.AdGroupID != "ag_1" {
		t.Fatalf("partial = %+v, want the subreddit ad group's id and the keyword ad group's name", res)
	}
	if !strings.HasSuffix(res.AdGroups[1].Name, "| Intent | Keywords") {
		t.Errorf("keyword ad group name = %q", res.AdGroups[1].Name)
	}
}

// Subreddits alone, or keywords alone, keep the one ad group with its single name.
func TestCreateCampaign_OneTargetingTypeKeepsOneAdGroup(t *testing.T) {
	for name, mutate := range map[string]func(*CampaignInput){
		"subreddits only": func(in *CampaignInput) { in.Keywords = nil },
		"keywords only":   func(in *CampaignInput) { in.Subreddits = nil },
	} {
		t.Run(name, func(t *testing.T) {
			a := &variantAPI{}
			in := splitInput()
			mutate(&in)
			res, err := a.client(t).CreateCampaign(context.Background(), in)
			if err != nil {
				t.Fatalf("CreateCampaign: %v", err)
			}
			a.lock(t)
			if len(a.adGroups) != 1 || !strings.HasSuffix(a.adGroups[0]["name"].(string), "| Intent | Communities + Keywords") {
				t.Fatalf("ad groups = %v, want one with the single name", a.adGroups)
			}
			if len(res.AdGroups) != 1 || res.AdGroups[0].Targeting != "" || res.AdIDs != nil || res.AdID != "ad_1" {
				t.Errorf("result = %+v", res)
			}
		})
	}
}
