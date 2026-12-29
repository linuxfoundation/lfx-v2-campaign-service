---
type: "Go Package"
title: "internal/infrastructure/postgres"
description: "PostgreSQL pool (otelpgx), migrations, repositories, and Ready() for readiness probes."
resource: "internal/infrastructure/postgres"
---

# internal/infrastructure/postgres

Package postgres provides the shared `pgxpool` connection pool (instrumented
with `otelpgx`), migration runner, and repository implementations.

`Pool.Ready` pings the database and is used by `/readyz` via the service
`ReadinessChecker` interface. Pool open fails fast on ping failure so
unreachable databases do not wedge startup.

## Migrations

SQL migrations live under `migrations/` and are embedded (`//go:embed *.sql`)
so golang-migrate's iofs source can run them from the compiled binary. Each
version is a paired `NNNNNN_name.up.sql` / `.down.sql`; applied versions are
never re-run, so a schema change is always a NEW version, never an edit to an
applied file.

**Picking a version number when several PRs are open at once.** golang-migrate
records the HIGHEST version it has applied and afterwards only applies versions
above it, so a lower-numbered file that lands later is skipped SILENTLY — no
error, permanently unapplied. Two hazards follow, and neither is caught by CI on
either PR:

- A *gap*: numbering above versions that are still unmerged in sibling branches.
  Deploy this PR first and those lower versions never run.
- A *collision*: two branches independently claiming the same number.
  `TestMigrations_UniqueNumbering` globs only its OWN branch's embedded FS, so it
  is green on both PRs and only fails on whichever merges second.

So choose a number by checking `main` AND every open PR branch, not just `main`:

```sh
for b in $(gh pr list --json headRefName -q '.[].headRefName'); do
  echo "== $b"; git ls-tree "origin/$b" \
    internal/infrastructure/postgres/migrations/ --name-only | grep '\.up\.sql'
done
```

Take the next consecutive versions above everything already claimed, and prefer
leaving headroom over reusing a number a sibling branch might renumber into.

- `000001` — connection tables.
- `000002` — brief, campaign, and async-job tables. Indexes: `campaign_jobs`
  on `brief_id`; `campaigns` on `project_id`. `(brief_id, platform, variant)` /
  `(project_id, event_slug)` uniqueness covers those leftmost columns.
- `000003` — brief `project_id` UUID→TEXT and partial-unique
  `(project_id, event_slug)` excluding archived rows (widened to
  `(project_id, event_slug, delivery_type, stage)` by 000030).
- `000004` — partial index `idx_campaign_jobs_recovery` on
  `campaign_jobs (updated_at) WHERE status IN ('queued','running')`, supporting
  the periodic stuck-job recovery sweep (`JobRepo.FailStuckJobs`) so it does not
  full-scan campaign_jobs as terminal job history grows.
- `000005` — `campaign_audiences` table (email channel, epic LFXV2-2770): a built
  audience subordinate to a brief (`brief_id` REFERENCES `campaign_briefs(id)`),
  storing a POINTER + provenance (`platform_master_list_id`, `suppression_list_ids`,
  `inclusion_summary`, `status` building/built/failed, `version`) to the audience
  that physically lives in the platform (a HubSpot master list) — NOT its contents.
  Indexed on `brief_id` and `project_id` (a brief may have many audiences, so there
  is no natural uniqueness, hence both get their own index). `AudienceRepo`
  (create/get/list/update, project-scoped, optimistic-concurrency update via
  `ErrPreconditionFailed`) implements `domain.AudienceRepository`.
- `000006` — CHECK constraint `campaign_audiences_platform_valid`
  (`platform IN ('hubspot')`) enforcing the platform enum at the datastore, mirroring
  the `status` CHECK on 000005 — the DSL `Enum("hubspot")` guards it only at request
  time, so a direct/worker write could otherwise persist an unsupported platform. Plus
  the CHECK constraint `campaign_audiences_built_needs_master_list`
  (`status <> 'built' OR (platform_master_list_id IS NOT NULL AND platform_master_list_id ~ '[^[:space:]]')`)
  enforcing the built-audience invariant at the datastore: `built` means the platform
  master list exists, so a built row must carry a genuinely non-blank pointer. The
  service layer already 400s this on create/update, but the constraint also stops the
  platform build worker and direct writes from persisting an inconsistent "built" row.
  The `~ '[^[:space:]]'` test requires at least one non-whitespace character — it rejects
  `''` AND tab/newline-only ids, matching the app's `strings.TrimSpace` (a plain
  `btrim(...) <> ''` would only strip ordinary spaces, letting a tab/newline id through).
- `000007` — composite tenant foreign key on `campaign_audiences`: replaces the
  `brief_id`-only FK with `(brief_id, project_id) REFERENCES campaign_briefs (id,
  project_id)` (and adds the `UNIQUE (id, project_id)` on `campaign_briefs` a composite
  FK requires). The old FK validated only the brief id, so a worker/backfill/direct
  write could persist an audience whose copied `project_id` differed from its brief's —
  and `GetAudience`, which trusts the stored `project_id` for tenant scoping, could then
  expose it under the wrong tenant. The API create path already guards this (`INSERT …
  WHERE EXISTS` an active brief scoped by project+brief); the FK makes the datastore the
  source of truth for all writers.
