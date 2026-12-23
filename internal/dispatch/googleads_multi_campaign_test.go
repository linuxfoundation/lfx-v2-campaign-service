// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/utm"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// cs-2 of the multi-campaign-per-event plan: a second Google campaign on one slot, labelled by
// funnel stage and tactic. Every Google name — budget, campaign and ad group — is composed from
// the CLAIMED ROW (slot version and stored labels, carried on the dispatch context), so slot 1
// and every unlabelled row keep their exact legacy names, and slot 2 never composes a name slot 1
// holds. That last property is what keeps every name-keyed path (DUPLICATE_CAMPAIGN_NAME, the
// budget reuse after DUPLICATE_NAME, adoptExisting) from binding slot 2 to slot 1.

// googleWire is a fake Google Ads API that records every name the dispatcher sends and every
// GAQL search it runs. Unless overridden, budgets, campaigns, ad groups and ads all succeed
// and searches find nothing.
type googleWire struct {
	mu            sync.Mutex
	budgetNames   []string
	campaignNames []string
	adGroupNames  []string
	searches      []string
	finalURLs     []string
	campaignSeq   int

	// search answers one GAQL query body; nil means "nothing found".
	search func(query string) string
	// budget and campaign, when set, answer those mutates instead of the default success.
	budget   http.HandlerFunc
	campaign http.HandlerFunc

	// labelNames are the identity labels created (labels:mutate) and labelAttaches the campaigns
	// they were attached to (campaignLabels:mutate), #786. attach, when set, answers the attach.
	labelNames    []string
	labelAttaches []string
	attach        http.HandlerFunc
}

func createNameFrom(body []byte) string {
	var req struct {
		Operations []struct {
			Create struct {
				Name string `json:"name"`
			} `json:"create"`
		} `json:"operations"`
	}
	if json.Unmarshal(body, &req) != nil || len(req.Operations) == 0 {
		return ""
	}
	return req.Operations[0].Create.Name
}

func finalURLsFrom(body []byte) []string {
	var req struct {
		Operations []struct {
			Create struct {
				Ad struct {
					FinalUrls []string `json:"finalUrls"`
				} `json:"ad"`
			} `json:"create"`
		} `json:"operations"`
	}
	if json.Unmarshal(body, &req) != nil {
		return nil
	}
	var out []string
	for _, op := range req.Operations {
		out = append(out, op.Create.Ad.FinalUrls...)
	}
	return out
}

