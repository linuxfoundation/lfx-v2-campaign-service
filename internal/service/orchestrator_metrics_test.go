// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
)

// recordingMetrics captures what the orchestrator records. Guarded by a mutex
// because dispatch records from one goroutine per platform, and the suite runs
// under -race.
type recordingMetrics struct {
	mu         sync.Mutex
	dispatch   []dispatchRecord
	jobStates  []model.JobStatus
	upstream   []upstreamRecord
	unmeasured []unmeasuredRecord
}

type unmeasuredRecord struct {
	platform model.Provider
	class    string
	n        int
}

type dispatchRecord struct {
	platform model.Provider
	outcome  string
}

type upstreamRecord struct {
	platform  model.Provider
	operation string
	outcome   string
	seconds   float64
}

func (m *recordingMetrics) RecordDispatch(_ context.Context, p model.Provider, outcome string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dispatch = append(m.dispatch, dispatchRecord{platform: p, outcome: outcome})
}

func (m *recordingMetrics) RecordJobTransition(_ context.Context, s model.JobStatus) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.jobStates = append(m.jobStates, s)
}

func (m *recordingMetrics) RecordUpstreamCall(_ context.Context, p model.Provider, operation, outcome string, seconds float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.upstream = append(m.upstream, upstreamRecord{platform: p, operation: operation, outcome: outcome, seconds: seconds})
}

func (m *recordingMetrics) RecordMonitorUnmeasuredRows(_ context.Context, p model.Provider, class string, n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.unmeasured = append(m.unmeasured, unmeasuredRecord{platform: p, class: class, n: n})
}

// unmeasuredRecords returns a copy of the recorded monitor unmeasured-row counts.
func (m *recordingMetrics) unmeasuredRecords() []unmeasuredRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]unmeasuredRecord(nil), m.unmeasured...)
}

func (m *recordingMetrics) outcomesFor(p model.Provider) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, d := range m.dispatch {
		if d.platform == p {
			out = append(out, d.outcome)
		}
	}
	return out
}

// upstreamCalls returns a copy of the recorded upstream calls.
func (m *recordingMetrics) upstreamCalls() []upstreamRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]upstreamRecord(nil), m.upstream...)
}

func (m *recordingMetrics) sawJobState(s model.JobStatus) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, got := range m.jobStates {
		if got == s {
			return true
		}
	}
	return false
}

// TestDispatchMetricsRecordSuccessAndFailure pins that each platform's dispatch
// outcome is recorded, with success and failure distinguished. Without this, a
// dashboard would show dispatch volume but not whether the campaigns landed.
func TestDispatchMetricsRecordSuccessAndFailure(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{}
	rec := &recordingMetrics{}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds:   okDispatcher{},
		model.ProviderLinkedInAds: failDispatcher{},
	})
	orch.SetMetrics(rec)

	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, err := orch.Start(context.Background(), brief, brief.Version,
		[]model.Provider{model.ProviderGoogleAds, model.ProviderLinkedInAds}, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitForTerminal(t, jobs, id)

	if got := rec.outcomesFor(model.ProviderGoogleAds); len(got) != 1 || got[0] != dispatchOutcomeSuccess {
		t.Errorf("google-ads outcomes = %v, want [%s]", got, dispatchOutcomeSuccess)
	}
	if got := rec.outcomesFor(model.ProviderLinkedInAds); len(got) != 1 || got[0] != dispatchOutcomeFailure {
		t.Errorf("linkedin-ads outcomes = %v, want [%s]", got, dispatchOutcomeFailure)
	}
}

// TestJobTransitionMetricsRecordRunningAndTerminal pins that both the running
// transition and the terminal status reach the metrics, so a stuck-job alert can
// be built on the difference between them.
func TestJobTransitionMetricsRecordRunningAndTerminal(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{}
	rec := &recordingMetrics{}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds:   okDispatcher{},
		model.ProviderLinkedInAds: failDispatcher{},
	})
	orch.SetMetrics(rec)

	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, _ := orch.Start(context.Background(), brief, brief.Version,
		[]model.Provider{model.ProviderGoogleAds, model.ProviderLinkedInAds}, nil)
	waitForTerminal(t, jobs, id)

	if !rec.sawJobState(model.JobRunning) {
		t.Error("the running transition was not recorded")
	}
	// One succeeded, one failed => partial.
	if !rec.sawJobState(model.JobPartial) {
		t.Error("the terminal partial status was not recorded")
	}
}

// TestDispatchPanicIsRecordedAsItsOwnOutcome pins that a recovered dispatcher
// panic is NOT folded into the ordinary failure bucket. A panic is a bug in this
// service; an upstream refusal is not, and collapsing them hides the former in
// the noise of the latter.
func TestDispatchPanicIsRecordedAsItsOwnOutcome(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{}
	rec := &recordingMetrics{}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds: panicDispatcher{},
	})
	orch.SetMetrics(rec)

	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, _ := orch.Start(context.Background(), brief, brief.Version,
		[]model.Provider{model.ProviderGoogleAds}, nil)
	waitForTerminal(t, jobs, id)

	got := rec.outcomesFor(model.ProviderGoogleAds)
	if len(got) != 1 || got[0] != dispatchOutcomePanic {
		t.Errorf("google-ads outcomes = %v, want [%s]", got, dispatchOutcomePanic)
	}
}

// TestSkippedDispatchIsNotCountedAsSuccess pins the ordering inside
// dispatchOutcomeFor: a skipped platform is reported with OK=true, so checking OK
// first would inflate the dispatch success rate with work never attempted.
func TestSkippedDispatchIsNotCountedAsSuccess(t *testing.T) {
	for _, tc := range []struct {
		name string
		res  platformResult
		want string
	}{
		{"skipped wins over ok", platformResult{OK: true, Skipped: true}, dispatchOutcomeSkipped},
		{"plain success", platformResult{OK: true}, dispatchOutcomeSuccess},
		{"failure", platformResult{OK: false}, dispatchOutcomeFailure},
		{"skipped and not ok", platformResult{OK: false, Skipped: true}, dispatchOutcomeSkipped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := dispatchOutcomeFor(tc.res); got != tc.want {
				t.Errorf("dispatchOutcomeFor(%+v) = %q, want %q", tc.res, got, tc.want)
			}
		})
	}
}

// TestSetMetricsNilRestoresNoop pins that clearing the recorder does not leave a
// nil that the record sites would have to guard against.
func TestSetMetricsNilRestoresNoop(t *testing.T) {
	orch := NewOrchestrator(&fakeCampaignRepo{}, newFakeJobRepo(), nil)
	orch.SetMetrics(&recordingMetrics{})
	orch.SetMetrics(nil)
	if orch.dispatchMetrics() == nil {
		t.Fatal("dispatchMetrics() returned nil after SetMetrics(nil)")
	}
	// Must not panic.
	orch.dispatchMetrics().RecordDispatch(context.Background(), model.ProviderGoogleAds, dispatchOutcomeSuccess)
}

// TestOrchestratorDefaultsToNoopMetrics pins that an orchestrator built without
// SetMetrics records safely, which is what every existing test relies on.
func TestOrchestratorDefaultsToNoopMetrics(t *testing.T) {
	orch := NewOrchestrator(&fakeCampaignRepo{}, newFakeJobRepo(), nil)
	if orch.dispatchMetrics() == nil {
		t.Fatal("a freshly constructed orchestrator has a nil metrics recorder")
	}
	orch.dispatchMetrics().RecordJobTransition(context.Background(), model.JobSucceeded)
}

// upstreamCapableDispatcher implements every OPTIONAL capability the orchestrator
// instruments (StatusToggler, MetricsReader, SettingsReader, AccountLister,
// EmailSearcher and CampaignAdopter) so one fake can drive every instrumented call
// site. err is returned by whichever capability is exercised, letting a table flip a
// case from the success arm to the error arm without a second type.
//
// It must implement EVERY instrumented capability: a capability it does not satisfy
// fails the orchestrator's type assertion and returns "unsupported" BEFORE any
// upstream call is recorded, which would turn that path's coverage case into a test
// of the pre-platform guard instead.
type upstreamCapableDispatcher struct{ err error }

// upstreamReportReader returns the registered dispatcher as an AccountReportReader; the cases
// above drive the report calls directly, so the orchestrator's own type assertion is not in
// the path and this one must not silently fail.
func upstreamReportReader(o *Orchestrator, p model.Provider) AccountReportReader {
	r, ok := o.dispatchers[p].(AccountReportReader)
	if !ok {
		panic("upstreamCapableDispatcher must implement AccountReportReader")
	}
	return r
}

func reportKey(p model.Provider) model.AccountReportKey {
	return model.AccountReportKey{ProjectID: "p1", Platform: p, AccountID: "acct-1", Days: 30}
}

func (d upstreamCapableDispatcher) ListAccountCampaigns(context.Context, string, model.Provider, string) ([]model.AccountCampaignMetrics, error) {
	if d.err != nil {
		return nil, d.err
	}
	return []model.AccountCampaignMetrics{}, nil
}

// ReadAccountCurrency implements AccountCurrencyReader so this fake drives the report-backed
// monitor's best-effort currency read.
func (d upstreamCapableDispatcher) ReadAccountCurrency(context.Context, string, model.Provider, string) (string, error) {
	if d.err != nil {
		return "", d.err
	}
	return "USD", nil
}

// ReadAccountDeliveryTotals implements AccountDeliveryTotalsReader so this fake drives the
// account-wide monitor's best-effort account-level totals read (#784).
func (d upstreamCapableDispatcher) ReadAccountDeliveryTotals(context.Context, string, model.Provider, string, model.MonitorWindow) (*model.AccountDeliveryTotals, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.AccountDeliveryTotals{Source: "test"}, nil
}

func (d upstreamCapableDispatcher) SubmitAccountReport(context.Context, string, model.Provider, string, int) (*model.AccountReportSubmission, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.AccountReportSubmission{ReportID: "r1"}, nil
}

// upstreamKeywordReader is upstreamReportReader for the report-backed keyword read.
func upstreamKeywordReader(o *Orchestrator, p model.Provider) KeywordReportReader {
	r, ok := o.dispatchers[p].(KeywordReportReader)
	if !ok {
		panic("upstreamCapableDispatcher must implement KeywordReportReader")
	}
	return r
}

func upstreamAudienceReader(o *Orchestrator, p model.Provider) AudienceReportReader {
	r, ok := o.dispatchers[p].(AudienceReportReader)
	if !ok {
		panic("upstreamCapableDispatcher must implement AudienceReportReader")
	}
	return r
}

func (d upstreamCapableDispatcher) AudienceReportEnabled(model.MetricsWindow) error { return nil }

func (d upstreamCapableDispatcher) AudienceReportAccount(context.Context, string, model.Provider, model.MetricsWindow, []model.ProjectCampaignScope) (string, error) {
	return "acct-1", nil
}

func (d upstreamCapableDispatcher) SubmitAudienceReport(context.Context, string, model.Provider, string, model.MetricsWindow, []model.ProjectCampaignScope) (*model.InsightReportSubmission, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.InsightReportSubmission{ReportID: "a1", CampaignIDs: []string{"555"}}, nil
}

func (d upstreamCapableDispatcher) CheckAudienceReport(context.Context, string, model.Provider, string, string) (*model.AudienceReportCheck, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.AudienceReportCheck{Status: model.AccountReportPending}, nil
}

func keywordReportKey(p model.Provider) model.KeywordReportKey {
	return model.KeywordReportKey{ProjectID: "p1", Platform: p, AccountID: "acct-1", Window: model.MetricsWindowLast30Days}
}

// ReportWindowDates is local, so it never fails here.
func (d upstreamCapableDispatcher) ReportWindowDates(model.MetricsWindow, time.Time) (time.Time, time.Time, error) {
	return time.Time{}, time.Time{}, nil
}

// KeywordReportEnabled is local, so it never fails here.
func (d upstreamCapableDispatcher) KeywordReportEnabled(model.MetricsWindow) error { return nil }

// KeywordReportAccount makes no upstream call, so it never fails here: the keyword cases
// below drive submit and check directly.
func (d upstreamCapableDispatcher) KeywordReportAccount(context.Context, string, model.Provider, model.MetricsWindow, []model.ProjectCampaignScope) (string, error) {
	return "acct-1", nil
}

func (d upstreamCapableDispatcher) SubmitKeywordReport(context.Context, string, model.Provider, string, model.MetricsWindow, []model.ProjectCampaignScope) (*model.KeywordReportSubmission, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.KeywordReportSubmission{ReportID: "k1", CampaignIDs: []string{"555"}}, nil
}

func (d upstreamCapableDispatcher) CheckKeywordReport(context.Context, string, model.Provider, string, string) (*model.KeywordReportCheck, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.KeywordReportCheck{Status: model.AccountReportPending}, nil
}

func (d upstreamCapableDispatcher) CheckAccountReport(context.Context, string, model.Provider, string, string) (*model.AccountReportCheck, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.AccountReportCheck{Status: model.AccountReportPending}, nil
}

func (d upstreamCapableDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d upstreamCapableDispatcher) ToggleStatus(context.Context, string, model.Provider, *model.Campaign, string) error {
	return d.err
}

func (d upstreamCapableDispatcher) ReadMetrics(context.Context, string, model.Provider, *model.Campaign, model.MetricsWindow) (*model.CampaignMetrics, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.CampaignMetrics{}, nil
}

func (d upstreamCapableDispatcher) ReadSettings(context.Context, string, model.Provider, *model.Campaign) (*model.CampaignSettingsReadback, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.CampaignSettingsReadback{}, nil
}

