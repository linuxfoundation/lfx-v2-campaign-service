// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// AccountReportReader is an OPTIONAL dispatcher capability: the account monitor for a platform
// whose delivery metrics come from an ASYNCHRONOUS report rather than a live read. Discovered by
// type assertion like AccountMetricsReader, which it stands in for on such a platform.
//
// Microsoft Advertising is why it exists. Its metrics come only from the Reporting service, which
// Microsoft documents as completing "within minutes" and to be polled at 2–15 minute intervals —
// against a monitor read that runs inside accountsCallTimeout (20s). A synchronous
// AccountMetricsReader would essentially never see a finished report. So the capability is split
// into three short calls, and the orchestrator keeps the state between requests
// (ReadReportedAccountCampaigns).
//
// X is the second implementation. Its synchronous stats endpoint does answer inside a request,
// but only for windows of up to 7 days and on one rate budget shared by every foundation on the
// LF token, while its asynchronous stats jobs cover the monitor's full 7–90-day range — so its
// monitor is report-backed for every window (internal/platform/twitter/monitor.go).
//
// Every method resolves the project's OWN connection only and refuses an account the connection
// is not bound to, exactly as AccountMetricsReader does — the trust boundary is the same, only
// the timing differs.
type AccountReportReader interface {
	// ListAccountCampaigns reads the account's live campaigns: identity, status and budget, with
	// every metric field zero. It is the synchronous half and must fit the call budget.
	ListAccountCampaigns(ctx context.Context, projectID string, platform model.Provider, accountID string) ([]model.AccountCampaignMetrics, error)
	// SubmitAccountReport asks the platform to build a report of every campaign on the account
	// over the trailing `days` days (today inclusive). It returns as soon as the platform has
	// accepted the request.
	SubmitAccountReport(ctx context.Context, projectID string, platform model.Provider, accountID string, days int) (*model.AccountReportSubmission, error)
	// CheckAccountReport checks a submitted report ONCE, without waiting, and reads its rows if
	// it has finished.
	CheckAccountReport(ctx context.Context, projectID string, platform model.Provider, accountID, reportID string) (*model.AccountReportCheck, error)
}

// AccountCurrencyReader is an OPTIONAL capability of a report-backed dispatcher: read the ad
// account's ISO 4217 currency for the account monitor's response. Separate from
// AccountReportReader because the currency is not part of the saved report — it is read on each
// request, best-effort — and a report-backed platform that cannot read it simply does not
// implement this.
//
// The trust boundary is AccountReportReader's: the project's own connection, and only the account
// it is bound to. The read must be identity-checked (the response must describe accountID), must
// keep upstream text out of its error, and must return "" with a nil error for an account whose
// currency the platform did not report in a usable shape. ReadReportedAccountCampaigns treats any
// error as "currency unknown": a failed currency read never fails the monitor.
type AccountCurrencyReader interface {
	ReadAccountCurrency(ctx context.Context, projectID string, platform model.Provider, accountID string) (string, error)
}

// AccountFlightReader is implemented by a report-backed dispatcher whose campaign list carries no
// flight dates and that can read them separately (Microsoft, #1122: the dates live on its ad
// groups). FillAccountCampaignFlights sets StartDate/EndDate in place on the rows it can, and
// leaves the rest as they are. It is best-effort and never fails the monitor: a row it cannot
// read keeps empty dates, and the rule engine paces that row over the whole window.
//
// The trust boundary is AccountReportReader's. The dispatcher decides which rows are worth a read
// (one that never paces is not).
type AccountFlightReader interface {
	FillAccountCampaignFlights(ctx context.Context, projectID string, platform model.Provider, accountID string, rows []model.AccountCampaignMetrics)
}

// accountReportFreshFor is how long a finished report is served before the next read submits a
// newer one. Thirty minutes because the platform's own data is not fresher than that in practice
// — Microsoft's reporting lags delivery — and each submission costs a report build on Microsoft's
// side; refreshing on every page view would queue reports faster than they complete.
const accountReportFreshFor = 30 * time.Minute

// accountReportAbandonAfter is how long a submitted report may stay pending before it is given
// up on and a fresh one submitted. Microsoft's own guidance for a report still pending after an
// hour of polling is to "consider saving the report identifier, exiting the loop, and trying again
// later"; a report that has not finished in an hour is far more likely lost than slow, and
// waiting on it forever would leave the account with no newer metrics at all.
const accountReportAbandonAfter = 60 * time.Minute

