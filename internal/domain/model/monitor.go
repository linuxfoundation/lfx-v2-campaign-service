// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import "time"

// This file ports the "monitor" read path from the lfx-self-serve BFF
// (campaign-metrics.service.ts / linkedin-ads.service.ts / meta-ads.service.ts /
// reddit-ads.service.ts) into this service's domain model. It is a faithful PORT, not a
// redesign: the BFF computed rule-engine action items per platform, each with its own
// pacing thresholds (one shared ladder in internal/service/rules/monitor_shared.go), and
// this type is the account-scoped shape that
// carries that computation's inputs and outputs across the dispatcher/orchestrator/service
// boundary the same way CampaignMetrics does for the single-campaign read path.

// MonitorPriority is the three-value priority band the per-platform rule engines assign to a
// generated action item. Kept as a string type (not reusing any Go-side enum) because these
// are the BFF's own wire values. All four platforms order them through one shared
// priorityRank (internal/service/rules/monitor_shared.go); LinkedIn's MED-vs-MEDIUM sort-key
// mismatch, which sorted MED items behind LOW ones, was fixed rather than ported
// (linuxfoundation/lfx-self-serve#3018).
type MonitorPriority string

const (
	MonitorPriorityHigh MonitorPriority = "HIGH"
	MonitorPriorityMed  MonitorPriority = "MED"
	MonitorPriorityLow  MonitorPriority = "LOW"
)

// MonitorPacingLabel is the pacing classification derived from a campaign's spend-vs-budget
// ratio. All four platforms compute it through one shared pacingLabelFor
// (internal/service/rules/monitor_shared.go) over the same 50/90/100 ladder, so this type is
// shared vocabulary AND shared thresholds (linuxfoundation/lfx-self-serve#3019).
type MonitorPacingLabel string

const (
	MonitorPacingNormal        MonitorPacingLabel = "normal"
	MonitorPacingUnderspending MonitorPacingLabel = "underspending"
	MonitorPacingConstrained   MonitorPacingLabel = "constrained"
	MonitorPacingOverspending  MonitorPacingLabel = "overspending"
)

// MonitorFailureClass is WHY an account-monitor row is FetchFailed, as a small closed set so it
// can be logged and used as a metric label without carrying upstream text (#220). The platform
// client that saw the failure sets it; the service layer logs one summary per request and counts
// rows per class (service.reportUnmeasuredRows). It is not part of the API response.
//
// A FetchFailed row whose client set no class — Google Ads, whose client leaves classification to
// its owner — is counted as MonitorFailureOther; one whose client set a value outside this set is
// counted as MonitorFailureUnknown (NormalizeMonitorFailureClass).
type MonitorFailureClass string

const (
	// MonitorFailureAuth: the platform refused the credential or the token for this read
	// (401/403, or a refused token refresh).
	MonitorFailureAuth MonitorFailureClass = "auth"
	// MonitorFailureThrottle: the platform rate-limited the read (429 after the client's own
	// bounded retry), or — Reddit — this service's own reporting budget refused it unsent.
	MonitorFailureThrottle MonitorFailureClass = "throttle"
	// MonitorFailureUpstream5xx: the platform could not answer (a 5xx, or its token endpoint
	// unavailable).
	MonitorFailureUpstream5xx MonitorFailureClass = "upstream_5xx"
	// MonitorFailureDecode: the platform answered but the row's data could not be parsed or
	// attributed (an unparseable spend/budget/flight value, a report row for another campaign, an
	// id this service will not interpolate).
	MonitorFailureDecode MonitorFailureClass = "decode"
	// MonitorFailureNoReport: report-backed platforms (Microsoft Ads, X) only — no saved report
	// has finished for this account and window yet, so the row has no metrics to read. Expected
	// on a first read rather than a fault, so it is counted but never logged as a warning.
	MonitorFailureNoReport MonitorFailureClass = "no_report"
	// MonitorFailureOther: anything else — a transport error, a deadline, a status outside the
	// classes above, or a row whose client did not classify it.
	MonitorFailureOther MonitorFailureClass = "other"
	// MonitorFailureUnknown is never set by a client: it is what NormalizeMonitorFailureClass
	// makes of a NON-EMPTY class outside this set — a client bug or drift — so it is counted
	// apart from MonitorFailureOther, where it would be indistinguishable from an honest
	// "unclassified".
	MonitorFailureUnknown MonitorFailureClass = "unknown"
)