func (d upstreamCapableDispatcher) ListAccounts(context.Context, string, model.Provider) ([]model.AccessibleAccount, error) {
	if d.err != nil {
		return nil, d.err
	}
	return []model.AccessibleAccount{}, nil
}

func (d upstreamCapableDispatcher) SuggestGeoTargets(context.Context, string, model.Provider, model.GeoTargetQuery) ([]model.GeoTargetSuggestion, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return []model.GeoTargetSuggestion{}, true, nil
}

func (d upstreamCapableDispatcher) ListUserLists(context.Context, string, model.Provider, string) (*model.AudienceUserLists, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return &model.AudienceUserLists{Lists: []model.AudienceUserList{}}, true, nil
}

func (d upstreamCapableDispatcher) ListConversionActions(context.Context, string, model.Provider) (*model.ConversionActions, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return &model.ConversionActions{Actions: []model.ConversionAction{}}, true, nil
}

func (d upstreamCapableDispatcher) ListSharedNegativeKeywordLists(context.Context, string, model.Provider) (*model.SharedNegativeKeywordLists, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return &model.SharedNegativeKeywordLists{Lists: []model.SharedNegativeKeywordList{}}, true, nil
}

func (d upstreamCapableDispatcher) ListAudiences(context.Context, string, model.Provider, string) (*model.AudienceResources, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return &model.AudienceResources{Audiences: []model.AudienceResource{}}, true, nil
}

func (d upstreamCapableDispatcher) ListMetaCustomAudiences(context.Context, string, model.Provider) (*model.MetaCustomAudiences, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return &model.MetaCustomAudiences{Audiences: []model.MetaCustomAudience{}}, true, nil
}

func (d upstreamCapableDispatcher) SearchMetaTargeting(context.Context, string, model.Provider, model.MetaTargetingQuery) ([]model.MetaTargetingOption, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return []model.MetaTargetingOption{}, true, nil
}

func (d upstreamCapableDispatcher) ListLinkedInCampaignGroups(context.Context, string, model.Provider) (*model.LinkedInCampaignGroups, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return &model.LinkedInCampaignGroups{Groups: []model.LinkedInCampaignGroup{}}, true, nil
}

func (d upstreamCapableDispatcher) ListLinkedInLeadForms(context.Context, string, model.Provider) (*model.LinkedInLeadForms, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return &model.LinkedInLeadForms{Forms: []model.LinkedInLeadForm{}}, true, nil
}

func (d upstreamCapableDispatcher) CreateLinkedInConversionRule(context.Context, string, model.Provider, linkedin.ConversionRuleDraft) (*model.LinkedInConversionRuleCreated, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return &model.LinkedInConversionRuleCreated{ID: "1"}, true, nil
}

func (d upstreamCapableDispatcher) CreateLinkedInLeadForm(context.Context, string, model.Provider, linkedin.LeadFormDraft) (*model.LinkedInLeadFormCreated, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return &model.LinkedInLeadFormCreated{Form: model.LinkedInLeadForm{ID: "1"}}, true, nil
}

func (d upstreamCapableDispatcher) ForecastLinkedInAudience(context.Context, string, model.Provider, model.LinkedInAudienceForecastQuery) (*model.LinkedInAudienceForecast, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return &model.LinkedInAudienceForecast{AudienceCount: 1000}, true, nil
}

func (d upstreamCapableDispatcher) ListMetaLeadForms(context.Context, string, model.Provider) (*model.MetaLeadForms, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return &model.MetaLeadForms{Forms: []model.MetaLeadForm{}}, true, nil
}

func (d upstreamCapableDispatcher) CreateMetaCustomAudience(context.Context, string, model.Provider, meta.CustomAudienceSpec) (*model.MetaCustomAudienceCreated, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return &model.MetaCustomAudienceCreated{ID: "1"}, true, nil
}

func (d upstreamCapableDispatcher) SendMetaConversionEvents(context.Context, string, model.Provider, meta.ConversionEventsSpec) (*model.MetaConversionEventsSent, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return &model.MetaConversionEventsSent{Sent: 1, Received: 1}, true, nil
}

func (d upstreamCapableDispatcher) SendRedditConversionEvents(context.Context, string, model.Provider, reddit.ConversionEventsSpec) (*model.RedditConversionEventsSent, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return &model.RedditConversionEventsSent{Sent: 1}, true, nil
}

func (d upstreamCapableDispatcher) CreateRedditCustomerList(context.Context, string, model.Provider, string) (*model.RedditRetargetingAudience, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return &model.RedditRetargetingAudience{ID: "1"}, true, nil
}

func (d upstreamCapableDispatcher) ChangeRedditCustomerList(context.Context, string, model.Provider, reddit.CustomerListChange) (string, bool, error) {
	return "t2_a", true, d.err
}

func (d upstreamCapableDispatcher) CreateMetaLeadForm(context.Context, string, model.Provider, meta.LeadFormSpec) (*model.MetaLeadFormCreated, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return &model.MetaLeadFormCreated{ID: "1"}, true, nil
}

func (d upstreamCapableDispatcher) ListMetaPublisherBlockLists(context.Context, string, model.Provider) (*model.MetaPublisherBlockLists, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return &model.MetaPublisherBlockLists{BlockLists: []model.MetaPublisherBlockList{}}, true, nil
}

func (d upstreamCapableDispatcher) ReadMetaSpendingLimit(context.Context, string, model.Provider) (*model.MetaSpendingLimit, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return &model.MetaSpendingLimit{}, true, nil
}

func (d upstreamCapableDispatcher) EstimateMetaAudience(context.Context, string, model.Provider, json.RawMessage) (*model.MetaAudienceEstimate, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return &model.MetaAudienceEstimate{}, true, nil
}

func (d upstreamCapableDispatcher) ListMetaPixels(context.Context, string, model.Provider) (*model.MetaPixels, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return &model.MetaPixels{Pixels: []model.MetaPixel{}}, true, nil
}

func (d upstreamCapableDispatcher) ListMetaInstagramAccounts(context.Context, string, model.Provider) (*model.MetaInstagramAccounts, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return &model.MetaInstagramAccounts{Accounts: []model.MetaInstagramAccount{}}, true, nil
}

func (d upstreamCapableDispatcher) ListMetaCustomConversions(context.Context, string, model.Provider) (*model.MetaCustomConversions, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return &model.MetaCustomConversions{CustomConversions: []model.MetaCustomConversion{}}, true, nil
}

func (d upstreamCapableDispatcher) ListMetaPages(context.Context, string, model.Provider) (*model.MetaPages, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return &model.MetaPages{Pages: []model.MetaPage{}}, true, nil
}

func (d upstreamCapableDispatcher) ListRedditCustomAudiences(context.Context, string, model.Provider) (*model.RedditCustomAudiences, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return &model.RedditCustomAudiences{Audiences: []model.RedditCustomAudience{}}, true, nil
}

func (d upstreamCapableDispatcher) CreateRedditRetargetingAudience(context.Context, string, model.Provider, model.RedditRetargetingAudienceRequest) (*model.RedditRetargetingAudience, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return &model.RedditRetargetingAudience{ID: "ca.1"}, true, nil
}

func (d upstreamCapableDispatcher) ListTwitterCustomAudiences(context.Context, string, model.Provider) (*model.TwitterCustomAudiences, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return &model.TwitterCustomAudiences{Audiences: []model.TwitterCustomAudience{}}, true, nil
}

func (d upstreamCapableDispatcher) ListMicrosoftRemarketingLists(context.Context, string, model.Provider) (*model.MicrosoftRemarketingLists, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return &model.MicrosoftRemarketingLists{Lists: []model.MicrosoftRemarketingList{}}, true, nil
}

func (d upstreamCapableDispatcher) ListMicrosoftConversionGoals(context.Context, string, model.Provider) (*model.MicrosoftConversionGoals, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return &model.MicrosoftConversionGoals{Goals: []model.MicrosoftConversionGoal{}}, true, nil
}

func (d upstreamCapableDispatcher) ListRedditPixels(context.Context, string, model.Provider) (*model.RedditPixels, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return &model.RedditPixels{Pixels: []model.RedditPixel{}}, true, nil
}

func (d upstreamCapableDispatcher) SearchRedditTargeting(context.Context, string, model.Provider, model.RedditTargetingQuery) (*model.RedditTargetingOptions, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return &model.RedditTargetingOptions{Options: []model.RedditTargetingOption{}}, true, nil
}

func (d upstreamCapableDispatcher) SearchTargetingEntities(context.Context, string, model.Provider, model.TargetingEntityQuery) ([]model.TargetingEntity, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return []model.TargetingEntity{}, true, nil
}

func (d upstreamCapableDispatcher) SearchEmails(context.Context, string, model.Provider, string) ([]model.MarketingEmail, error) {
	if d.err != nil {
		return nil, d.err
	}
	return []model.MarketingEmail{}, nil
}

func (d upstreamCapableDispatcher) SearchCampaigns(context.Context, string, model.Provider, string) (model.HubSpotCampaignPage, error) {
	if d.err != nil {
		return model.HubSpotCampaignPage{}, d.err
	}
	// Non-nil Campaigns: the orchestrator refuses a nil slice as a contract violation, and the
	// success arm asserts the call actually succeeded.
	return model.HubSpotCampaignPage{Campaigns: []model.HubSpotCampaign{}}, nil
}

func (d upstreamCapableDispatcher) CreateCampaign(context.Context, string, model.Provider, string) (*model.HubSpotCampaign, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.HubSpotCampaign{ID: "1", Name: "n"}, nil
}

func (d upstreamCapableDispatcher) UploadImage(context.Context, string, model.Provider, model.ImageUpload) (*model.HostedImage, error) {
	if d.err != nil {
		return nil, d.err
	}
	// A non-nil image: the orchestrator refuses (nil, nil) as a contract violation, and the
	// success arm asserts the call actually succeeded.
	return &model.HostedImage{URL: "https://hubspot.example/hubfs/h.png", ContentType: "image/png", ByteSize: 1, Width: 1, Height: 1}, nil
}

func (d upstreamCapableDispatcher) ReadKeywordPerformance(context.Context, string, model.Provider, model.MetricsWindow, []model.ProjectCampaignScope) (*model.KeywordPerformance, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.KeywordPerformance{}, nil
}

func (d upstreamCapableDispatcher) ReadAudienceInsights(context.Context, string, model.Provider, model.MetricsWindow, []model.ProjectCampaignScope) (*model.AudienceInsights, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.AudienceInsights{}, nil
}

// AddNegativeKeywords returns ONE outcome per requested keyword, for the same reason as
// ApplyKeywordActions below: a short slice fails the success arm with unconfirmedOutcomeCountError.
func (d upstreamCapableDispatcher) AddNegativeKeywords(_ context.Context, _ string, _ model.Provider, _ *model.Campaign, keywords []model.NegativeKeyword, _ string) ([]model.NegativeKeywordOutcome, error) {
	if d.err != nil {
		return nil, d.err
	}
	out := make([]model.NegativeKeywordOutcome, 0, len(keywords))
	for _, k := range keywords {
		out = append(out, model.NegativeKeywordOutcome{Text: k.Text, MatchType: k.MatchType, Outcome: model.KeywordOutcomeApplied})
	}
	return out, nil
}

// ReadGoogleNegatives, RemoveGoogleNegativeKeywords and ChangeGoogleSharedNegativeLists (G29, #955):
// each write returns ONE outcome per requested item, for ApplyKeywordActions' reason below.
func (d upstreamCapableDispatcher) ReadGoogleNegatives(context.Context, string, model.Provider, *model.Campaign) (*model.GoogleCampaignNegatives, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.GoogleCampaignNegatives{}, nil
}

func (d upstreamCapableDispatcher) RemoveGoogleNegativeKeywords(_ context.Context, _ string, _ model.Provider, _ *model.Campaign, criterionIDs []string) ([]model.GoogleNegativeEditOutcome, error) {
	if d.err != nil {
		return nil, d.err
	}
	out := make([]model.GoogleNegativeEditOutcome, 0, len(criterionIDs))
	for _, id := range criterionIDs {
		out = append(out, model.GoogleNegativeEditOutcome{ID: id, Outcome: model.KeywordOutcomeApplied})
	}
	return out, nil
}

func (d upstreamCapableDispatcher) ChangeGoogleSharedNegativeLists(_ context.Context, _ string, _ model.Provider, _ *model.Campaign, attach, detach []string) ([]model.GoogleNegativeEditOutcome, error) {
	if d.err != nil {
		return nil, d.err
	}
	out := make([]model.GoogleNegativeEditOutcome, 0, len(attach)+len(detach))
	for _, l := range attach {
		out = append(out, model.GoogleNegativeEditOutcome{ID: l, Action: model.SharedNegativeListAttach, Outcome: model.KeywordOutcomeApplied})
	}
	for _, l := range detach {
		out = append(out, model.GoogleNegativeEditOutcome{ID: l, Action: model.SharedNegativeListDetach, Outcome: model.KeywordOutcomeApplied})
	}
	return out, nil
}

// ReadKeywordTargeting and RemoveKeywordTargeting (LFXV2-2665): the removal returns ONE outcome
// per requested removal, for ApplyKeywordActions' reason below.
func (d upstreamCapableDispatcher) ReadKeywordTargeting(context.Context, string, model.Provider, *model.Campaign) (*model.KeywordTargeting, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.KeywordTargeting{EntityID: "ag"}, nil
}