// accountReportMarkTimeout bounds recording a just-submitted report. The mark runs on its OWN
// short budget, detached from the read's cancellation (context.WithoutCancel), rather than on
// the shared callCtx: a submission can legitimately finish with the call budget nearly spent —
// X's paced stats-job creates take about a second each — and a mark that then failed on the
// expired budget would leave a report built on the platform that nothing remembers. The next
// read would submit again, and again, each time spending platform job slots and never
// collecting a result. Recording what was created is the one write that must not be skipped.
const accountReportMarkTimeout = 5 * time.Second

// SetAccountReportStore injects the saved-report store the report-backed monitor read needs.
// Late-bound like SetIndexer so the container can wire it once the database pool exists.
func (o *Orchestrator) SetAccountReportStore(r domain.AccountReportRepository) {
	o.accountReportsMu.Lock()
	defer o.accountReportsMu.Unlock()
	o.accountReports = r
}

func (o *Orchestrator) accountReportStore() domain.AccountReportRepository {
	o.accountReportsMu.RLock()
	defer o.accountReportsMu.RUnlock()
	return o.accountReports
}

// ReadReportedAccountCampaigns is the account-monitor read for a report-backed platform. One
// call does, in order and inside ONE accountsCallTimeout budget:
//
//  1. read the live campaign list (the part that must succeed — its error is the call's error);
//  2. if a report is pending, check it once: store it if it finished, drop it if the platform
//     failed it or it has been pending past accountReportAbandonAfter;
//  3. if nothing is pending and the last finished report is missing or older than
//     accountReportFreshFor, submit a new one;
//  4. fill each live campaign's metrics from the last finished report;
//  5. if the dispatcher implements AccountCurrencyReader, read the account's currency —
//     best-effort, on what is left of the budget; a failure leaves it absent.
//
// One budget, not one per step: three independent 20s timeouts could together outlast the 60s
// platform ingress, and the steps after the list are best-effort anyway — a check or submit that
// runs out of time leaves the saved state as it was, and the next read picks it up.
// The one exception is recording a submission that DID complete: that mark runs on its own
// short budget (accountReportMarkTimeout), because a report created on the platform but not
// recorded here would never be collected.
//
// Steps 2 and 3 do not fail the read on a transient error. A platform or store error there is
// logged and the response carries whatever metrics were already saved, with MetricsPending saying
// whether newer ones are on the way. Failing the whole monitor because a background refresh
// hiccuped would hide a live campaign list that was read successfully.
//
// The exception is a PERMANENT refusal to submit — domain.ErrAccountTooManyActiveCampaigns or
// domain.ErrAccountTimezoneUnsupported (isPermanentReportRefusal). No later read can submit
// either, so logging it would leave the account on its last saved metrics (or none) forever
// while each read reported nothing wrong; the read fails with it instead, and the handler maps
// it to a 409 the caller can act on.
func (o *Orchestrator) ReadReportedAccountCampaigns(ctx context.Context, projectID string, platform model.Provider, accountID string, days int) (*model.ReportedAccountRead, error) {
	return o.readReportedAccountCampaigns(ctx, projectID, platform, accountID, days, false)
}

// ReadReportedAccountCampaignsAccountWide is ReadReportedAccountCampaigns without the project
// scope (#672), as ReadAccountCampaignMetricsAccountWide is for the live read. The saved report
// is the same one: it always holds the account-wide rows.
func (o *Orchestrator) ReadReportedAccountCampaignsAccountWide(ctx context.Context, projectID string, platform model.Provider, accountID string, days int) (*model.ReportedAccountRead, error) {
	return o.readReportedAccountCampaigns(ctx, projectID, platform, accountID, days, true)
}