// NormalizeMonitorFailureClass maps c onto the closed set: the empty class an unclassified
// FetchFailed row carries becomes MonitorFailureOther, and any other value outside the set becomes
// MonitorFailureUnknown. Callers use the result as a log value and metric label, so it must never
// pass an arbitrary string through.
func NormalizeMonitorFailureClass(c MonitorFailureClass) MonitorFailureClass {
	switch c {
	case MonitorFailureAuth, MonitorFailureThrottle, MonitorFailureUpstream5xx,
		MonitorFailureDecode, MonitorFailureNoReport, MonitorFailureOther:
		return c
	case "":
		return MonitorFailureOther
	default:
		return MonitorFailureUnknown
	}
}

// FlightRange is one contiguous span of scheduled calendar days: StartDate through EndDate,
// both inclusive, as YYYY-MM-DD in the platform's own (account-local) days. EndDate is empty for
// an open-ended span, which can only be the last range of a set.
type FlightRange struct {
	StartDate string
	EndDate   string
}

// LinkedIn creative serving states (#874): the stable vocabulary LinkedInCreativeStatus.State and
// the per-state counts of LinkedInCreativeReview use. A creative's state is the first that applies:
//   - serving: isServing is true.
//   - rejected: LinkedIn's review rejected it (review.status REJECTED, or the REJECTED hold).
//   - paused: the advertiser stopped it (the STOPPED hold, or intendedStatus PAUSED or DRAFT); it
//     would not serve once a review or hold below cleared either.
//   - in_review: LinkedIn has not finished with it (review.status PENDING or NEEDS_REVIEW, or the
//     UNDER_REVIEW or PROCESSING hold).
//   - held: LinkedIn holds it for a reason of its own (PROCESSING_FAILED, FORM_HOLD,
//     REFERRED_CONTENT_QUALITY_HOLD, JOB_POSTING_ON_HOLD, JOB_POSTING_INVALID).
//   - campaign_hold: only its campaign, campaign group or account holds it (a budget reached, a
//     date, an audience too small, an account hold).
//   - archived: intendedStatus ARCHIVED, CANCELED, PENDING_DELETION or REMOVED; it is out of the
//     campaign for good and does not decide the campaign's ServingState.
//   - unknown: isServing is absent, or false with no reason this service can read.
const (
	LinkedInCreativeServing      = "serving"
	LinkedInCreativeRejected     = "rejected"
	LinkedInCreativeInReview     = "in_review"
	LinkedInCreativeHeld         = "held"
	LinkedInCreativePaused       = "paused"
	LinkedInCreativeCampaignHold = "campaign_hold"
	LinkedInCreativeArchived     = "archived"
	LinkedInCreativeUnknown      = "unknown"
)

// LinkedIn campaign serving states (#874): LinkedInCreativeReview.ServingState, what keeps an
// ACTIVE campaign's ads off LinkedIn, if anything. The first that applies, over the campaign's
// creatives that are not archived:
//   - serving: at least one creative is serving.
//   - unknown: any creative's state is unknown.
//   - all_rejected: every one is rejected.
//   - ads_held: every one is rejected, in review or held by LinkedIn.
//   - campaign_hold: one is held only by its campaign, group or account.
//   - ads_paused: otherwise, which includes a campaign whose creatives are all archived: the
//     advertiser paused, left in draft or archived every ad LinkedIn would otherwise serve.
const (
	LinkedInServingStateServing      = "serving"
	LinkedInServingStateAllRejected  = "all_rejected"
	LinkedInServingStateAdsHeld      = "ads_held"
	LinkedInServingStateAdsPaused    = "ads_paused"
	LinkedInServingStateCampaignHold = "campaign_hold"
	LinkedInServingStateUnknown      = "unknown"
)