- `000013` / `000014` — campaign SOFT DELETE. `000002`'s full
  `UNIQUE (brief_id, platform)` made a campaign row occupy its brief's slot for that
  platform PERMANENTLY, so a campaign created with the wrong budget (or one whose
  upstream create failed ambiguously) blocked that pair forever with no recovery.
  `000013` creates the partial unique index `uq_campaigns_brief_platform_live`
  (`(brief_id, platform) WHERE status <> 'deleted'`) and `000014` drops the old
  constraint — mirroring what `000003` did for briefs on archive. Deleting a campaign
  now frees the slot for a re-dispatch while two LIVE campaigns for the pair are still
  rejected.

  The split into two versions is required, not stylistic: `000013` uses
  `CREATE INDEX CONCURRENTLY` (migrations run during a ROLLING startup, so a blocking
  build could stall an in-flight dispatch claim), which cannot share a file with other
  statements — a multi-statement migration is batched, reintroducing the implicit
  transaction CONCURRENTLY forbids. Splitting also gives the required ORDERING for
  free: golang-migrate applies versions ascending, so the replacement index always
  exists before the constraint it replaces is dropped. Dropping first would open a
  window with NO uniqueness, during which two concurrent claims could both win and
  double-create a paid campaign upstream. `000014` is a guarded `DO` block that
  REFUSES to drop the constraint unless the new index is present, `indisvalid`, and
  matches its required DEFINITION, because a failed CONCURRENTLY build does not roll
  back — it leaves an INVALID index that `IF NOT EXISTS` would silently skip rebuilding.
  Failing the migration loudly (leaving the old constraint protecting the table) is the
  correct outcome.

  The guard checks the definition, not just the name, and that distinction is
  load-bearing. Because `000013` builds with `IF NOT EXISTS`, ANY pre-existing index
  carrying the name `uq_campaigns_brief_platform_live` makes `000013` a silent no-op —
  and a name-only guard then accepts it and drops the sole real uniqueness constraint,
  leaving the pair with none: every claim wins and concurrent retries double-create paid
  campaigns, silently. So the guard proves `indrelid = public.campaigns`, `indisunique`,
  `indnkeyatts = 3` with key columns exactly `(brief_id, platform, variant)`
  in order (widened by `000022`; `000023` verifies it and `000024` drops the
  two-column form), and a
  partial predicate deparsing to `(status <> 'deleted'::text)`. Verified on PostgreSQL
  16.10: a non-unique index of the right name PASSED the old name-only guard and FAILS
  this one, as do a superset key list, a reversed column order, a non-partial index, a
  wrong predicate, an index on another table, and an INVALID index; an equivalent
  predicate spelled `!=` or with an explicit `::text` cast still passes, since the
  comparison uses the text Postgres itself deparses. Pinned by
  `TestMigration000014_GuardChecksIndexDefinition`.

  **The two versions cannot be staged apart, and the rollout strategy carries the
  ordering instead.** Deferring `000014`'s drop to a later release (the usual
  expand/contract remedy for a backward-incompatible change) does not work here: the old
  full constraint still covers soft-deleted rows, so a re-dispatch after a delete hits
  `ON CONFLICT ... DO NOTHING` and is SILENTLY swallowed — `RowsAffected` is 0, which
  `ClaimCampaignDispatch` reads back as "already claimed". Verified on PostgreSQL 16.10:
  with the drop deferred the re-dispatch INSERT returns `INSERT 0 0`; after the drop the
  same statement succeeds while a second LIVE claim is still rejected. So staging the drop
  would ship a delete endpoint whose entire purpose — freeing the slot — does not work, and
  fails silently rather than loudly.

  The genuine hazard staging was meant to address is real, though: the PREVIOUS release's
  bare `ON CONFLICT (brief_id, platform, variant)` matches no index once the constraint is gone and
  errors on every dispatch claim (verified: works while the constraint exists, fails with
  "there is no unique or exclusion constraint matching the ON CONFLICT specification" after
  the drop). Since migrations run at pod boot against a shared database, Kubernetes' default
  `RollingUpdate` — which surges the new pod BEFORE terminating the old one — would put the
  migrated schema under the old code. The chart therefore pins `strategy.type: Recreate`, so
  the old pod is gone before the new one migrates. Pinned by
  `TestDeploymentUsesRecreateStrategy`. `Recreate` carries that guarantee at ANY replica count —
  the controller scales the old ReplicaSet to zero and waits for termination before scaling up
  the new one — so this does not rest on a single replica, and deployments do set more
  (production sets three). What the surge costs at three replicas is stated in
  [Deployment](../kubernetes/deployment.md): the rollout is a full restart, and the
  `podDisruptionBudget` does not soften it.

  **Consequence for every `ON CONFLICT (brief_id, platform)`**: PostgreSQL infers the
  arbiter index by matching the conflict target AND its predicate, so once the full
  constraint is gone a BARE conflict target matches no index and fails at runtime with
  "there is no unique or exclusion constraint matching the ON CONFLICT specification".
  `ClaimCampaignDispatch` and `UpsertCampaign` therefore both carry
  `WHERE status <> 'deleted'`, pinned by
  `TestCampaignRepo_OnConflictCarriesLivePredicate`. Every campaigns read
  (`GetCampaign`, `GetCampaignByPlatform`, `ReplaceCampaign`) also filters deleted
  rows — load-bearing for `GetCampaignByPlatform`, which the orchestrator uses to
  decide whether a pair was already dispatched.

  `variant` (added by `000021`) names WHICH of a platform's campaign types a row is:
  Google's UI offers Search and Demand Gen together and Performance Max is coming, so
  one brief legitimately holds several `google-ads` campaigns. Every other provider
  writes `'default'`, and every pre-`000021` row was backfilled to it, so the invariant
  is unchanged for them — one live campaign per pair, now spelled with a third column.

  `slot_version` (added by `000036`, indexed by `000037`) counts DELIBERATE campaigns on one
  `(brief_id, platform, variant)` slot, so a second create the caller asked for
  (`new_version`) is no longer indistinguishable from a retry of the first. It is a NEW
  column, not `version`: `version` has been the optimistic-concurrency counter since `000002`
  and every upsert/replace bumps it. Claim, upsert and adopt all name the four-column
  `uq_campaigns_brief_platform_variant_slot_version_live` as their `ON CONFLICT` arbiter;
  `GetCampaignByPlatform` returns the slot's LATEST live row (`ORDER BY slot_version DESC
  LIMIT 1`), and the claim reads back its own slot version. Since `000051` dropped `000022`'s
  three-column `uq_campaigns_brief_platform_variant_live` (the contract step, LFXV2-2023), the
  four-column index is the ONLY unique index on the slot: a claim for the next slot version
  simply inserts beside the earlier ones, and a retry of an existing slot version conflicts on
  the arbiter and is swallowed (`DO NOTHING`). `domain.ErrSlotVersionUnavailable`, the
  orchestrator's "not available yet" branch and every legacy-index `23505` classification (the
  claim's lost-race/refusal, the adopt's `ErrConflict`, the upsert's INSERT-arm lost claim) went
  with it — that `23505` can no longer happen. `AdoptCampaign` still classifies `23505` by index
  name, so only a provider binding index means `ErrPlatformCampaignAlreadyBound`. The four-column
  index is a hard `requiredIndexes` entry and the three-column one is no longer listed at all (the
  lock release had already made it `optional`; with nothing optional left, the `optional` flag and
  `RequiredIndexIsOptional` were removed). Pinned live by `TestMigrateRefusesADroppedDispatchIndex`
  (scratch database: after `Migrate` the legacy index is absent and a re-run boots; drop the
  slot-version index and `Migrate` is `ErrMissingRequiredIndex` naming only it, with its rebuild
  statement).
  Rolling the image back past `000051` still boots, provided the image rolled back to embeds
  migrations through `000050` — the release immediately before this one, which already carries
  #260's lock and the newer-schema tolerance below. An older image (#260's own release embeds
  only through `000046`) is two or more versions behind schema `51` and refuses to boot, so it is
  not a valid rollback target. The image before this release records no version above `000050`, and `golang-migrate` v4.19.1's `Up()` refuses a recorded version its source does
  not contain ("no migration found for version N") before any index check runs. So `Migrate` first
  reads the recorded version (`schemaIsNewerThanImage`, from #260): when it is CLEAN and exactly
  one above the highest embedded version (read from the migration source, exported as `LatestMigrationVersion`,
  never hard-coded) it skips `Up()`, leaves the recorded version untouched, logs a warning, and
  runs `checkNoInvalidIndexes` as usual — so an invalid index, an impostor, or a missing REQUIRED
  index on the newer schema still refuses boot. A DIRTY newer version, and every other state,
  takes `Up()` exactly as before (a dirty one is still `migrate.ErrDirty`). The assumption is
  expand/contract, one release apart (`migrations/README.md`): a release's schema stays compatible
  with the previous release's binary. Nothing in the chain marks a version as compatible, so the
  tolerance is bounded to that one hop (PR #260 review): a clean version two or more ahead takes
  `Up()` and its loud "no migration found" refusal. Within the hop it trusts that discipline, and
  the required-index check is the part of it that is verified. This release keeps the tolerance too, as the rollback
  target for whatever ships after it. Pinned live by
  `TestMigrateStartsOnACleanSchemaNewerThanThisImage` (version set to latest+1 clean → boot
  succeeds and the version is unchanged; dirty → `ErrDirty`; latest+2 clean → refused; an invalid
  index → `ErrInvalidIndex`; slot-version index dropped → `ErrMissingRequiredIndex`).

  **Per-slot advisory lock, staged one release BEFORE the index drop.** With the three-column
  index gone, nothing in the schema says "an adopt binds only an EMPTY slot": adopt always
  writes `slot_version` 1, so its `ON CONFLICT` arm cannot see a live version 2, and an adopt
  racing a `new_version` claim would conflict on no index. So `ClaimCampaignDispatch` (now a
  short transaction), `UpsertCampaign` and `AdoptCampaign` each take
  `pg_advisory_xact_lock(<'slot' namespace>, hashtext(brief_id::uuid::text|platform|variant))`
  before writing, and `AdoptCampaign` then checks for ANY live row on the slot
  (`slotLiveRowExistsQuery`) and returns `ErrConflict` if one exists. The lock is held to
  COMMIT and READ COMMITTED takes a fresh snapshot per statement, so the adopt's check sees
  everything an earlier holder wrote. Adopt takes the slot lock BEFORE its brief `FOR UPDATE`:
  the claim's INSERT takes `FOR KEY SHARE` on the brief through the FK, and the reverse order
  deadlocks (Postgres aborts one with `40P01` — observed live when the adopt took the slot lock
  AFTER its brief `FOR UPDATE`; with no adopt lock at all there is no wait edge and no cycle,
  only the unserialized race the lock exists to close).
  The adopt's check covers an adopt that comes second. For an adopt that comes FIRST, between a
  create's slot read and its claim of a higher version, `ClaimNewCampaignVersion` takes a
  `domain.SlotSeen` (the live ids the slot read returned, `live_ids` in
  `getCampaignByPlatformWithMaxSlotVersionQuery`) and, under the lock, looks for a live row at
  any other version outside that set (`slotUnseenLiveQuery`); one refuses the claim with
  `domain.ErrSlotChangedSinceRead` and is handed back (#740).
  The two-int lock form keeps these keys out of the bigint space `hashCampaignID`'s session
  locks use; a hash collision between two slots only serializes them. Nothing does platform I/O
  under the lock.

  **The lock orders writers; it does not decide whose row the upsert may finalize.** A pending
  claim can be cleared (an operator acting on `StuckDispatchClaims`, via `ClearDispatchClaim` or
  by hand) while the provider call is in flight, and an adopt — or a later job's
  claim — can then take the slot. The stale dispatch's upsert used to `DO UPDATE` that row with
  its own upstream id, untracking the adopted campaign. `upsertCampaignQuery`'s conflict arm now
  carries `WHERE campaigns.job_id = EXCLUDED.job_id`: the claim INSERT stamps the dispatching
  job's id, an adopted row has `job_id` NULL, and another job's claim has that job's id, so the
  stored `job_id` is what identifies the claimant (state predicates such as `status = 'pending'`
  would also match another job's claim, and would refuse the owner's legitimate re-upsert of its
  own finalized row). Strict `=`, so a write with no job id never updates an existing row. Zero
  rows back is `domain.ErrDispatchClaimLost` (error text names the upstream id, slot version and
  job); nothing is written. Pinned by `TestLiveStaleDispatchUpsertNeverOverwritesAnAdoption` and
  `TestLiveStaleDispatchUpsertNeverFinalizesAnotherJobsClaim`.

  The conflict arm's guard is the statement-level backstop for the same slot version. The rule
  itself is an ownership check `UpsertCampaign` runs under the slot lock before writing
  (`slotOwnershipQuery`): pass when this job's own claim is the live row at its slot version
  (other live versions are expected — a `new_version` claim of slot N is made only while slot
  N-1 is live and complete); otherwise pass only when the slot has NO live row at any version
  (the INSERT arm into an empty slot); anything else is `ErrDispatchClaimLost`. It restates
  000022's one-live-row-per-slot rule for the INSERT arm, and since `000051` it is the ONLY thing
  enforcing it: without it the advisory lock would only ORDER a stale slot-2 INSERT after an
  adopted slot 1, not refuse it. Pinned by `TestLiveStaleSlot2UpsertAfterAnAdoptionIsALostClaim`
  and `TestLiveStaleSlot2UpsertIsALostClaimWithoutTheLegacyIndex`, which also checks a
  new-version slot 2 beside a live slot 1 still finalizes.

  The same job id keys the RELEASE. `DeleteDispatchClaim(..., slotVersion, jobID)` deletes only a
  `pending` row whose `job_id` is that job's, so the orchestrator's pre-create release and the
  claim's read-back rollback are no-ops once the claim was cleared and a successor job holds the
  slot (released by coordinates alone, they deleted the successor's in-flight claim and let a
  third job pay for a duplicate). An empty job id is refused. The operator's job-less clear is a
  separate method, `ClearDispatchClaim` (concrete repo only; no service path calls it). Pinned by
  `TestLiveStaleClaimReleaseNeverDeletesASuccessorsClaim`.

  Two methods serve the Display resume's retry (#898). `ReclaimRetainedPartial` moves a retained
  partial's `job_id` to a retry's job, under the slot lock and `FOR UPDATE OF c`, only while the
  row is still `pending`, holds the same upstream id and claimant, and that job is finished
  (`campaign_jobs` LEFT JOINed as `abandon-campaign` reads it); it stamps the retry's actor as
  `updated_by` and changes nothing else on the row.
  `ReserveDispatchCampaign` writes an upstream id on a job's own `pending` claim before the
  dispatch writes to a campaign it found, under adoption's rule: the slot lock, then
  `refuseLegacyBinding`, then the per-provider binding index, whose violation is
  `ErrPlatformCampaignAlreadyBound`. A claim that is gone or holds another id is
  `ErrDispatchClaimNotReservable`; reserving the held id again is a no-op. It stamps
  `platform_bound_at` when the row gains the id and leaves `version` and the index alone. Pinned by
  `TestLiveReclaimRetainedPartial` and `TestLiveReserveDispatchCampaign`.

  The comments inside migrations `000036` and `000037` still say the old index is dropped "a
  release later" and describe the expand-phase `ErrSlotVersionUnavailable` refusal. Both are
  superseded by the staging below; the files are applied (shipped in v1.0.17) and the migrations
  README forbids editing an applied migration, so they are left as written and `000051`'s header
  and this concept are the authority.

  Staging (expand → lock → contract, each one release apart): `000036`/`000037` (#247) added the
  four-column index beside the old one; the per-slot lock and the upsert's ownership check (#260)
  shipped next, with the legacy index made `optional` at boot; `000051` drops it **one release
  after that lock is deployed** and must not merge before then. That ordering is what makes an
  image-only rollback safe: reverting the image does not revert the schema (see the deployment
  concept), and the binary before the lock release takes no slot lock — had the drop shipped
  alongside the lock, a rollback would have left that lock-free binary's adopt preflight free to
  race a slot-2 claim and bind slot 1 beside it. With the drop a release later, every binary that
  can run against the contracted schema, including the one a rollback returns to, already takes
  the lock and boots without the index. `000051`'s down re-creates the index with `000022`'s name,
  keys and predicate (no `IF NOT EXISTS`, for `000024`'s down reason) and FAILS, correctly, once a
  slot holds two live campaigns — which campaign stays live is a data decision. An adopt that
  commits FIRST on a slot whose only campaign was just deleted, followed by a `new_version` claim
  computed from the pre-delete read, no longer leaves the adopted version 1 beside version 2: the
  claim's `SlotSeen` does not hold the adopted row, so it is refused with
  `domain.ErrSlotChangedSinceRead` (#740, pinned by
  `TestLiveNewVersionClaimWithSeenRefusesAnAdoptAfterTheSeenCampaignWasDeleted`). Pinned live by
  `TestLiveNewVersionCreatesSlotVersion2` (slot 2 beside slot 1; the latest is what
  `GetCampaignByPlatform` returns), `TestLiveConcurrentSlot1ClaimsHaveOneWinnerAndNoError`,
  `TestLiveConcurrentNewVersionClaims` (a same-version race has one winner and no error; slots
  3–8 claimed at once each land exactly once), `TestLiveConcurrentClaimAndAdoptLeaveOneLiveRow`,
  `TestLiveAdoptRefusesASlotWhoseOnlyLiveCampaignIsALaterVersion` (now binding on the adopt's
  occupancy check alone) and `TestLiveClaimAndAdoptWaitForTheSlotLock` (deterministic: with the
  adopt's lock removed the adopt inserts slot 1 while the lock is held and the test fails).

  `max_cpc_bid` (added by `000039`, `NUMERIC(18,6)`, nullable, `CHECK > 0`) records the manual
  max CPC bid most recently set through `update-campaign-bid` — a confirmed REQUEST, like
  `budget_amount`, never an observation. It is in `campaignCols`/`scanCampaign` (cast
  `::float8`) and in `replaceCampaignQuery`'s SET list (every other caller writes back the value
  it loaded). Since LFXV2-2665 the dispatch upsert writes the create's starting manual bid, but
  FILLS ONLY WHILE EMPTY (`COALESCE(campaigns.max_cpc_bid, EXCLUDED.max_cpc_bid)`), so a bid the
  lever set is never overwritten and a NULL never erases one.

  `bidding_strategy` (added by `000050`, `TEXT`, nullable, `CHECK IN ('automatic','manual')`)
  records the create path's bidding choice (LFXV2-2665); NULL means not recorded (legacy or
  adopted). Same treatment: in `campaignCols`/`scanCampaign`, round-tripped by
  `replaceCampaignQuery`, and filled-only-while-empty by the upsert. Pinned by
  `TestUpsertCampaignFillsBiddingOnlyWhileEmpty` and live by
  `TestLiveCampaignBiddingStrategyRoundTrips`. It was first numbered `000047`; main claimed
  `000047`–`000049` while the PR was open, so it moved to `000050`, above them all.

  **Authoring rule — expand/contract, one release apart.** The general form of the
  constraint `000013`/`000014` had to break: *a migration that removes or narrows something
  the N-1 release's SQL depends on ships one release AFTER the code change that stopped
  depending on it.* Add the new shape (index, column, constraint) and move every read and
  write onto it in release N; drop or narrow the old shape in release N+1, once no running
  binary reads it. golang-migrate is linearly versioned and applied ascending, so this is
  enforced at AUTHORING time — there is one migration stream and the version number IS the
  ordering. "Stopped depending" means completely: the N-1 binary must not rely on the old
  shape for ANY row it can still touch, INCLUDING soft-deleted rows. `000013`/`000014` is
  the case that could not be split for exactly that reason — the old full constraint still
  governed soft-deleted rows the delete path had to free, so deferring the drop shipped a
  delete endpoint that silently did nothing. When a change genuinely cannot be staged apart,
  a rollout strategy carries the ordering instead (here `Recreate`) — but only while
  migrations run AT BOOT, because `Recreate` removes the old pod before the new one boots and
  migrates. Once migrations move to a PreSync Job (linuxfoundation/lfx-self-serve#1543),
  which runs BEFORE the Deployment sync while the N-1 ReplicaSet is still serving, `Recreate`
  no longer covers an unstageable migration — that would need explicit old-pod shutdown
  (scale the old Deployment to zero) or a maintenance window. That is the exception that
  shows why the default is expand/contract, and the coupling the PreSync-Job work removes
  the need for.

- `000015` — `created_by` / `updated_by` JSONB on `campaign_briefs` (see *Actor
  attribution* below).

- `000016` — the same two columns on `campaigns`. Deliberately a separate version, not
  a second `ALTER` inside `000015`: the write paths differ in KIND, not just in table
  (see *Async attribution on campaigns* below), and that difference is a signature change
  across the dispatch path. Ordering matters — `000016` must reach `main` AFTER `000015`,
  because golang-migrate tracks a single version integer and would step straight past a
  lower version that appeared later.

- `000018` — the AUDIENCE BUILD LEASE: partial unique index
  `uq_campaign_audiences_brief_platform_building` on `(brief_id, platform)
  WHERE status = 'building'`. `BuildAudience` creates real HubSpot lists before it can
  possibly know a sibling build is doing the same, and the two cannot collide by list
  NAME because the plan's `BuildRef` is the audience row's own id — chosen precisely so
  a later build does not adopt an earlier one's lists. So two concurrent builds for one
  brief produced two complete, indistinguishable sets of lists in the portal, and
  nothing downstream noticed. The index makes the second insert fail with SQLSTATE
  23505, which `audience_repo.go` maps to `domain.ErrAudienceBuildInFlight` — matching
  the index BY NAME (`isUniqueViolationOn`, not the SQLSTATE-only `isUniqueViolation`),
  so the next unique index added to `campaign_audiences` does not inherit a sentinel
  that means "a build is already running".

  The predicate covers `'building'` ONLY, and deliberately not the `status <> 'deleted'`
  shape `000013` uses for campaigns. A brief has exactly one LIVE campaign per platform,
  but `000005` records that it may have MANY audiences over time, and constraining
  `'built'` rows would make the first successful build permanent and every rebuild a
  409. The lease is about concurrency, not history.

  A build that DIES holding the lease keeps blocking rebuilds, and that is the intended
  outcome rather than a gap: its HubSpot lists exist, so the old "just build again"
  answer is what duplicated them. `PATCH update-audience` moving the row to `failed`
  frees the slot, and is the escape hatch an operator uses AFTER reconciling the portal.
  Automatic stale-lease takeover is deliberately absent — taking over a row that may own
  real lists re-creates exactly the duplication the lease closes.

  Single statement per file for the same reason `000013` is: `CREATE INDEX
  CONCURRENTLY` cannot run inside a transaction, and the pgx/v5 golang-migrate driver
  only avoids one because it issues a bare `ExecContext`; a second statement would be
  batched and reintroduce it. Unlike `000013` there is no constraint to drop, so no
  guarded `DO` block follows — but the INVALID-index hazard is the same, and
  `TestAudienceBuildLeaseIndexIsValid` in `dbtest` asserts `indisvalid`/`indisready`
  rather than mere existence, because a failed concurrent build leaves the NAME in place
  and `IF NOT EXISTS` would then skip the rebuild while reporting success.

- `000019` — `updated_by` JSONB on `campaign_audiences`. Only the one column: that table
  has carried `created_by` since `000005`, and `000015` recorded the missing half as a
  known gap. This version moved twice before landing, and the moves are the lesson.
  Migrations are numbered against a snapshot of `main` that a concurrent branch can
  invalidate, and golang-migrate records only the HIGHEST applied version — a lower number
  arriving later is skipped silently and permanently, so a collision surfaces not as an
  error but as a missing column. It was `000017` until #93 merged and took that number,
  then `000018` until #106 (the lease above) was found to hold it. It moved rather than
  #106's on the REFERENCE COUNT: #106's number is named in `pool.go`'s version-forcing
  recovery path and in three of its tests (`migration 000018: force 17`), whereas this one
  was named in a single test and two documentation lines. **Renumber the branch with the
  fewest references to the number, not the branch you happen to be in** — a migration
  version leaks into prose and recovery code, and the leak, not the file name, is the cost.
  See *Migration numbering* below.
- `000026` — partial index `idx_campaign_jobs_retention` on
  `campaign_jobs (updated_at) WHERE status IN ('succeeded','partial','failed')`,
  supporting the terminal-job retention prune (`JobRepo.PruneTerminalJobs`,
  LFXV2-3222). It is the COMPLEMENT of `000004`'s `idx_campaign_jobs_recovery`, and
  that is the whole reason it is needed: `000004` is partial over the two
  NON-terminal statuses, so it cannot serve a predicate that selects terminal rows,
  and without a matching index the prune full-scans on every replica the very
  history it exists to bound. Keyed on `updated_at` because retention is measured
  from when a job REACHED its terminal state, not from when it was created.
  Restricting it to terminal rows also keeps it off the hot path: an in-flight
  queued/running job's insert-and-update cycle never touches this index.
- `000028` — `creative_assets` table (creative-asset storage, LFXV2-3295): an uploaded
  image subordinate to a brief via a COMPOSITE `(brief_id, project_id)` FK referencing
  `campaign_briefs (id, project_id)` — the same tenant-integrity shape `000007` retrofitted
  onto `campaign_audiences`, and for the same reason: the row copies `project_id` and the read
  path trusts that copy, so a `brief_id`-only FK would let a non-API writer persist an asset
  whose `project_id` names a different project than its brief. It also carries `project_id`
  for tenant scoping, a `mime_type` CHECK constrained to `image/png`/`image/jpeg`, `byte_size`
  (bounded above at 30 MiB by `000029`, see below),
  a `checksum` (lowercase-hex SHA-256 of the bytes), the `bytes` themselves as `BYTEA`, and
  `created_by` JSONB. `000047` later added nullable `width`/`height` to this same table (see
  below). `UNIQUE (brief_id, checksum)` is the content-addressed dedupe key. The
  table is INSERT-ONLY: no `updated_at`, no `version` — an asset is created once and read back,
  never edited, so there is no optimistic-concurrency handle. The bytes are stored plaintext,
  NOT encrypted: an ad image is not a secret, unlike the credential blobs. It stores the SOURCE
  BYTES rather than a platform handle because an ad platform's image handle is per-ad-account
  and only resolvable at dispatch, so the bytes must survive the gap between upload and campaign
  create. **It is numbered 000028, not 000027**: 000027 was claimed by PR #164
  (`000027_campaigns_ran_on_system_account`, LFXV2-3050) while that PR was still open, so this
  branch took the next free version and recorded the transitional gap in `allowedVersionGaps`
  as a merge-order obligation. #164 has since merged, 000027 is in the tree, and the entry is
  gone — `allowedVersionGaps` is back to its empty resting state and the obligation is
  discharged. See *Migration numbering* above.

- `000027` — `ran_on_system_account` BOOLEAN on `campaigns`, nullable and with NO
  default (LFXV2-3050). It records WHICH AD ACCOUNT served the campaign: the
  project's own connection, or the LF-owned system account dispatch falls back to
  when the project has none. `NULL` means provenance was not recorded, which is a
  statement about knowledge rather than about the row's age. See *System-account
  provenance* below for why the column is three-state and never recomputed.

- `000047` — `width`/`height` INTEGER on `creative_assets`, both NULLABLE with NO default
  (LFXV2-2665). They persist the pixel dimensions the upload handler ALREADY computes via
  `image.DecodeConfig` — for the decompression-bomb gate and the decode budget — and then
  discarded, so that the per-platform slot classifier can ask an image's shape without
  detoasting and re-decoding a blob of up to 30 MiB. Nullable is what makes this an EXPAND
  step: an N-1 binary's `createCreativeAssetQuery` names neither column, and `NOT NULL` with
  no correct default would make that insert fail. So `NULL` MEANS "stored before the service
  recorded dimensions" and readers must treat it as UNKNOWN, not as zero — a classifier that
  coerced `NULL` to `0` would report every pre-existing asset as failing every slot's minimum.
  `CHECK ((width IS NULL AND height IS NULL) OR (width IS NOT NULL AND height IS NOT NULL AND
  width > 0 AND height > 0))` enforces the pair at the table, the way `byte_size`'s equality
  CHECK does. **The second arm's `IS NOT NULL`s are load-bearing, not redundant with `> 0`.** A
  CHECK admits anything that is not false, and an unknown operand poisons the comparison: for
  `(1200, NULL)` the arm `width > 0 AND height > 0` evaluates to `NULL`, so the constraint's
  result is `false OR NULL` = `NULL` and Postgres ACCEPTS the row — the half-known shape the
  constraint exists to refuse would be the one case that slips through. With the `IS NOT NULL`s
  in front, that row evaluates the second arm to false and is rejected, while `(NULL, NULL)`
  still satisfies the first arm, which is what keeps the columns nullable for the pre-release
  rows they are nullable FOR. The CHECK is a NARROWING and owes `000029`'s N-1 argument, which is
  trivial here — an N-1 INSERT lands `(NULL, NULL)` and every existing row is already
  `(NULL, NULL)` — so it is a plain CHECK rather than `NOT VALID` + `VALIDATE`. Be precise about
  what that does and does not buy. Postgres DOES scan on `ADD CONSTRAINT`: the validation pass
  runs because the constraint is added without `NOT VALID`, not because a row could fail it, and
  what is true is that the scan is over rows that are all `(NULL, NULL)`, so it finds nothing and
  the ACCESS EXCLUSIVE lock is held only as long as that pass. `NOT VALID` does NOT leave a
  declared-but-unenforced window either — it enforces new writes immediately and defers only the
  check of pre-existing rows. Splitting the two would also not shorten the lock as written:
  golang-migrate ships a migration file to a SINGLE `ExecContext` unless `x-multi-statement` is
  set (`Run()` in `database/pgx/v5/pgx.go` splits only when `p.config.MultiStatementEnabled`, and
  this repo's `pool.go` never ADDS that parameter). That is a claim about what this repo
  configures, not about what the deployment can reach: `pgxURL` swaps only the scheme prefix and
  preserves the query string verbatim, so a `DATABASE_URL` already carrying
  `x-multi-statement=true` would enable splitting. Absent that, both statements land in one
  implicit transaction and the ADD's lock is held through the VALIDATE anyway. Getting the weaker
  `ShareUpdateExclusive` lock for the validate pass needs the statements in SEPARATE migrations.

  **The backfill is deliberately a SEPARATE step**: the values must come from the same
  `image/png` and `image/jpeg` decoders the upload path uses, and Postgres has no image
  decoder, so there is nothing a SQL-side migration could run. NO INDEX is added — `000028`'s
  indexing note already covers list-by-brief via `UNIQUE (brief_id, checksum)`, and neither
  dimension is ever a search predicate: a slot rule is a ratio with a tolerance plus two
  minimums, decided in Go over assets already loaded. Pinned by
  `TestMigration000047_IsExpandOnly` for the expand-only DDL,
  `TestDimensionsCheckRejectsAHalfKnownPair` for the `IS NOT NULL`s in the migration text, and
  `TestLiveDimensionsCheckRefusesAHalfKnownPair` (under `dbtest/`) for the behaviour itself —
  `(1200, NULL)`, `(NULL, 628)`, `(1200, 0)` and `(1200, -628)` each raising SQLSTATE `23514` on
  `creative_assets_dimensions_positive`, with `(NULL, NULL)` and `(1200, 628)` accepted.

- `000048` — `platform_bound_at` TIMESTAMPTZ on `campaigns`, NULLABLE with NO default
  (lfx-self-serve-ops#897). It records WHEN a row took its upstream id, which `created_at`
  does not: a dispatch's `created_at` is its `ClaimCampaignDispatch` placeholder, inserted
  before the platform call, and `upsertCampaignQuery` binds the id later. The account
  monitor's deleted-campaign scope (`listProjectPlatformDeletedCampaignIDsQuery`) hands a
  campaign every project has deleted to whichever row bound it LAST, so ordering by
  `created_at` let a dispatch that claimed first but bound after another project's
  adopt-then-delete (Google `adoptExisting`, Meta same-name reuse) rank as the former owner.
  Written with `clock_timestamp()` by `upsertCampaignQuery`'s INSERT arm when it carries an id,
  by its conflict arm only when the id CHANGES (the owning job's re-upsert keeps the first
  stamp), and unconditionally by `adoptCampaignQuery`. EXPAND only: an N-1 write leaves it
  `NULL`, which the reader takes as `COALESCE(platform_bound_at, created_at)` — exact for
  adoptions and for pre-`000048` rows, whose only evidence is `created_at` — so there is no
  backfill. A `DEFAULT now()` would be wrong, not just imprecise: it would stamp the claim.
  Pinned by `TestCampaignWritesStampPlatformBoundAt` (statement shapes),
  `TestListProjectPlatformDeletedCampaignIDs_Live` (claim order and binding order disagreeing,
  both ways) and `TestLiveClaimThenUpsertStampsPlatformBoundAt` (under `dbtest/`).

- `000049` — a concurrent, non-unique, non-partial index
  `idx_campaigns_platform_campaign_history` on `(platform, platform_campaign_id)`.
  The account monitor's latest-owner lookup examines deleted bindings as well as
  live ones, so the per-provider live-only unique indexes cannot cover it.
  `ListProjectPlatformMonitorCampaignIDs` evaluates live and eligible deleted rows
  in one statement snapshot for the post-upstream ownership recheck, sharing the
  deleted-scope `NOT EXISTS` predicate. The response intersects that snapshot with
  its initial scope and fails closed on lookup errors. No ownership lock is held
  across provider calls or response delivery. Both migration directions have one
  concurrent statement; the up migration deliberately omits `IF NOT EXISTS` so
  an INVALID leftover cannot silently pass a retry. Drop that leftover before
  forcing the migration back to 48 and retrying. Pinned by
  `TestMigration000049_IndexesAllBindingHistoryConcurrently`,
  `TestCampaignMonitorHistoryIndex_Live`, and the final snapshot assertions in
  `TestListProjectPlatformDeletedCampaignIDs_Live`.

- `000054` — `campaigns.funnel_stage` (`top`/`mid`/`lower`) and `campaigns.tactic` (a closed
  list: `prospecting`, `retargeting`, `lookalike`, `keyword`, `competitor`,
  `content-promotion`), both NULLABLE with NO default and each with a CHECK; NULL is a legacy,
  unlabelled or adopted campaign. EXPAND-only (the N-1 binary names its columns and ignores
  them). Written by `claimCampaignDispatchQuery`'s INSERT (`$8`, `$9`) and by
  `upsertCampaignQuery`'s INSERT arm (`$21`, `$22`, the claimed row's values, for a row whose
  claim was cleared mid-flight); the claim's conflict arm does nothing, and neither the upsert's
  conflict arm nor `replaceCampaignQuery` names the columns, so the labels are immutable after the claim and a retry carrying different labels
  gets the stored ones back. Not in the slot's unique key — a label is not identity, and keying
  on it would let a relabelled retry claim a second slot. No index. The down always applies and
  discards the labels (see the deployment concept's rollback runbook). Pinned by
  `TestLiveClaimWritesLabelsOnlyOnInsert` and `TestLiveCampaignLabelChecksMatchTheModel` (under
  `dbtest/`), and by the scan-order tests in `campaign_repo_test.go`.

- `000056` — composite tenant foreign key on `campaigns` (#534): ADDS
  `campaigns_brief_project_fkey`, `(brief_id, project_id) -> campaign_briefs (id, project_id)`,
  the shape `000007`, `000028` and `000033` gave audiences, creative assets and wizard sessions
  (the referenced `UNIQUE (id, project_id)` is `000007`'s). `000002`'s id-only
  `campaigns_brief_id_fkey` is deliberately KEPT, redundant: dropping it needs ACCESS EXCLUSIVE on
  `campaigns` (blocking reads) and an ADD -> DROP lock upgrade that can deadlock, while the ADD
  alone takes SHARE ROW EXCLUSIVE on both tables (writes wait, reads never do). Every writer
  already paired the two columns: the dispatch claim and upsert stamp `brief.ProjectID`/`brief.ID`
  from the loaded brief, and the adopt INSERT runs under `lockAdoptBriefQuery`.
  - **Mismatched rows: fails loudly, never repairs.** A `DO` block raises with the count. The
    schema rolls back but golang-migrate leaves version 56 DIRTY (it records the version before
    running the file; `runMigrations` surfaces `ErrDirty`, which startup treats as permanent), so
    no later boot retries it. Recovery: resolve the rows by hand, `migrate force 55`, restart.
    Pre-deploy, `SELECT count(*) FROM campaigns c JOIN campaign_briefs b ON b.id = c.brief_id
    WHERE b.project_id <> c.project_id` must be 0.
  - **Lock waits and deadlocks are retried.** The ADD runs in a loop: each attempt waits at most
    2s (`lock_timeout`); on `55P03` or `40P01` its subtransaction rolls back (releasing its locks
    and queue place) and sleeps 1s, so queued writes drain. A caught failure does not dirty the
    version. Failed attempts are bounded at 15 (about 45s of lock waiting), inside the chart's
    ~90s startupProbe budget, because a pod killed mid-migration would dirty it anyway. That bound
    covers lock ACQUISITION only: the successful attempt then holds SHARE ROW EXCLUSIVE on both
    tables while it validates every existing `campaigns` row, and that scan and the precheck have
    no time limit of their own (they scale with the table, which is small). If every attempt fails it
    raises (dirty): end the blocking transaction, `migrate force 55`, restart.
  - The down drops the composite key only and always applies. `campaign_jobs` is NOT included: it
    has no `project_id` column, so a composite key there needs a new column plus a backfill; its
    tenant scope stays `GetJob`'s JOIN through `campaign_briefs`.
  - Pinned by `TestLiveMigration000056RefusesAMismatchedCampaign`,
    `TestLiveMigration000056AddsTheCompositeFK`,
    `TestLiveMigration000056WaitsOutABusyTableWithoutBlockingIt`,
    `TestLiveMigration000056RetriesADeadlock` and
    `TestLiveListCampaignsForBriefExcludesAnotherProject`.

- `000057` — `creative_assets.mime_type` admits `video/mp4` (#586): replaces `000028`'s unnamed
  CHECK (`creative_assets_mime_type_check`) with one listing `image/png`, `image/jpeg`,
  `video/mp4`. The up's `DROP CONSTRAINT` carries no `IF EXISTS`, so a constraint-name mismatch
  fails the migration instead of silently leaving the image-only CHECK. A video stores NULL `width`/`height` (`000047`'s pair CHECK allows it). The down
  restores the image-only list as a plain, validated CHECK (the exact inverse of version 56), so a
  rollback refuses while any `video/mp4` row is stored: remove or move the video rows before
  rolling back. It never deletes a stored video. `snapshotAssetIDs` also extracts ids under a `videoAssetId` key
  (`snapshotVideoAssetIDKey`), so a video a campaign names is guarded like an image.

- `000058` — `linkedin_ads_account_grants` (#581). A new typed table: the operator-installed allow-list of extra
  `(account_id, org_id, label)` pairs the LF SYSTEM LinkedIn row may address besides its own
  `account_id`/`org_id`. `PRIMARY KEY (connection_id, account_id)`, so one account has one org per
  connection; both ids `CHECK`ed numeric; `label` at most 200 chars. `connection_id` references
  `linkedin_ads_connections (id) ON DELETE CASCADE` (hard delete only: a soft-deleted row keeps its
  grants, inert, because grants are loaded by the LIVE row's id). Add-only, so a rolling deploy
  cannot break on it; the down drops the table, after which campaigns created in a granted
  account answer the account-mismatch refusal until the grant is re-installed.
  - `ConnectionRepo.Get` loads the grants for LinkedIn rows only (`loadLinkedInGrants`, a second
    statement ordered by account id) into `model.Connection.LinkedInGrants`.
  - `ConnectionRepo.ReplaceLinkedInAccountGrants` (`domain.LinkedInGrantWriter`, a port separate
    from `ConnectionWriter` because only the installer writes grants) is one transaction: a
    version-gated `UPDATE` that bumps the row's version first (its row lock serialises installers),
    then delete + insert. A stale version is `ErrPreconditionFailed` with nothing written; the bump
    invalidates any credential/client cached on the old version.
  - Pinned by `TestLinkedInGrantsReplaceIsVersionGatedAndReadBack` (under `dbtest/`) and
    `TestLiveMigrationsGoDownAndUpAgain`.

- `000059` — `creative_assets.mime_type` admits `application/pdf` (#665): replaces the
  `creative_assets_mime_type_check` from `000057` with one listing `image/png`, `image/jpeg`,
  `video/mp4`, `application/pdf`, with no `IF EXISTS` on the up's DROP for `000057`'s reason. A PDF
  stores NULL `width`/`height`. The down restores `000057`'s list as a validated CHECK, so a rollback
  refuses while any PDF row is stored. `snapshotAssetIDs` also extracts ids under a `documentAssetId`
  key (`snapshotDocumentAssetIDKey`), so a LinkedIn document ad's PDF is guarded like an image.

- `000067` — `creative_assets.mime_type` admits `application/x-subrip` (#1068), the same way: the
  CHECK is replaced with `000059`'s list plus the SRT type, and the down restores `000059`'s list
  (refusing while an SRT row is stored). An SRT stores NULL `width`/`height`. `snapshotAssetIDs`
  extracts a `captionsAssetId` key (`snapshotCaptionsAssetIDKey`), so a video's captions are guarded, and
  since #1167 a `storyImageAssetId` key (`snapshotStoryImageAssetIDKey`) for a Meta variant's Stories image.

- `000063` — nullable `creative_assets.role` TEXT (#716) with the named allow-list
  `creative_assets_role_check CHECK (role IN ('logo', 'image'))`. NULL is "unset" and the CHECK
  admits it. Expand-only, safe in one release: no default, so no row is rewritten, and an N-1
  binary's INSERT, which does not name the column, stores NULL. The down drops the constraint
  then the column, so a rollback discards every recorded role. With the binary rolled back too,
  the plan places every asset by shape alone; under a #772 binary no asset fills a logo slot
  until roles are recorded again. Pinned by `TestMigration000063_IsExpandOnly` and, live,
  `TestCreativeAssets_RoleCheckRejectsUnknown`.

## Terminal-job retention (`JobRepo.PruneTerminalJobs`)

`campaign_jobs` is append-only — nothing else in the service deletes a row — so it
grows with every brief dispatch forever. `PruneTerminalJobs` bounds it, wired the
same way the outbox prune is (see `Relay.prune` / `PrunePublishedIndexMessages`): a
bounded batch per pass, run periodically from a background sweeper, on every replica
with no leader election.

These rows are the audit trail of real ad spend, which sets every design choice:

- **Terminal statuses are an ALLOW-LIST** (`terminalJobStatuses`, passed as
  `status = ANY($1::text[])`), never `status != 'running'` or `NOT IN
  ('queued','running')`. A status added to the CHECK constraint later would be swept
  in silently by any negative predicate — deleting spend records with no code change
  and no review. `TestTerminalJobStatusesMatchTheDomainVocabulary` pins the list
  against `model.JobStatus.Terminal()` over the WHOLE vocabulary, in both directions,
  and `TestPruneTerminalJobsQueryUsesAnAllowList` rejects a negative predicate in the
  SQL text (the distinction exists only there). That test iterates
  `model.AllJobStatuses` rather than a local copy of the five statuses: a hand-written
  list would make it agree with itself, leaving a status added later unclassified while
  still reporting that it checked "both directions". `TestJobStatus_Terminal` pins
  `AllJobStatuses` in turn, so adding a status forces it to be deliberately classified.
- **A queued/running row is never eligible, at any age.** An old non-terminal row is
  not stale history, it is a STUCK JOB — the record someone needs to investigate a
  dispatch that never finished. The recovery sweep (`FailStuckJobs`) transitions those
  to `failed` after `staleJobCutoff`, at which point they become terminal and start
  their retention window from that transition; so nothing is retained forever, and
  nothing is deleted while it still looks live.
- **Age is measured on `updated_at`**, the terminal transition. A job created months
  ago but completed yesterday is recent history; `created_at` ordering would prune it
  first.
- **Every batch is bounded** (`ORDER BY updated_at LIMIT $3`, deleting by id via the
  subquery) so one sweep over a backlog cannot hold a long transaction or lock the
  table against live dispatch writes. The backlog drains across passes.
- **A non-positive window or limit selects the DEFAULT, not "unbounded".** The sweeper
  passes `0` whenever `CAMPAIGN_JOB_RETENTION` is unset — the common case — and
  `updated_at < now() - '0s'` would match every terminal row. `DefaultJobRetention` is
  180 days, deliberately long, because a deployment that configures nothing gets it.

No `FOR UPDATE SKIP LOCKED`, unlike the outbox DRAIN. The drain needs it because it
claims rows it will then publish — an at-most-once side effect outside the
transaction. A DELETE has no such side effect: it takes its own row locks, and two
replicas' overlapping sweeps simply find fewer rows each. The outbox PRUNE is the
right comparison and it does not use SKIP LOCKED either.

### `Migrate` refuses to succeed over an INVALID index

The hazard above cannot be closed by a test alone, because it is a SEQUENCE that ends in
production catalog state: a `CREATE INDEX CONCURRENTLY` fails, leaving the index present
and invalid while golang-migrate marks the version dirty; an operator reconciles the data
and forces the version back; the re-run finds the NAME, does nothing, reports success. The
version is then clean over an index that enforces nothing — and every assertion that looks
the index up by name still passes. Migration tests run on a fresh database and can never
see it.

So `Migrate` ends with `checkNoInvalidIndexes`, a catalog read for
`pg_index.indisvalid = false` in the current schema. The scan is schema-wide, not scoped
to names this repo knows: an invalid index is never an intended state, and every future
CONCURRENTLY migration gets the check for free. That breadth is also why the RECOVERY
advice is attached per NAME rather than to the sentence. Dropping the debris is always
step one, but "then force `<version-1>`" is only right for an index a migration creates —
a hand-built index, another tool's, or two hits from different migrations each make one
blanket version wrong, and forcing an unrelated version replays unrelated DDL.
`describeInvalid` therefore annotates each name with its owning migration and tells the
operator to leave the version alone for anything else.

Ownership comes from the MIGRATIONS themselves — `migrationIndexOwners` parses every
`*.up.sql` in the embedded FS for its `CREATE … INDEX` statements — and not from
`requiredIndexes`. That distinction is the whole safety of the advice, not a style
preference. `requiredIndexes` is deliberately narrow: it lists only indexes whose ABSENCE
is silent, so most migration-created indexes are legitimately absent from it —
`idx_campaigns_stuck_claims` (000008) among them, a performance index whose loss makes the
stuck-claim scan full-scan forever. Derive ownership from that list and an operator holding
an invalid copy of it is told to drop it and leave the schema version alone, which deletes
the index permanently and boots clean. **Any list narrower than "every index a migration
creates" produces that class of answer; the migrations are the only set that is not.** The
narrowness is not incidental either: `requiredIndexes` grows only when an index's absence
would be silent, and the invalid-index scan must keep annotating correctly for every index
it does not list, both today's and the ones added after this code was written.

An index a LATER migration drops is not a recovery target either. `migrationIndexDrops` reads
the same files for `DROP INDEX` statements, and when a name's highest drop is above its highest
create (`uq_campaigns_brief_platform_live`: 000013 → 000024; `uq_campaigns_brief_platform_variant_live`:
000022 → 000051) `indexRecovery` answers "migration N drops this; drop it, leave the schema
version alone" instead of forcing back to the creator — which would replay every migration up to
the one that removes the index again. The case that reaches it: a `000051` down that fails on two
live slot versions leaves an INVALID copy, and an operator who abandons the rollback and forces 51
then boots into the invalid-index scan. Pinned by `TestIndexRecovery_ADroppedIndexIsNotForcedBack`.

**Narrow is not the same as short, and the first draft of the list confused the two.** It
held one entry — the index the change at hand created — while the rule it stated ("a unique
index standing in for a constraint") admits ten. The seven per-provider connection indexes
from 000001 and `uq_campaign_briefs_project_event` from 000003 are exposed identically:
000001 declares no table-level UNIQUE constraint at all, and 000003 DROPs
`campaign_briefs_project_id_event_slug_key` before creating its replacement, so in each case
the partial index IS the constraint. The failure mode this produces is worth naming, because
it is invisible from inside the change that produces it: **a guard that covers one of ten
identically-exposed cases reads, from the boot log, exactly like a guard that covers all
ten.** The other nine were never judged less important — they were just not what anyone was
looking at. The seven connection entries are therefore GENERATED from the table list rather
than written out, so an eighth provider added to the schema and the list is covered without
anyone remembering, and `TestMigrateRefusesEachDroppedSingletonIndex` drops each one against
a live database and requires `Migrate` to refuse. The counts above are the ten that existed
when the list was written; 000020's `uq_campaigns_platform_campaign_live` is the eleventh (and
000042's `uq_campaigns_linkedin_campaign_live` a later one),
and it arrived by exactly the route this paragraph warns about — the index was created on one
branch while the list was introduced on another, so neither tree was wrong on its own and the
schema-wide check in `TestEveryUniquePartialIndexIsRequired` is what caught it. That test
enumerates unique PARTIAL indexes from `pg_index` rather than from any hand-written list,
which is why a count stated in prose can go stale here without the guard going stale with it.
The parser matches the CREATE, not the name anywhere in the file, so a migration that
DROPs an index is not reported as the version to force back to; where two migrations
create one name, the highest wins. `TestMigrationIndexOwners_FindsEveryCreatedIndex`
re-derives the names a different way and fails if the map misses any.

**"Creates" means creates UNCONDITIONALLY, which is why `executableSQL` strips the body of
every dollar-quoted block before the scan.** The remedy this map feeds is "DROP the index,
then force back so the migration RUNS again" — and that only recovers the index if the
CREATE fires against a schema where the index is ABSENT. A `DO $$ … $$` block exists
precisely to make DDL conditional, and 000009's condition is "an INVALID copy is present":
the operator's drop, the first half of the remedy, is exactly what makes it false. Count
that rebuild as ownership and an operator is told to force 8, watches 000009 no-op, and
boots clean with `idx_campaigns_stuck_claims` gone for good — the stuck-claim scan silently
full-scanning forever, the very failure 000008 and 000009 exist to prevent. Skipping the
block hands them 000008, whose plain `CREATE INDEX CONCURRENTLY … IF NOT EXISTS` does fire
once the name is gone; forcing one version further back replays 000009 too, which then
correctly no-ops. The general rule: **ownership means "re-running this migration against a
schema missing the index rebuilds it". A conditional create cannot promise that — it is
repair, and repair is not a recovery target.**

`executableSQL` also strips `--` comments, because these migrations DISCUSS the statements
they avoid: 000009's header contains the phrase "a failed CREATE INDEX CONCURRENTLY", from
which the regexp reads the index name `does`. Inert — nothing is called that — but a scan
whose output depends on prose is one comment edit away from claiming a migration owns an
index it never touches. The block stripping pairs delimiters in CODE rather than in one
pattern because a `$tag$…$tag$` regexp needs a BACKREFERENCE and RE2 has none; a
tag-agnostic pattern would close one block on the next block's OPENING delimiter and delete
the executable statements between them.

Any hit returns `ErrInvalidIndex`,
which `IsPermanentMigrationErr` reports as permanent — and "permanent" here means the
container stops trying, not that it keeps trying. Retrying rebuilds nothing, so both
startup paths refuse rather than loop: `NewContainer` returns the error, which crashes the
pod loudly on initial startup, and the background initializer that runs after a TRANSIENT
failure logs at ERROR and RETURNS, leaving `/readyz` at 503 with no live pool and no
further attempts. Either outcome is better than serving over a lost UNIQUE constraint, and
both are better than a boot-loop: an operator has to force the migration version by hand,
and a restart cycle would only bury that fact under repeated startup noise. The check is
schema-wide rather than scoped to one index name — an invalid index is never an intended
state, and every future `CONCURRENTLY` migration inherits the guard instead of needing its
own assertion. It also runs on the `ErrNoChange` path, so a pod booting against an already
damaged schema refuses rather than quietly accepting what the index was added to prevent.
A connect/query failure inside the check is NOT wrapped in the sentinel, so ordinary
unreachability stays retryable. `TestMigrateRefusesAnInvalidIndex` provokes a genuine
invalid index (a unique `CONCURRENTLY` build over duplicate rows) and asserts the refusal.

### …and refuses to succeed with the index MISSING, which is where its own remedy leads

The instruction "drop the invalid index and re-run" is only half a recovery, and the other
half is not optional. Once the drop is done, migration 18 is still recorded CLEAN, so
`Up()` returns `ErrNoChange`, nothing rebuilds the index, the invalid-index scan finds
nothing wrong, and boot succeeds against a schema with **no uniqueness at all** — the same
silent loss the scan exists to prevent, arrived at by following the scan's own advice. The
index has to be rebuilt, which the error message now says by emitting the index's own
`CREATE ... INDEX` statement per name — see *A required index recovers by REBUILD* below for
why that superseded the "force the version back" advice this paragraph used to carry.

Instruction alone is not a control, so detection changed shape: not "nothing is invalid"
but "the index that enforces the invariant is PRESENT and valid". `requiredIndexes` names
them and `ErrMissingRequiredIndex` reports a gap, permanent for the same reason — the
recorded version is already correct, so `Up()` returns `ErrNoChange` forever and no retry
rebuilds anything until an operator runs the emitted DDL.

Membership in that list is deliberately narrow: an index belongs only if its absence is
SILENT, meaning it stands in for a constraint and every write it was serializing succeeds
without it. A performance index going missing makes the service slow, not wrong, and does
not qualify. The hand-maintained list is kept honest by
`TestMigrateRefusesADroppedRequiredIndex`, which drops each name and requires `Migrate` to
notice — an entry naming an index no migration creates fails there rather than sitting in
the list as decoration.

Ten indexes qualify, and the count is worth stating because the list started at one. Three
are written out by hand and the other seven are generated by `connectionSingletonIndexes` —
one per provider connection table, all identical but for the table and the name, generated
precisely so the eighth provider cannot be added to the schema and forgotten here.
`uq_campaign_briefs_project_event_delivery_stage` (000030, replacing 000003's narrower
`uq_campaign_briefs_project_event`) keeps one live brief per
(project, event slug, delivery type, stage) — an event carries a paid brief and an email
series at once, so the slug alone does not identify one.
`uq_campaign_audiences_brief_platform_building` (000018) is the
audience-build lease. `uq_campaigns_brief_platform_live` (000013) is the arbiter of
`ClaimCampaignDispatch`, and since 000014 dropped `campaigns_brief_id_platform_key` it is
the **only** thing enforcing at most one live campaign per `(brief_id, platform)`. 000014's
drop-guard pins that same definition — deliberately, not redundantly: the guard runs once,
at migration time, and cannot speak for the schema a year of operations later. Two checks
on one definition is the design.

### A required index recovers by REBUILD, never by `migrate force`

The recovery advice in these errors has been wrong twice, in two different ways, and the
second correction is the one that matters because it changed the KIND of advice rather than
its accuracy.

**Round one — per message.** The missing-index error ended in a single
`migrate force <version-1>`. Correct while the registry held one entry, wrong the moment it
held two, because the two are created by different migrations: an operator missing
`uq_campaigns_brief_platform_live` who follows that sentence to force 17 replays 000018,
rebuilds the *audience* index, and boots against a campaigns table that still enforces
nothing — having done exactly what the message said. Advice that is right for the first name
in a list and wrong for the second is worse than no advice, because it gets followed.

**Round two — per name, and still unsafe.** Annotating each name with its own owning
migration fixed the mis-targeting and left the real hazard untouched: `migrate force N`
followed by `Up()` replays **every migration above N**, not just the one that owns the index.
This chain is not uniformly replay-safe. `000006` and `000007` carry bare
`ALTER TABLE … ADD CONSTRAINT`, and PostgreSQL has no `ADD CONSTRAINT IF NOT EXISTS`, so
replaying them against a schema that already has those constraints fails with **42710** and
leaves the version DIRTY. The hazard therefore scales with the DISTANCE forced back — which
is precisely why it stayed invisible: while every annotated index came from 000013 or later,
the replayed range was all `IF NOT EXISTS` DDL and the advice happened to work. It became
unsound the moment the seven `000001` connection indexes and `000003`'s brief index joined
the registry, because their annotation is "force 0" — replay everything.

That is a property of the RANGE, not of the index, so no amount of more careful annotation
fixes it.

**What it is now.** Every `requiredIndex` carries uniqueness, table, key order and deparsed
predicate — enough to emit the index's own DDL. `createSQL` does, `indexRecovery` prefers it
for any name in the registry, and both messages print it: the missing-index error says "run
each statement below", the wrong-definition error says "DROP each index listed and then run
the statement beside it". A rebuild restores exactly the missing thing, replays nothing, and
needs no version change — the recorded version was never wrong, the schema drifted underneath
it. The force branch survives only for a name the registry has no DDL for, which is what
`describeInvalid` still needs: the invalid-index scan is schema-wide and turns up indexes like
`idx_campaigns_stuck_claims` that no `requiredIndex` describes.

**The advice is now checkable, and that is the actual win.** A version number is not
executable, so nothing could ever confirm that following it recovered anything — and it did
not. `TestRequiredIndexCreateSQL_RebuildsAnIndexTheCheckAccepts` drops each required index
against a live database, runs the exact statement the error prints, and requires the next
`Migrate` to succeed. `TestRequiredIndexes_RecoverByRebuildNotByForce` fails if any entry's
recovery ever contains the word `force` again.

Three generalisations worth keeping:

- **Advice that names a version is advice about a RANGE.** Ask what else replays before
  concluding a force is safe, and re-ask it whenever an entry from an older migration joins
  the list — the answer is not a property of the entry.
- **Prefer remedies that can be executed by a test.** The per-name annotation was defensible
  in review for two rounds precisely because nothing could run it.
- **Any sentence that refers the reader to an annotation must be tested against a message
  that carries one.** The wrong-definition path spent a round telling operators to force "the
  version annotated against it" while printing no annotation at all — advice that cannot be
  followed, which reads as correct in review and is useless in an incident.

### The check is on the DEFINITION, because the name is what IF NOT EXISTS matches

"Present and valid" under the right name is still not enough, and the reason is the same
`IF NOT EXISTS` that produced the invalid-index case. Any index carrying the name makes
migration 000018's `CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS` a silent no-op — so a
non-unique index, one on a superset of the keys, or one with a different predicate leaves
the real constraint unbuilt and then *satisfies* a name-only check. Boot succeeds,
concurrent builds are unconstrained, nothing reports it.

This is not a hypothetical: migration 000014's drop-guard was written to close exactly this
hole, and `TestMigration000014_GuardChecksIndexDefinition` records the PostgreSQL 16.10 run
where a same-named NON-unique index passed the name-only form. Each `requiredIndex` entry
therefore carries uniqueness, relation, key columns in order, and the predicate **as
Postgres deparses it** — comparing against the deparsed form is what lets an equivalent
spelling (an explicit `::text` cast, different whitespace) compare equal instead of raising
a false alarm. `indisready` is checked alongside `indisvalid` because the two fail apart: a
`CONCURRENTLY` build that dies between phases can leave an index valid but not ready.

Absent and wrong-definition are **separate sentinels** (`ErrMissingRequiredIndex`,
`ErrRequiredIndexMismatch`) because their recovery differs in a way an operator cannot
guess. An absent index needs only its rebuild statement run. An impostor must be DROPPED
*first* — rebuild without dropping and `CREATE` finds the name taken, leaving the operator
exactly where they started. The message names every
defect it found, not the first: told only "wrong definition", an operator rebuilds
something that is still wrong.

One consequence worth stating for anyone writing a live test against this schema: a
cleanup that restores the lease index must **not** use `Migrate`'s return value as its
success signal. `Migrate` answering "clean" is precisely the regression these tests exist
to catch, so a cleanup that trusts it restores nothing when the guard is weakened, and
every later lease test in that database then passes against an unconstrained table.
`restoreLeaseIndex` drops, re-creates, and verifies against `pg_index` — and drops rather
than using `IF NOT EXISTS`, since an impostor carries the right name.

### Version gaps are exempted, then the exemption is retired

`TestMigrations_NoVersionGaps` refuses a migration numbered above a version that does not
exist in the tree, for the reason just given: a tree that deploys with a gap skips whatever
later fills it, silently and permanently. `allowedVersionGaps` (in `outbox_repo_test.go`)
suspends that guard at one version so a branch can stay green while a sibling PR that claims
the number is still open — a merge-ORDERING obligation recorded in code, not a numbering
opinion.

The obligation is discharged when the sibling lands, and the entry must come out with it:
left behind, it is a hole in the guard at exactly the version most likely to be reused next.
`TestMigrations_AllowedVersionGapsAreStillOpen` enforces that, failing as soon as an entry
names a version that now exists. `000016`'s exemption (for PR #95) was retired that way in
LFXV2-3068; the map is left declared and empty, with the retired entry's rationale as a
comment, so the next PR to need a gap finds the mechanism rather than re-inventing it.

## Actor attribution

Campaigns execute under **system accounts** — shared, LF-owned platform credentials —
so every ad platform reports one identity no matter who acted. The platform can
therefore never answer "who did this", and if this service does not record it, the
information exists nowhere. `campaign_briefs.created_by` / `updated_by` are that record.

### Briefs

Both are JSONB holding a `model.Actor` (`{name, email, username}`), marshalled by the
same `marshalActor`/`unmarshalActor` pair the connection tables use (`connection_repo.go`),
and populated from `actorFromCtx` — the principal `JWTAuth` decodes out of the bearer token.

**Trust boundary.** `JWTAuth` does NOT verify the token signature or audience; it decodes
the payload and takes the claims at face value. Signature and audience validation happen
UPSTREAM, in Heimdall/OpenFGA at the gateway, before the request reaches this service (see
`ConnectionService.JWTAuth`). The integrity of this audit trail therefore rests entirely on
that gateway: a request that reached the service with a forged token would produce a forged
attribution row, and nothing here would detect it. In-app JWKS verification is a follow-up.

`scanBrief` surfaces corrupt actor JSON as an error rather than returning a nil audit
trail, so data corruption fails loudly instead of looking like "not recorded".

**Retention.** These columns hold personal data — a name and an email address — and
nothing prunes them. The rows live as long as the brief does, by design: an audit trail
that expires answers "who did this" only for recent writes. There is no deletion path
today; adding one is a compliance decision, not a schema one.

Three properties are load-bearing, and each is pinned by a test in `brief_repo_test.go`:

- **The stamp is in the SAME statement as the write.** `createBriefQuery`,
  `replaceBriefQuery`, `approveBriefQuery` and `archiveBriefQuery` are package constants
  precisely so this can be asserted. A follow-up `UPDATE` would compile and pass every
  other test while leaving a committed window in which the row had changed and the
  attribution had not; a crash inside that window loses the actor for a change that
  stuck. (`TestBriefWrites_StampTheActorInTheSameStatement`, which strips the `RETURNING`
  clause first — every statement returns `briefCols`, which NAMES both actor columns, so
  an unstripped match passes for a statement that writes neither.)
- **`created_by` is written once.** No `UPDATE` assigns it, or every edit would look
  like authorship and the row would end up claiming its last editor wrote it.
  (`TestBriefWrites_UpdatesNeverTouchCreatedBy`.)
- **Insert stamps BOTH** (`VALUES … ,$11,$11`). Leaving `updated_by` NULL until the
  first edit makes "who touched this last" unanswerable without also consulting
  `created_by`; the two diverge from the first update onwards, which is when it matters.

### Async attribution on campaigns

Everything above describes a write on the REQUEST goroutine, where reading the actor at the
point of the write is enough. Campaign creation is not one. `Orchestrator.Start` returns as
soon as the job row exists; the dispatch runs on `o.rootCtx` in a goroutine that outlives the
request. No context reachable from inside `dispatchPlatform` carries an actor, so an
`actorFromCtx` at the INSERT would return nil for every campaign ever created — silently, with
no error and no log line.

So `Start` captures it while the request context is still in hand and threads it down through
`run` → `dispatchPlatform` → `ClaimCampaignDispatch`. `by` is therefore a PARAMETER on that
repository method rather than something the repo reads from its ctx. What is captured is the
DECODED actor value, never the bearer token: a token captured for asynchronous use may be
expired by the time the work runs and there is no retry, while a decoded value has no expiry
and is the exact thing being recorded.

Three consequences follow, and they are what the SQL encodes:

- **The claim INSERT is the row's first INSERT.** `claimCampaignDispatchQuery` is where
  `created_by` is stamped, and `upsertCampaignQuery`'s conflict arm then FINALIZES that same
  claim rather than revisiting some earlier dispatch's row. `dispatchPlatform` reaches an
  upsert only when the claim was WON: every `!claimed` branch returns first — a reusable
  campaign is reported as a reuse, a retained partial as a reconcile, a bare pending claim as
  a skip — so a later dispatch of the pair never reaches the upsert at all. A retry is not the
  exception it looks like either: it re-claims first, and since the released row is gone the
  INSERT wins and re-stamps `created_by` with the retrying actor. A
  re-dispatch after a soft delete is NOT the exception it looks like: the deleted row falls
  outside the partial unique index, so it is the CLAIM that inserts the fresh campaign and
  stamps its `created_by`, and the upsert conflicts with that. (A `pending` row cannot be
  soft-deleted in the first place — `CampaignStatusDeletable` is a whitelist of settled
  statuses.) The upsert's INSERT arm stamps `created_by` too, but only for the case where the
  claim row is gone by the time the upsert runs: an operator clearing an apparently-stuck
  claim (`ClearDispatchClaim`, or by hand). Another job's `DeleteDispatchClaim` cannot do it — a
  release deletes only the releasing job's own pending row, so it is a no-op on anyone else's
  claim — and the owning job releases only on a path that never upserts. If another row holds
  the slot by then, neither arm runs (`ErrDispatchClaimLost`). Both arms setting it is what keeps
  the column populated on every path that can create the row.
- **The claim stamps BOTH actor columns from one placeholder** (`$5, $5`), matching
  `createBriefQuery`. At creation the author IS the last mover, and leaving `updated_by` NULL
  would make "untouched since it was made" indistinguishable from "we never recorded who" —
  which the conflict arm cannot repair later, since it only moves `updated_by` when it has a
  non-NULL actor to move. Pinned by `TestClaimCampaignDispatchStampsBothActorColumns`.
- **`created_by` is absent from that conflict arm's SET list.** Given the reachability above,
  this is not stopping an overwrite today's orchestrator would otherwise perform — it is
  REPOSITORY SEMANTICS. `UpsertCampaign` is a general-purpose method, not a private half of
  `dispatchPlatform`, and its conflict arm has to be safe for a caller that reaches it without
  a claim in front of it. Such a caller, with `created_by` in the SET list, would rewrite the
  original author with whoever triggered the latest write; under shared system accounts the ad
  platform cannot supply that author again, so once gone it is gone. Being a property of the
  SQL rather than of any Go path, no service-layer test can reach it, and it is asserted
  against the statement text (`TestUpsertCampaignDoesNotRewriteCreatedBy`).
- **`updated_by` moves via `COALESCE(EXCLUDED.updated_by, campaigns.updated_by)`**, not a
  bare assignment. The actor threaded into a re-dispatch is whatever `attributedActor`
  produced back in `Orchestrator.Start` — nil whenever that request carried no authenticated
  principal — and letting that NULL land would turn "we know who" into "we do not".
  `replaceCampaignQuery` and `deleteCampaignQuery` do the same for the update and delete paths.
- **The soft delete stamps `updated_by`** (`TestDeleteCampaignStampsTheDeletingActor`). The
  row is kept precisely because it may still point at a campaign spending upstream, so "who
  retired this" is a question actually asked of it later; leaving the column alone would
  answer with whoever last EDITED the campaign — worse than NULL, because it reads as
  knowledge and names the wrong person.

A campaign row therefore attributes to whoever asked for the DISPATCH: the person who
authorized the spend, which is the question `created_by` exists to answer, and not the same
question as "who was authenticated when some later goroutine got around to writing the row".
A NULL is correct on an unattributed write, not a lost attribution.

`scanCampaign` is covered directly (`TestScanCampaign_MapsEachColumnToItsField`,
`TestCampaignCols_MatchesTheDeclaredOrder`) rather than only through the queries that call it.

Both actor columns are JSONB and both timestamps are `time.Time`, so a swap in its destination
list cannot fail at the type level: `created_by` and `updated_by` would simply trade places and
every other test would stay green while the audit trail named the wrong person on every row.
Distinct per-column values are what make the swap visible. A NULL actor decodes to nil
(ordinary — every row predating `000016` has both NULL); actor JSON of the wrong SHAPE fails
the scan with the column named, since a silently-nil actor is indistinguishable from "not
recorded", which is the confusion the NULL semantics exist to avoid.

`Approve` moves `updated_by` alongside `approved_by`, and the two then diverge:
`ReplaceBrief` CLEARS `approved_by` (a modified brief must not stay approved) while
`updated_by` survives — which is exactly the difference between "who signed off on this
content" and "who touched this row last".

NULL means **not recorded**, never "nobody": a request with no bearer token, or one whose
claims could not be decoded, still writes. Losing the attribution is bad; refusing the
write over it would turn a token-decoding regression into a total outage of brief
creation. Neither column is exposed on the Goa surface or in the index payload, matching
the existing `approved_by` precedent.

### Audiences

`campaign_audiences` carries the same pair and the same three properties, pinned by the
same shape of test in `audience_repo_test.go`. `createAudienceQuery`,
`createAudienceForApprovedBriefQuery` and `updateAudienceQuery` are package constants for
exactly that reason.

Two things are specific to this table:

- **Both inserts stamp an actor, including the BUILD path.** `BuildAudience` runs under a
  human's HTTP request, so the person who started a build that creates real HubSpot lists
  — and spends money — is recorded. Treating it as a system write because a *background*
  step follows would lose the only record of who started it.
- **The build's progress writes carry the actor FORWARD rather than restamping.**
  `BuildAudience` passes the row returned by the insert straight back to `UpdateAudience`,
  so `updated_by` keeps naming the initiator. Moving the build off the request goroutine
  would NOT by itself change that — campaign creation is already asynchronous and still
  attributes correctly, by capturing the decoded actor while the request context is in hand
  and threading it down (see the campaign pattern above). Detachment is not what breaks
  attribution; absence of an initiator is. The column has to go NULL only where there was no
  human request to capture from in the first place — a separately scheduled retry, a cron
  sweep, a startup reconciliation — because there the alternative is asserting a person who
  was not there.

The service handler stamps the editor onto the row it LOADED, not onto the incoming patch:
the loaded row already carries the PREVIOUS editor, so writing it back unchanged would
silently re-assert them as the author of somebody else's edit. That is the failure mode the
second edit in `TestAudienceActor_UpdateStampsTheEditorNotTheCreator` exists to catch —
a fill-only-if-empty stamp passes a single-edit test and is wrong from the second edit on.

## System-account provenance (`campaigns.ran_on_system_account`)

When a project has no connection of its own, dispatch falls back to the reserved system
scope (`model.SystemProjectID`) and the campaign is created on an LF-OWNED credential.
`internal/dispatch` knows this at the moment it happens — `resolve` stamps `fromSystem` on
the credential it returns (`creds.go`) — but before `000027` that fact was DISCARDED once
the credential had been used. The campaign row recorded the PROJECT, never the credential
that served it, so nothing could answer "which campaigns ran on the LF account": neither
attributing system-account spend back to the projects that incurred it, nor computing blast
radius when the LF credential is revoked.

**Three states, not two.** The column is nullable with no default, and each value is a
different claim:

| value   | meaning                                                  |
| ------- | -------------------------------------------------------- |
| `NULL`  | provenance NOT RECORDED — nothing captured which account served it |
| `false` | known to have run on the project's OWN connection          |
| `true`  | known to have run on the LF system account                 |

`NULL` is **not an age signal.** Rows written before `000027` carry it, but so does every
write that cannot know the answer: `adoptCampaignQuery` omits the column deliberately —
`AdoptCampaign` binds a campaign that already exists upstream, created outside this service's
dispatch path, so which credential paid for it is genuinely unknown here — and a campaign
adopted TODAY therefore reads back `NULL`. Consumers must read `NULL` as "unrecorded, exclude
from attribution", never as "legacy row".

Existing rows are deliberately NOT backfilled, and the column has no `DEFAULT FALSE`. Both
would be cheaper to query and both would be a lie: they assert of every historical campaign
that we know the project paid, when in fact some took the fallback and we cannot tell which.
Because the column exists to attribute SPEND, a false `false` moves LF-funded campaigns out
of the LF column and understates what the foundation paid, silently and unrecoverably. The
absent default matters for the same reason going forward — with one, a future write that
forgets the flag would claim "the project's own account" by omission. A consumer totalling
system-account spend must treat `NULL` as excluded-unknown, never as `false`.

**Write-once: stamped on the first write, frozen thereafter.** The value describes the
credential that served the campaign AT CREATION. Re-deriving it later — asking whether the
project has its own connection NOW — is the tempting bug: a project that connects its own ad
account next month did not retroactively pay for a campaign the LF funded last month. So
`upsertCampaignQuery`'s `DO UPDATE` arm assigns the column only while the STORED value is
still `NULL`:

```sql
ran_on_system_account=CASE
    WHEN campaigns.ran_on_system_account IS NULL THEN EXCLUDED.ran_on_system_account
    ELSE campaigns.ran_on_system_account