func (o *Orchestrator) readReportedAccountCampaigns(ctx context.Context, projectID string, platform model.Provider, accountID string, days int, accountWide bool) (*model.ReportedAccountRead, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", ErrAccountMetricsUnsupported, platform)
	}
	reader, ok := d.(AccountReportReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrAccountMetricsUnsupported, platform)
	}
	store := o.accountReportStore()
	if store == nil {
		// Not ErrAccountMetricsUnsupported: the platform does support it, this deployment just
		// has no store wired. Unclassified, so it reaches the caller as the retryable 503.
		return nil, fmt.Errorf("%s account monitor: saved-report store is not configured", platform)
	}
	// The project's scope, before the store or the platform is touched — see
	// ReadAccountCampaignMetrics, which gates the live read the same way. An empty scope reads
	// nothing: no saved report, no list, no submission.
	scopeIDs, scoped, scopeErr := o.monitorScope(ctx, projectID, platform, accountID, accountWide)
	if scopeErr != nil {
		return nil, scopeErr
	}
	if scoped && len(scopeIDs) == 0 {
		return &model.ReportedAccountRead{Rows: []model.AccountCampaignMetrics{}}, nil
	}

	callCtx, cancel := context.WithTimeout(ctx, accountsCallTimeout)
	defer cancel()

	key := model.AccountReportKey{ProjectID: projectID, Platform: platform, AccountID: accountID, Days: days}

	// The saved snapshot is read FIRST, on the request context rather than callCtx. It is a
	// cheap local query, and reading it after the live list meant a slow Microsoft list could
	// spend the shared budget and turn the store read — and so the whole response — into a
	// 503 even though the one required step had succeeded.
	snap, serr := store.GetAccountReport(ctx, key)
	switch {
	case errors.Is(serr, domain.ErrNotFound):
		snap = &model.AccountReportSnapshot{Key: key}
	case serr != nil:
		// The store is this service's own database. A read failure here would otherwise answer
		// "no metrics yet" for an account that has them, so it fails the call (503) rather than
		// degrading silently.
		return nil, fmt.Errorf("%s account monitor: read saved report: %w", platform, serr)
	}

	campaigns, lerr := o.listAccountCampaigns(callCtx, ctx, reader, key)
	if lerr != nil {
		return nil, lerr
	}
	if campaigns == nil {
		// Same contract-violation guard as ReadAccountCampaignMetrics.
		return nil, fmt.Errorf("%s account campaign lister returned a nil result with no error", platform)
	}

	now := time.Now()
	o.collectPendingAccountReport(callCtx, ctx, reader, store, snap, now)
	if rerr := o.refreshAccountReport(callCtx, ctx, reader, store, snap, now); rerr != nil {
		return nil, rerr
	}

	read := mergeAccountReport(campaigns, snap)
	// Only the response is scoped: the saved report keeps the account-wide rows, keyed by
	// project/platform/account/days as before. The report's own metadata (as-of, window,
	// pending) describes the read and is kept unchanged.
	// Last, and on what is left of the shared budget, capped at accountCurrencyReadTimeout: the
	// currency is a label for the amounts, never a reason to fail or to starve the report steps
	// above, which keep the metrics fresh.
	if cr, ok := d.(AccountCurrencyReader); ok {
		read.Currency = o.readAccountCurrency(callCtx, ctx, cr, key)
	}
	// Recheck after every upstream operation, including the best-effort currency read.
	if scoped {
		scopeIDs, scopeErr = o.revalidateAccountMonitorScope(ctx, projectID, platform, accountID, scopeIDs)
		if scopeErr != nil {
			return nil, scopeErr
		}
		read.Rows = filterMonitorRows(read.Rows, scopeIDs)
	}
	if accountWide {
		read.Rows, read.AccountTotals = filterAccountWideRead(ctx, platform, projectID, read.Rows, read.AccountTotals, false)
		if err := o.labelRecordedProjects(ctx, platform, accountID, read.Rows); err != nil {
			return nil, err
		}
	} else {
		read.AccountTotals = nil // the account-wide read's alone, as on the live read
	}
	// Last, on the rows the response returns, and only when a finished report gives them metrics
	// to pace (#1122): with none, every row is FetchFailed and its flight would not be used. The
	// read adds dates to rows already in scope and reads nothing else, so it needs no scope
	// recheck after it.
	if fr, ok := d.(AccountFlightReader); ok && read.MetricsAsOf != nil && len(read.Rows) > 0 {
		fr.FillAccountCampaignFlights(callCtx, projectID, platform, accountID, read.Rows)
	}
	return read, nil
}

// accountCurrencyReadTimeout bounds the report-backed monitor's currency read, inside what is
// left of the shared call budget: a slow or throttled account read may cost the monitor at most
// this long, and then the response is served without a currency.
const accountCurrencyReadTimeout = 3 * time.Second

