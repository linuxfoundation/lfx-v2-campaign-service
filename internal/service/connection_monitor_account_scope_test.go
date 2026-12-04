// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// The account monitors' scope=account read (#672): every campaign on the account, labeled with
// the project that recorded it, for global_marketing_ops only and only while the flag is on.
//
// These tests inject the checker themselves; container_test's
// TestNewConnectionService_InjectsMarketingOpsChecker covers the container's wiring.

func TestAdmitAccountWideMonitor(t *testing.T) {
	scope := strPtr(monitorScopeAccount)
	for _, tc := range []struct {
		name    string
		flag    string
		scope   *string
		checker MarketingOpsChecker
		ctx     context.Context
		want    bool
		wantErr any
	}{
		{name: "no scope keeps the project read, whatever the flag", flag: "", scope: nil, ctx: context.Background()},
		{name: "flag off is 400", flag: "false", scope: scope, checker: &fakeMarketingOps{allow: true}, ctx: ctxWithActor(testActor), wantErr: &conn.BadRequestError{}},
		{name: "flag not exactly true is 400", flag: "TRUE", scope: scope, checker: &fakeMarketingOps{allow: true}, ctx: ctxWithActor(testActor), wantErr: &conn.BadRequestError{}},
		{name: "unknown scope is 400", flag: "true", scope: strPtr("project"), checker: &fakeMarketingOps{allow: true}, ctx: ctxWithActor(testActor), wantErr: &conn.BadRequestError{}},
		{name: "no checker is 503", flag: "true", scope: scope, ctx: ctxWithActor(testActor), wantErr: &conn.ConnServiceUnavailableError{}},
		{name: "no actor is 503", flag: "true", scope: scope, checker: &fakeMarketingOps{allow: true}, ctx: context.Background(), wantErr: &conn.ConnServiceUnavailableError{}},
		{name: "check failure is 503", flag: "true", scope: scope, checker: &fakeMarketingOps{err: errors.New("nats down")}, ctx: ctxWithActor(testActor), wantErr: &conn.ConnServiceUnavailableError{}},
		{name: "denial is 403", flag: "true", scope: scope, checker: &fakeMarketingOps{}, ctx: ctxWithActor(testActor), wantErr: &conn.ForbiddenError{}},
		{name: "grant admits", flag: "true", scope: scope, checker: &fakeMarketingOps{allow: true}, ctx: ctxWithActor(testActor), want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvAccountMonitorAccountScopeEnabled, tc.flag)
			svc := NewConnectionService(&mockConnectionRepo{}, &mockEncryptor{})
			svc.SetMarketingOpsChecker(tc.checker)
			got, err := svc.admitAccountWideMonitor(tc.ctx, "tlf", tc.scope)
			if got != tc.want {
				t.Errorf("admitted = %v, want %v", got, tc.want)
			}
			switch want := tc.wantErr.(type) {
			case nil:
				if err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
			case *conn.BadRequestError:
				if !errors.As(err, &want) {
					t.Fatalf("err = %T %v, want 400", err, err)
				}
			case *conn.ConnServiceUnavailableError:
				if !errors.As(err, &want) {
					t.Fatalf("err = %T %v, want 503", err, err)
				}
			case *conn.ForbiddenError:
				if !errors.As(err, &want) {
					t.Fatalf("err = %T %v, want 403", err, err)
				}
			}
		})
	}
}

// The check is asked about the requested project and the authenticated user, nothing else.
func TestAdmitAccountWideMonitor_ChecksProjectAndActor(t *testing.T) {
	t.Setenv(constants.EnvAccountMonitorAccountScopeEnabled, "true")
	ops := &fakeMarketingOps{allow: true}
	svc := NewConnectionService(&mockConnectionRepo{}, &mockEncryptor{})
	svc.SetMarketingOpsChecker(ops)
	if _, err := svc.admitAccountWideMonitor(ctxWithActor(testActor), "cncf", strPtr(monitorScopeAccount)); err != nil {
		t.Fatal(err)
	}
	if len(ops.calls) != 1 || ops.calls[0] != "cncf|ada" {
		t.Errorf("checks = %v, want one for cncf|ada", ops.calls)
	}
}