END,
```

The guard has to be on the stored value, and the column has to be present in the arm at all.
Both halves were learned the hard way:

- **Not a bare omission.** Omitting it (as `created_by` is omitted) looks like the strongest
  protection, but the INSERT arm is *not* the arm a normal dispatch reaches.
  `dispatchPlatform` upserts only after `ClaimCampaignDispatch` won, and that claim has
  already INSERTed a `pending` row on the same `(brief_id, platform, variant)` slot — so the
  upsert lands on the CONFLICT arm every time. With the column omitted there, the
  dispatcher's `fromSystem` was computed and then discarded on every dispatch, leaving the
  column `NULL` forever: the "unknown" state the three-way column exists to distinguish from
  a real answer. The claim row is exactly a row whose provenance is still `NULL`, which is
  why the `IS NULL` guard stamps it correctly.
- **Not a `COALESCE`.** `COALESCE(EXCLUDED.…, campaigns.…)` guards only against an INCOMING
  `NULL`. A row legitimately holding `false` would still be upgradable to `true` by a later
  write that happens to carry one. Guarding on the STORED value freezes `false` and `true`
  alike.

All three shapes are pinned live: `TestLiveClaimThenUpsertPersistsProvenance` drives the real
claim-then-upsert sequence and fails against the bare omission, while
`TestLiveProvenanceIsWrittenOnceThenFrozen` and
`TestLiveUpsertDoesNotRecomputeProvenanceOnUpdate` fail against the bare assignment and the
`COALESCE`. The distinction matters because a test that both CREATES and UPDATES through
`UpsertCampaign` alone never sees the conflict arm on a claimed row, and so stays green while
the column is never written at all.

**Crossing the package boundary.** `fromSystem` is learned in `internal/dispatch` and the
row is written in `internal/service`, and those two are SIBLINGS — neither imports the
other. No new dependency was introduced: the value rides the `*model.Campaign` that
`PlatformDispatcher.Dispatch` already returns, through the shared `internal/domain/model`
both packages import. Each dispatcher applies `resolved.stampProvenance` via a `defer` on a
NAMED RETURN rather than at each `return campaignFromX(...)` site, so the UNCONFIRMED and
degraded paths — which return a campaign ALONGSIDE an error, and are exactly the rows an
operator reconciling spend cannot afford to have unstamped — are covered too, as is any exit
added later. The orchestrator's role is purely negative: it stamps ownership, variant and
status onto that campaign and must leave the provenance field alone
(`TestOrchestrator_PersistsDispatcherProvenance`).

The column is NOT exposed in `design/`, and so appears nowhere in `gen/` or the OpenAPI
documents. It is operator-facing provenance for spend attribution and credential blast
radius, in the same class as `created_by`, which is likewise persisted and likewise absent
from the API.

## Migration numbering

golang-migrate records only the HIGHEST applied version and never applies a lower one, so a
branch that claims `000017` while an unmerged branch holds `000016` makes that migration
unapplicable forever if it merges second — silently, since the tool reports success. The
numbering guards live in `outbox_repo_test.go` (`TestMigrations_NoVersionGaps`,
`TestMigrations_UniqueNumbering`), with `allowedVersionGaps` as the documented escape hatch
for a transitional gap and `TestMigrations_AllowedVersionGapsAreStillOpen` to stop an entry
outliving the branch that justified it. Choosing a version means checking every OPEN branch,
not just `main`.

## Live-database tests (`dbtest/`)

Almost every test in this package asserts over SQL **source text** — `campaign_repo_test.go`
regexes the `ON CONFLICT` clauses, `campaign_repo_test.go` regexes the claim query. Those
assertions are worth having, but they can only check that a string still looks the way
someone decided it should look. They cannot check whether PostgreSQL accepts the statement,
whether an index the statement depends on still exists, or whether a fix changed anything
observable. The cost is on the record: the `UPDATE ... RETURNING` fix on the connection repo
could not be revert-checked, because reverting it produced source text no assertion here
disagreed with, and a test that cannot fail when the fix is removed is not evidence.

`dbtest` closes that gap. `dbtest.Pool(t)` returns a pool against `TEST_DATABASE_URL` with
the migrations applied; with the variable unset every helper calls `t.Skip`, so `go test
./...` still works on a laptop with no database. CI supplies a `postgres:16-alpine` service
container, and `Pool` **fails** rather than skips when the variable is empty while `CI` is
set — otherwise deleting the service block from the workflow would make the live suite skip
forever while CI kept reporting green. That decision lives in `verdict`, which takes both
values as arguments so it can be tested from a laptop: the case that matters most, "on CI
with no database", is by definition one no live test could ever run.

Two properties are worth knowing before adding a test here.

**The schema is migrated once per package run, and rows are never cleaned up.** Migrating is
the slow part. Isolation therefore comes from unique keys, not from a fresh schema — which is
also what production does, since one schema serves every project. Use `dbtest.UniqueID` for
every identifier a test writes. It appends random bytes for exactly this reason: a purely
name-derived id collides with the row the PREVIOUS run inserted against
`uq_campaign_briefs_project_event_delivery_stage`, which breaks `go test -count=2` and, worse, turns a
failure at setup into a test that never reaches its own assertion.

**What belongs here is a claim about the SERVER, not about the code.** Two of the tests pin
migration 000013/000014: that the bare `ON CONFLICT (brief_id, platform)` raises SQLSTATE
`42P10` now that the full unique constraint is gone, and that a `'deleted'` row stops
occupying its `(brief_id, platform)` slot. Restore the dropped constraint and both fail — that
is the check the regex test cannot perform, and it is the reason to reach for this package
rather than another source-text assertion.

`adopt_binding_live_test.go` pins migration 000020 the same way, and is the sharpest case in
the package because the guard it covers has no runtime symptom. Adoption lets a caller name an
arbitrary upstream campaign, so two briefs in one project can each bind the SAME paid campaign;
from then on each brief's toggle and metrics reader act on it independently, and both rows stay
individually well-formed, so nothing in the service can detect the collision afterwards. The
only thing standing between that and production is one index definition — and a wrong one still
applies cleanly, still satisfies the fake repository, and still matches the SQL-text assertions.
Each of the four sub-tests is bound to a different way the definition can be wrong: putting
`brief_id` in the key (the shape 000013 uses, and so the mistake most likely to be copied) lets
the second brief bind; dropping `status <> 'deleted'` makes deletion permanently reserve the
upstream campaign; dropping `platform_campaign_id IS NOT NULL` makes unprovisioned dispatch
claims collide with each other; and ADDING `project_id` to the key lets a second project bind a
campaign the first already holds. That last one is the edit that reads as the careful choice — a
bare platform id is unique only within the account that minted it — and it is wrong for exactly the
provider adoption supports: Google Ads is ONE shared customer across every foundation, with a
connection row per project pointing at it, so a project-scoped key inserts both rows cleanly and
they then toggle the same live campaign against each other. 000020 keys globally on purpose. All
four were verified by making each of those edits to the migration and watching the corresponding
sub-test fail.

`ConnectionRepo.Disconnected` is here for a sharper version of the same reason. Its whole job
is to tell a deliberate disconnect apart from never having connected, and the two are
distinguished by ONE clause — `status = 'deleted'` — in one statement. Every other test of
that distinction runs against a fake reader that answers the question by construction, so all
of them stay green against a predicate that lost the clause and started reporting every
project as disconnected. `TestDisconnectedTellsADeliberateDisconnectApartFromNeverConnected`
writes the three real rows (never connected, tombstoned, live) and asserts the answer for
each, so the clause has to survive in the SQL and not merely in the fake. It also asserts an
unknown provider ERRORS rather than answering `false`: `false` here means "no deliberate
disconnect", which would hand a typo'd provider the system-account fallback.

**That probe also needed an index of its own, and the reason it did not have one is worth
recording.** Every connection table indexes `project_id` — but under
`WHERE status <> 'deleted'` (migration 000001), the exact complement of the rows this query
reads. The index was present, named for the column, and covered none of the rows in question.
Migration 000017 adds the mirror-image partial index on the six paid-ads tables, so the two
partition the table between them and neither pays for the other's rows.

EVERY connection table is indexed. 000017 covered the six paid-ads tables only, because
`credsSource` then gated the probe behind `provider.IsPaidAds()` and an index on
`hubspot_connections` would have been write cost for a query never issued — and it said so
alongside the trigger for revisiting: "if that gate ever widens, this migration widens with it".
It widened, so **migration 000031** adds the mirror-image partial index on
`hubspot_connections`.

**Migration 000032** adds `built_in_portal_id` to `campaign_audiences`: the HubSpot portal the
row's list ids were created in. A list id is a bare numeric with no meaning outside its portal,
so without it the row cannot say what its own ids refer to — the same property that made
`campaigns` record its creating account. NULLABLE and deliberately not backfilled: a row written
before the column existed records nothing, and the dispatch guard reads that absence as
"cannot prove" and refuses rather than assuming. It is appended LAST in `audienceCols` because
`scanAudience` reads positionally, and a mid-list insert would shift every later column into the
wrong destination. A foundation with no HubSpot connection of its own now reaches the probe
on every audience build and email dispatch, which after the fallback change is the ordinary case
rather than the exception.

**Migration 000040** adds `include_list_ids JSONB NULL` to `campaign_audiences`: the existing
HubSpot lists an audience attached with `include_list_ids` sends to directly, with no composed
master. NULL (every pre-existing row, and every single-master attach or compose) means the send
set is `platform_master_list_id` alone, so no backfill is needed. Like `built_in_portal_id` it is
appended LAST in `audienceCols`/`scanAudience` for the positional-scan reason, and bound in the
insert and update statements after it.

**Migration 000038** creates `keyword_insight_reports`, the saved-report store behind the
report-backed Microsoft keyword read (see
[Microsoft keyword insights](../architecture/microsoft-keyword-insights.md)). It is 000035's
mechanism on a SIBLING table rather than a `kind` column on `account_monitor_reports`, because the
key differs (a reporting WINDOW, not `days` — and `days` is in 000035's PRIMARY KEY with
`CHECK (days BETWEEN 7 AND 90)`, so adding a kind means replacing a primary key the N-1 binary's
`ON CONFLICT` names: a contract change, not an expansion), each half records the campaign scope it
was built for (`ready_campaign_ids` / `pending_campaign_ids`, `TEXT[]`), and the rows are a
different type. Key (project_id, platform, account_id, report_window), `report_window` CHECKed to
the seven-value window vocabulary; halves all-or-nothing by CHECK; `ready_rows` a JSON array.
A new table, so expand-only; no FK and no `requiredIndexes` entry, for 000035's reasons.
`KeywordReportRepo` is `AccountReportRepo` statement for statement — first mark wins,
Complete/Fail compare-and-set on `pending_report_id`, Fail never touches the ready half, empty
rows stored as `[]` — and reuses its window/date/failure-text helpers.

**Migration 000041** makes that store hold a second report KIND, `age_gender` (the Microsoft
age/gender audience read): an `age_gender_`-prefixed READY/PENDING/last-failure column set on the
SAME row, nullable with no default, with all-or-nothing and array CHECKs mirroring 000038's. Not a
`report_kind` discriminator, because that would have to join the primary key the N-1 binary's
`ON CONFLICT` infers — not expand-only. `KeywordReportRepo` now runs both kinds through generic
helpers (`getInsightReport`, `markInsightReportPending`, `completeInsightReport`,
`failInsightReport`, `scanInsightReport`) parameterised by an `insightReportStatements` set; the
keyword statements are byte-identical to 000038's, and the audience statements
(`audience_report_repo.go`, implementing `domain.AudienceReportRepository`) name only
`age_gender_` columns — pinned by `TestInsightReportKindsNeverShareColumns`, and live by
`TestLiveAudienceReportRoundTripAndKindSeparation` (a keyword report never reads back as an
audience report, neither kind's pending id completes or fails the other's, one kind's mark never
blocks the other's).

**Migration 000035** creates `account_monitor_reports`, the saved-report store behind the
report-backed account monitor (Microsoft; see
[Account-Monitor Endpoints](../architecture/account-monitor-endpoints.md#microsoft-a-report-backed-monitor)).
One row per (project_id, platform, account_id, days), with a READY half (the last finished
report, served while the next builds) and a PENDING half (a report building upstream); each
half is all-or-nothing by CHECK, and `ready_rows` must be a JSON array. A NEW table, so
expand-only and safe for the N-1 binary; no FK (connections are one table per provider) and
no `requiredIndexes` entry (its uniqueness is the PRIMARY KEY, not an index standing in for a
constraint). `AccountReportRepo` writes each half with one statement, and Complete/Fail are a
compare-and-set on `pending_report_id`, so a request that collected an older report cannot
clear a newer one's pending marker. A finished report with no rows is stored as `[]`, which
is "nothing served", not "no report". The down migration only discards cached platform data.

**Migration 000034** adds `as_user_id` to `twitter_ads_connections`: the promotable X handle
this connection's nullcast tweets are authored UNDER. It is on the CONNECTION rather than the
campaign because it answers an authorization question, and the campaign config is caller JSON —
the client's promotable-users lookup only says a handle is promotable by this AD ACCOUNT, which
on the shared LF system connection is true of every LF handle. NULLABLE and not backfilled,
and that is the compatibility guarantee rather than an omission: where the column is NULL the
dispatcher behaves exactly as it did before, so no existing connection starts refusing briefs it
used to accept. The reversal is silent in the same way — dropping the column keeps every create
working and only reopens the confused-deputy path, which is why the `.down.sql` says so. No
repository code changes with it: `connection_repo.go` builds its column list from
`provider.ConfigKeys()`, so the key added to `providerConfigKeys` flows through generically.

`TestDisconnectedProbeIsIndexed` binds it across all seven providers (it walks
`AllProviders()` rather than the paid-ads subset), and it is a PLAN assertion rather than a timing
one: the query returns the same answer indexed or not, so no correctness test can see the
difference. It runs `EXPLAIN` with `enable_seqscan = off` and fails on a surviving `Seq Scan`.
Turning seqscan off does not force an index to be used — it cannot be, if none applies — it
only removes the reason a usable index would be passed over on a table this small. Dropping the
six indexes turns all six sub-tests red with the plan printed, which is the revert-check.

The build-lease tests (`audience_lease_live_test.go`) are the same kind of claim and show why
a fake cannot substitute. The arbitration IS the index: eight goroutines call
`CreateAudienceForApprovedBrief` together and exactly one may get a row, which is only true
because PostgreSQL serialises them. They also need an APPROVED parent — `insertBrief` creates
a DRAFT, which `CreateAudienceForApprovedBrief` rejects with `ErrStaleApproval` before the
lease is ever consulted, so a test built on it would pass for the wrong reason and
`insertApprovedBrief` exists for that alone.

**`reconcileAmbiguousAudienceCommit` cannot be tested from `dbtest_test`, and its own live
test cannot import `dbtest` either — both for the same import cycle.** `dbtest.go` is a
non-test file that imports `internal/infrastructure/postgres` (production) to build its
fixtures, so `package postgres`'s own test files cannot import `dbtest` back (`go vet`
reports `import cycle not allowed in test` if one tries). The function is also unexported,
which rules out testing it from the external `dbtest_test` package regardless.
`audience_reconcile_live_test.go` (`package postgres`) works around both constraints at
once: it calls `Migrate` and `NewPool` directly — the same two calls `dbtest.Pool` makes
internally — rather than going through `dbtest`, giving it its own live pool with no import
of the `dbtest` package at all. It duplicates `dbtest.UniqueID`'s shape (name prefix + a
`crypto/rand` suffix) for the same reason `dbtest` uses that shape: the schema is shared and
never dropped between runs.

**Down migrations are covered by `TestLiveMigrationsGoDownAndUpAgain`, and what makes it
bind is the SNAPSHOT, not the walk.** The test steps down one version at a time and compares
the schema against a reference built by migrating a FRESH database UP to that version — the
strong form, pinning each down file as the exact inverse of its up rather than merely
asserting it did not error. A down-driven reference would execute the very files under test
and come back clean.

The snapshot's reach is therefore the test's reach, and each arm was added because the
previous shape could not see a real defect:

- Columns read `pg_attribute` with `format_type(atttypid, atttypmod)`, not
  `information_schema.columns`, whose `data_type` strips the modifier — `NUMERIC(14,2)` and
  `NUMERIC(14,3)` both render as bare `numeric`. `campaigns.budget_amount` is `NUMERIC(14,2)`,
  and a down restoring it at `(14,3)` once produced a byte-identical snapshot.
- Defaults join in from `pg_attrdef`, because a dropped DEFAULT changes every subsequent
  INSERT and the older query selected no default at all.
- Sequences read `pg_sequences` for the defining parameters, since none of increment, bounds,
  cache or cycle is observable through the table, column, index or constraint rows.
  `last_value` is deliberately excluded — it is a runtime position advanced by whatever rows
  a test inserted, so including it would make the snapshot depend on activity and fail on a
  correct down file.
- **Sequence OWNERSHIP joins in from `pg_depend` (`deptype = 'a'`), and the reasoning that
  once omitted it was wrong in the direction that disarms the test.** The omission was
  justified on the grounds that ownership is "carried by the column's DEFAULT expression",
  which the column arm already renders as `nextval('index_outbox_id_seq'::regclass)`. It is
  not. Postgres records `OWNED BY` as a separate `pg_depend` entry, wholly independent of the
  DEFAULT: `ALTER SEQUENCE ... OWNED BY NONE` and `OWNED BY <other column>` both leave the
  DEFAULT byte-identical, so the column arm renders the same string either way. Measured on
  PG16 — a down file reassigning `index_outbox_id_seq` to `index_outbox.object_id` passed the
  entire exact-inverse comparison. Ownership is what makes a serial sequence drop with its
  table, so a down file that detaches one leaves an orphan behind after a rollback. The join
  is a LEFT JOIN: a standalone `CREATE SEQUENCE` has no owning column, and an inner join
  would drop it from the snapshot and make an unremoved standalone sequence invisible.

The mutation site for this class is a DOWN file — `schemaAtVersion` builds its reference by
migrating up, so mutating an UP file moves both sides equally and proves nothing. It must
also be a down file that runs while the object still exists, and it must not perturb a LATER
step: detaching `index_outbox_id_seq` outright makes 000010's `DROP TABLE` stop cascading to
it, so the failure lands at version 10 for a different reason than the one under test.
Reassigning ownership to another column of the same table keeps the cascade and isolates the
property.

### Teardown runs on a bounded context (`CleanupContext`)

Every `t.Cleanup` in `dbtest` connects, drops or deletes, and each of those can block. On an
unbounded context a teardown CANNOT fail: if Postgres goes unreachable, or a
`DROP DATABASE ... WITH (FORCE)` waits behind another session, the cleanup blocks forever, its
own `t.Errorf` is never reached, and the package hangs to the suite-level timeout — which
reports a timeout in whatever test the runner happened to be in, naming neither the stall nor
the database left behind. The contract that a green run leaves nothing behind then has no
instrument.

`dbtest.CleanupContext()` returns a context bounded by `CleanupTimeout` (30s, matching the
pool-open budget). Its root is `context.Background()`, deliberately, and the reason is the
mirror of the deadline: teardown must not inherit the TEST's context, which is already
cancelled by the time `t.Cleanup` runs — a cleanup deriving from it would fail instantly
without dropping anything, which looks like a fix while leaving the rows behind. Elsewhere in
this repo, where teardown hangs off a live request context, the same property is spelled
`context.WithTimeout(context.WithoutCancel(ctx), …)`; `Background` is that spelling for work
with no parent.

All 10 cleanup-reachable sites take their context from this one helper, including
`restoreRequiredIndex`, which is reached from `t.Cleanup` in three tests and performs a drop,
a create and a catalog verification.

**One budget for the whole teardown, not one per database.** Per-database deadlines are
correct per database and wrong in aggregate: `TestLiveMigrationsGoDownAndUpAgain` provisions
one scratch database per migration version, so at 28 migrations a per-call cleanup allowed
~29 x 30s serially — about 14.5 minutes, past `go test`'s 10-minute default (the Makefile
sets no `-timeout`). The run then died at the opaque suite timeout, naming neither the
unreachable server nor the databases left behind. Bounding each step did not bound the
teardown. `scratchReaper` collects the names and drops them from ONE test-level cleanup under
ONE `CleanupContext`, with one reconnect rather than one per database, and names the databases actually
skipped (`names[i:]`, not the whole registered list) if the budget expires mid-reap.

`TestScratchReaperRegistersOneCleanupForEveryDatabase` pins the registration shape: a second
`scratchDatabases` call returns the SAME reaper, all 29 names accumulate in it, and its map
entry is gone afterwards (which only the helper's own cleanup can achieve). It deliberately
counts no cleanup invocations — an earlier arm did, through a counter the test incremented
itself, and was 1 by construction. One mutation survives and is recorded in the test's godoc:
registering the cleanup without calling `reap()` still passes, because the test drains the
synthetic names before the reap can dial a real server. Whether `reap()` drops anything is
pinned only by the live down-migration test.

**How strongly this is pinned:** `TestCleanupContextIsBoundedAndUncancelled` binds the
helper — reverting it to a bare `Background()` fails on the missing deadline, and deriving it
from a cancelled parent fails on both the `Err()` and `Done()` assertions. The CALL SITES are
pinned at the source only: reproducing the failure needs a wedged Postgres, and reverting the
helper to an unbounded context leaves the entire suite green (verified). That is weaker
evidence than a rendered failure and should not be read as equivalent.

### Brief and job repositories (`brief_repo_live_test.go`, `job_repo_live_test.go`)

`CreateBrief`, `ReplaceBrief`, `GetBrief`, `Approve`, `ArchiveBrief`, `CreateJob`, `GetJob`,
`UpdateJobStatus` and `FailStuckJobs` had never once been executed by PostgreSQL under test.
That is the gap the two files close, and it is the ONLY thing all nine shared — what stood in
for live coverage differed by repository, and neither substitute could have caught what the
other missed:

- **Briefs**: source-text assertions. `brief_repo_test.go` regexes the four write constants
  (checking, for instance, that each stamps an actor column in the same statement as its
  write) and exercises `scanBrief`. It never runs a statement.
- **Jobs**: neither. `job_repo_test.go` covers only the retention surface — that
  `terminalJobStatuses` matches the domain vocabulary, that `pruneTerminalJobsQuery` uses an
  allow-list rather than a negative predicate, and that `DefaultJobRetention` is
  conservative. Nothing in it touches `CreateJob`, `GetJob`, `UpdateJobStatus` or
  `FailStuckJobs`, whose only prior exercise was through service-level fakes.

So the brief statements were pinned as *text* and the job methods were pinned as *behaviour
against a fake*, and in both cases the question "does PostgreSQL accept this, against this
schema" went unasked.

What makes these worth running live is that **the two VERSION-GATED writes — `ReplaceBrief`
and `Approve` — have a failure mode invisible in their own statement text.** They are the only
methods that call `classifyNoRowTx`, and they need it because their gate matches no row whether
the brief is MISSING or merely STALE, both of which surface identically as `pgx.ErrNoRows`. The
classifier re-reads the table through the SAME transaction to decide which, so a dropped
`AND version=$n`, a transposed placeholder, or a classifier answering the wrong sentinel all
leave the regexes green while telling a client holding a stale ETag that their brief was
deleted.

The other two writes are shaped differently and are worth distinguishing, because assuming the
classifier is universal is how a reader ends up looking for it in the wrong place.
`CreateBrief` is an INSERT: it has no gate at all, and its only error mapping is
`isUniqueViolation` → `ErrConflict` on the partial unique `(project_id, event_slug, delivery_type, stage)`.
`ArchiveBrief` is a guarded UPDATE but is NOT version-gated — its guard is
`status <> 'archived'` — so a no-row result has one meaning and it maps straight to
`ErrNotFound` without consulting the classifier.

`ReplaceBrief` additionally has a second error arm the version gate cannot reach: renaming a
brief onto a slug another live brief holds raises 23505 rather than `ErrNoRows`, exiting
through `isUniqueViolation` instead of the classifier. Both of its arms are now driven.

Two further brief behaviours are pinned because nothing else could see them. `ReplaceBrief`
resets `status='draft'` and clears the approver, so edited copy cannot inherit a prior sign-off
and be dispatched as real spend — a replace that gated correctly but kept `status='approved'`
passes every version-gate assertion. And the actor columns are only distinguishable once they
DISAGREE: `CreateBrief` stamps the same actor into `created_by` and `updated_by` (`$11` twice),
so the round-trip test approves the brief with a second actor before reading back. Transposing
`&createdBy` and `&updatedBy` in `scanBrief` passes against a same-actor fixture and fails
against this one.

On the job side, `campaign_jobs.status` carries a CHECK constraint, so the status walk iterates
`model.AllJobStatuses` rather than a hand-copied list — the drift it guards is a status added
to the Go vocabulary but not to the constraint, which only the live column can reject. `GetJob`
is tenant-scoped by a JOIN through `campaign_briefs` because `campaign_jobs` has no
`project_id` of its own, so the join IS the tenant boundary. The two negative tests assert
SQLSTATE (`23503`, `23514`) via `pgconn.PgError` rather than `err != nil`, which would
otherwise be satisfied by a connection error and prove nothing about the constraint.

**`CreateJobForApprovedBrief` is the method the dispatch path actually calls**
(`orchestrator.go:921`), not the unconditional `CreateJob` the other fixtures use, and it is
covered separately for that reason. It opens a transaction, takes `SELECT ... FOR UPDATE` on
the brief, re-reads the CURRENT committed status and version, and refuses with
`ErrStaleApproval` unless both still match — closing the approve→dispatch TOCTOU race in which
a `ReplaceBrief` (back to `'draft'`, version+1) or `ArchiveBrief` commits between the
approver's read and the dispatch. What it protects is real ad spend, and none of it is
observable against a fake, which satisfies the check by construction. The lock is keyed on `(id, project_id)` (`lockApprovedBriefForJobQuery`, #534), so another
project naming the brief is refused with `ErrStaleApproval` even at the approved version. The
live test drives the draft, cross-project, stale-version, withdrawn-approval and absent-brief arms; each is revert-verified, and
the status and version halves of the guard are pinned independently.

**`FailStuckJobs` is table-wide, and that makes it a hazard to its neighbours.** It carries no
tenant or brief predicate, so it rewrites every aged queued/running row in the shared schema —
including the 72-hour queued and running rows `TestLivePruneTerminalJobsSparesEveryNonTerminalRow`
seeds and asserts survive its prune. Flipping those to `failed` makes them terminal, and a
terminal aged row is exactly what that test's prune then deletes. The two do not collide today
because both run serially and each seeds and acts on its rows within its own body.

Be precise about what does NOT make them collide, since the tempting version of that sentence
is wrong in the same way an earlier claim in this bundle was: the `t.Parallel` calls already in
this package (`migrate_down_live_test.go`) cannot cause the interleaving, because Go resumes
top-level parallel tests only after every serial test has finished — the same semantics
recorded for `connect_redaction_test.go` below. Parallelising the retention test alone would
not do it either. BOTH tests would have to opt in.

That is still a guarantee resting on a scheduling property neither test states, so the sweep
test does not lean on it: it deletes every job it creates in a `t.Cleanup` registered BEFORE
the first insert — before, so a `t.Fatalf` from any later insert cannot unwind past a cleanup
that does not yet exist. Anything added here that ages a non-terminal row owes the same
cleanup.

## Redacting a DSN-bearing error (`SafeDSNErr` / `SafeDSNErrFor`)

Every failure in `dbtest` prints to a CI log, and pgx builds its errors out of the parsed
DSN: `*pgconn.ConnectError` formats ``failed to connect to `user=%s database=%s` `` straight
from the `Config`. A `%v` on any connect arm therefore puts the configured credential into
the build log. The package renders those errors through one of two helpers instead.

The implementation lives in package `postgres` (`dsnredact.go`), not here. It moved when the
same leak was found on `Migrate`'s own error paths (#178, below): the reasoning was never
test-only. `dbtest`'s two helpers are now one-line delegations that supply
`TEST_DATABASE_URL` as the source name. The production boundaries supply no variable name at
all — they render "the database DSN" (`dsnSourceDescription`), because `Migrate` and `NewPool`
are each handed a `dsn`
string and are told nothing about where the caller read it: the service reads `DATABASE_URL`,
the harness reads `TEST_DATABASE_URL` and then rewrites it for the scratch path. A caller
that knows the name adds it in its own wrapping (`migrate TEST_DATABASE_URL: …`). Everything
in this section about WHICH secret a call is compared against is unchanged by that move.

It landed in `internal/infrastructure/postgres` rather than in `pkg/redact`, whose package
doc states the one-implementation rule it is obeying, because it is not URL redaction: it
parses the DSN with `pgconn.ParseConfig` to learn what the configured identifiers ARE, and
`pkg/redact` imports only `net/url` and `strings`. Moving it there would put a driver
dependency into the package every other redaction site depends on. `redact.URLUserinfo` is
still the backstop it runs on the surviving text — but the identifier comparison is made
against the RAW text as well as the backstop's output, for the reason below.

The two differ only in WHICH secret they compare against, and that is the whole of the
contract:

* `SafeDSNErr(err)` compares against the ENVIRONMENT's `DSN()`. Correct only where the
  failing call used the environment's DSN.
* `SafeDSNErrFor(dsn, err)` compares against an EXPLICIT DSN. Required wherever the calling
  function was handed one.

### The backstop can destroy the token the comparison is looking for (#178)

`SafeDSNErr` ran `redact.URLUserinfo` first and compared the configured identifiers against
its OUTPUT. That order is wrong in one direction and the direction matters: the backstop is
URL-shaped and destructive on prose, so it can erase the very substring the comparison exists
to find, and the comparison then reports no match on text that still names the identifier.

`redact.URLUserinfo` rewrites everything up to the last pre-query `@` as `***@` and truncates
at `?`. Any configured identifier containing `@` or `?` is therefore unfindable after it runs.
This is not hypothetical: **Azure Database for PostgreSQL issues usernames shaped
`user@servername`**. With `cfg.User = "svc@pgsrv"`, PostgreSQL's 28P01 reads `password
authentication failed for user "svc@pgsrv"`; the backstop turns that into `***@pgsrv"`, the
comparison against `svc@pgsrv` misses, and the line is returned — with the SERVER half of the
credential intact.

