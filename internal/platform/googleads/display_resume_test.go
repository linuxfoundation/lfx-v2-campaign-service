// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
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

type resumeFakeAdGroup struct {
	id, name, typ string
	optimized     bool
	restrictions  []targetRestriction
	// bid is the group's cpcBidMicros as Google renders it (a string), "" for none (C9).
	bid string
	// cpmBid is the group's cpmBidMicros the same way (C27 part 2).
	cpmBid string
}

// resumeFakeAd is an ad on a group; body is its "ad" object as the create sent it (final URLs
// and responsive display ad), which a read of ad_group_ad.ad renders the same way.
type resumeFakeAd struct {
	adGroupID, id, typ string
	body               map[string]any
}

// resumeFakeCriterion is one live criterion. fields is its create operation as the create sent
// it, less the campaign or ad group it names: a GAQL row renders those fields under the same
// names, so the fake serves back what the create wrote rather than what the resume expects.
type resumeFakeCriterion struct {
	adGroupID, typ, status string
	fields                 map[string]any
}

// criterionTypeByField is the CriterionType each create field makes.
var criterionTypeByField = map[string]string{
	"location": "LOCATION", "proximity": "PROXIMITY", "language": "LANGUAGE", "adSchedule": "AD_SCHEDULE",
	"device": "DEVICE", "ageRange": "AGE_RANGE", "gender": "GENDER", "incomeRange": "INCOME_RANGE",
	"parentalStatus": "PARENTAL_STATUS", "placement": "PLACEMENT", "userList": "USER_LIST",
	"customAudience": "CUSTOM_AUDIENCE", "customAffinity": "CUSTOM_AFFINITY", "userInterest": "USER_INTEREST",
	"contentLabel": "CONTENT_LABEL", "ipBlock": "IP_BLOCK", "mobileAppCategory": "MOBILE_APP_CATEGORY", "combinedAudience": "COMBINED_AUDIENCE", "topic": "TOPIC", "keyword": "KEYWORD",
}