// AC: scope=account returns every campaign on the account, not only the project's, with each
// row naming its recording project (absent for one created outside LFX), and totals over all.
func TestMonitorAccount_AccountWideReturnsEveryCampaignLabeled(t *testing.T) {
	t.Setenv(constants.EnvAccountMonitorAccountScopeEnabled, "true")
	cases := append(scopedLiveCases(), scopedMonitorCase{
		// LinkedIn reaches monitorAccount through defaultMonitorAccountID, and its system row
		// serves several foundations' accounts: the platform where this read matters most.
		name: "linkedin", provider: model.ProviderLinkedInAds, account: "512345678",
		live: []model.AccountCampaignMetrics{
			{PlatformCampaignID: "c1", Name: "own", Status: "ACTIVE", BudgetDay: 50, Spend: 5, Impressions: 100, Clicks: 2},
			{PlatformCampaignID: "c2", Name: "other foundation", Status: "ACTIVE"},
		},
	})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := scopeRepo([]string{"c1"}, nil)
			repo.recordedProjects = map[string]string{"c1": "p"}
			svc := liveScopeService(tc.provider,
				&scopedLiveDispatcher{mockAccountMetricsReaderDispatcher: mockAccountMetricsReaderDispatcher{rows: tc.live}}, repo)
			svc.SetMarketingOpsChecker(&fakeMarketingOps{allow: true})

			got, err := accountWideCall(t, tc.provider, svc, tc.account)
			if err != nil {
				t.Fatalf("account-wide read: %v", err)
			}
			assertAccountWideLabels(t, got)
			if got.Totals.CampaignCount != 2 {
				t.Errorf("campaign_count = %d, want 2", got.Totals.CampaignCount)
			}
		})
	}
}

// #707: the Meta client lists PAUSED campaigns that never delivered, which the project-scoped
// read needs (every campaign this service creates starts PAUSED at $0). The account-wide read
// still leaves them out, as before, so the LF marketing team's view of the shared account is not
// filled with every paused campaign it has ever held; a delivered PAUSED row and a row whose
// fetch failed stay.
func TestMonitorAccount_AccountWideMetaDropsUndeliveredPaused(t *testing.T) {
	t.Setenv(constants.EnvAccountMonitorAccountScopeEnabled, "true")
	live := []model.AccountCampaignMetrics{
		{PlatformCampaignID: "c1", Name: "own", Status: "ACTIVE", Spend: 5, Impressions: 100, Clicks: 2},
		{PlatformCampaignID: "c2", Name: "paused, delivered", Status: "PAUSED", Spend: 1, Impressions: 10},
		{PlatformCampaignID: "c3", Name: "paused, never delivered", Status: "PAUSED"},
		{PlatformCampaignID: "c4", Name: "paused, fetch failed", Status: "PAUSED", FetchFailed: true, FailureClass: model.MonitorFailureDecode},
	}
	repo := scopeRepo([]string{"c1"}, nil)
	repo.recordedProjects = map[string]string{"c1": "p"}
	svc := liveScopeService(model.ProviderMetaAds,
		&scopedLiveDispatcher{mockAccountMetricsReaderDispatcher: mockAccountMetricsReaderDispatcher{rows: live}}, repo)
	svc.SetMarketingOpsChecker(&fakeMarketingOps{allow: true})

	got, err := accountWideCall(t, model.ProviderMetaAds, svc, "act_1001")
	if err != nil {
		t.Fatalf("account-wide read: %v", err)
	}
	if ids := campaignIDs(got); !slices.Equal(ids, []string{"c1", "c2", "c4"}) {
		t.Errorf("campaigns = %v, want [c1 c2 c4] (the undelivered PAUSED c3 left out)", ids)
	}
}

// #707: the project-scoped Meta read keeps the project's own PAUSED campaign that never
// delivered, which is how every campaign this service creates starts.
func TestMonitorAccount_ProjectScopedMetaKeepsUndeliveredPaused(t *testing.T) {
	tc := scopedLiveCases()[1] // meta
	live := []model.AccountCampaignMetrics{
		{PlatformCampaignID: "c1", Name: "own, created by LFX", Status: "PAUSED", BudgetDay: 10},
		{PlatformCampaignID: "c2", Name: "other foundation", Status: "PAUSED"},
	}
	repo := scopeRepo([]string{"c1"}, nil)
	got, err := tc.call(liveScopeService(tc.provider,
		&scopedLiveDispatcher{mockAccountMetricsReaderDispatcher: mockAccountMetricsReaderDispatcher{rows: live}}, repo), tc.account)
	if err != nil {
		t.Fatal(err)
	}
	if ids := campaignIDs(got); !slices.Equal(ids, []string{"c1"}) {
		t.Errorf("campaigns = %v, want [c1]", ids)
	}
}

