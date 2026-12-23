// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"log/slog"
	"time"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service/rules"
)

// redditAdsAccountDiscovery is the account-discovery descriptor for Reddit Ads.
//
// Despite its name it names the "account monitor" operation: it was added for the monitor
// endpoint, the first Reddit surface to route through classifyDiscoveryError, before Reddit had
// account discovery. list-reddit-ads-accounts (LFXV2-2665) uses connection.go's
// redditAdsListDiscovery instead.
var redditAdsAccountDiscovery = accountDiscovery{
	provider:        model.ProviderRedditAds,
	displayName:     "reddit ads",
	notUsableRemedy: "check that it is active and that the stored credential is valid json with client_id, client_secret and refresh_token set",
	operation:       "account monitor",
}

// googleAdsMonitorDiscovery/linkedInAdsMonitorDiscovery/metaAdsMonitorDiscovery are this
// endpoint's own descriptors, distinct from connection.go's googleAdsAccountDiscovery /
// linkedInAdsAccountDiscovery / metaAdsAccountDiscovery, which the `/…/accounts` picker uses
// with operation left empty (so accountDiscovery.label() defaults to "account discovery" —
// correct for that route). Reusing those same vars here left operation empty for this route
// too, so a monitor failure was reported as "account discovery could not be completed" instead
// of naming the operation actually attempted — the gap redditAdsAccountDiscovery above already
// closed for Reddit. remedy text is copied verbatim from each provider's *AccountDiscovery var.
var googleAdsMonitorDiscovery = accountDiscovery{
	provider:    model.ProviderGoogleAds,
	displayName: "google ads",
	notUsableRemedy: "check that it is active, that the stored credential is valid json with " +
		"every field set, and that login_customer_id is digits only",
	operation: "account monitor",
}

var linkedInAdsMonitorDiscovery = accountDiscovery{
	provider:    model.ProviderLinkedInAds,
	displayName: "linkedin ads",
	notUsableRemedy: "check that it is active and that the stored credential is valid json " +
		"with access_token set",
	operation: "account monitor",
}

var metaAdsMonitorDiscovery = accountDiscovery{
	provider:    model.ProviderMetaAds,
	displayName: "meta ads",
	notUsableRemedy: "check that it is active and that the stored credential is valid json " +
		"with access_token set",
	operation: "account monitor",
}

// microsoftAdsMonitorDiscovery is this endpoint's own descriptor, for the same reason as the
// three above; remedy text copied verbatim from microsoftAdsAccountDiscovery.
var microsoftAdsMonitorDiscovery = accountDiscovery{
	provider:    model.ProviderMicrosoftAds,
	displayName: "microsoft ads",
	notUsableRemedy: "check that it is active and that the stored credential is valid json " +
		"with client_id, client_secret, developer_token and refresh_token set",
	operation: "account monitor",
}

// twitterAdsMonitorDiscovery is this endpoint's own descriptor, for the same reason as the four
// above; remedy text copied verbatim from twitterAdsAccountDiscovery (X's OAuth 1.0a four-tuple).
var twitterAdsMonitorDiscovery = accountDiscovery{
	provider:    model.ProviderTwitterAds,
	displayName: "x/twitter ads",
	notUsableRemedy: "check that it is active and that the stored credential is valid json " +
		"with consumer_key, consumer_secret, access_token and access_token_secret set",
	operation: "account monitor",
}

// validateMonitorDays enforces the 7..90 range the design layer also constrains with
// Minimum/Maximum. Enforced here too for the same reason resolveInsightsWindow re-checks its
// own enum: a runtime rejection with no matching design constraint (or the reverse) is the
// drift this repo's rules exist to prevent, and a non-HTTP caller does not go through Goa's
// generated validation at all.
func validateMonitorDays(days int) error {
	if days < domain.MonitorDaysMin || days > domain.MonitorDaysMax {
		return &conn.BadRequestError{Code: "400", Message: domain.ErrMonitorDaysInvalid.Error()}
	}
	return nil
}

