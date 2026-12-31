// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/sync/errgroup"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/indexer"
)

// maxParallelDispatch bounds concurrent provider dispatches ACROSS THE PROCESS.
//
// Not "per-platform", which an earlier version of this comment said and which is wrong in the
// direction that matters: the semaphore below is a single process-wide channel with NO
// per-provider partition, so all five slots can be the SAME provider. Reading it as a
// per-platform limit understates the concurrency by a factor of five, and a memory bound was
// once sized against that misreading — five simultaneous Meta dispatches each holding their
// creative assets, against a per-dispatch cap that assumed it was the only one.
// dispatch.MaxConcurrentVariantAssetBytes is the aggregate that now covers it.
const maxParallelDispatch = 5

// CancelGracePeriod is how long Shutdown waits, after cancelling in-flight runs
// on a drain timeout, for them to unwind before it returns (and the pool closes).
// A run cancelled at the drain deadline may, in its worst case, still owe TWO
// detached writes that must complete before the pool closes: persisting a
// just-created upstream campaign (persistResultTimeout) and then writing the
// terminal job status (jobFinalizeTimeout). Sizing the grace to cover both (plus a
// second of slack) keeps the documented invariant honest — both detached writes
// fit inside the grace window rather than racing the pool close. (In practice both
// are single-row statements that finish in milliseconds; the ceilings only bound a
// pathological hang.)
const CancelGracePeriod = jobFinalizeTimeout + persistResultTimeout + time.Second

// claimReleaseTimeout bounds the best-effort pending-claim cleanup, which runs on
// a context detached from the (possibly-cancelled) dispatch context.
const claimReleaseTimeout = 5 * time.Second

// campaignStatusPending is the status of a bare single-flight claim row that has no
// upstream campaign yet. The idempotency fast path must NOT treat a row as a completed
// success just because it carries an upstream id — reuse is gated on a TERMINAL status
// (see isReusableCampaign), not merely on a non-empty id.
const campaignStatusPending = "pending"

// partialOrphanStatuses are the dispatcher-set statuses that describe a RETAINED
// PARTIAL orphan — the upstream campaign was NOT fully created (only a sub-resource
// like the campaign group exists, or the create is ambiguous). The orchestrator
// PRESERVES these on the persisted row (rather than flattening every partial to
// "pending") so the row surfaces WHAT went wrong, and treats them as NON-reusable so a
// retry re-attempts the incomplete create.
// The two literals are exported from the model package (as
// CampaignStatusGroupCreated/CampaignStatusUnconfirmed) so the postgres repo's delete
// guard can share this vocabulary; referenced here rather than re-spelled so the two
// definitions cannot drift apart.
var partialOrphanStatuses = map[string]bool{
	model.CampaignStatusGroupCreated: true,
	model.CampaignStatusUnconfirmed:  true,
}

// preservableErrorStatuses are the dispatcher-set statuses that are PRESERVED on the
// retained-error path rather than flattened to "pending". Two categories:
//   - the partial-orphan statuses above (non-reusable; a retry reconciles), and
//   - created_degraded: the campaign WAS created (a re-dispatch can't repair a degraded
//     sub-step like a short creative count), so it is preserved AND reusable.
//
// This is a CLOSED allowlist, not "any non-empty status": an arbitrary success-looking
// status (e.g. a plain "active" returned when a later step like ad-group creation
// failed) is NOT preserved — that campaign is incomplete and must stay a 'pending'
// reconcilable orphan, not be reused as complete. created_degraded mirrors the dispatch
// package's campaignStatusCreatedDegraded; the group_created/unconfirmed literals are
// drift-guarded by TestPartialOrphanStatusValues in the dispatch package.
var preservableErrorStatuses = map[string]bool{
	model.CampaignStatusGroupCreated:    true,
	model.CampaignStatusUnconfirmed:     true,
	model.CampaignStatusCreatedDegraded: true,
}

// isReusableCampaign reports whether an existing campaign row is a completed upstream
// campaign safe to reuse idempotently. It must carry an upstream id AND be in neither
// the bare-claim status (pending) nor a retained-partial-orphan status
// (group_created/unconfirmed): a row with an empty id (never created), a pending claim,
// or a partial orphan is NOT reused. Non-reuse means the fast path does not report a
// false success — the retained claim then wins the unique-claim conflict on a later
// dispatch and returns "reconciliation required" rather than blind-re-dispatching (which
// could double-create); the row is auto-resumed only once resume support lands
// (LFXV2-2665). Any other non-empty status WITH an id is a completed campaign (created /
// created_degraded / a future terminal status), preserving the original "has id and
// isn't a non-terminal claim/orphan" reuse semantics.
func isReusableCampaign(c *model.Campaign) bool {
	return c != nil &&
		c.PlatformCampaignID != "" &&
		c.Status != campaignStatusPending &&
		!partialOrphanStatuses[c.Status]
}

// dispatchQueueTimeout bounds how long a platform waits for a semaphore slot
// before it's recorded as failed. Without it, a large backlog could keep a job
// queued longer than staleJobCutoff, so the recovery sweep would wrongly fail a
// still-live job. Kept comfortably below staleJobCutoff (15m) even added to
// providerCallTimeout and the finalize write, so a job that is actually
// progressing always reaches a terminal state before it could look stuck.
const dispatchQueueTimeout = 10 * time.Minute

// providerCallTimeout bounds a single provider Dispatch call. The dispatch
// context is otherwise only cancelled at shutdown, so a provider call that hangs
// (unresponsive upstream, dropped connection with no client timeout) would leave
// its job "running" forever and permanently occupy one of the maxParallelDispatch
// semaphore slots. This ceiling guarantees the slot and job are released.
//
// It is a DELIBERATE fail-fast ceiling, NOT the sum of a client's worst-case retry
// policy. Real create flows complete in well under a minute; a client's full 429
// backoff ceiling can exceed this (e.g. the reddit client's worst-case single-create
// wait is ~7m: retryMax*maxRetryWait + attempt timeouts), so on sustained throttling
// this cap truncates the client's best-effort retries and the create is returned as a
// retained partial that the reconcile path handles — preferred over letting one
// throttled create hold a semaphore slot for many minutes. Raising this to cover a
// client's full worst case is NOT free: dispatchQueueTimeout (10m) + providerCallTimeout
// must stay comfortably below staleJobCutoff (15m) so the stale sweeper never fails a
// still-progressing job — 10m + 7m would break that. Rebalancing the queue/stale budget
// to honor the full per-client worst case is an infra-owned timeout review, tracked
// separately.
const providerCallTimeout = 2 * time.Minute

// toggleCallTimeout bounds the SYNCHRONOUS status-toggle platform call, which runs on the
// HTTP request goroutine (unlike the async dispatch above). Without it, a cascade of
// sequential PATCHes — each with its own retry budget — could exceed the server's
// DefaultWriteTimeout, so the platform + DB would change but the response could no
// longer reach the caller (a silent "did it apply?" for the operator).
//
// The requirement is stated as a RELATIONSHIP rather than a repeated figure: this must stay
// comfortably under constants.DefaultWriteTimeout so a failed toggle still returns an error the
// client receives. Naming the number here meant this comment said 60s after the write budget was
// raised to 120s — a stale figure that a reader sizing the next timeout would have trusted. On
// timeout the platform call is cancelled and surfaces as UNCONFIRMED (verify/retry).
const toggleCallTimeout = 45 * time.Second

// metricsCallTimeout bounds the SYNCHRONOUS metrics-read platform call, which — like the
// status toggle above — runs on the HTTP request goroutine. A read has no cascade to child
// resources (unlike a toggle, which may sequence PATCHes across a campaign's children), so
// it needs less headroom than toggleCallTimeout while still leaving room under the server's
// DefaultWriteTimeout.
const metricsCallTimeout = 20 * time.Second

// settingsCallTimeout bounds the SYNCHRONOUS settings-readback platform call, which — like
// the metrics read — runs on the HTTP request goroutine and is a pure read with no cascade
// to child resources, so it takes the same ceiling for the same reasons.
const settingsCallTimeout = 20 * time.Second

// budgetWriteCallTimeout bounds the SYNCHRONOUS budget-write platform call, which runs on
// the HTTP request goroutine. It takes toggleCallTimeout's ceiling rather than the readers',
// because it is a MUTATION and shares the toggle's failure mode: the adapter may read the
// budget's current shape before mutating it (the shared-budget guard requires that), so the
// call is a sequence and not a single request.
//
// Stated as the same RELATIONSHIP toggleCallTimeout states, and for the reason given there:
// it must stay comfortably under constants.DefaultWriteTimeout so a failed write still
// returns an error the client receives. A timeout here surfaces as UNCONFIRMED, which on
// this path means the operator must check the budget upstream before retrying — a budget
// applied twice is money.
const budgetWriteCallTimeout = 45 * time.Second

// bidWriteCallTimeout bounds the SYNCHRONOUS bid-write platform call. It IS the budget write's
// ceiling, for the budget write's reasons: a read of the governing bid strategy and ad group
// precedes the mutate, so the call is a sequence, and a timeout surfaces as UNCONFIRMED.
const bidWriteCallTimeout = budgetWriteCallTimeout

// accountsCallTimeout bounds the SYNCHRONOUS account-listing platform call, which — like
// metrics and toggle — runs on the HTTP request goroutine. Account discovery is a pure read
// with no cascade, so it can use the same ceiling as metrics reads.
const accountsCallTimeout = 20 * time.Second

// emailSearchCallTimeout bounds the SYNCHRONOUS marketing-email search. It is NOT
// accountsCallTimeout any more, because the work is not comparable: a filtered search reads up
// to hubspot's maxFilteredPages (20) pages SEQUENTIALLY, and against the live LF portal that
// walk measured 15-16s on its own -- so a 20s ceiling failed real searches whenever HubSpot was
// a little slow (observed: a template search answered 503 "could not be completed" and the
// identical retry succeeded). 40s leaves the walk room while staying under the BFF's own 45s
// budget for this route, so the service still answers before the caller gives up.
const emailSearchCallTimeout = 40 * time.Second

// imageUploadCallTimeout bounds the SYNCHRONOUS image upload to a platform's file store. The body
// is at most 2 MiB, so the transfer itself is quick; the ceiling sits just above the HubSpot
// client's own 30s request timeout so the client's verdict arrives first and is the one reported.
const imageUploadCallTimeout = 35 * time.Second

// upstreamPresenceTimeout bounds the one read a reuse makes to ask whether its upstream object
// still exists (UpstreamPresenceChecker). A reuse used to answer from the database alone, so this
// is the whole of the latency it adds; past it the row is reused as before.
const upstreamPresenceTimeout = 15 * time.Second

// adoptLookupTimeout bounds the SYNCHRONOUS pre-bind platform lookup: the same kind of call as
// metrics and account discovery, so the same ceiling. Far below the dispatch budget because
// nothing here creates anything upstream for a longer wait to resolve.
const adoptLookupTimeout = 20 * time.Second

// preflightCallTimeout bounds the SYNCHRONOUS create pre-check, which runs on the HTTP request
// goroutine before the 202. It is a single platform read plus a credential lookup, so it takes a
// tighter ceiling than the paginated discovery reads: it sits in front of every create and its
// whole value is that it costs the caller almost nothing. Timing out is not a failure of the
// create -- the pre-check fails open.
const preflightCallTimeout = 10 * time.Second

// jobFinalizeTimeout bounds the terminal job-status write, which runs on a
// context detached from the dispatch context so a cancelled run still reaches a
// terminal state instead of being stuck queued/running.
const jobFinalizeTimeout = 10 * time.Second

// persistResultTimeout bounds the post-provider persistence upsert that records a
// successfully-created upstream campaign. Like the finalize write it runs on a
// context DETACHED from the dispatch context: once the provider has created the
// paid resource upstream, persisting its id must not be abandoned merely because
// Shutdown cancelled the dispatch context — that would lose the record of a
// campaign that WAS created (an unreconcilable orphan). It is kept well below
// CancelGracePeriod so it completes within the shutdown grace window and can never
// itself hang shutdown. Kept modest (and below jobFinalizeTimeout) so the sum of
// both detached writes fits within CancelGracePeriod without pushing
// ContainerCloseTimeout past the overall shutdown budget (asserted in container
// init()).
const persistResultTimeout = 5 * time.Second

// PlatformDispatcher creates a campaign on one ad platform. Implementations are
// the per-provider adapters (added as those integrations land); the
// orchestrator is agnostic to them.
type PlatformDispatcher interface {
	// Dispatch creates a campaign on the platform and returns the resulting
	// campaign row (platform_campaign_id, status, result populated).
	Dispatch(ctx context.Context, brief *model.CampaignBrief, platform model.Provider, config json.RawMessage) (*model.Campaign, error)
}

// UpstreamPresenceChecker is an OPTIONAL dispatcher capability: say whether the platform object a
// COMPLETED campaign row points at has been deleted on the platform since it was created.
//
// It serves any platform whose completed row a plain create reuses: an object someone deleted
// upstream -- a HubSpot email draft removed in HubSpot, a Google Ads campaign removed in Google Ads
// (#737) -- otherwise left the brief unable to create another, and every retry answered "reused"
// with an id that no longer resolves. HubSpot and Google Ads implement it today. See
// retireIfGoneUpstream for how the orchestrator acts on the answer, and nextVersionAfterRetire for
// how a versioned slot numbers the replacement.
//
// Only a DEFINITE absence is (true, nil). Anything the platform could not settle -- an unreadable
// connection, a token for another account, a 5xx or a timeout -- is an error, and the caller keeps
// reusing the row: a duplicate is the failure the reuse exists to prevent.
type UpstreamPresenceChecker interface {
	UpstreamGone(ctx context.Context, projectID string, c *model.Campaign) (bool, error)
}

// RetainedPartialResumer is an OPTIONAL dispatcher capability (#898): it says whether a plain
// retry of this config may take over a RETAINED PARTIAL, the pending row a failed create left
// with its upstream campaign id, and finish that campaign instead of answering "reconciliation
// required". Only the Google Ads dispatcher implements it, and only for a Display create with
// GOOGLE_ADS_DISPLAY_RESUME_ENABLED on (#839); everything else keeps today's answer. See
// reclaimRetainedPartial for what the orchestrator does with a yes.
//
// A yes only lets the retry reach the dispatcher. The dispatcher must still prove upstream that
// the campaign is the one it can finish, and must write only to the campaign the row holds:
// the row's id is reserved on the claim already, so model.DispatchCampaignReservation refuses
// any other id before a write.
type RetainedPartialResumer interface {
	ResumesRetainedPartial(config json.RawMessage, c *model.Campaign) bool
}

// StatusToggler is an OPTIONAL dispatcher capability: pause/resume an existing campaign on
// the platform. Not every platform's dispatcher implements it (see the status-toggle roadmap
// in the architecture doc), so the orchestrator type-asserts for it rather than adding it to
// PlatformDispatcher — a dispatcher that doesn't implement it yields a clean "not supported"
// error (ErrToggleUnsupported → 400).
type StatusToggler interface {
	// ToggleStatus sets the platform campaign's run state. status is
	// model.CampaignRunActive or model.CampaignRunPaused. Returns nil only when the
	// platform confirms the change. campaign is the persisted row so an adapter can reach
	// any child ids it stored at creation (e.g. Reddit persists the ad group + ad ids in
	// Result and must cascade the status to them; a single-node platform like Meta/LinkedIn
	// ignores it and toggles the campaign alone).
	ToggleStatus(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, status string) error
}

// MetricsReader is an OPTIONAL dispatcher capability: read live performance metrics for an
// existing campaign from the platform. Not every platform's dispatcher implements it, so —
// like StatusToggler — the orchestrator type-asserts for it rather than adding it to
// PlatformDispatcher; a dispatcher that doesn't implement it yields a clean "not supported"
// error (ErrMetricsUnsupported → 400). Unlike ToggleStatus this never mutates platform or DB
// state — it is a pure read, never persisted by the orchestrator.
type MetricsReader interface {
	// ReadMetrics fetches the platform campaign's metrics for window (a closed,
	// platform-agnostic vocabulary — see model.MetricsWindow). campaign is the persisted row
	// so an adapter can reach PlatformCampaignID and any child ids it needs to aggregate.
	ReadMetrics(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, window model.MetricsWindow) (*model.CampaignMetrics, error)
}

// SettingsReader is an OPTIONAL dispatcher capability: read a campaign's CURRENT
// configuration from the platform and compare it against what the campaign row recorded.
// Type-asserted like StatusToggler and MetricsReader, so a dispatcher without it yields a
// clean ErrSettingsReadbackUnsupported -> 400.
//
// This is the read MetricsReader cannot be. Metrics carry impressions, clicks, cost and
// CTR — none of which describe a campaign's CONFIGURATION — so no reading of them can tell
// an operator that the budget upstream is not the budget the row records.
//
// STRICTLY READ-ONLY, in two senses that are both load-bearing:
//
//   - it MUST issue no mutating call upstream. Nothing here may spend money, and an
//     implementation that "fixed" a divergence would be doing so with no operator
//     involvement and no record of the change.
//   - it MUST NOT write back onto the campaign row. The row records what the dispatch
//     ASKED FOR; replacing that with an observation would change the column's meaning,
//     diverge this platform's rows in shape from every sibling adapter's, and let one
//     transient bad read destroy the only record of the request.
type SettingsReader interface {
	// ReadSettings reads the live campaign configuration and returns it compared against
	// the persisted row. campaign is the persisted row, supplied so the adapter can reach
	// PlatformCampaignID and the recorded config it is comparing against.
	//
	// A field that could not be read must be reported ABSENT with an `unknown` verdict,
	// never defaulted to a zero or empty value — a fabricated "they match" is the exact
	// failure this capability exists to prevent.
	ReadSettings(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.CampaignSettingsReadback, error)
}

// BudgetWriter is an OPTIONAL dispatcher capability: change an existing campaign's budget
// ON THE AD PLATFORM. Type-asserted like StatusToggler and SettingsReader, so a dispatcher
// without it yields a clean ErrBudgetWriteUnsupported -> 400.
//
// This is SettingsReader's mirror, and the two are designed as a pair. SettingsReader makes
// a budget divergence legible; this is the only capability that can act on what it shows.
// Before it, an operator who opened Monitor, saw a campaign pacing over budget and clicked
// through to Optimize had exactly one action available — pause it.
//
// It MUTATES, which puts it in the small set with StatusToggler and KeywordActioner rather
// than with the readers, and it is the only one of the three that changes how much money is
// spent. Three rules follow from that and are not negotiable per-adapter:
//
//   - CONFIRM BEFORE PERSISTING. The row is updated by the CALLER only after this returns
//     nil, exactly as ToggleCampaignStatus works. An implementation must never report
//     success for a mutate whose outcome it could not confirm; an unconfirmed write is an
//     error whose message tells the operator to verify upstream before retrying, because a
//     budget applied twice is a real amount of money.
//
//   - REFUSE A SHARED BUDGET. Where a platform's budget can be attached to more than one
//     campaign, writing it through ONE campaign silently changes the others — including
//     campaigns this service does not own and the caller cannot see. That must be refused
//     with ErrBudgetShared, never written: from the adapter's own read before any mutate is
//     issued, or — where the platform enforces it too (Microsoft) — because the platform
//     DEFINITELY refused the mutate, confirming nothing was applied. Either way the sentinel
//     means "the platform is unchanged"; an outcome the platform did not confirm is never
//     ErrBudgetShared. See that sentinel for why an adopted campaign is the case this guard
//     exists for.
//
//   - ENFORCE THE ACCOUNT-IDENTITY INVARIANT AT LEAST AS STRICTLY AS ReadSettings DOES.
//     A platform campaign id is typically unique only within the account it was created
//     under, so acting on it through a re-pointed connection can reach ANOTHER account's
//     campaign. ReadSettings fails closed on absent provenance because the cost of getting
//     it wrong is a misleading report; here the cost is changing a stranger's ad spend, so
//     nothing about that guard may be relaxed on this path.
//
// It does NOT violate SettingsReader's read-only contract, and the distinction is worth
// stating because the two touch the same field. SettingsReader must not write the row
// because the row records what the dispatch ASKED FOR, and overwriting a request with an
// observation destroys the only record of the request. A budget write is a NEW REQUEST —
// the operator is asking for a different budget — so recording it is the column continuing
// to mean exactly what it already meant. The readback then compares live-against-requested
// as before, against a newer request.
type BudgetWriter interface {
	// WriteBudget sets the campaign's budget on the platform. campaign is the persisted
	// row, supplied so the adapter can reach PlatformCampaignID, the creation provenance
	// and any budget id it stored at creation.
	//
	// Returns nil ONLY when the platform confirmed the change. The caller persists the new
	// budget onto the row on nil and on nothing else.
	WriteBudget(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, budget model.BudgetChange) error
}

// BidWriter is an OPTIONAL dispatcher capability: change an existing campaign's MANUAL max
// cost-per-click bid ON THE AD PLATFORM. Type-asserted like BudgetWriter, so a dispatcher
// without it yields a clean ErrBidUnsupported -> 400.
//
// BudgetWriter's sibling, and bound by the same three non-negotiable rules — confirm before
// persisting, never report an unconfirmed write as success, and enforce the account-identity
// invariant at least as strictly as ReadSettings (a missing creating account is refused, not
// waved through). A bid moves money per click rather than per day, but it moves money.
//
// One rule is its own, and it is what makes the capability honest rather than merely
// successful:
//
//   - NEVER WRITE A BID THE PLATFORM WILL IGNORE, AND NEVER SWITCH STRATEGY. A manual bid
//     only means something under a bid strategy that reads it. Under an AUTOMATED strategy the
//     platform either ignores the value (a 200 that changed nothing a caller can observe) or —
//     on some platforms — treats the write as a request to move the campaign to manual
//     bidding. Both are wrong answers to "set my max CPC to X". An implementation must READ
//     the strategy that governs the bid first and refuse with ErrBidUnwritable when it is
//     automated or unreported; it must never send a strategy field itself.
//
// The bid is written AT THE LEVEL THE CREATE PATH PUT IT — for the platforms wired today, the
// ad group (Google Ads, Microsoft, Reddit), ad set (Meta) or line item (X) this service created
// for the campaign, named by the row's recorded result. A row recording none is refused rather
// than resolved by listing children upstream: choosing which of several to re-bid is a decision
// this endpoint does not make. A row recording SEVERAL is refused for the same reason — Google
// Ads is the first platform whose create path can record more than one ad group, and siblings
// carry independent bids, so there is no single bid the request names.
type BidWriter interface {
	// WriteBid sets the campaign's manual max CPC bid on the platform. campaign is the
	// persisted row, supplied so the adapter can reach PlatformCampaignID, the creation
	// provenance and the recorded ad group id.
	//
	// Returns nil ONLY when the platform confirmed the change. The caller persists the new
	// bid onto the row on nil and on nothing else. The adapter MAY update campaign.Result to
	// record what it reconciled while writing (Microsoft resolves an unconfirmed further ad
	// group by name); that change is persisted with the bid on nil, through the same
	// ReplaceCampaign that writes the result column, and dropped on any error.
	WriteBid(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, bid model.BidChange) error
}

// TargetingWriter is an OPTIONAL dispatcher capability (#666): REPLACE an existing campaign's
// audience targeting ON THE AD PLATFORM. Type-asserted like BidWriter, so a dispatcher without it
// yields ErrTargetingUnsupported -> 400. LinkedIn, Reddit (#903) and Meta (#981) implement it.
//
// BidWriter's rules apply: confirm before persisting, never report an unconfirmed write as
// success, and enforce the account-identity invariant before the write. LinkedIn's change is the WHOLE
// targeting, never a delta, because the platform's write replaces it wholesale; Reddit's and Meta's name
// members, a nil one is left as the platform holds it, and the adapter merges.
type TargetingWriter interface {
	// WriteTargeting replaces the campaign's targeting on the platform. Returns nil ONLY when the
	// platform confirmed it. The adapter MAY update campaign.ConfigSnapshot to record what it
	// sent; the caller persists that on nil, and drops it on any error.
	WriteTargeting(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, change model.TargetingChange) error
}

// TargetingReader is an OPTIONAL dispatcher capability (#851): read an existing campaign's CURRENT
// audience targeting from its ad platform, in TargetingWriter's request shape. Type-asserted like
// SettingsReader, so a dispatcher without it yields domain.ErrTargetingReadUnsupported -> 400.
// LinkedIn (#851), Reddit (#912) and Meta (#1248) implement it. STRICTLY READ-ONLY: nothing is written
// upstream or to the row.
type TargetingReader interface {
	ReadTargeting(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.CampaignTargetingReadback, error)
}

// ScheduleWriter is an OPTIONAL dispatcher capability (#873): change an existing campaign's END DATE
// ON THE AD PLATFORM. Type-asserted like TargetingWriter, so a dispatcher without it yields
// ErrScheduleUnsupported -> 400. LinkedIn, Reddit (#903), Google Ads (#925)
// and Meta (#979) implement it.
//
// BidWriter's rules apply: confirm before persisting, never report an unconfirmed write as
// success, and enforce the account-identity invariant before the write.
type ScheduleWriter interface {
	// WriteSchedule changes the campaign's end date on the platform. Returns nil ONLY when the
	// platform confirmed it (or already ended there). The adapter MAY update campaign.EndDate and
	// campaign.ConfigSnapshot to record it; the caller persists them on nil, and drops them on any
	// error.
	WriteSchedule(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, change model.ScheduleChange) error
}

// AccountLister is an OPTIONAL dispatcher capability: enumerate accessible ad accounts for a
// project's stored, encrypted connection. Not every platform's dispatcher implements it, so —
// like StatusToggler and MetricsReader — the orchestrator type-asserts for it rather than
// adding it to PlatformDispatcher; a dispatcher that doesn't implement it yields a clean
// "not supported" error (ErrAccountsUnsupported → 400). This is a pure read that never mutates
// platform or DB state.
type AccountLister interface {
	// ListAccounts enumerates the accessible ad accounts for a project's connection.
	// Returns a list of accessible accounts with minimal identifying information (ID and label).
	//
	// A successful call MUST return a NON-NIL slice, even when the credential reaches zero
	// accounts — return an empty slice, not nil. This deviates from the usual Go convention
	// that nil and empty are interchangeable, deliberately: the caller cannot otherwise tell
	// "the provider authoritatively has nothing for you" from an implementation that fell
	// through a branch and returned its zero values, and the two mean opposite things to an
	// operator choosing an account. ReadAccounts treats (nil, nil) as a contract violation
	// and converts it to a 503 rather than reporting an empty account list as fact.
	ListAccounts(ctx context.Context, projectID string, platform model.Provider) ([]model.AccessibleAccount, error)
}

// AccountMetricsReader is an OPTIONAL dispatcher capability: read every campaign visible on
// a raw ad account (not this service's own persisted Campaign rows) together with its
// metrics over an explicit `days` window, for the account-scoped "monitor" read endpoints.
// This ports the BFF's per-platform monitor data fetch (campaign-metrics.service.ts /
// linkedin-ads.service.ts / meta-ads.service.ts / reddit-ads.service.ts) — see
// internal/service/rules/monitor_*.go for the rule engines that consume the rows this
// returns.
//
// Not every platform's dispatcher implements it: like AccountLister and MetricsReader, the
// orchestrator type-asserts for it rather than adding it to PlatformDispatcher. A dispatcher
// that doesn't implement it yields a clean "not supported" error (ErrAccountMetricsUnsupported
// → 400). A pure read that never mutates platform or DB state.
//
// days is a plain integer (7..90), NOT a model.MetricsWindow — MetricsWindow is a closed
// 7-value enum that cannot express an arbitrary day count, and the BFF's own date-range math
// (resolveDateRange in campaign-metrics.service.ts, dateRangeParams in
// linkedin-ads.service.ts) computes an explicit range from days directly. Validating the
// 7..90 range is the SERVICE layer's job (connection_monitor.go), the same split every other
// handler uses between payload validation and dispatch.
type AccountMetricsReader interface {
	// ListAccountCampaignMetrics reads every campaign on accountID (scoped to platform via
	// the project's stored connection credential) with its metrics over the trailing `days`
	// days.
	//
	// A successful call MUST return a NON-NIL slice, even when the account has zero
	// campaigns — return an empty slice, not nil, for the same reason ListAccounts does:
	// ReadAccountCampaignMetrics treats (nil, nil) as a contract violation. A per-campaign
	// fetch failure (e.g. a metrics sub-call that failed for one campaign but not others)
	// MUST NOT be silently zeroed — set model.AccountCampaignMetrics.FetchFailed on that
	// row instead of fabricating a zero indistinguishable from a real one.
	ListAccountCampaignMetrics(ctx context.Context, projectID string, platform model.Provider,
		accountID string, days int) ([]model.AccountCampaignMetrics, error)
}

// AccountMonitorReader is AccountMetricsReader's read plus the ad account's currency, which the
// account-monitor response reports beside the amounts so a renderer can format them. An OPTIONAL
// capability, discovered by type assertion: ReadAccountCampaignMetrics prefers it when the
// dispatcher implements it and falls back to AccountMetricsReader (currency absent) when not.
//
// A separate interface rather than a change to ListAccountCampaignMetrics' result so a platform
// that cannot (or does not yet) report its currency keeps its reader unchanged.
//
// The trust boundary and row contract are AccountMetricsReader's exactly. The currency is
// best-effort on top of them: it comes from data the read already fetches (or one
// identity-checked account read), and a currency the platform did not report, or reported in a
// shape that is not an ISO 4217 code, leaves AccountMonitorRead.Currency "" — it never fails
// the read. A successful call MUST return a non-nil result with non-nil Rows.
type AccountMonitorReader interface {
	ReadAccountMonitor(ctx context.Context, projectID string, platform model.Provider,
		accountID string, days int) (*model.AccountMonitorRead, error)
}

// ScopedAccountMonitorReader is an OPTIONAL capability of an AccountMonitorReader on a shared
// account: the same read, but asking the platform only for the campaigns in campaignIDs, so the
// other foundations' campaigns cost no upstream calls (#659). ReadAccountCampaignMetrics uses it
// when the read is scoped; it still filters the rows itself afterwards, so an implementation that
// returns a row outside campaignIDs shows nothing extra. A non-nil empty campaignIDs reads none.
type ScopedAccountMonitorReader interface {
	ReadAccountMonitorIn(ctx context.Context, projectID string, platform model.Provider,
		accountID string, days int, campaignIDs map[string]bool) (*model.AccountMonitorRead, error)
}

// EnabledAccountMonitorReader is an OPTIONAL capability of an AccountMonitorReader: the same read,
// but asking the platform only for the campaigns enabled now (accountWideEnabledStatus), so the
// others cost no upstream calls (#1178). The account-wide read uses it, as it drops every other
// status anyway (keepEnabledAccountWideRows still filters the rows afterwards). An implementation
// must also be an AccountDeliveryTotalsReader or set AccountTotals: its rows leave out what the
// other campaigns delivered, so their sum is not the account's.
type EnabledAccountMonitorReader interface {
	ReadEnabledAccountMonitor(ctx context.Context, projectID string, platform model.Provider,
		accountID string, days int) (*model.AccountMonitorRead, error)
}

// AccountMonitorScoper is an OPTIONAL dispatcher capability, discovered by type assertion like
// AccountMonitorReader: it reduces the project's campaign scope to the upstream campaign ids that
// can be read under the monitored account (linuxfoundation/lfx-self-serve-ops#897).
//
// Implementing it is this codebase's record that the platform's ad account is SHARED across
// foundations (docs/architecture.md, "Account Tenancy"). An account read on such a platform
// returns every foundation's campaigns, so ReadAccountCampaignMetrics and
// ReadReportedAccountCampaigns keep only the rows whose ids this returns, and a platform that
// implements it never answers the monitor account-wide. A platform that does not implement it
// keeps the account-wide read.
//
// MonitorScopePrecheck runs FIRST, before the scope is read: the credential-free refusals the
// dispatcher's own monitor read would answer (a disabled monitor, a malformed accountID), so a
// 400 the platform's read promises does not turn into a 200 or a 409 depending on which campaigns
// the project happens to have recorded. It must not resolve a credential or call the platform.
//
// MonitorScopeForAccount's scope is never empty: the orchestrator answers an empty scope with an
// empty monitor before calling it. ANY entry recorded under an account other than accountID must
// fail the call with an error wrapping ErrCampaignAccountMismatch, never be dropped: a partly
// matching scope reduced to the matching ids would be reported as the project's whole picture.
type AccountMonitorScoper interface {
	MonitorScopePrecheck(accountID string) error
	MonitorScopeForAccount(scope []model.ProjectCampaignScope, accountID string) ([]string, error)
}

// MonitorProvenance classifies one recorded campaign against a monitored account (#672).
type MonitorProvenance int

const (
	// ProvenanceUnknown: the record does not say which account it was created under (written
	// before account stamping).
	ProvenanceUnknown MonitorProvenance = iota
	// ProvenanceMatch: the record says it was created under the monitored account.
	ProvenanceMatch
	// ProvenanceForeign: the record says it was created under a different account.
	ProvenanceForeign
)

// AccountMonitorProvenanceClassifier is an OPTIONAL dispatcher capability: classify one record's
// creation account against accountID with the same extractor and normalisation the platform's
// scoper uses, but WITHOUT that scoper's policy (Google, Reddit and X refuse an unknown record,
// LinkedIn drops it on the system row, Meta keeps it), so the account-wide monitor's row labels
// can rank records explicitly: a match first, else an unknown one, never a foreign one.
type AccountMonitorProvenanceClassifier interface {
	MonitorProvenanceOf(entry model.ProjectCampaignScope, accountID string) MonitorProvenance
}

// RecordedProjectsByID picks, per campaign id, the project that labels an account-wide monitor
// row (#672). candidates are in preference order per id (live first, else the latest binding).
// The first candidate classified ProvenanceMatch wins; failing that, the first ProvenanceUnknown
// one (still an LFX record of that id, and the label grants nothing, unlike project scoping,
// which fails closed on it); a ProvenanceForeign one never labels: on Reddit and X an id is unique
// only within an account. A nil classifier (a platform whose account is not shared) treats every
// candidate as a match.
func RecordedProjectsByID(candidates []model.RecordedCampaignOwner, classifier AccountMonitorProvenanceClassifier, accountID string) map[string]string {
	matched := make(map[string]string, len(candidates))
	unknown := make(map[string]string, len(candidates))
	for _, c := range candidates {
		id := c.PlatformCampaignID
		if _, done := matched[id]; done {
			continue
		}
		fit := ProvenanceMatch
		if classifier != nil {
			fit = classifier.MonitorProvenanceOf(c.ProjectCampaignScope, accountID)
		}
		switch fit {
		case ProvenanceMatch:
			matched[id] = c.ProjectID
		case ProvenanceUnknown:
			if _, seen := unknown[id]; !seen {
				unknown[id] = c.ProjectID
			}
		case ProvenanceForeign:
		}
	}
	for id, p := range unknown {
		if _, ok := matched[id]; !ok {
			matched[id] = p
		}
	}
	return matched
}

// AccountMonitorConnectionScoper is an OPTIONAL capability of an AccountMonitorScoper whose scope
// rule depends on which connection will serve the read (LinkedIn, #628). MonitorScoperForConnection
// returns the scoper to apply to projectID's read of accountID, or a nil scoper with a nil error to
// keep the dispatcher's own MonitorScopeForAccount. It may resolve a credential but must not call
// the platform.
//
// A credential it cannot resolve is an ERROR, returned as the dispatcher's own monitor read would
// return it (no connection, connection not usable, account not managed by the connection), and the
// orchestrator fails the read with it. Falling back to the dispatcher's stricter rule instead hid
// the failure whenever that rule omitted every campaign: the empty scope answered an empty monitor
// before the read could report the broken connection, so it looked like zero campaigns and spend.
type AccountMonitorConnectionScoper interface {
	MonitorScoperForConnection(ctx context.Context, projectID, accountID string) (AccountMonitorScoper, error)
}

// monitorScoperFor is platform's AccountMonitorScoper for projectID's read of accountID: the
// connection-specific one when the dispatcher offers it (AccountMonitorConnectionScoper),
// otherwise the dispatcher itself. The connection scoper's resolution error is returned unchanged.
func (o *Orchestrator) monitorScoperFor(ctx context.Context, base AccountMonitorScoper, projectID, accountID string) (AccountMonitorScoper, error) {
	if cs, ok := base.(AccountMonitorConnectionScoper); ok {
		s, err := cs.MonitorScoperForConnection(ctx, projectID, accountID)
		if err != nil {
			return nil, err
		}
		if s != nil {
			return s, nil
		}
	}
	return base, nil
}

