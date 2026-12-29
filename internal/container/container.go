// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package container provides dependency injection for the application.
package container

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	exploresvc "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_audience_builder"
	audiencesvc "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_audiences"
	briefsvc "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	connsvc "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	svc "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_svc"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/assetsign"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/dispatch"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/accesscheck"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/auth"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/crypto"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/indexer"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/metrics"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/postgres"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/membudget"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/eventurl"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/hubspot"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/lfevents"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/llm"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/snowflake"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// sweeperStopTimeout bounds how long Close waits for the stuck-claim sweeper to exit after
// cancellation. Deliberately SMALL: the sweeper is a diagnostic, and this wait precedes the
// dispatch drain, so any time spent here is taken from the budget that protects in-flight
// campaign creation. Exceeding it abandons the goroutine rather than delaying shutdown.
const sweeperStopTimeout = 250 * time.Millisecond

// startupDBTimeout bounds ONE database migration+pool-open attempt. It is a var
// (not a const) only so tests can shrink it; production never changes it.
var startupDBTimeout = 15 * time.Second

// dbRetryInterval is the pause between background DB-init attempts during a cold
// start. A var for the same test-only reason.
var dbRetryInterval = 3 * time.Second

// setBackends is the interface the container needs to late-bind the database once
// the pool opens. Both service types implement it.
type readinessSetter interface {
	SetReadinessDep(service.ReadinessChecker)
}
type backendSetter interface {
	SetBackend(domain.ConnectionRepository, domain.Encryptor)
	// SetPlatformActionRepo binds the record of who asked for a sensitive platform action (#1211); unbound,
	// those actions answer 503. Both startup paths bind it through bindConnectionLiveBackends.
	SetPlatformActionRepo(domain.PlatformActionRepository)
	// SetOrchestrator injects the orchestrator for account-listing operations.
	// Called by the container after the orchestrator is constructed.
	SetOrchestrator(*service.Orchestrator)
}

// briefBackendSetter is the interface the container needs to late-bind the brief
// service's repos + orchestrator after a cold-start retry opens the pool. *BriefService
// implements it. Kept separate from backendSetter (whose SetBackend has a different
// signature) so the retry path can wire both.
type briefBackendSetter interface {
	SetBackend(domain.BriefRepository, domain.CampaignRepository, domain.JobRepository, *service.Orchestrator)
	// SetCreativeAssetRepo is on this interface, not folded into SetBackend, so the cold-start
	// path binds it in the SAME step it binds the brief repos. Omitting it there would leave
	// UploadCreativeAsset serving 503 forever on a cold-started pod while every other route
	// worked — the same silent gap that pulled SetBriefRepo/SetBuilder onto audienceBackendSetter.
	SetCreativeAssetRepo(domain.CreativeAssetRepository)
	// SetDecodeReserver is on this interface for the same reason SetCreativeAssetRepo is: it is
	// a memory BOUND, and a cold-started pod that bound the repo without it would serve uploads
	// with the aggregate decode budget unenforced — working normally, and unbounded, which is
	// the failure a compile-time contract exists to prevent.
	SetDecodeReserver(*service.DecodeReserver)
	// SetWizardBackend is on this interface for the same reason the two setters above are: the
	// email wizard's eight routes answer 503 while its session repository is nil, and a
	// cold-started pod that bound the brief repos without it would serve every other brief
	// route while the wizard stayed dead for the life of the process — the exact silent gap
	// this interface exists to make unrepresentable.
	SetWizardBackend(domain.WizardSessionRepository, service.HubSpotClientResolver, domain.AudienceRepository)
	// SetEmailConfigBackend is here for the same reason: the email configuration's five routes
	// answer 503 while its repository is nil, and a cold-started pod must not leave them dead.
	SetEmailConfigBackend(domain.EmailConfigRepository, service.EmailConfigAudiences)
	// SetPlatformActionRepo likewise: unbound, every action that must be recorded answers 503.
	SetPlatformActionRepo(domain.PlatformActionRepository)

	// SetEmailReferenceSource is on this interface for the same reason SetCreativeAssetRepo is:
	// the reference lookup needs the connection repo, which is nil until the cold-start retry
	// binds it, and a pod that bound only the brief repos would generate email copy forever
	// without a HubSpot reference block — a silent quality gap, not a failure, which is exactly
	// the kind that hides from every existing test.
	SetEmailReferenceSource(*service.EmailReferenceSource)

	// SetIndexWaiter is on this interface for the same reason: the relay that honours X-Sync is
	// built only once the database is reachable, and a cold-started pod that skipped it would
	// accept the header and never wait.
	SetIndexWaiter(domain.IndexWaiter)
}

// hubspotWizardResolver adapts the HubSpot dispatcher's credential resolution to the
// interface the wizard declares.
//
// The adapter lives HERE, in the container, and not in either package it joins: the wizard
// is in internal/service and the resolution is in internal/dispatch, and internal/service
// must never import internal/dispatch because dispatch's own tests import service — that
// edge would close an import cycle. The container already depends on both, so this is the
// one place the two can meet.
type hubspotWizardResolver struct {
	d *dispatch.HubSpotDispatcher
}

// ResolveHubSpotClient resolves the project's HubSpot client for one wizard turn.
func (r hubspotWizardResolver) ResolveHubSpotClient(ctx context.Context, projectID string) (service.HubSpotWizardClient, bool, error) {
	client, fromSystem, err := r.d.ResolveEmailClientWithOrigin(ctx, projectID)
	if err != nil {
		return nil, false, err
	}
	if client == nil {
		// A nil *hubspot.Client returned into an interface would be a NON-nil interface
		// holding a nil pointer, which the wizard's own nil check cannot see — the same trap
		// registerDispatchers guards for the creative-asset repo. Fail here instead.
		return nil, false, errors.New("hubspot client resolution returned no client")
	}
	return client, fromSystem, nil
}

// wizardResolverFrom finds the HubSpot dispatcher in the registered set and wraps it.
//
// Reuses the dispatcher the dispatch path already built rather than constructing a second
// one, so the wizard and a dispatched send cannot resolve credentials through two separately
// configured clients. Returns nil when HubSpot has no dispatcher registered, which leaves
// the wizard's HubSpot-touching turns answering 503 and the rest of it working.
func wizardResolverFrom(dispatchers map[model.Provider]service.PlatformDispatcher) service.HubSpotClientResolver {
	hs, ok := dispatchers[model.ProviderHubSpot].(*dispatch.HubSpotDispatcher)
	if !ok || hs == nil {
		return nil
	}
	return hubspotWizardResolver{d: hs}
}

// audienceBackendSetter late-binds the audience repo after a cold-start retry.
// *AudienceService implements it.
type audienceBackendSetter interface {
	SetBackend(domain.AudienceRepository)
	// SetBriefRepo and SetBuilder are part of this interface so the cold-start path CANNOT
	// late-bind the repo while silently leaving the build dependencies nil. It did exactly
	// that: BuildAudience needs all three, so a cold-started pod served every build request
	// with a 503 forever while looking fully wired.
	SetBriefRepo(domain.BriefRepository)
	SetBuilder(service.AudienceBuilder)
}

// exploreBackendSetter late-binds the audience-builder explorer after a cold-start retry.
// *AudienceExploreService implements it.
//
// A separate interface from audienceBackendSetter even though both hang off the same
// builder: the two services are distinct, and expressing the cold-start binding as a
// declared contract is what makes a missed injection a compile error instead of nine
// endpoints that serve 503 for the life of the pod.
type exploreBackendSetter interface {
	SetExplorer(service.AudienceExplorer)
	// The email configuration reads through this service's explorer and stages through its
	// attach-existing, on both startup paths.
	service.EmailConfigAudiences
	// SetAudienceRepo and SetBriefRepo are part of this interface for the same reason
	// SetBriefRepo/SetBuilder are part of audienceBackendSetter: a compose carrying a
	// brief_id needs both, and a cold-started pod that bound only the explorer would
	// serve every ATTACHING compose a 503 while every exploratory one succeeded --
	// looking fully wired right up to the request that matters.
	SetAudienceRepo(domain.AudienceRepository)
	SetBriefRepo(domain.BriefRepository)
}

// notReady is a ReadinessChecker that always reports not-ready. It is wired as
// the health dependency during a cold start so /readyz returns 503 (not OK)
// until the real pool is swapped in — distinct from the no-database mode, where
// no dependency is wired and /readyz reports ready.
type notReady struct{}

func (notReady) Ready(context.Context) bool { return false }

// dispatchDrainTimeout bounds how long Container.Close waits for in-flight
// campaign dispatch to finish before the pool is closed. Together with the
// orchestrator's post-cancel grace (service.CancelGracePeriod) and the sweeper-stop
// wait (sweeperStopTimeout) it forms ContainerCloseTimeout, which is reserved out of
// the overall graceful-shutdown budget (constants.DefaultShutdownTimeout) so the
// HTTP-drain phase and this phase can't sum past it and get SIGKILLed. Validated by
// the init() below.
//
// Sized so sweeperStopTimeout + relayStopTimeout + dispatchDrainTimeout +
// CancelGracePeriod + indexer.DrainTimeout + cooldownStopTimeout leaves a positive
// HTTP-drain budget:
// CancelGracePeriod grew to cover the post-provider persist AND the terminal
// finalize write (both detached, both must complete during grace), so the drain
// window is trimmed to keep the total within DefaultShutdownTimeout. Trimmed again
// (6s -> 4s) when indexer.DrainTimeout joined ContainerCloseTimeout, so the HTTP
// phase keeps a positive budget rather than the total overrunning.
//
// relayStopTimeout bounds the wait for the index relay's in-flight pass at shutdown. Small
// deliberately: this precedes the dispatch drain, and abandoning a pass is safe because
// unpublished rows stay pending for the next process — that is what the outbox is for.
const relayStopTimeout = 250 * time.Millisecond

const dispatchDrainTimeout = 4 * time.Second

// cooldownStopTimeout bounds how long Close waits for in-flight UNCONFIRMED lock cooldowns
// (postgres.ReleaseCampaignLockAfterCooldown) to release their held connection after being
// signalled to cut short. Deliberately SMALL, same as sweeperStopTimeout: the signal makes
// every pending release happen essentially immediately, so this only covers the time for that
// release's own bounded DB round-trip, not the cooldown itself.
//
// It really does bound the connection, not just the wait. StopCooldownsForShutdown passes this
// value down as the unlock round-trip's own deadline, so a stalled unlock fails inside the
// budget and its connection is DESTROYED rather than left checked out — which is what
// pgxpool.Close actually blocks on. Without that hand-off, Close would return after this wait
// while the release ran on for its ordinary 5s bound, and pool.Close below would sit through
// the difference OUTSIDE ContainerCloseTimeout.
const cooldownStopTimeout = 250 * time.Millisecond

// ContainerCloseTimeout is the wall-clock budget for Container.Close: the sweeper-stop
// wait (sweeperStopTimeout), the index relay's stop wait (relayStopTimeout), the
// orchestrator drain (dispatchDrainTimeout), its post-cancel grace
// (service.CancelGracePeriod), the index publisher's connection drain
// (indexer.DrainTimeout) AND the UNCONFIRMED lock cooldown stop wait (cooldownStopTimeout).
// None of these terms are optional bookkeeping — Close really
// does wait on all of them in sequence, so omitting any one understates the phase and
// lets the two phases sum PAST DefaultShutdownTimeout, which is exactly the
// SIGKILL-mid-drain this budget exists to prevent. The server budgets the HTTP-shutdown
// phase and this container-close phase separately (see HTTPShutdownTimeout), so the
// total graceful shutdown is a true sum bounded by constants.DefaultShutdownTimeout.
const ContainerCloseTimeout = sweeperStopTimeout + relayStopTimeout + dispatchDrainTimeout + service.CancelGracePeriod + indexer.DrainTimeout + cooldownStopTimeout

// HTTPShutdownTimeout is the wall-clock budget for draining in-flight HTTP
// handlers before the container is closed. It is whatever remains of the overall
// graceful-shutdown budget after the container-close phase is reserved, so the
// two sequential phases can never sum past DefaultShutdownTimeout (which would
// otherwise risk a SIGKILL mid-drain — the orchestrator's grace timer is
// wall-clock, not bound by a shared context).
const HTTPShutdownTimeout = constants.DefaultShutdownTimeout - ContainerCloseTimeout