The fix compares against both: `dsnIdentifiersPresent(dsn, raw) || dsnIdentifiersPresent(dsn,
msg)`. Raw first, so a destroyed token is still caught; the redacted text is still compared
because the backstop can also CREATE a match the raw text does not have. Neither comparison
subsumes the other, which is why both run rather than one replacing the other.
`TestSafeDSNErrWithholdsAnAtShapedUsername` pins it, and asserts the fault kind survives too —
the failing behaviour also omitted the username entirely, so an assertion that only checked
for absence would have passed on the broken code.

### A SQLSTATE is checked for shape before it is concatenated (#178)

`dsnFaultKind` appends `sqlstate=` + `pgErr.Code` to a message that reaches a log line. The
code is server-controlled text, and nothing guaranteed it was five alphanumerics: a hostile or
corrupt value carrying a newline would forge a second log record. `isSQLState` gates it — a
SHAPE check (length 5, `[0-9A-Z]`), deliberately not a membership check against the published
class list, because a valid code this service has never heard of must still be reportable. It
is hand-written rather than a regexp because it runs on an error path.
`TestDSNFaultKindRejectsAHostileSQLState` carries the injection case plus the near-misses
(four characters, six, empty, lowercase, embedded space) and a positive control.

**A redactor call is not evidence of redaction.** The leak that opened LFXV2-2643 survived
five review rounds with a redactor plainly present at the leaking line: `connectAndMigrate`
called `SafeDSNErr` while holding an explicit `dsn`. On the scratch path those DSNs differ —
`freshDatabase` rewrites `TEST_DATABASE_URL` with a new database name — so the comparison
cleared the message against the wrong string and the scratch database name printed in full.
The same seam recurred at `newMigrator`, which is likewise handed an explicit `dsn`. When
reviewing one of these sites the question is never "is a redactor called", it is "which
secret was it handed".

