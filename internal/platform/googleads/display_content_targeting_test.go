// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// C25 (#1088): Display placement, topic and keyword targeting at create, behind
// GOOGLE_ADS_DISPLAY_CONTENT_TARGETING_ENABLED (CampaignInput.DisplayContentTargeting).

func contentTargetingInput(base string) CampaignInput {
	in := displayInput(base)
	in.DisplayContentTargeting = true
	in.DisplayPlacements = []string{"Kubernetes.io", "kubernetes.io", "cncf.io"}
	in.DisplayTopics = []string{"topicConstants/5"}
	in.DisplayKeywords = []string{"cloud native", "Cloud Native", "kubernetes"}
	return in
}

// One adGroupCriteria:mutate carries every content criterion, de-duplicated, each a positive
// ENABLED criterion on the ad group, keywords BROAD; the ad group restricts on each dimension.
func TestCreateDisplayCampaign_ContentTargetingOnTheWire(t *testing.T) {
	rig, c, base := newDisplayRig(t, displayImages(t), nil)
	res, err := c.CreateDisplayCampaign(context.Background(), contentTargetingInput(base))
	if err != nil {
		t.Fatalf("CreateDisplayCampaign: %v", err)
	}
	crit := rig.sent("adGroupCriteria:mutate")
	if len(crit) != 1 {
		t.Fatalf("adGroupCriteria:mutate calls = %d, want 1 (the content criteria alone)", len(crit))
	}
	for _, want := range []string{
		`{"adGroup":"customers/1234567890/adGroups/333","status":"ENABLED","placement":{"url":"kubernetes.io"}}`,
		`{"adGroup":"customers/1234567890/adGroups/333","status":"ENABLED","placement":{"url":"cncf.io"}}`,
		`{"adGroup":"customers/1234567890/adGroups/333","status":"ENABLED","topic":{"topicConstant":"topicConstants/5"}}`,
		`{"adGroup":"customers/1234567890/adGroups/333","status":"ENABLED","keyword":{"text":"cloud native","matchType":"BROAD"}}`,
		`{"adGroup":"customers/1234567890/adGroups/333","status":"ENABLED","keyword":{"text":"kubernetes","matchType":"BROAD"}}`,
	} {
		if !strings.Contains(crit[0], want) {
			t.Errorf("criteria mutate lacks %s: %s", want, crit[0])
		}
	}
	if n := strings.Count(crit[0], `"create"`); n != 5 {
		t.Errorf("criteria mutate has %d operations, want 5 after de-duplication: %s", n, crit[0])
	}
	if !slices.Equal(res.ContentCriteriaIDs, []string{"800", "801", "802", "803", "804"}) {
		t.Errorf("ContentCriteriaIDs = %v", res.ContentCriteriaIDs)
	}
	group := rig.sent("adGroups:mutate")[0]
	for _, want := range []string{`{"targetingDimension":"PLACEMENT","bidOnly":false}`, `{"targetingDimension":"TOPIC","bidOnly":false}`, `{"targetingDimension":"KEYWORD","bidOnly":false}`, `{"targetingDimension":"AGE_RANGE","bidOnly":true}`} {
		if !strings.Contains(group, want) {
			t.Errorf("ad group create lacks %s: %s", want, group)
		}
	}
	if strings.Contains(group, `"AUDIENCE"`) {
		t.Errorf("an ad group without audiences must carry no AUDIENCE restriction: %s", group)
	}
	if !slices.ContainsFunc(res.Steps, func(s string) bool {
		return strings.HasPrefix(s, "Content targeting applied: 5 ad group criteria (2 placement(s); 1 topic(s); 2 keyword(s))")
	}) {
		t.Errorf("steps = %q", res.Steps)
	}
}