// HandlerDrainTimeout is a SEPARATE, dedicated budget for waiting on in-flight
// handler goroutines to return AFTER a forced srv.Close(). It must not be derived
// from the HTTP-shutdown context's remaining time: when srv.Shutdown times out,
// that context is already exhausted, so a "remaining budget" would be zero and
// the wait would return immediately — defeating the tracker exactly when a
// straggler is running. Reserving a small fixed slice guarantees a bounded wait
// in that case. It is carved from HTTPShutdownTimeout so the total still fits.
const HandlerDrainTimeout = 2 * time.Second

func init() {
	// Every term Close actually spends must be inside the budget — including the index
	// publisher's connection drain, which Close performs after the pool closes.
	if ContainerCloseTimeout > constants.DefaultShutdownTimeout {
		panic("ContainerCloseTimeout (sweeper stop + relay stop + dispatch drain + cancel grace + index drain + cooldown stop) exceeds DefaultShutdownTimeout")
	}
	// The HTTP phase must have a positive budget once the container-close phase
	// is reserved; otherwise HTTP handlers would get no drain window at all.
	if HTTPShutdownTimeout <= 0 {
		panic("HTTPShutdownTimeout is non-positive: ContainerCloseTimeout consumes the entire DefaultShutdownTimeout")
	}
}

// Container holds all application dependencies.
type Container struct {
	Config      *config.Config
	Service     svc.Service
	Connections connsvc.Service
	Briefs      briefsvc.Service
	Audiences   audiencesvc.Service
	// Explore serves the audience-builder read/compose endpoints. Always non-nil so the
	// routes are mounted on every path; it answers the contract's typed 503 while the
	// explorer behind it is unset, which is the same degradation Audiences uses.
	Explore exploresvc.Service
	// SignedAssets serves stored creative assets at short-lived signed URLs for Reddit
	// (LFXV2-2665). Always non-nil so the route is mounted on every path; with the feature off
	// it answers the generic 404, and until a repository is bound a verified request gets 503.
	SignedAssets *service.SignedAssetService

	// Metrics owns the Prometheus registry served at /metrics. It is built FIRST in
	// NewContainer, before any wiring branch, so the endpoint exists on every path —
	// including no-database mode and a cold start still retrying migrations. A
	// scrape target that only appears once the database is up is exactly backwards:
	// the pod's DB-outage window is when its metrics matter most.
	Metrics *metrics.Registry

	// UploadBudget is the ONE per-pod upload memory budget (#179). The HTTP chain's
	// UploadAdmission charges it for an upload's wire side and the brief service's
	// DecodeReserver charges it for the pixel buffer, so both admission points bound the same
	// process-wide figure. Built with Metrics, before any wiring branch, so every path that
	// constructs a BriefService binds the same instance.
	UploadBudget *membudget.Budget

	// eventCatalogueOnce and eventCatalogueValue hold the process's one upcoming-events
	// listing; see eventCatalogue.
	eventCatalogueOnce  sync.Once
	eventCatalogueValue *lfevents.Catalogue

	// mu guards pool, which the background DB-init goroutine sets once the pool
	// opens and Close reads on shutdown.
	mu   sync.Mutex
	pool *postgres.Pool
	orch *service.Orchestrator

	// audienceBuilder performs the platform side of an audience build (Snowflake lookups +
	// HubSpot list creation). Nil when neither is configured, in which case the build endpoint
	// reports a typed 503 and the audience CRUD routes are unaffected.
	// Concrete rather than service.AudienceBuilder: the explorer reuses this builder's
	// per-project credential resolution and client cache, and dispatch.NewAudienceExplorer
	// needs the concrete type to do so. It still satisfies the interface every consumer
	// here binds through.
	audienceBuilder *dispatch.AudienceBuilder

	// tokenVerifier verifies the bearer token on every authenticated request. Built ONCE
	// before any wiring branch and injected on every path — same rationale as
	// indexPublisher, with a sharper failure mode: a service constructed without it
	// REJECTS every request, so a missed injection is an outage rather than a quiet
	// return to trusting unverified claims.
	tokenVerifier service.TokenVerifier

	// assetReserver is the ONE process-wide creative-asset memory budget, shared by the Meta
	// dispatch (bytes uploaded to /adimages) and the signed-asset route (bytes served to
	// Reddit), so the two together can never hold more than it admits. Built once, before any
	// wiring branch, and bound on both live paths by bindCreativeAssetSharing.
	assetReserver *dispatch.AssetReserver
	// assetSigner mints/verifies signed creative-asset URLs; nil is the feature OFF.
	assetSigner *assetsign.Signer

	// indexPublisher is built ONCE in NewContainer, before the fast-path/503-mode
	// branch, and injected into every BriefService constructed on either path.
	// Holding it here (rather than building it per-path) is what guarantees the
	// two paths share one NATS connection and that Close can shut it down.
	indexPublisher indexer.Publisher

	// indexRelay drains the index outbox, delivering messages whose direct publish was lost
	// (a process that died between the commit and the publish). Nil when there is no database.
	indexRelay *indexer.Relay

	// cancelSweep stops the periodic stuck-claim sweeper, and sweepDone is closed when
	// it exits so Close can wait for it (both nil when no sweeper runs — i.e. when there
	// is no database). Kept SEPARATE from cancelInit: the sweeper starts once a live pool
	// exists, which happens on either the fast path or the cold-start retry, so it does
	// not share the init goroutine's lifetime.
	cancelSweep context.CancelFunc
	sweepDone   chan struct{}

	// cancelInit stops the background DB-init goroutine (nil when none runs).
	cancelInit context.CancelFunc
	// initDone is closed when the background goroutine exits, so Close can wait
	// for it (nil when no goroutine runs).
	initDone chan struct{}

	// snowflakeClient is the optional Snowflake connection pool for audience enrichment.
	// Stored here so it can be closed during Container.Close(), releasing database sessions
	// and connection pool resources. Nil when Snowflake is not configured.
	snowflakeClient *snowflake.Client
}

// NewContainer creates and wires all application dependencies.
//
// If a database URL is configured it runs migrations and opens the pool. On
// SUCCESS everything is wired against the live pool immediately. On a TRANSIENT
// failure (database unreachable / migration deadline) the container does NOT
// fail the process: it boots the services in 503 mode (health reports not-ready,
// connection endpoints return the typed 503) and retries migration+pool in the
// BACKGROUND, swapping the live pool in once it opens. This is what makes the
// deployment's ~90s startupProbe budget real: /readyz stays 503 during a DB cold
// start and the pod is kept alive, rather than the process exiting at the first
// 15s attempt and crash-looping.
//
// Config errors that a retry cannot fix (invalid database settings, a bad
// credential-encryption key) still fail fast — those return an error and the
// process exits.
//
// If no database URL is configured, the connection service is wired with a nil
// repo so its routes stay mounted and return the typed 503 ServiceUnavailable
// from the OpenAPI contract instead of a bare 404; the health endpoints report
// ready in that mode.
func NewContainer(cfg *config.Config) (container *Container, err error) {
	slog.Info("initializing dependency container")

	if err := cfg.ValidateDatabaseSettings(); err != nil {
		return nil, fmt.Errorf("database configuration: %w", err)
	}

	c := &Container{Config: cfg}

	// Build the metrics registry BEFORE any wiring branch, for the reason on the
	// field: /metrics must be served in no-database mode and during a cold start,
	// not only once the pool opens. A failure here is fatal rather than degraded —
	// it means duplicate instrument registration (a programming error), not a
	// missing dependency.
	promReg, merr := metrics.New()
	if merr != nil {
		return nil, fmt.Errorf("metrics registry: %w", merr)
	}
	c.Metrics = promReg

	budget, berr := newUploadBudget(os.Getenv, membudget.ReadCgroupLimit)
	if berr != nil {
		return nil, berr
	}
	c.UploadBudget = budget
	promReg.SetUploadBudget(budget)

	// Build the index publisher BEFORE any wiring branch. Indexing is independent of
	// the database (a resource is published after its write commits), and there are
	// THREE paths that construct a BriefService — no-database mode, the live fast
	// path, and 503-mode + its background retry. Building it here and injecting the
	// same instance everywhere is what stops a path from silently keeping the Noop
	// and publishing nothing. It is a Noop when NATS is unconfigured or unreachable.
	indexPub, iperr := newIndexPublisher(cfg)
	if iperr != nil {
		return nil, iperr
	}
	c.indexPublisher = indexPub
	// newIndexPublisher can return a LIVE NATS connection with a reconnect goroutine
	// behind it, and every failure below returns a NIL container — which leaves the
	// caller no handle to Close, and nothing else stops that goroutine. A long-lived
	// caller (a test binary, most visibly) then leaks a connection and its background
	// work per failed construction. Closing here on the error path, rather than at each
	// return, is what keeps the next failure added below from reintroducing this.
	defer func() {
		if err != nil {
			indexPub.Close()
		}
	}()

	// Build the token verifier before any wiring branch, for the same reason and with
	// one extra: an unusable JWKS configuration must stop the pod here. A verifier that
	// cannot verify has only two possible behaviours and both are wrong — refusing
	// everything is an outage with a confusing cause, allowing everything is the hole
	// this closes — so the error surfaces as a failed start with the reason attached.
	verifier, verr := auth.New(auth.Config{
		JWKSURL:            cfg.JWKSUrl,
		Audience:           cfg.Audience,
		Issuer:             cfg.Issuer,
		MockLocalPrincipal: cfg.MockLocalPrincipal,
		InCluster:          cfg.InCluster,
	})
	if verr != nil {
		return nil, fmt.Errorf("JWT verification configuration: %w", verr)
	}
	if cfg.MockLocalPrincipal != "" {
		slog.Warn("JWT verification is DISABLED; every request is attributed to the mock principal",
			"principal", cfg.MockLocalPrincipal, "env", constants.EnvMockLocalPrincipal)
	}
	c.tokenVerifier = verifier

	// Signed creative-asset URLs (LFXV2-2665). Optional as a pair — unset is the feature off —
	// but a value that is SET and unusable fails startup: a security control that silently
	// degrades to "off" on a typo is worse than one that refuses to start.
	signer, serr := assetsign.New(cfg.CreativeAssetURLSigningKey, cfg.CreativeAssetPublicBaseURL, cfg.CreativeAssetURLTTL)
	if serr != nil {
		return nil, fmt.Errorf("signed creative-asset URL configuration: %w", serr)
	}
	if signer == nil {
		slog.Info("signed creative-asset URLs not configured; Reddit dispatches must use imageUrl",
			"key_set", strings.TrimSpace(cfg.CreativeAssetURLSigningKey) != "",
			"base_url_set", strings.TrimSpace(cfg.CreativeAssetPublicBaseURL) != "")
	} else {
		slog.Info("signed creative-asset URLs enabled", "ttl", signer.TTL().String())
	}
	c.assetSigner = signer
	c.assetReserver = dispatch.NewAssetReserver(dispatch.MaxConcurrentVariantAssetBytes, dispatch.VariantAssetReserveWait)
	c.SignedAssets = service.NewSignedAssetService(signer, c.assetReserver)

	if cfg.DatabaseURL == "" {
		slog.Warn("database URL not set; connection and brief/campaign endpoints will return 503 Service Unavailable")
		c.Service = service.NewCampaignService(nil)
		// Wire the connection + brief services with nil repos so their routes are
		// still mounted and return the typed 503 ServiceUnavailable advertised by
		// the OpenAPI contract, rather than a bare 404 from unmounted routes.
		c.Connections = c.newConnectionService(nil, nil)
		c.Briefs = c.newBriefService(nil, nil, nil, nil)
		c.Audiences = c.newAudienceService(nil, nil)
		c.Explore = c.newAudienceExploreService(nil, nil)
		slog.Info("dependency container initialized (no database)")
		return c, nil
	}

	// A bad credential-encryption key is a config error, not a transient DB
	// problem, so fail fast (a retry can't fix it).
	enc, err := crypto.NewAESGCMFromBase64(cfg.CredentialEncryptionKey)
	if err != nil {
		return nil, fmt.Errorf("init credential encryptor: %w", err)
	}

	// A malformed DATABASE_URL (e.g. a keyword DSN migrations can't consume) is a
	// deterministic config error that NO retry can fix — fail fast rather than
	// entering the background retry loop and 503-looping forever. (Transient
	// DB-unavailability, by contrast, IS handled by the retry path below.)
	if err := postgres.ValidateMigrationDSN(cfg.DatabaseURL); err != nil {
		return nil, fmt.Errorf("database configuration: %w", err)
	}

	// Fast path: one synchronous attempt. On success, wire everything now.
	pool, initErr := initDatabase(context.Background(), cfg.DatabaseURL)
	switch {
	case initErr == nil:
		c.setPool(pool)
		c.wireLiveBackends(pool, enc, cfg)
		if host := cfg.RedactedDatabaseHost(); host != "" {
			slog.Info("dependency container initialized", "database", host)
		} else {
			slog.Info("dependency container initialized")
		}
		return c, nil
	case postgres.IsPermanentMigrationErr(initErr):
		// A dirty schema (or other permanent migration state) can NEVER be cleared by
		// retrying — it needs an operator to inspect and force the version. Fail fast
		// so the failure is loud (pod crash) rather than a silent 503 loop that burns
		// the startup-probe budget and then restarts to the same broken state.
		return nil, fmt.Errorf("database migration is in a permanent-failure state (needs manual recovery): %w", initErr)
	default:
		slog.Warn("database not ready at startup; booting in 503 mode and retrying in the background",
			"error", initErr.Error())
	}

	// Transient failure: boot in 503 mode. Wire the health dependency to notReady
	// (so /readyz reports 503, unlike the no-database mode), the connection service
	// with a nil repo, and the brief service with nil repos (its routes stay mounted
	// and return the typed 503). The background goroutine late-binds the live
	// pool/repos into ALL THREE (connection, brief, health readiness) once it opens,
	// so brief + job routes go live without a pod restart.
	campaign := service.NewCampaignService(notReady{})
	connections := c.newConnectionService(nil, enc)
	briefs := c.newBriefService(nil, nil, nil, nil)
	auds := c.newAudienceService(nil, nil)
	expl := c.newAudienceExploreService(nil, nil)
	c.Service = campaign
	c.Connections = connections
	c.Briefs = briefs
	c.Audiences = auds
	c.Explore = expl

	initCtx, cancel := context.WithCancel(context.Background())
	c.cancelInit = cancel
	c.initDone = make(chan struct{})
	go c.retryDatabaseInit(initCtx, cfg, enc, campaign, connections, briefs, auds, expl)

	return c, nil
}

