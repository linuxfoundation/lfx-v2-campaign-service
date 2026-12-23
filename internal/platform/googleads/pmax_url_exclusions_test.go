// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"strings"
	"testing"
)

// C11 part 1 (#1085): Performance Max URL exclusions as negative WEBPAGE campaign criteria.

func pmaxURLExclusionInput(srvURL string) CampaignInput {
	in := demandGenInput()
	in.PerformanceMaxCreative = pmaxCreativeAt(srvURL)
	in.PerformanceMaxFinalURLExpansion = true
	return in
}

// The exclusions ride in the Step 4 campaignCriteria:mutate as negative webpage creates, before
// the asset group, and the steps count them.
func TestCreatePerformanceMaxCampaign_AttachesURLExclusions(t *testing.T) {
	criteriaH, readCriteria := capturedMutate(2, campaignCriterionName)
	h, order := pmaxNegativesCascade(t, criteriaH)
	srv := demandGenTLSServer(t, h)
	c := demandGenClient(t, srv)

	in := pmaxURLExclusionInput(srv.URL)
	in.PerformanceMaxURLExclusions = []URLExclusion{
		{URL: " /careers "},
		{URL: "https://events.example.org/about/", Match: "EQUALS"},
	}
	res, err := c.CreatePerformanceMaxCampaign(context.Background(), in)
	if err != nil {
		t.Fatalf("CreatePerformanceMaxCampaign: %v", err)
	}
	body := string(readCriteria())
	for _, want := range []string{
		`"negative":true,"webpage":{"criterionName":"LFX URL exclusion 1","conditions":[{"operand":"URL","operator":"CONTAINS","argument":"/careers"}]}`,
		`"webpage":{"criterionName":"LFX URL exclusion 2","conditions":[{"operand":"URL","operator":"EQUALS","argument":"https://events.example.org/about/"}]}`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("campaignCriteria body = %s, want %s", body, want)
		}
	}
	seq := strings.Join(order(), " ")
	if ci, gi := strings.Index(seq, "campaignCriteria:mutate"), strings.Index(seq, "googleAds:mutate"); ci < 0 || gi < 0 || ci > gi {
		t.Errorf("mutate order = %q, want the URL exclusions before the asset group", seq)
	}
	if !strings.Contains(strings.Join(res.Steps, "\n"), "2 URL exclusion(s)") {
		t.Errorf("steps = %q, want the URL exclusion count", res.Steps)
	}
}

