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

// Negative keywords at create (#901) ride with the keywords: on the keyword ad group of a split
// create only, on the single ad group otherwise, and on the single ad group's retry.
func TestCreateCampaign_NegativeKeywordsGoWithTheKeywords(t *testing.T) {
	negatives := []any{"free", "jobs"}
	for _, tc := range []struct {
		name       string
		subreddits []string
		api        *variantAPI
		// wantWith / wantWithout are the indexes of the ad group POSTs that must and must not
		// carry excluded_keywords.
		wantWith, wantWithout []int
	}{
		{name: "split: keyword ad group only", subreddits: []string{"linux"}, api: &variantAPI{}, wantWith: []int{1}, wantWithout: []int{0}},
		{name: "keywords only: the single ad group", api: &variantAPI{}, wantWith: []int{0}},
		{name: "interests refused: the retry keeps them", api: &variantAPI{failAdGroup: 1, failAdGroupBody: `{"error":"invalid interests: technology"}`}, wantWith: []int{0, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := splitInput()
			in.Subreddits = tc.subreddits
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
			for _, i := range tc.wantWithout {
				if got := targetingOf(t, tc.api.adGroups[i])["excluded_keywords"]; got != nil {
					t.Errorf("ad group POST %d carries excluded_keywords %v; only the keyword ad group may", i+1, got)
				}
			}
			if !strings.Contains(strings.Join(res.Steps, "\n"), "2 negative keywords") {
				t.Errorf("steps must report the negative keywords: %v", res.Steps)
			}
		})
	}
}

// Without keywords there is no keyword ad group, and over Reddit's cap the ad group would be
// refused: both are refused before any request.
func TestCreateCampaign_NegativeKeywordsRefusedBeforeAnyCall(t *testing.T) {
	over := make([]string, MaxExcludedKeywords+1)
	for i := range over {
		over[i] = "k"
	}
	for _, tc := range []struct {
		name     string
		keywords []string
		neg      []string
		want     string
	}{
		{name: "no keywords", neg: []string{"free"}, want: "negative keywords need keywords"},
		{name: "over the cap", keywords: []string{"kubernetes"}, neg: over, want: "exceed Reddit's 2000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &variantAPI{}
			in := splitInput()
			in.Keywords, in.NegativeKeywords = tc.keywords, tc.neg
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