// AccountMonitorDefaulter is an OPTIONAL capability of an AccountMonitorScoper: name the account a
// project's recorded campaigns were created under, for an account-monitor read whose caller names
// none (#591). A project monitored on the LF system account has no connection of its own to take
// the account id from, so without this the caller had nothing to ask for.
//
// MonitorAccountForScope's scope is never empty. It returns the one account every entry that
// records one was created under. Entries recording none, or entries recorded under more than one
// account, fail the call with the same errors MonitorScopeForAccount would return for them, so a
// caller that omits the account gets the refusal it would have got naming either one.
type AccountMonitorDefaulter interface {
	MonitorAccountForScope(scope []model.ProjectCampaignScope) (string, error)
}

// EmailSearcher is an OPTIONAL dispatcher capability: search the marketing emails reachable
// through a project's stored connection. Discovered by type assertion like StatusToggler,
// MetricsReader and AccountLister; a dispatcher that doesn't implement it yields a clean
// "not supported" error (ErrEmailSearchUnsupported → 400). A pure read that never mutates
// platform or DB state.
//
// Separate from AccountLister rather than folded into it: an ad platform's discovery answers
// which ACCOUNT a credential may act as, and the answer is stored on the connection. This
// answers which EMAIL a campaign should clone, and the answer travels per campaign in the
// dispatch config. Only the email channel has the second question at all.
type EmailSearcher interface {
	// SearchEmails returns the marketing emails whose name or subject matches query,
	// most-recently-updated first. An empty query lists the most recently updated emails.
	//
	// A successful call MUST return a NON-NIL slice, even when nothing matches — return an
	// empty slice, not nil, for the same reason ListAccounts does: the caller cannot
	// otherwise tell "the portal authoritatively has no such email" from an implementation
	// that fell through a branch, and the two mean opposite things to someone staring at an
	// empty picker.
	SearchEmails(ctx context.Context, projectID string, platform model.Provider, query string) ([]model.MarketingEmail, error)
}

// EmailPhraseSearcher is an OPTIONAL EmailSearcher capability: list the marketing emails whose
// name or subject contains ANY of several whole-word phrases, in one walk. It is how the
// template picker scopes itself to an event's brand ("KubeCon", "CloudNativeCon") before an
// operator has typed anything, without re-reading the portal once per phrase.
//
// Discovered by type assertion like EmailSearcher; a dispatcher without it yields
// ErrEmailSearchUnsupported. The same NON-NIL-slice rule as SearchEmails applies.
type EmailPhraseSearcher interface {
	SearchEmailsAnyPhrase(ctx context.Context, projectID string, platform model.Provider, phrases []string) ([]model.MarketingEmail, error)
}

// CreatePreflighter is an OPTIONAL dispatcher capability: refuse a create request that can
// never succeed AS ASKED, before the create job is accepted. Discovered by type assertion like
// the capabilities above; a dispatcher without it is simply not checked.
//
// It exists because dispatch runs after the 202. Every failure there is collapsed to one opaque
// job error on purpose (the upstream text can name connections and account ids), so a refusal
// raised inside Dispatch could never tell the caller WHICH setting to change. A request shape
// that is knowably unsatisfiable has to be refused here, on the synchronous create path, where a
// typed 4xx reaches the caller.
//
// The contract is deliberately narrow:
//
//   - Refuse ONLY with a sentinel this service maps to a client-actionable 4xx (today
//     ErrABTestUnsupportedSendType). Return nil, or an ordinary error, for everything else --
//     including "could not tell".
//   - Return ErrPreflightNotApplicable, not nil, when the request needed no check and NO platform
//     call was made. nil means "looked, and found nothing wrong" and is recorded as an upstream
//     call; "had nothing to look at" is skipped without being recorded, so the upstream latency
//     histogram measures network work rather than local no-ops.
//   - A pre-check is an optimisation of the failure message, never a gate on availability. If it
//     cannot reach the platform it must not stop the create; the orchestrator enforces this by
//     refusing the request ONLY on a sentinel it recognises and logging any other error.
//   - It is a pure read: it never mutates platform or DB state.
type CreatePreflighter interface {
	// PreflightCreate inspects the create config for the platform. config is the raw JSON the
	// caller sent, unparsed, because only the dispatcher knows its own platform's config key.
	PreflightCreate(ctx context.Context, projectID string, platform model.Provider, config json.RawMessage) error
}

// BriefCreatePreflighter is an OPTIONAL companion to CreatePreflighter for the checks that
// depend on the BRIEF as well as the config (Microsoft's display URL is the brief's registration
// host plus the config's display paths). It is a pure, local check: it makes no platform call,
// and the orchestrator acts only on ErrCreateConfigInvalid, logging and ignoring anything else,
// so it can never block a create on its own malfunction. Return ErrPreflightNotApplicable when
// there was nothing to check.
type BriefCreatePreflighter interface {
	PreflightCreateBrief(ctx context.Context, projectID string, platform model.Provider, brief *model.CampaignBrief, config json.RawMessage) error
}

// CampaignSearcher is implemented by a dispatcher that can look up and create marketing
// campaigns on its platform.
//
// SEPARATE from EmailSearcher, and deliberately so: the capabilities are independent. HubSpot
// implements both; a platform could implement either alone. Folding them into one interface
// would make a platform that gains email search appear to have gained campaign search too, and
// the orchestrator's capability check would stop meaning anything.
type CampaignSearcher interface {
	// SearchCampaigns returns campaigns whose name matches query, in the platform's own
	// order — which for HubSpot is UNSPECIFIED, and certainly NOT by relevance. A caller must not
	// read the first element as the best match.
	//
	// A successful call MUST return a NON-NIL slice even when nothing matches, for the reason
	// ListAccounts does: the caller branches on empty-vs-found to decide whether to offer a
	// create, and cannot otherwise tell an authoritative "no such campaign" from a read that
	// silently returned nothing.
	SearchCampaigns(ctx context.Context, projectID string, platform model.Provider, query string) (model.HubSpotCampaignPage, error)

	// CreateCampaign creates a campaign and returns it with the token the platform assigned, if
	// the platform assigned one. An EMPTY token is a successful create, not a failure: HubSpot's
	// marketing create is not documented to return `hs_utm`, and this method deliberately does
	// no follow-up search to fetch it — a second call after a non-idempotent write is another
	// failure point, and its failure would make a campaign that EXISTS look like a create that
	// did not happen. The token becomes visible through the ordinary lookup on a later read, so
	// a caller must not treat an absent token as an unsuccessful create.
	//
	// It ALWAYS creates: it performs no existence check, because a search-then-create inside
	// one call still races a concurrent caller and cannot prevent a duplicate. The check belongs
	// with the human who can read the candidate names.
	CreateCampaign(ctx context.Context, projectID string, platform model.Provider, name string) (*model.HubSpotCampaign, error)
}

// ImageUploader is implemented by a dispatcher that can host an image the caller uploaded, so a
// later request can refer to it by URL.
//
// SEPARATE from the search capabilities, which are independent of it: see CampaignSearcher.
type ImageUploader interface {
	// UploadImage hosts the image and returns where it is served from. The bytes are validated
	// by the platform layer, not trusted: a refused image is reported as domain.ErrInvalidImage
	// before anything reaches the platform.
	//
	// IDEMPOTENT. Repeating the call for the same bytes yields the same hosted file and URL
	// rather than a second copy, so a caller may retry any failure, including an unconfirmed
	// one, without looking first.
	UploadImage(ctx context.Context, projectID string, platform model.Provider, image model.ImageUpload) (*model.HostedImage, error)
}

// CampaignAdopter is an OPTIONAL dispatcher capability: look a campaign up BY ITS PLATFORM ID,
// so an existing one can be bound to a brief without creating anything. Type-asserted like
// StatusToggler, MetricsReader and AccountLister, so a dispatcher without it yields a clean
// ErrAdoptionUnsupported -> 400. It MUST NOT create, mutate or resurrect anything upstream:
// adoption's safety argument is that the campaign already existed and this service confirmed it.
type CampaignAdopter interface {
	// LookupCampaign reports what the platform holds for platformCampaignID under the
	// project's connection.
	//
	// The (nil, nil) return is MEANINGFUL here — "the platform answered, and no such campaign
	// exists" — unlike MetricsReader and AccountLister, where it is a contract violation. An
	// unverifiable answer must be an ERROR, never a nil ref: a false absence tells an operator
	// "your campaign isn't there" about a campaign sitting on the platform spending money.
	//
	// Without an adoption account (model.AdoptionAccount(ctx) empty), it MUST resolve the
	// PROJECT's own connection only — never the shared LF system account
	// that every other path falls back to. Under that fallback all such projects share one ad
	// account, so project A could name a campaign project B created there and bind it to its
	// own brief; the account-mismatch guards do not help, because both resolve to the same
	// customer id. A project with no connection of its own must be refused with
	// domain.ErrAdoptionRequiresOwnConnection, which the service maps to an actionable 409.
	//
	// Declining to RESOLVE the fallback, rather than rejecting a value that came from it, is
	// part of the contract: resolution validates and decrypts the LF row before the caller can
	// see where it came from, so consulting it lets that row's defects surface as this call's
	// failure.
	//
	// The one exception (#581, LinkedIn only): with an adoption account set — adopt-campaign's
	// account_id, admitted only for global_marketing_ops while LINKEDIN_ADS_ACCOUNT_SELECTION_ENABLED
	// is on — the lookup reads that account through the LF system row (its default account or a
	// grant). The binding index still refuses a campaign bound anywhere, and the service's
	// ErrSystemConnectionMissing / ErrSystemConnectionNotUsable arm (500) is reachable only
	// through that path.
	LookupCampaign(ctx context.Context, projectID string, platform model.Provider, platformCampaignID string) (*model.PlatformCampaignRef, error)
}

// AdoptableCampaignLister is an OPTIONAL dispatcher capability (#581, LinkedIn only): list the
// campaigns in one of the LF system account's addressable ad accounts that adopt-campaign with
// account_id could bind. A pure read; an account the system row cannot address must be refused
// with domain.ErrAccountNotManagedByConnection before anything is sent.
type AdoptableCampaignLister interface {
	ListAdoptableCampaigns(ctx context.Context, projectID string, platform model.Provider, accountID string) ([]model.AdoptableCampaign, error)
}

// LinkedInCreateAccountReader is an OPTIONAL dispatcher capability (#581): report the ad account
// a create for the project resolves to, and the accounts linkedInConfig.adAccountId may name,
// from the stored connection. It must not call the platform.
type LinkedInCreateAccountReader interface {
	CreateAccount(ctx context.Context, projectID string, platform model.Provider) (*model.LinkedInCreateAccount, error)
}

// ConnectionProber is a REQUIRED dispatcher capability for every platform whose connection can
// be tested: reach the platform with the project's OWN stored credential and report what it
// said. It is the capability the connection-test endpoints were missing — six of the seven
// answered OK the moment a credential blob existed in the row, never decrypting it, never
// authenticating, and never reaching the configured account (LFXV2-2665).
//
// Unlike OrgReferenceVerifier below, its absence is NOT a designed outcome for any dispatcher
// that reaches Orchestrator.ProbeConnection. Every platform this service can dispatch to can be
// asked "does this credential still work", so a dispatcher that arrives here without
// implementing this is mis-wired, and ProbeConnection says so unconditionally rather than
// consulting a per-platform table.
//
// That is a statement about THIS call path, not about the seven providers. LinkedIn's
// dispatcher does not implement ConnectionProber and is not missing anything: TestLinkedinAds
// (internal/service/connection.go) never routes through here, verifying instead via
// OrgReferenceVerifier/VerifyAccountOrg, which subsumes the probe's question and adds the org
// cross-check on top. So ConnectionProber has exactly six implementations, and
// internal/dispatch/probe_owned_resolver_test.go pins that roster — including LinkedIn's
// absence. Do not "repair" LinkedIn by adding a ProbeConnection method: a second verification
// path on the one endpoint that already has a stronger one is how the two drift apart.
type ConnectionProber interface {
	// ProbeConnection resolves the project's OWN connection — never the shared LF system row,
	// whose acceptance would report a connection the project does not have as healthy — and
	// makes one live call with it.
	//
	// nil means the credential authenticated and, where the connection HAS a configured
	// account, that the account was reached. HubSpot is the one exception, and deliberately:
	// it has no configured account to check, because portal_id is not one — nothing routes on
	// it, and the portal a campaign lands in is the token's own (docs/api-catalog.md). nil
	// from that implementation means the private-app token authenticated and claims no more
	// than that. Every
	// other outcome is an error carrying exactly one of four meanings, which the implementation
	// fixes and the caller must not re-derive:
	//
	//   - domain.ErrConnectionProbeFailed: a CONFIRMED broken connection — the platform
	//     rejected the credential, or it authenticated but does not reach the configured
	//     account, or no account is configured to reach. Its text is authored by this service
	//     and is the one probe error a caller may echo.
	//   - domain.ErrConnectionProbeInconclusive: the check could not be completed — a timeout,
	//     a dial failure, a rate limit, a platform 5xx. It proves nothing about the connection,
	//     so it must not be rendered as a CONFIRMED connection failure or credential rejection.
	//     It still answers OK: false, with an inconclusive advisory: ok reports a CONJUNCTION
	//     (the credential authenticated AND the configured account passed the platform's own
	//     check), and a check that did not complete establishes neither half as a whole. See
	//     design/connection.go's TestResult description, which is the contract this must match.
	//   - domain.ErrServiceDefect (with domain.ErrConnectionProbeRequestRejected, or
	//     domain.ErrCredentialDecryptionFailed and the other resolution defects): nothing the
	//     operator owns is at fault.
	//   - domain.ErrConnectionNotUsable / domain.ErrNotFound and the other resolution
	//     outcomes, passed through from the credential resolver unchanged.
	ProbeConnection(ctx context.Context, projectID string, platform model.Provider) error
}

// OrgReferenceVerifier is an OPTIONAL dispatcher capability: cross-check a project's stored
// connection against the platform's OWN record of the org/account pairing it is scoped to,
// for use by a connection-test endpoint. Discovered by type assertion like the other optional
// capabilities above, but unlike them its ABSENCE is not an error condition — see
// Orchestrator.VerifyAccountOrg. Only LinkedIn implements this today: it is the one platform
// this service integrates with whose ad-account resource carries a platform-reported
// "reference" naming the true sponsoring organization, independent of whatever org id a
// connection happens to have stored. The other platforms have no equivalent signal to check.
type OrgReferenceVerifier interface {
	// VerifyAccountOrg reports whether the project's connection's configured account/org
	// pairing agrees with the platform's own record of it. A resolution failure — no usable
	// connection, an inactive connection, undecodable or incomplete credentials, a missing
	// account or org id — is a REAL error: there is nothing to verify, and the connection-test
	// caller must see that as a failed test, not a silent pass. So is a CONFIRMED disagreement,
	// and so is the configured account being absent from a platform enumeration the
	// implementation has verified was complete (see linkedin.VerifyAccountOrgReference's doc
	// comment) — both are confirmable facts about a broken pairing, not merely an inconclusive
	// comparison. A failure of the enumeration walk itself is different: it proves nothing
	// about the pairing, so implementations wrap it in domain.ErrOrgVerificationInconclusive,
	// and callers must not treat it the same as a confirmed failure (see TestLinkedinAds).
	// A stored account id or org id the platform could never have issued (linkedin's must both
	// be numeric) is a REAL error too, decidable without contacting the platform at all:
	// campaign creation on that connection is already guaranteed to fail. So is a request the
	// platform RECEIVED and refused against THIS token's authorization — a 403. It will not
	// start succeeding on its own, so calling it an incomplete walk would route a permanently
	// broken cross-check to the retry advisory forever — OK: false either way, but an operator
	// told to wait out an outage instead of one told what to repair.
	//
	// The remaining 4xx refusals (a rate limit aside) are neither: the enumeration request
	// names no account and no organization, so a 400 or a 404 says this service built the
	// request wrongly or is calling a path that moved. Implementations report those as
	// domain.ErrServiceDefect — still never as an incomplete walk, since they do not clear on
	// their own either, but as a defect the caller pages US for rather than a connection the
	// operator is told to repair.
	// Returns nil in exactly two situations, which it cannot distinguish: a confirmed match,
	// and the platform having no comparable reference on the account to compare against.
	// Callers that need to tell those apart cannot, by design.
	VerifyAccountOrg(ctx context.Context, projectID string, platform model.Provider) error
}

// Status-toggle classification sentinels. These distinguish a client/state error (the
// toggle never reached the ad platform) from a real platform-call failure, so the service
// can return an accurate status + message instead of blaming the platform for everything.
// These sentinels are DEFINED in internal/domain (the dependency-free base package) so a
// platform dispatcher can return them directly without importing this orchestration layer;
// they are re-exported here as aliases for the existing service call sites and back-compat.
var (
	// ErrToggleUnsupported: the campaign's platform has no status-toggle capability wired.
	ErrToggleUnsupported = domain.ErrToggleUnsupported
	// ErrCampaignNotProvisioned: the campaign is not fully provisioned for the toggle (no
	// upstream id yet, or a missing child ad group/ad on ACTIVATE). Nothing serviceable to toggle.
	ErrCampaignNotProvisioned = domain.ErrCampaignNotProvisioned
	// ErrMetricsUnsupported: the campaign's platform has no metrics-read capability wired.
	ErrMetricsUnsupported = domain.ErrMetricsUnsupported
	// ErrMetricsWindowUnsupported: this platform IS a MetricsReader but rejects the
	// specific requested window (e.g. X Ads' 7-day cap).
	ErrMetricsWindowUnsupported = domain.ErrMetricsWindowUnsupported
	// ErrCampaignAccountMismatch: the campaign was created under a different ad account
	// than the project's current connection resolves to, so its id cannot be read safely.
	ErrCampaignAccountMismatch = domain.ErrCampaignAccountMismatch

	// ErrBudgetWriteUnsupported: the campaign's platform has no budget-write capability wired.
	ErrBudgetWriteUnsupported = domain.ErrBudgetWriteUnsupported
	// ErrBudgetShared: the campaign's upstream budget is shared across campaigns, so writing
	// it through this campaign would move spend on campaigns the request never named.
	ErrBudgetShared = domain.ErrBudgetShared
	// ErrBudgetUnwritable: the campaign's upstream budget could not be addressed for a write.
	ErrBudgetUnwritable = domain.ErrBudgetUnwritable
	// ErrBudgetAmountRejected: the requested amount was refused and the platform confirmed NO
	// change — by the platform adapter's own validator before any mutate, or (Microsoft) by the
	// platform's definite refusal of the mutate. A permanent request fault, answered 400; an
	// unconfirmed outcome is never this sentinel.
	ErrBudgetAmountRejected = domain.ErrBudgetAmountRejected

	// ErrBidUnsupported: the campaign's platform has no bid-write capability wired.
	ErrBidUnsupported = domain.ErrBidUnsupported
	// ErrBidUnwritable: the bid cannot be written as a manual bid (automated or unreported
	// strategy, or an unaddressable ad group); the platform confirmed NO change.
	ErrBidUnwritable = domain.ErrBidUnwritable
	// ErrBidAmountRejected: the requested bid was refused and the platform confirmed NO
	// change. A permanent request fault, answered 400.
	ErrBidAmountRejected = domain.ErrBidAmountRejected

	// ErrTargetingUnsupported: the campaign's platform has no targeting-write capability wired.
	ErrTargetingUnsupported = domain.ErrTargetingUnsupported
	// ErrTargetingUnwritable: the targeting cannot be replaced through this service; the platform
	// confirmed NO change.
	ErrTargetingUnwritable = domain.ErrTargetingUnwritable
	// ErrTargetingRejected: the requested targeting was refused and the platform confirmed NO
	// change. A permanent request fault, answered 400.
	ErrTargetingRejected = domain.ErrTargetingRejected

	// ErrScheduleUnsupported: the campaign's platform has no schedule-write capability wired.
	ErrScheduleUnsupported = domain.ErrScheduleUnsupported
	// ErrScheduleUnwritable: the end date cannot be changed through this service; the platform
	// confirmed NO change.
	ErrScheduleUnwritable = domain.ErrScheduleUnwritable
	// ErrScheduleRejected: the requested end date was refused and the platform confirmed NO
	// change. A permanent request fault, answered 400.
	ErrScheduleRejected = domain.ErrScheduleRejected

	// ErrAccountsUnsupported: the platform has no account-listing capability wired.
	ErrAccountsUnsupported = domain.ErrAccountsUnsupported

	// ErrAccountMetricsUnsupported: the platform has no account-scoped monitor
	// capability wired (AccountMetricsReader).
	ErrAccountMetricsUnsupported = domain.ErrAccountMetricsUnsupported

	// ErrEmailSearchUnsupported: the platform has no email-search capability wired.
	ErrEmailSearchUnsupported = domain.ErrEmailSearchUnsupported
	// ErrCampaignSearchUnsupported re-exports the domain sentinel, as the siblings above do.
	ErrCampaignSearchUnsupported = domain.ErrCampaignSearchUnsupported
	// ErrImageUploadUnsupported: the platform has no image-hosting capability wired.
	ErrImageUploadUnsupported = domain.ErrImageUploadUnsupported
	// ErrABTestUnsupportedSendType: the email asks for an A/B test but its source email sends by
	// recipients' time zones, which HubSpot does not allow together.
	ErrABTestUnsupportedSendType = domain.ErrABTestUnsupportedSendType
	// ErrPreflightNotApplicable: a CreatePreflighter had nothing to check and made no platform call.
	// PreflightCreate skips it silently and records no upstream call for it.
	ErrPreflightNotApplicable = domain.ErrPreflightNotApplicable
	// ErrCreateConfigInvalid: a CreatePreflighter refused the config locally (no platform call).
	// PreflightCreate returns it unrecorded; mapBriefErr answers 400.
	ErrCreateConfigInvalid = domain.ErrCreateConfigInvalid

	// ErrAdoptionUnsupported: the platform has no campaign-adoption capability wired.
	ErrAdoptionUnsupported = domain.ErrAdoptionUnsupported
	// ErrPlatformCampaignAbsent: the platform answered and holds no such campaign.
	ErrPlatformCampaignAbsent = domain.ErrPlatformCampaignAbsent
	// ErrInvalidPlatformCampaignID: the id cannot name a campaign on that platform.
	ErrInvalidPlatformCampaignID = domain.ErrInvalidPlatformCampaignID
)

// noUpstreamCreator lets a dispatcher signal that a returned error occurred
// BEFORE any upstream (paid) create call — e.g. input validation or config
// errors — so the orchestrator can safely release the claim and allow a retry.
// A plain error (which might follow a timeout that did create a campaign) is
// treated conservatively: the claim is retained to prevent a duplicate.
type noUpstreamCreator interface{ NoUpstreamCreate() bool }

// dispatchErrIsPreCreate reports whether a dispatcher error is known to have
// occurred before any upstream create (safe to release the claim).
func dispatchErrIsPreCreate(err error) bool {
	var n noUpstreamCreator
	return errors.As(err, &n) && n.NoUpstreamCreate()
}

// Orchestrator runs async multi-platform campaign creation for a brief.
// DispatchMetrics records dispatch and job-state observations. It is declared
// HERE, as a narrow interface, rather than importing internal/infrastructure/metrics:
// the orchestrator's dependencies are all interfaces it owns, and a concrete
// import would make every orchestrator test drag in a Prometheus registry.
//
// The implementation must be safe for concurrent use — dispatch runs record from
// one goroutine per platform.
type DispatchMetrics interface {
	RecordDispatch(ctx context.Context, platform model.Provider, outcome string)
	RecordJobTransition(ctx context.Context, status model.JobStatus)
	RecordUpstreamCall(ctx context.Context, platform model.Provider, operation, outcome string, seconds float64)
	// RecordMonitorUnmeasuredRows counts n account-monitor rows returned FetchFailed with one
	// failure class (a model.MonitorFailureClass value) — see reportUnmeasuredRows.
	RecordMonitorUnmeasuredRows(ctx context.Context, platform model.Provider, class string, n int)
}

// Dispatch outcome tokens. These MIRROR the constants in
// internal/infrastructure/metrics, which is what bounds the label's cardinality;
// they are duplicated rather than imported to keep this package free of the
// metrics dependency. metrics.safeOutcome collapses anything it does not
// recognise, so a drift here degrades to "unknown" rather than minting series.
const (
	dispatchOutcomeSuccess = "success"
	dispatchOutcomeSkipped = "skipped"
	dispatchOutcomeFailure = "failure"
	dispatchOutcomePanic   = "panic"
)

type Orchestrator struct {
	campaigns   domain.CampaignRepository
	jobs        domain.JobRepository
	dispatchers map[model.Provider]PlatformDispatcher

	// metricsMu guards metrics, which SetMetrics late-binds from the container for
	// the same reason as indexer above. Never nil after construction: defaults to
	// a no-op so every record site can call it unconditionally.
	metricsMu sync.RWMutex
	metrics   DispatchMetrics

	// indexerMu guards indexer, which SetIndexer late-binds from the container.
	// Campaign CREATES land here (dispatchOne persists them), not in BriefService,
	// so without this a new campaign would stay invisible to search until some
	// later update happened to republish it. Never nil: defaults to Noop.
	indexerMu sync.RWMutex
	indexer   indexer.Publisher
	// accountReportsMu guards accountReports, which SetAccountReportStore late-binds from the
	// container exactly as SetIndexer does. nil means no store is wired, and the report-backed
	// monitor read refuses rather than running without one.
	accountReportsMu sync.RWMutex
	accountReports   domain.AccountReportRepository
	// keywordReportsMu guards keywordReports, the saved-report store behind the report-backed
	// keyword read (SetKeywordReportStore), late-bound for the same reason. nil means no store
	// is wired, and that read refuses rather than running without one.
	keywordReportsMu sync.RWMutex
	keywordReports   domain.KeywordReportRepository
	// audienceReportsMu guards audienceReports, the saved-report store behind the report-backed
	// audience read (SetAudienceReportStore) — the age/gender KIND of the same store. nil means
	// no store is wired, and that read refuses rather than running without one.
	audienceReportsMu sync.RWMutex
	audienceReports   domain.AudienceReportRepository
	// insightClockMu guards insightClock, the clock the report-backed insight reads use
	// (SetInsightReportClock); nil is time.Now.
	insightClockMu sync.RWMutex
	insightClock   func() time.Time
	// indexingDisabled is a CONFIGURATION fact (NATS_URL empty), not an observation of the
	// publisher — a Noop also appears when the broker is unreachable. See DisableIndexing.
	indexingDisabled bool

	// wg tracks in-flight dispatch runs so Shutdown can wait for them before the
	// process (and the DB pool) goes away. mu guards the shutting-down flag so a
	// Start racing with Shutdown either registers on wg or is rejected, never
	// launches an untracked goroutine after Shutdown has stopped waiting.
	// rootCtx/rootCancel parent every dispatch run so Shutdown can cancel them if
	// the drain deadline expires (rather than leaving them running against a
	// closing pool).
	mu         sync.Mutex
	wg         sync.WaitGroup
	draining   bool
	rootCtx    context.Context
	rootCancel context.CancelFunc
	// sweeperCtx / sweeperCancel own the background recovery sweeper's lifetime,
	// SEPARATELY from rootCtx (which owns dispatch runs). Cancelled once, guarded
	// by sweeperOnce, at the very START of Shutdown — before the dispatch drain —
	// so:
	//   1. A sweep already blocked in the DB is interrupted PROMPTLY (its query
	//      derives from sweeperCtx, so cancelling it aborts the statement rather
	//      than waiting for it to return on its own).
	//   2. The sweeper's own timeout/cancellation is spent up front and can never
	//      consume any of the dispatch-drain budget — the drain phase (bounded by
	//      drainTimeout) and the sweeper shutdown do not compete for a deadline,
	//      so a maintenance query can't starve healthy in-flight dispatches.
	// The sweeper is still tracked by o.wg, so Shutdown waits for it to return
	// before the caller closes the pool; but because it's cancelled first, that
	// wait is effectively instantaneous and does not eat into the drain window.
	sweeperCtx    context.Context
	sweeperCancel context.CancelFunc
	sweeperOnce   sync.Once
	// jobRetention is how long a TERMINAL job is kept before the retention sweeper
	// prunes it. Zero means "use the repository default" (see
	// postgres.DefaultJobRetention) — SetJobRetention installs any POSITIVE window,
	// including one shorter (so more deleting) than the default, and refuses only
	// non-positive values, which are what an unset or unparseable
	// CAMPAIGN_JOB_RETENTION produces.
	jobRetention time.Duration
	// assetPruner deletes the creative assets of long-archived briefs (#171). Nil until
	// SetArchivedAssetPruner binds it; the archived-asset retention sweeper does nothing
	// while it is nil. Set during construction, before the sweeper starts.
	assetPruner domain.ArchivedCreativeAssetPruner
	// sem is a process-wide semaphore bounding concurrent provider dispatches
	// across ALL jobs (a per-job errgroup limit would let N concurrent jobs each
	// get maxParallelDispatch slots, leaving total provider calls unbounded).
	sem chan struct{}
}

// SetIndexer injects the Query Service index publisher. Separate from the constructor
// so existing NewOrchestrator call sites (mostly tests) are unaffected and default to
// Noop, mirroring BriefService.SetIndexer.
func (o *Orchestrator) SetIndexer(p indexer.Publisher) {
	if p == nil {
		return
	}
	o.indexerMu.Lock()
	defer o.indexerMu.Unlock()
	o.indexer = p
}

// Upstream operation tokens. COMPILE-TIME CONSTANTS, never derived from a request,
// a URL or an upstream response. These being the only values passed to
// recordUpstream is the PRIMARY bound on the `operation` label; metrics.safeOperation
// is a secondary shape guard at the recording boundary, which degrades an id-shaped
// or otherwise derived string to a bounded token rather than minting series.
const (
	opToggleStatus                 = "toggle_status"
	opReadMetrics                  = "read_metrics"
	opLookupCampaign               = "lookup_campaign"
	opReadSettings                 = "read_settings"
	opWriteBudget                  = "write_budget"
	opWriteBid                     = "write_bid"
	opWriteTargeting               = "write_targeting"
	opReadTargeting                = "read_targeting"
	opWriteSchedule                = "write_schedule"
	opListAccounts                 = "list_accounts"
	opListAccountCampaignMetrics   = "list_account_campaign_metrics"
	opSearchEmails                 = "search_emails"
	opPreflightCreate              = "preflight_create"
	opSearchCampaign               = "search_campaign"
	opCreateCampaign               = "create_campaign"
	opUploadImage                  = "upload_image"
	opReadKeywords                 = "read_keywords"
	opReadAudience                 = "read_audience"
	opKeywordActions               = "keyword_actions"
	opNegativeKeywords             = "negative_keywords"
	opReadKeywordTargeting         = "read_keyword_targeting"
	opReadAdStrength               = "read_ad_strength"
	opRemoveKeywordTargeting       = "remove_keyword_targeting"
	opAddKeywordTargeting          = "add_keyword_targeting"
	opReadMetaAdSets               = "read_meta_ad_sets"
	opToggleMetaAdSetStatus        = "toggle_meta_ad_set_status"
	opReadMetaAds                  = "read_meta_ads"
	opReadMetaAdPreview            = "read_meta_ad_preview"
	opPreviewMetaAdDraft           = "preview_meta_ad_draft"
	opToggleMetaAdStatus           = "toggle_meta_ad_status"
	opAddMetaAd                    = "add_meta_ad"
	opToggleRedditAdGroupStatus    = "toggle_reddit_ad_group_status"
	opToggleRedditAdStatus         = "toggle_reddit_ad_status"
	opToggleLinkedInCreativeStatus = "toggle_linkedin_creative_status"
	opAddLinkedInCreative          = "add_linkedin_creative"
	opArchiveLinkedInCampaign      = "archive_linkedin_campaign"
	opListRedditEntities           = "list_reddit_entities"
	opChangeRedditAdCreative       = "change_reddit_ad_creative"
	opVerifyAccountOrg             = "verify_account_org"
	opProbeConnection              = "probe_connection"
	opListAccountCampaigns         = "list_account_campaigns"
	opSubmitAccountReport          = "submit_account_report"
	opCheckAccountReport           = "check_account_report"
	opReadAccountCurrency          = "read_account_currency"
	opReadAccountDeliveryTotals    = "read_account_delivery_totals"
)

// recordUpstream times one upstream platform call. It is called ONLY after the
// pre-platform guards have passed, so the histogram measures actual network work
// rather than local refusals — a "no dispatcher registered" rejection returns in
// nanoseconds and would drag every latency quantile toward zero.
//
// The outcome is derived from the error's PRESENCE only. The error VALUE never
// becomes a label: upstream errors embed account ids, campaign ids and response
// fragments, all unbounded.
func (o *Orchestrator) recordUpstream(ctx context.Context, platform model.Provider, operation string, start time.Time, err error) {
	outcome := callOutcomeOK
	if err != nil {
		outcome = callOutcomeError
	}
	o.dispatchMetrics().RecordUpstreamCall(ctx, platform, operation, outcome, time.Since(start).Seconds())
}

// recordLockedUpstream is recordUpstream for a call that may wait on this service's own
// keyword-targeting write lock (Reddit's whole-targeting writes). A refusal AT the lock —
// domain.IsKeywordTargetingLockRefusal: a timeout or an unavailable lock — made no platform call,
// so nothing is recorded; otherwise the time spent waiting for the lock is taken out of the
// measured latency, so LFX's own contention never reads as the platform's errors or latency.
// ErrKeywordTargetingChanged is still recorded: the fresh read behind it was a platform call.
func (o *Orchestrator) recordLockedUpstream(ctx context.Context, platform model.Provider, operation string, start time.Time, lockWait time.Duration, err error) {
	if domain.IsKeywordTargetingLockRefusal(err) {
		return
	}
	o.recordUpstream(ctx, platform, operation, start.Add(min(lockWait, time.Since(start))), err)
}

// Upstream call outcome tokens, mirroring internal/infrastructure/metrics for the
// same reason as the dispatch outcomes above.
const (
	callOutcomeOK    = "ok"
	callOutcomeError = "error"
)

// noopDispatchMetrics is the default recorder, so a call site never needs a nil
// check and an orchestrator built without metrics behaves identically.
type noopDispatchMetrics struct{}

func (noopDispatchMetrics) RecordDispatch(context.Context, model.Provider, string) {}
func (noopDispatchMetrics) RecordJobTransition(context.Context, model.JobStatus)   {}
func (noopDispatchMetrics) RecordUpstreamCall(context.Context, model.Provider, string, string, float64) {
}
func (noopDispatchMetrics) RecordMonitorUnmeasuredRows(context.Context, model.Provider, string, int) {
}

// SetMetrics late-binds the metrics recorder from the container. Passing nil
// restores the no-op rather than storing nil, so the record sites stay
// unconditional.
func (o *Orchestrator) SetMetrics(m DispatchMetrics) {
	o.metricsMu.Lock()
	if m == nil {
		m = noopDispatchMetrics{}
	}
	o.metrics = m
	o.metricsMu.Unlock()
}

// dispatchMetrics returns the current recorder under the read lock.
func (o *Orchestrator) dispatchMetrics() DispatchMetrics {
	o.metricsMu.RLock()
	defer o.metricsMu.RUnlock()
	if o.metrics == nil {
		return noopDispatchMetrics{}
	}
	return o.metrics
}

// IndexerIsNoop reports whether this orchestrator would publish nothing. Exported for
// the container's wiring tests — see BriefService.IndexerIsNoop for why this is needed.
func (o *Orchestrator) IndexerIsNoop() bool {
	o.indexerMu.RLock()
	defer o.indexerMu.RUnlock()
	_, isNoop := o.indexer.(indexer.Noop)
	return isNoop
}

