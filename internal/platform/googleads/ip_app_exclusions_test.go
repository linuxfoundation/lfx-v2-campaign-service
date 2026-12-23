// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// C14 (#1100): IP and mobile app category exclusions as negative campaign criteria.

// On Display both ride the Step 4 campaignCriteria:mutate, as negatives, in canonical form.
func TestCreateDisplayCampaign_IPAndAppCategoryExclusions(t *testing.T) {
	rig, c, base := newDisplayRig(t, displayImages(t), nil)
	in := displayInput(base)
	in.ExcludedIPAddresses = []string{" 203.0.113.7 ", "2001:DB8::/48", "203.0.113.7"}
	in.ExcludedMobileAppCategories = []string{"60008", "mobileAppCategoryConstants/60013"}
	res, err := c.CreateDisplayCampaign(context.Background(), in)
	if err != nil {
		t.Fatalf("CreateDisplayCampaign: %v", err)
	}
	got := rig.sent("campaignCriteria:mutate")
	if len(got) != 1 {
		t.Fatalf("campaign criteria mutates = %v, want 1", got)
	}
	sameJSON(t, got[0], `{"operations":[`+
		`{"create":{"campaign":"customers/1234567890/campaigns/222","negative":true,"ipBlock":{"ipAddress":"203.0.113.7"}}},`+
		`{"create":{"campaign":"customers/1234567890/campaigns/222","negative":true,"ipBlock":{"ipAddress":"2001:db8::/48"}}},`+
		`{"create":{"campaign":"customers/1234567890/campaigns/222","negative":true,"mobileAppCategory":{"mobileAppCategoryConstant":"mobileAppCategoryConstants/60008"}}},`+
		`{"create":{"campaign":"customers/1234567890/campaigns/222","negative":true,"mobileAppCategory":{"mobileAppCategoryConstant":"mobileAppCategoryConstants/60013"}}}]}`)
	steps := strings.Join(res.Steps, "\n")
	if !strings.Contains(steps, "2 IP exclusion(s)") || !strings.Contains(steps, "2 app category exclusion(s)") {
		t.Errorf("steps = %q, want both exclusions counted", res.Steps)
	}
}

// On Performance Max the IP exclusions go in the Step 4 batch, before the asset group.
func TestCreatePerformanceMaxCampaign_IPExclusions(t *testing.T) {
	criteriaH, readCriteria := capturedMutate(1, campaignCriterionName)
	h, order := pmaxNegativesCascade(t, criteriaH)
	srv := demandGenTLSServer(t, h)
	c := demandGenClient(t, srv)

	in := demandGenInput()
	in.PerformanceMaxCreative = pmaxCreativeAt(srv.URL)
	in.ExcludedIPAddresses = []string{"198.51.100.0/24"}
	if _, err := c.CreatePerformanceMaxCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreatePerformanceMaxCampaign: %v", err)
	}
	if body := string(readCriteria()); !strings.Contains(body, `"negative":true,"ipBlock":{"ipAddress":"198.51.100.0/24"}`) {
		t.Errorf("campaignCriteria body = %s, want the negative ipBlock", body)
	}
	seq := strings.Join(order(), " ")
	if ci, gi := strings.Index(seq, "campaignCriteria:mutate"), strings.Index(seq, "googleAds:mutate"); ci < 0 || gi < 0 || ci > gi {
		t.Errorf("mutate order = %q, want the IP exclusions before the asset group", seq)
	}
}

