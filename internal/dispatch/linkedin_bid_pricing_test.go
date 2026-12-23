// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// forecastPricingServer answers audienceCounts and adBudgetPricing and records each request.
type forecastPricingServer struct {
	mu       sync.Mutex
	requests []string // "path?rawquery"
}

func newForecastPricingServer(t *testing.T, pricingStatus int, pricingBody string) (*httptest.Server, *forecastPricingServer) {
	t.Helper()
	rec := &forecastPricingServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.mu.Lock()
		rec.requests = append(rec.requests, r.URL.Path+"?"+r.URL.RawQuery)
		rec.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/audienceCounts":
			_, _ = io.WriteString(w, `{"elements":[{"active":0,"total":48000}]}`)
		case "/adBudgetPricing":
			w.WriteHeader(pricingStatus)
			_, _ = io.WriteString(w, pricingBody)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

func (f *forecastPricingServer) all() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

const dispatchBidPricingBody = `{"elements":[{"bidLimits":{"max":{"amount":"100.0","currencyCode":"USD"},"min":{"amount":"4.0","currencyCode":"USD"}},"dailyBudgetLimits":{"default":{"amount":"25.00","currencyCode":"USD"},"max":{"amount":"1000000.00","currencyCode":"USD"},"min":{"amount":"10.00","currencyCode":"USD"}},"suggestedBid":{"default":{"amount":"7.10","currencyCode":"USD"},"max":{"amount":"11.14","currencyCode":"USD"},"min":{"amount":"7.10","currencyCode":"USD"}}}]}`

// The suggested bid is asked on the connection's account, for the create's own criteria and
// bidding, after the count.
func TestLinkedIn_ForecastBidPricingSendsTheCreateCampaign(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsTargetingEnabled, "true")
	srv, rec := newForecastPricingServer(t, http.StatusOK, dispatchBidPricingBody)
	d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))

	q := forecastQuery()
	q.BidPricing = &model.LinkedInBidPricingQuery{Objective: linkedinObjectiveConversions, Manual: true, DailyBudgetUSD: bidPricingBudget(40)}
	res, called, err := d.ForecastLinkedInAudience(context.Background(), "cncf", model.ProviderLinkedInAds, q)
	if err != nil || !called {
		t.Fatalf("ForecastLinkedInAudience = %v (called %v)", err, called)
	}
	if res.AudienceCount != 48000 || res.BidPricing == nil {
		t.Fatalf("res = %+v", res)
	}
	bp := res.BidPricing
	if bp.AccountID != "123456789" || bp.BidType != "CPC" || bp.CampaignType != "SPONSORED_UPDATES" ||
		bp.ObjectiveType != linkedin.ObjectiveWebsiteConversion || bp.OptimizationTargetType != linkedin.OptimizationTargetNone {
		t.Errorf("pricing request = %+v", bp)
	}
	if bp.SuggestedBidDefault == nil || *bp.SuggestedBidDefault != (model.Money{Amount: "7.10", CurrencyCode: "USD"}) ||
		bp.BidLimitMin == nil || bp.BidLimitMin.Amount != "4.0" || bp.DailyBudgetMax == nil || bp.DailyBudgetMax.Amount != "1000000.00" {
		t.Errorf("pricing answer = %+v", bp)
	}
	reqs := rec.all()
	if len(reqs) != 2 || !strings.HasPrefix(reqs[0], "/audienceCounts?") || !strings.HasPrefix(reqs[1], "/adBudgetPricing?") {
		t.Fatalf("requests = %v, want audienceCounts then adBudgetPricing", reqs)
	}
	// The same criteria in both requests.
	criteria := reqs[0][strings.Index(reqs[0], "targetingCriteria="):]
	for _, want := range []string{
		"account=urn%3Ali%3AsponsoredAccount%3A123456789", "bidType=CPC", "campaignType=SPONSORED_UPDATES", "currency=USD",
		"dailyBudget=(amount:40.00,currencyCode:USD)", "matchType=EXACT", "objectiveType=WEBSITE_CONVERSION",
		"optimizationTargetType=NONE", "q=criteriaV2", criteria,
	} {
		if !strings.Contains(reqs[1], want) {
			t.Errorf("pricing request %s\nmissing %s", reqs[1], want)
		}
	}
}

// Without BidPricing the forecast stays one audienceCounts request.
func TestLinkedIn_ForecastWithoutBidPricingMakesOneRequest(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsTargetingEnabled, "true")
	srv, rec := newForecastPricingServer(t, http.StatusOK, dispatchBidPricingBody)
	d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))
	res, _, err := d.ForecastLinkedInAudience(context.Background(), "cncf", model.ProviderLinkedInAds, forecastQuery())
	if err != nil {
		t.Fatal(err)
	}
	if res.BidPricing != nil || len(rec.all()) != 1 {
		t.Errorf("res = %+v, requests %v; want no pricing and one request", res, rec.all())
	}
}