// ReadAdStrength (#768).
func (d upstreamCapableDispatcher) ReadAdStrength(context.Context, string, model.Provider, *model.Campaign) (*model.CampaignAdStrength, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.CampaignAdStrength{}, nil
}

// ReadSearchTerms (#935).
func (d upstreamCapableDispatcher) ReadSearchTerms(context.Context, string, model.Provider, *model.Campaign, int) (*model.CampaignSearchTerms, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.CampaignSearchTerms{}, nil
}

// ReadConversionsByAction (#952).
func (d upstreamCapableDispatcher) ReadConversionsByAction(context.Context, string, model.Provider, *model.Campaign, int) (*model.CampaignConversionsByAction, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.CampaignConversionsByAction{}, nil
}

// ReadAssetResults (#1034).
func (d upstreamCapableDispatcher) ReadAssetResults(context.Context, string, model.Provider, *model.Campaign, int) (*model.CampaignAssetResults, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.CampaignAssetResults{}, nil
}

// WriteGoogleRecommendation (#1098 part 2).
func (d upstreamCapableDispatcher) WriteGoogleRecommendation(context.Context, string, model.Provider, *model.Campaign, model.GoogleRecommendationChange) (*model.GoogleRecommendationChangeResult, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.GoogleRecommendationChangeResult{}, nil
}

// ReadRecommendations (#1098).
func (d upstreamCapableDispatcher) ReadRecommendations(context.Context, string, model.Provider, *model.Campaign) (*model.CampaignRecommendations, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.CampaignRecommendations{}, nil
}

// ReadPlacements (#1028).
func (d upstreamCapableDispatcher) ReadPlacements(context.Context, string, model.Provider, *model.Campaign, int) (*model.CampaignPlacements, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.CampaignPlacements{}, nil
}

// ReadResultsByChannel (#1026).
func (d upstreamCapableDispatcher) ReadResultsByChannel(context.Context, string, model.Provider, *model.Campaign, int) (*model.CampaignResultsByChannel, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.CampaignResultsByChannel{}, nil
}

// ReadCreativePerformance (#917).
func (d upstreamCapableDispatcher) ReadCreativePerformance(context.Context, string, model.Provider, *model.Campaign, model.ReadWindow) (*model.CampaignCreativePerformance, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.CampaignCreativePerformance{}, nil
}

// ReadConversionPerformance (#938).
func (d upstreamCapableDispatcher) ReadConversionPerformance(context.Context, string, model.Provider, *model.Campaign, model.ReadWindow) (*model.CampaignConversionPerformance, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.CampaignConversionPerformance{}, nil
}

// ReadDailyPerformance (#984).
func (d upstreamCapableDispatcher) ReadDailyPerformance(context.Context, string, model.Provider, *model.Campaign, model.ReadWindow) (*model.CampaignDailyPerformance, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.CampaignDailyPerformance{}, nil
}

// ReadBidStrategy (G27, #954).
func (d upstreamCapableDispatcher) ReadBidStrategy(context.Context, string, model.Provider, *model.Campaign) (*model.GoogleBidStrategy, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.GoogleBidStrategy{}, nil
}

// ToggleGoogleAdStatus (#1021).
func (d upstreamCapableDispatcher) ToggleGoogleAdStatus(context.Context, string, model.Provider, *model.Campaign, string, string, string, MetaAdSetBeforeWrite) (*model.GoogleAdStatusResult, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.GoogleAdStatusResult{Outcome: model.MetaAdSetApplied}, nil
}

// ToggleGoogleAdGroupStatus (#1111).
func (d upstreamCapableDispatcher) ToggleGoogleAdGroupStatus(context.Context, string, model.Provider, *model.Campaign, string, string, MetaAdSetBeforeWrite) (*model.GoogleAdGroupStatusResult, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.GoogleAdGroupStatusResult{Outcome: model.MetaAdSetApplied}, nil
}

// AddGoogleSearchAdGroup (#1116).
func (d upstreamCapableDispatcher) AddGoogleSearchAdGroup(context.Context, string, model.Provider, *model.Campaign, model.GoogleSearchAdGroupAdd) (*model.GoogleAdGroupAddResult, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.GoogleAdGroupAddResult{AdGroupID: "900"}, nil
}

// ListGoogleAds (#1021).
func (d upstreamCapableDispatcher) ListGoogleAds(context.Context, string, model.Provider, *model.Campaign) (*model.GoogleCampaignAds, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.GoogleCampaignAds{}, nil
}

// ReadGoogleLocations (C18, #1060).
func (d upstreamCapableDispatcher) ReadGoogleLocations(context.Context, string, model.Provider, *model.Campaign) (*model.GoogleLocations, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.GoogleLocations{}, nil
}

// WriteGoogleLocations (C18, #1060).
func (d upstreamCapableDispatcher) WriteGoogleLocations(context.Context, string, model.Provider, *model.Campaign, model.GoogleLocationsChange) (*model.GoogleLocations, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.GoogleLocations{}, nil
}

// ReadGoogleCampaignAssets (C19, #1069).
func (d upstreamCapableDispatcher) ReadGoogleCampaignAssets(context.Context, string, model.Provider, *model.Campaign) (*model.GoogleCampaignAssets, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.GoogleCampaignAssets{}, nil
}

// ReadGoogleAdSchedules (C18, #1079).
func (d upstreamCapableDispatcher) ReadGoogleAdSchedules(context.Context, string, model.Provider, *model.Campaign) (*model.GoogleAdSchedules, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.GoogleAdSchedules{}, nil
}

// WriteGoogleAdSchedules (C18, #1079).
func (d upstreamCapableDispatcher) WriteGoogleAdSchedules(context.Context, string, model.Provider, *model.Campaign, model.GoogleAdSchedulesChange) (*model.GoogleAdSchedules, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.GoogleAdSchedules{}, nil
}

// ReadGoogleAdText (C17 step 2, #1101).
func (d upstreamCapableDispatcher) ReadGoogleAdText(context.Context, string, model.Provider, *model.Campaign, string, string) (*model.GoogleAdText, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.GoogleAdText{}, nil
}

// WriteGoogleAdText (C17 step 2, #1101).
func (d upstreamCapableDispatcher) WriteGoogleAdText(context.Context, string, model.Provider, *model.Campaign, model.GoogleAdTextChange) (*model.GoogleAdText, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.GoogleAdText{}, nil
}

// WriteGoogleCampaignAssets (C19, #1069).
func (d upstreamCapableDispatcher) WriteGoogleCampaignAssets(context.Context, string, model.Provider, *model.Campaign, *model.CampaignBrief, model.GoogleCampaignAssetsChange) (*model.GoogleCampaignAssets, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.GoogleCampaignAssets{}, nil
}

// ReadGoogleSearchThemes (C20, #1076).
func (d upstreamCapableDispatcher) ReadGoogleSearchThemes(context.Context, string, model.Provider, *model.Campaign) (*model.GoogleSearchThemes, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.GoogleSearchThemes{}, nil
}

// WriteGoogleSearchThemes (C20, #1076).
func (d upstreamCapableDispatcher) WriteGoogleSearchThemes(context.Context, string, model.Provider, *model.Campaign, model.GoogleSearchThemesChange) (*model.GoogleSearchThemesResult, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.GoogleSearchThemesResult{}, nil
}

// WriteBidStrategy (G27, #954).
func (d upstreamCapableDispatcher) WriteBidStrategy(context.Context, string, model.Provider, *model.Campaign, model.BidStrategyChange) (*model.GoogleBidStrategy, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.GoogleBidStrategy{}, nil
}

func (d upstreamCapableDispatcher) RemoveKeywordTargeting(_ context.Context, _ string, _ model.Provider, _ *model.Campaign, removals []model.KeywordTargetingRemoval, _ string) ([]model.KeywordTargetingOutcome, error) {
	if d.err != nil {
		return nil, d.err
	}
	out := make([]model.KeywordTargetingOutcome, 0, len(removals))
	for _, r := range removals {
		out = append(out, model.KeywordTargetingOutcome{Keyword: r.Keyword, Outcome: model.KeywordOutcomeApplied})
	}
	return out, nil
}

func (d upstreamCapableDispatcher) AddKeywordTargeting(_ context.Context, _ string, _ model.Provider, _ *model.Campaign, keywords []string) ([]model.KeywordTargetingOutcome, error) {
	if d.err != nil {
		return nil, d.err
	}
	out := make([]model.KeywordTargetingOutcome, 0, len(keywords))
	for _, k := range keywords {
		out = append(out, model.KeywordTargetingOutcome{Keyword: k, Outcome: model.KeywordOutcomeApplied})
	}
	return out, nil
}

// ApplyKeywordActions returns ONE outcome per requested action, which is the contract the
// orchestrator enforces. A fake returning an empty slice makes every "success" call fail with
// unconfirmedOutcomeCountError, so a test that does not assert the success arm's error would
// pass while the operation it claims to instrument actually failed.
func (d upstreamCapableDispatcher) ApplyKeywordActions(_ context.Context, _ string, _ model.Provider, _ *model.Campaign, actions []model.KeywordAction) ([]model.KeywordActionOutcome, error) {
	if d.err != nil {
		return nil, d.err
	}
	out := make([]model.KeywordActionOutcome, 0, len(actions))
	for _, a := range actions {
		out = append(out, model.KeywordActionOutcome{
			AdGroupID:   a.AdGroupID,
			CriterionID: a.CriterionID,
			Action:      a.Action,
		})
	}
	return out, nil
}

func (d upstreamCapableDispatcher) LookupCampaign(context.Context, string, model.Provider, string) (*model.PlatformCampaignRef, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.PlatformCampaignRef{ID: "pc-1", Name: "n"}, nil
}

// ListAccountCampaignMetrics implements AccountMetricsReader (an optional dispatcher
// capability) so this same fake also drives the account-monitor upstream call the
// orchestrator instruments.
func (d upstreamCapableDispatcher) ListAccountCampaignMetrics(context.Context, string, model.Provider, string, int) ([]model.AccountCampaignMetrics, error) {
	if d.err != nil {
		return nil, d.err
	}
	return []model.AccountCampaignMetrics{}, nil
}

// ReadEmailMonitor implements EmailMonitorReader so this fake drives the HubSpot email monitor's
// upstream call.
func (d upstreamCapableDispatcher) ReadEmailMonitor(context.Context, string, model.Provider, []*model.Campaign, int) (*model.HubSpotEmailMonitorRead, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.HubSpotEmailMonitorRead{Emails: []model.HubSpotMonitorEmail{}}, nil
}

// WriteBudget implements BudgetWriter (an optional dispatcher capability) so this same fake
// drives the budget-write upstream call the orchestrator instruments. It is a mutation that
// changes how much money is spent, so its latency and failure count are exactly what an
// operator needs when budgets stop moving.
func (d upstreamCapableDispatcher) WriteBudget(context.Context, string, model.Provider, *model.Campaign, model.BudgetChange) error {
	return d.err
}

// WriteBid implements BidWriter so this same fake drives the bid-write upstream call, for the
// budget write's reason: it changes what a live campaign pays per click.
func (d upstreamCapableDispatcher) WriteBid(context.Context, string, model.Provider, *model.Campaign, model.BidChange) error {
	return d.err
}

func (d upstreamCapableDispatcher) WriteTargeting(context.Context, string, model.Provider, *model.Campaign, model.TargetingChange) error {
	return d.err
}

// ReadTargeting implements TargetingReader (#851) so this fake drives the targeting read.
func (d upstreamCapableDispatcher) ReadTargeting(context.Context, string, model.Provider, *model.Campaign) (*model.CampaignTargetingReadback, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.CampaignTargetingReadback{}, nil
}

func (d upstreamCapableDispatcher) WriteSchedule(context.Context, string, model.Provider, *model.Campaign, model.ScheduleChange) error {
	return d.err
}

// ReadMetaAdSets / ToggleMetaAdSetStatus implement the two Meta ad-set capabilities so this fake
// drives their instrumented upstream calls.
func (d upstreamCapableDispatcher) ReadMetaAdSets(context.Context, string, model.Provider, *model.Campaign, model.MetricsWindow) (*model.MetaAdSets, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.MetaAdSets{}, nil
}

// ReadMetaAds implements the Meta ad read (list-meta-ads) for the same reason.
func (d upstreamCapableDispatcher) ReadMetaAds(context.Context, string, model.Provider, *model.Campaign, string, model.MetricsWindow) (*model.MetaAds, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.MetaAds{}, nil
}

func (d upstreamCapableDispatcher) ToggleMetaAdSetStatus(context.Context, string, model.Provider, *model.Campaign, string, string, MetaAdSetBeforeWrite) (*model.MetaAdSetStatusResult, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.MetaAdSetStatusResult{Outcome: model.MetaAdSetApplied}, nil
}

// PreviewMetaAdDraft implements the preview of an ad that does not exist (#1185) for the same reason.
func (d upstreamCapableDispatcher) PreviewMetaAdDraft(context.Context, string, model.Provider, *model.CampaignBrief, model.MetaAdDraft) (*model.MetaAdPreview, bool, error) {
	if d.err != nil {
		return nil, true, d.err
	}
	return &model.MetaAdPreview{}, true, nil
}

// ReadMetaAdPreview implements the Meta ad preview (#1132) for the same reason.
func (d upstreamCapableDispatcher) ReadMetaAdPreview(context.Context, string, model.Provider, *model.Campaign, string, string, string) (*model.MetaAdPreview, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.MetaAdPreview{}, nil
}