// LinkedInCreativeReview summarises one LinkedIn campaign's creatives by serving state (#874).
type LinkedInCreativeReview struct {
	// ServingState is the campaign's LinkedInServingState* value.
	ServingState string
	// Counts by LinkedInCreative* state, over every creative the finder listed for the campaign.
	Serving, Rejected, InReview, Held, Paused, CampaignHold, Archived, Unknown int
	// Creatives are the campaign's creatives that are neither serving nor archived, rejected first
	// then by state and id, at most MaxLinkedInCreativeStatuses of them; CreativesTruncated is
	// set when there were more.
	Creatives          []LinkedInCreativeStatus
	CreativesTruncated bool
}

// MaxLinkedInCreativeStatuses bounds LinkedInCreativeReview.Creatives, so a campaign with many
// creatives keeps the monitor response small. The counts still cover every creative.
const MaxLinkedInCreativeStatuses = 20

// MaxLinkedInReasonTokens bounds each list of LinkedIn enum values one LinkedInCreativeStatus
// carries (rejection reasons, serving holds). LinkedIn documents 21 serving hold reasons.
const MaxLinkedInReasonTokens = 25

// LinkedInCreativeStatus is one LinkedIn creative that is not serving (#874): stable fields this
// service derives, each beside the raw LinkedIn value it came from.
type LinkedInCreativeStatus struct {
	// CreativeID is the creative's numeric id (the tail of urn:li:sponsoredCreative:<id>).
	CreativeID string
	// State is its LinkedInCreative* state.
	State string
	// ReviewStatus is review.status mapped to pending, approved, rejected, needs_review, or other
	// for a value this service does not know; "" when LinkedIn returned no review (a DRAFT
	// creative, or a response that omits it). ReviewStatusRaw is the value as LinkedIn sent it.
	ReviewStatus    string
	ReviewStatusRaw string
	// RejectionReasons are review.rejectionReasons as LinkedIn sent them (e.g.
	// MISLEADING_CLAIMS), in its order, at most MaxLinkedInReasonTokens.
	RejectionReasons []string
	// IsServing is isServing as LinkedIn sent it, nil when absent.
	IsServing *bool
	// ServingHoldReasons are servingHoldReasons mapped to lower case (STOPPED -> stopped), or
	// other for a value this service does not know, index for index with ServingHoldReasonsRaw,
	// the values as LinkedIn sent them.
	ServingHoldReasons    []string
	ServingHoldReasonsRaw []string
	// IntendedStatus is intendedStatus as LinkedIn sent it (ACTIVE, PAUSED, DRAFT, ...), "" when
	// absent.
	IntendedStatus string
}

