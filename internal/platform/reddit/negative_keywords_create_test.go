// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// Negative keywords at create (#901) ride with the keywords on the single ad group, and on its
// interests retry.
func TestCreateCampaign_NegativeKeywordsGoWithTheKeywords(t *testing.T) {
	negatives := []any{"free", "jobs"}
	for _, tc := range []struct {
		name string
		api  *variantAPI
		// wantWith are the indexes of the ad group POSTs that must carry excluded_keywords.
		wantWith []int
	}{
		{name: "keywords only: the single ad group", api: &variantAPI{}, wantWith: []int{0}},
		{name: "interests refused: the retry keeps them", api: &variantAPI{failAdGroup: 1, failAdGroupBody: `{"error":"invalid interests: technology"}`}, wantWith: []int{0, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := splitInput()
			in.Subreddits = nil
			in.NegativeKeywords = []string{"free", "jobs"}
			res, err := tc.api.client(t).CreateCampaign(context.Background(), in)
			if err != nil {
				t.Fatalf("CreateCampaign: %v", err)
			}
			tc.api.lock(t)
			for _, i := range tc.wantWith {
				if got := targetingOf(t, tc.api.adGroups[i])["excluded_keywords"]; !reflect.DeepEqual(got, negatives) {
					t.Errorf("ad group POST %d excluded_keywords = %v, want %v", i+1, got, negatives)
				}
			}
			if len(tc.api.adGroups) != len(tc.wantWith) {
				t.Errorf("ad group POSTs = %d, want %d", len(tc.api.adGroups), len(tc.wantWith))
			}
			if !strings.Contains(strings.Join(res.Steps, "\n"), "2 negative keywords") {
				t.Errorf("steps must report the negative keywords: %v", res.Steps)
			}
		})
	}
}

// Without keywords there is no keyword ad group; with subreddits the create would split and leave
// the subreddit ad group serving on the excluded terms; over Reddit's cap the ad group would be
// refused. Each is refused before any request.
func TestCreateCampaign_NegativeKeywordsRefusedBeforeAnyCall(t *testing.T) {
	over := make([]string, MaxExcludedKeywords+1)
	for i := range over {
		over[i] = "k"
	}
	for _, tc := range []struct {
		name       string
		keywords   []string
		subreddits []string
		trackers   []EventTracker
		neg        []string
		want       string
	}{
		{name: "no keywords", neg: []string{"free"}, want: "negative keywords need keywords"},
		{name: "with subreddits", keywords: []string{"kubernetes"}, subreddits: []string{"r/linux"}, neg: []string{"free"}, want: "cannot be set with subreddits"},
		{name: "over the cap", keywords: []string{"kubernetes"}, neg: over, want: "exceed Reddit's 2000"},
		// Valid trackers make the create read Reddit's tracker domains; the negatives are refused
		// before that read, so it is never sent and cannot hide the refusal (PR #906 review).
		{name: "with trackers", trackers: []EventTracker{{Type: "CLICK", URL: "https://ad.doubleclick.net/x"}}, neg: []string{"free"}, want: "negative keywords need keywords"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &variantAPI{}
			in := splitInput()
			in.Keywords, in.Subreddits, in.NegativeKeywords, in.EventTrackers = tc.keywords, tc.subreddits, tc.neg, tc.trackers
			res, err := a.client(t).CreateCampaign(context.Background(), in)
			var refusal *domain.PreflightRefusal
			if res != nil || !errors.As(err, &refusal) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("CreateCampaign = %v, %v; want a pre-call refusal containing %q", res, err, tc.want)
			}
			a.lock(t)
			if len(a.requests) != 0 {
				t.Fatalf("requests sent: %v", a.requests)
			}
		})
	}
}