// A bidding the create refuses, an unknown objective, or an ad account the create may not name is
// refused before any request.
func TestLinkedIn_ForecastBidPricingRefusesBeforeAnyRequest(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsTargetingEnabled, "true")
	t.Setenv(constants.EnvLinkedInAdsAccountSelectionEnabled, "")
	srv, rec := newForecastPricingServer(t, http.StatusOK, dispatchBidPricingBody)
	d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))
	cases := map[string]model.LinkedInBidPricingQuery{
		"text without manual":      {Format: linkedin.FormatText},
		"unknown objective":        {Objective: "awareness"},
		"lead gen manual":          {Objective: linkedinObjectiveLeadGeneration, Manual: true},
		"daily budget under $10":   {DailyBudgetUSD: bidPricingBudget(2)},
		"another account, sel off": {AdAccountID: "555"},
	}
	for name, bp := range cases {
		t.Run(name, func(t *testing.T) {
			q := forecastQuery()
			q.BidPricing = &bp
			_, _, err := d.ForecastLinkedInAudience(context.Background(), "cncf", model.ProviderLinkedInAds, q)
			if _, ok := domain.AsPreflightRefusal(err); !ok {
				t.Fatalf("err = %v, want a pre-flight refusal", err)
			}
		})
	}
	if n := len(rec.all()); n != 0 {
		t.Errorf("requests = %d, want 0", n)
	}
}

// A connection with no selected account can count, but cannot price.
func TestLinkedIn_ForecastBidPricingNeedsAnAccount(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsTargetingEnabled, "true")
	srv, rec := newForecastPricingServer(t, http.StatusOK, dispatchBidPricingBody)
	conn := activeLinkedInConn(goodLinkedInCreds)
	conn.AccountID = ""
	d := NewLinkedInDispatcher(fakeConnReader{conn: conn}, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))
	q := forecastQuery()
	q.BidPricing = &model.LinkedInBidPricingQuery{}
	_, called, err := d.ForecastLinkedInAudience(context.Background(), "cncf", model.ProviderLinkedInAds, q)
	if !errors.Is(err, domain.ErrAccountNotSelected) || called {
		t.Fatalf("err = %v (called %v), want ErrAccountNotSelected before any request", err, called)
	}
	if n := len(rec.all()); n != 0 {
		t.Errorf("requests = %d, want 0", n)
	}
}

// A pricing failure fails the read: no audience count is answered without the price asked for.
func TestLinkedIn_ForecastBidPricingUpstreamFailure(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsTargetingEnabled, "true")
	srv, rec := newForecastPricingServer(t, http.StatusTooManyRequests, `{"message":"throttled"}`)
	d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))
	q := forecastQuery()
	q.BidPricing = &model.LinkedInBidPricingQuery{}
	res, called, err := d.ForecastLinkedInAudience(context.Background(), "cncf", model.ProviderLinkedInAds, q)
	if err == nil || !called || res != nil {
		t.Fatalf("res %+v err %v (called %v), want an upstream error", res, err, called)
	}
	if _, ok := domain.AsPreflightRefusal(err); ok {
		t.Errorf("an upstream failure read as a pre-flight refusal: %v", err)
	}
	if n := len(rec.all()); n != 2 {
		t.Errorf("requests = %d, want 2 (pricing sent once)", n)
	}
}

func bidPricingBudget(f float64) *float64 { return &f }

// A malformed stored account is the connection's defect, refused before the count is sent.
func TestLinkedIn_ForecastBidPricingRefusesMalformedStoredAccount(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsTargetingEnabled, "true")
	for _, acct := range []string{"0123", "0", "99999999999999999999"} {
		srv, rec := newForecastPricingServer(t, http.StatusOK, dispatchBidPricingBody)
		conn := activeLinkedInConn(goodLinkedInCreds)
		conn.AccountID = acct
		d := NewLinkedInDispatcher(fakeConnReader{conn: conn}, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))
		q := forecastQuery()
		q.BidPricing = &model.LinkedInBidPricingQuery{}
		_, called, err := d.ForecastLinkedInAudience(context.Background(), "cncf", model.ProviderLinkedInAds, q)
		if !errors.Is(err, domain.ErrProviderConfigInvalid) || called {
			t.Errorf("account %q: err = %v (called %v), want ErrProviderConfigInvalid before any request", acct, err, called)
		}
		if n := len(rec.all()); n != 0 {
			t.Errorf("account %q: requests = %d, want 0", acct, n)
		}
	}
}

// The LF system row with no account is the operator's defect: the refusal keeps its system
// provenance, as discovery's other refusals do.
func TestLinkedIn_ForecastBidPricingSystemRowWithoutAccountIsSystemScoped(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsTargetingEnabled, "true")
	srv, rec := newForecastPricingServer(t, http.StatusOK, dispatchBidPricingBody)
	sys := grantedSystemRow()
	sys.AccountID = ""
	d := NewLinkedInDispatcher(&scopedConnReader{rows: map[string]*model.Connection{model.SystemProjectID: sys}}, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))
	q := forecastQuery()
	q.BidPricing = &model.LinkedInBidPricingQuery{}
	_, called, err := d.ForecastLinkedInAudience(context.Background(), "cncf", model.ProviderLinkedInAds, q)
	if !errors.Is(err, domain.ErrSystemConnectionNotUsable) || !errors.Is(err, domain.ErrAccountNotSelected) || called {
		t.Fatalf("err = %v (called %v), want a system-scoped ErrAccountNotSelected before any request", err, called)
	}
	if n := len(rec.all()); n != 0 {
		t.Errorf("requests = %d, want 0", n)
	}
}