// campaignIndexPayload builds the outbox payload for a campaign write, co-committed with the
// row by the repo. Used by EVERY campaign write — create, update and status toggle.
//
// Mixing paths does not work: while creates went through the outbox and updates published
// directly, a replayed create could land AFTER a newer update or toggle and overwrite it in the
// index, leaving search stale until some later write happened to repair it. One ordered sequence
// per row removes that, exactly as for briefs.
//
// It carries NO bearer token. Campaign creation is ASYNC — the dispatch runs on the
// orchestrator's root context, long after the request returned — so a captured JWT could be
// EXPIRED by publish time, and the indexer rejects an expired token. With no outbox row there
// was nothing to retry, so a slow dispatch left a new campaign permanently unsearchable. The
// relay stamps a service credential at publish time instead, which also keeps a live credential
// out of a JSONB table retained for audit with no pruning.
func (o *Orchestrator) campaignIndexPayload(action string) domain.CampaignIndexPayloadFunc {
	// Nothing is enqueued when indexing is DELIBERATELY disabled (NATS_URL=""). Gated on the
	// CONFIG flag, not on the publisher type: a Noop also appears when the broker is merely
	// unreachable, and skipping the enqueue then would permanently lose the write. See
	// BriefService.DisableIndexing.
	if o.indexingIsDisabled() {
		return nil
	}
	return func(c *model.Campaign) ([]byte, error) {
		return CampaignIndexPayload(action, c)
	}
}

// DisableIndexing marks indexing as DELIBERATELY off (NATS_URL empty), so dispatch writes skip
// the outbox. A configuration fact, NOT an observation of the publisher — see
// BriefService.DisableIndexing for why that distinction prevents permanent data loss.
func (o *Orchestrator) DisableIndexing() {
	o.indexerMu.Lock()
	defer o.indexerMu.Unlock()
	o.indexingDisabled = true
}

func (o *Orchestrator) indexingIsDisabled() bool {
	o.indexerMu.RLock()
	defer o.indexerMu.RUnlock()
	return o.indexingDisabled
}

// NewOrchestrator constructs an Orchestrator. dispatchers may be empty; a
// platform with no registered dispatcher is recorded as a failed result.
func NewOrchestrator(campaigns domain.CampaignRepository, jobs domain.JobRepository, dispatchers map[model.Provider]PlatformDispatcher) *Orchestrator {
	if dispatchers == nil {
		dispatchers = map[model.Provider]PlatformDispatcher{}
	}
	rootCtx, rootCancel := context.WithCancel(context.Background())
	sweeperCtx, sweeperCancel := context.WithCancel(context.Background())
	return &Orchestrator{
		campaigns:     campaigns,
		jobs:          jobs,
		dispatchers:   dispatchers,
		indexer:       indexer.Noop{},
		metrics:       noopDispatchMetrics{},
		rootCtx:       rootCtx,
		rootCancel:    rootCancel,
		sweeperCtx:    sweeperCtx,
		sweeperCancel: sweeperCancel,
		sem:           make(chan struct{}, maxParallelDispatch),
	}
}

// recoverySweepInterval is how often the background sweeper re-scans for stuck
// jobs. The startup scan alone can't recover a job orphaned by a crash less than
// staleJobCutoff ago (it's too young to be considered stuck at boot and is never
// re-examined); a periodic sweep eventually catches it. Kept well below
// staleJobCutoff so a newly-stuck job is picked up within roughly one cutoff
// window rather than only on the next restart.
const recoverySweepInterval = 5 * time.Minute

// StartRecoverySweeper launches a background goroutine that periodically fails
// jobs stuck past staleJobCutoff, complementing the one-time startup scan so a
// job orphaned by a crash younger than the cutoff is still eventually recovered.
//
// The goroutine is tracked by wg (so Shutdown waits for it before the pool
// closes) but its lifetime is owned by sweeperCtx, NOT rootCtx: Shutdown cancels
// sweeperCtx first, before draining dispatch runs. Because the in-flight sweep's
// query derives from sweeperCtx, cancelling it interrupts a sweep already
// blocked in the DB promptly, and it does so up front so the sweeper's own
// shutdown never competes with the dispatch-drain budget. Call once after
// construction.
func (o *Orchestrator) StartRecoverySweeper() {
	o.wg.Add(1)
	go func() {
		defer o.wg.Done()
		ticker := time.NewTicker(recoverySweepInterval)
		defer ticker.Stop()
		for {
			select {
			case <-o.sweeperCtx.Done():
				return
			case <-ticker.C:
				o.runRecoverySweep()
			}
		}
	}()
}

// runRecoverySweep performs ONE stuck-job recovery pass. Separated from the ticker
// loop so it is directly testable: the sweep interval is minutes, so a test driving
// the loop would either sleep for minutes or assert nothing.
func (o *Orchestrator) runRecoverySweep() {
	// Bound each sweep so a slow DB can't wedge the goroutine, but derive it
	// from sweeperCtx (do NOT detach) so cancelling sweeperCtx at Shutdown
	// interrupts a sweep already blocked mid-statement rather than letting it
	// run to its own timeout against a closing pool.
	sctx, cancel := context.WithTimeout(o.sweeperCtx, jobFinalizeTimeout)
	n, err := o.jobs.FailStuckJobs(sctx, "job did not complete before a service restart")
	cancel()
	if err != nil {
		// A cancellation here is the expected outcome when Shutdown interrupts
		// an in-flight sweep, not a real failure — don't log it as an error.
		if o.sweeperCtx.Err() == nil {
			slog.ErrorContext(o.sweeperCtx, "periodic stuck-job sweep failed", "error", err)
		}
		return
	}
	if n <= 0 {
		return
	}
	slog.InfoContext(o.sweeperCtx, "periodic stuck-job sweep recovered jobs", "count", n)
	// Record one terminal transition per row the sweep terminalized. The finalize
	// path deliberately does NOT record a terminal whose status write failed, which
	// leaves the running→terminal gap open for exactly the stuck rows; this is where
	// that gap CLOSES. Without it the gap is permanent, so a stuck-job alert keeps
	// firing after the rows are already terminal in the database — the mirror image
	// of the bug the finalize guard fixes, and just as misleading to whoever is on
	// call. The sweep reports only a COUNT, so each row is recorded as the `failed`
	// status it sets.
	for i := int64(0); i < n; i++ {
		o.dispatchMetrics().RecordJobTransition(o.sweeperCtx, model.JobFailed)
	}
}

// jobRetentionSweepInterval is how often the retention sweeper prunes terminal job history.
//
// Hourly, not every few seconds like the outbox relay. Retention is measured in months, so the
// only thing a faster cadence buys is a smaller per-pass batch; what it costs is a repeated
// scan on every replica for rows that, in the steady state, are not there. An hour keeps the
// table bounded on a timescale that matters for disk while leaving the prune invisible next to
// the dispatch workload.
const jobRetentionSweepInterval = time.Hour

// jobRetentionPassTimeout bounds one prune so a slow database cannot wedge the goroutine.
// Larger than jobFinalizeTimeout because this statement may delete a full batch under a
// first-run backlog, and it is not on any request path.
const jobRetentionPassTimeout = 30 * time.Second

// SetJobRetention installs the operator-configured retention window for TERMINAL jobs.
//
// A non-positive duration leaves the repository default in place. A window SHORTER than
// postgres.DefaultJobRetention is accepted — operators legitimately want a shorter one — but
// zero or negative is treated as "unset" rather than "retain nothing", because that is exactly
// what a missing or unparseable environment variable produces, and reading it as "delete
// everything" would destroy the spend record on a config typo.
//
// Call before StartJobRetentionSweeper; the sweeper reads the field once per pass under no
// lock, so it must be set during construction rather than concurrently with a running sweeper.
func (o *Orchestrator) SetJobRetention(d time.Duration) {
	if d <= 0 {
		return
	}
	o.jobRetention = d
}

// StartJobRetentionSweeper launches a background goroutine that periodically deletes TERMINAL
// campaign_jobs rows past the retention window, bounding a table that is otherwise append-only
// and grows with every brief dispatch forever.
//
// Deliberately mirrors StartRecoverySweeper's lifetime handling rather than inventing its own:
// tracked by wg so Shutdown waits for it before the pool closes, but owned by sweeperCtx, which
// Shutdown cancels FIRST — so a prune already blocked in the database is interrupted promptly
// and its shutdown never competes with the dispatch-drain budget. Call once after construction.
//
// Runs on every replica with no leader election, exactly as the recovery sweeper does. Two pods
// pruning at once is harmless: the DELETE is bounded and idempotent, so the second simply finds
// fewer rows.
func (o *Orchestrator) StartJobRetentionSweeper() {
	o.StartJobRetentionSweeperWithInterval(jobRetentionSweepInterval)
}

// StartJobRetentionSweeperWithInterval is StartJobRetentionSweeper with the tick injected.
//
// It exists so a test can drive the sweeper LOOP rather than calling PruneTerminalJobs
// directly: a mis-wired ticker or a select arm returning on the wrong channel would pass
// every direct-call test while pruning nothing in production. Callers outside tests should
// use StartJobRetentionSweeper so the interval stays a single constant.
func (o *Orchestrator) StartJobRetentionSweeperWithInterval(interval time.Duration) {
	o.wg.Add(1)
	go func() {
		defer o.wg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-o.sweeperCtx.Done():
				return
			case <-ticker.C:
				// Derived from sweeperCtx (NOT detached) so cancelling it at Shutdown
				// aborts a prune already blocked mid-statement rather than letting it run
				// to its own timeout against a closing pool.
				sctx, cancel := context.WithTimeout(o.sweeperCtx, jobRetentionPassTimeout)
				n, err := o.jobs.PruneTerminalJobs(sctx, o.jobRetention, 0)
				cancel()
				if err != nil {
					// A cancellation here is the expected outcome when Shutdown interrupts
					// an in-flight prune, not a real failure. A prune failure otherwise
					// costs disk, never correctness — log it and wait for the next tick.
					if o.sweeperCtx.Err() == nil {
						slog.ErrorContext(o.sweeperCtx, "terminal job retention sweep failed", "error", err)
					}
				} else if n > 0 {
					slog.InfoContext(o.sweeperCtx, "terminal job retention sweep pruned jobs", "count", n)
				}
			}
		}
	}()
}

// Shutdown drains in-flight dispatch runs so a graceful shutdown doesn't close
// the database pool out from under a dispatch that already created an upstream
// campaign but hasn't persisted it yet. After Shutdown is called, Start rejects
// new work.
//
// The two phases have SEPARATE budgets so neither starves the other:
//   - Clean drain waits up to drainTimeout for all runs to finish on their own.
//   - If that elapses, in-flight runs are cancelled (via the shared root
//     context) and Shutdown then waits a post-cancel grace for them to observe
//     cancellation and finalize before returning (and the caller closes the
//     pool). That grace is bounded by CancelGracePeriod AND by whatever the
//     outer ctx still allows, whichever is sooner — so the grace timer can
//     never push total shutdown past the budget the caller reserved.
//
// ctx is the overall budget for BOTH phases (drain + grace); the caller sizes it
// as dispatchDrainTimeout + CancelGracePeriod. Passing ctx already limited to
// only drainTimeout would leave no room for the grace and defeat its purpose.
func (o *Orchestrator) Shutdown(ctx context.Context, drainTimeout time.Duration) error {
	o.mu.Lock()
	o.draining = true
	o.mu.Unlock()

	// Cancel the periodic recovery sweeper FIRST, before the dispatch drain. It's
	// maintenance, not in-flight work, so it stops immediately; cancelling its
	// dedicated context also interrupts any sweep currently blocked in the DB
	// (see StartRecoverySweeper). Doing this up front means the sweeper's own
	// shutdown never draws down the dispatch-drain budget, and wg.Wait below then
	// blocks only on real dispatch runs. Safe whether or not the sweeper started.
	o.sweeperOnce.Do(o.sweeperCancel)

	done := make(chan struct{})
	go func() {
		o.wg.Wait()
		close(done)
	}()

	// Phase 1: clean drain, bounded by drainTimeout and the outer ctx.
	drainCtx, cancelDrain := context.WithTimeout(ctx, drainTimeout)
	defer cancelDrain()
	select {
	case <-done:
		o.rootCancel()
		return nil
	case <-drainCtx.Done():
		if ctx.Err() != nil {
			// The OUTER budget (not just the drain window) is exhausted: cancel and
			// return without a grace wait we have no budget for.
			o.rootCancel()
			return ctx.Err()
		}
	}

	// Phase 2: drain deadline hit but outer budget remains. Cancel in-flight runs
	// and give them a post-cancel grace to unwind before the pool is closed.
	o.rootCancel()
	graceDur := CancelGracePeriod
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining < graceDur {
			graceDur = remaining
		}
	}
	if graceDur <= 0 {
		return context.DeadlineExceeded
	}
	grace := time.NewTimer(graceDur)
	defer grace.Stop()
	select {
	case <-done:
		return nil
	case <-grace.C:
		return context.DeadlineExceeded
	case <-ctx.Done():
		// Caller cancelled (not just a deadline we already accounted for): stop
		// waiting immediately rather than blocking out the whole grace window.
		return ctx.Err()
	}
}

// platformResult is the per-platform outcome recorded in the job result.
//
// Skipped marks the single-flight SKIP case: another concurrent dispatch owns
// this (brief, platform) pair, so THIS request did not create the campaign and
// its outcome is owned by that other dispatch. A skip is neither a success nor a
// failure for this job — recording it as a failure would falsely make the
// aggregate job terminal-failed/partial even when the owning dispatch succeeds
// (and GetJob only decodes the stored result; it never re-checks the campaign
// row). aggregateStatus therefore excludes skipped platforms from the failure
// tally, and a job with only skipped platforms terminalizes as succeeded (nothing
// revisits a running job — GetJob only reads it — so leaving it running would
// strand it until the staleness sweeper failed it, turning a correct deferral into
// a spurious failure). Full cross-request reconciliation (this job actively
// adopting the owner's result) is tracked under LFXV2-2665.
type platformResult struct {
	Platform   string `json:"platform"`
	OK         bool   `json:"ok"`
	Skipped    bool   `json:"skipped,omitempty"`
	CampaignID string `json:"campaign_id,omitempty"`
	Error      string `json:"error,omitempty"`
	// CampaignRowID, SlotVersion, Variant, FunnelStage and Tactic identify WHICH of the
	// brief's campaigns this result is about — this service's row, not the platform's id —
	// now that one platform can hold several (one per funnel stage or tactic). Set whenever
	// the result names a campaign row (a create, a reuse); empty on a failure that reached no
	// row. Reused is true when the campaign was NOT created by this request: an idempotent
	// retry, or a new_version request whose expected slot version was stale.
	CampaignRowID string `json:"campaign_row_id,omitempty"`
	SlotVersion   int    `json:"slot_version,omitempty"`
	Variant       string `json:"variant,omitempty"`
	FunnelStage   string `json:"funnel_stage,omitempty"`
	Tactic        string `json:"tactic,omitempty"`
	Reused        bool   `json:"reused,omitempty"`
	// ReusedCampaign is set beside Reused when the PLATFORM found the campaign by name and kept it
	// (#722, LinkedIn's same-name reuse in the campaign group), read back from the dispatch's Result
	// blob (see platformReuseFromResult): what the platform reported about that campaign when the
	// dispatch found it. Set on the fresh dispatch and on every later reuse of that row
	// (reuseResult); nil for a row whose campaign this service created, which the row describes.
	ReusedCampaign *reusedCampaignFacts `json:"reused_campaign,omitempty"`
	// HubspotURL is set only for the HubSpot email channel, read back out of the
	// campaign's own persisted Result blob (see hubspotURLFromResult) — nothing
	// upstream of the campaign row carries it.
	HubspotURL string `json:"hubspot_url,omitempty"`
	// Warnings lists operator warnings of a SUCCESSFUL dispatch: for the email channel, a hero
	// image that could not be re-hosted; for Google Ads, a Display or Demand Gen campaign with no
	// location targeting, or a Display one bidding toward the shared account's conversion goals
	// (#812, #813). Read back from the campaign's Result blob like HubspotURL; empty for every
	// other platform.
	Warnings []string `json:"warnings,omitempty"`
	// Reconcile is set only for domain.ErrDispatchClaimLost: the identifying fields of what the
	// dispatch created (see reconcileRef), because the campaign row that would have held its
	// result blob was never written. GetJob returns it as PlatformResult.reconcile (see
	// reconcileIdentifiers), so the lost-claim message's pointer to it is one a caller can follow.
	Reconcile map[string]any `json:"reconcile,omitempty"`
	// ReconcileTruncated is set when reconcileRef's payload bounds stopped collection before the
	// blob was exhausted, so Reconcile is a prefix (in sorted key order), not the whole set.
	ReconcileTruncated bool `json:"reconcile_truncated,omitempty"`
}

// hubspotURLFromResult reads the deep link a HubSpot dispatch stashed in the
// campaign's Result blob (see campaignFromHubSpot in internal/dispatch/hubspot.go).
// Any other platform's Result blob simply has no "hubspotUrl" key, so this
// decodes to "" for them rather than needing a platform check here.
func hubspotURLFromResult(result json.RawMessage) string {
	if len(result) == 0 {
		return ""
	}
	var probe struct {
		HubspotURL string `json:"hubspotUrl"`
	}
	if err := json.Unmarshal(result, &probe); err != nil {
		return ""
	}
	return probe.HubspotURL
}

// reusedCampaignFacts is what a platform reported about a campaign it found by name and reused
// instead of creating one (#722). GetJob returns it as PlatformResult.reused_campaign.
type reusedCampaignFacts struct {
	Status       string  `json:"status,omitempty"`
	BudgetAmount float64 `json:"budget_amount,omitempty"`
	BudgetType   string  `json:"budget_type,omitempty"`
	CreatedAt    string  `json:"created_at,omitempty"`
}

// platformReuseFromResult reads whether a dispatch's Result blob reports that the platform found
// the campaign by name and reused it (#722): LinkedIn's `campaignReused`, with the facts it recorded
// under `reusedCampaign`. Every other platform's blob has neither key and reports false. A blob that
// does not decode reports false too: the row is still the campaign, and calling it created is what
// every result did before #722. A reuse always comes with non-nil facts, empty when the platform
// reported none, because their presence is what tells a caller the platform found the campaign
// (whose record describes this service's row, not it) rather than this service reusing its own row.
func platformReuseFromResult(result json.RawMessage) (bool, *reusedCampaignFacts) {
	if len(result) == 0 {
		return false, nil
	}
	var probe struct {
		CampaignReused bool `json:"campaignReused"`
		ReusedCampaign *struct {
			Status       string  `json:"status"`
			BudgetAmount float64 `json:"budgetAmount"`
			BudgetType   string  `json:"budgetType"`
			CreatedAt    string  `json:"createdAt"`
		} `json:"reusedCampaign"`
	}
	if err := json.Unmarshal(result, &probe); err != nil || !probe.CampaignReused {
		return false, nil
	}
	if probe.ReusedCampaign == nil {
		return true, &reusedCampaignFacts{}
	}
	return true, &reusedCampaignFacts{
		Status:       probe.ReusedCampaign.Status,
		BudgetAmount: probe.ReusedCampaign.BudgetAmount,
		BudgetType:   probe.ReusedCampaign.BudgetType,
		CreatedAt:    probe.ReusedCampaign.CreatedAt,
	}
}

// platformWarningsFromResult reads the warnings a dispatch stashed under the "warnings" key of
// the campaign's Result blob: HubSpot's hero-image warning, and Google Ads' no-location and
// account-goals warnings (#812, #813; googleads.CampaignResult.Warnings). Any other platform's
// blob has no such key and decodes to nil.
func platformWarningsFromResult(result json.RawMessage) []string {
	if len(result) == 0 {
		return nil
	}
	var probe struct {
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal(result, &probe); err != nil {
		return nil
	}
	return probe.Warnings
}

// Start creates a queued job for the brief and launches dispatch asynchronously,
// returning the job id immediately. The caller polls GetJob for progress.
//
// approvedVersion is the brief version the caller observed as 'approved'. Job
// creation is gated on the brief still being approved at that exact version
// (CreateJobForApprovedBrief), closing the approve→dispatch TOCTOU race: a
// concurrent ReplaceBrief (resets to draft) or ArchiveBrief committing between the
// caller's approval read and job creation bumps the brief's version; the guard
// (a SELECT ... FOR UPDATE re-check inside the job-insert transaction) then fails
// and Start returns domain.ErrStaleApproval (mapped to 409) rather than launching
// paid campaigns from a stale "approved" snapshot.
//
// The dispatch goroutine runs under the orchestrator's root context (not the
// request context), so it survives the request ending but can still be cancelled
// by Shutdown when the drain deadline expires.
// It takes NO caller token. Dispatch results are indexed by co-committing an outbox row (see
// campaignIndexPayload), which the relay publishes with the SERVICE credential — deliberately,
// because by publish time the originating request is long gone and its JWT may have expired.
//
// The ACTOR, unlike the token, IS captured — here, from the request context, because this is
// the last point at which it exists. The decoded value (name, email, principal) has no expiry,
// so none of the reasoning that rules out capturing the JWT applies to it. Every campaign row
// this run writes attributes to that person: they authorized the spend, which is the question
// created_by exists to answer, and it is not the same question as "who was authenticated when
// some later goroutine got around to writing the row".
// StartOptions carries the per-request choices that change WHAT a dispatch creates rather
// than how. The zero value is the behaviour Start has always had.
type StartOptions struct {
	// NewVersion asks for ANOTHER campaign on each platform slot that already holds a
	// completed one, instead of the idempotent reuse a repeat create otherwise gets. See
	// dispatchPlatform for exactly when it applies.
	NewVersion bool
	// ExpectedSlotVersions is, per platform, the slot version of the latest live campaign the
	// caller SAW when it asked for another one (0 when it saw none). With NewVersion it is a
	// compare-and-set: the next version is claimed only while the slot's latest live campaign
	// is still that one, and otherwise the latest campaign is returned as a reuse. That is what
	// makes a double click, a reload, a second tab or a late replay of a new_version request
	// create exactly one campaign: every repeat carries a stale expectation. Required for every
	// platform when NewVersion is set (the service refuses the request otherwise); ignored
	// without NewVersion, where a repeat is already a retry.
	ExpectedSlotVersions map[model.Provider]int
	// Labels is what a newly claimed campaign is labelled with (funnel stage, tactic). Written
	// only on a row this request's claim INSERTS; an existing slot version keeps its labels.
	Labels model.CampaignLabels
	// RequireFresh is for a caller whose request is only satisfied by a campaign THIS job creates
	// (staging an approved email configuration, #783). A plain create answers with the campaign the
	// slot already holds, or skips while another request is creating one, and either way the job
	// succeeds with none of this request's config applied. With RequireFresh both are failures, on
	// every path (see requireFresh), and a retained partial of an earlier job is not resumed.
	RequireFresh bool
}

// requireFresh turns a result whose campaign this job did not create into a failure, for a request
// that set StartOptions.RequireFresh. It reads the finished result instead of guarding each reuse
// and skip in dispatchPlatform, so a path added there later is covered too. A reuse keeps Reused and
// the existing campaign's identity, so the caller can point at the campaign that got there first.
func requireFresh(res platformResult) platformResult {
	switch {
	case res.Reused:
		res.OK = false
		res.Error = "another request already created this brief's campaign on this platform, so none of this request's settings were applied"
	case res.Skipped:
		res.Skipped = false
		res.Error = "another request is creating this brief's campaign on this platform, so this request created nothing and none of its settings were applied"
	}
	return res
}

// Start is StartWithOptions with the zero StartOptions: a repeat create is a retry.
func (o *Orchestrator) Start(ctx context.Context, brief *model.CampaignBrief, approvedVersion int64, platforms []model.Provider, config json.RawMessage) (string, error) {
	return o.StartWithOptions(ctx, brief, approvedVersion, platforms, config, StartOptions{})
}

// StartWithOptions creates the job and launches the asynchronous per-platform dispatch.
func (o *Orchestrator) StartWithOptions(ctx context.Context, brief *model.CampaignBrief, approvedVersion int64, platforms []model.Provider, config json.RawMessage, opts StartOptions) (string, error) {
	// Register the run with the drain WaitGroup under the lock so a concurrent
	// Shutdown can't start waiting between the draining check and wg.Add (which
	// would let an untracked goroutine outlive Shutdown).
	o.mu.Lock()
	if o.draining {
		o.mu.Unlock()
		return "", &briefs.ConnServiceUnavailableError{Code: "503", Message: "service is shutting down; try again"}
	}
	o.wg.Add(1)
	o.mu.Unlock()

	// Create the job ONLY if the brief is still approved at the version the caller
	// read. This re-verifies approval atomically with job creation, so a concurrent
	// replace/archive that commits in the approve→dispatch window causes this
	// request to FAIL (ErrConflict → 409) instead of dispatching from stale state.
	job, err := o.jobs.CreateJobForApprovedBrief(ctx, brief.ProjectID, brief.ID, approvedVersion)
	if err != nil {
		o.wg.Done()
		return "", err
	}

	// Defensively copy the caller-owned slices before handing them to the async
	// goroutine, so a caller that reuses/mutates its platforms slice or config
	// bytes after Start returns can't race the dispatch run.
	platformsCopy := append([]model.Provider(nil), platforms...)
	configCopy := append(json.RawMessage(nil), config...)

	// Parent the run on the orchestrator's root context (not the request context),
	// so it survives the request ending but can still be cancelled by Shutdown if
	// the drain deadline expires.
	dispatchCtx := o.rootCtx
	// Read the actor from the REQUEST ctx, before it goes out of scope. Below this line
	// the only context in play is o.rootCtx, which carries no actor.
	by := attributedActor(ctx, "dispatch campaign brief")
	go func() {
		defer o.wg.Done()
		o.run(dispatchCtx, job.ID, brief, platformsCopy, configCopy, by, opts)
	}()

	return job.ID, nil
}

// run performs the parallel per-platform dispatch and finalizes the job.
func (o *Orchestrator) run(ctx context.Context, jobID string, brief *model.CampaignBrief, platforms []model.Provider, config json.RawMessage, by *model.Actor, opts StartOptions) {
	// Mark the job running. Don't abort dispatch on failure (the work should still
	// proceed and the final status write will correct it), but log it — silently
	// dropping this can leave a job stuck at "queued" in the client's view.
	if err := o.jobs.UpdateJobStatus(ctx, jobID, model.JobRunning, nil, ""); err != nil {
		slog.ErrorContext(ctx, "failed to mark campaign job running", "job_id", jobID, "error", err)
	}
	// Recorded after the write is ATTEMPTED rather than only on success: the job is
	// running either way (dispatch proceeds below regardless), so gating this on the
	// write would under-count running jobs during a database blip and make the
	// transition counters disagree with the work actually performed.
	o.dispatchMetrics().RecordJobTransition(ctx, model.JobRunning)

	results := make([]platformResult, len(platforms))
	g, gctx := errgroup.WithContext(ctx)

	for i, p := range platforms {
		i, p := i, p
		g.Go(func() (rerr error) {
			// A single platform failure must not cancel the others, so we never
			// return a non-nil error from the group; failures are recorded.
			res := platformResult{Platform: string(p)}

			// Bound concurrent dispatches process-wide (across all jobs) via the
			// shared semaphore. Honor cancellation so a draining shutdown doesn't
			// block here, and bound the wait so a large backlog can't keep a job
			// queued so long it looks stuck to the recovery sweep (which would then
			// wrongly fail a still-live job). If no slot frees in time, record this
			// platform as failed and let the job finalize promptly.
			queueCtx, cancelQueue := context.WithTimeout(gctx, dispatchQueueTimeout)
			select {
			case o.sem <- struct{}{}:
				cancelQueue()
				defer func() { <-o.sem }()
			case <-queueCtx.Done():
				cancelQueue()
				if gctx.Err() != nil {
					res.Error = "dispatch cancelled"
				} else {
					res.Error = "dispatch queue timed out waiting for a slot"
				}
				results[i] = res
				o.dispatchMetrics().RecordDispatch(gctx, p, dispatchOutcomeFailure)
				return nil
			}

			// dispatched records that dispatchPlatform RETURNED and its result was
			// already stored in results[i]. It is what makes the recover arm below
			// able to tell "the dispatch itself panicked" from "the dispatch
			// succeeded and something after it panicked" — see there for why the
			// distinction decides whether a paid campaign gets reported as failed.
			dispatched := false

			// Recover from a panic in a dispatcher (or future code here): a panic
			// in this detached goroutine would otherwise crash the whole process
			// mid-job. Record it as a platform failure and keep the group intact.
			defer func() {
				if r := recover(); r != nil {
					slog.ErrorContext(gctx, "panic during platform dispatch", "platform", p, "job_id", jobID, "panic", r)
					// Only synthesize a failure when the dispatch had NOT already
					// completed. A panic raised AFTER dispatchPlatform returned (the
					// outcome-recording call below is the only such code today) must
					// not rewrite a stored success: the campaign really was created
					// upstream, and reporting it failed would invite a reconcile or
					// retry that could double-create a PAID campaign. Losing the
					// metric for that platform is the strictly cheaper failure.
					//
					// rerr is cleared on BOTH arms: recovering but returning the panic
					// as the group error would cancel every sibling platform's context,
					// which is the crash this recovery exists to prevent.
					rerr = nil
					if dispatched {
						return
					}
					res.OK = false
					res.Error = "internal error during dispatch"
					results[i] = res
					// A panic gets its OWN outcome rather than folding into "failure":
					// it is a bug in this service, not an upstream platform refusing a
					// campaign, and the two want different responses from whoever is
					// on call. The recovered value is NEVER used as a label — it is
					// unbounded and can embed ids.
					o.dispatchMetrics().RecordDispatch(gctx, p, dispatchOutcomePanic)
					rerr = nil
				}
			}()

			// Deliberately a NEW variable rather than assigning the outer res, which
			// the recover arm rewrites into a failure. Keeping the completed dispatch
			// out of res, together with the `dispatched` flag the recover arm checks,
			// is what stops a panic raised AFTER this point (the recording call below)
			// from turning a created-upstream campaign into a failed result.
			done := o.dispatchPlatform(gctx, jobID, brief, p, config, by, opts)
			if opts.RequireFresh {
				done = requireFresh(done)
			}
			results[i] = done
			// Set BEFORE the recording call: it is the only code that can panic after
			// the result is stored, and the flag is what tells the recover arm not to
			// overwrite it.
			dispatched = true
			o.dispatchMetrics().RecordDispatch(gctx, p, dispatchOutcomeFor(done))
			return nil
		})
	}
	// Wait for all dispatches to finish. Each goroutine returns nil and records
	// per-platform failures in results, so g.Wait() is expected to be nil; it is
	// checked only as a defensive guard in case a future change starts returning
	// an error from a Go func (errgroup.Wait returns the first such error).
	if werr := g.Wait(); werr != nil {
		slog.ErrorContext(ctx, "campaign dispatch returned an error", "job_id", jobID, "error", werr)
	}

	// Finalize on a context detached from cancellation: on the drain-timeout path
	// Shutdown cancels this run's ctx, and using it for the terminal write would
	// guarantee the write fails and leave the job stuck non-terminal. A bounded
	// detached context lets the job always reach a terminal state.
	finCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), jobFinalizeTimeout)
	defer cancel()

	// The TERMINAL transitions below are recorded only on a SUCCESSFUL status write,
	// the opposite of the RUNNING transition above, which is deliberately recorded on
	// attempt. The asymmetry is the point: campaign_job_transitions_total exists so a
	// stuck job shows up as a gap between the running count and the terminal count.
	// A job whose terminal write failed is still `running` in the database and IS the
	// stuck job the alert hunts, so counting its terminal here would close the gap for
	// exactly the rows the metric exists to expose. Such rows are terminalized later by
	// the recovery sweeper (FailStuckJobs), which records the terminal transition for
	// each row it recovers — that is where the gap closes, and it stays open until then.
	status := aggregateStatus(results)
	payload, err := json.Marshal(results)
	if err != nil {
		// Don't store a null result (which would make the job unpollable);
		// record the marshal failure in the job's error field and fail the job.
		slog.ErrorContext(finCtx, "failed to marshal job result", "job_id", jobID, "error", err)
		o.terminalize(finCtx, jobID, model.JobFailed, nil, "failed to serialize job result: "+err.Error())
		return
	}
	o.terminalize(finCtx, jobID, status, payload, "")
}

// terminalize writes a job's TERMINAL status and records the transition only if
// that write succeeded. Both finalize paths (the normal one and the marshal
// failure) go through it so the metric can never be recorded for a status that
// did not persist — see the asymmetry note at the finalize site for why the
// terminal transition is guarded where the RUNNING one is not.
func (o *Orchestrator) terminalize(ctx context.Context, jobID string, status model.JobStatus, payload []byte, jobErr string) {
	if err := o.jobs.UpdateJobStatus(ctx, jobID, status, payload, jobErr); err != nil {
		slog.ErrorContext(ctx, "failed to finalize campaign job", "job_id", jobID, "error", err)
		return
	}
	o.dispatchMetrics().RecordJobTransition(ctx, status)
}

// dispatchOutcomeFor maps a platform result onto the CLOSED outcome enum. Skipped
// is checked before OK because a skipped platform is reported with OK=true (no
// campaign was created, so counting it as a success would inflate the dispatch
// success rate with work never attempted).
func dispatchOutcomeFor(res platformResult) string {
	switch {
	case res.Skipped:
		return dispatchOutcomeSkipped
	case res.OK:
		return dispatchOutcomeSuccess
	default:
		return dispatchOutcomeFailure
	}
}

// dispatchPlatform creates (or reuses) the campaign for a single platform.
// Single-flight is enforced by an atomic claim row (ClaimCampaignDispatch:
// INSERT ... ON CONFLICT (brief_id, platform, variant, slot_version) ... DO NOTHING, in a
// short transaction under the per-slot advisory lock, which waits only for local statements
// on the same slot and holds nothing after commit) — so two concurrent create-campaigns for
// the same slot version cannot both create an upstream campaign: exactly one wins the claim
// (the unique index arbitrates); the other reuses the existing row or, if it's still pending, is
// reported in-progress. campaign_id is always the upstream platform id, so the
// field means the same on the reuse and create paths.

// googleAdsChannelSearchName is the `channel` value that means the default Search
// campaign. Duplicated from internal/dispatch rather than imported: dispatch imports
// this package, so the dependency cannot run the other way.
const googleAdsChannelSearchName = "search"

// googleAdsChannelDemandGenName mirrors internal/dispatch's googleAdsChannelDemandGen for
// the same reason googleAdsChannelSearchName mirrors its sibling: dispatch imports this
// package, so the dependency cannot run the other way.
const googleAdsChannelDemandGenName = "demand-gen"

// googleAdsChannelPerformanceMaxName mirrors internal/dispatch's
// googleAdsChannelPerformanceMax, for the same reason as the two above.
//
// This list is not optional upkeep. A channel the dispatcher creates but this file has
// not heard of resolves to VariantInvalid and is refused BEFORE the dispatcher ever
// runs — so the create path exists, builds and tests green, and is nonetheless
// unreachable through the orchestrator. Any new channel must be added here in the same
// commit as its dispatch arm.
const googleAdsChannelPerformanceMaxName = "performance-max"

// googleAdsChannelVideoName mirrors internal/dispatch's googleAdsChannelVideo, under the
// same rule the comment above states.
const googleAdsChannelVideoName = "video"

// googleAdsChannelDisplayName mirrors internal/dispatch's googleAdsChannelDisplay, under
// the same rule.
const googleAdsChannelDisplayName = "display"