// AccountCampaignMetrics is one campaign row read live from a raw ad account (not from this
// service's own persisted Campaign rows) — the input the monitor rule engines act on.
//
// This is a DIFFERENT read path from CampaignMetrics: CampaignMetrics reads metrics for a
// campaign this service created and tracks; AccountCampaignMetrics reads EVERY campaign
// visible on the connected ad account, whether or not this service ever created it. That is
// why it carries its own name/status/budget fields rather than joining against a stored
// model.Campaign row.
type AccountCampaignMetrics struct {
	// PlatformCampaignID is the id the platform assigned to this campaign.
	PlatformCampaignID string
	// RecordedProjectID is set only on an account-wide (scope=account) read (#672): the project
	// this service records the campaign for, empty when none does (created outside LFX).
	RecordedProjectID string
	// Name is the campaign's platform-side name, unparsed.
	Name string
	// Status is the platform's own status string (e.g. "ENABLED"/"PAUSED" for Google,
	// "ACTIVE"/"PAUSED" for LinkedIn/Reddit, "ACTIVE"/"PAUSED" for Meta), passed through
	// verbatim rather than normalized to this service's own Campaign.Status vocabulary —
	// the monitor rule engines compare against the platform's own literal strings, exactly
	// as the BFF did.
	Status string
	// Spend is total cost in the account's currency over the requested window.
	Spend       float64
	Impressions int64
	Clicks      int64
	// Ctr is Clicks/Impressions * 100, 0 when Impressions is 0.
	Ctr float64
	// Conversions is a pointer for the same reason model.CampaignMetrics.Conversions is: nil
	// means this platform/row could not measure conversions, a non-nil 0 is a measurement.
	// Reddit leaves it nil on every row: its monitor read never asks for conversions, so it
	// has nothing to report. The port originally set a non-nil 0 there, copying the BFF
	// (linuxfoundation/lfx-self-serve#3020) — a measurement claim nothing behind it could
	// support.
	Conversions *float64
	// ConversionValue is Google Ads only (#818): metrics.conversions_value, the value of
	// Conversions in the account's currency. nil when the row carried none — absent, never a
	// fabricated 0 — and on every other platform's rows.
	ConversionValue *float64
	// PrimaryStatus and PrimaryStatusReasons are Google Ads only (#814): campaign.primary_status
	// (CampaignPrimaryStatusEnum: ELIGIBLE, LIMITED, LEARNING, ...) and its reasons, verbatim.
	// Status holds campaign.status, which is only ever ENABLED, PAUSED or REMOVED; whether Google
	// is limiting delivery is said here (#815). "" / nil when not read.
	PrimaryStatus        string
	PrimaryStatusReasons []string
	// SearchImpressionShare, SearchBudgetLostImpressionShare and SearchRankLostImpressionShare
	// are Google Ads Search campaigns only (#817): the metrics.search_* impression shares over
	// the window, as fractions 0–1. nil when not measured: any non-Search channel, any other
	// platform, or a share Google did not report.
	SearchImpressionShare           *float64
	SearchBudgetLostImpressionShare *float64
	SearchRankLostImpressionShare   *float64
	// BudgetDay is the daily budget in the account's currency, 0 when the campaign has none
	// (e.g. a LinkedIn/Meta campaign funded by TotalBudget instead).
	BudgetDay float64
	// TotalBudget is the lifetime/total budget in the account's currency, 0 when the
	// campaign is funded by BudgetDay instead.
	TotalBudget float64
	// StartDate/EndDate are the campaign's flight dates in the platform's own representation,
	// RFC 3339 date-only (YYYY-MM-DD), empty when the platform did not report one.
	StartDate string
	EndDate   string
	// SpendBeforeWindow is LinkedIn only: the campaign's spend from its start through the day
	// before the metrics window, in the account's currency. It is read only for a lifetime
	// budget with a daily cap and no end date that started before the window (#636), so the
	// rule engine can pace the window against what remains of the total rather than the whole
	// of it. nil when it was not read.
	SpendBeforeWindow *float64
	// CreativeCount is LinkedIn only: how many creatives the campaign holds, any status, from the
	// creatives finder (#693). It is read only for an ACTIVE campaign, and only when the
	// deployment opts in (LINKEDIN_ADS_MONITOR_CREATIVES_ENABLED), so the rule engine can raise
	// the HIGH "No ad creatives" item. nil when it was not read or the read failed: unknown, never
	// zero.
	CreativeCount *int
	// Leads and LeadFormOpens are LinkedIn only: lead gen form submissions (oneClickLeads) and
	// form opens (oneClickLeadFormOpens) over the window (#820). nil when the analytics read did
	// not report the metric for this campaign, including a campaign with no activity in the
	// window: not measured, never zero.
	Leads         *int64
	LeadFormOpens *int64
	// Engagement is LinkedIn only (#931): video, landing page, document and total engagement
	// counts, and reach and frequency, over the window. nil when the analytics read did not report
	// the campaign; its fields are nil on the same terms as Leads.
	Engagement *LinkedInEngagement
	// CreativeReview is LinkedIn only: whether the campaign's creatives are serving, and why not
	// (LinkedIn's review status and serving holds), read from the same creatives finder response
	// CreativeCount is counted from (#874). Set exactly when CreativeCount is set and above zero;
	// nil when it was not read or the read failed: unknown, never "serving".
	CreativeReview *LinkedInCreativeReview
	// AdsRejected and AdsPendingReview are Reddit and Meta: how many of the campaign's ads the
	// platform's review rejected (Reddit effective_status REJECTED, #858; Meta DISAPPROVED) or
	// still holds (Reddit PENDING_APPROVAL; Meta PENDING_REVIEW), and AdRejectionReasons the
	// distinct reasons of the rejected ones (Reddit rejection_reason; Meta ad_review_feedback
	// reason keys). Read only when the deployment opts in (REDDIT_MONITOR_AD_REVIEW_ENABLED,
	// META_MONITOR_AD_REVIEW_ENABLED). nil when it was not read or the read failed: unknown, never
	// zero.
	AdsRejected        *int
	AdsPendingReview   *int
	AdRejectionReasons []string
	// AdsWithIssues is Meta only: how many of the campaign's ads Meta reports WITH_ISSUES, and
	// AdIssueSummaries the distinct issues_info summaries of those ads (Meta brief E4). nil/empty
	// on the same terms as AdsRejected.
	AdsWithIssues    *int
	AdIssueSummaries []string
	// EffectiveStatus is Meta only: the campaign's effective_status (ACTIVE, PAUSED, DELETED,
	// ARCHIVED, IN_PROCESS, WITH_ISSUES; Meta brief E4). Status is the configured status, which
	// reads ACTIVE for a campaign Meta will not deliver. "" when not read.
	EffectiveStatus string
	// FlightRanges is X only: the days the campaign is actually scheduled on, as the union of its
	// line items' flights — sorted, disjoint, non-adjacent ranges of account-local calendar days.
	// StartDate/EndDate above are only the envelope of these (earliest start, latest end), which
	// counts any gap BETWEEN line items as scheduled; a rule engine that pacing- or
	// delivery-judges a window must use the ranges when they are set. Empty when the platform
	// does not report per-line-item flights or the campaign has none.
	FlightRanges []FlightRange
	// FlightLastDay is Reddit only: the last day (YYYY-MM-DD, UTC) the campaign can deliver on. A
	// Reddit campaign ends at an instant, and one ending at 00:00 delivers nothing on EndDate
	// itself, so the rule engine paces through this day while EndDate stays the date a person
	// chose (#1235). Not on the API. "" when there is no end, and on every other platform.
	FlightLastDay string
	// MetricsWindowStart/MetricsWindowEnd are Meta only: the Insights `time_range` (YYYY-MM-DD,
	// both inclusive) the row's Spend covers — the bounds the read SENT, the same on every row of
	// one read. Meta's rule engine paces against exactly these days rather than re-deriving a
	// window from a clock of its own, which a request crossing UTC midnight would put one day
	// away from the spend. Empty for every other platform.
	MetricsWindowStart string
	MetricsWindowEnd   string
	// PacingUnknown is true when pacing could not be computed at all: either the flight dates
	// were unavailable (e.g. Google Ads rows this port does not schedule-bound, or a platform
	// row with no runSchedule/start_time), or the campaign has no usable budget to pace
	// against. A rule engine MUST NOT compute a pacing percentage
	// against a fabricated flight window when this is true — it must report pacing as
	// unknown, mirroring the same "absent, not defaulted" contract as
	// CampaignSettingsReadback's `unknown` verdict.
	PacingUnknown bool
	// IsSearchChannel is Google Ads only: true when campaign.advertising_channel_type is
	// SEARCH (false for DEMAND_GEN, PERFORMANCE_MAX, VIDEO, DISPLAY and every other platform). The BFF derives
	// its equivalent "isSearch" flag by parsing the campaign NAME through a naming-convention parser
	// (parseCampaignName(name).adFormat.toLowerCase().includes('search')) — this port reads
	// the channel type field directly instead of re-implementing that naming convention
	// parser. This is a disclosed, deliberate deviation (not a preserved bug): for any
	// campaign actually named per the convention the two derivations agree, and this port
	// avoids depending on an unported string-parsing helper for a boolean that GAQL already
	// answers authoritatively. Always false for LinkedIn/Meta/Reddit rows.
	IsSearchChannel bool
	// FetchFailed marks a row some part of whose upstream data could not be trusted. WHICH part is
	// not recorded, and it is NOT always the metrics. The shapes it takes include: a per-campaign
	// metrics call that failed outright (Reddit's per-campaign report fetch), in which case the
	// numeric metrics fields are left at their zero value; a metrics row that came back but would
	// not parse — Meta's row in its one account-level insights read, whose metrics are then zero
	// while a campaign-level budget set earlier from the campaign list, if the campaign has one,
	// may still be real (the ad-set budget fallback is skipped for such a row, so a budget held on
	// ad sets is not applied to this row and reads as absent), and a Google Ads GAQL row. Google is
	// expected to return one aggregated row per campaign, but the client sums any repeated rows for
	// a campaign rather than rely on that, so if one of several rows fails, the others'
	// contribution stays: real but incomplete delivery. If the campaign's only row fails,
	// Impressions, Clicks and Spend stay zero and Conversions stays nil (absent, not a measured
	// zero). Zero or partial, those metrics are unsuitable for pacing and action-item evaluation.
	// Further shapes: a present-but-unparseable budget read alongside otherwise-good metrics
	// (Google Ads' campaign_budget.amount_micros, LinkedIn's dailyBudget/totalBudget, Meta's
	// daily_budget/lifetime_budget, Microsoft Ads' and X's budget fields), in which case
	// Impressions/Clicks/Spend may be genuinely non-zero while only BudgetDay/TotalBudget is
	// untrusted; an unreadable flight (X); and an unparseable spend alone while impressions and
	// clicks are real (LinkedIn's costInLocalCurrency). Treat that as examples, not a closed set:
	// every platform client sets this flag and each has its own partial cases, so a text that
	// enumerates them by platform goes stale — which is what #219 is about. Whatever the cause,
	// this is the status marker the migration spec calls for: a consumer can tell "the platform
	// authoritatively reported zero" from "this service could not read this row's data" — the same
	// distinguishability CampaignSettingsReadback's `unknown` verdict exists to preserve. Renderers
	// MUST check this before treating any of this row's fields, zero or not, as a fully trusted
	// reading.
	FetchFailed bool
	// FailureClass is why FetchFailed is set, from the platform client that saw the failure;
	// empty when FetchFailed is false, and empty on a Google Ads row (see MonitorFailureClass).
	// Internal only: logged and counted by the service layer, never returned in the response.
	FailureClass MonitorFailureClass
	// CampaignURL is Google Ads only: a direct link to the campaign in the Google Ads UI,
	// matching the BFF's buildGoogleAdsUrl(campaignId) =
	// "https://ads.google.com/aw/campaigns?campaignId=<id>". Empty for every other platform's
	// rows, and for a Google row with no PlatformCampaignID.
	CampaignURL string
}

