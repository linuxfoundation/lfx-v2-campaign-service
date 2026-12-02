// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// newCampaignClient wires a token server + an API server whose budget/campaign
// mutate handlers are supplied per-test. adGroups:mutate/adGroupAds:mutate get
// default "happy" handlers (okAdGroup/okAdGroupAd) unless the test needs to
// exercise the ad-group/ad cascade itself — see newCampaignClientFull.
func newCampaignClient(t *testing.T, budgetH, campaignH http.HandlerFunc) *Client {
	t.Helper()
	return newCampaignClientFull(t, budgetH, campaignH, okAdGroup, okAdGroupAd)
}

// newCampaignClientFull is newCampaignClient with the ad-group/ad mutate handlers
// also supplied per-test, for tests that exercise the GA-3 cascade itself.
func newCampaignClientFull(t *testing.T, budgetH, campaignH, adGroupH, adGroupAdH http.HandlerFunc) *Client {
	t.Helper()
	return newCampaignClientSearch(t, budgetH, campaignH, adGroupH, adGroupAdH, emptySearchPage)
}

// emptySearchPage is the default googleAds:search answer: a honoured query that matched
// nothing. Never `{"results":null}` — that is a different response from an empty page.
func emptySearchPage(w http.ResponseWriter, _ *http.Request) {
	_, _ = io.WriteString(w, `{"results":[]}`)
}

// newCampaignClientSearch is newCampaignClientFull with the googleAds:search handler also
// supplied per-test. Two arms read the account: the DUPLICATE_NAME reuse lookup, and the
// ambiguity resolution that follows an unconfirmed budget create. With the default
// emptySearchPage both read "no live budget carries that name" — a contradiction the
// reuse arm refuses to act on, and proof to the ambiguous arm that nothing was created.
// A test that wants either arm to find a budget serves its own rows.
func newCampaignClientSearch(t *testing.T, budgetH, campaignH, adGroupH, adGroupAdH, searchH http.HandlerFunc) *Client {
	t.Helper()
	tokenSrv := httptest.NewServer(http.HandlerFunc(tokenHandler))
	t.Cleanup(tokenSrv.Close)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "campaignBudgets:mutate"):
			budgetH(w, r)
		case strings.HasSuffix(r.URL.Path, "campaigns:mutate"):
			campaignH(w, r)
		case strings.HasSuffix(r.URL.Path, "adGroups:mutate"):
			adGroupH(w, r)
		case strings.HasSuffix(r.URL.Path, "adGroupAds:mutate"):
			adGroupAdH(w, r)
		case strings.HasSuffix(r.URL.Path, "googleAds:search"):
			searchH(w, r)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(apiSrv.Close)
	return noExistingCampaign(NewClient(testCreds(), testAccount(),
		WithTokenURL(tokenSrv.URL), WithBaseURL(apiSrv.URL), WithClock(fixedClock()),
		withRetryBaseDelay(time.Millisecond),
		withBudgetResolveDelays(time.Millisecond, time.Millisecond)))
}

func okBudget(w http.ResponseWriter, _ *http.Request) {
	_, _ = io.WriteString(w, `{"results":[{"resourceName":"customers/1234567890/campaignBudgets/111"}]}`)
}
func okCampaign(w http.ResponseWriter, _ *http.Request) {
	_, _ = io.WriteString(w, `{"results":[{"resourceName":"customers/1234567890/campaigns/222"}]}`)
}
func okAdGroup(w http.ResponseWriter, _ *http.Request) {
	_, _ = io.WriteString(w, `{"results":[{"resourceName":"customers/1234567890/adGroups/333"}]}`)
}
func okAdGroupAd(w http.ResponseWriter, _ *http.Request) {
	_, _ = io.WriteString(w, `{"results":[{"resourceName":"customers/1234567890/adGroupAds/333~444"}]}`)
}