`TestNoConnectSiteRendersItsErrorRaw` pins both questions from the AST. It asks (1) whether
each DSN-bearing call's error reaches a `t.Fatalf`/`t.Errorf` through a redactor rather than
raw, and (2) whether the redactor compares against the DSN that call actually USED. Question 2
is what catches the wrong-DSN seam, which question 1 cannot see.

The expected DSN in question 2 is read from the **call's own argument**, not from any
parameter name. An earlier version keyed it on a parameter literally spelled `dsn`, which is a
claim about spelling and failed the same way the spelling-based version of the raw-argument
check had already failed: renaming `newMigrator`'s parameter to `databaseURL` and reverting its
formatter to `SafeDSNErr` removed the function from consideration entirely, and the regression
passed. Which argument carries the DSN is stated per callee — every entry in `dsnCalls` takes
it last, `withDatabase` takes it first — because guessing "the last argument" resolved
`withDatabase(dbtest.DSN(), name)` to the database *name* and reported a correct call as
mispaired.

A call that used the environment's `DSN()` is satisfied by either redactor; a call that used
anything else requires `SafeDSNErrFor` handed that same value. Which identifiers hold a live DSN is likewise computed by DATA FLOW, not by spelling:
`dsnCarriers` seeds from `DSN()` calls and from the string parameters of functions that
themselves perform a DSN-bearing call, then propagates through assignment. The name-based
version it replaces missed `databaseURL := dbtest.DSN()` aliased into `withDatabase`, and a
raw `%v` of that call's error passed the guard.

The whole guard is parsed rather than line-scanned because two earlier window-based versions
each missed a site. Its mutation coverage is recorded in the test's own doc comment — six
mutations, three of which turned on spelling, which is why nothing in this guard asks what an
identifier is called.

Its self-tests are counted separately, and the second exists because of a real bypass: a bare
`pairChecked == 0` check stayed nonzero via `schemaObjects` while the explicit-DSN sites
disappeared. `explicitPairs == 0` fails independently, so the sites the seam actually lives on
cannot silently stop being inspected. A guard that checks nothing passes for the same reason a
correct one does.

Both instruments are honest about their strength. The source guard is **weaker** than a
rendered-output assertion: the four `pgx.Connect` sites fire only when a live database dies
mid-run, which no unit test can arrange, so reverting one to `%v` leaves every behavioural
test green. It pins them at the source because that is the only option there — not because
source-level evidence is equivalent.

### The migrator's METHODS are DSN-bearing too

`golang-migrate` holds the DSN inside its driver and reconnects through `database/sql`, so
`m.Up()`, `m.Steps()`, `m.Migrate()` and `m.Version()` can each surface pgx's
`*pgconn.ConnectError` — the same error the initial connect sites redact. Seven `%v` sites in
`migrate_down_live_test.go` rendered those raw. Measured against a closed port, the driver
produced:

```
failed to connect to `user=leakuser database=leakdb`: 127.0.0.1:1 (127.0.0.1): dial error: ...
```

so the credential this PR exists to withhold was being printed by the file that pins the
withholding. All seven now use `SafeDSNErrFor(dsn, err)`.

The original guard could not see them: its call set listed only functions that TAKE a DSN as
an argument, and a migrator method takes none — the DSN is in the receiver. It now records the
DSN each `newMigrator` call was handed alongside the variable it bound, so a method call on
that receiver both counts as DSN-bearing AND has an expected DSN for the pairing question.

Recording the DSN rather than a bare "this is a migrator" flag is the load-bearing part. A
first version tracked only membership, so `want` stayed empty for every migrator site and the
pairing check was skipped entirely — swapping `SafeDSNErrFor(dsn, err)` for `SafeDSNErr(err)`
on `m.Up()` passed the guard even though it compares against the environment DSN instead of
the scratch one. Inspected surface went from 6 formatting calls to 15, and pairings from 6
(3 explicit) to 15 (12 explicit). This is the same lesson as the wrong-DSN
seam one level up: **a redactor being present and abundant in a file says nothing about
whether a specific site applies it.** There were 34 correct `SafeDSNErrFor` calls in that file
while these seven leaked.

By contrast, `Exec` failures on an ALREADY-ESTABLISHED connection carry no DSN — they are
server-side `*pgconn.PgError` values. Verified by rendering: `CREATE DATABASE`, `DROP DATABASE`
and syntax failures produce `ERROR: ... (SQLSTATE ...)` and nothing else. Those sites keep `%v`
deliberately; redacting them would cost the diagnosis for no gain.

### Withholding is bounded by word boundaries, not substrings

`dsnIdentifiersPresent` withholds a message that reproduces the DSN's password, user,
database or host. Matching that on a raw `strings.Contains` broke the other half of the
contract — diagnosability — in exactly the configuration the helper protects. CI's
`TEST_DATABASE_URL` uses the user and password `postgres`, which is a substring of
`postgresql`, so ordinary protocol prose naming no credential at all
(`unsupported postgresql wire protocol version 2`) was replaced wholesale by the withhold
sentinel.

A credential is reproduced when a message names it as a VALUE — `user=postgres`,
`role "postgres"` — and in every such form the identifier is bounded by a non-word byte.
An embedding inside a longer word is a different token and reproduces nothing. `namesIdentifier`
matches on that boundary, case-insensitively because Postgres folds unquoted identifiers to
lower case. It scans rather than compiling a regexp: the identifier is arbitrary
operator-supplied text and a DSN field is exactly the kind of value that carries regexp
metacharacters. The scan advances one byte per attempt, so an embedded occurrence cannot
mask a genuine bounded echo later in the same message.

`TestSafeDSNErrDoesNotOverMatchEmbeddedIdentifiers` asserts both directions against the CI
DSN — the driver's real message shapes must be withheld, the protocol prose must survive.
Only asserting the first would be satisfied by a helper that withholds everything.

### Every host in the DSN counts, not just the first

`pgconn.ParseConfig` puts only the FIRST host in `Config.Host`; a comma-separated multi-host
DSN parses its remaining hosts into `Config.Fallbacks`. pgx dials each in turn and names the
one that failed, using `originalHostname` — the host as written in the DSN. Comparing against
`Config.Host` alone therefore cleared any error naming only a secondary host, and it printed
verbatim.

`dsnIdentifiersPresent` appends every `fb.Host` to the compared set. The fallbacks also carry
per-host user/password/database, but pgx copies those from the top-level config for each
entry, so the host is the only field that adds anything.

`TestSafeDSNErrWithholdsFallbackHosts` asserts the primary AND both fallbacks are withheld —
asserting only the fallbacks would be satisfied by a fix that replaced `Config.Host` instead
of adding to it — and that a message naming no host in the DSN still keeps its text.

### A regression test must not pass for the wrong reason

`TestConnectAndMigrateWithholdsTheExplicitDSN` renders a real failure and asserts the probe's
identifiers are absent. Because the host is one of the four compared fields, a probe sharing
a host with `TEST_DATABASE_URL` makes redaction fire on the host ALONE, and the test stays
green with the fix reverted. Picking an unusual loopback address does not settle it: the
harness contract constrains `TEST_DATABASE_URL` no further than "a database this package may
freely modify", so a developer may legitimately point it at that address.

The probe host is `dbtest-probe.invalid` (RFC 2606, permanently non-resolvable), but that
alone was not enough and review caught why: an unresolvable host only rules out a harness that
WORKS, and it says nothing about the other three compared fields. A harness legitimately using
the user `probeuser` or the database `probedb` still made a reverted fix withhold on that
shared field and pass for the wrong reason — verified by pointing `TEST_DATABASE_URL` at a real
database owned by `probeuser`.

So the test PINS `TEST_DATABASE_URL` with `t.Setenv` to a fixture sharing nothing with the
probe. That removes the environment from the question rather than arguing about which values it
could plausibly hold, and it retires the residual case this page previously recorded as a known
limit. With the fix reverted the test now fails under every value tried: unset, a harness
sharing the probe's user, one sharing its database, and the probe's own DSN verbatim.

The cost is `t.Parallel`, and nothing else. Go runs top-level parallel tests only after every
serial test finishes, so the `Setenv` window cannot overlap the parallel readers of `DSN()`.

Two superseded arguments against that pin are on the record, and both are wrong — noted here
so a later change does not undo the fix by reviving either:

* *"Pinning the host is enough."* It is not. An unresolvable host only rules out a harness that
  WORKS; user, password and database are compared too, and a harness legitimately using
  `probeuser` or `probedb` still made a reverted fix pass for the wrong reason.
* *"A serial `t.Setenv` races the parallel readers of `DSN()`."* It does not. Go runs top-level
  parallel tests only after every serial test finishes — measured at zero overlaps, and the
  reason `TestSafeDSNErrReadsTheConfiguredDSN` is correct under the same pattern.

The pin costs that one test's parallelism and buys independence from every possible value of
`TEST_DATABASE_URL`.

### `Migrate` redacts at the boundary, not at the leaking line (#178)

The production path had the same defect the test path was fixed for, and it had it in two
places at once. `Migrate` returned `fmt.Errorf("init migrator: %w", err)` around
`migrate.NewWithSourceInstance`, whose `*url.Error` carries the WHOLE DSN including the
password; and it returned `checkNoInvalidIndexes`'s and `m.Up()`'s connect failures bare,
each of which carries ``failed to connect to `user=… database=…` ``. `container.go` logs
that error at startup and again on every background retry.

The fix wraps the one exported entry point — `Migrate` calls `runMigrations` and passes the
result through `redactMigrateErr` — rather than repairing each site. Three reasons, in order
of weight: the leak is not one site, so a site-by-site fix leaves the next site added
unguarded; `dsn` is given only to `Migrate`, so a boundary fix is the only one that keeps it
from needing to reach a logging caller; and the sites differ in error TYPE but not in what
must be withheld.

Two parts of the design are load-bearing and easy to undo:

* **The `*url.Error`'s cause is DISCARDED, not unwrapped.** Unwrapping removes the `URL`
  field and looks like the fix, but `net/url`'s causes QUOTE the fragment they choked on, and
  that fragment can be part of the password: `…:s3cret%zzpw@…` yields
  `invalid URL escape "%zz"`. `TestMigrateDoesNotLeakTheDSNOnAnUnparseableURL` chooses its
  password so that this half-fix fails it, and also asserts the `*url.Error` is no longer
  reachable through `errors.As` — a caller that fishes a cause out of the chain and logs it
  is the shape the defect had in the first place.
* **Every other error keeps `Unwrap()`.** `container.go` classifies with
  `IsPermanentMigrationErr`, which is `errors.As` on `migrate.ErrDirty` plus `errors.Is` on
  the three index sentinels. Break the chain and a permanent failure reads as transient and
  the pod 503-loops on a schema no retry can fix.

The index sentinels — `ErrInvalidIndex`, `ErrMissingRequiredIndex`,
`ErrRequiredIndexMismatch` — pass through `redactMigrateErr` untouched, with no identifier
comparison. Their text is this package's own, built from the catalog: the index names and the
`CREATE INDEX` an operator has to run. Comparing it against the DSN would withhold the
remediation from any deployment whose database is named after a table it indexes, which is a
realistic naming. The split is safe only because the connect failures that CAN carry
identifiers are deliberately not wrapped in those sentinels — `checkNoInvalidIndexes` keeps a
connect failure retryable and unwrapped — so nothing reaches the passthrough by that route.

**Check this before adding a fourth exemption: the test is `errors.Is`, so an exemption
covers the WHOLE CHAIN.** Anything wrapped ABOVE an exempt sentinel escapes redaction too,
including text a future caller adds. For the three index sentinels that is intended — the
wrapping text is package-composed remediation DDL. For `errDSNNotURLScheme` the argument is
that it carries no dynamic text, and that is a property of its CALL SITES (`pool.go:1058`
returns it bare), not of the sentinel itself: wrapping a DSN-bearing message around it at any
future site would leak through an exemption that still looks correct where it is written.
`TestDSNNotURLSchemeIsReturnedBare` pins the call site rather than the sentinel, which is the
half that can actually change.

**`errDSNNotURLScheme` joins them, and missing it was a self-censoring bug.** `pgxURL`'s
rejection used to be a `fmt.Errorf` literal, so it went through the comparison like driver
prose. It is package-authored constant text — it names `DATABASE_URL` and the two schemes
that are accepted — but the DSN that provokes it is a KEYWORD DSN, and a keyword DSN's user
and database are exactly what `pgconn.ParseConfig` extracts. On the commonest one,
`user=postgres dbname=postgres`, the literal `postgres://` inside the message is a bounded
match for `cfg.User`, so the one error that tells an operator their DSN is the wrong SHAPE
was the one most certain to replace itself with the withhold sentinel. It is now a sentinel
`var`, exempt on exactly the argument written for the index sentinels, and
`TestMigrateKeepsItsOwnWrongSchemeRejection` pins both halves: the shape diagnostic survives,
and the password in that keyword DSN still does not appear. Unreachable from the service —
`container.go:477` gates on `ValidateMigrationDSN` first — but reachable from every direct
`postgres.Migrate` caller, and `dbtest` is one today.

**When the comparison DOES withhold, the fault's KIND still goes out.** The wholesale
replacement is deliberate (see above), but a bare sentinel leaves nothing to act on, and the
case is not hypothetical: a failing `m.Up()` is wrapped `apply migrations: %w` and its server
text goes through the same comparison, so on a deployment whose database is named after a
table it migrates — `relation "campaigns" already exists` on a database named `campaigns` —
the operator got the sentinel and nothing else. `dsnFaultKind` appends `error_class=` and,
for a `*pgconn.PgError`, `sqlstate=`. Neither can reproduce an identifier: the class is fixed
at compile time and a SQLSTATE is five characters from a closed set. This is the split
`probeErrAttrs` already made for the index probe's warnings.

The classes are named explicitly by `errors.As` against a short allowlist — `*pgconn.PgError`,
`*pgconn.ConnectError`, `*pgconn.ParseConfigError` — rather than printed with `%T`, and both
`%T` forms were rendered before that was settled. `%T` on the error itself says
`*fmt.wrapError`, because everything reaching here has been wrapped for context; `%T` on its
root cause says `*errors.joinError`, because pgx joins its per-host dial failures. An
unrecognised error contributes nothing, which is how an allowlist declines.

**The issue's own reachability claim did not survive a probe, and the correction matters.**
#178 reports the password reaching the pod log through container boot. It does not:
`ValidateMigrationDSN` runs unconditionally at `container.go:477`, before `initDatabase` ever
calls `Migrate`, and it rejects every parse-failure shape with `dsnParseError`'s static text.
A 14-shape probe found no DSN that clears that gate and then hits a `*url.Error` inside
`Migrate`. The password arm is reachable only for a caller that invokes `postgres.Migrate`
without the gate — the live tests do exactly that, and so would any future caller. What the
pod log DOES receive is the second arm: the username and database name, on every connect
failure, at startup and on every retry. By `pkg/redact`'s own contract those are half a
credential, so the defect is real; the arm is not the one the issue names.

**Redacting at a boundary creates a double-redaction hazard in callers that were already
redacting, and here it was destructive rather than merely redundant.** `dbtest`'s
`connectAndMigrate` wrapped `Migrate`'s error in `SafeDSNErrFor` — correct before the fix,
wrong after it, and its two regression pins went red and said so. A second pass cannot be a
no-op, for two reasons that are both consequences of the first pass doing its job: the
`*url.Error` has been DISCARDED from the chain, so the second pass can no longer tell a parse
failure from a connect failure and reports the wrong one; and when the DSN does not parse,
`dsnIdentifiersPresent` has nothing to compare against and withholds unconditionally, so an
already-safe, specific message is replaced by the generic sentinel. The fix is for the caller
to stop redacting — `Migrate`'s error is safe by construction. The general rule:
when redaction moves to a boundary, every caller that was redacting that boundary's error is
part of the change, and "it is still safe" is not enough — a second pass degrades the
message even when it cannot leak.

### `NewPool` is held to the same boundary, because it is `Migrate`'s nearest sibling (#178)

Fixing `Migrate` alone would have left the leak open on the arm a pod meets more often.
`NewPool` is in the same file, takes the same `dsn` string, and `container.go` calls the two
of them seventeen lines apart on the same startup path — `postgres.NewPool(ctx, dsn)` at
`initDatabase`, then `migrateDone <- postgres.Migrate(dsn)` — wrapping and propagating both
to a logging caller. Its connect and ping arms returned `fmt.Errorf("…: %w", err)` bare, and
a probe against pgx v5.9.2 rendered exactly the template this section is about:
``ping database: failed to connect to `user=… database=…` ``. Migrations run once; a
database that is not up yet fails the ping on every restart, so this was the higher-frequency
half of the same defect.

Both arms now go through `newSafeDSNError`, the wrapper `redactMigrateErr` was factored down
to so the two boundaries cannot drift about what "redacted" means. The arm labels — `open
pgx pool:`, `ping database:` — survive, because an operator still has to tell the two apart;
only the driver's prose is replaced.

**The `ParseConfig` arm is deliberately NOT routed through it.** It already returns
`dsnParseError`, whose `Error()` is a static `invalid DATABASE_URL (redacted; …)` and which
names the variable an operator has to go and fix. Redacting it a second time would swap that
for the generic "does not parse as a URL" sentinel and say less, for no gain — both are
already DSN-free. This is the double-redaction hazard above, met inside a single function
rather than across a call, and `TestNewPoolDoesNotDoubleRedactTheParseArm` is the pin,
because collapsing the three arms into one wrapper is the tidying-up a later reader is most
likely to attempt.

`dbtest.connectAndMigrate`'s `NewPool` arm therefore stops redacting too, exactly as its
`Migrate` arm did — the general rule above applied to this change rather than restated. That
arm is still not reachable from the suite (`Migrate` connects first, so an unreachable DSN
fails on the arm above), which is why the redaction it depends on is pinned in package
`postgres` by `TestNewPoolDoesNotLeakIdentifiersWhenThePingFails` rather than here.

### A test that reads a credentials column reports length and digest, never the value (#161)

The redaction rules above are about errors the SERVICE renders. The same discipline binds a
test's own failure message once the value it is comparing was `SELECT`ed out of a credentials
column: `t.Errorf("... = %q", blob)` puts that column's bytes into the build log, and a build
log is not a more private place than a pod log. The standard is `dbtest.BlobDigest(blob)` on
both sides of the comparison — one exported helper rather than a digest written out at each
site, so `credential_roundtrip_live_test.go` and `connection_live_test.go` cannot drift apart
about what "safe to print" means, for the reason `SafeDSNErr` is exported.

