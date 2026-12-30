// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/sync/errgroup"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/indexer"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/llm"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service/emailstage"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service/rules"

	"goa.design/goa/v3/security"
)

// BriefService implements the generated briefs service interface, delegating to
// the brief/campaign repositories and the async orchestrator.
//
// The collaborators are guarded by mu so the container can LATE-BIND them after a
// cold-start DB retry succeeds (SetBackend), just like ConnectionService: the
// routes are mounted at boot against this instance, so the retry must mutate it in
// place rather than swap the instance. Handlers snapshot the collaborators under the
// lock (deps) and never dereference the fields directly.
type BriefService struct {
	authGuard

	mu        sync.RWMutex
	briefs    domain.BriefRepository
	campaigns domain.CampaignRepository
	jobs      domain.JobRepository
	orch      *Orchestrator
	// indexer publishes resource snapshots for the Query Service. Never nil after
	// construction (a Noop stands in when NATS is unconfigured), so call sites publish
	// unconditionally rather than nil-checking at each of them.
	indexer indexer.Publisher
	// indexingDisabled is a CONFIGURATION fact (NATS_URL empty), not an observation of the
	// publisher: a Noop also appears when the broker is merely unreachable. See DisableIndexing.
	indexingDisabled bool
	// indexWaiter honours the X-Sync header (SetIndexWaiter). Nil ignores it.
	indexWaiter domain.IndexWaiter
	// eventFetcher and eventParser back FetchEventURL only. Nil in every construction that
	// does not call SetEventURL, which is why that handler checks them rather than ready().
	eventFetcher EventFetcher
	eventParser  EventParser
	// llmClient backs GenerateEmailCopy. Nil in every construction that does not call
	// SetLLMClient, which is why that handler checks it rather than ready().
	llmClient *llm.Client
	// emailReferenceSource backs GenerateEmailCopy's best-effort reference-email style mirroring.
	// Nil in every construction that does not call SetEmailReferenceSource, which is why
	// GenerateEmailCopy nil-checks it and skips the lookup rather than treating it as required —
	// unlike llmClient, its absence never blocks copy generation.
	emailReferenceSource *EmailReferenceSource
	// clock is the time source for pacing. Injected so date arithmetic is testable at a fixed
	// instant — a test that reads the wall clock passes or fails by WHEN it is run. Nil means
	// time.Now, so every existing construction keeps working without naming it.
	clock func() time.Time
	// creativeAssets backs UploadCreativeAsset. Bound alongside the other repositories on the
	// live/cold-start paths (SetCreativeAssetRepo), so it is nil in the no-database and
	// cold-start-pending modes — which is why that handler checks it rather than ready().
	creativeAssets domain.CreativeAssetRepository
	// decodeReserve bounds the AGGREGATE pixel-buffer memory concurrent creative-asset decodes
	// may allocate. Nil in every construction that does not wire one (SetDecodeReserver), which
	// reserves nothing — so tests and cold-start paths behave exactly as before.
	decodeReserve *DecodeReserver
	// The email-creation wizard's collaborators (SetWizardBackend). All nil in the
	// no-database and cold-start-pending modes, which is why the wizard handlers check
	// them through wizardReady rather than ready() — the wizard is an OPTIONAL capability,
	// and a deployment without it must still serve every other brief route.
	wizardSessions  domain.WizardSessionRepository
	wizardHubSpot   HubSpotClientResolver
	wizardAudiences domain.AudienceRepository
	// wizardProgress fans SSE frames out to subscribed browsers. Created on first use
	// (WizardProgress) rather than in the constructor, so the ~40 existing NewBriefService
	// call sites are unaffected and the SSE route is never handed a nil hub.
	wizardProgress *WizardProgressHub
	// The email configuration's collaborators (SetEmailConfigBackend). Nil in the no-database
	// and cold-start-pending modes; the routes check them through emailConfigReady.
	emailConfigs         domain.EmailConfigRepository
	emailConfigAudiences EmailConfigAudiences
	// marketingOps checks global_marketing_ops for the create inputs that need it
	// (SetMarketingOpsChecker). Nil refuses those inputs; every other request is unaffected.
	marketingOps MarketingOpsChecker
	// platformActions records who asked for a sensitive platform action (SetPlatformActionRepo).
	// Nil refuses those actions with a 503.
	platformActions domain.PlatformActionRepository
}

// SetClock overrides the time source used for pacing. For tests.
func (s *BriefService) SetClock(now func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clock = now
}

// now reads the injected clock, falling back to the wall clock.
func (s *BriefService) now() time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.clock != nil {
		return s.clock()
	}
	return time.Now()
}

var (
	_ briefs.Service = (*BriefService)(nil)
	_ briefs.Auther  = (*BriefService)(nil)
)

// SetIndexer injects the Query Service index publisher. Separate from the constructor so the
// ~40 existing NewBriefService call sites (mostly tests) are unaffected and default to Noop.
func (s *BriefService) SetIndexer(p indexer.Publisher) {
	if p == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.indexer = p
}

// SetLLMClient injects the AI model client for email copy generation. Separate from the constructor
// so the existing NewBriefService call sites are unaffected; a BriefService without this still serves
// every other method. GenerateEmailCopy reports 503 rather than nil-panicking when it's missing.
func (s *BriefService) SetLLMClient(c *llm.Client) {
	if c == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.llmClient = c
}

// SetEmailReferenceSource injects the best-effort reference-email lookup for GenerateEmailCopy's
// style mirroring. Separate from the constructor for the same reason as SetLLMClient; a
// BriefService without this still generates copy, just without a reference block (see
// emailReferenceSource).
func (s *BriefService) SetEmailReferenceSource(r *EmailReferenceSource) {
	if r == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.emailReferenceSource = r
}

// snapshotEmailReferenceSource returns a snapshot of emailReferenceSource under the read lock.
// Mirrors snapshotLLMClient.
func (s *BriefService) snapshotEmailReferenceSource() *EmailReferenceSource {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.emailReferenceSource
}

// EmailReferenceSourceIsSet reports whether SetEmailReferenceSource has bound a source, mirroring
// CreativeAssetRepoIsSet/DecodeReserverIsSet — used to prove bindBriefLiveBackends actually calls
// the setter, not merely that the setter works in isolation.
func (s *BriefService) EmailReferenceSourceIsSet() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.emailReferenceSource != nil
}

// DisableIndexing marks indexing as DELIBERATELY off, so writes skip the outbox entirely.
//
// This is a CONFIGURATION fact (NATS_URL is empty), not an observation of the current publisher.
// The distinction is load-bearing: NewNATSPublisher also returns a Noop when the broker is merely
// UNREACHABLE, and treating that as "disabled" would drop outbox rows for the entire life of a
// pod that happened to start during a broker restart — permanently, since pending rows are never
// pruned and there is no reindex path. A transient outage must still enqueue; the relay delivers
// once the connection recovers (the publisher is built with RetryOnFailedConnect).
//
// Set once at wiring, before any request is served, so it cannot change between two writes.
func (s *BriefService) DisableIndexing() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.indexingDisabled = true
}

// indexingIsDisabled reports the configuration fact set by DisableIndexing.
func (s *BriefService) indexingIsDisabled() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.indexingDisabled
}

// IndexerIsNoop reports whether this service would publish nothing. Exported so the
// container's wiring tests can assert that EVERY startup path injected a real publisher:
// SetIndexer is opt-in, so a path that forgets it still compiles, boots and serves — it
// just silently indexes nothing. That failure is invisible without this accessor.
func (s *BriefService) IndexerIsNoop() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, isNoop := s.indexer.(indexer.Noop)
	return isNoop
}

// briefDoc maps a brief response to the INDEXED shape. The generated briefs.Brief has no json
// tags, so publishing it directly emits PascalCase keys that no API-shaped consumer matches.
func briefDoc(b *briefs.Brief) indexer.BriefDoc {
	return indexer.BriefDoc{
		ID:          b.ID,
		ProjectID:   b.ProjectID,
		ProgramType: b.ProgramType,
		EventSlug:   b.EventSlug,
		// Part of the key, not decoration: without these two, a paid brief and every stage of the
		// same event's email series index identically and a consumer cannot tell them apart.
		DeliveryType: b.DeliveryType,
		Stage:        b.Stage,
		URL:          derefStr(b.URL),
		Status:       b.Status,
		Version:      b.Version,

		// The revisable content: without it a copy-only edit indexes a new version showing
		// nothing changed, so revision history cannot answer "what was revised?".
		Platforms:    b.Platforms,
		EventDetails: b.EventDetails,
		Copy:         b.Copy,
		Keywords:     b.Keywords,
		Targeting:    b.Targeting,
	}
}

// campaignDoc maps a campaign response to the INDEXED shape (same reasoning as briefDoc).
func campaignDoc(c *briefs.Campaign) indexer.CampaignDoc {
	return indexer.CampaignDoc{
		ID:                 c.ID,
		ProjectID:          c.ProjectID,
		BriefID:            c.BriefID,
		Platform:           c.Platform,
		PlatformCampaignID: derefStr(c.PlatformCampaignID),
		CampaignName:       c.CampaignName,
		Status:             c.Status,
		SlotVersion:        c.SlotVersion,
		// The bidding fields the API returns (LFXV2-2665), so the Query Service index shows them
		// too. Both pointers pass through: nil stays absent in the document.
		BiddingStrategy: c.BiddingStrategy,
		MaxCPCBid:       c.MaxCpcBid,
		// The recorded budget (#712), so a list read from the Query Service can show what a
		// reused campaign spends. Both pointers pass through: nil stays absent in the document.
		BudgetAmount: c.BudgetAmount,
		BudgetType:   c.BudgetType,
		Adopted:      c.Adopted != nil && *c.Adopted,
		// Which of the brief's campaigns on this platform it is (cs-1), as the API returns it.
		Variant:     derefStr(c.Variant),
		FunnelStage: c.FunnelStage,
		Tactic:      c.Tactic,
		CreatedAt:   c.CreatedAt,
		Version:     c.Version,
	}
}

// derefStr reads an optional string, treating absence as the empty value.
//
// For `stage` the empty string is not a fallback but the real stage of a paid brief, which has no
// series -- and it is what the column stores, since NULL cannot participate in the unique index.
func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// NewBriefService constructs a BriefService. The index publisher is NOT a parameter: it is
// injected via SetIndexer so the many existing call sites (mostly tests) are unaffected and
// default to a Noop publisher.
func NewBriefService(b domain.BriefRepository, c domain.CampaignRepository, j domain.JobRepository, orch *Orchestrator) *BriefService {
	return &BriefService{briefs: b, campaigns: c, jobs: j, orch: orch,
		indexer: indexer.Noop{},
	}
}

// SetBackend late-binds the brief/campaign/job repositories and the orchestrator
// after a cold-start DB retry opens the pool, so the brief and job routes go live
// without a pod restart (mirrors ConnectionService.SetBackend). Guarded by mu against
// concurrent handler reads.
func (s *BriefService) SetBackend(b domain.BriefRepository, c domain.CampaignRepository, j domain.JobRepository, orch *Orchestrator) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.briefs, s.campaigns, s.jobs, s.orch = b, c, j, orch
}

// deps snapshots the collaborators under the read lock so a handler works against a
// consistent set even if SetBackend fires mid-request.
func (s *BriefService) deps() (domain.BriefRepository, domain.CampaignRepository, domain.JobRepository, *Orchestrator) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.briefs, s.campaigns, s.jobs, s.orch
}

// ready snapshots the collaborators under the read lock and returns the typed 503
// ServiceUnavailable error when the service has no database wired (DATABASE_URL
// unset, or a cold start that hasn't finished retrying). Handlers call this once and
// use the returned locals, so they work against a consistent set even if SetBackend
// fires mid-request and never dereference the fields directly. The brief routes are
// still mounted in the unavailable mode so runtime matches the published OpenAPI
// contract, consistent with the connection service.
func (s *BriefService) ready() (domain.BriefRepository, domain.CampaignRepository, domain.JobRepository, *Orchestrator, error) {
	// Check every collaborator the service methods dereference, not just briefs:
	// in the no-database (and cold-start) mode they are all nil together, but
	// guarding only briefs would nil-panic if the service were ever partially wired.
	b, c, j, orch := s.deps()
	if b == nil || c == nil || j == nil || orch == nil {
		// Availability-neutral wording (matches the connection service): in
		// cold-start mode the database IS configured but the backend hasn't
		// bound yet, so "not configured" would wrongly tell operators to change
		// config during a transient startup window.
		return nil, nil, nil, nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "brief storage is unavailable"}
	}
	return b, c, j, orch, nil
}

// JWTAuth mirrors the connection service: it verifies the bearer token against
// Heimdall's JWKS and records the authenticated actor into the context for
// attribution.
func (s *BriefService) JWTAuth(ctx context.Context, token string, _ *security.JWTScheme) (context.Context, error) {
	ctx, msg, unavailable := s.authenticate(ctx, token)
	switch {
	case unavailable:
		// The check could not be PERFORMED — no verifier wired, or Heimdall's JWKS is
		// unreachable. Nothing was established about the caller's token, so 401 would
		// blame a caller who may be holding a perfectly good one and send them to refresh
		// a credential that was never the problem, for an outage that clears on its own.
		return ctx, &briefs.ConnServiceUnavailableError{Code: "503", Message: msg}
	case msg != "":
		// 401, not 400: the request is well-formed and it is the CREDENTIAL that must be
		// replaced. 400 conflated an expired token with an invalid payload — opposite
		// client handling (refresh and retry vs. do not retry unchanged) — and made every
		// auth failure read as a malformed-request spike in status-based alerting.
		// The message is unchanged and stays reason-independent: the status says which
		// KIND of thing is wrong, never which check failed.
		return ctx, &briefs.UnauthorizedError{Code: "401", Message: msg, WwwAuthenticate: bearerChallenge}
	}
	return ctx, nil
}

// projectSlugRe matches a canonical LFX project slug: one or more lowercase
// alphanumeric segments joined by SINGLE internal hyphens (an alphanumeric on each
// side of every hyphen), no leading/trailing hyphen and no consecutive hyphens
// (`foo--bar` is rejected). Old `[a-z0-9-]*` in the middle wrongly allowed `--`.
var projectSlugRe = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// projectUUIDRe matches a canonical UUID (the shape the project path also accepts on
// read routes). A UUID in a campaign-naming path breaks the slug-based attribution
// join, so it is rejected explicitly. The generated HTTP decoder also validates the
// slug Pattern/MaxLength for the create routes; this app-level guard duplicates that
// for direct/non-HTTP callers (e.g. service tests) — belt-and-suspenders, not the sole
// enforcement.
var projectUUIDRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// projectSlugProblem returns a human-readable reason if projectID is NOT a canonical
// slug, or "" if it is valid. It guards the CREATE paths only (brief-create,
// campaign-create): those store project_id as the campaign-name attribution key AND
// the exact-match key for the connection lookup at dispatch, so a brief-slug and a
// connection-UUID would never join. Read/update/delete stay UUID-or-slug (migration
// 000003 preserved historical UUID rows). The generated HTTP decoder validates the
// same Pattern/MaxLength on the create routes; this guard duplicates it for
// direct/non-HTTP callers.
func projectSlugProblem(projectID string) string {
	if projectUUIDRe.MatchString(projectID) {
		return "project_id must be the canonical project slug, not a UUID"
	}
	if len(projectID) > 35 || !projectSlugRe.MatchString(projectID) {
		return "project_id must be a canonical lowercase project slug (e.g. 'cncf', 'tlf')"
	}
	return ""
}

// validateProjectSlug wraps projectSlugProblem as a briefs BadRequestError for the
// brief/campaign create endpoints.
func validateProjectSlug(projectID string) error {
	if msg := projectSlugProblem(projectID); msg != "" {
		return &briefs.BadRequestError{Code: "400", Message: msg}
	}
	return nil
}

// ─── Briefs ───

func (s *BriefService) CreateBrief(ctx context.Context, p *briefs.CreateBriefPayload) (*briefs.Brief, error) {
	ctx, xs := s.withIndexSync(ctx, p != nil && p.XSync, "create-brief")
	res, err := s.createBrief(ctx, p)
	return xs.finishBrief(ctx, res, err)
}

func (s *BriefService) createBrief(ctx context.Context, p *briefs.CreateBriefPayload) (*briefs.Brief, error) {
	briefRepo, _, _, _, err := s.ready()
	if err != nil {
		return nil, err
	}
	if err := validateProjectSlug(p.ProjectID); err != nil {
		return nil, err
	}
	in := p.Brief
	// The PAIR, before the write. Each column validates independently at the edge, so nothing
	// upstream can see that `(paid-marketing, "Registration Push")` or `(email, "")` is not a
	// brief the product has. Migration 000030's CHECK refuses both, but a constraint violation is
	// SQLSTATE 23514 -- unclassified by the repository -- so it would reach the caller as a 500
	// for a request that is merely invalid. Answering here makes it the 400 it is.
	if perr := briefIdentityPairProblem(deliveryTypeOrPaid(in.DeliveryType), derefStr(in.Stage)); perr != nil {
		return nil, mapBriefErr(perr)
	}
	b := &model.CampaignBrief{
		ProjectID:   p.ProjectID,
		ProgramType: model.ProgramType(in.ProgramType),
		EventSlug:   in.EventSlug,
		// Defaulted here rather than at the column, because the column's default exists to backfill
		// rows written before 000030 -- it must not also quietly absorb a NEW brief whose caller
		// forgot to say which surface it belongs to. An omitted value means paid for the same
		// reason it does on the read: paid was the only surface that could save one.
		DeliveryType: deliveryTypeOrPaid(in.DeliveryType),
		Stage:        derefStr(in.Stage),
		URL:          strVal(in.URL),
		Platforms:    marshalStrings(in.Platforms),
		EventDetails: marshalAny(in.EventDetails),
		Copy:         marshalAny(in.Copy),
		Keywords:     marshalAny(in.Keywords),
		Targeting:    marshalAny(in.Targeting),
		// A nil actor — no bearer token, or claims this service could not decode — is
		// stored as NULL rather than rejected: losing the attribution is bad, refusing
		// the write because of it is worse. attributedActor logs it so the loss is at
		// least visible. See model.CampaignBrief.CreatedBy.
		CreatedBy: attributedActor(ctx, "create brief"),
	}
	if serr := eventDetailsSourceTextTooLong(b.EventDetails); serr != nil {
		return nil, serr
	}
	// The index message co-commits with the row (see briefIndexPayload); the relay delivers it.
	created, err := briefRepo.CreateBrief(ctx, b, s.briefIndexPayload(indexer.ActionCreated))
	if err != nil {
		return nil, mapBriefErr(err)
	}
	return briefResult(created), nil
}

// briefIndexPayload builds the outbox payload for a brief write. It is passed INTO the repo so
// the message is enqueued in the same transaction as the row, giving every brief mutation ONE
// ordered sequence per resource.
//
// This is what makes archival safe. When some writes published directly after commit and only
// the archive went through the outbox, the two paths could not be ordered against each other: a
// replace could commit, stall before its publish, and land its update AFTER the archive had been
// replayed and retired — resurrecting a deleted brief in the index. The publisher's per-object
// lock could not prevent it, being process-local and only ordering calls as they arrive.
//
// NO bearer token is serialized. The outbox is JSONB retained for audit with no pruning, so
// storing the caller's JWT would persist a live credential indefinitely; the relay stamps a
// service credential at publish time instead.
// campaignIndexPayload mirrors briefIndexPayload for campaign writes made on the REQUEST path
// (update, status toggle). The orchestrator has its own copy for its async dispatch writes.
func (s *BriefService) campaignIndexPayload(action string) domain.CampaignIndexPayloadFunc {
	if s.indexingIsDisabled() {
		return nil
	}
	return func(c *model.Campaign) ([]byte, error) {
		return CampaignIndexPayload(action, c)
	}
}

func (s *BriefService) briefIndexPayload(action string) domain.IndexPayloadFunc {
	// Indexing DELIBERATELY disabled (NATS_URL="") enqueues nothing: the row could never be
	// delivered and is never pruned, so writing one is unbounded growth with no upside.
	//
	// Gated on the CONFIG flag, never on IndexerIsNoop(): a Noop publisher also appears when the
	// broker is temporarily UNREACHABLE, and skipping the enqueue then would permanently lose
	// every write made by a pod that started during a broker restart. A missing CREDENTIAL is
	// likewise not covered — both are transient states whose rows are real work.
	if s.indexingIsDisabled() {
		return nil
	}
	return func(b *model.CampaignBrief) ([]byte, error) {
		return BriefIndexPayload(action, b)
	}
}

// FindBrief returns the saved brief for one event slug ON ONE SURFACE AND STAGE, or 404 when that
// send has none.
//
// This is the "have I already generated a brief for this event?" lookup. The UI derives the
// slug from a pasted event URL and calls this BEFORE generating: a 200 returns the stored
// brief (with its AI-generated copy/keywords/targeting, plus any edits made since), and a
// 404 means THIS SEND has no brief yet, so one should be generated. Since 000030 widened the key
// it no longer means the event has none at all: the same event may already carry a paid brief and
// other stages of its email series, each addressable on its own.
//
// A 404 is an ORDINARY outcome, not a failure — first-time generation is the common case.
// This endpoint never generates or mutates anything; regenerating is an explicit
// update-brief call, so a marketer's edits to the AI output are never silently clobbered.
func (s *BriefService) FindBrief(ctx context.Context, p *briefs.FindBriefPayload) (*briefs.Brief, error) {
	briefRepo, _, _, _, err := s.ready()
	if err != nil {
		return nil, err
	}
	// Goa applies the design's defaults, so an omitted pair arrives as ("paid-marketing", "") --
	// the identity every caller predating 000030 meant, since paid was the only surface whose
	// brief could be saved. Passed through rather than re-defaulted here so there is one place
	// that decides what an omitted delivery type means.
	//
	// The pair is checked on the READ too, and the reason is specific to a lookup: no brief can
	// ever carry an impossible pair, so the query is guaranteed to miss and the caller would be
	// told 404 -- "no such brief" -- about an identity that could not name a brief in the first
	// place. That is a true statement and a useless one; it sends a caller looking for a missing
	// row instead of at the request it sent. 400 says which part is wrong.
	// Normalized ONCE, and the same value is both validated and queried. An earlier revision
	// normalized only for the validation and then passed the raw `p.DeliveryType` to the query, so
	// a direct Go caller with the zero value passed the check and then asked the database for
	// `delivery_type = ''` -- which matches nothing, because 000030 backfills every pre-existing
	// row to `paid-marketing`. The caller got a 404 for a paid brief sitting right there. Only a
	// direct caller could reach it, since Goa applies the design default first, and the live test
	// missed it by seeding a zero-valued row rather than a migrated one.
	// `deliveryTypeOrPaid` defaults a NIL pointer, and `FindBriefPayload.DeliveryType` is a plain
	// string -- `&p.DeliveryType` is never nil -- so it cannot do the job here. The ZERO VALUE is
	// what needs defaulting on this path, for the same reason: paid was the only surface whose
	// brief could be saved before 000030, so "unsaid" means paid.
	deliveryType := model.DeliveryType(p.DeliveryType)
	if deliveryType == "" {
		deliveryType = model.DeliveryPaidMarketing
	}
	if perr := briefIdentityPairProblem(deliveryType, p.Stage); perr != nil {
		return nil, mapBriefErr(perr)
	}
	b, err := briefRepo.FindBriefByEventSlug(ctx, p.ProjectID, p.EventSlug, deliveryType, p.Stage)
	if err != nil {
		return nil, mapBriefErr(err)
	}
	return briefResult(b), nil
}

func (s *BriefService) GetBrief(ctx context.Context, p *briefs.GetBriefPayload) (*briefs.Brief, error) {
	briefRepo, _, _, _, err := s.ready()
	if err != nil {
		return nil, err
	}
	b, err := briefRepo.GetBrief(ctx, p.ProjectID, p.BriefID)
	if err != nil {
		return nil, mapBriefErr(err)
	}
	return briefResult(b), nil
}

func (s *BriefService) UpdateBrief(ctx context.Context, p *briefs.UpdateBriefPayload) (*briefs.Brief, error) {
	ctx, xs := s.withIndexSync(ctx, p != nil && p.XSync, "update-brief")
	res, err := s.updateBrief(ctx, p)
	return xs.finishBrief(ctx, res, err)
}

