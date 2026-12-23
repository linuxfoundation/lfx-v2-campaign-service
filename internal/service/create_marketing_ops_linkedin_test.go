// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

func TestLinkedInMarketingOpsInputs(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config string
		want   []string
	}{
		{"empty", ``, nil},
		{"no linkedin config", `{"googleAdsConfig":{"demandGenAudience":"a"}}`, nil},
		{"no targeting or conversions", `{"linkedInConfig":{"targetingProfile":"cloud-native"}}`, nil},
		{"facets only are not gated", `{"linkedInConfig":{"targeting":{"include":[{"skills":["urn:li:skill:1"],"titles":["urn:li:title:2"]}],"exclude":{"employers":["urn:li:organization:3"]}}}}`, nil},
		{"included matched audience", `{"linkedInConfig":{"targeting":{"include":[{"skills":["urn:li:skill:1"]},{"audienceMatchingSegments":["urn:li:adSegment:9"]}]}}}`,
			[]string{"linkedInConfig.targeting.include[1].audienceMatchingSegments"}},
		{"included retargeting", `{"linkedInConfig":{"targeting":{"include":[{"dynamicSegments":["urn:li:adSegment:9"]}]}}}`,
			[]string{"linkedInConfig.targeting.include[0].dynamicSegments"}},
		{"excluded segments", `{"linkedInConfig":{"targeting":{"include":[{"skills":["urn:li:skill:1"]}],"exclude":{"audienceMatchingSegments":["urn:li:adSegment:9"],"dynamicSegments":["x"]}}}}`,
			[]string{"linkedInConfig.targeting.exclude.audienceMatchingSegments", "linkedInConfig.targeting.exclude.dynamicSegments"}},
		{"a blank segment counts", `{"linkedInConfig":{"targeting":{"include":[{"dynamicSegments":[""]}]}}}`,
			[]string{"linkedInConfig.targeting.include[0].dynamicSegments"}},
		{"empty segment lists do not count", `{"linkedInConfig":{"targeting":{"include":[{"dynamicSegments":[]}],"exclude":{"audienceMatchingSegments":[]}}}}`, nil},
		// encoding/json matches struct field names case-insensitively, as the dispatcher's decode does.
		{"case variant targeting key", `{"linkedInConfig":{"Targeting":{"Include":[{"dynamicSegments":["urn:li:adSegment:9"]}]}}}`,
			[]string{"linkedInConfig.targeting.include[0].dynamicSegments"}},
		{"envelope key is exact", `{"LinkedInConfig":{"targeting":{"include":[{"dynamicSegments":["urn:li:adSegment:9"]}]}}}`, nil},
		{"segments around a type error", `{"linkedInConfig":{"budgetUsd":"x","targeting":{"include":[{"dynamicSegments":["urn:li:adSegment:9"]}]}}}`,
			[]string{"linkedInConfig.targeting.include[0].dynamicSegments"}},
		{"conversions", `{"linkedInConfig":{"conversions":["104012"]}}`, []string{"linkedInConfig.conversions"}},
		{"a blank conversion counts", `{"linkedInConfig":{"conversions":[""]}}`, []string{"linkedInConfig.conversions"}},
		{"an empty conversions list does not count", `{"linkedInConfig":{"conversions":[]}}`, nil},
		{"case variant conversions key", `{"linkedInConfig":{"Conversions":["1"]}}`, []string{"linkedInConfig.conversions"}},
		{"conversions around a type error", `{"linkedInConfig":{"budgetUsd":"x","conversions":["1"]}}`, []string{"linkedInConfig.conversions"}},
		{"conversions and segments are both named", `{"linkedInConfig":{"conversions":["1"],"targeting":{"include":[{"dynamicSegments":["urn:li:adSegment:9"]}]}}}`,
			[]string{"linkedInConfig.conversions", "linkedInConfig.targeting.include[0].dynamicSegments"}},
		// #664: a Lead Gen Form is an ad account resource too.
		{"lead gen form", `{"linkedInConfig":{"objective":"lead_generation","leadGenForm":"42"}}`, []string{"linkedInConfig.leadGenForm"}},
		{"a blank lead gen form does not count", `{"linkedInConfig":{"leadGenForm":" "}}`, nil},
		{"chosen campaign group", `{"linkedInConfig":{"campaignGroupId":"555"}}`, []string{"linkedInConfig.campaignGroupId"}},
		{"a mistyped campaign group still counts", `{"linkedInConfig":{"campaignGroupId":555}}`, []string{"linkedInConfig.campaignGroupId"}},
		{"a null or empty campaign group does not count", `{"linkedInConfig":{"campaignGroupId":null}}`, nil},
		{"an empty campaign group does not count", `{"linkedInConfig":{"campaignGroupId":""}}`, nil},
		// Every occurrence counts, whatever its case or order (#1066 review): a decoder keeps the
		// string and drops the null, so the null cannot hide it.
		{"a later null spelling does not hide it", `{"linkedInConfig":{"campaignGroupId":"555","campaigngroupid":null}}`, []string{"linkedInConfig.campaignGroupId"}},
		{"an earlier empty spelling does not hide it", `{"linkedInConfig":{"CAMPAIGNGROUPID":"","campaignGroupId":"555"}}`, []string{"linkedInConfig.campaignGroupId"}},
		{"an exact duplicate null does not hide it", `{"linkedInConfig":{"campaignGroupId":"555","campaignGroupId":null}}`, []string{"linkedInConfig.campaignGroupId"}},
		{"malformed envelope", `{`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := LinkedInMarketingOpsInputs(json.RawMessage(tc.config)); !slices.Equal(got, tc.want) {
				t.Fatalf("LinkedInMarketingOpsInputs(%s) = %q, want %q", tc.config, got, tc.want)
			}
		})
	}
}