// wireLiveBackends wires all services against a live pool: the connection service
// (repo + encryptor), the brief service and its async orchestrator (brief/campaign/
// job repos; no dispatchers registered yet, so a startup warning notes campaigns
// record jobs but perform no upstream dispatch), and the campaign/health service so
// /readyz reflects DB connectivity. It also recovers jobs orphaned by a prior pod
// restart and starts the periodic recovery sweeper. Shared by the fast path (and,
// once brief/orchestrator late-binding exists, reusable from the retry path).

// metaOptions are the options of every Meta client the service builds: Graph API v27.0 where the
// deployment opts in (#1223), the client's default version otherwise.
func metaOptions() []meta.Option {
	if os.Getenv(constants.EnvMetaGraphV27Enabled) != "true" {
		return nil
	}
	return []meta.Option{meta.WithGraphV27()}
}

// registerDispatchers builds the per-provider PlatformDispatcher map from the
// connection repo + encryptor. Adapters resolve+decrypt each project's connection
// themselves. Called from BOTH the fast path and the cold-start retry path so the
// registered set stays identical regardless of how the DB comes up. Add a provider
// here as its adapter lands; a provider with no entry records jobs that report "no
// dispatcher registered" for that platform (logged as a startup warning).
// audiences is the audience repository the HubSpot (email) dispatcher reads to resolve a brief's
// built send-list. The ad dispatchers don't need it, so it is a distinct arg rather than folded
// into the connection repo. creatives is the same shape for Meta: the creative-asset store it
// reads to resolve a variant's imageAssetId to the image bytes it uploads.
// nat64 carries the deployment's operator-specific NAT64 prefixes to the HubSpot dispatcher's
// image-download guard. They are the SAME prefixes the event-URL fetcher gets: a guard that
// judges only the well-known prefix cannot decode an address under an operator one, so the
// private IPv4 it encodes is never seen and the image is fetched and re-hosted publicly.
func registerDispatchers(repo *postgres.ConnectionRepo, enc domain.Encryptor, audiences *postgres.AudienceRepo, creatives *postgres.CreativeAssetRepo, nat64 []string) map[model.Provider]service.PlatformDispatcher {
	// Bound here rather than in NewMetaDispatcher's signature so the ~30 direct-construction
	// dispatch tests that create no asset-backed variants stay unchanged, and so BOTH call
	// sites of registerDispatchers (fast path and cold-start retry) get the binding from one
	// statement — the same reasoning that put the brief repos behind bindBriefLiveBackends.
	metaDispatcher := dispatch.NewMetaDispatcher(repo, enc, metaOptions()...)
	// Guard on the CONCRETE pointer, not inside SetCreativeAssetRepo: passing a nil
	// *postgres.CreativeAssetRepo into an interface parameter yields a NON-nil interface
	// holding a nil pointer, so the callee's `r == nil` check cannot see it. Left unguarded,
	// resolveVariantAssets' "store is not configured" branch would be skipped and an
	// asset-backed variant would nil-panic mid-dispatch instead of failing cleanly
	// pre-spend. The no-database tests call registerDispatchers with all-nil args, so this
	// is a reachable path, not a hypothetical.
	// The Microsoft dispatcher reads stored assets too (microsoftConfig.imageAssetId, a
	// campaign image extension — LFXV2-2665), under the same concrete-pointer guard.
	microsoftDispatcher := dispatch.NewMicrosoftDispatcher(repo, enc)
	// LinkedIn too (linkedInConfig.variants[].imageAssetId, Images API thumbnails).
	linkedinDispatcher := dispatch.NewLinkedInDispatcher(repo, enc)
	// And Google, whose creative image slots take an imageAssetId as well as a URL
	// (LFXV2-2665). Built here rather than inline in the map below so it can be bound like
	// every sibling that holds asset bytes.
	googleDispatcher := dispatch.NewGoogleAdsDispatcher(repo, enc, googleads.WithNAT64Prefixes(nat64...))
	if creatives != nil {
		metaDispatcher.SetCreativeAssetRepo(creatives)
		microsoftDispatcher.SetCreativeAssetRepo(creatives)
		linkedinDispatcher.SetCreativeAssetRepo(creatives)
		googleDispatcher.SetCreativeAssetRepo(creatives)
	}
	// The AGGREGATE asset budget is bound unconditionally, not under the `creatives != nil`
	// guard above. The two are independent: that guard exists because a nil concrete pointer
	// in an interface is not a nil interface, whereas this takes a concrete *AssetReserver
	// whose nil case is already a documented no-op. Binding it here means every dispatcher the
	// live and cold-start paths build shares ONE budget — which is the point, since the bound
	// is across concurrent dispatches rather than within one.
	//
	// ONE reserver, handed to every dispatcher that holds asset bytes: two would be two
	// budgets, and the bound is only a bound if it is shared.
	assets := dispatch.NewAssetReserver(dispatch.MaxConcurrentVariantAssetBytes, dispatch.VariantAssetReserveWait)
	metaDispatcher.SetAssetReserver(assets)
	microsoftDispatcher.SetAssetReserver(assets)
	// X attaches a stored creative asset to an authored tweet (LFXV2-2665): the same concrete-
	// pointer guard, and the SAME budget, since the bound is across all concurrent dispatches.
	twitterDispatcher := dispatch.NewTwitterDispatcher(repo, enc)
	if creatives != nil {
		twitterDispatcher.SetCreativeAssetRepo(creatives)
	}
	twitterDispatcher.SetAssetReserver(assets)
	linkedinDispatcher.SetAssetReserver(assets)
	googleDispatcher.SetAssetReserver(assets)
	// HubSpot uploads a stored asset as an email's hero or a newsletter's header image
	// (hubspotConfig.heroAssetId): the same concrete-pointer guard and the same budget.
	hubspotDispatcher := dispatch.NewHubSpotDispatcher(repo, enc, audiences, hubspot.WithNAT64Prefixes(nat64...))
	if creatives != nil {
		hubspotDispatcher.SetCreativeAssetRepo(creatives)
	}
	hubspotDispatcher.SetAssetReserver(assets)
	return map[model.Provider]service.PlatformDispatcher{
		model.ProviderRedditAds:    dispatch.NewRedditDispatcher(repo, enc),
		model.ProviderLinkedInAds:  linkedinDispatcher,
		model.ProviderMetaAds:      metaDispatcher,
		model.ProviderTwitterAds:   twitterDispatcher,
		model.ProviderGoogleAds:    googleDispatcher,
		model.ProviderHubSpot:      hubspotDispatcher,
		model.ProviderMicrosoftAds: microsoftDispatcher,
	}
}

// bindXStatsJobLedger gives the X dispatcher the Postgres ledger its audience read's
// outstanding-job budget is kept in, shared by every replica (see domain.XStatsJobLedger), so any
// pod may create X stats jobs while the account-wide total holds. Both wiring paths call it with
// the pool they built the dispatchers on; until it runs, the X dispatcher refuses every audience
// read that would create stats jobs (fail closed).
func bindXStatsJobLedger(dispatchers map[model.Provider]service.PlatformDispatcher, pool *postgres.Pool) {
	td, ok := dispatchers[model.ProviderTwitterAds].(*dispatch.TwitterDispatcher)
	if !ok || pool == nil {
		return
	}
	td.SetXStatsJobLedger(postgres.NewXStatsJobLedger(pool))
}

// bindKeywordTargetingWriteLock gives the Reddit and X dispatchers the Postgres advisory lock that
// serializes their keyword targeting writes across replicas (see domain.KeywordTargetingWriteLock):
// Reddit's whole-targeting writes per ad group, and X's positive keyword add per line item (#564
// gap 12). Both wiring paths call it with the pool they built the dispatchers on; without it each
// dispatcher's in-process lock serializes one replica only.
func bindKeywordTargetingWriteLock(dispatchers map[model.Provider]service.PlatformDispatcher, pool *postgres.Pool) {
	if pool == nil {
		return
	}
	if rd, ok := dispatchers[model.ProviderRedditAds].(*dispatch.RedditDispatcher); ok {
		rd.SetKeywordTargetingWriteLock(postgres.NewKeywordTargetingWriteLock(pool))
	}
	if td, ok := dispatchers[model.ProviderTwitterAds].(*dispatch.TwitterDispatcher); ok {
		td.SetKeywordTargetingWriteLock(postgres.NewKeywordTargetingWriteLock(pool))
	}
}

// bindRedditReportLedger gives the Reddit dispatcher the Postgres ledger its reporting budget
// records slots in, so every replica spends from ONE 45-a-minute budget per ad account (#380; see
// domain.RedditReportLedger). Both wiring paths call it with the pool they built the dispatchers
// on. Without it the dispatcher's budget fails closed: every Reddit report is refused, none is
// sent unbudgeted.
func bindRedditReportLedger(dispatchers map[model.Provider]service.PlatformDispatcher, pool *postgres.Pool) {
	rd, ok := dispatchers[model.ProviderRedditAds].(*dispatch.RedditDispatcher)
	if !ok || pool == nil {
		return
	}
	rd.SetRedditReportLedger(postgres.NewRedditReportLedger(pool))
}