func (s *BriefService) updateBrief(ctx context.Context, p *briefs.UpdateBriefPayload) (*briefs.Brief, error) {
	briefRepo, _, _, _, err := s.ready()
	if err != nil {
		return nil, err
	}
	version, err := parseBriefIfMatch(p.IfMatch)
	if err != nil {
		return nil, err
	}
	in := p.Brief
	b := &model.CampaignBrief{
		ID:          p.BriefID,
		ProjectID:   p.ProjectID,
		ProgramType: model.ProgramType(in.ProgramType),
		EventSlug:   in.EventSlug,
		// Passed as ASSERTIONS, not as values to write: replaceBriefQuery omits both columns
		// because they are identity under 000030's key. ReplaceBrief compares them against the
		// stored row and rejects a change, since silently dropping them returned 200 with the
		// old values -- telling a caller its change had landed when it had not.
		//
		// The POINTERS go through untouched. Defaulting or dereferencing here would destroy the
		// distinction the wire draws: an omitted `stage` means "I am not touching the identity",
		// while an explicit `"stage": ""` means "move this to the paid stage" -- a real request
		// that must be REFUSED rather than ignored. Flattening both to "" answered the second
		// one with a 200 and no change.
		AssertDeliveryType: assertedDeliveryType(in.DeliveryType),
		AssertStage:        in.Stage,
		URL:                strVal(in.URL),
		Platforms:          marshalStrings(in.Platforms),
		EventDetails:       marshalAny(in.EventDetails),
		Copy:               marshalAny(in.Copy),
		Keywords:           marshalAny(in.Keywords),
		Targeting:          marshalAny(in.Targeting),
		// Only updated_by moves on an edit; created_by is untouched by the UPDATE and
		// keeps naming the original author.
		UpdatedBy: attributedActor(ctx, "update brief"),
	}
	if serr := eventDetailsSourceTextTooLong(b.EventDetails); serr != nil {
		return nil, serr
	}
	updated, uerr := briefRepo.ReplaceBrief(ctx, b, version, s.briefIndexPayload(indexer.ActionUpdated))
	if uerr != nil {
		return nil, mapBriefErr(uerr)
	}
	return briefResult(updated), nil
}

func (s *BriefService) ApproveBrief(ctx context.Context, p *briefs.ApproveBriefPayload) (*briefs.Brief, error) {
	ctx, xs := s.withIndexSync(ctx, p != nil && p.XSync, "approve-brief")
	res, err := s.approveBrief(ctx, p)
	return xs.finishBrief(ctx, res, err)
}

func (s *BriefService) approveBrief(ctx context.Context, p *briefs.ApproveBriefPayload) (*briefs.Brief, error) {
	briefRepo, _, _, _, err := s.ready()
	if err != nil {
		return nil, err
	}
	version, err := parseBriefIfMatch(p.IfMatch)
	if err != nil {
		return nil, err
	}
	b, aerr := briefRepo.Approve(ctx, p.ProjectID, p.BriefID, attributedActor(ctx, "approve brief"), version, s.briefIndexPayload(indexer.ActionUpdated))
	if aerr != nil {
		return nil, mapBriefErr(aerr)
	}
	return briefResult(b), nil
}

func (s *BriefService) DeleteBrief(ctx context.Context, p *briefs.DeleteBriefPayload) error {
	ctx, xs := s.withIndexSync(ctx, p != nil && p.XSync, "delete-brief")
	if err := s.deleteBrief(ctx, p); err != nil || xs == nil {
		return err
	}
	return xs.finish(ctx, nil, p.BriefID, nil)
}

func (s *BriefService) deleteBrief(ctx context.Context, p *briefs.DeleteBriefPayload) error {
	briefRepo, _, _, _, err := s.ready()
	if err != nil {
		return err
	}
	// ArchiveBrief RETURNS the archived row, so the published document is exactly what was
	// committed. Reading separately would race a concurrent ReplaceBrief/Approve landing
	// between the read and the archive: the archive would apply to the newer row while the
	// index received the older snapshot, with a hand-incremented version that never existed.
	// The index message is built INSIDE the archive transaction and co-committed to the
	// outbox, so a dropped publish is recoverable by the relay. Archiving is terminal: without
	// this, one lost message leaves the brief searchable forever.
	_, aerr := briefRepo.ArchiveBrief(ctx, p.ProjectID, p.BriefID, attributedActor(ctx, "archive brief"), s.briefIndexPayload(indexer.ActionDeleted))

	// Scrub the wizard sessions' personal data. The archive above is SOFT, so without this a
	// brief the operator deleted left its free-text `chat_history`, the operator's own
	// guidance, the generated bodies and the actor blobs in `wizard_sessions` indefinitely --
	// a store of personal data with no TTL, no purge job and no deletion path.
	//
	// It runs on exactly two outcomes: the archive SUCCEEDED, or it reported ErrNotFound.
	//
	// ErrNotFound is the RECOVERY path. The archive's status guard means a brief archived by an
	// earlier attempt answers ErrNotFound forever, so returning on it would make a scrub that
	// failed once -- a cancelled request, a transient database error -- unrepairable through
	// the API, because every retry would stop above this line. Re-issuing the delete retries
	// the scrub, and the statement is idempotent (its WHERE skips already-scrubbed rows), so
	// the repeat costs nothing when there is nothing to do.
	//
	// Any OTHER archive error must not scrub, and the distinction is not pedantic: a rolled-back
	// transaction or a transient failure leaves the brief LIVE. Scrubbing there would destroy
	// the transcript, the operator's guidance and the generated bodies of a brief that was never
	// deleted -- the caller sees the delete fail, goes on using the brief, and the wizard work
	// is silently gone. ErrNotFound is the only failure that PROVES the brief is not live.
	//
	// Still BEST-EFFORT and still outside the archive transaction: the brief is already
	// deleted from the operator's point of view, and failing the whole delete because the
	// scrub could not run would leave them unable to delete at all. A failure is logged at
	// ERROR, because unscrubbed personal data is a real outcome, not noise -- and the log line
	// names the retry.
	//
	// Snapshot under the read lock -- `SetWizardBackend` writes this field on the startup
	// path, so reading it directly is a data race the detector flags.
	briefIsGone := aerr == nil || errors.Is(aerr, domain.ErrNotFound)
	if sessions, _, _ := s.wizardDeps(); sessions != nil && briefIsGone {
		if n, serr := sessions.ScrubSessionsForBrief(ctx, p.ProjectID, p.BriefID); serr != nil {
			slog.ErrorContext(ctx, "could not scrub wizard-session personal data for a deleted brief; "+
				"re-issue the delete to retry the scrub",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "error", safeErrSummary(serr))
		} else if n > 0 {
			slog.InfoContext(ctx, "scrubbed wizard-session personal data for a deleted brief",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "sessions", n)
		}
	}
	// The email configuration holds the same kind of data -- the operator's instruction, a
	// reply-to address, the copy and the actor blobs -- and is scrubbed on the same two outcomes,
	// for the same reasons, best-effort and logged the same way.
	if configs, _, _ := s.emailConfigDeps(); configs != nil && briefIsGone {
		if n, serr := configs.ScrubForBrief(ctx, p.ProjectID, p.BriefID); serr != nil {
			slog.ErrorContext(ctx, "could not scrub email-configuration personal data for a deleted brief; "+
				"re-issue the delete to retry the scrub",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "error", safeErrSummary(serr))
		} else if n > 0 {
			slog.InfoContext(ctx, "scrubbed email-configuration personal data for a deleted brief",
				"project_id", p.ProjectID, "brief_id", p.BriefID)
		}
	}

	if aerr != nil {
		return mapBriefErr(aerr)
	}
	return nil
}

// ─── Campaigns ───

func (s *BriefService) CreateCampaigns(ctx context.Context, p *briefs.CreateCampaignsPayload) (*briefs.JobCreateResponse, error) {
	return s.createCampaigns(ctx, p, false)
}

// createCampaigns is CreateCampaigns with StartOptions.RequireFresh, which is not in the API: only
// staging an email configuration sets it.
func (s *BriefService) createCampaigns(ctx context.Context, p *briefs.CreateCampaignsPayload, requireFresh bool) (*briefs.JobCreateResponse, error) {
	briefRepo, _, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	// Campaign creation stamps project_id into the campaign name (the attribution join
	// key) AND uses it as the exact-match key for the connection lookup at dispatch, so
	// a UUID-scoped request would break the slug-based attribution join and never match
	// a slug-keyed connection. Reject a non-slug scope up front; every dispatcher then
	// receives a guaranteed-canonical slug.
	if err := validateProjectSlug(p.ProjectID); err != nil {
		return nil, err
	}
	brief, err := briefRepo.GetBrief(ctx, p.ProjectID, p.BriefID)
	if err != nil {
		return nil, mapBriefErr(err)
	}
	if brief.Status != model.BriefApproved {
		return nil, &briefs.BadRequestError{Code: "400", Message: "brief must be approved before creating campaigns"}
	}
	if len(p.Input.Platforms) == 0 {
		// Reject an empty platform set: it would create a job with zero dispatches
		// that instantly aggregates to "succeeded" — a meaningless no-op job.
		return nil, &briefs.BadRequestError{Code: "400", Message: "at least one platform is required"}
	}
	platforms := make([]model.Provider, 0, len(p.Input.Platforms))
	seen := make(map[model.Provider]struct{}, len(p.Input.Platforms))
	for _, pl := range p.Input.Platforms {
		prov := model.Provider(pl)
		if !prov.Valid() {
			return nil, &briefs.BadRequestError{Code: "400", Message: "unknown platform: " + pl}
		}
		if _, dup := seen[prov]; dup {
			// Reject duplicates outright: dispatching the same platform twice would
			// create two paid upstream campaigns concurrently, only one of which the
			// (brief_id, platform)-unique persistence can record.
			return nil, &briefs.BadRequestError{Code: "400", Message: "duplicate platform: " + pl}
		}
		// The channel must match the SURFACE the brief was authored for. `delivery_type` is part of
		// a brief's identity under 000030, and a brief carries content specific to its channel:
		// RSA headlines and a keyword list on paid, a subject and preheader on email. Without this,
		// an email brief could launch paid ads and a paid brief could stage a HubSpot send -- each
		// dispatching content the platform has no field for, and each recording a campaign row
		// against a brief that never meant it.
		//
		// Checked here rather than in the orchestrator because this is where the caller's choice
		// arrives and where a 400 is the right answer. An empty Kind() is unreachable: `Valid()` is
		// defined in terms of Kind(), so a provider that classifies as nothing is already rejected
		// above.
		if want := deliveryChannelKind(brief.DeliveryType); prov.Kind() != want {
			return nil, &briefs.BadRequestError{
				Code: "400",
				Message: fmt.Sprintf("platform %s is a %s channel, but this brief was authored for %s; "+
					"create the campaign from a brief on that surface instead", pl, prov.Kind(), brief.DeliveryType),
			}
		}
		seen[prov] = struct{}{}
		platforms = append(platforms, prov)
	}
	if p.Input.NewVersion {
		// Refused for the whole request, before a job exists, rather than per platform after
		// the 202: a provider that reuses campaigns by name would bind the "new" campaign to the
		// existing one upstream, and that is only knowable here as a property of the provider.
		for _, prov := range platforms {
			if !model.ProviderSupportsSlotVersions(prov) {
				return nil, &briefs.BadRequestError{Code: "400", Message: fmt.Sprintf(
					"new_version is not supported for %s yet; omit new_version to retry the existing campaign", prov)}
			}
		}
	}
	expected, err := expectedSlotVersions(p.Input.NewVersion, p.Input.ExpectedSlotVersions, platforms)
	if err != nil {
		return nil, err
	}
	labels, err := campaignLabels(p.Input.FunnelStage, p.Input.Tactic, platforms)
	if err != nil {
		return nil, err
	}
	config := marshalAny(p.Input.Config)
	// The create-time `bidding` object exists only on the platforms that implement it; on any
	// other selected platform it is refused rather than silently ignored.
	if err := refuseUnsupportedBidding(platforms, config); err != nil {
		return nil, err
	}
	// Google Ads inputs that name a resource on the shared account (audiences, user lists,
	// custom segments, shared sets) need the narrower global_marketing_ops role, which the
	// gateway cannot check because the input is in the body. Before PreflightCreate, so a
	// refused caller costs no upstream read.
	if err := s.requireMarketingOpsForSharedAccountInputs(ctx, p.ProjectID, platforms, config); err != nil {
		return nil, err
	}
	// Refuse a request that can never produce what it asks for BEFORE the job exists. Dispatch
	// runs after the 202 and reports every failure as one opaque job error, so a request shape
	// that is knowably unsatisfiable (an A/B test on an email that sends by recipients' time
	// zones) is only actionable here, where a typed 409 reaches the caller. Fail-open: the
	// orchestrator turns only a recognised sentinel into a refusal and ignores anything else.
	//
	// The brief rides on the context so a check that depends on it (X's tweet text, composed with
	// the brief's destination URL exactly as the job will compose it) refuses here too.
	if err := orch.PreflightCreate(model.WithCreatePreflightBrief(ctx, brief), p.ProjectID, platforms, config); err != nil {
		return nil, mapBriefErr(err)
	}
	// The brief-dependent half (Microsoft's per-ad-group display URL, #613 review): local, so it
	// runs after the config-only checks and refuses only a config the brief makes invalid.
	if err := orch.PreflightCreateBrief(ctx, p.ProjectID, platforms, brief, config); err != nil {
		return nil, mapBriefErr(err)
	}
	// Pass the version we just observed as 'approved'. Start gates job creation on
	// the brief still being approved at this exact version, so a concurrent replace
	// (which resets it to draft, bumping version) or archive committing between this
	// read and job creation makes Start fail (domain.ErrStaleApproval → 409) rather
	// than launching paid campaigns from a stale "approved" snapshot.
	//
	// NewVersion is what separates "make another campaign" from "retry the one I asked for":
	// without it a repeat create is idempotent and returns the campaign the slot already has.
	//
	// ExpectedSlotVersions is the compare-and-set that keeps a new_version request from creating
	// twice, and Labels are what a newly claimed campaign is labelled with (cs-1).
	jobID, err := orch.StartWithOptions(ctx, brief, brief.Version, platforms, config, StartOptions{
		NewVersion: p.Input.NewVersion, ExpectedSlotVersions: expected, Labels: labels,
		RequireFresh: requireFresh,
	})
	if err != nil {
		return nil, mapBriefErr(err)
	}
	queued := "queued"
	return &briefs.JobCreateResponse{JobID: jobID, Status: queued, Platforms: p.Input.Platforms}, nil
}

func (s *BriefService) GetCampaign(ctx context.Context, p *briefs.GetCampaignPayload) (*briefs.Campaign, error) {
	_, campaignRepo, _, _, err := s.ready()
	if err != nil {
		return nil, err
	}
	c, err := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if err != nil {
		return nil, mapBriefErr(err)
	}
	return campaignResult(c), nil
}

// AdoptCampaign binds a campaign that ALREADY exists on the ad platform to a brief, without
// creating anything upstream.
//
// It CONFIRMS the campaign exists under the project's own connection, then persists a row
// pointing at it — never the reverse. A row that claims an upstream campaign is treated as
// provisioned by every other handler here: the toggle pauses it, the metrics reader reads it,
// the deleter retires it. Binding an unverified id aims all three at whatever campaign happens
// to carry it, which on an ad platform is somebody's live paid spend.
func (s *BriefService) AdoptCampaign(ctx context.Context, p *briefs.AdoptCampaignPayload) (*briefs.Campaign, error) {
	ctx, xs := s.withIndexSync(ctx, p != nil && p.XSync, "adopt-campaign")
	res, err := s.adoptCampaign(ctx, p)
	return xs.finishCampaign(ctx, res, err)
}