// variantForDispatch reads WHICH of a platform's campaign types this dispatch is for,
// out of the same config envelope the dispatcher will read.
//
// It exists because (brief, platform) is not a unique slot for Google: its UI offers
// Search and Demand Gen as simultaneous checkboxes (Performance Max next), so one
// brief legitimately holds several google-ads campaigns. Without this, the
// idempotency fast path below matched the FIRST google-ads campaign for the brief and
// reported a Demand Gen dispatch as already done — returning the Search campaign's id
// without ever calling Google. Observed 2026-08-13.
//
// Every other provider returns VariantDefault: Meta's and Reddit's `objective`
// configures a single campaign rather than multiplying it, and the rest have no such
// concept. Their slot key is unchanged in behaviour, just spelled with a third column.
//
// A MALFORMED or unknown value resolves to VariantInvalid, which dispatchPlatform
// refuses BEFORE the idempotency lookup and the claim — so it writes no row and cannot
// collide with a real campaign's slot. Defaulting a typo would spend one channel's
// budget on another, and routing it through a shared slot let two concurrent malformed
// requests collide into a false success (see the refusal in dispatchPlatform).
func variantForDispatch(p model.Provider, config json.RawMessage) string {
	if p != model.ProviderGoogleAds || len(config) == 0 {
		return model.VariantDefault
	}
	var envelope struct {
		GoogleAds struct {
			Channel string `json:"channel"`
		} `json:"googleAdsConfig"`
	}
	if err := json.Unmarshal(config, &envelope); err != nil {
		// Undecodable config must NOT claim the default slot. The intent was to let the
		// dispatcher report the specific decode error, but the idempotency lookup runs FIRST:
		// when a Search/default campaign already exists for this brief, the malformed request
		// matched that row, was reported as a reused success, and the dispatcher never ran —
		// so the error it was supposed to surface never surfaced, and the caller was told a
		// campaign it never validly asked for had been created.
		//
		// VariantInvalid is a slot no create ever writes, so the lookup always misses and the
		// dispatch proceeds to the decode error. It cannot collide with a real campaign.
		return model.VariantInvalid
	}
	ch := strings.ToLower(strings.TrimSpace(envelope.GoogleAds.Channel))
	// Explicit "search" and an ABSENT channel dispatch the identical Search campaign, so
	// they must share a slot. They did not: absence normalized to 'default' (what every
	// pre-000021 row was backfilled to) while "search" claimed a slot of its own — so the
	// updated UI, which now names the channel explicitly, would miss the existing row for
	// a brief created before it and create a SECOND paid Search campaign.
	//
	// Collapsing to 'default' rather than migrating the old rows to 'search' keeps the
	// backfill honest: 'default' means "this platform's only campaign", which is exactly
	// what those rows are.
	if ch == googleAdsChannelSearchName {
		return model.VariantDefault
	}
	// An UNSUPPORTED channel must not land on a real slot. `NormalizeVariant` is a
	// pass-through for any non-empty value, so a caller sending `channel:"default"` — valid
	// JSON, not an accepted Google channel — resolved to the Search slot: the idempotency
	// fast path then found that brief's existing Search campaign and returned its id as a
	// SUCCESS, so the dispatcher never ran and never rejected the unsupported channel. The
	// caller was told a campaign it never validly asked for had been created.
	//
	// This is the same shape as the undecodable-config case above and takes the same answer:
	// a slot no create path writes, so the lookup always misses and the dispatch proceeds to
	// the dispatcher's own "unsupported channel" error. Validating HERE instead would
	// duplicate the dispatcher's channel list in a second place and let the two drift.
	if !googleAdsChannelIsSupported(ch) {
		return model.VariantInvalid
	}
	return model.NormalizeVariant(ch)
}

// googleAdsChannelIsSupported reports whether a channel string names a Google Ads campaign
// type this service creates. It deliberately mirrors — rather than re-derives — the
// dispatcher's switch: the dispatcher owns the decision and produces the caller-facing
// error, and this exists only so an unsupported value cannot be filed under a slot a real
// campaign occupies before that error is reached.
func googleAdsChannelIsSupported(ch string) bool {
	// An ABSENT channel is supported and means Search — that is what every brief created
	// before the channel field existed sends, and the dispatcher's own switch has the same
	// empty-string arm. Treating it as unsupported would file every one of those on
	// VariantInvalid and refuse the platform's most common create.
	return ch == "" ||
		ch == googleAdsChannelSearchName ||
		ch == googleAdsChannelDemandGenName ||
		ch == googleAdsChannelPerformanceMaxName ||
		ch == googleAdsChannelVideoName ||
		ch == googleAdsChannelDisplayName
}

func (o *Orchestrator) dispatchPlatform(ctx context.Context, jobID string, brief *model.CampaignBrief, p model.Provider, config json.RawMessage, by *model.Actor, opts StartOptions) platformResult {
	res := platformResult{Platform: string(p)}

	// Fast path: if this pair already has a completed campaign (upstream id set),
	// reuse it — idempotent, and valid even if no dispatcher is registered for the
	// platform anymore. A real DB error here (anything other than "no such row") must
	// NOT be swallowed as "no existing campaign": proceeding to claim/dispatch when an
	// existing campaign simply couldn't be loaded risks a duplicate upstream create.
	// Only ErrNotFound is a clean "nothing yet, proceed".
	variant := variantForDispatch(p, config)
	// An invalid variant is refused HERE, before the lookup and the claim, rather than
	// being routed through a shared VariantInvalid slot.
	//
	// Routing it through the slot was wrong even though no CREATE writes that slot: the
	// CLAIM does. ClaimCampaignDispatch inserts a pending row keyed on the variant, so two
	// concurrent malformed requests both derive VariantInvalid, one wins the claim and the
	// other is marked Skipped — and aggregateStatus excludes skipped platforms from the
	// failure tally, so a wholly-skipped job terminalizes as SUCCEEDED. The caller sends
	// invalid config and is told it worked. A stranded _invalid claim (see the KNOWN
	// RESIDUAL GAP note on the skip path) makes that permanent rather than a one-off race.
	//
	// Refusing before any row is written removes the shared slot entirely, so there is
	// nothing to collide over and the caller gets the decode error it should have had.
	if variant == model.VariantInvalid {
		// VariantInvalid has TWO causes and they are not the same problem for the caller:
		// a config that did not decode at all, and one that decoded but named a channel
		// this service does not support. Reporting both as "unsupported channel" sends
		// someone hunting a channel value in a payload that never parsed. `config` is
		// still in hand here, so the cause is re-derived rather than threaded through a
		// second sentinel.
		var probe map[string]json.RawMessage
		if jerr := json.Unmarshal(config, &probe); jerr != nil {
			res.Error = fmt.Sprintf("invalid platform config for %s: config could not be decoded", p)
		} else {
			res.Error = fmt.Sprintf("invalid platform config for %s: unsupported channel", p)
		}
		return res
	}
	// The lookup returns the slot's LATEST live campaign, and slotVersion is which campaign
	// on the slot this dispatch claims: the latest one for a retry, the one after it for a
	// deliberate new version, and the first when the slot is empty.
	//
	// A new-version request also needs the highest slot version ever used, and reads it in the
	// same statement as the latest (see GetCampaignByPlatformWithMaxSlotVersion for why one). So
	// does a plain create on a versioned slot: once a campaign there was deleted (retired as gone
	// upstream, #737, or deleted by hand), an empty slot must not be claimed at version 1 again,
	// which would compose the deleted campaign's upstream name.
	var (
		existing *model.Campaign
		maxUsed  int
		liveIDs  []string
		lerr     error
		// retiredForNewVersion: the claim below takes a version past every used one the way a
		// new_version request does, and so refuses one a concurrent request used and deleted since
		// this read. Set for a versioned slot whose latest campaign was just retired as gone
		// upstream, and for a plain create on a versioned slot whose every campaign was deleted.
		retiredForNewVersion bool
		// seen: the live campaigns this read found on the slot, for the claim to recheck under the
		// slot lock, so an adopt that binds slot 1 after this read refuses the claim instead of
		// landing beside it (#740). Set on the paths that claim a version past every used one; nil elsewhere, where the
		// claimed version is the one an adopt would take, or one this read saw live.
		seen *domain.SlotSeen
	)
	if opts.NewVersion || model.ProviderSupportsSlotVersions(p) {
		existing, maxUsed, liveIDs, lerr = o.campaigns.GetCampaignByPlatformWithMaxSlotVersion(ctx, brief.ProjectID, brief.ID, p, variant)
	} else {
		existing, lerr = o.campaigns.GetCampaignByPlatform(ctx, brief.ProjectID, brief.ID, p, variant)
	}
	slotVersion := model.FirstSlotVersion
	// The compare-and-set a new_version request carries: the slot version of the latest live
	// campaign the caller saw (0 for none). See StartOptions.ExpectedSlotVersions.
	expected, hasExpected := opts.ExpectedSlotVersions[p]
	switch {
	case lerr == nil && isReusableCampaign(existing) && opts.NewVersion && (!hasExpected || expected != existing.SlotVersion):
		// A new_version request whose expectation is STALE: the latest live campaign is not the
		// one the caller saw, so this is a double click, a reload, a second tab or a late replay
		// of a request that already made its campaign. Return the latest campaign as a reuse —
		// the same answer a plain retry gets — and claim nothing. A missing expectation is
		// treated as stale too: the service refuses a new_version request without one, so only
		// a direct caller of the orchestrator can reach here without it, and the safe reading
		// of "I did not say which campaign I saw" is "do not make another".
		reuseResult(&res, existing)
		return res
	case lerr == nil && isReusableCampaign(existing) && opts.NewVersion:
		// The caller asked for ANOTHER campaign and the latest one is complete, so this is
		// the deliberate second create the slot version exists for — not a retry. Claim the
		// next slot version; the reuse below would hand back the campaign they already have.
		//
		// Not idempotent across repeats by design: each new-version request that finds the
		// latest campaign complete makes one more. Two CONCURRENT ones compute the same
		// next version and the claim lets exactly one through (the other is skipped or
		// reuses the winner), which is what covers a double-submitted form.
		//
		// Numbered past every version the slot has EVER used, not just the live latest: a
		// deleted campaign keeps its upstream name, so reusing its version would compose that
		// name again and a name-based lookup would return the deleted campaign as this one.
		slotVersion = max(existing.SlotVersion, maxUsed) + 1
		seen = &domain.SlotSeen{LiveIDs: liveIDs}
	case lerr == nil && isReusableCampaign(existing):
		// A COMPLETED campaign (created / created_degraded — both terminal, since a
		// re-dispatch can't repair a degraded sub-step). Reuse it idempotently. A
		// retained partial orphan (group_created/unconfirmed, or an id-less row) is NOT
		// terminal, so it falls through to the claim/reconcile path below.
		//
		// Unless its upstream object is GONE: the row was otherwise reused forever, so a HubSpot
		// draft deleted in HubSpot could never be staged again, and a Google campaign removed in
		// Google Ads came back from every later create as this create's success (#737). Then the
		// row has just been retired and the slot is empty.
		outcome, replacement := o.retireIfGoneUpstream(ctx, jobID, brief, p, variant, existing, by)
		switch outcome {
		case retireFreed:
			// The slot is empty: claim it below. Two requests can both get here for the same
			// deleted campaign; the single-flight claim lets exactly one create the replacement.
		case retireReplaced:
			// A concurrent request already created the replacement. That is this request's
			// answer too, not the deleted campaign's id.
			reuseResult(&res, replacement)
			return res
		case retireInFlight:
			replacementInFlight(&res, replacement)
			return res
		default:
			reuseResult(&res, existing)
			return res
		}
		if !model.ProviderSupportsSlotVersions(p) {
			// A slot with no versions claims its one version afresh, exactly as for a brief never
			// dispatched to this platform.
			slotVersion = existing.SlotVersion
			break
		}
		// A versioned slot numbers the replacement past every version it has EVER used, for the
		// reason the new_version branch above gives: the retired campaign keeps its upstream
		// name, so reusing its version would compose that name again. The claim below is then
		// the new_version claim, which refuses a version a concurrent request used and deleted
		// since this read.
		next, liveAfterRetire, done := o.nextVersionAfterRetire(ctx, jobID, brief, p, variant, existing, by, &res)
		if done {
			return res
		}
		slotVersion = next
		retiredForNewVersion = true
		seen = &domain.SlotSeen{LiveIDs: liveAfterRetire}
	case lerr == nil && opts.NewVersion:
		// A new_version request whose latest campaign is UNFINISHED claims NOTHING. A plain
		// retry claims the unfinished version (below), but a new_version request cannot: the
		// unfinished row may belong to a LATER request than the one this caller saw (a replay
		// expecting slot 1 finding slot 3 in flight, with slot 2 complete in between), and if
		// that row's claim were released between this read and a claim here, the claim would
		// insert it afresh and dispatch another paid campaign under a stale expectation. So it
		// answers from the row it read, exactly as the claim's !claimed branch would: an orphan
		// that recorded something upstream needs reconciliation, a bare pending row is skipped.
		identifyRow(&res, existing)
		if existing.PlatformCampaignID != "" || len(existing.Result) > 0 {
			res.CampaignID = existing.PlatformCampaignID
			res.Error = "a prior dispatch left an incomplete campaign upstream; reconciliation required"
			return res
		}
		res.Skipped = true
		res.Error = "skipped: another campaign on this platform is still being created; retry new_version once it finishes"
		return res
	case lerr == nil:
		// The latest campaign is unfinished, so claim ITS slot version (a plain retry; a
		// new_version request is answered above without claiming): starting another campaign alongside an in-flight or orphaned one would
		// spend twice while the first is still unresolved. The claim then reports it the
		// way it always has (skipped while in flight, reconciliation required if orphaned).
		slotVersion = existing.SlotVersion
		// A row exists but is not a completed campaign — either it has no upstream id
		// yet (a prior pending/failed attempt) OR it is a retained partial orphan
		// (pending status WITH an upstream id, recorded for reconciliation after a
		// mid-flow failure). In both cases fall through to the claim path, which
		// reconciles it rather than falsely reporting the pending orphan as a success.
	case errors.Is(lerr, domain.ErrNotFound) && maxUsed > 0:
		// No LIVE campaign, but the slot has used versions before and every one was deleted.
		// Number past them for the same reason as above: version 1 would compose the deleted
		// campaign's upstream name again and a name-based lookup would return it. A plain create
		// lands here too (#737): after a retirement whose follow-up failed, its retry finds the
		// slot empty, and claiming version 1 again would recreate the removed campaign's name.
		slotVersion = maxUsed + 1
		retiredForNewVersion = true
		seen = &domain.SlotSeen{}
	case errors.Is(lerr, domain.ErrNotFound):
		// No campaign for this pair yet — fall through to claim/dispatch.
	default:
		// A transient/real DB failure — surface it as a platform failure rather than
		// dispatching blind (which could duplicate an existing-but-unloaded campaign).
		slog.ErrorContext(ctx, "idempotency lookup failed", "platform", p, "job_id", jobID, "error", lerr)
		res.Error = "could not check for an existing campaign"
		return res
	}

	// Resolve the dispatcher BEFORE claiming: a "no dispatcher" outcome must not
	// leave a permanent pending claim that blocks the pair forever (which, with
	// the currently-empty dispatcher map, would happen on every request).
	d, ok := o.dispatchers[p]
	if !ok {
		res.Error = "no dispatcher registered for platform"
		return res
	}

	// Single-flight claim: atomically insert a 'pending' placeholder for this slot version
	// of (brief, platform, variant). Exactly one worker across all replicas wins (the unique
	// index arbitrates). The INSERT runs in a short transaction under the per-slot advisory
	// lock — it waits only for local statements on the same slot, and nothing is held once
	// it commits, so no connection is held across the platform call below.
	// Every new_version claim, whichever version it targets, also refuses a version a concurrent
	// request completed and deleted since this request read the slot (ClaimNewCampaignVersion): the
	// live-row index alone would admit it again and recompose the deleted campaign's upstream name.
	// On a versioned slot every claim refuses such a version, a plain create's included: one that
	// read a never-used slot could otherwise insert version 1 after a concurrent request created,
	// retired and replaced it, composing the removed campaign's name again (#737).
	// A claim with a seen also refuses when the slot gained a live campaign this read did not see
	// (ErrSlotChangedSinceRead, #740).
	var (
		claimed bool
		err     error
	)
	if opts.NewVersion || retiredForNewVersion || model.ProviderSupportsSlotVersions(p) {
		claimed, existing, err = o.campaigns.ClaimNewCampaignVersion(ctx, brief.ProjectID, brief.ID, p, variant, slotVersion, jobID, by, opts.Labels, seen)
	} else {
		claimed, existing, err = o.campaigns.ClaimCampaignDispatch(ctx, brief.ProjectID, brief.ID, p, variant, slotVersion, jobID, by, opts.Labels)
	}
	if errors.Is(err, domain.ErrSlotChangedSinceRead) {
		// An adopt or another request put a live campaign on the slot after this read. That
		// campaign is this request's answer, as it is for a stale new_version request: reused when
		// complete, otherwise reported as still being created or as needing reconciliation.
		if isReusableCampaign(existing) {
			reuseResult(&res, existing)
			return res
		}
		slotChangedInFlight(&res, existing)
		return res
	}
	if errors.Is(err, domain.ErrSlotVersionUsed) {
		// A concurrent request took this version, completed and was deleted between our read and
		// our claim: the losing half of a double submit, so skipped like any other.
		res.Skipped = true
		res.Error = "skipped: a concurrent new_version request already used this version"
		return res
	}
	if err != nil {
		slog.ErrorContext(ctx, "claim dispatch failed", "platform", p, "job_id", jobID, "error", err)
		res.Error = "could not claim campaign dispatch"
		return res
	}
	// A retained partial a dispatcher can finish (#898) is taken over at the same slot version,
	// so the retry reaches the dispatcher holding the row's own claim. Anything else falls
	// through to the answers below, exactly as before.
	// Not for RequireFresh: that campaign was created from the earlier request's config.
	reclaimed := false
	if !claimed && !opts.RequireFresh {
		if row := o.reclaimRetainedPartial(ctx, jobID, d, config, slotVersion, existing, by); row != nil {
			claimed, existing, reclaimed = true, row, true
		}
	}
	if !claimed {
		// Another worker owns (or already completed) this pair.
		if isReusableCampaign(existing) {
			// Already created upstream AND completed (created / created_degraded) —
			// reuse it (idempotent). A non-terminal row WITH an id (a retained partial
			// orphan) is not a success, so it falls through to the skip path below rather
			// than being reported as a completed campaign.
			reuseResult(&res, existing)
			return res
		}
		// A retained partial ORPHAN is distinguishable from a claim held by a still-
		// running worker: a prior dispatch failed mid-flow after (maybe) creating the
		// upstream campaign, and NOTHING will revisit it. It presents in two shapes, both
		// of which must be caught so aggregateStatus can't mark an all-skipped retry job
		// `succeeded` and hide the orphan:
		//   1. a non-empty PlatformCampaignID (the created upstream id was recorded), or
		//   2. an id-less partial that still carries a Result reconcile blob (the
		//      ambiguous-create / group-orphan case — the id is empty by design but the
		//      row was persisted WITH Result so it's reconcilable; see the retain branch
		//      persist condition, which keeps such a row when len(Result) > 0).
		// Either shape is reported as a FAILURE (reconciliation required), NOT a skip.
		// (Automatic name-based reconciliation is tracked in LFXV2-2665.)
		if existing != nil && (existing.PlatformCampaignID != "" || len(existing.Result) > 0) {
			slog.ErrorContext(ctx, "retained partial orphan found on retry; reconciliation required",
				"platform", p, "job_id", jobID, "platform_campaign_id", existing.PlatformCampaignID, "has_result", len(existing.Result) > 0)
			res.CampaignID = existing.PlatformCampaignID
			res.Error = "a prior dispatch left an incomplete campaign upstream; reconciliation required"
			// Name the row to reconcile: for an id-less partial it is the only handle a caller
			// gets, and on a platform with several campaigns it says which one.
			identifyRow(&res, existing)
			return res
		}
		// A BARE pending claim (no upstream id AND no Result blob): typically a claim
		// held by another still-running worker, so we treat it as SKIPPED rather than
		// re-dispatching (the point of the claim). Recording a skip as a failure would
		// falsely drive THIS job to terminal failed/partial even when the owner succeeds
		// (GetJob only decodes the stored result and never re-checks the campaign row, so
		// the false failure would be permanent). aggregateStatus excludes skipped
		// platforms from the failure tally and returns succeeded for a wholly-skipped job.
		//
		// KNOWN RESIDUAL GAP: a bare pending claim can ALSO be a terminally-stranded row
		// — e.g. a dispatcher that returned (nil, err) after possibly creating a campaign
		// but with no reconcile detail, a failed partial persist, or a panic after the
		// claim. Those are indistinguishable HERE from a live owner without a claim
		// lease/timestamp, so such a stranded claim can still let an all-skipped retry
		// report succeeded. Disambiguating an active owner from a terminal/unknown claim
		// requires the claim-lease (claimed_at) reconciliation work tracked in LFXV2-2665;
		// this PR closes the id-carrying and Result-carrying cases, which are the ones
		// that persist a reconcilable signal.
		res.Skipped = true
		res.Error = "skipped: another concurrent dispatch owns this platform"
		return res
	}

	// We own the claim (a 'pending' row now exists). If we fail BEFORE the
	// upstream campaign is created, release the pending claim so the pair isn't
	// blocked and can be retried. Once the upstream campaign exists, we do NOT
	// release (the row is the record of the created campaign / recoverable orphan).
	releaseClaim := func() {
		if reclaimed {
			// A reclaimed row is not a placeholder this job inserted: it is the record of a
			// campaign that exists upstream, and it stays exactly as the failed attempt left it
			// (only its job_id moved). Deleting it would free the slot and the binding for a
			// duplicate create.
			return
		}
		// Use a fresh bounded context, not the dispatch ctx: on shutdown/timeout the
		// dispatch ctx is already cancelled, and reusing it would make the cleanup
		// DELETE fail and leak the pending claim exactly when we most need to free it.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), claimReleaseTimeout)
		defer cancel()
		if derr := o.campaigns.DeleteDispatchClaim(rctx, brief.ID, p, variant, slotVersion, jobID); derr != nil {
			slog.ErrorContext(rctx, "failed to release pending dispatch claim", "platform", p, "job_id", jobID, "error", derr)
		}
	}

	// Bound the provider call so a hung upstream can't hold this job "running" and
	// its semaphore slot indefinitely. Derived from the dispatch ctx so a shutdown
	// cancel still propagates, but with its own ceiling.
	callCtx, cancelCall := context.WithTimeout(ctx, providerCallTimeout)
	defer cancelCall()
	// The slot version rides the context so a dispatcher that must give each campaign a
	// unique upstream name can tell slot 2 from slot 1 (model.SlotNameSuffix). So do the
	// labels, read from the row the claim RETURNED rather than from the request: a name is
	// always composed from what the row stores (model.WithDispatchLabels), and an unlabelled
	// row composes the legacy name byte for byte.
	dispatchCtx := model.WithDispatchLabels(model.WithDispatchSlotVersion(callCtx, slotVersion), existing)
	// The claim's reservation (#898): a dispatcher about to write to a campaign it FOUND binds the
	// id to this claim first, under adoption's uniqueness rule, so a campaign another brief has
	// adopted is refused before anything is sent. Only the Display resume calls it.
	// A successful reservation is remembered: a result that then records nothing upstream (the
	// resume refused before its first write) carries no campaign id, and recording it as is would
	// write the claim's id back to empty and drop the binding just reserved.
	var reserved reservedCampaign
	dispatchCtx = model.WithDispatchCampaignReservation(dispatchCtx, func(rctx context.Context, platformCampaignID string) error {
		err := o.campaigns.ReserveDispatchCampaign(rctx, brief.ProjectID, brief.ID, p, variant, slotVersion, jobID, platformCampaignID)
		if err == nil {
			reserved.set(platformCampaignID)
		}
		return err
	})
	if reclaimed {
		// A reclaimed retry may only finish the row's own campaign: the dispatcher refuses,
		// before any write, to create another or to write to a different one.
		dispatchCtx = model.WithDispatchResumeCampaign(dispatchCtx, existing.PlatformCampaignID)
	}
	campaign, derr := d.Dispatch(dispatchCtx, brief, p, config)
	if reclaimed && keepReclaimedRow(existing, campaign) {
		if campaign != nil && campaign.PlatformCampaignID != "" {
			// Not reachable through the Google Ads dispatcher, which refuses a reclaimed create
			// that finds no campaign or another one. Should a dispatcher return another campaign
			// anyway, it exists upstream and nothing tracks it: say so, by id, rather than drop it.
			slog.ErrorContext(ctx, "reclaimed retry returned a campaign other than the row's; that campaign is untracked, reconciliation required",
				"platform", p, "job_id", jobID, "row_platform_campaign_id", existing.PlatformCampaignID,
				"untracked_platform_campaign_id", campaign.PlatformCampaignID)
			res.CampaignID = existing.PlatformCampaignID
			identifyRow(&res, existing)
			res.Error = fmt.Sprintf("a retry of an incomplete campaign returned another campaign (%s) that is not tracked; reconciliation required", campaign.PlatformCampaignID)
			return res
		}
		// The retry failed without a result for the row's own campaign: nothing was added to it
		// (or nothing this dispatch can vouch for). Recording that result would overwrite the
		// row's upstream id and the failed attempt's detail, so the row is left as it was and
		// the job says the campaign still needs attention.
		preCreate := dispatchErrIsPreCreate(derr) && campaign == nil
		// The cause is logged only where it describes the provider: a connection fault is
		// logged by its reason token, as on the pre-create path, because its error can quote
		// the decrypted credential blob.
		if connectionFault(derr) {
			slog.ErrorContext(ctx, "resume of a retained partial did not finish it; row left as it was",
				"platform", p, "job_id", jobID, "project_id", brief.ProjectID, "platform_campaign_id", existing.PlatformCampaignID,
				"reason", unusableConnectionReason(derr))
		} else {
			slog.ErrorContext(ctx, "resume of a retained partial did not finish it; row left as it was",
				"platform", p, "job_id", jobID, "project_id", brief.ProjectID, "platform_campaign_id", existing.PlatformCampaignID, "error", derr)
		}
		res.CampaignID = existing.PlatformCampaignID
		identifyRow(&res, existing)
		if derr != nil {
			// This attempt's own classification, so a connection to repair is still named.
			res.Error = DispatchFailureMessage(p, derr, preCreate)
		} else {
			res.Error = "a prior dispatch left an incomplete campaign upstream; reconciliation required"
		}
		// Why the resume did not run, from the dispatcher's own step lines, which the row (kept
		// as the earlier attempt left it) does not record.
		if campaign != nil {
			res.Warnings = resumeRefusalSteps(campaign.Result)
		}
		return res
	}
	if derr != nil {
		// A dispatch error usually does NOT prove the provider rejected the create —
		// a timeout or dropped connection can leave a campaign created upstream — so
		// by default we RETAIN the pending claim to block a blind retry from
		// double-creating. The exception: a dispatcher can signal (via
		// NoUpstreamCreate) that the error occurred before any create call (e.g.
		// input/config validation), in which case releasing the claim to allow a
		// retry is safe.
		//
		// `campaign == nil` is an INDEPENDENT precondition on that release, not a
		// restatement of the error check. NoUpstreamCreate is a claim the DISPATCHER
		// makes about its own error; a non-nil campaign is evidence from the same
		// return that something was built for an upstream resource. When the two
		// disagree, the evidence wins and the claim is RETAINED — releasing it would
		// free the (brief, platform) slot and authorize a duplicate PAID create,
		// which is the one failure this claim exists to prevent.
		//
		// The condition keys on `campaign == nil` ALONE, deliberately not on
		// campaign.PlatformCampaignID != "". An id-less partial is exactly the
		// group-orphan / ambiguous-create shape the retain branch below persists via
		// its `len(campaign.Result) > 0` arm: the id is empty BY DESIGN while a real
		// upstream resource exists. Testing the id would route those straight back
		// into the release path and reintroduce the double-create.
		//
		// No dispatcher returns this pairing today (every preCreateError is returned
		// with a nil campaign), so this is a guard against a future adapter, not a
		// live bug. It is cheap, and the failure it prevents costs real money.
		// preCreate is decided ONCE and used twice: for the claim below and for the job
		// result's message (DispatchFailureMessage), so the message can never describe a
		// different outcome than the one the claim was given.
		preCreate := dispatchErrIsPreCreate(derr) && campaign == nil
		if preCreate {
			// The reason token is carried on THIS branch only, and only for the errors it
			// has a vocabulary for. Pre-create is where the connection faults land — a
			// resolve that could not produce a usable client never reached the provider —
			// but it is NOT only connection faults: dispatchErrIsPreCreate keys on
			// NoUpstreamCreate, which a malformed platform config, a brief-validation
			// failure and a connection-repository error all set too. unusableConnectionReason
			// is defined over ErrConnectionNotUsable chains, so those would every one log
			// "unclassified".
			//
			// Hence the errors.Is gate rather than an unconditional attribute. A field that
			// is constant is not a field, and one that is constant only where nothing can be
			// learned is worse, because it reads like a classification was attempted and
			// came back empty — which is exactly what a reason-based alert would then be
			// filtering on. Omitting the attribute says "not classified here"; emitting
			// "unclassified" says "classified, and the answer is nothing". The retained
			// branches carry no reason for the same reason: there the error describes the
			// provider, not the connection.
			//
			// Without this the token reached NOTHING. res.Error below once collapsed every
			// dispatcher error to one string (it now carries this token too — see
			// DispatchFailureMessage), and this line logged only err.Error() — so the
			// classification that several dispatchers and the Meta credentials-only
			// bootstrap all cite as the operator's signal existed solely in prose that
			// promised it. A structured reason is what makes "the operator learns
			// account_not_selected" a true statement about an ASYNC dispatch, which is the
			// only path on which a campaign is ever created.
			// The reason arm logs the token INSTEAD of the cause, not alongside it, and
			// that substitution is the whole point of the vocabulary existing. Two
			// conditions in it are detected by decoding the DECRYPTED credential blob
			// (credentials_undecodable, credentials_incomplete), and an encoding/json
			// error quotes its input — so rendering derr here would put decrypted
			// credential material into the log on a path an operator is expected to read.
			// internal/dispatch/creds.go says so at the point the 400 is built ("it logs a
			// fixed reason token and nothing else ... Do not 'restore' logging of the cause
			// on the 400 path"), and unusableConnectionReason's own doc comment gives the
			// same reason for existing at all. The retained-claim branches below and the
			// else arm here keep the cause because those errors describe the PROVIDER's
			// response, which never passed through the credential blob.
			//
			// The system arm sits ABOVE the broad one, for the reason brief.go:577
			// states at the synchronous split: systemScoped WRAPS rather than
			// replaces, so errors.Is still reports ErrConnectionNotUsable and a broad
			// match would win. Collapsing the two loses the only thing that says WHO
			// can fix it — a broken LF fallback row would read exactly like one
			// project's misconfigured connection, when domain.ErrSystemConnectionNotUsable
			// is defined as the operator's page and means every project without its own
			// connection is failing. Suppressing the cause is what the arm is for;
			// suppressing the scope was not.
			//
			// The scope is carried by the MESSAGE rather than by a new attribute
			// because that is how both synchronous splits already carry it
			// (brief.go:577, brief.go:914, connection.go:276) and this line pages the
			// same operator with the same distinction.
			//
			// project_id is on every arm because `run` is parented on o.rootCtx
			// (Start, above: "the only context in play is o.rootCtx"), so these
			// records inherit NO request-scoped fields — unlike the synchronous
			// counterpart at connection.go:312, which gets its project from the
			// request. Without it, `reason=account_not_selected` names a defect
			// but not the connection to repair, and an operator has to resolve the
			// job id against the database to act. The slug is safe to log: it is a
			// URL path segment, not credential-derived, and the synchronous split
			// already logs it beside the same reason token.
			const preCreateMsg = "platform dispatch failed before upstream create (claim released)"
			switch {
			case errors.Is(derr, domain.ErrServiceDefect):
				// ABOVE both connection arms. This path has no response to classify — the 202
				// was answered long ago — so the LOG is the entire diagnosis, and both lines
				// below assert a connection defect. Reporting one for a request this service
				// built wrongly sends whoever reads it to repair a healthy row, which is the
				// same misdirection the synchronous 409 produced, minus the status code.
				slog.ErrorContext(ctx, "platform dispatch failed before upstream create because of a defect in this service; the connection is NOT at fault and needs no repair (claim released)",
					"platform", p, "job_id", jobID, "project_id", brief.ProjectID,
					"reason", unusableConnectionReason(derr))
			case errors.Is(derr, domain.ErrSystemConnectionMissing):
				// Forced-system mode is on and no LF row is installed for this provider, so
				// EVERY paid-ads dispatch on this deployment fails the same way. Its own arm
				// above the not-usable one: "install the connection" and "repair the connection"
				// are different repairs, and the default arm would log it as an ordinary
				// per-project dispatch failure — which reads as one project's problem when it is
				// the deployment's.
				slog.ErrorContext(ctx, "the LF system connection is not installed; platform campaign creation is failing for every project while force-system mode is on (claim released)",
					"platform", p, "job_id", jobID, "project_id", brief.ProjectID)
			case errors.Is(derr, domain.ErrSystemConnectionNotUsable):
				slog.ErrorContext(ctx, "the LF system connection is not usable; platform campaign creation is failing for every project without its own connection (claim released)",
					"platform", p, "job_id", jobID, "project_id", brief.ProjectID,
					"reason", unusableConnectionReason(derr))
			case errors.Is(derr, domain.ErrConnectionNotUsable):
				slog.ErrorContext(ctx, preCreateMsg,
					"platform", p, "job_id", jobID, "project_id", brief.ProjectID,
					"reason", unusableConnectionReason(derr))
			default:
				slog.ErrorContext(ctx, preCreateMsg,
					"platform", p, "job_id", jobID, "project_id", brief.ProjectID, "error", derr)
			}
			releaseClaim()
		} else {
			// The claim is RETAINED (outcome unknown, blind retry could double-create).
			// The platform clients' partial-result contract lets Dispatch return a
			// non-nil campaign carrying the created upstream id ALONGSIDE the error
			// (the campaign POST succeeded but a later step failed) OR an id-less
			// partial that still carries a Result reconcile blob (an ambiguous create /
			// group-orphan, where the id is empty by design but Result holds the
			// reconcile detail — e.g. a campaign name for a name-based lookup). In BOTH
			// cases, persist the row so the orphan is RECONCILABLE later instead of
			// leaving an anonymous claim that a retry can't distinguish from a live
			// concurrent dispatch. Persist on a context DETACHED from the dispatch ctx
			// (mirroring the success path) so a shutdown-cancelled dispatch ctx can't
			// drop the record of a paid campaign that actually exists.
			if campaign != nil && campaign.PlatformCampaignID == "" && len(campaign.Result) > 0 {
				// Keep a campaign this claim reserved (#898) on the row, so the binding holds and a
				// later plain retry can reclaim it. The outcome stays the dispatcher's.
				campaign.PlatformCampaignID = reserved.get()
			}
			if campaign != nil && (campaign.PlatformCampaignID != "" || len(campaign.Result) > 0) {
				campaign.JobID = &jobID
				// Stamp the SAME variant the claim used. A dispatcher does not know which
				// slot it was claimed for, so without this the upsert writes 'default' via
				// NormalizeVariant while the claim holds 'demand-gen' — the conflict target
				// then misses the claimed row and INSERTs a second one.
				campaign.Variant = variant
				campaign.SlotVersion = slotVersion
				campaign.BriefID = brief.ID
				campaign.ProjectID = brief.ProjectID
				campaign.Platform = p
				// The claimed row's labels (000054), so that if this upsert takes its INSERT
				// arm (the claim was cleared and the slot is empty) the recreated row keeps
				// the stage its upstream name was composed from. The conflict arm ignores them.
				campaign.FunnelStage, campaign.Tactic = existing.FunnelStage, existing.Tactic
				// Both, not just UpdatedBy. Reaching here means we OWN the claim, so a
				// live 'pending' row for this (brief, platform) existed a moment ago and
				// this upsert normally takes the conflict arm. That covers the
				// re-dispatch-after-delete case too, which is NOT an INSERT-arm case:
				// DeleteCampaign refuses a 'pending' row outright, so only a settled row
				// can be soft-deleted, and the ClaimCampaignDispatch above then inserts a
				// FRESH live row (the deleted one sits outside the partial unique index) —
				// which is the statement that stamps the new campaign's created_by, and
				// this upsert conflicts with it.
				//
				// CreatedBy is set for the one case that does reach the INSERT arm: the
				// claim row disappearing between that call and this one — an operator
				// clearing what looked like a stuck claim (see StuckDispatchClaims). Another
				// job's DeleteDispatchClaim cannot do it: a release deletes only the releasing
				// job's own claim. On the conflict arm the query leaves the
				// column alone, so passing it costs nothing; omitting it would leave a
				// campaign with no recorded author on the one path that creates a row
				// without a live claim in front of it — and it reaches it only when the slot
				// is wholly EMPTY by then. If ANY live row is on the slot, at any version (an
				// adoption at slot 1, a later dispatch's claim, or the earlier version a
				// new_version claim sat beside), UpsertCampaign's ownership check refuses
				// before either arm runs and returns domain.ErrDispatchClaimLost, handled
				// below — schema-independently, so it still holds once 000022's
				// one-live-row-per-slot index is dropped.
				campaign.CreatedBy = by
				campaign.UpdatedBy = by
				// Decide the persisted status. Preserve a dispatcher-set status that
				// carries real meaning; otherwise flatten to 'pending' so the row can't read
				// as complete. Two kinds of status are preserved:
				//   - a partial-orphan status (group_created / unconfirmed): the row surfaces
				//     WHAT went wrong and stays NON-reusable (isReusableCampaign excludes it),
				//     so a retry reconciles rather than false-succeeding.
				//   - a terminal status WITH a real upstream id (e.g. created_degraded, which
				//     LinkedIn returns alongside an error when the campaign WAS created but
				//     fewer creatives than requested landed): the campaign genuinely exists
				//     and a re-dispatch can't repair the degraded sub-step, so it is preserved
				//     AND remains reusable (isReusableCampaign accepts it) — flattening it to
				//     'pending' would hide a real paid campaign and force a needless retry.
				// Anything outside the closed preservableErrorStatuses allowlist — empty, or a
				// plain success-looking status like "active" returned when a later step
				// failed — is flattened, so an incomplete campaign can't read as complete.
				if !preservableErrorStatuses[campaign.Status] {
					campaign.Status = campaignStatusPending
				}
				persistCtx, cancelPersist := context.WithTimeout(context.WithoutCancel(ctx), persistResultTimeout)
				// Index the RETAINED PARTIAL too: it is a real row an operator must be able to
				// find in order to reconcile it. Indexing only clean successes would hide
				// exactly the campaigns that need attention.
				partial, perr := o.campaigns.UpsertCampaign(persistCtx, campaign, o.campaignIndexPayload(indexer.ActionCreated))
				switch {
				case errors.Is(perr, domain.ErrDispatchClaimLost):
					// The claim this partial would have been recorded on is gone and another
					// row holds the slot, left untouched. Whatever exists upstream is now
					// tracked by nothing, so the job carries the id (when there is one) and the
					// identifying fields of Result — an id-less partial's ONLY handle, which the
					// unwritten row would have held — and names reconciliation rather than a
					// plain creation failure.
					cancelPersist()
					return lostClaimResult(ctx, res, jobID, brief.ProjectID, slotVersion, campaign, perr, derr)
				case perr != nil:
					slog.ErrorContext(ctx, "failed to record partial upstream campaign on retained pending claim",
						"platform", p, "job_id", jobID, "platform_campaign_id", campaign.PlatformCampaignID, "has_result", len(campaign.Result) > 0, "error", perr)
					// The row was not written, so the job is the only place the id survives.
					res.CampaignID = campaign.PlatformCampaignID
				default:
					slog.ErrorContext(ctx, "platform dispatch failed after (possible) upstream create; recorded orphan on retained pending claim",
						"platform", p, "job_id", jobID, "platform_campaign_id", campaign.PlatformCampaignID, "has_result", len(campaign.Result) > 0, "error", derr)
					// Name the row the partial was recorded on, so a caller can tell WHICH of
					// the platform's campaigns needs reconciling when the platform holds several.
					identifyRow(&res, partial)
					// And name the upstream campaign itself (#576): the row holds it, but the
					// caller reads the job, and without it an operator has to search the ad
					// account for the half-built campaign to verify or clean it up. Empty on an
					// id-less partial, which the omitempty tag then leaves out.
					res.CampaignID = campaign.PlatformCampaignID
				}
				cancelPersist()
			} else {
				slog.ErrorContext(ctx, "platform dispatch failed (claim retained; outcome unknown)", "platform", p, "job_id", jobID, "error", derr)
			}
		}
		// WHY it failed, from a service-authored refusal or a fixed classification, never
		// from derr's text (issue #208); see DispatchFailureMessage. The status, the claim and
		// any persisted row were all settled above and are not affected by this line.
		res.Error = DispatchFailureMessage(p, derr, preCreate)
		return res
	}
	if campaign == nil {
		// A (nil, nil) result is ambiguous: it does NOT prove no upstream campaign
		// was created (a dispatcher could create the campaign, then fail to build
		// its return value). Treat it like the ambiguous error path — RETAIN the
		// claim so a blind retry can't double-create; the pending row flags the
		// pair for reconciliation.
		slog.ErrorContext(ctx, "dispatcher returned no campaign (claim retained; outcome unknown)", "platform", p, "job_id", jobID)
		res.Error = "dispatcher returned no campaign"
		return res
	}
	if campaign.PlatformCampaignID == "" {
		// An empty upstream id is likewise ambiguous (the create may have happened
		// but the id wasn't captured), so RETAIN the claim rather than releasing it
		// and risking a duplicate on retry.
		slog.ErrorContext(ctx, "dispatcher returned no upstream campaign id (claim retained; outcome unknown)", "platform", p, "job_id", jobID)
		res.Error = "dispatcher returned no upstream campaign id"
		return res
	}
	// Stamp ownership, then update the claimed row in place (Upsert on the same
	// (brief, platform, variant) fills in the real upstream id and status).
	campaign.JobID = &jobID
	// The SAME variant the claim used — see the retained-partial path above.
	campaign.Variant = variant
	campaign.SlotVersion = slotVersion
	campaign.BriefID = brief.ID
	campaign.ProjectID = brief.ProjectID
	campaign.Platform = p
	// The claimed row's labels — see the retained-partial path above.
	campaign.FunnelStage, campaign.Tactic = existing.FunnelStage, existing.Tactic
	campaign.CreatedBy = by
	campaign.UpdatedBy = by
	// Persist the successful result on a context DETACHED from the dispatch ctx.
	// The upstream (paid) campaign now EXISTS; on the phase-two shutdown path
	// rootCancel has already cancelled the dispatch ctx, and reusing it here would
	// make pgx reject the upsert immediately — losing the record of a campaign that
	// was actually created (an unreconcilable orphan) even though Shutdown is still
	// inside its grace window. A bounded detached context (persistResultTimeout,
	// sized to fit within CancelGracePeriod) lets the persist complete during grace
	// while still bounding it so it can never hang shutdown.
	persistCtx, cancelPersist := context.WithTimeout(context.WithoutCancel(ctx), persistResultTimeout)
	defer cancelPersist()
	persisted, uerr := o.campaigns.UpsertCampaign(persistCtx, campaign, o.campaignIndexPayload(indexer.ActionCreated))
	if uerr != nil {
		if errors.Is(uerr, domain.ErrDispatchClaimLost) {
			// Checked FIRST: unlike the fallthrough below, the pending claim is NOT retained —
			// it was cleared and another row (an adoption, or a later dispatch's claim) now
			// holds the slot, which the repository left untouched. The paid campaign exists
			// and nothing here tracks it, so the job keeps its id and says so.
			return lostClaimResult(ctx, res, jobID, brief.ProjectID, slotVersion, campaign, uerr, nil)
		}
		// The upstream (paid) campaign was created but recording it failed. The
		// 'pending' claim row remains, so this is recoverable/reconcilable out of
		// band and a duplicate can't be created behind the claim. Log the raw error
		// and the orphaned upstream id; keep the id in the result.
		if errors.Is(uerr, domain.ErrPlatformCampaignAlreadyBound) {
			// A GENUINE duplicate, not an unknown outcome: the platform resolved this dispatch
			// to an upstream campaign another live brief already binds (LinkedIn reuses a
			// same-name campaign in its group). The claim stays held — a retry would resolve
			// to the same campaign again — and the job names the conflict instead of claiming
			// a creation it cannot vouch for.
			slog.ErrorContext(ctx, "dispatch resolved to an upstream campaign already bound to another brief — pending claim retained",
				"platform", p, "job_id", jobID, "platform_campaign_id", campaign.PlatformCampaignID)
			res.Error = "the upstream campaign this dispatch resolved to is already bound to another brief; rename the campaign or unbind the other brief, then clear the pending claim"
			res.CampaignID = campaign.PlatformCampaignID
			return res
		}
		slog.ErrorContext(ctx, "persist campaign failed after upstream create — pending claim retained",
			"platform", p, "job_id", jobID, "platform_campaign_id", campaign.PlatformCampaignID, "error", uerr)
		res.Error = "created upstream campaign but failed to record it; see logs"
		res.CampaignID = campaign.PlatformCampaignID
		return res
	}
	// The index message co-committed with the row (see campaignIndexPayload), so the campaign
	// is searchable once the relay delivers it — no dependency on this goroutine's token still
	// being valid, and no lost message if the process dies here.

	res.OK = true
	res.CampaignID = campaign.PlatformCampaignID
	res.HubspotURL = hubspotURLFromResult(campaign.Result)
	res.Warnings = platformWarningsFromResult(campaign.Result)
	// The platform may have found a campaign of this name and kept it rather than create one (#722,
	// LinkedIn): this request did not create it, so the result says reused, as the row reuse does,
	// and carries what the platform reported about it.
	res.Reused, res.ReusedCampaign = platformReuseFromResult(campaign.Result)
	// The persisted row, not the dispatcher's struct: the row carries the id, slot version and
	// labels the claim stored. A repository that returns no row still leaves the claimed row's
	// identity, which is the same campaign.
	row := persisted
	if row == nil {
		row = existing
	}
	identifyRow(&res, row)
	return res
}