// ToggleMetaAdStatus implements the per-ad lever (#550) for the ad-set toggle's reason.
func (d upstreamCapableDispatcher) ToggleMetaAdStatus(context.Context, string, model.Provider, *model.Campaign, string, string, string, MetaAdSetBeforeWrite) (*model.MetaAdStatusResult, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.MetaAdStatusResult{Outcome: model.MetaAdSetApplied}, nil
}

// ListRedditCampaignEntities implements the Reddit entity list (cs#911) for the same reason.
func (d upstreamCapableDispatcher) ListRedditCampaignEntities(context.Context, string, model.Provider, *model.Campaign) (*model.RedditCampaignEntities, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.RedditCampaignEntities{}, nil
}

// ToggleRedditEntityStatus implements the Reddit per-entity levers (cs#900) for the same reason.
func (d upstreamCapableDispatcher) ToggleRedditEntityStatus(context.Context, string, model.Provider, *model.Campaign, string, string, string, string, MetaAdSetBeforeWrite) (*model.RedditEntityStatusResult, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.RedditEntityStatusResult{Outcome: model.MetaAdSetApplied}, nil
}

// ChangeRedditAdCreative implements the Reddit ad creative lever (cs#945) for the same reason.
func (d upstreamCapableDispatcher) ChangeRedditAdCreative(context.Context, string, model.Provider, *model.Campaign, string, model.RedditAdCreativeChange) (*model.RedditAdCreativeResult, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.RedditAdCreativeResult{}, nil
}

// ToggleLinkedInCreativeStatus implements the LinkedIn per-creative lever (cs#982) for the same reason.
func (d upstreamCapableDispatcher) ToggleLinkedInCreativeStatus(context.Context, string, model.Provider, *model.Campaign, string, string, MetaAdSetBeforeWrite) (*model.LinkedInCreativeStatusResult, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.LinkedInCreativeStatusResult{Outcome: model.MetaAdSetApplied}, nil
}

// AddMetaAd implements the Meta ad add (#1105) for the same reason.
func (d upstreamCapableDispatcher) AddMetaAd(context.Context, string, model.Provider, *model.Campaign, *model.CampaignBrief, model.MetaAdAdd) (*model.MetaAdAddResult, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.MetaAdAddResult{Status: "PAUSED"}, nil
}

// The four Meta automated rule calls (#1209), for the same reason.
func (d upstreamCapableDispatcher) ReadMetaRules(context.Context, string, model.Provider, *model.Campaign) ([]model.MetaRule, error) {
	return nil, d.err
}

func (d upstreamCapableDispatcher) CreateMetaRule(context.Context, string, model.Provider, *model.Campaign, meta.RuleSpec) (string, error) {
	return "1", d.err
}

func (d upstreamCapableDispatcher) SetMetaRuleStatus(context.Context, string, model.Provider, *model.Campaign, string, string) (string, error) {
	return model.MetaRuleApplied, d.err
}

func (d upstreamCapableDispatcher) DeleteMetaRule(context.Context, string, model.Provider, *model.Campaign, string) error {
	return d.err
}

// ReadMetaLeads implements the Meta lead read (#1210) for the same reason.
func (d upstreamCapableDispatcher) ReadMetaLeads(context.Context, string, model.Provider, *model.Campaign, meta.LeadRange) ([]model.MetaLead, error) {
	return nil, d.err
}

// AddLinkedInCreative implements the LinkedIn creative add (cs#1035) for the same reason.
func (d upstreamCapableDispatcher) AddLinkedInCreative(context.Context, string, model.Provider, *model.Campaign, *model.CampaignBrief, model.LinkedInCreativeAdd) (*model.LinkedInCreativeAddResult, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.LinkedInCreativeAddResult{IntendedStatus: "DRAFT"}, nil
}

// ArchiveLinkedInCampaign implements the LinkedIn campaign archive (cs#1040) for the same reason.
func (d upstreamCapableDispatcher) ArchiveLinkedInCampaign(context.Context, string, model.Provider, *model.Campaign, MetaAdSetBeforeWrite) (*model.LinkedInCampaignArchiveResult, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &model.LinkedInCampaignArchiveResult{Outcome: model.MetaAdSetApplied}, nil
}

func (d upstreamCapableDispatcher) VerifyAccountOrg(context.Context, string, model.Provider) error {
	return d.err
}

func (d upstreamCapableDispatcher) ProbeConnection(context.Context, string, model.Provider) error {
	return d.err
}

// PreflightCreate implements CreatePreflighter so the create pre-check's upstream call is
// driven by the same table as every other instrumented path.
func (d upstreamCapableDispatcher) PreflightCreate(context.Context, string, model.Provider, json.RawMessage) error {
	return d.err
}