func (g *googleWire) dispatcher(t *testing.T) *GoogleAdsDispatcher {
	t.Helper()
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"access_token":"tok","expires_in":3600,"token_type":"Bearer"}`)
	}))
	t.Cleanup(tokenSrv.Close)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "googleAds:search"):
			g.mu.Lock()
			g.searches = append(g.searches, string(body))
			answer := g.search
			g.mu.Unlock()
			if answer != nil {
				_, _ = io.WriteString(w, answer(string(body)))
				return
			}
			_, _ = io.WriteString(w, `{"results":[]}`)
		case strings.HasSuffix(r.URL.Path, "campaignBudgets:mutate"):
			g.mu.Lock()
			g.budgetNames = append(g.budgetNames, createNameFrom(body))
			h := g.budget
			g.mu.Unlock()
			if h != nil {
				h(w, r)
				return
			}
			_, _ = io.WriteString(w, `{"results":[{"resourceName":"customers/1234567890/campaignBudgets/111"}]}`)
		case strings.HasSuffix(r.URL.Path, "campaigns:mutate"):
			g.mu.Lock()
			g.campaignNames = append(g.campaignNames, createNameFrom(body))
			g.campaignSeq++
			id := 2000 + g.campaignSeq
			h := g.campaign
			g.mu.Unlock()
			if h != nil {
				h(w, r)
				return
			}
			_, _ = io.WriteString(w, `{"results":[{"resourceName":"customers/1234567890/campaigns/`+strconv.Itoa(id)+`"}]}`)
		case strings.HasSuffix(r.URL.Path, "/campaignLabels:mutate"):
			var req struct {
				Operations []struct {
					Create struct {
						Campaign string `json:"campaign"`
					} `json:"create"`
				} `json:"operations"`
			}
			_ = json.Unmarshal(body, &req)
			g.mu.Lock()
			for _, op := range req.Operations {
				g.labelAttaches = append(g.labelAttaches, op.Create.Campaign)
			}
			h := g.attach
			g.mu.Unlock()
			if h != nil {
				h(w, r)
				return
			}
			campaign := ""
			if len(req.Operations) > 0 {
				campaign = req.Operations[0].Create.Campaign[strings.LastIndex(req.Operations[0].Create.Campaign, "/")+1:]
			}
			_, _ = io.WriteString(w, `{"results":[{"resourceName":"customers/1234567890/campaignLabels/`+campaign+`~77"}]}`)
		case strings.HasSuffix(r.URL.Path, "/labels:mutate"):
			g.mu.Lock()
			g.labelNames = append(g.labelNames, createNameFrom(body))
			g.mu.Unlock()
			_, _ = io.WriteString(w, `{"results":[{"resourceName":"customers/1234567890/labels/77"}]}`)
		case strings.HasSuffix(r.URL.Path, "adGroups:mutate"):
			g.mu.Lock()
			g.adGroupNames = append(g.adGroupNames, createNameFrom(body))
			g.mu.Unlock()
			_, _ = io.WriteString(w, `{"results":[{"resourceName":"customers/1234567890/adGroups/333"}]}`)
		case strings.HasSuffix(r.URL.Path, "adGroupAds:mutate"):
			g.mu.Lock()
			g.finalURLs = append(g.finalURLs, finalURLsFrom(body)...)
			g.mu.Unlock()
			_, _ = io.WriteString(w, `{"results":[{"resourceName":"customers/1234567890/adGroupAds/333~444"}]}`)
		default:
			http.Error(w, "unexpected "+r.URL.Path, http.StatusNotFound)
		}
	}))
	t.Cleanup(apiSrv.Close)
	return NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{},
		googleads.WithTokenURL(tokenSrv.URL), googleads.WithBaseURL(apiSrv.URL))
}

func (g *googleWire) names() (budgets, campaigns, adGroups []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.budgetNames...), append([]string(nil), g.campaignNames...), append([]string(nil), g.adGroupNames...)
}

// googleSlotCtx is the dispatch context the orchestrator builds for a claimed row: its slot
// version and, when row is non-nil, its stored labels.
func googleSlotCtx(slot int, row *model.Campaign) context.Context {
	ctx := model.WithDispatchSlotVersion(context.Background(), slot)
	if row != nil {
		ctx = model.WithDispatchLabels(ctx, row)
	}
	return ctx
}

func labelledRow(stage model.FunnelStage, tactic *model.Tactic) *model.Campaign {
	return &model.Campaign{FunnelStage: &stage, Tactic: tactic}
}

// AC 11 and AC 12 (Google): literal golden budget, campaign and ad group names per claimed row.
//   - An unlabelled (legacy) row on slot 1 — or a context with no labels at all — composes the
//     names every Google campaign had before this change, byte for byte.
//   - A labelled row puts its stage token and tactic in their own segments before the suffix:
//     the exact 7-segment `LFX | <kind> | <project> | <event> | <stage> | <tactic> | <suffix>`.
//   - Slot 2+ extends the suffix to `<brief>-<n>` on all three names.
//   - Each row is dispatched twice: a retry of the same row composes the same names.
func TestGoogleAds_NamesComeFromTheClaimedRow(t *testing.T) {
	retargeting := model.TacticRetargeting
	prospecting := model.TacticProspecting
	contentPromotion := model.TacticContentPromotion
	unlisted := model.Tactic("retarget | BoFU")
	const head = "cncf | KubeCon NA 2026"
	for _, tc := range []struct {
		name                            string
		slot                            int
		row                             *model.Campaign
		wantBudget, wantCamp, wantAdGrp string
		wantSegments                    int
	}{
		{"legacy row, slot 1: the pre-label names, byte for byte", model.FirstSlotVersion, &model.Campaign{},
			"LFX | Budget | cncf | KubeCon NA 2026 | brief-1",
			"LFX | Search Campaign | cncf | KubeCon NA 2026 | brief-1",
			"LFX | Ad Group | cncf | KubeCon NA 2026 | brief-1", 5},
		{"no labels on the context at all: the same legacy names", model.FirstSlotVersion, nil,
			"LFX | Budget | cncf | KubeCon NA 2026 | brief-1",
			"LFX | Search Campaign | cncf | KubeCon NA 2026 | brief-1",
			"LFX | Ad Group | cncf | KubeCon NA 2026 | brief-1", 5},
		{"legacy row, slot 2: only the slot suffix changes", 2, &model.Campaign{},
			"LFX | Budget | cncf | KubeCon NA 2026 | brief-1-2",
			"LFX | Search Campaign | cncf | KubeCon NA 2026 | brief-1-2",
			"LFX | Ad Group | cncf | KubeCon NA 2026 | brief-1-2", 5},
		{"labelled row, slot 1: stage and tactic, bare brief id", model.FirstSlotVersion, labelledRow(model.FunnelStageTop, &prospecting),
			"LFX | Budget | " + head + " | ToFU | prospecting | brief-1",
			"LFX | Search Campaign | " + head + " | ToFU | prospecting | brief-1",
			"LFX | Ad Group | " + head + " | ToFU | prospecting | brief-1", 7},
		{"labelled row, slot 2: stage, tactic and the slot suffix", 2, labelledRow(model.FunnelStageMid, &retargeting),
			"LFX | Budget | cncf | KubeCon NA 2026 | MoFU | retargeting | brief-1-2",
			"LFX | Search Campaign | cncf | KubeCon NA 2026 | MoFU | retargeting | brief-1-2",
			"LFX | Ad Group | cncf | KubeCon NA 2026 | MoFU | retargeting | brief-1-2", 7},
		{"stage without a tactic, slot 3: no empty tactic segment", 3, labelledRow(model.FunnelStageLower, nil),
			"LFX | Budget | cncf | KubeCon NA 2026 | BoFU | brief-1-3",
			"LFX | Search Campaign | cncf | KubeCon NA 2026 | BoFU | brief-1-3",
			"LFX | Ad Group | cncf | KubeCon NA 2026 | BoFU | brief-1-3", 6},
		{"content-promotion is written content-promo (keeps the pipeline's Motion parser off it)", 2, labelledRow(model.FunnelStageTop, &contentPromotion),
			"LFX | Budget | cncf | KubeCon NA 2026 | ToFU | content-promo | brief-1-2",
			"LFX | Search Campaign | cncf | KubeCon NA 2026 | ToFU | content-promo | brief-1-2",
			"LFX | Ad Group | cncf | KubeCon NA 2026 | ToFU | content-promo | brief-1-2", 7},
		{"an unlisted stored tactic never reaches the name", 2, labelledRow(model.FunnelStageTop, &unlisted),
			"LFX | Budget | cncf | KubeCon NA 2026 | ToFU | brief-1-2",
			"LFX | Search Campaign | cncf | KubeCon NA 2026 | ToFU | brief-1-2",
			"LFX | Ad Group | cncf | KubeCon NA 2026 | ToFU | brief-1-2", 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := &googleWire{}
			d := wire.dispatcher(t)
			for attempt := 1; attempt <= 2; attempt++ {
				camp, err := d.Dispatch(googleSlotCtx(tc.slot, tc.row), testBrief(), model.ProviderGoogleAds, json.RawMessage(`{"googleAdsConfig":{"budget":50}}`))
				if err != nil {
					t.Fatalf("attempt %d: Dispatch: %v", attempt, err)
				}
				if camp.CampaignName != tc.wantCamp {
					t.Errorf("attempt %d: row campaign name %q, want %q", attempt, camp.CampaignName, tc.wantCamp)
				}
			}
			budgets, camps, adGroups := wire.names()
			for _, got := range [][]string{budgets, camps, adGroups} {
				if len(got) != 2 {
					t.Fatalf("names sent = %v / %v / %v, want each sent once per attempt", budgets, camps, adGroups)
				}
			}
			for i := 0; i < 2; i++ {
				if budgets[i] != tc.wantBudget {
					t.Errorf("attempt %d: budget name %q, want %q", i+1, budgets[i], tc.wantBudget)
				}
				if camps[i] != tc.wantCamp {
					t.Errorf("attempt %d: campaign name %q, want %q", i+1, camps[i], tc.wantCamp)
				}
				if adGroups[i] != tc.wantAdGrp {
					t.Errorf("attempt %d: ad group name %q, want %q", i+1, adGroups[i], tc.wantAdGrp)
				}
			}
			if n := len(strings.Split(camps[0], " | ")); n != tc.wantSegments {
				t.Errorf("campaign name %q has %d segments, want %d", camps[0], n, tc.wantSegments)
			}
		})
	}
}

// Search, Demand Gen and the other channels stay separate slots (variants); a slot-2 Demand Gen
// campaign carries the slot suffix and labels on its own channel's budget and campaign names.
func TestGoogleAds_Slot2DemandGenNamesCarryTheSlotAndLabels(t *testing.T) {
	wire := &googleWire{}
	d := wire.dispatcher(t)
	keyword := model.TacticKeyword
	_, err := d.Dispatch(googleSlotCtx(2, labelledRow(model.FunnelStageTop, &keyword)), testBrief(), model.ProviderGoogleAds,
		json.RawMessage(`{"googleAdsConfig":{"budget":50,"channel":"demand-gen"}}`))
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	budgets, camps, _ := wire.names()
	if len(budgets) != 1 || budgets[0] != "LFX | DemandGen Budget | cncf | KubeCon NA 2026 | ToFU | keyword | brief-1-2" {
		t.Errorf("budget names = %q", budgets)
	}
	if len(camps) != 1 || camps[0] != "LFX | DemandGen Campaign | cncf | KubeCon NA 2026 | ToFU | keyword | brief-1-2" {
		t.Errorf("campaign names = %q", camps)
	}
}

const slot1CampaignName = "LFX | Search Campaign | cncf | KubeCon NA 2026 | brief-1"

// gaqlNames reports whether a GAQL search asks for exactly this name literal, quoted as the
// client quotes it, so a test can tell `... | brief-1'` (slot 1) from `... | brief-1-2'` (slot 2),
// whose name extends it.
func gaqlNames(query, name string) bool {
	return strings.Contains(query, "'"+name+"'")
}

// AC 10 (Google): slot 2 never binds to slot 1 by name — for an UNLABELLED slot 2, whose name
// differs from slot 1's only by the slot suffix, as much as for a labelled one.
//   - adoptExisting looks up SLOT 2's name, so slot 1's live campaign (found only under its own
//     name) is not adopted as slot 2; the control dispatch on slot 1 does adopt it.
//   - a DUPLICATE_CAMPAIGN_NAME on slot 2 means a prior SLOT 2 attempt: the partial it returns
//     names slot 2's campaign and carries no upstream id — never slot 1's 999.
func TestGoogleAds_Slot2NeverBindsSlot1ByName(t *testing.T) {
	slot1Row := `{"results":[{"campaign":{"id":"999","name":"` + slot1CampaignName + `","status":"ENABLED","resourceName":"customers/1234567890/campaigns/999"}}]}`
	answer := func(q string) string {
		if gaqlNames(q, slot1CampaignName) {
			return slot1Row
		}
		return `{"results":[]}`
	}
	cfg := json.RawMessage(`{"googleAdsConfig":{"budget":50,"adoptExisting":true}}`)

	t.Run("control: slot 1 adopts the campaign that carries its name", func(t *testing.T) {
		wire := &googleWire{search: answer}
		camp, err := wire.dispatcher(t).Dispatch(googleSlotCtx(model.FirstSlotVersion, &model.Campaign{}), testBrief(), model.ProviderGoogleAds, cfg)
		if err != nil || camp == nil || camp.PlatformCampaignID != "999" {
			t.Fatalf("slot 1 = %+v, %v; want slot 1's campaign 999 adopted", camp, err)
		}
	})

	retargeting := model.TacticRetargeting
	for _, row := range []struct {
		name      string
		row       *model.Campaign
		slot2Name string
	}{
		{"unlabelled slot 2", &model.Campaign{}, slot1CampaignName + "-2"},
		{"labelled slot 2", labelledRow(model.FunnelStageMid, &retargeting),
			"LFX | Search Campaign | cncf | KubeCon NA 2026 | MoFU | retargeting | brief-1-2"},
	} {
		t.Run(row.name+": adoptExisting creates instead of adopting slot 1", func(t *testing.T) {
			wire := &googleWire{search: answer}
			camp, err := wire.dispatcher(t).Dispatch(googleSlotCtx(2, row.row), testBrief(), model.ProviderGoogleAds, cfg)
			if err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			if camp.PlatformCampaignID == "999" {
				t.Fatal("slot 2 adopted slot 1's campaign 999")
			}
			if camp.CampaignName != row.slot2Name {
				t.Errorf("campaign name %q, want %q", camp.CampaignName, row.slot2Name)
			}
			wire.mu.Lock()
			defer wire.mu.Unlock()
			if len(wire.searches) == 0 || !gaqlNames(wire.searches[0], row.slot2Name) {
				t.Errorf("the adoption lookup searched %q, want slot 2's name %q", wire.searches, row.slot2Name)
			}
		})

		t.Run(row.name+": DUPLICATE_CAMPAIGN_NAME reports slot 2, not slot 1", func(t *testing.T) {
			wire := &googleWire{search: answer, campaign: googleadsError("campaignError", "DUPLICATE_CAMPAIGN_NAME")}
			camp, err := wire.dispatcher(t).Dispatch(googleSlotCtx(2, row.row), testBrief(), model.ProviderGoogleAds, cfg)
			if err == nil || !strings.Contains(err.Error(), "DUPLICATE_CAMPAIGN_NAME") {
				t.Fatalf("err = %v, want the duplicate reported", err)
			}
			if camp == nil {
				t.Fatal("a duplicate name may exist upstream: the partial must be returned so the claim is retained")
			}
			if camp.PlatformCampaignID != "" {
				t.Errorf("partial bound upstream id %q; a slot 2 duplicate must not bind any campaign, least of all slot 1's", camp.PlatformCampaignID)
			}
			if camp.CampaignName != row.slot2Name {
				t.Errorf("partial names %q, want slot 2's %q", camp.CampaignName, row.slot2Name)
			}
			if !strings.Contains(err.Error(), `"`+row.slot2Name+`"`) || strings.Contains(err.Error(), `"`+slot1CampaignName+`"`) {
				t.Errorf("the duplicate error must name slot 2's campaign only: %v", err)
			}
		})
	}
}

// googleadsError answers a mutate with a GoogleAdsFailure carrying one error code.
func googleadsError(category, code string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"code":3,"status":"INVALID_ARGUMENT","details":[`+
			`{"@type":"type.googleapis.com/google.ads.googleads.v26.errors.GoogleAdsFailure",`+
			`"errors":[{"errorCode":{"`+category+`":"`+code+`"},"message":"boom"}]}]}}`)
	}
}