**The digest is KEYED, and that is the point of the helper (#178).** `BlobDigest` renders
`"%d bytes hmac[:8]=%x"` — the length, and the first eight bytes of an HMAC-SHA-256 under
`blobDigestKey`, a 32-byte key generated once per test process from `crypto/rand` and never
printed. An unkeyed digest beside an exact byte length is an offline verification oracle:
anyone holding the log line hashes each candidate of that length and compares. **Truncation
does not close that**, and the review round that landed this helper first claimed it did — a
wrong guess collides in eight bytes with probability 2^-64, so a match still confirms the
secret, and truncation only starts to help once the guess space approaches 2^64, which is not
the low-entropy case. (The same text called eight bytes 2^64 of collision resistance; the
birthday bound is 2^32 and 2^64 is the preimage figure.) The HMAC is what closes it: equal
inputs still render equal inside the run that printed them, which is all any call site needs —
every one renders both operands into ONE failure message — and the line cannot be recomputed
offline. Two of the four call sites digest decrypted PLAINTEXT, which is why this is not
cosmetic. Eight bytes is still what gets printed, because a failure message only has to tell
two blobs apart. `TestBlobDigestReportsShapeNotValue` (`dbtest_test.go`) pins the properties —
the bytes never appear, the length survives, the hex is 16 characters, and the printed digest
is not the plain SHA-256 of the input, so a revert to `sha256.Sum256` fails rather than merely
renaming a label — because the live tests SKIP without `TEST_DATABASE_URL` and would otherwise
give the rendering no runtime coverage at all.

Two things this is NOT. It is not a claim that the fixture is sensitive: the stored value is
the literal `ciphertext-v2`, so printing it today leaks nothing. The rule is written about the
SHAPE of what reaches a log, as elsewhere in the repo, because the concrete risk is that this
test is what the next credential test's author copies. And it is not satisfied by length
alone: the losing rotation's `ciphertext-v3` is the SAME length as `ciphertext-v2` — exactly
the mismatch the assertion exists to catch — so a lengths-only message would trade the leak
for a test that fails without saying why. Hence both.

The boundary is a value read back out of Postgres. A test that prints a credential-shaped
literal it wrote into an in-memory fake (`internal/dispatch/credcache_test.go`,
`internal/bootstrap/sysacct_test.go`, `cmd/verify-metrics/main_test.go`) is a different
category and is not covered: the test supplied that string itself, and the log learns nothing
the source file does not already say.

## `CreateAudienceForApprovedBrief`'s ambiguous-commit path

A `tx.Commit(ctx)` failure does not prove PostgreSQL rolled back — the server can commit the
row before the client's acknowledgement of the commit itself is lost (a dropped connection,
a timeout on the ack). If that happens here, the INSERT's `building` row is real and holds
the `(brief_id, platform)` build lease (migration 000018) — but `CreateAudienceForApprovedBrief`
returns `nil` for the created row on this path, so the service layer's `releaseUnstartedClaim`
(`internal/service/audience_build.go`) has no row to call `UpdateAudience` on. Nothing would
ever release that lease.

`reconcileAmbiguousAudienceCommit` closes the gap directly in the repo, using the row the
INSERT's `RETURNING` clause already observed inside the (possibly-rolled-back) transaction:
a bounded (`ambiguousCommitReconcileTimeout = 5s`), detached (`context.WithoutCancel`)
`UPDATE ... WHERE id=$1 AND brief_id=$2 AND project_id=$3 AND status='building'` that moves
the row to `failed`.

**The predicate is the status, NOT the version.** A version predicate does not enforce the
do-not-downgrade invariant it looks like it enforces: a concurrent `PATCH` that edits some
other field while leaving the status at `building` still bumps `version`, so the UPDATE
would match zero rows, report no error, and abandon the row holding the lease forever.
Predicating on `status='building'` closes that hole and makes the write idempotent under
retry. The *write* is one statement rather than a SELECT-then-UPDATE for the same reason — a
status read taken before the write is a TOCTOU window, and it could only add a failure mode on
a path that runs precisely when the connection is already known to be unreliable. (The
classification read described below is not that read: it runs only after the write declined to
match, it decides nothing about what to write, and every one of its failure modes falls through
to another attempt rather than to an early return.) The tenant
columns match `UpdateAudience`'s predicate; `id` alone would be correct (it is the primary
key) but every other write to this table carries the tenant scope.

**A zero-row UPDATE does not settle the question, so it retries.** Three of the four outcomes
are self-evident from the write alone: `building` ⇒ 1 row (released, the point of the
function); `built`/`failed` ⇒ 0 rows plus a visible row (a stable end state, left untouched).
The fourth — 0 rows and no visible row — has two readings, and the write cannot tell them
apart. The commit whose result was never received may still be IN PROGRESS: the reconcile runs
on a different pooled connection, so it takes its own snapshot, and under READ COMMITTED a row
inserted by a not-yet-committed transaction is *invisible*, not locked. The UPDATE does not
block on it; it matches nothing and returns. Milliseconds later the commit lands and the row
is there in `building`, holding the lease — the exact case the function exists for, missed by
the function. So that one outcome is retried (`ambiguousCommitReconcileAttempts = 7`, 25ms
doubling to a 500ms cap: 25+50+100+200+400+500 = 1275ms in total) while a row observed in a
terminal state settles immediately. N attempts sleep N-1 times, so the count is one more than
the number of delays — it was 6, which spans 775ms and never reaches the documented cap at all.
`TestAmbiguousCommitReconcileScheduleSpans` now derives the sum from the three constants so the
prose cannot drift from them again. The attempt cap rather than the 5s timeout is what normally ends the loop, and it
is there to bound the cost on the path where nothing is wrong: retrying to the timeout would
add five seconds to every genuinely-rolled-back commit, which during a database outage means
every failing request holding its goroutine five times longer.

**Each attempt runs the release TWICE before reporting the row absent.** Observing `building`
from the classifying SELECT after a zero-row UPDATE is not a contradiction — the two statements
run on separately-pooled connections with their own snapshots, so it means the row became
visible *between* them and the UPDATE merely ran too early. An immediate second pass settles it.
Without that pass the attempt returns "not seen", which is harmless on any attempt that has a
successor and is not harmless on the LAST one (or when the reconcile context is already done):
there a row this process had just CONFIRMED holding the lease got abandoned to the manual
escape hatch. `tryReleaseAudienceBuildLease` therefore returns a tri-state —
`audienceReconcileUnseen` / `Settled` / `Held` — rather than a bool, and only `Unseen` is worth
waiting on.

**An attempt's ERROR paths carry what that attempt already observed.** Both error returns handed
back `audienceReconcileUnseen` — the zero value — which reintroduced the same collapse through
the back door: once the first pass has read the row as `building`, this process KNOWS the lease
is held, and a second-pass query failing afterwards does not unlearn it. The retry loop's
`confirmedHeld` stayed false, so a confirmed stranded lease was logged at warn in the hedged
"if the commit did land" wording. The attempt now promotes its unsettled outcome to `Held` the
moment it observes `building`, and never demotes: absence is evidence only until the row is
seen. A FIRST-pass failure still reports `Unseen`, because it observed nothing.

`tryReleaseAudienceBuildLease` takes an `audienceReconcileDB` interface (`Exec`/`QueryRow`,
satisfied by `*Pool`) so both of those paths are unit-testable. They have to be: reaching them
requires the row to become visible in the microseconds *between* an attempt's two statements,
which nothing can schedule into against a live database — the live tests say as much.

Giving up after the last attempt logs at **warn** *when no attempt ever saw the row*, and at
**error** when one did. The two endings are different events and collapsing them was the defect:
"never saw a row" is the overwhelmingly likely reading — the commit really did roll back, which
is what "no row" means every other time — and an error on every rolled-back commit is an error
nobody reads. "Saw the row, still `building`" is a lease this process knows is held, that no
automatic path will release (migration 000018's escape hatch is deliberately manual, since the
row may own real HubSpot lists), so it is an error and its wording states the fact instead of
hedging with the other case's "if the commit did land". `reportUnreconciledAudience` owns that
choice and is pinned by
`TestReportUnreconciledAudience_SeparatesAConfirmedHeldLeaseFromAProbableRollback` — a plain
unit test, because reaching `Held` through the database would need the row to become visible in
the microseconds between one attempt's two statements, on the last attempt, which nothing can
schedule into. The outcomes that *are* reachable are pinned live by
`TestTryReleaseAudienceBuildLease_ClassifiesEachOutcome`.

The whole path is otherwise best-effort and log-only, matching `releaseUnstartedClaim`'s error
handling for the same reason: the caller is already returning an error from
`CreateAudienceForApprovedBrief` and has no better path to report a second failure on top of the
first.

## ReleaseAudienceBuildLease is unversioned on purpose

`AudienceRepo.ReleaseAudienceBuildLease` shares its statement with the reconcile above and
exists so the service layer's `releaseUnstartedClaim` stops routing through `UpdateAudience`.
`UpdateAudience` is version-gated, and the version is exactly the wrong thing to gate a release
on: a concurrent `PATCH` that leaves the row `building` while changing another field still bumps
it, so the release returns `ErrPreconditionFailed` and the row stays `building` **forever** —
the identical bug the reconcile's status predicate was written to avoid, reintroduced one layer
up. Gating on `status='building'` instead makes the condition that decides the outcome the same
statement that performs it, and makes the call idempotent under retry: a row already `failed`,
already `built`, or gone matches nothing and returns `nil` rather than an error.

## `ReplaceCampaign`'s commit errors: confirmed rollback vs lost acknowledgement (PR #309)

`classifyCommitErr` splits a failed `tx.Commit` in `ReplaceCampaign` in two. If the server
answered with an error (a `*pgconn.PgError`, such as a deferred constraint or trigger raising, or
`pgx.ErrTxCommitRollback`), the rollback is confirmed: a definite error with no sentinel. The
exception is a PgError whose SQLSTATE itself leaves the outcome open (`commitOutcomeUnknownState`):
08007 `transaction_resolution_unknown`, 40003 `statement_completion_unknown`, the rest of the
connection-exception class 08 (it describes the connection, not the transaction), and 57P01/57P02
(the server shutting down around the COMMIT). Those count as unknown, since erring that way costs
a reconciliation and never a wrong answer. `TestClassifyCommitErr` pins the table. Any other failure (a
broken connection, an I/O error, the context ending while the answer is awaited) means the
acknowledgement was lost and the server may have committed; that is wrapped in
`domain.ErrWriteOutcomeUnknown`, the hazard `reconcileAmbiguousAudienceCommit` handles for
audiences. Errors before the commit (begin, the guarded UPDATE, the 404/412 classification, the
outbox insert) are definite rollbacks and never carry it. The Meta ad-set lever reconciles on the
sentinel, on the claimed connection or after releasing and re-taking the claim, never through a
second pooled connection beside the claim. Every other caller's handling is unchanged.
`TestLiveReplaceCampaignCommitErrorClasses` pins both classes with deferred triggers scoped to its
own rows: a raise for the confirmed rollback, and a slow commit under a short deadline for the
lost acknowledgement.

That transaction's OPENING statement is `lockBriefRowForReplaceQuery` on the parent brief,
unconditionally — the same ROW lock `lockBriefForAssetWriteQuery` takes, with the same
`(id, project_id)` predicate (#534). Until 000056 it was keyed on `brief_id` alone, because
`campaigns`' FK was on `id` alone and a `project_id` predicate could then match nothing on a row
whose columns disagreed; the composite tenant FK 000056 adds rules that row out. The result is
scanned, and a miss is `ErrNotFound`.
`ReplaceCampaign` writes every mutable column — `config_snapshot` included — so
every one of its callers rewrites the snapshot whether or not it meant to change it, and the
statement cannot tell the two apart; the hazard belongs to the method, not to any one caller.
Without the lock nothing ordered that write against a concurrent
`CreativeAssetRepo.DeleteAsset`: the UPDATE touches `campaigns` only, and the per-campaign
advisory lock a caller may already hold is keyed on the CAMPAIGN, not the brief. The outcome
that made it worth ordering: a replace committing just AFTER the delete's reference check
re-publishes a snapshot naming an asset whose bytes are already gone, while one committing
just BEFORE it is correctly seen. The lock makes which of those happened a decided question
instead of a race.

The lock is on the BRIEF row, so its cost is wider than the delete it was added to order against:
every `ReplaceCampaign` on a brief now serializes against every OTHER `ReplaceCampaign` on that
brief — the budget edit, the bid edit, the name edit and the toggle's status persist, across all
of that brief's campaigns — each waiter holding a pooled connection while it waits. With no
pool-level `lock_timeout` or `statement_timeout` configured, the only bound on that wait is the
caller's context, and on a busy brief this sibling contention, rather than a concurrent asset
delete, is the realistic way `ToggleCampaignStatus`'s 5 s `persistResultTimeout` gets spent —
timing that persist out and leaving the "platform and DB diverged" log the orchestrator writes
for it.

That is the intended trade, and the direction is deliberate: a diverged status is recoverable
by reconciliation, an asset whose bytes are gone while a snapshot still names it is not. It is
a real cost, though, not a free ordering.

## DeleteCampaign's guards

`DeleteCampaign` takes a `SELECT status, version … FOR UPDATE` lock inside one
transaction BEFORE evaluating its guards. The lock is required, not decorative: under
READ COMMITTED each statement takes a fresh snapshot, so a `ClaimCampaignDispatch` that
commits just before a guarded `UPDATE` runs is invisible to its predicate — and because
the claim INSERTs a new row rather than updating this one, there is no row-level conflict
for Postgres to serialize on. Pinned by `TestDeleteCampaign_LocksRowBeforeGuards`.

The row lock alone is NOT sufficient, so `DeleteCampaign` first takes the same campaign
advisory lock `ClaimCampaignVersion` uses. `FOR UPDATE` serializes delete against the
dispatch path, which UPDATEs the row, but not against an in-flight run-state toggle: a
toggle holds its claim ACROSS the platform call, and between `ClaimCampaignVersion` and
`ReplaceCampaign` it holds no row lock at all. A delete committing in that window bumps
`version`, so the toggle's `ReplaceCampaign(expectedVersion)` fails AFTER the paid side
effect already landed upstream. Taking the same advisory lock keeps delete out of that
window entirely: it does not wait for the toggle, it is refused with
`ErrCampaignWriteInProgress` and returns a retryable 409, so a delete never commits between
a toggle's claim and its persist. A delete issued after the toggle releases sees the bumped
version through the ordinary optimistic check.

The delete transaction begins on the connection already holding that advisory lock
(`conn.Begin`), never on the pool (`r.db.Begin`) — beginning on the pool would take a
SECOND connection while the first is held, self-deadlocking on a saturated pool
(`pool_max_conns=1` guarantees it). The unlock is deferred on a context detached from
the request, destroying the connection if the unlock fails, exactly as
`ClaimCampaignVersion` does: a session advisory lock is not released by returning the
connection to the pool, so a failed unlock strands it and blocks every future claim and
delete for that campaign. Pinned by
`TestDeleteCampaign_ParticipatesInAdvisoryLockProtocol`.

`AbandonCampaign` (#774) runs the same body (`retireCampaign`, which the source test above reads)
with the opposite status guard: `abandonCampaignLockQuery` reads the row `FOR UPDATE OF c` and
LEFT JOINs `campaign_jobs` on `job_id`, and `model.CampaignAbandonable` admits only an unresolved
row whose job is terminal or gone. The join is LEFT because the retention sweep deletes old
terminal jobs, and an inner join would make such a row unreadable (404) for good. Pinned by
`TestAbandonCampaign_LocksRowAndReadsItsJob` and `TestCampaignAbandonable`.

**Every release path spends a budget that is a term of the shutdown budget.** A campaign
lock holds a pooled connection, and `pgxpool.Close` blocks until every checked-out
connection is returned — so any unlock that outlives `Container.Close`'s wait pushes
shutdown past `ContainerCloseTimeout` by the difference. `releaseCampaignLock` therefore
takes its bound from the caller rather than fixing it at `lockReleaseTimeout`, and EVERY
path that can run during shutdown passes `shutdownReleaseBound()` — which returns whatever
`StopCooldownsForShutdown` published, falling back to the ordinary timeout before shutdown,
so nothing is tightened outside shutdown. Two of those paths do not look like shutdown
paths: the straggler branch of `ReleaseCampaignLockAfterCooldown` (reached when
`cooldownStopped` is already set), and its cooldown-ELAPSED branch, because when the timer
fires at the same instant `cooldownShutdown` closes both select cases are ready and Go
picks one at random. The same rule governs the connection-destroying fallback: `Close` is
given the already-bounded `releaseCtx`, not `context.WithoutCancel(ctx)` — pgx uses that
context to bound its wait, and on cooldown paths `ctx` is `context.Background()`, so
`WithoutCancel` would supply no deadline at all. Pinned by
`TestReleaseCampaignLockAfterCooldown_EveryShutdownPathUsesTheShutdownBound` and
`TestReleaseCampaignLock_OrdinaryPathKeepsTheGenerousBound`.

That `Close` rule is not confined to the release paths. `closeLockConn` applies it to every
site on the CLAIM path that destroys a possibly-lock-bearing connection — a failed
`pg_try_advisory_lock`, a failed unlock after a failed guarded read, and the delete path's two
equivalents. Each is reached precisely BECAUSE something already failed or was cancelled,
so the caller's `ctx` is routinely dead; `context.WithoutCancel` alone strips the deadline
along with the cancellation and leaves the wait unbounded exactly where it is most likely
to be taken. The pool slot is not returned until `Close` returns, so an unbounded `Close`
here is a held slot, not just a slow log line.

**The shutdown budget is an absolute deadline, not a duration.**
`StopCooldownsForShutdown` stamps `time.Now().Add(timeout)` where the wait STARTS, and
`shutdownReleaseBound` returns `time.Until` that instant. A stored duration would hand
every straggler that woke afterwards a fresh full-length allowance — N stragglers costing
N × timeout, from the one call whose purpose is to cap the wait — and only an absolute
instant composes across an unknown number of wake-ups. A non-positive remainder is returned
as is rather than floored: the resulting already-expired context destroys the connection,
and destroying the connection is what actually frees the slot, so it is the FASTER answer
on the out-of-budget path. The tests assert `got <= budget` rather than equality, which is
the property itself and not a CI tolerance — equality cannot tell a shared deadline from a
per-goroutine allowance.

**Releasing a superseded token is a no-op for the SUCCESSOR, not for the caller's own
connection.** When a delayed release finds that its `campaignID` slot now holds a different
`*campaignLock`, `CompareAndDelete` deliberately fails and the successor's lock and
connection are left alone — but the stale token still owns a checked-out connection that
nothing else references, so the unlock and `Release` must still run. An early return there
leaks that pool slot for the life of the process.

**Every `campaigns` read excludes soft-deleted rows, the claim pair included.** Soft
delete is a status value (`status = 'deleted'`), not a column, so the exclusion has to be
written into each statement: `getCampaignQuery`, `getCampaignByPlatformQuery`,
`replaceCampaignQuery`, `claimCampaignVersionQuery`, `claimCampaignExistsQuery`, and
`listCampaignsForBriefQuery` all carry `status <> 'deleted'`. The claim is the one that must not be missed — it gates the
run-status toggle, which makes a PAID platform call between claiming and replacing. A
claim that admitted a deleted row at a matching version would succeed, mutate the
campaign upstream, and only then fail in `ReplaceCampaign`, which does filter. The EXISTS
probe needs the same predicate for its own reason: disagreeing with the read turns a
correct 404 into a 412, telling the caller to retry a campaign that is gone for good. All
six are package-level constants specifically so
`TestCampaignRepo_ReadsExcludeSoftDeleted` can inspect their source; inlined SQL is
invisible to it, which is how the claim originally slipped through.

The guards, in order: `deleted` → `ErrNotFound` (a second DELETE is a 404, matching
`GetCampaign`, not a silent success); an unresolved reconciliation marker →
`ErrConflict`; then `version != expectedVersion` → `ErrPreconditionFailed` (checked LAST
so a stale ETag on an unresolved campaign yields the actionable conflict rather than a
412 implying a reload would fix it).

**The reconciliation guard covers three statuses, not one.** It keys off
`model.CampaignStatusNeedsReconciliation` — `pending` (a live dispatch claim, or one that
died mid-flight) plus the partial orphans `group_created` and `unconfirmed`. Enumerating
only `pending` was a real defect: soft-deleting overwrites `status` with `'deleted'`,
which erases the only local record that a half-created campaign may exist upstream AND
frees the `(brief, platform)` slot, so the next dispatch creates a fresh campaign with no
sign of the orphan. This is the same doctrine `CampaignStatusToggleable` enforces for the
run-state toggle.

`created_degraded` is deliberately DELETABLE though not TOGGLEABLE — the two predicates
differ on exactly that status, which is why they are separate functions. A degraded
campaign was fully created upstream, so its row is a complete record and retiring it
loses nothing; toggling it would erase a reconciliation marker that still matters.

The two orphan literals are exported from `internal/domain/model` solely so this package
can share them: they originate as unexported constants in `internal/dispatch` and an
unexported map in `internal/service`, neither of which postgres may import. Drift between
the copies is caught by `TestPartialOrphanStatusValues` (`internal/dispatch`), and the
predicate itself is pinned exhaustively over the whole status vocabulary by
`TestCampaignStatusNeedsReconciliation` (`internal/domain/model`) — a new status that
nobody classifies fails that test rather than silently defaulting to deletable.

Note the testing split: this repo has NO DB-backed test harness (no testcontainers,
dockertest or pgxmock; `make test` is a plain `go test`), and `CampaignRepo.db` is a
concrete `*Pool` with no interface seam. So the SQL is pinned as text and the guard
DECISION — the part that actually had the bug — is tested as pure logic in the model
package. A DB-backed test of `DeleteCampaign` would need a docker dependency in CI that
no other test here uses.

See [internal/infrastructure/postgres](../../../internal/infrastructure/postgres).

## `AdoptCampaign` — why it is not `UpsertCampaign`

`adoptCampaignQuery` inserts a campaigns row with `ON CONFLICT (brief_id, platform) WHERE
status <> 'deleted' DO NOTHING ... RETURNING`, and `AdoptCampaign` classifies `pgx.ErrNoRows`
as `domain.ErrConflict`.

The predicate is mandatory for the same reason it is on every other statement targeting this
pair: migration 000014 drops the full `UNIQUE (brief_id, platform)` constraint, leaving only
000013's PARTIAL unique index, so a bare conflict target infers no arbiter index and fails at
runtime. `TestCampaignRepo_OnConflictCarriesLivePredicate` covers this statement too.

`DO NOTHING` is what distinguishes adoption from an upsert. `UpsertCampaign`'s `DO UPDATE`
arm is correct where it is used, because it overwrites a row describing THE SAME campaign
this service is provisioning — and only the row whose stored `job_id` is the writer's (see the
per-slot lock above), so a stale dispatch can never take that arm over an adopted row. Adoption's caller
names an ARBITRARY upstream campaign, so an updating arm would repoint a live binding at a
different campaign and orphan the one it used to name; this service never deletes or pauses
upstream, so that orphan keeps spending with nothing here pointing at it. `RETURNING` is
load-bearing for the same reason the classification is: "no rows came back" IS the conflict
signal, so dropping it makes a refused adoption indistinguishable from a successful one.

The statement also names `result`, `created_by` and `updated_by` (both actor columns from one
parameter — adoption creates the row and is the last thing to have touched it). Omitting them
would leave an adopted row with no audit trail and, because `result` is where the Google Ads
customer id lives, no account provenance for the mismatch guards to check.

Two guards live in the same transaction as the insert, and neither can be enforced in Go:

- **A locked re-read of the brief.** `lockAdoptBriefQuery` takes the same `SELECT … FOR UPDATE`
  as `CreateJobForApprovedBrief` and re-checks `status`/`version` against the caller's
  `expectedVersion`, returning `domain.ErrStaleApproval` on a mismatch. The service reads
  approval BEFORE a platform lookup bounded at 20 seconds, and a `ReplaceBrief` or
  `ArchiveBrief` committing inside that window would otherwise leave paid spend bound to an
  unapproved brief — the approval gate defeated by latency alone.
- **`uq_campaigns_platform_campaign_live`** (migration 000020), keyed
  `(platform, platform_campaign_id)` over live rows **restricted to
  `platform = 'google-ads'`**. It is registered in `requiredIndexes`, so its definition —
  uniqueness, both keys and the three-conjunct predicate — is re-asserted at every boot and
  not only at migration time. That matters more here than for the other entries: 000020
  deliberately omits `IF NOT EXISTS`, which protects the FIRST build from a same-named
  leftover but says nothing about a later `DROP INDEX`. 000013's index answers only
  "does this BRIEF have a campaign here"; adoption names an arbitrary upstream campaign, so
  without this a second brief can bind the same one and the two rows toggle it against each
  other. The index is deliberately not scoped by project and equally deliberately scoped to one
  provider: Google Ads campaign IDs are globally unique within Google's shared customer account
  across every foundation, while Microsoft campaign IDs are account-scoped. This service
  supports separate per-project Microsoft connections, so a global uniqueness index would
  false-reject a perfectly legitimate dispatch from Microsoft account B because account A had
  already minted the same numeric ID. The `platform = 'google-ads'` predicate was added in
  commit `1ca63e97` to prevent the dispatch path from ever touching this index when using
  non-Google providers, keeping a normal dispatch from triggering the wrong conflict error. When
  adoption gains a second provider, that provider needs its own uniqueness handling in a
  separate constraint — do not widen this one, because whether a global key is even correct
  depends on whether that provider's IDs are account-scoped or globally unique like Google Ads.

  Note what this is NOT: an ownership check. A project connected to the shared customer
  can already read and pause anything in it through Google's API, so adoption cannot be more
  restrictive than the credential it uses; the index enforces the service's own invariant, one
  upstream campaign to one brief. The `ON CONFLICT` clause names 000013's index, so this one raises an ordinary
  unique violation — classified separately as `domain.ErrPlatformCampaignAlreadyBound`, because
  a 409 naming the wrong brief sends the operator to inspect one that has no campaign. It is
  also the ONLY index in the chain built without `IF NOT EXISTS`, which is a correctness
  choice rather than an oversight: a failed `CONCURRENTLY` build leaves an INVALID index
  holding the name, and the recovery for the resulting dirty version — force back and re-run —
  would then skip the build and record the version clean over an index that enforces nothing.
  000013 carries the clause and is safe only because 000014 follows it with an explicit
  `indisvalid` guard; nothing follows 000020, so the absence of the clause is the guard.
  `TestMigration000020_HasNoIfNotExists` keeps it absent.
- **`uq_campaigns_linkedin_campaign_live`** (migration 000042, LFXV2-2665) — LinkedIn's binding
  guard, a SEPARATE index exactly as the paragraph above requires rather than a wider 000020
  predicate. Keyed `(platform, platform_campaign_id)` over live rows with `platform =
  'linkedin-ads'`, and global ON PURPOSE for LinkedIn's own reason: LinkedIn documents URNs as
  globally unique identifiers and a campaign's URN, `urn:li:sponsoredCampaign:{id}`, carries no
  account, so the same id in two projects IS the same paid campaign and the key can neither
  false-reject nor false-accept. Registered in `requiredIndexes`, built CONCURRENTLY with no
  `IF NOT EXISTS` for 000020's reason (`TestMigration000042_IsASeparateLinkedInIndex` pins the
  text and that 000020 was not widened). Its violation is classified by
  `isPlatformCampaignBindingViolation` — `ErrPlatformCampaignAlreadyBound` from `AdoptCampaign`
  and now also from `UpsertCampaign`, where a LinkedIn dispatch that resolved to an
  already-bound campaign (its create path reuses a same-name campaign in its group) is reported
  by the orchestrator as a named conflict with the claim retained, not as "created upstream but
  failed to record it". Live coverage: `adopt_linkedin_binding_live_test.go` (two concurrent
  adoptions into two projects' briefs → exactly one success and one AlreadyBound; a dispatch
  onto a bound id → AlreadyBound, freed by soft delete; the raw index refuses LinkedIn across
  projects and leaves other platforms alone).