// TestUpstreamCallsAreInstrumented drives each instrumented capability path and
// asserts the upstream call was actually recorded with the right bounded operation
// token and outcome.
//
// Without this the instrumentation is vacuous scaffolding: recordUpstream could stop
// being called, pass the wrong constant, or invert the error->outcome mapping, and
// every other test in the suite would stay green — the failure mode a metric has when
// nothing asserts it is that it silently stops recording.
//
// The table's COMPLETENESS is derived, not asserted against a hand-written number:
// recordUpstreamOperations parses the orchestrator source for the operation tokens
// actually passed to recordUpstream, so a newly instrumented path fails this test in
// the very commit that adds it. A literal count could not do that — both the count and
// the table are hand-maintained, so adding a path moves neither.
func TestUpstreamCallsAreInstrumented(t *testing.T) {
	const platform = model.ProviderRedditAds
	campaign := &model.Campaign{PlatformCampaignID: "pc-1", CampaignName: "n"}

	// Each case drives ONE capability path through the orchestrator and names the
	// operation token that path must record.
	cases := []struct {
		name string
		op   string
		call func(context.Context, *Orchestrator) error
		// absorbsPlatformError marks the one path that FAILS OPEN by design: the create
		// pre-check logs a platform error and lets the create proceed, so the error arm
		// cannot require the error to surface -- only that the call was recorded as failed.
		absorbsPlatformError bool
	}{
		{
			name: "toggle status",
			op:   opToggleStatus,
			call: func(ctx context.Context, o *Orchestrator) error {
				return o.ToggleCampaignStatus(ctx, "p1", platform, campaign, model.CampaignRunPaused)
			},
		},
		{
			name: "read metrics",
			op:   opReadMetrics,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadCampaignMetrics(ctx, "p1", platform, campaign, model.MetricsWindowLast7Days)
				return err
			},
		},
		{
			name: "read settings",
			op:   opReadSettings,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadCampaignSettings(ctx, "p1", platform, campaign)
				return err
			},
		},
		{
			name: "list accounts",
			op:   opListAccounts,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadAccounts(ctx, "p1", platform)
				return err
			},
		},
		{
			name: "suggest geo targets",
			op:   opSuggestGeoTargets,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadGeoTargetSuggestions(ctx, "p1", platform, model.GeoTargetQuery{Query: "q"})
				return err
			},
		},
		{
			name: "list user lists",
			op:   opListUserLists,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadUserLists(ctx, "p1", platform, "")
				return err
			},
		},
		{
			name: "list conversion actions",
			op:   opListConversionActions,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadConversionActions(ctx, "p1", platform)
				return err
			},
		},
		{
			name: "list shared negative keyword lists",
			op:   opListSharedNegativeKeywordLists,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadSharedNegativeKeywordLists(ctx, "p1", platform)
				return err
			},
		},
		{
			name: "list audiences",
			op:   opListAudiences,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadAudiences(ctx, "p1", platform, "audience")
				return err
			},
		},
		{
			name: "list meta custom audiences",
			op:   opListMetaCustomAudiences,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadMetaCustomAudiences(ctx, "p1", platform)
				return err
			},
		},
		{
			name: "search meta targeting",
			op:   opSearchMetaTargeting,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadMetaTargeting(ctx, "p1", platform, model.MetaTargetingQuery{Kind: "interest", Query: "go"})
				return err
			},
		},
		{
			name: "list meta lead forms",
			op:   opListMetaLeadForms,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadMetaLeadForms(ctx, "p1", platform)
				return err
			},
		},
		{
			name: "list meta publisher block lists",
			op:   opListMetaPublisherBlockLists,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadMetaPublisherBlockLists(ctx, "p1", platform)
				return err
			},
		},
		{
			name: "read meta spending limit",
			op:   opReadMetaSpendingLimit,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadMetaSpendingLimit(ctx, "p1", platform)
				return err
			},
		},
		{
			name: "estimate meta audience",
			op:   opEstimateMetaAudience,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadMetaAudienceEstimate(ctx, "p1", platform, nil)
				return err
			},
		},
		{
			name: "list meta pixels",
			op:   opListMetaPixels,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadMetaPixels(ctx, "p1", platform)
				return err
			},
		},
		{
			name: "list meta instagram accounts",
			op:   opListMetaInstagramAccounts,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadMetaInstagramAccounts(ctx, "p1", platform)
				return err
			},
		},
		{
			name: "list meta custom conversions",
			op:   opListMetaCustomConversions,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadMetaCustomConversions(ctx, "p1", platform)
				return err
			},
		},
		{
			name: "list meta pages",
			op:   opListMetaPages,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadMetaPages(ctx, "p1", platform)
				return err
			},
		},
		{
			name: "list linkedin campaign groups",
			op:   opListLinkedInCampaignGroups,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadLinkedInCampaignGroups(ctx, "p1", platform)
				return err
			},
		},
		{
			name: "list linkedin lead forms",
			op:   opListLinkedInLeadForms,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadLinkedInLeadForms(ctx, "p1", platform)
				return err
			},
		},
		{
			name: "create linkedin conversion rule",
			op:   opCreateLinkedInConversionRule,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.CreateLinkedInConversionRule(ctx, "p1", platform, linkedin.ConversionRuleDraft{})
				return err
			},
		},
		{
			name: "create linkedin lead form",
			op:   opCreateLinkedInLeadForm,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.CreateLinkedInLeadForm(ctx, "p1", platform, linkedin.LeadFormDraft{})
				return err
			},
		},
		{
			name: "create meta custom audience",
			op:   opCreateMetaCustomAudience,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.CreateMetaCustomAudience(ctx, "p1", platform, meta.CustomAudienceSpec{})
				return err
			},
		},
		{
			name: "send meta conversion events",
			op:   opSendMetaConversionEvents,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.SendMetaConversionEvents(ctx, "p1", platform, meta.ConversionEventsSpec{})
				return err
			},
		},
		{
			name: "send reddit conversion events",
			op:   opSendRedditConversionEvents,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.SendRedditConversionEvents(ctx, "p1", platform, reddit.ConversionEventsSpec{})
				return err
			},
		},
		{
			name: "create reddit customer list",
			op:   opCreateRedditCustomerList,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.CreateRedditCustomerList(ctx, "p1", platform, "KubeCon")
				return err
			},
		},
		{
			name: "change reddit customer list",
			op:   opChangeRedditCustomerList,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ChangeRedditCustomerList(ctx, "p1", platform, reddit.CustomerListChange{})
				return err
			},
		},
		{
			name: "create meta lead form",
			op:   opCreateMetaLeadForm,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.CreateMetaLeadForm(ctx, "p1", platform, meta.LeadFormSpec{})
				return err
			},
		},
		{
			name: "forecast linkedin audience",
			op:   opForecastLinkedInAudience,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadLinkedInAudienceForecast(ctx, "p1", platform, model.LinkedInAudienceForecastQuery{})
				return err
			},
		},
		{
			name: "list reddit custom audiences",
			op:   opListRedditCustomAudiences,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadRedditCustomAudiences(ctx, "p1", platform)
				return err
			},
		},
		{
			name: "create reddit retargeting audience",
			op:   opCreateRedditRetargetingAudience,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.CreateRedditRetargetingAudience(ctx, "p1", platform, model.RedditRetargetingAudienceRequest{})
				return err
			},
		},
		{
			name: "list twitter custom audiences",
			op:   opListTwitterCustomAudiences,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadTwitterCustomAudiences(ctx, "p1", platform)
				return err
			},
		},
		{
			name: "list microsoft remarketing lists",
			op:   opListMicrosoftRemarketingLists,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadMicrosoftRemarketingLists(ctx, "p1", platform)
				return err
			},
		},
		{
			name: "list microsoft conversion goals",
			op:   opListMicrosoftConversionGoals,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadMicrosoftConversionGoals(ctx, "p1", platform)
				return err
			},
		},
		{
			name: "list reddit pixels",
			op:   opListRedditPixels,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadRedditPixels(ctx, "p1", platform)
				return err
			},
		},
		{
			name: "search reddit targeting",
			op:   opSearchRedditTargeting,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadRedditTargeting(ctx, "p1", platform, model.RedditTargetingQuery{Kind: "interest"})
				return err
			},
		},
		{
			name: "search targeting entities",
			op:   opSearchTargetingEntities,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadTargetingEntities(ctx, "p1", platform, model.TargetingEntityQuery{Facet: "skills", Query: "go"})
				return err
			},
		},
		{
			name: "search emails",
			op:   opSearchEmails,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.SearchEmails(ctx, "p1", platform, "q")
				return err
			},
		},
		{
			name: "read keywords",
			op:   opReadKeywords,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadKeywordPerformance(ctx, "p1", platform, model.MetricsWindowLast7Days)
				return err
			},
		},
		{
			name: "read audience",
			op:   opReadAudience,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadAudienceInsights(ctx, "p1", platform, model.MetricsWindowLast7Days)
				return err
			},
		},
		{
			name: "keyword actions",
			op:   opKeywordActions,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ApplyKeywordActions(ctx, "p1", platform, campaign, []model.KeywordAction{{AdGroupID: "1", CriterionID: "2", Action: model.KeywordActionPause}})
				return err
			},
		},
		{
			name: "negative keywords",
			op:   opNegativeKeywords,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.AddNegativeKeywords(ctx, "p1", platform, campaign, []model.NegativeKeyword{{Text: "free", MatchType: "Exact"}}, "")
				return err
			},
		},
		{
			name: "read keyword targeting",
			op:   opReadKeywordTargeting,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadKeywordTargeting(ctx, "p1", platform, campaign)
				return err
			},
		},
		{
			name: "read ad strength",
			op:   opReadAdStrength,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadCampaignAdStrength(ctx, "p1", platform, campaign)
				return err
			},
		},
		{
			name: "read creative performance",
			op:   opReadCreativePerformance,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadCampaignCreativePerformance(ctx, "p1", platform, campaign, model.TrailingDays(30))
				return err
			},
		},
		{
			name: "read search terms",
			op:   opReadSearchTerms,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadCampaignSearchTerms(ctx, "p1", platform, campaign, 30)
				return err
			},
		},
		{
			name: "read conversions by action",
			op:   opReadConversionsByAction,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadCampaignConversionsByAction(ctx, "p1", platform, campaign, 30)
				return err
			},
		},
		{
			name: "read asset results",
			op:   opReadAssetResults,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadCampaignAssetResults(ctx, "p1", platform, campaign, 30)
				return err
			},
		},
		{
			name: "write google recommendation",
			op:   opWriteGoogleRecommendation,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.WriteCampaignGoogleRecommendation(ctx, "p1", platform, campaign, model.GoogleRecommendationChange{})
				return err
			},
		},
		{
			name: "read recommendations",
			op:   opReadRecommendations,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadCampaignRecommendations(ctx, "p1", platform, campaign)
				return err
			},
		},
		{
			name: "read placements",
			op:   opReadPlacements,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadCampaignPlacements(ctx, "p1", platform, campaign, 30)
				return err
			},
		},
		{
			name: "read results by channel",
			op:   opReadResultsByChannel,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadCampaignResultsByChannel(ctx, "p1", platform, campaign, 30)
				return err
			},
		},
		{
			name: "read conversion performance",
			op:   opReadConversionPerformance,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadCampaignConversionPerformance(ctx, "p1", platform, campaign, model.TrailingDays(30))
				return err
			},
		},
		{
			name: "read daily performance",
			op:   opReadDailyPerformance,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadCampaignDailyPerformance(ctx, "p1", platform, campaign, model.TrailingDays(30))
				return err
			},
		},
		{
			name: "read bid strategy",
			op:   opReadBidStrategy,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadCampaignBidStrategy(ctx, "p1", platform, campaign)
				return err
			},
		},
		{
			name: "toggle google ad status",
			op:   opToggleGoogleAdStatus,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ToggleGoogleAdStatus(ctx, "p1", platform, campaign, "11", "21", model.MetaAdSetStatusPaused, nil)
				return err
			},
		},
		{
			name: "toggle google ad group status",
			op:   opToggleGoogleAdGroupStatus,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ToggleGoogleAdGroupStatus(ctx, "p1", platform, campaign, "11", model.MetaAdSetStatusPaused, nil)
				return err
			},
		},
		{
			name: "add google ad group",
			op:   opAddGoogleAdGroup,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.AddGoogleSearchAdGroup(ctx, "p1", platform, campaign, model.GoogleSearchAdGroupAdd{Name: "x"})
				return err
			},
		},
		{
			name: "list google ads",
			op:   opListGoogleAds,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ListGoogleAds(ctx, "p1", platform, campaign)
				return err
			},
		},
		{
			name: "write bid strategy",
			op:   opWriteBidStrategy,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.WriteCampaignBidStrategy(ctx, "p1", platform, campaign, model.BidStrategyChange{Strategy: "manual-cpc"})
				return err
			},
		},
		{
			name: "read google locations",
			op:   opReadGoogleLocations,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadCampaignGoogleLocations(ctx, "p1", platform, campaign)
				return err
			},
		},
		{
			name: "write google locations",
			op:   opWriteGoogleLocations,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.WriteCampaignGoogleLocations(ctx, "p1", platform, campaign, model.GoogleLocationsChange{Targeted: []string{"US"}})
				return err
			},
		},
		{
			name: "read google campaign assets",
			op:   opReadGoogleCampaignAssets,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadCampaignGoogleAssets(ctx, "p1", platform, campaign)
				return err
			},
		},
		{
			name: "write google campaign assets",
			op:   opWriteGoogleCampaignAssets,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.WriteCampaignGoogleAssets(ctx, "p1", platform, campaign, &model.CampaignBrief{}, model.GoogleCampaignAssetsChange{})
				return err
			},
		},
		{
			name: "read google search themes",
			op:   opReadGoogleSearchThemes,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadCampaignGoogleSearchThemes(ctx, "p1", platform, campaign)
				return err
			},
		},
		{
			name: "write google search themes",
			op:   opWriteGoogleSearchThemes,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.WriteCampaignGoogleSearchThemes(ctx, "p1", platform, campaign, model.GoogleSearchThemesChange{AssetGroupID: "1", Themes: []string{"k8s"}})
				return err
			},
		},
		{
			name: "read google ad schedules",
			op:   opReadGoogleAdSchedules,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadCampaignGoogleAdSchedules(ctx, "p1", platform, campaign)
				return err
			},
		},
		{
			name: "write google ad schedules",
			op:   opWriteGoogleAdSchedules,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.WriteCampaignGoogleAdSchedules(ctx, "p1", platform, campaign, model.GoogleAdSchedulesChange{})
				return err
			},
		},
		{
			name: "read google ad text",
			op:   opReadGoogleAdText,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadCampaignGoogleAdText(ctx, "p1", platform, campaign, "55", "66")
				return err
			},
		},
		{
			name: "write google ad text",
			op:   opWriteGoogleAdText,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.WriteCampaignGoogleAdText(ctx, "p1", platform, campaign, model.GoogleAdTextChange{})
				return err
			},
		},
		{
			name: "read google negatives",
			op:   opReadGoogleNegatives,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadGoogleNegatives(ctx, "p1", platform, campaign)
				return err
			},
		},
		{
			name: "remove google negative keywords",
			op:   opRemoveGoogleNegativeKeywords,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.RemoveGoogleNegativeKeywords(ctx, "p1", platform, campaign, []string{"11"})
				return err
			},
		},
		{
			name: "change google shared negative lists",
			op:   opChangeGoogleSharedNegatives,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ChangeGoogleSharedNegativeLists(ctx, "p1", platform, campaign, []string{"customers/1/sharedSets/5"}, nil)
				return err
			},
		},
		{
			name: "remove keyword targeting",
			op:   opRemoveKeywordTargeting,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.RemoveKeywordTargeting(ctx, "p1", platform, campaign, []model.KeywordTargetingRemoval{{Keyword: "k"}}, "rev")
				return err
			},
		},
		{
			name: "add keyword targeting",
			op:   opAddKeywordTargeting,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.AddKeywordTargeting(ctx, "p1", platform, campaign, []string{"kubernetes"})
				return err
			},
		},
		{
			name: "read meta ad sets",
			op:   opReadMetaAdSets,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadMetaAdSets(ctx, "p1", platform, campaign, model.MetricsWindowLast7Days)
				return err
			},
		},
		{
			name: "read meta ads",
			op:   opReadMetaAds,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadMetaAds(ctx, "p1", platform, campaign, "888", model.MetricsWindowLast7Days)
				return err
			},
		},
		{
			name: "read meta ad preview",
			op:   opReadMetaAdPreview,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadMetaAdPreview(ctx, "p1", platform, campaign, "888", "999", model.MetaAdPreviewFacebookFeed)
				return err
			},
		},
		{
			name: "preview meta ad draft",
			op:   opPreviewMetaAdDraft,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.PreviewMetaAdDraft(ctx, "p1", platform, &model.CampaignBrief{}, model.MetaAdDraft{})
				return err
			},
		},
		{
			// A mutation of a live ad set's delivery: its failure rate is what an operator
			// watches when pauses stop landing.
			name: "toggle meta ad set status",
			op:   opToggleMetaAdSetStatus,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ToggleMetaAdSetStatus(ctx, "p1", platform, campaign, "888", model.MetaAdSetStatusPaused, nil)
				return err
			},
		},
		{
			// The per-ad sibling (#550): a mutation of a live ad's delivery.
			name: "toggle meta ad status",
			op:   opToggleMetaAdStatus,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ToggleMetaAdStatus(ctx, "p1", platform, campaign, "888", "999", model.MetaAdSetStatusPaused, nil)
				return err
			},
		},
		{
			// The Reddit per-ad-group and per-ad levers (cs#900): mutations of live delivery.
			name: "toggle reddit ad group status",
			op:   opToggleRedditAdGroupStatus,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ToggleRedditEntityStatus(ctx, "p1", platform, campaign, model.RedditEntityAdGroup, "ag1", model.MetaAdSetStatusPaused, "", nil)
				return err
			},
		},
		{
			name: "toggle reddit ad status",
			op:   opToggleRedditAdStatus,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ToggleRedditEntityStatus(ctx, "p1", platform, campaign, model.RedditEntityAd, "ad1", model.MetaAdSetStatusPaused, "", nil)
				return err
			},
		},
		{
			// The Reddit entity list (cs#911): one live read per recorded ad group and ad.
			name: "list reddit campaign entities",
			op:   opListRedditEntities,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ListRedditCampaignEntities(ctx, "p1", platform, campaign)
				return err
			},
		},
		{
			// The Reddit ad creative lever (cs#945): authors a post and repoints a live ad.
			name: "change reddit ad creative",
			op:   opChangeRedditAdCreative,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ChangeRedditAdCreative(ctx, "p1", platform, campaign, "ad1", model.RedditAdCreativeChange{Headline: "h"})
				return err
			},
		},
		{
			// The Meta ad add (#1105): creates a creative and an ad on a live campaign.
			name: "add meta ad",
			op:   opAddMetaAd,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.AddMetaAd(ctx, "p1", platform, campaign, &model.CampaignBrief{}, model.MetaAdAdd{})
				return err
			},
		},
		{
			name: "read meta rules",
			op:   opReadMetaRules,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadMetaRules(ctx, "p1", platform, campaign)
				return err
			},
		},
		{
			name: "create meta rule",
			op:   opCreateMetaRule,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.CreateMetaRule(ctx, "p1", platform, campaign, meta.RuleSpec{})
				return err
			},
		},
		{
			name: "set meta rule status",
			op:   opSetMetaRuleStatus,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.SetMetaRuleStatus(ctx, "p1", platform, campaign, "1", meta.RuleStatusDisabled)
				return err
			},
		},
		{
			name: "delete meta rule",
			op:   opDeleteMetaRule,
			call: func(ctx context.Context, o *Orchestrator) error {
				err := o.DeleteMetaRule(ctx, "p1", platform, campaign, "1")
				return err
			},
		},
		{
			name: "read meta leads",
			op:   opReadMetaLeads,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadMetaLeads(ctx, "p1", platform, campaign, meta.LeadRange{})
				return err
			},
		},
		{
			// The LinkedIn creative add (cs#1035): creates a dark post and a creative on a live campaign.
			name: "add linkedin creative",
			op:   opAddLinkedInCreative,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.AddLinkedInCreative(ctx, "p1", platform, campaign, &model.CampaignBrief{}, model.LinkedInCreativeAdd{})
				return err
			},
		},
		{
			// The LinkedIn per-creative lever (cs#982): a mutation of live delivery.
			name: "toggle linkedin creative status",
			op:   opToggleLinkedInCreativeStatus,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ToggleLinkedInCreativeStatus(ctx, "p1", platform, campaign, "901", model.MetaAdSetStatusPaused, nil)
				return err
			},
		},
		{
			// The LinkedIn campaign archive (cs#1040): a mutation of a campaign's lifecycle.
			name: "archive linkedin campaign",
			op:   opArchiveLinkedInCampaign,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ArchiveLinkedInCampaign(ctx, "p1", platform, campaign, nil)
				return err
			},
		},
		{
			name: "search campaign",
			op:   opSearchCampaign,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.SearchCampaigns(ctx, "p1", platform, "q")
				return err
			},
		},
		{
			// The create is the most operationally sensitive call the service makes: it spends
			// into a portal-wide namespace, and an unconfirmed one may have committed. Its
			// latency and failure count are exactly what an operator needs.
			name: "create campaign",
			op:   opCreateCampaign,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.CreateCampaign(ctx, "p1", platform, "n")
				return err
			},
		},
		{
			// A WRITE that a missing files scope fails with a 403: the failure count on this
			// operation is how an operator learns every hero upload is being refused.
			name: "upload image",
			op:   opUploadImage,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.UploadImage(ctx, "p1", platform, model.ImageUpload{ContentType: "image/png", Bytes: []byte{1}})
				return err
			},
		},
		{
			name: "lookup campaign",
			op:   opLookupCampaign,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.LookupPlatformCampaign(ctx, "p1", platform, "pc-1")
				return err
			},
		},
		{
			name: "list account campaign metrics",
			op:   opListAccountCampaignMetrics,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadAccountCampaignMetrics(ctx, "p1", platform, "acct-1", 30)
				return err
			},
		},
		// The report-backed account monitor's three calls, each driven through its own
		// instrumented method: ReadReportedAccountCampaigns makes several of them in one read and
		// absorbs check/submit errors by design, so it cannot satisfy this table's
		// one-call-per-case contract (TestReadReported_* covers the sequencing).
		{
			name: "list account campaigns",
			op:   opListAccountCampaigns,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.listAccountCampaigns(ctx, ctx, upstreamReportReader(o, platform), reportKey(platform))
				return err
			},
		},
		{
			name: "check account report",
			op:   opCheckAccountReport,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.checkAccountReport(ctx, ctx, upstreamReportReader(o, platform), reportKey(platform), "r1")
				return err
			},
		},
		{
			name: "submit account report",
			op:   opSubmitAccountReport,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.submitAccountReport(ctx, ctx, upstreamReportReader(o, platform), reportKey(platform))
				return err
			},
		},
		{
			// Absorbs the platform error by design: a failed currency read leaves the currency
			// absent and never fails the monitor (readAccountCurrency).
			name: "read account currency",
			op:   opReadAccountCurrency,
			call: func(ctx context.Context, o *Orchestrator) error {
				r, ok := o.dispatchers[platform].(AccountCurrencyReader)
				if !ok {
					panic("upstreamCapableDispatcher must implement AccountCurrencyReader")
				}
				o.readAccountCurrency(ctx, ctx, r, reportKey(platform))
				return nil
			},
			absorbsPlatformError: true,
		},
		{
			// Absorbs the platform error by design: a failed account-level totals read leaves the
			// account-wide totals to the listed rows and never fails the monitor (#784).
			name: "read account delivery totals",
			op:   opReadAccountDeliveryTotals,
			call: func(ctx context.Context, o *Orchestrator) error {
				r, ok := o.dispatchers[platform].(AccountDeliveryTotalsReader)
				if !ok {
					panic("upstreamCapableDispatcher must implement AccountDeliveryTotalsReader")
				}
				o.readAccountDeliveryTotals(ctx, ctx, r, platform, "p1", "acct-1", model.NewMonitorWindow(time.Now(), 30))
				return nil
			},
			absorbsPlatformError: true,
		},
		// The report-backed keyword read's two upstream calls, driven directly for the same
		// one-call-per-case reason as the account report's (TestReadKeywords_* covers sequencing).
		{
			name: "check keyword report",
			op:   opCheckKeywordReport,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.checkKeywordReport(ctx, ctx, upstreamKeywordReader(o, platform), keywordReportKey(platform), "k1")
				return err
			},
		},
		{
			name: "submit keyword report",
			op:   opSubmitKeywordReport,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.submitKeywordReport(ctx, ctx, upstreamKeywordReader(o, platform), keywordReportKey(platform), []model.ProjectCampaignScope{{PlatformCampaignID: "555"}})
				return err
			},
		},
		// The report-backed audience read's two upstream calls, likewise.
		{
			name: "check audience report",
			op:   opCheckAudienceReport,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.checkAudienceReport(ctx, ctx, upstreamAudienceReader(o, platform), keywordReportKey(platform), "a1")
				return err
			},
		},
		{
			name: "submit audience report",
			op:   opSubmitAudienceReport,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.submitAudienceReport(ctx, ctx, upstreamAudienceReader(o, platform), keywordReportKey(platform), []model.ProjectCampaignScope{{PlatformCampaignID: "555"}})
				return err
			},
		},
		{
			// The email monitor answers an empty scope without an upstream call, so the fake
			// repo below carries one recorded campaign.
			name: "read email monitor",
			op:   opReadEmailMonitor,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadHubSpotEmailMonitor(ctx, "p1", platform, 30)
				return err
			},
		},
		{
			name: "write budget",
			op:   opWriteBudget,
			call: func(ctx context.Context, o *Orchestrator) error {
				return o.WriteCampaignBudget(ctx, "p1", platform, campaign, model.BudgetChange{Amount: 100, Type: model.BudgetDaily})
			},
		},
		{
			name: "write bid",
			op:   opWriteBid,
			call: func(ctx context.Context, o *Orchestrator) error {
				return o.WriteCampaignBid(ctx, "p1", platform, campaign, model.BidChange{Amount: 2, Type: model.BidTypeCPC})
			},
		},
		{
			name: "write targeting",
			op:   opWriteTargeting,
			call: func(ctx context.Context, o *Orchestrator) error {
				return o.WriteCampaignTargeting(ctx, "p1", platform, campaign, model.TargetingChange{GeoTargets: []string{"urn:li:geo:1"}})
			},
		},
		{
			name: "read targeting",
			op:   opReadTargeting,
			call: func(ctx context.Context, o *Orchestrator) error {
				_, err := o.ReadCampaignTargeting(ctx, "p1", platform, campaign)
				return err
			},
		},
		{
			name: "write schedule",
			op:   opWriteSchedule,
			call: func(ctx context.Context, o *Orchestrator) error {
				return o.WriteCampaignSchedule(ctx, "p1", platform, campaign, model.ScheduleChange{EndDate: "2026-08-31"})
			},
		},
		{
			name: "verify account org",
			op:   opVerifyAccountOrg,
			call: func(ctx context.Context, o *Orchestrator) error {
				return o.VerifyAccountOrg(ctx, "p1", platform)
			},
		},
		{
			// The connection probe is the only upstream call made purely to answer "is this
			// credential still good". Its failure rate IS the signal an operator wants — a
			// platform revoking tokens shows up here before it shows up as failed campaign
			// creations.
			name: "probe connection",
			op:   opProbeConnection,
			call: func(ctx context.Context, o *Orchestrator) error {
				return o.ProbeConnection(ctx, "p1", platform)
			},
		},
		{
			// Fail-open: an ordinary platform error is logged and swallowed so the pre-check can
			// never turn into an availability dependency on the create. Only the recorded outcome
			// is asserted in the error arm; a refusal (the sentinel) has its own test because it
			// is recorded as a SUCCESSFUL read.
			name: "preflight create",
			op:   opPreflightCreate,
			call: func(ctx context.Context, o *Orchestrator) error {
				return o.PreflightCreate(ctx, "p1", []model.Provider{platform}, nil)
			},
			absorbsPlatformError: true,
		},
	}

	// Completeness gate: every operation token recordUpstream is called with in the
	// orchestrator source must have a case above. Derived from source so it tracks the
	// instrumentation itself rather than an edit to this file.
	covered := make(map[string]bool, len(cases))
	for _, tc := range cases {
		covered[tc.op] = true
	}
	for _, op := range recordUpstreamOperations(t) {
		if !covered[op] {
			t.Errorf("recordUpstream is called with operation %q in the orchestrator, but no case "+
				"below drives it: the instrumentation on that path is unguarded, so removing the "+
				"call, using the wrong token, or inverting its outcome would pass", op)
		}
	}

	for _, tc := range cases {
		for _, arm := range []struct {
			name        string
			platformErr error
			wantOutcome string
		}{
			{name: "success", platformErr: nil, wantOutcome: callOutcomeOK},
			{name: "error", platformErr: errors.New("upstream boom"), wantOutcome: callOutcomeError},
		} {
			t.Run(tc.name+"/"+arm.name, func(t *testing.T) {
				rec := &recordingMetrics{}
				// A non-empty campaign scope: the two insight reads answer an empty scope
				// WITHOUT an upstream call, so with the default fake they would record
				// nothing and this instrumentation assertion would fail for the right
				// reason but the wrong cause.
				orch := NewOrchestrator(&fakeCampaignRepo{scopeIDs: []string{"555"}, recent: []*model.Campaign{{ID: "c1", PlatformCampaignID: "555"}}}, newFakeJobRepo(), map[model.Provider]PlatformDispatcher{
					platform: upstreamCapableDispatcher{err: arm.platformErr},
				})
				orch.SetMetrics(rec)

				err := tc.call(context.Background(), orch)
				if arm.platformErr != nil && err == nil && !tc.absorbsPlatformError {
					t.Fatalf("%s: expected the platform error to surface", tc.name)
				}
				// The success arm must actually SUCCEED. Without this, a fake that violates a
				// downstream contract (e.g. returning fewer outcomes than actions) makes the
				// call fail while the subtest still passes — the instrumentation would be
				// asserted over an operation that errored, and a post-dispatch regression
				// would stay green.
				if arm.platformErr == nil && err != nil {
					t.Fatalf("%s: success arm returned an error, so this asserts instrumentation over a failed call: %v", tc.name, err)
				}

				got := rec.upstreamCalls()
				if len(got) != 1 {
					t.Fatalf("recorded %d upstream calls, want exactly 1: %+v", len(got), got)
				}
				if got[0].operation != tc.op {
					t.Errorf("operation = %q, want %q", got[0].operation, tc.op)
				}
				if got[0].outcome != arm.wantOutcome {
					t.Errorf("outcome = %q, want %q", got[0].outcome, arm.wantOutcome)
				}
				if got[0].platform != platform {
					t.Errorf("platform = %q, want %q", got[0].platform, platform)
				}
				if got[0].seconds < 0 {
					t.Errorf("seconds = %v, want a non-negative duration", got[0].seconds)
				}
			})
		}
	}
}