// The budget name is unique per slot, so the reuse after a DUPLICATE_NAME looks up SLOT 2's
// budget only: an orphan budget found under slot 1's name is never attached to slot 2's campaign.
func TestGoogleAds_BudgetNameIsUniquePerSlot(t *testing.T) {
	const slot1Budget = "LFX | Budget | cncf | KubeCon NA 2026 | brief-1"
	const slot2Budget = "LFX | Budget | cncf | KubeCon NA 2026 | brief-1-2"
	orphan := `{"results":[{"campaignBudget":{"resourceName":"customers/1234567890/campaignBudgets/777","id":"777","name":"` +
		slot1Budget + `","amountMicros":"50000000","status":"ENABLED","explicitlyShared":false,"referenceCount":"0"}}]}`
	wire := &googleWire{
		budget: googleadsError("campaignBudgetError", "DUPLICATE_NAME"),
		search: func(q string) string {
			if gaqlNames(q, slot1Budget) {
				return orphan
			}
			return `{"results":[]}`
		},
	}
	camp, err := wire.dispatcher(t).Dispatch(googleSlotCtx(2, &model.Campaign{}), testBrief(), model.ProviderGoogleAds,
		json.RawMessage(`{"googleAdsConfig":{"budget":50}}`))
	if err == nil {
		t.Fatal("slot 2's budget name was refused and no budget of THAT name is visible: the dispatch must not succeed")
	}
	budgets, camps, _ := wire.names()
	if len(budgets) != 1 || budgets[0] != slot2Budget {
		t.Errorf("budget create names = %q, want slot 2's %q", budgets, slot2Budget)
	}
	if len(camps) != 0 {
		t.Errorf("a campaign was attempted (%q) on a budget slot 2 does not own", camps)
	}
	if camp != nil && camp.PlatformCampaignID != "" {
		t.Errorf("partial bound %q", camp.PlatformCampaignID)
	}
	wire.mu.Lock()
	defer wire.mu.Unlock()
	for _, q := range wire.searches {
		if gaqlNames(q, slot1Budget) {
			t.Errorf("slot 2 looked up slot 1's budget name: %s", q)
		}
	}
	// The first BUDGET search is the reuse lookup; the client's pre-write campaign-name check
	// (#540) reads FROM campaign before it.
	var budgetSearches []string
	for _, q := range wire.searches {
		if strings.Contains(q, "FROM campaign_budget") {
			budgetSearches = append(budgetSearches, q)
		}
	}
	if len(budgetSearches) == 0 || !gaqlNames(budgetSearches[0], slot2Budget) {
		t.Errorf("the budget reuse lookup = %q, want it to search slot 2's name %q", budgetSearches, slot2Budget)
	}
}