// Only the kinds present restrict: placements alone add PLACEMENT and nothing else, next to
// AUDIENCE when the group also has audiences.
func TestDisplayAdGroupTargetingSetting_OnlyPresentKinds(t *testing.T) {
	got := displayAdGroupTargetingSetting(displayTargetingPlan{
		placements: []string{"cncf.io"}, userLists: []string{"customers/1/userLists/2"},
	})
	var dims []string
	for _, r := range got.TargetRestrictions {
		if !r.BidOnly {
			dims = append(dims, r.TargetingDimension)
		}
	}
	if !slices.Equal(dims, []string{"AUDIENCE", "PLACEMENT"}) {
		t.Errorf("targeting dimensions = %v, want AUDIENCE and PLACEMENT", dims)
	}
}

// Without the fields nothing new is sent: no content mutate and no targetingSetting.
func TestCreateDisplayCampaign_NoContentTargetingSendsNothingNew(t *testing.T) {
	rig, c, base := newDisplayRig(t, displayImages(t), nil)
	in := displayInput(base)
	in.DisplayContentTargeting = true
	if _, err := c.CreateDisplayCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateDisplayCampaign: %v", err)
	}
	if n := len(rig.sent("adGroupCriteria:mutate")); n != 0 {
		t.Errorf("adGroupCriteria:mutate calls = %d, want 0", n)
	}
	if g := rig.sent("adGroups:mutate")[0]; strings.Contains(g, "targetingSetting") {
		t.Errorf("ad group create carries a targetingSetting: %s", g)
	}
}