// TestPrePlatformGuardsAreNotInstrumented pins that a refusal which never reaches the
// ad platform records NO upstream call.
//
// This is the other half of the histogram's meaning: a "no dispatcher registered" or
// "capability unsupported" rejection returns in nanoseconds, so counting it would both
// inflate the error rate with local refusals and drag every latency quantile toward
// zero. recordUpstream is deliberately called only AFTER the guards pass.
func TestPrePlatformGuardsAreNotInstrumented(t *testing.T) {
	campaign := &model.Campaign{PlatformCampaignID: "pc-1", CampaignName: "n"}

	cases := []struct {
		name        string
		dispatchers map[model.Provider]PlatformDispatcher
		call        func(context.Context, *Orchestrator) error
	}{
		{
			name:        "no dispatcher registered for platform",
			dispatchers: map[model.Provider]PlatformDispatcher{},
			call: func(ctx context.Context, o *Orchestrator) error {
				return o.ToggleCampaignStatus(ctx, "p1", model.ProviderRedditAds, campaign, model.CampaignRunPaused)
			},
		},
		{
			// okDispatcher implements PlatformDispatcher but none of the optional
			// capabilities, so the type assertion fails before any platform call.
			name:        "dispatcher does not implement the capability",
			dispatchers: map[model.Provider]PlatformDispatcher{model.ProviderRedditAds: okDispatcher{}},
			call: func(ctx context.Context, o *Orchestrator) error {
				return o.ToggleCampaignStatus(ctx, "p1", model.ProviderRedditAds, campaign, model.CampaignRunPaused)
			},
		},
		{
			name:        "campaign not provisioned upstream",
			dispatchers: map[model.Provider]PlatformDispatcher{model.ProviderRedditAds: upstreamCapableDispatcher{}},
			call: func(ctx context.Context, o *Orchestrator) error {
				return o.ToggleCampaignStatus(ctx, "p1", model.ProviderRedditAds, &model.Campaign{}, model.CampaignRunPaused)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recordingMetrics{}
			orch := NewOrchestrator(&fakeCampaignRepo{}, newFakeJobRepo(), tc.dispatchers)
			orch.SetMetrics(rec)

			if err := tc.call(context.Background(), orch); err == nil {
				t.Fatal("expected the pre-platform guard to return an error")
			}
			if got := rec.upstreamCalls(); len(got) != 0 {
				t.Fatalf("a pre-platform guard recorded %d upstream calls, want 0: %+v", len(got), got)
			}
		})
	}
}

