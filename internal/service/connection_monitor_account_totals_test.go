// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// #784: the account-wide monitor's totals are the account's whole delivery in the window, while
// its campaign list stays enabled-only (#751). Here the only delivery comes from a PAUSED campaign
// and a COMPLETED one the account-wide filter leaves out: the list is empty and the totals equal
// that delivery. The dispatchers supply no account-level figure, so this is the shared path's
// fallback: every listed row summed before the status filter.
func TestMonitorAccount_AccountWideTotalsCoverPausedDelivery(t *testing.T) {
	t.Setenv(constants.EnvAccountMonitorAccountScopeEnabled, "true")
	for _, tc := range []struct {
		name     string
		provider model.Provider
		account  string
		paused   string
	}{
		{name: "google ads", provider: model.ProviderGoogleAds, account: "1234567890", paused: "PAUSED"},
		{name: "meta", provider: model.ProviderMetaAds, account: "act_1001", paused: "PAUSED"},
		{name: "reddit", provider: model.ProviderRedditAds, account: "a2_owner", paused: "PAUSED"},
		{name: "linkedin", provider: model.ProviderLinkedInAds, account: "512345678", paused: "PAUSED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conv := 3.0
			live := []model.AccountCampaignMetrics{
				{PlatformCampaignID: "c1", Name: "paused, delivered", Status: tc.paused, Spend: 486.31, Impressions: 20000, Clicks: 70, Conversions: &conv},
				{PlatformCampaignID: "c2", Name: "completed, delivered", Status: "COMPLETED", Spend: 483.5, Impressions: 19806, Clicks: 72},
			}
			repo := scopeRepo([]string{"c1"}, nil)
			svc := liveScopeService(tc.provider,
				&scopedLiveDispatcher{mockAccountMetricsReaderDispatcher: mockAccountMetricsReaderDispatcher{rows: live}}, repo)

			got, err := accountWideCall(t, tc.provider, svc, tc.account)
			if err != nil {
				t.Fatalf("account-wide read: %v", err)
			}
			if len(got.Campaigns) != 0 {
				t.Errorf("campaigns = %v, want none (enabled-only list)", campaignIDs(got))
			}
			assertAccountTotals(t, got.Totals, 969.81, 39806, 142)
			if got.Totals.Conversions == nil || *got.Totals.Conversions != 3 {
				t.Errorf("conversions = %v, want 3", got.Totals.Conversions)
			}
			if got.Totals.CampaignCount != 0 {
				t.Errorf("campaign_count = %d, want 0 (the length of the campaigns array)", got.Totals.CampaignCount)
			}
		})
	}
}

func assertAccountTotals(t *testing.T, got *conn.AccountMonitorTotals, spend float64, impressions, clicks int64) {
	t.Helper()
	if got == nil {
		t.Fatal("totals absent")
	}
	if d := got.Spend - spend; d > 1e-6 || d < -1e-6 || got.Impressions != impressions || got.Clicks != clicks {
		t.Errorf("totals spend=%v impressions=%d clicks=%d, want %v, %d and %d", got.Spend, got.Impressions, got.Clicks, spend, impressions, clicks)
	}
}

// totalsLiveDispatcher is a live-read dispatcher that also reports an account-level figure, as the
// real Google Ads, LinkedIn, Meta and Reddit dispatchers do (#784).
type totalsLiveDispatcher struct {
	*scopedLiveDispatcher
	totals *model.AccountDeliveryTotals
}

func (d *totalsLiveDispatcher) ReadAccountMonitor(ctx context.Context, projectID string, platform model.Provider, accountID string, days int) (*model.AccountMonitorRead, error) {
	rows, err := d.ListAccountCampaignMetrics(ctx, projectID, platform, accountID, days)
	if err != nil {
		return nil, err
	}
	t := *d.totals
	return &model.AccountMonitorRead{Rows: rows, AccountTotals: &t}, nil
}