// bindCreativeAssetSharing wires the stored-creative-asset paths that span more than one
// component (LFXV2-2665), on BOTH live paths: the Meta, Microsoft, LinkedIn, X and Google dispatchers and the
// signed-asset route share the container's single AssetReserver (registerDispatchers' own
// reserver is replaced, so the bound is one budget rather than two), the Reddit dispatcher gets the store and the
// signer behind redditConfig.imageAssetId, and the signed-asset route gets the store.
// creatives is guarded as a CONCRETE pointer: a typed nil in an interface reads as bound.
func (c *Container) bindCreativeAssetSharing(dispatchers map[model.Provider]service.PlatformDispatcher, creatives *postgres.CreativeAssetRepo) {
	// Every dispatcher that holds asset bytes is re-pointed at the container's reserver, which
	// the signed-asset route also charges: registerDispatchers' own reserver would otherwise
	// leave the dispatchers and the route on two budgets.
	if c.assetReserver != nil {
		if md, ok := dispatchers[model.ProviderMetaAds].(*dispatch.MetaDispatcher); ok {
			md.SetAssetReserver(c.assetReserver)
		}
		if msd, ok := dispatchers[model.ProviderMicrosoftAds].(*dispatch.MicrosoftDispatcher); ok {
			msd.SetAssetReserver(c.assetReserver)
		}
		if ld, ok := dispatchers[model.ProviderLinkedInAds].(*dispatch.LinkedInDispatcher); ok {
			ld.SetAssetReserver(c.assetReserver)
		}
		// X holds asset bytes too (twitterConfig.imageAssetId). Left out, its dispatches charged
		// registerDispatchers' reserver while Meta, Microsoft and the route charged this one —
		// two budgets, so the process-wide bound was not a bound (#311 review).
		if td, ok := dispatchers[model.ProviderTwitterAds].(*dispatch.TwitterDispatcher); ok {
			td.SetAssetReserver(c.assetReserver)
		}
		// Google holds asset bytes too, across its many creative image slots, and is the heaviest
		// of them — a Performance Max config can name an asset in every one. Left out, it would
		// charge registerDispatchers' reserver and reintroduce exactly the two-budget defect the
		// X arm above records.
		if gd, ok := dispatchers[model.ProviderGoogleAds].(*dispatch.GoogleAdsDispatcher); ok {
			gd.SetAssetReserver(c.assetReserver)
		}
		// HubSpot holds asset bytes for the one hero or header image a config names.
		if hd, ok := dispatchers[model.ProviderHubSpot].(*dispatch.HubSpotDispatcher); ok {
			hd.SetAssetReserver(c.assetReserver)
		}
	}
	if creatives == nil {
		return
	}
	if rd, ok := dispatchers[model.ProviderRedditAds].(*dispatch.RedditDispatcher); ok {
		rd.SetCreativeAssetURLs(creatives, c.assetSigner)
	}
	if c.SignedAssets != nil {
		c.SignedAssets.SetCreativeAssetRepo(creatives)
	}
}

// dispatchableProviders is the full set of providers a brief can select (per the
// CreateCampaigns contract); any without a registered dispatcher is logged at startup so the
// gap is visible in production.
//
// Named for what it gates — DISPATCH — not "ad platforms". It deliberately spans BOTH channel
// kinds (see model.ChannelKind): the six paid ad platforms AND the hubspot email channel.
// Email is dispatchable (it stages a draft) even though it is not an ad platform and has no
// run state to pause, so folding it under an "adPlatform" name misdescribed it.
var dispatchableProviders = []model.Provider{
	model.ProviderGoogleAds, model.ProviderLinkedInAds, model.ProviderMetaAds,
	model.ProviderRedditAds, model.ProviderTwitterAds, model.ProviderMicrosoftAds,
	model.ProviderHubSpot,
}

// newAudienceBuilder builds the platform-side audience builder from config.
//
// Snowflake is OPTIONAL and configured as a GROUP: with account/user/key not all present the
// warehouse is treated as unconfigured and the builder resolves no past editions, so an
// audience is still built from the event's own country and records the narrower scope. A
// warehouse misconfiguration must not block the email channel — enriching an audience with
// past editions is an enrichment, not a correctness requirement.
//
// HubSpot needs no config here: its credentials are per-project encrypted connections the
// builder resolves per call, exactly as the dispatchers do.
//
// Returns (builder, snowflakeClient). The snowflakeClient (if non-nil) owns database
// sessions and must be closed during Container.Close to release those resources.
func newAudienceBuilder(repo *postgres.ConnectionRepo, enc domain.Encryptor, cfg *config.Config) (*dispatch.AudienceBuilder, *snowflake.Client) {
	var snow dispatch.PastEditionResolver
	var client *snowflake.Client
	if cfg.SnowflakeAccount != "" && cfg.SnowflakeUser != "" && cfg.SnowflakePrivateKey != "" {
		var err error
		client, err = snowflake.NewClient(snowflake.Config{
			Account:       cfg.SnowflakeAccount,
			User:          cfg.SnowflakeUser,
			PrivateKeyPEM: cfg.SnowflakePrivateKey,
			Warehouse:     cfg.SnowflakeWarehouse,
			Role:          cfg.SnowflakeRole,
		})
		if err != nil {
			// Log and continue: a bad key is a config error, but failing boot over it would
			// take down campaign dispatch for a read-only enrichment.
			//
			// The error is CARRIED, not just logged. Dropping it here (as this originally did)
			// left a nil resolver, which ResolvePastEditions reports as (nil, nil) — the same
			// answer as "no warehouse configured". A returning KubeCon would then lose its
			// entire past-registrant audience while the build reported success and stored the
			// benign first-time-event note. This boot log rotates away; the audience row does not.
			slog.Warn("snowflake is configured but unusable; audiences will be built country-only",
				"error", err)
			return dispatch.NewDegradedAudienceBuilder(repo, enc, err), nil
		}
		snow = client
	} else {
		slog.Info("snowflake not configured; audiences will be built from the event's country only")
	}
	return dispatch.NewAudienceBuilder(repo, enc, snow), client
}

// newConnectionService constructs a ConnectionService with the shared token verifier
// injected. Same one-helper rule as newBriefService, for the reason given on
// Container.tokenVerifier: three call sites construct this service, and one that skipped
// the verifier would reject every request to the connection routes.
func (c *Container) newConnectionService(repo domain.ConnectionRepository, enc domain.Encryptor) *service.ConnectionService {
	s := service.NewConnectionService(repo, enc)
	s.SetTokenVerifier(c.tokenVerifier)
	// The LinkedIn audience forecast (#985) checks global_marketing_ops for ad segment targeting.
	s.SetMarketingOpsChecker(c.marketingOpsChecker())
	return s
}

// newAudienceService constructs an AudienceService with the audience-build dependencies
// injected. EVERY construction in this file goes through it: the builder is opt-in via
// SetBuilder, so a path that constructs the service directly still compiles and serves — the
// build endpoint would just return 503 forever, silently.
//
// A nil audienceBuilder is normal, not a failure: it means HubSpot/Snowflake are unconfigured,
// and BuildAudience then returns the contract's typed 503 while the CRUD routes stay usable.
func (c *Container) newAudienceService(repo domain.AudienceRepository, briefs domain.BriefRepository) *service.AudienceService {
	s := service.NewAudienceService(repo)
	s.SetTokenVerifier(c.tokenVerifier)
	if briefs != nil {
		s.SetBriefRepo(briefs)
	}
	if c.audienceBuilder != nil {
		s.SetBuilder(c.audienceBuilder)
	}
	return s
}

// newAudienceExploreService constructs the audience-builder service with the shared token
// verifier and, when the platform builder exists, an explorer over it. Same one-helper rule
// as newBriefService: the explorer is opt-in via SetExplorer, so a path constructing the
// service directly would compile, mount and serve a permanent 503.
func (c *Container) newAudienceExploreService(audienceRepo domain.AudienceRepository, briefRepo domain.BriefRepository) *service.AudienceExploreService {
	s := service.NewAudienceExploreService(c.newAudienceExplorer())
	s.SetTokenVerifier(c.tokenVerifier)
	// Both may be nil in the no-database mode; the setters take them as-is and the
	// recording half of compose reports its own typed 503, exactly as the exploratory
	// endpoints do when there is no explorer.
	s.SetAudienceRepo(audienceRepo)
	s.SetBriefRepo(briefRepo)
	s.SetEventCatalogue(c.eventCatalogue())
	return s
}

// eventCatalogueTimeout bounds one read of the events site's listing, connection included.
const eventCatalogueTimeout = 15 * time.Second

// eventCatalogue returns the process's one upcoming-events listing, built on first use.
//
// One per process, not one per service: the listing is cached in the catalogue, and the
// audience explorer consults the same copy to recognise an event page it is handed. It reads
// through the address-guarded client with the deployment's NAT64 prefixes, like every other
// outbound read of a public page, and follows no redirects.
func (c *Container) eventCatalogue() *lfevents.Catalogue {
	c.eventCatalogueOnce.Do(func() {
		var opts []eventurl.Option
		if prefixes := nat64Prefixes(c); len(prefixes) > 0 {
			opts = append(opts, eventurl.WithNAT64Prefixes(prefixes...))
		}
		c.eventCatalogueValue = lfevents.NewCatalogue(eventurl.NewGuardedClient(eventCatalogueTimeout, opts...))
	})
	return c.eventCatalogueValue
}

// newAudienceExplorer builds the audience-builder orchestration over the platform builder, or
// returns nil when there is no builder to explore with.
//
// Nil rather than an explorer over a nil builder: with no connection repository there is
// nothing for these endpoints to read, the service's typed 503 says exactly that, and an
// explorer wrapping nil would instead panic on the first request.
//
// The event fetcher and LLM client are the SAME collaborators newBriefService injects --
// discovery reads the event page through the SSRF-guarded fetcher and uses the LLM only to
// extract the event's name and brand from it. A nil LLM client is normal (see newLLMClient);
// discovery then reports that it could not resolve an event name, which is an answer rather
// than a failure of the whole tab.
func (c *Container) newAudienceExplorer() service.AudienceExplorer {
	if c.audienceBuilder == nil {
		return nil
	}
	explorer := dispatch.NewAudienceExplorer(c.audienceBuilder, c.eventFetcher(), eventurl.NewParser(), c.newLLMClient())
	// The same listing the event picker is served from, so a page picked there is recognised
	// here and read with the listing's name and dates.
	explorer.SetEventCatalogue(c.eventCatalogue())
	return explorer
}

// stuckClaimScanTimeout bounds the startup stuck-claim scan so a slow or unavailable database
// cannot delay readiness. The scan is diagnostic only, so timing out is survivable.
const stuckClaimScanTimeout = 5 * time.Second

// maxStuckClaimDetailLogs caps the per-row detail lines. The realistic bad day is exactly the
// one this diagnostic exists for — a rolling deploy stranding many claims — so an uncapped
// loop would bury the startup log in the moment an operator most needs to read it. The
// summary line reports how many rows were elided.
const maxStuckClaimDetailLogs = 10

// logStuckDispatchClaims reports 'pending' dispatch claims stranded by a previous process at
// STARTUP — the moment they are most likely to exist, since the usual cause is a pod dying
// mid-dispatch (a crash, an OOM kill, or an eviction during a rolling deploy).
//
// Without this the rows are INVISIBLE: the claim is ON CONFLICT (brief_id, platform), so a
// stranded row silently blocks every future dispatch for that pair, and an operator finds out
// only when someone reports a campaign that will not dispatch. Nothing here reclaims or
// deletes — see stuckClaimReportAge for why a time-based takeover would be unsafe — the point is to
// turn a silent block into an alertable log line.
//
// Runs inline on the wiring path (one bounded query) rather than as a background goroutine.
// To be precise about what that does and does not buy: it does NOT avoid duplication — every
// replica boots and scans, so a rolling deploy logs the same stuck row once per replica. What
// it does buy is BOUNDED duplication: startup-only rather than every sweep interval forever.
// (StartRecoverySweeper already runs on all replicas without leader election, so a goroutine
// here would not have been unprecedented — just noisier.)
//
// The per-row lines are therefore kept few and the SUMMARY is the line to alert on: it is
// low-cardinality and identical across replicas, so an alert built on it dedups naturally. A
// gauge would be better still, but this service exposes no metrics endpoint today.
func logStuckDispatchClaims(repo stuckClaimScanner) {
	scanStuckDispatchClaims(context.Background(), repo, "at startup")
}