func TestPreflight_PMaxURLExclusionRefusals(t *testing.T) {
	c := &Client{account: AccountConfig{CustomerID: "1234567890"}}
	tooMany := make([]URLExclusion, maxPerformanceMaxURLExclusions+1)
	for i := range tooMany {
		tooMany[i] = URLExclusion{URL: "/p"}
	}
	cases := map[string]struct {
		mutate func(*CampaignInput)
		want   string
	}{
		"expansion off": {func(in *CampaignInput) { in.PerformanceMaxFinalURLExpansion = false },
			"needs PerformanceMaxFinalURLExpansion on"},
		"empty url":    {func(in *CampaignInput) { in.PerformanceMaxURLExclusions = []URLExclusion{{URL: "  "}} }, "has an empty url"},
		"space in url": {func(in *CampaignInput) { in.PerformanceMaxURLExclusions = []URLExclusion{{URL: "/a b"}} }, "whitespace or a control character"},
		"equals a path": {func(in *CampaignInput) {
			in.PerformanceMaxURLExclusions = []URLExclusion{{URL: "/careers", Match: "equals"}}
		}, "needs a full http:// or https:// URL"},
		"equals another scheme": {func(in *CampaignInput) {
			in.PerformanceMaxURLExclusions = []URLExclusion{{URL: "ftp://example.org/x", Match: "equals"}}
		}, "needs a full http:// or https:// URL"},
		"unknown match": {func(in *CampaignInput) {
			in.PerformanceMaxURLExclusions = []URLExclusion{{URL: "/x", Match: "starts_with"}}
		}, `must be "contains" or "equals"`},
		"too long": {func(in *CampaignInput) {
			in.PerformanceMaxURLExclusions = []URLExclusion{{URL: "/" + strings.Repeat("a", maxURLExclusionLength)}}
		}, "characters long"},
		"too many": {func(in *CampaignInput) { in.PerformanceMaxURLExclusions = tooMany }, "at most 100"},
		"equals with a port and no host": {func(in *CampaignInput) {
			in.PerformanceMaxURLExclusions = []URLExclusion{{URL: "https://:8080/x", Match: "equals"}}
		}, "needs a full http:// or https:// URL"},
		"equals with credentials": {func(in *CampaignInput) {
			in.PerformanceMaxURLExclusions = []URLExclusion{{URL: "https://u:p@e.example.org/x", Match: "equals"}}
		}, "carries credentials"},
		"contains with credentials": {func(in *CampaignInput) {
			in.PerformanceMaxURLExclusions = []URLExclusion{{URL: "//u:p@e.example.org/x"}}
		}, "carries credentials"},
		"scheme-less credentials": {func(in *CampaignInput) {
			in.PerformanceMaxURLExclusions = []URLExclusion{{URL: "u:p@e.example.org/x"}}
		}, "carries credentials"},
		"scheme-less credentials before a nested URL": {func(in *CampaignInput) {
			in.PerformanceMaxURLExclusions = []URLExclusion{{URL: "user:pass@e.example.org/r?next=https://public.example.org/x"}}
		}, "carries credentials"},
		"credentials with a bad escape": {func(in *CampaignInput) {
			in.PerformanceMaxURLExclusions = []URLExclusion{{URL: "https://u:p@e.example.org/%zz"}}
		}, "carries credentials"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			in := pmaxURLExclusionInput("https://img.example.org")
			in.PerformanceMaxURLExclusions = []URLExclusion{{URL: "/careers"}}
			tc.mutate(&in)
			_, err := c.preflightCampaignKind(campaignKindPerformanceMax, in)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
	// A '@' in a path is not user info.
	in0 := pmaxURLExclusionInput("https://img.example.org")
	in0.PerformanceMaxURLExclusions = []URLExclusion{{URL: "/@team/page"}, {URL: "careers@2x"}, {URL: "@team"}}
	if _, err := c.preflightCampaignKind(campaignKindPerformanceMax, in0); err != nil {
		t.Errorf("path with @: %v", err)
	}
	// Exact repeats collapse; a different match on the same URL is a different exclusion.
	in := pmaxURLExclusionInput("https://img.example.org")
	in.PerformanceMaxURLExclusions = []URLExclusion{
		{URL: "/careers"}, {URL: "/careers ", Match: "Contains"},
		{URL: "https://e.example.org/careers", Match: "equals"}, {URL: "https://e.example.org/careers"},
	}
	pf, err := c.preflightCampaignKind(campaignKindPerformanceMax, in)
	if err != nil {
		t.Fatalf("preflight: %v", err)
	}
	if got := len(pf.criteria.urlExclusions); got != 3 {
		t.Errorf("planned URL exclusions = %d, want 3", got)
	}
}

// A refusal never echoes the query of the caller's URL, which can hold a token.
func TestPreflight_URLExclusionErrorsRedactTheURL(t *testing.T) {
	c := &Client{account: AccountConfig{CustomerID: "1234567890"}}
	for _, e := range []URLExclusion{
		{URL: "https://e.example.org/a b?token=s3cret"},
		{URL: "/path?token=s3cret", Match: "equals"},
		{URL: "https://e.example.org/reset/s3cret/x y"},
	} {
		in := pmaxURLExclusionInput("https://img.example.org")
		in.PerformanceMaxURLExclusions = []URLExclusion{e}
		_, err := c.preflightCampaignKind(campaignKindPerformanceMax, in)
		if err == nil || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("err = %v, want a refusal that does not carry the query", err)
		}
	}
	// An unknown match is echoed capped, never whole.
	in := pmaxURLExclusionInput("https://img.example.org")
	in.PerformanceMaxURLExclusions = []URLExclusion{{URL: "/x", Match: strings.Repeat("m", 5000)}}
	_, err := c.preflightCampaignKind(campaignKindPerformanceMax, in)
	if err == nil || len(err.Error()) > 1000 {
		t.Errorf("err is %d bytes, want the match capped", len(err.Error()))
	}
}

// Every other channel refuses the list by name, expansion or not.
func TestPreflight_URLExclusionsStayOnPMax(t *testing.T) {
	c := &Client{account: AccountConfig{CustomerID: "1234567890"}}
	for _, kind := range []string{campaignKindSearch, campaignKindDisplay, campaignKindDemandGen} {
		in := demandGenInput()
		in.PerformanceMaxURLExclusions = []URLExclusion{{URL: "/careers"}}
		_, err := c.preflightCampaignKind(kind, in)
		if err == nil || !strings.Contains(err.Error(), "PerformanceMaxURLExclusions is not supported on "+kind) {
			t.Errorf("%s: err = %v, want the channel refusal", kind, err)
		}
	}
}

// With no exclusions the Step 4 batch carries no webpage criterion, so existing creates keep
// the same payload.
func TestCreatePerformanceMaxCampaign_NoURLExclusionsSendsNoWebpage(t *testing.T) {
	criteriaH, readCriteria := capturedMutate(1, campaignCriterionName)
	h, _ := pmaxNegativesCascade(t, criteriaH)
	srv := demandGenTLSServer(t, h)
	c := demandGenClient(t, srv)
	in := pmaxURLExclusionInput(srv.URL)
	in.Languages = []string{"en"}
	if _, err := c.CreatePerformanceMaxCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreatePerformanceMaxCampaign: %v", err)
	}
	if body := string(readCriteria()); !strings.Contains(body, `"language"`) || strings.Contains(body, "webpage") {
		t.Errorf("campaignCriteria body = %s, want the language and no webpage criterion", body)
	}
}