// reclaimRetainedPartial takes over a retained partial for this job (#898) when the dispatcher
// can finish it, and returns the reclaimed row; nil leaves the claim's answer unchanged.
//
// The row qualifies only as the abandon flow's does, plus what the dispatcher needs: it is the
// slot version this dispatch claimed, still 'pending', holds an upstream campaign id, records the
// job that claimed it, and that job has finished (ReclaimRetainedPartial checks this under the
// row lock, with the job's status). A job still queued or running may be writing to the campaign
// right now, so its row is never taken. The row keeps its upstream id, so the campaign stays
// bound to this brief across the retry, and the dispatcher's reservation can only confirm it.
func (o *Orchestrator) reclaimRetainedPartial(ctx context.Context, jobID string, d PlatformDispatcher, config json.RawMessage, slotVersion int, existing *model.Campaign, by *model.Actor) *model.Campaign {
	resumer, ok := d.(RetainedPartialResumer)
	if !ok || existing == nil || existing.JobID == nil || existing.PlatformCampaignID == "" ||
		existing.Status != campaignStatusPending ||
		model.NormalizeSlotVersion(existing.SlotVersion) != model.NormalizeSlotVersion(slotVersion) ||
		!resumer.ResumesRetainedPartial(config, existing) {
		return nil
	}
	row, err := o.campaigns.ReclaimRetainedPartial(ctx, existing, jobID, by)
	if err != nil {
		slog.ErrorContext(ctx, "could not reclaim a retained partial for a resume; answering as before",
			"platform", existing.Platform, "job_id", jobID, "platform_campaign_id", existing.PlatformCampaignID, "error", err)
		return nil
	}
	if row == nil {
		return nil
	}
	slog.InfoContext(ctx, "reclaimed a retained partial to resume its create",
		"platform", existing.Platform, "job_id", jobID, "prior_job_id", *existing.JobID,
		"platform_campaign_id", existing.PlatformCampaignID, "slot_version", row.SlotVersion)
	return row
}

// reservedCampaign is the campaign id a dispatch's reservation bound to its claim, if any. Set by
// the reservation closure, read once the dispatcher has returned; guarded in case a dispatcher
// reserves from another goroutine.
type reservedCampaign struct {
	mu sync.Mutex
	id string
}

func (r *reservedCampaign) set(id string) {
	r.mu.Lock()
	r.id = id
	r.mu.Unlock()
}

func (r *reservedCampaign) get() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.id
}

// connectionFault reports whether err is one of the connection or service-defect sentinels whose
// cause the pre-create log replaces with a reason token (see dispatchPlatform).
func connectionFault(err error) bool {
	return errors.Is(err, domain.ErrServiceDefect) || errors.Is(err, domain.ErrSystemConnectionMissing) ||
		errors.Is(err, domain.ErrConnectionNotUsable)
}

// resumeRefusalSteps is the "Resume not attempted: ..." step lines of a dispatch result: the
// dispatcher's own reason a reclaimed retry wrote nothing.
func resumeRefusalSteps(result json.RawMessage) []string {
	var probe struct {
		Steps []string `json:"steps"`
	}
	if len(result) == 0 || json.Unmarshal(result, &probe) != nil {
		return nil
	}
	var out []string
	for _, s := range probe.Steps {
		if strings.HasPrefix(s, "Resume not attempted: ") {
			out = append(out, s)
		}
	}
	return out
}

// keepReclaimedRow reports whether a reclaimed row must be left as it was after the dispatch:
// the dispatch returned nothing for the row's own campaign. A result naming that campaign
// (an ad added, or a resume that stopped part way) is recorded on the row as any partial or
// success is; one naming no campaign, or another one, is not.
func keepReclaimedRow(row, campaign *model.Campaign) bool {
	return campaign == nil || campaign.PlatformCampaignID != row.PlatformCampaignID
}

// retireIfGoneUpstream reports whether a COMPLETED campaign's upstream object has been deleted on
// its platform, and if so soft-deletes the row so the slot can be dispatched again.
//
// Only for a platform whose dispatcher can check (UpstreamPresenceChecker): HubSpot, where the row
// is an email DRAFT that anyone may delete in HubSpot, and Google Ads, where a campaign can be
// removed in Google Ads (#737). Every later create of that brief reused the row as an idempotent
// success, so the deleted object's id came back as "created" and the brief could never create
// another (observed live: a HubSpot draft staged a month earlier, since deleted, was reported as
// created; KubeCon EU 2027 Google probes removed in Google Ads still held their slots). new_version
// does not cover the Google case: it is not offered everywhere, and a plain create would still
// report the removed campaign as its success. The caller numbers a versioned slot's replacement
// (see nextVersionAfterRetire).
//
// Fails SAFE: any doubt -- the dispatcher cannot check, the platform could not be read, the row
// could not be retired and is still the live row -- is retireKeep and the caller reuses the row
// exactly as before. A duplicate is the failure the reuse exists to prevent, so only a definite
// "not found" frees the slot. The retirement is the same soft delete the delete-campaign endpoint
// makes, so the row keeps its upstream id for the audit trail and the search index hears that it
// was deleted.
//
// Losing a RACE is not doubt. Two creates can both see the same completed row and both learn its
// draft is gone; one retires it, and the other's delete then fails as not-found, a stale version
// or a write in progress. Reusing the row there would report an id this very request has just
// confirmed deleted as a success. So after such a failure the slot is read again and the answer
// is whatever it now holds: empty (freed, claim it), a different completed draft (the winner's
// replacement), or an unfinished row (the winner is mid-stage). Only when the SAME row is still
// the live one is its state unresolved, and that keeps the reuse.
func (o *Orchestrator) retireIfGoneUpstream(ctx context.Context, jobID string, brief *model.CampaignBrief, p model.Provider, variant string, c *model.Campaign, by *model.Actor) (retireOutcome, *model.Campaign) {
	if c == nil || c.PlatformCampaignID == "" {
		return retireKeep, nil
	}
	checker, ok := o.dispatchers[p].(UpstreamPresenceChecker)
	if !ok {
		return retireKeep, nil
	}
	checkCtx, cancel := context.WithTimeout(ctx, upstreamPresenceTimeout)
	gone, err := checker.UpstreamGone(checkCtx, brief.ProjectID, c)
	cancel()
	if err != nil {
		slog.WarnContext(ctx, "could not tell whether a completed campaign still exists upstream; reusing it",
			"platform", p, "job_id", jobID, "campaign_row_id", c.ID, "platform_campaign_id", c.PlatformCampaignID, upstreamCheckErrAttr(err))
		return retireKeep, nil
	}
	if !gone {
		return retireKeep, nil
	}
	derr := o.campaigns.DeleteCampaign(ctx, brief.ProjectID, brief.ID, c.ID, c.Version, by, o.campaignIndexPayload(indexer.ActionDeleted))
	if derr == nil {
		slog.InfoContext(ctx, "a completed campaign was deleted upstream; retired its row so the brief can dispatch again",
			"platform", p, "job_id", jobID, "campaign_row_id", c.ID, "platform_campaign_id", c.PlatformCampaignID)
		return retireFreed, nil
	}
	if !errors.Is(derr, domain.ErrNotFound) && !errors.Is(derr, domain.ErrPreconditionFailed) && !errors.Is(derr, domain.ErrCampaignWriteInProgress) {
		slog.WarnContext(ctx, "a completed campaign is gone upstream but its row could not be retired; reusing it",
			"platform", p, "job_id", jobID, "campaign_row_id", c.ID, "platform_campaign_id", c.PlatformCampaignID, "error", derr)
		return retireKeep, nil
	}
	// The row changed under this request: most likely a concurrent create retired it. Ask the
	// slot what it holds now instead of answering from the row read before the race.
	latest, lerr := o.campaigns.GetCampaignByPlatform(ctx, brief.ProjectID, brief.ID, p, variant)
	switch {
	case errors.Is(lerr, domain.ErrNotFound):
		slog.InfoContext(ctx, "a completed campaign was deleted upstream and a concurrent request retired its row; the slot is free",
			"platform", p, "job_id", jobID, "campaign_row_id", c.ID, "platform_campaign_id", c.PlatformCampaignID)
		return retireFreed, nil
	case lerr != nil || latest == nil:
		slog.WarnContext(ctx, "a completed campaign is gone upstream, its row could not be retired and the slot could not be read again; reusing it",
			"platform", p, "job_id", jobID, "campaign_row_id", c.ID, "platform_campaign_id", c.PlatformCampaignID, "error", errors.Join(derr, lerr))
		return retireKeep, nil
	case latest.ID == c.ID && latest.PlatformCampaignID == c.PlatformCampaignID:
		slog.WarnContext(ctx, "a completed campaign is gone upstream but its row could not be retired and is still the live one; reusing it",
			"platform", p, "job_id", jobID, "campaign_row_id", c.ID, "platform_campaign_id", c.PlatformCampaignID, "error", derr)
		return retireKeep, nil
	case model.ProviderSupportsSlotVersions(p) && model.NormalizeSlotVersion(latest.SlotVersion) < model.NormalizeSlotVersion(c.SlotVersion):
		// On a versioned slot the live read returns the HIGHEST live version, so once a concurrent
		// request retired c it can return an OLDER campaign. That is not c's replacement, and it has
		// not been checked upstream: report c freed, and nextVersionAfterRetire walks what remains.
		slog.InfoContext(ctx, "a completed campaign was deleted upstream and a concurrent request retired its row; an older version is still live",
			"platform", p, "job_id", jobID, "campaign_row_id", c.ID, "platform_campaign_id", c.PlatformCampaignID, "older_slot_version", latest.SlotVersion)
		return retireFreed, nil
	case isReusableCampaign(latest):
		return retireReplaced, latest
	default:
		return retireInFlight, latest
	}
}

// upstreamCheckErrAttr is the log attribute for a failed upstream presence check. A connection
// failure is logged by its fixed reason token, as dispatchPlatform logs one, never by its error
// text: resolving a connection wraps credential-processing causes this service must not log. A
// decryption failure is not a connection-not-usable error but carries the encryptor's own cause,
// so it gets a fixed token too, as brief.go's decrypt arm logs no cause.
func upstreamCheckErrAttr(err error) slog.Attr {
	if errors.Is(err, domain.ErrCredentialDecryptionFailed) {
		return slog.String("reason", "credential_decryption_failed")
	}
	if errors.Is(err, domain.ErrConnectionNotUsable) || errors.Is(err, domain.ErrSystemConnectionNotUsable) ||
		errors.Is(err, domain.ErrSystemConnectionMissing) || errors.Is(err, domain.ErrServiceDefect) {
		return slog.String("reason", unusableConnectionReason(err))
	}
	return slog.Any("error", err)
}

// retireOutcome is what retireIfGoneUpstream left the slot in.
type retireOutcome int

const (
	// retireKeep: the row stands (still upstream, not checkable, or its state is unresolved).
	// The caller reuses it.
	retireKeep retireOutcome = iota
	// retireFreed: the row is retired and the slot is empty. The caller claims it.
	retireFreed
	// retireReplaced: a concurrent request already completed a replacement, returned with it.
	retireReplaced
	// retireInFlight: a concurrent request is staging the replacement, returned with its row.
	retireInFlight
)

// maxOlderVersionChecks bounds how many OLDER live versions nextVersionAfterRetire checks upstream
// after a retirement. Each check is one platform read, and every row it retires lowers the slot,
// so the walk ends on its own; the bound only keeps a corrupt slot from looping.
const maxOlderVersionChecks = 8

// nextVersionAfterRetire picks the slot version a versioned slot's replacement claims once
// retireIfGoneUpstream has retired its latest campaign: past every version the slot has ever used,
// live or deleted, and past the retired row's own version even if the read somehow misses it.
//
// The slot is read again, because a concurrent create may have acted since the retirement. The
// live read returns the HIGHEST live version, so what it finds means one of two things:
//   - a version ABOVE the retired one is a concurrent request's replacement, so it is this
//     request's answer too (reused when complete, skipped while still being created), never a
//     reason to claim another;
//   - a version BELOW it is an older campaign on the slot (a new_version made the retired one
//     after it). It was never checked upstream, so it is checked now: still there, it is reused,
//     as a plain create reuses the slot's live campaign; gone too, it is retired and the walk goes
//     on. An older UNFINISHED row is passed over, as a new_version claim passes over it.
//
// liveIDs are the live rows the last read found, for the claim to recheck under the slot lock
// (#740). done reports that res already holds this request's answer.
func (o *Orchestrator) nextVersionAfterRetire(ctx context.Context, jobID string, brief *model.CampaignBrief, p model.Provider, variant string, retired *model.Campaign, by *model.Actor, res *platformResult) (next int, liveIDs []string, done bool) {
	retiredVersion := model.NormalizeSlotVersion(retired.SlotVersion)
	for checked := 0; ; checked++ {
		latest, maxUsed, live, err := o.campaigns.GetCampaignByPlatformWithMaxSlotVersion(ctx, brief.ProjectID, brief.ID, p, variant)
		switch {
		case errors.Is(err, domain.ErrNotFound):
			return max(retiredVersion, maxUsed) + 1, nil, false
		case err != nil || latest == nil:
			slog.ErrorContext(ctx, "slot read after retiring a campaign gone upstream failed", "platform", p, "job_id", jobID, "error", err)
			res.Error = "could not check for an existing campaign"
			return 0, nil, true
		}
		latestVersion := model.NormalizeSlotVersion(latest.SlotVersion)
		// A concurrent request's row: above the retired version, or a DIFFERENT row on it (a claim
		// that landed on the version this request just freed).
		concurrent := latestVersion > retiredVersion || (latestVersion == retiredVersion && latest.ID != retired.ID)
		switch {
		case concurrent && isReusableCampaign(latest):
			reuseResult(res, latest)
			return 0, nil, true
		case concurrent:
			replacementInFlight(res, latest)
			return 0, nil, true
		case !isReusableCampaign(latest):
			return max(retiredVersion, maxUsed) + 1, live, false
		case checked >= maxOlderVersionChecks:
			// Not a reuse: this version was never checked, and on a slot with a long history of
			// removed campaigns it may be removed too. The versions checked so far are retired, so a
			// retry starts lower down and finishes the walk.
			slog.WarnContext(ctx, "too many older campaigns on a slot to check upstream in one create; asking for a retry",
				"platform", p, "job_id", jobID, "campaign_row_id", latest.ID, "platform_campaign_id", latest.PlatformCampaignID)
			identifyRow(res, latest)
			res.Error = "older campaigns on this slot are still being checked against the platform; retry the create"
			return 0, nil, true
		}
		outcome, replacement := o.retireIfGoneUpstream(ctx, jobID, brief, p, variant, latest, by)
		switch outcome {
		case retireFreed:
			// The older campaign was gone too and is retired: read the slot again.
		case retireReplaced:
			reuseResult(res, replacement)
			return 0, nil, true
		case retireInFlight:
			replacementInFlight(res, replacement)
			return 0, nil, true
		default:
			reuseResult(res, latest)
			return 0, nil, true
		}
	}
}

// replacementInFlight answers a create whose slot holds a concurrent request's UNFINISHED
// replacement for a campaign retired as gone upstream. A row that already recorded something
// upstream (an id or a result) is an orphan of a failed create, not one in progress, so it is
// reported as needing reconciliation, as the new_version branch reports one; only a bare claim is
// skipped as still being created.
func replacementInFlight(res *platformResult, c *model.Campaign) {
	unfinishedResult(res, c, "skipped: this campaign was deleted upstream and another request is creating its replacement; retry once it finishes")
}

// slotChangedInFlight answers a create whose claim found an UNFINISHED live campaign on the slot
// that its read did not see (domain.ErrSlotChangedSinceRead): another request's claim.
func slotChangedInFlight(res *platformResult, c *model.Campaign) {
	unfinishedResult(res, c, "skipped: another campaign on this platform is still being created; retry once it finishes")
}

// unfinishedResult reports an unfinished campaign row as this request's answer. A row that recorded
// something upstream (an id or a result) is an orphan of a failed create, so it needs
// reconciliation; a bare claim is skipped with skipMsg as still being created.
func unfinishedResult(res *platformResult, c *model.Campaign, skipMsg string) {
	identifyRow(res, c)
	if c != nil && (c.PlatformCampaignID != "" || len(c.Result) > 0) {
		res.CampaignID = c.PlatformCampaignID
		res.Error = "a prior dispatch left an incomplete campaign upstream; reconciliation required"
		return
	}
	res.Skipped = true
	res.Error = skipMsg
}

// reuseResult reports an existing COMPLETED campaign as this request's result: OK, not created
// by this request (Reused), and identified by its row so a caller can tell which of a
// platform's campaigns came back.
func reuseResult(res *platformResult, c *model.Campaign) {
	res.OK = true
	res.Reused = true
	res.CampaignID = c.PlatformCampaignID
	res.HubspotURL = hubspotURLFromResult(c.Result)
	res.Warnings = platformWarningsFromResult(c.Result)
	// A row whose own dispatch found the platform campaign by name (#722) still describes this
	// service's record, not that older campaign, so a repeat create keeps returning the facts the
	// platform reported when the campaign was found.
	_, res.ReusedCampaign = platformReuseFromResult(c.Result)
	identifyRow(res, c)
}

// identifyRow copies the campaign row's identity onto a result: which row, which slot version
// on which variant, and the labels the row stores (never the request's).
func identifyRow(res *platformResult, c *model.Campaign) {
	if c == nil {
		return
	}
	res.CampaignRowID = c.ID
	res.SlotVersion = c.SlotVersion
	res.Variant = c.Variant
	if c.FunnelStage != nil {
		res.FunnelStage = string(*c.FunnelStage)
	}
	if c.Tactic != nil {
		res.Tactic = string(*c.Tactic)
	}
}

// lostClaimResultError and lostClaimNoIDResultError are the job result's messages for
// domain.ErrDispatchClaimLost. Both name reconciliation, not a creation failure: the slot this
// dispatch claimed is now bound to a different row, so nothing in this service tracks what it
// created. They differ on whether an upstream id was captured, because an id-less partial (an
// ambiguous create, a LinkedIn group-only orphan) can be found only by the identifiers carried in
// platformResult.Reconcile, and the message must send the operator there rather than to a
// campaign_id that is absent.
const (
	lostClaimResultError     = "created upstream campaign but this dispatch's claim was cleared and the slot is now bound to another campaign; the upstream campaign is untracked, reconciliation required"
	lostClaimNoIDResultError = "this dispatch may have created upstream resources but no campaign id was captured, and its claim was cleared and the slot is now bound to another campaign; they are untracked, reconcile by the identifiers in this result's reconcile field"
)

// reconcileRefMaxRunes bounds each value copied into platformResult.Reconcile, in CHARACTERS
// (runes), because that is the unit every platform documents its name limits in — a byte cap
// would drop a legitimate multibyte name well under the platform's limit. It sits far above the
// largest name any lane platform accepts (Google Ads campaign 256, Microsoft Ads ad group 256,
// LinkedIn campaign / group 255, X entity 255, Meta creative 255, Reddit names built from a
// 120-rune event name) and matches the bound the Meta client already puts on a name read back
// verbatim (maxAdSetNameBytes, 1024), so no real identifier reaches it. A value that somehow
// does is TRUNCATED, never dropped, and flagged with a "<key>Truncated": true entry, because
// a dropped value is exactly the failure — nothing left to find the orphan by.
const reconcileRefMaxRunes = 1024

// reconcileIdentifierSuffixes are the key endings (lower-cased) that name an identifier in a
// dispatcher's result blob: single ids and names (campaignId, campaignGroupName, AdID, AccountID),
// the identifier COLLECTIONS a partial-result contract keeps for reconciliation — Google Ads'
// creativeAssetIds / extensionAssetIds ([]string) and LinkedIn's imageUrns (stored asset id →
// urn:li:image) — and Meta's per-ad ImageHash, the account-scoped key of the image behind an ad.
var reconcileIdentifierSuffixes = []string{"ids", "urns", "names", "id", "urn", "name", "hash"}

// reconcileIdentifierExactKeys are identifier handles whose names no suffix rule can cover
// without overreach, matched EXACTLY (lower-cased). X's mediaKey is the Media Library
// media_key of an image uploaded BEFORE the campaign POST, so on X's name-only partial it is
// the only handle on that library entry. A "key" suffix is deliberately NOT a rule: it would
// admit credential-shaped fields (apiKey, tokenKey). Every dispatcher's partial-result struct
// was checked when this list was written.
// Google Ads' demandGenDemographicAudience (#498) is the resource name of an Audience created
// BEFORE the budget, the handle to it on a partial that may carry no campaign at all; each
// demandGenAdGroupAudiences entry's demographicAudience (#518) is the same handle for an ad
// group's own Audience.
var reconcileIdentifierExactKeys = map[string]bool{"mediakey": true, "demandgendemographicaudience": true, "demographicaudience": true}

func isReconcileIdentifierKey(k string) bool {
	lk := strings.ToLower(k)
	if reconcileIdentifierExactKeys[lk] {
		return true
	}
	for _, suf := range reconcileIdentifierSuffixes {
		if strings.HasSuffix(lk, suf) {
			return true
		}
	}
	return false
}

const (
	// reconcileRefMaxDepth bounds how far reconcileRef descends into nested objects and arrays
	// of objects: depth 1 is the blob's top level, so 3 reaches e.g. adGroups[0].adIds. Every
	// nested identifier a dispatcher records today sits at depth 2 (HubSpot abTestVariant.id,
	// Google adGroups[i].id, Meta Ads[i].AdID).
	reconcileRefMaxDepth = 3
	// reconcileRefMaxStrings and reconcileRefMaxTotalRunes bound the whole reconcile payload — a
	// pathological blob (thousands of ads, or a deep array) must not bloat the job result. Every
	// kept string (a scalar, a list element, a map key or value) counts toward both. Once either
	// is reached collection stops and the result is flagged ReconcileTruncated, so a reader
	// knows the list is incomplete rather than whole.
	reconcileRefMaxStrings    = 256
	reconcileRefMaxTotalRunes = 32 * 1024
)