// scanStuckDispatchClaims performs ONE bounded scan and logs what it finds. phase names the
// caller ("at startup" / "by periodic sweep") so an operator can tell a claim stranded by the
// deploy that just happened from one the running process has been watching.
func scanStuckDispatchClaims(parent context.Context, repo stuckClaimScanner, phase string) {
	ctx, cancel := context.WithTimeout(parent, stuckClaimScanTimeout)
	defer cancel()

	// 0 = the repo's defaultStuckClaimLimit (100).
	stuck, err := repo.StuckDispatchClaims(ctx, 0)
	if err != nil {
		// Diagnostic only — never block startup on it.
		slog.WarnContext(ctx, "could not scan for stuck dispatch claims", "phase", phase, "error", err)
		return
	}
	if len(stuck) == 0 {
		return
	}
	// Summary FIRST: it is the line an operator alerts on, so it must not sit beneath the
	// detail it summarizes. "truncated" distinguishes "exactly N stuck" from "at least N" —
	// a saturated limit means the real number is unknown and larger.
	// The repo queries limit+1, so more rows than the cap means the true total is unknown and
	// larger — report that rather than a flat count that understates an incident.
	truncated := len(stuck) > postgres.DefaultStuckClaimLimit
	if truncated {
		stuck = stuck[:postgres.DefaultStuckClaimLimit]
	}
	slog.WarnContext(ctx, "stuck dispatch claims detected "+phase,
		"count", len(stuck), "truncated", truncated,
		"reported", min(len(stuck), maxStuckClaimDetailLogs),
		"runbook", "docs/knowledge/code/internal-dispatch.md")
	for i, c := range stuck {
		if i >= maxStuckClaimDetailLogs {
			break
		}
		// A short, stable message so operators can group and alert on it; the remediation
		// procedure lives in the runbook referenced above, not in the message field.
		//
		// created_at AND updated_at are both emitted because they mean different things here.
		// created_at is the CLAIM time and is never rewritten (UpsertCampaign updates
		// updated_at only), so for a row the orchestrator later upserted with an ambiguous
		// outcome, created_at alone would make a days-old unreconciled row look like a fresh
		// crash. version > 1 is the in-band signal that such an upsert happened — i.e. this is
		// an ambiguous outcome where a paid campaign MAY exist upstream (verify before
		// deleting), not a bare abandoned claim (usually safe to delete).
		slog.WarnContext(ctx, "stuck dispatch claim",
			"project_id", c.ProjectID, "brief_id", c.BriefID, "platform", c.Platform,
			"job_id", c.JobID, "created_at", c.CreatedAt, "updated_at", c.UpdatedAt,
			"version", c.Version, "upserted_after_claim", c.Version > 1,
			// EXPLICIT rather than inferred from upserted_after_claim=false: a bare claim is
			// only safe to delete once you know no dispatch is still running for it. Reading
			// "false" as "safe" would be wrong for a claim whose dispatch is in flight right
			// now, which looks identical in this row. Never "safe", only "needs verification"
			// vs "MAY have created a paid campaign upstream".
			"remediation", stuckClaimRemediation(c),
			"platform_campaign_id", c.PlatformCampaignID, "has_result", len(c.Result) > 0)
	}
}

// stuckClaimRemediation describes what an operator must verify before touching a stuck claim.
// It deliberately never says "safe to delete", and it ALWAYS requires checking the upstream
// platform.
//
// An earlier version gave a bare version-1 row the weaker "verify no dispatch is in flight"
// on the theory that no upsert had happened, so nothing could exist upstream. That inference
// is WRONG, and it is wrong on exactly the paths this diagnostic exists to surface.
// orchestrator.dispatchOne RETAINS the claim WITHOUT upserting when a dispatcher returns
// (nil, nil), when it returns an empty upstream id, or when it returns (nil, err) that is not
// pre-create — and its own comments state that none of those prove the provider did not create
// a campaign. All three leave a row that is byte-for-byte identical to an abandoned pre-create
// claim: version 1, no platform id, no result blob.
//
// So the weaker guidance was satisfiable (the worker is gone) on a row whose paid campaign may
// be live, which would authorize a duplicate create — the precise failure the claim exists to
// prevent. The schema cannot separate the two cases, so the honest floor is upstream
// verification for every row; version/id/result only sharpen WHY it is owed. The runbook
// carries the procedure.
func stuckClaimRemediation(c *model.Campaign) string {
	if c.Version > 1 || c.PlatformCampaignID != "" || len(c.Result) > 0 {
		return "verify upstream platform before deleting: a paid campaign may exist (dispatch recorded a partial or ambiguous result)"
	}
	// Deliberately the same REQUIREMENT as above, differing only in why it is owed.
	return "verify upstream platform before deleting: a paid campaign may exist (a retained claim does not prove the provider was never called)"
}

// stuckClaimScanner is the one method the stuck-claim scan needs. Declared as an
// interface (rather than taking *postgres.CampaignRepo) so the sweeper's re-scan
// behaviour is testable without a live database — the property under test is that a
// SECOND scan happens at all, which a startup-only implementation would never do.
type stuckClaimScanner interface {
	StuckDispatchClaims(ctx context.Context, limit int) ([]*model.Campaign, error)
}

// stuckClaimSweepInterval is how often the background sweeper re-scans for stranded
// dispatch claims. Matches the orchestrator's recoverySweepInterval: the two solve the
// same problem (a startup-only scan cannot see work stranded AFTER this pod booted) and
// a shared cadence keeps the operational picture uniform.
// A var, not a const, only so tests can shrink it; production never changes it.
var stuckClaimSweepInterval = 5 * time.Minute

// startStuckClaimSweeper re-runs the stuck-claim scan periodically.
//
// The startup scan alone is NOT sufficient, and the gap is exactly the common case: a claim
// stranded seconds before a rolling deploy or crash-restart is YOUNGER than
// stuckClaimReportAge (4m), so the replacement pod's boot scan skips it — and without a
// periodic re-scan nothing ever looks again, leaving the row silently blocking every future
// dispatch for its (brief_id, platform). This is the same reasoning that gave
// Orchestrator.StartRecoverySweeper its sweep, applied to claims instead of jobs.
//
// Still REPORT-ONLY: nothing here reclaims or deletes (see stuckClaimReportAge for why a
// time-based takeover would be unsafe — 'pending' cannot distinguish a claim in flight from
// an ambiguous outcome where a paid campaign may already exist upstream).
//
// Like the startup scan this runs on every replica without leader election, so a stuck row is
// logged once per replica per interval. That is accepted for the same reason: the summary line
// is low-cardinality and identical across replicas, so an alert built on it dedups naturally.
func (c *Container) startStuckClaimSweeper(repo stuckClaimScanner) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	c.cancelSweep = cancel
	c.sweepDone = done
	go func() {
		defer close(done)
		ticker := time.NewTicker(stuckClaimSweepInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				scanStuckDispatchClaims(ctx, repo, "by periodic sweep")
			}
		}
	}()
}

// startArchivedAssetRetention binds the creative-asset repository as the orchestrator's
// archived-asset pruner and starts its retention sweeper (#171). One helper for both live paths
// (wireLiveBackends and retryDatabaseInit), so the two cannot drift; both call sites are pinned by
// TestContainer_BothStartupPathsStartArchivedAssetRetention.
func startArchivedAssetRetention(orch *service.Orchestrator, pool *postgres.Pool) {
	orch.SetArchivedAssetPruner(postgres.NewCreativeAssetRepo(pool))
	orch.StartArchivedAssetRetentionSweeper()
}

// startPlatformActionRetention starts the sweeper that deletes old platform_action_log rows (#1209), for both live paths.
func startPlatformActionRetention(orch *service.Orchestrator, pool *postgres.Pool) {
	orch.StartPlatformActionRetentionSweeper(postgres.NewPlatformActionRepo(pool))
}

// logMissingDispatchers warns about providers that have no adapter yet — those channels
// record jobs that finish "failed" with "no dispatcher registered".
//
// The channel KIND is logged alongside each provider so an operator can tell a missing PAID
// platform (no campaigns will run, budget is unspent) from a missing EMAIL channel (no drafts
// are staged) — different urgency, different remediation.

func logMissingDispatchers(dispatchers map[model.Provider]service.PlatformDispatcher) {
	// Split by KIND into separate structured fields rather than formatting the kind into each
	// string. An operator filtering for "which paid platforms are down" can then match a field
	// instead of substring-matching "(paid-ads)" — the same brittle string-matching this
	// change argues against elsewhere. It also keeps the test asserting on data, not on a
	// format string.
	var missingPaid, missingEmail []string
	for _, p := range dispatchableProviders {
		if _, ok := dispatchers[p]; ok {
			continue
		}
		if p.IsPaidAds() {
			missingPaid = append(missingPaid, string(p))
			continue
		}
		missingEmail = append(missingEmail, string(p))
	}
	if len(missingPaid) == 0 && len(missingEmail) == 0 {
		return
	}
	slog.Warn("some channels have no dispatcher registered; campaigns for them record jobs but perform no upstream dispatch",
		"missing_paid_ads", missingPaid, "missing_email", missingEmail,
		"registered", len(dispatchers))
}

// bindBriefLiveBackends binds EVERY pool-backed collaborator the brief service needs, and is the
// single place either startup path may do so.
//
// It exists because the two bindings are one obligation that was expressible as two independent
// statements. Deleting the creative-asset line from either path compiled and left the whole suite
// green, while in production every upload answered 503 forever on that pod — the brief routes
// would be live and only the upload silently dead. The repo-injection contract cannot catch that:
// briefBackendSetter forces the METHOD to exist, not the call to be made, and the handler's 503
// is deliberately indistinguishable from the no-database mode's, so no black-box assertion can
// tell a mis-wired live container from a correctly wired 503 one.
//
// Routing both paths through one function makes the coupling structural instead of remembered: a
// future pool-backed dependency added here lands on both paths at once, and neither path can bind
// the brief repos while forgetting the rest, because there is no longer a separate statement to
// forget. This is the same reasoning that put SetOrchestrator behind the backendSetter interface
// rather than a direct cast — one declared contract, both injection sites.
func bindBriefLiveBackends(bb briefBackendSetter, budget *membudget.Budget, pool *postgres.Pool, briefs domain.BriefRepository, campaigns domain.CampaignRepository, jobs domain.JobRepository, orch *service.Orchestrator, connRepo *postgres.ConnectionRepo, enc domain.Encryptor, audiences domain.AudienceRepository, dispatchers map[model.Provider]service.PlatformDispatcher, explore service.EmailConfigAudiences) {
	bb.SetBackend(briefs, campaigns, jobs, orch)
	// A brief names its reference emails by raw id; only a sent issue of the brief's own brand
	// may be read. The rule is dispatch's, the same one the picker lists by.
	bb.SetEmailReferenceSource(service.NewEmailReferenceSource(connRepo, enc, func(email hubspot.Email, brand string) bool {
		return dispatch.IsSentBrandIssue(email, brand, time.Now())
	}))
	// ORDER MATTERS between these two, and only in one direction.
	//
	// On the cold-start retry path this mutates a BriefService that is ALREADY MOUNTED and
	// serving, and the two setters take the service's lock independently — so a concurrent
	// UploadCreativeAsset can observe the state published by the first without the second. The
	// repo is the handler's AVAILABILITY GATE (a nil repo answers 503), while a nil
	// DecodeReserver is deliberately a silent no-op. Publishing the gate first would therefore
	// open uploads for the width of that window with the aggregate pixel-memory bound
	// unenforced: they would succeed, unbounded — strictly worse than being refused, and
	// invisible because nothing fails.
	//
	// Binding the BOUND first makes the window harmless: while the repo is still nil every
	// upload is refused with 503, so no request can observe a live repo without a reserver.
	bb.SetDecodeReserver(service.NewSharedDecodeReserver(budget))
	bb.SetCreativeAssetRepo(postgres.NewCreativeAssetRepo(pool))
	// The wizard binds LAST, and its own repository is its availability gate: until this
	// returns its eight routes answer 503, which is the correct answer for a pod that has
	// not finished wiring. The audience repository is passed as the SAME row source the
	// audience service and the email dispatcher use, so the wizard sends to the audience
	// this service actually built rather than to a parallel notion of the recipients.
	bb.SetWizardBackend(postgres.NewWizardSessionRepo(pool), wizardResolverFrom(dispatchers), audiences)
	// The email configuration reads HubSpot through the wizard's resolver bound just above and
	// the audience builder's explorer, which it fetches per call (it may bind after this).
	bb.SetEmailConfigBackend(postgres.NewEmailConfigRepo(pool), explore)
	bb.SetPlatformActionRepo(postgres.NewPlatformActionRepo(pool))
}

