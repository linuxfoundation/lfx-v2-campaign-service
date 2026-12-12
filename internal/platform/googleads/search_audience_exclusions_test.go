// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// #762: Search user lists excluded at the campaign level.

// The lists are negative campaign criteria (deduped, trimmed) in their own mutate, and the ids
// and a step are reported.
func TestCreateCampaign_SearchExcludedAudienceSegmentsExactPayload(t *testing.T) {
	s := &campaignAudienceServer{}
	in := sampleInput()
	in.ExcludedAudienceSegments = []string{testUserList1, " " + testUserList2 + " ", testUserList1}
	res, err := s.client(t).CreateCampaign(context.Background(), in)
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	if len(s.criteria) != 1 {
		t.Fatalf("got %d campaignCriteria mutates, want 1: %v", len(s.criteria), s.criteria)
	}
	op := func(ul string) string {
		return `{"create":{"campaign":"customers/1234567890/campaigns/222","negative":true,"userList":{"userList":"` + ul + `"}}}`
	}
	want := `{"operations":[` + op(testUserList1) + `,` + op(testUserList2) + `]}`
	if s.criteria[0] != want {
		t.Errorf("criteria mutate =\n%s\nwant\n%s", s.criteria[0], want)
	}
	if got := strings.Join(res.ExcludedAudienceCriteriaIDs, ","); got != "700,701" {
		t.Errorf("ExcludedAudienceCriteriaIDs = %q, want 700,701", got)
	}
	if !containsStep(res.Steps, "Audience exclusions applied: 2 campaign negative user list criteria") {
		t.Errorf("steps = %v, want the exclusions counted", res.Steps)
	}
	if len(s.campaigns) != 1 || strings.Contains(s.campaigns[0], "targetingSetting") {
		t.Errorf("campaign create = %v, want no targetingSetting: an exclusion needs none", s.campaigns)
	}
}

// Observed and excluded lists go in two mutates, observed first.
func TestCreateCampaign_SearchObservesThenExcludes(t *testing.T) {
	s := &campaignAudienceServer{}
	in := sampleInput()
	in.CampaignAudienceSegments = []string{testUserList1}
	in.ExcludedAudienceSegments = []string{testUserList2}
	if _, err := s.client(t).CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	if len(s.criteria) != 2 || strings.Contains(s.criteria[0], `"negative"`) || !strings.Contains(s.criteria[1], `"negative":true`) {
		t.Errorf("criteria mutates = %v, want the observed list, then the excluded one", s.criteria)
	}
}

// A definite refusal is a partial result: the campaign is recorded, no ad group is built on
// top, and the error says the exclusions are missing. An ambiguous one is UNCONFIRMED.
func TestCreateCampaign_SearchExcludedAudienceSegmentsFailures(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   string
	}{
		{http.StatusBadRequest, "campaign audience exclusions failed (campaign 222 created; it has NO audience exclusions"},
		{http.StatusInternalServerError, "campaign audience exclusions UNCONFIRMED (campaign 222"},
	} {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			s := &campaignAudienceServer{critStatus: tc.status}
			in := sampleInput()
			in.ExcludedAudienceSegments = []string{testUserList1}
			res, err := s.client(t).CreateCampaign(context.Background(), in)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one containing %q", err, tc.want)
			}
			if res == nil || res.CampaignID != "222" {
				t.Fatalf("res = %+v, want the campaign recorded", res)
			}
			if len(res.ExcludedAudienceCriteriaIDs) != 0 {
				t.Errorf("ids = %v, want none recorded", res.ExcludedAudienceCriteriaIDs)
			}
			if len(s.groups) != 0 {
				t.Errorf("ad groups = %v, want none built after the failure", s.groups)
			}
		})
	}
}

func TestValidateCampaignInputKind_SearchExcludedAudienceSegments(t *testing.T) {
	cases := []struct {
		name    string
		kind    string
		edit    func(*CampaignInput)
		wantErr string
	}{
		{"search accepts", CampaignKindSearch, func(in *CampaignInput) { in.ExcludedAudienceSegments = []string{testUserList1} }, ""},
		{"another customer", CampaignKindSearch, func(in *CampaignInput) {
			in.ExcludedAudienceSegments = []string{"customers/999/userLists/1"}
		}, `"999"`},
		{"custom audience", CampaignKindSearch, func(in *CampaignInput) {
			in.ExcludedAudienceSegments = []string{"customers/1234567890/customAudiences/776852670"}
		}, "is not a user list"},
		{"observed by the campaign", CampaignKindSearch, func(in *CampaignInput) {
			in.CampaignAudienceSegments = []string{testUserList1}
			in.ExcludedAudienceSegments = []string{" " + testUserList1}
		}, "the campaign observes it and the campaign excludes it"},
		{"observed by the ad group", CampaignKindSearch, func(in *CampaignInput) {
			in.AudienceSegments = []string{testUserList1}
			in.ExcludedAudienceSegments = []string{testUserList1}
		}, "the ad group observes it and the campaign excludes it"},
		{"observed by an ad group entry", CampaignKindSearch, func(in *CampaignInput) {
			in.AdGroups = []AdGroupSpec{{Name: "A"}, {Name: "B", AudienceSegments: []string{testUserList1}}}
			in.ExcludedAudienceSegments = []string{testUserList1}
		}, "an ad group observes it and the campaign excludes it"},
		{"demand gen", CampaignKindDemandGen, func(in *CampaignInput) { in.ExcludedAudienceSegments = []string{testUserList1} }, "only on the Display and Search cascades"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := sampleInput()
			if tc.kind != CampaignKindSearch {
				in = demandGenInput()
			}
			tc.edit(&in)
			err := NewClient(testCreds(), testAccount()).ValidateCampaignInputKind(tc.kind, in)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Errorf("unexpected refusal %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Errorf("err = %v, want one containing %q", err, tc.wantErr)
			}
		})
	}
}