// AC 18 / N1: utm_campaign does not move with the slot. It is event-level attribution: the slug
// when set, else the event name, on slot 1 and slot 2 alike. (The last-resort fallback, for an
// input with neither, is unreachable from the dispatcher — a brief without an event name is
// refused — so the client test TestUTMCampaignFallbackIsTheBareBriefID pins it.)
func TestGoogleAds_UTMCampaignDoesNotMoveWithTheSlot(t *testing.T) {
	noSlug := testBrief()
	noSlug.EventSlug = ""
	for _, tc := range []struct {
		name  string
		brief *model.CampaignBrief
		slot  int
		want  string
	}{
		{"no slug, slot 1: the event name", noSlug, model.FirstSlotVersion, "KubeCon NA 2026"},
		{"no slug, slot 2: the event name", noSlug, 2, "KubeCon NA 2026"},
		{"slug set, slot 1", testBrief(), model.FirstSlotVersion, "kubecon-na-2026"},
		{"slug set, slot 2", testBrief(), 2, "kubecon-na-2026"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := &googleWire{}
			mid := model.TacticKeyword
			if _, err := wire.dispatcher(t).Dispatch(googleSlotCtx(tc.slot, labelledRow(model.FunnelStageMid, &mid)), tc.brief, model.ProviderGoogleAds,
				json.RawMessage(`{"googleAdsConfig":{"budget":50}}`)); err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			wire.mu.Lock()
			defer wire.mu.Unlock()
			if len(wire.finalURLs) == 0 {
				t.Fatal("no ad final URL was sent")
			}
			for _, raw := range wire.finalURLs {
				u, err := url.Parse(raw)
				if err != nil {
					t.Fatalf("final URL %q: %v", raw, err)
				}
				if got := u.Query().Get("utm_campaign"); got != tc.want {
					t.Errorf("utm_campaign = %q, want %q (%s)", got, tc.want, raw)
				}
			}
		})
	}
}