// The dispatcher's account-level figure wins over the listed rows on the account-wide read, and
// never reaches a project-scoped read, which on a shared account would otherwise publish other
// foundations' spend. The rule engine still sees only the listed rows.
func TestMonitorAccount_AccountTotalsOnlyOnAccountWideRead(t *testing.T) {
	t.Setenv(constants.EnvAccountMonitorAccountScopeEnabled, "true")
	conv := 11.0
	newSvc := func() *ConnectionService {
		live := []model.AccountCampaignMetrics{
			{PlatformCampaignID: "c1", Name: "own", Status: "ACTIVE", Spend: 5, Impressions: 100, Clicks: 2},
			{PlatformCampaignID: "c2", Name: "paused", Status: "PAUSED", Spend: 1, Impressions: 10},
		}
		repo := scopeRepo([]string{"c1"}, nil)
		repo.recordedProjects = map[string]string{"c1": "p"}
		d := &totalsLiveDispatcher{
			scopedLiveDispatcher: &scopedLiveDispatcher{mockAccountMetricsReaderDispatcher: mockAccountMetricsReaderDispatcher{rows: live}},
			totals: &model.AccountDeliveryTotals{Spend: 969.81, Impressions: 39806, Clicks: 142, Conversions: &conv,
				Unmeasured: 1, Source: "test"},
		}
		return liveScopeService(model.ProviderLinkedInAds, d, repo)
	}

	got, err := accountWideCall(t, model.ProviderLinkedInAds, newSvc(), "512345678")
	if err != nil {
		t.Fatalf("account-wide read: %v", err)
	}
	if ids := campaignIDs(got); len(ids) != 1 || ids[0] != "c1" {
		t.Errorf("campaigns = %v, want [c1]", ids)
	}
	assertAccountTotals(t, got.Totals, 969.81, 39806, 142)
	if got.Totals.Conversions == nil || *got.Totals.Conversions != 11 || got.Totals.UnmeasuredCampaigns != 1 || got.Totals.CampaignCount != 1 {
		t.Errorf("totals = %+v, want conversions 11, unmeasured 1, campaign_count 1", got.Totals)
	}
	for _, it := range got.ActionItems {
		if it.CampaignID != nil && *it.CampaignID != "c1" {
			t.Errorf("action item for %s, want only listed rows evaluated", *it.CampaignID)
		}
	}

	scoped, err := newSvc().MonitorLinkedinAdsAccount(ctxWithActor(testActor), &conn.MonitorLinkedinAdsAccountPayload{
		ProjectID: "p", AccountID: strPtr("512345678"), Days: 30})
	if err != nil {
		t.Fatalf("project-scoped read: %v", err)
	}
	assertAccountTotals(t, scoped.Totals, 5, 100, 2)
}

// deliveryTotalsDispatcher is a rows-only live dispatcher with the extra account-level totals read
// Google Ads and Reddit implement (AccountDeliveryTotalsReader), counting its calls.
type deliveryTotalsDispatcher struct {
	*scopedLiveDispatcher
	totals *model.AccountDeliveryTotals
	err    error
	calls  int
	// window is the one the account read reports; gotWindow is what the totals read was given.
	window    model.MonitorWindow
	gotWindow model.MonitorWindow
}

func (d *deliveryTotalsDispatcher) ReadAccountMonitor(ctx context.Context, projectID string, platform model.Provider, accountID string, days int) (*model.AccountMonitorRead, error) {
	rows, err := d.ListAccountCampaignMetrics(ctx, projectID, platform, accountID, days)
	if err != nil {
		return nil, err
	}
	w := d.window
	return &model.AccountMonitorRead{Rows: rows, Window: &w}, nil
}

func (d *deliveryTotalsDispatcher) ReadAccountDeliveryTotals(_ context.Context, _ string, _ model.Provider, _ string, window model.MonitorWindow) (*model.AccountDeliveryTotals, error) {
	d.calls++
	d.gotWindow = window
	if d.err != nil {
		return nil, d.err
	}
	t := *d.totals
	return &t, nil
}

// currencyTotalsDispatcher is a rows-only live dispatcher that can read the account's currency
// (AccountCurrencyReader), as LinkedIn's does (#784).
type currencyTotalsDispatcher struct {
	*scopedLiveDispatcher
	currency string
	calls    int
}

func (d *currencyTotalsDispatcher) ReadAccountCurrency(context.Context, string, model.Provider, string) (string, error) {
	d.calls++
	return d.currency, nil
}