// bindConnectionLiveBackends binds the connection service's pool-backed repositories, on both startup paths.
func bindConnectionLiveBackends(b backendSetter, pool *postgres.Pool, repo domain.ConnectionRepository, enc domain.Encryptor) {
	b.SetPlatformActionRepo(postgres.NewPlatformActionRepo(pool))
	b.SetBackend(repo, enc)
}

func (c *Container) wireLiveBackends(pool *postgres.Pool, enc domain.Encryptor, cfg *config.Config) {
	repo := postgres.NewConnectionRepo(pool)
	connections := c.newConnectionService(nil, enc)
	bindConnectionLiveBackends(connections, pool, repo, enc)
	c.Connections = connections
	briefRepo := postgres.NewBriefRepo(pool)
	campaignRepo := postgres.NewCampaignRepo(pool)
	jobRepo := postgres.NewJobRepo(pool)
	// Register the per-provider dispatchers. Providers WITHOUT an adapter yet record
	// jobs that report "no dispatcher registered" for that platform (the remaining
	// ad-platform + email adapters land incrementally, LFXV2-2636..2642 / 2777);
	// warn so that gap is visible in production logs.
	audienceRepo := postgres.NewAudienceRepo(pool)
	// Must precede newAudienceService below, which reads c.audienceBuilder.
	c.audienceBuilder, c.snowflakeClient = newAudienceBuilder(repo, enc, cfg)
	dispatchers := registerDispatchers(repo, enc, audienceRepo, postgres.NewCreativeAssetRepo(pool), nat64Prefixes(c))
	bindXStatsJobLedger(dispatchers, pool)
	bindKeywordTargetingWriteLock(dispatchers, pool)
	bindRedditReportLedger(dispatchers, pool)
	c.bindCreativeAssetSharing(dispatchers, postgres.NewCreativeAssetRepo(pool))
	logMissingDispatchers(dispatchers)
	// Surface claims stranded by a previous process (crash/eviction mid-dispatch) — they
	// silently block future dispatches for their (brief, platform) until a human acts.
	logStuckDispatchClaims(campaignRepo)
	// The startup scan can't see a claim stranded younger than the report age (the
	// rolling-deploy case); a periodic sweep catches those. Stopped by Close.
	c.startStuckClaimSweeper(campaignRepo)
	orch := c.newOrchestrator(campaignRepo, jobRepo, dispatchers, postgres.NewAccountReportRepo(pool), postgres.NewKeywordReportRepo(pool), postgres.NewKeywordReportRepo(pool))
	c.orch = orch
	// Inject the orchestrator into the connection service for account-listing operations.
	// Through backendSetter, not a *service.ConnectionService cast: the cold-start path
	// below binds through that same interface, so both injection sites are held to one
	// declared contract and a signature change breaks both at compile time rather than
	// leaving this one silently behind.
	c.Connections.(backendSetter).SetOrchestrator(orch)
	briefSvc := c.newBriefService(briefRepo, campaignRepo, jobRepo, orch)
	// Built before the brief bind: the email configuration is wired to it there.
	explore := c.newAudienceExploreService(audienceRepo, briefRepo)
	c.Explore = explore
	bindBriefLiveBackends(briefSvc, c.UploadBudget, pool, briefRepo, campaignRepo, jobRepo, orch, repo, enc, audienceRepo, dispatchers, explore)
	c.Briefs = briefSvc
	c.Audiences = c.newAudienceService(audienceRepo, briefRepo)

	// Recover jobs orphaned by a previous pod's restart: a queued/running job's
	// dispatch goroutine lived only in that process, so fail them forward now
	// rather than leaving them non-terminal forever. Bounded by the startup
	// deadline; a failure here is logged but not fatal (the service can still run).
	recoverCtx, cancel := context.WithTimeout(context.Background(), startupDBTimeout)
	defer cancel()
	if n, rerr := jobRepo.FailStuckJobs(recoverCtx, "job did not complete before a service restart"); rerr != nil {
		slog.Warn("failed to recover stuck jobs on startup", "error", rerr)
	} else if n > 0 {
		slog.Info("recovered stuck jobs on startup", "count", n)
	}

	// The startup scan can't recover a job orphaned by a crash younger than the
	// stale cutoff (too new to look stuck at boot, never re-examined). A periodic
	// sweep catches those; it stops on Shutdown via the orchestrator's root ctx.
	orch.StartRecoverySweeper()

	// campaign_jobs is append-only: nothing else ever deletes a row, so terminal job
	// history grows with every dispatch forever. Prune it on the same sweeper lifetime.
	orch.SetJobRetention(cfg.CampaignJobRetention)
	orch.StartJobRetentionSweeper()

	// creative_assets is never pruned by any request: delete the assets of briefs archived
	// longer than domain.ArchivedBriefAssetRetention (#171), on the same sweeper lifetime.
	startArchivedAssetRetention(orch, pool)
	startPlatformActionRetention(orch, pool)

	// Drain the index outbox: rows co-committed with their resource whose publish never
	// landed. Without this a dropped message is lost, and a terminal write (archiving a
	// brief) has no later write to repair the index.
	c.setIndexRelay(c.newIndexRelay(cfg, pool))
	briefSvc.SetIndexWaiter(c.getIndexRelay())

	// The health service's readiness depends on the database pool (Readyz).
	c.Service = service.NewCampaignService(pool)
}

// retryDatabaseInit keeps attempting migration+pool-open until it succeeds or the
// context is cancelled (shutdown). On success it late-binds the live pool into ALL
// the mounted services — connection, brief (repos + orchestrator), and health
// readiness — and runs the same stuck-job recovery + periodic sweeper the fast path
// does, so /readyz flips to healthy AND the connection + brief/job routes go live
// without a pod restart.
func (c *Container) retryDatabaseInit(ctx context.Context, cfg *config.Config, enc domain.Encryptor, r readinessSetter, b backendSetter, bb briefBackendSetter, ab audienceBackendSetter, xb exploreBackendSetter) {
	defer close(c.initDone)

	for attempt := 1; ; attempt++ {
		pool, err := initDatabase(ctx, cfg.DatabaseURL)
		if err == nil {
			c.setPool(pool)
			// Late-bind the connection service.
			connRepo := postgres.NewConnectionRepo(pool)
			bindConnectionLiveBackends(b, pool, connRepo, enc)
			// Late-bind the brief service (repos + orchestrator) so brief/job routes go
			// live, and run the stuck-job recovery + start the periodic sweeper — the
			// same work wireLiveBackends does on the fast path.
			briefRepo := postgres.NewBriefRepo(pool)
			campaignRepo := postgres.NewCampaignRepo(pool)
			jobRepo := postgres.NewJobRepo(pool)
			// Same dispatcher set as the fast path (see registerDispatchers).
			audienceRepo := postgres.NewAudienceRepo(pool)
			c.audienceBuilder, c.snowflakeClient = newAudienceBuilder(connRepo, enc, cfg)
			dispatchers := registerDispatchers(connRepo, enc, audienceRepo, postgres.NewCreativeAssetRepo(pool), nat64Prefixes(c))
			bindXStatsJobLedger(dispatchers, pool)
			bindKeywordTargetingWriteLock(dispatchers, pool)
			bindRedditReportLedger(dispatchers, pool)
			c.bindCreativeAssetSharing(dispatchers, postgres.NewCreativeAssetRepo(pool))
			logMissingDispatchers(dispatchers)
			// Same stuck-claim scan as the fast path: the DB only just became reachable, so
			// this is the first opportunity to see claims stranded by a previous process.
			//
			// Derived from ctx (the init context Close cancels), NOT context.Background():
			// if shutdown begins while this scan is blocked in the DB, cancelling ctx
			// interrupts the statement so Close's <-c.initDone wait can't overrun the
			// bounded shutdown budget by up to stuckClaimScanTimeout. Same reasoning as the
			// FailStuckJobs call below.
			scanStuckDispatchClaims(ctx, campaignRepo, "at startup")
			// Start the periodic sweep here too. Safe without a lock for the same reason
			// as c.orch below: Close waits on <-c.initDone before reading these fields.
			c.startStuckClaimSweeper(campaignRepo)
			orch := c.newOrchestrator(campaignRepo, jobRepo, dispatchers, postgres.NewAccountReportRepo(pool), postgres.NewKeywordReportRepo(pool), postgres.NewKeywordReportRepo(pool))
			// Safe without a lock: Close() waits on <-c.initDone (closed when this
			// goroutine returns) before it reads c.orch, so this write happens-before
			// that read.
			c.orch = orch
			bindBriefLiveBackends(bb, c.UploadBudget, pool, briefRepo, campaignRepo, jobRepo, orch, connRepo, enc, audienceRepo, dispatchers, xb)
			ab.SetBackend(audienceRepo)
			// Inject the orchestrator into the connection service for account-listing operations.
			b.SetOrchestrator(orch)
			// The audience service was constructed in 503 mode with no brief repo and no
			// builder, so binding only the repo leaves BuildAudience permanently 503 on this
			// path. Bind the other two here (the builder was created just above).
			ab.SetBriefRepo(briefRepo)
			ab.SetBuilder(c.audienceBuilder)
			// Same gap, one layer over: the explore service was constructed in 503 mode with
			// no explorer, so without this every audience-builder route stays 503 for the
			// life of a pod that merely cold-started. The builder was created just above.
			xb.SetExplorer(c.newAudienceExplorer())
			// And the same gap once more for the RECORDING half of compose: without these
			// a cold-started pod composes lists happily and then refuses to attach any of
			// them for the life of the pod.
			xb.SetAudienceRepo(audienceRepo)
			xb.SetBriefRepo(briefRepo)
			// Derive from ctx (the init context Close cancels), NOT context.Background():
			// if shutdown begins while FailStuckJobs is blocked on the DB, cancelling
			// ctx interrupts the statement so Close's <-c.initDone wait can't overrun the
			// bounded shutdown budget by up to startupDBTimeout. The timeout still bounds a
			// slow query during normal startup.
			recoverCtx, cancelRecover := context.WithTimeout(ctx, startupDBTimeout)
			if n, rerr := jobRepo.FailStuckJobs(recoverCtx, "job did not complete before a service restart"); rerr != nil {
				slog.Warn("failed to recover stuck jobs on startup", "error", rerr)
			} else if n > 0 {
				slog.Info("recovered stuck jobs on startup", "count", n)
			}
			cancelRecover()
			orch.StartRecoverySweeper()

			// Same retention sweeper as the fast path (see wireLiveBackends).
			orch.SetJobRetention(cfg.CampaignJobRetention)
			orch.StartJobRetentionSweeper()
			startArchivedAssetRetention(orch, pool)
			startPlatformActionRetention(orch, pool)

			// Same relay as the fast path (see wireLiveBackends). Written under c.mu: this runs
			// on the init goroutine while Close may be reading the field concurrently.
			c.setIndexRelay(c.newIndexRelay(cfg, pool))
			bb.SetIndexWaiter(c.getIndexRelay())
			// Flip readiness LAST, so /readyz only reports healthy after the brief
			// service is fully wired (avoids a window where /readyz is OK but brief
			// routes still 503).
			r.SetReadinessDep(pool)
			if host := cfg.RedactedDatabaseHost(); host != "" {
				slog.Info("database now ready; connection + brief endpoints live", "database", host, "attempts", attempt)
			} else {
				slog.Info("database now ready; connection + brief endpoints live", "attempts", attempt)
			}
			return
		}
		// A permanent migration state (dirty schema) will never clear by retrying, so
		// stop the loop and surface it loudly. /readyz stays at 503 with no live pool,
		// but the ERROR log makes the reason unambiguous instead of an endless silent
		// "will retry" stream — an operator must force the migration version.
		if postgres.IsPermanentMigrationErr(err) {
			slog.Error("background database initialization hit a permanent migration failure (needs manual recovery); stopping retries",
				"attempt", attempt, "error", err.Error())
			return
		}
		slog.Warn("background database initialization attempt failed; will retry",
			"attempt", attempt, "retryIn", dbRetryInterval.String(), "error", err.Error())

		select {
		case <-ctx.Done():
			slog.Info("stopping background database initialization (shutdown)")
			return
		case <-time.After(dbRetryInterval):
		}
	}
}