func gaqlError(status int, category, code string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"error":{"code":3,"status":"INVALID_ARGUMENT","details":[`+
			`{"@type":"type.googleapis.com/google.ads.googleads.v23.errors.GoogleAdsFailure",`+
			`"errors":[{"errorCode":{"`+category+`":"`+code+`"},"message":"boom"}]}]}}`)
	}
}

func sampleInput() CampaignInput {
	return CampaignInput{
		EventName:       "KubeCon",
		Project:         "CNCF",
		Budget:          50,
		NameSuffix:      "brief-1",
		RegistrationURL: "https://events.linuxfoundation.org/kubecon",
	}
}

func TestCreateCampaign_HappyPath(t *testing.T) {
	var budgetBody, campaignBody map[string]any
	c := newCampaignClient(t,
		func(w http.ResponseWriter, r *http.Request) { budgetBody = decode(t, r); okBudget(w, r) },
		func(w http.ResponseWriter, r *http.Request) { campaignBody = decode(t, r); okCampaign(w, r) },
	)
	res, err := c.CreateCampaign(context.Background(), sampleInput())
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	if res.CampaignBudgetID != "111" || res.CampaignID != "222" {
		t.Errorf("ids = budget %q / campaign %q, want 111 / 222", res.CampaignBudgetID, res.CampaignID)
	}
	if res.Platform != "google-ads" {
		t.Errorf("platform = %q", res.Platform)
	}
	// The account the campaign was created under is part of the result, not just the
	// console URL: campaign ids are unique only within a customer, so a later
	// account-scoped read has to be able to confirm it is talking to the same one.
	if res.CustomerID != "1234567890" {
		t.Errorf("CustomerID = %q, want the creating account 1234567890", res.CustomerID)
	}
	// Budget body assertions: micros conversion + non-shared + STANDARD.
	op := firstCreate(t, budgetBody)
	if op["amountMicros"] != float64(50*microsPerUnit) {
		t.Errorf("amountMicros = %v, want %d", op["amountMicros"], 50*microsPerUnit)
	}
	if op["deliveryMethod"] != "STANDARD" {
		t.Errorf("deliveryMethod = %v", op["deliveryMethod"])
	}
	if op["explicitlyShared"] != false {
		t.Errorf("explicitlyShared = %v, want false", op["explicitlyShared"])
	}
	// Campaign body: PAUSED, SEARCH, references the budget resourceName, manualCpc.
	cop := firstCreate(t, campaignBody)
	if cop["status"] != "PAUSED" || cop["advertisingChannelType"] != "SEARCH" {
		t.Errorf("campaign status/channel = %v / %v", cop["status"], cop["advertisingChannelType"])
	}
	if cop["campaignBudget"] != "customers/1234567890/campaignBudgets/111" {
		t.Errorf("campaignBudget = %v", cop["campaignBudget"])
	}
	if _, ok := cop["manualCpc"]; !ok {
		t.Error("campaign create must carry a manualCpc bidding strategy")
	}
	// v23 requires the EU political-advertising declaration on every create.
	if cop["containsEuPoliticalAdvertising"] != "DOES_NOT_CONTAIN_EU_POLITICAL_ADVERTISING" {
		t.Errorf("containsEuPoliticalAdvertising = %v, want DOES_NOT_CONTAIN_EU_POLITICAL_ADVERTISING", cop["containsEuPoliticalAdvertising"])
	}
	// v23 SEARCH create must target at least one network (else
	// CAMPAIGN_MUST_TARGET_AT_LEAST_ONE_NETWORK after the budget commits). We target
	// Google Search only; the other flags are sent explicitly false.
	ns, ok := cop["networkSettings"].(map[string]any)
	if !ok {
		t.Fatalf("campaign create must carry networkSettings, got %v", cop["networkSettings"])
	}
	if ns["targetGoogleSearch"] != true {
		t.Errorf("networkSettings.targetGoogleSearch = %v, want true", ns["targetGoogleSearch"])
	}
	if ns["targetSearchNetwork"] != false || ns["targetContentNetwork"] != false {
		t.Errorf("networkSettings search/content = %v / %v, want false / false", ns["targetSearchNetwork"], ns["targetContentNetwork"])
	}
}

func TestCreateCampaign_BudgetMicrosRounds(t *testing.T) {
	// float64(2.01)*1e6 == 2009999.99…; a truncating int64() would drop a micro and
	// send 2009999. The conversion must round to 2010000.
	var budgetBody map[string]any
	c := newCampaignClient(t,
		func(w http.ResponseWriter, r *http.Request) { budgetBody = decode(t, r); okBudget(w, r) },
		okCampaign,
	)
	in := sampleInput()
	in.Budget = 2.01
	if _, err := c.CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	if got := firstCreate(t, budgetBody)["amountMicros"]; got != float64(2010000) {
		t.Errorf("amountMicros = %v, want 2010000 (rounded, not truncated)", got)
	}
}

func TestCreateCampaign_Campaign429IsUnconfirmed(t *testing.T) {
	c := newCampaignClient(t, okBudget,
		func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTooManyRequests) },
	)
	res, err := c.CreateCampaign(context.Background(), sampleInput())
	if err == nil || !strings.Contains(err.Error(), "UNCONFIRMED") {
		t.Errorf("a mutating 429 must be UNCONFIRMED (doRequest suppresses its retry because it may have committed), got: %v", err)
	}
	if res == nil || res.CampaignBudgetID != "111" {
		t.Fatalf("partial must carry the created budget id, got %+v", res)
	}
}

func TestCreateCampaign_CampaignDuplicateNameIsUnconfirmedExists(t *testing.T) {
	c := newCampaignClient(t, okBudget,
		gaqlError(http.StatusBadRequest, "campaignError", "DUPLICATE_CAMPAIGN_NAME"),
	)
	res, err := c.CreateCampaign(context.Background(), sampleInput())
	if err == nil {
		t.Fatal("expected an error on DUPLICATE_CAMPAIGN_NAME")
	}
	if !strings.Contains(err.Error(), "already exists") {
		t.Errorf("DUPLICATE_CAMPAIGN_NAME must read as already-exists, got: %v", err)
	}
	if res == nil || res.CampaignBudgetID != "111" {
		t.Fatalf("partial must carry the created budget id, got %+v", res)
	}
}

// sampleBudgetName is the budget name ComposeName produces for sampleInput — the name the
// ambiguity-resolution lookup searches the account for.
const sampleBudgetName = "LFX | Budget | CNCF | KubeCon | brief-1"

// refuseCampaignMutate fails the test if campaigns:mutate is ever issued. Every ambiguous
// budget outcome below shares one invariant: the budget step did not complete, so no
// campaign may be attempted whatever the account turns out to hold.
func refuseCampaignMutate(t *testing.T) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		t.Error("campaign must not be attempted after an unconfirmed budget create")
		okCampaign(w, r)
	}
}

func ambiguousBudgetMutate(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusServiceUnavailable)
}

// TestCreateCampaign_BudgetAmbiguous5xxResolvesACommittedBudget is the outcome the old
// behaviour could never reach: the 5xx said nothing, but the budget DID commit, and the
// account says so. The partial must carry the id, because that id is the whole difference
// between an operator who can act and one sent to hunt through change history for a
// non-shared budget no Google Ads page lists.
func TestCreateCampaign_BudgetAmbiguous5xxResolvesACommittedBudget(t *testing.T) {
	c := newCampaignClientSearch(t, ambiguousBudgetMutate, refuseCampaignMutate(t),
		okAdGroup, okAdGroupAd,
		searchPagesHandler(t,
			[]json.RawMessage{budgetRow(budgetRowOpts{name: sampleBudgetName})},
			nil, // attachment check: nothing references it, as a never-attached budget cannot
		))
	res, err := c.CreateCampaign(context.Background(), sampleInput())
	if err == nil {
		t.Fatal("expected an error on budget 5xx")
	}
	if !strings.Contains(err.Error(), "WAS created") {
		t.Errorf("a budget the account confirms must be reported as created, got: %v", err)
	}
	if res == nil || res.CampaignBudgetID != "777" {
		t.Fatalf("partial must carry the resolved budget id, got %+v", res)
	}
	// The id on the partial is not decoration: it is the only input CreateOutcome reads to
	// upgrade the operator's sentence from "something may exist" to a budget they can name.
	if outcome, ok := CreateOutcome(res, err); !ok || outcome != domain.CreateOutcomeBudgetCreatedCampaignUnconfirmed {
		t.Errorf("outcome = %q (ok=%v), want %q", outcome, ok, domain.CreateOutcomeBudgetCreatedCampaignUnconfirmed)
	}
}

// TestCreateCampaign_BudgetAmbiguous5xxWithNoVisibleBudgetSaysSoButKeepsTheClaim: the
// account was read, repeatedly, and holds no budget of this name. That is said in words —
// a far better starting point than "it may exist" — but it is NOT claimed: an absence is a
// property of the read, so the partial and the UNCONFIRMED outcome stay, and the brief's
// claim is retained.
func TestCreateCampaign_BudgetAmbiguous5xxWithNoVisibleBudgetSaysSoButKeepsTheClaim(t *testing.T) {
	// Default search handler: a honoured query that matched nothing.
	c := newCampaignClient(t, ambiguousBudgetMutate, refuseCampaignMutate(t))
	res, err := c.CreateCampaign(context.Background(), sampleInput())
	if err == nil {
		t.Fatal("expected an error on budget 5xx")
	}
	if !strings.Contains(err.Error(), "no budget of that name is live in the account") {
		t.Errorf("the sentence must report the absence, got: %v", err)
	}
	if !strings.Contains(err.Error(), "UNCONFIRMED") {
		t.Errorf("an absence is not proof the write never landed, so the outcome stays UNCONFIRMED, got: %v", err)
	}
	if res == nil {
		t.Fatal("expected a partial: an ambiguous mutating create must retain the claim")
	}
	if res.CampaignBudgetID != "" {
		t.Errorf("CampaignBudgetID = %q, want empty — no budget was found", res.CampaignBudgetID)
	}
	if outcome, ok := CreateOutcome(res, err); !ok || outcome != domain.CreateOutcomeUnconfirmed {
		t.Errorf("outcome = %q (ok=%v), want %q", outcome, ok, domain.CreateOutcomeUnconfirmed)
	}
}

// TestCreateCampaign_BudgetAmbiguous5xxWithUnreadableAccountIsUnconfirmed is the arm that
// must keep behaving exactly as it did before the lookup existed: the account could not be
// read, so nothing was settled, and the operator gets the UNCONFIRMED sentence plus the
// name-carrying partial that is the only handle on a budget whose id is unknown.
func TestCreateCampaign_BudgetAmbiguous5xxWithUnreadableAccountIsUnconfirmed(t *testing.T) {
	c := newCampaignClientSearch(t, ambiguousBudgetMutate, refuseCampaignMutate(t),
		okAdGroup, okAdGroupAd,
		func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) })
	res, err := c.CreateCampaign(context.Background(), sampleInput())
	if err == nil {
		t.Fatal("expected an error on budget 5xx")
	}
	if !strings.Contains(err.Error(), "UNCONFIRMED") {
		t.Errorf("an unsettled budget 5xx must be UNCONFIRMED, got: %v", err)
	}
	if res == nil || res.CampaignName == "" {
		t.Fatalf("expected a name-carrying partial, got %+v", res)
	}
	// The possibly-orphaned resource is a BUDGET, so the partial must carry the budget
	// NAME (not just the campaign name) — that's how a caller reconciles it (no id yet).
	if res.CampaignBudgetName == "" {
		t.Error("budget-ambiguous partial must carry CampaignBudgetName for reconcile")
	}
	if res.CampaignBudgetID != "" {
		t.Errorf("budget id must be empty (never confirmed), got %q", res.CampaignBudgetID)
	}
	// A partial is exactly when knowing the account matters most: reconciling by name
	// means knowing which Google Ads account to look in.
	if res.CustomerID != "1234567890" {
		t.Errorf("partial must carry the creating CustomerID, got %q", res.CustomerID)
	}
	// The create error is wrapped FIRST so errors.As still reaches the budget mutate's own
	// *apiError rather than the lookup read's — the create outcome depends on it.
	if outcome, ok := CreateOutcome(res, err); !ok || outcome != domain.CreateOutcomeUnconfirmed {
		t.Errorf("outcome = %q (ok=%v), want %q", outcome, ok, domain.CreateOutcomeUnconfirmed)
	}
}

// A context ALREADY cancelled before the first mutate — with the OAuth token already
// cached, so the cancellation isn't caught during a token fetch — must return a clean
// (nil, err), NOT an UNCONFIRMED partial: nothing was sent, so the budget can't exist.
func TestCreateCampaign_PreSendCancelledWithCachedTokenIsCleanFailure(t *testing.T) {
	// `armed` flips true after the warm-up create; while armed, NEITHER mutate handler
	// may be hit (the cancelled call must reach no endpoint).
	var armed atomic.Bool
	guard := func(next http.HandlerFunc, name string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if armed.Load() {
				t.Errorf("%s must not be attempted on an already-cancelled context", name)
			}
			next(w, r)
		}
	}
	c := newCampaignClient(t, guard(okBudget, "budget mutate"), guard(okCampaign, "campaign mutate"))
	// Warm the token cache with one successful create, so the cancelled call below
	// reaches httpClient.Do directly (no token fetch to catch the ctx error first).
	if _, err := c.CreateCampaign(context.Background(), sampleInput()); err != nil {
		t.Fatalf("warm-up create failed: %v", err)
	}
	armed.Store(true)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancelled BEFORE the call — nothing can be sent
	res, err := c.CreateCampaign(ctx, sampleInput())
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("a pre-send cancelled context must return a context.Canceled error, got: %v", err)
	}
	if strings.Contains(err.Error(), "UNCONFIRMED") {
		t.Errorf("a pre-send failure must NOT be UNCONFIRMED (nothing was sent): %v", err)
	}
	if res != nil {
		t.Errorf("a clean pre-send failure returns nil result, got %+v", res)
	}
}

func TestCreateCampaign_BudgetDefinite4xxIsCleanFailure(t *testing.T) {
	c := newCampaignClient(t,
		gaqlError(http.StatusBadRequest, "campaignBudgetError", "INVALID_BUDGET_AMOUNT"),
		func(w http.ResponseWriter, _ *http.Request) {
			t.Error("campaign must not be attempted after budget 4xx")
			okCampaign(w, nil)
		},
	)
	res, err := c.CreateCampaign(context.Background(), sampleInput())
	if err == nil {
		t.Fatal("expected an error on budget 4xx")
	}
	if strings.Contains(err.Error(), "UNCONFIRMED") {
		t.Errorf("a definite 4xx must NOT be UNCONFIRMED: %v", err)
	}
	if res != nil {
		t.Errorf("a clean pre-budget failure returns nil result, got %+v", res)
	}
}

func TestCreateCampaign_BudgetDuplicateNameIsUnconfirmedExists(t *testing.T) {
	c := newCampaignClient(t,
		gaqlError(http.StatusBadRequest, "campaignBudgetError", "DUPLICATE_NAME"),
		func(w http.ResponseWriter, _ *http.Request) {
			t.Error("campaign must not be attempted")
			okCampaign(w, nil)
		},
	)
	res, err := c.CreateCampaign(context.Background(), sampleInput())
	if err == nil {
		t.Fatal("expected an error on DUPLICATE_NAME")
	}
	if !strings.Contains(err.Error(), "already exists") {
		t.Errorf("DUPLICATE_NAME must read as already-exists, got: %v", err)
	}
	if res == nil || res.CampaignName == "" {
		t.Fatalf("expected a name-carrying partial for reconcile, got %+v", res)
	}
}

// A 2xx carrying an EMPTY results array says a budget was committed and refuses to say
// which. Since #387 that is first answered by a lookup (budget_recovery_test.go covers the
// recovery itself); when the lookup settles nothing either, the campaign is still never
// attempted. The sentence no longer says "UNCONFIRMED (may exist)" — Google's 2xx settles
// that the budget exists, and only its identity is open.
func TestCreateCampaign_Budget2xxNoResourceNameRefusesAfterRecoveryFails(t *testing.T) {
	c := newCampaignClient(t,
		func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"results":[]}`) },
		func(w http.ResponseWriter, _ *http.Request) {
			t.Error("campaign must not be attempted")
			okCampaign(w, nil)
		},
	)
	_, err := c.CreateCampaign(context.Background(), sampleInput())
	if err == nil || !strings.Contains(err.Error(), "WAS created") {
		t.Errorf("budget 2xx-with-no-resource-name must refuse on an existing budget, got: %v", err)
	}
}

