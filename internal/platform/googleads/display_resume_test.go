// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// ---------------------------------------------------------------------------
// Display resume (#839): a create meeting this brief's own stuck Display campaign adds the
// missing ad to the existing ad group when the account proves the state, and is refused as
// before otherwise.
// ---------------------------------------------------------------------------

const resumeCampaignID = "24433950855"

type resumeFakeAdGroup struct{ id, name, typ string }
type resumeFakeAd struct{ adGroupID, id, typ string }
type resumeFakeCriterion struct {
	adGroupID, typ, value string
	negative              bool
}

// valueJSON renders the criterion's value under the field Google Ads REST reports it in.
func (cr resumeFakeCriterion) valueJSON() string {
	field := map[string]string{
		"LOCATION": `"location":{"geoTargetConstant":%s}`, "LANGUAGE": `"language":{"languageConstant":%s}`,
		"PLACEMENT": `"placement":{"url":%s}`, "USER_LIST": `"userList":{"userList":%s}`,
		"CUSTOM_AUDIENCE": `"customAudience":{"customAudience":%s}`, "CUSTOM_AFFINITY": `"customAffinity":{"customAffinity":%s}`,
		"USER_INTEREST": `"userInterest":{"userInterestCategory":%s}`,
	}[cr.typ]
	if field == "" || cr.value == "" {
		return ""
	}
	return "," + fmt.Sprintf(field, jsonQuote(cr.value))
}

// resumeAccount is the account state the fake serves: the campaign the lookup finds, its ad
// groups, ads and criteria.
type resumeAccount struct {
	lookupName, name, status, channel, budget string
	// amountMicros is the budget's daily amount.
	amountMicros     int64
	adGroups         []resumeFakeAdGroup
	ads              []resumeFakeAd
	campaignCriteria []resumeFakeCriterion
	adGroupCriteria  []resumeFakeCriterion
	// budgetOnReread, when set, is the budget the SECOND settings read reports: a campaign
	// moved to another budget between the existence check and the resume's own read.
	budgetOnReread string
	// failSearch names a FROM clause whose read answers 500.
	failSearch string
	// adStatus, when set, answers adGroupAds:mutate with it and no body.
	adStatus int
}

// resumeInput is a Display input whose targeting reaches every criteria step the check counts:
// a geo target, a placement exclusion and a campaign-level user-list exclusion on the campaign,
// and an audience on the ad group.
func resumeInput(base string) CampaignInput {
	in := displayInput(base)
	in.GeoTargets = []string{"US"}
	in.ExcludedPlacements = []string{"example.com"}
	in.ExcludedAudienceSegments = []string{"customers/1234567890/userLists/70"}
	in.UserInterests = []string{"customers/1234567890/userInterests/44"}
	in.DisplayResume = true
	return in
}

// stuckAccount is what a create whose ad mutate was refused leaves: every criterion the plan
// creates, every ad group the input names, and no ad.
func stuckAccount(t *testing.T, in CampaignInput) *resumeAccount {
	t.Helper()
	c := NewClient(testCreds(), testAccount())
	pf, err := c.preflightCampaignKind(CampaignKindDisplay, in)
	if err != nil {
		t.Fatalf("preflight: %v", err)
	}
	acct := &resumeAccount{
		lookupName: ComposeName(CampaignKindDisplay, in), name: ComposeName(CampaignKindDisplay, in), status: StatusPaused,
		channel: advertisingChannelDisplay, budget: existingCampaignBudgetID, amountMicros: pf.amountMicros,
	}
	for key, n := range displayResumeCampaignCriteria(pf) {
		for range n {
			acct.campaignCriteria = append(acct.campaignCriteria, resumeFakeCriterion{typ: key.typ, negative: key.negative, value: key.value})
		}
	}
	for k, g := range pf.displayGroups {
		id := fmt.Sprint(333 + k)
		acct.adGroups = append(acct.adGroups, resumeFakeAdGroup{id: id, name: g.name, typ: adGroupTypeDisplayStandard})
		for key, n := range displayResumeAdGroupCriteria(pf, g) {
			for range n {
				acct.adGroupCriteria = append(acct.adGroupCriteria, resumeFakeCriterion{adGroupID: id, typ: key.typ, negative: key.negative, value: key.value})
			}
		}
	}
	return acct
}