func (cr resumeFakeCriterion) rowJSON(id int) string {
	m := map[string]any{"criterionId": fmt.Sprint(id), "type": cr.typ, "status": cr.status}
	for k, v := range cr.fields {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	return string(b)
}

// setValue replaces the criterion's value object, the one field naming what it targets.
func (cr *resumeFakeCriterion) setValue(field string, v map[string]any) {
	cr.fields[field] = v
}

// resumeAccount is the account state the fake serves: the campaign the lookup finds, its ad
// groups, ads and criteria.
type resumeAccount struct {
	lookupName, name, status, channel, budget string
	// geoTargetType is the campaign's positive geo target type.
	geoTargetType string
	// startDateTime and endDateTime are the campaign's flight, "" for none.
	startDateTime, endDateTime string
	// frequencyCaps is the campaign's frequencyCaps as JSON, "" for none (G13).
	frequencyCaps string
	// sharedBudget marks the budget explicitly shared.
	sharedBudget bool
	// amountMicros is the budget's daily amount.
	amountMicros     int64
	adGroups         []resumeFakeAdGroup
	ads              []resumeFakeAd
	campaignCriteria []resumeFakeCriterion
	adGroupCriteria  []resumeFakeCriterion
	// sentAds are the ads the full create sent, by ad group id, for a test that puts one in
	// place.
	sentAds map[string]map[string]any
	// budgetOnReread, when set, is the budget the SECOND settings read reports: a campaign
	// moved to another budget between the existence check and the resume's own read.
	budgetOnReread string
	// gone makes the name lookup find no campaign: the one an earlier attempt left was removed.
	gone bool
	// failSearch names a FROM clause whose read answers 500.
	failSearch string
	// adStatus, when set, answers adGroupAds:mutate with it and no body.
	adStatus int
	// adStatusAfter is how many ad mutates succeed before adStatus applies.
	adStatusAfter int
}

// placedAd is the ad the full create sent to ad group id, as an existing ad.
func (a *resumeAccount) placedAd(t *testing.T, adGroupID, adID string) resumeFakeAd {
	t.Helper()
	body, ok := a.sentAds[adGroupID]
	if !ok {
		t.Fatalf("the create sent no ad to ad group %s", adGroupID)
	}
	return resumeFakeAd{adGroupID: adGroupID, id: adID, typ: adTypeResponsiveDisplay, body: body}
}

// acceptReservation is a dispatch claim that takes any campaign id (#898): the claim side is
// pinned in the orchestrator and repository tests, and here only whether the resume asks first.
func acceptReservation(context.Context, string) error { return nil }

// manualCPCResumeInput is resumeInput bidding manual CPC (C9), 1.50 on its one group.
func manualCPCResumeInput(base string) CampaignInput {
	in := resumeInput(base)
	in.DisplayManualCPC, in.BiddingStrategy, in.CPCBid = true, biddingManualCPC, 1.5
	return in
}

// viewableCPMResumeInput is resumeInput bidding viewable CPM (C27 part 2), 4.00 on its one group.
func viewableCPMResumeInput(base string) CampaignInput {
	in := resumeInput(base)
	in.DisplayViewableCPM, in.BiddingStrategy, in.CPMBid = true, biddingManualCPM, 4
	return in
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
	in.ReserveCampaignID = acceptReservation
	return in
}

// richResumeInput adds every other criterion a Display create sends: a proximity, a
// language, an ad schedule, a device opt-out, a content label exclusion (G15), a combined
// audience (#972), the
// ad-group demographic exclusions and targeting, and presence-or-interest location targeting.
func richResumeInput(base string) CampaignInput {
	in := resumeInput(base)
	in.GeoTargetType = GeoTargetTypePresenceOrInterest
	in.ProximityTargets = []ProximityTarget{{Latitude: 40.7, Longitude: -74, Radius: 10, RadiusUnit: "MILES"}}
	in.Languages = []string{"en"}
	in.AdSchedules = []AdSchedule{{DayOfWeek: "MONDAY", StartHour: 9, EndHour: 17}}
	in.DeviceBidModifiers = []DeviceBidModifier{{Device: "TABLET", BidModifier: 0}}
	in.ExcludedAgeRanges = []string{"65+"}
	in.ExcludedContentLabels = []string{"TRAGEDY"}
	in.CombinedAudiences = []string{"customers/1234567890/combinedAudiences/55"}
	in.ExcludedIncomeRanges = []string{"INCOME_RANGE_0_50"}
	in.DisplayDemographics = DisplayDemographics{AgeRanges: []string{"25-34", "35-44"}}
	return in
}

// sentMutates are the create operations a full create sent, by collection.
type sentMutates map[string][]map[string]any

// captureDisplayCreate runs a whole create of in against a fake that accepts every write, and
// returns the create operations it sent. The resume tests build the stuck account from these,
// not from the expected-criteria builders the resume checks against, so a criterion the create
// writes and the check leaves out fails the success tests.
func captureDisplayCreate(t *testing.T, in func(string) CampaignInput) sentMutates {
	t.Helper()
	var mu sync.Mutex
	sent := sentMutates{}
	images := displayImages(t)
	for path, body := range twoDisplayGroupImages(t) {
		images[path] = body
	}
	srv := demandGenTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
		if body, ok := images[r.URL.Path]; ok {
			_, _ = w.Write(body)
			return
		}
		if strings.HasSuffix(r.URL.Path, "googleAds:search") {
			_, _ = io.WriteString(w, `{"results":[]}`)
			return
		}
		coll := strings.TrimSuffix(r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:], ":mutate")
		var req struct {
			Operations []struct {
				Create map[string]any `json:"create"`
			} `json:"operations"`
		}
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &req); err != nil {
			t.Errorf("%s: %v", coll, err)
		}
		mu.Lock()
		defer mu.Unlock()
		parts := make([]string, len(req.Operations))
		for i, op := range req.Operations {
			if op.Create == nil {
				t.Errorf("%s: only creates are expected: %s", coll, body)
				continue
			}
			n := len(sent[coll])
			sent[coll] = append(sent[coll], op.Create)
			id := fmt.Sprint(map[string]int{"campaignBudgets": 111, "campaigns": 222, "adGroups": 333, "assets": 900, "labels": 55}[coll] + n)
			switch coll {
			case "campaignCriteria", "campaignLabels":
				id = "222~" + fmt.Sprint(7000+n)
			case "adGroupCriteria", "adGroupAds":
				ag, _ := op.Create["adGroup"].(string)
				id = ag[strings.LastIndex(ag, "/")+1:] + "~" + fmt.Sprint(8000+n)
			}
			parts[i] = `{"resourceName":"customers/1234567890/` + coll + `/` + id + `"}`
		}
		_, _ = io.WriteString(w, `{"results":[`+strings.Join(parts, ",")+`]}`)
	})
	c := demandGenClient(t, srv)
	if _, err := c.CreateDisplayCampaign(context.Background(), in(srv.URL)); err != nil {
		t.Fatalf("capturing the full create: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	return sent
}

// stuckAccount is what a create whose ad mutate was refused leaves: every criterion and ad
// group the full create of in writes, and no ad.
func stuckAccount(t *testing.T, in func(string) CampaignInput) *resumeAccount {
	t.Helper()
	sent := captureDisplayCreate(t, in)
	c := NewClient(testCreds(), testAccount())
	pf, err := c.preflightCampaignKind(CampaignKindDisplay, in("https://unused.invalid"))
	if err != nil {
		t.Fatalf("preflight: %v", err)
	}
	name := ComposeName(CampaignKindDisplay, in("https://unused.invalid"))
	acct := &resumeAccount{
		lookupName: name, name: name, status: StatusPaused,
		channel: advertisingChannelDisplay, budget: existingCampaignBudgetID, amountMicros: pf.amountMicros,
		sentAds: map[string]map[string]any{},
	}
	if len(sent["campaigns"]) != 1 {
		t.Fatalf("the create sent %d campaigns", len(sent["campaigns"]))
	}
	acct.startDateTime, _ = sent["campaigns"][0]["startDateTime"].(string)
	acct.endDateTime, _ = sent["campaigns"][0]["endDateTime"].(string)
	if fc, ok := sent["campaigns"][0]["frequencyCaps"]; ok {
		b, _ := json.Marshal(fc)
		acct.frequencyCaps = string(b)
	}
	if gt, ok := sent["campaigns"][0]["geoTargetTypeSetting"].(map[string]any); ok {
		acct.geoTargetType, _ = gt["positiveGeoTargetType"].(string)
	}
	idOf := func(resource any) string {
		s, _ := resource.(string)
		return s[strings.LastIndex(s, "/")+1:]
	}
	for k, g := range sent["adGroups"] {
		fg := resumeFakeAdGroup{id: fmt.Sprint(333 + k)}
		fg.name, _ = g["name"].(string)
		fg.typ, _ = g["type"].(string)
		fg.optimized, _ = g["optimizedTargetingEnabled"].(bool)
		if bid, ok := g["cpcBidMicros"].(float64); ok {
			fg.bid = fmt.Sprint(int64(bid))
		}
		if bid, ok := g["cpmBidMicros"].(float64); ok {
			fg.cpmBid = fmt.Sprint(int64(bid))
		}
		if ts, ok := g["targetingSetting"]; ok {
			b, _ := json.Marshal(ts)
			var setting targetingSetting
			if err := json.Unmarshal(b, &setting); err != nil {
				t.Fatalf("targeting setting: %v", err)
			}
			fg.restrictions = setting.TargetRestrictions
		}
		acct.adGroups = append(acct.adGroups, fg)
	}
	criterion := func(op map[string]any) resumeFakeCriterion {
		cr := resumeFakeCriterion{status: StatusEnabled, fields: map[string]any{}}
		for k, v := range op {
			switch k {
			case "campaign", "status":
			case "adGroup":
				cr.adGroupID = idOf(v)
			default:
				cr.fields[k] = v
				if typ, ok := criterionTypeByField[k]; ok {
					cr.typ = typ
				}
			}
		}
		if cr.typ == "" {
			t.Fatalf("a criterion of no known type was sent: %v", op)
		}
		return cr
	}
	for _, op := range sent["campaignCriteria"] {
		acct.campaignCriteria = append(acct.campaignCriteria, criterion(op))
	}
	for _, op := range sent["adGroupCriteria"] {
		acct.adGroupCriteria = append(acct.adGroupCriteria, criterion(op))
	}
	for _, op := range sent["adGroupAds"] {
		ad, _ := op["ad"].(map[string]any)
		acct.sentAds[idOf(op["adGroup"])] = ad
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
				s.mu.Lock()
				adCalls := len(s.adBodies)
				s.mu.Unlock()
				if acct.adStatus != 0 && adCalls > acct.adStatusAfter {
					w.WriteHeader(acct.adStatus)
					_, _ = io.WriteString(w, `{"error":{"code":400,"message":"refused","status":"INVALID_ARGUMENT","details":[{"@type":"type.googleapis.com/google.ads.googleads.v26.errors.GoogleAdsFailure","errors":[{"errorCode":{"policyFindingError":"POLICY_FINDING"},"message":"refused"}]}]}}`)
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
		case strings.Contains(q.Query, campaignByNameQueryMarker) && acct.gone:
			rows(w, nil)
		case strings.Contains(q.Query, campaignByNameQueryMarker):
			rows(w, []string{string(lookupRow(cid, acct.lookupName, StatusPaused))})
		case strings.Contains(q.Query, "campaign.frequency_caps FROM campaign WHERE campaign.id = "+cid):
			caps := ""
			if acct.frequencyCaps != "" {
				caps = `,"frequencyCaps":` + acct.frequencyCaps
			}
			rows(w, []string{`{"campaign":{"resourceName":"customers/1234567890/campaigns/` + cid + `","id":"` + cid + `"` + caps + `}}`})
		case strings.Contains(q.Query, "FROM campaign WHERE campaign.id = "+cid):
			s.mu.Lock()
			s.settingsReads++
			budget := acct.budget
			if s.settingsReads > 1 && acct.budgetOnReread != "" {
				budget = acct.budgetOnReread
			}
			s.mu.Unlock()
			rows(w, []string{`{"campaign":{"resourceName":"customers/1234567890/campaigns/` + cid + `","id":"` + cid + `",` +
				`"name":` + jsonQuote(acct.name) + `,"status":"` + acct.status + `","advertisingChannelType":"` + acct.channel + `"` +
				dateField("startDateTime", acct.startDateTime) + dateField("endDateTime", acct.endDateTime) + `},` +
				`"campaignBudget":{"id":"` + budget + `","amountMicros":"` + fmt.Sprint(acct.amountMicros) + `","period":"DAILY",` +
				`"deliveryMethod":"STANDARD","explicitlyShared":` + fmt.Sprint(acct.sharedBudget) + `}}`})
		case strings.Contains(q.Query, "FROM ad_group WHERE"):
			var out []string
			for _, g := range acct.adGroups {
				restrictions, _ := json.Marshal(g.restrictions)
				out = append(out, `{"campaign":{"id":"`+cid+`","geoTargetTypeSetting":{"positiveGeoTargetType":"`+acct.geoTargetType+`"}},`+
					`"adGroup":{"id":"`+g.id+`","resourceName":"customers/1234567890/adGroups/`+g.id+
					`","name":`+jsonQuote(g.name)+`,"status":"PAUSED","type":"`+g.typ+`","optimizedTargetingEnabled":`+fmt.Sprint(g.optimized)+
					dateField("cpcBidMicros", g.bid)+dateField("cpmBidMicros", g.cpmBid)+
					`,"targetingSetting":{"targetRestrictions":`+string(restrictions)+`}}}`)
			}
			rows(w, out)
		case strings.Contains(q.Query, "FROM ad_group_ad WHERE"):
			var out []string
			for _, a := range acct.ads {
				ad := map[string]any{"id": a.id, "type": a.typ}
				for k, v := range a.body {
					ad[k] = v
				}
				b, _ := json.Marshal(ad)
				out = append(out, `{"campaign":{"id":"`+cid+`"},"adGroup":{"id":"`+a.adGroupID+`"},"adGroupAd":{"ad":`+string(b)+`,"status":"PAUSED"}}`)
			}
			rows(w, out)
		case strings.Contains(q.Query, "FROM campaign_criterion WHERE"):
			var out []string
			for i, cr := range acct.campaignCriteria {
				out = append(out, fmt.Sprintf(`{"campaign":{"id":"%s"},"campaignCriterion":%s}`, cid, cr.rowJSON(7000+i)))
			}
			rows(w, out)
		case strings.Contains(q.Query, "FROM ad_group_criterion WHERE"):
			var out []string
			for i, cr := range acct.adGroupCriteria {
				out = append(out, fmt.Sprintf(`{"campaign":{"id":"%s"},"adGroup":{"id":"%s"},"adGroupCriterion":%s}`, cid, cr.adGroupID, cr.rowJSON(8000+i)))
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
	acct := stuckAccount(t, resumeInput)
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
		in.ReserveCampaignID = acceptReservation
		return in
	}
	acct := stuckAccount(t, input)
	// The ad pass stopped at the second group: the first has its ad.
	acct.ads = []resumeFakeAd{acct.placedAd(t, "333", "444")}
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

// Every criterion type the create sends, read back as the create wrote it, matches: the check
// and the create agree on schedules, devices, proximity and demographics, not only on the
// types the other tests exercise.
func TestCreateDisplayCampaign_ResumeMatchesEveryCriterionTheCreateWrites(t *testing.T) {
	acct := stuckAccount(t, richResumeInput)
	want := map[string]bool{"PROXIMITY": false, "LANGUAGE": false, "AD_SCHEDULE": false, "DEVICE": false, "AGE_RANGE": false, "INCOME_RANGE": false, "CONTENT_LABEL": false, "COMBINED_AUDIENCE": false}
	for _, cr := range append(slices.Clone(acct.campaignCriteria), acct.adGroupCriteria...) {
		if _, ok := want[cr.typ]; ok {
			want[cr.typ] = true
		}
	}
	for typ, seen := range want {
		if !seen {
			t.Fatalf("the create of richResumeInput sent no %s criterion; the fixture no longer covers it", typ)
		}
	}
	s, c, base := newResumeServer(t, acct, displayImages(t))
	res, err := c.CreateDisplayCampaign(context.Background(), richResumeInput(base))
	if err != nil {
		t.Fatalf("resume: %v (steps %q)", err, res.Steps)
	}
	if got := strings.Join(s.mutated(), ","); got != "assets:mutate,adGroupAds:mutate" {
		t.Errorf("mutates = %s", got)
	}
	if res.AdID != "555" {
		t.Errorf("AdID = %q, want 555", res.AdID)
	}
	if !slices.ContainsFunc(res.Warnings, func(w string) bool { return strings.Contains(w, "did not check or change") }) {
		t.Errorf("warnings = %q, want the bidding and conversion goals named as unchecked", res.Warnings)
	}
}

// A multi-group resume whose first ad is refused stops there, keeps the campaign partial and
// names the later group that still has no ad.
func TestCreateDisplayCampaign_ResumeStopsAtARefusedGroup(t *testing.T) {
	input := func(base string) CampaignInput {
		in := twoDisplayGroupInput(base)
		in.DisplayResume = true
		in.ReserveCampaignID = acceptReservation
		return in
	}
	acct := stuckAccount(t, input)
	acct.adStatus = http.StatusBadRequest
	s, c, base := newResumeServer(t, acct, twoDisplayGroupImages(t))
	res, err := c.CreateDisplayCampaign(context.Background(), input(base))
	if err == nil || res == nil {
		t.Fatalf("res %v err %v, want a partial and an error", res, err)
	}
	if got := strings.Join(s.mutated(), ","); got != "assets:mutate,adGroupAds:mutate" {
		t.Errorf("mutates = %s, want the first group's attempt alone", got)
	}
	for _, frag := range []string{`Retargeting" of campaign ` + resumeCampaignID, `Prospecting" still have NO ad`} {
		if !strings.Contains(err.Error(), frag) {
			t.Errorf("error %q does not say %q", err, frag)
		}
	}
	var groupErr *adGroupPolicyError
	if !errors.As(err, &groupErr) || groupErr.group != 1 || groupErr.groups != 2 {
		t.Errorf("error %v does not name the refused group by position (1 of 2)", err)
	}
	if res.CampaignID != resumeCampaignID || len(res.AdGroups) != 2 || len(res.AdGroups[0].AdIDs) != 0 || len(res.AdGroups[1].AdIDs) != 0 {
		t.Errorf("partial = campaign %q groups %+v, want the campaign and both groups with no ad", res.CampaignID, res.AdGroups)
	}
	if got, ok := CreateOutcome(res, err); !ok || got != domain.CreateOutcomeCampaignCreatedSetupIncomplete {
		t.Errorf("CreateOutcome = %q, want %q", got, domain.CreateOutcomeCampaignCreatedSetupIncomplete)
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
			acct := stuckAccount(t, resumeInput)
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
		edit  func(*testing.T, *resumeAccount)
		input func(string) CampaignInput
		why   string
	}{
		{name: "enabled campaign", edit: func(t *testing.T, a *resumeAccount) { a.status = StatusEnabled }, why: "is not PAUSED"},
		{name: "not a Display campaign", edit: func(t *testing.T, a *resumeAccount) { a.channel = "DEMAND_GEN" }, why: "is not a DISPLAY campaign"},
		{name: "renamed since the lookup", edit: func(t *testing.T, a *resumeAccount) { a.name += " (copy)" }, why: "is no longer named"},
		{name: "budget changed", edit: func(t *testing.T, a *resumeAccount) { a.budgetOnReread = "999" }, why: "is no longer on budget"},
		{name: "ad group renamed", edit: func(t *testing.T, a *resumeAccount) { a.adGroups[0].name = "Other" }, why: "has no ad group named"},
		{name: "extra ad group", edit: func(t *testing.T, a *resumeAccount) {
			a.adGroups = append(a.adGroups, resumeFakeAdGroup{id: "999", name: "Hand made", typ: adGroupTypeDisplayStandard})
		}, why: "has 2 ad group(s) and this brief names 1"},
		{name: "ad group not DISPLAY_STANDARD", edit: func(t *testing.T, a *resumeAccount) { a.adGroups[0].typ = "SEARCH_STANDARD" }, why: "is not DISPLAY_STANDARD"},
		{name: "ad already in place", edit: func(t *testing.T, a *resumeAccount) {
			a.ads = []resumeFakeAd{a.placedAd(t, "333", "444")}
		}, why: "already has its ad"},
		{name: "another kind of ad", edit: func(t *testing.T, a *resumeAccount) {
			ad := a.placedAd(t, "333", "444")
			ad.typ = "IMAGE_AD"
			a.ads = []resumeFakeAd{ad}
		}, why: "not a responsive display ad"},
		{name: "two ads", edit: func(t *testing.T, a *resumeAccount) {
			a.ads = []resumeFakeAd{a.placedAd(t, "333", "444"), a.placedAd(t, "333", "445")}
		}, why: "already has 2 ads"},
		{name: "stopped before the campaign exclusions", edit: func(t *testing.T, a *resumeAccount) {
			a.campaignCriteria = slices.DeleteFunc(a.campaignCriteria, func(cr resumeFakeCriterion) bool { return cr.typ == "USER_LIST" })
		}, why: "criteria (-PLACEMENT example.com 1, LOCATION geoTargetConstants/2840 1) are not what this brief's targeting creates"},
		{name: "stopped before the ad group audiences", edit: func(t *testing.T, a *resumeAccount) { a.adGroupCriteria = nil }, why: "ad group \"KubeCon Europe 2026 - Display Network\"'s criteria (none)"},
		{name: "a hand-added criterion", edit: func(t *testing.T, a *resumeAccount) {
			a.campaignCriteria = append(a.campaignCriteria, resumeFakeCriterion{typ: "LANGUAGE", status: StatusEnabled,
				fields: map[string]any{"language": map[string]any{"languageConstant": "languageConstants/1000"}}})
		}, why: "are not what this brief's targeting creates"},
		// The same count of a different value: the brief's targeting changed between the two
		// attempts, so the campaign the first one built is not this brief's.
		{name: "geo target changed", edit: func(t *testing.T, a *resumeAccount) {
			for i := range a.campaignCriteria {
				if a.campaignCriteria[i].typ == "LOCATION" {
					a.campaignCriteria[i].setValue("location", map[string]any{"geoTargetConstant": "geoTargetConstants/2826"})
				}
			}
		}, why: "LOCATION geoTargetConstants/2826 1"},
		{name: "excluded list changed", edit: func(t *testing.T, a *resumeAccount) {
			for i := range a.campaignCriteria {
				if a.campaignCriteria[i].typ == "USER_LIST" {
					a.campaignCriteria[i].setValue("userList", map[string]any{"userList": "customers/1234567890/userLists/71"})
				}
			}
		}, why: "-USER_LIST customers/1234567890/userLists/71 1"},
		{name: "ad group interest changed", edit: func(t *testing.T, a *resumeAccount) {
			for i := range a.adGroupCriteria {
				if a.adGroupCriteria[i].typ == "USER_INTEREST" {
					a.adGroupCriteria[i].setValue("userInterest", map[string]any{"userInterestCategory": "customers/1234567890/userInterests/45"})
				}
			}
		}, why: "USER_INTEREST customers/1234567890/userInterests/45 1"},
		{name: "proximity radius changed", input: richResumeInput, edit: func(t *testing.T, a *resumeAccount) {
			editField(t, a.campaignCriteria, "proximity", "radius", 25)
		}, why: "PROXIMITY 40700000,-74000000 r25 MILES 1"},
		{name: "content label exclusion changed", input: richResumeInput, edit: func(t *testing.T, a *resumeAccount) {
			editField(t, a.campaignCriteria, "contentLabel", "type", "PROFANITY")
		}, why: "-CONTENT_LABEL PROFANITY 1"},
		{name: "schedule bid added", input: richResumeInput, edit: func(t *testing.T, a *resumeAccount) {
			editTop(t, a.campaignCriteria, "AD_SCHEDULE", "bidModifier", 1.5)
		}, why: "AD_SCHEDULE MONDAY 9:ZERO-17:ZERO bid 1.5 1"},
		{name: "device opt-out lifted", input: richResumeInput, edit: func(t *testing.T, a *resumeAccount) {
			for i := range a.campaignCriteria {
				if d, _ := a.campaignCriteria[i].fields["device"].(map[string]any); d != nil && d["type"] == "TABLET" {
					a.campaignCriteria[i].fields["bidModifier"] = 1.0
				}
			}
		}, why: "DEVICE TABLET 1"},
		{name: "demographic bracket changed", input: richResumeInput, edit: func(t *testing.T, a *resumeAccount) {
			editField(t, a.adGroupCriteria, "incomeRange", "type", "INCOME_RANGE_50_60")
		}, why: "-INCOME_RANGE INCOME_RANGE_50_60 1"},
		{name: "a paused location", edit: func(t *testing.T, a *resumeAccount) {
			for i := range a.campaignCriteria {
				if a.campaignCriteria[i].typ == "LOCATION" {
					a.campaignCriteria[i].status = StatusPaused
				}
			}
		}, why: "has a LOCATION criterion (7000) that is not ENABLED"},
		{name: "a paused audience", edit: func(t *testing.T, a *resumeAccount) {
			for i := range a.adGroupCriteria {
				a.adGroupCriteria[i].status = StatusPaused
			}
		}, why: "that is not ENABLED"},
		{name: "presence or interest on a presence brief", edit: func(t *testing.T, a *resumeAccount) {
			a.geoTargetType = geoTargetPresenceOrInterest
		}, why: "location targeting type is \"PRESENCE_OR_INTEREST\""},
		{name: "optimized targeting on", edit: func(t *testing.T, a *resumeAccount) { a.adGroups[0].optimized = true }, why: "has optimized targeting on and this brief asks for it off"},
		{name: "audiences only observed", edit: func(t *testing.T, a *resumeAccount) {
			for i, r := range a.adGroups[0].restrictions {
				if r.TargetingDimension == "AUDIENCE" {
					a.adGroups[0].restrictions[i].BidOnly = true
				}
			}
		}, why: "targeting setting is not the one this brief's targeting needs"},
		{name: "existing ad on another landing page", input: twoGroupResumeInput, edit: func(t *testing.T, a *resumeAccount) {
			ad := a.placedAd(t, "333", "444")
			ad.body = maps.Clone(ad.body)
			ad.body["finalUrls"] = []string{"https://example.org/old"}
			a.ads = []resumeFakeAd{ad}
		}, why: "existing ad 444 points at another landing page"},
		{name: "existing ad with other text", input: twoGroupResumeInput, edit: func(t *testing.T, a *resumeAccount) {
			ad := a.placedAd(t, "333", "444")
			ad.body = maps.Clone(ad.body)
			rda := maps.Clone(ad.body["responsiveDisplayAd"].(map[string]any))
			rda["businessName"] = "Someone else"
			ad.body["responsiveDisplayAd"] = rda
			a.ads = []resumeFakeAd{ad}
		}, why: "existing ad 444 carries other text"},
		{name: "shared budget", edit: func(t *testing.T, a *resumeAccount) { a.sharedBudget = true }, why: "is not a non-shared DAILY budget"},
		{name: "end date changed", input: datedResumeInput, edit: func(t *testing.T, a *resumeAccount) {
			if a.endDateTime == "" {
				t.Fatal("the create sent no end date")
			}
			a.endDateTime = "2026-07-31 23:59:59"
		}, why: "flight dates are not this brief's"},
		{name: "end date added by hand", edit: func(t *testing.T, a *resumeAccount) { a.endDateTime = "2026-07-31 23:59:59" }, why: "flight dates are not this brief's"},
		{name: "one ad group id twice", input: twoGroupResumeInput, edit: func(t *testing.T, a *resumeAccount) { a.adGroups[1].id = a.adGroups[0].id }, why: "returned ad group 333 twice"},
		{name: "existing ad with a mobile landing page", input: twoGroupResumeInput, edit: func(t *testing.T, a *resumeAccount) {
			ad := a.placedAd(t, "333", "444")
			ad.body = maps.Clone(ad.body)
			ad.body["finalMobileUrls"] = []string{"https://example.org/old-mobile"}
			a.ads = []resumeFakeAd{ad}
		}, why: "existing ad 444 points at another landing page"},
		// C9: the resume writes no ad group, so a manual CPC bid that changed since the first
		// attempt, or a group created with none, would finish a group bidding the wrong number.
		{name: "manual CPC bid changed", input: manualCPCResumeInput, edit: func(t *testing.T, a *resumeAccount) {
			if a.adGroups[0].bid != "1500000" {
				t.Fatalf("the create sent bid %q, want 1500000", a.adGroups[0].bid)
			}
			a.adGroups[0].bid = "900000"
		}, why: "CPC bid is not this brief's"},
		{name: "manual CPC bid missing", input: manualCPCResumeInput, edit: func(t *testing.T, a *resumeAccount) { a.adGroups[0].bid = "" }, why: "CPC bid is not this brief's"},
		// C27 part 2: the same for a viewable CPM bid.
		{name: "viewable CPM bid changed", input: viewableCPMResumeInput, edit: func(t *testing.T, a *resumeAccount) {
			if a.adGroups[0].cpmBid != "4000000" {
				t.Fatalf("the create sent CPM bid %q, want 4000000", a.adGroups[0].cpmBid)
			}
			a.adGroups[0].cpmBid = "3000000"
		}, why: "CPM bid is not this brief's"},
		{name: "viewable CPM bid missing", input: viewableCPMResumeInput, edit: func(t *testing.T, a *resumeAccount) { a.adGroups[0].cpmBid = "" }, why: "CPM bid is not this brief's"},
		{name: "budget amount changed", edit: func(t *testing.T, a *resumeAccount) { a.amountMicros += 1_000_000 }, why: "daily amount is not this brief's"},
		{name: "ad group read fails", edit: func(t *testing.T, a *resumeAccount) { a.failSearch = "FROM ad_group WHERE" }, why: "could not read the ad groups"},
		{name: "criteria read fails", edit: func(t *testing.T, a *resumeAccount) { a.failSearch = "FROM ad_group_criterion" }, why: "could not read the ad group criteria"},
		{name: "a named group missing", input: twoGroupResumeInput, edit: func(t *testing.T, a *resumeAccount) { a.adGroups = a.adGroups[:1] }, why: "has 1 ad group(s) and this brief names 2"},
		// G34: the resume writes no campaign field, so a brief with tracking is refused outright.
		{name: "campaign tracking set", input: func(base string) CampaignInput {
			in := resumeInput(base)
			in.Tracking = URLTracking{FinalURLSuffix: "ref=lfx"}
			return in
		}, edit: func(*testing.T, *resumeAccount) {}, why: "cannot be resumed with campaign tracking set"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := tc.input
			if input == nil {
				input = resumeInput
			}
			images := displayImages(t)
			if len(input("x").DisplayAdGroups) > 0 {
				images = twoDisplayGroupImages(t)
			}
			acct := stuckAccount(t, input)
			tc.edit(t, acct)
			s, c, base := newResumeServer(t, acct, images)
			res, err := c.CreateDisplayCampaign(context.Background(), input(base))
			assertResumeRefused(t, res, err, s, tc.why)
		})
	}
}

// #898: once every check has passed, the resume reserves the found campaign on the dispatch's
// claim, and does so before its first write, so a refused reservation costs nothing upstream.
func TestCreateDisplayCampaign_ResumeReservesTheCampaignBeforeItsFirstWrite(t *testing.T) {
	acct := stuckAccount(t, resumeInput)
	s, c, base := newResumeServer(t, acct, displayImages(t))
	in := resumeInput(base)
	var reserved []string
	var writesBefore []int
	in.ReserveCampaignID = func(_ context.Context, id string) error {
		reserved = append(reserved, id)
		writesBefore = append(writesBefore, len(s.mutated()))
		return nil
	}
	if _, err := c.CreateDisplayCampaign(context.Background(), in); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if !slices.Equal(reserved, []string{resumeCampaignID}) {
		t.Errorf("reserved %q, want exactly the found campaign %s", reserved, resumeCampaignID)
	}
	if !slices.Equal(writesBefore, []int{0}) {
		t.Errorf("writes sent before the reservation = %v, want none", writesBefore)
	}
	if got := strings.Join(s.mutated(), ","); got != "assets:mutate,adGroupAds:mutate" {
		t.Errorf("mutates = %s, want the assets and the ad after the reservation", got)
	}
}

// #898: a campaign the claim cannot take, one another brief has adopted above all, is refused
// exactly as a failed check is: no write, campaign_name_taken and a step saying why. So is a
// resume with no claim to reserve on.
func TestCreateDisplayCampaign_ResumeRefusedWhenTheCampaignCannotBeReserved(t *testing.T) {
	for _, tc := range []struct {
		name    string
		reserve func(context.Context, string) error
		why     string
	}{
		{name: "no claim", why: "no dispatch claim to reserve campaign " + resumeCampaignID + " on"},
		{name: "adopted by another brief", reserve: func(context.Context, string) error {
			return fmt.Errorf("reserve: %w", domain.ErrPlatformCampaignAlreadyBound)
		}, why: "campaign " + resumeCampaignID + " is already bound to another campaign row"},
		{name: "claim holds another campaign", reserve: func(context.Context, string) error {
			return fmt.Errorf("reserve: %w", domain.ErrDispatchClaimNotReservable)
		}, why: "is not the campaign this dispatch's claim holds"},
		{name: "database down", reserve: func(context.Context, string) error {
			return errors.New("connection refused")
		}, why: "could not be reserved on this dispatch's claim"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acct := stuckAccount(t, resumeInput)
			s, c, base := newResumeServer(t, acct, displayImages(t))
			in := resumeInput(base)
			in.ReserveCampaignID = tc.reserve
			res, err := c.CreateDisplayCampaign(context.Background(), in)
			assertResumeRefused(t, res, err, s, tc.why)
		})
	}
}

// #898: a reclaimed retry may only finish the campaign its row holds. Finding no campaign of the
// name (it was removed) it creates nothing, and finding another one it resumes nothing.
func TestCreateDisplayCampaign_ReclaimedRetryOnlyFinishesItsOwnCampaign(t *testing.T) {
	t.Run("campaign gone", func(t *testing.T) {
		acct := stuckAccount(t, resumeInput)
		acct.gone = true
		s, c, base := newResumeServer(t, acct, displayImages(t))
		in := resumeInput(base)
		in.DisplayResumeOnly = resumeCampaignID
		res, err := c.CreateDisplayCampaign(context.Background(), in)
		if err == nil || res != nil || !strings.Contains(err.Error(), "no longer in the account") {
			t.Errorf("CreateDisplayCampaign = %v, %v; want (nil, a refusal naming the missing campaign)", res, err)
		}
		if got := s.mutated(); len(got) != 0 {
			t.Errorf("mutates = %q, want none: a reclaimed retry must not create a campaign", got)
		}
	})
	t.Run("another campaign", func(t *testing.T) {
		acct := stuckAccount(t, resumeInput)
		s, c, base := newResumeServer(t, acct, displayImages(t))
		in := resumeInput(base)
		in.DisplayResumeOnly = "99999999999"
		res, err := c.CreateDisplayCampaign(context.Background(), in)
		assertResumeRefused(t, res, err, s, "this retry holds campaign 99999999999")
	})
	t.Run("its own campaign", func(t *testing.T) {
		acct := stuckAccount(t, resumeInput)
		_, c, base := newResumeServer(t, acct, displayImages(t))
		in := resumeInput(base)
		in.DisplayResumeOnly = resumeCampaignID
		if _, err := c.CreateDisplayCampaign(context.Background(), in); err != nil {
			t.Errorf("resume of the row's own campaign: %v", err)
		}
	})
}

// #898: a context done between the reservation and the first write still refuses exactly as a
// failed check does: nothing sent, campaign_name_taken, no campaign id (the orchestrator keeps the
// reservation itself).
func TestCreateDisplayCampaign_ResumeCancelledAfterTheReservationWritesNothing(t *testing.T) {
	acct := stuckAccount(t, resumeInput)
	s, c, base := newResumeServer(t, acct, displayImages(t))
	in := resumeInput(base)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	in.ReserveCampaignID = func(context.Context, string) error { cancel(); return nil }
	res, err := c.CreateDisplayCampaign(ctx, in)
	assertResumeRefused(t, res, err, s, "the context was done before the first write")
}

// #898: a resume whose checks fail never reserves anything, so a campaign it would not write to
// is never bound to the claim.
func TestCreateDisplayCampaign_ResumeRefusedByACheckReservesNothing(t *testing.T) {
	acct := stuckAccount(t, resumeInput)
	acct.status = StatusEnabled
	s, c, base := newResumeServer(t, acct, displayImages(t))
	in := resumeInput(base)
	called := false
	in.ReserveCampaignID = func(context.Context, string) error { called = true; return nil }
	res, err := c.CreateDisplayCampaign(context.Background(), in)
	assertResumeRefused(t, res, err, s, "is not PAUSED")
	if called {
		t.Error("a resume refused by a check must not reserve the campaign")
	}
}

// Off, the default, the create is refused exactly as before #839 and the account is not read
// past the check that found the campaign.
func TestCreateDisplayCampaign_ResumeOffKeepsTheRefusal(t *testing.T) {
	acct := stuckAccount(t, resumeInput)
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

func twoGroupResumeInput(base string) CampaignInput {
	in := twoDisplayGroupInput(base)
	in.DisplayResume = true
	in.ReserveCampaignID = acceptReservation
	return in
}

// editField sets key in the value object field of every criterion that has one.
func editField(t *testing.T, crs []resumeFakeCriterion, field, key string, v any) {
	t.Helper()
	n := 0
	for i := range crs {
		if obj, ok := crs[i].fields[field].(map[string]any); ok {
			obj = maps.Clone(obj)
			obj[key] = v
			crs[i].fields[field] = obj
			n++
		}
	}
	if n == 0 {
		t.Fatalf("no criterion carries %s", field)
	}
}

// editTop sets a top-level field of every criterion of the type.
func editTop(t *testing.T, crs []resumeFakeCriterion, typ, key string, v any) {
	t.Helper()
	n := 0
	for i := range crs {
		if crs[i].typ == typ {
			crs[i].fields[key] = v
			n++
		}
	}
	if n == 0 {
		t.Fatalf("no %s criterion", typ)
	}
}

func dateField(name, v string) string {
	if v == "" {
		return ""
	}
	return `,"` + name + `":` + jsonQuote(v)
}

func datedResumeInput(base string) CampaignInput {
	in := resumeInput(base)
	in.StartDate, in.EndDate = "2026-06-17", "2026-06-20"
	return in
}

// A dated resume whose flight is the campaign's goes ahead: the dates are compared, not
// merely present.
func TestCreateDisplayCampaign_ResumeKeepsAMatchingFlight(t *testing.T) {
	acct := stuckAccount(t, datedResumeInput)
	_, c, base := newResumeServer(t, acct, displayImages(t))
	if _, err := c.CreateDisplayCampaign(context.Background(), datedResumeInput(base)); err != nil {
		t.Fatalf("resume: %v", err)
	}
}

// Google stores bid_modifier as a float32: a modifier read back at that precision is the one
// the create sent.
func TestBidValueComparesAtFloat32Precision(t *testing.T) {
	sent, read := 1.23456789, float64(float32(1.23456789))
	if bidValue(&sent) != bidValue(&read) {
		t.Errorf("bidValue(%v) = %q, bidValue(%v) = %q, want equal", sent, bidValue(&sent), read, bidValue(&read))
	}
	other := 1.2346
	if bidValue(&sent) == bidValue(&other) {
		t.Errorf("bidValue must still tell %v from %v", sent, other)
	}
	if one, zero := 1.0, 0.0; bidValue(nil) != bidValue(&one) || bidValue(&zero) == bidValue(nil) {
		t.Error("no modifier and 1.0 must render alike, and the 0 opt-out apart")
	}
}

// C9: a manual-CPC group whose bid is this brief's resumes, and the ad lands on it.
func TestCreateDisplayCampaign_ResumeKeepsAMatchingManualCPCBid(t *testing.T) {
	acct := stuckAccount(t, manualCPCResumeInput)
	s, c, base := newResumeServer(t, acct, displayImages(t))
	if _, err := c.CreateDisplayCampaign(context.Background(), manualCPCResumeInput(base)); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if got, want := strings.Join(s.mutated(), ","), "assets:mutate,adGroupAds:mutate"; got != want {
		t.Errorf("mutates = %s, want %s", got, want)
	}
}

func TestCreateDisplayCampaign_ResumeKeepsAMatchingViewableCPMBid(t *testing.T) {
	acct := stuckAccount(t, viewableCPMResumeInput)
	s, c, base := newResumeServer(t, acct, displayImages(t))
	if _, err := c.CreateDisplayCampaign(context.Background(), viewableCPMResumeInput(base)); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if got, want := strings.Join(s.mutated(), ","), "assets:mutate,adGroupAds:mutate"; got != want {
		t.Errorf("mutates = %s, want %s", got, want)
	}
}

// The resume selects ad_group.cpm_bid_micros only when the brief carries a CPM bid, so every other
// resume sends the query it sent before C27 part 2.
func TestCreateDisplayCampaign_ResumeSelectsTheCPMBidOnlyWhenAsked(t *testing.T) {
	for name, tc := range map[string]struct {
		input func(string) CampaignInput
		want  bool
	}{
		"automated":    {resumeInput, false},
		"manual cpc":   {manualCPCResumeInput, false},
		"viewable cpm": {viewableCPMResumeInput, true},
	} {
		t.Run(name, func(t *testing.T) {
			acct := stuckAccount(t, tc.input)
			s, c, base := newResumeServer(t, acct, displayImages(t))
			if _, err := c.CreateDisplayCampaign(context.Background(), tc.input(base)); err != nil {
				t.Fatalf("resume: %v", err)
			}
			if !s.searched("FROM ad_group WHERE") {
				t.Fatal("the resume read no ad groups")
			}
			if got := s.searched("ad_group.cpm_bid_micros"); got != tc.want {
				t.Errorf("selects cpm_bid_micros = %v, want %v", got, tc.want)
			}
		})
	}
}