// AccountMonitorActionItem is one rule-engine finding for a single campaign (or, on
// platforms whose rule engine emits account-wide items, the whole account). The engines live
// in internal/service/rules/monitor_*.go and share their pacing ladder, priority ordering and
// budget-less handling through monitor_shared.go; the quirks each one carried over from its
// BFF source were fixed rather than preserved — see that package's doc comments and
// docs/knowledge/architecture/account-monitor-endpoints.md for the list. What remains
// genuinely per-platform is the rule set itself and the thresholds that carry a stated reason
// (Meta's higher CTR baseline, the per-platform clicks-without-conversions floors).
type AccountMonitorActionItem struct {
	// CampaignID is the platform campaign id the item is about. Empty for an account-wide
	// item (none of the four ported engines currently emit one, but the field exists so a
	// future account-wide rule does not need a shape change).
	CampaignID string
	// EmailID is set by the HubSpot email monitor only: the HubSpot marketing-email id the item
	// is about. There CampaignID is this service's campaign UUID (an A/B variant shares its
	// parent's), so EmailID is what joins a finding to its row. Empty on every ad monitor.
	EmailID string
	// CampaignName is the campaign's platform-side name, carried alongside CampaignID so a
	// renderer never needs to re-join against the row list.
	CampaignName string
	Priority     MonitorPriority
	Issue        string
	Action       string
}

