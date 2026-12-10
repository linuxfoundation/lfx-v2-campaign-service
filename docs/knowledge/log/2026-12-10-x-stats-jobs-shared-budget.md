# 2026-12-10 — X stats jobs: a shared Postgres ledger replaces the per-pod lease

**Update** — The X audience read's outstanding-stats-job budget (12 of X's 100 concurrent jobs per
ad account) was kept in each process's memory, so a per-account Postgres session lease
(`postgres.StatsJobLease`) let only ONE pod create X stats jobs, and every other pod answered the
audience read 503 and skipped the account monitor's report submission — about two thirds of
requests at production's three replicas, which kept `TWITTER_METRICS_ENABLED` off in prod. The
budget now lives in Postgres: `postgres.XStatsJobLedger` on the new `x_stats_job_slots` table
(migration 000064), bound into the X dispatcher by the container on both wiring paths
(`bindXStatsJobLedger`). Any pod serves the read; the account-wide total holds at any replica
count. The design is the Reddit reporting ledger's (#380), applied to a count of outstanding jobs.

- **Reserve, atomic:** the audience guard reserves a read's jobs before contacting X for them —
  `pg_try_advisory_xact_lock` on the account, then one statement that counts the unexpired rows and
  inserts only when the read fits, on the database's clock. Every replica's reads in flight and
  every job a failed read left running count.
- **Settle:** after the read, its reservation is replaced by one row per job left running (by id,
  or anonymous for an ambiguous create), held 60 minutes; a successful read keeps none. When the
  budget is full, the named jobs of ANY pod's failed reads are put to X in one status read and the
  finished ones removed.
- **Fails closed:** no ledger bound, or Postgres not answering, refuses the read with
  `domain.ErrXStatsJobLedgerUnavailable` (503, fixed text) before X is contacted.
- **Kept per pod:** the result cache, singleflight, the one-read-per-account slot and the write
  pacer. The monitor needs no ledger slot: its jobs are bounded by the saved report in Postgres and
  collected by persisted id on any pod.
- **Removed:** `domain.StatsJobLease`, `postgres.StatsJobLease` and its dedicated session (and the
  `statsLeaseCloseTimeout` shutdown slice), the `ErrStatsJobLeaseNotHeld` 503 arm, and the chart's
  multi-replica `NOTES.txt` warning and `xStatsMultiReplica` helper (#381);
  `TestDeploymentAllowsMultipleReplicasForXStatsJobs` keeps them retired. `cmd/verify-metrics`
  (read-only session) budgets with a process-local ledger, as it does for Reddit.

Tests: `dbtest/x_stats_job_ledger_live_test.go` (three pools race ten six-job reserves each and
are granted exactly two; reserve/settle/abandoned/finished across replicas; expiry; held lock;
closed pool), `TestXStatsJobLedger_*` in-package, and in `internal/dispatch`
`TestTwitter_XStatsJobLedger_TwoPodsShareOneBudget` (fails when each pod keeps its own ledger),
`..._UnboundFailsClosed`, `..._ErrorFailsClosed` and the cross-pod guard tests. Concepts:
`code/internal-dispatch.md`, `code/internal-infrastructure-postgres.md`,
`code/internal-container.md`, `code/internal-platform-twitter.md`, `code/cmd-verify-metrics.md`,
`kubernetes/deployment.md`.