// #697/#786: a caller's convention name reaches Google as the campaign's name UNCHANGED (8 segments,
// no suffix), and so does utm_term; the budget and the ad group keep the short brief id and slot
// version, and the campaign's identity is the label `lfx:<brief>:<channel>:<slot>`, created and
// attached right after the campaign.
func TestGoogleAds_ConventionNameReachesGoogle(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsCleanCampaignNamesEnabled, "true")
	const base = "Events | KubeCon NA 2026 | NA | Conversions | Prospecting | Search | CNCF | BoFU"
	wire := &googleWire{}
	d := wire.dispatcher(t)
	c, err := d.Dispatch(googleSlotCtx(2, nil), testBrief(), model.ProviderGoogleAds,
		json.RawMessage(`{"googleAdsConfig":{"budget":50,"channel":"search","campaignName":"`+base+`"}}`))
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	budgets, camps, adGroups := wire.names()
	if len(camps) != 1 || camps[0] != base {
		t.Errorf("campaign names = %q, want exactly %q", camps, base)
	}
	if c.CampaignName != base {
		t.Errorf("row campaign name = %q, want %q", c.CampaignName, base)
	}
	if len(budgets) != 1 || budgets[0] != base+" | Budget | brief1-2" {
		t.Errorf("budget names = %q", budgets)
	}
	if len(adGroups) != 1 || adGroups[0] != base+" | Ad Group | brief1-2" {
		t.Errorf("ad group names = %q", adGroups)
	}
	wire.mu.Lock()
	defer wire.mu.Unlock()
	if len(wire.labelNames) != 1 || wire.labelNames[0] != "lfx:brief-1:search:2" {
		t.Errorf("labels created = %q, want [lfx:brief-1:search:2]", wire.labelNames)
	}
	if len(wire.labelAttaches) != 1 || wire.labelAttaches[0] != "customers/1234567890/campaigns/"+c.PlatformCampaignID {
		t.Errorf("label attached to %q, want campaign %s", wire.labelAttaches, c.PlatformCampaignID)
	}
	for _, raw := range wire.finalURLs {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("final URL %q: %v", raw, err)
		}
		if got, want := u.Query().Get("utm_term"), utm.CampaignNameTerm(base); got != want {
			t.Errorf("utm_term = %q, want %q (no brief-id tail)", got, want)
		}
	}
}