// reconcileRef extracts the IDENTIFYING fields of a dispatch's result blob — what an operator
// needs to find an untracked upstream campaign, and the resources created under it, when the row
// that would have held the blob was never written (domain.ErrDispatchClaimLost). It returns the
// identifiers and whether the payload bounds cut collection short.
//
// The blob itself is NOT copied. On a retained partial it is persisted onto the campaign row,
// never into the job result or a log (the retry path logs only has_result), because it holds more
// than identifiers: Steps can carry text the platform returned, and URLs, subjects and labels are
// not needed to find anything. So only fields whose key names an identifier
// (isReconcileIdentifierKey) are kept, and only when the value is a string, an array of strings,
// or an object of string values. Nested objects and arrays of objects are DESCENDED into
// whatever their own key, to reconcileRefMaxDepth, because dispatchers keep identifiers there
// too (HubSpot's abTestVariant, Google's adGroups, Meta's Ads); a nested identifier is kept
// under its dotted path, e.g. "abTestVariant.id", "adGroups[0].adIds", "Ads[1].ImageHash".
// Every other value is dropped. The walk is breadth-first, scalars before collections at each
// depth, and in sorted-key order, so the same blob always yields the same identifiers and the
// bounds only ever cut the deepest or latest entries (see the walk below).
//
// Every string kept goes through the rune cap (reconcileRefMaxRunes): an over-long one is
// truncated and the field flagged "<key>Truncated": true. Empty strings are skipped. The
// campaign's own name is added when the blob carries none. Its STATUS is not: it is state, not a
// handle to look anything up by, and the lost-claim log carries it instead. nil when nothing
// identifying is present.
func reconcileRef(c *model.Campaign) (map[string]any, bool) {
	ref := map[string]any{}
	count, totalRunes, capped := 0, 0, false
	// admit charges one string against the payload bounds, reporting false once they are spent.
	admit := func(v string) bool {
		n := utf8.RuneCountInString(v)
		if capped || count+1 > reconcileRefMaxStrings || totalRunes+n > reconcileRefMaxTotalRunes {
			capped = true
			return false
		}
		count++
		totalRunes += n
		return true
	}
	// clip trims and caps one string; cut reports whether it was shortened.
	clip := func(v string) (out string, cut bool) {
		v = strings.TrimSpace(v)
		if utf8.RuneCountInString(v) > reconcileRefMaxRunes {
			return string([]rune(v)[:reconcileRefMaxRunes]), true
		}
		return v, false
	}
	flag := func(k string, cut bool) {
		if cut {
			ref[k+"Truncated"] = true
		}
	}
	keepString := func(path, v string) {
		v, cut := clip(v)
		if v == "" || !admit(v) {
			return
		}
		ref[path] = v
		flag(path, cut)
	}
	// node is one object to visit: its path prefix and its decoded fields.
	type node struct {
		prefix string
		obj    map[string]json.RawMessage
	}
	sortedKeys := func(obj map[string]json.RawMessage) []string {
		keys := make([]string, 0, len(obj))
		for k := range obj {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return keys
	}
	keepList := func(path string, list []string) {
		kept, anyCut := make([]string, 0, len(list)), false
		for _, e := range list {
			e, cut := clip(e)
			if e == "" || !admit(e) {
				continue
			}
			kept = append(kept, e)
			anyCut = anyCut || cut
		}
		if len(kept) > 0 {
			ref[path] = kept
			flag(path, anyCut)
		}
	}
	keepEntries := func(path string, entries map[string]string) {
		ek := make([]string, 0, len(entries))
		for mk := range entries {
			ek = append(ek, mk)
		}
		sort.Strings(ek)
		kept, anyCut := make(map[string]string, len(entries)), false
		for _, mk := range ek {
			ck, kcut := clip(mk)
			cv, vcut := clip(entries[mk])
			if (ck == "" && cv == "") || !admit(ck) || !admit(cv) {
				continue
			}
			kept[ck] = cv
			anyCut = anyCut || kcut || vcut
		}
		if len(kept) > 0 {
			ref[path] = kept
			flag(path, anyCut)
		}
	}

	// BREADTH-FIRST, one depth at a time, and within a depth two passes: every identifier
	// SCALAR at that depth first, then every identifier COLLECTION. The payload bound is spent
	// in that order, so the handles that matter most — the campaign's and budget's own ids and
	// names at the top level — are always kept, and a blob too big for the bound loses only its
	// deepest or latest entries (hundreds of ad-group criterion ids), never the campaign. A
	// depth-first walk let a nested adGroups list exhaust the bound before campaignId was
	// visited. Objects at one depth are visited in sorted-key / array-index order.
	var level []node
	if len(c.Result) > 0 {
		var top map[string]json.RawMessage
		if json.Unmarshal(c.Result, &top) == nil {
			level = []node{{"", top}}
		}
	}
	for depth := 1; len(level) > 0 && !capped; depth++ {
		// Pass 1: identifier scalars.
		for _, n := range level {
			for _, k := range sortedKeys(n.obj) {
				var str string
				if isReconcileIdentifierKey(k) && json.Unmarshal(n.obj[k], &str) == nil {
					keepString(n.prefix+k, str)
				}
			}
		}
		if depth == 1 {
			// The campaign's own name is a top-level handle; add it with the top-level
			// scalars, before any collection can spend the bound.
			if _, ok := ref["campaignName"]; !ok {
				if _, ok := ref["CampaignName"]; !ok {
					keepString("campaignName", c.CampaignName)
				}
			}
		}
		// Pass 2: identifier collections; and the next depth's objects, in order.
		var next []node
		for _, n := range level {
			for _, k := range sortedKeys(n.obj) {
				raw, path := n.obj[k], n.prefix+k
				if isReconcileIdentifierKey(k) {
					var str string
					if json.Unmarshal(raw, &str) == nil {
						continue // kept in pass 1
					}
					var list []string
					if json.Unmarshal(raw, &list) == nil {
						keepList(path, list)
						continue
					}
					var entries map[string]string
					if json.Unmarshal(raw, &entries) == nil {
						keepEntries(path, entries)
						continue
					}
				}
				if depth >= reconcileRefMaxDepth {
					continue
				}
				// A nested object or array of objects, whatever its key: visit it next depth.
				var child map[string]json.RawMessage
				if json.Unmarshal(raw, &child) == nil {
					next = append(next, node{path + ".", child})
					continue
				}
				var children []json.RawMessage
				if json.Unmarshal(raw, &children) == nil {
					for idx, el := range children {
						var elem map[string]json.RawMessage
						if json.Unmarshal(el, &elem) == nil {
							next = append(next, node{fmt.Sprintf("%s[%d].", path, idx), elem})
						}
					}
				}
			}
		}
		level = next
	}
	if len(ref) == 0 {
		return nil, capped
	}
	return ref, capped
}

// lostClaimResult turns a domain.ErrDispatchClaimLost from either persist (the success upsert or
// the retained-partial one) into the platform's result, and logs it at ERROR with everything an
// operator needs to find what was created: the upstream id when there is one, and the
// identifying fields of the result blob (reconcileRef) either way. The blob would otherwise be
// lost with the row that was never written.
//
// dispatchErr is the PROVIDER's error on the retained-partial path (nil on the success path). It
// is logged as dispatch_error exactly as the retained-partial path logs it when the persist
// succeeds ("error", derr — a provider response, which never passed through the credential blob,
// so it is logged unredacted like every retained-claim branch), because returning here skips
// that line and the log would otherwise show only the repository error. It never reaches the job
// result, whose message stays one of the fixed lostClaim* strings.
func lostClaimResult(ctx context.Context, res platformResult, jobID, projectID string, slotVersion int, c *model.Campaign, err, dispatchErr error) platformResult {
	res.OK = false
	res.CampaignID = c.PlatformCampaignID
	res.Reconcile, res.ReconcileTruncated = reconcileRef(c)
	res.Error = lostClaimResultError
	if c.PlatformCampaignID == "" {
		res.Error = lostClaimNoIDResultError
	}
	attrs := []any{
		"platform", res.Platform, "job_id", jobID, "project_id", projectID, "slot_version", slotVersion,
		"platform_campaign_id", c.PlatformCampaignID, "has_result", len(c.Result) > 0,
		"reconcile", res.Reconcile, "reconcile_truncated", res.ReconcileTruncated,
		// status is state, not a lookup handle, so it is not in Reconcile; the log keeps it.
		"status", c.Status, "error", err,
	}
	if dispatchErr != nil {
		attrs = append(attrs, "dispatch_error", dispatchErr)
	}
	slog.ErrorContext(ctx, "dispatch claim lost before its result was recorded; upstream campaign untracked, reconciliation required", attrs...)
	return res
}

// aggregateStatus folds per-platform outcomes into the job's status.
//
// Skipped platforms (single-flight SKIP: another dispatch owns the pair) are NOT
// counted as failures — a skip is a deferral to that owner, not this job's outcome
// and not this job's work to finish. If a platform was skipped and none of THIS
// job's own dispatches failed, the job terminalizes as SUCCEEDED: it is neither a
// failure (spurious) nor left non-terminal (a stuck `running` job is never
// revisited — GetJob only reads it and the recovery sweeper would eventually fail
// it after staleJobCutoff). The per-platform result carries Skipped=true so a
// caller can see which platforms a concurrent request handled; full cross-request
// adoption of the owner's result is tracked under LFXV2-2665.
func aggregateStatus(results []platformResult) model.JobStatus {
	var ok, failed, skipped int
	for _, r := range results {
		switch {
		case r.Skipped:
			skipped++
		case r.OK:
			ok++
		default:
			failed++
		}
	}
	switch {
	case failed > 0 && ok == 0 && skipped == 0:
		// Every platform this job actually dispatched failed.
		return model.JobFailed
	case failed > 0:
		// A real mix of success and failure (any skips remain pending but at least
		// one platform definitively failed — surface that as partial rather than
		// hiding it behind a still-running status).
		return model.JobPartial
	case skipped > 0:
		// No failures, and every platform this job actually dispatched succeeded; the
		// remaining pair(s) were SKIPPED because a concurrent dispatch already owns
		// the (brief, platform) claim and is creating them. A skip is a deferral to
		// that owner, NOT this job's failure and NOT this job's work to finish — the
		// owner's own job records the real per-platform result. So this job is
		// TERMINAL: return succeeded rather than staying `running` forever (nothing
		// revisits a running job — GetJob only reads it and the recovery sweeper would
		// eventually fail it after staleJobCutoff, turning a correct deferral into a
		// spurious failure). The per-platform result already carries Skipped=true so a
		// caller can see which platforms were handled by a concurrent request; full
		// cross-request adoption of the owner's outcome is tracked under LFXV2-2665.
		return model.JobSucceeded
	default:
		return model.JobSucceeded
	}
}

// ToggleCampaignStatus pauses or resumes an already-created campaign on its ad platform.
// It looks up the campaign's dispatcher, requires that dispatcher to implement
// StatusToggler (else ErrToggleUnsupported), and delegates the platform call. The caller
// (the service) updates the persisted row only after this returns nil. platformCampaignID
// is the campaign's stored upstream id; status is model.CampaignRunActive/Paused.
func (o *Orchestrator) ToggleCampaignStatus(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, status string) error {
	// Pre-platform guards return classifiable sentinels: these NEVER contact the ad
	// platform, so the caller must NOT report them as a platform failure.
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		// No dispatcher registered is, from the caller's view, the same as "toggle not
		// supported for this platform" — neither reaches the platform.
		return fmt.Errorf("%w: no dispatcher registered for platform %s", ErrToggleUnsupported, platform)
	}
	toggler, ok := d.(StatusToggler)
	if !ok {
		return fmt.Errorf("%w: %s", ErrToggleUnsupported, platform)
	}
	// Any error from here is from the platform call itself, from the dispatcher's own
	// pre-flight cred resolution, or from its CONNECTION-STATE checks (connection not ACTIVE,
	// undecodable or incomplete credentials, missing account id) — the ad platform is never
	// contacted for the last group.
	//
	// The classification of that last group is uniform across dispatchers as of LFXV2-3196;
	// the paragraph further down names each adapter and its helper. Google Ads, Reddit,
	// X/Twitter and Microsoft Ads were the first four to tag the preflight failures REACHABLE
	// HERE with domain.ErrConnectionNotUsable plus a reason sentinel, and Meta then LinkedIn
	// followed. Google Ads tags every one of its
	// CONNECTION-STATE checks (internal/dispatch/googleads.go): the three in
	// validateGoogleAdsCredentials, the missing-account guard in validateGoogleAdsConnection —
	// both of which resolveGoogleAdsClient runs — and the stored-login_customer_id check in
	// validatedLoginCustomerID; all five run on this path. The other three adapters tag the
	// same four defects in each one's shared resolve/validate helper (LFXV2-3069 part 1). The
	// caller maps them to 409 — correct, because none of them improves with time.
	//
	// The middle group — cred RESOLUTION, credsSource.resolve — is deliberately not covered by
	// that statement, on Google Ads or anywhere else. Three of its returns carry no
	// ErrConnectionNotUsable at all (internal/dispatch/creds.go): a missing connection row keeps
	// domain.ErrNotFound, a repository failure keeps only the wrapped repo error, and a GCM
	// AUTHENTICATION failure carries domain.ErrCredentialDecryptionFailed. Only the
	// row-is-provably-bad returns (no stored credentials, ErrCredentialsMalformed) are tagged.
	//
	// What the TOGGLE CALLER does with those three is no longer uniform, as of LFXV2-3065.
	// ToggleCampaignStatus's switch (internal/service/brief.go) now matches two of them:
	// ErrNotFound answers 404 (no connection row exists and the system fallback did not cover
	// it — nothing to repair, so the caller is told to connect) and ErrCredentialDecryptionFailed
	// answers 500 (the application's key no longer matches the stored blob, which is an
	// operator's repair and not the caller's). GetCampaignMetrics classifies the same two
	// identically, since both resolve through this same credsSource.
	//
	// Only the BARE REPOSITORY ERROR still lands in default and returns 503, and that one is
	// correct there: a DB blip genuinely is transient, which is the answer the other two no
	// longer share.
	//
	// The rough edge this paragraph used to describe — "permanent defects answered 503, which
	// invites a retry that cannot succeed" — is the defect LFXV2-3065 closed.
	//
	// The manager-id check is the newest of the five and was for a while NOT reachable here:
	// it sat inline in the discovery resolver, so a malformed stored value reached this path
	// unclassified and fell through to 503. LFXV2-3052 hoisted it into a helper both resolvers
	// call, which is why the list above is once again the whole list rather than a subset.
	//
	// Every toggle-capable adapter now tags: Google Ads, Microsoft and X through their
	// validate<Provider>Connection helpers, Reddit inline in resolveRedditClient, Meta in
	// resolveMetaCredentials (internal/dispatch/meta.go), and LinkedIn in
	// resolveLinkedInCredentials (internal/dispatch/linkedin.go).
	//
	// LinkedIn was the last one, and closing it (LFXV2-3196, the remainder of LFXV2-3069
	// part 2) was an extraction rather than an annotation: ToggleStatus validated the
	// connection inline across four checks (inactive status, credential decode, incomplete
	// credentials, missing account id) with no shared helper to put the tagging in. The new
	// helper serves ToggleStatus and ReadMetrics, the two paths that reach this classification,
	// and Dispatch too, which wraps its errors in notCreated() itself to release the dispatch
	// claim — a contract the helper does not carry.
	//
	// Meta's tagging deliberately stops short of a missing account id HERE, because
	// ToggleStatus never reads AccountConfig.AccountID (a status update targets the campaign
	// node by id); that guard is requireMetaAccountID and lives only on the Dispatch path.
	//
	// Bound the
	// whole (possibly multi-PATCH, each with its own retry budget) cascade with a total
	// deadline UNDER the HTTP write timeout, so a slow toggle is cancelled and returned to the
	// caller as an error rather than mutating the platform after the response can no longer be
	// delivered. A context deadline surfaces as UNCONFIRMED (the caller reports verify/retry).
	callCtx, cancel := context.WithTimeout(ctx, toggleCallTimeout)
	defer cancel()
	start := time.Now()
	terr := toggler.ToggleStatus(callCtx, projectID, platform, campaign, status)
	o.recordUpstream(ctx, platform, opToggleStatus, start, terr)
	return terr
}

// WriteCampaignBudget changes an already-created campaign's budget on its ad platform.
// It looks up the campaign's dispatcher, requires that dispatcher to implement BudgetWriter
// (else ErrBudgetWriteUnsupported), and delegates the platform call. The caller (the
// service) updates the persisted row's BudgetAmount/BudgetType only after this returns nil.
//
// Structured deliberately as ToggleCampaignStatus's twin: same pre-platform guards, same
// classification of what the returned error can mean, same confirm-then-persist split. The
// two are the service's only campaign-scoped mutations of an existing campaign, and an
// operator hitting one failure mode should not find it reported differently by the other.
//
// VALIDATION OF THE REQUEST ITSELF is the SERVICE layer's job, not this one's — the same
// split every other handler uses. By the time a BudgetChange arrives here its amount is
// already known positive and its type already one of the two model.BudgetType values.
func (o *Orchestrator) WriteCampaignBudget(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, budget model.BudgetChange) error {
	// Pre-platform guards return classifiable sentinels: these NEVER contact the ad
	// platform, so the caller must NOT report them as a platform failure. Identical to
	// ToggleCampaignStatus's, and for the identical reason — there is nothing upstream to
	// address until the row records an upstream id.
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		// No dispatcher registered is, from the caller's view, the same as "budget writes
		// not supported for this platform" — neither reaches the platform.
		return fmt.Errorf("%w: no dispatcher registered for platform %s", ErrBudgetWriteUnsupported, platform)
	}
	writer, ok := d.(BudgetWriter)
	if !ok {
		return fmt.Errorf("%w: %s", ErrBudgetWriteUnsupported, platform)
	}
	// Any error from here is from the platform call itself, from the dispatcher's own
	// pre-flight cred resolution, or from its CONNECTION-STATE checks — the same three
	// groups ToggleCampaignStatus documents at length above, classified identically,
	// because this path resolves credentials through the very same credsSource.
	//
	// TWO further sentinels are reachable only here, and both mean the platform confirmed
	// NO change, so nothing upstream has changed when a caller sees either:
	// ErrBudgetShared (the budget is attached to campaigns this request never named) and
	// ErrBudgetUnwritable (the budget could not be addressed at all). Usually they are raised
	// before any mutate is issued; ErrBudgetShared may also follow a mutate that was SENT and
	// DEFINITELY refused (Microsoft's CampaignServiceCannotUpdateSharedBudget, for a budget
	// attached between the read and the write), which applied nothing either. An outcome the
	// platform did not confirm is never one of them — that is UNCONFIRMED. Both are permanent
	// properties of how that budget is set up, which is why the caller answers them 409
	// rather than 503 — there is no retry that improves them.
	//
	// Bounded like the toggle, and for a sharper version of the same reason: the adapter
	// may read the budget before mutating it, so this is a sequence of calls, and a write
	// that lands after the response can no longer be delivered leaves an operator unable
	// to tell whether their money moved. A context deadline surfaces as UNCONFIRMED, and
	// on this path the caller's message must tell them to VERIFY upstream before retrying.
	callCtx, cancel := context.WithTimeout(ctx, budgetWriteCallTimeout)
	defer cancel()
	start := time.Now()
	werr := writer.WriteBudget(callCtx, projectID, platform, campaign, budget)
	o.recordUpstream(ctx, platform, opWriteBudget, start, werr)
	return werr
}

// WriteCampaignBid changes an already-created campaign's manual max CPC bid on its ad
// platform. WriteCampaignBudget's twin in every respect — the same pre-platform guards, the
// same classification of what the returned error can mean, the same confirm-then-persist split
// — with ErrBidUnsupported, ErrBidUnwritable and ErrBidAmountRejected in place of the budget
// sentinels. Request validation is the service layer's job, as there.
func (o *Orchestrator) WriteCampaignBid(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, bid model.BidChange) error {
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return fmt.Errorf("%w: no dispatcher registered for platform %s", ErrBidUnsupported, platform)
	}
	writer, ok := d.(BidWriter)
	if !ok {
		return fmt.Errorf("%w: %s", ErrBidUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, bidWriteCallTimeout)
	defer cancel()
	start := time.Now()
	werr := writer.WriteBid(callCtx, projectID, platform, campaign, bid)
	o.recordUpstream(ctx, platform, opWriteBid, start, werr)
	return werr
}

// WriteCampaignTargeting replaces an already-created campaign's audience targeting on its ad
// platform (#666). WriteCampaignBid's twin: the same pre-platform guard, the same call timeout and
// the same confirm-then-persist split, with the targeting sentinels. Request validation is the
// service layer's and the adapter's job.
func (o *Orchestrator) WriteCampaignTargeting(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, change model.TargetingChange) error {
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return fmt.Errorf("%w: no dispatcher registered for platform %s", ErrTargetingUnsupported, platform)
	}
	writer, ok := d.(TargetingWriter)
	if !ok {
		return fmt.Errorf("%w: %s", ErrTargetingUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, bidWriteCallTimeout)
	defer cancel()
	start := time.Now()
	werr := writer.WriteTargeting(callCtx, projectID, platform, campaign, change)
	o.recordUpstream(ctx, platform, opWriteTargeting, start, werr)
	return werr
}

// WriteCampaignSchedule changes an already-created campaign's end date on its ad platform (#873).
// WriteCampaignTargeting's twin: the same pre-platform guard, call timeout and confirm-then-persist
// split, with the schedule sentinels.
func (o *Orchestrator) WriteCampaignSchedule(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, change model.ScheduleChange) error {
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return fmt.Errorf("%w: no dispatcher registered for platform %s", ErrScheduleUnsupported, platform)
	}
	writer, ok := d.(ScheduleWriter)
	if !ok {
		return fmt.Errorf("%w: %s", ErrScheduleUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, bidWriteCallTimeout)
	defer cancel()
	start := time.Now()
	werr := writer.WriteSchedule(callCtx, projectID, platform, campaign, change)
	o.recordUpstream(ctx, platform, opWriteSchedule, start, werr)
	return werr
}

// ReadCampaignTargeting reads an already-created campaign's current audience targeting from its
// ad platform (#851). ReadCampaignSettings' twin: the same pre-platform guard and call timeout,
// and the same nil-result guard. A pure read.
func (o *Orchestrator) ReadCampaignTargeting(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.CampaignTargetingReadback, error) {
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrTargetingReadUnsupported, platform)
	}
	reader, ok := d.(TargetingReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrTargetingReadUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, settingsCallTimeout)
	defer cancel()
	start := time.Now()
	rb, rerr := reader.ReadTargeting(callCtx, projectID, platform, campaign)
	o.recordUpstream(ctx, platform, opReadTargeting, start, rerr)
	if rerr != nil {
		return nil, rerr
	}
	if rb == nil {
		return nil, fmt.Errorf("%s targeting reader returned a nil result with no error", platform)
	}
	return rb, nil
}

// ReadCampaignMetrics fetches live performance metrics for one campaign from its ad
// platform. It never mutates the platform or the DB — a pure read, not persisted here.
func (o *Orchestrator) ReadCampaignMetrics(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, window model.MetricsWindow) (*model.CampaignMetrics, error) {
	// Pre-platform guard, same rationale as ToggleCampaignStatus: never contact the ad
	// platform for a campaign with nothing provisioned upstream yet.
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", ErrMetricsUnsupported, platform)
	}
	reader, ok := d.(MetricsReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrMetricsUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, metricsCallTimeout)
	defer cancel()
	start := time.Now()
	m, rerr := reader.ReadMetrics(callCtx, projectID, platform, campaign, window)
	o.recordUpstream(ctx, platform, opReadMetrics, start, rerr)
	if rerr != nil {
		return nil, rerr
	}
	if m == nil {
		// A MetricsReader returning (nil, nil) is a contract violation, not success — the
		// caller (GetCampaignMetrics) dereferences the result unconditionally on a nil error,
		// same as the dispatch path already guards against a nil successful Dispatch result
		// (see the analogous check for CampaignBrief dispatch). Convert it into an ordinary
		// error so the handler returns its declared 503 instead of panicking the request.
		return nil, fmt.Errorf("%s metrics reader returned a nil result with no error", platform)
	}
	return m, nil
}

// ReadCampaignSettings reads a campaign's live configuration from its platform and returns
// it compared against what the campaign row recorded.
//
// A pure read in both directions: it never mutates the platform, and it never writes the
// observation back onto the row. See SettingsReader for why the second half matters as much
// as the first.
func (o *Orchestrator) ReadCampaignSettings(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.CampaignSettingsReadback, error) {
	// Pre-platform guard, same rationale as ReadCampaignMetrics: never contact the platform
	// about a campaign with nothing provisioned upstream. There is also nothing to compare —
	// a row with no platform campaign id has no upstream counterpart at all.
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrSettingsReadbackUnsupported, platform)
	}
	reader, ok := d.(SettingsReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrSettingsReadbackUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, settingsCallTimeout)
	defer cancel()
	start := time.Now()
	rb, rerr := reader.ReadSettings(callCtx, projectID, platform, campaign)
	o.recordUpstream(ctx, platform, opReadSettings, start, rerr)
	if rerr != nil {
		return nil, rerr
	}
	if rb == nil {
		// A SettingsReader returning (nil, nil) is a contract violation, not success — the
		// handler dereferences the result unconditionally on a nil error. Convert it into an
		// ordinary error so the request answers its declared 503 instead of panicking, the
		// same guard ReadCampaignMetrics applies to its own reader.
		return nil, fmt.Errorf("%s settings reader returned a nil result with no error", platform)
	}
	return rb, nil
}

// LookupPlatformCampaign confirms that platformCampaignID names a real campaign under the
// project's own connection. It never mutates the platform or the DB, and returns
// ErrPlatformCampaignAbsent — not (nil, nil) — when the platform answers that no such campaign
// exists, so "absent" never looks like "we could not tell".
func (o *Orchestrator) LookupPlatformCampaign(ctx context.Context, projectID string, platform model.Provider, platformCampaignID string) (*model.PlatformCampaignRef, error) {
	// Guarded here as well as at the transport layer: an empty id is a lookup for "any
	// campaign", and on a platform whose filter degrades to "unfiltered" that returns SOMEBODY
	// ELSE'S campaign as the adoption target. Unreachable over HTTP today, so a bare error
	// rather than a 400 sentinel — a programming fault, not something callers can provoke.
	if strings.TrimSpace(platformCampaignID) == "" {
		return nil, fmt.Errorf("lookup platform campaign: no platform campaign id given for %s", platform)
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", ErrAdoptionUnsupported, platform)
	}
	adopter, ok := d.(CampaignAdopter)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrAdoptionUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, adoptLookupTimeout)
	defer cancel()
	start := time.Now()
	ref, err := adopter.LookupCampaign(callCtx, projectID, platform, platformCampaignID)
	o.recordUpstream(ctx, platform, opLookupCampaign, start, err)
	if err != nil {
		return nil, err
	}
	if ref == nil {
		return nil, fmt.Errorf("%w: %s campaign %s", ErrPlatformCampaignAbsent, platform, platformCampaignID)
	}
	// The returned identity must be the requested one. An empty id is the obvious case — the
	// row would claim an upstream campaign with no way to reach it — but a DIFFERENT non-empty
	// id is the dangerous one: binding it means the caller asked to adopt campaign X and this
	// service bound campaign Y, a real paid campaign nobody named, under a 201. That is the
	// exact outcome verify-before-bind exists to prevent, and it is reachable from the ordinary
	// failure of an id filter that degrades to unfiltered — the adapter is expected to catch
	// that, and this is the check that holds if the adapter's does not. A mismatch is not an
	// absence: nothing here establishes that campaign X is missing, so it must be unverifiable
	// rather than a 404 that invites the caller to create a duplicate.
	//
	// Compared after TrimSpace on both sides and nothing else. Any looser comparison would be
	// this service inventing an equivalence between two platform ids, which is the platform's
	// vocabulary, not ours.
	if got := strings.TrimSpace(ref.ID); got != strings.TrimSpace(platformCampaignID) {
		if got == "" {
			return nil, fmt.Errorf("%s campaign lookup returned a campaign with no id for %s", platform, platformCampaignID)
		}
		return nil, fmt.Errorf("%s campaign lookup for %s returned campaign %s; the id filter was not honoured, so nothing about this response can be trusted", platform, platformCampaignID, got)
	}
	return ref, nil
}

// ReadAccounts enumerates the accessible ad accounts for a project's stored connection.
// It never mutates the platform or the DB — a pure read, not persisted here.
func (o *Orchestrator) ReadAccounts(ctx context.Context, projectID string, platform model.Provider) ([]model.AccessibleAccount, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", ErrAccountsUnsupported, platform)
	}
	lister, ok := d.(AccountLister)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrAccountsUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, accountsCallTimeout)
	defer cancel()
	start := time.Now()
	accounts, aerr := lister.ListAccounts(callCtx, projectID, platform)
	o.recordUpstream(ctx, platform, opListAccounts, start, aerr)
	if aerr != nil {
		return nil, aerr
	}
	if accounts == nil {
		// An AccountLister returning (nil, nil) is a contract violation, not success. Nothing
		// downstream would CRASH on it — len and range are nil-safe, and the handler's
		// conversion loop would happily produce an empty `[]`. That is exactly the problem:
		// the caller cannot tell "this credential reaches zero ad accounts" from "the lister
		// silently gave up", and would render an empty account picker with no error, sending
		// the operator to look for a permissions problem at the provider that does not exist.
		// Failing loudly here is what keeps the empty list meaningful — every lister on this
		// path builds its slice with make(..., 0, n) precisely so an empty answer stays
		// distinguishable from no answer.
		return nil, fmt.Errorf("%s account lister returned a nil result with no error", platform)
	}
	return accounts, nil
}

// ReadAccountCampaignMetrics reads the campaigns on accountID over the trailing `days` days, for
// the account-monitor endpoints, with the account's currency when the dispatcher reports it. On a
// shared-tenancy platform (AccountMonitorScoper) only the project's own campaigns are returned;
// elsewhere every campaign visible on the account is. Modeled directly on ReadAccounts above: type-assert for the reader
// (EnabledAccountMonitorReader first when the read is account-wide, ScopedAccountMonitorReader when
// it is scoped, then AccountMonitorReader, then
// AccountMetricsReader), bound the call, record it through
// recordUpstream, and treat a nil result with no error as a contract violation rather than an
// authoritative empty answer.
func (o *Orchestrator) ReadAccountCampaignMetrics(ctx context.Context, projectID string, platform model.Provider, accountID string, days int) (*model.AccountMonitorRead, error) {
	return o.readAccountCampaignMetrics(ctx, projectID, platform, accountID, days, false)
}

// ReadAccountCampaignMetricsAccountWide is ReadAccountCampaignMetrics without the project scope
// (#672): every campaign the account read returns, whoever created it, each labeled with the
// project this service records it for (RecordedProjectID). The caller has already admitted the
// request (the gateway's campaign_manager and ACCOUNT_MONITOR_ACCOUNT_SCOPE_ENABLED); this method
// does not check either. The scoper's precheck still runs, so a malformed account id is the same 400.
func (o *Orchestrator) ReadAccountCampaignMetricsAccountWide(ctx context.Context, projectID string, platform model.Provider, accountID string, days int) (*model.AccountMonitorRead, error) {
	return o.readAccountCampaignMetrics(ctx, projectID, platform, accountID, days, true)
}

func (o *Orchestrator) readAccountCampaignMetrics(ctx context.Context, projectID string, platform model.Provider, accountID string, days int, accountWide bool) (*model.AccountMonitorRead, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", ErrAccountMetricsUnsupported, platform)
	}
	monitorReader, withCurrency := d.(AccountMonitorReader)
	reader, rowsOnly := d.(AccountMetricsReader)
	if !withCurrency && !rowsOnly {
		return nil, fmt.Errorf("%w: %s", ErrAccountMetricsUnsupported, platform)
	}
	// On a shared-tenancy platform the project's own campaigns are established BEFORE any
	// upstream call, and an empty scope answers with an empty monitor without contacting the
	// platform at all: the account read below would otherwise return every foundation's
	// campaigns to a project that has none of its own (lfx-self-serve-ops#897).
	scopeIDs, scoped, serr := o.monitorScope(ctx, projectID, platform, accountID, accountWide)
	if serr != nil {
		return nil, serr
	}
	if scoped && len(scopeIDs) == 0 {
		return &model.AccountMonitorRead{Rows: []model.AccountCampaignMetrics{}}, nil
	}
	callCtx, cancel := context.WithTimeout(ctx, accountsCallTimeout)
	defer cancel()
	start := time.Now()
	var read *model.AccountMonitorRead
	var rerr error
	scopedReader, canScope := d.(ScopedAccountMonitorReader)
	enabledReader, canEnabled := d.(EnabledAccountMonitorReader)
	if accountWide && canEnabled {
		read, rerr = enabledReader.ReadEnabledAccountMonitor(callCtx, projectID, platform, accountID, days)
	} else if withCurrency && scoped && canScope {
		read, rerr = scopedReader.ReadAccountMonitorIn(callCtx, projectID, platform, accountID, days, scopeIDs)
	} else if withCurrency {
		read, rerr = monitorReader.ReadAccountMonitor(callCtx, projectID, platform, accountID, days)
	} else {
		var rows []model.AccountCampaignMetrics
		rows, rerr = reader.ListAccountCampaignMetrics(callCtx, projectID, platform, accountID, days)
		if rows != nil {
			read = &model.AccountMonitorRead{Rows: rows}
		}
	}
	o.recordUpstream(ctx, platform, opListAccountCampaignMetrics, start, rerr)
	if rerr != nil {
		return nil, rerr
	}
	if read == nil || read.Rows == nil {
		// Same contract-violation guard as ReadAccounts: a reader returning (nil, nil) must not
		// be forwarded as an authoritative empty account, or a caller would render "no
		// campaigns" with no error for what is actually a broken adapter.
		return nil, fmt.Errorf("%s account campaign metrics reader returned a nil result with no error", platform)
	}
	// Normalized here as well as in each platform client: this is the last point before the
	// value reaches the response, and a dispatcher that forgot would otherwise publish whatever
	// the platform sent.
	read.Currency = model.NormalizeCurrencyCode(read.Currency)
	// The upstream read is account-wide; on a project-scoped read only the project's own
	// campaigns leave this service. An account-wide read (#672) returns them all, labeled below.
	// Filtered before the rule engine runs, so action items and totals describe the same rows.
	if scoped {
		scopeIDs, serr = o.revalidateAccountMonitorScope(ctx, projectID, platform, accountID, scopeIDs)
		if serr != nil {
			return nil, serr
		}
		read.Rows = filterMonitorRows(read.Rows, scopeIDs)
	}
	if accountWide {
		// figureMissing: the platform's rows cannot see every campaign's delivery and its
		// account-level figure could not be read, so the totals fall back to rows that may
		// understate the account.
		figureMissing := false
		if read.AccountTotals == nil {
			// A platform whose read cannot see every campaign's delivery reads the account's
			// figure with one more call, made here so only the account-wide read pays for it,
			// over the window the rows were read for (read.Window), so both cover the same days.
			if tr, ok := d.(AccountDeliveryTotalsReader); ok {
				if read.Window != nil {
					read.AccountTotals = o.readAccountDeliveryTotals(callCtx, ctx, tr, platform, projectID, accountID, *read.Window)
				} else {
					slog.WarnContext(ctx, "account monitor: the read reported no window; account-wide totals fall back to the listed campaigns",
						"platform", string(platform), "project_id", projectID)
				}
				figureMissing = read.AccountTotals == nil
			}
		}
		if read.Currency == "" && len(read.Rows) == 0 {
			// No listed campaign could name the currency, yet the totals can carry spend: the
			// account-level read's own code labels them (Google Ads), else the dispatcher's
			// account currency read (LinkedIn), best-effort.
			if read.AccountTotals != nil {
				read.Currency = model.NormalizeCurrencyCode(read.AccountTotals.Currency)
			}
			if cr, ok := d.(AccountCurrencyReader); ok && read.Currency == "" {
				read.Currency = o.readAccountCurrency(callCtx, ctx, cr, model.AccountReportKey{
					ProjectID: projectID, Platform: platform, AccountID: accountID, Days: days})
			}
		}
		read.Rows, read.AccountTotals = filterAccountWideRead(ctx, platform, projectID, read.Rows, read.AccountTotals, figureMissing)
		if err := o.labelRecordedProjects(ctx, platform, accountID, read.Rows); err != nil {
			return nil, err
		}
	} else {
		// The account's whole delivery is the account-wide read's alone: on a shared account it
		// includes other foundations' spend, which a project-scoped read must never publish.
		read.AccountTotals = nil
	}
	return read, nil
}

// AccountDeliveryTotalsReader is implemented by a live-read dispatcher whose account read cannot
// see every campaign that delivered in the window (Google Ads asks only for enabled campaigns,
// Reddit's account-wide read reports only on ACTIVE ones), so the account-wide read's totals (#784) need
// one more, account-level call. Only the account-wide read makes it.
type AccountDeliveryTotalsReader interface {
	// window is the one the account read reported (AccountMonitorRead.Window): the totals must
	// cover exactly the rows' days, never a window re-resolved after the clock moved on.
	ReadAccountDeliveryTotals(ctx context.Context, projectID string, platform model.Provider, accountID string, window model.MonitorWindow) (*model.AccountDeliveryTotals, error)
}

// readAccountDeliveryTotals is the account-wide read's instrumented, best-effort account-level
// totals read, on what is left of the read's budget: a failure is logged and answered as nil, and
// filterAccountWideRead then sums the listed rows instead (source listed_rows).
func (o *Orchestrator) readAccountDeliveryTotals(callCtx, ctx context.Context, reader AccountDeliveryTotalsReader, platform model.Provider, projectID, accountID string, window model.MonitorWindow) *model.AccountDeliveryTotals {
	start := time.Now()
	totals, err := reader.ReadAccountDeliveryTotals(callCtx, projectID, platform, accountID, window)
	o.recordUpstream(ctx, platform, opReadAccountDeliveryTotals, start, err)
	if err != nil {
		slog.WarnContext(ctx, "account monitor: account delivery totals were not read; account-wide totals fall back to the listed campaigns",
			"platform", string(platform), "project_id", projectID, "error", err)
		return nil
	}
	return totals
}

// AccountTotalsSourceListedRows is the account-wide read's totals source when the dispatcher
// supplied no account-level figure: the rows it listed, summed before the status filter (#784).
const AccountTotalsSourceListedRows = "listed_rows"

// accountTotalsSpendTolerance absorbs float rounding when an account-level spend is compared with
// the listed rows' sum of the same delivery: half a minor unit.
const accountTotalsSpendTolerance = 0.005

// filterAccountWideRead is the account-wide read's status filter (keepEnabledAccountWideRows,
// #751) with its totals taken FIRST (#784): the list shows only the campaigns enabled now, but the
// totals cover the account's whole delivery in the window. totals is the dispatcher's account-level
// figure; when it is nil, every row the dispatcher listed is summed before any is dropped, which
// covers the account only where the read lists every campaign that delivered.
//
// An account-level figure below the listed rows' own sum (fewer impressions or clicks, or less
// spend) cannot be the whole account: part of it was not read, a report page lost for one. It is
// distrusted, logged, and the listed rows' sum is used instead, so the totals never fall below
// the campaigns this same read measured.
//
// Unmeasured never under-reports whichever source wins. An accepted figure keeps its own count.
// The listed rows' sum counts its FetchFailed rows, and when it stands in for a figure that was
// distrusted it is at least that figure's count and at least 1: the distrust itself says some of
// the account's delivery was not read. figureMissing (the dispatcher reads its figure with
// another call, and that call failed) likewise makes it at least 1, as the listed rows cannot see
// every campaign that delivered.
//
// It logs one line per read with how many rows were listed, per status and kept, and where the
// totals came from, so a list filtered down to nothing is visible next to the spend it left out.
// Like the other monitor logs it names the project and platform, not the ad account.
func filterAccountWideRead(ctx context.Context, platform model.Provider, projectID string, rows []model.AccountCampaignMetrics, totals *model.AccountDeliveryTotals, figureMissing bool) ([]model.AccountCampaignMetrics, *model.AccountDeliveryTotals) {
	listed := len(rows)
	byStatus := make(map[string]int)
	listedSum := &model.AccountDeliveryTotals{Source: AccountTotalsSourceListedRows}
	for _, r := range rows {
		byStatus[r.Status]++
		listedSum.Add(r.Spend, r.Impressions, r.Clicks, r.Conversions)
		if r.FetchFailed {
			listedSum.Unmeasured++
		}
	}
	if totals != nil && (totals.Impressions < listedSum.Impressions || totals.Clicks < listedSum.Clicks ||
		totals.Spend+accountTotalsSpendTolerance < listedSum.Spend) {
		slog.WarnContext(ctx, "account monitor: the account-level totals are below the listed campaigns' own sum; using the listed campaigns",
			"platform", string(platform), "project_id", projectID, "totals_source", totals.Source)
		listedSum.Unmeasured = max(listedSum.Unmeasured, totals.Unmeasured, 1)
		totals = listedSum
	}
	if totals == nil {
		if figureMissing {
			listedSum.Unmeasured = max(listedSum.Unmeasured, 1)
		}
		totals = listedSum
	}
	rows = keepEnabledAccountWideRows(platform, rows)

	statuses := make([]string, 0, len(byStatus))
	for st := range byStatus {
		statuses = append(statuses, st)
	}
	sort.Strings(statuses)
	counts := make([]any, 0, len(statuses))
	for _, st := range statuses {
		key := st
		if key == "" {
			key = "(none)"
		}
		counts = append(counts, slog.Int(key, byStatus[st]))
	}
	slog.InfoContext(ctx, "account monitor: account-wide read",
		"platform", string(platform),
		"project_id", projectID,
		"rows_listed", listed,
		slog.Group("rows_by_status", counts...),
		"rows_kept", len(rows),
		"totals_source", totals.Source,
		"totals_unmeasured", totals.Unmeasured,
	)
	return rows, totals
}