// Without scope the read stays project-scoped and unlabeled, flag on or not.
func TestMonitorAccount_NoScopeStaysProjectScoped(t *testing.T) {
	t.Setenv(constants.EnvAccountMonitorAccountScopeEnabled, "true")
	tc := scopedLiveCases()[1] // meta
	repo := scopeRepo([]string{"c1"}, nil)
	repo.recordedProjects = map[string]string{"c1": "p"}
	got, err := tc.call(liveScopeService(tc.provider,
		&scopedLiveDispatcher{mockAccountMetricsReaderDispatcher: mockAccountMetricsReaderDispatcher{rows: tc.live}}, repo), tc.account)
	if err != nil {
		t.Fatal(err)
	}
	assertOnlyOwnCampaign(t, got, tc.live[0].Spend)
	if got.Campaigns[0].RecordedProjectID != nil {
		t.Errorf("project-scoped row carries recorded_project_id %q, want absent", *got.Campaigns[0].RecordedProjectID)
	}
}

// A failed label lookup fails the read rather than calling every campaign "created outside LFX".
func TestMonitorAccount_AccountWideLabelFailureFails(t *testing.T) {
	t.Setenv(constants.EnvAccountMonitorAccountScopeEnabled, "true")
	tc := scopedLiveCases()[1] // meta
	repo := scopeRepo([]string{"c1"}, nil)
	repo.recordedErr = errors.New("db down")
	svc := liveScopeService(tc.provider,
		&scopedLiveDispatcher{mockAccountMetricsReaderDispatcher: mockAccountMetricsReaderDispatcher{rows: tc.live}}, repo)
	svc.SetMarketingOpsChecker(&fakeMarketingOps{allow: true})
	if got, err := accountWideCall(t, tc.provider, svc, tc.account); err == nil {
		t.Fatalf("read = %v, want an error", campaignIDs(got))
	}
}

// The precheck still answers its 400 on an account-wide read, before any upstream call.
func TestMonitorAccount_AccountWideKeepsPrecheck(t *testing.T) {
	t.Setenv(constants.EnvAccountMonitorAccountScopeEnabled, "true")
	tc := scopedLiveCases()[1] // meta
	d := &scopedLiveDispatcher{mockAccountMetricsReaderDispatcher: mockAccountMetricsReaderDispatcher{rows: tc.live},
		precheck: errors.New("malformed account")}
	svc := liveScopeService(tc.provider, d, scopeRepo([]string{"c1"}, nil))
	svc.SetMarketingOpsChecker(&fakeMarketingOps{allow: true})
	if _, err := accountWideCall(t, tc.provider, svc, tc.account); err == nil {
		t.Fatal("want the precheck's error")
	}
	if d.reads != 0 {
		t.Errorf("upstream reads = %d, want 0", d.reads)
	}
}

// X's report-backed read: every campaign in the saved report, labeled.
func TestMonitorTwitter_AccountWide(t *testing.T) {
	t.Setenv(constants.EnvAccountMonitorAccountScopeEnabled, "true")
	reader, store := twitterScopeFixture()
	repo := scopeRepo([]string{"c1"}, nil)
	repo.recordedProjects = map[string]string{"c1": "p"}
	svc := twitterScopeService(reader, store, repo)
	svc.SetMarketingOpsChecker(&fakeMarketingOps{allow: true})
	got, err := svc.MonitorTwitterAdsAccount(ctxWithActor(testActor), &conn.MonitorTwitterAdsAccountPayload{
		ProjectID: "p", AccountID: "18ce54d4x5t", Days: 7, Scope: strPtr(monitorScopeAccount)})
	if err != nil {
		t.Fatal(err)
	}
	assertAccountWideLabels(t, got)
}