// TestBriefService_CreateCampaigns_LinkedInSegmentsNeedMarketingOps drives the #552 gate through
// CreateCampaigns: an ad segment in linkedInConfig.targeting needs global_marketing_ops, facets
// alone do not, and a request carrying both Google and LinkedIn gated inputs is checked once and
// names both.
func TestBriefService_CreateCampaigns_LinkedInSegmentsNeedMarketingOps(t *testing.T) {
	segments := map[string]any{"linkedInConfig": map[string]any{"targeting": map[string]any{
		"include": []any{map[string]any{"dynamicSegments": []any{"urn:li:adSegment:9"}}}}}}
	facets := map[string]any{"linkedInConfig": map[string]any{"targeting": map[string]any{
		"include": []any{map[string]any{"skills": []any{"urn:li:skill:9"}}}}}}
	both := map[string]any{
		"googleAdsConfig": map[string]any{"channel": "search", "conversionActions": []any{"customers/1/conversionActions/2"}},
		"linkedInConfig": map[string]any{"targeting": map[string]any{
			"include": []any{map[string]any{"skills": []any{"urn:li:skill:9"}}},
			"exclude": map[string]any{"audienceMatchingSegments": []any{"urn:li:adSegment:9"}}}},
	}
	for _, tc := range []struct {
		name      string
		platforms []string
		config    map[string]any
		checker   *fakeMarketingOps
		wantErr   string
		wantCalls int
		wantMsg   string
	}{
		{"marketing ops may", []string{"linkedin-ads"}, segments, &fakeMarketingOps{allow: true}, "", 1, ""},
		{"an executive director may not", []string{"linkedin-ads"}, segments, &fakeMarketingOps{}, "403", 1,
			linkedInMarketingOpsForbiddenMessage([]string{"linkedInConfig.targeting.include[0].dynamicSegments"})},
		{"facets alone are not checked", []string{"linkedin-ads"}, facets, &fakeMarketingOps{}, "", 0, ""},
		{"another platform is not checked", []string{"reddit-ads"}, segments, &fakeMarketingOps{}, "", 0, ""},
		{"a failed check is unavailable", []string{"linkedin-ads"}, segments, &fakeMarketingOps{allow: true, err: errors.New("nats: timeout")}, "503", 1, ""},
		{"both platforms, one check, both named", []string{"google-ads", "linkedin-ads"}, both, &fakeMarketingOps{}, "403", 1,
			marketingOpsForbiddenMessage([]string{"conversionActions"}) + "; " +
				linkedInMarketingOpsForbiddenMessage([]string{"linkedInConfig.targeting.exclude.audienceMatchingSegments"})},
		{"google only keeps its message", []string{"google-ads"}, both, &fakeMarketingOps{}, "403", 1,
			marketingOpsForbiddenMessage([]string{"conversionActions"})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, jobs, _ := approvedPaidBriefService(t)
			s.SetMarketingOpsChecker(tc.checker)
			_, err := s.CreateCampaigns(ctxWithActor(testActor), &briefs.CreateCampaignsPayload{
				ProjectID: "cncf", BriefID: "b1",
				Input: &briefs.CampaignCreateInput{Platforms: tc.platforms, Config: tc.config},
			})
			switch tc.wantErr {
			case "":
				if err != nil {
					t.Fatalf("CreateCampaigns = %v, want accepted", err)
				}
			case "403":
				var forbidden *briefs.ForbiddenError
				if !errors.As(err, &forbidden) || forbidden.Message != tc.wantMsg {
					t.Fatalf("CreateCampaigns = %T (%v), want a 403 %q", err, err, tc.wantMsg)
				}
			case "503":
				var unavailable *briefs.ConnServiceUnavailableError
				if !errors.As(err, &unavailable) || !strings.Contains(unavailable.Message, "linkedInConfig") {
					t.Fatalf("CreateCampaigns = %T (%v), want a 503 naming linkedInConfig", err, err)
				}
			}
			if tc.wantErr != "" && len(jobs.jobs) != 0 {
				t.Fatalf("%d job(s) created for a refused request", len(jobs.jobs))
			}
			if got := len(tc.checker.calls); got != tc.wantCalls {
				t.Fatalf("checker called %d time(s), want %d", got, tc.wantCalls)
			}
		})
	}
}