// accountWideEnabledStatus is the one campaign status the account-wide monitor read (#672)
// returns on each platform (#751): the campaign is enabled now, whether or not it served in the
// window. Each is the platform's own spelling of the status the dispatcher passes through
// unchanged (model.AccountCampaignMetrics.Status).
var accountWideEnabledStatus = map[model.Provider]string{
	model.ProviderGoogleAds:    "ENABLED",
	model.ProviderLinkedInAds:  "ACTIVE",
	model.ProviderMetaAds:      "ACTIVE",
	model.ProviderRedditAds:    "ACTIVE",
	model.ProviderTwitterAds:   "ACTIVE",
	model.ProviderMicrosoftAds: "Active",
}

// keepEnabledAccountWideRows reduces an account-wide read (#672) to the campaigns enabled now
// (#751, accountWideEnabledStatus): Monitor and Optimize show every enabled campaign on the
// picked account, whoever created it, and nothing paused or suspended. A row whose metrics fetch
// failed is kept or dropped by its status like any other, so on this read a failed fetch surfaces
// only for an enabled campaign. A campaign whose flight has ended but whose status is still the
// enabled one is kept, as it was before #751 on Meta and X; Google Ads leaves those out upstream
// (serving_status ENDED, googleads.Client.ListAccountCampaigns), because #751 is what would
// otherwise have added them there. The project-scoped read
// never comes here: it still lists the project's own paused campaigns, because every campaign
// this service creates starts paused.
//
// Statuses are compared case-insensitively; a platform with no entry keeps no rows, so a new
// platform's account-wide read is empty until its enabled status is named here. Filtered in place.
//
// Google Ads also asks for ENABLED campaigns only upstream (googleads.Client.ListAccountCampaigns),
// because its read must add the enabled campaigns that have not served; this is the same rule
// applied to the rows that come back. It replaces dropUndeliveredPausedMetaRows (#707), which
// left out only Meta's PAUSED campaigns that had not delivered.
func keepEnabledAccountWideRows(platform model.Provider, rows []model.AccountCampaignMetrics) []model.AccountCampaignMetrics {
	enabled := accountWideEnabledStatus[platform]
	kept := rows[:0]
	for _, r := range rows {
		if enabled != "" && strings.EqualFold(r.Status, enabled) {
			kept = append(kept, r)
		}
	}
	return kept
}

// monitorScope is scopeAccountMonitor for a project-scoped read. For an account-wide one (#672)
// it runs only the scoper's precheck, so a malformed account id or a disabled monitor answers
// the same 400, and reports the read as unscoped.
func (o *Orchestrator) monitorScope(ctx context.Context, projectID string, platform model.Provider, accountID string, accountWide bool) (map[string]bool, bool, error) {
	if !accountWide {
		return o.scopeAccountMonitor(ctx, projectID, platform, accountID)
	}
	if scoper, ok := o.dispatchers[platform].(AccountMonitorScoper); ok {
		if err := scoper.MonitorScopePrecheck(accountID); err != nil {
			return nil, false, err
		}
	}
	return nil, false, nil
}

// labelRecordedProjects sets each row's RecordedProjectID from this service's own records, in
// one query, ranked by RecordedProjectsByID with the platform's provenance classifier. A failure
// fails the read: a row unlabeled because the lookup failed would read as "created outside LFX",
// which is a claim nobody made.
func (o *Orchestrator) labelRecordedProjects(ctx context.Context, platform model.Provider, accountID string, rows []model.AccountCampaignMetrics) error {
	ids := make([]string, 0, len(rows))
	for _, r := range rows {
		if r.PlatformCampaignID != "" {
			ids = append(ids, r.PlatformCampaignID)
		}
	}
	candidates, err := o.campaigns.RecordedCampaignOwners(ctx, platform, ids)
	if err != nil {
		return fmt.Errorf("label account monitor rows on %s: %w", platform, err)
	}
	var classifier AccountMonitorProvenanceClassifier
	if c, ok := o.dispatchers[platform].(AccountMonitorProvenanceClassifier); ok {
		classifier = c
	} else if _, scoped := o.dispatchers[platform].(AccountMonitorScoper); scoped {
		// A shared-tenancy platform without a classifier cannot tell a foreign record from its
		// own; label nothing rather than risk another foundation's project on this row.
		return fmt.Errorf("label account monitor rows on %s: the dispatcher cannot classify record provenance", platform)
	}
	owners := RecordedProjectsByID(candidates, classifier, accountID)
	for i := range rows {
		rows[i].RecordedProjectID = owners[rows[i].PlatformCampaignID]
	}
	return nil
}

// scopeAccountMonitor resolves the project's campaign scope for an account-monitor read.
//
// scoped is false when platform's dispatcher does not implement AccountMonitorScoper: its
// account is not recorded as shared, and the monitor keeps its account-wide read. Otherwise the
// scoper's MonitorScopePrecheck runs before anything is read, and ids
// is the set of upstream campaign ids the monitor may return — EMPTY when the project has no
// campaigns on platform, which the caller answers without any upstream call, exactly as
// ReadKeywordPerformance does. A live scope entry recorded under a different account than
// accountID fails the read (ErrCampaignAccountMismatch → 409) rather than shrinking the set.
//
// The project's SOFT-DELETED campaigns are in ids too: a local delete does not stop the upstream
// campaign (BriefService.DeleteCampaign), and the monitor is where one still spending is seen.
// Each is checked on its own by the same MonitorScopeForAccount rule as the live scope, and kept
// unless the scoper refuses it (a different recorded account; on Google Ads, Reddit and X, also an
// unrecorded one, and on LinkedIn's system row an unrecorded one is omitted; an id the platform
// cannot read). The scoper is the connection-specific one when the dispatcher offers it
// (monitorScoperFor), and that connection failing to resolve fails the read. A refused one is dropped and logged, never a 409: a deleted row
// cannot be re-dispatched or reconciled, so a 409 on it would have no remedy.
func (o *Orchestrator) scopeAccountMonitor(ctx context.Context, projectID string, platform model.Provider, accountID string) (ids map[string]bool, scoped bool, err error) {
	scoper, ok := o.dispatchers[platform].(AccountMonitorScoper)
	if !ok {
		return nil, false, nil
	}
	// Before the scope, so a disabled monitor or a malformed account id answers its 400 whatever
	// the project has recorded — an empty scope would otherwise answer 200 for both.
	if err := scoper.MonitorScopePrecheck(accountID); err != nil {
		return nil, true, err
	}
	scope, err := o.projectCampaignScope(ctx, projectID, platform)
	if err != nil {
		return nil, true, err
	}
	deleted, err := o.campaigns.ListProjectPlatformDeletedCampaignIDs(ctx, projectID, platform)
	if err != nil {
		return nil, true, fmt.Errorf("resolve deleted campaign scope for project %s on %s: %w", projectID, platform, err)
	}
	if len(scope) > 0 || len(deleted) > 0 {
		// Only with something to judge: a project with no campaigns gets its empty monitor
		// without a credential being resolved. A credential that cannot be resolved fails the
		// read here, before a scope its fallback rule might empty could answer an empty monitor.
		scoper, err = o.monitorScoperFor(ctx, scoper, projectID, accountID)
		if err != nil {
			return nil, true, err
		}
	}
	ids = make(map[string]bool, len(scope))
	if len(scope) > 0 {
		campaignIDs, serr := scoper.MonitorScopeForAccount(scope, accountID)
		if serr != nil {
			return nil, true, serr
		}
		for _, id := range campaignIDs {
			ids[id] = true
		}
	}
	for _, d := range deleted {
		campaignIDs, derr := scoper.MonitorScopeForAccount([]model.ProjectCampaignScope{d}, accountID)
		if derr != nil {
			slog.InfoContext(ctx, "account monitor: soft-deleted campaign not shown, it does not fit the monitored account",
				"project_id", projectID, "platform", string(platform), "error", safeErrSummary(derr))
			continue
		}
		for _, id := range campaignIDs {
			ids[id] = true
		}
	}
	return ids, true, nil
}

// DefaultMonitorAccount names the account an account-monitor read covers when its caller names
// none: the account this project's recorded campaigns on platform were created under, read from
// this service's own rows (AccountMonitorDefaulter). It contacts no platform. "" with a nil error
// means there is no account to name, and the caller answers with an empty monitor.
//
// The live campaigns decide it, strictly: any refusal MonitorAccountForScope returns for them is
// the refusal the read would return naming an account, and is returned unchanged.
//
// Only when the project has no live campaigns are its soft-deleted ones consulted, because the
// monitor still shows a deleted campaign that keeps spending. They are judged one at a time, as
// scopeAccountMonitor judges them: a deleted row cannot be re-dispatched or reconciled, so a
// refusal on it would have no remedy, and one that records no account is skipped instead. When the
// deleted campaigns record more than one account, the one recording the most is named (ties to the
// lowest id, so the answer is stable); scopeAccountMonitor then omits the others exactly as it
// would for a caller naming that account, and a caller can still name another.
//
// A platform whose dispatcher does not implement AccountMonitorDefaulter answers
// ErrAccountMetricsUnsupported: its monitor has no recorded account to fall back on.
func (o *Orchestrator) DefaultMonitorAccount(ctx context.Context, projectID string, platform model.Provider) (string, error) {
	defaulter, ok := o.dispatchers[platform].(AccountMonitorDefaulter)
	if !ok {
		return "", fmt.Errorf("%w: %s cannot name the account its campaigns were created under", ErrAccountMetricsUnsupported, platform)
	}
	scope, err := o.projectCampaignScope(ctx, projectID, platform)
	if err != nil {
		return "", err
	}
	if len(scope) > 0 {
		return defaulter.MonitorAccountForScope(scope)
	}
	deleted, err := o.campaigns.ListProjectPlatformDeletedCampaignIDs(ctx, projectID, platform)
	if err != nil {
		return "", fmt.Errorf("resolve deleted campaign scope for project %s on %s: %w", projectID, platform, err)
	}
	counts := make(map[string]int)
	for _, d := range deleted {
		account, derr := defaulter.MonitorAccountForScope([]model.ProjectCampaignScope{d})
		if derr != nil || account == "" {
			continue
		}
		counts[account]++
	}
	best := ""
	for account, n := range counts {
		if best == "" || n > counts[best] || (n == counts[best] && account < best) {
			best = account
		}
	}
	return best, nil
}

// revalidateAccountMonitorScope shrinks the initial authorization using ONE fresh database
// snapshot after all platform work. It never admits a newly acquired id, and a database
// failure returns no data. This catches takeovers committed during either precheck query
// or the platform read; it does not lock ownership through response delivery.
func (o *Orchestrator) revalidateAccountMonitorScope(ctx context.Context, projectID string, platform model.Provider, accountID string, initial map[string]bool) (map[string]bool, error) {
	scope, err := o.campaigns.ListProjectPlatformMonitorCampaignIDs(ctx, projectID, platform)
	if err != nil {
		return nil, fmt.Errorf("revalidate account monitor scope for project %s on %s: %w", projectID, platform, err)
	}
	base, ok := o.dispatchers[platform].(AccountMonitorScoper)
	if !ok {
		return nil, fmt.Errorf("revalidate account monitor scope: %s has no monitor scoper", platform)
	}
	scoper, err := o.monitorScoperFor(ctx, base, projectID, accountID)
	if err != nil {
		return nil, err
	}
	ids := make(map[string]bool, len(initial))
	for _, entry := range scope {
		if !initial[entry.PlatformCampaignID] {
			continue
		}
		current, scopeErr := scoper.MonitorScopeForAccount([]model.ProjectCampaignScope{entry}, accountID)
		if scopeErr != nil {
			// Changed or unreadable provenance cannot authorize the captured campaign.
			continue
		}
		for _, id := range current {
			if initial[id] {
				ids[id] = true
			}
		}
	}
	return ids, nil
}

// filterMonitorRows keeps only the rows whose upstream campaign id is in ids, matched by
// PlatformCampaignID exactly as the insight report merges match theirs (scopeCampaignIDs). The
// result is never nil, so an empty answer still serializes as `[]`.
func filterMonitorRows(rows []model.AccountCampaignMetrics, ids map[string]bool) []model.AccountCampaignMetrics {
	out := make([]model.AccountCampaignMetrics, 0, len(ids))
	for _, r := range rows {
		if ids[r.PlatformCampaignID] {
			out = append(out, r)
		}
	}
	return out
}

// ProbeConnection verifies a project's own stored connection against the platform, for the
// connection-test endpoints (LFXV2-2665). It is the call that makes those endpoints mean
// something: before it, six of the seven reported a broken connection as healthy because their
// answer was "a credential blob exists in the row", not "it decrypts, authenticates, and
// reaches the configured account".
//
// There is deliberately NO per-platform required-capability table here, unlike VerifyAccountOrg
// above. That table exists because only LinkedIn's ad-account resource exposes a `reference`
// field to cross-check, so the other platforms' silence is the designed outcome. Nothing
// analogous is true of a credential probe: every platform this service dispatches to can be
// asked whether its stored credential still works. So a missing dispatcher, or a registered one
// that does not implement ConnectionProber, is UNCONDITIONALLY a wiring defect in this service.
// Returning nil for it would restore the exact bug this work removes — a test that answers
// OK: true having verified nothing — and the operator would have no way to tell the difference.
//
// ErrConnectionProbeUnwired is the reason token; ErrServiceDefect selects the typed 500. Per
// that sentinel's contract the two are separate decisions, and the response carries no detail,
// so the token is the only thing telling an operator reading the log that nothing they own is
// broken and no amount of re-saving the connection will help.
func (o *Orchestrator) ProbeConnection(ctx context.Context, projectID string, platform model.Provider) error {
	d, ok := o.dispatchers[platform]
	if !ok {
		return fmt.Errorf("%w: %w: no %s dispatcher is registered, so the connection could not be verified against the platform",
			domain.ErrServiceDefect, domain.ErrConnectionProbeUnwired, platform)
	}
	prober, ok := d.(ConnectionProber)
	if !ok {
		return fmt.Errorf("%w: %w: the registered %s dispatcher does not implement ConnectionProber, so the connection could not be verified against the platform",
			domain.ErrServiceDefect, domain.ErrConnectionProbeUnwired, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, accountsCallTimeout)
	defer cancel()
	start := time.Now()
	err := prober.ProbeConnection(callCtx, projectID, platform)
	if probeReachedThePlatform(err) {
		o.recordUpstream(ctx, platform, opProbeConnection, start, err)
	}
	return err
}

// probeReachedThePlatform reports whether a ProbeConnection outcome describes work the platform
// actually saw, and so belongs on campaign_upstream_call_duration_seconds.
//
// ProbeConnection is the one orchestrator call whose local guards run INSIDE the dispatcher —
// loading the connection row, decrypting it, checking it is active, decoding the credential blob,
// and the three id checks — so they cannot be hoisted above the timer the way every other
// operation's are. Recording those would put near-zero-latency `error` samples on a platform that
// was never contacted: exactly the local refusal recordUpstream's own doc says it is called after
// the guards to avoid. A datastore outage or a batch of misconfigured rows would read as a
// provider outage on the one series that is supposed to mean the provider.
//
// It excludes by naming the LOCAL outcomes rather than allow-listing the probe vocabulary,
// because the two directions fail differently and only one of them fails safely here. An
// allow-list drops any outcome it does not recognise, so a post-call error a future dispatcher
// returns outside the probe vocabulary would vanish from the upstream series silently — the
// series would simply stop seeing a real platform failure. Naming the local set keeps the default
// on "record it": an unclassified error still lands, which is wrong in the cheap direction (a
// visible sample for something that deserves investigation anyway) rather than the expensive one.
//
// The local set is closed and checkable, which is what makes that default safe: every credential
// resolution failure in internal/dispatch/creds.go carries one of these sentinels, and
// TestProbeLocalRefusalsCoverTheResolverVocabulary derives that list from the source so a sentinel
// added there later fails this gate loudly instead of quietly re-entering the upstream series.
func probeReachedThePlatform(err error) bool {
	if err == nil {
		return true
	}
	for _, local := range probeLocalRefusalSentinels {
		if errors.Is(err, local) {
			return false
		}
	}
	return true
}

// probeLocalRefusalSentinels are the outcomes ProbeConnection can return without any request
// having left this service.
//
// ErrConnectionProbeNotAttempted is the dispatcher's own marker for an outcome reached with
// nothing sent — the verdicts decided before a request is built, and an inconclusive outcome
// whose platform error proves the request whose failure DECIDED it was never sent (see that
// sentinel's doc, and the ProbeNotSent predicate each platform package exposes; on a multi-leg
// probe an earlier token request may already have reached the platform and succeeded, and the
// suppressed sample is the error sample for the decisive leg). The rest are the credential resolver's
// vocabulary, plus the unwired-dispatcher defect the orchestrator raises before the timer even
// starts. ErrConnectionNotUsable is the family head for the inactive, incomplete, undecodable and
// no-account-selected cases, which are always wrapped alongside it.
var probeLocalRefusalSentinels = []error{
	domain.ErrConnectionProbeNotAttempted,
	domain.ErrConnectionProbeUnwired,
	domain.ErrConnectionLoadFailed,
	domain.ErrNotFound,
	domain.ErrConnectionNotUsable,
	domain.ErrCredentialDecryptionFailed,
	domain.ErrCredentialsAbsent,
	domain.ErrCredentialsMalformed,
	domain.ErrSystemConnectionMissing,
	domain.ErrSystemConnectionNotUsable,
}

// orgVerificationRequired names the platforms whose dispatcher MUST implement
// OrgReferenceVerifier. Membership is a claim about the PLATFORM, not about this service's
// wiring: LinkedIn's ad-account resource EXPOSES a `reference` field naming the sponsoring
// organization, so this service has a cross-check to run for it and a build that cannot run one
// is mis-wired. The other 5 platforms expose no equivalent field at all, so their absence from
// VerifyAccountOrg is the designed outcome rather than a defect — see the method's doc comment.
//
// Membership says the check must RUN, not that it must reach a verdict. `reference` is optional
// per account (it can be absent, or name a person rather than an organization), and an account
// that omits it yields the one inconclusive nil the outcome model documents. Being unable to run
// the check is a different failure from running it and having nothing to compare, and only the
// first is a defect.
var orgVerificationRequired = map[model.Provider]bool{
	model.ProviderLinkedInAds: true,
}

// VerifyAccountOrg cross-checks a project's stored connection against the platform's own
// record of the org/account pairing it is scoped to, when the platform's dispatcher supports
// it. Unlike ReadAccounts and the other optional-capability methods above, an unsupported
// platform is NOT an error here — this is meant to be called from every platform's
// connection-test path, and only LinkedIn's `reference` field gives this service a way to
// catch a manually mistyped org id against the platform's own data. The other 5 platforms
// have no such signal to check, so silently doing nothing for them is the correct, expected
// outcome, not a degraded one.
//
// That permissiveness is scoped to the platforms it is actually correct for. For a platform in
// orgVerificationRequired, a missing dispatcher — or a registered one that does not implement
// OrgReferenceVerifier — is a wiring defect in THIS service, and returning nil for it would let
// TestLinkedinAds answer OK: true with the cross-check never run: the same "broken connection
// reported healthy" outcome the check exists to prevent, and one no operator could diagnose
// from the response. ErrServiceDefect makes the caller return its typed 500 instead, wrapped
// alongside ErrOrgVerificationUnwired as the reason sentinel — per that sentinel's contract, the
// status and the reason token are separate decisions, and the response carries no detail, so the
// token is the only thing that tells an operator reading the log that nothing they own is broken.
func (o *Orchestrator) VerifyAccountOrg(ctx context.Context, projectID string, platform model.Provider) error {
	d, ok := o.dispatchers[platform]
	if !ok {
		if orgVerificationRequired[platform] {
			return fmt.Errorf("%w: %w: no %s dispatcher is registered, so the org/account cross-check this platform requires could not run", domain.ErrServiceDefect, domain.ErrOrgVerificationUnwired, platform)
		}
		return nil
	}
	verifier, ok := d.(OrgReferenceVerifier)
	if !ok {
		if orgVerificationRequired[platform] {
			return fmt.Errorf("%w: %w: the registered %s dispatcher does not implement OrgReferenceVerifier, so the org/account cross-check this platform requires could not run", domain.ErrServiceDefect, domain.ErrOrgVerificationUnwired, platform)
		}
		return nil
	}
	callCtx, cancel := context.WithTimeout(ctx, accountsCallTimeout)
	defer cancel()
	start := time.Now()
	err := verifier.VerifyAccountOrg(callCtx, projectID, platform)
	o.recordUpstream(ctx, platform, opVerifyAccountOrg, start, err)
	return err
}

// SearchCampaigns looks up marketing campaigns by name on platform.
func (o *Orchestrator) SearchCampaigns(ctx context.Context, projectID string, platform model.Provider, query string) (model.HubSpotCampaignPage, error) {
	searcher, err := o.campaignSearcherFor(platform)
	if err != nil {
		return model.HubSpotCampaignPage{}, err
	}
	callCtx, cancel := context.WithTimeout(ctx, accountsCallTimeout)
	defer cancel()
	start := time.Now()
	page, err := searcher.SearchCampaigns(callCtx, projectID, platform, query)
	o.recordUpstream(ctx, platform, opSearchCampaign, start, err)
	if err != nil {
		return model.HubSpotCampaignPage{}, err
	}
	// A (nil, nil) answer is a CONTRACT VIOLATION, refused here rather than forwarded — the same
	// check SearchEmails makes. Forwarded, the service layer would render it as an authoritative
	// empty `[]`, and empty is exactly what the caller acts on by creating a campaign in a
	// namespace shared portal-wide. A searcher that fell through a branch must not be able
	// to license a duplicate.
	if page.Campaigns == nil {
		return model.HubSpotCampaignPage{}, fmt.Errorf("campaign search for platform %s returned no result and no error", platform)
	}
	return page, nil
}

// CreateCampaign creates a marketing campaign on platform.
//
// NOT given the shared accountsCallTimeout budget by accident: it is a WRITE, and a create whose
// context expires mid-flight may still have committed upstream. The same budget is used because
// the call shape is the same, but a caller must treat a timeout here as UNCONFIRMED rather than
// failed — the campaign may exist, and retrying blindly makes a second one in a namespace shared
// portal-wide.
func (o *Orchestrator) CreateCampaign(ctx context.Context, projectID string, platform model.Provider, name string) (*model.HubSpotCampaign, error) {
	searcher, err := o.campaignSearcherFor(platform)
	if err != nil {
		return nil, err
	}
	callCtx, cancel := context.WithTimeout(ctx, accountsCallTimeout)
	defer cancel()
	start := time.Now()
	campaign, cerr := searcher.CreateCampaign(callCtx, projectID, platform, name)
	// Recorded BEFORE the error is returned, and recorded on every arm including the ambiguous
	// one: an unconfirmed create is precisely the call an operator needs the latency and failure
	// count for, because it is the one that may have spent money without saying so.
	o.recordUpstream(ctx, platform, opCreateCampaign, start, cerr)
	return campaign, cerr
}

// campaignSearcherFor resolves the dispatcher's campaign capability, or reports that the
// platform has none. Shared by both methods so the unsupported-platform answer cannot drift
// between the read and the write.
func (o *Orchestrator) campaignSearcherFor(platform model.Provider) (CampaignSearcher, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", ErrCampaignSearchUnsupported, platform)
	}
	searcher, ok := d.(CampaignSearcher)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrCampaignSearchUnsupported, platform)
	}
	return searcher, nil
}

// UploadImage hosts an image on platform and returns where it is served from.
//
// Recorded as an upstream call whenever the platform was called, the failing calls included: an
// upload the platform refuses on permissions is how a missing scope shows up, and the failure count
// is what tells an operator it is happening. A failure that never reached the platform is not
// recorded (see uploadNeverReachedPlatform).
func (o *Orchestrator) UploadImage(ctx context.Context, projectID string, platform model.Provider, upload model.ImageUpload) (*model.HostedImage, error) {
	uploader, err := o.imageUploaderFor(platform)
	if err != nil {
		return nil, err
	}
	callCtx, cancel := context.WithTimeout(ctx, imageUploadCallTimeout)
	defer cancel()
	start := time.Now()
	hosted, uerr := uploader.UploadImage(callCtx, projectID, platform, upload)
	// Not recorded when the platform was never called: an image the client refused on its own checks is the caller's
	// input, and a missing, unusable or undecryptable connection is LFX's state. Counted as upload failures, either would
	// bury the signal this operation exists for -- a portal refusing every upload, as a missing files scope does.
	if !uploadNeverReachedPlatform(uerr) {
		o.recordUpstream(ctx, platform, opUploadImage, start, uerr)
	}
	if uerr != nil {
		return nil, uerr
	}
	// (nil, nil) is a CONTRACT VIOLATION, refused here rather than forwarded: the service layer
	// would dereference it to build the response.
	if hosted == nil {
		return nil, fmt.Errorf("image upload for platform %s returned no image and no error", platform)
	}
	return hosted, nil
}

// uploadNeverReachedPlatform reports whether an image upload failed before any request reached the
// platform, so it is not counted as a platform call:
//   - the image itself was refused by the client's own checks (ErrInvalidImage);
//   - the request was stopped before it was sent, a context done before the send included
//     (ErrPlatformNeverSent);
//   - the connection could not be resolved -- absent, unusable, undecryptable, or not loadable
//     (dispatchErrIsPreCreate, the marker every connection-resolution failure carries, plus the
//     sentinels it wraps).
func uploadNeverReachedPlatform(err error) bool {
	return errors.Is(err, domain.ErrInvalidImage) ||
		errors.Is(err, domain.ErrPlatformNeverSent) ||
		dispatchErrIsPreCreate(err) ||
		errors.Is(err, domain.ErrConnectionLoadFailed) ||
		errors.Is(err, domain.ErrNotFound) ||
		errors.Is(err, domain.ErrConnectionNotUsable) ||
		errors.Is(err, domain.ErrCredentialDecryptionFailed)
}

// imageUploaderFor resolves the dispatcher's image-hosting capability, or reports that the
// platform has none.
func (o *Orchestrator) imageUploaderFor(platform model.Provider) (ImageUploader, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", ErrImageUploadUnsupported, platform)
	}
	uploader, ok := d.(ImageUploader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrImageUploadUnsupported, platform)
	}
	return uploader, nil
}

// SearchEmails returns the marketing emails reachable through the project's stored connection
// whose name or subject matches query, most-recently-updated first.
//
// Shares ReadAccounts' shape deliberately, including the (nil, nil) guard: an empty picker that
// silently means "the searcher gave up" sends an operator hunting for a permissions problem in
// their portal that does not exist.
//
// It has its OWN deadline, `emailSearchCallTimeout`, rather than ReadAccounts'
// `accountsCallTimeout`: `SearchEmails` walks cursor pages SEQUENTIALLY, so the deadline bounds
// a whole paginated walk rather than a single read. A filtered walk stops at hubspot's
// maxFilteredPages, and on the live LF portal that full walk takes 15-16s, which the old shared
// 20s ceiling failed whenever HubSpot was slow.
//
// The ceiling still protects a request path where the page cannot render until this answers,
// so it is a human's patience, not the walk's natural length. A walk that overruns it surfaces
// as a failure, not as a truncated list -- the correct direction, since a silently short picker
// is worse than an error.
func (o *Orchestrator) SearchEmails(ctx context.Context, projectID string, platform model.Provider, query string) ([]model.MarketingEmail, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", ErrEmailSearchUnsupported, platform)
	}
	searcher, ok := d.(EmailSearcher)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrEmailSearchUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, emailSearchCallTimeout)
	defer cancel()
	start := time.Now()
	emails, serr := searcher.SearchEmails(callCtx, projectID, platform, query)
	o.recordUpstream(ctx, platform, opSearchEmails, start, serr)
	if serr != nil {
		return nil, serr
	}
	if emails == nil {
		return nil, fmt.Errorf("%s email searcher returned a nil result with no error", platform)
	}
	return emails, nil
}

// SearchEmailsAnyPhrase returns the marketing emails whose name or subject contains ANY of
// phrases as whole words, most-recently-updated first -- the template picker's brand-and-event
// scope. Same deadline, metric and nil-result guard as SearchEmails; a dispatcher without the
// EmailPhraseSearcher capability is ErrEmailSearchUnsupported.
func (o *Orchestrator) SearchEmailsAnyPhrase(ctx context.Context, projectID string, platform model.Provider, phrases []string) ([]model.MarketingEmail, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", ErrEmailSearchUnsupported, platform)
	}
	searcher, ok := d.(EmailPhraseSearcher)
	if !ok {
		return nil, fmt.Errorf("%w: %s cannot search by phrase", ErrEmailSearchUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, emailSearchCallTimeout)
	defer cancel()
	start := time.Now()
	emails, serr := searcher.SearchEmailsAnyPhrase(callCtx, projectID, platform, phrases)
	o.recordUpstream(ctx, platform, opSearchEmails, start, serr)
	if serr != nil {
		return nil, serr
	}
	if emails == nil {
		return nil, fmt.Errorf("%s email phrase searcher returned a nil result with no error", platform)
	}
	return emails, nil
}

// PreflightCreate runs each selected platform's optional CreatePreflighter before the create job
// is accepted, and returns a refusal ONLY when a dispatcher reports a sentinel this service knows
// how to present to the caller (today ErrABTestUnsupportedSendType).
//
// FAIL-OPEN, enforced here rather than trusted to each dispatcher: any other error -- the
// platform unreachable, the credential unreadable, a deadline, a response that did not say --
// is logged and ignored, and the create proceeds exactly as it did before this check existed. A
// pre-check that could block a create on its own malfunction would turn an optimisation of an
// error message into an availability dependency on every create, for a condition (an A/B test
// that cannot be built) which dispatch already tolerates by design.
//
// A platform with no registered dispatcher, or whose dispatcher has no pre-check, is skipped
// silently: Start reports an unregistered platform itself, and "no pre-check" is the normal case
// for every ad platform. So is a dispatcher that answers ErrPreflightNotApplicable -- it looked
// and had nothing to check, which for HubSpot is every create that does not ask for an A/B test.
// That skip also records no upstream call, because none was made.
func (o *Orchestrator) PreflightCreate(ctx context.Context, projectID string, platforms []model.Provider, config json.RawMessage) error {
	for _, platform := range platforms {
		d, ok := o.dispatchers[platform]
		if !ok {
			continue
		}
		pre, ok := d.(CreatePreflighter)
		if !ok {
			continue
		}
		callCtx, cancel := context.WithTimeout(ctx, preflightCallTimeout)
		start := time.Now()
		perr := pre.PreflightCreate(callCtx, projectID, platform, config)
		cancel()
		if errors.Is(perr, ErrPreflightNotApplicable) {
			// Nothing left the process, so there is no upstream call to time or count. Recording
			// one would add a near-zero "ok" sample for every create that did not ask for an A/B
			// test and bury the quantiles and error rate of the lookups that really happen.
			continue
		}
		if errors.Is(perr, ErrCreateConfigInvalid) {
			// Usually refused on the config alone: nothing left the process, so — like
			// ErrPreflightNotApplicable — there is no upstream call to record. A refusal a
			// platform read produced (the Reddit community and interest lookups, #549) says so
			// with UpstreamConsulted, and is recorded as the successful read it was.
			var consulted interface{ UpstreamConsulted() bool }
			if errors.As(perr, &consulted) && consulted.UpstreamConsulted() {
				o.recordUpstream(ctx, platform, opPreflightCreate, start, nil)
			}
			return perr
		}
		// A refusal is a read that SUCCEEDED and gave an answer we act on -- the platform replied
		// and said the email sends by time zone -- so it is recorded as a successful upstream call.
		// Counting it as an error would put a caller choosing an unsupported template on the same
		// upstream-failure rate an operator alerts on for the platform being down.
		refused := errors.Is(perr, ErrABTestUnsupportedSendType)
		callErr := perr
		if refused {
			callErr = nil
		}
		o.recordUpstream(ctx, platform, opPreflightCreate, start, callErr)
		if perr == nil {
			continue
		}
		if refused {
			return perr
		}
		slog.WarnContext(ctx, "create pre-check could not be completed; continuing without it",
			"project_id", projectID, "platform", platform, "error", perr)
	}
	return nil
}

// PreflightCreateBrief runs each selected platform's optional BriefCreatePreflighter, the
// brief-dependent half of PreflightCreate. Like PreflightCreate it refuses ONLY on
// ErrCreateConfigInvalid (a synchronous 400) and logs and ignores any other error, so it is
// fail-open. These checks are local, so nothing is recorded as an upstream call.
func (o *Orchestrator) PreflightCreateBrief(ctx context.Context, projectID string, platforms []model.Provider, brief *model.CampaignBrief, config json.RawMessage) error {
	if brief == nil {
		return nil
	}
	for _, platform := range platforms {
		d, ok := o.dispatchers[platform]
		if !ok {
			continue
		}
		pre, ok := d.(BriefCreatePreflighter)
		if !ok {
			continue
		}
		perr := pre.PreflightCreateBrief(ctx, projectID, platform, brief, config)
		switch {
		case perr == nil, errors.Is(perr, ErrPreflightNotApplicable):
			continue
		case errors.Is(perr, ErrCreateConfigInvalid):
			return perr
		}
		slog.WarnContext(ctx, "brief create pre-check could not be completed; continuing without it",
			"project_id", projectID, "platform", platform, "error", perr)
	}
	return nil
}

// KeywordInsightsReader is an OPTIONAL dispatcher capability: read keyword performance and
// audience demographics for the campaigns a project OWNS, live from the platform. Type-asserted
// like MetricsReader and AccountLister, so a dispatcher without it yields a clean
// ErrKeywordInsightsUnsupported → 400.
//
// Both methods are project-scoped and confined to the project's OWN campaigns. The connection
// alone is NOT the scope: Google Ads is one customer shared across every foundation
// (docs/architecture.md, "Account Tenancy"), so a read scoped only by the connection returns
// every project's keywords, spend and demographics. scope carries the upstream campaigns the
// caller owns, and the adapter must confine its query to them.
//
// Each scope entry pairs the id with its PROVENANCE rather than being a bare id, because an id
// alone cannot be scoped safely: it is a bare numeric unique only within the customer it was
// created under, and a connection can be re-pointed between create and read. The adapter must
// REFUSE THE WHOLE READ when any entry's recorded customer disagrees with the one its client
// resolves to — not drop the mismatched entries and return the rest. Neither result carries an
// omitted count or partial-coverage flag, so a silently reduced scope is indistinguishable from
// a project that genuinely owns fewer campaigns, and a demographic distribution computed over
// half a project looks exactly like a complete one. Refusing is the same invariant ReadMetrics
// and the keyword mutation enforce, and it is what googleAdsScopeForCustomer implements.
//
// scope is never empty — the orchestrator answers an empty result WITHOUT calling the
// adapter, because an empty scope is exactly when an unscoped query would expose everyone else's
// data. An adapter must still refuse an empty slice rather than widening, so the guarantee does
// not rest on one caller. The same applies AFTER the provenance filter: if it removes every
// entry, the adapter must refuse rather than query unscoped.
//
// Both are pure reads that never mutate platform or DB state, and neither result is persisted.
type KeywordInsightsReader interface {
	// ReadKeywordPerformance returns the top keywords by impressions over window, across the
	// caller's own campaigns only. The result is capped; KeywordPerformance.Truncated reports
	// whether more exist.
	ReadKeywordPerformance(ctx context.Context, projectID string, platform model.Provider, window model.MetricsWindow, scope []model.ProjectCampaignScope) (*model.KeywordPerformance, error)
	// ReadAudienceInsights returns age, gender and device breakdowns over window for the
	// caller's own campaigns. Each dimension independently covers the same traffic, so a
	// consumer must total within a dimension, never across them.
	ReadAudienceInsights(ctx context.Context, projectID string, platform model.Provider, window model.MetricsWindow, scope []model.ProjectCampaignScope) (*model.AudienceInsights, error)
}

// MetaAudienceReader is an OPTIONAL dispatcher capability: Meta's audience breakdowns for the
// campaigns a project OWNS, live from the platform. dimensions names the breakdowns to read
// (age_gender, placement, country, region, device, hour); none means age_gender and placement.
// Type-asserted like KeywordInsightsReader, so a dispatcher without it — every platform but Meta —
// yields ErrKeywordInsightsUnsupported → 400, the same answer the Google audience read gives an
// unsupported platform.
//
// Separate from KeywordInsightsReader because its result is a different shape (a combined
// age,gender breakdown and a two-valued placement, not one value per dimension) and because
// Meta has no keyword read: folding it in would force Meta to implement a keyword method it
// cannot serve. scope carries the same contract as KeywordInsightsReader's: never empty from
// the orchestrator, and the adapter must refuse the whole read on any provenance mismatch
// rather than drop entries.
type MetaAudienceReader interface {
	ReadMetaAudienceInsights(ctx context.Context, projectID string, platform model.Provider, window model.MetricsWindow, scope []model.ProjectCampaignScope, dimensions ...string) (*model.MetaAudienceInsights, error)
}