func (s *BriefService) adoptCampaign(ctx context.Context, p *briefs.AdoptCampaignPayload) (*briefs.Campaign, error) {
	briefRepo, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	// Slug-only, for the same reason as CreateCampaigns: project_id is the exact-match key
	// for the connection lookup that scopes the platform read to this project's ad account.
	if verr := validateProjectSlug(p.ProjectID); verr != nil {
		return nil, verr
	}
	platform := model.Provider(p.Platform)
	if !platform.Valid() {
		return nil, &briefs.BadRequestError{Code: "400", Message: "unknown platform: " + p.Platform}
	}
	// MinLength(1) rejects "" but not " ", and a whitespace-only id reaches the platform as an
	// effectively empty filter — see LookupPlatformCampaign for why that is dangerous.
	//
	// TrimSpace DETECTS the blank; it does not rewrite the id. The value forwarded is the
	// caller's, verbatim. Google Ads treats padding as malformed on purpose
	// (canonicalCampaignID has no TrimSpace, deliberately: " 123 " is not a spelling that
	// API produces, and accepting it turns "this id is malformed" into "this id is campaign
	// 123"). Trimming here would silently undo that refusal one layer up and adopt a campaign
	// off an id the adapter had already judged unsafe to resolve.
	platformCampaignID := p.PlatformCampaignID
	if strings.TrimSpace(platformCampaignID) == "" {
		return nil, &briefs.BadRequestError{Code: "400", Message: "platform_campaign_id is required"}
	}
	// account_id (#581): adopt a LinkedIn campaign from an account the LF system row addresses.
	// Refused before the brief is read and before anything is sent unless the platform is
	// LinkedIn, the flag is on and the caller holds global_marketing_ops: the gateway admits every
	// campaign_manager (executive directors included) to this route and cannot see a body field.
	accountID, aerr := s.adoptionAccount(ctx, p, platform)
	if aerr != nil {
		return nil, aerr
	}
	// Load the brief first: one that does not exist, or belongs to another project, must 404
	// before the platform is contacted, so adoption cannot be an oracle for which campaign ids
	// exist on an account the caller cannot otherwise see.
	brief, berr := briefRepo.GetBrief(ctx, p.ProjectID, p.BriefID)
	if berr != nil {
		return nil, mapBriefErr(berr)
	}
	// Same gate as create: adoption must not be the way around approval.
	if brief.Status != model.BriefApproved {
		return nil, &briefs.BadRequestError{Code: "400", Message: "brief must be approved before adopting campaigns"}
	}

	// The same surface rule `CreateCampaigns` enforces, because adoption is the OTHER way a
	// campaign gets bound to a brief. Without it an email brief could acquire a paid campaign row
	// through this endpoint -- the identity invariant honoured on one path and not the other, which
	// is the more dangerous shape, since whoever added the first check would reasonably assume it
	// covered the model.
	//
	// BEFORE the upstream lookup, deliberately: a mismatch is answerable from what is already in
	// hand, and asking the ad platform about a campaign this brief could never adopt spends a round
	// trip to reach the same 400.
	if want := deliveryChannelKind(brief.DeliveryType); platform.Kind() != want {
		return nil, &briefs.BadRequestError{
			Code: "400",
			Message: fmt.Sprintf("platform %s is a %s channel, but this brief was authored for %s; "+
				"adopt the campaign from a brief on that surface instead", p.Platform, platform.Kind(), brief.DeliveryType),
		}
	}

	// Preflight: check if this brief already has a campaign on this platform. If it does,
	// return the deterministic 409 conflict immediately without contacting the platform.
	// Only if no campaign exists (ErrNotFound) do we proceed to verify the upstream campaign.
	// This ensures that an occupied brief returns 409 even if the platform is unreachable or slow.
	// Fail fast on a brief whose EVERY adoptable slot is already taken, and only then.
	//
	// Two properties are in tension here and both are worth keeping. An occupied brief must
	// answer a deterministic 409 rather than a 503 that a platform outage could produce —
	// which argues for checking before the network call. But the slot this campaign will
	// occupy is established from what the PLATFORM reports, so a pre-check has to GUESS it.
	// An earlier version guessed VariantDefault and refused a Demand Gen adoption onto any
	// brief that merely had a Search campaign; those are different slots and the insert
	// would have accepted it.
	//
	// The resolution is to pre-check only what needs no guess: if every variant this
	// platform can adopt into is occupied, the answer is 409 whatever the lookup returns.
	// Anything less is left to the variant-aware check after the lookup, which knows the
	// real slot.
	// An exact repeat of an adoption from the LF system row that already succeeded answers the
	// bound campaign, without contacting LinkedIn (#581). Only on this path: the project-connection
	// path keeps its published 409 for a second adopt. Every live campaign on the brief is
	// searched, not just the slot's latest version: after a new_version create the adopted row is
	// an older version, and GetCampaignByPlatform would answer only the newer one.
	if accountID != "" {
		live, lerr := campaignRepo.ListCampaignsForBrief(ctx, p.ProjectID, p.BriefID)
		if lerr != nil {
			return nil, mapBriefErr(lerr)
		}
		for _, existing := range live {
			if existing != nil && existing.Platform == platform && sameSystemAdoption(existing, platformCampaignID, accountID) {
				return campaignResult(existing), nil
			}
		}
	}
	if occupied, cerr := allAdoptableSlotsOccupied(ctx, campaignRepo, p.ProjectID, p.BriefID, platform); cerr != nil {
		return nil, mapBriefErr(cerr)
	} else if occupied {
		return nil, &briefs.ConflictError{Code: "409", Message: "this brief already has a live campaign on that platform"}
	}

	lookupCtx := ctx
	if accountID != "" {
		lookupCtx = model.WithAdoptionAccount(ctx, accountID)
	}
	ref, lerr := orch.LookupPlatformCampaign(lookupCtx, p.ProjectID, platform, platformCampaignID)
	if lerr != nil {
		switch {
		case errors.Is(lerr, ErrAdoptionUnsupported):
			return nil, &briefs.BadRequestError{Code: "400", Message: "campaign adoption is not supported for this platform"}
		case errors.Is(lerr, ErrInvalidPlatformCampaignID):
			// A permanent input fault, not an unreachable platform: the adapter rejected the
			// id locally and issued no query, so the 503 below would tell the caller to retry
			// something that can only ever fail. Not a 404 either — nothing was looked up.
			return nil, &briefs.BadRequestError{Code: "400", Message: "platform_campaign_id is not a valid campaign id for this platform"}
		case errors.Is(lerr, ErrPlatformCampaignAbsent):
			return nil, &briefs.NotFoundError{Code: "404", Message: "no such campaign exists on the ad platform under this project's connection"}
		case errors.Is(lerr, ErrCampaignAccountMismatch):
			// The platform answered and the campaign EXISTS — under an ad account other than
			// the one this project's connection is bound to. Not a 404: that would tell the
			// operator the campaign is missing and invite a duplicate of a live one. Not a 503
			// either: the answer is definite, and a retry is refused identically. Reached on
			// the platforms whose read is not wholly account-scoped by its request (Meta,
			// whose node read is by id alone) or whose answer names its account (Reddit, X);
			// Google and Microsoft scope the read to the account, so a foreign campaign is
			// simply absent there. Both account ids stay server-side.
			slog.WarnContext(ctx, "campaign adoption refused: the campaign belongs to a different ad account than the project's connection",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "platform", platform,
				"platform_campaign_id", platformCampaignID)
			if accountID != "" {
				return nil, &briefs.ConflictError{Code: "409", Message: "that campaign belongs to a different ad account than account_id"}
			}
			return nil, &briefs.ConflictError{Code: "409", Message: "that campaign belongs to a different ad account than this project's connection; adoption can only bind a campaign in the project's own connected ad account"}
		case errors.Is(lerr, domain.ErrAdoptionCampaignTypeUnsupported):
			// Definite and permanent: the campaign exists, live, in the project's own account,
			// and is a type this service has no slot for. Never 404 (a duplicate of a live
			// campaign would follow) and never 503 (nothing a retry can change).
			slog.WarnContext(ctx, "campaign adoption refused: the campaign is of a type this service cannot adopt",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "platform", platform,
				"platform_campaign_id", platformCampaignID)
			msg := "that campaign is of a type this service cannot adopt on this platform"
			if platform == model.ProviderMicrosoftAds {
				msg = "adoption supports Microsoft Search campaigns only; that campaign is of another type"
			}
			return nil, &briefs.ConflictError{Code: "409", Message: msg}
		case errors.Is(lerr, domain.ErrServiceDefect):
			// ABOVE every connection arm below, for the reason given on the metrics branch:
			// the fault is in a request THIS SERVICE constructed, so "repair the connection"
			// and "connect your own ad account" both name a remedy nobody here can apply.
			// Adoption resolves credentials through the same dispatcher path as metrics and
			// the toggle, so it reaches this sentinel the same way.
			slog.ErrorContext(ctx, "campaign adoption blocked by a defect in this service, not in the connection; a caller-fault status here would send an operator to audit a correct configuration",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "platform", platform,
				"reason", unusableConnectionReason(lerr))
			return nil, &briefs.InternalServerError{Code: "500", Message: "the campaign could not be verified with the ad platform"}
		case errors.Is(lerr, domain.ErrAccountNotManagedByConnection):
			// #581: account_id named an account the LF system row cannot address (neither its
			// default nor a grant), refused before anything was sent. A caller fault.
			return nil, &briefs.BadRequestError{Code: "400", Message: "account_id is neither the LF system LinkedIn account's default account nor one of its granted accounts"}
		case errors.Is(lerr, domain.ErrSystemConnectionMissing), errors.Is(lerr, domain.ErrSystemConnectionNotUsable):
			// Reachable ONLY through account_id (#581), the one adoption that resolves the LF
			// system row: a missing or broken LF row is an operator's fault, never the caller's,
			// so it is a 500 rather than "connect your own account" or a retryable 503.
			slog.ErrorContext(ctx, "campaign adoption from the LF system account blocked: the LF system connection is missing or unusable",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "platform", platform,
				"reason", unusableConnectionReason(lerr))
			return nil, &briefs.InternalServerError{Code: "500", Message: "the campaign could not be verified with the ad platform"}
		case accountID != "" && errors.Is(lerr, domain.ErrCredentialDecryptionFailed):
			// The LF system row failed AUTHENTICATED decryption (#581): a wrong or rotated
			// application key, or this one row's ciphertext corrupted. decryptConn wraps it
			// with this sentinel, not ErrConnectionNotUsable, so systemScoped does not add
			// ErrSystemConnectionNotUsable and the arm above misses it. Without this arm it
			// fell to the 503 default — promising a retry an operator's repair alone can make
			// good — and logged the error chain there. Same 500 as a broken LF row, and NO
			// error text, as on the metrics arm: domain.Encryptor is an interface whose
			// implementations may quote the ciphertext or key they failed on. The row named
			// is the LF system row, the one that failed, with the requester beside it.
			slog.ErrorContext(ctx, "campaign adoption from the LF system account blocked: the LF system connection's stored credentials could not be decrypted (key mismatch or corrupted row)",
				"project_id", model.SystemProjectID, "requested_by_project_id", p.ProjectID,
				"brief_id", p.BriefID, "platform", platform)
			return nil, &briefs.InternalServerError{Code: "500", Message: "the campaign could not be verified with the ad platform"}
		case errors.Is(lerr, domain.ErrAdoptionRequiresOwnConnection):
			// ABOVE every connection arm below, which would otherwise send an operator to
			// repair a connection that is working exactly as designed. Nothing is broken
			// here: the project simply has no ad account of its own, and adoption is the
			// one path where the shared LF account cannot stand in for one, because the
			// caller names an arbitrary campaign inside it rather than one this service
			// already has a project-scoped row for.
			//
			// The ErrSystemConnectionNotUsable arm above serves ONLY the account_id path (#581);
			// for an ordinary adoption it remains unreachable, unlike the
			// metrics and toggle paths above. Those resolve credentials with the LF system
			// fallback, so a defect in the LF row reaches their callers and needs a 500 aimed at
			// an operator. Adoption resolves the project scope ONLY (credsSource.resolveOwned),
			// so the LF row is never loaded, never validated and never decrypted on this path —
			// there is no such error to classify. An arm for it would be unreachable, and it
			// would also be wrong: it would answer a request whose remedy is "connect your own
			// ad account" with a 500 about a row the caller does not own and adoption would have
			// refused in perfect health. Any adopter added later must resolve the same way; see
			// service.CampaignAdopter.
			return nil, &briefs.ConflictError{Code: "409", Message: "this project has no ad-platform connection of its own — adoption can only bind a campaign through the project's own connection, not the shared LF account; connect the project's own ad account first"}
		case errors.Is(lerr, domain.ErrAccountNotSelected):
			// ABOVE the general arm, and wrapped ALONGSIDE it: a broad match placed first
			// swallows this and tells an operator whose credentials are fine to repair them.
			slog.WarnContext(ctx, "campaign adoption blocked: no ad account selected on the project's connection",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "platform", platform,
				"reason", unusableConnectionReason(lerr))
			return nil, &briefs.ConflictError{Code: "409", Message: "this project's ad-platform connection has no ad account selected — choose one from the connection's accounts endpoint and save it before adopting a campaign"}
		case errors.Is(lerr, domain.ErrConnectionNotUsable):
			// A 409, not the 503 below: the platform was never contacted and will not be until a
			// human edits the connection, so a retry would be a false promise. Logged with the
			// reason token, never the error — one condition behind it decodes a DECRYPTED blob.
			slog.WarnContext(ctx, "campaign adoption blocked: the project's connection is not usable",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "platform", platform,
				"reason", unusableConnectionReason(lerr))
			return nil, &briefs.ConflictError{Code: "409", Message: "this project's ad-platform connection is not ready — its stored credentials or provider settings need attention; repair the connection before adopting a campaign"}
		default:
			// Everything else is UNVERIFIABLE, not absent, and must not be reported as "no such
			// campaign" — the one answer an operator acts on by creating a duplicate. The
			// platform's error text stays server-side; it carries account ids.
			slog.WarnContext(ctx, "could not verify the campaign to adopt",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "platform", platform,
				"platform_campaign_id", platformCampaignID, "error", safeErrSummary(lerr))
			// "Could not be reached" would be FALSE for most of what lands here. The platform
			// is often reached and answers: an unhonoured id filter, an undecodable row, a
			// status outside the known set. Naming connectivity sends an operator to look at
			// the network when the response itself is the problem. What every case here does
			// share is that the campaign was not VERIFIED, which is also the only thing the
			// caller needs to know before retrying.
			return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "the campaign could not be verified with the ad platform"}
		}
	}

	// An adapter that could not establish the variant must not reach the insert: an empty
	// value would be normalised to 'default' by the repository and reintroduce exactly the
	// mis-slotting this carries the variant to prevent. This is a CONTRACT violation by the
	// adapter, not a caller fault, so it is a 500 — the caller can do nothing about it, and a
	// 4xx would send them to fix their own request.
	if strings.TrimSpace(ref.Variant) == "" {
		slog.ErrorContext(ctx, "adapter returned no variant for an adopted campaign; refusing to guess a slot",
			"project_id", p.ProjectID, "brief_id", p.BriefID, "platform", platform,
			"platform_campaign_id", platformCampaignID)
		return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "the campaign could not be verified with the ad platform"}
	}

	// THE occupancy check, for every variant. It lives here rather than before the platform
	// call because the slot is only known once the platform has said what this campaign IS:
	// checking a guessed slot earlier refused a Demand Gen adoption onto a brief that merely
	// had a Search campaign, which the insert would have accepted.
	//
	// The repository remains the authority — it re-checks the slot under a per-slot lock it
	// shares with the dispatch claim, in the insert's own transaction — so this is an early
	// 409, not the guarantee itself.
	if _, cerr := campaignRepo.GetCampaignByPlatform(ctx, p.ProjectID, p.BriefID, platform, ref.Variant); cerr == nil {
		return nil, &briefs.ConflictError{Code: "409", Message: "this brief already has a live campaign on that platform"}
	} else if !errors.Is(cerr, domain.ErrNotFound) {
		return nil, mapBriefErr(cerr)
	}

	// Stamp the adoption marker HERE, on every platform, rather than trusting each adapter to
	// write it: it is the single source of the campaign's public `adopted` flag and of the
	// resume refusal's `campaign_adopted` reason (model.CampaignAdopted), and only LinkedIn's
	// adapter recorded it before. A blob that is not a JSON object is an adapter contract
	// violation, refused like the missing variant above rather than overwritten — overwriting
	// would discard the account provenance the mismatch guards read back.
	result, merr := model.MarkResultAdopted(ref.Result)
	if merr != nil {
		slog.ErrorContext(ctx, "adapter returned a provenance blob that is not a JSON object; refusing to bind the campaign",
			"project_id", p.ProjectID, "brief_id", p.BriefID, "platform", platform,
			"platform_campaign_id", platformCampaignID)
		return nil, &briefs.InternalServerError{Code: "500", Message: "the campaign could not be recorded"}
	}

	// ref.ID, not platformCampaignID: bind the id the PLATFORM reported. The two are equal on
	// every correct response — googleads.GetCampaign errors when its own filter comes back
	// unhonoured — so a platform that ever answers with a different campaign cannot have the
	// requested id written against its record.
	adopted, aerr := campaignRepo.AdoptCampaign(ctx, &model.Campaign{
		ProjectID:          p.ProjectID,
		BriefID:            p.BriefID,
		Platform:           platform,
		PlatformCampaignID: ref.ID,
		CampaignName:       ref.Name,
		// The adapter's provenance blob — for Google Ads, the customer id the campaign was
		// verified under, which the account-mismatch guards read back on every later toggle
		// and metrics read. An empty Result reads as "unknown" there and is waved through.
		// Carries the adoption marker stamped above.
		Result: result,
		// The slot this campaign actually occupies, established by the adapter from what the
		// PLATFORM reports the campaign is. Set explicitly rather than left to the column
		// default: the default is 'default', and defaulting is precisely the bug — an adopted
		// Demand Gen campaign filed under 'default' leaves the 'demand-gen' slot free, and the
		// next Demand Gen dispatch for this brief creates a SECOND paid campaign.
		Variant: ref.Variant,
		// Adoption is a write like any other, so it records who made it. Same nil handling
		// as CreateBrief: no decodable actor stores NULL rather than refusing the write.
		CreatedBy: attributedActor(ctx, "adopt campaign"),
		// The row's LIFECYCLE state, never the platform's ENABLED/PAUSED. "created" is exactly
		// true of an adopted campaign — it exists upstream, fully provisioned. A platform
		// literal would land outside every status predicate, and both default-deny.
		Status: model.CampaignStatusCreated,
		// The version approval was verified at. Re-checked under a row lock inside the insert's
		// transaction, because the check above happened before a 20-second platform lookup.
	}, brief.Version, s.campaignIndexPayload(indexer.ActionCreated))
	if aerr != nil {
		switch {
		case errors.Is(aerr, domain.ErrPlatformCampaignAlreadyBound):
			// Ahead of ErrConflict deliberately: naming the wrong resource here sends the
			// operator to inspect a brief that has no campaign, and the real second binding —
			// which can pause what this one enables — goes unnoticed.
			return nil, &briefs.ConflictError{Code: "409", Message: "that campaign is already bound to another brief; unbind it there before adopting it here"}
		case errors.Is(aerr, domain.ErrConflict):
			return nil, &briefs.ConflictError{Code: "409", Message: "this brief already has a live campaign on that platform"}
		}
		return nil, mapBriefErr(aerr)
	}
	slog.InfoContext(ctx, "adopted an existing platform campaign",
		"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", adopted.ID,
		"platform", platform, "platform_campaign_id", adopted.PlatformCampaignID)
	return campaignResult(adopted), nil
}

// adoptionAccount validates adopt-campaign's optional account_id (#581) and returns it trimmed,
// "" when absent. A present value must be non-blank, the platform LinkedIn, the deployment's
// LINKEDIN_ADS_ACCOUNT_SELECTION_ENABLED on, and the caller global_marketing_ops on the project.
func (s *BriefService) adoptionAccount(ctx context.Context, p *briefs.AdoptCampaignPayload, platform model.Provider) (string, error) {
	if p.AccountID == nil {
		return "", nil
	}
	accountID := strings.TrimSpace(*p.AccountID)
	switch {
	case accountID == "":
		return "", &briefs.BadRequestError{Code: "400", Message: "account_id must not be blank"}
	case platform != model.ProviderLinkedInAds:
		return "", &briefs.BadRequestError{Code: "400", Message: "account_id is accepted for linkedin-ads only"}
	case !linkedinAdoptionFromSystemEnabled():
		return "", &briefs.BadRequestError{Code: "400", Message: errLinkedInAdoptionFromSystemDisabled}
	}
	const named = "account_id"
	unavailable := &briefs.ConnServiceUnavailableError{Code: "503",
		Message: "could not verify the global_marketing_ops role that adopting with account_id requires; retry, or omit it"}
	forbidden := &briefs.ForbiddenError{Code: "403",
		Message: "adopting from the LF system LinkedIn account's ad accounts (account_id) requires the global_marketing_ops role on this project"}
	if err := s.requireGlobalMarketingOps(ctx, p.ProjectID, named, unavailable, forbidden); err != nil {
		return "", err
	}
	return accountID, nil
}

// sameSystemAdoption reports whether existing is the row an earlier adopt-campaign with the same
// campaign id and account_id bound (#581): adopted, the same upstream id, and the same recorded
// account. Anything else on the slot is the ordinary 409.
func sameSystemAdoption(existing *model.Campaign, platformCampaignID, accountID string) bool {
	if existing == nil || existing.PlatformCampaignID != platformCampaignID || !model.CampaignAdopted(existing) {
		return false
	}
	var blob struct {
		AccountID string `json:"accountId"`
	}
	if err := json.Unmarshal(existing.Result, &blob); err != nil {
		return false
	}
	return strings.TrimSpace(blob.AccountID) == accountID
}

// allAdoptableSlotsOccupied reports whether EVERY slot this platform can adopt into is
// already taken on this brief. Only then can a 409 be returned before the platform is
// contacted, because only then is the answer independent of which slot the campaign turns
// out to occupy.
//
// A repository error other than not-found is returned rather than swallowed: an unanswered
// "is this slot free?" is not a no, and treating it as one would let a second campaign be
// adopted into an occupied slot.
func allAdoptableSlotsOccupied(ctx context.Context, repo domain.CampaignRepository, projectID, briefID string, platform model.Provider) (bool, error) {
	variants := model.AdoptableVariants(platform)
	if len(variants) == 0 {
		return false, nil
	}
	for _, v := range variants {
		_, err := repo.GetCampaignByPlatform(ctx, projectID, briefID, platform, v)
		switch {
		case errors.Is(err, domain.ErrNotFound):
			return false, nil // a free slot exists; the lookup decides which one is used
		case err != nil:
			return false, err
		}
	}
	return true, nil
}

// GetCampaignMetrics reads live performance metrics for a campaign directly from its ad
// platform. Unlike GetCampaign, this is a pure read: nothing is persisted, so there is no
// If-Match/version to check.
func (s *BriefService) GetCampaignMetrics(ctx context.Context, p *briefs.GetCampaignMetricsPayload) (*briefs.CampaignMetrics, error) {
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	existing, gerr := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	// Default when no window is specified by the caller is platform-aware, not a single
	// global constant: X Ads' stats endpoint caps queryable date ranges at 7 days per
	// request (internal/platform/twitter, internal/dispatch/twitter.go), so last_30_days
	// — otherwise the documented default — is unreachable for that platform and would
	// turn every omitted-window request into a guaranteed 400. See
	// defaultMetricsWindowFor and docs/knowledge/code/internal-service.md.
	window := defaultMetricsWindowFor(existing.Platform)
	if p.Window != nil {
		window = model.MetricsWindow(*p.Window)
		if !model.IsValidMetricsWindow(window) {
			return nil, &briefs.BadRequestError{Code: "400", Message: "window must be one of: today, yesterday, last_7_days, last_14_days, last_30_days, this_month, last_month"}
		}
	}
	m, merr := orch.ReadCampaignMetrics(ctx, p.ProjectID, existing.Platform, existing, window)
	if merr != nil {
		switch {
		case errors.Is(merr, ErrMetricsUnsupported):
			return nil, &briefs.BadRequestError{Code: "400", Message: "metrics reads are not supported for this campaign's platform"}
		case errors.Is(merr, ErrMetricsWindowUnsupported):
			// merr's wrapped detail (from the adapter) is logged server-side, not concatenated
			// into the client-facing message: an adapter error can carry internal detail (a
			// platform API's own error text, an allow-list of internal literals) that isn't
			// meant for an API client.
			slog.WarnContext(ctx, "campaign metrics window unsupported by platform",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform, "window", window, "error", safeErrSummary(merr))
			// Provide platform-specific guidance on window support (e.g., X Ads' 7-day limit)
			msg := "this window is not supported for the campaign's platform"
			if existing.Platform == model.ProviderTwitterAds {
				msg = "X Ads supports only today, yesterday, and last_7_days windows (API cap: 7-day queryable range)"
			}
			return nil, &briefs.BadRequestError{Code: "400", Message: msg}
		case errors.Is(merr, ErrCampaignNotProvisioned):
			return nil, &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet"}
		case errors.Is(merr, domain.ErrNoMetricsInWindow):
			// A successful read of nothing. Kept out of the 503 default deliberately: the
			// email channel stages a DRAFT, so this is what every read before the human
			// presses send looks like, and calling that an ad-platform outage would send an
			// operator to investigate a healthy integration. The message enumerates the
			// three indistinguishable causes rather than picking one, because the upstream
			// response genuinely cannot separate them.
			slog.InfoContext(ctx, "campaign metrics read returned no data for the window",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform, "window", string(window))
			return nil, &briefs.ConflictError{Code: "409", Message: noMetricsInWindowReason(existing.Platform)}
		case errors.Is(merr, domain.ErrCampaignProvenanceUnknown):
			// Split out from the general mismatch arm below, and placed ABOVE it: this row
			// does not name a tenant to be mismatched against, so "reconnect the original
			// account" tells the operator to point the connection back at a tenant that was
			// never recorded — an instruction they cannot follow, because there is nothing
			// to reconnect to. The only way to give the row a provenance is to re-dispatch
			// it, which is the state every campaign written before provenance tracking
			// existed is in.
			slog.WarnContext(ctx, "campaign metrics read blocked: campaign does not record which platform tenant it was created under",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform, "error", safeErrSummary(merr))
			return nil, &briefs.ConflictError{Code: "409", Message: "this campaign does not record which platform account it was created under, so its metrics cannot be resolved safely — it must be re-dispatched before it can be read"}
		case errors.Is(merr, ErrCampaignAccountMismatch):
			// The two customer ids stay server-side: which ad account a project is connected
			// to is connection configuration, not something a metrics reader needs told.
			//
			// The LOG is scrubbed too, for a separate reason. merr embeds
			// client.CustomerID(), which comes from the connection's account_id — a design
			// attribute with no Pattern, MaxLength, or charset constraint (unlike Meta's
			// act_<digits> or X's alphanumeric ids). This guard also runs BEFORE any request,
			// so the client's own validateAccountIDs has not executed for this instance yet.
			// The value reaching this line is therefore arbitrary operator-supplied text, and
			// safeErrSummary is what keeps it from being written verbatim into a log record.
			//
			// Worded "account" rather than "ad account" because this arm serves the EMAIL
			// channel as well, where the mismatch is a HubSpot portal and the operator has no
			// ad account to reconnect. Naming a thing they do not have turns a correct refusal
			// into an instruction they cannot follow. The toggle arm below keeps "ad account":
			// no email dispatcher implements a status toggle, so it genuinely is ads-only.
			slog.WarnContext(ctx, "campaign metrics read blocked: campaign belongs to a different platform account than the current connection",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform, "error", safeErrSummary(merr))
			return nil, &briefs.ConflictError{Code: "409", Message: "the campaign belongs to a different account than this project's current connection — reconnect the original account to read its metrics"}
		case errors.Is(merr, domain.ErrSystemConnectionNotUsable):
			// The project has no connection of its own and the LF system row it fell back to
			// is unusable. This arm must sit ABOVE both arms below, because systemScoped
			// WRAPS rather than replaces: errors.Is still reports ErrConnectionNotUsable (and
			// ErrAccountNotSelected where that applies), so a broad match would win and hand
			// back a 409 telling this caller to repair "this project's connection" — which
			// they do not have, and which names a scope they cannot address. That misdirection
			// is the entire reason the sentinel exists, so failing to inspect it here makes
			// the tag decorative.
			//
			// Nobody but an operator can act, so page one and tell the caller nothing
			// specific. The reason token is safe to log; the error itself is not, for the
			// reason spelled out at unusableConnectionReason.
			slog.ErrorContext(ctx, "the LF system connection is not usable; campaign metrics reads are failing for every project without its own connection",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform, "reason", unusableConnectionReason(merr))
			return nil, &briefs.InternalServerError{Code: "500", Message: "campaign metrics could not be read"}
		case errors.Is(merr, domain.ErrSystemConnectionMissing):
			// ABOVE the ErrNotFound arm below, which is wrapped ALONGSIDE this sentinel and
			// would otherwise win. Forced-system mode is on and the LF system row is not
			// installed for this provider: the project's own connection is what forced mode
			// ignores, so "connect it" is advice that cannot work, and the operator who must
			// install the LF row would never be paged. Their page, so 500 and an ERROR log —
			// the same treatment ErrSystemConnectionNotUsable gets above.
			slog.ErrorContext(ctx, "the LF system connection is not installed; campaign metrics reads are failing for every project while force-system mode is on",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform)
			return nil, &briefs.InternalServerError{Code: "500", Message: "campaign metrics could not be read"}
		case errors.Is(merr, domain.ErrNotFound):
			// The metrics half of LFXV2-3065. The toggle's arm carries the full reasoning;
			// repeated here only in summary because the two switches are read separately and a
			// bare "see the toggle" would send someone four hundred lines away.
			//
			// No connection row for (project, provider), and no shared system account either.
			// PERMANENT, so not the 503 default: nothing exists to retry against, and the fix
			// is to connect the platform rather than to wait.
			//
			// ABOVE the general ErrConnectionNotUsable arm for the same reason the
			// ErrAccountNotSelected arm above is: a broad match placed first would swallow it.
			slog.WarnContext(ctx, "campaign metrics read blocked: no connection configured for this project and provider",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform)
			return nil, &briefs.NotFoundError{Code: "404", Message: "this project has no connection for the campaign's channel; connect it before reading metrics"}
		case errors.Is(merr, domain.ErrCredentialDecryptionFailed):
			// Also the metrics half of LFXV2-3065, and 500 for the same reason given on the
			// toggle's arm: re-saving credentials repairs a corrupted row, but a wrong or
			// rotated key is an operator's repair, and GCM cannot tell the two apart from
			// here — so this arm must answer for the worse one.
			// Attributed to the row that failed rather than the requester, for the reason
			// given on the toggle's arm: a corrupt LF system row is one row, and logging the
			// caller's project would scatter it across every project that fell back to it.
			credentialProject := p.ProjectID
			if errors.Is(merr, domain.ErrSystemConnectionOrigin) {
				credentialProject = model.SystemProjectID
			}
			// NO error text on this arm, unlike its siblings. safeErrSummary normalises
			// non-graphic runes and truncates; it does NOT redact, and the chain here ends in
			// the Encryptor's own error. `domain.Encryptor` is an interface, so what that
			// error contains is not this package's to guarantee — an implementation is free
			// to quote the ciphertext or key material it failed on. The classification is
			// already complete without it: this arm fires only for a GCM authentication
			// failure, and the row and requester are named above, which is the whole
			// diagnosis a reader can act on.
			slog.ErrorContext(ctx, "campaign metrics read blocked: stored credentials could not be decrypted (key mismatch or corrupted row)",
				"project_id", credentialProject, "requested_by_project_id", p.ProjectID,
				"brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform)
			return nil, &briefs.InternalServerError{Code: "500", Message: "campaign metrics could not be read"}

		case errors.Is(merr, domain.ErrServiceDefect):
			// ABOVE every connection arm below. This service built a request the platform
			// refused, so nothing the caller or the operator owns is broken — and each arm
			// below would tell one of them otherwise. The general 409 says "repair the
			// connection"; the account arm says "select an account". Both are actionable and
			// provably useless here, which is the precise failure the reason sentinel behind
			// this one (ErrTokenRequestRejected) was split out to retire.
			//
			// A 500, and an ERROR log that pages us: this is our defect, and the only person
			// who can act on it reads the log, not the response. The response says nothing
			// specific because there is nothing the caller can do with specifics.
			//
			// The reason token is safe to log and the error is not, for the reason spelled
			// out at unusableConnectionReason.
			slog.ErrorContext(ctx, "campaign metrics read blocked by a defect in this service, not in the connection; a caller-fault status here would send an operator to audit a correct configuration",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform, "reason", unusableConnectionReason(merr))
			return nil, &briefs.InternalServerError{Code: "500", Message: "campaign metrics could not be read"}

		case errors.Is(merr, domain.ErrAccountNotSelected):
			// Split out from the general unusable-connection arm below, and placed ABOVE it,
			// because ErrAccountNotSelected is always wrapped alongside ErrConnectionNotUsable
			// — a broad match would swallow it and the caller would be told "select an account
			// or repair the credentials" for a connection whose credentials are fine.
			//
			// The distinction is carried in the MESSAGE, not a separate field: ConflictError is
			// a shared Goa type with exactly code and message (design/brief.go), so there is no
			// machine-readable reason to populate without changing a type every 409 in this
			// service returns. The reason token still reaches operators through the log.
			//
			// The message names no accounts endpoint, even though two now exist
			// (design/connection.go: list-google-ads-accounts and list-meta-ads-accounts).
			// Naming one would mean naming the RIGHT one per provider, and the set that can
			// reach this arm — every provider whose ToggleStatus/ReadMetrics credential
			// resolution tags ErrAccountNotSelected, which is most of them and grows as
			// adapters adopt the shared resolver — largely does not overlap the two with
			// discovery routes. (Meta has a route and cannot reach this arm at all: its
			// toggle and metrics reads address the campaign node by id and never require an
			// account.) Grep the sentinel in internal/dispatch for the current set rather
			// than trusting a list here; an earlier revision enumerated four providers and
			// went stale the moment LinkedIn adopted the helper. So a per-provider remedy
			// string would be mostly dead wording, and getting it wrong sends an operator to
			// a route that does not exist, which is a worse remedy than none. Saving the id
			// directly works on every provider, so that is what it says.
			slog.WarnContext(ctx, "campaign metrics read blocked: no ad account selected on the project's connection",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform, "reason", unusableConnectionReason(merr))
			return nil, &briefs.ConflictError{Code: "409", Message: "this project's ad-platform connection has no ad account selected — save an ad account id on the connection before reading metrics"}
		case errors.Is(merr, domain.ErrConnectionNotUsable):
			// Everything else that makes the connection unusable: inactive, credentials
			// absent/incomplete/malformed, provider config invalid. The platform was never
			// contacted and never will be until a human edits the connection, so the 503 below
			// would be a false promise — it tells the caller to retry a request that cannot
			// succeed with time alone.
			//
			// "channel", not "ad platform": HubSpot's resolveHubSpotClient tags the same three
			// reasons (inactive, credentials undecodable, credentials incomplete) with this
			// sentinel, so an email connection reaches this arm too — naming an ad platform
			// would send that caller to check a system they never connected.
			//
			// Logged with the fixed reason token rather than the error, for the reason
			// spelled out at unusableConnectionReason: one of the conditions behind this
			// sentinel is detected by decoding the DECRYPTED credential blob.
			slog.WarnContext(ctx, "campaign metrics read blocked: the project's connection is not usable",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform, "reason", unusableConnectionReason(merr))
			return nil, &briefs.ConflictError{Code: "409", Message: "this project's channel connection is not ready — its stored credentials or provider settings need attention; repair the connection before reading metrics"}
		default:
			// "channel", not "ad platform": HubSpot reaches this arm too, and a message
			// naming an ad platform on an email read tells the caller to check a system
			// they never connected.
			slog.WarnContext(ctx, "campaign metrics read failed on the channel",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform, "platform_campaign_id", existing.PlatformCampaignID, "error", safeErrSummary(merr))
			return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "campaign metrics could not be read from the campaign's channel"}
		}
	}
	return &briefs.CampaignMetrics{
		CampaignID:         existing.ID,
		PlatformCampaignID: existing.PlatformCampaignID,
		// The validated request window, not m.Window: adapters are not required to echo it
		// back, and trusting them would emit "" for one that doesn't, violating the response
		// enum and causing generated clients to reject an otherwise successful 200.
		Window:      string(window),
		Impressions: m.Impressions,
		Clicks:      m.Clicks,
		CostMicros:  m.CostMicros,
		Ctr:         m.Ctr,
		// #175: the total rides ONLY with a reported status (ReportedConversions), so an
		// unmeasured count is omitted rather than serialized as 0, and the status says why.
		Conversions:       m.ReportedConversions(),
		ConversionsStatus: string(m.ResolvedConversionsStatus()),
		// Same rule, same reason: published only with a reported conversions status, since
		// both describe the conversions the total counts. Roas is also the one most likely to
		// be absent on a real response — every zero-spend window withholds it.
		ConversionValue: m.ReportedConversionValue(),
		Roas:            m.ReportedRoas(),
		Currency:        optionalString(m.Currency),
		Leads:           m.Leads,
		LeadFormOpens:   m.LeadFormOpens,
		// Reddit (#868) sets all but landing page views, ThruPlays and the results; Meta (#987) sets only those,
		// reach and frequency. Nil on every other channel and with the channel's flag off.
		LandingPageViews:       m.LandingPageViews,
		Thruplays:              m.ThruPlays,
		Results:                m.Results,
		ResultIndicator:        optionalString(m.ResultIndicator),
		CostPerResultMicros:    m.CostPerResultMicros,
		Reach:                  m.Reach,
		Frequency:              m.Frequency,
		EngagedClicks:          m.EngagedClicks,
		VideoStarted:           m.VideoStarted,
		VideoWatched3Seconds:   m.VideoWatched3Seconds,
		VideoWatched25Percent:  m.VideoWatched25Percent,
		VideoWatched50Percent:  m.VideoWatched50Percent,
		VideoWatched75Percent:  m.VideoWatched75Percent,
		VideoWatched100Percent: m.VideoWatched100Percent,
		Email:                  emailMetricsResult(m.Email),
	}, nil
}