// readAccountCurrency is the report-backed read's instrumented, best-effort currency read, bounded
// by accountCurrencyReadTimeout: any failure (the timeout included) is logged, as the report
// steps' failures are, and answered as "" (currency absent), so the monitor still serves its rows.
func (o *Orchestrator) readAccountCurrency(callCtx, ctx context.Context, reader AccountCurrencyReader, key model.AccountReportKey) string {
	readCtx, cancel := context.WithTimeout(callCtx, accountCurrencyReadTimeout)
	defer cancel()
	start := time.Now()
	currency, err := reader.ReadAccountCurrency(readCtx, key.ProjectID, key.Platform, key.AccountID)
	o.recordUpstream(ctx, key.Platform, opReadAccountCurrency, start, err)
	if err != nil {
		slog.WarnContext(ctx, "account monitor: could not read the account currency; serving the monitor without it",
			"platform", key.Platform, "project_id", key.ProjectID, "error", err)
		return ""
	}
	return model.NormalizeCurrencyCode(currency)
}

// collectPendingAccountReport is step 2 of ReadReportedAccountCampaigns. It updates snap in
// place to reflect what it learned, so the response describes the state it left behind.
func (o *Orchestrator) collectPendingAccountReport(callCtx, ctx context.Context, reader AccountReportReader, store domain.AccountReportRepository, snap *model.AccountReportSnapshot, now time.Time) {
	p := snap.Pending
	if p == nil {
		return
	}
	key := snap.Key
	// The abandon cutoff applies only to a report that is STILL not finished. An earlier draft
	// abandoned on age alone, before checking — so an account viewed less than hourly never
	// collected anything: each visit discarded the previous (by then almost certainly finished)
	// report unread and submitted another. Checking first costs one Poll.
	overdue := now.Sub(p.SubmittedAt) > accountReportAbandonAfter
	abandon := func() {
		reason := fmt.Sprintf("report not finished %s after submission; abandoned", accountReportAbandonAfter)
		if _, ferr := store.FailAccountReport(callCtx, key, p.ReportID, reason, now); ferr != nil {
			slog.WarnContext(ctx, "account monitor: could not record an abandoned report", "platform", key.Platform, "project_id", key.ProjectID, "error", ferr)
			return
		}
		snap.Pending = nil
	}

	check, cerr := o.checkAccountReport(callCtx, ctx, reader, key, p.ReportID)
	if cerr != nil || check == nil {
		// Transient by assumption: the report stays pending and the next read checks again —
		// until it is overdue, which bounds a report that can never be checked.
		if cerr == nil {
			slog.WarnContext(ctx, "account monitor: report check returned no result and no error", "platform", key.Platform, "project_id", key.ProjectID)
		} else {
			slog.WarnContext(ctx, "account monitor: report check failed; will retry on a later read", "platform", key.Platform, "project_id", key.ProjectID, "error", cerr)
		}
		if overdue {
			abandon()
		}
		return
	}

	switch check.Status {
	case model.AccountReportPending:
		if overdue {
			abandon()
		}
		return
	case model.AccountReportReady:
		// AsOf is the SUBMISSION time: the point in time the data describes. Collection time
		// would overstate freshness by however long the report sat uncollected.
		ready := model.ReadyAccountReport{
			ReportID: p.ReportID, Rows: check.Rows, Partial: check.Partial,
			WindowStart: p.WindowStart, WindowEnd: p.WindowEnd, AsOf: p.SubmittedAt,
		}
		applied, perr := store.CompleteAccountReport(callCtx, key, ready)
		if perr != nil {
			slog.WarnContext(ctx, "account monitor: could not save a finished report", "platform", key.Platform, "project_id", key.ProjectID, "error", perr)
		}
		// Served either way: the rows are a real finished report and newer than any saved one,
		// so withholding them because the save failed or lost a race would show the caller
		// older numbers than this request actually holds.
		snap.Ready = &ready
		if applied {
			snap.Pending = nil
		} else if perr == nil {
			// A concurrent read replaced the pending report while this one was being checked.
			// That newer submission is still building, so the response says so.
			if latest, gerr := store.GetAccountReport(callCtx, key); gerr == nil {
				snap.Pending = latest.Pending
			}
		}
	case model.AccountReportFailed:
		if _, ferr := store.FailAccountReport(callCtx, key, p.ReportID, "the platform reported the report as failed", now); ferr != nil {
			slog.WarnContext(ctx, "account monitor: could not record a failed report", "platform", key.Platform, "project_id", key.ProjectID, "error", ferr)
			return
		}
		snap.Pending = nil
	default:
		slog.WarnContext(ctx, "account monitor: report check returned an unknown status", "platform", key.Platform, "project_id", key.ProjectID, "status", string(check.Status))
	}
}