// AccountMonitorTotals is the aggregate the monitor response reports next to
// the per-campaign rows.
//
// On a project-scoped read, the sum of exactly those rows, on every platform
// (service.monitorTotals). The account-wide read (scope=account) is the exception (#784): it lists
// only the campaigns enabled now, and its spend, impressions, clicks, conversions and
// UnmeasuredCampaigns are the account's whole delivery (AccountDeliveryTotals), so its KPI strip
// matches the platform's own UI; CampaignCount stays the row count there. Reddit's
// port originally took its totals from a SEPARATE account-level metrics call, the way
// reddit-ads.service.ts's getRedditAnalytics does, and that call is unfiltered: it covers
// every campaign on the account, including ones the monitor's own status filter excludes from
// the rows. So the totals and the rows described different populations, with nothing in the
// response saying so — and CampaignCount, taken from the row count, already contradicted the
// spend it sat beside. Summing the rows makes the aggregate and the list agree by
// construction. See linuxfoundation/lfx-self-serve#3022.
type AccountMonitorTotals struct {
	Spend       float64
	Impressions int64
	Clicks      int64
	// Conversions is a pointer for the same reason AccountCampaignMetrics.Conversions is, and
	// it has to be: nil means no row in the sum reported a conversion measurement, which is
	// not the same claim as a measured 0. Reddit makes that distinction load-bearing — since
	// linuxfoundation/lfx-self-serve#3020 its rows carry nil rather than a hardcoded 0, so a
	// float64 here would rebuild at the aggregate exactly the false measurement that fix
	// removed from every row.
	Conversions *float64
	// ConversionValue is the summed value of the rows' conversions (#818), nil when no row in the
	// sum reported one — for the same reason Conversions is a pointer.
	ConversionValue *float64
	CampaignCount   int
	// UnmeasuredCampaigns is how many of the CampaignCount rows are FetchFailed (#218). The sums
	// above include those rows at whatever they carry — zero, or partial delivery, for a row whose
	// metrics could not be fully read — so a non-zero count says the totals may understate the
	// account: by up to this many campaigns' delivery. It is an upper bound, not an exact count of
	// rows missing from the sum, because FetchFailed also marks a row whose budget or flight alone
	// was unreadable while its metrics were read and summed (Google Ads, LinkedIn, Meta, Microsoft
	// Ads, X). PacingUnknown alone does NOT count a row: every FetchFailed row also carries it (the
	// rule engines' fetchFailedRow), but most PacingUnknown rows — no budget, no flight — had their
	// delivery read in full. 0 means every row in the sum was fully read.
	UnmeasuredCampaigns int
}

