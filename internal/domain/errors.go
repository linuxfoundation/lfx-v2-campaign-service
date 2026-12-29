// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package domain holds the core domain model, port interfaces, and sentinel
// errors for the campaign service. It has no infrastructure dependencies.
package domain

import (
	"errors"
	"fmt"
)

// Sentinel errors returned by repositories and mapped to HTTP status codes at
// the service/handler boundary.
var (
	// ErrNotFound indicates the requested resource does not exist (or has been
	// soft-deleted). Maps to 404.
	ErrNotFound = errors.New("resource not found")

	// ErrConflict indicates a uniqueness violation — for connections, that the
	// project already holds a connection for this provider (singleton). Maps to
	// 409.
	ErrConflict = errors.New("resource already exists")

	// ErrStaleApproval indicates the approve→dispatch guard fired: the brief was
	// no longer approved at the expected version when the job was created (a
	// concurrent replace/archive committed in the window, or it lost approval).
	// It is distinct from ErrConflict (a uniqueness violation) because the client
	// remedy differs — refresh and re-approve, then retry — even though both map
	// to 409. Maps to 409.
	ErrStaleApproval = errors.New("brief is no longer approved at the expected version")

	// ErrAudienceBuildInFlight indicates another build for the same (brief, platform)
	// is already in progress — the 'building' row holds the lease (migration 000018).
	// Distinct from ErrConflict, which both map to 409, because the remedy is
	// different and the generic "resource already exists" is actively misleading here:
	// nothing the caller asked for exists yet, and the answer is to wait for the
	// in-flight build rather than to change the request. A build that DIED holding the
	// lease reports the same thing, which is intended — its HubSpot lists exist, so the
	// operator must reconcile the portal and fail the row rather than build again.
	// Maps to 409.
	ErrAudienceBuildInFlight = errors.New("an audience build for this brief and platform is already in progress")

	// ErrAudienceProvenanceImmutable indicates a PATCH tried to change the platform list ids on an
	// audience that already records the portal they were built in.
	//
	// The stamp names the portal the EXISTING ids were created in, and nothing in a PATCH can
	// re-derive it: the request carries ids, not a credential, so the service cannot ask HubSpot
	// which portal the new ids live in. Applying the patch would leave a row whose stamp vouches
	// for ids it never saw -- and the dispatch guard, comparing that stamp to the currently
	// resolved portal, would PASS, approving a send against list ids no lookup ever verified.
	// That is the exact state built_in_portal_id exists to make impossible, so the write is
	// refused rather than allowed to produce a row the guard cannot judge.
	//
	// Refusing is the right half of the trade against clearing the stamp. Clearing also fails
	// closed at dispatch, but it does so LATER and silently: the PATCH succeeds, and the operator
	// discovers at send time that the audience must be rebuilt. Refusing says so at the write,
	// while the caller is still holding the request that caused it. Provenance is set at build
	// time only -- a caller who needs different lists rebuilds, which re-stamps under the
	// credential that actually created them.
	//
	// Maps to 409: nothing conflicts and the request is well formed, but what it attempts is not
	// an edit of this row -- like ErrBriefIdentityImmutable below, the remedy is to produce a new
	// one, so the message has to name that remedy.
	ErrAudienceProvenanceImmutable = errors.New("a built audience's platform list ids cannot be changed once its portal is recorded; rebuild the audience instead")

	// ErrBriefIdentityImmutable indicates an update tried to change a brief's delivery_type or
	// stage. Under 000030 those two columns are part of a brief's IDENTITY -- the unique key is
	// (project_id, event_slug, delivery_type, stage) -- so changing one does not edit this brief,
	// it names a DIFFERENT one. `replaceBriefQuery` therefore omits both from its SET list.
	//
	// A distinct sentinel rather than ErrValidation because the remedy is specific and otherwise
	// non-obvious: the caller wanted another surface or another send in the series, and the way to
	// get one is to CREATE that brief, not to edit this one. Without this, the update silently
	// succeeded and returned 200 with the OLD values -- the caller was told its change landed when
	// the field had been dropped on the floor. Maps to 409.
	ErrBriefIdentityImmutable = errors.New("a brief's delivery type and stage are immutable")

	// ErrBriefIdentityPairInvalid indicates a delivery_type/stage COMBINATION that cannot exist:
	// a paid brief with an email stage, or an email brief with no stage. Each column is
	// individually valid, which is why the per-column enums admit it -- paid has no series, and an
	// email send is always some stage, so only the pair says so.
	//
	// A distinct sentinel because the remedy differs from every other 400 here: the caller sent two
	// values that are each fine and together are not, so the message has to name the PAIR. Migration
	// 000030 carries the same rule as `campaign_briefs_delivery_stage_pair_valid`, but a CHECK
	// violation reaches a caller as a 500 -- it is the backstop for writers that never pass through
	// this service, not the answer an API client should get. Maps to 400.
	ErrBriefIdentityPairInvalid = errors.New("this delivery type and stage cannot be combined")

	// ErrCreativeAssetQuotaExceeded indicates an upload refused because the brief already holds
	// model.MaxCreativeAssetsPerBrief assets, or because this upload's bytes would take it past
	// model.MaxCreativeAssetBytesPerBrief. Decided inside the insert's transaction, after the
	// brief row lock, so the count it is judged against cannot be stale.
	//
	// 409 rather than 400, and a distinct sentinel rather than ErrConflict, for the usual reason
	// in this file: the request is perfectly well formed, nothing about it conflicts with another
	// resource, and "resource already exists" is actively wrong — nothing the caller asked for
	// exists. The remedy is to delete an asset and retry, which delete-creative-asset makes
	// actionable. It surfaces with reason "creative_asset_quota_exceeded".
	//
	// A DEDUPE hit never raises it: identical bytes re-sent to the same brief resolve to the
	// existing row and store nothing, so counting that against the quota would make a plain retry
	// fail — the exact opposite of what the (brief_id, checksum) uniqueness is for.
	ErrCreativeAssetQuotaExceeded = errors.New("the brief has reached its creative-asset limit")

	// ErrCreativeAssetInUse indicates a delete refused because a live campaign on the brief could
	// still need the asset. Three independent arms: one still 'pending', whatever its snapshot
	// says; one whose stored config_snapshot names the asset id; or one whose config_snapshot is
	// NULL. The 'pending' arm leads because it needs no timing argument — a dispatch that has not
	// resolved may read any of the brief's assets, and a delete in that window would remove bytes
	// it is about to read. The NULL arm covers the narrower case the claim creates:
	// claimCampaignDispatchQuery inserts the row BEFORE the dispatcher resolves any asset, so a
	// snapshot naming it does not exist yet. That is not a hedge, but it is not sufficient on its
	// own either — the claim is not the only writer of config_snapshot.
	//
	// Maps to 409 with reason "creative_asset_in_use". Distinct from ErrConflict because the
	// remedy is specific: delete the campaign, or reconcile a claim stuck in 'pending', then
	// retry — not change the request.
	//
	// The wording is "could still need" rather than "references" on purpose: the 'pending' arm
	// refuses a campaign whose snapshot provably does NOT name the asset, because a dispatcher may
	// still be about to resolve it. A message promising a reference would be false in exactly that
	// case, and it is the one a caller is most likely to be surprised by.
	ErrCreativeAssetInUse = errors.New("a live campaign on this brief could still need the creative asset")

	// ErrCreativeAssetReferenceMissing indicates a campaign replace refused because the config
	// it would store NEWLY names a creative asset that does not exist for the campaign's
	// (project, brief) — an id present in the incoming snapshot and absent from the stored one.
	// A caller that carries an already-dangling reference through unchanged is NOT refused.
	//
	// It is the inverse of ErrCreativeAssetInUse, and the two close the same window from
	// opposite sides: the delete guard stops an asset going away while a campaign names it,
	// this stops a campaign starting to name an asset that is already gone.
	//
	// Maps to 409 with reason "creative_asset_reference_missing", not 400: the request was well
	// formed and named an id that existed when the caller read the brief. The remedy is to
	// upload the asset again or drop the reference, then retry.
	//
	// How the decision is reached — why it must run inside the replace's transaction under the
	// brief lock, and why the scope is newly introduced ids — is argued once, on
	// (*CampaignRepo).checkNewSnapshotAssetRefs in internal/infrastructure/postgres. Service
	// callers of this sentinel do not need those mechanics; do not restate them here.
	ErrCreativeAssetReferenceMissing = errors.New("the campaign configuration references a creative asset that no longer exists for this brief")

	// ErrPreconditionFailed indicates an optimistic-concurrency version
	// mismatch on a conditional update (stale If-Match). Maps to 412.
	ErrPreconditionFailed = errors.New("version precondition failed")

	// ErrWriteOutcomeUnknown marks a write whose COMMIT acknowledgement was LOST — a broken
	// connection, an I/O error, or the context ending while the answer was awaited — so
	// PostgreSQL may have committed and the caller must reconcile before acting on either answer.
	// A PgError whose SQLSTATE itself leaves the outcome open carries it too: 08007
	// transaction_resolution_unknown, 40003 statement_completion_unknown, the rest of the
	// connection-exception class 08, and 57P01/57P02 (the server shutting down around the
	// COMMIT). It is NOT every COMMIT error: any other error the server answered the COMMIT with
	// (a *pgconn.PgError such as a deferred constraint or trigger raising, or
	// pgx.ErrTxCommitRollback) is a confirmed rollback and carries no sentinel (see the postgres
	// repository's classifyCommitErr). Every error before the commit is a definite rollback and
	// never carries it either.
	ErrWriteOutcomeUnknown = errors.New("the write's commit failed, so whether it landed is unknown")

	// ErrToggleUnsupported indicates the campaign's platform has no status-toggle
	// capability wired (no dispatcher, or the dispatcher is not a StatusToggler).
	// The platform is never contacted. Maps to 400. Lives here (not in the service
	// layer) so a platform dispatcher can return it directly without importing the
	// orchestration layer, and the service still maps it to an HTTP status.
	ErrToggleUnsupported = errors.New("status toggle is not supported for this platform")

	// ErrCampaignNotProvisioned indicates a status toggle was requested on a
	// campaign that is not fully provisioned for the requested change — no upstream
	// platform campaign id yet, or (on ACTIVATE) a missing child ad group/ad so the
	// tree cannot be made servable. It is a client/state error: the platform is
	// never contacted, and a retry now would fail the same way. Maps to 409.
	ErrCampaignNotProvisioned = errors.New("campaign is not fully provisioned for this status change")

	// ErrCampaignNoLocationTargeting refuses a Google Ads Display or Demand Gen ACTIVATE whose
	// row shows no location or proximity targeting, so the campaign would serve wherever the ad
	// account allows (#812). Always wrapped ALONGSIDE ErrCampaignNotProvisioned, so every
	// handler that already classifies that one still does; the status toggle matches this one
	// first to give the geo remedy instead of the ad-group one. Maps to 409.
	ErrCampaignNoLocationTargeting = errors.New("campaign has no location targeting")

	// ErrCampaignLocationTargetingUnconfirmed narrows ErrCampaignNoLocationTargeting (and is
	// always wrapped beside it and ErrCampaignNotProvisioned) for a row whose config no longer
	// records its locations and whose recorded criteria may be exclusions only (#812, r3-f1).
	// The refusal is not proof the campaign is untargeted, so the status toggle matches this
	// one first and asks the operator to check and re-save the locations. Maps to 409.
	ErrCampaignLocationTargetingUnconfirmed = errors.New("campaign location targeting cannot be confirmed")

	// ErrMetricsUnsupported indicates the campaign's platform has no metrics-read
	// capability wired (no dispatcher, or the dispatcher is not a MetricsReader).
	// The platform is never contacted. Maps to 400. Lives here for the same reason
	// as ErrToggleUnsupported: a platform dispatcher can return it directly without
	// importing the orchestration layer.
	ErrMetricsUnsupported = errors.New("metrics reads are not supported for this platform")

	// ErrSettingsReadbackUnsupported indicates the campaign's platform has no
	// settings-readback capability wired (no dispatcher, or the dispatcher is not a
	// SettingsReader). The platform is never contacted. Maps to 400, exactly as
	// ErrMetricsUnsupported and ErrAdoptionUnsupported do for their capabilities, and it
	// lives here for the same reason: a platform dispatcher can return it directly without
	// importing the orchestration layer.
	//
	// Google Ads is the only platform that implements the capability today. That is not a
	// gap left open by accident: it is the platform whose campaigns this service reads back,
	// and the capability is added per platform as each one's readback is wired.
	ErrSettingsReadbackUnsupported = errors.New("settings readback is not supported for this platform")

	// ErrBudgetWriteUnsupported indicates the campaign's platform has no budget-write
	// capability wired (no dispatcher, or the dispatcher is not a BudgetWriter). The
	// platform is never contacted. Maps to 400, and lives here for the same reason as
	// ErrToggleUnsupported: a platform dispatcher can return it directly without
	// importing the orchestration layer.
	//
	// Google Ads, LinkedIn, Meta, Microsoft Advertising, Reddit and X implement the capability
	// today; every other platform still answers 400. Budget writing is added per platform, and each addition is a
	// separate deliberate decision about that platform's budget model — not a gap to be
	// closed mechanically. The service layer holds NO allowlist, so what a platform
	// supports is decided solely by whether its dispatcher is a BudgetWriter.
	ErrBudgetWriteUnsupported = errors.New("budget writes are not supported for this platform")

	// ErrBudgetAmountRejected indicates the requested AMOUNT was refused and the platform
	// was NOT changed: either the platform adapter's own validator refused it before the
	// mutate (LinkedIn, Meta, Reddit), or the platform itself DEFINITELY refused the mutate on the
	// amount (Microsoft: CampaignServiceInvalidDailyBudget, or a daily budget below what the
	// campaign has already spent). The platform may have been read, but it was never
	// changed. An outcome the platform did not confirm either way is never this sentinel.
	//
	// Maps to 400, NOT 503: these are permanent properties of the amount against that
	// platform's rules — LinkedIn's $10 daily / $100 lifetime minimums, Meta's
	// one-minor-unit floor in the account's currency, Microsoft's own minimum in the
	// account's currency — and no retry of the same request can succeed. The service layer validates the amount it can validate for every
	// platform (finite, > 0, <= the contract maximum, >= half a micro) but deliberately
	// holds no per-platform floor, which is exactly the set of refusals this sentinel
	// carries back. Google Ads needs it least: its adapter's floor is the one the service
	// already mirrors, so its validator is unreachable through this endpoint. Reddit's
	// bounds (reddit.BudgetMicros: the create path's maximum and a non-zero micro amount)
	// are likewise the service's own, so its mapping is defense in depth for a non-HTTP
	// caller; X's (twitter.BudgetMicros) are the same pair, since X publishes no per-currency
	// minimum for its *_local_micro budget fields.
	//
	// The adapter's own text is safe to return to the caller: it names the amount and
	// the platform's published minimum or documented reason, never upstream account
	// configuration.
	ErrBudgetAmountRejected = errors.New("the requested budget amount was rejected by the platform's rules")

	// ErrBudgetShared indicates the campaign's upstream budget is SHARED across more than
	// one campaign (Google Ads: campaign_budget.explicitly_shared is true; Microsoft
	// Advertising: the campaign is attached to a shared Budget, BudgetId set), so writing it
	// would change the spend of campaigns this request never named — including campaigns
	// this service does not own and cannot see.
	//
	// This is refused rather than written, and the platform was NOT changed when the caller
	// sees it: the adapter refuses it from its read BEFORE the mutate, or — Microsoft's
	// server-side backstop for a budget attached between that read and the write — the
	// platform DEFINITELY refused the mutate (CampaignServiceCannotUpdateSharedBudget). An
	// outcome the platform did not confirm either way is never this sentinel. Maps to 409: it is a permanent property of how that
	// budget was set up, so retrying cannot help. The remedy is a human one and belongs in
	// the ad platform — give the campaign its own budget, or accept the shared change there
	// with full sight of what else it moves.
	//
	// Campaigns this service CREATES are never in this state: the Google create path sets
	// ExplicitlyShared=false (internal/platform/googleads/campaign.go), and the Microsoft one
	// sets a campaign-level DailyBudget with no BudgetId, so each gets a dedicated budget. An ADOPTED campaign (see CampaignAdopter) carries whatever budget
	// it was already attached to, which is the case this guard exists for.
	//
	// THIS SENTINEL IS RAISED BY GOOGLE ADS AND MICROSOFT ADVERTISING ONLY, and deliberately
	// so: it has a subject only where the budget is a resource that can be attached to
	// several campaigns at once — Google's campaign_budget, Microsoft's shared Budget entity
	// (the same shape: one Budget, named by BudgetId, drawn on by several campaigns). LinkedIn's
	// budget is a pair of fields on the campaign itself, so there is nothing to share and
	// the guard has no analogue; nor does Reddit's, whose budget is the campaign's own
	// goal_value and cannot be attached to another campaign, nor X's, whose budget is the
	// campaign's own daily/total *_local_micro pair. Meta's analogue is NOT absent but is a different shape —
	// Campaign Budget Optimization, where the campaign holds one amount distributed across
	// every ad set beneath it — and that adapter refuses it with ErrBudgetUnwritable rather
	// than this sentinel, because it is a property of the ad set's addressability, not of a
	// budget shared between named campaigns. A platform adding this sentinel must mean that
	// shape — one budget entity attached to several campaigns — not merely "the budget is
	// not exclusively ours".
	ErrBudgetShared = errors.New("the campaign's budget is shared across campaigns and cannot be written through this campaign")

	// ErrBudgetUnwritable indicates the campaign's upstream budget cannot be addressed for
	// a write at all: the readback could not determine its period, or the row reports a
	// budget shape this service has no safe mapping for. Distinct from ErrBudgetShared —
	// that one is addressable and deliberately refused; this one could not be addressed.
	// Maps to 409 for the same reason: no retry improves it.
	ErrBudgetUnwritable = errors.New("the campaign's budget could not be addressed for a write")

	// ErrBidUnsupported indicates the campaign's platform has no bid-write capability wired
	// (no dispatcher, or the dispatcher is not a BidWriter). The platform is never contacted.
	// Maps to 400, and lives here for the same reason as ErrBudgetWriteUnsupported.
	//
	// Microsoft Advertising, Reddit, Meta, X and LinkedIn implement the capability today
	// (LFXV2-2665); Google Ads still answers 400. As with budgets, the service layer holds NO
	// allowlist: what a platform supports is decided solely by whether its dispatcher is a
	// BidWriter.
	ErrBidUnsupported = errors.New("bid writes are not supported for this platform")

	// ErrBidUnwritable indicates the campaign's bid cannot be written as a manual max CPC bid,
	// and the platform was NOT changed: the bid strategy is AUTOMATED (or unreported), so a
	// manual bid would be ignored or read as a request to switch strategy — which this service
	// never does; or the bid could not be addressed at all (no recorded ad group, an ad group
	// reporting another campaign, an ad group bidding in a unit other than the one requested).
	// Maps to 409: each is a property of how the campaign is set up, so no retry improves it.
	// An outcome the platform did not confirm is never this sentinel.
	ErrBidUnwritable = errors.New("the campaign's bid could not be written as a manual bid")

	// ErrBidAdoptedCampaign is the NARROWER reason a bid write was refused because the campaign
	// was ADOPTED (bound from the ad platform, not created here), so this service never set up
	// the bidding it would be writing into. An adapter returns it ALONGSIDE ErrBidUnwritable, so
	// every existing ErrBidUnwritable caller keeps matching; the bid handler checks it FIRST so
	// the 409 names adoption rather than ErrBidUnwritable's strategy/child-entity text, which
	// does not describe this case (LinkedIn bids on the campaign itself — there is no ad group,
	// ad set or line item to be missing). Nothing was sent; maps to 409.
	ErrBidAdoptedCampaign = errors.New("the campaign was adopted, so its bid is managed in the ad platform")

	// ErrBidAmountRejected indicates the requested BID was refused and the platform was NOT
	// changed: by the adapter's own bounds before the mutate, or by the platform's DEFINITE
	// refusal of the amount (Microsoft: CampaignServiceBidAmountsLessThanFloorPrice and its
	// siblings; Reddit, Meta and X: a definite refusal STRUCTURED as naming the bid field —
	// Reddit's error.fields, Meta's error_data.blame_field_specs, X's INVALID_PARAMETER
	// parameter). Maps to 400 — a permanent property of the amount against that platform's
	// rules. Like ErrBudgetAmountRejected, the adapter's own sentence is client-safe and is
	// returned to the caller.
	ErrBidAmountRejected = errors.New("the requested bid amount was rejected by the platform's rules")

	// ErrTargetingUnsupported indicates the campaign's platform has no targeting-write capability
	// wired (no dispatcher, or the dispatcher is not a TargetingWriter). The platform is never
	// contacted. Maps to 400. LinkedIn alone implements it (#666).
	ErrTargetingUnsupported = errors.New("targeting updates are not supported for this platform")

	// ErrTargetingUnwritable indicates the campaign's targeting cannot be replaced through this
	// service, and the platform was NOT changed: the campaign was adopted, its row does not record
	// the config it was created with, its stored id cannot address a request, or the platform
	// reports it terminal or does not report its account or status. Maps to 409: no retry
	// improves it. An outcome the platform did not confirm is never this sentinel.
	ErrTargetingUnwritable = errors.New("the campaign's targeting could not be replaced")

	// ErrTargetingLocationFacetUnknown narrows ErrTargetingUnwritable (and is always wrapped beside
	// it): the row's result blob records a LinkedIn location facet (#837) this service does not
	// send, so an update cannot keep the campaign's location matching. Maps to its own 409 message.
	ErrTargetingLocationFacetUnknown = errors.New("the campaign records an unknown location facet")

	// ErrTargetingRejected indicates the requested TARGETING was refused and the platform was NOT
	// changed: by the deployment gate, by the adapter's own rules before the write, or by the
	// platform's definite refusal of the write. Maps to 400. The adapter's sentence is
	// service-authored (caller values quoted through CallerValue) and is returned to the caller.
	ErrTargetingRejected = errors.New("the requested targeting was rejected")

	// ErrTargetingReadUnsupported indicates the campaign's platform has no targeting-read
	// capability wired (#851). The platform is never contacted. Maps to 400. LinkedIn alone
	// implements it.
	ErrTargetingReadUnsupported = errors.New("targeting readback is not supported for this platform")

	// ErrTargetingUnreadable indicates the platform reported the campaign's targeting in a shape
	// the targeting update cannot represent (#851). Maps to 409: no retry improves it.
	ErrTargetingUnreadable = errors.New("the campaign's targeting cannot be represented")

	// ErrScheduleUnsupported indicates the campaign's platform has no schedule-write capability
	// wired (no dispatcher, or the dispatcher is not a ScheduleWriter). The platform is never
	// contacted. Maps to 400. LinkedIn (#873), Reddit, Google Ads and
	// Meta (#979) implement it.
	ErrScheduleUnsupported = errors.New("schedule updates are not supported for this platform")

	// ErrScheduleUnwritable indicates the campaign's end date cannot be changed through this
	// service, and the campaign was NOT changed: it was adopted, does not record its ad account,
	// has ended or is archived, completed or terminal, is a daily-capped lifetime campaign, the
	// platform omits what the write needs, or its campaign group cannot be widened. Maps to 409:
	// no retry improves it. The adapter's sentence is service-authored and returned to the caller.
	ErrScheduleUnwritable = errors.New("the campaign's schedule could not be changed")

	// ErrScheduleRejected indicates the requested END DATE was refused and the platform was NOT
	// changed: by the deployment gate, by the adapter's own rules before the write (shape, past,
	// not after the start, a lifetime floor), or by the platform's definite refusal. Maps to 400.
	ErrScheduleRejected = errors.New("the requested schedule was rejected")

	// ErrMetricsWindowUnsupported indicates the requested window is one of the seven
	// closed model.MetricsWindow values but this platform's MetricsReader does not
	// support it (e.g. X Ads caps windows at 7 days and rejects last_30_days). This is
	// caller input, not an upstream failure — the platform is never contacted (X's
	// client validates before making a request) or the platform rejects synchronously.
	// Maps to 400, distinct from ErrMetricsUnsupported (platform has no MetricsReader
	// at all) — this platform IS a MetricsReader, just not for this window. A platform
	// adapter wraps its own typed "unsupported window" error with this sentinel
	// (%w) so the service layer can map it without importing every platform package.
	ErrMetricsWindowUnsupported = errors.New("this window is not supported for the campaign's platform")

	// ErrNoMetricsInWindow indicates the platform answered successfully and reported no
	// data for this campaign in this window. It is NOT an upstream failure, so the 503
	// default would be a false outage report, and it is NOT zeros, because the adapter
	// that raises it cannot tell "no activity" from "no such campaign in scope" — see
	// hubspot.ErrNoSentEmailInWindow, which reasons that out at length.
	//
	// The email channel makes this the ORDINARY case rather than an edge one: Dispatch
	// stages the cloned email as a DRAFT for a human to send, so every metrics read
	// between staging and the send lands here. Maps to 409 — the campaign's state, not
	// the platform's health, is why there is nothing to return.
	ErrNoMetricsInWindow = errors.New("the platform reported no data for this campaign in the requested window")

	// ErrCampaignAccountMismatch indicates the campaign was created under one platform
	// tenant — a Google Ads customer, a HubSpot portal — but the project's CURRENT
	// connection for that platform resolves to a different one, or records none at all.
	// Platform campaign ids are unique only WITHIN a tenant, so a tenant-scoped request
	// issued under the wrong one is not merely unauthorized — it is silently WRONG: the
	// id most often matches nothing (indistinguishable from a campaign with genuinely
	// zero activity) and, on a collision, matches somebody else's campaign. On HubSpot the
	// mismatch is caught only AFTER the token's own portal has been resolved via
	// AuthenticatedPortalID, so "the platform is never contacted" no longer holds for
	// every path to this sentinel — what is true of all of them is that the tenant-scoped
	// campaign metrics read itself is never attempted. It is a state error, not a
	// transport one — a retry now fails identically — so it maps to 409, not 503.
	//
	// "Tenant" rather than "ad account" deliberately: this sentinel reaches the email
	// channel too, where the operator has no ad account to reconnect and being told to
	// go find one is a wrong instruction, not just an imprecise word.
	ErrCampaignAccountMismatch = errors.New("the campaign belongs to a different platform account than the project's current connection")

	// ErrCampaignProvenanceUnknown indicates a campaign row records NO creating tenant at
	// all — not a mismatch, an absence. It is joined with ErrCampaignAccountMismatch (never
	// returned alone) so existing errors.Is(err, ErrCampaignAccountMismatch) callers keep
	// matching, while a handler that wants to tell the two apart can check this sentinel
	// first.
	//
	// The remedy differs from an actual mismatch: "reconnect the original account" tells
	// the operator to point the connection back at a tenant this row never named, which
	// they cannot do — there is nothing recorded to reconnect to. The only way to give this
	// row a provenance is to re-dispatch it, which is what a row written before provenance
	// tracking existed, or under a connection with no tenant id at all, needs.
	ErrCampaignProvenanceUnknown = errors.New("the campaign does not record which platform tenant it was created under")

	// ErrCampaignProvenanceMixed indicates a SET of campaigns fails provenance both ways at
	// once: some record a different creating tenant (ErrCampaignAccountMismatch) and others
	// record none (ErrCampaignProvenanceUnknown). It is joined with BOTH of those (never
	// returned alone), so every existing errors.Is check keeps matching, while a handler can
	// check it first and name both remedies — re-dispatching the unrecorded rows AND
	// reconciling the foreign ones. Naming only one would send the operator to fix half the
	// problem and hit the other half on the next read.
	ErrCampaignProvenanceMixed = errors.New("some campaigns record a different platform tenant and others record none")

	// ErrCampaignUpstreamIdentityMismatch indicates the PLATFORM's own answer contradicts the
	// identity this service recorded for a campaign, even though the recorded account and the
	// connection agree: the platform reports the campaign under a different ad account, or a
	// child entity recorded on the row (a Meta ad set, an X line item) now belongs to a
	// different campaign upstream. Reading it would report somebody else's configuration as
	// this campaign's, so it is refused.
	//
	// It is deliberately NOT ErrCampaignAccountMismatch: that sentinel's remedy is "reconnect
	// the original account", and here the connection already IS the original account, so the
	// instruction would be unactionable. The platform's record no longer matches what this
	// service created; the remedy is to re-dispatch the campaign. A state error, not a
	// transport one — a retry fails identically — so it maps to 409.
	ErrCampaignUpstreamIdentityMismatch = errors.New("the platform's record of the campaign no longer matches the identity this service recorded")

	// ErrCampaignWriteInProgress indicates another writer already holds the claim for this
	// campaign, so this request did not acquire it. Maps to 409.
	//
	// This is why the claim is a TRY and not a wait. The winning claim is held across the
	// ad-platform call — up to 45 seconds — and it holds a pooled connection for that whole
	// span. A blocking pg_advisory_lock would make every loser hold a SECOND pooled
	// connection for the same span, so a small burst against one campaign could exhaust a
	// finite pool and stall unrelated requests and the readiness probe. Failing fast keeps
	// contention costing one connection per campaign rather than one per request.
	//
	// Distinct from ErrPreconditionFailed: the caller's ETag may be perfectly current. The
	// correct client response is to retry shortly, not to refetch and rebuild the request.
	ErrCampaignWriteInProgress = errors.New("another write to this campaign is already in progress")

	// ErrEmailSearchUnsupported indicates the platform has no email-search capability
	// wired. The platform is never contacted.
	//
	// `Orchestrator.SearchEmails` returns it when the platform's dispatcher does not
	// implement the service-side `EmailSearcher` interface, and the handler maps it to 400 —
	// as with account discovery, asking a platform this service cannot search is a caller
	// error, not a transient upstream failure. Distinct from ErrAccountsUnsupported because
	// the two capabilities are independent: HubSpot searches emails and has no ad accounts
	// to enumerate, while the AccountLister providers list accounts and search no emails.
	// Described as a SET rather than enumerated, because the membership grows: it was Google
	// Ads and Meta when this was written, and LinkedIn and Microsoft joined in LFXV2-3064.
	// An enumeration here is falsified by the next provider added, with nothing failing to
	// say so — which is exactly what happened to the previous version of this comment.
	ErrEmailSearchUnsupported = errors.New("email search is not supported for this platform")
	// ErrCampaignSearchUnsupported is returned when a platform has no marketing-campaign
	// capability. SEPARATE from ErrEmailSearchUnsupported because the two capabilities are
	// independent: a platform can search emails without having campaigns, and conflating them
	// would report the wrong missing capability to the caller.
	ErrCampaignSearchUnsupported = errors.New("campaign search is not supported for this platform")
	// ErrImageUploadUnsupported is returned when a platform has no image-hosting capability.
	// SEPARATE from the search capabilities above for the same reason they are separate from each
	// other: HubSpot implements all of them, but a platform could implement any one alone.
	ErrImageUploadUnsupported = errors.New("image upload is not supported for this platform")
	// ErrInvalidImage is returned when an uploaded image cannot be used: it is empty, too large,
	// not a decodable PNG, JPEG or GIF, of a different type than the caller declared, or of an
	// implausible size. It is a defect in the REQUEST, decided before anything reaches the
	// platform, so the caller can correct it and nothing was created.
	ErrInvalidImage = errors.New("the image cannot be used")

	// ErrABTestUnsupportedSendType is returned by the create-time pre-check when a campaign asks
	// for an A/B test but its source email is set to send "based on recipients' time zones".
	// HubSpot does not allow the two together (its ab-test/create-variation endpoint answers 400
	// for such an email), and the send mode is inherited from the source email, so the request
	// as made can never produce an A/B test.
	//
	// It is raised SYNCHRONOUSLY, before the create job is accepted. Dispatch runs after a 202,
	// where every failure is deliberately collapsed to one opaque job error, so a refusal there
	// could never tell the caller WHICH setting to change. At the create seam it surfaces as a
	// 409 whose `reason` is "ab_test_unsupported_send_type", which a caller can act on.
	//
	// The message is fixed, static text: it is what reaches the caller, so it must never embed a
	// source email id, a portal id or anything HubSpot returned.
	ErrABTestUnsupportedSendType = errors.New("A/B testing is not available for emails sent based on recipients' time zones")

	// ErrCreateConfigInvalid is returned by a create-time pre-check that refused the request on
	// the config ALONE — no platform was asked. It surfaces synchronously as a 400 carrying the
	// error's message, so a dispatcher must wrap it only with fixed, caller-safe text (never
	// anything a platform returned, never a secret). The first user is the Reddit stored-asset
	// check (LFXV2-2665): imageAssetId with the feature off, or alongside imageUrl/postUrl.
	ErrCreateConfigInvalid = errors.New("invalid campaign config")

	// ErrPreflightNotApplicable is returned by a CreatePreflighter that looked at the request and
	// had nothing to check, so it made NO platform call. It is neither a refusal nor a failure:
	// the orchestrator skips the platform without logging it and without recording an upstream
	// call. Recording it would put a near-zero "ok" sample on the upstream latency histogram for
	// every create that did not ask for what the check guards, pulling every quantile toward zero
	// and diluting the error rate of the lookups that do reach the platform. A check that DID look
	// and found nothing wrong returns nil instead, and that one is recorded.
	//
	// Internal to the create pre-check: it is never mapped to a status and never reaches a caller.
	ErrPreflightNotApplicable = errors.New("create pre-check has nothing to check for this request")

	// ErrAccountsUnsupported indicates the platform has no account-listing capability
	// wired. The platform is never contacted.
	//
	// `Orchestrator.ReadAccounts` returns it when the platform's dispatcher does not
	// implement the service-side `AccountLister` interface, and the account-discovery
	// handler maps it to 400 — a request for a platform this service cannot enumerate is
	// a caller error, not a transient upstream failure.
	//
	// It lives here rather than in internal/service for the same reason as
	// ErrToggleUnsupported: a platform dispatcher must be able to return it without
	// importing the orchestration layer.
	ErrAccountsUnsupported = errors.New("account discovery is not supported for this platform")

	// ErrTargetingLookupUnsupported indicates the platform has no create-form lookup capability
	// wired (geo target suggestions, user lists, conversion actions). Maps to 400, like
	// ErrAccountsUnsupported: the platform is never contacted.
	ErrTargetingLookupUnsupported = errors.New("targeting lookup is not supported for this platform")

	// ErrMetaTargetingSearchInvalid indicates a Meta targeting taxonomy search (#550) the dispatcher
	// refused before any request: a type it does not serve, or an unusable query. Maps to 400. The
	// service layer refuses both first; this guards a caller that bypasses it.
	ErrMetaTargetingSearchInvalid = errors.New("meta targeting search is not valid")

	// ErrTargetingQueryInvalid indicates a targeting taxonomy search (#585) the dispatcher
	// refused before any request: a facet it does not serve, or an unusable query. Maps to 400.
	// The service layer refuses both first; this guards a caller that bypasses it.
	ErrTargetingQueryInvalid = errors.New("targeting search is not valid")

	// ErrAccountMetricsUnsupported indicates the platform has no account-scoped monitor
	// capability wired (the AccountMetricsReader interface). The platform is never contacted.
	//
	// `Orchestrator.ReadAccountCampaignMetrics` returns it when the platform's dispatcher
	// does not implement AccountMetricsReader, and the monitor handlers map it to 400 — a
	// request for a platform this service cannot read account-wide metrics for is a caller
	// error, not a transient upstream failure. Distinct from ErrAccountsUnsupported because
	// the two capabilities are independent (a platform can enumerate accounts without this
	// service having ported its monitor rule engine, and vice versa is possible in principle
	// even if it does not occur among the four platforms this was added for).
	ErrAccountMetricsUnsupported = errors.New("account campaign metrics are not supported for this platform")

	// ErrAccountReportBudgetTooShort indicates a report-backed account monitor declined to
	// submit a report because the time left in the read's call budget cannot fit the
	// submission's paced writes. Nothing was created on the platform. Not a failure of the read:
	// the orchestrator logs it as a skipped submission and the next read submits with a fresh
	// budget. Returned (wrapped) by AccountReportReader.SubmitAccountReport; X's stats-job
	// submission is the producer, since its job creates are paced at one per second.
	ErrAccountReportBudgetTooShort = errors.New("account report submission skipped: not enough call budget left for its paced writes")

	// ErrAccountTooManyActiveCampaigns indicates a report-backed account monitor refused to
	// submit a report because the account has more campaigns active in the window than one
	// report can cover. Nothing was created on the platform. Unlike
	// ErrAccountReportBudgetTooShort it is PERMANENT for as long as the account stays that busy —
	// retrying cannot help, and a report covering only some campaigns would read the rest as
	// having served nothing — so Orchestrator.ReadReportedAccountCampaigns fails the read with it
	// and the monitor handlers map it to 409 with reason "account_too_many_active_campaigns".
	// Producer: the X monitor, whose limit is 200 active campaigns (ten stats jobs of 20).
	//
	// The message is fixed, client-safe text: it reaches the HTTP body.
	ErrAccountTooManyActiveCampaigns = errors.New("the account has more campaigns active in the window than the account monitor can report on")

	// ErrAccountTimezoneUnsupported indicates a report-backed account monitor refused to submit a
	// report because the account's calendar days cannot be queried exactly: its timezone puts
	// local midnight off a whole UTC hour (a fractional-hour offset such as Asia/Kolkata's
	// +05:30), and the platform accepts whole-hour bounds only. Querying a shifted window while
	// reporting the account's own days would misattribute delivery, so the read fails closed
	// instead. The refusal comes before any stats request or job creation; reads (the account's
	// timezone, its campaigns and line items) may already have happened. PERMANENT for as long
	// as the account's timezone keeps a fractional-hour offset (all year in most such zones;
	// only part of the year in one with a half-hour DST shift, e.g. Australia/Lord_Howe);
	// surfaced by Orchestrator.ReadReportedAccountCampaigns and mapped to 409 with reason
	// "account_timezone_unsupported". Producers: the X monitor, and the X audience read (before
	// any stats job), whose shared-ConflictError 409 carries this same text
	// (classifyInsightsErrorFor).
	//
	// The message is fixed, client-safe text: it reaches the HTTP body.
	ErrAccountTimezoneUnsupported = errors.New("the account's timezone does not start its days on a whole UTC hour, which the platform's report window requires")

	// ErrKeywordInsightsUnsupported indicates the platform has no keyword/audience-insight
	// capability wired. The platform is never contacted.
	//
	// Returned when a provider's dispatcher does not implement the service-side
	// `KeywordInsightsReader` interface, and mapped to 400 — Google Ads is the only platform
	// that models keywords as addressable criteria today, so asking any other provider for
	// them is a caller error rather than a transient upstream failure.
	//
	// It lives here, not in internal/service, for the same reason as ErrAccountsUnsupported:
	// a platform dispatcher must be able to return it without importing the orchestration
	// layer.
	ErrKeywordInsightsUnsupported = errors.New("keyword and audience insights are not supported for this platform")

	// ErrKeywordReportScopeTooLarge indicates a report-backed keyword read refused because the
	// project owns more campaigns on the platform than one report can be scoped to (Microsoft's
	// AccountThroughAdGroupReportScope holds up to 300; Reddit's live keyword read covers at most
	// reddit.MaxReportCampaigns, one report per campaign against its reporting quota). Refused
	// before any upstream call, and PERMANENT while the project stays that large: widening the
	// scope to the account would read other projects' keywords, and serving a subset would present
	// part of the project as all of it. The message is fixed, client-safe text: it reaches the
	// HTTP body.
	ErrKeywordReportScopeTooLarge = errors.New("this project has more campaigns on the platform than one keyword report can be scoped to")

	// ErrKeywordReportScopeInvalid indicates a report-backed keyword read refused because a
	// campaign in the project's scope has a stored platform id that is not a valid id for the
	// platform. Refused before any upstream call, and PERMANENT until the row is corrected —
	// sending it would be refused by the platform on every read, and dropping it would present
	// the rest of the project as all of it. The message is fixed, client-safe text.
	ErrKeywordReportScopeInvalid = errors.New("a campaign in this project has a stored platform id the keyword report cannot be scoped to")

	// ErrAudienceScopeTooLarge indicates a project-scoped audience read refused because the
	// project owns more campaigns on the platform than one audience request can be scoped to.
	// The ceiling is per platform: Meta's is meta.MaxAudienceCampaigns (a local bound on the
	// Insights campaign-id filter in the request URL); X's is twitter.MaxAudienceCampaigns (a local
	// bound on the stats jobs one request creates and awaits); Microsoft's is
	// microsoft.MaxKeywordReportCampaigns (300, the documented Campaigns ceiling of the
	// AccountThroughAdGroupReportScope its age/gender report shares with the keyword report),
	// counted over DISTINCT campaign ids; Reddit's is reddit.MaxReportCampaigns (a local bound
	// on the per-campaign reports one read issues; the requests themselves are bounded by the ad account's
	// reporting budget, reddit/report_budget.go). Refused before any upstream call and PERMANENT while the
	// project stays that large, for ErrKeywordReportScopeTooLarge's reasons. The message is fixed,
	// client-safe text: it reaches the HTTP body.
	ErrAudienceScopeTooLarge = errors.New("this project has more campaigns on the platform than one audience read can be scoped to")

	// ErrAudienceScopeInvalid indicates a project-scoped audience read (Meta, Microsoft, Reddit or X)
	// refused because a campaign in the project's scope has a stored platform id that is not a
	// valid campaign id for that platform. Refused before any upstream call, PERMANENT until the
	// row is corrected, for ErrKeywordReportScopeInvalid's reasons. The message is fixed,
	// client-safe text.
	ErrAudienceScopeInvalid = errors.New("a campaign in this project has a stored platform id the audience read cannot be scoped to")

	// ErrKeywordActionsUnsupported indicates the platform cannot pause or remove keywords.
	// The platform is never contacted.
	//
	// Deliberately DISTINCT from ErrKeywordInsightsUnsupported even though only Google Ads
	// implements either today. One is a read and the other MUTATES what serves, so a
	// platform could gain the read without the mutation; collapsing them would make that
	// state unrepresentable and would report "cannot read keywords" for a platform that
	// reads them fine but must not be asked to change them.
	ErrKeywordActionsUnsupported = errors.New("keyword actions are not supported for this platform")

	// ErrKeywordActionInvalid indicates a keyword-action batch was rejected BEFORE the
	// platform was contacted: a malformed id, an unsupported action, an empty or over-long
	// batch, or the same criterion addressed twice.
	//
	// It is a permanent input fault mapped to 400. It exists as its own sentinel so the
	// service layer can distinguish "this batch can never succeed" from an upstream refusal,
	// which is the difference between telling a caller to fix their request and telling them
	// to retry it.
	ErrKeywordActionInvalid = errors.New("the keyword action batch is not valid")

	// ErrNegativeKeywordsUnsupported indicates the platform has no negative-keyword add wired
	// for a live campaign. The platform is never contacted; mapped to 400.
	//
	// A SEPARATE capability and sentinel from ErrKeywordActionsUnsupported, deliberately:
	// adding a negative keyword is not a kind of keyword action, and folding it into that
	// enum would route it to every adapter that implements keyword actions — including ones
	// that have never been taught what a negative keyword is.
	ErrNegativeKeywordsUnsupported = errors.New("negative keywords are not supported for this platform")

	// ErrNegativeKeywordInvalid indicates a negative-keyword batch was rejected BEFORE the
	// platform was contacted: empty or over-long, a text the platform's limits refuse, an
	// unsupported match type, or the same keyword twice. A permanent input fault → 400.
	ErrNegativeKeywordInvalid = errors.New("the negative keyword batch is not valid")

	// ErrNegativeKeywordLimit indicates a negative-keyword add that the platform's own cap on the
	// target would refuse given what it already holds (LFXV2-2665: Reddit's 2,000 excluded
	// keywords per ad group). Decided from a READ before any write, so nothing was changed; a
	// state fault, not a malformed request, so mapped to 409.
	ErrNegativeKeywordLimit = errors.New("the negative keywords would exceed the platform's limit")

	// ErrKeywordTargetingUnsupported indicates the platform has no keyword-TARGETING read or
	// removal wired (LFXV2-2665: Reddit and X only), or that the capability is switched off for
	// this deployment. The platform is never contacted; mapped to 400.
	//
	// Separate from ErrKeywordActionsUnsupported: a Reddit or X keyword is an entry in an ad
	// group's or line item's targeting, not a criterion that can be paused, so the two
	// capabilities are disjoint by platform and must not answer for each other.
	ErrKeywordTargetingUnsupported = errors.New("keyword targeting is not supported for this platform")

	// ErrAdStrengthUnsupported indicates the campaign's platform has no Ad Strength read (#768:
	// Google Ads only). The platform is never contacted; mapped to 400.
	ErrAdStrengthUnsupported = errors.New("ad strength is not supported for this platform")

	// ErrCreativePerformanceUnsupported indicates the campaign's platform has no per-creative
	// performance read (#917: LinkedIn only). The platform is never contacted; mapped to 400.
	ErrCreativePerformanceUnsupported = errors.New("creative performance is not supported for this platform")

	// ErrSearchTermsUnsupported indicates the campaign's platform has no search terms read (#935:
	// Google Ads only). The platform is never contacted; mapped to 400.
	ErrSearchTermsUnsupported = errors.New("search terms are not supported for this platform")

	// ErrBidStrategyUnsupported indicates the campaign's platform has no bid strategy lever (G27,
	// #954: Google Ads only). The platform is never contacted; mapped to 400.
	ErrBidStrategyUnsupported = errors.New("bid strategy changes are not supported for this platform")

	// ErrBidStrategyRejected indicates a requested bid strategy change was refused and the
	// platform was NOT changed: by the deployment gate, by the create path's strategy and target
	// rules for the campaign's channel, or by the platform's definite refusal. Mapped to 400.
	ErrBidStrategyRejected = errors.New("the requested bid strategy was rejected")

	// ErrBidStrategyUnwritable indicates the campaign's bid strategy cannot be changed through
	// this service and was NOT changed: it was adopted, is removed, is on a portfolio strategy,
	// or Google did not report what the change needs. Mapped to 409.
	ErrBidStrategyUnwritable = errors.New("the campaign's bid strategy could not be changed")

	// ErrGoogleAdStatusUnsupported indicates a per-ad status change or ad list (C17, #1021) on a
	// campaign whose platform has no such lever. Decided before any connection work; mapped to 400.
	ErrGoogleAdStatusUnsupported = errors.New("ad status changes are supported for Google Ads campaigns only")

	// ErrGoogleAdInvalid indicates an ad group or ad id that cannot name a Google Ads resource.
	// Refused before any connection work; mapped to 400 (#1021).
	ErrGoogleAdInvalid = errors.New("not a valid google ads ad group or ad id")

	// ErrGoogleAdNotInCampaign indicates Google does not report the ad under the campaign (or under
	// the named ad group). Decided by a read BEFORE any write, so nothing was changed; mapped to 409.
	ErrGoogleAdNotInCampaign = errors.New("google ads does not report the ad under this campaign")

	// ErrGoogleAdUnwritable indicates the ad, its ad group or its campaign is REMOVED, the campaign
	// has no ads (Performance Max), or Google did not report what the change needs. Nothing was
	// changed; mapped to 409 (#1021).
	ErrGoogleAdUnwritable = errors.New("the ad's status cannot be changed")

	// ErrGoogleAdNotCreatedHere refuses a per-ad change on a campaign this service did not create
	// (adopted, or no recorded budget): its ads are changed in Google Ads. Mapped to 409 (#1021).
	ErrGoogleAdNotCreatedHere = errors.New("the campaign was not created by this service; its ads are changed in Google Ads")

	// ErrGoogleHeldAdActive refuses a Google Ads campaign ACTIVATE when an ad the row holds as
	// deliberately paused is ENABLED on Google: activating the campaign would let it serve, so
	// nothing is written; mapped to 409 (#1021).
	ErrGoogleHeldAdActive = errors.New("a deliberately paused ad of the campaign is ENABLED on Google Ads")

	// ErrGoogleAllAdsHeld refuses a Google Ads campaign ACTIVATE whose every recorded ad is held as
	// deliberately paused: it would be enabled with nothing to serve. Nothing is written; 409.
	ErrGoogleAllAdsHeld = errors.New("every ad of the campaign is deliberately paused")

	// ErrGoogleHeldAdsLeaveNoKeywords refuses a Google Ads Search campaign ACTIVATE whose only ad
	// groups with keywords have every ad held as deliberately paused: the ads left to enable sit in
	// groups with no keyword, so the campaign would be enabled with nothing able to serve. Decided
	// by reads before any write; 409.
	ErrGoogleHeldAdsLeaveNoKeywords = errors.New("the deliberately paused ads leave no ad group with both an ad and a keyword")

	// ErrGoogleHeldAdGroupActive refuses a Google Ads campaign ACTIVATE when an ad group the row
	// holds as deliberately paused (toggle-google-ad-group-status, #1111) is ENABLED on Google:
	// activating the campaign would let it serve, so nothing is written; mapped to 409.
	ErrGoogleHeldAdGroupActive = errors.New("a deliberately paused ad group of the campaign is ENABLED on Google Ads")

	// ErrGoogleAllAdGroupsHeld refuses a Google Ads campaign ACTIVATE whose every recorded ad group
	// is held as deliberately paused: it would be enabled with nothing to serve. Nothing is
	// written; 409 (#1111).
	ErrGoogleAllAdGroupsHeld = errors.New("every ad group of the campaign is deliberately paused")

	// ErrGoogleAdGroupNotServable refuses an ad group RESUME (toggle-google-ad-group-status, #1111)
	// that the campaign resume's activation gates would refuse: the campaign is not provisioned,
	// a Search group holds no ENABLED keyword, or a Display or Demand Gen campaign has no location
	// targeting. Decided before any write, so nothing was changed; mapped to 409.
	ErrGoogleAdGroupNotServable = errors.New("the ad group cannot be resumed: it could not serve safely")

	// ErrGoogleLocationsUnsupported indicates the campaign's platform has no location read or
	// change (C18, #1060: Google Ads only). The platform is never contacted; mapped to 400.
	ErrGoogleLocationsUnsupported = errors.New("location changes are supported for Google Ads campaigns only")

	// ErrGoogleLocationsRejected indicates a requested location change was refused and the
	// campaign was NOT changed: by the deployment gate, by the create path's geo rules, because it
	// would leave the campaign with no location, or by Google's definite refusal. Mapped to 400.
	ErrGoogleLocationsRejected = errors.New("the requested locations were rejected")

	// ErrGoogleLocationsUnwritable indicates the campaign's locations cannot be changed through
	// this service and were NOT changed: it was adopted, is removed, is Demand Gen (locations on
	// the ad group), is a channel the create path does not make, or Google did not report what
	// the change needs. Mapped to 409.
	ErrGoogleLocationsUnwritable = errors.New("the campaign's locations could not be changed")

	// ErrGoogleAdSchedulesUnsupported indicates the campaign's platform has no ad schedule read or
	// change (C18, #1079: Google Ads only). The platform is never contacted; mapped to 400.
	ErrGoogleAdSchedulesUnsupported = errors.New("ad schedule changes are supported for Google Ads campaigns only")

	// ErrGoogleAdSchedulesRejected indicates a requested ad schedule change was refused and the
	// campaign was NOT changed: by the deployment gate, by the create path's ad schedule rules, or
	// by Google's definite refusal. Mapped to 400.
	ErrGoogleAdSchedulesRejected = errors.New("the requested ad schedule was rejected")

	// ErrGoogleAdSchedulesUnwritable indicates the campaign's ad schedule cannot be changed through
	// this service and was NOT changed: it was adopted, is removed, is a channel the create path
	// does not make, holds an interval that is not ENABLED, or Google did not report what the
	// change needs. Mapped to 409.
	ErrGoogleAdSchedulesUnwritable = errors.New("the campaign's ad schedule could not be changed")

	// ErrGoogleAdTextUnsupported indicates the campaign's platform has no ad text read or change
	// (C17 step 2, #1101: Google Ads only). The platform is never contacted; mapped to 400.
	ErrGoogleAdTextUnsupported = errors.New("ad text changes are supported for Google Ads campaigns only")

	// ErrGoogleAdTextRejected indicates a requested ad text change was refused and the ad was NOT
	// changed: by the deployment gate, by the create path's text rules, or by Google's definite
	// refusal. Mapped to 400.
	ErrGoogleAdTextRejected = errors.New("the requested ad text was rejected")

	// ErrGoogleAdTextUnwritable indicates the ad's text cannot be changed through this service and
	// was NOT changed: the campaign was adopted or is removed, the ad is not in this campaign, is
	// removed, or is a type this service does not edit, or Google did not report what the change
	// needs. Mapped to 409.
	ErrGoogleAdTextUnwritable = errors.New("the ad's text could not be changed")

	// ErrGoogleAdGroupAddRejected indicates an ad group add (C17 step 3, #1116) was refused and
	// nothing was created: by the deployment gate, by the create path's rules for the group, its
	// keywords and its ads, or by Google's definite refusal of the ad group. Mapped to 400.
	ErrGoogleAdGroupAddRejected = errors.New("the requested ad group was rejected")

	// ErrGoogleAdGroupAddUnwritable indicates an ad group cannot be added to this campaign through
	// this service, and nothing was created: the campaign was adopted or is not a Search campaign
	// (a REMOVED one is ErrPlatformCampaignAbsent, 404), already has an ad group of that name or
	// the service's limit of ad groups, or its ads do not name one final URL to copy. Mapped to 409.
	ErrGoogleAdGroupAddUnwritable = errors.New("an ad group could not be added to the campaign")

	// ErrGoogleAssetsUnsupported indicates the campaign's platform has no sitelink, callout or
	// snippet read or change (C19, #1069: Google Ads only). The platform is never contacted; 400.
	ErrGoogleAssetsUnsupported = errors.New("asset changes are supported for Google Ads campaigns only")

	// ErrGoogleAssetsRejected indicates a requested sitelink, callout or snippet change was
	// refused and the campaign was NOT changed: by the deployment gate, by the create path's
	// asset rules, or by Google's definite refusal. Mapped to 400.
	ErrGoogleAssetsRejected = errors.New("the requested assets were rejected")

	// ErrGoogleAssetsUnwritable indicates the campaign's sitelinks, callouts and snippets cannot
	// be changed through this service and were NOT changed: it was adopted, is removed, is a
	// channel that takes none of them, holds a paused link of a type being changed, or Google did
	// not report what the change needs. Mapped to 409.
	ErrGoogleAssetsUnwritable = errors.New("the campaign's assets could not be changed")

	// ErrGoogleSearchThemesUnsupported indicates the campaign's platform has no search theme read
	// or change (C20, #1076: Google Ads only). The platform is never contacted; mapped to 400.
	ErrGoogleSearchThemesUnsupported = errors.New("search themes are supported for Google Ads campaigns only")

	// ErrGoogleSearchThemesRejected indicates a requested search theme change was refused and the
	// asset group was NOT changed: by the deployment gate, by the create path's theme rules, or by
	// Google's definite refusal. Mapped to 400.
	ErrGoogleSearchThemesRejected = errors.New("the requested search themes were rejected")

	// ErrGoogleSearchThemesUnwritable indicates the asset group's search themes cannot be changed
	// through this service and were NOT changed: the campaign was adopted, is removed, is not
	// Performance Max, or Google did not report what the change needs. Mapped to 409.
	ErrGoogleSearchThemesUnwritable = errors.New("the asset group's search themes could not be changed")

	// ErrGoogleAssetGroupAbsent indicates the named asset group is not a live (not REMOVED) asset
	// group of the campaign on Google. Nothing was changed; mapped to 404.
	ErrGoogleAssetGroupAbsent = errors.New("google holds no live asset group with this id in the campaign")

	// ErrConversionsByActionUnsupported indicates the campaign's platform has no conversions by
	// conversion action read (#952: Google Ads only). The platform is never contacted; mapped to 400.
	ErrConversionsByActionUnsupported = errors.New("conversions by action are not supported for this platform")

	// ErrAudienceDimensionInvalid indicates a Google audience read named a dimension the read does
	// not serve, or named one twice (#1043). Google is never contacted; mapped to 400.
	ErrAudienceDimensionInvalid = errors.New("audience dimension is not supported")

	// ErrResultsByChannelUnsupported indicates the results by channel read (#1026) does not serve
	// this campaign: another platform (never contacted), or a Google Ads campaign that Google
	// holds as a type other than Performance Max or Demand Gen. Mapped to 400.
	ErrResultsByChannelUnsupported = errors.New("results by channel are not supported for this campaign")

	// ErrAssetResultsUnsupported indicates the results per asset read (#1034) does not serve this
	// campaign: another platform (never contacted), or a Google Ads campaign Google holds as a type
	// other than Search, Demand Gen or Performance Max. Mapped to 400.
	ErrAssetResultsUnsupported = errors.New("results per asset are not supported for this campaign")

	// ErrAssetResultsDisplay marks the unsupported case of a Display campaign (#1034): Google does
	// not report responsive display ads per asset. Always joined with ErrAssetResultsUnsupported.
	ErrAssetResultsDisplay = errors.New("results per asset are not reported by Google for responsive display ads")

	// ErrPlacementsUnsupported indicates the placements read (#1028) does not serve this
	// campaign: another platform (never contacted), or a Google Ads campaign that Google holds as
	// a type other than Display, Demand Gen or Performance Max. Mapped to 400.
	ErrPlacementsUnsupported = errors.New("placements are not supported for this campaign")

	// ErrRecommendationsUnsupported indicates the recommendations read (#1098) does not serve this
	// campaign: another platform, never contacted. Mapped to 400.
	ErrRecommendationsUnsupported = errors.New("recommendations are not supported for this campaign")

	// ErrGoogleRecommendationRejected indicates an apply or dismiss of a Google recommendation
	// (#1098) was refused and nothing was changed: by the deployment gate, by the type allowlist,
	// by the keyword add's rules, or by Google's definite refusal. Mapped to 400.
	ErrGoogleRecommendationRejected = errors.New("the recommendation change was rejected")

	// ErrGoogleRecommendationUnwritable indicates the recommendation cannot be acted on through
	// this service and nothing was changed: the campaign was adopted or is removed, the
	// recommendation is already dismissed, names an ad group this service did not create, or its
	// keyword is already in the ad group. Mapped to 409.
	ErrGoogleRecommendationUnwritable = errors.New("the recommendation cannot be changed here")

	// ErrGoogleRecommendationGone indicates Google holds no recommendation with that resource
	// name for the campaign (applied, dismissed elsewhere and expired, or never this campaign's).
	// Mapped to 404.
	ErrGoogleRecommendationGone = errors.New("google holds no such recommendation")

	// ErrGoogleNegativesUnsupported indicates the Google negative keyword edits (G29, #955) do not
	// serve this campaign: another platform, or GOOGLE_ADS_NEGATIVE_KEYWORD_REMOVE_ENABLED is not
	// "true" for a write. Google is never contacted; mapped to 400.
	ErrGoogleNegativesUnsupported = errors.New("google negative keyword edits are not supported or not enabled for this campaign")

	// ErrGoogleNegativesInvalid indicates a Google negative keyword edit (G29, #955) was refused
	// before anything was written: a malformed request, a criterion or shared list that is not this
	// campaign's, or a shared list the account does not hold as an ENABLED negative keyword list.
	// Mapped to 400.
	ErrGoogleNegativesInvalid = errors.New("the google negative keyword edit is not valid")

	// ErrGoogleSharedNegativeListLimit indicates an attach would leave the campaign with more than
	// 20 shared negative keyword lists (G29, #955). Nothing was written; mapped to 409.
	ErrGoogleSharedNegativeListLimit = errors.New("the campaign would hold more than 20 shared negative keyword lists")

	// ErrConversionPerformanceUnsupported indicates the campaign's platform has no per-conversion-rule
	// read (#938: LinkedIn only). The platform is never contacted; mapped to 400.
	ErrConversionPerformanceUnsupported = errors.New("conversion performance is not supported for this platform")

	// ErrDailyPerformanceUnsupported indicates the campaign's platform has no per-day read (LinkedIn
	// #984 and Meta #1009 have one). The platform is never contacted; mapped to 400.
	ErrDailyPerformanceUnsupported = errors.New("daily performance is not supported for this platform")

	// ErrKeywordTargetingInvalid indicates a keyword-targeting removal was refused as a permanent
	// input fault: empty or over-long, an item naming the wrong field for the platform, the same
	// keyword twice, a keyword the current targeting does not contain, or a missing or misplaced
	// revision. Mapped to 400. Some of these are decided only after a READ of the targeting, so
	// the platform may have been contacted, but nothing was changed.
	ErrKeywordTargetingInvalid = errors.New("the keyword targeting removal is not valid")

	// ErrKeywordTargetingUnaddressable indicates the campaign's keyword targeting cannot be
	// addressed safely: the row records no ad group / line item, the platform no longer holds it,
	// it reports a different campaign or none, or its targeting is not a legible keyword list.
	// A state fault the caller cannot fix by retrying; mapped to 409 with nothing changed.
	ErrKeywordTargetingUnaddressable = errors.New("the campaign's keyword targeting cannot be addressed")

	// ErrCampaignSeveralAdGroups indicates a write that addresses ONE ad group, refused because the
	// campaign records several (a Reddit create that split subreddits and keywords, #804): writing
	// one would leave the others on the old value. Always joined with the write's own refusal
	// sentinel, which sets the status; the service checks it first to say why. Mapped to 409.
	ErrCampaignSeveralAdGroups = errors.New("the campaign has several ad groups and this change addresses one")

	// ErrNoKeywordAdGroup indicates a positive keyword add (#891, Reddit) refused because the
	// campaign has no KEYWORD ad group: its one ad group targets subreddits and no keyword, so an
	// add would turn it into a keyword ad group, which no create makes. Always joined with
	// ErrKeywordTargetingUnaddressable, which sets the status; the service checks it first to say
	// why. Mapped to 409 with nothing changed.
	ErrNoKeywordAdGroup = errors.New("the campaign has no keyword ad group")

	// ErrKeywordAddNotSearch indicates a Google Ads positive keyword add (G28, #926) refused
	// because the campaign is not a Search campaign: only Search ad groups serve on keywords this
	// way. Decided from a READ before any write, so nothing was changed. Mapped to 409.
	ErrKeywordAddNotSearch = errors.New("keywords can be added to a Google Ads Search campaign only")

	// ErrKeywordAddBidNotManualCPC indicates a Google Ads keyword add (G28) carrying a CPC bid on
	// a campaign whose bidding strategy is not Manual CPC: Google would store the bid and never
	// use it (the create path refuses the same, #869). Nothing was changed. Mapped to 409.
	ErrKeywordAddBidNotManualCPC = errors.New("a keyword CPC bid applies under Manual CPC bidding only")

	// ErrKeywordAddAdGroupNotOwned indicates a Google Ads keyword add (G28) naming an ad group
	// this service did not record creating for the campaign. Refused before Google is contacted;
	// mapped to 400.
	ErrKeywordAddAdGroupNotOwned = errors.New("the ad group is not one this service created for the campaign")

	// ErrKeywordTargetingChanged indicates a Reddit removal whose revision no longer matches the
	// ad group's targeting: someone changed it since the caller read it. Nothing was written;
	// mapped to 409 — read the targeting again and decide afresh.
	ErrKeywordTargetingChanged = errors.New("the keyword targeting changed since it was read")

	// ErrKeywordTargetingWouldEmpty indicates a removal that would leave the ad group / line item
	// with no keyword at all. That stops it being keyword-targeted and WIDENS delivery to its
	// other targeting, which this reduce-only surface never does. Mapped to 409, nothing changed.
	ErrKeywordTargetingWouldEmpty = errors.New("the removal would leave no keyword targeted")

	// ErrKeywordTargetingLimit indicates a positive or negative keyword add (#564 gap 12, X) that would leave
	// the line item holding more targeting criteria than this service puts on one line item
	// (twitter.MaxCreateTargetingCriteria, the create-time cap), counting the criteria it already
	// holds — or a Reddit positive add (#891) that would leave the ad group's `keywords` over
	// Reddit's reddit.MaxKeywords elements. Decided from a READ before any write, so nothing was changed; a state fault, not a
	// malformed request, so mapped to 409.
	ErrKeywordTargetingLimit = errors.New("the keyword additions would exceed the line item's targeting criteria cap")

	// ErrMetaAdSetsUnsupported indicates the campaign's platform has no ad-set read or ad-set
	// status toggle wired (LFXV2-2665: Meta only — the ad set is Meta's unit). The platform is
	// never contacted; mapped to 400.
	ErrMetaAdSetsUnsupported = errors.New("ad-set operations are not supported for this platform")

	// ErrMetaLeadsUnsupported indicates a lead read (#1210) for a platform without one. Mapped to 400.
	ErrMetaLeadsUnsupported = errors.New("leads can be read for Meta campaigns only")

	// ErrMetaAdSetInvalid indicates an ad set id that cannot name a Meta ad set (not a canonical
	// numeric id). Refused before any connection work; mapped to 400.
	ErrMetaAdSetInvalid = errors.New("not a valid meta ad set id")

	// ErrMetaAdSetNotInCampaign indicates the named ad set is not provably one of THIS campaign's
	// ad sets under the project's connected ad account: Meta reports it under another campaign,
	// or under another ad account. Decided by a read BEFORE any write, so nothing was changed;
	// mapped to 409.
	ErrMetaAdSetNotInCampaign = errors.New("the ad set does not belong to this campaign under the connected ad account")

	// ErrMetaAdSetUnwritable indicates the ad set is in a state a pause/resume cannot address
	// (Meta reports it DELETED or ARCHIVED). Nothing was changed; mapped to 409.
	ErrMetaAdSetUnwritable = errors.New("the ad set's status cannot be changed")

	// ErrMetaSeveralAdSets indicates an edit that must say which ad set it is for (#1163), or a bid edit,
	// on a campaign created with several (#1161). Nothing was changed; mapped to 409.
	ErrMetaSeveralAdSets = errors.New("the campaign has several ad sets")

	// ErrMetaBudgetOnCampaign indicates a budget edit that names an ad set of a campaign created with its
	// budget on the campaign (#1205). Nothing was changed; mapped to 409.
	ErrMetaBudgetOnCampaign = errors.New("the budget is on the campaign, not on its ad sets")

	// ErrMetaAdSetNotRecorded indicates an ACTIVATE or an edit (#1163) of an ad set other than the one this service
	// created for the campaign (the row's recorded ad set): this service never verified that ad
	// set's targeting, so it will not switch its delivery on. Pausing any of the campaign's ad
	// sets stays allowed. Decided before any write; mapped to 409.
	ErrMetaAdSetNotRecorded = errors.New("only the ad set this service created for the campaign can be activated here")

	// ErrMetaHeldAdSetActive refuses a Meta campaign ACTIVATE whose recorded ad set the row holds
	// as deliberately paused while Meta reports that ad set ACTIVE (its pause was never applied, or
	// it was re-activated elsewhere). Activating the campaign then would let the "deliberately
	// paused" ad set serve, so nothing is written; mapped to 409. The operator pauses the ad set,
	// or clears the record by resuming it, through toggle-meta-ad-set-status first.
	ErrMetaHeldAdSetActive = errors.New("the campaign's deliberately paused ad set is ACTIVE on Meta")

	// ErrMetaAdInvalid indicates an ad id that cannot name a Meta ad (not a canonical numeric id).
	// Refused before any connection work; mapped to 400 (#550, gap 14).
	ErrMetaAdInvalid = errors.New("not a valid meta ad id")

	// ErrMetaAdPreviewFormatInvalid indicates an ad preview format outside
	// model.MetaAdPreviewFormats. Refused before any connection work; mapped to 400 (#1132).
	ErrMetaAdPreviewFormatInvalid = errors.New("not a supported meta ad preview format")

	// ErrMetaAdNotInAdSet indicates the named ad is not provably an ad of the named ad set of THIS
	// campaign under the project's connected ad account. Decided by a read BEFORE any write, so
	// nothing was changed; mapped to 409.
	ErrMetaAdNotInAdSet = errors.New("the ad does not belong to this ad set of this campaign under the connected ad account")

	// ErrMetaAdUnwritable indicates the ad is in a state a pause/resume cannot address (Meta reports
	// it DELETED or ARCHIVED). Nothing was changed; mapped to 409.
	ErrMetaAdUnwritable = errors.New("the ad's status cannot be changed")

	// ErrMetaAdNotRecorded indicates an ACTIVATE of an ad under an ad set other than the one this
	// service created for the campaign: the campaign cascade never activates such an ad, so neither
	// does the per-ad lever. Pausing any of the campaign's ads stays allowed. Decided before any
	// write; mapped to 409.
	ErrMetaAdNotRecorded = errors.New("only an ad of the ad set this service created for the campaign can be activated here")

	// ErrMetaHeldAdActive refuses a Meta campaign ACTIVATE when an ad the row holds as deliberately
	// paused is ACTIVE on Meta (its pause was never applied, or it was re-activated elsewhere):
	// activating the campaign would let it serve, so nothing is written; mapped to 409. The operator
	// pauses the ad, or clears the record by resuming it, through toggle-meta-ad-status first.
	ErrMetaHeldAdActive = errors.New("a deliberately paused ad of the campaign is ACTIVE on Meta")

	// The automated rules of a Meta campaign (#1209): a platform without them, a malformed rule id, a rule
	// not limited to the campaign, one that does more than pause, a name in use, and too many rules.
	ErrMetaRulesUnsupported = errors.New("automated rules are supported for Meta campaigns only")
	ErrMetaRuleInvalid      = errors.New("the meta rule id is not valid")
	ErrMetaRuleNotOwned     = errors.New("the meta rule is not limited to this campaign")
	ErrMetaRuleDeleted      = errors.New("the meta rule is already deleted")
	ErrMetaRuleNotPausing   = errors.New("the meta rule does more than pause")
	ErrMetaRuleNameTaken    = errors.New("the campaign already has a meta rule with this name")
	ErrMetaRuleLimit        = errors.New("the campaign already has as many meta rules as this service adds")

	// ErrMetaAdAddUnsupported indicates add-meta-ad (#1105) on a platform whose dispatcher cannot add
	// an ad. Mapped to 400.
	ErrMetaAdAddUnsupported = errors.New("adding an ad is supported for Meta campaigns only")

	// ErrMetaAdAddInvalid indicates a new ad refused because of the REQUEST (its copy, image or video)
	// or the brief's event name or registration URL, before anything was sent. Mapped to 400.
	ErrMetaAdAddInvalid = errors.New("the new meta ad is not valid")

	// ErrMetaAdAddUnfit indicates a campaign that cannot take a new ad here, whatever the request: it
	// was adopted, it is a carousel, its recorded settings cannot be used, or Meta reports it, or its
	// ad set, deleted, archived or not as recorded. Decided before anything was sent; mapped to 409.
	ErrMetaAdAddUnfit = errors.New("the meta campaign cannot take a new ad here")

	// ErrMetaAdAddNoTime indicates an add refused before its first write because too little of the
	// request's deadline was left for it. Mapped to 503.
	ErrMetaAdAddNoTime = errors.New("too little of the request's time was left to add the ad; nothing was created")

	// ErrMetaAdAddBusy indicates an add refused before anything was sent because the memory this
	// service shares between dispatches had no room for the new ad's image or video. Mapped to 503.
	ErrMetaAdAddBusy = errors.New("no memory was available for the new ad's image or video; nothing was created")

	// ErrRedditEntityStatusUnsupported indicates a per-entity Reddit status change (cs#900) on a
	// campaign whose platform has no such lever. Decided before any connection work; mapped to 400.
	ErrRedditEntityStatusUnsupported = errors.New("ad group and ad status changes are supported for Reddit campaigns only")

	// ErrRedditEntityInvalid indicates an ad group or ad id that cannot name a Reddit entity.
	// Refused before any connection work; mapped to 400 (cs#900).
	ErrRedditEntityInvalid = errors.New("not a valid reddit ad group or ad id")

	// ErrRedditEntityNotRecorded indicates an ad group or ad this service did not record for the
	// campaign at create: the per-entity levers address only those, the same ones the campaign
	// toggle cascades over. Decided before any request; mapped to 409 (cs#900).
	ErrRedditEntityNotRecorded = errors.New("the ad group or ad is not one this service created for the campaign")

	// ErrRedditEntityNotInCampaign indicates Reddit reports the ad group or ad under another
	// campaign (or an ad under another ad group) than the row records. Decided by a read BEFORE any
	// write, so nothing was changed; mapped to 409 (cs#900).
	ErrRedditEntityNotInCampaign = errors.New("reddit does not report the ad group or ad under this campaign")

	// ErrRedditEntityUnwritable indicates the ad group or ad is ARCHIVED or DELETED on Reddit, so a
	// pause/resume cannot address it. Nothing was changed; mapped to 409 (cs#900).
	ErrRedditEntityUnwritable = errors.New("the ad group's or ad's status cannot be changed")

	// ErrRedditEntityStatusChanged refuses a per-entity Reddit status change whose caller sent
	// expected_status (#910) when Reddit reports another configured_status: the entity changed
	// after the caller's read, so a call meant only to set or clear the deliberate-pause record
	// would become a real write. Decided by the pre-write read, before the record or Reddit is
	// written; mapped to 409.
	ErrRedditEntityStatusChanged = errors.New("reddit reports another configured_status than the caller expected")

	// ErrRedditAdCreativeUnsupported indicates a creative change of one ad (cs#945) on a campaign
	// whose platform has no such lever. Decided before any connection work; mapped to 400.
	ErrRedditAdCreativeUnsupported = errors.New("ad creative changes are supported for Reddit campaigns only")

	// ErrRedditAdCreativeInvalid indicates a new ad creative (cs#945) this service refuses: its
	// headline, call to action, image or click URL breaks the create path's rules, or it names a
	// stored image asset that cannot be used. Decided before any write; the wrapped
	// domain.PreflightRefusal carries the operator-safe reason. Mapped to 400.
	ErrRedditAdCreativeInvalid = errors.New("the new reddit ad creative is not valid")

	// ErrRedditHeldAdGroupActive refuses a Reddit campaign ACTIVATE when an ad group the row holds as
	// deliberately paused is ACTIVE on Reddit: activating the campaign would let it serve, so nothing
	// is written; mapped to 409 (cs#900). The operator pauses the ad group, or clears the record by
	// resuming it, through toggle-reddit-ad-group-status first.
	ErrRedditHeldAdGroupActive = errors.New("a deliberately paused ad group of the campaign is ACTIVE on Reddit")

	// ErrRedditHeldAdActive is ErrRedditHeldAdGroupActive for an ad held through
	// toggle-reddit-ad-status (cs#900).
	ErrRedditHeldAdActive = errors.New("a deliberately paused ad of the campaign is ACTIVE on Reddit")

	// ErrLinkedInCreativeStatusUnsupported indicates a per-creative status change (cs#982) on a
	// campaign whose platform has no such lever. Decided before any connection work; mapped to 400.
	ErrLinkedInCreativeStatusUnsupported = errors.New("creative status changes are supported for LinkedIn campaigns only")

	// ErrLinkedInCreativeInvalid indicates a creative id that cannot name a LinkedIn creative.
	// Refused before any connection work; mapped to 400 (cs#982).
	ErrLinkedInCreativeInvalid = errors.New("not a valid linkedin creative id")

	// ErrLinkedInCreativeNotInCampaign indicates LinkedIn reports the creative under another
	// campaign than the row's. Decided by a read BEFORE any write, so nothing was changed; mapped to
	// 409 (cs#982).
	ErrLinkedInCreativeNotInCampaign = errors.New("linkedin does not report the creative under this campaign")

	// ErrLinkedInCreativeUnwritable indicates the creative is archived, cancelled, pending deletion
	// or removed on LinkedIn, so a pause/resume cannot address it. Nothing was changed; mapped to
	// 409 (cs#982).
	ErrLinkedInCreativeUnwritable = errors.New("the creative's status cannot be changed")

	// ErrLinkedInCreativeInReview indicates LinkedIn refused to pause a creative it is still
	// reviewing (its documented 400). Nothing was changed; mapped to 409 (cs#982).
	ErrLinkedInCreativeInReview = errors.New("the creative is in review on LinkedIn and cannot be paused")

	// ErrLinkedInCreativeAdopted refuses a per-creative change on an ADOPTED LinkedIn campaign: the
	// campaign toggle never addresses its creatives, so they are changed in Campaign Manager.
	// Decided before any request; mapped to 409 (cs#982).
	ErrLinkedInCreativeAdopted = errors.New("the campaign was adopted; its creatives are changed in LinkedIn Campaign Manager")

	// ErrLinkedInCreativeAddUnsupported indicates add-linkedin-creative (cs#1035) on a platform
	// whose dispatcher cannot add a creative.
	ErrLinkedInCreativeAddUnsupported = errors.New("adding a creative is supported for LinkedIn campaigns only")

	// ErrLinkedInCreativeAddInvalid indicates a new creative refused because of the REQUEST (its copy,
	// its image or video, its call to action) before anything was sent.
	ErrLinkedInCreativeAddInvalid = errors.New("the new linkedin creative is not valid")

	// ErrLinkedInCreativeAddUnfit indicates a campaign that cannot take a new creative here,
	// whatever the request: its format is one this lever does not build (text ad, carousel,
	// document, boost), LinkedIn reports one that does not match the row, or it has ended. Decided
	// before anything was sent.
	ErrLinkedInCreativeAddUnfit = errors.New("the linkedin campaign cannot take a new creative here")

	// ErrLinkedInCreativeAddNoTime indicates an add whose media took so long to process that too
	// little of the request's deadline was left to write; nothing was created. Mapped to 503.
	ErrLinkedInCreativeAddNoTime = errors.New("the new creative's media took too long to process; nothing was created")

	// ErrLinkedInArchiveUnsupported indicates archive-linkedin-campaign (cs#1040) on a platform
	// whose dispatcher cannot archive.
	ErrLinkedInArchiveUnsupported = errors.New("archiving is supported for LinkedIn campaigns only")

	// ErrLinkedInArchiveActive refuses archiving a campaign LinkedIn reports ACTIVE: it is paused
	// first. Decided by a read before any write; mapped to 409.
	ErrLinkedInArchiveActive = errors.New("the linkedin campaign is active; pause it before archiving it")

	// ErrLinkedInArchiveUnwritable refuses a campaign that cannot be archived here: adopted,
	// terminal on LinkedIn, or reporting no status. Decided before any write; mapped to 409.
	ErrLinkedInArchiveUnwritable = errors.New("the linkedin campaign cannot be archived here")

	// ErrLinkedInArchiveRefused marks LinkedIn's definite refusal of the ARCHIVED write; nothing
	// changed. Mapped to 409.
	ErrLinkedInArchiveRefused = errors.New("linkedin refused to archive the campaign")

	// ErrLinkedInArchivedActivate refuses a campaign resume (toggle-campaign-status ACTIVE) on a
	// LinkedIn campaign this service archived or may have archived (cs#1040) when LinkedIn reports it
	// ARCHIVED or reports no status: setting it ACTIVE would un-archive it and restart paid delivery
	// unannounced. Decided by a read before any write; mapped to 409.
	ErrLinkedInArchivedActivate = errors.New("the linkedin campaign is archived; resuming it would un-archive it")

	// ErrLinkedInHeldCreativeActive refuses a LinkedIn campaign ACTIVATE when a creative the row
	// holds as deliberately paused is ACTIVE on LinkedIn: activating the campaign would let it
	// serve, so nothing is written; mapped to 409 (cs#982). The operator pauses the creative, or
	// clears the record by resuming it, through toggle-linkedin-creative-status first.
	ErrLinkedInHeldCreativeActive = errors.New("a deliberately paused creative of the campaign is ACTIVE on LinkedIn")

	// ErrLinkedInAllCreativesHeld refuses a LinkedIn campaign ACTIVATE whose every creative is held
	// as deliberately paused: it would be active with nothing to serve. Nothing is written; mapped
	// to 409 (cs#982).
	ErrLinkedInAllCreativesHeld = errors.New("every creative of the campaign is deliberately paused")

	// ErrStoredPlatformIDInvalid indicates the campaign row's stored platform campaign id is not a
	// valid id for its platform, so nothing under it can be addressed. Decided locally — the
	// platform is never contacted; mapped to 409.
	ErrStoredPlatformIDInvalid = errors.New("the campaign's stored platform id is not valid for its platform")

	// ErrConnectionAbsent rides ALONGSIDE ErrNotFound on the one error that means "this project has
	// no connection for the provider, and no system fallback covered it" (dispatch's
	// noOwnConnection), so a caller can answer that case precisely instead of matching every
	// ErrNotFound a dispatcher might wrap.
	ErrConnectionAbsent = errors.New("no connection is configured for this project and provider")

	// ErrKeyUnavailable indicates this service could not obtain the JWT signing keys
	// (Heimdall's JWKS) needed to check a bearer token. It is NOT a verdict on the token:
	// nothing was learned about it, because it was never checked.
	//
	// It lives here rather than in internal/infrastructure/auth for the same reason
	// ErrConnectionNotUsable does — the service layer classifies without importing the
	// package that produced the failure. auth.Verifier wraps it (%w).
	//
	// Maps to 503, not the 400 every token-side refusal gets. A JWKS outage is reachable
	// on a cold cache and at every 5-minute TTL expiry, and answering it with "invalid
	// bearer token" tells a caller holding a perfectly good credential that theirs is
	// bad — and 400 tells them not to retry a condition that clears on its own.
	ErrKeyUnavailable = errors.New("the token signing keys could not be retrieved")

	// ErrConnectionNotUsable indicates the project's stored connection cannot be used as
	// it stands: it is not active, its credential blob is incomplete or undecodable, or a
	// stored config value is malformed. The ad platform is never contacted.
	//
	// It exists to keep these OUT of the retryable bucket. Without it, the discovery
	// handler's default arm answers 503 for a connection that is missing a refresh token
	// or carries a dashed `login_customer_id` — telling the caller to retry a request that
	// cannot succeed until someone edits the connection, and burying the one thing that
	// would let them fix it. A 503 is a promise that waiting might help; none of these
	// improve with time.
	//
	// Distinct from ErrNotFound (no connection at all — 404) and from an upstream failure
	// (the platform was reached and did not answer — 503). Platform adapters wrap their
	// own typed setup errors with this sentinel (%w), the same arrangement as
	// ErrMetricsWindowUnsupported, so the service layer classifies without importing every
	// platform package.
	ErrConnectionNotUsable = errors.New("the stored connection is not usable as configured")

	// ErrPlatformRejected marks a failure the PLATFORM decided on the merits: it answered, it
	// refused, and nothing was created. It is the counterpart of an unconfirmed outcome — a
	// caller may safely report "nothing happened" rather than sending an operator to verify.
	//
	// Tagged by the dispatcher, which is the layer that talks to the platform, so the service
	// can classify without importing a platform client to inspect its private error types.
	ErrPlatformRejected = errors.New("the platform rejected the request")

	// ErrPlatformNeverSent marks a failure that PROVES the request never left this process: a DNS
	// or dial failure before anything was written, or a context already cancelled at the call.
	//
	// It does NOT join ErrPlatformRejected, deliberately. Both mean nothing was created, but they
	// are mutually exclusive events: a rejection is HubSpot answering on the merits, and this is
	// HubSpot never seeing the request at all. Reporting both made errors.Is(err, Rejected) true
	// for a dial failure and put `definite_rejection=true` in the create's telemetry for it.
	//
	// A caller that wants "nothing was created" must therefore check BOTH sentinels — which is
	// the honest shape, since the remedies differ: a rejection is about the request (fix the
	// name), while this is about the network or a shutdown, and telling someone to "check the
	// name" for a dial failure sends them to change the one thing that was never at fault.
	ErrPlatformNeverSent = errors.New("the request never reached the platform")

	// ErrPlatformPermission narrows ErrPlatformRejected to a refusal on AUTHORISATION (401/403).
	// Separate because the remedy differs: a rejected name can be fixed by choosing another, a
	// permission failure cannot be fixed by retrying anything.
	ErrPlatformPermission = errors.New("the platform refused the request on permissions")

	// ErrSystemConnectionNotUsable marks a defect in the LF-owned SYSTEM connection rather
	// than in the project's own. It is wrapped alongside ErrConnectionNotUsable, not
	// instead of it, so nothing that merely asks "was this refused before the platform?"
	// has to learn about it.
	//
	// The two need separating because the remedy has a different owner. A project whose
	// own connection is broken is told to edit it — correct, and it can. A project with NO
	// connection falls back to the system scope, which no request can address
	// (rejectSystemScope) and no project can edit, so the same 400 sends the caller to fix
	// something that is neither theirs nor reachable, while the operator who could fix it
	// hears nothing. This is the operator's page, so it is a 5xx and an ERROR log.
	ErrSystemConnectionNotUsable = errors.New("the LF system connection is not usable as configured")

	// ErrSystemConnectionMissing marks the LF-owned SYSTEM connection being ABSENT for a
	// provider while forced-system mode is on — an operator-owned configuration fault, not a
	// project one.
	//
	// It exists because the underlying failure is a plain domain.ErrNotFound, and every
	// consumer that classifies a credential error checks ErrNotFound FIRST (it is the
	// "this project has no connection" case, which is genuinely the common one). Without a
	// distinct marker, a deployment that turned the flag on WITHOUT installing the system row
	// answers every affected caller "no connection configured for this project — connect it",
	// which is unfollowable advice: the project's own connection is exactly what forced mode
	// ignores, so connecting one changes nothing, and the operator who has to install the LF
	// row is never told. ErrSystemConnectionOrigin does mark these errors, but it is consulted
	// only INSIDE arms the ErrNotFound arm has already won, so it never gets the chance.
	//
	// Wrapped ALONGSIDE ErrNotFound rather than instead of it, so callers that only ask
	// "was anything found?" are unaffected; the classification arms are what must order this
	// one first. Distinct from ErrSystemConnectionNotUsable, which is a system row that EXISTS
	// and is defective — a different repair (fix the row, versus install one).
	ErrSystemConnectionMissing = errors.New("the LF system connection is not installed for this provider")

	// ErrSystemConnectionOrigin records WHICH ROW the credentials came from, independently
	// of how the failure is classified. ErrSystemConnectionNotUsable answers a different
	// question — who has to fix it — and the two do not coincide: a blob that fails
	// authenticated decryption is not a usability defect and gets neither marker, yet it
	// is still the system row that failed. The operator log for that arm asks whether one
	// row or every connection is broken, so naming the CALLER's project there sends whoever
	// is paged to inspect a row that project does not have.
	ErrSystemConnectionOrigin = errors.New("credentials came from the LF system connection")

	// ErrCredentialsMalformed indicates the stored credential blob is structurally
	// invalid — the Encryptor could not even ATTEMPT to authenticate it (for the
	// AES-GCM implementation: shorter than a nonce PLUS the authentication tag, since
	// Seal appends a tag of Overhead() bytes to every message including an empty one,
	// so anything below that minimum is provably truncated and no key could open it).
	// Getting this boundary wrong is not cosmetic: a blob between those two lengths
	// falls through to Open, fails authentication, and is then classified as the
	// deployment-key condition below — one truncated row would send someone to look at
	// the application key. That is proven bad ROW data: the
	// row must be re-saved before this connection can work again, and nothing about
	// the deployment is wrong. The credential-resolution path wraps it with
	// ErrConnectionNotUsable, so it reaches the caller as a 400.
	ErrCredentialsMalformed = errors.New("the stored credential blob is malformed")

	// ErrCredentialDecryptionFailed indicates a well-formed blob that failed
	// authenticated decryption. It is deliberately NOT ErrConnectionNotUsable: a GCM
	// authentication failure means a wrong or ROTATED APPLICATION KEY, or tampered or
	// corrupted data (internal/infrastructure/crypto/aesgcm.go states both).
	//
	// GCM CANNOT TELL THOSE TWO APART, and the blast radius differs: a wrong deployment
	// key fails every project's connection in the same instant, while one tampered or
	// corrupted row fails exactly that row. The tag check returns the same failure
	// either way, so this sentinel means "authentication failed, blast radius not yet
	// determined" — never "the deployment is broken". A responder's FIRST question is
	// which of the two it is, and the cheap discriminator is the count: one project
	// failing is a row, every project failing at once is the key.
	//
	// It still maps to 500 rather than 400 because the ambiguity is asymmetric, not
	// because the deployment case is the likely one. Answering 400 would tell an
	// operator to go fix a connection that may be entirely fine and would suppress the
	// only signal that surfaces a key rotation gone wrong; answering 500 for a single
	// tampered row over-escalates one project. Over-escalating is the recoverable
	// direction.
	//
	// It is also the DEFAULT for an unrecognised decrypt failure. An Encryptor that
	// proves nothing about the row must not be read as proving the row is at fault:
	// mistaking an outage for user error is the expensive direction of this call.
	ErrCredentialDecryptionFailed = errors.New("stored credentials could not be decrypted")

	// The sentinels below name WHICH stored-connection defect made a connection
	// unusable. Each is wrapped ALONGSIDE ErrConnectionNotUsable at the point the defect
	// is detected, so the HTTP status is decided by that one sentinel while the reason
	// stays machine-readable.
	//
	// They exist for the log line, and the log line is the reason they must be sentinels
	// rather than message text. The status they accompany is not fixed — discovery answers
	// 400 and the synchronous campaign handlers answer 409 — so what an operator needs from
	// these is WHICH defect was rejected, independent of how it was reported. The errors
	// themselves cannot be logged: one of them is produced by
	// decoding the DECRYPTED credential blob, and an error derived from plaintext must
	// never reach centralized logs. `errors.Is` over a fixed vocabulary carries the
	// diagnosis with no payload attached to carry secrets in.

	// ErrConnectionInactive — the connection row exists and its credentials may be fine,
	// but its status is not "active". Nothing was validated beyond that.
	ErrConnectionInactive = errors.New("the stored connection is not active")

	// ErrCredentialsExpired — the connection decrypted and decoded cleanly, but the
	// stored access token has expired and could not be renewed: either no refresh
	// token is stored (LinkedIn issues programmatic refresh tokens only to approved
	// Marketing Developer Platform partners, so a connection may legitimately have
	// none) or the refresh token is itself expired/revoked.
	//
	// It is distinct from ErrCredentialsIncomplete: nothing is MISSING from the row —
	// what was saved was valid and simply aged out. The remedy differs accordingly.
	// An incomplete connection is fixed by filling a field; an expired one can only be
	// fixed by the member re-authorizing through the OAuth flow, so telling an operator
	// to "complete the connection" would send them looking for a blank field that does
	// not exist.
	//
	// It exists because the alternative is a 500 with the cause visible only in a server
	// log: LinkedIn answers an expired token with a bare 401, and one expired token on
	// the LF SYSTEM connection disables LinkedIn for every project falling back to it —
	// surfacing separately at each dispatch rather than once, at the point of expiry.
	ErrCredentialsExpired = errors.New("the stored credentials have expired and must be re-authorized")

	// ErrApplicationCredentialsInvalid — the ad platform refused the connection's
	// APPLICATION credentials (the OAuth client_id/client_secret pair), not the member's
	// token. The app credential is wrong, unknown to the platform, or the app was deleted.
	//
	// It is separate from ErrCredentialsExpired because the two have OPPOSITE remedies and
	// different owners. An expired credential is repaired by the MEMBER re-authorizing
	// through the OAuth flow; an invalid application credential cannot be — the stored
	// refresh token was never at fault, so "reconnect the connection" sends someone to
	// perform a re-authorization that provably cannot help. Whoever CONFIGURED the
	// connection has to correct it.
	//
	// It is wrapped ALONGSIDE ErrConnectionNotUsable, like every other reason token here,
	// so that sentinel keeps deciding the status while this one carries the machine-readable
	// reason. That pairing is the whole point: without it the fault is neither retryable-
	// classified nor reason-classified and lands on the generic 503 default arm, telling a
	// caller to retry a condition that cannot clear until the connection is edited. On the
	// LF SYSTEM connection that is one typo disabling the platform for every project falling
	// back to it, reported as a transient outage.
	//
	// PERMANENT, never retryable: nothing about waiting turns a wrong client_id into a
	// right one.
	ErrApplicationCredentialsInvalid = errors.New("the stored application credentials were rejected by the platform")

	// ErrTokenRequestRejected — the platform refused the token REQUEST on protocol
	// grounds (RFC 6749 §5.2 `invalid_request`, `unsupported_grant_type` or
	// `invalid_scope`), so neither stored credential was ever evaluated.
	//
	// It covers the other PERMANENTLY failing token exchanges as well, because they share
	// both halves of that description: a token endpoint answering a status outside
	// 400/401/429/5xx, a 2xx whose body yields no usable token, and a request this service
	// could not build. In each, no stored credential was evaluated on the merits and no
	// credential edit can help. The alternative — leaving them unclassified — folds them
	// into the caller's retryable bucket, which for the connection test means reporting a
	// permanently broken credential path as a healthy connection.
	//
	// It is separate from ErrApplicationCredentialsInvalid because the OWNER differs, and
	// the owner is the whole point of this vocabulary. An invalid application credential is
	// something an operator stored and can correct. A refused request is something THIS
	// SERVICE built: there is no field on a connection whose editing makes a malformed
	// refresh request well-formed, and `invalid_scope` names a parameter our LinkedIn
	// client does not even send. Reporting it as an application-credential fault produces a
	// connection-repair 409 that sends an operator to audit a correct configuration — the
	// same "actionable and provably useless" remedy the ErrCredentialsExpired split was
	// created to retire, one taxonomy level down.
	//
	// The remedy it carries is "file a bug against this service", which is why it must not
	// share a reason token with either credential fault: an operator grepping the reason
	// vocabulary needs to see that nothing they own is broken.
	//
	// PERMANENT, never retryable: nothing about waiting corrects a request this service is
	// constructing wrongly.
	ErrTokenRequestRejected = errors.New("the platform rejected the token request itself; this is a service defect")

	// ErrAccountDiscoveryRejected is a second reason in the same family: the platform
	// received an ACCOUNT-DISCOVERY request this service built and refused it on the merits
	// with a status that is not about the caller's credentials — LinkedIn answering the ad
	// account walk with a 400 or a 404.
	//
	// It is distinct from ErrTokenRequestRejected because the refused request is a different
	// one, and an operator grepping the log needs to know which: a rejected token request
	// points at the refresh parameters, a rejected discovery request at the endpoint path or
	// the query this service builds. Both remedies are ours, neither is the operator's.
	//
	// It is deliberately NOT a verdict on the connection under test. The LinkedIn walk names
	// neither the account id nor the org id, so a refusal of it proves nothing about the
	// stored pairing, and reporting one as a failed cross-check would send an operator to
	// audit fields that were never consulted.
	//
	// Wrapped ALONGSIDE ErrServiceDefect, which selects the status; this one is the reason
	// token. PERMANENT, never retryable.
	ErrAccountDiscoveryRejected = errors.New("the platform refused the account discovery request itself; this is a service defect")

	// ErrOrgVerificationUnwired is the third: for a platform whose dispatcher MUST implement
	// the org cross-check, this build has no dispatcher registered at all, or one that does
	// not implement the capability. Nothing reached the platform and no connection was
	// examined — the defect is in this service's wiring, discoverable only from this reason
	// token, since the response deliberately carries no detail.
	//
	// Wrapped ALONGSIDE ErrServiceDefect, same arrangement as the two above. PERMANENT.
	ErrOrgVerificationUnwired = errors.New("this build cannot run the org/account cross-check the platform requires; this is a service defect")

	// ErrServiceDefect marks a failure whose remedy belongs to NOBODY the request can
	// reach: not the caller, not the operator who configured the connection. This service
	// built something wrong, and only a code change repairs it.
	//
	// It exists because the reason vocabulary and the STATUS CODE are separate decisions,
	// and ErrTokenRequestRejected only ever won the first of them. That sentinel documents
	// its own remedy as "this is a service defect, file a bug" — there is no field on a
	// connection whose editing makes a malformed refresh request well-formed. But it was
	// wrapped alongside ErrConnectionNotUsable, and every consumer of THAT sentinel answers
	// a caller-fault status: 409 "repair the connection" on the metrics and toggle paths,
	// 400 "the stored connection cannot be used as configured" on discovery. So the split
	// created to stop sending operators to audit a correct configuration went on doing
	// exactly that, with the reason token visible only in a server log.
	//
	// It is wrapped ALONGSIDE a reason sentinel, never instead of one, on the same
	// arrangement as ErrSystemConnectionNotUsable: this one selects the status (a 5xx that
	// pages whoever owns the code) while the reason token stays machine-readable for
	// unusableConnectionReason. And like that sentinel it must be matched ABOVE the general
	// ErrConnectionNotUsable arm wherever both can appear, or the general arm swallows it
	// and the caller-fault status returns.
	//
	// PERMANENT, never retryable — but a 5xx rather than a 4xx, because "retry" and "fix
	// your request" are both wrong and only one audience can act. A 500 that pages us is
	// the honest answer to a defect that is ours.
	ErrServiceDefect = errors.New("this service constructed the request wrongly; no caller or operator action can repair it")

	// ErrOrgVerificationInconclusive marks a connection-test cross-check that could not be
	// run to a verdict — the platform-side enumeration it needs failed for a reason that
	// proves NOTHING about the stored connection, so the connection must not be called
	// broken over it.
	//
	// It lives here rather than in internal/platform/linkedin for the same reason
	// ErrKeyUnavailable and ErrConnectionNotUsable do — the service layer classifies
	// without importing the package that produced the failure. The dispatcher, which is the
	// one layer that knows both sides, converts the platform client's own inconclusive
	// error into this one (internal/dispatch/linkedin.go, VerifyAccountOrg).
	//
	// That conversion is also the safety boundary, not merely a re-tag. The platform error's
	// chain can render a full request URL including query parameters, so the dispatcher
	// attaches only a fixed, classified detail string (linkedin.SafeInconclusiveDetail) and
	// drops the chain. An error carrying THIS sentinel is therefore safe to render into a
	// log line verbatim, which is what makes the service arm's job a status decision instead
	// of a redaction decision it has to remember to make.
	//
	// It is not evidence of a MISMATCH: the credential baseline already passed, and a
	// cross-check that could not run establishes nothing about the pairing. It still answers
	// OK: false, because `ok` is declared as a CONJUNCTION — the credential authenticated AND
	// the configured account passed that provider's own check — and an incomplete walk
	// establishes neither half of it. The justification cannot be "the credential did not
	// authenticate", because this path obtained no such verdict. Nor may it be the opposite
	// claim: the baseline named one line above is LOCAL — the row exists and carries a
	// credential — and this sentinel also covers a walk that failed BEFORE send, where
	// LinkedIn received nothing to evaluate. Neither half is established, so the message
	// asserts neither; it names the
	// unreachability and says nothing about the stored pairing, which is the distinction that
	// keeps "try again" and "repoint this connection" apart. Precisely because it makes no
	// claim about the pairing, nothing that IS evidence may carry it — see
	// VerifyAccountOrgReference, which keeps credential, permission and other 4xx failures
	// out of this sentinel entirely so they cannot reach this arm. Where they go instead
	// splits three ways: a 403 is a verdict LinkedIn reached on the merits and carries the
	// confirmed marker; every other non-429 4xx is a request this service built wrong and
	// carries ErrAccountDiscoveryRejected for a typed 500; the credential failures carry
	// their own sentinels. Only 429 and 5xx remain inconclusive.
	ErrOrgVerificationInconclusive = errors.New("the account/organization cross-check could not be completed")

	// ErrOrgVerificationFailed marks the opposite outcome: a cross-check that DID reach a
	// verdict, and the verdict is that this connection cannot create campaigns — a reference
	// naming a different organization, an account absent from a complete walk, a stored
	// account or org id of the wrong shape, or a 403 — the one status where LinkedIn
	// evaluated THIS token on the merits and refused it.
	//
	// A 400 or 404 is deliberately NOT here. The discovery walk is
	// GET adAccounts?q=search&pageSize=… plus an optional page token, and it embeds neither
	// the stored account id nor the configured org id, so LinkedIn cannot be answering a
	// question about the pairing — it was never asked one. Those carry
	// ErrAccountDiscoveryRejected instead and become a typed 500, because echoing them here
	// would send an operator to audit a connection that may be entirely correct.
	//
	// It exists for the same reason ErrOrgVerificationInconclusive does — to make a property
	// of the error rather than a rule every caller must remember — but the property here is
	// "this text was written by us and is safe to show a caller". The connection-test arm in
	// internal/service echoes the error's own message into the operator-visible result,
	// which is right for a verdict this service phrased and wrong for anything else: an
	// unrecognised error can carry a driver string, a request URL or decrypted bytes. So the
	// echo is now gated on THIS sentinel — an allowlist — and the default arm answers with
	// fixed text and a log line. Nothing is echoed because it happened to reach the bottom
	// of a switch.
	//
	// Like the inconclusive sentinel it is attached by the dispatcher
	// (internal/dispatch/linkedin.go, VerifyAccountOrg), the one layer that knows both the
	// service's contract and the platform client's types. Unlike it, the conversion is
	// additive and adds NO text of its own: the platform message is the whole value, and a
	// second rendering of a sentinel sentence beside the service's own prefix would only
	// make the operator-facing line worse.
	//
	// PERMANENT: every verdict it marks is a stored-configuration fact that retrying cannot
	// change. It maps to OK: false, not to an HTTP error — a failed test is a successful
	// test call.
	ErrOrgVerificationFailed = errors.New("the account/organization cross-check returned a confirmed failure")

	// ErrConnectionProbeInconclusive marks a connection-test UPSTREAM PROBE that could not be
	// run to a verdict — the read-only call it makes failed for a reason that proves nothing
	// about the stored connection, so the connection must not be called broken over it.
	//
	// It is the probe-path twin of ErrOrgVerificationInconclusive and shares its whole rationale;
	// only the check differs. The org cross-check asks "does the stored org id agree with the
	// platform's record?" and exists for LinkedIn alone. The probe asks the question the other
	// six connection tests never asked at all: "does this credential actually authenticate, and
	// does it actually reach the account this connection is configured for?"
	//
	// The classes that land here are fixed by probeClass (internal/dispatch/probe.go): a
	// pre-send connection failure, a mid-flight transport failure, HTTP 429, and any 5xx.
	// Nothing that IS evidence about the connection may carry it — a credential the platform
	// evaluated and refused carries ErrConnectionProbeFailed, and a request this service built
	// wrongly carries ErrServiceDefect — because this sentinel makes no claim about the stored
	// connection at all. It answers OK: false because OK is a CONJUNCTION — the credential
	// authenticated AND the configured account passed that provider's check — and this sentinel
	// means the conjunction was not established. It does NOT mean the credential failed to
	// authenticate, and the multi-leg probes are exactly where the difference bites: Google Ads,
	// Microsoft and Reddit can refresh a token successfully and only then go inconclusive on the
	// account read, so the first half is proven and the second is unknown. The message therefore
	// names only the unreachability, exactly as the org-verification one does, and never a
	// credential refusal — that claim belongs to ErrConnectionProbeFailed, which an operator acts
	// on differently. An error that IS a verdict, carried here, would be reported as an outage.
	//
	// Like that sentinel, it is attached by the DISPATCHER, the one layer that knows both this
	// service's contract and the platform client's error types, and the conversion is also the
	// safety boundary: the platform chain is dropped and replaced with a fixed classified
	// sentence, because several of these clients render a response body or a request URL in
	// their error text (meta.APIError.Message falls back to the raw body). An error carrying
	// THIS sentinel is therefore safe to log verbatim.
	ErrConnectionProbeInconclusive = errors.New("the connection could not be verified against the platform")

	// ErrConnectionProbeFailed marks the opposite outcome: the probe DID reach a verdict, and
	// the verdict is that this connection cannot be used — the platform evaluated the stored
	// credential and refused it (401/403, or a token endpoint refusing the refresh on the
	// merits), or the configured account is absent from an enumeration that completed, or the
	// connection names no account to reach at all.
	//
	// It is an ALLOWLIST for echoing, the same device ErrOrgVerificationFailed is, and for the
	// same reason: the connection-test arm renders the error's own message to the operator, and
	// that is only safe for text this service wrote. Every message carrying this sentinel is
	// authored by internal/dispatch from its own vocabulary plus the configured account id —
	// never from a platform response body, request URL, or credential material. A class that is
	// not recognised is therefore silent by default rather than echoed by accident.
	//
	// PERMANENT: waiting does not revoke a revocation or re-grant an account. It maps to
	// OK: false, not to an HTTP error — a failed test is still a successful test call.
	ErrConnectionProbeFailed = errors.New("the connection failed verification against the platform")

	// ErrConnectionProbeRequestRejected is the third outcome of the probe classification, and
	// the one the two predicates name by exclusion: the platform answered, and refused the
	// request THIS SERVICE built, on grounds that are not about the stored credential — a 4xx
	// that is neither 401/403 nor 429. A moved path, a malformed query, a required parameter
	// this build stopped sending.
	//
	// It is deliberately NOT a verdict on the connection. Nothing the operator owns is at
	// fault and nothing they can edit repairs it, so reporting it as a failed test would send
	// them to audit fields the request never consulted; and it is not inconclusive either,
	// because that answer blames the platform's availability and would let a whole platform's
	// connection tests silently stop testing anything the day an endpoint moves, reporting an
	// outage that is not happening rather than the defect that is.
	//
	// It is the probe-path analogue of ErrAccountDiscoveryRejected, kept separate rather than
	// reusing it because that sentinel is scoped by its own doc to LinkedIn's account walk,
	// and an operator grepping the log needs to know WHICH request a platform refused: these
	// probes also address a single configured account directly (Reddit, X), which no
	// "discovery" reading covers.
	//
	// Wrapped ALONGSIDE ErrServiceDefect, which selects the status; this one is the reason
	// token. PERMANENT, never retryable.
	ErrConnectionProbeRequestRejected = errors.New("the platform refused the connection-probe request itself; this is a service defect")

	// ErrConnectionProbeNotAttempted marks a probe outcome whose DECIDING failure happened
	// before its request left this service. Two kinds of outcome qualify, and the sentinel says
	// the same thing about both — the thing that ended this probe was local — while saying
	// nothing about what the probe concluded:
	//
	//   - A VERDICT decided before a request was built: the connection names no ad account, or
	//     the account id or customer id it does name cannot form a valid request for its
	//     platform at all. These also carry ErrConnectionProbeFailed and render its verdict text
	//     unchanged, because a connection that cannot address an account provably cannot run a
	//     campaign.
	//   - An INCONCLUSIVE outcome whose platform error proves the failing request never left the
	//     process — a DNS failure, a refused connection, a request that would not build. These
	//     carry ErrConnectionProbeInconclusive, and the operator's answer is unchanged by the
	//     marker: the check still could not be completed, and the advisory still says so.
	//
	// "The failing request", not "no bytes at all", and the distinction is load-bearing on the
	// three providers probed on TWO legs — a token refresh, then an account read. A refresh that
	// SUCCEEDS before the account read fails to dial means one request did reach the platform,
	// and this marker is still attached. That is deliberate, and it is the cheap direction: the
	// suppressed sample would be an ERROR sample (recordUpstream is handed the probe's non-nil
	// err), so recording it books this deployment's own DNS or egress fault against the
	// provider's error rate — the precise inflation this marker exists to prevent. What is lost
	// instead is one SUCCESSFUL token call, which hides no provider failure from anyone. Do not
	// "fix" this by narrowing the marker to a never-sent FIRST leg; that trades a harmless
	// undercount for the miscount the mechanism was built to stop.
	//
	// It is a MARKER, never a status and never an answer on its own, and it exists for a single
	// reader, Orchestrator.ProbeConnection's metrics arm.
	//
	// recordUpstream's own contract is that it is "called ONLY after the pre-platform guards
	// have passed, so the histogram measures actual network work rather than local refusals".
	// The probe's pre-send outcomes are exactly such local refusals, and they are decided inside
	// the timed region rather than before it, so recording them would book a near-zero-latency
	// `error` sample against campaign_upstream_call_duration_seconds for a platform that was
	// never called — dragging that platform's latency quantiles toward zero and inventing an
	// upstream error rate out of stored configuration an operator can fix themselves, or out of
	// a DNS or network fault in this deployment that no provider caused.
	//
	// It is attached by internal/dispatch alongside the outcome, for the same reason every other
	// probe sentinel is: that is the layer which knows whether a request was built and sent, and
	// the layer past which the platform's own error chain is no longer available to ask.
	ErrConnectionProbeNotAttempted = errors.New("the connection probe reached its outcome on a failure that occurred before its request was sent")

	// ErrConnectionProbeUnwired is the wiring defect of the probe path: this build has no
	// dispatcher registered for a platform whose connection test probes upstream, or one that
	// does not implement the ConnectionProber capability.
	//
	// Unlike ErrOrgVerificationUnwired — whose platform set is a claim about which platforms
	// EXPOSE an org reference — every platform reaching Orchestrator.ProbeConnection is required
	// to implement it, because the only callers are the connection tests that were wired to
	// probe. Returning nil for a missing prober would restore exactly the defect this work
	// removes: OK: true with nothing verified.
	//
	// Wrapped ALONGSIDE ErrServiceDefect, which selects the status; this one is the reason
	// token, and the only thing that tells an operator reading the log that nothing they own is
	// broken, since the response deliberately carries no detail. PERMANENT.
	ErrConnectionProbeUnwired = errors.New("this build cannot verify connections for this platform; this is a service defect")

	// ErrConnectionLoadFailed marks a failure to READ the stored connection row — the
	// database was unreachable, the query failed. Nothing was learned about the connection,
	// because it was never retrieved.
	//
	// Distinct from ErrNotFound (the row genuinely is not there) and from
	// ErrConnectionNotUsable (the row was read and its contents are bad). It is the only one
	// of the three that is RETRYABLE, and the only one where the remedy belongs to whoever
	// operates the datastore rather than to whoever configured the connection.
	//
	// It exists because a connection TEST had no way to tell them apart. A repo outage
	// arrived as an ordinary opaque error and was reported as OK: false — telling a caller
	// their connection is broken when this service simply could not look, and putting the
	// raw datastore error text into the HTTP response to explain it. Maps to 503.
	ErrConnectionLoadFailed = errors.New("the stored connection could not be read")

	// ErrCredentialsAbsent — the connection row exists but its credential column is
	// EMPTY. Nothing was decrypted because there was nothing to decrypt.
	//
	// It needs its own sentinel rather than riding on ErrConnectionNotUsable alone
	// because the reason vocabulary is what an operator greps: without it this known,
	// fully-diagnosed condition logs as "unclassified", which reads as "we do not know",
	// and the one state that is trivially fixable becomes the one that looks mysterious.
	// It is also the state a half-finished connection sits in, so it is not rare.
	//
	// Distinct from ErrCredentialsMalformed (bytes present, structurally unopenable) and
	// from ErrCredentialsIncomplete (decrypted and decoded, one field empty): only this
	// one means the operator never got as far as saving a credential.
	ErrCredentialsAbsent = errors.New("the stored connection has no credentials")

	// ErrCredentialsUndecodable — the decrypted blob is not valid JSON for the platform's
	// credential shape. Its cause is DERIVED FROM PLAINTEXT and is deliberately dropped
	// at the point of detection rather than wrapped; see the producing validator.
	ErrCredentialsUndecodable = errors.New("the stored credential blob could not be decoded")

	// ErrCredentialsIncomplete — the blob decoded, but a required field is empty.
	// Deliberately does not name which: the field names are a fixed, non-secret list that
	// belongs in the API response, and naming the missing one per project adds nothing a
	// log reader can act on.
	ErrCredentialsIncomplete = errors.New("the stored credentials are missing a required field")

	// ErrProviderConfigInvalid — a non-secret provider_config column holds a value the
	// platform will not accept (a dashed login_customer_id, say). Distinct from the
	// credential cases because the fix is a different form field.
	ErrProviderConfigInvalid = errors.New("a stored provider config value is invalid")

	// ErrAccountNotSelected — the connection is complete except that no ad account has
	// been chosen. Every other sentinel here describes something WRONG with stored state;
	// this one describes state that is merely UNFINISHED, and it is the only one a caller
	// reaches by doing exactly what the API told them to do.
	//
	// It became a SUPPORTED state when GoogleAdsConnectionConfig dropped
	// Required("account_id") to allow credentials-first bootstrap (design/connection.go),
	// and MetaAdsConnectionConfig now does the same — it requires only page_id, so a Meta
	// connection can be created with credentials alone and its account chosen afterwards
	// from GET .../connection-meta-ads/accounts. Do not read this sentinel as Google-only:
	// it is the shared name for an unfinished connection on every provider that supports a
	// credentials-first create, and the list is expected to keep growing.
	//
	// On Google Ads it was not, however, previously impossible: Required checked only that the JSON key
	// was present (the generated validator was `if body.AccountID == nil`) and the Go field
	// is a plain string, so `"account_id": ""` was accepted and stored. The guard that
	// produces this sentinel was therefore reachable before — via an unintended, unnamed
	// state — and it returned a bare error carrying no sentinel at all. That is precisely
	// the shape of defect this vocabulary exists to prevent: with no sentinel the condition
	// fell to the default arm and reported 503, telling an operator to wait for a state that
	// changes only when a human picks an account. Bootstrap did not create the defect; it
	// made it the common path and gave the state a name.
	//
	// It is wrapped ALONGSIDE ErrConnectionNotUsable, and the two have distinct jobs:
	// ErrConnectionNotUsable selects the HTTP status, this one supplies the reason token
	// (unusableConnectionReason -> "account_not_selected") and the specific message.
	//
	// It reaches two SYNCHRONOUS handlers, the campaign status toggle and the per-campaign
	// metrics read (internal/service/brief.go), both of which answer 409: the campaign is
	// the resource there, and an unfinished connection is a precondition conflict, matching
	// how those handlers already classify ErrCampaignNotProvisioned. Non-retryable is the
	// property that actually matters and the one 503 got wrong. Those two are fed by the
	// credential resolution behind ToggleStatus and ReadMetrics — Google Ads, Microsoft,
	// Reddit and Twitter all tag the sentinel there.
	//
	// 409 is NOT this sentinel's universal fate, and code that maps errors must not assume
	// it is. Meta tags it from requireMetaAccountID (internal/dispatch/meta.go), whose only
	// caller is Dispatch — queued work, where dispatchPlatform collapses every dispatcher
	// error into one job-result string. On that path the sentinel is a CLASSIFICATION whose
	// reason token reaches an operator through the dispatch-failure log line and nothing
	// else; no status code is derived from it and no caller sees its text. Meta has no
	// synchronous producer at all today, because its toggle and metrics reads target the
	// campaign node by id and need no account id.
	//
	// Account discovery does NOT map this sentinel, on any provider, because no discovery
	// path produces it: Google's calls validateGoogleAdsCredentials, which deliberately
	// omits the account-id check, and Meta's resolveMetaDiscoveryClient simply never calls
	// requireMetaAccountID. Accepting an account-less connection is precisely what makes the
	// bootstrap possible, since discovery is how the operator finds the account to select.
	// Discovery's own 400 covers its other unusable states.
	ErrAccountNotSelected = errors.New("no ad account has been selected for the stored connection")

	// ErrAdoptionUnsupported indicates the platform has no campaign-adoption capability
	// wired (no dispatcher, or the dispatcher is not a CampaignAdopter). The platform is
	// never contacted. Maps to 400, exactly as ErrMetricsUnsupported and
	// ErrAccountsUnsupported do for their capabilities, and it lives here for the same
	// reason: a platform dispatcher can return it without importing the orchestration layer.
	ErrAdoptionUnsupported = errors.New("campaign adoption is not supported for this platform")

	// ErrPlatformCampaignAbsent indicates the platform answered the lookup and there is no
	// such campaign under the project's connection. Maps to 404.
	//
	// It exists to keep ABSENCE separate from UNVERIFIABLE, which is the whole safety
	// property of verify-before-bind. Every other lookup failure — a transport error, a
	// malformed row, a filter the platform did not honour — must surface as an ordinary
	// error (503), because binding is a claim about upstream reality and an unanswered
	// question is not evidence. Only this sentinel means "we asked, and the answer was no".
	ErrPlatformCampaignAbsent = errors.New("no such campaign exists on the ad platform")

	// ErrInvalidPlatformCampaignID indicates the id could not name a campaign on that
	// platform at all, so no query was issued. A PERMANENT input fault (400), never the
	// "could not verify" 503 — retrying malformed input can only fail the same way.
	ErrInvalidPlatformCampaignID = errors.New("not a valid platform campaign id")

	// ErrPlatformCampaignAlreadyBound indicates ANOTHER live row already binds the same
	// upstream campaign. Distinct from the ordinary ErrConflict this brief gets for its own
	// platform slot: the 409 has to name the OTHER brief's binding, or the caller reads
	// "already has a campaign" about a brief that does not.
	//
	// The other row need not be in the caller's project. Google Ads is one shared upstream
	// account across every foundation, so a project-scoped guard would let two projects bind
	// one live campaign; the 409 message says so without identifying the other project, which
	// the caller may not be able to see. Maps to 409.
	ErrPlatformCampaignAlreadyBound = errors.New("this platform campaign is already bound to another brief")

	// ErrDispatchClaimNotReservable indicates a dispatch asked to reserve an upstream campaign id on
	// its claim (model.CampaignReservation, #898) and there is no such claim to reserve it on: the
	// claim is gone, it is no longer 'pending', or it already holds a different upstream id. Nothing
	// was written; the caller must not write upstream either.
	ErrDispatchClaimNotReservable = errors.New("the dispatch's claim is gone or already holds another upstream campaign")

	// ErrDispatchClaimLost indicates a dispatch tried to record its upstream campaign but the
	// pending claim it took is no longer the row on its slot version: the claim was cleared
	// (an operator removing an apparently-stuck claim — ClearDispatchClaim, or by hand)
	// while the provider call was in flight, and ANOTHER row — an adoption, or a later
	// dispatch's claim — took the slot before this write ran. UpsertCampaign then writes
	// NOTHING rather than repointing that row at this dispatch's upstream id, which would
	// silently untrack the campaign the other row binds.
	//
	// Upstream resources from this dispatch may exist — they certainly do when an upstream id was
	// captured, and possibly do for an id-less ambiguous partial — and this service no longer
	// tracks them, so this is never a plain failure: the caller must report it as needing
	// reconciliation and keep whatever identifiers it has (the upstream id, or the reconcile
	// handles of an id-less partial) where an operator can find them.
	ErrDispatchClaimLost = errors.New("the dispatch's claim on this campaign slot was lost before its result could be recorded")

	// ErrSlotVersionUsed indicates a new_version claim found its slot version already used by
	// a SOFT-DELETED campaign. The version was free when the request read the slot, so a
	// concurrent new_version request took it, completed, and was deleted before this claim
	// ran. The live-row unique index ignores deleted rows and would admit the claim, but the
	// deleted campaign keeps the upstream name the version composes, so a name-based lookup
	// would hand it back as this one. The request is the losing half of a double submit and
	// is reported as skipped.
	ErrSlotVersionUsed = errors.New("a concurrent new_version request already used this campaign slot version")

	// ErrSlotChangedSinceRead indicates a claim made with a SlotSeen found, under the slot lock, a
	// live campaign on the slot (at any version but the claimed one) that the request's read did
	// not see. A campaign was adopted or created on the slot between the read and the
	// claim, most often an adopt binding slot 1 of a slot the request read as empty, and claiming
	// would put a second live campaign beside it (#740). The claim writes nothing and hands that
	// campaign back: the caller reuses it when it is complete, as a stale new_version request does.
	ErrSlotChangedSinceRead = errors.New("the campaign slot gained a live campaign this request did not see")

	// ErrAdoptionRequiresOwnConnection indicates the project has no ad-platform connection of
	// its own. Maps to 409.
	//
	// It does NOT mean the credentials resolved to the shared LF system account: adoption calls
	// credsSource.resolveOwned, which consults the project scope alone, so the LF row is never
	// loaded on this path. The sentinel means the project-scoped lookup found nothing, and the
	// fallback that every other platform call would have taken was declined rather than taken
	// and rejected — see internal/dispatch for why resolving it first would misreport a broken
	// LF row as this project's problem.
	//
	// Every other platform call names a campaign the project already has a ROW for, and the
	// row is the authorization. Adoption's caller names an ARBITRARY upstream id, so under the
	// system fallback — where many projects share ONE account — it would let any project bind,
	// meter and pause a campaign another project created there. Upstream metadata cannot settle
	// ownership either: names, labels and budgets are all set by whoever created the campaign.
	// The refusal costs nothing real, because a project with no ad account of its own has no
	// campaign of its own to adopt.
	ErrAdoptionRequiresOwnConnection = errors.New("adoption requires a connection owned by this project")

	// ErrAdoptionCampaignTypeUnsupported indicates the platform answered DEFINITELY that the
	// campaign exists, live, under the project's own account, but it is a campaign TYPE this
	// service cannot hold in the platform's slot (a Microsoft Audience, Shopping or Performance
	// Max campaign, where only Search is created here). Maps to 409. Not 404: the campaign is
	// there, and "absent" would invite an operator to create a duplicate next to a live one.
	// Not 503: the answer is definite, and a retry is refused identically.
	ErrAdoptionCampaignTypeUnsupported = errors.New("the campaign exists but is of a type this service cannot adopt")

	// ErrStaleWizardSession indicates a wizard-session update lost an optimistic-concurrency
	// race: the row still exists but at a different version than the caller read.
	//
	// It is deliberately NOT ErrPreconditionFailed, even though the mechanism is identical.
	// ErrPreconditionFailed is this service's If-Match story and maps to 412, which is the
	// right answer when the client SENT a version and can send a newer one. A wizard turn
	// sends no version at all — the service reads the session, calls a model or HubSpot, and
	// writes back — so 412 would name a header the caller never used and cannot fix. The
	// honest answer is the one ErrStaleApproval already gives for the same shape of race:
	// 409, meaning another turn of this session landed first, re-read it and try again.
	//
	// It is also not ErrStaleApproval itself, despite sharing that status. Reusing that
	// sentinel would put "brief is no longer approved at the expected version" in front of a
	// caller whose brief approval has nothing to do with the failure.
	ErrStaleWizardSession = errors.New("wizard session was modified by another turn")

	// ErrStaleEmailConfiguration indicates an email-configuration write lost an
	// optimistic-concurrency race, or an approve/stage named a version that is no longer the
	// row's. Maps to 409 for the reason ErrStaleWizardSession does: the caller re-reads the
	// configuration and retries, and an approval never applies to a version nobody looked at.
	ErrStaleEmailConfiguration = errors.New("email configuration was modified since it was read")

	// ErrAccountIDMalformed indicates a caller-supplied account id is shape-invalid for its
	// platform. Maps to 400.
	//
	// All four account-monitor dispatchers (googleads.ValidateCustomerID,
	// linkedin.ValidateAccountID, meta.ValidateAccountID, reddit.ValidateAccountID) validate
	// the id's shape themselves, before resolving any credential, and wrap a failure in this
	// sentinel — rather than falling through to classifyDiscoveryError's default arm, which
	// would report an unrelated-looking 503 for what is really a caller error. All four design
	// attributes also carry a Goa Pattern, so an HTTP caller's malformed id never reaches the
	// dispatcher at all; the dispatcher-level check exists for defense-in-depth against a
	// non-HTTP caller that bypasses Goa entirely. The platform-package regexes
	// (googleads.customerIDRE, reddit.accountIDRe, etc.) and the design Patterns are two
	// independent copies of the same shape, guarded against drifting apart by
	// internal/apivalidation/monitor_account_id_drift_test.go. See
	// docs/knowledge/architecture/account-monitor-endpoints.md.
	//
	// Distinct from ErrConnectionNotUsable: that sentinel is about the STORED connection
	// being unusable; this one is about the id the CALLER passed on this one request.
	ErrAccountIDMalformed = errors.New("the account id is not valid for this platform")

	// ErrAccountIDNotAllowed indicates a caller-supplied account id that is well formed but may
	// not be used on this request's credential: the Google Ads user-list read on the LF system
	// credential accepts only the account a create uses, so the route cannot list user lists
	// on every customer the LF login reaches. Kept apart from ErrAccountIDMalformed so a policy
	// refusal is not counted, or worded, as malformed input. Maps to 400 with its own remedy
	// (omit account_id).
	ErrAccountIDNotAllowed = errors.New("the account id is not allowed on this connection")

	// ErrMonitorDaysInvalid indicates a caller-supplied days window for an account-monitor
	// read is outside MonitorDaysMin..MonitorDaysMax. Maps to 400, alongside
	// ErrAccountIDMalformed.
	//
	// The service layer's own validateMonitorDays already rejects this for an HTTP caller
	// before any dispatcher runs, mirroring the design attribute's own Minimum/Maximum. The
	// four account-monitor dispatchers re-check it themselves too, for the same reason they
	// re-check account_id's shape (see ErrAccountIDMalformed's doc comment): a non-HTTP
	// caller that bypasses Goa also bypasses the service-layer check, and an unchecked days
	// of 0 or negative inverts the [start, end] window each dispatcher computes from it,
	// which would otherwise surface as classifyDiscoveryError's opaque default 503 instead
	// of a clean 400.
	ErrMonitorDaysInvalid = fmt.Errorf("days must be between %d and %d", MonitorDaysMin, MonitorDaysMax)

	// ErrAccountNotManagedByConnection indicates a caller-supplied account id is well-formed
	// but names an account the project's OWN resolved connection does not manage. Maps to 400.
	//
	// Produced by the Reddit, LinkedIn and Meta account-monitor reads. Google Ads does
	// NOT emit it — its guard is deliberately deferred — so this is not yet every
	// account-scoped read, and a caller must not treat the sentinel's absence as proof a
	// request was in scope.
	//
	// The property it rests on is schema-wide rather than per-platform: a connection is
	// bound to exactly one ad account (`account_id TEXT NOT NULL` on every provider table,
	// one LIVE row per project via a `(project_id)` unique index partial to `WHERE status
	// <> 'deleted'`), so a request for any other account id is a request mismatch, not a
	// connection defect. Reddit's resolveMonitorClient checked it first; that it applied
	// beyond Reddit was always the schema's doing, not a Reddit quirk.
	// Before round-18 review this rode on
	// ErrConnectionNotUsable, whose message tells the operator to check that the STORED
	// credential is active and valid — which it is; the wrong thing here is the REQUEST, not
	// the connection. Distinct for the same reason ErrAccountIDMalformed is distinct from
	// ErrConnectionNotUsable: this sentinel is about what the caller asked for on this one
	// request, not about the state of the stored connection.
	ErrAccountNotManagedByConnection = errors.New("the requested account is not managed by this project's connection")
)

// MonitorDaysMin and MonitorDaysMax are the account-monitor `days` window's inclusive
// bound, mirrored (not imported, to keep design/ standalone — see its package doc)
// by the four Minimum/Maximum pairs in design/connection.go's monitor attributes, and
// consumed directly by internal/service/connection_monitor.go's and
// internal/dispatch/monitor_validation.go's validateMonitorDays so those two runtime
// copies cannot drift from each other or from ErrMonitorDaysInvalid's own message.
// internal/apivalidation/monitor_account_id_drift_test.go's sibling test drives the
// design-layer boundary from these same constants, so a change here that isn't mirrored
// in design/connection.go fails that test instead of drifting silently.
const (
	MonitorDaysMin = 7
	MonitorDaysMax = 90
)