// isPermanentReportRefusal reports whether a submission error is one no later read can avoid —
// see ReadReportedAccountCampaigns.
func isPermanentReportRefusal(err error) bool {
	return errors.Is(err, domain.ErrAccountTooManyActiveCampaigns) || errors.Is(err, domain.ErrAccountTimezoneUnsupported)
}

// refreshAccountReport is step 3: submit a new report when none is building and the last one is
// missing or stale. It returns an error only for a permanent refusal (isPermanentReportRefusal);
// every other outcome is logged and leaves the saved state for the next read.
func (o *Orchestrator) refreshAccountReport(callCtx, ctx context.Context, reader AccountReportReader, store domain.AccountReportRepository, snap *model.AccountReportSnapshot, now time.Time) error {
	if snap.Pending != nil {
		return nil
	}
	if snap.Ready != nil && now.Sub(snap.Ready.AsOf) < accountReportFreshFor {
		return nil
	}
	if callCtx.Err() != nil {
		// The budget went on the list and the check. Submitting now would start a report this
		// call cannot record, and an unrecorded report is one nobody will ever collect.
		return nil
	}
	key := snap.Key
	sub, serr := o.submitAccountReport(callCtx, ctx, reader, key)
	if errors.Is(serr, domain.ErrAccountReportBudgetTooShort) {
		// Declined before creating anything: the list and the check spent too much of the
		// budget for the submission's paced writes to fit. Not an upstream failure.
		slog.InfoContext(ctx, "account monitor: report submission skipped: not enough budget; will submit on a later read", "platform", key.Platform, "project_id", key.ProjectID, "error", serr)
		return nil
	}
	if isPermanentReportRefusal(serr) {
		slog.InfoContext(ctx, "account monitor: report submission refused for this account; failing the read", "platform", key.Platform, "project_id", key.ProjectID, "error", serr)
		return fmt.Errorf("%s account monitor: %w", key.Platform, serr)
	}
	if serr != nil {
		slog.WarnContext(ctx, "account monitor: report submission failed; will retry on a later read", "platform", key.Platform, "project_id", key.ProjectID, "error", serr)
		return nil
	}
	if sub == nil || sub.ReportID == "" {
		slog.WarnContext(ctx, "account monitor: report submission returned no report id", "platform", key.Platform, "project_id", key.ProjectID)
		return nil
	}
	pending := model.PendingAccountReport{ReportID: sub.ReportID, WindowStart: sub.WindowStart, WindowEnd: sub.WindowEnd, SubmittedAt: now}
	// Its own budget, not callCtx's remainder — see accountReportMarkTimeout.
	markCtx, markCancel := context.WithTimeout(context.WithoutCancel(ctx), accountReportMarkTimeout)
	defer markCancel()
	applied, merr := store.MarkAccountReportPending(markCtx, key, pending)
	if merr != nil {
		// The report is building on the platform but nothing here remembers it, so it will
		// never be collected; the next read submits again. Costly only in report builds.
		slog.WarnContext(ctx, "account monitor: could not save a submitted report; it will not be collected", "platform", key.Platform, "project_id", key.ProjectID, "error", merr)
		return nil
	}
	if !applied {
		// A concurrent read marked its own submission first. Keeping that one (rather than
		// overwriting it) is what stops a report from being built and never collected; this
		// read's submission is the one left uncollected, at most one per race. The response
		// reports the winner as building.
		if latest, gerr := store.GetAccountReport(markCtx, key); gerr == nil && latest.Pending != nil {
			snap.Pending = latest.Pending
		}
		return nil
	}
	snap.Pending = &pending
	return nil
}

// AccountTotalsSourceReport is the account-wide read's totals source on a report-backed platform
// (Microsoft Ads, X): every row of the finished report (#784).
const AccountTotalsSourceReport = "account_report"