// TwitterAudienceReader is an OPTIONAL dispatcher capability: X's age, gender and platform
// audience segmentations for the campaigns a project OWNS. Type-asserted like
// MetaAudienceReader, so a dispatcher without it — every platform but X — yields
// ErrKeywordInsightsUnsupported → 400. Separate from MetaAudienceReader because the result shape
// differs (one value per X segment, not Meta's combined breakdowns). scope carries
// KeywordInsightsReader's contract: never empty from the orchestrator, and the adapter refuses
// the whole read on any provenance mismatch rather than dropping entries.
//
// AudienceEnabled reports whether the read is switched on. The orchestrator asks it BEFORE the
// scope lookup: readScopedAudience answers an empty scope without calling the adapter, so a gate
// checked only inside ReadTwitterAudienceInsights would let a disabled read answer 200 with empty
// buckets for every project with no X campaigns, instead of the documented 400.
type TwitterAudienceReader interface {
	AudienceEnabled() error
	ReadTwitterAudienceInsights(ctx context.Context, projectID string, platform model.Provider, window model.MetricsWindow, scope []model.ProjectCampaignScope) (*model.TwitterAudienceInsights, error)
}

// RedditAudienceReader is an OPTIONAL dispatcher capability: Reddit's report breakdowns (GENDER,
// COUNTRY and COMMUNITY by default; PLACEMENT, REGION, DMA and INTEREST on request, #863, DATE,
// #878, and AD_GROUP_ID and AD_ID, #890) for the
// campaigns a project OWNS. Type-asserted like
// TwitterAudienceReader, so a dispatcher without it — every platform but Reddit — yields
// ErrKeywordInsightsUnsupported → 400. Separate from TwitterAudienceReader because the dimensions
// and result type differ. scope carries KeywordInsightsReader's contract: never empty from the
// orchestrator, and the adapter refuses the whole read on any provenance mismatch rather than
// dropping entries.
//
// AudienceEnabled is TwitterAudienceReader's gate, for its reason: asked BEFORE the scope lookup,
// so a disabled read is the documented 400 for a project with no Reddit campaigns too, not a 200
// with empty buckets. AudienceDimensionsEnabled is the second gate, on the dimensions requested
// (the extra four are off unless REDDIT_AUDIENCE_EXTRA_DIMENSIONS_ENABLED is "true", date unless
// REDDIT_AUDIENCE_DATE_DIMENSION_ENABLED is, ad_group and ad unless
// REDDIT_AUDIENCE_AD_DIMENSIONS_ENABLED is), asked at the
// same point for the same reason. dimensions are already validated (1–3 distinct known tokens, or
// nil for the default set) and are passed in request order, the order of the buckets returned.
type RedditAudienceReader interface {
	AudienceEnabled() error
	AudienceDimensionsEnabled(dimensions []string) error
	ReadRedditAudienceInsights(ctx context.Context, projectID string, platform model.Provider, window model.MetricsWindow, scope []model.ProjectCampaignScope, dimensions []string) (*model.RedditAudienceInsights, error)
}

// RedditKeywordReader is an OPTIONAL dispatcher capability: Reddit's KEYWORD report breakdown for
// the campaigns a project OWNS. RedditAudienceReader's contract for a second breakdown read —
// type-asserted, so every other platform is ErrKeywordInsightsUnsupported → 400; KeywordsEnabled
// asked BEFORE the scope lookup; scope never empty from the orchestrator, and any provenance
// mismatch refuses the whole read. Separate from KeywordInsightsReader because Reddit has no
// criterion handles, so its row shape differs.
type RedditKeywordReader interface {
	KeywordsEnabled() error
	ReadRedditKeywordPerformance(ctx context.Context, projectID string, platform model.Provider, window model.MetricsWindow, scope []model.ProjectCampaignScope) (*model.RedditKeywordPerformance, error)
}

// KeywordActioner is an OPTIONAL dispatcher capability: pause or remove keywords on an
// existing campaign. Type-asserted like StatusToggler, so a dispatcher without it yields a
// clean ErrKeywordActionsUnsupported → 400.
//
// Deliberately SEPARATE from KeywordInsightsReader. This one MUTATES what serves; that one
// reads. A platform could plausibly gain the read without the mutation, and folding them
// into one interface would make that state unrepresentable — a dispatcher would have to
// implement a spend-affecting mutation it cannot support in order to expose a read it can.
type KeywordActioner interface {
	// ApplyKeywordActions applies every action or none — the batch is atomic upstream.
	// campaign is the persisted row so the adapter can enforce that each criterion belongs
	// to this campaign's ad group and that the campaign's account still matches the
	// project's connection, both BEFORE the platform is contacted.
	ApplyKeywordActions(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, actions []model.KeywordAction) ([]model.KeywordActionOutcome, error)
}

// NegativeKeywordAdder is an OPTIONAL dispatcher capability: add campaign-level negative
// keywords to an existing campaign. Type-asserted like KeywordActioner, so a dispatcher without
// it yields a clean ErrNegativeKeywordsUnsupported → 400.
//
// Deliberately NOT a kind on KeywordAction. Every KeywordActioner would then receive it —
// including adapters that predate it and have never been taught what a negative keyword is —
// and an adapter that validates only the actions it knows would forward the rest. A separate
// interface means only a platform that implements the add can be asked to perform it.
type NegativeKeywordAdder interface {
	// AddNegativeKeywords returns exactly one outcome per requested keyword, in request
	// order, or an error when the platform answered nothing per keyword. campaign is the
	// persisted row, so the adapter can enforce provisioning and the account-identity
	// invariant BEFORE the platform is contacted. revision is Reddit's compare-and-set token
	// (the fingerprint get-keyword-targeting returned) and must be empty for every other
	// platform; each adapter validates it.
	AddNegativeKeywords(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, keywords []model.NegativeKeyword, revision string) ([]model.NegativeKeywordOutcome, error)
}

// KeywordTargetingReader is an OPTIONAL dispatcher capability (LFXV2-2665, Reddit and X): read the
// POSITIVE keyword targeting of the one ad group / line item this service created for a campaign.
// Type-asserted, so a dispatcher without it yields ErrKeywordTargetingUnsupported → 400.
//
// Separate from KeywordActioner for the reason NegativeKeywordAdder is: on these platforms a
// keyword is an entry in the targeting, not a criterion with a status, and the two shapes must
// not be routed to each other's adapters.
type KeywordTargetingReader interface {
	ReadKeywordTargeting(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.KeywordTargeting, error)
}

// AdStrengthReader is an OPTIONAL dispatcher capability (#768, Google Ads only): read the platform's
// Ad Strength rating of a campaign's ads. Type-asserted, so a dispatcher without it yields
// ErrAdStrengthUnsupported → 400. campaign is the persisted row, so the adapter can enforce
// provenance and the account-identity invariant before the platform is contacted.
type AdStrengthReader interface {
	ReadAdStrength(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.CampaignAdStrength, error)
}

// KeywordTargetingRemover is an OPTIONAL dispatcher capability (LFXV2-2665, Reddit and X): take
// keywords out of that targeting. It returns exactly one outcome per removal, in request order,
// or an error when no removal got a definite answer. revision is Reddit's compare-and-set token
// and must be empty for X; each adapter validates it.
type KeywordTargetingRemover interface {
	RemoveKeywordTargeting(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, removals []model.KeywordTargetingRemoval, revision string) ([]model.KeywordTargetingOutcome, error)
}

// KeywordTargetingAdder is an OPTIONAL dispatcher capability (#564 gap 12 X, #891 Reddit): add
// POSITIVE keywords to the targeting of the line item or keyword ad group this service created for
// a campaign — the
// counterpart of KeywordTargetingRemover. keywords is already normalized
// (twitter.NormalizeKeywordAdditions); it returns exactly one outcome per keyword, in
// order, or an error when no keyword got a definite answer. Type-asserted, so a dispatcher without
// it yields ErrKeywordTargetingUnsupported → 400.
type KeywordTargetingAdder interface {
	AddKeywordTargeting(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, keywords []string) ([]model.KeywordTargetingOutcome, error)
}

// keywordInsightsFor resolves the dispatcher's keyword-insight capability, or returns the
// "not supported" sentinel. Shared by the two read paths so both answer identically for an
// unregistered or non-capable platform.
func (o *Orchestrator) keywordInsightsFor(platform model.Provider) (KeywordInsightsReader, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrKeywordInsightsUnsupported, platform)
	}
	reader, ok := d.(KeywordInsightsReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrKeywordInsightsUnsupported, platform)
	}
	return reader, nil
}

// projectCampaignScope returns the upstream campaign ids this project owns on platform.
//
// The single place the authorization scope for the two insight reads is established. It is a
// database read scoped by project_id in SQL, not a filter applied to platform results after the
// fact: the platform read must never see another project's rows in the first place.
func (o *Orchestrator) projectCampaignScope(ctx context.Context, projectID string, platform model.Provider) ([]model.ProjectCampaignScope, error) {
	ids, err := o.campaigns.ListProjectPlatformCampaignIDs(ctx, projectID, platform)
	if err != nil {
		return nil, fmt.Errorf("resolve campaign scope for project %s on %s: %w", projectID, platform, err)
	}
	return ids, nil
}

// LinkedInCreateAccount reports the LinkedIn ad account a create for projectID resolves to (#581).
// A database read: nothing is sent to LinkedIn, so no upstream call is recorded.
func (o *Orchestrator) LinkedInCreateAccount(ctx context.Context, projectID string) (*model.LinkedInCreateAccount, error) {
	d, ok := o.dispatchers[model.ProviderLinkedInAds]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", ErrAccountsUnsupported, model.ProviderLinkedInAds)
	}
	r, ok := d.(LinkedInCreateAccountReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrAccountsUnsupported, model.ProviderLinkedInAds)
	}
	return r.CreateAccount(ctx, projectID, model.ProviderLinkedInAds)
}

// ListAdoptableCampaigns lists the adoption candidates in accountID (#581) and marks each one the
// project already records live (ListProjectPlatformCampaignIDs, scoped by project in SQL). The
// mark is advisory: the binding index, not this list, refuses a campaign another project holds.
func (o *Orchestrator) ListAdoptableCampaigns(ctx context.Context, projectID string, platform model.Provider, accountID string) ([]model.AdoptableCampaign, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", ErrAdoptionUnsupported, platform)
	}
	lister, ok := d.(AdoptableCampaignLister)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrAdoptionUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, adoptLookupTimeout)
	defer cancel()
	start := time.Now()
	rows, err := lister.ListAdoptableCampaigns(callCtx, projectID, platform, accountID)
	o.recordUpstream(ctx, platform, opLookupCampaign, start, err)
	if err != nil {
		return nil, err
	}
	recorded, err := o.projectCampaignScope(ctx, projectID, platform)
	if err != nil {
		return nil, err
	}
	have := make(map[string]struct{}, len(recorded))
	for _, r := range recorded {
		have[r.PlatformCampaignID] = struct{}{}
	}
	for i := range rows {
		_, rows[i].RecordedInProject = have[rows[i].ID]
	}
	return rows, nil
}

// ResolvePlatformCampaign maps one upstream campaign id back to this service's own campaigns.
//
// A pure lookup: no dispatcher is involved and the ad platform is never contacted, because the
// answer lives entirely in this service's own tables. That is why it does not go through
// keywordInsightsFor or any of the connection machinery the reads above need.
//
// Every match is returned. Deciding what an ambiguous or empty answer MEANS belongs to the
// caller — the service layer refuses the action rather than picking a row, and this layer must
// not make that choice for it by collapsing the slice here.
func (o *Orchestrator) ResolvePlatformCampaign(ctx context.Context, projectID string, platform model.Provider, platformCampaignID string) ([]model.LocalCampaignRef, error) {
	refs, err := o.campaigns.ResolvePlatformCampaign(ctx, projectID, platform, platformCampaignID)
	if err != nil {
		return nil, fmt.Errorf("resolve platform campaign %s for project %s on %s: %w", platformCampaignID, projectID, platform, err)
	}
	return refs, nil
}

// ReadKeywordPerformance reads keyword performance across the project's OWN campaigns.
func (o *Orchestrator) ReadKeywordPerformance(ctx context.Context, projectID string, platform model.Provider, window model.MetricsWindow) (*model.KeywordPerformance, error) {
	reader, err := o.keywordInsightsFor(platform)
	if err != nil {
		return nil, err
	}
	campaignIDs, err := o.projectCampaignScope(ctx, projectID, platform)
	if err != nil {
		return nil, err
	}
	// EMPTY SCOPE RETURNS EARLY, BEFORE ANY UPSTREAM CALL. This is the arm that decides
	// whether option A actually closes the hole: a project with no campaigns has nothing to
	// show, and passing an empty scope down would either build `campaign.id IN ()` or drop the
	// predicate, restoring the account-wide read on the shared customer — exposing every other
	// project's data to precisely the caller with no campaigns of its own.
	//
	// An empty result, NOT a 409: "you have not run any campaigns yet" is an ordinary state,
	// and reporting it as an error would make it indistinguishable from a broken connection.
	if len(campaignIDs) == 0 {
		return &model.KeywordPerformance{Window: window, Rows: []model.KeywordRow{}}, nil
	}
	callCtx, cancel := context.WithTimeout(ctx, metricsCallTimeout)
	defer cancel()
	start := time.Now()
	kp, rerr := reader.ReadKeywordPerformance(callCtx, projectID, platform, window, campaignIDs)
	o.recordUpstream(ctx, platform, opReadKeywords, start, rerr)
	if rerr != nil {
		return nil, rerr
	}
	if kp == nil {
		// (nil, nil) is a contract violation, not success — the handler dereferences the
		// result unconditionally on a nil error. Same guard ReadCampaignMetrics applies.
		return nil, fmt.Errorf("%s keyword reader returned a nil result with no error", platform)
	}
	// A successful read MUST carry a non-nil slice, for the reason ListAccounts documents:
	// the caller cannot otherwise tell "this account authoritatively has no keywords" from an
	// implementation that fell through a branch, and the two mean opposite things.
	if kp.Rows == nil {
		kp.Rows = []model.KeywordRow{}
	}
	return kp, nil
}

// ReadAudienceInsights reads demographic breakdowns across the project's OWN campaigns.
func (o *Orchestrator) ReadAudienceInsights(ctx context.Context, projectID string, platform model.Provider, window model.MetricsWindow) (*model.AudienceInsights, error) {
	reader, err := o.keywordInsightsFor(platform)
	if err != nil {
		return nil, err
	}
	// Same early return as ReadKeywordPerformance, and for the same reason — see the comment
	// there. Both endpoints need it or the exposure simply moves to the other one.
	return readScopedAudience(ctx, o, projectID, platform,
		func(callCtx context.Context, scope []model.ProjectCampaignScope) (*model.AudienceInsights, error) {
			return reader.ReadAudienceInsights(callCtx, projectID, platform, window, scope)
		},
		func() *model.AudienceInsights {
			return &model.AudienceInsights{Window: window, Buckets: []model.AudienceBucket{}}
		},
		func(ai *model.AudienceInsights) {
			if ai.Buckets == nil {
				ai.Buckets = []model.AudienceBucket{}
			}
		})
}

// GoogleAudienceDimensionsReader is an OPTIONAL dispatcher capability (#1043, Google Ads only):
// ReadAudienceInsights with the breakdowns named in dimensions, in order. Type-asserted, so a
// dispatcher without it is ErrKeywordInsightsUnsupported → 400 when dimensions are named.
type GoogleAudienceDimensionsReader interface {
	ReadGoogleAudienceInsights(ctx context.Context, projectID string, platform model.Provider, window model.MetricsWindow, scope []model.ProjectCampaignScope, dimensions []string) (*model.AudienceInsights, error)
}

// ReadGoogleAudienceInsights is ReadAudienceInsights with the breakdowns named in dimensions
// (#1043): the same readScopedAudience sequence (empty scope answers empty WITHOUT contacting
// Google), only the capability differs.
func (o *Orchestrator) ReadGoogleAudienceInsights(ctx context.Context, projectID string, platform model.Provider, window model.MetricsWindow, dimensions []string) (*model.AudienceInsights, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrKeywordInsightsUnsupported, platform)
	}
	reader, ok := d.(GoogleAudienceDimensionsReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrKeywordInsightsUnsupported, platform)
	}
	return readScopedAudience(ctx, o, projectID, platform,
		func(callCtx context.Context, scope []model.ProjectCampaignScope) (*model.AudienceInsights, error) {
			return reader.ReadGoogleAudienceInsights(callCtx, projectID, platform, window, scope, dimensions)
		},
		func() *model.AudienceInsights {
			return &model.AudienceInsights{Window: window, Buckets: []model.AudienceBucket{}}
		},
		func(ai *model.AudienceInsights) {
			if ai.Buckets == nil {
				ai.Buckets = []model.AudienceBucket{}
			}
		})
}

// ReadMetaAudienceInsights reads Meta audience breakdowns across the project's OWN campaigns.
// Same shape as ReadAudienceInsights — capability check, then readScopedAudience — only the
// capability and the result type differ.
func (o *Orchestrator) ReadMetaAudienceInsights(ctx context.Context, projectID string, platform model.Provider, window model.MetricsWindow, dimensions ...string) (*model.MetaAudienceInsights, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrKeywordInsightsUnsupported, platform)
	}
	reader, ok := d.(MetaAudienceReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrKeywordInsightsUnsupported, platform)
	}
	return readScopedAudience(ctx, o, projectID, platform,
		func(callCtx context.Context, scope []model.ProjectCampaignScope) (*model.MetaAudienceInsights, error) {
			return reader.ReadMetaAudienceInsights(callCtx, projectID, platform, window, scope, dimensions...)
		},
		func() *model.MetaAudienceInsights {
			return &model.MetaAudienceInsights{Window: window, Buckets: []model.MetaAudienceBucket{}}
		},
		func(ai *model.MetaAudienceInsights) {
			if ai.Buckets == nil {
				ai.Buckets = []model.MetaAudienceBucket{}
			}
		})
}

// ReadTwitterAudienceInsights reads X audience segmentations across the project's OWN campaigns.
// Same shape as ReadMetaAudienceInsights — capability check, then readScopedAudience (empty
// scope answers empty WITHOUT contacting X) — only the capability and result type differ.
func (o *Orchestrator) ReadTwitterAudienceInsights(ctx context.Context, projectID string, platform model.Provider, window model.MetricsWindow) (*model.TwitterAudienceInsights, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrKeywordInsightsUnsupported, platform)
	}
	reader, ok := d.(TwitterAudienceReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrKeywordInsightsUnsupported, platform)
	}
	if err := reader.AudienceEnabled(); err != nil {
		return nil, err
	}
	return readScopedAudience(ctx, o, projectID, platform,
		func(callCtx context.Context, scope []model.ProjectCampaignScope) (*model.TwitterAudienceInsights, error) {
			return reader.ReadTwitterAudienceInsights(callCtx, projectID, platform, window, scope)
		},
		func() *model.TwitterAudienceInsights {
			return &model.TwitterAudienceInsights{Window: window, Buckets: []model.TwitterAudienceBucket{}}
		},
		func(ai *model.TwitterAudienceInsights) {
			if ai.Buckets == nil {
				ai.Buckets = []model.TwitterAudienceBucket{}
			}
		})
}

// ReadRedditAudienceInsights reads Reddit audience breakdowns across the project's OWN campaigns.
// ReadTwitterAudienceInsights' shape exactly — capability check, gate, then readScopedAudience
// (empty scope answers empty WITHOUT contacting Reddit) — only the capability and result type
// differ, plus the dimension gate, asked with the enable gate before the scope lookup.
func (o *Orchestrator) ReadRedditAudienceInsights(ctx context.Context, projectID string, platform model.Provider, window model.MetricsWindow, dimensions []string) (*model.RedditAudienceInsights, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrKeywordInsightsUnsupported, platform)
	}
	reader, ok := d.(RedditAudienceReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrKeywordInsightsUnsupported, platform)
	}
	if err := reader.AudienceEnabled(); err != nil {
		return nil, err
	}
	if err := reader.AudienceDimensionsEnabled(dimensions); err != nil {
		return nil, err
	}
	return readScopedAudience(ctx, o, projectID, platform,
		func(callCtx context.Context, scope []model.ProjectCampaignScope) (*model.RedditAudienceInsights, error) {
			return reader.ReadRedditAudienceInsights(callCtx, projectID, platform, window, scope, dimensions)
		},
		func() *model.RedditAudienceInsights {
			return &model.RedditAudienceInsights{Window: window, Buckets: []model.RedditAudienceBucket{}}
		},
		func(ai *model.RedditAudienceInsights) {
			if ai.Buckets == nil {
				ai.Buckets = []model.RedditAudienceBucket{}
			}
		})
}

// ReadRedditKeywordPerformance reads Reddit keyword performance across the project's OWN campaigns:
// capability check, gate, then ReadKeywordPerformance's sequence — the scope from this service's
// rows, an EMPTY scope answered empty WITHOUT contacting Reddit, the read under metricsCallTimeout
// recorded as read_keywords, and a nil result or nil slice refused or normalised.
func (o *Orchestrator) ReadRedditKeywordPerformance(ctx context.Context, projectID string, platform model.Provider, window model.MetricsWindow) (*model.RedditKeywordPerformance, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrKeywordInsightsUnsupported, platform)
	}
	reader, ok := d.(RedditKeywordReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrKeywordInsightsUnsupported, platform)
	}
	if err := reader.KeywordsEnabled(); err != nil {
		return nil, err
	}
	scope, err := o.projectCampaignScope(ctx, projectID, platform)
	if err != nil {
		return nil, err
	}
	if len(scope) == 0 {
		return &model.RedditKeywordPerformance{Window: window, Rows: []model.RedditKeywordRow{}}, nil
	}
	callCtx, cancel := context.WithTimeout(ctx, metricsCallTimeout)
	defer cancel()
	start := time.Now()
	kp, rerr := reader.ReadRedditKeywordPerformance(callCtx, projectID, platform, window, scope)
	o.recordUpstream(ctx, platform, opReadKeywords, start, rerr)
	if rerr != nil {
		return nil, rerr
	}
	if kp == nil {
		return nil, fmt.Errorf("%s keyword reader returned a nil result with no error", platform)
	}
	if kp.Rows == nil {
		kp.Rows = []model.RedditKeywordRow{}
	}
	return kp, nil
}

// readScopedAudience is the scope-then-read sequence every audience read shares, after its
// capability check:
//
//   - the scope comes from this service's own rows (projectCampaignScope), and a lookup failure
//     fails the read rather than widening it;
//   - an EMPTY scope answers empty() WITHOUT contacting the platform — an unscoped read on a
//     shared ad account would expose every other project's audience (see
//     ReadKeywordPerformance);
//   - the call runs under metricsCallTimeout and is recorded as read_audience;
//   - (nil, nil) is a contract violation, and normalise() turns nil slices into empty ones so
//     the wire shape is [] rather than null.
func readScopedAudience[T any](ctx context.Context, o *Orchestrator, projectID string, platform model.Provider,
	read func(context.Context, []model.ProjectCampaignScope) (*T, error), empty func() *T, normalise func(*T)) (*T, error) {
	scope, err := o.projectCampaignScope(ctx, projectID, platform)
	if err != nil {
		return nil, err
	}
	if len(scope) == 0 {
		return empty(), nil
	}
	callCtx, cancel := context.WithTimeout(ctx, metricsCallTimeout)
	defer cancel()
	start := time.Now()
	out, rerr := read(callCtx, scope)
	o.recordUpstream(ctx, platform, opReadAudience, start, rerr)
	if rerr != nil {
		return nil, rerr
	}
	if out == nil {
		return nil, fmt.Errorf("%s audience reader returned a nil result with no error", platform)
	}
	normalise(out)
	return out, nil
}

// ApplyKeywordActions pauses or removes keywords on one campaign.
//
// The provisioning guard mirrors ToggleCampaignStatus's — never contact the ad platform for a
// campaign with nothing provisioned upstream — but it is applied only where no adapter will
// apply it, and the ORDER matters. The adapter validates the batch BEFORE it checks
// provisioning or resolves a connection, deliberately, "so a permanent input fault masks any
// contingent connection fault rather than the other way round" (dispatch/googleads.go). Running
// this guard ahead of the adapter inverted that: a malformed batch against an unprovisioned
// campaign answered 409 ("try later") instead of 400 ("fix your request"), so a caller retried
// forever on input only they could correct. A permanent input fault must dominate a contingent
// state fault, and the two layers must not disagree about which one wins.
//
// So the id check is DELEGATED to the adapter, which raises the same
// ErrCampaignNotProvisioned in more detail (it also requires an ad group) and raises it in the
// right order — after validating the batch. A VALID batch against an unprovisioned campaign
// therefore still answers 409 exactly as before; only the malformed-batch case changes, and it
// changes to the 400 the caller can act on.
//
// A nil campaign is still refused HERE, ahead of everything: it is not an input fault the
// caller can fix and not a state a KeywordActioner should have to defend against — every
// adapter would have to nil-check before it could validate anything at all.
//
// It uses toggleCallTimeout rather than metricsCallTimeout: this is a mutation on the same
// footing as a status change, and a mutate that times out client-side may still have been
// applied, so it gets the longer budget the other mutating path uses.
func (o *Orchestrator) ApplyKeywordActions(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, actions []model.KeywordAction) ([]model.KeywordActionOutcome, error) {
	if campaign == nil {
		return nil, ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrKeywordActionsUnsupported, platform)
	}
	actioner, ok := d.(KeywordActioner)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrKeywordActionsUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, toggleCallTimeout)
	defer cancel()
	start := time.Now()
	outcomes, aerr := actioner.ApplyKeywordActions(callCtx, projectID, platform, campaign, actions)
	o.recordUpstream(ctx, platform, opKeywordActions, start, aerr)
	if aerr != nil {
		return nil, aerr
	}
	// A short or nil outcome slice on a successful MUTATION is a contract violation with
	// teeth. The handler reports applied_count from this length and the published contract
	// promises one result per requested action — the batch is atomic upstream, so a partial
	// application is not a representable outcome. Returning N-1 outcomes as a 200 would tell
	// a caller that some subset of their keywords changed without saying which, which is the
	// exact ambiguity the all-or-nothing batch exists to remove.
	//
	// Checked on the COUNT, not merely on nil: a nil slice is just the len()==0 case of the
	// same defect, and an adapter returning one outcome for a two-action batch is the more
	// likely bug. The platform client already fails closed on a short mutate response
	// (UNCONFIRMED), so reaching here means a dispatcher dropped an outcome after the fact.
	//
	// The error is marked UNCONFIRMED rather than returned plain. Reaching here means the
	// mutate was ISSUED and the dispatcher then failed to account for it — the atomic batch may
	// well have applied upstream, and only the reporting is short. A plain error classifies as
	// a DEFINITE failure ("could not be applied"), whose ordinary remedy is a retry; for a
	// batch containing an irreversible REMOVE that is exactly the wrong instruction. Marked
	// structurally with Unconfirmed(), the service's verify-before-retry arm answers instead.
	if len(outcomes) != len(actions) {
		return nil, &unconfirmedOutcomeCountError{
			platform: string(platform),
			got:      len(outcomes),
			want:     len(actions),
		}
	}
	return outcomes, nil
}

// unconfirmedOutcomeCountError reports a dispatcher that returned a different number of keyword
// outcomes than the batch requested.
//
// It carries Unconfirmed() because of WHERE it is detected: the mutate has already been issued
// upstream by the time the count can be wrong, so the batch may be fully applied with only the
// accounting short. Detected by BEHAVIOUR (errors.As on the Unconfirmed() interface), which is
// the same detection classifyKeywordActionError and the status toggle use — no sentinel needs
// to cross the dispatch/service boundary.
type unconfirmedOutcomeCountError struct {
	platform string
	got      int
	want     int
}

func (e *unconfirmedOutcomeCountError) Error() string {
	return fmt.Sprintf("%s keyword adapter returned %d outcomes for %d requested items; the response must answer every item in request order, so it cannot be reported as success, and the mutation may already have been applied",
		e.platform, e.got, e.want)
}

// Unconfirmed marks the outcome as ambiguous-applied for the service's verify-before-retry arm.
func (e *unconfirmedOutcomeCountError) Unconfirmed() bool { return true }

// AddNegativeKeywords adds campaign-level negative keywords to one campaign.
//
// Shaped like ApplyKeywordActions for the same reasons: a nil campaign is refused here, every
// other guard — batch validation first, then provisioning — is the adapter's, in the adapter's
// order, and the call gets the mutation timeout. The outcome-count check is the same contract:
// one outcome per requested keyword, or the response cannot be zipped back onto the request.
// A short slice is UNCONFIRMED, because the add was already issued when it is detected.
func (o *Orchestrator) AddNegativeKeywords(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, keywords []model.NegativeKeyword, revision string) ([]model.NegativeKeywordOutcome, error) {
	if campaign == nil {
		return nil, ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrNegativeKeywordsUnsupported, platform)
	}
	adder, ok := d.(NegativeKeywordAdder)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrNegativeKeywordsUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, toggleCallTimeout)
	defer cancel()
	callCtx, lockWaited := domain.WithLockWaitRecorder(callCtx)
	start := time.Now()
	outcomes, aerr := adder.AddNegativeKeywords(callCtx, projectID, platform, campaign, keywords, revision)
	o.recordLockedUpstream(ctx, platform, opNegativeKeywords, start, lockWaited(), aerr)
	if aerr != nil {
		return nil, aerr
	}
	if len(outcomes) != len(keywords) {
		return nil, &unconfirmedOutcomeCountError{platform: string(platform), got: len(outcomes), want: len(keywords)}
	}
	return outcomes, nil
}

// AddKeywordTargeting adds positive keywords to a campaign's keyword targeting (#564 gap 12).
// Shaped like RemoveKeywordTargeting: a nil campaign is refused here, every other guard is the
// adapter's, the call gets the mutation timeout and the lock-aware upstream metric, and a short
// outcome slice is UNCONFIRMED because the POSTs were already issued when it is detected.
func (o *Orchestrator) AddKeywordTargeting(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, keywords []string) ([]model.KeywordTargetingOutcome, error) {
	if campaign == nil {
		return nil, ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrKeywordTargetingUnsupported, platform)
	}
	adder, ok := d.(KeywordTargetingAdder)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrKeywordTargetingUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, toggleCallTimeout)
	defer cancel()
	callCtx, lockWaited := domain.WithLockWaitRecorder(callCtx)
	start := time.Now()
	outcomes, aerr := adder.AddKeywordTargeting(callCtx, projectID, platform, campaign, keywords)
	o.recordLockedUpstream(ctx, platform, opAddKeywordTargeting, start, lockWaited(), aerr)
	if aerr != nil {
		return nil, aerr
	}
	if len(outcomes) != len(keywords) {
		return nil, &unconfirmedOutcomeCountError{platform: string(platform), got: len(outcomes), want: len(keywords)}
	}
	return outcomes, nil
}

// GoogleKeywordAdder is an OPTIONAL dispatcher capability (G28, #926, Google Ads only): add
// POSITIVE keyword criteria, each with its match type and optional CPC bid, to one ad group this
// service created for a live Search campaign. adGroupID "" means the campaign's only recorded ad
// group. It returns the ad group written to and exactly one outcome per keyword after normalization
// (googleads.ValidateKeywordAdditions), in order, or an error when no keyword got a definite
// answer. Type-asserted like KeywordTargetingAdder, whose X/Reddit string list cannot carry a match
// type.
type GoogleKeywordAdder interface {
	AddGoogleKeywords(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, adGroupID string, keywords []model.KeywordAddition) (string, []model.KeywordTargetingOutcome, error)
}

// AddGoogleKeywords routes a Google Ads positive keyword add to its dispatcher, with the
// KeywordTargetingAdder path's timeout, metrics and outcome-count check. want is the number of
// distinct keywords the service validated, which the adapter must answer one-for-one.
func (o *Orchestrator) AddGoogleKeywords(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, adGroupID string, keywords []model.KeywordAddition, want int) (string, []model.KeywordTargetingOutcome, error) {
	if campaign == nil {
		return "", nil, ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return "", nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrKeywordTargetingUnsupported, platform)
	}
	adder, ok := d.(GoogleKeywordAdder)
	if !ok {
		return "", nil, fmt.Errorf("%w: %s", domain.ErrKeywordTargetingUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, toggleCallTimeout)
	defer cancel()
	callCtx, lockWaited := domain.WithLockWaitRecorder(callCtx)
	start := time.Now()
	written, outcomes, aerr := adder.AddGoogleKeywords(callCtx, projectID, platform, campaign, adGroupID, keywords)
	o.recordLockedUpstream(ctx, platform, opAddKeywordTargeting, start, lockWaited(), aerr)
	if aerr != nil {
		return "", nil, aerr
	}
	if len(outcomes) != want {
		return "", nil, &unconfirmedOutcomeCountError{platform: string(platform), got: len(outcomes), want: want}
	}
	return written, outcomes, nil
}

// ReadKeywordTargeting reads a campaign's keyword targeting through its dispatcher's
// KeywordTargetingReader. A nil campaign is refused here, as for every keyword lever; every other
// guard is the adapter's. A read, so it gets the metrics timeout.
func (o *Orchestrator) ReadKeywordTargeting(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.KeywordTargeting, error) {
	if campaign == nil {
		return nil, ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrKeywordTargetingUnsupported, platform)
	}
	reader, ok := d.(KeywordTargetingReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrKeywordTargetingUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, metricsCallTimeout)
	defer cancel()
	start := time.Now()
	kt, rerr := reader.ReadKeywordTargeting(callCtx, projectID, platform, campaign)
	o.recordUpstream(ctx, platform, opReadKeywordTargeting, start, rerr)
	if rerr != nil {
		return nil, rerr
	}
	if kt == nil {
		return nil, fmt.Errorf("%s keyword targeting reader returned a nil result with no error", platform)
	}
	if kt.Keywords == nil {
		kt.Keywords = []model.KeywordTargetingEntry{}
	}
	return kt, nil
}

// ReadCampaignAdStrength reads a campaign's Ad Strength through its dispatcher's AdStrengthReader.
// An unprovisioned row is refused here, before any platform is contacted; every other guard is the
// adapter's. A read, so it gets the metrics timeout.
func (o *Orchestrator) ReadCampaignAdStrength(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.CampaignAdStrength, error) {
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrAdStrengthUnsupported, platform)
	}
	reader, ok := d.(AdStrengthReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrAdStrengthUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, metricsCallTimeout)
	defer cancel()
	start := time.Now()
	as, rerr := reader.ReadAdStrength(callCtx, projectID, platform, campaign)
	o.recordUpstream(ctx, platform, opReadAdStrength, start, rerr)
	if rerr != nil {
		return nil, rerr
	}
	if as == nil {
		return nil, fmt.Errorf("%s ad strength reader returned a nil result with no error", platform)
	}
	return as, nil
}

// RemoveKeywordTargeting removes keywords from a campaign's keyword targeting. Shaped like
// AddNegativeKeywords: a nil campaign is refused here, every other guard is the adapter's, the
// call gets the mutation timeout, and a short outcome slice is UNCONFIRMED because the removal
// was already issued when it is detected.
func (o *Orchestrator) RemoveKeywordTargeting(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, removals []model.KeywordTargetingRemoval, revision string) ([]model.KeywordTargetingOutcome, error) {
	if campaign == nil {
		return nil, ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrKeywordTargetingUnsupported, platform)
	}
	remover, ok := d.(KeywordTargetingRemover)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrKeywordTargetingUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, toggleCallTimeout)
	defer cancel()
	callCtx, lockWaited := domain.WithLockWaitRecorder(callCtx)
	start := time.Now()
	outcomes, rerr := remover.RemoveKeywordTargeting(callCtx, projectID, platform, campaign, removals, revision)
	o.recordLockedUpstream(ctx, platform, opRemoveKeywordTargeting, start, lockWaited(), rerr)
	if rerr != nil {
		return nil, rerr
	}
	if len(outcomes) != len(removals) {
		return nil, &unconfirmedOutcomeCountError{platform: string(platform), got: len(outcomes), want: len(removals)}
	}
	return outcomes, nil
}