// emailMetricsResult renders the email-channel counters, or nil for an ad platform. Kept a
// function rather than an inline conditional so the nil case is the one the type system
// enforces: the ad adapters never populate m.Email, and a nil dereference here would turn
// every ad-platform metrics read into a 500.
func emailMetricsResult(e *model.EmailMetrics) *briefs.EmailMetrics {
	if e == nil {
		return nil
	}
	return &briefs.EmailMetrics{
		Sent:         e.Sent,
		Delivered:    e.Delivered,
		Opens:        e.Opens,
		Clicks:       e.Clicks,
		Bounces:      e.Bounces,
		Unsubscribes: e.Unsubscribes,
	}
}

// defaultMetricsWindowFor returns the window GetCampaignMetrics uses when the caller omits
// the window parameter, for the given platform. last_30_days is the default for every
// platform except X Ads: its stats endpoint caps queryable date ranges at 7 days per
// request, so last_30_days always fails there (twitterMetricsWindow only maps yesterday,
// today, and last_7_days). Falling through to last_30_days for any platform not listed here is
// intentional — a future platform with its own similarly narrow window support should add
// a case rather than silently omit one and rediscover this the same way.
func defaultMetricsWindowFor(platform model.Provider) model.MetricsWindow {
	switch platform {
	case model.ProviderTwitterAds:
		return model.MetricsWindowLast7Days
	default:
		return model.MetricsWindowLast30Days
	}
}

func (s *BriefService) UpdateCampaign(ctx context.Context, p *briefs.UpdateCampaignPayload) (*briefs.Campaign, error) {
	ctx, xs := s.withIndexSync(ctx, p != nil && p.XSync, "update-campaign")
	res, err := s.updateCampaign(ctx, p)
	return xs.finishCampaign(ctx, res, err)
}

func (s *BriefService) updateCampaign(ctx context.Context, p *briefs.UpdateCampaignPayload) (*briefs.Campaign, error) {
	_, campaignRepo, _, _, err := s.ready()
	if err != nil {
		return nil, err
	}
	version, err := parseBriefIfMatch(p.IfMatch)
	if err != nil {
		return nil, err
	}
	// Load the existing campaign and overlay only the client-editable fields
	// (name, status, config). ReplaceCampaign writes every column, so budget,
	// dates, platform, and result must be carried over from the stored row or a
	// config-only edit would zero them out.
	existing, gerr := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	// Check the If-Match version against the LOADED row BEFORE the status-mismatch
	// check below. Without this, a stale If-Match is validated against a row the
	// client never saw: a concurrent ToggleCampaignStatus can flip existing.Status
	// between the client's read and this request, and the status-mismatch check
	// would then compare the client's (now-stale) status field against the NEW
	// existing.Status and return 400 ("use the status-toggle endpoint") for what is
	// actually a stale-ETag conflict — misreporting a 412 as a 400. Mirrors
	// UpdateAudience's early version check for the same reason.
	if existing.Version != version {
		return nil, &briefs.PreconditionFailedError{Code: "412", Message: "the supplied ETag does not match the current version"}
	}
	// This DB-only update MUST NOT be a back door for changing the RUN status
	// (active/paused): that would persist a run state WITHOUT contacting the ad platform,
	// recreating exactly the DB/platform divergence the ToggleCampaignStatus endpoint exists
	// to prevent. `status` stays in the payload so a client can round-trip the row it read
	// (a name/config edit re-sends the current status unchanged), but an ATTEMPT to flip the
	// run state here is rejected and routed to the platform toggle.
	//
	// This path NEVER writes status, so ANY mismatch must be refused, not just a run-state one:
	// returning 200 for a PUT whose required `status` field was not applied would tell the
	// caller a replacement succeeded when it silently did not. Run-state attempts get the
	// specific toggle-endpoint message; every other mismatch (a provisioning state, or an
	// unknown value) is rejected as unsupported on this path.
	//
	// VALIDATION MUST HAPPEN BEFORE CLAIMING. A rejected request has no business taking the
	// campaign's write lock: claiming acquires a dedicated pooled connection and blocks every
	// other writer for this campaign until it is released, so validating first keeps an
	// invalid request from queueing behind — or ahead of — legitimate writers. (The claim
	// itself does not bump the version; only ReplaceCampaign does. So the ETag a rejected
	// caller holds stays valid either way.)
	if p.Campaign.Status != existing.Status {
		if model.IsCampaignRunStatus(p.Campaign.Status) {
			return nil, &briefs.BadRequestError{Code: "400", Message: "run status (active/paused) cannot be changed via update-campaign; use the status-toggle endpoint so the change is applied on the ad platform first"}
		}
		return nil, &briefs.BadRequestError{Code: "400", Message: "status cannot be changed via update-campaign; re-send the campaign's current status (it is set by the create/dispatch flow and the status-toggle endpoint)"}
	}
	// Refuse a CONFIG edit while the campaign is still 'pending'. The status-mismatch check
	// above does not cover this: 'pending' is not a run status, so a pending->pending edit
	// carrying a config body passes it and goes on to overwrite config_snapshot.
	//
	// 'pending' means the dispatch claim's row is committed but the platform call has not
	// resolved (the dispatcher deliberately holds NO lock across that call -- see
	// orchestrator.go's note at the INSERT). Two things break if a config write lands in that
	// window. The dispatch resolves against a config the caller has since replaced, so what
	// the ad platform was asked to create and what the row says it was asked to create no
	// longer agree. And the creative-asset delete guard reads config_snapshot to decide
	// whether an asset is still referenced: a claim inserts the row with a NULL snapshot and
	// the guard treats NULL as "could reference anything", so replacing that NULL with a
	// caller's object makes an asset the in-flight dispatch is about to use look unreferenced
	// and therefore deletable. deleteCreativeAssetQuery now also refuses on 'pending' outright,
	// so that hole is closed on the delete side regardless of what this path does; this guard
	// is the other half -- it keeps the snapshot honest rather than relying on the reader to
	// compensate for a writer that should not have written.
	//
	// Only a config-bearing edit is refused. A name-only edit does not touch the snapshot and
	// stays allowed while pending, so a caller can still correct a typo on a campaign that is
	// mid-dispatch.
	//
	// 409 rather than 400: nothing about the request is malformed, and the same request
	// succeeds once the dispatch settles. Validated BEFORE claiming, for the reason the block
	// above gives.
	//
	// 'pending' ALONE, deliberately. model.CampaignStatusNeedsReconciliation also covers
	// 'group_created' and 'unconfirmed', and both were considered here and excluded: each one
	// means the dispatch has already run and left a durable record behind, so the snapshot IS
	// written and a config edit has something real to replace. 'pending' is the only status that
	// means "a dispatcher may still be resolving this campaign's assets", which is the condition
	// this guard and DeleteAsset's matching CTE arm are both about. Widening either one to the
	// full reconciliation set would refuse edits on campaigns that are merely stuck.
	if p.Campaign.Config != nil && existing.Status == model.CampaignStatusPending {
		return nil, &briefs.ConflictError{
			Code:    "409",
			Reason:  conflictReason(conflictReasonCampaignDispatchInFlight),
			Message: "this campaign's creation has not finished on the ad platform yet, so its configuration cannot be replaced; retry once its status is no longer 'pending'",
		}
	}
	// Claim write ownership at the read version BEFORE building the edit, not just
	// at the final ReplaceCampaign. This path itself has no I/O in between, so a
	// bare ReplaceCampaign(version) would already be race-free against another
	// UpdateCampaign — but not against a concurrent ToggleCampaignStatus, which
	// claims its own version before calling the ad platform. Without this claim, a
	// name/config edit landing in that toggle's claim-to-persist window would win
	// the version the toggle already reserved, so the toggle's own post-platform
	// persist then loses — the platform and the row diverge even though this edit
	// and that toggle were each individually consistent. Claiming here makes every
	// campaign writer serialize through the same version-gated mutex.
	_, lockToken, cerr := campaignRepo.ClaimCampaignVersion(ctx, p.ProjectID, p.BriefID, p.CampaignID, version)
	if cerr != nil {
		return nil, mapBriefErr(cerr)
	}
	// Ensure lock is released even if a panic or context cancellation occurs.
	defer func() { _ = campaignRepo.ReleaseCampaignLock(ctx, lockToken) }()

	existing.CampaignName = p.Campaign.CampaignName
	// Only overwrite the stored config when the caller actually supplied one.
	// config is optional in CampaignUpdateInput, so an omitted value must leave
	// the existing ConfigSnapshot intact rather than wiping it to NULL on a
	// name/status-only edit (the GET response doesn't expose config, so a client
	// can't round-trip it back).
	//
	// The caller's config is Goa `Any` and no dispatch adapter sees it on this path, so it
	// is redacted generically before it reaches the UNENCRYPTED config_snapshot: every
	// string value has its links reduced exactly as the adapters' create-time scrubbing
	// does (see redactedConfigSnapshot). The contract is unchanged — any JSON value is
	// still accepted — only the persisted copy is redacted.
	if p.Campaign.Config != nil {
		existing.ConfigSnapshot = redactedConfigSnapshot(p.Campaign.Config)
	}
	existing.UpdatedBy = attributedActor(ctx, "update campaign")
	// Gate the final write on the original claimed version. The claim acquired
	// the lock but did NOT bump the version; ReplaceCampaign will bump it
	// (from version to version+1) inside the outbox transaction, preserving the
	// invariant that every campaign write co-commits its index event.
	updated, uerr := campaignRepo.ReplaceCampaign(ctx, existing, version, lockToken, s.campaignIndexPayload(indexer.ActionUpdated))
	if uerr != nil {
		return nil, mapBriefErr(uerr)
	}
	return campaignResult(updated), nil
}

// unconfirmedLockCooldown bounds how long ToggleCampaignStatus holds the claim lock after an
// UNCONFIRMED platform outcome before letting another writer claim the same (still-unbumped)
// version. It gives an operator or the caller's own retry a window to verify the platform's
// actual state before a second call can race a possibly-already-applied change.
const unconfirmedLockCooldown = 30 * time.Second

// conflictReasonCampaignAdopted is toggle-campaign-status's ConflictError.reason for a RESUME
// refused because the campaign was adopted (see ToggleCampaignStatus's ErrCampaignNotProvisioned arm). Pinned
// literally by TestToggleCampaignStatus_ResumeOfAnAdoptedCampaignHasItsOwnReason and listed in
// the design Enum in design/connection.go — keep the three in step by hand.
const conflictReasonCampaignAdopted = "campaign_adopted"

// conflictReasonCampaignDispatchInFlight is update-campaign's ConflictError.reason for a CONFIG
// edit refused because the campaign is still 'pending' — its create has not resolved on the ad
// platform. Pinned literally by TestUpdateCampaign_ConfigEditOnAPendingCampaignIsRefused and
// listed in the design Enum in design/connection.go — keep the three in step by hand.
const conflictReasonCampaignDispatchInFlight = "campaign_dispatch_in_flight"

// conflictReasonCreativeAssetReferenceMissing is update-campaign's ConflictError.reason for a
// config edit refused because the configuration newly names a creative asset that no longer
// exists for the brief (see domain.ErrCreativeAssetReferenceMissing). Pinned literally by
// TestUpdateCampaign_ConfigNamingAMissingAssetIsRefused and listed in the design Enum in
// design/connection.go — keep the three in step by hand.
const conflictReasonCreativeAssetReferenceMissing = "creative_asset_reference_missing"

// ToggleCampaignStatus pauses/resumes a campaign ON THE AD PLATFORM, then persists the new
// status. Unlike UpdateCampaign (DB-only), the platform call happens FIRST — the row is
// updated only after the platform confirms, so a persisted "paused" always reflects reality.
func (s *BriefService) ToggleCampaignStatus(ctx context.Context, p *briefs.ToggleCampaignStatusPayload) (*briefs.Campaign, error) {
	ctx, xs := s.withIndexSync(ctx, p != nil && p.XSync, "toggle-campaign-status")
	res, err := s.toggleCampaignStatus(ctx, p)
	return xs.finishCampaign(ctx, res, err)
}