type resumeServer struct {
	mu       sync.Mutex
	mutates  []string
	searches []string
	adBodies [][]byte
	// settingsReads counts the campaign settings reads.
	settingsReads int
}

func (s *resumeServer) mutated() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.mutates...)
}

func (s *resumeServer) searched(fragment string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.ContainsFunc(s.searches, func(q string) bool { return strings.Contains(q, fragment) })
}

var resumeRowAdGroupRe = regexp.MustCompile(`"adGroup":"customers/1234567890/adGroups/(\d+)"`)

func newResumeServer(t *testing.T, acct *resumeAccount, images map[string][]byte) (*resumeServer, *Client, string) {
	t.Helper()
	s := &resumeServer{}
	rows := func(w http.ResponseWriter, rr []string) {
		raw := make([]json.RawMessage, len(rr))
		for i, r := range rr {
			raw[i] = json.RawMessage(r)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(searchResponse{Results: raw})
	}
	srv := demandGenTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
		if body, ok := images[r.URL.Path]; ok {
			_, _ = w.Write(body)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if !strings.HasSuffix(r.URL.Path, "googleAds:search") {
			op := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			s.mu.Lock()
			s.mutates = append(s.mutates, op)
			if op == "adGroupAds:mutate" {
				s.adBodies = append(s.adBodies, body)
			}
			s.mu.Unlock()
			switch op {
			case "assets:mutate":
				var req struct {
					Operations []json.RawMessage `json:"operations"`
				}
				_ = json.Unmarshal(body, &req)
				parts := make([]string, len(req.Operations))
				for i := range parts {
					parts[i] = fmt.Sprintf(`{"resourceName":"customers/1234567890/assets/%d"}`, 900+i)
				}
				_, _ = io.WriteString(w, `{"results":[`+strings.Join(parts, ",")+`]}`)
			case "adGroupAds:mutate":
				if acct.adStatus != 0 {
					w.WriteHeader(acct.adStatus)
					_, _ = io.WriteString(w, `{"error":{"code":400,"message":"refused","status":"INVALID_ARGUMENT","details":[{"@type":"type.googleapis.com/google.ads.googleads.v23.errors.GoogleAdsFailure","errors":[{"errorCode":{"policyFindingError":"POLICY_FINDING"},"message":"refused"}]}]}}`)
					return
				}
				m := resumeRowAdGroupRe.FindSubmatch(body)
				if m == nil {
					t.Errorf("ad mutate names no ad group: %s", body)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				_, _ = io.WriteString(w, `{"results":[{"resourceName":"customers/1234567890/adGroupAds/`+string(m[1])+`~555"}]}`)
			default:
				t.Errorf("unexpected mutate %s: the resume may only add assets and ads", op)
				w.WriteHeader(http.StatusInternalServerError)
			}
			return
		}
		var q searchRequest
		_ = json.Unmarshal(body, &q)
		s.mu.Lock()
		s.searches = append(s.searches, q.Query)
		s.mu.Unlock()
		if acct.failSearch != "" && strings.Contains(q.Query, acct.failSearch) {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		cid := resumeCampaignID
		switch {
		case strings.Contains(q.Query, campaignByNameQueryMarker):
			rows(w, []string{string(lookupRow(cid, acct.lookupName, StatusPaused))})
		case strings.Contains(q.Query, "FROM campaign WHERE campaign.id = "+cid):
			s.mu.Lock()
			s.settingsReads++
			budget := acct.budget
			if s.settingsReads > 1 && acct.budgetOnReread != "" {
				budget = acct.budgetOnReread
			}
			s.mu.Unlock()
			rows(w, []string{`{"campaign":{"resourceName":"customers/1234567890/campaigns/` + cid + `","id":"` + cid + `",` +
				`"name":` + jsonQuote(acct.name) + `,"status":"` + acct.status + `","advertisingChannelType":"` + acct.channel + `"},` +
				`"campaignBudget":{"id":"` + budget + `","amountMicros":"` + fmt.Sprint(acct.amountMicros) + `","period":"DAILY",` +
				`"deliveryMethod":"STANDARD","explicitlyShared":false}}`})
		case strings.Contains(q.Query, "FROM ad_group WHERE"):
			var out []string
			for _, g := range acct.adGroups {
				out = append(out, `{"campaign":{"id":"`+cid+`"},"adGroup":{"id":"`+g.id+`","resourceName":"customers/1234567890/adGroups/`+g.id+
					`","name":`+jsonQuote(g.name)+`,"status":"PAUSED","type":"`+g.typ+`"}}`)
			}
			rows(w, out)
		case strings.Contains(q.Query, "FROM ad_group_ad WHERE"):
			var out []string
			for _, a := range acct.ads {
				out = append(out, `{"campaign":{"id":"`+cid+`"},"adGroup":{"id":"`+a.adGroupID+`"},"adGroupAd":{"ad":{"id":"`+a.id+`","type":"`+a.typ+`"},"status":"PAUSED"}}`)
			}
			rows(w, out)
		case strings.Contains(q.Query, "FROM campaign_criterion WHERE"):
			var out []string
			for i, cr := range acct.campaignCriteria {
				out = append(out, fmt.Sprintf(`{"campaign":{"id":"%s"},"campaignCriterion":{"criterionId":"%d","type":"%s","negative":%v%s}}`, cid, 7000+i, cr.typ, cr.negative, cr.valueJSON()))
			}
			rows(w, out)
		case strings.Contains(q.Query, "FROM ad_group_criterion WHERE"):
			var out []string
			for i, cr := range acct.adGroupCriteria {
				out = append(out, fmt.Sprintf(`{"campaign":{"id":"%s"},"adGroup":{"id":"%s"},"adGroupCriterion":{"criterionId":"%d","type":"%s","negative":%v%s}}`, cid, cr.adGroupID, 8000+i, cr.typ, cr.negative, cr.valueJSON()))
			}
			rows(w, out)
		default:
			t.Errorf("unexpected search: %s", q.Query)
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	return s, existingCampaignClient(t, srv), srv.URL
}

// assertResumeRefused is today's refusal, unchanged: no write, campaign_name_taken, the
// existing campaign's budget and no campaign id, plus one step saying why no resume ran.
func assertResumeRefused(t *testing.T, res *CampaignResult, err error, s *resumeServer, why string) {
	t.Helper()
	assertCampaignNameTakenWithoutWrites(t, res, err, s.mutated())
	if res == nil {
		return
	}
	if !slices.ContainsFunc(res.Steps, func(step string) bool {
		return strings.HasPrefix(step, "Resume not attempted: ") && strings.Contains(step, why)
	}) {
		t.Errorf("steps = %q, want a \"Resume not attempted\" step containing %q", res.Steps, why)
	}
}

func TestCreateDisplayCampaign_ResumeAddsTheAdToTheExistingAdGroup(t *testing.T) {
	acct := stuckAccount(t, resumeInput("https://unused.invalid"))
	s, c, base := newResumeServer(t, acct, displayImages(t))
	res, err := c.CreateDisplayCampaign(context.Background(), resumeInput(base))
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if got, want := strings.Join(s.mutated(), ","), "assets:mutate,adGroupAds:mutate"; got != want {
		t.Errorf("mutates = %s, want %s: no budget, campaign, ad group or criterion may be written", got, want)
	}
	if len(s.adBodies) == 1 && !bytes.Contains(s.adBodies[0], []byte(`"adGroup":"customers/1234567890/adGroups/333"`)) {
		t.Errorf("the ad must go on the EXISTING ad group 333: %s", s.adBodies[0])
	}
	if res.CampaignID != resumeCampaignID || res.CampaignBudgetID != existingCampaignBudgetID {
		t.Errorf("campaign %q on budget %q, want %s on %s", res.CampaignID, res.CampaignBudgetID, resumeCampaignID, existingCampaignBudgetID)
	}
	if res.AdGroupID != "333" || res.AdID != "555" {
		t.Errorf("ad group %q ad %q, want 333 and 555", res.AdGroupID, res.AdID)
	}
	if len(res.CreativeAssetIDs) != 3 {
		t.Errorf("CreativeAssetIDs = %v, want the 3 image assets", res.CreativeAssetIDs)
	}
	// The activation gate (#812) reads the positive geo from the record; the US target is
	// the one LOCATION criterion.
	if res.PositiveGeoCriterionIDs == nil || len(*res.PositiveGeoCriterionIDs) != 1 || len(res.GeoCriterionIDs) != 1 {
		t.Errorf("geo ids = %v / %v, want the campaign's one location criterion", res.GeoCriterionIDs, res.PositiveGeoCriterionIDs)
	}
	if len(res.ExcludedPlacementCriteriaIDs) != 1 || len(res.ExcludedAudienceCriteriaIDs) != 1 || len(res.AudienceCriteriaIDs) != 1 {
		t.Errorf("criterion ids: placements %v, excluded lists %v, audiences %v, want one of each, as the create records them",
			res.ExcludedPlacementCriteriaIDs, res.ExcludedAudienceCriteriaIDs, res.AudienceCriteriaIDs)
	}
	if !slices.ContainsFunc(res.Warnings, func(w string) bool {
		return strings.Contains(w, "Resumed an earlier create") && strings.Contains(w, "555")
	}) {
		t.Errorf("warnings = %q, want the resume named with its ad id, for the job result", res.Warnings)
	}
	if last := res.Steps[len(res.Steps)-1]; last != displayClosingStep(true, true) {
		t.Errorf("closing step = %q", last)
	}
}

func TestCreateDisplayCampaign_ResumeAddsOnlyTheMissingGroupsAd(t *testing.T) {
	input := func(base string) CampaignInput {
		in := twoDisplayGroupInput(base)
		in.DisplayResume = true
		return in
	}
	acct := stuckAccount(t, input("https://unused.invalid"))
	// The ad pass stopped at the second group: the first has its ad.
	acct.ads = []resumeFakeAd{{adGroupID: "333", id: "444", typ: adTypeResponsiveDisplay}}
	s, c, base := newResumeServer(t, acct, twoDisplayGroupImages(t))
	res, err := c.CreateDisplayCampaign(context.Background(), input(base))
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if got := strings.Join(s.mutated(), ","); got != "assets:mutate,adGroupAds:mutate" {
		t.Errorf("mutates = %s, want one asset and one ad mutate, for the second group alone", got)
	}
	if len(s.adBodies) == 1 && !bytes.Contains(s.adBodies[0], []byte(`adGroups/334"`)) {
		t.Errorf("the ad must go on the second group, 334: %s", s.adBodies[0])
	}
	if len(res.AdGroups) != 2 || res.AdGroups[0].ID != "333" || res.AdGroups[1].ID != "334" {
		t.Fatalf("AdGroups = %+v", res.AdGroups)
	}
	if !slices.Equal(res.AdGroups[0].AdIDs, []string{"444"}) || !slices.Equal(res.AdGroups[1].AdIDs, []string{"555"}) {
		t.Errorf("ad ids = %v / %v, want the existing 444 and the new 555", res.AdGroups[0].AdIDs, res.AdGroups[1].AdIDs)
	}
	if res.AdID != "444" {
		t.Errorf("AdID = %q, want the first group's existing ad", res.AdID)
	}
}

// From the first write on the create's own contract holds: the campaign id is on the partial,
// so the claim is kept, and the outcome is the campaign-exists-setup-incomplete one.
func TestCreateDisplayCampaign_ResumeAdRefusalKeepsTheCampaignPartial(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		want   string
	}{
		{"refused", http.StatusBadRequest, ""},
		{"ambiguous", http.StatusInternalServerError, "UNCONFIRMED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acct := stuckAccount(t, resumeInput("https://unused.invalid"))
			acct.adStatus = tc.status
			_, c, base := newResumeServer(t, acct, displayImages(t))
			res, err := c.CreateDisplayCampaign(context.Background(), resumeInput(base))
			if err == nil || res == nil {
				t.Fatalf("res %v err %v, want a partial and an error", res, err)
			}
			if res.CampaignID != resumeCampaignID || res.AdID != "" || len(res.CreativeAssetIDs) != 3 {
				t.Errorf("partial = campaign %q ad %q assets %v", res.CampaignID, res.AdID, res.CreativeAssetIDs)
			}
			if got, ok := CreateOutcome(res, err); !ok || got != domain.CreateOutcomeCampaignCreatedSetupIncomplete {
				t.Errorf("CreateOutcome = %q, want %q", got, domain.CreateOutcomeCampaignCreatedSetupIncomplete)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not say %q", err, tc.want)
			}
		})
	}
}

// Anything that does not match exactly keeps today's refusal, and writes nothing.
func TestCreateDisplayCampaign_ResumeRefusals(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edit  func(*resumeAccount)
		input func(string) CampaignInput
		why   string
	}{
		{name: "enabled campaign", edit: func(a *resumeAccount) { a.status = StatusEnabled }, why: "is not PAUSED"},
		{name: "not a Display campaign", edit: func(a *resumeAccount) { a.channel = "DEMAND_GEN" }, why: "is not a DISPLAY campaign"},
		{name: "renamed since the lookup", edit: func(a *resumeAccount) { a.name += " (copy)" }, why: "is no longer named"},
		{name: "budget changed", edit: func(a *resumeAccount) { a.budgetOnReread = "999" }, why: "is no longer on budget"},
		{name: "ad group renamed", edit: func(a *resumeAccount) { a.adGroups[0].name = "Other" }, why: "has no ad group named"},
		{name: "extra ad group", edit: func(a *resumeAccount) {
			a.adGroups = append(a.adGroups, resumeFakeAdGroup{id: "999", name: "Hand made", typ: adGroupTypeDisplayStandard})
		}, why: "has 2 ad group(s) and this brief names 1"},
		{name: "ad group not DISPLAY_STANDARD", edit: func(a *resumeAccount) { a.adGroups[0].typ = "SEARCH_STANDARD" }, why: "is not DISPLAY_STANDARD"},
		{name: "ad already in place", edit: func(a *resumeAccount) {
			a.ads = []resumeFakeAd{{adGroupID: "333", id: "444", typ: adTypeResponsiveDisplay}}
		}, why: "already has its ad"},
		{name: "another kind of ad", edit: func(a *resumeAccount) {
			a.ads = []resumeFakeAd{{adGroupID: "333", id: "444", typ: "IMAGE_AD"}}
		}, why: "not a responsive display ad"},
		{name: "two ads", edit: func(a *resumeAccount) {
			a.ads = []resumeFakeAd{{adGroupID: "333", id: "444", typ: adTypeResponsiveDisplay}, {adGroupID: "333", id: "445", typ: adTypeResponsiveDisplay}}
		}, why: "already has 2 ads"},
		{name: "stopped before the campaign exclusions", edit: func(a *resumeAccount) {
			a.campaignCriteria = slices.DeleteFunc(a.campaignCriteria, func(cr resumeFakeCriterion) bool { return cr.typ == "USER_LIST" })
		}, why: "criteria (-PLACEMENT example.com 1, LOCATION geoTargetConstants/2840 1) are not what this brief's targeting creates"},
		{name: "stopped before the ad group audiences", edit: func(a *resumeAccount) { a.adGroupCriteria = nil }, why: "ad group \"KubeCon Europe 2026 - Display Network\"'s criteria (none)"},
		{name: "a hand-added criterion", edit: func(a *resumeAccount) {
			a.campaignCriteria = append(a.campaignCriteria, resumeFakeCriterion{typ: "LANGUAGE", value: "languageConstants/1000"})
		}, why: "are not what this brief's targeting creates"},
		// The same count of a different value: the brief's targeting changed between the two
		// attempts, so the campaign the first one built is not this brief's.
		{name: "geo target changed", edit: func(a *resumeAccount) {
			for i := range a.campaignCriteria {
				if a.campaignCriteria[i].typ == "LOCATION" {
					a.campaignCriteria[i].value = "geoTargetConstants/2826"
				}
			}
		}, why: "LOCATION geoTargetConstants/2826 1"},
		{name: "excluded list changed", edit: func(a *resumeAccount) {
			for i := range a.campaignCriteria {
				if a.campaignCriteria[i].typ == "USER_LIST" {
					a.campaignCriteria[i].value = "customers/1234567890/userLists/71"
				}
			}
		}, why: "-USER_LIST customers/1234567890/userLists/71 1"},
		{name: "ad group interest changed", edit: func(a *resumeAccount) {
			for i := range a.adGroupCriteria {
				if a.adGroupCriteria[i].typ == "USER_INTEREST" {
					a.adGroupCriteria[i].value = "customers/1234567890/userInterests/45"
				}
			}
		}, why: "USER_INTEREST customers/1234567890/userInterests/45 1"},
		{name: "budget amount changed", edit: func(a *resumeAccount) { a.amountMicros += 1_000_000 }, why: "daily amount is not this brief's"},
		{name: "ad group read fails", edit: func(a *resumeAccount) { a.failSearch = "FROM ad_group WHERE" }, why: "could not read the ad groups"},
		{name: "criteria read fails", edit: func(a *resumeAccount) { a.failSearch = "FROM ad_group_criterion" }, why: "could not read the ad group criteria"},
		{name: "a named group missing", input: func(base string) CampaignInput {
			in := twoDisplayGroupInput(base)
			in.DisplayResume = true
			return in
		}, edit: func(a *resumeAccount) { a.adGroups = a.adGroups[:1] }, why: "has 1 ad group(s) and this brief names 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := tc.input
			if input == nil {
				input = resumeInput
			}
			images := displayImages(t)
			if tc.input != nil {
				images = twoDisplayGroupImages(t)
			}
			acct := stuckAccount(t, input("https://unused.invalid"))
			tc.edit(acct)
			s, c, base := newResumeServer(t, acct, images)
			res, err := c.CreateDisplayCampaign(context.Background(), input(base))
			assertResumeRefused(t, res, err, s, tc.why)
		})
	}
}

// Off, the default, the create is refused exactly as before #839 and the account is not read
// past the check that found the campaign.
func TestCreateDisplayCampaign_ResumeOffKeepsTheRefusal(t *testing.T) {
	acct := stuckAccount(t, resumeInput("https://unused.invalid"))
	s, c, base := newResumeServer(t, acct, displayImages(t))
	in := resumeInput(base)
	in.DisplayResume = false
	res, err := c.CreateDisplayCampaign(context.Background(), in)
	assertCampaignNameTakenWithoutWrites(t, res, err, s.mutated())
	if s.searched("FROM ad_group") {
		t.Error("with the resume off, no ad group may be read")
	}
	if res != nil && slices.ContainsFunc(res.Steps, func(step string) bool { return strings.HasPrefix(step, "Resume") }) {
		t.Errorf("steps = %q, want no resume step with the resume off", res.Steps)
	}
}