// monitorTotals sums the per-campaign rows. Every platform's project-scoped totals are this sum —
// see model.AccountMonitorTotals' own doc comment — so the figures that response reports
// describe exactly the campaigns array returned alongside them. The account-wide read replaces
// the delivery figures with the account's own (buildAccountMonitor, #784).
//
// Conversions is the one field that can come back absent: see the type's own doc comment.
//
// A row is never specially excluded from the sum: a metrics-fetch-failed row contributes its
// zero-value numeric fields, which is a no-op, since there is no correct non-zero contribution
// to substitute — or, on Google Ads, whose client sums any repeated GAQL rows for a campaign,
// the partial delivery the rows that did parse contributed, which understates it; a row whose
// budget alone was unparseable — on any platform that reports a budget, not only Google Ads —
// contributes its genuinely non-zero spend/impressions/clicks, which is correct because only its
// budget field, not summed here, was untrusted. LinkedIn is another case that contributes a
// wrong figure: a row whose costInLocalCurrency was unreadable carries Spend=0 with real
// impressions/clicks, so the spend sum understates it — which is exactly what
// UnmeasuredCampaigns exists to flag below.
//
// What the sum cannot say by itself is that some of it was not measured: UnmeasuredCampaigns
// counts the FetchFailed rows so the response does (#218). It counts every FetchFailed row,
// the budget-only ones included, which makes it an upper bound on the rows missing from the
// sum — see model.AccountMonitorTotals.UnmeasuredCampaigns. PacingUnknown alone is deliberately
// not counted: it is about pacing inputs, which nothing here sums.
func monitorTotals(rows []model.AccountCampaignMetrics) *model.AccountMonitorTotals {
	t := &model.AccountMonitorTotals{CampaignCount: len(rows)}
	var conversions, value float64
	var measured, valued bool
	for _, r := range rows {
		t.Spend += r.Spend
		t.Impressions += r.Impressions
		t.Clicks += r.Clicks
		if r.FetchFailed {
			t.UnmeasuredCampaigns++
		}
		if r.Conversions != nil {
			conversions += *r.Conversions
			measured = true
		}
		if r.ConversionValue != nil {
			value += *r.ConversionValue
			valued = true
		}
	}
	// Conversion value (#818) follows the same rule: absent when no row reported one.
	if valued {
		t.ConversionValue = &value
	}
	// Absent, not zero, when nothing in the sum measured conversions — a total of 0 across
	// rows that all report "unmeasured" is a claim none of them made. Reddit is the case that
	// forces it: every Reddit row carries nil since linuxfoundation/lfx-self-serve#3020.
	if measured {
		t.Conversions = &conversions
	}
	return t
}

// toConnAccountMonitorCampaign converts one rule-engine output row to the generated response
// type. campaign_url is Google Ads only and left nil for every other platform, per
// AccountMonitorCampaign's design-layer doc comment.
func toConnAccountMonitorCampaign(row model.AccountMonitorRow) *conn.AccountMonitorCampaign {
	m := row.Metrics
	c := &conn.AccountMonitorCampaign{
		PlatformCampaignID: m.PlatformCampaignID,
		Name:               m.Name,
		Status:             m.Status,
		Spend:              m.Spend,
		Impressions:        m.Impressions,
		Clicks:             m.Clicks,
		Ctr:                m.Ctr,
		Conversions:        m.Conversions,
		BudgetDay:          m.BudgetDay,
		TotalBudget:        m.TotalBudget,
		StartDate:          m.StartDate,
		EndDate:            m.EndDate,
		PacingUnknown:      m.PacingUnknown,
		IsSearchChannel:    m.IsSearchChannel,
		FetchFailed:        m.FetchFailed,
		PacingPct:          row.PacingPct,
		PacingLabel:        string(row.PacingLabel),
	}
	// LinkedIn only, and absent rather than 0 when not read (#819, #820): a nil count is "not
	// read", which a renderer must not show as zero.
	if m.CreativeCount != nil {
		n := *m.CreativeCount
		c.CreativeCount = &n
	}
	c.CreativeReview = toConnLinkedInCreativeReview(m.CreativeReview)
	if m.Leads != nil {
		n := *m.Leads
		c.Leads = &n
	}
	if m.LeadFormOpens != nil {
		n := *m.LeadFormOpens
		c.LeadFormOpens = &n
	}
	if !m.Engagement.IsZero() {
		e := m.Engagement
		c.Engagement = &conn.LinkedinEngagement{
			VideoViews:                       copyInt64(e.VideoViews),
			VideoCompletions:                 copyInt64(e.VideoCompletions),
			LandingPageClicks:                copyInt64(e.LandingPageClicks),
			TotalEngagements:                 copyInt64(e.TotalEngagements),
			DocumentFirstQuartileCompletions: copyInt64(e.DocumentFirstQuartileCompletions),
			DocumentCompletions:              copyInt64(e.DocumentCompletions),
			Reach:                            copyInt64(e.Reach),
			Frequency:                        copyFloat64(e.Frequency),
			MemberFollows:                    copyInt64(e.MemberFollows),
			MemberProfileClicks:              copyInt64(e.MemberProfileClicks),
		}
	}
	// Reddit only, absent rather than 0 when not read (#858).
	if m.AdsRejected != nil {
		n := *m.AdsRejected
		c.AdsRejected = &n
	}
	if m.AdsPendingReview != nil {
		n := *m.AdsPendingReview
		c.AdsPendingReview = &n
	}
	if len(m.AdRejectionReasons) > 0 {
		c.AdRejectionReasons = append([]string(nil), m.AdRejectionReasons...)
	}
	// Meta only (Meta brief E4), absent rather than 0 when not read.
	if m.AdsWithIssues != nil {
		n := *m.AdsWithIssues
		c.AdsWithIssues = &n
	}
	if len(m.AdIssueSummaries) > 0 {
		c.AdIssueSummaries = append([]string(nil), m.AdIssueSummaries...)
	}
	if m.EffectiveStatus != "" {
		es := m.EffectiveStatus
		c.EffectiveStatus = &es
	}
	// #814/#817/#818: Google Ads only, each absent when not read.
	c.ConversionValue = copyFloatPtr(m.ConversionValue)
	c.SearchImpressionShare = copyFloatPtr(m.SearchImpressionShare)
	c.SearchBudgetLostImpressionShare = copyFloatPtr(m.SearchBudgetLostImpressionShare)
	c.SearchRankLostImpressionShare = copyFloatPtr(m.SearchRankLostImpressionShare)
	if m.PrimaryStatus != "" {
		ps := m.PrimaryStatus
		c.PrimaryStatus = &ps
	}
	if len(m.PrimaryStatusReasons) > 0 {
		c.PrimaryStatusReasons = append([]string(nil), m.PrimaryStatusReasons...)
	}
	if m.CampaignURL != "" {
		url := m.CampaignURL
		c.CampaignURL = &url
	}
	if m.RecordedProjectID != "" {
		owner := m.RecordedProjectID
		c.RecordedProjectID = &owner
	}
	return c
}