// TestProbeVerdictsDecidedBeforeAnyRequestAreNotInstrumented pins the probe's own version of
// the guard above, for the guards that cannot be hoisted out of the timed region.
//
// ToggleCampaignStatus's refusals are the orchestrator's own and are decided before the timer
// starts. The probe's three pre-send verdicts — the connection names no ad account, its account
// id is not usable, its customer id is not usable — are decided by the DISPATCHER, which is
// already inside the measured call. They are confirmed failures the operator must see, and they
// are also local refusals that never touched the platform, so they reach
// Orchestrator.ProbeConnection carrying domain.ErrConnectionProbeNotAttempted and must leave no
// upstream sample behind: a platform whose connections are misconfigured would otherwise show
// an upstream error rate and a latency distribution collapsing toward zero for calls it never
// received.
//
// The fourth carrier of that marker is not a verdict at all: an INCONCLUSIVE outcome whose
// platform error proves the request never left the process — an unresolvable host, a refused
// connection. It is the same local refusal wearing the other status, and it is the one an
// operator is most likely to meet in bulk, because a DNS or egress fault hits every connection
// on the platform at once. Recording those would read as a provider outage caused entirely by
// this deployment's own network.
//
// The same is true of every failure the dispatcher's own resolver returns — an unreadable row,
// an undecryptable credential, an inactive connection, a malformed blob — which is why
// probeReachedThePlatform is a deny-list over the local sentinels rather than an allow-list
// over the probe vocabulary: an outcome it does not recognise is still recorded, so a real
// platform failure can never vanish from the series by going unnamed. The table below runs both
// halves against the one gate.
func TestProbeVerdictsDecidedBeforeAnyRequestAreNotInstrumented(t *testing.T) {
	const platform = model.ProviderMicrosoftAds

	// The shape internal/dispatch's preSendProbeVerdict produces: the confirmed-failure status
	// the operator is answered with, plus the marker saying nothing was sent. That package's own
	// tests pin that its three pre-send verdicts actually carry it.
	preSend := fmt.Errorf("%w: %w: the %s connection names no ad account to verify",
		domain.ErrConnectionProbeFailed, domain.ErrConnectionProbeNotAttempted, platform)

	for _, tc := range []struct {
		name       string
		probeErr   error
		wantCalls  int
		wantReason string
	}{
		{
			name:       "verdict reached before any request",
			probeErr:   preSend,
			wantCalls:  0,
			wantReason: "no request was built, so there is no upstream call to record",
		},
		{
			name:       "verdict reached by asking the platform",
			probeErr:   fmt.Errorf("%w: %s rejected the stored credential", domain.ErrConnectionProbeFailed, platform),
			wantCalls:  1,
			wantReason: "the platform had to evaluate the credential to refuse it, and that call is the signal an operator watches",
		},
		{
			name:       "probe could not be completed",
			probeErr:   fmt.Errorf("%w: the %s check could not be completed", domain.ErrConnectionProbeInconclusive, platform),
			wantCalls:  1,
			wantReason: "an attempt was made and failed in flight; dropping it would hide a platform outage",
		},
		{
			// The shape internal/dispatch's probeClass produces when the platform's own
			// ProbeNotSent predicate recognises the error as never having left the process.
			name: "probe could not be completed because nothing was sent",
			probeErr: fmt.Errorf("%w: %w: the %s check could not be completed",
				domain.ErrConnectionProbeInconclusive, domain.ErrConnectionProbeNotAttempted, platform),
			wantCalls:  0,
			wantReason: "an unresolvable host or a refused connection is this deployment's fault, not the provider's, and every connection on the platform fails it at once",
		},
		{
			name:       "healthy connection",
			probeErr:   nil,
			wantCalls:  1,
			wantReason: "a successful probe is a successful upstream call",
		},
		{
			name: "platform refused the request this service built",
			probeErr: fmt.Errorf("%w: %w: %s refused the probe request",
				domain.ErrServiceDefect, domain.ErrConnectionProbeRequestRejected, platform),
			wantCalls:  1,
			wantReason: "a service defect rather than a verdict, but the platform received the request and answered it",
		},
		// The resolver's own failures. Every dispatcher loads the row, decrypts it, checks it is
		// active and decodes the blob INSIDE ProbeConnection, so these are local refusals sitting
		// inside the measured call exactly as the three pre-send verdicts are. They carry no probe
		// sentinel at all, which is what the deny-list keys on: recording them would let a
		// datastore or key-management incident read as a platform outage on the provider's own
		// upstream series, and the platform would be the only thing that was not at fault.
		{
			name:       "connection row could not be read",
			probeErr:   fmt.Errorf("%w: reading the %s connection failed", domain.ErrConnectionLoadFailed, platform),
			wantCalls:  0,
			wantReason: "the row never opened, so nothing was sent to the platform",
		},
		{
			name:       "credentials could not be decrypted",
			probeErr:   fmt.Errorf("%w: the %s credential did not decrypt", domain.ErrCredentialDecryptionFailed, platform),
			wantCalls:  0,
			wantReason: "decryption is local; the platform never saw a request",
		},
		{
			name: "connection is inactive",
			probeErr: fmt.Errorf("%w: %w: the %s connection is not active",
				domain.ErrConnectionNotUsable, domain.ErrConnectionInactive, platform),
			wantCalls:  0,
			wantReason: "refused on the row's own status, before a request was built",
		},
		{
			name: "credential blob is malformed",
			probeErr: fmt.Errorf("%w: %w: the %s credentials are not valid JSON",
				domain.ErrConnectionNotUsable, domain.ErrCredentialsUndecodable, platform),
			wantCalls:  0,
			wantReason: "the blob was never turned into a request",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recordingMetrics{}
			orch := NewOrchestrator(&fakeCampaignRepo{}, newFakeJobRepo(), map[model.Provider]PlatformDispatcher{
				platform: upstreamCapableDispatcher{err: tc.probeErr},
			})
			orch.SetMetrics(rec)

			err := orch.ProbeConnection(context.Background(), "p1", platform)
			if tc.probeErr != nil && err == nil {
				t.Fatal("ProbeConnection swallowed the dispatcher's verdict")
			}
			if tc.probeErr == nil && err != nil {
				t.Fatalf("ProbeConnection = %v, want nil", err)
			}

			got := rec.upstreamCalls()
			if len(got) != tc.wantCalls {
				t.Fatalf("recorded %d upstream calls, want %d: %s (%+v)", len(got), tc.wantCalls, tc.wantReason, got)
			}
			if len(got) == 1 && got[0].operation != opProbeConnection {
				t.Errorf("operation = %q, want %q", got[0].operation, opProbeConnection)
			}
		})
	}
}

// TestProbeLocalRefusalsCoverTheResolverVocabulary is the drift guard that makes
// probeReachedThePlatform's "record unless it is a known local refusal" default safe.
//
// The gate names the local outcomes instead of allow-listing the probe vocabulary, so anything it
// does not recognise is recorded as an upstream call. That is the right default — a real platform
// failure must never vanish from the series — but it only stays correct while the local set is
// complete. internal/dispatch/creds.go is where every dispatcher resolves a connection, and every
// failure it can return before a request exists carries one of its domain sentinels. This scans
// that file for those sentinels and requires each one to be classified: either listed in
// probeLocalRefusalSentinels, or named below as deliberately not a local refusal.
//
// Derived from source on both sides for the reason recordUpstreamOperations is: a hand-kept roster
// and a hand-kept gate move together only by luck. A sentinel added to the resolver later fails
// here loudly rather than quietly re-entering campaign_upstream_call_duration_seconds as a
// platform error the platform never caused.
func TestProbeLocalRefusalsCoverTheResolverVocabulary(t *testing.T) {
	// Sentinels the resolver names that are NOT local refusals of a probe, each with the reason
	// it is exempt. Anything not here and not in the gate is a failure.
	notALocalRefusal := map[string]string{
		// Provenance, not a failure: it reports that credentials came from the LF system row.
		// Probes never resolve through that fallback (they use resolveOwned), and it is not
		// returned as an error outcome in the first place.
		"ErrSystemConnectionOrigin": "a provenance marker, not a failure",
		// Never returned alone: noOwnConnection wraps it ALONGSIDE domain.ErrNotFound, which the
		// gate lists, so every error carrying it is already classified as a local refusal.
		"ErrConnectionAbsent": "always wrapped together with ErrNotFound, which the gate lists",
		// Never returned alone: monitorResolver's malformed-system-account defect (#709) wraps it
		// ALONGSIDE domain.ErrConnectionNotUsable, which the gate lists.
		"ErrProviderConfigInvalid": "always wrapped together with ErrConnectionNotUsable, which the gate lists",
		// The same branch's reason for a blank stored id, wrapped the same way.
		"ErrAccountNotSelected": "always wrapped together with ErrConnectionNotUsable, which the gate lists",
	}

	src, err := os.ReadFile(filepath.Join("..", "dispatch", "creds.go"))
	if err != nil {
		t.Fatalf("read the resolver source this gate tracks: %v", err)
	}
	gate, err := os.ReadFile("orchestrator.go")
	if err != nil {
		t.Fatalf("read orchestrator.go: %v", err)
	}

	sentinelRE := regexp.MustCompile(`domain\.(Err[A-Za-z0-9_]+)`)
	found := map[string]bool{}
	for _, m := range sentinelRE.FindAllStringSubmatch(string(src), -1) {
		found[m[1]] = true
	}
	// A scan that finds nothing would make this gate vacuous, which is the failure mode it exists
	// to prevent elsewhere.
	if len(found) == 0 {
		t.Fatal("found no domain sentinels in internal/dispatch/creds.go; this gate scanned the " +
			"wrong file or the resolver moved, and it is now asserting nothing")
	}

	// The gate's own list, read as source so this compares two things that are both derived.
	block := string(gate)
	start := strings.Index(block, "var probeLocalRefusalSentinels = []error{")
	if start < 0 {
		t.Fatal("probeLocalRefusalSentinels is no longer declared in orchestrator.go; the metrics " +
			"gate this test guards has moved or been rewritten")
	}
	end := strings.Index(block[start:], "}")
	if end < 0 {
		t.Fatal("probeLocalRefusalSentinels' declaration is unterminated")
	}
	listed := map[string]bool{}
	for _, m := range sentinelRE.FindAllStringSubmatch(block[start:start+end], -1) {
		listed[m[1]] = true
	}

	for name := range found {
		if listed[name] || notALocalRefusal[name] != "" {
			continue
		}
		t.Errorf("internal/dispatch/creds.go can return domain.%s, but probeReachedThePlatform "+
			"does not classify it: a probe that fails this way records an upstream call for a "+
			"platform it never contacted. Add it to probeLocalRefusalSentinels, or to this test's "+
			"notALocalRefusal map with the reason it is not one.", name)
	}
}

// TestPreSendProbeVerdictStillReachesTheCaller is the regression half: dropping the metric must
// not drop the verdict. The connection-test arm renders this error's own text to the operator,
// so a marker that also suppressed the error would turn a confirmed "no" into a silent "yes".
func TestPreSendProbeVerdictStillReachesTheCaller(t *testing.T) {
	const platform = model.ProviderMicrosoftAds
	preSend := fmt.Errorf("%w: %w: the %s connection names no ad account to verify",
		domain.ErrConnectionProbeFailed, domain.ErrConnectionProbeNotAttempted, platform)

	orch := NewOrchestrator(&fakeCampaignRepo{}, newFakeJobRepo(), map[model.Provider]PlatformDispatcher{
		platform: upstreamCapableDispatcher{err: preSend},
	})
	orch.SetMetrics(&recordingMetrics{})

	err := orch.ProbeConnection(context.Background(), "p1", platform)
	if !errors.Is(err, domain.ErrConnectionProbeFailed) {
		t.Fatalf("ProbeConnection = %v, want the dispatcher's confirmed verdict unchanged", err)
	}
	if err.Error() != preSend.Error() {
		t.Errorf("ProbeConnection error text = %q, want %q", err.Error(), preSend.Error())
	}
}

// terminalWriteFailsJobRepo lets the RUNNING status write succeed but fails every
// TERMINAL one, reproducing the database blip that leaves a row stuck at `running`
// while dispatch itself completed.
type terminalWriteFailsJobRepo struct {
	*fakeJobRepo
}

func (r *terminalWriteFailsJobRepo) UpdateJobStatus(ctx context.Context, id string, status model.JobStatus, result []byte, jobErr string) error {
	if status.Terminal() {
		return errors.New("terminal status write failed")
	}
	return r.fakeJobRepo.UpdateJobStatus(ctx, id, status, result, jobErr)
}

// TestTerminalTransitionNotRecordedWhenWriteFails pins the guard that keeps the
// stuck-job alert honest.
//
// campaign_job_transitions_total exists so a stuck job shows up as the GAP between
// the running count and the terminal count. When the finalizing write fails the row
// stays `running` in the database and is precisely the stuck job the alert hunts, so
// recording its terminal here would close the gap for exactly the rows the metric
// exists to expose -- the alert would go quiet at the moment it should fire.
func TestTerminalTransitionNotRecordedWhenWriteFails(t *testing.T) {
	jobs := &terminalWriteFailsJobRepo{fakeJobRepo: newFakeJobRepo()}
	rec := &recordingMetrics{}
	orch := NewOrchestrator(&fakeCampaignRepo{}, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds: okDispatcher{},
	})
	orch.SetMetrics(rec)

	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, err := orch.Start(context.Background(), brief, brief.Version,
		[]model.Provider{model.ProviderGoogleAds}, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// The job can never reach a terminal status (every terminal write fails), so wait
	// on the RUNNING transition instead and then let the finalize attempt land.
	deadline := time.Now().Add(2 * time.Second)
	for !rec.sawJobState(model.JobRunning) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !rec.sawJobState(model.JobRunning) {
		t.Fatal("the running transition was never recorded")
	}
	// Give the finalize path time to run and (wrongly) record, if the guard is absent.
	time.Sleep(200 * time.Millisecond)

	j, _ := jobs.GetJob(context.Background(), "", id)
	if j.Status.Terminal() {
		t.Fatalf("precondition failed: job reached terminal status %q despite the failing write", j.Status)
	}

	for _, s := range []model.JobStatus{model.JobSucceeded, model.JobFailed, model.JobPartial} {
		if rec.sawJobState(s) {
			t.Errorf("terminal transition %q was recorded even though the status write failed", s)
		}
	}
}

// panicOnRecordDispatchMetrics panics from RecordDispatch — the one call that runs
// AFTER dispatchPlatform has returned and its result has been stored.
type panicOnRecordDispatchMetrics struct{ recordingMetrics }

func (m *panicOnRecordDispatchMetrics) RecordDispatch(context.Context, model.Provider, string) {
	panic("metrics recorder exploded")
}

// TestPostDispatchRecordingPanicDoesNotRewriteSuccess pins that a panic raised after
// a successful dispatch cannot degrade that platform's result to a failure.
//
// The campaign really was created upstream. Reporting it as failed would invite a
// reconcile or retry that could DOUBLE-CREATE a paid campaign, so losing the metric
// is the strictly cheaper failure. This also keeps the recovery honest: the panic is
// still recovered, so it can never crash the process or cancel sibling platforms.
func TestPostDispatchRecordingPanicDoesNotRewriteSuccess(t *testing.T) {
	jobs := newFakeJobRepo()
	orch := NewOrchestrator(&fakeCampaignRepo{}, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderGoogleAds: okDispatcher{},
	})
	orch.SetMetrics(&panicOnRecordDispatchMetrics{})

	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, err := orch.Start(context.Background(), brief, brief.Version,
		[]model.Provider{model.ProviderGoogleAds}, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	j := waitForTerminal(t, jobs, id)

	var got []platformResult
	if uerr := json.Unmarshal(j.Result, &got); uerr != nil {
		t.Fatalf("unmarshal job result: %v", uerr)
	}
	if len(got) != 1 {
		t.Fatalf("got %d platform results, want 1: %+v", len(got), got)
	}
	if !got[0].OK {
		t.Errorf("a panic in the post-dispatch recording call rewrote a SUCCESS into %q", got[0].Error)
	}
	if j.Status != model.JobSucceeded {
		t.Errorf("job status = %q, want %q", j.Status, model.JobSucceeded)
	}
}