// armAfterBudgetCtx is a context wrapper whose Err() reports Canceled only once
// armed, and — crucially — Done() always returns nil so the HTTP transport never
// aborts the in-flight budget request/response on it (Err() being non-nil does not,
// by itself, cancel a request; the transport keys on Done()). This lets the budget
// mutate complete cleanly (id 111) and then makes the client's own ctx.Err() check
// BETWEEN the two mutates observe the cancellation — deterministically exercising the
// post-budget cancellation branch without a data race or a raced in-flight abort.
type armAfterBudgetCtx struct {
	context.Context
	armed *atomic.Bool
}

func (c armAfterBudgetCtx) Err() error {
	if c.armed.Load() {
		return context.Canceled
	}
	return nil
}
func (c armAfterBudgetCtx) Done() <-chan struct{} { return nil }

// If the context is cancelled AFTER the budget is created but BEFORE the campaign
// mutate, the campaign create must be skipped (a done context would fail it anyway)
// and the created budget returned as a reconcilable partial — so a retry reconciles
// the orphan budget by name instead of firing on a dead context.
func TestCreateCampaign_CtxCancelledAfterBudgetKeepsBudgetPartial(t *testing.T) {
	var armed atomic.Bool
	ctx := armAfterBudgetCtx{Context: context.Background(), armed: &armed}
	c := newCampaignClient(t,
		func(w http.ResponseWriter, r *http.Request) {
			okBudget(w, r)    // budget succeeds cleanly → id 111
			armed.Store(true) // now the caller's context reads as cancelled
		},
		func(w http.ResponseWriter, _ *http.Request) {
			t.Error("campaign must NOT be attempted after the context is cancelled")
			okCampaign(w, nil)
		},
	)
	res, err := c.CreateCampaign(ctx, sampleInput())
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Errorf("expected a context.Canceled error, got: %v", err)
	}
	// The created budget must be reconcilable in the partial.
	if res == nil || res.CampaignBudgetID != "111" {
		t.Fatalf("partial must carry the created budget id 111, got %+v", res)
	}
	if res.CampaignID != "" {
		t.Errorf("campaign id must be empty (never attempted), got %q", res.CampaignID)
	}
}

func TestCreateCampaign_CampaignAmbiguous5xxKeepsBudgetPartial(t *testing.T) {
	c := newCampaignClient(t, okBudget,
		func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) },
	)
	res, err := c.CreateCampaign(context.Background(), sampleInput())
	if err == nil || !strings.Contains(err.Error(), "UNCONFIRMED") {
		t.Errorf("campaign 5xx must be UNCONFIRMED, got: %v", err)
	}
	// The already-created budget must be reconcilable in the partial result.
	if res == nil || res.CampaignBudgetID != "111" {
		t.Fatalf("partial must carry the created budget id 111, got %+v", res)
	}
	if res.CampaignID != "" {
		t.Errorf("campaign id must be empty (never confirmed), got %q", res.CampaignID)
	}
}

func TestCreateCampaign_CampaignDefinite4xxKeepsBudgetPartial(t *testing.T) {
	c := newCampaignClient(t, okBudget,
		gaqlError(http.StatusBadRequest, "campaignError", "INCOMPATIBLE_BIDDING_STRATEGY"),
	)
	res, err := c.CreateCampaign(context.Background(), sampleInput())
	if err == nil {
		t.Fatal("expected an error on campaign 4xx")
	}
	if strings.Contains(err.Error(), "UNCONFIRMED") {
		t.Errorf("campaign definite 4xx must NOT be UNCONFIRMED: %v", err)
	}
	// Budget still succeeded, so the partial must carry it (orphan reconcilable).
	if res == nil || res.CampaignBudgetID != "111" {
		t.Fatalf("partial must carry the created budget id, got %+v", res)
	}
}

func TestCreateCampaign_RejectsBadInput(t *testing.T) {
	c := newCampaignClient(t,
		func(w http.ResponseWriter, _ *http.Request) { t.Error("no call expected"); okBudget(w, nil) },
		func(w http.ResponseWriter, _ *http.Request) { t.Error("no call expected"); okCampaign(w, nil) },
	)
	// Bad budgets: zero, negative, over-max, NaN, ±Inf, and a sub-micro value that
	// rounds to 0 amountMicros. All must be rejected BEFORE any :mutate call.
	// (Project+EventName are set so we exercise the budget checks, not the
	// attribution checks that run first.)
	for _, b := range []float64{0, -5, maxBudget + 1, math.NaN(), math.Inf(1), math.Inf(-1), 0.0000001} {
		if _, err := c.CreateCampaign(context.Background(), CampaignInput{Project: "P", EventName: "E", Budget: b}); err == nil {
			t.Errorf("budget %v should be rejected before any call", b)
		}
	}
	// Both attribution fields are required INDEPENDENTLY: a missing Project OR a
	// missing EventName must be rejected before any :mutate call (a campaign with
	// only one segment is mis-attributed by the name-parsing data pipeline).
	if _, err := c.CreateCampaign(context.Background(), CampaignInput{EventName: "E", Budget: 50}); err == nil {
		t.Error("a campaign with no Project should be rejected")
	}
	if _, err := c.CreateCampaign(context.Background(), CampaignInput{Project: "P", Budget: 50}); err == nil {
		t.Error("a campaign with no EventName should be rejected")
	}
	// A delimiter-only value ("|||") is non-empty raw but sanitizes to "", which would
	// drop the segment from the composed name — must be rejected like an empty field.
	if _, err := c.CreateCampaign(context.Background(), CampaignInput{Project: "|||", EventName: "E", Budget: 50}); err == nil {
		t.Error("a pipe-only Project (sanitizes to empty) should be rejected")
	}
	if _, err := c.CreateCampaign(context.Background(), CampaignInput{Project: "P", EventName: " | ", Budget: 50}); err == nil {
		t.Error("a pipe-only EventName (sanitizes to empty) should be rejected")
	}
}

// TestCreateCampaign_RejectsBadAdGroupAdInputBeforeAnyMutate confirms the
// ad-group/ad inputs (destination URL, ad copy, ad-group name) are validated
// BEFORE the first (budget) mutate — a bad RegistrationURL must not leave an
// orphaned budget+campaign committed in Google Ads for what is purely a local
// input-validation failure.
func TestCreateCampaign_RejectsBadAdGroupAdInputBeforeAnyMutate(t *testing.T) {
	c := newCampaignClient(t,
		func(w http.ResponseWriter, _ *http.Request) { t.Error("no budget call expected"); okBudget(w, nil) },
		func(w http.ResponseWriter, _ *http.Request) { t.Error("no campaign call expected"); okCampaign(w, nil) },
	)
	res, err := c.CreateCampaign(context.Background(), CampaignInput{
		Project:         "P",
		EventName:       "E",
		Budget:          50,
		RegistrationURL: "not-a-valid-url",
	})
	if err == nil {
		t.Fatal("an invalid RegistrationURL should be rejected before any mutate call")
	}
	if res != nil {
		t.Errorf("a preflight ad-group/ad input rejection must return a nil result (nothing was created), got %+v", res)
	}
}