// AccountMonitorRow wraps one AccountCampaignMetrics with rule-engine output, in the shape
// design/connection.go's AccountMonitor result type returns to the caller. Kept separate
// from AccountCampaignMetrics itself so a dispatcher's ListAccountCampaignMetrics can return
// bare metrics rows (its actual contract — see AccountMetricsReader) while the service layer
// owns attaching each row's action items, exactly the same split GetBriefMetrics uses
// between the metrics fan-out and its own pacing calc.
type AccountMonitorRow struct {
	Metrics AccountCampaignMetrics
	// PacingPct is a percentage (spend / expected-spend * 100). Kept as float64, NOT int:
	// Google/Meta/Reddit's ported formulas all Math.round() this value before comparing it
	// against their thresholds, but LinkedIn's does not — linkedin-ads.service.ts computes
	// `(analytics.spend / expectedSpend) * 100` and uses it unrounded for both the label
	// comparison and the displayed value. Rounding here for every platform would silently
	// change which side of a threshold a fractional LinkedIn pacing percentage falls on, so
	// Google/Meta/Reddit's rule engines round to an integral float64 themselves and
	// LinkedIn's leaves it fractional, exactly as each did upstream.
	PacingPct   float64
	PacingLabel MonitorPacingLabel
}

// AccountMonitorRead is what a live-read platform's dispatcher hands the account monitor: the
// campaign rows, and the ad account's currency when the platform reported one in the reads the
// monitor already makes (service.AccountMonitorReader).
type AccountMonitorRead struct {
	// Rows carries every campaign the read returned, with the same contract as
	// AccountMetricsReader.ListAccountCampaignMetrics' result: non-nil, a fetch failure marked
	// on its row rather than zeroed.
	Rows []AccountCampaignMetrics
	// Currency is the ad account's ISO 4217 code — the currency every Spend, BudgetDay and
	// TotalBudget in Rows is denominated in, unconverted — or "" when the platform did not
	// report one this service can vouch for. Always passed through NormalizeCurrencyCode.
	Currency string
	// AccountTotals is the account's whole delivery over the window, read before any status
	// filter (#784), or nil when the dispatcher has no account-level figure. Only the account-wide
	// read (scope=account) publishes it; the orchestrator drops it from every other read.
	AccountTotals *AccountDeliveryTotals
	// Window is the calendar window the read's metrics cover, set by a dispatcher whose
	// account-level totals come from a second call (service.AccountDeliveryTotalsReader), so that
	// call reads exactly the same days rather than resolving its own window from a clock that may
	// have crossed midnight in between. nil when the dispatcher does not report it.
	Window *MonitorWindow
}