// TestTerminalizeRecordsOnlyOnSuccessfulWrite covers BOTH finalize paths -- the
// normal one and the marshal-failure one -- at the single point they share.
//
// The marshal-failure arm is unreachable through a normal dispatch (platformResult
// is all plain types, so json.Marshal cannot fail on it), which is exactly why it
// is exercised here directly: without this, that arm's guard could be reverted to
// unconditional recording and the whole suite would stay green.
func TestTerminalizeRecordsOnlyOnSuccessfulWrite(t *testing.T) {
	for _, tc := range []struct {
		name       string
		writeFails bool
		status     model.JobStatus
		wantRecord bool
	}{
		{"successful write records", false, model.JobSucceeded, true},
		{"failed write records nothing", true, model.JobSucceeded, false},
		{"marshal-failure path, write succeeds", false, model.JobFailed, true},
		{"marshal-failure path, write fails", true, model.JobFailed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recordingMetrics{}
			var jobs domain.JobRepository = newFakeJobRepo()
			if tc.writeFails {
				jobs = &terminalWriteFailsJobRepo{fakeJobRepo: newFakeJobRepo()}
			}
			orch := NewOrchestrator(&fakeCampaignRepo{}, jobs, nil)
			orch.SetMetrics(rec)
			if _, err := jobs.CreateJob(context.Background(), "b1"); err != nil {
				t.Fatalf("CreateJob: %v", err)
			}

			orch.terminalize(context.Background(), "job-b", tc.status, nil, "")

			if got := rec.sawJobState(tc.status); got != tc.wantRecord {
				t.Errorf("recorded transition %q = %v, want %v", tc.status, got, tc.wantRecord)
			}
		})
	}
}

// sweepingJobRepo reports a fixed number of rows recovered by FailStuckJobs, so a
// test can drive the sweeper's recording path without a database.
type sweepingJobRepo struct {
	*fakeJobRepo
	recovered int64
}

func (r *sweepingJobRepo) FailStuckJobs(context.Context, string) (int64, error) {
	return r.recovered, nil
}

// TestRecoverySweepClosesTheTransitionGap pins that the sweeper records a terminal
// transition for every row it recovers.
//
// The finalize path deliberately does NOT record a terminal whose status write
// failed, which leaves the running->terminal gap open for exactly the stuck rows.
// This is where that gap CLOSES. Without it the gap is permanent and a stuck-job
// alert keeps firing after the rows are already terminal in the database -- the
// mirror image of the bug the finalize guard fixes, and just as misleading.
func TestRecoverySweepClosesTheTransitionGap(t *testing.T) {
	for _, tc := range []struct {
		name      string
		recovered int64
		want      int
	}{
		{"nothing stuck records nothing", 0, 0},
		{"one recovered row", 1, 1},
		{"every recovered row is counted", 3, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jobs := &sweepingJobRepo{fakeJobRepo: newFakeJobRepo(), recovered: tc.recovered}
			rec := &recordingMetrics{}
			orch := NewOrchestrator(&fakeCampaignRepo{}, jobs, nil)
			orch.SetMetrics(rec)

			// Drive ONE pass directly: the ticker interval is minutes, so going through
			// StartRecoverySweeper would either sleep for minutes or assert nothing.
			orch.runRecoverySweep()

			if got := countJobStates(rec, model.JobFailed); got != tc.want {
				t.Errorf("sweep recorded %d terminal transitions for %d recovered rows, want %d",
					got, tc.recovered, tc.want)
			}
		})
	}
}

// countJobStates counts recorded transitions matching s.
func countJobStates(m *recordingMetrics, s model.JobStatus) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, got := range m.jobStates {
		if got == s {
			n++
		}
	}
	return n
}

// recordUpstreamOperations returns the operation tokens actually passed to
// o.recordUpstream in this package's non-test sources, resolving each argument
// identifier (opReadSettings, ...) to its declared string constant.
//
// Derived from source rather than hand-listed for the reason the cs#164 provenance
// guard was rewritten: a hand-maintained roster and a hand-maintained table move
// together only by luck, so the assertion detects edits to the table instead of
// changes to the thing the table tracks.
//
// It fails on an empty result rather than returning one: a broken scan would make the
// completeness gate silently vacuous, which is the exact failure mode being fixed.
func recordUpstreamOperations(t *testing.T) []string {
	t.Helper()

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}

	fset := token.NewFileSet()
	// Constant name -> declared value, so an identifier argument can be resolved to
	// the token that actually reaches the metrics recorder.
	consts := map[string]string{}
	var files []*ast.File
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, perr := parser.ParseFile(fset, name, nil, 0)
		if perr != nil {
			t.Fatalf("parse %s: %v", name, perr)
		}
		files = append(files, file)
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			for _, spec := range gen.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, ident := range vs.Names {
					if i >= len(vs.Values) {
						continue
					}
					lit, ok := vs.Values[i].(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						continue
					}
					v, uerr := strconv.Unquote(lit.Value)
					if uerr != nil {
						continue
					}
					consts[ident.Name] = v
				}
			}
		}
	}

	seen := map[string]bool{}
	var ops []string
	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			// recordLockedUpstream forwards its own operation parameter to recordUpstream; the
			// tokens are the ones ITS callers pass, which this scan collects below.
			if fn, ok := n.(*ast.FuncDecl); ok && fn.Name.Name == "recordLockedUpstream" {
				return false
			}
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || (sel.Sel.Name != "recordUpstream" && sel.Sel.Name != "recordLockedUpstream") {
				return true
			}
			// recordUpstream(ctx, platform, operation, start, err) and recordLockedUpstream(ctx,
			// platform, operation, start, lockWait, err) — operation is 3rd in both.
			if len(call.Args) < 3 {
				t.Fatalf("recordUpstream call with %d args: the operation argument position "+
					"this scan relies on has changed", len(call.Args))
			}
			ident, ok := call.Args[2].(*ast.Ident)
			if !ok {
				t.Fatalf("recordUpstream operation argument is not a plain identifier (%T); "+
					"this scan can no longer resolve the token", call.Args[2])
			}
			v, ok := consts[ident.Name]
			if !ok {
				t.Fatalf("recordUpstream is passed %s, which is not a string constant declared "+
					"in this package", ident.Name)
			}
			if !seen[v] {
				seen[v] = true
				ops = append(ops, v)
			}
			return true
		})
	}

	if len(ops) == 0 {
		t.Fatal("found no recordUpstream call sites in this package; the source scan is broken, " +
			"and an empty roster would make the completeness gate vacuous")
	}
	sort.Strings(ops)
	return ops
}

// lockingKeywordDispatcher stands in for a dispatcher whose keyword-targeting writes wait on this
// service's own write lock: it reports wait as lock wait (and spends it), then answers err.
type lockingKeywordDispatcher struct {
	upstreamCapableDispatcher
	wait time.Duration
}

func (d lockingKeywordDispatcher) lockThen(ctx context.Context) error {
	time.Sleep(d.wait)
	domain.RecordLockWait(ctx, d.wait)
	return d.err
}

func (d lockingKeywordDispatcher) RemoveKeywordTargeting(ctx context.Context, p string, pl model.Provider, c *model.Campaign, removals []model.KeywordTargetingRemoval, rev string) ([]model.KeywordTargetingOutcome, error) {
	if err := d.lockThen(ctx); err != nil {
		return nil, err
	}
	return upstreamCapableDispatcher{}.RemoveKeywordTargeting(ctx, p, pl, c, removals, rev)
}

func (d lockingKeywordDispatcher) AddKeywordTargeting(ctx context.Context, p string, pl model.Provider, c *model.Campaign, keywords []string) ([]model.KeywordTargetingOutcome, error) {
	if err := d.lockThen(ctx); err != nil {
		return nil, err
	}
	return upstreamCapableDispatcher{}.AddKeywordTargeting(ctx, p, pl, c, keywords)
}

func (d lockingKeywordDispatcher) AddNegativeKeywords(ctx context.Context, p string, pl model.Provider, c *model.Campaign, keywords []model.NegativeKeyword, rev string) ([]model.NegativeKeywordOutcome, error) {
	if err := d.lockThen(ctx); err != nil {
		return nil, err
	}
	return upstreamCapableDispatcher{}.AddNegativeKeywords(ctx, p, pl, c, keywords, rev)
}

// A refusal at this service's own keyword-targeting write lock — a timeout or an unavailable lock
// — made no platform call, so it records NO upstream call; a write that waited for the lock and
// then reached the platform records the call WITHOUT the wait. A stale revision is still recorded:
// its fresh read was a platform call.
func TestKeywordTargetingLockIsNotUpstream(t *testing.T) {
	const platform = model.ProviderRedditAds
	campaign := &model.Campaign{PlatformCampaignID: "pc-1", CampaignName: "n"}
	calls := map[string]func(context.Context, *Orchestrator) error{
		opRemoveKeywordTargeting: func(ctx context.Context, o *Orchestrator) error {
			_, err := o.RemoveKeywordTargeting(ctx, "p1", platform, campaign, []model.KeywordTargetingRemoval{{Keyword: "k"}}, "rev")
			return err
		},
		opNegativeKeywords: func(ctx context.Context, o *Orchestrator) error {
			_, err := o.AddNegativeKeywords(ctx, "p1", platform, campaign, []model.NegativeKeyword{{Text: "free", MatchType: "Broad"}}, "rev")
			return err
		},
		opAddKeywordTargeting: func(ctx context.Context, o *Orchestrator) error {
			_, err := o.AddKeywordTargeting(ctx, "p1", platform, campaign, []string{"kubernetes"})
			return err
		},
	}
	run := func(t *testing.T, d PlatformDispatcher, call func(context.Context, *Orchestrator) error) ([]upstreamRecord, error) {
		t.Helper()
		rec := &recordingMetrics{}
		orch := NewOrchestrator(&fakeCampaignRepo{}, newFakeJobRepo(), map[model.Provider]PlatformDispatcher{platform: d})
		orch.SetMetrics(rec)
		err := call(context.Background(), orch)
		return rec.upstreamCalls(), err
	}
	for op, call := range calls {
		for _, refusal := range []error{
			fmt.Errorf("x: %w", domain.ErrKeywordTargetingWriteInProgress),
			fmt.Errorf("x: %w: db down", domain.ErrKeywordTargetingLockUnavailable),
		} {
			got, err := run(t, lockingKeywordDispatcher{upstreamCapableDispatcher: upstreamCapableDispatcher{err: refusal}}, call)
			if !errors.Is(err, refusal) {
				t.Fatalf("%s: err = %v, want the lock refusal", op, err)
			}
			if len(got) != 0 {
				t.Errorf("%s: a lock refusal (%v) recorded %+v; it made no platform call", op, refusal, got)
			}
		}

		got, err := run(t, lockingKeywordDispatcher{upstreamCapableDispatcher: upstreamCapableDispatcher{err: domain.ErrKeywordTargetingChanged}}, call)
		if !errors.Is(err, domain.ErrKeywordTargetingChanged) || len(got) != 1 || got[0].outcome != callOutcomeError {
			t.Errorf("%s: a stale revision must still be recorded as an upstream error: %v, %+v", op, err, got)
		}

		const wait = 200 * time.Millisecond
		got, err = run(t, lockingKeywordDispatcher{wait: wait}, call)
		if err != nil || len(got) != 1 || got[0].operation != op || got[0].outcome != callOutcomeOK {
			t.Fatalf("%s: a write that waited then succeeded: %v, %+v", op, err, got)
		}
		if got[0].seconds < 0 || got[0].seconds >= (wait/2).Seconds() {
			t.Errorf("%s: recorded %.3fs; the %s lock wait must not count as platform latency", op, got[0].seconds, wait)
		}
	}
}

// An upload refused before any request reached the platform -- an invalid image, or a connection LFX cannot use -- is
// not a platform call, so it must not feed the upload failure count an operator reads for a portal refusing uploads.
func TestUploadImageRefusedBeforeThePlatformIsNotRecorded(t *testing.T) {
	for _, refusal := range []error{domain.ErrInvalidImage, domain.ErrPlatformNeverSent, domain.ErrConnectionLoadFailed, domain.ErrNotFound, domain.ErrConnectionNotUsable, domain.ErrCredentialDecryptionFailed} {
		t.Run(refusal.Error(), func(t *testing.T) {
			rec := &recordingMetrics{}
			orch := NewOrchestrator(&fakeCampaignRepo{}, newFakeJobRepo(), map[model.Provider]PlatformDispatcher{
				model.ProviderHubSpot: upstreamCapableDispatcher{err: fmt.Errorf("wrapped: %w", refusal)},
			})
			orch.SetMetrics(rec)

			if _, err := orch.UploadImage(context.Background(), "p1", model.ProviderHubSpot, model.ImageUpload{ContentType: "image/png", Bytes: []byte{1}}); !errors.Is(err, refusal) {
				t.Fatalf("err = %v, want %v surfaced", err, refusal)
			}
			if got := rec.upstreamCalls(); len(got) != 0 {
				t.Errorf("recorded %d upstream calls for a refusal that never reached the platform: %+v", len(got), got)
			}
		})
	}
}