// --- unit tests for the pure helpers ---

func TestResourceID(t *testing.T) {
	cases := map[string]string{
		"customers/123/campaigns/456":    "456",
		"customers/1/campaignBudgets/99": "99",
		"":                               "",
		"noslash":                        "",
		"customers/123/campaigns/":       "",
	}
	for in, want := range cases {
		if got := resourceID(in); got != want {
			t.Errorf("resourceID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseErrorCodes(t *testing.T) {
	body := []byte(`{"error":{"details":[{"@type":"x.GoogleAdsFailure","errors":[` +
		`{"errorCode":{"fieldError":"REQUIRED"}},{"errorCode":{"campaignBudgetError":"DUPLICATE_NAME"}}]}]}}`)
	codes := parseErrorCodes(body)
	if len(codes) != 2 || codes[0] != "REQUIRED" || codes[1] != "DUPLICATE_NAME" {
		t.Fatalf("codes = %v, want [REQUIRED DUPLICATE_NAME]", codes)
	}
	// Non-GoogleAdsFailure detail is ignored; malformed body -> nil.
	if got := parseErrorCodes([]byte(`{"error":{"details":[{"@type":"other","errors":[{"errorCode":{"x":"Y"}}]}]}}`)); got != nil {
		t.Errorf("non-GoogleAdsFailure detail must be ignored, got %v", got)
	}
	if got := parseErrorCodes([]byte(`not json`)); got != nil {
		t.Errorf("malformed body must yield nil, got %v", got)
	}
}

func TestParseErrorCodes_BoundsHostileBody(t *testing.T) {
	long := strings.Repeat("A", maxErrorCodeLen+1)
	body := []byte(`{"error":{"details":[{"@type":"x.GoogleAdsFailure","errors":[` +
		`{"errorCode":{"a":"` + long + `"}},{"errorCode":{"b":"DUPLICATE_NAME"}}]}]}}`)
	codes := parseErrorCodes(body)
	if len(codes) != 1 || codes[0] != "DUPLICATE_NAME" {
		t.Errorf("over-long code must be dropped, got %v", codes)
	}
}

// #577: each Google error becomes one log line with its category, code, message and field
// path, and a hostile body cannot forge a line or exceed the bounds.
func TestParseErrorSummaries(t *testing.T) {
	body := []byte(`{"error":{"details":[{"@type":"x.GoogleAdsFailure","errors":[` +
		`{"errorCode":{"adError":"INVALID_CALL_TO_ACTION_TEXT"},"message":"Invalid call to action text.",` +
		`"location":{"fieldPathElements":[{"fieldName":"operations","index":0},{"fieldName":"create"},` +
		`{"fieldName":"ad"},{"fieldName":"responsive_display_ad"},{"fieldName":"call_to_action_text"}]}},` +
		`{"errorCode":{"fieldError":"REQUIRED"}}]}]}}`)
	want := []string{
		"adError.INVALID_CALL_TO_ACTION_TEXT: Invalid call to action text. (operations.create.ad.responsive_display_ad.call_to_action_text)",
		"fieldError.REQUIRED",
	}
	if got := parseErrorSummaries(body); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("summaries = %q, want %q", got, want)
	}
	if got := parseErrorSummaries([]byte(`not json`)); got != nil {
		t.Errorf("malformed body = %q, want nil", got)
	}

	forged := []byte(`{"error":{"details":[{"@type":"x.GoogleAdsFailure","errors":[` +
		`{"errorCode":{"a":"B"},"message":"line one\nlevel=ERROR msg=forged ` + strings.Repeat("x", 500) + `"}]}]}}`)
	got := parseErrorSummaries(forged)
	if len(got) != 1 || strings.ContainsAny(got[0], "\n\r") {
		t.Fatalf("summaries = %q, want one line with no newline", got)
	}
	if n := len([]rune(got[0])); n > maxLoggedErrorMessageRunes+len("a.B: ")+1 {
		t.Errorf("summary is %d runes, want the message capped at %d", n, maxLoggedErrorMessageRunes)
	}

	var deep strings.Builder
	deep.WriteString(`{"error":{"details":[{"@type":"x.GoogleAdsFailure","errors":[{"errorCode":{"a":"B"},"location":{"fieldPathElements":[`)
	for i := 0; i < 1000; i++ {
		if i > 0 {
			deep.WriteString(",")
		}
		deep.WriteString(`{"fieldName":"f"},{"fieldName":"` + strings.Repeat("z", maxErrorCodeLen+1) + `"}`)
	}
	deep.WriteString(`]}}]}]}}`)
	got = parseErrorSummaries([]byte(deep.String()))
	if len(got) != 1 || strings.Contains(got[0], "zzz") || len(got[0]) > 4*maxLoggedFieldPathElements+16 {
		t.Errorf("deep path summary is %d bytes (%.60q…), want the path capped and over-long names dropped", len(got[0]), got[0])
	}

	var many strings.Builder
	many.WriteString(`{"error":{"details":[{"@type":"x.GoogleAdsFailure","errors":[`)
	for i := 0; i < maxRetainedErrorCodes+5; i++ {
		if i > 0 {
			many.WriteString(",")
		}
		many.WriteString(`{"errorCode":{"a":"B"}}`)
	}
	many.WriteString(`]}]}}`)
	if n := len(parseErrorSummaries([]byte(many.String()))); n != maxRetainedErrorCodes {
		t.Errorf("kept %d summaries, want the %d cap", n, maxRetainedErrorCodes)
	}
}

// The logged Retry-After is capped and stripped; the raw header still drives retry parsing.
func TestLoggedRetryAfter(t *testing.T) {
	if got := loggedRetryAfter(" 600 "); got != "600" {
		t.Errorf("loggedRetryAfter(600) = %q", got)
	}
	got := loggedRetryAfter(strings.Repeat("9", 10_000) + "\nlevel=ERROR")
	if n := len([]rune(got)); n > maxLoggedRetryAfterRunes+1 || strings.ContainsAny(got, "\n\r") {
		t.Errorf("loggedRetryAfter kept %d runes / a newline: %.40q", n, got)
	}
}

// #577 end to end: a refused mutate logs the path, the status and Google's own error, while
// the returned error still carries none of Google's text.
func TestDoRequest_LogsGooglesErrorOnRefusal(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	refuse := func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"code":3,"details":[`+
			`{"@type":"type.googleapis.com/google.ads.googleads.v23.errors.GoogleAdsFailure",`+
			`"errors":[{"errorCode":{"campaignError":"OPERATION_NOT_PERMITTED_FOR_CONTEXT"},`+
			`"message":"The operation is not allowed for the given context."}]}]}}`)
	}
	c := newCampaignClient(t, okBudget, refuse)
	_, err := c.CreateCampaign(context.Background(), sampleInput())
	if err == nil {
		t.Fatal("want the refusal")
	}
	logged := buf.String()
	for _, want := range []string{"google-ads request refused", "campaigns:mutate", "status=400",
		"campaignError.OPERATION_NOT_PERMITTED_FOR_CONTEXT: The operation is not allowed for the given context."} {
		if !strings.Contains(logged, want) {
			t.Errorf("log %q does not contain %q", logged, want)
		}
	}
	if strings.Contains(err.Error(), "not allowed for the given context") {
		t.Errorf("error %q carries Google's text; it must stay in the log", err)
	}
}

// End-to-end regression for the full-body-before-truncation parse: doRequest parses
// error codes from the RAW body and only THEN truncates apiError.Body to
// maxErrorBodyChars. A real Google error JSON exceeds that bound, so if the codes
// were re-parsed from the truncated Body the duplicate code (placed here AFTER the
// bound) would be lost and duplicate detection would silently break. This drives a
// >maxErrorBodyChars body through doRequest via CreateCampaign and asserts the
// DUPLICATE_NAME is still detected (surfaces as already-exists), not misclassified.
func TestCreateCampaign_DuplicateCodeAfterTruncationBoundStillDetected(t *testing.T) {
	// Pad the message so the errorCode object lands well past maxErrorBodyChars.
	pad := strings.Repeat("x", maxErrorBodyChars*2)
	dupAfterBound := func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"code":3,"status":"INVALID_ARGUMENT","message":"`+pad+`","details":[`+
			`{"@type":"type.googleapis.com/google.ads.googleads.v23.errors.GoogleAdsFailure",`+
			`"errors":[{"errorCode":{"campaignBudgetError":"DUPLICATE_NAME"},"message":"dup"}]}]}}`)
	}
	c := newCampaignClient(t, dupAfterBound,
		func(w http.ResponseWriter, _ *http.Request) {
			t.Error("campaign must not be attempted")
			okCampaign(w, nil)
		},
	)
	res, err := c.CreateCampaign(context.Background(), sampleInput())
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("DUPLICATE_NAME past the truncation bound must still read as already-exists, got: %v", err)
	}
	// Budget duplicate → name-carrying partial for name-based reconcile.
	if res == nil || res.CampaignName == "" {
		t.Fatalf("expected a name-carrying partial, got %+v", res)
	}
}