// #786 behind GOOGLE_ADS_CLEAN_CAMPAIGN_NAMES_ENABLED: with the flag unset or anything but exactly
// "true", a convention-named create is exactly as before #786. Every name keeps the suffix, so does
// utm_term, no label is created or attached, and two channels sent one name still get two campaigns.
func TestGoogleAds_CleanNamesFlagOffKeepsSuffixedNames(t *testing.T) {
	const base = "Events | KubeCon NA 2026 | NA | Conversions | Prospecting | Search | CNCF | BoFU"
	for _, env := range []string{"", "false", "TRUE", "1"} {
		t.Run("env="+env, func(t *testing.T) {
			t.Setenv(constants.EnvGoogleAdsCleanCampaignNamesEnabled, env)
			wire := &googleWire{}
			d := wire.dispatcher(t)
			for _, channel := range []string{"search", "demand-gen"} {
				if _, err := d.Dispatch(googleSlotCtx(2, nil), testBrief(), model.ProviderGoogleAds,
					json.RawMessage(`{"googleAdsConfig":{"budget":50,"channel":"`+channel+`","campaignName":"`+base+`"}}`)); err != nil {
					t.Fatalf("Dispatch %s: %v", channel, err)
				}
			}
			budgets, camps, adGroups := wire.names()
			if want := []string{base + " | brief1-2", base + " | brief1-demand-gen-2"}; strings.Join(camps, ",") != strings.Join(want, ",") {
				t.Errorf("campaign names = %q, want %q", camps, want)
			}
			if len(budgets) != 2 || budgets[0] != base+" | Budget | brief1-2" {
				t.Errorf("budget names = %q", budgets)
			}
			if len(adGroups) == 0 || adGroups[0] != base+" | Ad Group | brief1-2" {
				t.Errorf("ad group names = %q", adGroups)
			}
			wire.mu.Lock()
			defer wire.mu.Unlock()
			if len(wire.labelNames) != 0 || len(wire.labelAttaches) != 0 {
				t.Errorf("labels created %q, attached %q, want none with the flag off", wire.labelNames, wire.labelAttaches)
			}
			terms := map[string]bool{}
			for _, raw := range wire.finalURLs {
				u, err := url.Parse(raw)
				if err != nil {
					t.Fatalf("final URL %q: %v", raw, err)
				}
				terms[u.Query().Get("utm_term")] = true
			}
			if want := utm.CampaignNameTerm(base + " | brief1-2"); !terms[want] || terms[utm.CampaignNameTerm(base)] {
				t.Errorf("utm_terms = %v, want the suffixed name's %q and never the clean name's", terms, want)
			}
		})
	}
}

// #786, flag off after it was on: a live campaign holding the bare campaignName may be this slot's
// clean-named campaign. With no label call (they are unprobed), a create or an adoptExisting
// meeting it is refused before any write, so turning the flag off never runs a second campaign.
func TestGoogleAds_CleanNamesFlagOffRefusesAHeldCleanName(t *testing.T) {
	const base = "Events | KubeCon NA 2026 | NA | Conversions | Prospecting | Search | CNCF | BoFU"
	for _, adopt := range []bool{false, true} {
		t.Run(fmt.Sprintf("adoptExisting=%v", adopt), func(t *testing.T) {
			t.Setenv(constants.EnvGoogleAdsCleanCampaignNamesEnabled, "")
			var mu sync.Mutex
			var labelQueries []string
			wire := &googleWire{search: func(q string) string {
				if strings.Contains(q, "label") {
					mu.Lock()
					labelQueries = append(labelQueries, q)
					mu.Unlock()
				}
				if strings.Contains(q, "FROM campaign WHERE campaign.name = '"+base+"'") {
					return `{"results":[{"campaign":{"resourceName":"customers/1234567890/campaigns/4242","id":"4242","name":` + string(mustJSON(base)) + `,"status":"PAUSED"}}]}`
				}
				return `{"results":[]}`
			}}
			d := wire.dispatcher(t)
			c, err := d.Dispatch(googleSlotCtx(1, nil), testBrief(), model.ProviderGoogleAds,
				json.RawMessage(fmt.Sprintf(`{"googleAdsConfig":{"budget":50,"channel":"search","adoptExisting":%v,"campaignName":"%s"}}`, adopt, base)))
			var refusal *domain.PreflightRefusal
			if !errors.As(err, &refusal) || !strings.Contains(err.Error(), "campaign 4242 already carries this campaignName") {
				t.Fatalf("err = %v, want a refusal naming campaign 4242", err)
			}
			if c != nil && c.PlatformCampaignID != "" {
				t.Errorf("bound to campaign %q, want none", c.PlatformCampaignID)
			}
			if budgets, camps, _ := wire.names(); len(budgets) != 0 || len(camps) != 0 {
				t.Errorf("budgets %q, campaigns %q: the refused create must write nothing", budgets, camps)
			}
			wire.mu.Lock()
			defer wire.mu.Unlock()
			mu.Lock()
			defer mu.Unlock()
			if len(wire.labelNames) != 0 || len(wire.labelAttaches) != 0 || len(labelQueries) != 0 {
				t.Errorf("label creates %q, attaches %q, queries %q: flag off makes no label call", wire.labelNames, wire.labelAttaches, labelQueries)
			}
		})
	}
}

