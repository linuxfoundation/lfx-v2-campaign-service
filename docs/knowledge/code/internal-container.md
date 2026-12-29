---
type: "Go Package"
title: "internal/container"
description: "Dependency injection: opens the PostgreSQL pool, runs migrations, and wires Readyz to the pool."
resource: "internal/container"
---

# internal/container

Package container provides dependency injection for the application.

When a database URL is configured it validates settings, runs migrations,
opens an instrumented `postgres.Pool`, and wires the services against it: the
connection service (with its repo and the AES-GCM credential encryptor), the
brief service and its async orchestrator (brief/campaign/job repos), the
audiences service (its audience repo — the campaign_audiences resource), and the
campaign/health service so `/readyz` reflects DB connectivity. The container also owns the
Prometheus registry (`Container.Metrics`), built BEFORE any wiring branch so `/metrics`
is served in no-database mode and during a cold start — a scrape target that only appears
once the database is up is exactly backwards, since the DB-outage window is when a pod's
metrics matter most. `setPool` is the single chokepoint that points the pool gauges at the
live pool, so the cold-start retry path cannot recover and silently report no pool stats.
`Close` shuts the MeterProvider down LAST, after every source that records into it has
stopped, and treats a flush failure as non-fatal so it cannot mask a real drain error. The per-provider
PlatformDispatcher adapters are registered via `registerDispatchers` (see
internal/dispatch), so campaign creation actually dispatches to the ad platforms;
a provider without an adapter yet is logged at startup (`logMissingDispatchers`) and
its jobs report "no dispatcher registered". Without a database URL the
health service still starts and the connection, brief, and audiences routes
return typed `503` responses rather than unmounted `404`s.

A database that is unreachable at boot does NOT crash the process. Config
errors that a retry cannot fix fail fast (the process exits): invalid database
settings, a bad credential-encryption key, a malformed `DATABASE_URL` (a
keyword DSN migrations can't consume — checked via `postgres.ValidateMigrationDSN`
before the retry path, so a deterministic config error never 503-loops forever),
AND a **permanent migration failure** — a dirty schema (`migrate.ErrDirty`, set when
a prior migration failed partway). A dirty schema can never clear by re-running
Migrate (it needs an operator to inspect and `force` the version), so
`postgres.IsPermanentMigrationErr` classifies it and BOTH the synchronous fast path
(returns an error → process exits) and the background retry loop (logs ERROR and
stops looping) refuse to 503-loop on it. But a *transient* failure (DB unreachable / migration deadline within
`startupDBTimeout`, 15s per attempt) makes `NewContainer` boot the services in
503 mode instead of returning an error: the health dependency is a `notReady`
placeholder (a non-nil always-false checker — NOT nil, since a nil dep is treated
as ready, so `/readyz` reports 503, distinct from the no-database mode which
reports ready), and the connection, brief, AND audiences services start with nil
repos (their routes stay mounted and return the typed 503). A background goroutine
then retries on `dbRetryInterval`, and once the pool opens it LATE-BINDS the live
pool/repos into ALL the mounted services — the connection service (`SetBackend`), the
brief service + orchestrator (via `bindBriefLiveBackends` — see below — guarded by an
RWMutex; handlers snapshot their collaborators via `ready()` so a swap can't race a
request),
the audiences service (`AudienceService.SetBackend`, same RWMutex/`ready()` pattern),
and health readiness (`SetReadinessDep`) — and runs the same stuck-job recovery +
starts the periodic sweeper the fast path does. Readiness is flipped LAST, so
`/readyz` never reports OK while brief/job routes still 503. So after a cold-start
retry succeeds, the connection, brief/job, AND audiences endpoints go live WITHOUT a
pod restart.

`bindConnectionLiveBackends` binds the connection service's repository and platform action log (#1211) on both startup
paths; without the log, every action that must be recorded answers 503.

The orchestrator is late-bound the same way and on BOTH paths: `SetOrchestrator` wires it into
the connection service on the fast path and again after a cold-start retry succeeds. Until it
runs, account discovery returns its own typed 503 ("account discovery service is unavailable"),
distinct from the storage-unavailable one — the connection service can have a live repo and no
dispatchers yet, and the two states are reported separately so an operator can tell which
dependency is still coming up.