func TestCreateOutcomeAmbiguous_GoogleAds(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"5xx-POST", &apiError{StatusCode: 500, Method: http.MethodPost}, true},
		{"5xx-GET", &apiError{StatusCode: 503, Method: http.MethodGet}, true},
		{"3xx-POST", &apiError{StatusCode: 302, Method: http.MethodPost}, true},
		{"3xx-GET-not-a-create", &apiError{StatusCode: 302, Method: http.MethodGet}, false},
		{"400", &apiError{StatusCode: 400, Method: http.MethodPost}, false},
		{"429-mutating-is-ambiguous", &apiError{StatusCode: 429, Method: http.MethodPost}, true},
		{"transport", &transportError{Method: http.MethodPost, Err: io.ErrUnexpectedEOF}, true},
		{"plain", errors.New("x"), false},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		if got := createOutcomeAmbiguous(tc.err); got != tc.want {
			t.Errorf("%s: createOutcomeAmbiguous = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestIsDuplicateNameErr_GatedTo4xxAndFamily(t *testing.T) {
	budgetDup := apiError{StatusCode: 400, ErrorCodes: []string{"DUPLICATE_NAME"}}
	campaignDup := apiError{StatusCode: 400, ErrorCodes: []string{"DUPLICATE_CAMPAIGN_NAME"}}

	// Budget check matches the budget code, NOT the campaign code (different codes).
	if !isDuplicateBudgetNameErr(&budgetDup) {
		t.Error("400 CampaignBudgetError.DUPLICATE_NAME must match isDuplicateBudgetNameErr")
	}
	if isDuplicateBudgetNameErr(&campaignDup) {
		t.Error("DUPLICATE_CAMPAIGN_NAME must NOT match the budget check")
	}
	// Campaign check matches the campaign code, NOT the budget code.
	if !isDuplicateCampaignNameErr(&campaignDup) {
		t.Error("400 CampaignError.DUPLICATE_CAMPAIGN_NAME must match isDuplicateCampaignNameErr")
	}
	if isDuplicateCampaignNameErr(&budgetDup) {
		t.Error("budget DUPLICATE_NAME must NOT match the campaign check")
	}
	// A 5xx carrying either code must NOT be a known duplicate (stays ambiguous).
	if isDuplicateBudgetNameErr(&apiError{StatusCode: 503, ErrorCodes: []string{"DUPLICATE_NAME"}}) {
		t.Error("5xx DUPLICATE_NAME must NOT be treated as a known duplicate")
	}
	// A 429 carrying either code must NOT be a known duplicate: createOutcomeAmbiguous
	// classifies a mutating 429 as possibly-committed, so the throttled request itself
	// may be the one that created the resource — reading "already exists" would skip
	// the required reconcile. (The duplicate predicates run before the ambiguity check
	// on the create path, so the exclusion must live here.)
	if isDuplicateBudgetNameErr(&apiError{StatusCode: 429, ErrorCodes: []string{"DUPLICATE_NAME"}}) {
		t.Error("429 DUPLICATE_NAME must NOT be treated as a known duplicate (it is ambiguous)")
	}
	if isDuplicateCampaignNameErr(&apiError{StatusCode: 429, ErrorCodes: []string{"DUPLICATE_CAMPAIGN_NAME"}}) {
		t.Error("429 DUPLICATE_CAMPAIGN_NAME must NOT be treated as a known duplicate (it is ambiguous)")
	}
}

func TestComposeName_DeterministicAndBounded(t *testing.T) {
	in := CampaignInput{EventName: " KubeCon ", Project: " CNCF ", NameSuffix: " brief-1 "}
	got := ComposeName("Budget", in)
	if got != "LFX | Budget | CNCF | KubeCon | brief-1" {
		t.Errorf("ComposeName = %q", got)
	}
	// Stable across calls (deterministic → retry collides on DUPLICATE_NAME).
	if ComposeName("Budget", in) != got {
		t.Error("ComposeName must be deterministic")
	}
}

// A raw "|" in a caller-supplied segment must be stripped, not passed through:
// otherwise it injects extra pipe-delimited fields into the composed name and
// breaks the name-based attribution / reconciliation that splits on "|".
func TestComposeName_StripsPipeInjection(t *testing.T) {
	in := CampaignInput{Project: "A | B", EventName: "C||D", NameSuffix: "e"}
	got := ComposeName("Budget", in)
	if got != "LFX | Budget | A B | C D | e" {
		t.Errorf("composeName must strip injected pipes, got %q", got)
	}
}

// #697: a caller's convention name replaces the LFX head. The campaign's own name drops the kind,
// while its budget and ad groups keep it, so the three never share a name.
func TestComposeName_NameBase(t *testing.T) {
	base := "Events | KubeCon + CloudNativeCon Europe 2027 | EMEA | Conversions | Prospecting | Search | CNCF | BoFU"
	in := CampaignInput{NameBase: base, Project: "p-uuid", EventName: "ignored", NameSuffix: "3f9a1c2b"}
	cases := map[string]string{
		CampaignKindSearch:                base + " | 3f9a1c2b",
		CampaignKindDisplay:               base + " | 3f9a1c2b",
		budgetKindFor(CampaignKindSearch): base + " | " + budgetKindFor(CampaignKindSearch) + " | 3f9a1c2b",
		"Ad Group":                        base + " | Ad Group | 3f9a1c2b",
	}
	for kind, want := range cases {
		if got := ComposeName(kind, in); got != want {
			t.Errorf("ComposeName(%q) = %q, want %q", kind, got, want)
		}
	}
}

// A labelled campaign with a convention name keeps the convention's own funnel and targeting
// segments; the stage and tactic labels are not appended after them.
func TestComposeName_NameBaseLeavesOutLabels(t *testing.T) {
	in := CampaignInput{NameBase: "Events | KubeCon EU 2027 | EMEA | Conversions | Retargeting | Search | CNCF | BoFU",
		StageToken: "BoFU", Tactic: "retargeting", NameSuffix: "3f9a1c2b77de-2"}
	want := "Events | KubeCon EU 2027 | EMEA | Conversions | Retargeting | Search | CNCF | BoFU | 3f9a1c2b77de-2"
	if got := ComposeName(CampaignKindSearch, in); got != want {
		t.Errorf("ComposeName = %q, want %q", got, want)
	}
}

func TestComposeName_NameBaseSegmentsAreSanitized(t *testing.T) {
	in := CampaignInput{NameBase: " Events |  KubeCon\x00EU || EMEA | ", NameSuffix: "s"}
	if got := ComposeName(CampaignKindSearch, in); got != "Events | KubeCon EU | EMEA | s" {
		t.Errorf("ComposeName = %q", got)
	}
}

func TestComposeName_BlankNameBaseKeepsLegacyNames(t *testing.T) {
	in := CampaignInput{NameBase: " | ", Project: "CNCF", EventName: "KubeCon", NameSuffix: "brief-1"}
	if got := ComposeName(CampaignKindSearch, in); got != "LFX | "+CampaignKindSearch+" | CNCF | KubeCon | brief-1" {
		t.Errorf("ComposeName = %q", got)
	}
}

// A convention name too long for Google is refused before any request, and the refusal names
// campaignName, the field the caller can shorten; without one it still names EventName/Project.
func TestValidateCampaignInputKind_LongNameNamesTheFieldToShorten(t *testing.T) {
	c := NewClient(testCreds(), testAccount(), WithClock(fixedClock()))
	named := sampleInput()
	named.NameBase = "Events | " + strings.Repeat("x", maxCampaignNameRunes)
	if err := c.ValidateCampaignInputKind(campaignKindSearch, named); err == nil || !strings.Contains(err.Error(), "shorten campaignName") {
		t.Errorf("named: err = %v, want a refusal naming campaignName", err)
	}
	legacy := sampleInput()
	legacy.EventName = strings.Repeat("x", maxCampaignNameRunes)
	if err := c.ValidateCampaignInputKind(campaignKindSearch, legacy); err == nil || !strings.Contains(err.Error(), "shorten EventName/Project") {
		t.Errorf("legacy: err = %v, want a refusal naming EventName/Project", err)
	}
}

func TestSanitizeNamePart(t *testing.T) {
	cases := map[string]string{
		"  hello  ":  "hello",
		"a | b":      "a b",
		"a||b":       "a b",
		"a  b\tc":    "a b c",
		"|leading":   "leading",
		"trailing|":  "trailing",
		"":           "",
		"   ":        "",
		"a\x00b":     "a b", // NUL (v23 forbids it in a name) → space, then collapsed
		"a\x00\x00b": "a b", // runs of control chars collapse to one space
		"\x00lead":   "lead",
		"trail\x00":  "trail",
		"a\x1bb":     "a b", // ESC (another control char) → space
		"\x00":       "",    // a lone NUL sanitizes to empty (rejected upstream)
	}
	for in, want := range cases {
		if got := sanitizeNamePart(in); got != want {
			t.Errorf("sanitizeNamePart(%q) = %q, want %q", in, got, want)
		}
	}
}

// An over-length composed name must be rejected BEFORE any :mutate call. Google Ads
// v23 limits CampaignBudget.name to 255 UTF-8 bytes and Campaign.name to 256
// characters; the budget name is composed+validated first, so for an ASCII name its
// 255-byte cap is the binding preflight guard. This asserts an oversized name never
// reaches a paid mutate (which would otherwise create nothing but waste a call, or —
// if only one side were checked — orphan a budget).
func TestCreateCampaign_OversizedNameRejectedPreflight(t *testing.T) {
	c := newCampaignClient(t,
		func(w http.ResponseWriter, _ *http.Request) {
			t.Error("budget must not be attempted")
			okBudget(w, nil)
		},
		func(w http.ResponseWriter, _ *http.Request) {
			t.Error("campaign must not be attempted")
			okCampaign(w, nil)
		},
	)
	// A ~300-char ASCII EventName makes both composed names exceed their caps; the
	// budget's 255-byte limit is checked first.
	in := CampaignInput{Project: "CNCF", EventName: strings.Repeat("x", 300), Budget: 50}
	_, err := c.CreateCampaign(context.Background(), in)
	if err == nil || !strings.Contains(err.Error(), "name exceeds") {
		t.Errorf("oversized name must be rejected preflight, got: %v", err)
	}
}

// validateEntityName must measure in the UNIT it is told to: the budget in UTF-8
// bytes and the campaign in characters. A multibyte name is the discriminator — e.g.
// 200 two-byte runes is 400 bytes (over the 255-byte budget cap) but only 200
// characters (under the 256-char campaign cap). Guards against measuring the budget
// in characters (which would let a multibyte name slip past the API's byte ceiling).
func TestValidateEntityName_UnitsBytesVsRunes(t *testing.T) {
	multibyte := strings.Repeat("é", 200) // 200 runes, 400 UTF-8 bytes
	// Budget: measured in bytes -> 400 > 255 -> rejected.
	if err := validateEntityName("budget", multibyte, len(multibyte), maxBudgetNameBytes, "UTF-8 bytes", "EventName/Project"); err == nil {
		t.Error("a 400-byte budget name must be rejected (byte-measured)")
	}
	// Campaign: measured in runes -> 200 <= 256 -> accepted.
	if err := validateEntityName("campaign", multibyte, utf8.RuneCountInString(multibyte), maxCampaignNameRunes, "characters", "EventName/Project"); err != nil {
		t.Errorf("a 200-rune campaign name must be accepted (rune-measured), got: %v", err)
	}
	// A 257-rune campaign name is over the 256-char cap.
	over := strings.Repeat("a", 257)
	if err := validateEntityName("campaign", over, utf8.RuneCountInString(over), maxCampaignNameRunes, "characters", "EventName/Project"); err == nil {
		t.Error("a 257-char campaign name must be rejected")
	}
}

// A 2xx whose resourceName is present but MALFORMED (no trailing id segment) yields no
// reconcilable id. On the CAMPAIGN step that is still a flat UNCONFIRMED (below). On the
// BUDGET step, #387 sends it through the same lookup as the empty-results shape, and the
// refusal below is what is left when the lookup settles nothing either.
func TestCreateCampaign_MalformedBudgetResourceNameRefusesAfterRecoveryFails(t *testing.T) {
	c := newCampaignClient(t,
		func(w http.ResponseWriter, _ *http.Request) {
			// resourceName with an empty id segment → resourceID() returns "".
			_, _ = io.WriteString(w, `{"results":[{"resourceName":"customers/1234567890/campaignBudgets/"}]}`)
		},
		func(w http.ResponseWriter, _ *http.Request) {
			t.Error("campaign must not be attempted")
			okCampaign(w, nil)
		},
	)
	_, err := c.CreateCampaign(context.Background(), sampleInput())
	if err == nil || !strings.Contains(err.Error(), "WAS created") {
		t.Errorf("a malformed budget resourceName must refuse on an existing budget, got: %v", err)
	}
	if err != nil && !strings.Contains(err.Error(), "malformed (no id segment)") {
		t.Errorf("the parse failure must survive into the refusal: %v", err)
	}
}

func TestCreateCampaign_MalformedCampaignResourceNameIsUnconfirmed(t *testing.T) {
	c := newCampaignClient(t, okBudget,
		func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"results":[{"resourceName":"noslash"}]}`)
		},
	)
	res, err := c.CreateCampaign(context.Background(), sampleInput())
	if err == nil || !strings.Contains(err.Error(), "UNCONFIRMED") {
		t.Errorf("malformed campaign resourceName must be UNCONFIRMED, got: %v", err)
	}
	// Budget succeeded, so it must remain reconcilable in the partial.
	if res == nil || res.CampaignBudgetID != "111" {
		t.Fatalf("partial must carry the created budget id 111, got %+v", res)
	}
}

func TestFirstResourceName(t *testing.T) {
	rn, id, err := firstResourceName([]byte(`{"results":[{"resourceName":"customers/1/campaigns/222"}]}`))
	if err != nil || rn != "customers/1/campaigns/222" || id != "222" {
		t.Fatalf("valid: got (%q,%q,%v)", rn, id, err)
	}
	for _, body := range []string{
		`{`,                                 // malformed JSON
		`{"results":[]}`,                    // no results
		`{"results":[{"resourceName":""}]}`, // empty resourceName
		`{"results":[{"resourceName":"noslash"}]}`,                // no id segment
		`{"results":[{"resourceName":"customers/1/campaigns/"}]}`, // empty id segment
	} {
		if _, _, err := firstResourceName([]byte(body)); err == nil {
			t.Errorf("firstResourceName(%s) must error", body)
		}
	}
}

// decode reads a JSON request body into a map.
func decode(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	m, err := decodeRequest(r)
	if err != nil {
		t.Fatalf("decode request body: %v", err)
	}
	return m
}

// decodeRequest is a handler-safe decoder that returns an error instead of calling t.Fatal.
// Use this inside httptest.Server handler goroutines to avoid calling t.Fatalf/FailNow from
// a non-test goroutine, which is not safe. See test-hygiene.md:httptest-handler-state-needs-synchronized-handoff.
func decodeRequest(r *http.Request) (map[string]any, error) {
	var m map[string]any
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
		return nil, err
	}
	return m, nil
}

// firstCreate returns operations[0].create from a decoded :mutate request body.
func firstCreate(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	ops, ok := body["operations"].([]any)
	if !ok || len(ops) == 0 {
		t.Fatalf("no operations in body: %v", body)
	}
	op, ok := ops[0].(map[string]any)
	if !ok {
		t.Fatalf("operation[0] not an object: %v", ops[0])
	}
	create, ok := op["create"].(map[string]any)
	if !ok {
		t.Fatalf("operation[0].create not an object: %v", op)
	}
	return create
}

// TestUpdateCampaignStatus_SendsUpdateMask verifies the mutate carries an UPDATE operation
// with an updateMask of "status" — and no create payload, since a :mutate operation must
// carry exactly one of create/update/remove.
func TestUpdateCampaignStatus_SendsUpdateMask(t *testing.T) {
	// Guarded: the handler runs on the server goroutine and the assertions read on the test
	// goroutine BEFORE the deferred Close() that would supply a happens-before edge.
	var mu sync.Mutex
	var body string
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"access_token":"tok","expires_in":3600,"token_type":"Bearer"}`)
	}))
	defer tokenSrv.Close()
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		body = string(b)
		mu.Unlock()
		_, _ = io.WriteString(w, `{"results":[{"resourceName":"customers/1234567890/campaigns/222"}]}`)
	}))
	defer apiSrv.Close()

	c := NewClient(testCreds(), testAccount(), WithTokenURL(tokenSrv.URL), WithBaseURL(apiSrv.URL), WithClock(fixedClock()))
	if err := c.UpdateCampaignStatus(context.Background(), "222", StatusPaused); err != nil {
		t.Fatalf("UpdateCampaignStatus: %v", err)
	}
	mu.Lock()
	got := body
	mu.Unlock()
	for _, want := range []string{`"updateMask":"status"`, `"status":"PAUSED"`, `campaigns/222`} {
		if !strings.Contains(got, want) {
			t.Errorf("body missing %s: %s", want, got)
		}
	}
	if strings.Contains(got, `"create"`) {
		t.Errorf("an update operation must not carry a create: %s", got)
	}
}