// The extra account-level read is made on the account-wide read only, its figure is used when it
// is at least the listed rows' own sum, and its currency labels the totals when no campaign is
// listed. A failed read, or a figure below the listed rows, falls back to the listed rows.
func TestMonitorAccount_AccountDeliveryTotalsReader(t *testing.T) {
	t.Setenv(constants.EnvAccountMonitorAccountScopeEnabled, "true")
	paused := []model.AccountCampaignMetrics{
		{PlatformCampaignID: "c1", Name: "paused", Status: "PAUSED", Spend: 40, Impressions: 500, Clicks: 5},
	}
	window := model.MonitorWindow{Start: time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)}
	newSvc := func(rows []model.AccountCampaignMetrics, totals *model.AccountDeliveryTotals, err error) (*ConnectionService, *deliveryTotalsDispatcher) {
		d := &deliveryTotalsDispatcher{
			scopedLiveDispatcher: &scopedLiveDispatcher{mockAccountMetricsReaderDispatcher: mockAccountMetricsReaderDispatcher{rows: rows}},
			totals:               totals, err: err, window: window,
		}
		return liveScopeService(model.ProviderGoogleAds, d, scopeRepo([]string{"c1"}, nil)), d
	}

	t.Run("account-wide uses the account figure and its currency, over the read's window", func(t *testing.T) {
		svc, d := newSvc(nil, &model.AccountDeliveryTotals{Spend: 969.81, Impressions: 39806, Clicks: 142, Currency: "JPY", Unmeasured: 2, Source: "test"}, nil)
		got, err := accountWideCall(t, model.ProviderGoogleAds, svc, "1234567890")
		if err != nil {
			t.Fatal(err)
		}
		if d.calls != 1 {
			t.Errorf("totals reads = %d, want 1", d.calls)
		}
		if d.gotWindow != window {
			t.Errorf("totals read window = %+v, want the account read's %+v", d.gotWindow, window)
		}
		assertAccountTotals(t, got.Totals, 969.81, 39806, 142)
		if got.Totals.UnmeasuredCampaigns != 2 {
			t.Errorf("unmeasured = %d, want the accepted figure's 2", got.Totals.UnmeasuredCampaigns)
		}
		if got.Currency == nil || *got.Currency != "JPY" {
			t.Errorf("currency = %v, want JPY from the account-level read", got.Currency)
		}
	})
	t.Run("project-scoped read makes no totals read", func(t *testing.T) {
		svc, d := newSvc(paused, &model.AccountDeliveryTotals{Spend: 969.81, Source: "test"}, nil)
		if _, err := svc.MonitorGoogleAdsAccount(ctxWithActor(testActor), &conn.MonitorGoogleAdsAccountPayload{
			ProjectID: "p", AccountID: strPtr("1234567890"), Days: 30}); err != nil {
			t.Fatal(err)
		}
		if d.calls != 0 {
			t.Errorf("totals reads = %d on a project-scoped read, want 0", d.calls)
		}
	})
	t.Run("a failed read falls back to the listed rows", func(t *testing.T) {
		svc, _ := newSvc(paused, nil, errors.New("upstream 503"))
		got, err := accountWideCall(t, model.ProviderGoogleAds, svc, "1234567890")
		if err != nil {
			t.Fatalf("a failed totals read must not fail the monitor: %v", err)
		}
		assertAccountTotals(t, got.Totals, 40, 500, 5)
		if got.Totals.UnmeasuredCampaigns != 1 {
			t.Errorf("unmeasured = %d, want 1: the listed rows cannot see every campaign's delivery", got.Totals.UnmeasuredCampaigns)
		}
	})
	// Copilot's case on #788: the customer row would not parse (Unmeasured=1, zero delivery), an
	// enabled campaign has readable delivery, so the listed sum wins. The response must still say
	// that account delivery was not fully read.
	t.Run("a figure below the listed rows is distrusted, its unmeasured count kept", func(t *testing.T) {
		for _, tc := range []struct {
			name             string
			figureUnmeasured int
			rows             []model.AccountCampaignMetrics
			want             int
		}{
			{name: "the figure's own count", figureUnmeasured: 3, rows: paused, want: 3},
			{name: "at least 1 when the figure counted none", figureUnmeasured: 0, rows: paused, want: 1},
			{name: "the rows' count when larger", figureUnmeasured: 1, rows: append([]model.AccountCampaignMetrics{
				{PlatformCampaignID: "c2", Status: "ENABLED", FetchFailed: true},
				{PlatformCampaignID: "c3", Status: "ENABLED", FetchFailed: true},
			}, paused...), want: 2},
		} {
			t.Run(tc.name, func(t *testing.T) {
				svc, _ := newSvc(tc.rows, &model.AccountDeliveryTotals{Unmeasured: tc.figureUnmeasured, Source: "test"}, nil)
				got, err := accountWideCall(t, model.ProviderGoogleAds, svc, "1234567890")
				if err != nil {
					t.Fatal(err)
				}
				assertAccountTotals(t, got.Totals, 40, 500, 5)
				if got.Totals.UnmeasuredCampaigns != tc.want {
					t.Errorf("unmeasured = %d, want %d", got.Totals.UnmeasuredCampaigns, tc.want)
				}
			})
		}
	})
}