// toConnAccountMonitorActionItems converts the rule engine's findings to the generated
// response type. CampaignID/CampaignName are pointers on the generated type because the
// design declares them Optional (an account-wide item, per model.AccountMonitorActionItem's
// own doc comment, carries neither) — an empty domain string is converted to a nil pointer
// rather than an empty-string pointer, so a renderer's presence check behaves the same way
// for "no campaign" as it does for every other optional field on this response.
func toConnAccountMonitorActionItems(items []model.AccountMonitorActionItem) []*conn.AccountMonitorActionItem {
	out := make([]*conn.AccountMonitorActionItem, 0, len(items))
	for _, it := range items {
		ci := &conn.AccountMonitorActionItem{
			Priority: string(it.Priority),
			Issue:    it.Issue,
			Action:   it.Action,
		}
		if it.CampaignID != "" {
			id := it.CampaignID
			ci.CampaignID = &id
		}
		if it.EmailID != "" {
			id := it.EmailID
			ci.EmailID = &id
		}
		if it.CampaignName != "" {
			name := it.CampaignName
			ci.CampaignName = &name
		}
		out = append(out, ci)
	}
	return out
}

// copyFloatPtr is a copy of *v, or nil when v is nil, so the response never aliases the domain row.
func copyFloatPtr(v *float64) *float64 {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

// toConnAccountMonitorTotals converts the domain totals to the generated response type.
func toConnAccountMonitorTotals(t *model.AccountMonitorTotals) *conn.AccountMonitorTotals {
	return &conn.AccountMonitorTotals{
		Spend:               t.Spend,
		Impressions:         t.Impressions,
		Clicks:              t.Clicks,
		Conversions:         t.Conversions,
		ConversionValue:     t.ConversionValue,
		CampaignCount:       t.CampaignCount,
		UnmeasuredCampaigns: t.UnmeasuredCampaigns,
	}
}

// monitorScopeConflictPlatforms are the monitor methods that declare a 409 for a campaign-scope
// conflict: the shared-tenancy platforms whose dispatchers implement AccountMonitorScoper. Only
// they may receive the scope arms in classifyMonitorError; a method that declares no 409 could not
// encode one.
var monitorScopeConflictPlatforms = map[model.Provider]bool{
	model.ProviderGoogleAds:   true,
	model.ProviderLinkedInAds: true,
	model.ProviderMetaAds:     true,
	model.ProviderRedditAds:   true,
	model.ProviderTwitterAds:  true,
}

// classifyMonitorError is classifyDiscoveryError plus the campaign-scope refusals of a
// project-scoped monitor (lfx-self-serve-ops#897): the project's campaigns could not all be proven
// to belong to the monitored account, so the read fails closed rather than reporting part of them
// as the whole. Arm order and wording follow classifyInsightsErrorFor, which answers the same
// refusals on the insight reads; every other error is delegated unchanged.
//
// Every 409 here carries its reason: X's monitor declares AccountMonitorConflictError and the
// other three AccountMonitorScopeConflictError, both of which require one. Neither is the shared
// ConflictError, whose published example is a connection collision no monitor returns. The
// account ids stay in the log.
func (s *ConnectionService) classifyMonitorError(ctx context.Context, projectID string, platform model.Provider, d accountDiscovery, err error) error {
	if !monitorScopeConflictPlatforms[platform] {
		return s.classifyDiscoveryError(ctx, projectID, d, err)
	}
	var reason, message string
	switch {
	case errors.Is(err, domain.ErrCampaignProvenanceMixed):
		// Before the two arms it is always joined with, so both remedies are named.
		reason = "campaign_account_mismatch"
		message = "some of this project's campaigns were created under a different ad account than the one being monitored, and others do not record which ad account they were created under — re-dispatch the unrecorded campaigns onto this account, and re-dispatch or reconcile the others onto it (or monitor the account that owns them), to monitor this account"
	case errors.Is(err, domain.ErrCampaignProvenanceUnknown):
		// Before the mismatch arm it is joined with: only re-dispatch repairs an unrecorded row.
		reason = "campaign_account_mismatch"
		message = "some of this project's campaigns do not record which ad account they were created under, so they cannot be read safely — re-dispatch those campaigns onto the connected account to monitor this account"
	case errors.Is(err, ErrCampaignAccountMismatch):
		reason = "campaign_account_mismatch"
		message = "some of this project's campaigns were created under a different ad account than the one being monitored — monitor the account that owns them, or re-dispatch or reconcile those campaigns onto this one, to monitor this account"
	case errors.Is(err, domain.ErrAudienceScopeInvalid):
		reason = "campaign_scope_invalid"
		message = "a campaign recorded for this project has an id the platform cannot read — re-dispatch it to monitor this account"
	default:
		return s.classifyDiscoveryError(ctx, projectID, d, err)
	}
	slog.WarnContext(ctx, "account monitor blocked: the project's campaign scope does not fit the monitored account",
		"project_id", projectID, "platform", string(platform), "reason", reason, "error", safeErrSummary(err))
	if platform == model.ProviderTwitterAds {
		return &conn.AccountMonitorConflictError{Code: "409", Reason: reason, Message: message}
	}
	return &conn.AccountMonitorScopeConflictError{Code: "409", Reason: reason, Message: message}
}

// monitorAccount is the shared body of the four live-read monitor-*-ads-account handlers: validate,
// fetch, evaluate, total, and assemble the response. evaluate is the one thing that cannot be
// shared uniformly, so each caller passes its own platform's Evaluate*Monitor. Google's
// EvaluateGoogleMonitor takes `days` but no `now` (expected spend is budget_day*days, with no
// flight-date dependency). LinkedIn's and Reddit's take a `now`, which their callers close over.
// Meta's EvaluateMetaMonitor takes no clock: each row carries the exact Insights window the read
// used (MetricsWindowStart/End), so its pacing never consults a clock of its own. Google's and
// Microsoft's also take the read's currency, which sizes their money thresholds (#454).
func (s *ConnectionService) monitorAccount(
	ctx context.Context,
	projectID, accountID string,
	days int,
	accountWide bool,
	platform model.Provider,
	discovery accountDiscovery,
	evaluate func(read *model.AccountMonitorRead) ([]model.AccountMonitorRow, []model.AccountMonitorActionItem),
) (*conn.AccountMonitor, error) {
	if err := rejectSystemScope(projectID); err != nil {
		return nil, err
	}
	if err := validateMonitorDays(days); err != nil {
		return nil, err
	}
	_, _, orch, err := s.resolveBackendWithOrch(discovery.label())
	if err != nil {
		return nil, err
	}
	readFn := orch.ReadAccountCampaignMetrics
	if accountWide {
		readFn = orch.ReadAccountCampaignMetricsAccountWide
	}
	read, merr := readFn(ctx, projectID, platform, accountID, days)
	if merr != nil {
		return nil, s.classifyMonitorError(ctx, projectID, platform, discovery, merr)
	}

	rows, actionItems := evaluate(read)
	reportUnmeasuredRows(ctx, orch.dispatchMetrics(), projectID, platform, rows)
	return buildAccountMonitor(accountID, days, rows, actionItems, read.Currency, read.AccountTotals), nil
}

// monitorFailureClassOrder is every model.MonitorFailureClass, in the order the summary log
// lists them and the metric is recorded — fixed, so the log line has the same shape every time.
var monitorFailureClassOrder = []model.MonitorFailureClass{
	model.MonitorFailureAuth,
	model.MonitorFailureThrottle,
	model.MonitorFailureUpstream5xx,
	model.MonitorFailureDecode,
	model.MonitorFailureNoReport,
	model.MonitorFailureOther,
	model.MonitorFailureUnknown,
}

// reportUnmeasuredRows is the operational signal for the FetchFailed rows of one monitor
// response (#220). The platform clients mark a failed row and drop the error — propagating it
// would fail every other row with it — so without this nothing distinguished a revoked token
// from a 429 burst from an upstream schema change when a response came back all fetch_failed.
//
// Per request, not per row: ONE Warn listing per-class counts, and one counter Add per class
// present. A per-row log would be N lines for one broken token. The rows counted are the ones
// returned (after the rule engine's filtering), the same rows totals.unmeasured_campaigns
// counts, so the log, the metric and the response agree.
//
// Only bounded values are logged: the project id (the account monitor's existing log key —
// the account id is not logged, matching the report-backed monitor's logs and the clients'
// own redaction of it from errors), the platform, and integer counts per closed-set class. No
// upstream error text, which can carry ids and response fragments.
//
// The Warn is skipped when every failed row is no_report: a report-backed account with no
// finished report yet is the expected first read, not a fault. The metric still counts them.
func reportUnmeasuredRows(ctx context.Context, m DispatchMetrics, projectID string, platform model.Provider, rows []model.AccountMonitorRow) {
	counts := make(map[model.MonitorFailureClass]int, len(monitorFailureClassOrder))
	total := 0
	for _, r := range rows {
		if !r.Metrics.FetchFailed {
			continue
		}
		counts[model.NormalizeMonitorFailureClass(r.Metrics.FailureClass)]++
		total++
	}
	if total == 0 {
		return
	}
	byClass := make([]any, 0, len(monitorFailureClassOrder))
	for _, c := range monitorFailureClassOrder {
		if counts[c] > 0 {
			m.RecordMonitorUnmeasuredRows(ctx, platform, string(c), counts[c])
		}
		byClass = append(byClass, slog.Int(string(c), counts[c]))
	}
	if counts[model.MonitorFailureNoReport] == total {
		return
	}
	slog.WarnContext(ctx, "account monitor: some campaigns could not be measured; totals may understate the account",
		"project_id", projectID,
		"platform", string(platform),
		"campaign_count", len(rows),
		"unmeasured_campaigns", total,
		slog.Group("unmeasured_by_class", byClass...),
	)
}

// buildAccountMonitor assembles the response from the rule engine's output. Shared by the live
// read (monitorAccount) and the report-backed one (monitorReportedAccount) so the totals rule has
// one implementation whichever way the rows were read: the sum of exactly the rows returned, except
// on the account-wide read.
//
// account is the account-wide read's whole delivery (#784), nil on every other read. When it is
// set, spend, impressions, clicks, conversions and unmeasured_campaigns are the account's, covering
// campaigns the enabled-only list (#751) leaves out, so the KPI strip matches the platform's own UI
// for the window; campaign_count stays the number of campaigns returned. The rule engine and its
// action items still see only the listed rows.
//
// currency is the account's ISO 4217 code as the read reported it; anything that is not one
// (including "") leaves the field absent rather than published.
func buildAccountMonitor(accountID string, days int, rows []model.AccountMonitorRow, actionItems []model.AccountMonitorActionItem, currency string, account *model.AccountDeliveryTotals) *conn.AccountMonitor {
	// Sum the post-rule-engine rows (rows), not the raw dispatcher read (metricsRows):
	// EvaluateGoogleMonitor drops the operator's scratch campaigns before returning, and the
	// totals must describe the campaigns array actually returned in this same response rather
	// than a superset the caller never sees.
	filteredMetrics := make([]model.AccountCampaignMetrics, len(rows))
	for i, r := range rows {
		filteredMetrics[i] = r.Metrics
	}
	totals := monitorTotals(filteredMetrics)
	if account != nil {
		totals.Spend = account.Spend
		totals.Impressions = account.Impressions
		totals.Clicks = account.Clicks
		totals.Conversions = nil
		if account.Conversions != nil {
			c := *account.Conversions
			totals.Conversions = &c
		}
		// The account's own figure replaces the rows' sum, absent when the account read has none
		// (every platform but Google Ads today, #818): never the listed rows' partial sum.
		totals.ConversionValue = copyFloatPtr(account.ConversionValue)
		totals.UnmeasuredCampaigns = account.Unmeasured
	}

	connCampaigns := make([]*conn.AccountMonitorCampaign, 0, len(rows))
	for _, r := range rows {
		connCampaigns = append(connCampaigns, toConnAccountMonitorCampaign(r))
	}

	out := &conn.AccountMonitor{
		AccountID:   accountID,
		Days:        days,
		Campaigns:   connCampaigns,
		ActionItems: toConnAccountMonitorActionItems(actionItems),
		Totals:      toConnAccountMonitorTotals(totals),
	}
	if c := model.NormalizeCurrencyCode(currency); c != "" {
		out.Currency = &c
	}
	return out
}

// monitorReportedAccount is monitorAccount for a platform whose metrics come from a saved
// asynchronous report (Orchestrator.ReadReportedAccountCampaigns) rather than a live read. The
// guards, error classification, rule evaluation and totals are the same; what differs is that
// the response also says how old the metrics are and whether newer ones are building.
func (s *ConnectionService) monitorReportedAccount(
	ctx context.Context,
	projectID, accountID string,
	days int,
	accountWide bool,
	platform model.Provider,
	discovery accountDiscovery,
	evaluate func(read *model.ReportedAccountRead) ([]model.AccountMonitorRow, []model.AccountMonitorActionItem),
) (*conn.AccountMonitor, error) {
	if err := rejectSystemScope(projectID); err != nil {
		return nil, err
	}
	if err := validateMonitorDays(days); err != nil {
		return nil, err
	}
	_, _, orch, err := s.resolveBackendWithOrch(discovery.label())
	if err != nil {
		return nil, err
	}
	readFn := orch.ReadReportedAccountCampaigns
	if accountWide {
		readFn = orch.ReadReportedAccountCampaignsAccountWide
	}
	read, rerr := readFn(ctx, projectID, platform, accountID, days)
	if rerr != nil {
		return nil, s.classifyMonitorError(ctx, projectID, platform, discovery, rerr)
	}
	rows, actionItems := evaluate(read)
	reportUnmeasuredRows(ctx, orch.dispatchMetrics(), projectID, platform, rows)
	out := buildAccountMonitor(accountID, days, rows, actionItems, read.Currency, read.AccountTotals)
	if read.MetricsAsOf != nil {
		asOf := read.MetricsAsOf.UTC().Format(time.RFC3339)
		out.MetricsAsOf = &asOf
	}
	// The days the metrics actually cover, from the saved report's own window — not re-derived
	// from `days`, which is the request and can differ (X drops a day from a 90-day window that
	// crosses a DST fall-back). Both or neither: a half-known window states nothing.
	if read.MetricsWindowStart != nil && read.MetricsWindowEnd != nil {
		ws := read.MetricsWindowStart.UTC().Format(time.DateOnly)
		we := read.MetricsWindowEnd.UTC().Format(time.DateOnly)
		out.MetricsWindowStart, out.MetricsWindowEnd = &ws, &we
	}
	// Always set for a report-backed platform, false included: the field's absence is how the
	// live-read platforms say "not applicable", so leaving it off here would read the same way.
	pending := read.MetricsPending
	out.MetricsPending = &pending
	return out, nil
}

// MonitorGoogleAdsAccount reads this project's own campaigns on a Google Ads account, live from
// the platform, with pacing and action items derived by the ported rule engine. The customer is
// shared across foundations, so the read is scoped to the campaigns this service recorded for the
// project (Orchestrator.ReadAccountCampaignMetrics).
//
// account_id is optional (#591). Omitted, it is the customer the project's recorded campaigns were
// created under (Orchestrator.DefaultMonitorAccount), which is the only way a project with no
// connection of its own — monitored on the LF system account — can name it. A project with no
// campaigns recorded on Google Ads gets an empty monitor with an empty account_id, without any
// upstream call, as it would naming any customer.
func (s *ConnectionService) MonitorGoogleAdsAccount(ctx context.Context, p *conn.MonitorGoogleAdsAccountPayload) (*conn.AccountMonitor, error) {
	accountWide, err := s.admitAccountWideMonitor(p.Scope)
	if err != nil {
		return nil, err
	}
	accountID := ""
	if p.AccountID != nil {
		accountID = *p.AccountID
	} else {
		// The same refusals monitorAccount runs first, so a system-scope project or an
		// out-of-range days gets its 400 before the project's campaigns are read.
		if err := rejectSystemScope(p.ProjectID); err != nil {
			return nil, err
		}
		if err := validateMonitorDays(p.Days); err != nil {
			return nil, err
		}
		_, _, orch, err := s.resolveBackendWithOrch(googleAdsMonitorDiscovery.label())
		if err != nil {
			return nil, err
		}
		accountID, err = orch.DefaultMonitorAccount(ctx, p.ProjectID, model.ProviderGoogleAds)
		if err != nil {
			return nil, s.classifyMonitorError(ctx, p.ProjectID, model.ProviderGoogleAds, googleAdsMonitorDiscovery, err)
		}
		if accountID == "" {
			return buildAccountMonitor("", p.Days, nil, nil, "", nil), nil
		}
	}
	now := time.Now()
	return s.monitorAccount(ctx, p.ProjectID, accountID, p.Days, accountWide, model.ProviderGoogleAds, googleAdsMonitorDiscovery,
		func(read *model.AccountMonitorRead) ([]model.AccountMonitorRow, []model.AccountMonitorActionItem) {
			// Pace over the window the read queried (#789): its last day rebuilds that exact
			// window, so a read crossing UTC midnight paces the days it read. Both Google reads
			// report it; the clock is only a fallback.
			at := now
			if read.Window != nil {
				at = read.Window.End
			}
			return rules.EvaluateGoogleMonitor(read.Rows, p.Days, at, read.Currency)
		})
}

// MonitorLinkedinAdsAccount reads this project's own campaigns on a LinkedIn Ads account, live from
// the platform, with pacing and action items derived by the ported rule engine. Since #581 the LF
// system row serves several foundations' LinkedIn accounts (its default and its grants), so the
// read is scoped to the campaigns this service recorded for the project, exactly as Google Ads'
// is (Orchestrator.ReadAccountCampaignMetrics).
//
// account_id is optional, as on Google Ads (#591): omitted, it is the account the project's
// recorded campaigns were created under (Orchestrator.DefaultMonitorAccount), which is how a
// project creating through the system row names the default or granted account they live in.
func (s *ConnectionService) MonitorLinkedinAdsAccount(ctx context.Context, p *conn.MonitorLinkedinAdsAccountPayload) (*conn.AccountMonitor, error) {
	accountWide, err := s.admitAccountWideMonitor(p.Scope)
	if err != nil {
		return nil, err
	}
	accountID, done, err := s.defaultMonitorAccountID(ctx, p.ProjectID, p.AccountID, p.Days, model.ProviderLinkedInAds, linkedInAdsMonitorDiscovery)
	if err != nil || done {
		if err != nil {
			return nil, err
		}
		return buildAccountMonitor("", p.Days, nil, nil, "", nil), nil
	}
	now := time.Now()
	return s.monitorAccount(ctx, p.ProjectID, accountID, p.Days, accountWide, model.ProviderLinkedInAds, linkedInAdsMonitorDiscovery,
		func(read *model.AccountMonitorRead) ([]model.AccountMonitorRow, []model.AccountMonitorActionItem) {
			return rules.EvaluateLinkedInMonitor(read.Rows, p.Days, now, read.Currency)
		})
}

// defaultMonitorAccountID resolves an account-monitor request's account: the caller's when given,
// otherwise the account the project's recorded campaigns on platform were created under
// (Orchestrator.DefaultMonitorAccount). done reports that there is none to name, which the caller
// answers with an empty monitor and no upstream call. The refusals monitorAccount runs first run
// here too, so a system-scope project or an out-of-range days gets its 400 before the project's
// campaigns are read.
func (s *ConnectionService) defaultMonitorAccountID(ctx context.Context, projectID string, given *string, days int, platform model.Provider, discovery accountDiscovery) (accountID string, done bool, err error) {
	if given != nil {
		return *given, false, nil
	}
	if err := rejectSystemScope(projectID); err != nil {
		return "", false, err
	}
	if err := validateMonitorDays(days); err != nil {
		return "", false, err
	}
	_, _, orch, err := s.resolveBackendWithOrch(discovery.label())
	if err != nil {
		return "", false, err
	}
	accountID, err = orch.DefaultMonitorAccount(ctx, projectID, platform)
	if err != nil {
		return "", false, s.classifyMonitorError(ctx, projectID, platform, discovery, err)
	}
	return accountID, accountID == "", nil
}

// MonitorMetaAdsAccount reads this project's own campaigns on a Meta Ads account, live from the
// platform, with pacing and action items derived by the ported rule engine. The ad account is
// shared across foundations, so the read is scoped to the campaigns this service recorded for the
// project.
func (s *ConnectionService) MonitorMetaAdsAccount(ctx context.Context, p *conn.MonitorMetaAdsAccountPayload) (*conn.AccountMonitor, error) {
	accountWide, err := s.admitAccountWideMonitor(p.Scope)
	if err != nil {
		return nil, err
	}
	// No clock here: each row carries the Insights window its spend covers, and the rules pace
	// against exactly those days (see rules.EvaluateMetaMonitor).
	return s.monitorAccount(ctx, p.ProjectID, p.AccountID, p.Days, accountWide, model.ProviderMetaAds, metaAdsMonitorDiscovery,
		func(read *model.AccountMonitorRead) ([]model.AccountMonitorRow, []model.AccountMonitorActionItem) {
			return rules.EvaluateMetaMonitor(read.Rows)
		})
}

// MonitorMicrosoftAdsAccount reads every live campaign on a Microsoft Advertising account, with
// metrics from the last finished Microsoft report — see Orchestrator.ReadReportedAccountCampaigns
// for why Microsoft cannot be read live like the other four.
//
// Without scope the read is account-wide already (Microsoft is not a shared-tenancy platform) and
// lists every live campaign. scope=account (#751), behind the same admission as the other
// platforms, is the Monitor and Optimize view: the Active campaigns only, each labeled with its
// recording project.
func (s *ConnectionService) MonitorMicrosoftAdsAccount(ctx context.Context, p *conn.MonitorMicrosoftAdsAccountPayload) (*conn.AccountMonitor, error) {
	accountWide, err := s.admitAccountWideMonitor(p.Scope)
	if err != nil {
		return nil, err
	}
	return s.monitorReportedAccount(ctx, p.ProjectID, p.AccountID, p.Days, accountWide, model.ProviderMicrosoftAds, microsoftAdsMonitorDiscovery,
		func(read *model.ReportedAccountRead) ([]model.AccountMonitorRow, []model.AccountMonitorActionItem) {
			// Pace over the window the saved report covered (#1122): its last day rebuilds that
			// window. With no finished report every row is FetchFailed and unpaced, so the clock
			// fallback only labels nothing.
			at := time.Now()
			if read.MetricsWindowEnd != nil {
				at = *read.MetricsWindowEnd
			}
			return rules.EvaluateMicrosoftMonitor(read.Rows, p.Days, at, read.Currency)
		})
}

// MonitorTwitterAdsAccount reads this project's own live campaigns on an X Ads account (the account
// is shared across foundations), with metrics from the last finished set of X stats jobs — report-backed for every `days` value, see
// Orchestrator.ReadReportedAccountCampaigns and internal/platform/twitter/monitor.go for why.
//
// The rules are evaluated on the saved report's own window — the account-local calendar days X's
// stats jobs covered — not on a "today" taken from this service's clock, which is UTC and would
// disagree with the account's days (and with the line items' account-local flight dates) for
// part of every day.
func (s *ConnectionService) MonitorTwitterAdsAccount(ctx context.Context, p *conn.MonitorTwitterAdsAccountPayload) (*conn.AccountMonitor, error) {
	accountWide, err := s.admitAccountWideMonitor(p.Scope)
	if err != nil {
		return nil, err
	}
	return s.monitorReportedAccount(ctx, p.ProjectID, p.AccountID, p.Days, accountWide, model.ProviderTwitterAds, twitterAdsMonitorDiscovery,
		func(read *model.ReportedAccountRead) ([]model.AccountMonitorRow, []model.AccountMonitorActionItem) {
			return rules.EvaluateTwitterMonitor(read.Rows, read.MetricsWindowStart, read.MetricsWindowEnd, read.Currency)
		})
}

// MonitorRedditAdsAccount reads this project's own campaigns on a Reddit Ads account, live from
// the platform, with pacing and action items derived by the ported rule engine. The ad account is
// shared across foundations, so the read is scoped to the campaigns this service recorded for the
// project. Totals are the sum
// of the returned rows, the same as every other platform — see model.AccountMonitorTotals' own
// doc comment for why the BFF's separate account-level call was not carried over.
func (s *ConnectionService) MonitorRedditAdsAccount(ctx context.Context, p *conn.MonitorRedditAdsAccountPayload) (*conn.AccountMonitor, error) {
	accountWide, err := s.admitAccountWideMonitor(p.Scope)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	return s.monitorAccount(ctx, p.ProjectID, p.AccountID, p.Days, accountWide, model.ProviderRedditAds, redditAdsAccountDiscovery,
		func(read *model.AccountMonitorRead) ([]model.AccountMonitorRow, []model.AccountMonitorActionItem) {
			return rules.EvaluateRedditMonitor(read.Rows, p.Days, now)
		})
}

// toConnLinkedInCreativeReview converts a LinkedIn campaign's creative review (#874) to the
// generated type, nil when it was not read. Each optional string is left absent when empty, so a
// renderer never reads "" as a value LinkedIn sent.
func toConnLinkedInCreativeReview(rv *model.LinkedInCreativeReview) *conn.LinkedinCreativeReview {
	if rv == nil {
		return nil
	}
	out := &conn.LinkedinCreativeReview{
		ServingState:       rv.ServingState,
		Serving:            rv.Serving,
		Rejected:           rv.Rejected,
		InReview:           rv.InReview,
		Held:               rv.Held,
		Paused:             rv.Paused,
		CampaignHold:       rv.CampaignHold,
		Archived:           rv.Archived,
		Unknown:            rv.Unknown,
		CreativesTruncated: rv.CreativesTruncated,
		Creatives:          make([]*conn.LinkedinCreativeStatus, 0, len(rv.Creatives)),
	}
	optional := func(s string) *string {
		if s == "" {
			return nil
		}
		return &s
	}
	for _, c := range rv.Creatives {
		st := &conn.LinkedinCreativeStatus{
			CreativeID:      c.CreativeID,
			State:           c.State,
			ReviewStatus:    optional(c.ReviewStatus),
			ReviewStatusRaw: optional(c.ReviewStatusRaw),
			IntendedStatus:  optional(c.IntendedStatus),
		}
		if c.IsServing != nil {
			v := *c.IsServing
			st.IsServing = &v
		}
		if len(c.RejectionReasons) > 0 {
			st.RejectionReasons = append([]string(nil), c.RejectionReasons...)
		}
		if len(c.ServingHoldReasons) > 0 {
			st.ServingHoldReasons = append([]string(nil), c.ServingHoldReasons...)
			st.ServingHoldReasonsRaw = append([]string(nil), c.ServingHoldReasonsRaw...)
		}
		out.Creatives = append(out.Creatives, st)
	}
	return out
}