// #786: two channels of one brief sent the same convention name compose the same campaign name, so
// the second meets the first's campaign carrying the first channel's label and is refused before
// any write; two channels with different names each get their own label.
func TestGoogleAds_ConventionNameChannelsNeedDistinctNames(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsCleanCampaignNamesEnabled, "true")
	const base = "Events | KubeCon NA 2026 | NA | Conversions | Prospecting | Search | CNCF | BoFU"
	wire := &googleWire{}
	// The account remembers what this wire created: a campaign named by the first create, carrying
	// the label that create attached.
	wire.search = func(q string) string {
		wire.mu.Lock()
		defer wire.mu.Unlock()
		switch {
		case strings.Contains(q, "FROM campaign WHERE campaign.name"):
			for i, name := range wire.campaignNames {
				if strings.Contains(q, "campaign.name = '"+name+"'") {
					id := strconv.Itoa(2001 + i)
					return `{"results":[{"campaign":{"resourceName":"customers/1234567890/campaigns/` + id + `","id":"` + id + `","name":` + string(mustJSON(name)) + `,"status":"PAUSED"}}]}`
				}
			}
		case strings.Contains(q, "FROM campaign_label WHERE campaign.id = 2001") && len(wire.labelNames) > 0:
			return `{"results":[{"campaign":{"id":"2001"},"label":{"resourceName":"customers/1234567890/labels/77","name":` + string(mustJSON(wire.labelNames[0])) + `}}]}`
		}
		return `{"results":[]}`
	}
	d := wire.dispatcher(t)
	send := func(channel, name string) error {
		_, err := d.Dispatch(googleSlotCtx(1, nil), testBrief(), model.ProviderGoogleAds,
			json.RawMessage(`{"googleAdsConfig":{"budget":50,"channel":"`+channel+`","campaignName":"`+name+`"}}`))
		return err
	}
	if err := send("search", base); err != nil {
		t.Fatalf("Dispatch search: %v", err)
	}
	err := send("demand-gen", base)
	var refusal *domain.PreflightRefusal
	if !errors.As(err, &refusal) || !strings.Contains(err.Error(), "already used by campaign 2001") {
		t.Fatalf("second channel, same name: err = %v, want a refusal naming campaign 2001", err)
	}
	if budgets, camps, _ := wire.names(); len(budgets) != 1 || len(camps) != 1 {
		t.Errorf("budgets %q, campaigns %q: the refused create must write nothing", budgets, camps)
	}
	if err := send("demand-gen", strings.Replace(base, "| Search |", "| DG Display |", 1)); err != nil {
		t.Fatalf("Dispatch demand-gen, distinct name: %v", err)
	}
	wire.mu.Lock()
	defer wire.mu.Unlock()
	want := []string{"lfx:brief-1:search:1", "lfx:brief-1:demand-gen:1"}
	if strings.Join(wire.labelNames, ",") != strings.Join(want, ",") {
		t.Errorf("labels = %q, want %q", wire.labelNames, want)
	}
}

// #786: a label step that fails after the campaign exists returns the campaign as a partial, so
// the claim is retained with its id and the operator is told the setup is incomplete.
func TestGoogleAds_LabelAttachFailureKeepsTheCampaign(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsCleanCampaignNamesEnabled, "true")
	const base = "Events | KubeCon NA 2026 | NA | Conversions | Prospecting | Search | CNCF | BoFU"
	for _, channel := range []string{"search", "demand-gen", "performance-max", "display"} { // video: the dispatcher refuses Video creates before any write
		t.Run(channel, func(t *testing.T) {
			wire := &googleWire{attach: func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, `{"error":{"code":400,"status":"INVALID_ARGUMENT"}}`, http.StatusBadRequest)
			}}
			d := wire.dispatcher(t)
			c, err := d.Dispatch(googleSlotCtx(1, nil), testBrief(), model.ProviderGoogleAds,
				json.RawMessage(`{"googleAdsConfig":{"budget":50,"channel":"`+channel+`","campaignName":"`+base+`"}}`))
			if err == nil || c == nil || c.PlatformCampaignID == "" {
				t.Fatalf("Dispatch = (%+v, %v), want the created campaign with an error", c, err)
			}
			if outcome, ok := domain.UpstreamCreateOutcome(err); !ok || outcome != domain.CreateOutcomeCampaignCreatedSetupIncomplete {
				t.Errorf("outcome = %q, %v, want %q", outcome, ok, domain.CreateOutcomeCampaignCreatedSetupIncomplete)
			}
			if !strings.Contains(err.Error(), "identity label") {
				t.Errorf("err = %v, want it to name the label step", err)
			}
			if _, _, adGroups := wire.names(); len(adGroups) != 0 {
				t.Errorf("ad groups = %q, want none built on an unlabelled campaign", adGroups)
			}
		})
	}
}