// A 2xx that acknowledges no operation is UNCONFIRMED, the same standard the ad group and
// ad stages hold their mutates to. This stage matters most of the three: on PAUSE it runs
// FIRST and gates the child cascade, so taking an unacknowledged flip as confirmed would
// send the children on from a state nobody verified.
func TestUpdateCampaignStatus_ShortMutateResponseIsUnconfirmed(t *testing.T) {
	for name, body := range map[string]string{
		"no results":     `{"results":[]}`,
		"results absent": `{}`,
		"malformed body": `not json at all`,
	} {
		t.Run(name, func(t *testing.T) {
			tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"access_token":"tok","expires_in":3600,"token_type":"Bearer"}`)
			}))
			defer tokenSrv.Close()
			apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, body)
			}))
			defer apiSrv.Close()

			c := NewClient(testCreds(), testAccount(), WithTokenURL(tokenSrv.URL), WithBaseURL(apiSrv.URL), WithClock(fixedClock()))
			err := c.UpdateCampaignStatus(context.Background(), "222", StatusPaused)
			if err == nil {
				t.Fatal("a 2xx acknowledging no operation must not be reported as a confirmed flip")
			}
			// The claim must be RETAINED: the flip may well have applied, so this has to read
			// as "verify before retrying", never as "nothing was modified".
			if !IsOutcomeUnconfirmed(err) {
				t.Errorf("error must satisfy IsOutcomeUnconfirmed so the claim is retained, got %v", err)
			}
			if !strings.Contains(err.Error(), "UNCONFIRMED") {
				t.Errorf("error text should say UNCONFIRMED for the operator: %v", err)
			}
		})
	}
}

// The over-refusal guard on the check above: MORE results than operations is Google
// reporting extra work, not evidence the flip went undone.
func TestUpdateCampaignStatus_ExtraResultsDoNotFailACorrectFlip(t *testing.T) {
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"access_token":"tok","expires_in":3600,"token_type":"Bearer"}`)
	}))
	defer tokenSrv.Close()
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"results":[{"resourceName":"customers/1234567890/campaigns/222"},{"resourceName":"customers/1234567890/campaigns/222"}]}`)
	}))
	defer apiSrv.Close()

	c := NewClient(testCreds(), testAccount(), WithTokenURL(tokenSrv.URL), WithBaseURL(apiSrv.URL), WithClock(fixedClock()))
	if err := c.UpdateCampaignStatus(context.Background(), "222", StatusEnabled); err != nil {
		t.Fatalf("extra results must not fail a correct flip: %v", err)
	}
}

// TestUpdateCampaignStatus_RejectsBadInput guards the input contract BEFORE any request. The
// campaign id interpolates into a resourceName, so a non-numeric id could alter the resource
// path — reject it rather than send it.
func TestUpdateCampaignStatus_RejectsBadInput(t *testing.T) {
	var mu sync.Mutex
	var reached bool
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"access_token":"tok","expires_in":3600,"token_type":"Bearer"}`)
	}))
	defer tokenSrv.Close()
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		reached = true
		mu.Unlock()
		_, _ = io.WriteString(w, `{"results":[]}`)
	}))
	defer apiSrv.Close()
	c := NewClient(testCreds(), testAccount(), WithTokenURL(tokenSrv.URL), WithBaseURL(apiSrv.URL), WithClock(fixedClock()))

	cases := []struct {
		name       string
		campaignID string
		status     string
	}{
		{"unsupported status", "222", "ACTIVE"}, // Google spells it ENABLED
		{"empty campaign id", "  ", StatusPaused},
		{"non-numeric campaign id", "222/../333", StatusPaused},
		{"campaign id with a query delimiter", "222?x=1", StatusPaused},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			reached = false
			mu.Unlock()
			if err := c.UpdateCampaignStatus(context.Background(), tc.campaignID, tc.status); err == nil {
				t.Fatal("expected a rejection")
			}
			mu.Lock()
			sawCall := reached
			mu.Unlock()
			if sawCall {
				t.Error("no API call should be made — the guard is up front")
			}
		})
	}
}