func TestValidateIPExclusions(t *testing.T) {
	for _, kind := range []string{campaignKindSearch, campaignKindDisplay, campaignKindPerformanceMax} {
		got, err := validateIPExclusions(kind, []string{"203.0.113.7", "2001:db8::1", "203.0.113.0/24"})
		if err != nil || len(got) != 3 {
			t.Errorf("%s: got %v, %v; want all three", kind, got, err)
		}
	}
	tooMany := make([]string, maxIPExclusions+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("10.%d.%d.1", i/256, i%256)
	}
	for name, tc := range map[string]struct {
		kind string
		in   []string
		want string
	}{
		"demand gen":     {campaignKindDemandGen, []string{"203.0.113.7"}, "not supported on"},
		"video":          {campaignKindVideo, []string{"203.0.113.7"}, "not supported on"},
		"hostname":       {campaignKindSearch, []string{"example.org"}, "is not an IP address or CIDR range"},
		"wildcard":       {campaignKindSearch, []string{"203.0.113.*"}, "is not an IP address or CIDR range"},
		"bad prefix":     {campaignKindSearch, []string{"203.0.113.0/33"}, "is not an IP address or CIDR range"},
		"host bits set":  {campaignKindSearch, []string{"203.0.113.7/24"}, "has host bits set; give the range's network address (203.0.113.0/24)"},
		"zone":           {campaignKindSearch, []string{"fe80::1%eth0"}, "is not an IP address or CIDR range"},
		"every v4":       {campaignKindSearch, []string{"0.0.0.0/0"}, "would exclude every address"},
		"every v6":       {campaignKindDisplay, []string{"::/0"}, "would exclude every address"},
		"empty":          {campaignKindSearch, []string{" "}, "is not an IP address or CIDR range"},
		"over the limit": {campaignKindSearch, tooMany, "at most 500 IP exclusions"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := validateIPExclusions(tc.kind, tc.in); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestValidateAppCategoryExclusions(t *testing.T) {
	got, err := validateAppCategoryExclusions(campaignKindDisplay, []string{"60008", " 60008 ", "mobileAppCategoryConstants/60013"})
	if err != nil || len(got) != 2 {
		t.Fatalf("got %v, %v; want two after the repeat collapses", got, err)
	}
	for _, kind := range []string{campaignKindSearch, campaignKindPerformanceMax, campaignKindDemandGen, campaignKindVideo} {
		if _, err := validateAppCategoryExclusions(kind, []string{"60008"}); err == nil || !strings.Contains(err.Error(), "not supported on "+kind) {
			t.Errorf("%s: err = %v, want the refusal naming it", kind, err)
		}
	}
	for _, bad := range []string{"", "games", "-1", "60008/x", "mobileAppCategoryConstants/",
		// Not the canonical spelling of a positive int64: refused before the budget, not upstream.
		"0", "060008", "mobileAppCategoryConstants/060008", "99999999999999999999"} {
		if _, err := validateAppCategoryExclusions(campaignKindDisplay, []string{bad}); err == nil || !strings.Contains(err.Error(), "must be the canonical spelling of a positive mobile app category constant id") {
			t.Errorf("%q: err = %v, want the numeric-id refusal", bad, err)
		}
	}
}

// Refused through the whole preflight, before any request.
func TestPreflight_IPExclusionsRefusedOnDemandGen(t *testing.T) {
	c := &Client{account: AccountConfig{CustomerID: "1234567890"}}
	in := demandGenInput()
	in.ExcludedIPAddresses = []string{"203.0.113.7"}
	if err := c.ValidateCampaignInputKind(campaignKindDemandGen, in); err == nil || !strings.Contains(err.Error(), "excludedIpAddresses are not supported on") {
		t.Fatalf("err = %v, want the Demand Gen refusal", err)
	}
}

// ipResumeInput is the Display resume brief with C14 exclusions.
func ipResumeInput(base string) CampaignInput {
	in := resumeInput(base)
	in.ExcludedIPAddresses = []string{"203.0.113.7"}
	in.ExcludedMobileAppCategories = []string{"60008"}
	return in
}

// The Display resume reads the C14 criteria back and matches them against what the create
// writes; one missing from the account refuses the resume.
func TestCreateDisplayCampaign_ResumeMatchesIPAndAppCategoryExclusions(t *testing.T) {
	acct := stuckAccount(t, ipResumeInput)
	s, c, base := newResumeServer(t, acct, displayImages(t))
	res, err := c.CreateDisplayCampaign(context.Background(), ipResumeInput(base))
	if err != nil {
		t.Fatalf("resume: %v (steps %q)", err, res.Steps)
	}
	if !s.searched("campaign_criterion.ip_block.ip_address") || !s.searched("mobile_app_category_constant") {
		t.Error("the criteria read must select the IP and app category fields")
	}

	for _, drop := range []string{"IP_BLOCK", "MOBILE_APP_CATEGORY"} {
		t.Run("missing "+drop, func(t *testing.T) {
			acct := stuckAccount(t, ipResumeInput)
			kept := acct.campaignCriteria[:0]
			for _, cr := range acct.campaignCriteria {
				if cr.typ != drop {
					kept = append(kept, cr)
				}
			}
			acct.campaignCriteria = kept
			s, c, base := newResumeServer(t, acct, displayImages(t))
			res, err := c.CreateDisplayCampaign(context.Background(), ipResumeInput(base))
			assertResumeRefused(t, res, err, s, "")
		})
	}
}

// A brief without C14 exclusions sends the criteria read it always has.
func TestCreateDisplayCampaign_ResumeWithoutIPExclusionsReadsNoC14Fields(t *testing.T) {
	acct := stuckAccount(t, resumeInput)
	s, c, base := newResumeServer(t, acct, displayImages(t))
	if _, err := c.CreateDisplayCampaign(context.Background(), resumeInput(base)); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if s.searched("ip_block") || s.searched("mobile_app_category") {
		t.Error("a brief without C14 exclusions must not select their fields")
	}
}