// TestBriefService_CreateCampaigns_LinkedInConversionsNeedMarketingOps drives the #552 gate through
// CreateCampaigns: linkedInConfig.conversions needs global_marketing_ops, and a request carrying
// both Google and LinkedIn gated inputs is checked once and names both.
func TestBriefService_CreateCampaigns_LinkedInConversionsNeedMarketingOps(t *testing.T) {
	conv := map[string]any{"linkedInConfig": map[string]any{"conversions": []any{"104012"}}}
	noConv := map[string]any{"linkedInConfig": map[string]any{"targetingProfile": "cloud-native"}}
	both := map[string]any{
		"googleAdsConfig": map[string]any{"channel": "search", "conversionActions": []any{"customers/1/conversionActions/2"}},
		"linkedInConfig":  map[string]any{"conversions": []any{"104012"}},
	}
	for _, tc := range []struct {
		name      string
		platforms []string
		config    map[string]any
		checker   *fakeMarketingOps
		wantErr   string
		wantCalls int
		wantMsg   string
	}{
		{"marketing ops may", []string{"linkedin-ads"}, conv, &fakeMarketingOps{allow: true}, "", 1, ""},
		{"an executive director may not", []string{"linkedin-ads"}, conv, &fakeMarketingOps{}, "403", 1,
			linkedInMarketingOpsForbiddenMessage([]string{"linkedInConfig.conversions"})},
		{"no conversions is not checked", []string{"linkedin-ads"}, noConv, &fakeMarketingOps{}, "", 0, ""},
		{"another platform is not checked", []string{"reddit-ads"}, conv, &fakeMarketingOps{}, "", 0, ""},
		{"a failed check is unavailable", []string{"linkedin-ads"}, conv, &fakeMarketingOps{allow: true, err: errors.New("nats: timeout")}, "503", 1, ""},
		{"both platforms, one check, both named", []string{"google-ads", "linkedin-ads"}, both, &fakeMarketingOps{}, "403", 1,
			marketingOpsForbiddenMessage([]string{"conversionActions"}) + "; " +
				linkedInMarketingOpsForbiddenMessage([]string{"linkedInConfig.conversions"})},
		{"google only keeps its message", []string{"google-ads"}, both, &fakeMarketingOps{}, "403", 1,
			marketingOpsForbiddenMessage([]string{"conversionActions"})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, jobs, _ := approvedPaidBriefService(t)
			s.SetMarketingOpsChecker(tc.checker)
			_, err := s.CreateCampaigns(ctxWithActor(testActor), &briefs.CreateCampaignsPayload{
				ProjectID: "cncf", BriefID: "b1",
				Input: &briefs.CampaignCreateInput{Platforms: tc.platforms, Config: tc.config},
			})
			switch tc.wantErr {
			case "":
				if err != nil {
					t.Fatalf("CreateCampaigns = %v, want accepted", err)
				}
			case "403":
				var forbidden *briefs.ForbiddenError
				if !errors.As(err, &forbidden) || forbidden.Message != tc.wantMsg {
					t.Fatalf("CreateCampaigns = %T (%v), want a 403 %q", err, err, tc.wantMsg)
				}
			case "503":
				var unavailable *briefs.ConnServiceUnavailableError
				if !errors.As(err, &unavailable) || !strings.Contains(unavailable.Message, "linkedInConfig") {
					t.Fatalf("CreateCampaigns = %T (%v), want a 503 naming linkedInConfig", err, err)
				}
			}
			if tc.wantErr != "" && len(jobs.jobs) != 0 {
				t.Fatalf("%d job(s) created for a refused request", len(jobs.jobs))
			}
			if got := len(tc.checker.calls); got != tc.wantCalls {
				t.Fatalf("checker called %d time(s), want %d", got, tc.wantCalls)
			}
		})
	}
}