- **`uq_campaigns_meta_campaign_live`, `uq_campaigns_microsoft_campaign_live`,
  `uq_campaigns_reddit_campaign_live`, `uq_campaigns_twitter_campaign_live`** (migrations
  000043-000046, LFXV2-2665) — the same binding guard for the remaining adoptable providers, one
  SEPARATE index each, decided per provider:
  - **Meta (000043): GLOBAL** `(platform, platform_campaign_id)`. A campaign is a Graph API node,
    "an individual object with a unique ID" (https://developers.facebook.com/docs/graph-api/overview),
    read as `GET /{id}` with no account.
  - **Microsoft (000044): per AD ACCOUNT.** Ids are account-scoped (LFXV2-3056; every Campaign
    Management call carries `CustomerAccountId`). Third key: `COALESCE(NULLIF(result->>'accountId',''),
    NULLIF(substring(result->>'microsoftAdsUrl' from '[?&]aid=([^&#]+)'),''))` — exactly
    `microsoftCreationAccountID`'s reading, legacy `aid=` fallback included.
  - **Reddit (000045) and X (000046): per AD ACCOUNT**, because neither documents its ids as global
    (every campaign path is account-scoped). An account key is exact either way: global ids always
    carry one account, so duplicates are still refused, and per-account ids cannot false-reject.
    Keys: `NULLIF(result->>'accountId','')` (Reddit) and `NULLIF(result->>'AccountID','')` (X — its
    result struct is marshalled untagged).
  The expression keys made `requiredIndexes` compare keys via `pg_get_indexdef(index, n, true)`
  (a bare column name, or an expression key's deparsed text) instead of `pg_attribute`, which
  silently dropped expression keys; `createSQL` parenthesises an expression key. The check
  no longer compares the live deparse against TEXT captured on one PostgreSQL version:
  `serverDeparsedRequiredIndexes` builds each expected definition on an empty TEMP copy of its
  table (`LIKE`, in one always-rolled-back transaction, a savepoint per probe) and compares the
  server's deparse of BOTH sides, so a major upgrade that re-renders an expression or predicate
  cannot fail boot while a genuinely different definition still does
  (`TestLiveRequiredIndexCheckComparesTheServersOwnDeparse`). The probe is BEST-EFFORT: if any
  infrastructure step fails (begin, temp-table creation, savepoint, rollback-to, reading the probe
  — e.g. a role without TEMPORARY, a read-only default, a hot standby) it logs one WARN naming the
  step and error class and the remaining entries compare as stored text, so the check is never
  stricter than before; a stored definition the server cannot parse falls back the same way
  (`TestLiveRequiredIndexCheckFallsBackWhenTheProbeCannotRun`, via the test-only `probeFault`
  hook).
  The probe runs on its OWN connection (`probeRequiredIndexDeparse`) under `probeBudget` (3s),
  with `SET LOCAL statement_timeout`/`lock_timeout`, BEFORE the required checks' own deadline
  starts, so it can never spend that deadline (`TestLiveSlowProbeCannotSpendTheRequiredChecksDeadline`).
  Its WARNs never carry the raw error (`probeErrAttrs`: step, `%T`, SQLSTATE, a fixed
  `probeRedactedDiagnostic`), because pgx and server error text repeats DSN identifiers and roles. CI pins `postgres:16-alpine`
  (`.github/workflows/lfx-v2-campaign-service-build.yaml`); the deployed database is external
  (the chart only receives its connection settings), so its version is not pinned by this repo.
  **Legacy rows** that record no account are NULL in the key, and NULLs are distinct, so the
  index alone would let a second binding of their upstream campaign through. `refuseLegacyBinding`
  closes that on BOTH write paths — `AdoptCampaign` and `UpsertCampaign` (dispatch: X reuses a
  campaign by an event+project name, so a second brief's dispatch can resolve to it): inside the
  writer's transaction, under a `pg_advisory_xact_lock` on (platform, upstream id), it refuses
  (AlreadyBound) an id a live account-less row of that platform holds, excluding the writer's own
  slot so a retried persist of the legacy row itself is not refused. It never blocks a different
  upstream id. Lock order: both writers take the per-slot lock FIRST and this binding lock after
  it (`AdoptCampaign`: slot → brief `FOR UPDATE` → binding; `UpsertCampaign`: slot → binding,
  touching the brief only through the INSERT arm's FK check after both), so no transaction holds
  the binding lock while waiting for a slot. All six index names are in `platformCampaignBindingIndexes`, which
  `isPlatformCampaignBindingViolation` reads for both adoption and `UpsertCampaign` (dispatch).
  Live coverage: `adopt_binding_providers_live_test.go` (concurrent adoption: one success + one
  AlreadyBound per provider; different accounts both bind on the account-keyed three; dispatch
  duplicates; legacy rows). **Deploy risk:** existing duplicate live bindings make the
  CONCURRENTLY build fail and leave the version DIRTY — soft-delete one duplicate, `DROP INDEX
  CONCURRENTLY` the INVALID index, `migrate … force <N-1>`, then restart (each migration's comment
  spells it out).

The insert and its outbox index row are co-committed in one transaction, as every campaign
write is — see `enqueueCampaignIndex`.

## `CreativeAssetRepo` (creative-asset storage, LFXV2-3295)

`CreativeAssetRepo` backs `000028`'s `creative_assets` table with three methods — `CreateAsset`,
`GetAsset` and `GetAssetSize` — all built around the parent-brief gate and the content-addressed
dedupe key.

`CreateAsset`'s caller is `BriefService.UploadCreativeAsset`, backing
`POST .../briefs/{brief_id}/creative-assets` (see [internal/service](internal-service.md)),
which validates the bytes and derives the checksum before this layer sees them. Both startup
paths bind the repo through `bindBriefLiveBackends` (see
[internal/container](internal-container.md)). `GetAsset`'s caller is
`MetaDispatcher.resolveVariantAssets` (`internal/dispatch/meta.go`), which reads the stored bytes
at dispatch time to attach a creative by `image_hash`; `registerDispatchers` binds the repo into
that dispatcher, guarding on the CONCRETE pointer so a nil `*CreativeAssetRepo` cannot become a
non-nil interface.

`CreateAsset` runs a TRANSACTION: it locks the parent brief with `SELECT status FROM
campaign_briefs WHERE id = $1 AND project_id = $2 FOR UPDATE`, checks the status, then runs
`INSERT ... SELECT ... WHERE EXISTS (an active same-project brief) ON CONFLICT (brief_id,
checksum) DO UPDATE SET byte_size = creative_assets.byte_size RETURNING <cols>` on that same
transaction. Seven things are doing work here and each has a failure mode if changed:

- **The parent brief is LOCKED before the insert, and that lock is what orders this against
  archival.** An earlier revision ran the insert as a single unlocked autocommit statement and
  relied on the `WHERE EXISTS` gate alone. That does not serialize: under READ COMMITTED each
  statement takes a fresh snapshot of the last committed state, and a concurrent non-key status
  update does not conflict with the FK's key-share lock, so the gate can read a brief that
  `ArchiveBrief` is in the act of archiving. It reproduces deterministically —
  `TestCreativeAssetRepo_CreateAsset_SerializesAgainstArchival` holds an uncommitted
  `ArchiveBrief` on the parent row and the unlocked insert sails past it. Removing just the two
  words `FOR UPDATE` turns that test red, so the lock is what binds rather than the transaction
  wrapper.

  **The single-statement atomicity of `INSERT ... SELECT` is not the property needed**, and the
  distinction is what made the unlocked version look sufficient: atomicity means the statement
  does not half-apply, and says nothing about what its snapshot may miss.
  `campaign_repo.go`'s `lockAdoptBriefQuery` states the same rule from the other side — what is
  required is `FOR UPDATE`, "not a plain re-read, and not the single-statement atomicity of the
  INSERT".

  This is the treatment the rest of this package already gives a brief-parented write
  (`AudienceRepo.CreateAudienceForApprovedBrief`, `JobRepo.CreateJobForApprovedBrief`,
  `BriefRepo`'s guarded update, and `campaign_repo.go`'s `lockAdoptBriefQuery` — all four
  locking `campaign_briefs`); `CreateAsset` was the outlier. The cost is narrow and per-row: uploads to the SAME brief
  serialize on that brief's row for the duration of the insert, while uploads to different
  briefs never contend.

  Why "the blob is merely unreachable" was not an acceptable answer, which is what the earlier
  reasoning assumed: `creative_assets` has no prune and briefs are never hard-deleted, so a row
  committed under an archived brief is retained FOREVER with nothing able to read or clean it.
  That is a different category from a row a later operation would refuse.
- **The tenant boundary is the LOCK QUERY, not the `WHERE EXISTS` gate.** Since the lock
  landed, `CreateAsset` reaches the insert only after `SELECT ... FOR UPDATE` has matched the
  parent on both `id` and `project_id` and the explicit status check has rejected `archived`.
  A brief that is absent, archived, or owned by another project therefore returns `ErrNotFound`
  from the lock step, before the insert runs at all — so all three refusals are owned by the
  lock query and its status check. The `WHERE EXISTS` gate is RETAINED as defense-in-depth: it
  re-states the same predicate under the held lock, which keeps the insert self-contained if it
  is ever reused outside this transaction, but it is no longer what stops a cross-project
  attach. `TestCreativeAssetRepo_CreateAsset_RejectsInactiveOrForeignBrief` asserts each of the
  three refusals AND that no row was stored, because returning `ErrNotFound` and storing
  nothing are two separate claims and a broken guard can do one without the other; it does not
  distinguish which of the two layers refused. The read path carries the
  same `EXISTS` on a non-archived parent (`getCreativeAssetQuery`), pinned by
  `TestCreativeAssetRepo_GetAsset_ReturnsBytesScopedToTenant`'s "an archived parent brief makes
  the asset unreadable" subtest — that remains a tenancy/visibility rule in its own right, no
  longer load-bearing for the insert's correctness now that the insert locks.
- **`DO UPDATE SET byte_size = creative_assets.byte_size` is a deliberate NO-OP, not a real
  update.** The point is idempotency: a re-upload of identical bytes collides on
  `(brief_id, checksum)` and must RETURN the existing row. `DO NOTHING` would suppress
  `RETURNING` on the conflict → `ErrNoRows` → a spurious `ErrNotFound` on what is actually a
  successful repeat upload; the no-op `DO UPDATE` keeps the row eligible for `RETURNING` while
  changing nothing (`byte_size` set to its OWN stored value, qualified `creative_assets.`, not
  the incoming `EXCLUDED.` one). The `SET` must copy NOTHING from the incoming row: a matching
  checksum already means the bytes are identical, so a re-send by a different actor has nothing
  new to write, and the FIRST uploader's `created_by` must survive — a re-sender does not
  re-author the asset. `TestCreativeAssetRepo_CreateAsset_IsIdempotentOnChecksum` pins that by
  re-uploading as a second principal and reading `created_by` back.
- **`role` is the one exception, and it only FILLS (#716).** The conflict arm also sets
  `role = COALESCE(creative_assets.role, EXCLUDED.role)`: a re-upload of the same bytes fills a
  role still NULL, never replaces a set one, and never clears one when it carries none. A role is
  not derived from the bytes, and there is no update endpoint, so this is the only way an asset
  stored without one gets one; keeping the first set role authoritative stops a second upload of
  the same file into another slot from re-labelling a logo. The insert stores the model's empty
  `Role` as NULL (`NULLIF($10::text, '')`), and every read returns `COALESCE(role, '')`, the
  column sitting between `height` and `created_by` in `creativeAssetCols`. Pinned by
  `TestCreativeAssetUpsertOnlyFillsAnUnsetRole` (source) and, live,
  `TestCreativeAssetRepo_CreateAsset_StoresRole` and
  `TestCreativeAssetRepo_CreateAsset_RoleFillsButNeverOverwrites`. Nothing caches asset
  metadata or issues an ETag for it, so the fill invalidates nothing.
- **The parent FK is COMPOSITE, and it is not redundant with the `WHERE EXISTS` gate.** The
  gate protects the API path; `FOREIGN KEY (brief_id, project_id) REFERENCES campaign_briefs
  (id, project_id)` protects the TABLE, from every writer — a worker, a backfill, a psql
  session. `GetAsset` trusts the stored `project_id` for tenant scoping, so an asset whose
  `project_id` disagreed with its brief's would be served under the wrong tenant.
  `TestCreativeAssets_CompositeTenantFKRejectsMismatchedProject` binds it with a DIRECT insert
  that bypasses the repository, because a write through `CreateAsset` would be stopped by the
  gate and would prove only that the gate works.
- **`byte_size` is bound from the payload, not defaulted.** The column is the size callers and
  metrics read INSTEAD of loading the multi-megabyte `bytes`, so a wrong value is not caught by
  any read that avoids the blob — it is silently wrong exactly where it is relied on.
  `TestCreativeAssetRepo_CreateAsset_StoresByteSizeMatchingPayload` asserts the stored
  `byte_size` equals `length(bytes)` READ BACK FROM THE DATABASE, so it fails on a stored `0`
  or any other value that disagrees with the payload actually persisted. The column carries TWO
  constraints. The first, `CHECK (byte_size = octet_length(bytes))`, binds the size to the blob —
  a separate `CHECK (byte_size >= 0)` was removed as redundant, since `octet_length()` is never
  negative so the equality already implies it, and deleting the `>= 0` clause broke no test. The
  second, `CHECK (byte_size <= 31457280)` from `000029`, is the UPPER bound `000028` deferred
  until the upload endpoint existed. It is the DECODED 30 MiB ceiling (`maxCreativeStoredBytes`
  in `internal/service`), not the design's `MaxLength(41943040)`, which is the same ceiling in
  base64 CHARACTERS — this column counts decoded octets, so the base64 figure would admit rows a
  third larger than the handler accepts. It matters for the same reason the equality does: the
  handler's `len()` check guards the HTTP path only, so a repository caller or backfill would
  otherwise persist an oversize blob, and `internal/dispatch`'s aggregate cap assumes a tripping
  asset adds at most 30 MiB. Both are pinned by
  `TestCreativeAssets_ByteSizeUpperBoundIsEnforcedByTheTable`, which asserts BOTH edges (30 MiB + 1
  raises SQLSTATE `23514`; exactly 30 MiB is accepted) so tightening the bound to `<` cannot pass.
  The equality is load-bearing because
  `CreateAsset` binds `a.ByteSize` and `a.Bytes` as INDEPENDENT parameters — nothing in the
  insert derives one from the other — so a buggy caller or any direct writer could otherwise
  persist a size that does not describe the blob, invisibly to every reader that uses the column
  as intended. It is close to free: `octet_length(bytea)` reads the varlena size header via
  `toast_raw_datum_size` and does NOT detoast (measured: 0.27 ms over 150 MB of TOASTed rows,
  against 179 ms for `md5()` on the same rows). There is deliberately no UPPER bound: it would have to equal the upload endpoint's
  request limit, and that endpoint lands in a later PR, so guessing it here would mean two
  limits that silently disagree.
- **`width`/`height` cross the NULL↔zero boundary in BOTH directions, once per direction.** The
  model's pair is `int`, where zero means UNKNOWN; the column's spelling of unknown is `NULL`
  (`000047`). So the insert binds each column through the SAME predicate over BOTH parameters —
  `CASE WHEN $6::int > 0 AND $7::int > 0 THEN $6::int END` and the matching one for `$7` — a
  bare `$n` would write a literal `0`, which `000047`'s CHECK refuses outright, turning a
  legitimate dimensionless write into an insert failure. **Two independent `NULLIF(..., 0)`
  calls are the obvious spelling and are wrong**: they decide each column alone, so a caller
  holding `(1200, 0)` would attempt `(1200, NULL)` — a half-known shape that classifies against
  nothing and that `000047`'s CHECK refuses, so the insert fails with SQLSTATE `23514` instead
  of storing an honest unknown. The pair predicate makes such a row store `(NULL, NULL)`. Its
  `> 0` also widens what the old `NULLIF` admitted: a NEGATIVE dimension is stored as unknown
  rather than reaching the CHECK. No reachable caller produces one (`image.DecodeConfig`
  cannot), so that choice only decides how a repository caller or a backfill misbehaves, and
  an unclassified row is the recoverable half of `23514` on the write.
  `creativeAssetCols` reads back
  `COALESCE(width, 0), COALESCE(height, 0)`, so both scanners can bind plain `int` fields
  rather than `*int`. The columns sit between `checksum` and `created_by` in `creativeAssetCols`
  and the scanners bind POSITIONALLY, so a column added anywhere but the matching scanner slot
  assigns the wrong value to the wrong field. `TestCreativeAssetColumnsCarryDimensions` pins
  both the pair predicate and the ordering in the source text; `dbtest`'s
  `TestLiveCreateAssetConvertsAHalfKnownPairToUnknown` pins the conversion itself against a real
  database, reading the raw columns rather than the `COALESCE`d ones — through the repository a
  stored `0` and a stored `NULL` are indistinguishable, so only a column-level read can show
  that `(1200, 0)` landed as two NULLs. The `ON CONFLICT` arm deliberately does NOT backfill
  dimensions on a re-upload: that would contradict the stated insert-only immutability and
  would backfill only the arbitrary subset of rows somebody happened to re-send.
- **The returned column set OMITS `bytes`.** `creativeAssetCols` (used by the write and the
  metadata result) does not select the potentially-multi-megabyte blob; only `GetAsset`'s
  `creativeAssetColsWithBytes` appends it. A create returns metadata, so a `stored.Bytes` read
  back from `CreateAsset` is `nil` by design.

`GetAsset` reads one asset `WHERE id = $1 AND project_id = $2 AND brief_id = $3`, plus an
`EXISTS` on a non-archived parent brief — so the lookup is scoped to the tenant, the brief, AND
the live lifecycle. A correct id under the wrong project or brief reads as absent
(`ErrNotFound`), so a cross-brief or cross-project reference is a bad reference rather than a
leak. The active-parent `EXISTS` mirrors `GetAudience` and exists for the reason stated there:
without it archival would be half-applied — `CreateAsset` refuses an archived parent while
`GetAsset` still serves its bytes. `TestCreativeAssetRepo_GetAsset_ReturnsBytesScopedToTenant`
pins it by reading the asset successfully, archiving the brief underneath it, and requiring the
same read to 404. It selects `creativeAssetColsWithBytes`, because the bytes ARE the point of this
read: they are what a dispatch-time consumer hands to the ad platform.

The parent predicate is ACTIVE, not APPROVED, and that is deliberate: uploading a creative is
part of COMPOSING a brief, which happens before approval — unlike campaign creation, which does
gate on approval. `TestCreativeAssetRepo_CreateAsset_AcceptsDraftBrief` drives a `draft` parent
so the distinction is bound; without it the predicate could be narrowed to `status = 'approved'`
with the suite still green. `TestCreativeAssets_MimeTypeCheckRejectsUnsupported` does the same
for the `mime_type` allow-list, asserting both that `image/gif` is refused and that `image/jpeg`
is accepted — so narrowing the CHECK to PNG alone fails too.

The repository has no BEHAVIOURAL source-text SQL assertion (unlike the campaign/connection
repos); its behaviour — the parent-brief gate's three rejection shapes, the `ON CONFLICT`
idempotency, the `byte_size` binding, and `GetAsset`'s scoping — is pinned by
`creative_asset_repo_live_test.go`. The one source-text file that does exist,
`creative_asset_migration_test.go`, asserts only what a live database cannot show: that `000047`
is expand-only, and that the `COALESCE`/`NULLIF` pair and the positional column order agree —
drifts that fail SILENTLY rather than loudly.
That test is IN-PACKAGE (`package postgres`, alongside `audience_reconcile_live_test.go`)
rather than under `dbtest/`, because `NewCreativeAssetRepo` needs the instrumented `*Pool`
wrapper that `dbtest.Pool` does not expose; it follows the same `TEST_DATABASE_URL`-gated
skip/fail-on-CI convention and the same `UniqueID` discipline as the rest of the live suite.

`dbtest/creative_asset_live_test.go` carries the four properties that need a database AND a
second connection — concurrency and constraint behaviour the in-package live tests cannot
reach, because `dbtest` is where a test can hold an uncommitted transaction on one connection
while a call under test runs on another and `waitForBackendsBlockedBy` proves it is parked:
`TestLiveDeleteAssetWaitsForAnInFlightDispatchClaim` (the brief lock),
`TestLiveDeleteAssetSucceedsOnceTheClaimIsDeleted` (the contrast that keeps it honest),
`TestLiveDimensionsCheckRefusesAHalfKnownPair` and
`TestLiveCreateAssetConvertsAHalfKnownPairToUnknown`.

### The per-brief quota, and the three read/delete methods (LFXV2-2665)

`CreateAsset` now enforces a per-brief ceiling — `model.MaxCreativeAssetsPerBrief` (100) and
`model.MaxCreativeAssetBytesPerBrief` (512 MiB) — returning `ErrCreativeAssetQuotaExceeded`,
which the service maps to a `409`, not a `400`: the request is well-formed, the brief's state is
what refuses it, and the remedy is to change that state. The figures are a STATED ASSUMPTION
(issue `#171` owns the real ones) chosen so the endpoint cannot be used to fill the table, not
derived from a product requirement. #171 kept these figures as the cap and added only the prune
of long-archived briefs' assets (below).

Three properties of where the check sits are load-bearing:

- **Inside `CreateAsset`'s transaction, AFTER the `FOR UPDATE` brief lock.** The lock the parent
  gate already takes is what makes the aggregate race-free: two concurrent uploads serialize on
  the same brief row, so neither can read a total the other is about to invalidate. A check in
  the service layer, or in its own statement, would be a TOCTOU window.
- **Dedupe hits are exempt.** The aggregate runs only when the insert is NOT a duplicate
  (`!isDuplicate`). Without that, a plain retry of an already-stored upload — which adds nothing
  — would start failing once a brief reached the cap, and the upload would stop being idempotent
  exactly when it matters most. `TestCreativeAssetRepo_CreateAsset_EnforcesPerBriefCount`
  re-sends a stored checksum at the cap and requires both no error and `created == false`.
- **A refusal stores nothing**, because the transaction rolls back; the same test counts rows
  after the 409 to pin it.

### Pruning the assets of long-archived briefs (#171)

`PruneArchivedBriefAssets` (implementing `domain.ArchivedCreativeAssetPruner`, called by the
orchestrator's archived-asset retention sweeper) deletes ONE bounded batch of assets whose brief
was archived more than the window ago (`domain.ArchivedBriefAssetRetention`, 90 days; a
non-positive window falls back to it and a non-positive limit to 100, so a zero never reads as
"delete everything"; a limit above 100 is capped at 100). Before it, the table had no prune at
all, which 000028 recorded.

- **The archival time is `campaign_briefs.updated_at`.** `archiveBriefQuery` sets it with the
  status flip and every other brief UPDATE is guarded by `status <> 'archived'`, so it never
  moves afterwards; no migration or index is needed (the brief table is small, and assets are
  reached through the `(brief_id, checksum)` index). The join is on the composite FK
  `(id, project_id)`.
- **No live-campaign reference check and no brief row lock**, unlike `DeleteAsset`: every read
  of an asset's bytes or size and every dispatch path is scoped to a non-archived parent, so
  under an archived brief nothing serves or dispatches the bytes. The one read that is not,
  `presentCreativeAssetsQuery`, is an existence check: after a prune, a `ReplaceCampaign` on an
  archived brief's campaign that newly names a pruned asset is refused, and a replace racing the
  prune can keep a reference to an asset that is gone. Both concern bytes nothing can read, so
  this is the deliberate exception to `lockBriefForAssetWriteQuery`'s rule.
- **One replica at a time.** Each batch runs in its own transaction that first takes
  `pg_try_advisory_xact_lock(0x43415052 /* "CAPR" */, 0)`. A replica that finds it held skips the
  batch (`ran == false`) instead of waiting; the lock is transaction-scoped, so a crash or a
  severed connection can never leave it held. The batch itself is idempotent.

`dbtest/archived_asset_prune_live_test.go` pins it against a real database: a brief archived
91 days ago loses its assets over several batches, one archived 89 days ago and an active brief
untouched for 200 days keep theirs, a second pass deletes nothing, `(0, 0)` falls back to the
90-day window and the batch bound, and a batch run while another session holds the lock deletes
nothing and reports `ran == false`. The prune is cluster-global, so those tests stay
non-parallel. `TestContainer_BothStartupPathsStartArchivedAssetRetention` pins that both live
wiring paths call `startArchivedAssetRetention`.

`GetAssetMetadata` is `GetAsset`'s scoping (tenant, brief, non-archived parent) with
`creativeAssetCols` instead of `creativeAssetColsWithBytes`. It is a separate method rather than
a flag because the difference is whether up to 30 MiB of `BYTEA` is detoasted for a response that
never carries it. `TestCreativeAssetRepo_GetAssetMetadata_ScopesLikeGetAssetWithoutBytes`
asserts `Bytes == nil` first — that is the whole point of the method — then walks the same four
404 shapes.

`ListAssets` is driven FROM `campaign_briefs` with a LEFT JOIN onto `creative_assets`, not from
the assets table. That is the only shape that separates "this brief is empty" (a row, no assets,
a non-nil empty slice) from "this brief is not visible to you" (no row at all → `ErrNotFound`) —
an assets-first query returns zero rows for both, and an archived or foreign brief would then
look like an empty library. It returns the whole set, oldest first, with the count and byte total
computed in the same snapshot as the rows; a separate aggregate query would be free under READ
COMMITTED to disagree with the list printed beside it.
`TestCreativeAssetRepo_ListAssets_SeparatesAnEmptyLibraryFromAnInvisibleBrief` is the pair that
justifies the join shape.

`DeleteAsset` is a HARD delete — the row is removed, not status-flipped — and the delete itself
is one statement of three CTEs (`target`, `referenced`, `removed`) returning `found`/`deleted`:
`!found` → `ErrNotFound`, `found && !deleted` → `ErrCreativeAssetInUse`, otherwise nil. The
reference check must live in the same statement as the delete, because the window between a
separate check and the delete is exactly when a dispatch claim can appear.

**One snapshot is necessary and NOT sufficient**, so that statement runs inside a transaction
that takes `lockBriefForAssetWriteQuery` on the parent brief FIRST. Under READ COMMITTED a
statement's snapshot is taken when the STATEMENT begins, so the three-CTE statement closes the
gap between its own check and its own delete and says nothing about a claim committing a moment
later: that claim is invisible to `referenced`, the delete proceeds, and the dispatcher then
resolves a campaign whose asset is gone — a failed dispatch instead of the clean 409 the caller
should have had. Two halves fix it, and both are load-bearing:

- **The lock.** `claimCampaignDispatchQuery`'s INSERT takes `FOR KEY SHARE` on the same brief row
  as its foreign-key check and holds it to COMMIT. `FOR UPDATE` conflicts with `FOR KEY SHARE`,
  so a claim that has already inserted forces the delete to WAIT for it — the ordering the
  delete cannot get from its own snapshot.
- **The delete as the NEXT statement.** Running it as the locking statement itself would leave
  it on the snapshot the transaction already had and reintroduce the very race the lock closes.

Lock ORDER is slot → brief for every transaction taking both (`AdoptCampaign`), because a claim
holds the slot lock while waiting for the brief's. `CreateAsset` and `DeleteAsset` take the brief
lock and nothing else; `ReplaceCampaign` takes the brief lock and never a slot lock — the only
lock its caller may already hold is `ClaimCampaignVersion`'s per-CAMPAIGN advisory lock, which is
a different lock and is taken with `pg_try_advisory_lock`, so nobody ever BLOCKS on it. The scope
of that is the LOCK, not the backend holding it: no wait-for cycle can route THROUGH the advisory
lock, because no edge ever enters it. The replace does go on to wait for the brief lock, and it
does acquire in-edges once it holds that lock — a waiting `DeleteAsset` is one — so the conclusion
does not rest on the holder being edge-free. It rests on two named claims: **(1)** the brief lock
is the opening statement of the replace's transaction, so the replace holds no `campaigns` row
lock while waiting for it; and **(2)** nothing anywhere acquires a slot or per-campaign lock while
already holding the brief's. Those two close the cycle, and they are named in these same words in
`campaign_repo.go` and in the dated log entry rather than pointed at by position, because a
positional reference drifts the moment either surface is re-flowed.
`TestLiveDeleteAssetWaitsForAnInFlightDispatchClaim` holds an uncommitted claim insert on a
second connection, proves `DeleteAsset` is BLOCKED on that backend rather than merely slow, then
commits the claim and requires `ErrCreativeAssetInUse` with the asset still present;
`TestLiveDeleteAssetSucceedsOnceTheClaimIsDeleted` is its contrast, so a change that simply made
`DeleteAsset` always refuse could not pass the pair.

It refuses while the brief holds any campaign with `status <> 'deleted'` that is **`pending`**, or
whose `config_snapshot` **is NULL**, or whose `config_snapshot` names the asset id. Four details:

- **The `pending` arm does not depend on the snapshot at all.** It is the one that holds once a
  pending row's snapshot has been WRITTEN: the dispatcher takes no lock across the platform call,
  so a committed non-NULL snapshot on a `pending` row is still "a create that has not resolved",
  and the two snapshot arms both answer "not referenced" for it. Without this arm such a delete
  succeeded and the unresolved dispatch went on to use an asset that was gone.
- **The NULL arm is exact for the CLAIM, and only for it.** `claimCampaignDispatchQuery` inserts
  the `pending` claim row with no `config_snapshot` BEFORE the dispatcher reads any asset, so a
  NULL snapshot on a live row is precisely "a dispatch that may be about to use this asset". What
  it never covered is a writer REPLACING that NULL — `UpdateCampaign` wrote `config_snapshot` too,
  gated on version rather than on the brief, and `ReplaceCampaign`'s UPDATE touches `campaigns`
  only, so the brief lock ordered nothing against it. That is what the `pending` arm closes on the
  reader's side and `ReplaceCampaign`'s own brief lock closes on the writer's.
- **Both id spellings.** `config_snapshot` keeps `imageAssetId` verbatim, but a caller may send
  the UUID hyphenated or dashless, so the predicate matches both forms, case-insensitively.
- **`strpos(...) > 0`, not `LIKE`.** No character of a UUID is then a wildcard.

An arm that keys on a column's VALUE is only ever as good as the full set of that column's writers,
which is why the fix spans both directions: `TestLiveDeleteAssetRefusesWhileACampaignIsPending`
pins the removal direction (a committed pending snapshot that does not name the asset still blocks,
and the same row at `created` does not), and
`TestLiveReplaceCampaignTakesTheBriefLockBeforeWritingTheSnapshot` pins the addition direction — a
replace that adds a reference waits on the brief lock a concurrent `DeleteAsset` holds.

### The losing side of that same race: `checkNewSnapshotAssetRefs`

The brief lock ORDERS the replace against the delete; it does not say which of the two won. When
the DELETE won, the replace resumes holding a snapshot that names a row which no longer exists,
and nothing downstream notices — `config_snapshot` is `jsonb` with no foreign key to
`creative_assets`. `campaign_snapshot_assets.go` closes that side: between the brief lock and the
guarded UPDATE, `ReplaceCampaign` resolves the asset ids the incoming snapshot NEWLY names and
refuses with `domain.ErrCreativeAssetReferenceMissing` (409,
`reason = creative_asset_reference_missing`) when any of them is absent for the campaign's
`(project_id, brief_id)`. It is the inverse of `ErrCreativeAssetInUse`, and the two close the one
window from opposite sides. Four properties are load-bearing:

- **Inside the transaction, after the lock.** Any check made outside it can be invalidated by a
  delete that commits a moment later; under the lock the delete had to take, the answer still
  holds when the UPDATE runs.
- **NEWLY introduced ids only** — present in the incoming snapshot, absent from the one stored on
  the row. `ReplaceCampaign` rewrites `config_snapshot` for every caller, so a whole-snapshot
  check would make the bid, budget, status-toggle and `persistMetaAdSetRecord` persists start
  failing over an asset deleted days earlier. Under this scope those four write back exactly what
  they read and can never newly fail. The stated cost: a reference that is ALREADY dangling stays
  dangling, which the dispatchers' own pre-create refusals cover.
- **Extraction is driven by the KEY, case-insensitively, and ids are canonicalized.**
  `config_snapshot` is the caller's own JSON (`redactedConfigSnapshot` re-marshals a decoded
  `map[string]any`), and every dispatcher binds it with `encoding/json`, whose field matching is
  case-insensitive — so `imageAssetId`, `ImageAssetID` and `imageassetid` all name a real asset.
  Collecting every uuid-SHAPED value instead would sweep in the brief, project and audience ids a
  snapshot legitimately carries and refuse perfectly good configurations. `uuid.Parse` then
  canonicalizes, so a re-sent id in another of its four accepted spellings is not read as new.
- **Scoped to `(project_id, brief_id)` alone**, deliberately NOT borrowing
  `getCreativeAssetQuery`'s archival `EXISTS` predicate: that would newly refuse every
  config-bearing edit on an archived brief, which is allowed today.

`upsertCampaignQuery` is the only other statement that writes `config_snapshot`, and it is
deliberately NOT guarded. The two writes mean opposite things: `ReplaceCampaign` records an intent
the caller can still revise, so a refusal costs a retry, while `UpsertCampaign` records a campaign
the dispatcher has already created upstream — refusing there would reject the local record of a
live, spending ad and manufacture the orphan class this repo treats as its most serious defect.
The asset is not in question on that path either, because the dispatcher resolved it before its
first upstream call. The write that can still be taken back is checked; the write reporting an
accomplished fact is not.

A `pgx.ErrNoRows` on the stored-snapshot read returns nil rather than an error, leaving the
guarded UPDATE as the sole owner of the 404-vs-412 verdict. The refusal names the ids that did
not resolve — safe because the caller supplied them in that same request and they were
canonicalized, so nothing from a platform or another tenant appears in the message.

`TestLiveReplaceCampaignRefusesASnapshotWhoseAssetTheDeleteAlreadyRemoved` is the direction the
test above cannot reach: the holder transaction takes the brief lock, DELETES the asset and
commits, and the waiting replace is then refused with the stored snapshot untouched.
`TestLiveReplaceCampaignCarriesAnAlreadyDanglingReferenceThrough` is its contrast and pins the
scope — a pass-through caller, and a re-spelled identical id, both still succeed — so a change
that widened the check to the whole snapshot could not pass the pair. The extractor's own
spellings are unit-tested in `campaign_snapshot_assets_test.go`, and
`dispatch.TestPlatformConfigsNameTheirAssetUnderOneKey` is the cross-package drift guard: it
marshals all five platform configs and fails if any spells the key something the extractor would
skip.

Only `status = 'deleted'` campaigns are ignored — legal in multiples, since
`uq_campaigns_brief_platform_variant_slot_version_live` is partial `WHERE status <> 'deleted'`.
`TestCreativeAssetRepo_DeleteAsset_RefusesWhileALiveCampaignCouldNeedIt` drives every arm
including the dashless spelling and the NULL snapshot, and
`TestCreativeAssetRepo_DeleteAsset_FreesTheBriefsQuota` fills a brief to the cap, confirms the
409, deletes one and confirms the next create succeeds — the 409's stated remedy has to actually
work.

The BYTE arm of the quota is deliberately NOT exercised live: inserting 512 MiB would dominate
the suite's runtime to reach the other branch of the same `if` the count arm already covers.

## `ListProjectPlatformCampaignIDs` — the shared-customer read boundary (#166)

The scope for the Google Ads keyword and audience reads, which run against a customer shared by
every foundation: the `(platform_campaign_id, result)` pairs of a project's live rows on one
platform, with an upstream id. It selects those two columns and nothing else. `result` travels
because a platform id is unique only within the customer that created it, and the adapter matches
the recorded creating customer against the connection's current one before querying. The
boundary is pinned by BEHAVIOUR, not only text: `TestLiveListProjectPlatformCampaignIDsIsTenantScoped`
(`dbtest/project_scope_live_test.go`, added in `aef68385`, #153) seeds a second project,
another provider, deleted, empty-id and NULL-id rows, and asserts the exact id set returned, so
it verifies the combined filtering. It does not catch the removal of every single predicate:
`platform_campaign_id <> ''` also excludes NULL, so dropping only the `IS NOT NULL` guard leaves the
result unchanged. `TestListProjectPlatformCampaignIDs_IsScopedInSQL`
remains as a cheap SQL-text check beside it, not as the boundary's proof.

## `ListRecentProjectPlatformCampaigns` (LFXV2-2665)

The HubSpot email monitor's scope: `campaignCols` for a project's rows on one platform that have
an upstream id — soft-deleted rows INCLUDED, the one read here that keeps them, because a local
delete neither stops nor deletes the HubSpot email — `ORDER BY created_at DESC, id DESC LIMIT $3` — id breaks the created_at tie
rows dispatched in one transaction share. The caller passes cap+1 and reads the extra row as
"truncated". It is deliberately absent from the soft-delete table test, which instead asserts
it does NOT carry the live predicate. A non-positive limit is refused, not read as unbounded. Pinned by
`TestListRecentProjectPlatformCampaigns_IsScopedBoundedAndOrdered` (SQL text, incl. the
soft-delete table) and `TestListRecentProjectPlatformCampaigns_Live` (`TEST_DATABASE_URL`).

## `XStatsJobLedger` — X's outstanding stats jobs, shared by every replica

`x_stats_job_ledger.go` implements `domain.XStatsJobLedger` on `x_stats_job_slots` (migration
000064): one row per X stats job that may be running on an ad account (`ad_account_id`, `job_id`
— NULL while reserved, or for a create that may have committed with no usable id — and
`expires_at`). The X audience read's outstanding-job budget (12 of X's 100 concurrent jobs per
account) is therefore account-wide across every replica, so ANY pod may create stats jobs. It
replaced `StatsJobLease` (a session advisory lock per account on one dedicated connection outside
the pool, LFXV2-2665), which made one pod the owner and every other pod answer 503 — about two
thirds of requests at the production `replicaCount: 3`. The Reddit report ledger below is the
design it follows, applied to a COUNT of outstanding jobs rather than a sliding window.

- **Reserve, atomic per account.** One transaction: `pg_try_advisory_xact_lock(class "XSJB",
  FNV(account))`, then ONE statement (`xStatsJobLedgerReserveSQL`) that counts the account's
  unexpired rows and inserts `n` (each expiring after `hold`) only when `count + n <= limit`. A
  refusal returns the count (`Outstanding`). Without the lock concurrent counts all see room and
  all insert (the mutation the live race kills: 3-6 six-job reads granted instead of 2). The class
  is not the retired lease's `XSTJ`, which an N-1 pod may still hold during a rollout.
- **Try, never block.** A Reserve that finds the lock held commits its empty transaction, waits
  20 ms plus jitter and asks again, all inside the 5 s `xStatsJobLedgerTimeout`
  (`TestLiveXStatsJobLedger_HeldLockIsRetried`).
- **Settle** replaces a read's reserved rows with one per job it left running (by id, plus
  `unknown` anonymous ones) in one statement; no lock, since it can only raise the count when the
  read left more jobs than it reserved, and those exist on X whatever the ledger says. A
  successful read settles to nothing. **Abandoned** lists the unexpired named jobs (any replica's)
  for one X status read; **Finished** deletes the ones X reports finished.
- **The database's clock** stamps and compares `expires_at` (`clock_timestamp()`); every Reserve
  prunes up to 500 expired rows of any account (`FOR UPDATE SKIP LOCKED`), so a pod that dies
  mid-read holds its reservation for at most the hold (`TestLiveXStatsJobLedger_SlotsExpire`).
- **Fails closed, redacted.** No pool, a failed checkout or statement, or the timeout is an error
  (through `newSafeDSNError`), and the dispatcher refuses the read with
  `domain.ErrXStatsJobLedgerUnavailable` before contacting X
  (`TestXStatsJobLedger_NoPoolFailsClosed`, `TestXStatsJobLedger_UnreachableFailsClosedWithoutTheDSN`,
  `TestLiveXStatsJobLedger_UnavailableDatabaseFailsClosed`).

Tests (`dbtest/x_stats_job_ledger_live_test.go`): three ledgers on three separate pools race ten
six-job Reserves each on one account and are granted exactly two (12 slots), every refusal
reporting 12; a read's reserve, settle, another replica's `Abandoned`/`Finished` and its own
Reserve; expiry on the database clock; a held lock retried; a closed pool never granting.
In-package `TestXStatsJobLedger_LiveRaceIsExact` races four pools at budget 12.

## `KeywordTargetingWriteLock` — one LFX whole-targeting write per ad group (LFXV2-2665)

`keyword_targeting_lock.go` implements `domain.KeywordTargetingWriteLock` for Reddit's
whole-object keyword-targeting writes (the removal and the negative-keyword add): a SESSION
advisory lock `pg_try_advisory_lock(keywordTargetingLockClass, fnv32a(scope))`, class `RKTW` —
the two-int form, so it shares no key space with `ClaimCampaignVersion`'s one-bigint locks or the
binding lock, and its class keeps it apart from the X stats-job ledger (`XSJB`). The scope is
`reddit/{account}/ad_groups/{ad group}`; colliding scopes share one lock, which only
over-serializes. No migration. It is the `ClaimCampaignVersion` mechanism (a pooled connection
holds the lock for the guarded span; unlock on a detached bounded context; a connection whose
try-lock errored, or whose unlock failed or answered false, is DESTROYED, never returned to the
pool with a lock on it) with a bounded WAIT instead of an immediate refusal: `Lock` polls the
try-lock every 100 ms for up to `domain.KeywordTargetingLockWait` (10 s — the one constant the
dispatcher's in-process fallback uses too), returning the connection to the pool between attempts,
so waiting costs no held connection. Every attempt — the pool checkout included — runs on a
context cut off at the wait's deadline, so a SATURATED pool cannot stretch the wait to the
caller's 45 s mutation timeout: an attempt cut off by that deadline (not by the caller's own
context) counts as the wait running out. Still held at the deadline (one last attempt is made AT
it), or no connection to ask with by then, is `domain.ErrKeywordTargetingWriteInProgress` (409); a
pool or query failure, or the request ending mid-wait, is a plain error that the dispatcher tags
`domain.ErrKeywordTargetingLockUnavailable` (503) — either way the caller sends nothing. A
try-lock whose query failed, even one only cut short by the deadline, destroys its connection,
since Postgres may have granted the lock. `Lock` returns a `domain.KeywordTargetingLockHold`:
`Release` unlocks now; `ReleaseAfterCooldown` (used after an UNCONFIRMED write) keeps the lock,
on a context detached from the request, until the cooldown ends or `StopCooldownsForShutdown`
runs — through `releaseAfterSharedCooldown`, the runner `ReleaseCampaignLockAfterCooldown` now
also uses, so `Container.Close`'s existing cooldown stop covers both and the unlock fits Close's
remaining budget (`shutdownReleaseBound`). Exactly one release takes effect; a `Release` after
`ReleaseAfterCooldown` ends the cooldown early. The runner captures `cooldownShutdown` under
`cooldownMu` when it parks, instead of reading the variable later.
**Pool cost — the holder occupies one pooled connection for the length of its Reddit calls**
(up to three requests, inside the 45 s mutation timeout), because the session that took the lock
must stay checked out until the re-read — plus, after an UNCONFIRMED write, the 15 s cooldown:
the same cost as a toggle's `ClaimCampaignVersion` (whose own UNCONFIRMED cooldown is 30 s).
Writes to different ad groups take one slot each; with `pool_max_conns=1` one write holds the
pool's only connection and every other request waits for it (a second write is refused at its
deadline). It is bounded by "one request, one ad group, behind a default-off flag", not
structurally. **`LockAll(scopes)` (#910)** takes a whole set of scopes on ONE
pooled connection — the Reddit targeting update's ad groups, so a split update holds the campaign
claim plus one connection instead of the claim plus one per ad group. Each attempt checks out a
connection and try-locks the keys in ascending order (scopes folding to one key take it once); on
the first key held elsewhere it unlocks the keys it took on that session (destroying the session if
an unlock fails) and returns the connection before polling, so it never holds part of the set while
waiting. Wait, bound, errors and the hold's `Release`/`ReleaseAfterCooldown` are `Lock`'s; `Lock`
is the one-key case of the same code, unchanged for the keyword levers. **A dedicated session, as the retired X `StatsJobLease` used, was not chosen:** one shared session
would serialize every lock, poll and unlock of all in-flight writes through one `pgx.Conn` and
drop every holder's lock at once when lost; a session per write adds a connect (and TLS
handshake) to each write and an unbounded number of connections outside `pool_max_conns`. Both
trade a bounded, visible pool cost for an unbounded or shared one. Like the campaign claim, the lock lives as long as its
session: a contention guard, not durable ownership. `KeywordTargetingLockKeys` exposes the keys as
they appear in `pg_locks`; `NewKeywordTargetingWriteLockWithWait` shortens the wait for tests, and
`lockSQL` is a field only so an in-package test can make the try-lock fail after the grant.
Live tests: `dbtest/keyword_targeting_lock_live_test.go` (two instances serialize one scope — the
second refused only after its wait, granted once the first releases, another scope never waits,
nothing left in `pg_locks`; a cancelled wait is the context's error, not "in progress"; on a
one-connection pool a second write is refused as in progress at about its wait, not at its 30 s
caller deadline) and, in-package, `TestLiveKeywordTargetingWriteLock_FailedTryLockDestroysTheConnection`
(a failure injected after the grant leaves no lock held and no connection checked out) and
`TestLiveKeywordTargetingWriteLock_CooldownHoldAndShutdown` (a cooling hold survives the
request's cancellation and refuses a second writer, ends at its cooldown or at an explicit
`Release`, and `StopCooldownsForShutdown` releases it at once and returns the connection; a hold
cooled after shutdown began releases immediately) and `TestLiveKeywordTargetingWriteLock_LockAllOneSession` (a three-scope set is
held by one backend on one checked-out connection, one `Release` frees all three, and a set with
one scope held elsewhere is refused as in progress holding none of the others).

## `RedditReportLedger` — the Reddit reporting budget, shared by every replica (#380)

`reddit_report_ledger.go` implements `domain.RedditReportLedger` on `reddit_report_slots`
(migration 000055): one row per Reddit reporting attempt (`ad_account_id`, `insights`,
`taken_at`), so `reddit.NewSharedReportBudgets` spends ONE 45-a-minute budget per ad account (24
for the insight reads) across every replica, where the in-memory ledger it replaced let N replicas
spend N × 45.

- **Atomic per account.** `Take` is one transaction: `pg_try_advisory_xact_lock(class "RRPT",
  FNV(account))`, then ONE statement (`redditReportLedgerTakeSQL`) that counts the account's rows
  inside the window and inserts a slot only when `count < Total` and, for an insight attempt,
  `insight count < Insights`. The statement runs after the lock, so its READ COMMITTED snapshot sees
  every slot a previous holder committed; the transaction lock is released by the commit and can
  never be stranded on a pooled connection. Without the lock two concurrent counts both see 44 and
  both insert (the mutation the live test kills). Colliding keys only serialize two accounts; the
  count is always by account id.
- **Try, never block** — the keyword-targeting lock's rule. A Take that finds the lock held
  commits its empty transaction at once (the connection goes back to the pool) and answers
  `Taken: false` with a 20 ms `Wait`; `ReportBudgets`' loop asks again after a jittered sleep. A
  blocking lock would pin a pooled connection behind a stalled holder for up to the 5 s bound on
  every replica, and readers refused together would queue the pool on one lock
  (`TestLiveRedditReportLedger_HeldLockAnswersAtOnce`).
- **The database's clock.** `taken_at` and the window use `clock_timestamp()`, read once
  (`MATERIALIZED`) after the lock — never a pod's clock (skew between replicas) and never `now()`
  (the transaction start, which would back-date a Take that waited for the lock). A refusal returns
  `Wait`, the seconds until the earliest blocking slot leaves the window.
- **Pruning.** Every Take deletes up to 500 expired rows of ANY account with `FOR UPDATE SKIP
  LOCKED`, so the table holds about one window of attempts and two prunes never wait on each
  other; the count filters by the window itself, so a pruned-or-not expired row changes nothing.
- **Release** deletes the row by id (no lock: a delete only lowers a count); idempotent.
- **Fails closed.** No pool, a failed checkout, a failed lock or statement, or the 5 s bound
  (`redditReportLedgerTimeout`) is an error, and `ReportBudgets` refuses the attempt
  (`reddit.ErrReportBudgetUnavailable`) — nothing sent unbudgeted.
- **Redacted errors.** Take and Release errors go through `newSafeDSNError` against the pool's
  own DSN, because a reconnecting checkout fails with pgconn text naming the configured user,
  host and database, and `ReportBudgets` logs it (`TestRedditReportLedger_ErrorsDoNotCarryTheDSN`).
- **Pool cost:** one pooled connection per Take for two short statements; never held across a
  Reddit call.

Not a refilling token bucket, deliberately: a bucket of 45 refilled at 45 a minute admits a full
bucket plus a minute's refill — up to 90 — inside one 60 s window, past Reddit's 60. Tests
(`dbtest/reddit_report_ledger_live_test.go`): two ledgers on two separate pools race 60 Takes each
(re-asking on a busy lock) and are granted exactly 45 (and 24 insight Takes, then the remaining 21), a refusal's wait is
inside the window, Release frees a slot idempotently, a slot frees after the reported wait on the
database clock, and a closed or missing pool returns an error, never a grant.

## Email configurations (`email_config_repo.go`, migration 000066)

`EmailConfigRepo` implements `domain.EmailConfigRepository` over `email_configurations`, one row
per brief (`brief_id UNIQUE`) with a composite FK to `campaign_briefs`. `Create` locks the brief
`FOR UPDATE` and inserts behind a `WHERE EXISTS` active-brief gate, like
`WizardSessionRepo.CreateSession`; a second create for one brief is the unique violation, returned
as `ErrStaleEmailConfiguration`. `Update` locks the parent brief too and refuses an archived one (a write holding the post-scrub
version would otherwise put personal data back), is version-gated, and classifies a zero-row
result as stale or gone on the same transaction. `ScrubForBrief` clears the instruction, config, questions,
warnings, validation and actor blobs and bumps the version, so a write holding a pre-scrub
snapshot is refused. `scanEmailConfig` fails on corrupt JSON rather than returning a configuration
with its suppressions silently dropped. Live tests: `dbtest/email_config_live_test.go`.

## Platform action log (`platform_action_repo.go`, migration 000068)

`PlatformActionRepo` implements `domain.PlatformActionRepository` over `platform_action_log`: who asked this service for a
sensitive action on an ad platform that no other row records (#1209). `Begin` inserts the row before the platform is
called, as `started`; `Finish` sets `done`, `failed` or `unconfirmed` once, and the id a create returned. A row left at
`started` means the outcome was not recorded, not that nothing happened. Only the LFID username is stored, and a CHECK
refuses an empty one. There is no foreign key, so a row outlives its campaign, and no route reads the table. Live test:
`dbtest/platform_action_live_test.go`.

**Retention and requests from a person.** The rows are kept because the ad accounts are shared and the actions spend
money or concern people's data, so who acted must be answerable. `PrunePlatformActions` deletes a row 365 days after the
action (`domain.PlatformActionRetention`), whatever its outcome, from the orchestrator's hourly
`StartPlatformActionRetentionSweeper`. Before that, an operator answers a request with one of these:

- access or export: `SELECT * FROM platform_action_log WHERE actor_username = '<lfid>' ORDER BY created_at`
- erasure: `UPDATE platform_action_log SET actor_username = '[erased]' WHERE actor_username = '<lfid>'`, which keeps
  the action and removes the person.