`initDatabase` opens the pool FIRST (`NewPool` does a context-bounded `Ping`) and
runs `Migrate` only after a reachable ping. This is deliberate: golang-migrate's
`Up()` takes no context and blocks until the DB responds, so running it against a
DOWN database would hang past the 15s deadline — and because the caller retries,
each hung attempt would leak another migration goroutine and race concurrent
migrations. Gating `Migrate` behind a reachable ping means it only runs when the DB
is up, where it connects immediately.

A migration on a *reachable* DB can still run long (a large or lock-blocked
migration). For that case `Migrate` runs in a goroutine bounded by the startup
deadline: `initDatabase` returns on the deadline, but the migration goroutine may
still be running afterward. Two things keep this safe rather than a leak-and-race:
(1) a package-level `migrateMu` serializes migration runs, so a retry BLOCKS on the
mutex until the prior (deadline-abandoned) migration finishes instead of starting a
second concurrent one; and (2) a re-run only re-applies work when the schema is
CLEAN — a fully-applied migration is skipped (harmless). A re-run does NOT silently
retry a PARTIALLY-applied migration: golang-migrate marks the schema dirty
(`migrate.ErrDirty`) precisely because partial migration SQL is not assumed
idempotent, so a re-run against a dirty schema fails fast (see the permanent-failure
handling above — it needs an operator to `force` the version), rather than
re-executing partial SQL. So there is at most one migration in flight at a time,
never overlapping/racing — though a genuinely stuck (slow/lock-blocked) migration on
a CLEAN schema can still delay readiness (surfaced as `/readyz` 503 during the
cold-start window, which is the intended behavior, not a hang of the whole process).

This is what makes the Deployment's ~90s `startupProbe` budget real: the pod is
kept alive and `/readyz` stays 503 across a DB cold start, rather than the process
exiting at the first 15s attempt and crash-looping. `Close` cancels the retry
goroutine and waits for it before closing the pool.

**Close joins the init goroutine BEFORE it reads `indexRelay`.** That goroutine is what installs
a relay on the cold-start path, so reading the field first loses the race: a retry succeeding in
the gap starts a relay nothing stops, which then reads the outbox straight through `pool.Close`.
`indexRelay` is mutex-guarded like `pool` for the same reason — it is written from the init
goroutine and read by `Close`. Every timeout `Close` actually spends is a term of
`ContainerCloseTimeout` (`sweeperStopTimeout` + `relayStopTimeout` + `dispatchDrainTimeout` +
`service.CancelGracePeriod` + `indexer.DrainTimeout` + `cooldownStopTimeout` — all six, in the
order the constant declares them); the container test
asserts the full sum, so a timeout added to `Close` but not the budget fails a test rather
than shipping a shutdown that can overrun `DefaultShutdownTimeout` and get SIGKILLed
mid-drain.

**Cooldown stop, then pool close — in that order.** An UNCONFIRMED status toggle keeps its
campaign advisory lock past the request via `postgres.ReleaseCampaignLockAfterCooldown`, which
holds a checked-out connection for up to `unconfirmedLockCooldown` (30s). `pgxpool.Close`
blocks until every checked-out connection is returned — and so does a Reddit keyword-targeting
lock kept after an UNCONFIRMED write (`domain.KeywordTargetingUnconfirmedCooldown`, 15s), which
parks on the same machinery — so `Close` calls
`postgres.StopCooldownsForShutdown(cooldownStopTimeout)` first to make each pending release
happen immediately. That budget bounds the CONNECTION, not just the wait:
`StopCooldownsForShutdown` passes it down as the `pg_advisory_unlock` round-trip's own
deadline, so an unlock that cannot finish in time fails and its connection is DESTROYED rather
than left checked out. Without that hand-off the release would run on under its ordinary
`lockReleaseTimeout` (5s) while `Close` had already moved on, and `pool.Close` would absorb
the difference outside `ContainerCloseTimeout`.

## The event fetcher is built from config, not constructed inline

`Container.eventFetcher` exists solely so `EVENT_URL_NAT64_PREFIXES` reaches
`eventurl.WithNAT64Prefixes`. The well-known `64:ff9b::/96` is decoded unconditionally
inside `eventurl`; RFC 6052 §2.2 network-specific prefixes are the operator's own global
unicast space, undiscoverable in-process and indistinguishable from any other public
prefix, so config is the only place that fact can come from. On a cluster that uses one,
an unlisted prefix is a live SSRF hole — the translator, not this process, makes the IPv4
connection.