// TestUpdateCampaignStatus_RetriesThrottle pins the idempotent=true choice, which is the
// OPPOSITE of the create path's. A status flip has no idempotency key problem — re-applying
// the same ENABLED/PAUSED converges on identical state — so a throttled attempt must be
// retried rather than surfaced as an avoidable UNCONFIRMED failure under ordinary Google
// throttling. Without this test, flipping the flag back to false would silently remove
// throttle resilience.
func TestUpdateCampaignStatus_RetriesThrottle(t *testing.T) {
	var mu sync.Mutex
	var attempts int
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"access_token":"tok","expires_in":3600,"token_type":"Bearer"}`)
	}))
	defer tokenSrv.Close()
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		attempts++
		n := attempts
		mu.Unlock()
		if n == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"rate limited"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"results":[{"resourceName":"customers/1234567890/campaigns/222"}]}`)
	}))
	defer apiSrv.Close()

	c := NewClient(testCreds(), testAccount(),
		WithTokenURL(tokenSrv.URL), WithBaseURL(apiSrv.URL), WithClock(fixedClock()),
		withRetryBaseDelay(time.Millisecond))
	if err := c.UpdateCampaignStatus(context.Background(), "222", StatusPaused); err != nil {
		t.Fatalf("a throttled status update must be retried, not failed: %v", err)
	}
	mu.Lock()
	total := attempts
	mu.Unlock()
	if total < 2 {
		t.Errorf("attempts = %d, want >1 (the 429 must be retried; idempotent=false would abort)", total)
	}
}

// TestUpdateCampaignStatus_CancelDuringBackoffIsUnconfirmed pins the ambiguity of a
// cancellation that lands WHILE waiting to retry a 429. A request has already been sent (the
// 429 proves Google received it), so the outcome is AMBIGUOUS — not "not applied". Returning
// the bare context error would match neither transportError nor apiError, so the caller would
// be told the mutation definitely did not apply and would get no reconcile signal.
//
// This path is reachable in production without any user cancellation: the orchestrator wraps
// every toggle in context.WithTimeout(toggleCallTimeout), so a 429 followed by a deadline
// mid-backoff lands here.
func TestUpdateCampaignStatus_CancelDuringBackoffIsUnconfirmed(t *testing.T) {
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"access_token":"tok","expires_in":3600,"token_type":"Bearer"}`)
	}))
	defer tokenSrv.Close()
	// atomic, and cancellation is driven off the handler rather than off the clock. The
	// handler runs on net/http's goroutine while the assertions below run on the test's, so a
	// plain int is a data race the detector fails the whole package on. The 50ms sleep this
	// replaced was also a lost bet on scheduling: when the token exchange plus the first API
	// request did not finish inside it, cancel landed BEFORE any request was sent and the test
	// failed its own "fixture did not send a request" guard -- roughly one run in ten here.
	// Waiting for the first hit makes "cancelled AFTER a request was sent", which is the whole
	// premise, true by construction instead of by timing. The short sleep after it lets the
	// 429 response finish being read before the context dies, leaving the cancel inside the
	// 2s Retry-After backoff with three orders of magnitude to spare.
	var hits atomic.Int64
	sent := make(chan struct{}, 1)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Retry-After", "2") // long enough to cancel mid-backoff
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"rate limited"}}`)
		select {
		case sent <- struct{}{}:
		default:
		}
	}))
	defer apiSrv.Close()

	c := NewClient(testCreds(), testAccount(), WithTokenURL(tokenSrv.URL), WithBaseURL(apiSrv.URL), WithClock(fixedClock()))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-sent
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()

	err := c.UpdateCampaignStatus(ctx, "222", StatusPaused)
	if err == nil {
		t.Fatal("expected an error when the context is cancelled during the retry backoff")
	}
	if hits.Load() == 0 {
		t.Fatal("fixture did not send a request, so there is no ambiguity to classify")
	}
	if !IsOutcomeUnconfirmed(err) {
		t.Errorf("a cancellation AFTER a request was sent must stay UNCONFIRMED (verify before retry), got %T: %v", err, err)
	}
}

