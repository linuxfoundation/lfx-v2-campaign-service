// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// accountTotalsCampaigns is monitorScopeCampaigns plus the recorded-owner lookup the account-wide
// read labels its rows with; this account has no recorded campaigns.
type accountTotalsCampaigns struct {
	monitorScopeCampaigns
}

func (accountTotalsCampaigns) RecordedCampaignOwners(context.Context, model.Provider, []string) ([]model.RecordedCampaignOwner, error) {
	return nil, nil
}

// linkedInCompletedOnlyDispatcher answers the prod case of #784 (LF Events, 14 Dec): the campaign
// list, which asks only for ACTIVE and PAUSED campaigns, is empty, while the account-level Ad
// Analytics pivot holds the two COMPLETED ad sets that served in the window.
func linkedInCompletedOnlyDispatcher(t *testing.T) *LinkedInDispatcher {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "adAnalytics") {
			_, _ = io.WriteString(w, `{"elements":[`+
				`{"pivotValues":["urn:li:sponsoredCampaign:2001"],"impressions":20000,"clicks":70,"costInLocalCurrency":"486.31","externalWebsiteConversions":6},`+
				`{"pivotValues":["urn:li:sponsoredCampaign:2002"],"impressions":19806,"clicks":72,"costInLocalCurrency":"483.50","externalWebsiteConversions":5}]}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/adAccounts/538170226") {
			// The ad account itself, read for its currency only because no campaign is listed.
			_, _ = io.WriteString(w, `{"id":538170226,"name":"LF Events","currency":"USD"}`)
			return
		}
		_, _ = io.WriteString(w, `{"elements":[],"metadata":{}}`)
	}))
	t.Cleanup(srv.Close)
	return NewLinkedInDispatcher(&scopedConnReader{
		rows: map[string]*model.Connection{model.SystemProjectID: systemLinkedInRow()},
	}, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))
}

// #784: the account-wide monitor lists only the campaigns enabled now, but its totals are the
// account's whole delivery in the window, so a KPI strip over an account whose only spend came
// from completed campaigns matches Campaign Manager rather than reading $0. The project-scoped
// read is unchanged: its totals are its own (here empty) list's.
func TestLinkedIn_AccountWideMonitor_TotalsCoverCompletedCampaigns(t *testing.T) {
	t.Setenv(constants.EnvAccountMonitorAccountScopeEnabled, "true")
	d := linkedInCompletedOnlyDispatcher(t)
	o := service.NewOrchestrator(accountTotalsCampaigns{monitorScopeCampaigns{live: map[string][]model.ProjectCampaignScope{
		"tlf": {liRecorded("1001", "538170226")},
	}}}, nil, map[model.Provider]service.PlatformDispatcher{model.ProviderLinkedInAds: d})
	svc := linkedInMonitorService(o)
	account := "538170226"
	scope := "account"

	got, err := svc.MonitorLinkedinAdsAccount(context.Background(), &conn.MonitorLinkedinAdsAccountPayload{
		ProjectID: "tlf", AccountID: &account, Days: 30, Scope: &scope})
	if err != nil {
		t.Fatalf("account-wide read: %v", err)
	}
	if len(got.Campaigns) != 0 {
		t.Errorf("campaigns = %d rows, want none (the list stays enabled-only)", len(got.Campaigns))
	}
	tot := got.Totals
	if tot == nil {
		t.Fatal("totals absent")
	}
	if math.Abs(tot.Spend-969.81) > 1e-6 || tot.Impressions != 39806 || tot.Clicks != 142 {
		t.Errorf("totals spend=%v impressions=%d clicks=%d, want the account's 969.81, 39806 and 142", tot.Spend, tot.Impressions, tot.Clicks)
	}
	if tot.Conversions == nil || *tot.Conversions != 11 {
		t.Errorf("totals conversions = %v, want 11", tot.Conversions)
	}
	if got.Currency == nil || *got.Currency != "USD" {
		t.Errorf("currency = %v, want USD from the ad account: no listed budget names it", got.Currency)
	}
	if tot.CampaignCount != 0 || tot.UnmeasuredCampaigns != 0 {
		t.Errorf("campaign_count=%d unmeasured=%d, want 0 and 0", tot.CampaignCount, tot.UnmeasuredCampaigns)
	}
	if len(got.ActionItems) != 0 {
		t.Errorf("action items = %d, want none: the rule engine sees only the listed rows", len(got.ActionItems))
	}

	t.Run("project-scoped read keeps its own totals", func(t *testing.T) {
		got, err := svc.MonitorLinkedinAdsAccount(context.Background(), &conn.MonitorLinkedinAdsAccountPayload{
			ProjectID: "tlf", AccountID: &account, Days: 30})
		if err != nil {
			t.Fatalf("project-scoped read: %v", err)
		}
		if got.Totals == nil || got.Totals.Spend != 0 || got.Totals.Impressions != 0 || got.Totals.Clicks != 0 {
			t.Errorf("project-scoped totals = %+v, want zero: the account's delivery is not this project's", got.Totals)
		}
	})
}