func (s *BriefService) toggleCampaignStatus(ctx context.Context, p *briefs.ToggleCampaignStatusPayload) (*briefs.Campaign, error) {
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	version, err := parseBriefIfMatch(p.IfMatch)
	if err != nil {
		return nil, err
	}
	// The design enum restricts status to active/paused, but validate defensively so a
	// direct (non-generated) caller can't push an unsupported value to a platform.
	if p.Status != model.CampaignRunActive && p.Status != model.CampaignRunPaused {
		return nil, &briefs.BadRequestError{Code: "400", Message: "status must be 'active' or 'paused'"}
	}

	existing, gerr := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	// Check the If-Match version against the LOADED row BEFORE any state checks or platform
	// calls. Without this, a stale If-Match is validated against a row the client never saw:
	// a concurrent UpdateCampaign can change existing.Status or other fields between the
	// client's read and this request, and the status-mismatch check below would then compare
	// the client's (now-stale) status field against the NEW existing.Status and return 400
	// ("use the status-toggle endpoint") for what is actually a stale-ETag conflict —
	// misreporting a 412 as a 400.
	if existing.Version != version {
		return nil, &briefs.PreconditionFailedError{Code: "412", Message: "the supplied ETag does not match the current version"}
	}

	// Only a fully-created campaign (or one already in a run state) may be ACTIVATED. A
	// "pending" ambiguous orphan or a "created_degraded" campaign (a sub-step still needs
	// reconciliation) must not be: doing so would put an incomplete campaign in front of an
	// audience. A non-empty PlatformCampaignID alone is not enough — a degraded/partial
	// campaign can carry an upstream id. Reject with 409 (the state must be reconciled first).
	//
	// PAUSE is the exception, and only for created_degraded. That status means the campaign
	// definitely EXISTS upstream and this service does not know its full wiring — and an
	// ADOPTED campaign (LFXV2-3042) can already be ENABLED and spending, because the adoption
	// lookup treats ENABLED and PAUSED alike as live. Refusing to pause those made the one
	// campaign most likely to need stopping the one campaign this service could not stop,
	// while the dispatchers explicitly support pausing a campaign with no child ids (see
	// GoogleAdsDispatcher.ToggleStatus). A pause costs nothing this guard was protecting: it
	// cannot activate anything, and the reconciliation marker is preserved below rather than
	// overwritten with the run state.
	//
	// The other markers stay refused in BOTH directions: 'pending' and the partial-orphan
	// statuses may have no upstream campaign at all, so there is nothing for a pause to act on.
	pauseDegraded := existing.Status == model.CampaignStatusCreatedDegraded && p.Status == model.CampaignRunPaused
	if !model.CampaignStatusToggleable(existing.Status) && !pauseDegraded {
		msg := "campaign is not in a toggleable state (it is still provisioning or needs reconciliation); resolve its status before toggling"
		if existing.Status == model.CampaignStatusCreatedDegraded {
			msg = "campaign still needs reconciliation, so it cannot be activated; it can be PAUSED to stop any spend, but resolve its status before resuming it"
		}
		return nil, &briefs.ConflictError{Code: "409", Message: msg}
	}

	// VALIDATION MUST HAPPEN BEFORE CLAIMING, for the same reason as UpdateCampaign above:
	// claiming takes the campaign's write lock on a dedicated pooled connection and blocks
	// every other writer for this campaign until release, so a request that is going to be
	// rejected anyway must never take it. (The claim leaves the version unchanged — only
	// ReplaceCampaign bumps it — so a rejected caller's ETag survives either way.) Check
	// platform-independent errors here; platform-specific errors (like UNCONFIRMED from
	// transport) must still go through the platform call.
	if existing.Platform.Kind() == model.ChannelEmail {
		return nil, &briefs.BadRequestError{Code: "400", Message: "status toggle does not apply to the email channel: it stages a draft for a human to send, so there is no running campaign to pause or resume"}
	}
	if existing.PlatformCampaignID == "" {
		return nil, &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned for activation — it has no platform campaign id yet, or it lacks the child entities needed to serve (e.g. its ad group/ad, ad set, or creatives); finish or recreate the campaign before toggling its status"}
	}

	// Claim write ownership at the read version BEFORE the (side-effecting, paid) platform
	// call, atomically via the repository rather than by comparing existing.Version in memory.
	// An in-memory comparison only rejects THIS caller if it's already stale; it does nothing
	// to stop a second concurrent caller (another toggle, or UpdateCampaign) that read the
	// same version from also passing its own check and also mutating the platform — both would
	// then race the final persist, and only one wins, leaving the platform and the row
	// diverged with no compensating rollback. The claim closes that: a second caller is turned
	// away HERE, before either the platform is called or a claim is granted for anyone else to
	// race against.
	//
	// "Turned away", not "queued". The claim is pg_try_advisory_lock, so the loser gets
	// ErrCampaignWriteInProgress immediately — mapped to a retryable 409 — and does NOT park
	// until the holder releases. A client that wants the write retries as a fresh request,
	// which is deliberate: parking would pin a pool connection for the length of someone
	// else's platform call. See ClaimCampaignVersion's POOL COST note.
	//
	// And "turned away", not "can never win". The claim is a contention guard whose exclusion
	// lasts only as long as the lock's session — a failover or a severed connection releases it
	// server-side while this call is still inside its platform call, and a successor can then
	// claim the same still-unbumped version (see ClaimCampaignVersion's durability boundary).
	// What makes that safe is not this claim but the compare-and-swap in the ReplaceCampaign
	// below: whichever writer commits first bumps the version and the other is rejected, so a
	// lost lock costs at most one duplicated declarative platform call, never two persisted
	// writes at the same version.
	_, lockToken, cerr := campaignRepo.ClaimCampaignVersion(ctx, p.ProjectID, p.BriefID, p.CampaignID, version)
	if cerr != nil {
		return nil, mapBriefErr(cerr)
	}
	// Defer lock release: it MUST NOT be released until after persistence, and it MUST use
	// a detached context because persistence will run on context.WithoutCancel after the
	// platform call succeeds (to persist even if the request is cancelled). ReleaseCampaignLock
	// internally uses context.WithoutCancel to guarantee the unlock runs even if the caller's
	// context is cancelled.
	//
	// releaseNow is turned off on the UNCONFIRMED path below, which schedules its own delayed
	// release instead — releasing inline there would let the next request to arrive claim the
	// same still-unbumped version and call the platform again while this call's outcome is
	// unknown. During the cooldown those requests are refused with 409, not queued.
	releaseNow := true
	defer func() {
		if releaseNow {
			_ = campaignRepo.ReleaseCampaignLock(ctx, lockToken)
		}
	}()

	// Platform-side toggle FIRST. On failure the row is left untouched (no optimistic
	// lie that the campaign is paused when the platform still has it running).
	if terr := orch.ToggleCampaignStatus(ctx, p.ProjectID, existing.Platform, existing, p.Status); terr != nil {
		var unconfirmed interface{ Unconfirmed() bool }
		switch {
		case errors.Is(terr, ErrToggleUnsupported):
			// The platform (or its dispatcher) doesn't support toggling — a client error,
			// the platform was never called. This is a platform-specific error that should
			// have been caught earlier if the dispatcher wiring was complete; it indicates
			// the toggle capability is not wired yet for this provider.
			return nil, &briefs.BadRequestError{Code: "400", Message: "status toggle is not supported for this campaign's platform"}
		case errors.Is(terr, domain.ErrMetaHeldAdSetActive):
			// Decided by a pure read before any write: nothing changed. The record says the ad
			// set is deliberately paused, Meta says it is ACTIVE; activating would let it serve.
			slog.WarnContext(ctx, "campaign activate refused: its deliberately paused Meta ad set is ACTIVE on Meta",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform, "error", terr)
			return nil, &briefs.ConflictError{Code: "409", Message: "this campaign's ad set is recorded as deliberately paused, but Meta reports it ACTIVE, so resuming the campaign would let it serve; nothing was changed — pause the ad set (or resume it to clear the record) through the ad-set status endpoint, then resume the campaign"}
		case errors.Is(terr, domain.ErrMetaHeldAdActive):
			// The per-ad sibling of the held ad set above (#550, gap 14): decided by pure reads
			// before any write, so nothing changed.
			slog.WarnContext(ctx, "campaign activate refused: a deliberately paused Meta ad is ACTIVE on Meta",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform, "error", terr)
			return nil, &briefs.ConflictError{Code: "409", Message: "an ad of this campaign is recorded as deliberately paused, but Meta reports it ACTIVE, so resuming the campaign would let it serve; nothing was changed — pause the ad (or resume it to clear the record) through the ad status endpoint, then resume the campaign"}
		case errors.Is(terr, domain.ErrLinkedInArchivedActivate):
			// cs#1040: decided by a read before any write, so nothing changed.
			return nil, &briefs.ConflictError{Code: "409", Message: "this campaign was archived from LFX and LinkedIn does not report it un-archived (it reports it ARCHIVED, or no status); resuming it would un-archive it and restart delivery, so nothing was changed — un-archive it in LinkedIn Campaign Manager first if that is intended, then resume it"}
		case errors.Is(terr, domain.ErrLinkedInHeldCreativeActive), errors.Is(terr, domain.ErrLinkedInAllCreativesHeld):
			// The LinkedIn sibling (cs#982): a creative held as deliberately paused through
			// toggle-linkedin-creative-status. Decided by reads before any write, so nothing changed.
			slog.WarnContext(ctx, "campaign activate refused: a deliberately paused LinkedIn creative blocks it",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform, "error", terr)
			msg := "a creative of this campaign is recorded as deliberately paused, but LinkedIn reports it ACTIVE, so resuming the campaign would let it serve; nothing was changed — pause the creative (or resume it to clear the record) through the creative status endpoint, then resume the campaign"
			if errors.Is(terr, domain.ErrLinkedInAllCreativesHeld) {
				msg = "every creative of this campaign is deliberately paused, so resuming it would serve nothing; nothing was changed — resume at least one creative through the creative status endpoint, then resume the campaign"
			}
			return nil, &briefs.ConflictError{Code: "409", Message: msg}
		case errors.Is(terr, domain.ErrGoogleHeldAdActive), errors.Is(terr, domain.ErrGoogleAllAdsHeld),
			errors.Is(terr, domain.ErrGoogleHeldAdsLeaveNoKeywords), errors.Is(terr, domain.ErrGoogleHeldAdGroupActive),
			errors.Is(terr, domain.ErrGoogleAllAdGroupsHeld):
			// The Google Ads sibling (#1021): an ad held as deliberately paused through
			// toggle-google-ad-status. Decided by a read before any write, so nothing changed.
			slog.WarnContext(ctx, "campaign activate refused: a deliberately paused Google ad blocks it",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform, "error", terr)
			msg := "an ad of this campaign is recorded as deliberately paused, but Google Ads reports it ENABLED, so resuming the campaign would let it serve; nothing was changed — pause the ad (or resume it to clear the record) through the ad status endpoint, then resume the campaign"
			if errors.Is(terr, domain.ErrGoogleAllAdsHeld) {
				msg = "every ad of this campaign is deliberately paused, so resuming it would serve nothing; nothing was changed — resume at least one ad through the ad status endpoint, then resume the campaign"
			}
			if errors.Is(terr, domain.ErrGoogleHeldAdsLeaveNoKeywords) {
				msg = "every ad in this campaign's ad groups with keywords is deliberately paused, or its ad group is, so resuming it would serve nothing; nothing was changed — resume an ad, or an ad group, with keywords through its status endpoint, then resume the campaign"
			}
			// The ad group siblings (#1111): a group held through toggle-google-ad-group-status.
			if errors.Is(terr, domain.ErrGoogleHeldAdGroupActive) {
				msg = "an ad group of this campaign is recorded as deliberately paused, but Google Ads reports it ENABLED, so resuming the campaign would let it serve; nothing was changed — pause the ad group (or resume it to clear the record) through the ad group status endpoint, then resume the campaign"
			}
			if errors.Is(terr, domain.ErrGoogleAllAdGroupsHeld) {
				msg = "every ad group of this campaign is deliberately paused, so resuming it would serve nothing; nothing was changed — resume at least one ad group through the ad group status endpoint, then resume the campaign"
			}
			return nil, &briefs.ConflictError{Code: "409", Message: msg}
		case errors.Is(terr, domain.ErrRedditHeldAdGroupActive), errors.Is(terr, domain.ErrRedditHeldAdActive):
			// The Reddit siblings of the held Meta ad set and ads above (cs#900): decided by pure
			// reads before any write, so nothing changed.
			what := "an ad group"
			if errors.Is(terr, domain.ErrRedditHeldAdActive) {
				what = "an ad"
			}
			slog.WarnContext(ctx, "campaign activate refused: a deliberately paused Reddit ad group or ad is ACTIVE on Reddit",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform, "error", terr)
			return nil, &briefs.ConflictError{Code: "409", Message: what + " of this campaign is recorded as deliberately paused, but Reddit reports it ACTIVE, so resuming the campaign would let it serve; nothing was changed — pause it (or resume it to clear the record) through its status endpoint, then resume the campaign"}
		case errors.Is(terr, domain.ErrRedditEntityNotInCampaign):
			// A Reddit ad group or ad the row holds as deliberately paused is reported under
			// another campaign (cs#900): decided by a pure read before any write, so nothing changed.
			// Its status endpoint refuses an entity reported under another campaign too
			// (ErrRedditEntityNotInCampaign), so it cannot clear the record: the remedy is to
			// recreate the campaign (#910).
			slog.WarnContext(ctx, "campaign activate refused: a deliberately paused Reddit ad group or ad is reported under another campaign",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform, "error", terr)
			return nil, &briefs.ConflictError{Code: "409", Message: "an ad group or ad this campaign holds as deliberately paused is reported by Reddit under another campaign, so its pause cannot be confirmed, and its status endpoint refuses it for the same reason, so it cannot clear the record; nothing was changed — recreate the campaign"}
		case p.Status == model.CampaignRunActive && errors.Is(terr, domain.ErrCampaignLocationTargetingUnconfirmed):
			// The narrower #812 refusal (r3-f1), matched before the one below: the row may well be
			// targeted, but its config no longer records its locations and its recorded criteria
			// may be exclusions only. Not proof of "no targeting", so say what is uncertain.
			return nil, &briefs.ConflictError{Code: "409", Message: "this campaign's location targeting cannot be confirmed: its config no longer records its locations, and the location criteria recorded at create time may be exclusions only, so it might serve wherever the ad account allows; nothing was changed — check its locations, save them again from LFX and retry, or recreate it with geo targets"}
		case p.Status == model.CampaignRunActive && errors.Is(terr, domain.ErrCampaignNoLocationTargeting):
			// Wrapped alongside ErrCampaignNotProvisioned (#812), and matched first: the campaign
			// HAS its serving entities, so the general "not fully provisioned" remedy below would
			// send the operator after an ad group it already has. Fixed text, nothing upstream.
			return nil, &briefs.ConflictError{Code: "409", Message: "this campaign has no location targeting recorded, so it would serve wherever the ad account allows (usually worldwide); nothing was changed — add an enabled location to it (from LFX where its location change is enabled, then retry; otherwise in the ad platform's own UI, and enable it there), or recreate it with geo targets"}
		case errors.Is(terr, ErrCampaignNotProvisioned):
			// The campaign is not fully provisioned for this toggle — either it has no upstream
			// platform id yet (still creating / ambiguous create), or it lacks the child entities
			// needed to serve (on ACTIVATE) or to reach for status changes (on PAUSE). The specific
			// missing entity is platform-dependent (Reddit: an ad group/ad; Meta: an ad set;
			// LinkedIn: creatives; Microsoft: ad group/ad for activate, only ad-group for orphan ad
			// on pause), so the message stays platform-NEUTRAL rather than naming one provider's
			// shape for all. A client/state error, NOT a platform rejection: a retry now would fail
			// the same way, so this is a 409, not a 503. It avoids "wait" (a campaign missing a
			// child never gains one by waiting) and points at the actual remedy.
			//
			// ONE CASE GETS ITS OWN REASON: a RESUME of an ADOPTED campaign. Every adopter
			// records no serving children, so every dispatcher refuses its ACTIVATE this way,
			// and "finish or recreate the campaign" is the wrong remedy for it — it is resumed in
			// the ad platform's own UI. reason=campaign_adopted lets a client branch on that
			// without matching this prose. Decided from the ROW's adoption marker (the same one
			// the `adopted` flag reads), never from the dispatcher's text, and only for ACTIVE:
			// a pause of an adopted campaign is supported, so a not-provisioned refusal of one
			// is some other cause and keeps the general answer. The message is fixed text and
			// names nothing upstream.
			if p.Status == model.CampaignRunActive && model.CampaignAdopted(existing) {
				return nil, &briefs.ConflictError{Code: "409", Reason: conflictReason(conflictReasonCampaignAdopted), Message: "this campaign was adopted (bound to this brief from the ad platform, not created by this service), so it records none of the serving entities a resume needs; resume it in the ad platform's own UI. It can still be paused here"}
			}
			return nil, &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet, or it lacks the child entities needed to change its status (e.g. its ad group/ad, ad set, or creatives); finish or recreate the campaign before toggling its status"}
		case errors.Is(terr, ErrCampaignAccountMismatch):
			// The campaign belongs to a different ad account than the project's current
			// connection, so the mutation was refused BEFORE the platform was contacted —
			// nothing changed upstream, and a retry would be refused identically, so this is a
			// non-retryable 409 rather than a 503 or an UNCONFIRMED outcome. The two customer
			// ids stay server-side (connection configuration, not client business), and the
			// log goes through safeErrSummary for the same unvalidated-account_id reason
			// spelled out on the metrics branch above.
			slog.WarnContext(ctx, "campaign status toggle blocked: campaign belongs to a different ad account than the current connection",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform, "status", p.Status, "error", safeErrSummary(terr))
			return nil, &briefs.ConflictError{Code: "409", Message: "the campaign belongs to a different ad account than this project's current connection — reconnect the original account to change its status"}
		case errors.Is(terr, domain.ErrSystemConnectionNotUsable):
			// Same placement and same reason as the metrics branch: systemScoped WRAPS the
			// usability sentinels rather than replacing them, so either arm below would match
			// first and tell a caller with no connection of their own to repair "this
			// project's connection". Only an operator can act on the LF system row.
			//
			// Note this is reached BEFORE the unconfirmed check on purpose. Credential
			// resolution refused the connection before the platform was contacted, so there is
			// no ambiguous mutation to protect — nothing was sent, and the campaign's stored
			// status is still correct.
			slog.ErrorContext(ctx, "the LF system connection is not usable; campaign status toggles are failing for every project without its own connection",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform, "status", p.Status, "reason", unusableConnectionReason(terr))
			return nil, &briefs.InternalServerError{Code: "500", Message: "the campaign status could not be changed"}
		case errors.Is(terr, domain.ErrServiceDefect):
			// ABOVE every connection arm below, for the reason given on the metrics branch:
			// this is OUR defect, and each arm below names a remedy belonging to someone who
			// has nothing to repair. Credential resolution refused before the platform was
			// contacted, so — like the connection arms — nothing changed upstream and the
			// campaign's stored status is still correct.
			slog.ErrorContext(ctx, "campaign status toggle blocked by a defect in this service, not in the connection; a caller-fault status here would send an operator to audit a correct configuration",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform, "status", p.Status, "reason", unusableConnectionReason(terr))
			return nil, &briefs.InternalServerError{Code: "500", Message: "the campaign status could not be changed"}
		case errors.Is(terr, domain.ErrAccountNotSelected):
			// Above the general arm for the reason given on the metrics branch: the sentinel is
			// always wrapped alongside ErrConnectionNotUsable, so a broad match would swallow
			// it and hand back the ambiguous "or its credentials need attention" message for a
			// connection whose credentials are fine. The distinction rides in the message
			// because ConflictError carries only code and message. The message names no
			// accounts endpoint — see the metrics arm for why.
			slog.WarnContext(ctx, "campaign status toggle blocked: no ad account selected on the project's connection",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform, "status", p.Status, "reason", unusableConnectionReason(terr))
			return nil, &briefs.ConflictError{Code: "409", Message: "this project's ad-platform connection has no ad account selected — save an ad account id on the connection before changing campaign status"}
		case errors.Is(terr, domain.ErrSystemConnectionMissing):
			// ABOVE the ErrNotFound arm below, which is wrapped ALONGSIDE this sentinel and
			// would otherwise win, telling the caller to connect a platform when forced-system
			// mode is precisely what ignores their connection. The LF system row is missing for
			// this provider — an operator installs it; nobody else can. 500 and an ERROR log,
			// matching ErrSystemConnectionNotUsable above.
			slog.ErrorContext(ctx, "the LF system connection is not installed; campaign status toggles are failing for every project while force-system mode is on",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform, "status", p.Status)
			return nil, &briefs.InternalServerError{Code: "500", Message: "the campaign status could not be changed"}
		case errors.Is(terr, domain.ErrNotFound):
			// ABOVE the general ErrConnectionNotUsable arm, but for a WEAKER reason than the
			// ErrAccountNotSelected arm above, and the difference is worth not blurring.
			// That sentinel is ALWAYS wrapped alongside the general one, so its ordering is
			// load-bearing today. ErrNotFound and ErrCredentialDecryptionFailed are wrapped
			// ALONE by `credsSource.resolve`, so ordering them first is DEFENSIVE: it costs
			// nothing now and means a future caller that wraps both fails loudly rather than
			// silently answering 409 "repair this project's connection" to a project that has
			// no connection to repair.
			//
			// No connection row for (project, provider). PERMANENT: nothing to retry, because
			// nothing exists to retry against. It reached the default arm's 503 before, which
			// invites a retry that can never succeed — the fix is a connection, not a wait.
			//
			// 404 rather than 409: 409 is this endpoint's "your connection exists but is not
			// usable" answer (the ErrConnectionNotUsable arm above), and conflating "repair it"
			// with "create it" sends an operator to edit a row that is not there.
			//
			// `credsSource.resolve` reaches this after ALSO missing the shared system account,
			// so by here neither a project connection nor the LF fallback exists.
			slog.WarnContext(ctx, "campaign status toggle blocked: no connection configured for this project and provider",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform, "status", p.Status)
			return nil, &briefs.NotFoundError{Code: "404", Message: "this project has no connection for the campaign's ad platform; connect the platform before changing campaign status"}
		case errors.Is(terr, domain.ErrCredentialDecryptionFailed):
			// GCM authentication failed on the stored blob: a wrong or rotated
			// `CREDENTIAL_ENCRYPTION_KEY`, or a corrupted row.
			//
			// Re-saving credentials DOES repair the corrupted-row case — setCredential
			// encrypts fresh plaintext and never reads the old ciphertext — but a wrong or
			// rotated key is an operator's repair and no reconnect touches it. GCM cannot
			// tell the two apart from here (both surface as an authentication failure), so
			// this arm must answer for the worse one.
			//
			// 500, not 409, and the distinction is the one the system-connection arm above
			// draws: a 409 tells the caller to repair THEIR connection, which is not a scope
			// they own here — the project admin cannot see the key at all, so sending them to
			// reconnect is sending them somewhere they cannot succeed.
			//
			// This arm logs NO error text, and it is the one place in this switch that does
			// not. Two earlier revisions got this wrong in opposite directions: the first
			// logged `terr` raw, reasoning that `ErrCredentialDecryptionFailed` is built from
			// ciphertext and key material only — true of the SENTINEL, but what reaches the
			// log is the whole chain, and `resolveConn` wraps the encryptor's own `derr`
			// alongside it. The second reached for `safeErrSummary`, which does not solve it:
			// that helper replaces non-graphic runes and truncates to 200, so it makes
			// arbitrary text SAFE TO PRINT, not safe to disclose. `domain.Encryptor` is an
			// interface and the sentinel is documented as the DEFAULT for an unrecognised
			// decrypt failure, so `derr` is third-party text this package cannot constrain.
			// Dropping it costs no diagnosis: the classification is decided, and the failing
			// row and the requester are both named below.
			// Attribute the failure to the row that FAILED, not to whoever asked. A project
			// with no connection of its own falls back to the LF system row, so one corrupt
			// system row would otherwise surface as unrelated failures scattered across every
			// project that fell back to it — hiding the single-row cause behind what looks
			// like a deployment-wide key problem. Same shape as connection.go's decrypt arm.
			credentialProject := p.ProjectID
			if errors.Is(terr, domain.ErrSystemConnectionOrigin) {
				credentialProject = model.SystemProjectID
			}
			// No error text, for the reason given on the metrics arm: safeErrSummary is a
			// normaliser, not a redactor, and this chain ends in the Encryptor interface's
			// own error.
			slog.ErrorContext(ctx, "campaign status toggle blocked: stored credentials could not be decrypted (key mismatch or corrupted row)",
				"project_id", credentialProject, "requested_by_project_id", p.ProjectID,
				"brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform, "status", p.Status)
			return nil, &briefs.InternalServerError{Code: "500", Message: "the campaign status could not be changed"}
		case errors.Is(terr, domain.ErrConnectionNotUsable):
			// Credential resolution refused the connection BEFORE the platform was contacted,
			// so — like the branches above — nothing changed upstream and this is decidable
			// without asking the platform.
			//
			// This must sit ABOVE the unconfirmed check as well as the default: nothing on this
			// path is ambiguous, and the default's 503 would tell the caller to retry a request
			// that cannot succeed until a human edits the connection.
			//
			// Logged with the fixed reason token, not the error, for the reason at
			// unusableConnectionReason: one condition behind this sentinel is detected by
			// decoding the DECRYPTED credential blob.
			slog.WarnContext(ctx, "campaign status toggle blocked: the project's connection is not usable",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform, "status", p.Status, "reason", unusableConnectionReason(terr))
			return nil, &briefs.ConflictError{Code: "409", Message: "this project's ad-platform connection is not ready — its stored credentials or provider settings need attention; repair the connection before changing campaign status"}
		case errors.As(terr, &unconfirmed) && unconfirmed.Unconfirmed():
			// UNCONFIRMED: a transport/5xx/redirect error means the PATCH MAY already have
			// applied on the platform. Do NOT say "not modified" (it might be) and do NOT
			// blindly write the DB (it might not be) — surface it as UNCONFIRMED so the
			// caller verifies before retrying (mirrors the creation path's contract), and log
			// it as a reconcile signal. The row is left at its prior status.
			slog.WarnContext(ctx, "campaign status toggle outcome is UNCONFIRMED (the platform may or may not reflect the change)",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform, "platform_campaign_id", existing.PlatformCampaignID,
				"requested_status", p.Status, "error", terr)
			// The row is deliberately left untouched here (it might already be right, or not
			// — see the test asserting this). But releasing the claim lock immediately, as the
			// deferred release above would, lets a second caller already waiting on it claim
			// the SAME still-unbumped expectedVersion right away and call the platform again
			// while THIS call's outcome is still unknown — doubling up on an already-ambiguous
			// change. Hold the lock for a bounded cooldown instead of releasing it inline: skip
			// the deferred release for this path and let the repo release it asynchronously
			// after unconfirmedLockCooldown. This gives an operator/retry a window to reconcile
			// before any other writer can proceed, without persisting anything (a crash before
			// the cooldown elapses still releases the lock immediately — it's a Postgres session
			// lock, so it drops the moment the holding connection closes). The repo's cooldown
			// release also cuts short at process shutdown instead of holding its pooled
			// connection for the full 30s: see ReleaseCampaignLockAfterCooldown.
			releaseNow = false
			campaignRepo.ReleaseCampaignLockAfterCooldown(lockToken, unconfirmedLockCooldown)
			return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "the campaign status change is unconfirmed — it may or may not have been applied on the ad platform; verify in the platform before retrying"}
		default:
			// A DEFINITE platform-call failure (4xx), or a repository error while loading the
			// connection: the ad platform was not updated. A bare repo failure (DB down) IS
			// genuinely transient, which is why it keeps the 503 the two arms above no longer
			// share. Log the underlying error (the client gets only a sanitized message) so an
			// operator has a diagnostic record.
			slog.WarnContext(ctx, "campaign status toggle failed on the ad platform",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform, "platform_campaign_id", existing.PlatformCampaignID,
				"requested_status", p.Status, "error", terr)
			return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "the campaign status could not be changed on the ad platform; the campaign was not modified"}
		}
	}

	// The platform change ALREADY committed. The DB row MUST catch up even if the request
	// context is now cancelled (client disconnect / shutdown) — otherwise the platform is
	// paused while the row still says active, a silent divergence with no compensating
	// rollback (the ad platform is the source of truth here). Persist on a cancel-detached
	// context so the write completes; the read/guard above already ran on the live ctx. The
	// detached write is BOUNDED by persistResultTimeout (mirrors the orchestrator's
	// post-provider persists) so a stuck DB can't hang shutdown grace indefinitely.
	if pauseDegraded {
		// The pause committed upstream, and the row is deliberately NOT rewritten. Overwriting
		// 'created_degraded' with 'paused' would erase the only record that this campaign's
		// wiring is unverified, and pausing reconciles nothing — it stops spend. So the status
		// this endpoint would normally persist is exactly the one that must not be persisted
		// here; the campaign comes back at its unchanged status and version because that is
		// what the row now says. The platform call is declarative, so a repeat pause is a
		// no-op upstream and this stays idempotent without a version to compare.
		//
		// DURABILITY: before returning success with the platform changed, verify that the
		// row version has not changed since we claimed it. If the claimed connection died
		// and a successor modified the row, surface the platform/DB divergence instead of
		// returning stale data. Use the live context (not persistCtx) for the verification:
		// the claim was also acquired on the live context, so the two share a consistent
		// view and this check can tell if the row was modified during this request.
		verified, verifyErr := campaignRepo.VerifyClaimedVersion(
			ctx, p.ProjectID, p.BriefID, p.CampaignID, version, lockToken)
		if verifyErr != nil {
			if errors.Is(verifyErr, domain.ErrPreconditionFailed) {
				// The row's version changed since we claimed it. The platform was updated
				// but the local row was modified by someone else — a divergence that should
				// not happen under normal operation, but must be surfaced (it is NOT a 409
				// retry; the caller got the platform change but has a stale row).
				slog.ErrorContext(ctx, "campaign status changed on the platform but the DB row was modified by another writer (platform/DB diverged)",
					"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
					"platform", existing.Platform, "platform_campaign_id", existing.PlatformCampaignID,
					"requested_status", p.Status, "expected_version", version)
				return nil, &briefs.ConflictError{Code: "409", Message: "this campaign was modified by another request while its status was being changed on the ad platform; verify the campaign status before retrying"}
			}
			if errors.Is(verifyErr, domain.ErrNotFound) {
				// The row was deleted between claim and now. The platform was changed but
				// the local row is gone — another kind of divergence.
				slog.ErrorContext(ctx, "campaign status changed on the platform but the DB row was deleted (platform/DB diverged)",
					"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
					"platform", existing.Platform, "platform_campaign_id", existing.PlatformCampaignID,
					"requested_status", p.Status, "error", verifyErr)
				return nil, &briefs.ConflictError{Code: "409", Message: "this campaign was deleted while its status was being changed on the ad platform; verify the campaign status before retrying"}
			}
			// A read error (transient DB failure, etc). Surface it so the caller retries
			// after backoff, not immediately.
			slog.ErrorContext(ctx, "failed to verify row version after platform pause (platform/DB divergence detection failed)",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform, "platform_campaign_id", existing.PlatformCampaignID,
				"error", verifyErr)
			return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "the campaign status was changed on the ad platform, but verifying the local row failed; verify in the platform and retry"}
		}
		slog.InfoContext(ctx, "paused a campaign that still needs reconciliation; the reconciliation marker is preserved",
			"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
			"platform", existing.Platform, "platform_campaign_id", existing.PlatformCampaignID,
			"status", existing.Status)
		return campaignResult(verified), nil
	}
	existing.Status = p.Status
	// Resolve the actor from the LIVE ctx, before persistCtx replaces it below. A
	// context.WithoutCancel derivative keeps the values, so this would work either way —
	// it is done here so the ordering does not become load-bearing if the detached
	// context is ever built some other way.
	existing.UpdatedBy = attributedActor(ctx, "toggle campaign status")
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), persistResultTimeout)
	defer cancel()
	// Gate the final write on the original claimed version. The claim acquired the lock but
	// did NOT bump the version; ReplaceCampaign will bump it (from version to version+1)
	// inside the outbox transaction, preserving the invariant that every campaign write
	// co-commits its index event.
	updated, uerr := campaignRepo.ReplaceCampaign(persistCtx, existing, version, lockToken, s.campaignIndexPayload(indexer.ActionUpdated))
	if uerr != nil {
		// The platform WAS changed but the row write failed → platform and DB now diverge.
		// Log it loudly as an operational reconcile signal (the run state on the platform is
		// authoritative; a monitor/human reconciles the stale row) before surfacing the error.
		slog.ErrorContext(ctx, "campaign status changed on the platform but the DB row write failed (platform/DB diverged)",
			"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
			"platform", existing.Platform, "platform_campaign_id", existing.PlatformCampaignID,
			"new_status", p.Status, "error", uerr)
		return nil, mapBriefErr(uerr)
	}
	// The index message co-committed with the row on persistCtx, so a cancelled request still
	// records BOTH the platform change and its index event — previously the row could be
	// written while the publish was dropped, leaving the status right in the database and
	// stale in search for exactly the requests most likely to need reconciling.
	return campaignResult(updated), nil
}