// TestUpdateCampaignStatus_AlreadyCanceledContextWithCachedToken exercises the path the
// dispatcher-level test cannot reach: a client whose OAuth token is ALREADY CACHED, with a
// context that is done before the call.
//
// This is the only case where the guard could matter. With a cold cache the token fetch
// surfaces the context error pre-send anyway; only with a warm cache does doRequest reach
// httpClient.Do, where an immediate context.Canceled would otherwise be wrapped as a
// transportError and misreported as an AMBIGUOUS upstream mutation. Priming here works because
// the same *Client is reused, unlike the dispatcher which builds a fresh client per call.
func TestUpdateCampaignStatus_AlreadyCanceledContextWithCachedToken(t *testing.T) {
	var mu sync.Mutex
	var apiCalls int
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"access_token":"tok","expires_in":3600,"token_type":"Bearer"}`)
	}))
	defer tokenSrv.Close()
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		apiCalls++
		mu.Unlock()
		_, _ = io.WriteString(w, `{"results":[{"resourceName":"customers/1234567890/campaigns/222"}]}`)
	}))
	defer apiSrv.Close()

	c := NewClient(testCreds(), testAccount(), WithTokenURL(tokenSrv.URL), WithBaseURL(apiSrv.URL), WithClock(fixedClock()))

	// Prime: this succeeds and leaves a valid token cached on THIS client.
	if err := c.UpdateCampaignStatus(context.Background(), "222", StatusPaused); err != nil {
		t.Fatalf("priming call should succeed: %v", err)
	}
	mu.Lock()
	primed := apiCalls
	mu.Unlock()
	if primed != 1 {
		t.Fatalf("priming call should have hit the API once, got %d", primed)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := c.UpdateCampaignStatus(ctx, "222", StatusPaused)
	if err == nil {
		t.Fatal("expected an error for an already-cancelled context")
	}
	mu.Lock()
	after := apiCalls
	mu.Unlock()
	if after != primed {
		t.Errorf("no request may be sent on an already-done context, but api calls went %d -> %d", primed, after)
	}
	// Nothing was sent, so the outcome is NOT ambiguous — reporting it as such would tell the
	// caller to go verify a mutation that never left the process.
	if IsOutcomeUnconfirmed(err) {
		t.Errorf("nothing was sent, so the outcome must not be UNCONFIRMED: %v", err)
	}
}

// TestValidateResourceKind_WrongCustomerRejected covers the account-ownership branch of
// validateResourceKind for every kind that reaches it: a 2xx mutate response naming a
// resource under a DIFFERENT customer must be rejected before the id is persisted.
//
// Without this, removing the `pathParts[1] != c.account.CustomerID` comparison would leave
// the suite green while the client persisted ids belonging to another Google Ads account —
// ids a later mutate would then address, or an operator would then chase in the wrong
// account. The existing negative cases only cover wrong KINDS and malformed composite ids,
// neither of which exercises this comparison.
func TestValidateResourceKind_WrongCustomerRejected(t *testing.T) {
	c := NewClient(testCreds(), testAccount(), WithClock(fixedClock()))
	const otherCustomer = "9999999999"

	cases := []struct {
		name             string
		kind             string
		resourceName     string
		requireNumericID bool
	}{
		{"campaign from another account", "campaigns", "customers/" + otherCustomer + "/campaigns/111", true},
		{"ad group from another account", "adGroups", "customers/" + otherCustomer + "/adGroups/222", true},
		{"ad group ad from another account", "adGroupAds", "customers/" + otherCustomer + "/adGroupAds/222~333", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := c.validateResourceKind(tc.kind, tc.resourceName, tc.requireNumericID)
			if err == nil {
				t.Fatalf("expected %s resource under customer %s to be rejected, got nil", tc.kind, otherCustomer)
			}
			if !strings.Contains(err.Error(), "different account") {
				t.Errorf("expected a different-account diagnostic, got: %v", err)
			}
			// The same shape under the CORRECT customer must still pass, so the test
			// fails on a broken ownership check rather than on an unrelated rejection.
			ok := strings.Replace(tc.resourceName, otherCustomer, testAccount().CustomerID, 1)
			if err := c.validateResourceKind(tc.kind, ok, tc.requireNumericID); err != nil {
				t.Errorf("expected %q to be accepted, got: %v", ok, err)
			}
		})
	}
}

// The Search half of the PRESENCE assertion — see the Demand Gen sibling in demandgen_test.go
// for why both channels need their own case. Location criteria alone do not restrict delivery:
// Google defaults positiveGeoTargetType to PRESENCE_OR_INTEREST, so a "US-targeted" campaign
// still serves to anyone worldwide showing interest in the US.
func TestCreateCampaign_RestrictsGeoToPresence(t *testing.T) {
	var body string
	c := newCampaignClient(t, okBudget, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		okCampaign(w, r)
	})

	if _, err := c.CreateCampaign(context.Background(), sampleInput()); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	if !strings.Contains(body, `"positiveGeoTargetType":"PRESENCE"`) {
		t.Errorf("Search campaign create does not set PRESENCE — its location criteria would be read as PRESENCE_OR_INTEREST.\nbody=%s", body)
	}
}

// TestCreateCampaign_SendsFlightWindowInGooglesFormat pins the conversion from the
// caller's YYYY-MM-DD to the "yyyy-MM-dd HH:mm:ss" Google's v23 start_date_time /
// end_date_time require.
//
// The FIELD NAMES are asserted, not just the values: `start_date`/`end_date` were REMOVED
// in v23, and sending those names is rejected as an unrecognized field rather than
// ignored — so a test that only checked the date text would pass against a payload Google
// refuses outright.
//
// The time components are asserted for the same reason they are set: 00:00:00 on the
// start and 23:59:59 on the end is what makes the end date INCLUSIVE. Dropping to
// 00:00:00 on the end would silently shorten every campaign by a day.
func TestCreateCampaign_SendsFlightWindowInGooglesFormat(t *testing.T) {
	// Mutex, not a bare capture: httptest runs each handler in its own goroutine, so the
	// write below and the read in the assertion need a happens-before edge.
	var mu sync.Mutex
	var body string
	c := newCampaignClient(t, okBudget, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		body = string(b)
		mu.Unlock()
		okCampaign(w, r)
	})

	in := sampleInput()
	in.StartDate = "2026-06-17"
	in.EndDate = "2026-06-20"

	if _, err := c.CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(body, `"startDateTime":"2026-06-17 00:00:00"`) {
		t.Errorf("start not sent as Google's v23 startDateTime at midnight.\nbody=%s", body)
	}
	if !strings.Contains(body, `"endDateTime":"2026-06-20 23:59:59"`) {
		t.Errorf("end not sent as Google's v23 endDateTime at end-of-day — the final day would not serve.\nbody=%s", body)
	}
	// The v22 spellings must not appear at all: Google rejects them, and a payload
	// carrying both would fail for a reason the dates themselves do not explain.
	if strings.Contains(body, `"startDate"`) || strings.Contains(body, `"endDate"`) {
		t.Errorf("payload carries the pre-v23 start_date/end_date spelling, which v23 rejects.\nbody=%s", body)
	}
}

// TestCreateCampaign_OmitsAnAbsentFlightWindow pins that no window means NO field, rather
// than an empty one. Google rejects "" on these fields, so sending them empty would turn
// every campaign created without dates — which is every campaign created before this
// existed — into a create failure.
func TestCreateCampaign_OmitsAnAbsentFlightWindow(t *testing.T) {
	// Mutex, not a bare capture: httptest runs each handler in its own goroutine, so the
	// write below and the read in the assertion need a happens-before edge.
	var mu sync.Mutex
	var body string
	c := newCampaignClient(t, okBudget, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		body = string(b)
		mu.Unlock()
		okCampaign(w, r)
	})

	if _, err := c.CreateCampaign(context.Background(), sampleInput()); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Contains(body, "startDateTime") || strings.Contains(body, "endDateTime") {
		t.Errorf("an absent flight window still emitted a date field; Google rejects an empty one.\nbody=%s", body)
	}
}

// TestCreateCampaign_RefusesAnImpossibleFlightWindow covers the two ways a window can be
// wrong, and asserts the refusal happens BEFORE any mutate — the handler would fail the
// test if it were reached, which is the property that keeps a typo from orphaning a paid
// campaign behind a committed budget.
func TestCreateCampaign_RefusesAnImpossibleFlightWindow(t *testing.T) {
	for name, tc := range map[string]struct{ start, end, want string }{
		"end before start":      {"2026-06-20", "2026-06-17", "must not be before start date"},
		"unparseable start":     {"17/06/2026", "2026-06-20", "campaign start"},
		"unparseable end":       {"2026-06-17", "June 20 2026", "campaign end"},
		"start is not a date":   {"soon", "", "campaign start"},
		"end alone unparseable": {"", "whenever", "campaign end"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCampaignClient(t, func(w http.ResponseWriter, r *http.Request) {
				t.Error("budget mutate was reached — an invalid window must be refused before anything commits")
				okBudget(w, r)
			}, func(w http.ResponseWriter, r *http.Request) {
				t.Error("campaign mutate was reached — an invalid window must be refused before anything commits")
				okCampaign(w, r)
			})

			in := sampleInput()
			in.StartDate, in.EndDate = tc.start, tc.end

			_, err := c.CreateCampaign(context.Background(), in)
			if err == nil {
				t.Fatalf("CreateCampaign accepted an impossible window (start=%q end=%q)", tc.start, tc.end)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %q, want it to name %q so the operator knows which end is wrong", err, tc.want)
			}
		})
	}
}

// A caller may widen location targeting to people interested in the locations (Google Ads review
// finding I8). Asked for, the Search create sends PRESENCE_OR_INTEREST; omitted, it keeps PRESENCE
// (TestCreateCampaign_RestrictsGeoToPresence).
func TestCreateCampaign_SendsPresenceOrInterestWhenAsked(t *testing.T) {
	var (
		mu   sync.Mutex
		body string
	)
	c := newCampaignClient(t, okBudget, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		body = string(b)
		mu.Unlock()
		okCampaign(w, r)
	})

	in := sampleInput()
	in.GeoTargetType = GeoTargetTypePresenceOrInterest
	if _, err := c.CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(body, `"positiveGeoTargetType":"PRESENCE_OR_INTEREST"`) {
		t.Errorf("Search campaign create ignored GeoTargetType presence-or-interest.\nbody=%s", body)
	}
}

func TestPositiveGeoTargetType(t *testing.T) {
	for in, want := range map[string]string{
		"":                              geoTargetPresence,
		GeoTargetTypePresence:           geoTargetPresence,
		GeoTargetTypePresenceOrInterest: geoTargetPresenceOrInterest,
	} {
		if got := (CampaignInput{GeoTargetType: in}).positiveGeoTargetType(); got != want {
			t.Errorf("GeoTargetType %q: got %q, want %q", in, got, want)
		}
	}
}