// X's report-backed read fails on a failed label lookup too.
func TestMonitorTwitter_AccountWideLabelFailureFails(t *testing.T) {
	t.Setenv(constants.EnvAccountMonitorAccountScopeEnabled, "true")
	reader, store := twitterScopeFixture()
	repo := scopeRepo([]string{"c1"}, nil)
	repo.recordedErr = errors.New("db down")
	svc := twitterScopeService(reader, store, repo)
	svc.SetMarketingOpsChecker(&fakeMarketingOps{allow: true})
	if _, err := svc.MonitorTwitterAdsAccount(ctxWithActor(testActor), &conn.MonitorTwitterAdsAccountPayload{
		ProjectID: "p", AccountID: "18ce54d4x5t", Days: 7, Scope: strPtr(monitorScopeAccount)}); err == nil {
		t.Fatal("want an error")
	}
}

// assertAccountWideLabels checks an account-wide response of the c1 (recorded for p) / c2
// (created outside LFX) fixtures: both rows, c1 labeled p, c2 unlabeled.
func assertAccountWideLabels(t *testing.T, got *conn.AccountMonitor) {
	t.Helper()
	if ids := campaignIDs(got); len(ids) != 2 {
		t.Fatalf("campaigns = %v, want both c1 and c2", ids)
	}
	for _, c := range got.Campaigns {
		switch c.PlatformCampaignID {
		case "c1":
			if c.RecordedProjectID == nil || *c.RecordedProjectID != "p" {
				t.Errorf("c1 recorded_project_id = %v, want p", c.RecordedProjectID)
			}
		case "c2":
			if c.RecordedProjectID != nil {
				t.Errorf("c2 recorded_project_id = %q, want absent (created outside LFX)", *c.RecordedProjectID)
			}
		}
	}
}

func accountWideCall(t *testing.T, provider model.Provider, svc *ConnectionService, account string) (*conn.AccountMonitor, error) {
	t.Helper()
	ctx, scope := ctxWithActor(testActor), strPtr(monitorScopeAccount)
	switch provider {
	case model.ProviderGoogleAds:
		return svc.MonitorGoogleAdsAccount(ctx, &conn.MonitorGoogleAdsAccountPayload{ProjectID: "p", AccountID: strPtr(account), Days: 30, Scope: scope})
	case model.ProviderMetaAds:
		return svc.MonitorMetaAdsAccount(ctx, &conn.MonitorMetaAdsAccountPayload{ProjectID: "p", AccountID: account, Days: 30, Scope: scope})
	case model.ProviderLinkedInAds:
		return svc.MonitorLinkedinAdsAccount(ctx, &conn.MonitorLinkedinAdsAccountPayload{ProjectID: "p", AccountID: strPtr(account), Days: 30, Scope: scope})
	case model.ProviderRedditAds:
		return svc.MonitorRedditAdsAccount(ctx, &conn.MonitorRedditAdsAccountPayload{ProjectID: "p", AccountID: account, Days: 30, Scope: scope})
	}
	t.Fatalf("no account-wide call for %s", provider)
	return nil, nil
}

// On an account-local id (Reddit, X), a same-id campaign recorded under ANOTHER account must not
// label this account's row: the first candidate whose provenance fits the monitored account wins,
// and with none the row reads as created outside LFX.
func TestMonitorAccount_AccountWideLabelSkipsAnotherAccountsRecord(t *testing.T) {
	t.Setenv(constants.EnvAccountMonitorAccountScopeEnabled, "true")
	tc := scopedLiveCases()[2] // reddit, account a2_owner
	other := json.RawMessage(`{"account":"a2_other"}`)
	own := json.RawMessage(`{"account":"a2_owner"}`)
	for _, c := range []struct {
		name   string
		owners []model.RecordedCampaignOwner
		want   *string
	}{
		{name: "only another account records it", owners: []model.RecordedCampaignOwner{
			{ProjectCampaignScope: model.ProjectCampaignScope{PlatformCampaignID: "c2", Result: other}, ProjectID: "q"},
		}},
		{name: "another account's record ranks first", owners: []model.RecordedCampaignOwner{
			{ProjectCampaignScope: model.ProjectCampaignScope{PlatformCampaignID: "c2", Result: other}, ProjectID: "q"},
			{ProjectCampaignScope: model.ProjectCampaignScope{PlatformCampaignID: "c2", Result: own}, ProjectID: "p"},
		}, want: strPtr("p")},
	} {
		t.Run(c.name, func(t *testing.T) {
			repo := scopeRepo([]string{"c1"}, nil)
			repo.recordedOwners = c.owners
			svc := liveScopeService(tc.provider,
				&scopedLiveDispatcher{mockAccountMetricsReaderDispatcher: mockAccountMetricsReaderDispatcher{rows: tc.live}}, repo)
			svc.SetMarketingOpsChecker(&fakeMarketingOps{allow: true})
			got, err := accountWideCall(t, tc.provider, svc, tc.account)
			if err != nil {
				t.Fatal(err)
			}
			for _, row := range got.Campaigns {
				if row.PlatformCampaignID != "c2" {
					continue
				}
				switch {
				case c.want == nil && row.RecordedProjectID != nil:
					t.Errorf("c2 recorded_project_id = %q, want absent", *row.RecordedProjectID)
				case c.want != nil && (row.RecordedProjectID == nil || *row.RecordedProjectID != *c.want):
					t.Errorf("c2 recorded_project_id = %v, want %s", row.RecordedProjectID, *c.want)
				}
			}
		})
	}
}