// LinkedIn's case (#784, LF Events): no campaign is listed, so no budget names the currency and
// the analytics read carries none. The account currency read labels the totals; it is not made
// when a listed campaign already named the currency's absence or presence, nor on a scoped read.
func TestMonitorAccount_AccountWideEmptyListReadsAccountCurrency(t *testing.T) {
	t.Setenv(constants.EnvAccountMonitorAccountScopeEnabled, "true")
	newSvc := func(rows []model.AccountCampaignMetrics) (*ConnectionService, *currencyTotalsDispatcher) {
		d := &currencyTotalsDispatcher{
			scopedLiveDispatcher: &scopedLiveDispatcher{mockAccountMetricsReaderDispatcher: mockAccountMetricsReaderDispatcher{rows: rows}},
			currency:             "EUR",
		}
		return liveScopeService(model.ProviderLinkedInAds, d, scopeRepo([]string{"c1"}, nil)), d
	}

	svc, d := newSvc(nil)
	got, err := accountWideCall(t, model.ProviderLinkedInAds, svc, "512345678")
	if err != nil {
		t.Fatal(err)
	}
	if got.Currency == nil || *got.Currency != "EUR" || d.calls != 1 {
		t.Errorf("currency = %v after %d reads, want EUR from one account currency read", got.Currency, d.calls)
	}

	svc, d = newSvc([]model.AccountCampaignMetrics{{PlatformCampaignID: "c1", Status: "PAUSED", Spend: 1, Impressions: 10}})
	if _, err := accountWideCall(t, model.ProviderLinkedInAds, svc, "512345678"); err != nil {
		t.Fatal(err)
	}
	if d.calls != 0 {
		t.Errorf("account currency reads = %d with a listed campaign, want 0", d.calls)
	}
}

// X (report-backed): the finished report is scoped to the account, so the account-wide totals
// cover a PAUSED campaign's delivery in it, while the list keeps only ACTIVE (#751). The project's
// read still sums its own rows.
func TestMonitorTwitter_AccountWideTotalsCoverPausedDelivery(t *testing.T) {
	t.Setenv(constants.EnvAccountMonitorAccountScopeEnabled, "true")
	reader, store := twitterScopeFixture() // c1 ACTIVE 70/1000/30, c2 PAUSED 40/500/5
	reader.campaigns[0].Status = "PAUSED"  // nothing enabled now: the list is empty
	repo := scopeRepo([]string{"c1"}, nil)
	svc := twitterScopeService(reader, store, repo)
	got, err := svc.MonitorTwitterAdsAccount(ctxWithActor(testActor), &conn.MonitorTwitterAdsAccountPayload{
		ProjectID: "p", AccountID: "18ce54d4x5t", Days: 7, Scope: strPtr(monitorScopeAccount)})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Campaigns) != 0 {
		t.Errorf("campaigns = %v, want none", campaignIDs(got))
	}
	assertAccountTotals(t, got.Totals, 110, 1500, 35)

	own, err := monitorTwitter(twitterScopeService(reader, store, scopeRepo([]string{"c1"}, nil)), "18ce54d4x5t")
	if err != nil {
		t.Fatal(err)
	}
	assertAccountTotals(t, own.Totals, 70, 1000, 30)
}