// DeleteCampaign soft-deletes a campaign LOCALLY, freeing its (brief, platform) slot
// so the brief can be re-dispatched to that platform.
//
// It deliberately does NOT touch the ad platform. Removing the local row while a real
// paid campaign keeps spending is the worst available outcome, so the alternative —
// deleting upstream — would need a verified delete/remove API on every provider
// adapter, and none of the platform clients in internal/platform implement one. Rather
// than invent an unverified upstream call, this endpoint is explicitly local-only and
// says so in its API description: a campaign already created upstream keeps running
// until it is stopped there (the status-toggle endpoint pauses it).
//
// That is also why the delete is SOFT: the row carries platform_campaign_id, the only
// local pointer to whatever may still exist upstream. Hard-deleting would free the slot
// but destroy the sole record needed to find and stop the campaign that is still
// spending — the audit trail matters most in exactly the case that motivates deleting.
func (s *BriefService) DeleteCampaign(ctx context.Context, p *briefs.DeleteCampaignPayload) error {
	ctx, xs := s.withIndexSync(ctx, p != nil && p.XSync, "delete-campaign")
	if err := s.deleteCampaign(ctx, p); err != nil || xs == nil {
		return err
	}
	return xs.finish(ctx, nil, p.CampaignID, nil)
}

func (s *BriefService) deleteCampaign(ctx context.Context, p *briefs.DeleteCampaignPayload) error {
	_, campaignRepo, _, _, err := s.ready()
	if err != nil {
		return err
	}
	version, err := parseBriefIfMatch(p.IfMatch)
	if err != nil {
		return err
	}
	derr := campaignRepo.DeleteCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID, version,
		attributedActor(ctx, "delete campaign"), s.campaignIndexPayload(indexer.ActionDeleted))
	if errors.Is(derr, domain.ErrConflict) {
		// The repo returns ErrConflict only when the campaign's status is an unresolved
		// reconciliation marker — a mid-dispatch 'pending' claim, or a
		// 'group_created'/'unconfirmed' partial orphan. mapBriefErr would render that as
		// "the resource already exists", which describes a uniqueness violation and tells
		// the caller nothing actionable. Name the real cause and both remedies instead: an
		// in-flight dispatch clears on its own, an orphan needs reconciling.
		return &briefs.ConflictError{Code: "409", Message: "the campaign cannot be deleted while its dispatch is unresolved; if a dispatch is in flight, wait for it to finish and retry, otherwise the campaign is a partially-created orphan: reconcile it upstream, or have global_marketing_ops abandon it with POST .../campaigns/{campaign_id}/abandon once its create has finished"}
	}
	return mapBriefErr(derr)
}

// AbandonCampaign implements abandon-campaign (#774): it soft-deletes a campaign whose create was
// left unresolved, so its slot can be created again. See the repository's AbandonCampaign for the
// guard and model.CampaignAbandonable for which rows qualify.
func (s *BriefService) AbandonCampaign(ctx context.Context, p *briefs.AbandonCampaignPayload) error {
	ctx, xs := s.withIndexSync(ctx, p != nil && p.XSync, "abandon-campaign")
	if err := s.abandonCampaign(ctx, p); err != nil || xs == nil {
		return err
	}
	return xs.finish(ctx, nil, p.CampaignID, nil)
}

func (s *BriefService) abandonCampaign(ctx context.Context, p *briefs.AbandonCampaignPayload) error {
	_, campaignRepo, _, _, err := s.ready()
	if err != nil {
		return err
	}
	version, err := parseBriefIfMatch(p.IfMatch)
	if err != nil {
		return err
	}
	// Ops only, fail closed: the shared ad accounts hold every foundation's campaigns, and
	// giving up on one decides what happens to something another team may be relying on.
	if err := s.requireGlobalMarketingOps(ctx, p.ProjectID, "abandon-campaign",
		&briefs.ConnServiceUnavailableError{Code: "503", Message: "could not verify the global_marketing_ops role that abandoning a campaign requires; retry"},
		&briefs.ForbiddenError{Code: "403", Message: "abandoning a campaign requires global_marketing_ops"}); err != nil {
		return err
	}
	aerr := campaignRepo.AbandonCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID, version,
		attributedActor(ctx, "abandon campaign"), s.campaignIndexPayload(indexer.ActionDeleted))
	if errors.Is(aerr, domain.ErrConflict) {
		return &briefs.ConflictError{Code: "409", Message: "only a campaign whose create was left unresolved can be abandoned, and only once that create has finished; delete a completed campaign with delete-campaign, or retry once a create that is still running ends"}
	}
	return mapBriefErr(aerr)
}

func (s *BriefService) GetJob(ctx context.Context, p *briefs.GetJobPayload) (*briefs.JobPollResponse, error) {
	_, _, jobRepo, _, err := s.ready()
	if err != nil {
		return nil, err
	}
	j, err := jobRepo.GetJob(ctx, p.ProjectID, p.JobID)
	if err != nil {
		return nil, mapBriefErr(err)
	}
	resp := &briefs.JobPollResponse{JobID: j.ID, Status: string(j.Status)}
	if len(j.Result) > 0 {
		// The stored result is the orchestrator's per-platform outcome array; decode
		// it into the typed response shape so the OpenAPI contract is honored.
		var stored []struct {
			Platform   string   `json:"platform"`
			OK         bool     `json:"ok"`
			CampaignID string   `json:"campaign_id"`
			Error      string   `json:"error"`
			Skipped    bool     `json:"skipped"`
			HubspotURL string   `json:"hubspot_url"`
			Warnings   []string `json:"warnings"`
			// Reconcile is the orchestrator's platformResult.Reconcile (see reconcileRef):
			// identifier fields of what a lost-claim dispatch created. Decoded per value so an
			// unexpected shape is skipped rather than failing the whole poll.
			Reconcile          map[string]json.RawMessage `json:"reconcile"`
			ReconcileTruncated bool                       `json:"reconcile_truncated"`
			// The campaign row's identity (cs-1): see the orchestrator's platformResult.
			CampaignRowID string `json:"campaign_row_id"`
			SlotVersion   int    `json:"slot_version"`
			Variant       string `json:"variant"`
			FunnelStage   string `json:"funnel_stage"`
			Tactic        string `json:"tactic"`
			Reused        bool   `json:"reused"`
			// What the platform reported about a campaign it found by name and kept (#722).
			ReusedCampaign *reusedCampaignFacts `json:"reused_campaign"`
		}
		if err := json.Unmarshal(j.Result, &stored); err != nil {
			// A persisted result that won't decode is corruption, not a valid empty
			// poll response. Silently dropping it would hand back a terminal
			// succeeded/partial job with NO per-platform results — an inaccurate
			// response that masks the corruption as success. Surface it as a 500.
			slog.ErrorContext(ctx, "failed to decode persisted job result", "job_id", j.ID, "error", err)
			return nil, &briefs.InternalServerError{Code: "500", Message: "an internal server error occurred"}
		}
		if len(stored) == 0 && (j.Status == model.JobSucceeded || j.Status == model.JobPartial) {
			// null/[] decode to an empty slice with len(j.Result) > 0, so they slip
			// past the outer length guard. A succeeded/partial job is an aggregate
			// over per-platform outcomes and MUST carry them; an empty decoded slice
			// on such a terminal status means the stored row is corrupt.
			slog.ErrorContext(ctx, "terminal job has empty per-platform results", "job_id", j.ID, "status", j.Status)
			return nil, &briefs.InternalServerError{Code: "500", Message: "an internal server error occurred"}
		}
		resp.Result = make([]*briefs.PlatformResult, 0, len(stored))
		for _, r := range stored {
			pr := &briefs.PlatformResult{Platform: r.Platform, OK: r.OK}
			// Which of the brief's campaigns this is (cs-1); every field absent on a job
			// recorded before they existed, or on a failure that reached no row.
			pr.CampaignRowID = optStr(r.CampaignRowID)
			if r.SlotVersion > 0 {
				sv := r.SlotVersion
				pr.SlotVersion = &sv
			}
			pr.Variant = optStr(r.Variant)
			pr.FunnelStage = optStr(r.FunnelStage)
			pr.Tactic = optStr(r.Tactic)
			if r.Reused {
				reused := true
				pr.Reused = &reused
				pr.ReusedCampaign = reusedCampaignResponse(r.ReusedCampaign)
			}
			if r.CampaignID != "" {
				id := r.CampaignID
				pr.CampaignID = &id
			}
			if r.HubspotURL != "" {
				u := r.HubspotURL
				pr.HubspotURL = &u
			}
			if len(r.Warnings) > 0 {
				pr.Warnings = append([]string(nil), r.Warnings...)
			}
			pr.Reconcile = reconcileIdentifiers(r.Reconcile)
			if r.ReconcileTruncated {
				t := true
				pr.ReconcileTruncated = &t
			}
			switch {
			case r.Skipped && !r.OK:
				// A SKIPPED platform is OK=false but is NOT a failure — a concurrent
				// dispatch already owns the (brief, platform) claim and is creating it.
				// The orchestrator persists a skip with BOTH Skipped=true AND a raw
				// internal Error string, so this case MUST be checked before the Error
				// case or the friendly message below is unreachable and polling leaks
				// the internal string. The generated PlatformResult has no dedicated
				// "skipped" field (a Goa design change / regen, tracked in LFXV2-2665),
				// so surface the deferral through Error with an explicit non-failure
				// message rather than leaving an unexplained ok=false that reads as a
				// silent failure.
				msg := "skipped: a concurrent request already owns this platform's campaign creation (not a failure)"
				pr.Error = &msg
			case r.Error != "":
				e := r.Error
				pr.Error = &e
			}
			resp.Result = append(resp.Result, pr)
		}
	} else if j.Status == model.JobSucceeded || j.Status == model.JobPartial {
		// A succeeded/partial job is an AGGREGATE over per-platform outcomes, so it
		// must carry those results. An empty/absent result on such a terminal status
		// means the stored row is corrupt (results lost); returning a 200 with no
		// results would misrepresent corruption as a successful dispatch. A 'failed'
		// job legitimately can carry only an error (e.g. a result-marshal failure),
		// so it is not held to this invariant.
		slog.ErrorContext(ctx, "terminal job has no per-platform results", "job_id", j.ID, "status", j.Status)
		return nil, &briefs.InternalServerError{Code: "500", Message: "an internal server error occurred"}
	}
	if j.Error != "" {
		errMsg := j.Error // copy: don't hand out a pointer aliasing the source struct field
		resp.Error = &errMsg
	}
	return resp, nil
}

// ─── mapping helpers ───

// reconcileIdentifiers maps a stored platformResult.Reconcile map onto the typed poll response,
// sorted by key so two polls of one job render identically. The orchestrator stores each
// identifier as a string, a string array or a string map, and flags a cut value with a sibling
// "<key>Truncated": true; a flag folds into its identifier's truncated field rather than becoming
// an entry of its own. Any other shape is skipped: the stored result is this service's own
// output, so an unknown shape is a newer writer's field, not corruption worth failing the poll.
func reconcileIdentifiers(stored map[string]json.RawMessage) []*briefs.ReconcileIdentifier {
	if len(stored) == 0 {
		return nil
	}
	const truncatedSuffix = "Truncated"
	byKey := make(map[string]*briefs.ReconcileIdentifier, len(stored))
	truncated := map[string]bool{}
	for k, raw := range stored {
		var flag bool
		if strings.HasSuffix(k, truncatedSuffix) && json.Unmarshal(raw, &flag) == nil {
			if flag {
				truncated[strings.TrimSuffix(k, truncatedSuffix)] = true
			}
			continue
		}
		var str string
		var list []string
		var entries map[string]string
		switch {
		case json.Unmarshal(raw, &str) == nil:
			byKey[k] = &briefs.ReconcileIdentifier{Key: k, Values: []string{str}}
		case json.Unmarshal(raw, &list) == nil:
			byKey[k] = &briefs.ReconcileIdentifier{Key: k, Values: list}
		case json.Unmarshal(raw, &entries) == nil:
			byKey[k] = &briefs.ReconcileIdentifier{Key: k, Entries: entries}
		}
	}
	if len(byKey) == 0 {
		return nil
	}
	keys := make([]string, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]*briefs.ReconcileIdentifier, 0, len(keys))
	for _, k := range keys {
		id := byKey[k]
		if truncated[k] {
			t := true
			id.Truncated = &t
		}
		out = append(out, id)
	}
	return out
}

func briefResult(b *model.CampaignBrief) *briefs.Brief {
	// Both are REQUIRED on the response, so the generated type takes plain strings rather than
	// pointers -- which matches the row: the columns are NOT NULL, and an omitted delivery type is
	// resolved to paid at write time rather than stored as absent. The locals exist only to convert
	// `model.DeliveryType` to its underlying string.
	deliveryType := string(b.DeliveryType)
	stage := b.Stage
	return &briefs.Brief{
		ID:          b.ID,
		ProjectID:   b.ProjectID,
		ProgramType: string(b.ProgramType),
		EventSlug:   b.EventSlug,
		// Returned so a caller can tell WHICH brief it received. With one event holding a paid brief
		// and an email series, a response naming only the slug is ambiguous about its own row.
		DeliveryType: deliveryType,
		Stage:        stage,
		URL:          optStr(b.URL),
		Platforms:    unmarshalStrings(b.Platforms),
		EventDetails: unmarshalAny(b.EventDetails),
		Copy:         unmarshalAny(b.Copy),
		Keywords:     unmarshalAny(b.Keywords),
		Targeting:    unmarshalAny(b.Targeting),
		Status:       string(b.Status),
		Version:      b.Version,
		Etag:         optStr(briefETag(b.Version)),
	}
}

// briefETag renders the version as a quoted HTTP entity-tag (RFC 7232), e.g.
// `"3"`. parseBriefIfMatch accepts both this quoted form and a bare integer, so
// a client can round-trip the returned validator.
func briefETag(version int64) string { return `"` + strconv.FormatInt(version, 10) + `"` }

// expectedSlotVersions validates the create input's expected_slot_versions against new_version
// and the selected platforms (cs-1).
//
// With new_version it is REQUIRED for every selected platform: it is the compare-and-set that
// makes a repeat of the request (a double click, a reload, a second tab, a replay after a lost
// response) return the campaign it already made instead of creating another, so a request without
// it is refused rather than run without that protection. This tightens the contract for
// new_version callers; none existed in this service's clients when it landed. Without
// new_version it is refused: a plain create is already a retry, and silently ignoring a
// compare-and-set the caller believes is in force would be worse than saying so. A key that is
// not a selected platform, or a negative value, is refused too.
func expectedSlotVersions(newVersion bool, in map[string]int, platforms []model.Provider) (map[model.Provider]int, error) {
	if !newVersion {
		if len(in) > 0 {
			return nil, &briefs.BadRequestError{Code: "400", Message: "expected_slot_versions applies only with new_version; omit it, or set new_version to create another campaign"}
		}
		return nil, nil
	}
	selected := make(map[model.Provider]bool, len(platforms))
	for _, p := range platforms {
		selected[p] = true
	}
	out := make(map[model.Provider]int, len(in))
	for k, v := range in {
		prov := model.Provider(k)
		if !selected[prov] {
			return nil, &briefs.BadRequestError{Code: "400", Message: fmt.Sprintf("expected_slot_versions names %q, which is not a selected platform", k)}
		}
		if v < 0 {
			return nil, &briefs.BadRequestError{Code: "400", Message: fmt.Sprintf("expected_slot_versions[%s] must be 0 or more", k)}
		}
		out[prov] = v
	}
	for _, p := range platforms {
		if _, ok := out[p]; !ok {
			return nil, &briefs.BadRequestError{Code: "400", Message: fmt.Sprintf(
				"new_version requires expected_slot_versions for every selected platform; missing %s (the slot_version of the latest campaign you saw on it, or 0 for none)", p)}
		}
	}
	return out, nil
}

// campaignLabels validates the create input's funnel_stage and tactic (cs-1). The design Enums
// already refuse anything else at the HTTP boundary; this re-checks them so no caller of the
// service — and no future transport — can put an unlisted value on a campaign row or into an
// upstream name, and so the refusal happens before any job or upstream call.
//
// Labels are accepted only when every selected platform names campaigns by stage
// (model.ProviderNamesByStage: every ad platform since cs-4, HubSpot excluded): stored on another platform now, they would
// mismatch the name that platform composes once it adds the stage, and a re-dispatch would then
// miss the existing campaign and create a duplicate.
func campaignLabels(stage, tactic *string, platforms []model.Provider) (model.CampaignLabels, error) {
	var l model.CampaignLabels
	if stage != nil || tactic != nil {
		for _, p := range platforms {
			if !model.ProviderNamesByStage(p) {
				return l, &briefs.BadRequestError{Code: "400", Message: fmt.Sprintf(
					"funnel_stage and tactic are not supported for %s yet; omit them, or create %s campaigns in a separate request", p, p)}
			}
		}
	}
	if stage != nil {
		s := model.FunnelStage(*stage)
		if !s.Valid() {
			return l, &briefs.BadRequestError{Code: "400", Message: "funnel_stage must be one of top, mid, lower"}
		}
		l.FunnelStage = &s
	}
	if tactic != nil {
		t := model.Tactic(*tactic)
		if !t.Valid() {
			return l, &briefs.BadRequestError{Code: "400", Message: "tactic must be one of prospecting, retargeting, lookalike, keyword, competitor, content-promotion"}
		}
		l.Tactic = &t
	}
	return l, nil
}

func campaignResult(c *model.Campaign) *briefs.Campaign {
	budgetAmount, budgetType := budgetResult(c.BudgetAmount, c.BudgetType)
	return &briefs.Campaign{
		ID:                 c.ID,
		ProjectID:          c.ProjectID,
		BriefID:            c.BriefID,
		Platform:           string(c.Platform),
		PlatformCampaignID: optStr(c.PlatformCampaignID),
		CampaignName:       c.CampaignName,
		Status:             c.Status,
		SlotVersion:        model.NormalizeSlotVersion(c.SlotVersion),
		Variant:            optStr(model.NormalizeVariant(c.Variant)),
		FunnelStage:        funnelStageResult(c.FunnelStage),
		Tactic:             tacticResult(c.Tactic),
		CreatedAt:          createdAtResult(c.CreatedAt),
		BiddingStrategy:    biddingStrategyResult(c.BiddingStrategy),
		MaxCpcBid:          c.MaxCPCBid,
		BudgetAmount:       budgetAmount,
		BudgetType:         budgetType,
		Adopted:            adoptedFlag(c),
		Version:            c.Version,
		Etag:               optStr(briefETag(c.Version)),
	}
}

// funnelStageResult, tacticResult and createdAtResult render the stored labels and claim time;
// an unlabelled row stays absent rather than "", and a zero time (a row built in memory, never
// read back) is absent rather than year 1.
func funnelStageResult(s *model.FunnelStage) *string {
	if s == nil {
		return nil
	}
	v := string(*s)
	return &v
}

func tacticResult(t *model.Tactic) *string {
	if t == nil {
		return nil
	}
	v := string(*t)
	return &v
}

func createdAtResult(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	v := t.UTC().Format(time.RFC3339)
	return &v
}

// budgetResult renders the recorded budget (#712) as a pair: both or neither. Every writer sets
// the two columns together, but nothing in the schema ties them, and an amount without its pacing
// (or a pacing without an amount) says nothing a caller can show — pacingFor refuses the same
// half-recorded row for the same reason.
func budgetResult(amount *float64, bt *model.BudgetType) (*float64, *string) {
	if amount == nil || bt == nil {
		return nil, nil
	}
	a, t := *amount, string(*bt)
	return &a, &t
}

// biddingStrategyResult renders the recorded create-time bidding strategy; nil (not recorded)
// stays absent rather than becoming "".
func biddingStrategyResult(bs *model.BiddingStrategy) *string {
	if bs == nil {
		return nil
	}
	v := string(*bs)
	return &v
}

// adoptedFlag is the campaign's optional `adopted` attribute: true for a row bound by
// adopt-campaign, ABSENT otherwise. Absent rather than false because the marker is only as old
// as its stamp — a row adopted before it, on any platform but LinkedIn, carries none — so
// "not recorded as adopted" is the honest reading, and it is what the omitempty index field
// says too.
func adoptedFlag(c *model.Campaign) *bool {
	if !model.CampaignAdopted(c) {
		return nil
	}
	t := true
	return &t
}

// parseBriefIfMatch converts the If-Match header to a version (428 if missing,
// 400 if non-numeric), returning briefs-package errors.
func parseBriefIfMatch(ifMatch *string) (int64, error) {
	if ifMatch == nil || *ifMatch == "" {
		return 0, &briefs.PreconditionRequiredError{Code: "428", Message: "an If-Match header is required"}
	}
	// Accept the bare version we emit and a standards-compliant STRONG quoted
	// entity-tag (RFC 7232 `If-Match: "3"`). Reject a weak validator (`W/"3"`):
	// RFC 7232 §3.1 requires If-Match to use the strong comparison function, so a
	// weak tag must NOT authorize a write.
	raw := strings.TrimSpace(*ifMatch)
	if strings.HasPrefix(raw, "W/") || strings.HasPrefix(raw, "w/") {
		return 0, &briefs.BadRequestError{Code: "400", Message: "If-Match must be a strong validator; weak tags (W/\"…\") are not accepted"}
	}
	// Strip exactly one balanced pair of surrounding quotes; reject an unbalanced
	// quote (e.g. `"3` or `3"`) rather than silently accepting it as version 3.
	hasOpen := strings.HasPrefix(raw, `"`)
	hasClose := strings.HasSuffix(raw, `"`)
	switch {
	case hasOpen && hasClose && len(raw) >= 2:
		raw = raw[1 : len(raw)-1]
	case hasOpen || hasClose:
		return 0, &briefs.BadRequestError{Code: "400", Message: "If-Match has an unbalanced quote"}
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, &briefs.BadRequestError{Code: "400", Message: "If-Match must be an integer version"}
	}
	return v, nil
}

// deliveryTypeOrPaid resolves an ABSENT delivery type to the surface that wrote the brief.
//
// Absent means paid, and that is a statement about history rather than a convenience: paid was the
// only surface whose brief could be saved before 000030, so a caller that names none is a caller
// that predates the distinction.
//
// Only absence defaults. An earlier revision also coerced an UNRECOGNISED value to paid, reasoning
// that the column's CHECK would otherwise turn a typo into a write error. That was wrong twice
// over. It could not fire for an HTTP caller -- the generated validator rejects a non-enum
// delivery_type before this runs -- so it could only ever act on a value the design admitted and
// the model did not, which is precisely the drift you want to fail loudly. And under 000030's
// widened key, `(project, slug, paid-marketing, ”)` is the REAL paid brief's slot: silently
// filing a misspelled email brief there does not correct the typo, it aims the write at another
// brief. A bad value now reaches the CHECK and the write fails, which is the correct outcome.
func deliveryTypeOrPaid(v *string) model.DeliveryType {
	if v == nil {
		return model.DeliveryPaidMarketing
	}
	return model.DeliveryType(*v)
}