// unknownProvenanceDispatcher refuses an entry recording no account the way the Google Ads,
// Reddit and X scopers do: ErrCampaignProvenanceUnknown joined with ErrCampaignAccountMismatch.
type unknownProvenanceDispatcher struct {
	*scopedLiveDispatcher
}

func (d unknownProvenanceDispatcher) MonitorScopeForAccount(scope []model.ProjectCampaignScope, accountID string) ([]string, error) {
	for _, s := range scope {
		if len(s.Result) == 0 {
			return nil, errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch)
		}
	}
	return fakeMonitorScope(scope, accountID)
}

// A record that does not say which account it was created under (written before account
// stamping) still labels the row: it is an LFX record of that id. A record confirmed under
// another account never does, and one that fits the account wins over an unknown one.
func TestMonitorAccount_AccountWideLabelKeepsUnknownProvenance(t *testing.T) {
	t.Setenv(constants.EnvAccountMonitorAccountScopeEnabled, "true")
	tc := scopedLiveCases()[2] // reddit, account a2_owner
	other := json.RawMessage(`{"account":"a2_other"}`)
	own := json.RawMessage(`{"account":"a2_owner"}`)
	owner := func(project string, result json.RawMessage) model.RecordedCampaignOwner {
		return model.RecordedCampaignOwner{ProjectCampaignScope: model.ProjectCampaignScope{PlatformCampaignID: "c2", Result: result}, ProjectID: project}
	}
	for _, c := range []struct {
		name   string
		owners []model.RecordedCampaignOwner
		want   *string
	}{
		{name: "only an unrecorded-account record", owners: []model.RecordedCampaignOwner{owner("legacy", nil)}, want: strPtr("legacy")},
		{name: "a foreign record ranks first, an unrecorded one after", owners: []model.RecordedCampaignOwner{owner("q", other), owner("legacy", nil)}, want: strPtr("legacy")},
		{name: "an unrecorded record ranks first, a fitting one after", owners: []model.RecordedCampaignOwner{owner("legacy", nil), owner("p", own)}, want: strPtr("p")},
		{name: "only a foreign record", owners: []model.RecordedCampaignOwner{owner("q", other)}},
	} {
		t.Run(c.name, func(t *testing.T) {
			repo := scopeRepo([]string{"c1"}, nil)
			repo.recordedOwners = c.owners
			d := unknownProvenanceDispatcher{&scopedLiveDispatcher{mockAccountMetricsReaderDispatcher: mockAccountMetricsReaderDispatcher{rows: tc.live}}}
			svc := liveScopeService(tc.provider, d, repo)
			svc.SetMarketingOpsChecker(&fakeMarketingOps{allow: true})
			got, err := accountWideCall(t, tc.provider, svc, tc.account)
			if err != nil {
				t.Fatal(err)
			}
			for _, row := range got.Campaigns {
				if row.PlatformCampaignID != "c2" {
					continue
				}
				switch {
				case c.want == nil && row.RecordedProjectID != nil:
					t.Errorf("c2 recorded_project_id = %q, want absent", *row.RecordedProjectID)
				case c.want != nil && (row.RecordedProjectID == nil || *row.RecordedProjectID != *c.want):
					t.Errorf("c2 recorded_project_id = %v, want %s", row.RecordedProjectID, *c.want)
				}
			}
		})
	}
}