`WithNAT64Prefixes` panics on a malformed or non-RFC-6052 length, which is the wanted
behaviour at this call site specifically: composition runs at startup, so a prefix typed
wrong stops the pod instead of silently decoding at the wrong offset for its lifetime.

Both startup paths bind the brief service's pool-backed collaborators through ONE helper,
`bindBriefLiveBackends`, rather than as separate statements. `briefBackendSetter` carries
`SetCreativeAssetRepo` alongside `SetBackend` for the same reason. The interface forces the
method to EXIST; only the shared helper forces it to be CALLED — and deleting either
original call site compiled and left the whole suite green, while on a live pod every
creative-asset upload would answer `503` forever with the rest of the brief routes working.
That gap is undetectable from outside the process, because the handler's `503` is
deliberately identical to the no-database mode's, so the coupling is made structural instead
of remembered. A caller that bypasses the helper entirely is still not caught by a test.

`registerDispatchers` binds the same creative-asset repo and the shared asset budget onto every
dispatcher that holds asset bytes, the HubSpot dispatcher included (`hubspotConfig.heroAssetId`,
an email's hero or a newsletter's header image), under the same concrete-pointer guard: a nil
`*CreativeAssetRepo` leaves the dispatcher unbound rather than bound to a typed nil.
`bindCreativeAssetSharing` then re-points each at the container's one reserver. Pinned per
dispatcher in `container_test.go` (`TestRegisterDispatchers_Binds*CreativeAssets`) and
`signed_asset_wiring_test.go` (identity, not presence).

See [internal/container](../../../internal/container).

## A failed `NewContainer` must not leave a live NATS connection behind

`newIndexPublisher` runs before every wiring branch, and against a configured `NATS_URL` it
returns a LIVE `*NATSPublisher` with `MaxReconnects(-1)` behind it — a goroutine that dials
forever. Every failure after that point returns a NIL container, so the caller has no handle
to `Close`, and nothing else stops that goroutine. In a long-lived caller (a test binary is
where this shows up first) each failed construction leaks a connection and its background work.

`NewContainer` therefore names its results and closes the publisher in a `defer` keyed on the
error, rather than closing it at each `return`. The difference matters: this function grows a
new failure path roughly every time the container gains a dependency, and a per-return close is
a rule the next one has to remember. A deferred one is the default.

## The audience explorer is wired only when its dependencies exist (LFXV2-2770)

The explorer needs the same encrypted-connection store the dispatch adapters do, plus the
SSRF-guarded event-page fetcher and, optionally, the LLM client. The container builds it after
those and hands it to the handler through `SetExplorer`, so a deployment missing the connection
store leaves the handler's explorer unset — and `ExplorerIsSet` is what turns that into the
contract's typed `503` and an honest `capabilities` answer, instead of a nil dereference on the
first request. The model client stays optional on purpose: it recovers a brand token and nothing
an operator acts on depends on it.

`bindXStatsJobLedger` (both wiring paths) binds a `postgres.XStatsJobLedger` on the pool into
the X dispatcher (`SetXStatsJobLedger`), so the X audience read's outstanding-job budget is
shared by every replica; until it runs the dispatcher refuses every audience read that would
create stats jobs (fail closed). It opens nothing of its own and needs no `Close` (it replaced the
per-account stats-job lease, whose dedicated session `Close` used to close under a
`statsLeaseCloseTimeout` slice of the shutdown budget). See [internal/infrastructure/postgres](internal-infrastructure-postgres.md).

`bindKeywordTargetingWriteLock` (both wiring paths, next to `bindXStatsJobLedger`) binds a
`postgres.KeywordTargetingWriteLock` on the pool into the Reddit dispatcher
(`SetKeywordTargetingWriteLock`), so its whole-targeting keyword writes serialize per ad group
across replicas. It opens nothing of its own and needs no `Close`: each held lock rides a pooled
connection the write releases.

`bindRedditReportLedger` (both wiring paths, next to `bindKeywordTargetingWriteLock`) binds a
`postgres.RedditReportLedger` on the pool into the Reddit dispatcher (`SetRedditReportLedger`),
so every Reddit report attempt on any replica spends from one account-wide 45-a-minute budget
(#380). Until it runs — the degraded no-database start included — the dispatcher's budget refuses
every report (fail closed). It opens nothing of its own and needs no `Close`.