// MonitorWindow is a monitor read's calendar window: its first and last day, inclusive, as
// UTC-midnight dates.
type MonitorWindow struct {
	Start time.Time
	End   time.Time
}

// NewMonitorWindow is the house account-monitor window for days ending on the day of now (UTC):
// days-1 days before through that day, inclusive.
func NewMonitorWindow(now time.Time, days int) MonitorWindow {
	end := now.UTC()
	end = time.Date(end.Year(), end.Month(), end.Day(), 0, 0, 0, 0, time.UTC)
	return MonitorWindow{Start: end.AddDate(0, 0, -(days - 1)), End: end}
}

// AccountDeliveryTotals is what an ad account delivered over the monitor's window across EVERY
// campaign that delivered, whatever its status now (#784). The account-wide monitor lists only the
// campaigns enabled now (#751), but its totals must match what the platform's own UI shows for the
// account and window, so they come from this figure, not from the listed rows. Each dispatcher
// takes it from data its read already holds where that covers every campaign (an account-level
// pivot or insights read, a report scoped to the account), or from one account-level query where
// it does not; see docs/knowledge/architecture/account-monitor-endpoints.md for each platform.
type AccountDeliveryTotals struct {
	Spend       float64
	Impressions int64
	Clicks      int64
	// Conversions is nil when no campaign in the sum reported a conversion measurement, as
	// AccountMonitorTotals.Conversions is.
	Conversions *float64
	// ConversionValue is the value of those conversions in the account's currency (#818), nil when
	// no campaign in the sum reported one. Google Ads only for now; nil on every other platform.
	ConversionValue *float64
	// Unmeasured counts the campaigns whose delivery the sums above could not fully read (a row
	// the platform returned that would not parse). Non-zero means the totals may understate the
	// account.
	Unmeasured int
	// Source names where the figure came from, for the account-wide read's log line.
	Source string
	// Currency is the account's ISO 4217 code as the account-level read reported it, "" when it
	// carried none. It labels the totals only when no listed campaign named the currency.
	Currency string
}

// Add folds one campaign's delivery into t. conversions nil adds nothing to Conversions.
func (t *AccountDeliveryTotals) Add(spend float64, impressions, clicks int64, conversions *float64) {
	t.Spend += spend
	t.Impressions += impressions
	t.Clicks += clicks
	if conversions != nil {
		if t.Conversions == nil {
			v := 0.0
			t.Conversions = &v
		}
		*t.Conversions += *conversions
	}
}

// AddConversionValue folds one campaign's conversion value into t.ConversionValue, which stays nil
// until a value is added.
func (t *AccountDeliveryTotals) AddConversionValue(v float64) {
	if t.ConversionValue == nil {
		z := 0.0
		t.ConversionValue = &z
	}
	*t.ConversionValue += v
}

// NormalizeCurrencyCode returns code when it is shaped like an ISO 4217 alphabetic code — exactly
// three ASCII upper-case letters — and "" otherwise. Nothing is trimmed or case-folded: a value a
// platform sent in any other shape is not a code this service can vouch for, and the account
// monitor's currency is absent rather than guessed. It does not check the code against the ISO
// 4217 list: a well-shaped code a platform reports is passed through.
func NormalizeCurrencyCode(code string) string {
	if len(code) != 3 {
		return ""
	}
	for i := 0; i < 3; i++ {
		if code[i] < 'A' || code[i] > 'Z' {
			return ""
		}
	}
	return code
}