// fakeProvenance classifies a fakeMonitorScope blob ({"account": X}) the way the real
// classifiers do: no account is unknown, accountID a match, anything else foreign.
func fakeProvenance(e model.ProjectCampaignScope, accountID string) MonitorProvenance {
	var blob struct {
		Account string `json:"account"`
	}
	_ = json.Unmarshal(e.Result, &blob)
	switch blob.Account {
	case "":
		return ProvenanceUnknown
	case accountID:
		return ProvenanceMatch
	default:
		return ProvenanceForeign
	}
}

func (d *scopedLiveDispatcher) MonitorProvenanceOf(e model.ProjectCampaignScope, accountID string) MonitorProvenance {
	return fakeProvenance(e, accountID)
}

func (d *scopedReportDispatcher) MonitorProvenanceOf(e model.ProjectCampaignScope, accountID string) MonitorProvenance {
	return fakeProvenance(e, accountID)
}

func TestRecordedProjectsByID(t *testing.T) {
	c := func(id, project string, fit MonitorProvenance) model.RecordedCampaignOwner {
		return model.RecordedCampaignOwner{ProjectCampaignScope: model.ProjectCampaignScope{PlatformCampaignID: id, Result: json.RawMessage(fmt.Sprintf(`{"fit":%d}`, fit))}, ProjectID: project}
	}
	got := RecordedProjectsByID([]model.RecordedCampaignOwner{
		c("unknown-then-match", "legacy", ProvenanceUnknown), c("unknown-then-match", "p", ProvenanceMatch),
		c("foreign-then-unknown", "q", ProvenanceForeign), c("foreign-then-unknown", "legacy", ProvenanceUnknown),
		c("foreign-only", "q", ProvenanceForeign),
		c("match-then-match", "first", ProvenanceMatch), c("match-then-match", "second", ProvenanceMatch),
	}, fitFromBlob{}, "acct")
	want := map[string]string{"unknown-then-match": "p", "foreign-then-unknown": "legacy", "match-then-match": "first"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("owners = %v, want %v", got, want)
	}
}

// fitFromBlob reads the classification a TestRecordedProjectsByID candidate carries.
type fitFromBlob struct{}

func (fitFromBlob) MonitorProvenanceOf(e model.ProjectCampaignScope, _ string) MonitorProvenance {
	var blob struct {
		Fit MonitorProvenance `json:"fit"`
	}
	_ = json.Unmarshal(e.Result, &blob)
	return blob.Fit
}

// noClassifierDispatcher is a shared-tenancy platform (AccountMonitorScoper) WITHOUT an
// AccountMonitorProvenanceClassifier.
type noClassifierDispatcher struct {
	mockAccountMetricsReaderDispatcher
}

func (d *noClassifierDispatcher) MonitorScopePrecheck(string) error { return nil }

func (d *noClassifierDispatcher) MonitorScopeForAccount(scope []model.ProjectCampaignScope, accountID string) ([]string, error) {
	return fakeMonitorScope(scope, accountID)
}

// A shared-tenancy platform that cannot classify record provenance fails the account-wide read
// rather than labelling rows with a nil classifier, which would treat a foreign record as a match.
func TestMonitorAccount_AccountWideFailsWithoutAProvenanceClassifier(t *testing.T) {
	t.Setenv(constants.EnvAccountMonitorAccountScopeEnabled, "true")
	tc := scopedLiveCases()[1] // meta
	repo := scopeRepo([]string{"c1"}, nil)
	repo.recordedOwners = []model.RecordedCampaignOwner{
		{ProjectCampaignScope: model.ProjectCampaignScope{PlatformCampaignID: "c2", Result: json.RawMessage(`{"account":"act_other"}`)}, ProjectID: "q"},
	}
	var d PlatformDispatcher = &noClassifierDispatcher{mockAccountMetricsReaderDispatcher: mockAccountMetricsReaderDispatcher{rows: tc.live}}
	if _, ok := d.(AccountMonitorProvenanceClassifier); ok {
		t.Fatal("fixture must not implement AccountMonitorProvenanceClassifier")
	}
	svc := liveScopeService(tc.provider, d, repo)
	svc.SetMarketingOpsChecker(&fakeMarketingOps{allow: true})
	got, err := accountWideCall(t, tc.provider, svc, tc.account)
	if err == nil {
		t.Fatalf("read = %v, want an error: rows would be labelled without provenance (c2 by a foreign record)", campaignIDs(got))
	}
}
