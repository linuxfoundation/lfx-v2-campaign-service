// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import "time"

// Account reports are the ASYNCHRONOUS half of the account monitor, for a platform whose
// performance data cannot be read inside one request.
//
// Microsoft Advertising is the case that forces it. Its delivery metrics come only from the
// Reporting service — submit, poll, download — and Microsoft documents that reports "complete
// within minutes" and should be polled at 2–15 minute intervals, while the monitor read runs
// inside a 20-second call budget. A synchronous read would therefore essentially never see a
// finished report. Instead the service keeps one saved report per (project, platform, account,
// days): a request reads the campaign list live, serves metrics from the last report that
// finished, and checks on (or submits) the next one without waiting for it.
//
// The types are platform-neutral on purpose. Nothing below is Microsoft-specific, and X is the
// second platform on them: its monitor reads X's asynchronous stats jobs, saving the jobs' ids
// as one composite ReportID, through the same store and the same orchestration rather than a
// parallel copy.

// AccountReportStatus is where a submitted account report stands on the platform.
type AccountReportStatus string

// Account report statuses.
const (
	// AccountReportPending: the platform is still building the report.
	AccountReportPending AccountReportStatus = "pending"
	// AccountReportReady: the report finished and its rows were read.
	AccountReportReady AccountReportStatus = "ready"
	// AccountReportFailed: the platform reported the report itself as failed. Terminal; a
	// fresh report must be submitted.
	AccountReportFailed AccountReportStatus = "failed"
)

// AccountReportRow is one campaign's delivery totals over a report's window.
//
// JSON tags because rows are persisted as a JSONB array (account_monitor_reports.ready_rows).
// Conversions keeps the pointer discipline of AccountCampaignMetrics.Conversions: nil means the
// platform did not report a count, which is not the same claim as a measured 0.
type AccountReportRow struct {
	PlatformCampaignID string   `json:"platform_campaign_id"`
	Spend              float64  `json:"spend"`
	Impressions        int64    `json:"impressions"`
	Clicks             int64    `json:"clicks"`
	Conversions        *float64 `json:"conversions,omitempty"`
}

// AccountReportSubmission is what submitting a report returns: the platform's id for it and
// the calendar window it covers (UTC dates; the time-of-day part is not meaningful).
type AccountReportSubmission struct {
	ReportID    string
	WindowStart time.Time
	WindowEnd   time.Time
}

// AccountReportCheck is the outcome of checking a submitted report once.
//
// Rows is set only when Status is AccountReportReady, and is then authoritative for the whole
// account: a report scoped to the account covers every campaign on it, so a campaign absent
// from Rows served nothing in the window. Partial means the platform flagged the window's last
// day as still aggregating — expected whenever the window includes today, which the monitor's
// window always does.
type AccountReportCheck struct {
	Status  AccountReportStatus
	Rows    []AccountReportRow
	Partial bool
}

// AccountReportKey identifies one saved report. days is part of the key because a 7-day and a
// 30-day view are different reports, not one report read two ways.
type AccountReportKey struct {
	ProjectID string
	Platform  Provider
	AccountID string
	Days      int
}

// ReadyAccountReport is the last report that finished, kept until a newer one replaces it so a
// request can serve slightly stale numbers rather than none while the next report builds.
type ReadyAccountReport struct {
	ReportID    string
	Rows        []AccountReportRow
	Partial     bool
	WindowStart time.Time
	WindowEnd   time.Time
	// AsOf is when the report was REQUESTED from the platform, not when this service collected
	// it. It is the closest available point to when the data was taken, and it never overstates
	// freshness: a report collected an hour after submission still describes the moment it was
	// asked for, and freshness (accountReportFreshFor) is measured from here for the same reason.
	AsOf time.Time
}

// PendingAccountReport is a report submitted to the platform and not yet collected.
type PendingAccountReport struct {
	ReportID    string
	WindowStart time.Time
	WindowEnd   time.Time
	SubmittedAt time.Time
}

// AccountReportSnapshot is everything saved for one AccountReportKey. Ready and Pending are
// independent: a newer report can be building while an older one is still being served.
type AccountReportSnapshot struct {
	Key     AccountReportKey
	Ready   *ReadyAccountReport
	Pending *PendingAccountReport
	// LastFailure / LastFailureAt record the most recent report the platform failed or this
	// service abandoned, for operators. They never block a fresh submission.
	LastFailure   string
	LastFailureAt *time.Time
}

// ReportedAccountRead is what the orchestrator hands the monitor for a report-backed platform:
// the live campaign rows, with metrics filled from the saved report where one exists, and the
// two facts a reader needs to judge those metrics.
type ReportedAccountRead struct {
	// Rows always carries every campaign the live list returned. When no finished report
	// exists, each row has FetchFailed set: the rule engines skip it rather than reading its
	// zero metrics as a measurement.
	Rows []AccountCampaignMetrics
	// MetricsAsOf is when the report the metrics came from was requested from the platform
	// (ReadyAccountReport.AsOf); nil when no report has finished yet.
	MetricsAsOf *time.Time
	// MetricsWindowStart / MetricsWindowEnd are the calendar window that report covers
	// (ReadyAccountReport.WindowStart/WindowEnd: its first and last day in the platform's
	// reporting timezone, as UTC-midnight dates); nil when no report has finished yet. A rule
	// engine that judges metrics against dates — X's, which compares the window with each
	// campaign's account-local flight — must use this window, not one derived from the service's
	// clock: the metrics describe these days, whatever "today" is where the service runs.
	MetricsWindowStart *time.Time
	MetricsWindowEnd   *time.Time
	// MetricsPending is true while a report is building on the platform, so a later request
	// will see newer (or first) metrics.
	MetricsPending bool
	// Currency is the ad account's ISO 4217 code, read best-effort on each request
	// (service.AccountCurrencyReader) and never persisted with the report; "" when the dispatcher
	// cannot read it or the read failed. Always passed through NormalizeCurrencyCode.
	Currency string
	// AccountTotals is the finished report's sum over EVERY campaign it holds (#784): the report
	// is scoped to the account, so it covers campaigns the live list or the account-wide status
	// filter leaves out. nil when no report has finished yet. As on AccountMonitorRead, only the
	// account-wide read publishes it.
	AccountTotals *AccountDeliveryTotals
}