// mergeAccountReport fills each live campaign's metrics from the snapshot's finished report.
//
// The live list decides WHICH campaigns appear: a campaign deleted since the report finished is
// gone, and one created since appears with zero delivery, which is what it has. With no finished
// report every row is FetchFailed, so the rule engines skip it rather than read zero metrics as
// a measurement of zero.
//
// A campaign the dispatcher already marked FetchFailed (an unparseable budget) keeps the flag:
// its metrics are filled in — they are trustworthy — but the row is still excluded from rule
// evaluation, the same way Google's budget-unparseable rows are.
func mergeAccountReport(campaigns []model.AccountCampaignMetrics, snap *model.AccountReportSnapshot) *model.ReportedAccountRead {
	out := &model.ReportedAccountRead{
		Rows:           make([]model.AccountCampaignMetrics, 0, len(campaigns)),
		MetricsPending: snap.Pending != nil,
	}
	if snap.Ready == nil {
		for _, c := range campaigns {
			c.FetchFailed = true
			// A class the dispatcher already set (an unreadable budget or flight) is kept: it is
			// a fault worth a warning, where a missing report is only the expected first read.
			if c.FailureClass == "" {
				c.FailureClass = model.MonitorFailureNoReport
			}
			out.Rows = append(out.Rows, c)
		}
		return out
	}
	asOf := snap.Ready.AsOf
	out.MetricsAsOf = &asOf
	if !snap.Ready.WindowStart.IsZero() && !snap.Ready.WindowEnd.IsZero() {
		ws, we := snap.Ready.WindowStart, snap.Ready.WindowEnd
		out.MetricsWindowStart, out.MetricsWindowEnd = &ws, &we
	}
	byID := make(map[string]model.AccountReportRow, len(snap.Ready.Rows))
	// The report is scoped to the account, so its rows are the account's whole delivery in the
	// window, whatever each campaign's status now, including campaigns the live list does not
	// return (#784).
	out.AccountTotals = &model.AccountDeliveryTotals{Source: AccountTotalsSourceReport}
	for _, r := range snap.Ready.Rows {
		byID[r.PlatformCampaignID] = r
		out.AccountTotals.Add(r.Spend, r.Impressions, r.Clicks, r.Conversions)
	}
	for _, c := range campaigns {
		// Absent from a finished ACCOUNT-scoped report means the campaign served nothing in the
		// window: the report covers every campaign on the account, so absence is a measured
		// zero for spend, impressions and clicks. Conversions stays nil there — the report says
		// nothing about whether conversion tracking covered a campaign it has no row for.
		if r, ok := byID[c.PlatformCampaignID]; ok {
			c.Spend = r.Spend
			c.Impressions = r.Impressions
			c.Clicks = r.Clicks
			c.Conversions = r.Conversions
		}
		if c.Impressions > 0 {
			// Percent, matching every other platform's Ctr (AccountCampaignMetrics.Ctr).
			c.Ctr = float64(c.Clicks) / float64(c.Impressions) * 100
		}
		out.Rows = append(out.Rows, c)
	}
	return out
}

// listAccountCampaigns, checkAccountReport and submitAccountReport are the three instrumented
// upstream calls of the report-backed read, one per method so each records exactly one
// upstream call and can be driven on its own (TestUpstreamCallsAreInstrumented). callCtx bounds
// the call; ctx carries the request's observability context for recordUpstream, matching
// ReadAccountCampaignMetrics.
func (o *Orchestrator) listAccountCampaigns(callCtx, ctx context.Context, reader AccountReportReader, key model.AccountReportKey) ([]model.AccountCampaignMetrics, error) {
	start := time.Now()
	rows, err := reader.ListAccountCampaigns(callCtx, key.ProjectID, key.Platform, key.AccountID)
	o.recordUpstream(ctx, key.Platform, opListAccountCampaigns, start, err)
	return rows, err
}

func (o *Orchestrator) checkAccountReport(callCtx, ctx context.Context, reader AccountReportReader, key model.AccountReportKey, reportID string) (*model.AccountReportCheck, error) {
	start := time.Now()
	check, err := reader.CheckAccountReport(callCtx, key.ProjectID, key.Platform, key.AccountID, reportID)
	o.recordUpstream(ctx, key.Platform, opCheckAccountReport, start, err)
	return check, err
}

func (o *Orchestrator) submitAccountReport(callCtx, ctx context.Context, reader AccountReportReader, key model.AccountReportKey) (*model.AccountReportSubmission, error) {
	start := time.Now()
	sub, err := reader.SubmitAccountReport(callCtx, key.ProjectID, key.Platform, key.AccountID, key.Days)
	o.recordUpstream(ctx, key.Platform, opSubmitAccountReport, start, err)
	return sub, err
}