// setPool stores the live pool under the lock (Close reads it on shutdown) and
// points the metrics pool gauges at it.
//
// This is the single chokepoint for BOTH paths that open a pool — the live fast
// path and the cold-start background retry — so wiring the gauges here (rather
// than at each call site) is what stops the retry path from silently reporting
// no pool statistics after it recovers.
func (c *Container) setPool(pool *postgres.Pool) {
	c.mu.Lock()
	c.pool = pool
	c.mu.Unlock()

	if c.Metrics == nil {
		return
	}
	if pool == nil {
		// Report NOTHING rather than zeroes: see PoolStatsFunc. A zeroed pool is
		// indistinguishable from a collapsed one.
		c.Metrics.SetPoolStats(nil)
		return
	}
	c.Metrics.SetPoolStats(func() (metrics.PoolStats, bool) {
		st := pool.Stat()
		if st == nil {
			return metrics.PoolStats{}, false
		}
		return metrics.PoolStats{
			AcquiredConns:    int64(st.AcquiredConns()),
			IdleConns:        int64(st.IdleConns()),
			TotalConns:       int64(st.TotalConns()),
			MaxConns:         int64(st.MaxConns()),
			NewConnsCount:    st.NewConnsCount(),
			CanceledAcquires: st.CanceledAcquireCount(),
			EmptyAcquires:    st.EmptyAcquireCount(),
		}, true
	})
}

// initDatabase runs migrations and opens the pool within a single bounded
// attempt. golang-migrate's Up() takes no context, so it is bounded by running
// it under the same deadline. Returns the live pool or an error.
func initDatabase(parent context.Context, dsn string) (*postgres.Pool, error) {
	ctx, cancel := context.WithTimeout(parent, startupDBTimeout)
	defer cancel()

	// Open the pool FIRST: NewPool does a context-bounded Ping (pool.go), so when the
	// database is unreachable this fails fast within the deadline. golang-migrate's
	// Up() takes no context and blocks until the DB responds, so running it against a
	// down database would hang past the deadline — and because the caller retries,
	// each hung attempt would leak another migration goroutine and race concurrent
	// migrations. Gating Migrate behind a successful (reachable) Ping ensures Migrate
	// only runs when the DB is actually up, where it connects immediately, so no
	// migration goroutine is ever left blocked and retries never overlap.
	pool, err := postgres.NewPool(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("open database pool: %w", err)
	}

	// Migrate only after a reachable ping (above), so it connects immediately rather
	// than blocking against a down DB. It can still run long on a reachable DB if a
	// migration is slow or lock-blocked, and golang-migrate's Up() takes no context,
	// so bound it with the startup deadline: run it under migrateMu (only ONE
	// migration ever runs at a time, so a retry can't start a second while a prior is
	// still finishing) and return on the deadline. On timeout the in-flight migration
	// keeps running under the lock; the next retry blocks on migrateMu until it
	// finishes rather than launching an overlapping one.
	migrateDone := make(chan error, 1)
	go func() {
		migrateMu.Lock()
		defer migrateMu.Unlock()
		migrateDone <- postgres.Migrate(dsn)
	}()
	select {
	case mErr := <-migrateDone:
		if mErr != nil {
			pool.Close()
			return nil, fmt.Errorf("run migrations: %w", mErr)
		}
	case <-ctx.Done():
		pool.Close()
		return nil, fmt.Errorf("run migrations: %w", ctx.Err())
	}
	// A successful migrateDone can win the select even if ctx was ALSO cancelled
	// (Go picks a ready case pseudo-randomly when both fire together). Returning a
	// live pool here would let retryDatabaseInit late-bind backends, start the
	// sweeper, and flip readiness AFTER Close cancelled init — the exact pool swap
	// Close means to prevent. Re-check the context and fail closed if it's done.
	if err := ctx.Err(); err != nil {
		pool.Close()
		return nil, fmt.Errorf("run migrations: %w", err)
	}
	return pool, nil
}

// migrateMu serializes golang-migrate runs so a retry never starts a second
// migration while a prior (possibly deadline-abandoned) one is still finishing.
var migrateMu sync.Mutex

// Close releases any resources held by the container. It first stops the background
// DB-init goroutine (if a cold start is still retrying), then stops the periodic
// stuck-claim sweeper, then drains in-flight campaign dispatch so a dispatch that
// already created an upstream campaign isn't cut off before it persists, THEN closes
// the database pool.
//
// The stuck-claim sweeper stop (sweeperStopTimeout) is waited on HERE, by Close, before
// Shutdown is called — Orchestrator.Shutdown owns only two separately-budgeted phases: a
// clean dispatch drain (dispatchDrainTimeout), then (only if that elapses) a post-cancel
// grace (CancelGracePeriod). (Shutdown does cancel its own periodic recovery sweeper, but
// that is an unbudgeted cancel, not a wait.) All of these must fit within ctx, so ctx MUST
// carry the full ContainerCloseTimeout (= sweeperStopTimeout + relayStopTimeout +
// dispatchDrainTimeout + CancelGracePeriod + indexer.DrainTimeout), not just the drain
// timeout — otherwise the grace phase would have zero budget and the pool could close
// while a just-cancelled dispatch is still finalizing job/campaign state.
// setIndexRelay installs and starts a relay under c.mu. The 503 cold-start path assigns from the
// init goroutine while Close may read concurrently, so the field is mutex-guarded like c.pool.
func (c *Container) setIndexRelay(relay *indexer.Relay) {
	c.mu.Lock()
	c.indexRelay = relay
	c.mu.Unlock()
	relay.Start()
}

// getIndexRelay reads the relay under c.mu. Callers must have joined the init goroutine first if
// they need the FINAL value (see Close).
func (c *Container) getIndexRelay() *indexer.Relay {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.indexRelay
}

func (c *Container) Close(ctx context.Context) error {
	// Stop the background DB-init goroutine first (if the container booted in 503
	// mode and is still retrying), and wait for it to exit so it can't open/swap a
	// pool after we've decided to shut down.
	// Join the DB-init goroutine BEFORE touching the relay. It is the goroutine that installs
	// a relay on the 503 cold-start path, so reading the field first loses the race: a retry
	// that succeeds just after the read starts a relay nothing then stops, and it would go on
	// reading the outbox through the pool.Close below.
	if c.cancelInit != nil {
		c.cancelInit()
		<-c.initDone
	}
	// Now the relay set is final. Stop it before the pool: it reads the outbox, so an in-flight
	// pass must not outlive the pool. Bounded — abandoning a pass is safe because unpublished
	// rows stay pending and the next process drains them, which is exactly what the outbox is for.
	if relay := c.getIndexRelay(); relay != nil {
		relay.Stop(relayStopTimeout)
	}
	// Stop the periodic stuck-claim sweeper. This MUST come after the <-c.initDone wait
	// above: on the cold-start path the retry goroutine is what assigns cancelSweep, so
	// reading it earlier would be an unsynchronized read that could also miss a sweeper
	// started moments later. Waiting first means the assignment happens-before this read.
	//
	// The wait is bounded so a wedged sweeper cannot spend the dispatch drain's budget on a
	// diagnostic. But giving up on the wait is NOT sufficient on its own: the scan runs a
	// pgxpool.Query, which holds a pooled CONNECTION until its rows are closed, and
	// pgxpool.Close "blocks until all connections are returned to pool and closed" — so an
	// abandoned sweeper still stalls pool.Close() below, just later and less visibly.
	//
	// Cancelling sweeperCtx is what actually releases the connection: pgx aborts the
	// in-flight statement on context cancellation and returns the connection to the pool.
	// The wait below therefore exists to give that release a moment to complete in the
	// common case; the timeout only stops us blocking on a driver that is slow to unwind,
	// and the release still happens before pool.Close() can finish.
	if c.cancelSweep != nil {
		c.cancelSweep()
		select {
		case <-c.sweepDone:
		case <-time.After(sweeperStopTimeout):
			// Not merely cosmetic: if this fires, pool.Close() below will wait for the same
			// connection, so the delay is deferred rather than avoided. Log it so a shutdown
			// that overruns its budget is attributable rather than mysterious.
			slog.Warn("stuck-claim sweeper did not stop promptly; pool close may block until its scan unwinds",
				"timeout", sweeperStopTimeout)
		}
	}
	// Capture the orchestrator shutdown error but do NOT early-return on it: the
	// pool must still be closed even if the drain timed out with dispatches still
	// running. Returning the error (rather than swallowing it) makes a shutdown
	// failure — dispatches still running when the pool was closed — observable to
	// the caller's "container close error" branch and its logs.
	var shutdownErr error
	if c.orch != nil {
		if err := c.orch.Shutdown(ctx, dispatchDrainTimeout); err != nil {
			slog.Warn("timed out draining in-flight dispatch on shutdown", "error", err)
			shutdownErr = fmt.Errorf("drain in-flight dispatch: %w", err)
		}
	}
	// Cut short any in-flight UNCONFIRMED lock cooldown (postgres.ReleaseCampaignLockAfterCooldown)
	// before closing the pool: each one holds a checked-out connection for up to
	// unconfirmedLockCooldown (30s), and pgxpool.Close blocks until every checked-out
	// connection is returned, so an unsignalled cooldown would otherwise make pool.Close below
	// overrun the shutdown budget on its own. Same reasoning as the sweeper stop above.
	postgres.StopCooldownsForShutdown(cooldownStopTimeout)
	c.mu.Lock()
	pool := c.pool
	c.mu.Unlock()
	if pool != nil {
		pool.Close()
	}
	// Close the Snowflake client AFTER the dispatch drain, as audience builds may still
	// be running and holding connections to the warehouse. Closing before dispatches finish
	// would abandon connections and sessions in the pool.
	if c.snowflakeClient != nil {
		if err := c.snowflakeClient.Close(); err != nil {
			slog.Warn("error closing snowflake client", "error", err)
			// Non-fatal: log it but don't override shutdownErr if the dispatch drain failed.
		}
	}
	// Close the NATS connection AFTER the dispatch drain: a draining dispatch can
	// still persist a campaign and publish its index event, and closing earlier
	// would drop exactly those last writes from the search index.
	if c.indexPublisher != nil {
		c.indexPublisher.Close()
	}
	// Shut the MeterProvider down LAST, after every source that records into it has
	// stopped. Doing it earlier would drop the shutdown-path measurements (the dispatch
	// drain's own outcomes) and leave instruments recording into a stopped provider.
	// Non-fatal: /metrics is an observability surface, so a flush failure must not
	// override a real shutdown error from the drain above.
	if c.Metrics != nil {
		if err := c.Metrics.Shutdown(ctx); err != nil {
			slog.Warn("error shutting down the metrics provider", "error", err)
		}
	}
	return shutdownErr
}

// newBriefService constructs a BriefService and injects the container's shared index
// publisher, LLM client (if configured), and event URL fetcher. EVERY BriefService construction
// in this file must go through it: the publisher is opt-in via SetIndexer (so the ~40 test call
// sites default to Noop), which means a path that calls service.NewBriefService directly
// compiles, runs, serves traffic and silently indexes NOTHING. Routing every path through one
// helper is what makes that failure impossible rather than merely unlikely.
func (c *Container) newBriefService(briefs domain.BriefRepository, campaigns domain.CampaignRepository, jobs domain.JobRepository, orch *service.Orchestrator) *service.BriefService {
	s := service.NewBriefService(briefs, campaigns, jobs, orch)
	s.SetTokenVerifier(c.tokenVerifier)
	s.SetIndexer(c.indexPublisher)
	s.SetEventURL(c.eventFetcher(), eventurl.NewParser())
	s.SetLLMClient(c.newLLMClient())
	s.SetMarketingOpsChecker(c.marketingOpsChecker())
	if c.indexingDisabled() {
		s.DisableIndexing()
	}
	return s
}