// Every refusal lands in the pure preflight, before the budget.
func TestPreflight_DisplayContentTargetingRefusals(t *testing.T) {
	c := &Client{account: AccountConfig{CustomerID: "1234567890"}}
	for _, tc := range []struct {
		name string
		kind string
		edit func(*CampaignInput)
		want string
	}{
		{"flag off", CampaignKindDisplay, func(in *CampaignInput) { in.DisplayContentTargeting = false },
			"DisplayPlacements are not enabled on this deployment"},
		{"off Display", CampaignKindSearch, func(in *CampaignInput) {
			in.DisplayPlacements, in.DisplayKeywords = nil, nil
		}, "DisplayTopics are not supported on Search Campaign"},
		{"off Display, flag off", CampaignKindSearch, func(in *CampaignInput) {
			in.DisplayContentTargeting, in.DisplayPlacements, in.DisplayTopics = false, nil, nil
		}, "DisplayKeywords are not supported on Search Campaign"},
		{"beside DisplayAdGroups", CampaignKindDisplay, func(in *CampaignInput) {
			groups := twoDisplayGroupInput("https://img.example.org")
			in.DisplayCreative, in.DisplayAdGroups = DisplayCreative{}, groups.DisplayAdGroups
		}, "not supported beside DisplayAdGroups"},
		{"targeted and excluded", CampaignKindDisplay, func(in *CampaignInput) { in.ExcludedPlacements = []string{"CNCF.io"} },
			`placement "cncf.io" is both targeted`},
		{"placement with a scheme", CampaignKindDisplay, func(in *CampaignInput) { in.DisplayPlacements = []string{"https://cncf.io"} },
			`display placement "https://cncf.io" carries a scheme`},
		{"topic not a resource name", CampaignKindDisplay, func(in *CampaignInput) { in.DisplayTopics = []string{"5"} },
			`DisplayTopics entry "5" is not a topicConstants/{id}`},
		{"topic id with a leading zero", CampaignKindDisplay, func(in *CampaignInput) { in.DisplayTopics = []string{"topicConstants/05"} },
			"not a topicConstants/{id}"},
		{"empty keyword", CampaignKindDisplay, func(in *CampaignInput) { in.DisplayKeywords = []string{" "} },
			"display keyword text must not be empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := contentTargetingInput("https://img.example.org")
			tc.edit(&in)
			if tc.kind == CampaignKindSearch {
				in.DisplayCreative = DisplayCreative{}
			}
			_, err := c.preflightCampaignKind(tc.kind, in)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

// contentResumeInput is resumeInput with every content kind (C25).
func contentResumeInput(base string) CampaignInput {
	in := resumeInput(base)
	in.DisplayContentTargeting = true
	in.DisplayPlacements = []string{"cncf.io"}
	in.DisplayTopics = []string{"topicConstants/5"}
	in.DisplayKeywords = []string{"kubernetes"}
	return in
}

// The resume reads the content criteria back as the create wrote them and matches them.
func TestCreateDisplayCampaign_ResumeMatchesContentCriteria(t *testing.T) {
	acct := stuckAccount(t, contentResumeInput)
	s, c, base := newResumeServer(t, acct, displayImages(t))
	res, err := c.CreateDisplayCampaign(context.Background(), contentResumeInput(base))
	if err != nil {
		t.Fatalf("resume: %v (steps %q)", err, res.Steps)
	}
	if got := strings.Join(s.mutated(), ","); got != "assets:mutate,adGroupAds:mutate" {
		t.Errorf("mutates = %s", got)
	}
	if len(res.ContentCriteriaIDs) != 3 {
		t.Errorf("ContentCriteriaIDs = %v, want the 3 content criteria", res.ContentCriteriaIDs)
	}
}

// A keyword read back with another match type is not the brief's, so the resume is refused.
func TestCreateDisplayCampaign_ResumeRefusesAChangedContentKeyword(t *testing.T) {
	acct := stuckAccount(t, contentResumeInput)
	for i := range acct.adGroupCriteria {
		if acct.adGroupCriteria[i].typ == "KEYWORD" {
			acct.adGroupCriteria[i].setValue("keyword", map[string]any{"text": "kubernetes", "matchType": "EXACT"})
		}
	}
	s, c, base := newResumeServer(t, acct, displayImages(t))
	res, err := c.CreateDisplayCampaign(context.Background(), contentResumeInput(base))
	assertResumeRefused(t, res, err, s, "are not what this brief's targeting creates")
}

// The content step's failure contract, as createDisplayAudienceCriteria's: a definite refusal
// fails with the campaign and ad group recorded, and an ambiguous or unreadable answer is
// UNCONFIRMED. No ad is created after a failed step.
func TestCreateDisplayCampaign_ContentTargetingFailures(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply func(w http.ResponseWriter)
		want  string
	}{
		{"definite refusal", func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"bad"}}`)
		}, "content targeting failed (ad group 333 created; it has NO placement, topic or keyword criteria"},
		{"server error", func(w http.ResponseWriter) { w.WriteHeader(http.StatusInternalServerError) },
			"content targeting UNCONFIRMED (ad group 333; placement, topic or keyword criteria may exist"},
		{"short response", func(w http.ResponseWriter) {
			_, _ = io.WriteString(w, `{"results":[{"resourceName":"customers/1234567890/adGroupCriteria/333~800"}]}`)
		}, "2xx with a malformed/short mutate response"},
		{"another ad group", func(w http.ResponseWriter) {
			parts := make([]string, 5)
			for i := range parts {
				parts[i] = fmt.Sprintf(`{"resourceName":"customers/1234567890/adGroupCriteria/999~%d"}`, 800+i)
			}
			_, _ = io.WriteString(w, `{"results":[`+strings.Join(parts, ",")+`]}`)
		}, "reports a different ad group id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig, c, base := newDisplayRig(t, displayImages(t), map[string]func(int, []byte, http.ResponseWriter){
				"adGroupCriteria:mutate": func(_ int, _ []byte, w http.ResponseWriter) { tc.reply(w) },
			})
			res, err := c.CreateDisplayCampaign(context.Background(), contentTargetingInput(base))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
			if res == nil || res.CampaignID != "222" || res.AdGroupID != "333" {
				t.Fatalf("res = %+v, want the partial campaign and ad group recorded", res)
			}
			if len(res.ContentCriteriaIDs) != 0 {
				t.Errorf("ContentCriteriaIDs = %v, want none on a failed step", res.ContentCriteriaIDs)
			}
			if n := len(rig.sent("adGroupAds:mutate")); n != 0 {
				t.Errorf("adGroupAds:mutate calls = %d, want 0 after a failed criteria step", n)
			}
		})
	}
}