// deliveryChannelKind maps a brief's delivery surface to the channel its campaigns must use.
//
// The two vocabularies are separate on purpose -- `DeliveryType` describes what a BRIEF is,
// `ChannelKind` what a PROVIDER does -- and this is the one place they meet. An unrecognised
// surface maps to paid, matching every other "unsaid means paid" rule in this file; it is
// unreachable in practice, since a brief's delivery type is constrained by both the design enum
// and the column's CHECK.
//
// Survey rides the EMAIL channel. A survey or report promotion is an email send staged as a
// HubSpot draft, so the surface differs from `email` in where its facts come from and which stages
// it offers, not in where it is delivered. Left out of this switch it fell into the paid default
// and `CreateCampaigns` refused the only channel it can use -- "platform hubspot is a email
// channel, but this brief was authored for survey" -- after every earlier step had succeeded.
func deliveryChannelKind(d model.DeliveryType) model.ChannelKind {
	switch d {
	case model.DeliveryEmail, model.DeliverySurvey, model.DeliveryNewsletter:
		return model.ChannelEmail
	default:
		return model.ChannelPaidAds
	}
}

// briefIdentityPairProblem reports why a delivery_type/stage COMBINATION cannot exist, or nil.
//
// The two columns validate independently at the edge -- Goa's enums accept every value here -- so
// nothing before this point can see that `(paid-marketing, "Registration Push")` and
// `(email, "")` are not briefs the product has. Paid has no series, and an email send is always
// some stage.
//
// Checked HERE rather than left to migration 000030's `campaign_briefs_delivery_stage_pair_valid`
// because a CHECK violation is SQLSTATE 23514, which no repository path classifies, so it reaches
// the caller as a 500 for a request that is simply invalid. The constraint stays as the backstop
// for writers that never pass through this service; this is the answer an API client gets.
//
// The stage list is deliberately `emailstage.Names()` rather than a fourth hand-written copy --
// see TestPublishedStageEnumMatchesEmailStageNames, which pins the published enum to the same
// function.
func briefIdentityPairProblem(delivery model.DeliveryType, stage string) error {
	switch delivery {
	case model.DeliveryPaidMarketing:
		if stage != "" {
			return fmt.Errorf("%w: a paid-marketing brief has no series, so its stage must be empty, got %q",
				domain.ErrBriefIdentityPairInvalid, stage)
		}
		return nil
	case model.DeliveryEmail:
		if slices.Contains(emailstage.Names(), stage) {
			return nil
		}
		return fmt.Errorf("%w: an email brief names one send in the series, so its stage must be one of %v, got %q",
			domain.ErrBriefIdentityPairInvalid, emailstage.Names(), stage)
	case model.DeliverySurvey:
		// A SEPARATE list, not a widened one: a survey brief's stage names the asset being
		// promoted, so `(survey, "Final Countdown")` is as wrong as `(email, "Survey Promo")`.
		// The column's pair CHECK (000052) enforces the same split, and this is the HTTP-edge
		// copy of it.
		if slices.Contains(emailstage.SurveyNames(), stage) {
			return nil
		}
		return fmt.Errorf("%w: a survey brief names the asset it promotes, so its stage must be one of %v, got %q",
			domain.ErrBriefIdentityPairInvalid, emailstage.SurveyNames(), stage)
	case model.DeliveryNewsletter:
		// Its own list for the reason survey has one: `(newsletter, "Final Countdown")` names no
		// brief the product has. An issue is told apart by its event_slug, not its stage.
		if slices.Contains(emailstage.NewsletterNames(), stage) {
			return nil
		}
		return fmt.Errorf("%w: a newsletter brief is one issue, so its stage must be one of %v, got %q",
			domain.ErrBriefIdentityPairInvalid, emailstage.NewsletterNames(), stage)
	default:
		// Anything else, INCLUDING the empty string. An earlier revision accepted `""` as paid, to
		// spare a direct Go caller that leaves the field at its zero value -- but both call sites
		// now normalize before calling here (`CreateBrief` via `deliveryTypeOrPaid`, `FindBrief`
		// via its own zero check), so the only way to reach this with `""` is to pass it
		// EXPLICITLY. The model says that is not a delivery type: `DeliveryType.Valid()` rejects
		// it and the column's CHECK refuses it. Accepting it here contradicted both, and the
		// "only absence defaults" rule the rest of this file states.
		//
		// Unreachable through HTTP for any other value -- the generated validator rejects a
		// non-enum delivery_type first -- but the pair cannot be judged without knowing the
		// surface, and the CHECK would refuse the write regardless.
		return fmt.Errorf("%w: unknown delivery type %q", domain.ErrBriefIdentityPairInvalid, delivery)
	}
}

// assertedDeliveryType carries an update caller's explicit delivery_type through as a claim about
// the brief's identity, preserving ABSENCE. It deliberately does not default: unlike
// deliveryTypeOrPaid, whose nil-means-paid rule is about what a NEW brief IS, a nil here means the
// request said nothing about identity and the guard must skip it. Defaulting would turn every
// ordinary content edit on an email brief into a rejected attempt to move it to the paid surface.
func assertedDeliveryType(v *string) *model.DeliveryType {
	if v == nil {
		return nil
	}
	d := model.DeliveryType(*v)
	return &d
}

func mapBriefErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, domain.ErrNotFound):
		return &briefs.NotFoundError{Code: "404", Message: "the resource was not found"}
	case errors.Is(err, domain.ErrStaleApproval):
		// The approve→dispatch guard fired: the brief lost approval (or its version
		// changed) between the approval read and the guarded job insert. This is a
		// state conflict, not a uniqueness one — tell the client to refresh and
		// re-approve, which "already exists" would misdescribe.
		return &briefs.ConflictError{Code: "409", Message: "brief is no longer approved at the expected version; refresh and re-approve, then retry"}
	case errors.Is(err, domain.ErrCampaignWriteInProgress):
		// The claim is a try-lock, not a wait (see domain.ErrCampaignWriteInProgress). The
		// caller's ETag may be perfectly current, so 412 would send them off to refetch and
		// rebuild a request that was already correct — the right advice is simply to retry.
		return &briefs.ConflictError{Code: "409", Message: "another write to this campaign is already in progress; retry shortly"}
	case errors.Is(err, domain.ErrBriefIdentityPairInvalid):
		// 400, not 409: nothing conflicts and no state is in the way -- the request itself names a
		// combination that cannot exist. The message carries the pair, because each value alone is
		// valid and a caller told only "invalid stage" would look at a stage that is on the list.
		return &briefs.BadRequestError{Code: "400", Message: err.Error()}
	case errors.Is(err, domain.ErrBriefIdentityImmutable):
		// A 409 like the others, but the generic "already exists" would be actively misleading:
		// nothing conflicts, and the caller's request was well formed. What they attempted is
		// not an edit at all -- delivery_type and stage identify WHICH brief this is, so
		// changing one names a different brief. Say what to do instead, because "immutable"
		// alone leaves a caller who wants a second channel or another send with no next step.
		return &briefs.ConflictError{Code: "409", Message: "a brief's delivery type and stage are part of its identity and cannot be changed; create a brief for the other surface or stage instead"}
	case errors.Is(err, domain.ErrABTestUnsupportedSendType):
		// A 409 with a reason, unlike the briefs conflicts above that carry prose only: this is the
		// one refusal whose caller must act on WHICH setting is at fault (choose another source
		// email, or drop the A/B test), and the front end shows no upstream text for any other
		// rejection, so it needs a discriminator it can key on rather than this message. The text
		// is fixed on purpose -- it reaches the caller, so it must never embed the source email id
		// or anything HubSpot returned.
		return &briefs.ConflictError{
			Code:    "409",
			Reason:  conflictReason("ab_test_unsupported_send_type"),
			Message: domain.ErrABTestUnsupportedSendType.Error() + "; choose a source email that is not set to send by time zone, or turn the A/B test off",
		}
	case errors.Is(err, domain.ErrCreateConfigInvalid):
		// A create pre-check refused the config before any platform was asked. Its message is
		// fixed, caller-safe text by the sentinel's contract, and it is the actionable part.
		return &briefs.BadRequestError{Code: "400", Message: err.Error()}
	case errors.Is(err, domain.ErrCreativeAssetQuotaExceeded):
		// Both 409s below carry a reason for ab_test_unsupported_send_type's purpose: a folder
		// upload sends many files and has to branch on WHICH refusal it got -- stop and prompt the
		// user to free space, versus skip this one file -- and the two are indistinguishable from
		// prose. The remedy names the endpoint that provides it, because "the brief is full" with
		// no way to empty it is not actionable.
		return &briefs.ConflictError{
			Code:    "409",
			Reason:  conflictReason("creative_asset_quota_exceeded"),
			Message: domain.ErrCreativeAssetQuotaExceeded.Error() + "; delete an asset from the brief and retry",
		}
	case errors.Is(err, domain.ErrCreativeAssetInUse):
		return &briefs.ConflictError{
			Code:    "409",
			Reason:  conflictReason("creative_asset_in_use"),
			Message: domain.ErrCreativeAssetInUse.Error() + "; delete that campaign, or reconcile a dispatch stuck pending, then retry",
		}
	case errors.Is(err, domain.ErrCreativeAssetReferenceMissing):
		// The inverse refusal to creative_asset_in_use above, and it carries a reason for the
		// same purpose: a client that just lost an asset has to tell "re-upload the image" from
		// "the brief is full" or "someone else is writing", and prose alone does not give it
		// that. err.Error() rather than the sentinel's text because the repo appends the ids
		// that failed to resolve — supplied by this request and canonicalized, never anything a
		// platform returned — and naming them is what makes the remedy actionable when a config
		// references more than one asset.
		return &briefs.ConflictError{
			Code:    "409",
			Reason:  conflictReason(conflictReasonCreativeAssetReferenceMissing),
			Message: err.Error() + "; upload the asset again, or remove the reference, then retry",
		}
	case errors.Is(err, domain.ErrConflict):
		return &briefs.ConflictError{Code: "409", Message: "the resource already exists"}
	case errors.Is(err, domain.ErrPreconditionFailed):
		return &briefs.PreconditionFailedError{Code: "412", Message: "the supplied ETag does not match the current version"}
	}
	// Preserve errors that are already typed briefs API errors (e.g. the typed
	// 503 the orchestrator returns during graceful shutdown, or a 400/428/412
	// constructed upstream) so their advertised status isn't flattened to 500.
	var (
		unavail   *briefs.ConnServiceUnavailableError
		badReq    *briefs.BadRequestError
		notFound  *briefs.NotFoundError
		conflict  *briefs.ConflictError
		preFailed *briefs.PreconditionFailedError
		preReq    *briefs.PreconditionRequiredError
	)
	switch {
	case errors.As(err, &unavail), errors.As(err, &badReq), errors.As(err, &notFound),
		errors.As(err, &conflict), errors.As(err, &preFailed), errors.As(err, &preReq):
		return err
	default:
		return &briefs.InternalServerError{Code: "500", Message: "an internal server error occurred"}
	}
}

func marshalStrings(ss []string) json.RawMessage {
	if len(ss) == 0 {
		return nil
	}
	b, _ := json.Marshal(ss)
	return b
}

func unmarshalStrings(j json.RawMessage) []string {
	if len(j) == 0 {
		return nil
	}
	var ss []string
	_ = json.Unmarshal(j, &ss)
	return ss
}

func marshalAny(v any) json.RawMessage {
	if v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}

// unmarshalAny decodes a stored JSONB column back into an arbitrary value for
// the response. Returns nil for empty/undecodable input so the response omits
// the field rather than surfacing malformed data.
func unmarshalAny(j json.RawMessage) any {
	if len(j) == 0 {
		return nil
	}
	var v any
	if err := json.Unmarshal(j, &v); err != nil {
		return nil
	}
	return v
}

// errSummaryMaxRunes caps how much of an ad-platform error reaches structured logs.
// 200 runes is enough to identify the failure class (Graph's "(#100) Invalid parameter",
// an HTTP status line, a transport error) without letting an unbounded upstream body
// dominate a log record.
const errSummaryMaxRunes = 200

// safeErrSummary renders err for a log field after stripping the two properties that
// make a platform error unsafe to log verbatim: non-printable characters and unbounded
// length.
//
// The metrics failure path is platform-agnostic — every ReadMetrics implementation
// funnels through it — so it cannot assume each platform client has already scrubbed
// its response text. Meta's *meta.APIError.Error() in particular renders the Graph
// API's Message field verbatim, and the non-Graph fallback populates that field from
// the RAW response body (internal/platform/meta/client.go:589-612). Unbounded upstream
// text bloats log storage, and control characters make a record unreadable — or, in a
// LINE-ORIENTED sink, can split one record into several. That last effect is
// handler-dependent, not universal: slog's TextHandler and JSONHandler both quote and
// escape string values, so neither forges a line on its own. The guard is here because
// the sink is not this package's to choose, and the cost of normalising is a single
// pass over at most 200 runes.
//
// Newlines, tabs, carriage returns and every other non-graphic rune are replaced with
// U+FFFD rather than dropped, so the substitution is visible in the record instead of
// silently changing the text. Truncation is marked with a trailing ellipsis.
//
// This is deliberately scoped to the log call rather than to Meta's Error() itself:
// that method's raw-body behavior is pre-existing, tested, and relied on elsewhere for
// campaign-creation diagnostics.
func safeErrSummary(err error) string {
	if err == nil {
		return ""
	}
	var b strings.Builder
	n := 0
	for _, r := range err.Error() {
		if n == errSummaryMaxRunes {
			b.WriteString("…")
			break
		}
		if unicode.IsGraphic(r) {
			b.WriteRune(r)
		} else {
			b.WriteRune(unicode.ReplacementChar)
		}
		n++
	}
	return b.String()
}

// briefMetricsConcurrency bounds how many platform metrics reads run at once for ONE
// brief-wide request.
//
// Deliberately small and local rather than shared with the dispatch semaphore: these are
// read-only GETs that create nothing, so they need none of dispatch's spend-safety
// ceilings, and borrowing that semaphore would let a metrics read starve a paid create
// waiting for a slot. A brief carries at most one live campaign per (platform, variant),
// so in practice this is already close to the natural width.
const briefMetricsConcurrency = 4

// briefMetricsRow is one campaign's outcome, before it is rendered into the wire type.
type briefMetricsRow struct {
	campaign *model.Campaign
	metrics  *model.CampaignMetrics
	// window is the window this row was actually READ over, which is not always the
	// requested one: with no request-level window the default is platform-aware, and X Ads
	// falls back to a narrower range than the other platforms.
	window model.MetricsWindow
	status string
	reason string
	// pacing is derived after the read, on the request goroutine, from the campaign's own
	// budget and flight. Zero-valued (Computable=false) on every row that carries no
	// measurement, and on measured rows with no budget or usable flight.
	pacing rules.Pacing
	// deliveryExpected records whether this campaign's flight has run long enough for an
	// absence of delivery to be evidence. Derived alongside pacing so both read the same `now`.
	deliveryExpected bool
	// windowOverlapDays is how much of the READ window falls inside the campaign's flight. Zero
	// means the window describes a period the campaign did not exist in, so neither its spend
	// nor its impressions are evidence about anything.
	windowOverlapDays float64
}

// noMetricsInWindowReason is the consumer-facing sentence for domain.ErrNoMetricsInWindow,
// shared by the campaign-scoped 409 and the aggregate not_ready row so the two never drift.
//
// HubSpot gets its own wording. On the email channel this is the ORDINARY state -- Dispatch
// stages a draft and a human sends it in HubSpot -- and the generic sentence ("may not have
// run inside the window ... may no longer exist upstream") read as an error to the operators
// who saw it on every unsent draft (product feedback, 2026-12-03). The three causes are still
// indistinguishable upstream, so the sentence still names all three; it names them in the
// email channel's own terms and leads with the one that is almost always true. Other
// platforms keep the generic sentence, whose causes are the right ones for an ad campaign.
func noMetricsInWindowReason(platform model.Provider) string {
	if platform == model.ProviderHubSpot {
		return "HubSpot has no send statistics for this email yet. It is still an unsent draft, was sent outside the selected window, or was deleted in HubSpot."
	}
	return "the platform reported no data for this campaign in the requested window — it may not have run inside the window, may not have been sent or started yet, or may no longer exist upstream"
}

// classifyBriefMetricsErr maps a per-campaign read failure onto the row status vocabulary
// and a consumer-safe sentence.
//
// The mapping is derived from GetCampaignMetrics, which expresses these same states as
// distinct HTTP responses. An aggregate cannot: one campaign's 409 must not fail the other
// five, so each becomes a row status instead.
//
// The returned reason is a FIXED string chosen here, never the adapter's error text. Those
// errors can carry a platform's own response body or operator-supplied account identifiers
// (see the redaction note on GetCampaignMetrics' account-mismatch arm), and this value is
// rendered to an API consumer.
func classifyBriefMetricsErr(err error, platform model.Provider) (status, reason string) {
	switch {
	case errors.Is(err, ErrMetricsUnsupported):
		return "unsupported", "metrics reads are not supported for this campaign's platform"
	case errors.Is(err, ErrMetricsWindowUnsupported):
		if platform == model.ProviderTwitterAds {
			return "unsupported", "X Ads supports only today, yesterday, and last_7_days windows (API cap: 7-day queryable range)"
		}
		return "unsupported", "this window is not supported for the campaign's platform"
	case errors.Is(err, ErrCampaignNotProvisioned):
		return "not_ready", "campaign is not fully provisioned — it has no platform campaign id yet"
	case errors.Is(err, domain.ErrNoMetricsInWindow):
		// NOT an error state. The email channel stages a DRAFT, so every read before a human
		// presses send looks exactly like this; classifying it as a failure would send an
		// operator to investigate a healthy integration.
		return "not_ready", noMetricsInWindowReason(platform)
	case errors.Is(err, domain.ErrCampaignProvenanceUnknown):
		return "connection_problem", "this campaign does not record which platform account it was created under, so its metrics cannot be resolved safely — it must be re-dispatched before it can be read"
	case errors.Is(err, ErrCampaignAccountMismatch):
		return "connection_problem", "the campaign belongs to a different account than this project's current connection — reconnect the original account to read its metrics"
	case errors.Is(err, domain.ErrCredentialDecryptionFailed):
		// NOT `failed`. Retrying cannot help, and the advice `failed` carries ("try again")
		// is wrong twice over: this is either one corrupted row or a rotated
		// CREDENTIAL_ENCRYPTION_KEY failing every project at once, and this path cannot tell
		// them apart. GetCampaignMetrics answers 500 here for the same reason.
		//
		// Placed ABOVE the connection arms because creds.go wraps this WITHOUT
		// ErrConnectionNotUsable (unlike the other credential defects), so those arms do not
		// catch it and it would otherwise reach the retryable default.
		// Operator-scoped wording deliberately: "reconnect the platform" is WRONG for the two
		// causes this sentinel actually covers. A rotated CREDENTIAL_ENCRYPTION_KEY is repaired
		// by fixing the deployment, not by any reconnect, and when the credentials came from
		// the shared LF fallback the project has no connection of its own to reconnect. This
		// path cannot tell the two apart, so the message names neither and points at the one
		// actor who can act on either.
		return "connection_problem", "this campaign's stored credentials could not be decrypted — an operator must investigate before metrics can be read"
	case errors.Is(err, domain.ErrSystemConnectionMissing):
		// ABOVE the ErrNotFound arm, which is wrapped alongside this one. The brief-level
		// summary must not tell a reader to connect a platform when the actual fault is that
		// this deployment forces the shared LF account and nobody installed it — that is an
		// operator's repair, and pointing at the project's own connection hides it.
		return "connection_problem", "this deployment runs paid-ads campaigns on the shared LF ad account and that connection is not installed — an operator must install it before metrics can be read"
	case errors.Is(err, domain.ErrNotFound):
		// PERMANENT: no connection row exists for this (project, provider) and the shared
		// system row did not cover it. There is nothing to retry against — the fix is to
		// connect the platform. GetCampaignMetrics answers 404.
		return "connection_problem", "this project has no connection for the campaign's channel — connect it before reading metrics"
	case errors.Is(err, domain.ErrServiceDefect):
		// ABOVE every connection arm below. This is the per-campaign row of a brief-wide
		// read, so it carries no status code — but it carries the STRING an operator reads,
		// and "reconnect it" is the same provably useless remedy a 409 would have been.
		// `connection_problem` would be a misdiagnosis outright: the connection is fine.
		//
		// `failed` rather than a new status: the vocabulary is a consumer-facing contract,
		// and `failed` already means "not this campaign's configuration, and retrying is the
		// caller's only move" — which is true here, since only a deploy changes the outcome.
		// The message is what distinguishes it, and it names no remedy the reader owns.
		return "failed", "this campaign's metrics could not be read because of a defect in this service — the connection is not at fault and needs no repair; the failure has been logged for the LFX team"
	case errors.Is(err, domain.ErrSystemConnectionNotUsable):
		// Its OWN arm, above the general one, because the remedy differs and the general
		// wording is unfollowable here: this fires when the project has NO connection of its
		// own and fell back to the shared LF system row, so there is nothing for the project
		// to reconnect. creds.go wraps this ALONGSIDE ErrConnectionNotUsable, so a merged arm
		// silently answers with the wrong instruction — which is what makes the tag decorative.
		return "connection_problem", "this project has no connection of its own for the campaign's platform and the shared LF connection is not usable — an operator must repair it"
	case errors.Is(err, domain.ErrAccountNotSelected):
		// Above the general arm: production wraps this ALONGSIDE ErrConnectionNotUsable, so a
		// merged arm matches first and tells the operator to reconnect credentials when the
		// actual fix is choosing an ad account on the connection they already have.
		return "connection_problem", "no ad account has been selected on this project's connection for the campaign's platform — choose one to read metrics"
	case errors.Is(err, domain.ErrConnectionNotUsable):
		return "connection_problem", "this project's connection for the campaign's platform is not usable — reconnect it to read metrics"
	default:
		// Transient by default. An unrecognised failure is far more likely to be an upstream
		// outage than a permanent state, and `failed` is the status that tells a consumer
		// retrying may help — the opposite advice from `unsupported`.
		return "failed", "the platform could not be reached for this campaign"
	}
}