// newIndexRelay builds the index outbox relay. With INDEXER_RESOLVE_PROJECT_UID on, it keys
// every message's FGA checks on the project UID (#590), resolved over the index publisher's
// NATS connection. Without a connection there is nothing to publish to either, so the flag is
// moot and only logged.
func (c *Container) newIndexRelay(cfg *config.Config, pool *postgres.Pool) *indexer.Relay {
	relay := indexer.NewRelay(postgres.NewOutboxRepo(pool), c.rawPublisher(), cfg.IndexerServiceToken).
		WithSyncWait(cfg.IndexerSyncWait)
	var conn accesscheck.Requester
	if np, ok := c.indexPublisher.(*indexer.NATSPublisher); ok && np.Conn() != nil {
		conn = np.Conn()
	}
	if !cfg.IndexerResolveProjectUID && strings.TrimSpace(cfg.IndexerServiceToken) != "" {
		// The relay publishes and RETIRES the outbox as soon as it has a token, so a backlog
		// drained with the flag off is indexed slug-keyed (readable by nobody) and turning the
		// flag on later does not replay it (#590). The flag must be on before the token.
		slog.Warn("the index relay has a service token but INDEXER_RESOLVE_PROJECT_UID is off; it will index briefs and campaigns slug-keyed, readable by nobody")
	}
	res := indexRelayResolver(cfg.IndexerResolveProjectUID, conn)
	if res == nil {
		if cfg.IndexerResolveProjectUID {
			slog.Warn("INDEXER_RESOLVE_PROJECT_UID is on but there is no NATS connection; the index relay has nothing to publish to")
		}
		return relay
	}
	return relay.WithProjectUIDResolver(res)
}

// indexRelayResolver is the relay's project resolver: the access checker over conn when the
// flag is on and there is a connection, else nil.
func indexRelayResolver(on bool, conn accesscheck.Requester) indexer.ProjectUIDResolver {
	if !on || conn == nil {
		return nil
	}
	return accesscheck.New(conn)
}

// marketingOpsChecker returns the global_marketing_ops checker, which shares the index
// publisher's NATS connection, or nil when there is none (NATS_URL empty, or a Noop publisher).
// Nil is safe: BriefService then refuses the inputs that need the check, with 503.
func (c *Container) marketingOpsChecker() service.MarketingOpsChecker {
	np, ok := c.indexPublisher.(*indexer.NATSPublisher)
	if !ok || np.Conn() == nil {
		return nil
	}
	return accesscheck.New(np.Conn())
}

// eventFetcher constructs the SSRF-guarded event-page fetcher for this deployment.
//
// The NAT64 prefixes are the whole reason this is a method and not a bare NewFetcher()
// call. eventurl decodes the well-known 64:ff9b::/96 unconditionally, but RFC 6052 §2.2
// network-specific prefixes are the operator's own global unicast space — undiscoverable
// in-process and indistinguishable from any other public prefix. On a cluster that uses
// one, an unlisted prefix is a live SSRF hole: the TRANSLATOR makes the IPv4 connection,
// so an encoded 169.254.169.254 satisfies every check inside this process. Config is the
// only place that fact can come from.
//
// WithNAT64Prefixes panics on a malformed or non-RFC-6052 length, and that is the wanted
// behaviour HERE specifically: this runs at composition, so a prefix typed wrong stops
// the pod from starting instead of silently decoding at the wrong offset for its lifetime.
func (c *Container) eventFetcher() *eventurl.Fetcher {
	if c.Config == nil || len(c.Config.EventURLNAT64Prefixes) == 0 {
		return eventurl.NewFetcher()
	}
	return eventurl.NewFetcher(eventurl.WithNAT64Prefixes(c.Config.EventURLNAT64Prefixes...))
}

// newLLMClient constructs the LLM client for email copy generation when configured.
// Returns nil when the proxy URL or API key is missing (email copy generation degrades
// to unavailable, not failing), matching the optional-GROUP pattern for Snowflake.
//
// A misconfiguration detected at construction (invalid URL format, empty credentials
// after trimming) logs a warning and returns nil rather than failing the pod: email
// copy generation is an enrichment, not a core platform feature, so degrading on
// misconfiguration is safer than crashing boot over a non-fatal setting.
func (c *Container) newLLMClient() *llm.Client {
	if c.Config == nil {
		return nil
	}
	if c.Config.AIProxyURL == "" || c.Config.AIAPIKey == "" {
		// ANNOUNCED, not silent. The warning below only fires when NewClient ERRORS; a missing
		// URL or key took this branch and returned nil without a word, so the only evidence that
		// email copy generation was disabled was a 503 in someone's browser. Observed in
		// production on 2026-09-02: three replicas, no LLM line in any startup log, and no way to
		// tell a configured deployment from an unconfigured one without reading the secret.
		//
		// Every other optional dependency here announces itself the same way -- Snowflake above,
		// the index relay in `indexer.Relay.warnNoToken` -- each naming the variable to set and
		// what degrades without it. Matching them is what makes the next occurrence
		// self-diagnosing.
		//
		// Which one is missing is deliberately NOT logged: it would narrow the fix, but the
		// values are a URL and a credential, and naming the present one tells a log reader
		// something about a secret. The chart provisions them together anyway.
		slog.Warn("AI proxy not configured (set AI_PROXY_URL and AI_API_KEY); " +
			"email copy generation will return 503 until both are set")
		return nil
	}
	cfg := llm.Config{
		ProxyURL: c.Config.AIProxyURL,
		APIKey:   c.Config.AIAPIKey,
		Model:    c.Config.AIModel, // empty means llm.DefaultModel
	}
	client, err := llm.NewClient(cfg)
	if err != nil {
		// Log but don't fail: email generation is optional. The generation endpoint
		// will return 503 ServiceUnavailable.
		slog.Warn("llm client initialization failed; email copy generation will be unavailable",
			"error", err)
		return nil
	}
	return client
}

// indexingDisabled reports whether indexing is DELIBERATELY off, from CONFIG alone.
//
// Deliberately not `_, isNoop := c.indexPublisher.(indexer.Noop)`: newIndexPublisher also yields
// a Noop when the broker is merely UNREACHABLE at boot. Treating that as "disabled" would make a
// pod that started during a broker restart skip the outbox for its entire life — permanently
// losing those writes, since pending rows are never pruned and there is no reindex path. A
// transient outage must still enqueue and let the relay deliver on reconnect.
func (c *Container) indexingDisabled() bool {
	return c.Config == nil || strings.TrimSpace(c.Config.NATSUrl) == ""
}

// newOrchestrator constructs an Orchestrator with the container's shared index
// publisher injected. Campaign CREATES are persisted by the orchestrator (dispatchOne),
// not by BriefService, so an orchestrator without the publisher leaves every newly
// created campaign unsearchable until some later update republishes it. Same rationale
// as newBriefService: route EVERY construction through one helper so a path cannot
// silently keep the Noop.
func (c *Container) newOrchestrator(campaigns domain.CampaignRepository, jobs domain.JobRepository, dispatchers map[model.Provider]service.PlatformDispatcher, accountReports domain.AccountReportRepository, keywordReports domain.KeywordReportRepository, audienceReports domain.AudienceReportRepository) *service.Orchestrator {
	o := service.NewOrchestrator(campaigns, jobs, dispatchers)
	o.SetIndexer(c.indexPublisher)
	// The saved-report store behind the report-backed account monitor (Microsoft). A parameter
	// rather than a setter call at each site for the same one-helper reason: a construction
	// path that forgot it would serve that monitor as a permanent 503.
	o.SetAccountReportStore(accountReports)
	// The saved-report store behind the report-backed keyword read (Microsoft), a parameter for
	// the same reason.
	o.SetKeywordReportStore(keywordReports)
	// The age/gender KIND of the same store (KeywordReportRepo implements both), behind the
	// report-backed audience read (Microsoft), a parameter for the same reason.
	o.SetAudienceReportStore(audienceReports)
	// Injected here for the same reason as the publisher: BOTH construction paths
	// (the live fast path and the cold-start retry) route through this helper, so a
	// path cannot silently keep the no-op recorder and report no dispatch metrics.
	o.SetMetrics(c.Metrics)
	if c.indexingDisabled() {
		o.DisableIndexing()
	}
	return o
}

// rawPublisher exposes the index publisher's raw-publish capability for the relay. The publisher
// is always non-nil — a Noop stands in when indexing is disabled OR the broker was unreachable at
// boot — and Noop.PublishRaw reports FAILURE, so the relay leaves rows PENDING rather than
// retiring messages that were never sent. Retrying against a Noop is the correct outcome: the
// alternative silently drains the outbox into nothing.
func (c *Container) rawPublisher() indexer.RawPublisher {
	if rp, ok := c.indexPublisher.(indexer.RawPublisher); ok {
		return rp
	}
	return indexer.Noop{}
}

// newIndexPublisher builds the Query Service index publisher from config.
//
// A dial failure is logged, NOT fatal: the index is a read-side convenience served by another
// service, whereas campaign dispatch is this service's reason to exist. Refusing to boot over
// an unreachable broker would turn a degraded search experience into a total outage. An empty
// NATSUrl disables indexing outright and returns a Noop.
func newIndexPublisher(cfg *config.Config) (indexer.Publisher, error) {
	var opts []indexer.PublisherOption
	if cfg.IndexerRequestReply {
		opts = append(opts, indexer.WithRequestReply(cfg.IndexerRequestTimeout))
	} else {
		// The legacy subject waits for the indexer's OK too, and the indexer replies only after
		// its refresh, so the same wait applies (#776).
		opts = append(opts, indexer.WithAckTimeout(cfg.IndexerRequestTimeout))
	}
	p, err := indexer.NewNATSPublisher(cfg.NATSUrl, opts...)
	if err != nil {
		// FATAL, not a warning. The publisher is built with RetryOnFailedConnect, so an
		// ordinary broker outage does NOT land here — it returns a reconnecting publisher that
		// heals itself. Reaching this branch means the configuration can never work (a
		// malformed URL, an unparseable scheme), and no retry will fix it.
		//
		// Carrying on with a Noop would be the worst of both worlds: NATS_URL is non-empty, so
		// every write still enqueues an outbox row, into a table this process can never drain
		// and whose pending rows are deliberately never pruned. The service would look healthy
		// while accumulating undeliverable work forever. Failing fast surfaces a config error
		// as a config error — matching how invalid database settings are already treated.
		return nil, fmt.Errorf("nats configuration: %w", err)
	}
	if _, isNoop := p.(indexer.Noop); isNoop {
		slog.Info("query-service indexing disabled (no NATS URL configured)")
	} else if np, ok := p.(*indexer.NATSPublisher); ok && cfg.IndexerRequestReply {
		slog.Info("index relay delivers over indexer request/reply (lfx.indexer.index.*)", "request_timeout", np.RequestWait())
	} else if ok {
		slog.Info("index relay delivers over the legacy indexer subject (lfx.index.*)", "ack_timeout", np.RequestWait())
	}
	return p, nil
}

// nat64Prefixes returns the deployment's configured NAT64 prefixes, or nil when none are set
// (in which case the guards judge the well-known prefix alone, which is correct).
func nat64Prefixes(c *Container) []string {
	if c == nil || c.Config == nil {
		return nil
	}
	return c.Config.EventURLNAT64Prefixes
}

// newUploadBudget resolves and builds the per-pod upload memory budget (#179):
// UPLOAD_MEMORY_BUDGET_BYTES when set, else 40% of the cgroup memory limit, else 40% of the
// chart's default limit, and never below one worst-case upload. A malformed env value is fatal,
// so a typo stops the pod instead of silently falling back to a size nobody chose.
func newUploadBudget(getenv func(string) string, readLimit func() (int64, bool)) (*membudget.Budget, error) {
	res, err := membudget.Resolve(getenv, readLimit, constants.PodMemoryLimitBytes, constants.UploadWorstCaseBytes)
	if err != nil {
		return nil, fmt.Errorf("upload memory budget: %w", err)
	}
	attrs := []any{
		"budget_bytes", res.Bytes,
		"source", string(res.Source),
		"worst_case_upload_bytes", constants.UploadWorstCaseBytes,
	}
	if res.LimitBytes > 0 {
		attrs = append(attrs, "memory_limit_bytes", res.LimitBytes)
	}
	if res.RaisedToFloor {
		slog.Warn("upload memory budget raised to one worst-case upload; it exceeds the intended share of the memory limit", attrs...)
	} else {
		slog.Info("upload memory budget", attrs...)
	}
	// The reserve keeps one worst-case pixel charge always available to uploads that already
	// hold their wire charge, so wire admission can never starve the decode stage.
	return membudget.NewWithReserve(res.Bytes, constants.CreativeDecodePeakBytes), nil
}