// TestBriefService_CreateCampaigns_ChosenCampaignGroupNeedsMarketingOps (#1066 review): through
// CreateCampaigns, a second spelling of campaignGroupId holding null does not hide the first from
// the role check; an executive director's create is a 403 with no job.
func TestBriefService_CreateCampaigns_ChosenCampaignGroupNeedsMarketingOps(t *testing.T) {
	for name, cfg := range map[string]map[string]any{
		"one spelling":            {"campaignGroupId": "555"},
		"a null second spelling":  {"campaignGroupId": "555", "campaigngroupid": nil},
		"an empty first spelling": {"CampaignGroupId": "", "campaignGroupId": "555"},
	} {
		t.Run(name, func(t *testing.T) {
			s, jobs, _ := approvedPaidBriefService(t)
			checker := &fakeMarketingOps{}
			s.SetMarketingOpsChecker(checker)
			_, err := s.CreateCampaigns(ctxWithActor(testActor), &briefs.CreateCampaignsPayload{
				ProjectID: "cncf", BriefID: "b1",
				Input: &briefs.CampaignCreateInput{Platforms: []string{"linkedin-ads"}, Config: map[string]any{"linkedInConfig": cfg}},
			})
			var forbidden *briefs.ForbiddenError
			if want := linkedInMarketingOpsForbiddenMessage([]string{"linkedInConfig.campaignGroupId"}); !errors.As(err, &forbidden) || forbidden.Message != want {
				t.Fatalf("CreateCampaigns = %T (%v), want a 403 %q", err, err, want)
			}
			if len(jobs.jobs) != 0 || len(checker.calls) != 1 {
				t.Fatalf("jobs = %d, checks = %d; want 0 and 1", len(jobs.jobs), len(checker.calls))
			}
		})
	}
}

// TestLinkedInMarketingOpsInputs_AdAccountID (#581): while account selection is on, any
// adAccountId is ops-only, because it can name another foundation's granted account. While the
// flag is off only the connection's own account is accepted, so nothing is gated.
func TestLinkedInMarketingOpsInputs_AdAccountID(t *testing.T) {
	cfg := json.RawMessage(`{"linkedInConfig":{"adAccountId":"500928401"}}`)
	t.Setenv(constants.EnvLinkedInAdsAccountSelectionEnabled, "")
	if got := LinkedInMarketingOpsInputs(cfg); len(got) != 0 {
		t.Fatalf("flag off gated %v", got)
	}
	t.Setenv(constants.EnvLinkedInAdsAccountSelectionEnabled, "true")
	if got := LinkedInMarketingOpsInputs(cfg); len(got) != 1 || got[0] != "linkedInConfig.adAccountId" {
		t.Fatalf("flag on gated %v, want linkedInConfig.adAccountId", got)
	}
	if got := LinkedInMarketingOpsInputs(json.RawMessage(`{"linkedInConfig":{"adAccountId":"  "}}`)); len(got) != 0 {
		t.Fatalf("a blank adAccountId was gated: %v", got)
	}
}

// TestLinkedInPickerContextCarriesTheAccount: the pickers' optional account_id reaches the
// dispatcher through the context (#581); omitted, nothing is set.
func TestLinkedInPickerContextCarriesTheAccount(t *testing.T) {
	acct := "500928401"
	if got := model.PickerAccount(linkedInPickerContext(context.Background(), &acct)); got != acct {
		t.Fatalf("picker account = %q, want %q", got, acct)
	}
	if got := model.PickerAccount(linkedInPickerContext(context.Background(), nil)); got != "" {
		t.Fatalf("omitted account_id set %q", got)
	}
}