// GetBriefMetrics reads live metrics for every campaign on a brief in one request.
//
// A per-campaign failure does NOT fail the request. Each row carries its own status, and a
// row that could not be read carries NO metrics rather than zeroes — a zero is a claim, and
// substituting one for an unreadable campaign is what turns an outage into an apparent
// performance result.
func (s *BriefService) GetBriefMetrics(ctx context.Context, p *briefs.GetBriefMetricsPayload) (*briefs.BriefMetrics, error) {
	briefRepo, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	// Read the brief first so a missing or archived brief is a 404 for the REQUEST, rather
	// than an empty row set that reads as "this brief has no campaigns".
	if _, gerr := briefRepo.GetBrief(ctx, p.ProjectID, p.BriefID); gerr != nil {
		return nil, mapBriefErr(gerr)
	}

	// Validate the window ONCE, up front. Per-platform defaults are resolved per row below,
	// because the default is platform-aware (X Ads cannot serve last_30_days).
	var requested *model.MetricsWindow
	if p.Window != nil {
		w := model.MetricsWindow(*p.Window)
		if !model.IsValidMetricsWindow(w) {
			return nil, &briefs.BadRequestError{Code: "400", Message: "window must be one of: today, yesterday, last_7_days, last_14_days, last_30_days, this_month, last_month"}
		}
		requested = &w
	}

	campaigns, lerr := campaignRepo.ListCampaignsForBrief(ctx, p.ProjectID, p.BriefID)
	if lerr != nil {
		return nil, mapBriefErr(lerr)
	}

	rows := make([]briefMetricsRow, len(campaigns))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(briefMetricsConcurrency)
	for i, c := range campaigns {
		g.Go(func() error {
			window := defaultMetricsWindowFor(c.Platform)
			if requested != nil {
				window = *requested
			}
			m, merr := orch.ReadCampaignMetrics(gctx, p.ProjectID, c.Platform, c, window)
			if merr != nil {
				status, reason := classifyBriefMetricsErr(merr, c.Platform)
				// Logged at INFO for not_ready — it is the expected state for a staged email
				// draft — and WARN otherwise. safeErrSummary, not the raw error: these carry
				// upstream text and account identifiers.
				// A decrypt failure is ERROR, not WARN: it is either one corrupted row or a
				// rotated CREDENTIAL_ENCRYPTION_KEY failing every project at once, and the
				// cheap discriminator is the COUNT of these lines. Aggregated into per-row
				// WARNs, a key rotation that breaks every campaign on every brief would page
				// nobody. GetCampaignMetrics answers 500 here for the same reason — as it does
				// for each of the other no-caller-owns-this sentinels raised to ERROR below.
				//
				// not_ready is INFO because it is the ordinary state of a staged email draft.
				lvl := slog.LevelWarn
				switch {
				case errors.Is(merr, domain.ErrCredentialDecryptionFailed),
					errors.Is(merr, domain.ErrSystemConnectionNotUsable),
					errors.Is(merr, domain.ErrSystemConnectionMissing),
					errors.Is(merr, domain.ErrServiceDefect):
					// Every sentinel here is a defect on a scope NO caller owns — shared
					// infrastructure (a rotated key, a broken LF system row, or under
					// force-system mode no LF row at all) or this service's own code. None is
					// repaired by anything the project can edit, each fails every project that
					// depends on it, and the discriminator is the COUNT of these lines. Left at
					// WARN they page nobody. The synchronous handlers answer 500 and log at
					// ERROR for every one of them, and this level must not diverge from that:
					// the brief-wide read returns a SUCCESSFUL aggregate, so for these rows the
					// log line is the only signal the defect happened at all.
					//
					// Stated as the property rather than a count, because a count is falsified
					// by the next sentinel added to this arm without anything failing.
					lvl = slog.LevelError
				case status == "not_ready":
					lvl = slog.LevelInfo
				}
				attrs := []any{
					"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", c.ID,
					"platform", c.Platform, "window", string(window), "row_status", status,
				}
				// What may be logged depends on the CLASS of failure, not on convenience.
				//
				// safeErrSummary normalises and truncates; it does not REDACT. A decrypt error
				// comes from the Encryptor INTERFACE and may quote ciphertext or key material,
				// and an unusable-connection cause can embed fragments of a decrypted blob. So
				// neither gets error text: connection failures log the fixed reason TOKEN that
				// GetCampaignMetrics logs, and the decrypt arm logs nothing at all.
				//
				// This matters more here than on the campaign-scoped handler: a brief-wide read
				// fans out across every campaign, so one malformed credential row would write
				// its fragments once per campaign into centralised logs.
				switch {
				case errors.Is(merr, domain.ErrCredentialDecryptionFailed):
					// Nothing. Not even a reason token — the cause is the encryptor's.
				case status == "connection_problem":
					attrs = append(attrs, "reason", unusableConnectionReason(merr))
				default:
					attrs = append(attrs, "error", safeErrSummary(merr))
				}
				slog.Log(gctx, lvl, "brief metrics row could not be read", attrs...)
				rows[i] = briefMetricsRow{campaign: c, window: window, status: status, reason: reason}
				// Never propagated: returning it would cancel gctx and convert one platform's
				// failure into a partial read of every OTHER platform — the aggregate would
				// then report failures it never actually attempted.
				return nil
			}
			rows[i] = briefMetricsRow{campaign: c, metrics: m, window: window, status: "ok"}
			return nil
		})
	}
	// Cannot return non-nil: every g.Go returns nil above. Checked anyway so a later edit
	// that starts propagating an error cannot silently drop it.
	if werr := g.Wait(); werr != nil {
		return nil, mapBriefErr(werr)
	}

	// Pacing and action items are derived HERE, after the fan-out, rather than inside each
	// goroutine: they are pure arithmetic over data already in hand, and computing them under
	// the errgroup would put a shared clock read on several goroutines for no benefit. One
	// `now` for the whole response also keeps the rows consistent with each other — a request
	// spanning midnight must not pace one campaign against a different day than its sibling.
	now := s.now()
	for i := range rows {
		// Order matters: pacingFor READS windowOverlapDays, so the overlap has to be computed
		// first. Deriving it after would hand pacing a zero that means "not yet calculated"
		// rather than "no overlap", making every row incomputable.
		if rows[i].campaign != nil {
			flight := rules.Flight{Start: rows[i].campaign.StartDate, End: rows[i].campaign.EndDate}
			rows[i].deliveryExpected = rules.DeliveryExpected(flight, now)
			rows[i].windowOverlapDays = rules.WindowDaysWithinFlight(
				string(rows[i].window), now, rows[i].campaign.StartDate, rows[i].campaign.EndDate)
		}
		rows[i].pacing = pacingFor(&rows[i], now)
	}

	return renderBriefMetrics(p.BriefID, requested, rows), nil
}

// pacingFor derives one row's pacing, or the incomputable zero value.
//
// A row with no measurement gets no pacing: its spend is unknown, and pacing derived from an
// unknown spend would be a figure about nothing.
func pacingFor(r *briefMetricsRow, now time.Time) rules.Pacing {
	// The nil checks are belt-and-braces, not load-bearing: today `status == "ok"` already
	// implies both pointers are set, because the only assignment that produces that status sets
	// them together and ReadCampaignMetrics converts a (nil, nil) return into an error. They
	// are kept so that a future fan-out path which leaves a row unassigned degrades to "no
	// pacing" instead of panicking a request. Reverting them fails no test, by construction.
	if r.status != "ok" || r.metrics == nil || r.campaign == nil {
		return rules.UnknownPacing()
	}
	if r.campaign.BudgetAmount == nil || r.campaign.BudgetType == nil {
		return rules.UnknownPacing()
	}
	kind := rules.BudgetLifetime
	if *r.campaign.BudgetType == model.BudgetDaily {
		kind = rules.BudgetDaily
	}
	// r.window, not r.metrics.Window: adapters are not required to echo the window back, and a
	// blank one would resolve to 0 days and silently make every row incomputable. This is the
	// same reason the wire rendering below uses r.window.
	return rules.ComputePacing(
		microsToUnits(r.metrics.CostMicros),
		// The overlap of the window with the FLIGHT, not the window's bare length. A window can
		// sit wholly or partly before the campaign existed — `last_month` for a campaign that
		// started last week — and its correct zero spend would then be paced against an
		// expectation measured from the flight's start.
		r.windowOverlapDays,
		*r.campaign.BudgetAmount,
		kind,
		rules.Flight{Start: r.campaign.StartDate, End: r.campaign.EndDate},
		now,
		rules.DefaultThresholds,
	)
}

// microsToUnits converts a platform's micro-denominated cost into whole currency units.
//
// The unit is the PLATFORM's own currency and this service performs no FX conversion, so the
// result is only ever compared against that same campaign's budget — never summed across rows.
func microsToUnits(micros int64) float64 {
	return float64(micros) / 1_000_000
}

// renderBriefMetrics converts the internal rows into the wire type.
//
// The reported window is the REQUESTED one when the caller named it, and otherwise the
// literal default rather than any single row's resolved window: with no request-level window
// the rows can legitimately differ from each other (X Ads falls back to a narrower range), so
// promoting one row's window to the top level would state a range the other rows do not cover.
// Each row's own metrics.window remains authoritative for that row.
func renderBriefMetrics(briefID string, requested *model.MetricsWindow, rows []briefMetricsRow) *briefs.BriefMetrics {
	window := string(model.MetricsWindowLast30Days)
	if requested != nil {
		window = string(*requested)
	}
	out := &briefs.BriefMetrics{
		BriefID: briefID,
		Window:  window,
		Rows:    make([]*briefs.BriefMetricsRow, 0, len(rows)),
		// Never nil: an empty list is the JSON `[]` a consumer can iterate, while a nil slice
		// marshals to `null` and makes "nothing to do" indistinguishable from "not computed".
		ActionItems: make([]*briefs.CampaignActionItem, 0),
	}
	for _, r := range rows {
		wire := &briefs.BriefMetricsRow{
			CampaignID: r.campaign.ID,
			Platform:   string(r.campaign.Platform),
			Status:     r.status,
		}
		if r.status == "ok" {
			// r.window, NOT r.metrics.Window: adapters are not required to echo the window
			// back, and trusting them would emit "" for one that doesn't, violating the
			// response enum and causing generated clients to reject an otherwise successful
			// 200. Same reason GetCampaignMetrics uses its validated window here.
			wire.Metrics = &briefs.CampaignMetrics{
				CampaignID:             r.campaign.ID,
				PlatformCampaignID:     r.campaign.PlatformCampaignID,
				Window:                 string(r.window),
				Impressions:            r.metrics.Impressions,
				Clicks:                 r.metrics.Clicks,
				CostMicros:             r.metrics.CostMicros,
				Ctr:                    r.metrics.Ctr,
				Conversions:            r.metrics.ReportedConversions(),
				ConversionsStatus:      string(r.metrics.ResolvedConversionsStatus()),
				ConversionValue:        r.metrics.ReportedConversionValue(),
				Roas:                   r.metrics.ReportedRoas(),
				Currency:               optionalString(r.metrics.Currency),
				Leads:                  r.metrics.Leads,
				LeadFormOpens:          r.metrics.LeadFormOpens,
				LandingPageViews:       r.metrics.LandingPageViews,
				Thruplays:              r.metrics.ThruPlays,
				Results:                r.metrics.Results,
				ResultIndicator:        optionalString(r.metrics.ResultIndicator),
				CostPerResultMicros:    r.metrics.CostPerResultMicros,
				Reach:                  r.metrics.Reach,
				Frequency:              r.metrics.Frequency,
				EngagedClicks:          r.metrics.EngagedClicks,
				VideoStarted:           r.metrics.VideoStarted,
				VideoWatched3Seconds:   r.metrics.VideoWatched3Seconds,
				VideoWatched25Percent:  r.metrics.VideoWatched25Percent,
				VideoWatched50Percent:  r.metrics.VideoWatched50Percent,
				VideoWatched75Percent:  r.metrics.VideoWatched75Percent,
				VideoWatched100Percent: r.metrics.VideoWatched100Percent,
				Email:                  emailMetricsResult(r.metrics.Email),
			}
			out.OKCount++
		} else {
			reason := r.reason
			wire.Reason = &reason
		}
		// Pacing rides on any row that could derive it, which is only ever an `ok` row.
		// Pct is a POINTER and stays nil when incomputable: a zero would be read as a campaign
		// that spent nothing rather than one with no plan to measure against.
		if r.pacing.Computable {
			pct := r.pacing.Pct
			wire.Pacing = &briefs.CampaignPacing{Pct: &pct, Label: string(r.pacing.Label)}
		} else if r.status == "ok" {
			wire.Pacing = &briefs.CampaignPacing{Label: string(rules.PacingUnknown)}
		}
		out.Rows = append(out.Rows, wire)

		// Action items come only from rows that carry a measurement. A row that could not be
		// read has no impressions and no spend to look at, and evaluating it would raise a
		// zero-delivery item for every failed read — reporting an outage as a campaign defect,
		// which is the precise substitution this endpoint's row statuses exist to prevent.
		if r.status != "ok" || r.metrics == nil || r.campaign == nil {
			continue
		}
		// A readable row can still describe a period the campaign did not exist in — `last_month`
		// for a campaign that started this month. Its zero impressions and zero spend are correct
		// and mean "not running yet", so zero_delivery would report a campaign that never started
		// as one that failed to start. Pacing already refuses such a window; the delivery rule
		// must refuse it for the same reason.
		if r.windowOverlapDays <= 0 {
			continue
		}
		for _, item := range rules.Evaluate(rules.Input{
			CampaignID:  r.campaign.ID,
			Platform:    string(r.campaign.Platform),
			Status:      r.campaign.Status,
			Impressions: r.metrics.Impressions,
			Clicks:      r.metrics.Clicks,
			Spend:       microsToUnits(r.metrics.CostMicros),
			// Ctr is a RATIO on the domain model; the rules take a percentage, and passing the
			// ratio would make the low-CTR threshold a hundred times too strict.
			CTRPct: r.metrics.Ctr * 100,
			// Passed through as the POINTER the adapter produced, never dereferenced to a
			// value here. Flattening a nil to 0 at this boundary would erase the distinction
			// the whole field exists for and make the no_conversions rule fire on every
			// campaign running on a platform that cannot report conversions. Only a REPORTED
			// total reaches the rule (#175): no_conversions, incomplete and unavailable carry
			// none, so the no_conversions item cannot fire on a zero-click window.
			Conversions: r.metrics.ReportedConversions(),
			Pacing:      r.pacing,
			// Only a paid-ads channel bills per delivery. HubSpot charges nothing per send and
			// its adapter always reports CostMicros=0, so "no spend" there is the normal state
			// rather than a signal. Keyed on Kind() rather than on the provider so a second
			// email provider inherits it, and because an unrecognised provider returns "" and
			// therefore fails closed.
			BillsPerDelivery: r.campaign.Platform.Kind() == model.ChannelPaidAds,
			// Whether the flight has begun, and has run long enough for a zero to be evidence
			// rather than reporting lag. Derived per-row above so it shares the one `now` the
			// whole response is built against.
			DeliveryExpected: r.deliveryExpected,
		}) {
			out.ActionItems = append(out.ActionItems, &briefs.CampaignActionItem{
				Rule:       item.Rule,
				Priority:   string(item.Priority),
				CampaignID: item.CampaignID,
				Platform:   item.Platform,
				Issue:      item.Issue,
				Action:     item.Action,
			})
		}
	}
	return out
}

// settingsReadbackResult renders the domain readback into the API type.
//
// A nil Recorded/Upstream stays nil across this boundary — never coerced into "" — which
// is what carries "this side could not be read" all the way to the client. Goa renders a
// nil *string as an ABSENT JSON key, so an unreadable setting is missing from the object
// rather than present-and-empty, and `unknown` is the verdict that names why.
func settingsReadbackResult(rb *model.CampaignSettingsReadback) *briefs.CampaignSettingsReadback {
	fields := make([]*briefs.CampaignSettingsField, 0, len(rb.Fields))
	for _, f := range rb.Fields {
		fields = append(fields, &briefs.CampaignSettingsField{
			Field:      f.Field,
			Recorded:   f.Recorded,
			Upstream:   f.Upstream,
			Comparison: string(f.Comparison),
		})
	}
	return &briefs.CampaignSettingsReadback{
		CampaignID:         rb.CampaignID,
		PlatformCampaignID: rb.PlatformCampaignID,
		Platform:           string(rb.Platform),
		ReadAt:             rb.ReadAt.UTC().Format(time.RFC3339),
		Fields:             fields,
		DivergedCount:      rb.DivergedCount,
		UnknownCount:       rb.UnknownCount,
	}
}

// GetCampaignSettings reads a campaign's live configuration from its platform and reports
// where it diverges from what the campaign row recorded.
//
// A pure read in both directions, which is the contract this endpoint is built around: the
// platform is read and never written, and the result is NEVER persisted back onto the
// campaign row. There is therefore no If-Match/version here, exactly as on
// GetCampaignMetrics — nothing is being changed.
func (s *BriefService) GetCampaignSettings(ctx context.Context, p *briefs.GetCampaignSettingsPayload) (*briefs.CampaignSettingsReadback, error) {
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	existing, gerr := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	rb, rerr := orch.ReadCampaignSettings(ctx, p.ProjectID, existing.Platform, existing)
	if rerr != nil {
		switch {
		case errors.Is(rerr, domain.ErrSettingsReadbackUnsupported):
			return nil, &briefs.BadRequestError{Code: "400", Message: "settings readback is not supported for this campaign's platform"}
		case errors.Is(rerr, ErrCampaignNotProvisioned):
			return nil, &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet"}
		case errors.Is(rerr, domain.ErrPlatformCampaignAbsent):
			// The platform answered and holds no such campaign. This is the most actionable
			// outcome this endpoint has, so it must NOT fall into the 503 default, which
			// would tell an operator to retry a read that will keep succeeding at reporting
			// nothing. 404 names the campaign as gone rather than the service as broken.
			slog.WarnContext(ctx, "campaign settings readback: the platform holds no such campaign",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform)
			return nil, &briefs.NotFoundError{Code: "404", Message: "the platform holds no campaign with this id — it may have been deleted upstream"}
		case errors.Is(rerr, domain.ErrCampaignProvenanceUnknown):
			// Above the mismatch arm, for the reason the metrics switch spells out: this row
			// names no tenant to be mismatched against, so "reconnect the original account"
			// would be an instruction the operator cannot follow.
			slog.WarnContext(ctx, "campaign settings readback blocked: campaign does not record which platform tenant it was created under",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform, "error", safeErrSummary(rerr))
			return nil, &briefs.ConflictError{Code: "409", Message: "this campaign does not record which platform account it was created under, so its settings cannot be read safely — it must be re-dispatched before it can be read"}
		case errors.Is(rerr, domain.ErrCampaignUpstreamIdentityMismatch):
			// Ahead of the account-mismatch arm: the connection already IS the recorded account,
			// so "reconnect the original account" would be an unactionable instruction. No ids or
			// account text reach the client; the specifics are in the log.
			slog.WarnContext(ctx, "campaign settings readback blocked: the platform's record of the campaign no longer matches the identity this service recorded",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform, "error", safeErrSummary(rerr))
			return nil, &briefs.ConflictError{Code: "409", Message: "the platform's record of this campaign no longer matches what this service created, so its settings cannot be read safely — re-dispatch the campaign"}
		case errors.Is(rerr, ErrCampaignAccountMismatch):
			// The two customer ids stay server-side, as on every sibling arm: which ad account
			// a project is connected to is connection configuration. Here the guard matters
			// more than usual — reading the id under the wrong customer could return ANOTHER
			// campaign's configuration, and this endpoint would then report a divergence
			// between this campaign's recorded budget and a different campaign's actual one.
			slog.WarnContext(ctx, "campaign settings readback blocked: campaign belongs to a different platform account than the current connection",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform, "error", safeErrSummary(rerr))
			return nil, &briefs.ConflictError{Code: "409", Message: "the campaign belongs to a different account than this project's current connection — reconnect the original account to read its settings"}
		case errors.Is(rerr, domain.ErrSystemConnectionNotUsable):
			// ABOVE the two arms below because systemScoped WRAPS rather than replaces: a
			// broad match would win and tell this caller to repair "this project's
			// connection", which they do not have.
			slog.ErrorContext(ctx, "the LF system connection is not usable; campaign settings readbacks are failing for every project without its own connection",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform, "reason", unusableConnectionReason(rerr))
			return nil, &briefs.InternalServerError{Code: "500", Message: "campaign settings could not be read"}
		case errors.Is(rerr, domain.ErrSystemConnectionMissing):
			// ABOVE the ErrNotFound arm below, which is wrapped ALONGSIDE this sentinel by
			// resolveExisting and would otherwise win. Forced-system mode is on and the LF
			// system row is not installed for this provider: the project's own connection is
			// precisely what forced mode ignores, so "connect it" is advice that cannot work,
			// and the operator who must install the LF row would never be paged. Their repair,
			// so 500 and an ERROR log — matching the ErrSystemConnectionNotUsable arm above and
			// the identical arms in GetCampaignMetrics and ToggleCampaignStatus.
			slog.ErrorContext(ctx, "the LF system connection is not installed; campaign settings readbacks are failing for every project while force-system mode is on",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform)
			return nil, &briefs.InternalServerError{Code: "500", Message: "campaign settings could not be read"}
		case errors.Is(rerr, domain.ErrNotFound):
			// No connection row for (project, provider), and no shared system account either.
			// PERMANENT, so not the 503 default: nothing exists to retry against.
			slog.WarnContext(ctx, "campaign settings readback blocked: no connection configured for this project and provider",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform)
			return nil, &briefs.NotFoundError{Code: "404", Message: "this project has no connection for the campaign's channel; connect it before reading settings"}
		case errors.Is(rerr, domain.ErrCredentialDecryptionFailed):
			// 500 for the reason the toggle and metrics arms give: re-saving credentials
			// repairs a corrupted row, but a rotated key is an operator's repair and GCM
			// cannot tell the two apart from here, so this arm answers for the worse one.
			credentialProject := p.ProjectID
			if errors.Is(rerr, domain.ErrSystemConnectionOrigin) {
				credentialProject = model.SystemProjectID
			}
			// NO error text on this arm: safeErrSummary normalises and truncates, it does not
			// redact, and the chain here ends in the Encryptor's own error, whose contents this
			// package cannot guarantee.
			slog.ErrorContext(ctx, "campaign settings readback blocked: stored credentials could not be decrypted (key mismatch or corrupted row)",
				"project_id", credentialProject, "requested_by_project_id", p.ProjectID,
				"brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform)
			return nil, &briefs.InternalServerError{Code: "500", Message: "campaign settings could not be read"}
		case errors.Is(rerr, domain.ErrAccountNotSelected):
			// Split out and placed ABOVE the general unusable-connection arm: this sentinel is
			// always wrapped alongside ErrConnectionNotUsable, so a broad match would swallow
			// it and blame credentials that are fine.
			slog.WarnContext(ctx, "campaign settings readback blocked: no ad account selected on the project's connection",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform, "reason", unusableConnectionReason(rerr))
			return nil, &briefs.ConflictError{Code: "409", Message: "this project's ad-platform connection has no ad account selected — save an ad account id on the connection before reading settings"}
		case errors.Is(rerr, domain.ErrConnectionNotUsable):
			slog.WarnContext(ctx, "campaign settings readback blocked: the project's connection is not usable",
				"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
				"platform", existing.Platform, "reason", unusableConnectionReason(rerr))
			return nil, &briefs.ConflictError{Code: "409", Message: "this project's connection for the campaign's channel is not usable — reconnect it before reading settings"}
		}
		// The DEFAULT arm, and it answers for two different kinds of failure, which is why
		// the message names neither.
		//
		// Pre-contact failures land here — a refused dial, a timeout, a 5xx — and for those
		// "could not be reached" would be accurate. But so does every RESPONSE-VALIDATION
		// refusal in the client: more than one row for a unique id, a row whose id and
		// resource name disagree, an id filter Google did not honour, mutually exclusive
		// budget amounts, a period contradicting its amount, an unparseable budget, a
		// duplicate JSON key. In all of those the platform WAS reached and DID answer — the
		// answer simply could not be trusted, and the client refused it rather than report
		// settings it could not attribute.
		//
		// Naming connectivity would give that second class a false diagnosis and send an
		// operator to check a network, credentials and a status page that are all fine. The
		// wording therefore says what is true of BOTH: the settings could not be read. That
		// matches the sibling metrics arm above, which answers the same mixed population.
		//
		// The distinction is preserved where it can be acted on rather than discarded: the
		// specific refusal reaches the LOG through safeErrSummary, so an operator reading it
		// sees which of the two happened, while the CLIENT — who can act on neither — is not
		// told a story about the network that may be false. A retry remains the right advice
		// for both, since a contradictory response can be transient as easily as a timeout.
		slog.WarnContext(ctx, "campaign settings readback failed",
			"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
			"platform", existing.Platform, "error", safeErrSummary(rerr))
		return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "this campaign's settings could not be read from its channel"}
	}
	return settingsReadbackResult(rb), nil
}

// reusedCampaignResponse is PlatformResult.reused_campaign from the facts a job recorded (#722), or
// nil when there are none (this service reused its own row). Recorded facts always give an object,
// empty when no field survives, because its presence says the platform found the campaign by name.
// A field outside the published contract is left out rather than returned:
// a budget without a known pacing (budget_type is daily or lifetime, present exactly with the
// amount), or a creation time that is not RFC 3339.
func reusedCampaignResponse(f *reusedCampaignFacts) *briefs.ReusedCampaign {
	if f == nil {
		return nil
	}
	out := &briefs.ReusedCampaign{Status: optStr(f.Status)}
	if f.BudgetAmount > 0 && (f.BudgetType == "daily" || f.BudgetType == "lifetime") {
		amount, pacing := f.BudgetAmount, f.BudgetType
		out.BudgetAmount, out.BudgetType = &amount, &pacing
	}
	if _, err := time.Parse(time.RFC3339, f.CreatedAt); err == nil {
		out.CreatedAt = optStr(f.CreatedAt)
	}
	return out
}