// #786: adoptExisting on a row created before #786 finds its campaign under the old suffixed name.
func TestGoogleAds_AdoptExistingFindsThePreLabelName(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsCleanCampaignNamesEnabled, "true")
	const base = "Events | KubeCon NA 2026 | NA | Conversions | Prospecting | Search | CNCF | BoFU"
	legacy := base + " | brief1"
	wire := &googleWire{search: func(q string) string {
		if strings.Contains(q, "FROM campaign WHERE campaign.name = '"+legacy+"'") {
			return `{"results":[{"campaign":{"resourceName":"customers/1234567890/campaigns/4242","id":"4242","name":` + string(mustJSON(legacy)) + `,"status":"PAUSED"}}]}`
		}
		return `{"results":[]}`
	}}
	d := wire.dispatcher(t)
	c, err := d.Dispatch(googleSlotCtx(1, nil), testBrief(), model.ProviderGoogleAds,
		json.RawMessage(`{"googleAdsConfig":{"budget":50,"channel":"search","adoptExisting":true,"campaignName":"`+base+`"}}`))
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if c.PlatformCampaignID != "4242" || c.CampaignName != legacy {
		t.Errorf("adopted (%q, %q), want (4242, %q)", c.PlatformCampaignID, c.CampaignName, legacy)
	}
	if _, camps, _ := wire.names(); len(camps) != 0 {
		t.Errorf("campaigns created = %q, want none", camps)
	}
}

// #786: adoptExisting binds a brief only to a campaign carrying its slot's label. A clean-name
// holder without it (hand-built, or another brief's or slot's) is refused, not adopted.
func TestGoogleAds_AdoptExistingRefusesACampaignNotLabelledOurs(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsCleanCampaignNamesEnabled, "true")
	const base = "Events | KubeCon NA 2026 | NA | Conversions | Prospecting | Search | CNCF | BoFU"
	for name, labelRows := range map[string]string{
		"unlabelled":         ``,
		"another brief's":    `{"campaign":{"id":"4242"},"label":{"resourceName":"customers/1234567890/labels/5","name":"lfx:brief-2:search:1"}}`,
		"another slot's":     `{"campaign":{"id":"4242"},"label":{"resourceName":"customers/1234567890/labels/6","name":"lfx:brief-1:search:2"}}`,
		"a hand-added label": `{"campaign":{"id":"4242"},"label":{"resourceName":"customers/1234567890/labels/7","name":"Q1"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			wire := &googleWire{search: func(q string) string {
				switch {
				case strings.Contains(q, "FROM campaign WHERE campaign.name = '"+base+"'"):
					return `{"results":[{"campaign":{"resourceName":"customers/1234567890/campaigns/4242","id":"4242","name":` + string(mustJSON(base)) + `,"status":"PAUSED"}}]}`
				case strings.Contains(q, "FROM campaign_label WHERE campaign.id = 4242"):
					return `{"results":[` + labelRows + `]}`
				}
				return `{"results":[]}`
			}}
			d := wire.dispatcher(t)
			c, err := d.Dispatch(googleSlotCtx(1, nil), testBrief(), model.ProviderGoogleAds,
				json.RawMessage(`{"googleAdsConfig":{"budget":50,"channel":"search","adoptExisting":true,"campaignName":"`+base+`"}}`))
			var refusal *domain.PreflightRefusal
			if !errors.As(err, &refusal) || !strings.Contains(err.Error(), "already used by campaign 4242") {
				t.Fatalf("err = %v, want a refusal naming campaign 4242", err)
			}
			if c != nil && c.PlatformCampaignID != "" {
				t.Errorf("bound to campaign %q, want none", c.PlatformCampaignID)
			}
			if budgets, camps, _ := wire.names(); len(budgets) != 0 || len(camps) != 0 {
				t.Errorf("budgets %q, campaigns %q: a refused adopt must write nothing", budgets, camps)
			}
		})
	}
}

func mustJSON(s string) []byte {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return b
}

// #786: the identity label is created only once the campaign exists, so an attempt that fails
// before the campaign leaves no label behind for a later create to read as "we created one".
func TestGoogleAds_NoLabelWithoutACampaign(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsCleanCampaignNamesEnabled, "true")
	const base = "Events | KubeCon NA 2026 | NA | Conversions | Prospecting | Search | CNCF | BoFU"
	wire := &googleWire{budget: func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":{"code":400,"status":"INVALID_ARGUMENT"}}`, http.StatusBadRequest)
	}}
	d := wire.dispatcher(t)
	if _, err := d.Dispatch(googleSlotCtx(1, nil), testBrief(), model.ProviderGoogleAds,
		json.RawMessage(`{"googleAdsConfig":{"budget":50,"channel":"search","campaignName":"`+base+`"}}`)); err == nil {
		t.Fatal("a refused budget must fail the dispatch")
	}
	wire.mu.Lock()
	defer wire.mu.Unlock()
	if len(wire.labelNames) != 0 || len(wire.labelAttaches) != 0 {
		t.Errorf("labels created %q, attached %q, want none before a campaign exists", wire.labelNames, wire.labelAttaches)
	}
}
